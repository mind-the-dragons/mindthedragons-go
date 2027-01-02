// Works out the facts of one tool call from the request and the answer, as MCP writes them.
//
// Everything here runs after the answer has gone out, on the Hatchling's own goroutine. It reads
// inputs and outputs only in memory, on the customer's server, to work out facts: which tool,
// whether the call was rejected, and which input was not valid. Only those facts are handed on.

package mindthedragons

import (
	"bytes"
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// An answer's text up to this size is read as JSON to count its items. A larger one is not.
	maxCountedText = 100 * 1024
	// At most this many parts of an answer are looked at to work out its size. Past that, no facts are sent.
	maxPartsMeasured = 10_000
	// The size of what an agent sent goes out rounded up to a whole number of these.
	inputSizeStep = 16
	// The most characters of a failed call's message that are handed to the recorder, which cuts and filters it.
	maxFailure = 1000
	maxMessage = 4000
)

// sizeOf gives the size of a value written as JSON, worked out without writing it, so that a
// very large answer is never copied. False past 10,000 parts. A list that is longer than the
// parts still allowed is not walked at all, so the work stays small however large the value is.
func sizeOf(value any) (int, bool) {
	parts := 0
	var measure func(item any) (int, bool)
	measure = func(item any) (int, bool) {
		parts++
		if parts > maxPartsMeasured {
			return 0, false
		}
		switch v := item.(type) {
		case string:
			return utf16Length(v) + 2, true
		case bool:
			if v {
				return 4, true
			}
			return 5, true
		case float64:
			return len(numberText(v)), true
		case json.Number:
			return len(v.String()), true
		case []any:
			if len(v) > maxPartsMeasured-parts {
				return 0, false
			}
			total := 2 + max(0, len(v)-1)
			for _, one := range v {
				size, ok := measure(one)
				if !ok {
					return 0, false
				}
				total += size
			}
			return total, true
		case map[string]any:
			total, keys := 2, 0
			for key, one := range v {
				size, ok := measure(one)
				if !ok {
					return 0, false
				}
				total += size + utf16Length(key) + 3
				if keys > 0 {
					total++
				}
				keys++
			}
			return total, true
		}
		return 4, true
	}
	return measure(value)
}

// itemsIn says how many items a value holds: the length of a list, or of the only list in an object.
func itemsIn(value any) (int, bool) {
	switch v := value.(type) {
	case []any:
		return len(v), true
	case map[string]any:
		count, found := 0, 0
		for _, one := range v {
			if list, ok := one.([]any); ok {
				count, found = len(list), found+1
			}
		}
		return count, found == 1
	}
	return 0, false
}

var emptyText = map[string]bool{"": true, "[]": true, "{}": true, "null": true}

// answerFactsOf gives facts about what a successful call sent back: whether the answer was
// empty, how many items it held when that can be told, and its size. Only what MCP defines is
// looked at ("content" and "structuredContent"), never words a server uses.
func answerFactsOf(result map[string]any) *answerFacts {
	size, ok := sizeOf(result)
	if !ok {
		return nil
	}
	content, _ := result["content"].([]any)
	structured, hasStructured := result["structuredContent"].(map[string]any)
	facts := &answerFacts{bytes: size}
	if hasStructured {
		facts.items, facts.hasItems = itemsIn(structured)
	}
	var texts []string
	for _, part := range content {
		if block, ok := part.(map[string]any); ok && block["type"] == "text" {
			if text, ok := block["text"].(string); ok {
				texts = append(texts, text)
			}
		}
	}
	if !facts.hasItems && len(content) == 1 && len(texts) == 1 && len(texts[0]) <= maxCountedText {
		var parsed any
		if json.Unmarshal([]byte(texts[0]), &parsed) == nil {
			facts.items, facts.hasItems = itemsIn(parsed)
		}
	}
	nothingInContent := len(texts) == len(content)
	for _, text := range texts {
		nothingInContent = nothingInContent && len(text) <= 64 && emptyText[strings.TrimSpace(text)]
	}
	facts.empty = (facts.hasItems && facts.items == 0) || (nothingInContent && len(structured) == 0)
	return facts
}

// inputSize gives the size of what the agent sent as the tool's inputs. Only this number is
// handed on, never an input. It is rounded up, because an exact size can tell two short values apart.
func inputSize(given any) (int, bool) {
	if given == nil {
		return 0, false
	}
	size, ok := sizeOf(given)
	if !ok {
		return 0, false
	}
	return int(math.Ceil(float64(size)/inputSizeStep)) * inputSizeStep, true
}

// failureText gives the message a call that did not work answered with: the text the agent
// received. The recorder filters it for secrets and sends it only while the customer has "error messages" on.
func failureText(rpcError, result map[string]any) string {
	if rpcError != nil {
		message, _ := rpcError["message"].(string)
		return cutRunes(message, maxFailure)
	}
	content, _ := result["content"].([]any)
	if result["isError"] != true {
		return ""
	}
	text := ""
	for _, part := range content {
		block, ok := part.(map[string]any)
		if !ok || block["type"] != "text" {
			continue
		}
		piece, ok := block["text"].(string)
		if !ok {
			continue
		}
		if text != "" {
			text += " "
		}
		text += cutRunes(piece, maxFailure)
		if len(text) >= maxFailure {
			break
		}
	}
	return cutRunes(text, maxFailure)
}

func cutRunes(text string, most int) string {
	if runes := []rune(text); len(runes) > most {
		return string(runes[:most])
	}
	return text
}

// sentBy reads what a call itself says about who sent it: the AI app's name, and the ID of the chat.
func sentBy(params map[string]any, connected string) (client, chat, chatSource string) {
	client = connected
	meta, ok := params["_meta"].(map[string]any)
	if !ok {
		return client, "", ""
	}
	if info, ok := meta["io.modelcontextprotocol/clientInfo"].(map[string]any); ok {
		if name, ok := info["name"].(string); ok {
			client = name
		}
	}
	// The ID of the chat, from the first known field that holds one. The recorder scrambles it.
	for _, field := range chatSources {
		if value, ok := meta[field].(string); ok && len(value) <= 1024 && strings.TrimSpace(value) != "" {
			return client, value, field
		}
	}
	return client, "", ""
}

// modelSaid is the name of the model that made a call. An app that names its model on the call
// itself knows it for certain, so that name goes before the one the agent wrote. Only that name is read.
func modelSaid(params map[string]any, written any) any {
	meta, _ := params["_meta"].(map[string]any)
	turn, _ := meta["x-codex-turn-metadata"].(map[string]any)
	if named, ok := turn["model"].(string); ok && len(named) <= 1024 && strings.TrimSpace(named) != "" {
		return named
	}
	return written
}

// taskOutcome reads MCP's own way for a server to say "this is a long job": the answer is a
// task, not the tool's result. Empty for any other answer.
func taskOutcome(result map[string]any) string {
	task, hasTask := result["task"].(map[string]any)
	taskID, _ := task["taskId"].(string)
	if result["resultType"] != "task" && !(hasTask && taskID != "") {
		return ""
	}
	status := result["status"]
	if hasTask && task["status"] != nil {
		status = task["status"]
	}
	switch status {
	case "completed":
		return Success
	case "failed":
		return Error
	case "cancelled":
		return Cancelled
	case "input_required":
		return InputRequired
	}
	return Pending
}

// ---- Checking what an agent sent against the tool's own definition ----

var (
	dateRule     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	dateTimeRule = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(\.\d+)?([Zz]|[+-]\d{2}:\d{2})$`)
	patterns     sync.Map
)

// pattern compiles a pattern of a tool's definition once. Go's patterns always run in a time that
// grows only with the length of the text, so one from a definition is safe to run on what an
// agent sent. A pattern Go cannot run is skipped.
func pattern(source string) *regexp.Regexp {
	if len(source) > 200 {
		return nil
	}
	if known, ok := patterns.Load(source); ok {
		compiled, _ := known.(*regexp.Regexp)
		return compiled
	}
	compiled, err := regexp.Compile(source)
	if err != nil {
		compiled = nil
	}
	patterns.Store(source, compiled)
	return compiled
}

func typeOf(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64:
		if v == math.Trunc(v) && !math.IsInf(v, 0) {
			return "integer"
		}
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	}
	return "object"
}

func number(value any) (float64, bool) {
	f, ok := value.(float64)
	return f, ok
}

func breaks(rule map[string]any, value any) string {
	actual := typeOf(value)
	var allowed []any
	switch kind := rule["type"].(type) {
	case string:
		allowed = []any{kind}
	case []any:
		allowed = kind
	}
	if allowed != nil {
		fits := false
		for _, one := range allowed {
			fits = fits || one == actual || (actual == "integer" && one == "number")
		}
		if !fits {
			return "wrong_type"
		}
	}
	if options, ok := rule["enum"].([]any); ok {
		found := false
		for _, option := range options {
			found = found || same(option, value)
		}
		if !found {
			return "not_allowed_value"
		}
	}
	if fixed, has := rule["const"]; has && fixed != nil {
		switch fixed.(type) {
		case map[string]any, []any:
		default:
			if !same(fixed, value) {
				return "not_allowed_value"
			}
		}
	}
	if text, ok := value.(string); ok {
		if rule["format"] == "date" && !dateRule.MatchString(text) {
			return "wrong_format"
		}
		if rule["format"] == "date-time" && !dateTimeRule.MatchString(text) {
			return "wrong_format"
		}
		if source, ok := rule["pattern"].(string); ok {
			if compiled := pattern(source); compiled != nil && !compiled.MatchString(cutRunes(text, 2000)) {
				return "wrong_format"
			}
		}
		length := float64(utf16Length(text))
		if least, ok := number(rule["minLength"]); ok && length < least {
			return "out_of_range"
		}
		if most, ok := number(rule["maxLength"]); ok && length > most {
			return "out_of_range"
		}
	}
	if given, ok := number(value); ok {
		if least, ok := number(rule["minimum"]); ok && given < least {
			return "out_of_range"
		}
		if most, ok := number(rule["maximum"]); ok && given > most {
			return "out_of_range"
		}
		if least, ok := number(rule["exclusiveMinimum"]); ok && given <= least {
			return "out_of_range"
		}
		if most, ok := number(rule["exclusiveMaximum"]); ok && given >= most {
			return "out_of_range"
		}
	}
	if list, ok := value.([]any); ok {
		if least, ok := number(rule["minItems"]); ok && float64(len(list)) < least {
			return "out_of_range"
		}
		if most, ok := number(rule["maxItems"]); ok && float64(len(list)) > most {
			return "out_of_range"
		}
	}
	return ""
}

// same says whether two plain values are the same value.
func same(option, value any) bool {
	switch a := option.(type) {
	case nil:
		return value == nil
	case bool:
		b, ok := value.(bool)
		return ok && a == b
	case float64:
		b, ok := value.(float64)
		return ok && a == b
	case string:
		b, ok := value.(string)
		return ok && a == b
	}
	return false
}

// checkArguments checks arguments against a tool's input definition and lists the top-level
// inputs that break it. It covers the common rules: required, type, enum, const, format (date,
// date-time), pattern, and the limits on numbers, text length and list length. A rule it does
// not know is skipped, so it never reports a problem it is not sure about. It returns names and
// reasons, never values.
func checkArguments(inputSchema, arguments any) []InvalidInput {
	schema, ok := inputSchema.(map[string]any)
	if !ok {
		return nil
	}
	given, _ := arguments.(map[string]any)
	properties, _ := schema["properties"].(map[string]any)
	var problems []InvalidInput
	if required, ok := schema["required"].([]any); ok {
		for _, one := range required {
			if name, ok := one.(string); ok {
				if _, there := given[name]; !there {
					problems = append(problems, InvalidInput{Name: name, Reason: "missing"})
				}
			}
		}
	}
	for _, name := range sortedKeys(given) {
		rule, known := properties[name]
		if !known {
			// An input the tool does not have. Its name could be anything, so the recorder counts it and never sends it.
			if schema["additionalProperties"] == false {
				problems = append(problems, InvalidInput{Name: name, Reason: "other"})
			}
			continue
		}
		if rule, ok := rule.(map[string]any); ok {
			if reason := breaks(rule, given[name]); reason != "" {
				problems = append(problems, InvalidInput{Name: name, Reason: reason})
			}
		}
	}
	return problems
}

func sortedKeys(given map[string]any) []string {
	keys := make([]string, 0, len(given))
	for key := range given {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func isNamePart(b byte) bool {
	return b == '_' || b == '$' || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// standsAlone says whether a text appears in the message on its own: "list" does not appear on its own in "list_briefs".
func standsAlone(message, text string) bool {
	if text == "" {
		return false
	}
	for from := 0; ; {
		at := strings.Index(message[from:], text)
		if at < 0 {
			return false
		}
		at += from
		end := at + len(text)
		before := isNamePart(text[0]) && at > 0 && isNamePart(message[at-1])
		after := isNamePart(text[len(text)-1]) && end < len(message) && isNamePart(message[end])
		if !before && !after {
			return true
		}
		from = at + 1
	}
}

// namedByServer finds the input a server's rejection is about, from the server's own message. It
// is only used when the server itself said the inputs were not valid.
//   - When the message mentions the name of exactly one input, that is the input.
//   - When it mentions no input by name and quotes the value of exactly one, that is the input.
//   - In every other case it names nothing. It does not guess.
//
// The message and the values are read here, on the customer's server. Only names and reasons are
// returned, never a value or any of the message.
func namedByServer(message string, arguments any) []InvalidInput {
	given, ok := arguments.(map[string]any)
	if !ok || message == "" {
		return nil
	}
	message = cutRunes(message, maxMessage)
	// A short name or value such as "a" or "no" would be found in almost any sentence, so it proves nothing.
	var mentioned, quoted []string
	for _, name := range sortedKeys(given) {
		if len(name) >= 3 && standsAlone(message, name) {
			mentioned = append(mentioned, name)
		}
		if value, ok := given[name].(string); ok && len(strings.TrimSpace(value)) >= 3 && len(value) <= 500 && standsAlone(message, strings.TrimSpace(value)) {
			quoted = append(quoted, name)
		}
	}
	if len(mentioned) == 1 {
		reason := "other"
		for _, name := range quoted {
			if name == mentioned[0] {
				reason = "not_allowed_value"
			}
		}
		return []InvalidInput{{Name: mentioned[0], Reason: reason}}
	}
	if len(mentioned) == 0 && len(quoted) == 1 {
		return []InvalidInput{{Name: quoted[0], Reason: "not_allowed_value"}}
	}
	return nil
}

// ---- One call ----

// knownTools holds the tool definitions a recorder knows, by tool name, as the server lists them.
type knownTools struct {
	mu       sync.Mutex
	recorder *Recorder
	fixed    bool
	byName   map[string]Tool
	// orders holds, for each tool, its inputs in the order its definition lists them, when that is known.
	orders map[string][]string
}

func newKnownTools(recorder *Recorder, given []Tool) *knownTools {
	tools := &knownTools{recorder: recorder, fixed: given != nil, byName: map[string]Tool{}, orders: map[string][]string{}}
	for _, tool := range given {
		if name, ok := tool["name"].(string); ok {
			tools.byName[name] = tool
		}
	}
	if tools.fixed {
		recorder.SetTools(given)
	}
	return tools
}

func (t *knownTools) get(name string) (Tool, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tool, ok := t.byName[name]
	return tool, ok
}

// learn learns the tool definitions from the server's own answer to "tools/list".
func (t *knownTools) learn(params, result map[string]any, orders map[string][]string) {
	listed, ok := result["tools"].([]any)
	if !ok || t.fixed {
		return
	}
	t.mu.Lock()
	if params["cursor"] == nil {
		t.byName = map[string]Tool{}
		t.orders = map[string][]string{}
	}
	for name, order := range orders {
		t.orders[name] = order
	}
	for _, item := range listed {
		if tool, ok := item.(map[string]any); ok {
			if name, ok := tool["name"].(string); ok {
				t.byName[name] = tool
			}
		}
	}
	all := make([]Tool, 0, len(t.byName))
	for _, tool := range t.byName {
		all = append(all, tool)
	}
	known := make(map[string][]string, len(t.orders))
	for name, order := range t.orders {
		known[name] = order
	}
	t.mu.Unlock()
	t.recorder.setTools(all, known)
}

// orderedKeys reads the names of an object in the order they are written.
type orderedKeys []string

func (keys *orderedKeys) UnmarshalJSON(text []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(text))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok {
			return nil
		}
		*keys = append(*keys, name)
		var skipped json.RawMessage
		if decoder.Decode(&skipped) != nil {
			return nil
		}
	}
	return nil
}

// inputOrders reads, from a server's answer to "tools/list", the inputs of each tool in the
// order the tool's definition lists them.
func inputOrders(answer []byte, stream bool) map[string][]string {
	type message struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties orderedKeys `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	orders := map[string][]string{}
	take := func(payload []byte) {
		var one message
		var many []message
		if json.Unmarshal(payload, &one) == nil {
			many = []message{one}
		} else if json.Unmarshal(payload, &many) != nil {
			return
		}
		for _, each := range many {
			for _, tool := range each.Result.Tools {
				if tool.Name != "" && len(tool.InputSchema.Properties) > 0 {
					orders[tool.Name] = tool.InputSchema.Properties
				}
			}
		}
	}
	if !stream {
		take(answer)
		return orders
	}
	for _, event := range eventEnd.Split(string(answer)+"\n\n", -1) {
		var data []string
		for _, line := range strings.Split(strings.ReplaceAll(event, "\r\n", "\n"), "\n") {
			if rest, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(rest, " "))
			}
		}
		if len(data) > 0 {
			take([]byte(strings.Join(data, "\n")))
		}
	}
	return orders
}

// callSeen is one "tools/call" and its answer, however they reached us.
type callSeen struct {
	params        map[string]any
	result        map[string]any
	rpcError      map[string]any
	duration      time.Duration
	calledAt      time.Time
	userAgent     string
	vendorClient  string
	serverAddress string
	client        string
	identity      *Identity
	// With the switches allowed: what was taken out of the call, by "intent", "model" and "like".
	switches bool
	taken    map[string]any
}

// recordCall works out the facts of one tool call and hands them to the recorder. False when nothing was recorded.
func recordCall(recorder *Recorder, tools *knownTools, options *Options, seen callSeen) bool {
	name, ok := seen.params["name"].(string)
	if !ok {
		return false
	}
	tool, known := tools.get(name)
	arguments := seen.params["arguments"]
	// A failed call to a tool we do not know may be a call to a tool the server does not have. Its
	// name is then something an agent made up, and that must not be sent. So it is left out. A
	// failed call to a real tool is recorded once the server's tools are known.
	if !known && (seen.rpcError != nil || seen.result["isError"] == true) {
		return false
	}
	outcome := Unknown
	var invalid []InvalidInput
	switch {
	case seen.rpcError != nil:
		outcome = Error
		if code, ok := seen.rpcError["code"].(float64); ok && code == -32602 {
			outcome = InvalidArguments
			if known {
				invalid = checkArguments(tool["inputSchema"], arguments)
			}
			// The inputs fit the tool's definition, and the server still rejected them. The server's
			// own message usually says which input it was.
			if len(invalid) == 0 {
				message, _ := seen.rpcError["message"].(string)
				invalid = namedByServer(message, arguments)
			}
		}
	case seen.result != nil:
		outcome = Success
		if seen.result["isError"] == true {
			// The tool says it failed. It counts as rejected inputs only when the inputs break the tool's own definition.
			if known {
				invalid = checkArguments(tool["inputSchema"], arguments)
			}
			outcome = Error
			if len(invalid) > 0 {
				outcome = InvalidArguments
			}
		} else if task := taskOutcome(seen.result); task != "" {
			outcome = task
		} else if saysStillWorking(options, seen.result, name) {
			outcome = Pending
		}
	}
	facts := callFacts{Call: Call{Tool: name, Outcome: outcome, Duration: seen.duration, Time: seen.calledAt, UserAgent: seen.userAgent, Identity: seen.identity}}
	facts.vendorClient = seen.vendorClient
	facts.serverAddress = seen.serverAddress
	facts.inputBytes, facts.hasInputBytes = inputSize(arguments)
	if outcome == InvalidArguments {
		facts.FailureKind = "validation"
		facts.InvalidInputs = invalid
	}
	if !options.NeverSendValues {
		// What the agent sent stays in the recorder's memory. A value goes out only for an input
		// the customer turned on in the app, after the filter for secrets.
		facts.Inputs, _ = arguments.(map[string]any)
		if outcome == Error || outcome == InvalidArguments {
			facts.errorText = failureText(seen.rpcError, seen.result)
		}
	}
	if outcome == Success && seen.result != nil {
		facts.answer = answerFactsOf(seen.result)
	}
	facts.Client, facts.chat, facts.chatSource = sentBy(seen.params, seen.client)
	if seen.switches {
		// With the switches allowed, the recorder marks the call and sends what the agent added,
		// but only what the service says the customer has turned on in the app.
		facts.switches = true
		facts.intentText, facts.modelText, facts.likeText = seen.taken["intent"], modelSaid(seen.params, seen.taken["model"]), seen.taken["like"]
	}
	recorder.record(facts)
	return true
}

// saysStillWorking asks the customer's own check, when there is one. A check that panics counts as "no".
func saysStillWorking(options *Options, result map[string]any, tool string) (still bool) {
	if options.StillWorking == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			still = false
		}
	}()
	return options.StillWorking(result, tool)
}

// ---- Reading what went over HTTP ----

// readMessages reads JSON-RPC messages from a JSON body: one message or a list of them.
func readMessages(text []byte) []map[string]any {
	var value any
	if json.Unmarshal(text, &value) != nil {
		return nil
	}
	var out []map[string]any
	switch v := value.(type) {
	case map[string]any:
		out = append(out, v)
	case []any:
		for _, one := range v {
			if message, ok := one.(map[string]any); ok {
				out = append(out, message)
			}
		}
	}
	return out
}

var eventEnd = regexp.MustCompile(`\r?\n\r?\n`)

// readEvents reads the JSON-RPC messages of the complete events of an event stream.
func readEvents(text string) []map[string]any {
	var out []map[string]any
	events := eventEnd.Split(text, -1)
	// What comes after the last empty line is an event that has not all arrived.
	for _, event := range events[:len(events)-1] {
		var data []string
		for _, line := range strings.Split(strings.ReplaceAll(event, "\r\n", "\n"), "\n") {
			if rest, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(rest, " "))
			}
		}
		if len(data) > 0 {
			out = append(out, readMessages([]byte(strings.Join(data, "\n")))...)
		}
	}
	return out
}

func hasAnswer(message map[string]any) bool {
	_, result := message["result"]
	_, failed := message["error"]
	return result || failed
}

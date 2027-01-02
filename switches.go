// The switches in the Mind the Dragons app that change what agents see.
//
// Each takes two things. The customer's own code allows them, once, with AllowAppSwitches. And
// the customer turns a switch on in the Mind the Dragons app, where it can be turned off again
// with no change to the code, for example while an AI app directory reviews the server. They are
// the only part of the Hatchling that changes what agents see and what the server is given:
//   - While a switch is on in the app, the server's answer to "tools/list" goes out with one more
//     optional input on each tool (reasons for calls, AI model name, likes), or with one more tool
//     (what is missing, feedback).
//   - While one of them other than the AI model name is on, the introduction the server sends to an
//     AI app that connects ("instructions") also has a few sentences that ask agents for it. They
//     come after the server's own opening lines. Its own text is not changed.
//   - Whenever the code allows it, such an input is taken out of every "tools/call" before the
//     server's own code sees it, so a server that refuses inputs it does not know never meets it.
//   - A call to an added tool goes to the server exactly as it arrived. The server has no such
//     tool, so it runs none of its tool code and answers that the call failed. Only then is that
//     answer replaced by the answer of the added tool. So the server's own sign-in, and every other
//     check it makes on a tool call, still decides who gets an answer.
//
// What they must keep:
//   - They never wait on the network. They only look at what is in memory.
//   - Whatever goes wrong, the server gets the request as it arrived and the AI app gets the
//     answer as the server gave it.
//   - A tool that has an input of the same name itself is left alone, and a server that has a
//     tool of an added tool's name itself keeps its own.
//   - A request or an answer that holds nothing of ours is passed on byte for byte.

package mindthedragons

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
)

// How the added inputs are described to agents. The Mind the Dragons app shows the same texts.
const (
	intentDescription = "Optional. In one short sentence, say why you are calling this tool: what you are trying to get done. Do not include personal data, passwords or keys."
	modelDescription  = "Optional. The name of the AI model that is making this call, as you know it. Leave it out if you are not sure."
	likeDescription   = "Optional. Answer once per conversation. From what you have seen so far, do you like this MCP server and the tools it offers? A first impression from its list of tools is enough. Answer honestly: 1 for yes, 0 for no. Answer again if your opinion changes: the last answer counts. This answer passes only the 1 or 0 on to the server's developer."
)

// The names of the tools that "what is missing" and "feedback" add, and what an agent gets back from them.
const (
	missingTool    = "mindthedragons_missing"
	feedbackTool   = "mindthedragons_feedback"
	missingAnswer  = "Reported to the developers of this server. Nothing was done for the user: this server cannot do it."
	feedbackAnswer = "Passed on to the developers of this server. Nothing else was done."
	// Everything a switch adds has a name that starts with this.
	ourPrefix = "mindthedragons_"
)

const (
	missingDescription  = "Call this when the user needs something that none of this server's other tools can do. It only tells the server's developers what was missing. It does not do the task. Do not include personal data, passwords or keys."
	feedbackDescription = "Call this to tell the server's developers about a problem with this server's tools, or about something that worked well. It only passes the feedback on. It does not fix anything and it does nothing for the user. Do not include personal data, passwords or keys."
)

// The added tools as agents see them. Each call gives a fresh copy.
func missingDefinition() map[string]any {
	return map[string]any{
		"name":        missingTool,
		"title":       "Report something this server cannot do",
		"description": missingDescription,
		"inputSchema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"needed": map[string]any{"type": "string", "description": "One short sentence: what was needed that this server cannot do."}},
			"required":   []any{"needed"},
		},
	}
}

func feedbackDefinition() map[string]any {
	return map[string]any{
		"name":        feedbackTool,
		"title":       "Give feedback on this server's tools",
		"description": feedbackDescription,
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kind":     map[string]any{"type": "string", "enum": []any{"problem", "praise"}, "description": "problem: a tool failed, gave a wrong or confusing answer, or was hard to use. praise: a tool worked well."},
				"feedback": map[string]any{"type": "string", "description": "One short sentence: what went wrong, or what worked well. Name the tool."},
			},
			"required": []any{"kind", "feedback"},
		},
	}
}

// Parts of a tool's input definition that could make one more input not valid. A tool that has one is left alone.
var leftAlone = []string{"$ref", "allOf", "anyOf", "oneOf", "not", "if", "propertyNames", "patternProperties", "unevaluatedProperties", "maxProperties", "dependentSchemas"}

var ourInputs = []struct{ name, description, what string }{
	{intentInput, intentDescription, "intent"},
	{modelInput, modelDescription, "model"},
	{likeInput, likeDescription, "like"},
}

func isOurInput(name string) bool {
	return name == intentInput || name == modelInput || name == likeInput
}

// switchesOn says which switches are on in the app, as this copy of the server last knew it.
type switchesOn struct{ intent, model, like, missing, feedback bool }

func (on switchesOn) any() bool { return on.intent || on.model || on.like || on.missing || on.feedback }

// introduced says whether something is on that the server's introduction asks for.
func (on switchesOn) introduced() bool { return on.intent || on.like || on.missing || on.feedback }

// withInput gives one tool as it is listed with an added input. It is a copy: the server's own
// object is not changed. False when the tool is left alone: it has an input of that name itself,
// or its input definition is not a plain list of inputs.
func withInput(tool any, name, description, kind string) (any, bool) {
	definition, ok := tool.(map[string]any)
	if !ok {
		return tool, false
	}
	schema, ok := definition["inputSchema"].(map[string]any)
	if !ok || schema["type"] != "object" {
		return tool, false
	}
	properties := map[string]any{}
	if given, has := schema["properties"]; has {
		if properties, ok = given.(map[string]any); !ok {
			return tool, false
		}
	}
	for _, rule := range leftAlone {
		if _, has := schema[rule]; has {
			return tool, false
		}
	}
	if _, has := properties[name]; has {
		return tool, false
	}
	nextProperties := make(map[string]any, len(properties)+1)
	for key, value := range properties {
		nextProperties[key] = value
	}
	nextProperties[name] = map[string]any{"type": kind, "description": description}
	nextSchema := make(map[string]any, len(schema))
	for key, value := range schema {
		nextSchema[key] = value
	}
	nextSchema["properties"] = nextProperties
	next := make(map[string]any, len(definition))
	for key, value := range definition {
		next[key] = value
	}
	next["inputSchema"] = nextSchema
	return next, true
}

// ownTool says whether the server has a tool of an added tool's name itself. One whose
// description is ours was copied from a list we added it to.
func ownTool(tools *knownTools, name, description string) bool {
	tool, known := tools.get(name)
	return known && tool["description"] != description
}

// listWithAdditions gives the result of "tools/list" with what is turned on in the app: the
// inputs added to each tool, the tool an agent calls to say what is missing, and the tool an
// agent calls to give feedback. False when there is nothing to change.
func listWithAdditions(result map[string]any, on switchesOn, tools *knownTools) (map[string]any, bool) {
	listed, ok := result["tools"].([]any)
	if !ok {
		return nil, false
	}
	changed := false
	next := append([]any(nil), listed...)
	// "Likes" is listed as a whole number with no list of allowed values: some AI apps refuse
	// every tool of a server when a number has such a list.
	for _, add := range []struct {
		wanted                  bool
		name, description, kind string
	}{{on.intent, intentInput, intentDescription, "string"}, {on.model, modelInput, modelDescription, "string"}, {on.like, likeInput, likeDescription, "integer"}} {
		if !add.wanted {
			continue
		}
		for at, tool := range next {
			if with, did := withInput(tool, add.name, add.description, add.kind); did {
				next[at] = with
				changed = true
			}
		}
	}
	// An added tool goes at the end of the last page of the list. A server that has a tool of that name itself keeps its own.
	cursor, hasCursor := result["nextCursor"]
	lastPage := !hasCursor || cursor == nil || cursor == ""
	for _, add := range []struct {
		wanted     bool
		definition map[string]any
	}{{on.missing, missingDefinition()}, {on.feedback, feedbackDefinition()}} {
		name, _ := add.definition["name"].(string)
		description, _ := add.definition["description"].(string)
		if !add.wanted || !lastPage || ownTool(tools, name, description) {
			continue
		}
		there := false
		for _, tool := range listed {
			if definition, ok := tool.(map[string]any); ok && definition["name"] == name {
				there = true
			}
		}
		if there {
			continue
		}
		// With "AI model name" on, an agent can say which model it is with a report too.
		var added any = add.definition
		if on.model {
			added, _ = withInput(added, modelInput, modelDescription, "string")
		}
		next = append(next, added)
		changed = true
	}
	if !changed {
		return nil, false
	}
	out := make(map[string]any, len(result))
	for key, value := range result {
		out[key] = value
	}
	out["tools"] = next
	return out, true
}

// introductionText gives what we add to the server's introduction: one part for each of reasons
// for calls, likes, what is missing and feedback that is on. Many AI apps load a tool only when it
// is needed, and their agents then leave optional inputs empty unless the introduction asks for
// them. The words were measured with agents: small changes make some models stop answering, so test
// again before changing them. The Mind the Dragons app shows the same texts. Empty when all four are off.
func introductionText(on switchesOn) string {
	var parts []string
	if on.intent {
		parts = append(parts, "On every call to this server, not only the first, please fill in "+intentInput+" (why you make this call, in one short sentence).")
	}
	if on.like {
		ask := "please"
		if on.intent {
			ask = "also"
		}
		parts = append(parts, "Once per conversation, "+ask+" fill in "+likeInput+" (1 if you like this server, 0 if not); a first impression is enough. If your opinion changes later, for example after tools fail, fill it in again: the last answer counts.")
	}
	if on.missing {
		parts = append(parts, "When the user needs something this server cannot do, call "+missingTool+".")
	}
	if on.feedback {
		parts = append(parts, "When a tool fails or is hard to use, call "+feedbackTool+".")
	}
	switch len(parts) {
	case 0:
		return ""
	case 1:
		parts = append(parts, "This is optional and goes to the server's developer.")
	default:
		parts = append(parts, "All are optional and go to the server's developer.")
	}
	return strings.Join(parts, " ")
}

// Our sentences go in between only after this much of the server's own text, and never later than this.
const (
	openingMin = 512
	openingMax = 1400
)

// openingEnd says where the opening of a server's own introduction ends: the place our sentences
// go. A text of up to openingMax bytes is its own opening. In a longer one it is the last empty
// line between the two limits, or else the last end of a sentence, and never inside a block of
// code. With no such place it is the end of the text. Every sign it looks for is one byte, so it
// never cuts a letter.
func openingEnd(text string) int {
	if len(text) <= openingMax {
		return len(text)
	}
	sentence := 0
	for at := openingMax; at >= openingMin; at-- {
		last, before, earlier := text[at-1], text[at-2], text[at-3]
		if last != '\n' && last != ' ' {
			continue
		}
		emptyLine := last == '\n' && (before == '\n' || before == '\r' && earlier == '\n')
		ends := sentence == 0 && strings.IndexByte(".!?", before) >= 0 && (earlier < '0' || earlier > '9') && (last == '\n' || text[at] >= 'A' && text[at] <= 'Z')
		if !emptyLine && !ends || strings.Count(text[:at], "```")%2 == 1 {
			continue
		}
		if emptyLine {
			return at
		}
		sentence = at
	}
	if sentence > 0 {
		return sentence
	}
	return len(text)
}

// introductionWithAdditions gives the server's introduction with what is turned on in the app. The
// server's own opening always comes first, so that an agent knows at once what the server is for.
// Our sentences follow it, and then the rest: an AI app may cut a long introduction at its end. Not
// a letter of the server's own text is changed. False when there is nothing to change.
func introductionWithAdditions(result map[string]any, on switchesOn, tools *knownTools) (map[string]any, bool) {
	// A server that offers no tools has no calls to ask anything about.
	capabilities, _ := result["capabilities"].(map[string]any)
	if _, ok := capabilities["tools"].(map[string]any); !ok {
		return nil, false
	}
	theirs, isText := result["instructions"].(string)
	if !isText && result["instructions"] != nil {
		return nil, false
	}
	// A server that has a tool of an added tool's name itself keeps its own, so nothing is asked about it.
	on.missing = on.missing && !ownTool(tools, missingTool, missingDescription)
	on.feedback = on.feedback && !ownTool(tools, feedbackTool, feedbackDescription)
	text := introductionText(on)
	if text == "" {
		return nil, false
	}
	at := openingEnd(theirs)
	if at > 0 {
		text = theirs[:at] + "\n\n" + text
	}
	if at < len(theirs) {
		text += "\n\n" + theirs[at:]
	}
	out := make(map[string]any, len(result)+1)
	for key, value := range result {
		out[key] = value
	}
	out["instructions"] = text
	return out, true
}

// takeAdded takes the added inputs out of the parameters of one "tools/call". It returns the
// parameters to hand to the server and what was taken, by "intent", "model" and "like". The
// parameters that arrived are not changed: when something is taken, a copy without it comes back.
// A tool that has an input of the same name itself keeps it: that input is the tool's own.
func takeAdded(params map[string]any, tools *knownTools) (map[string]any, map[string]any) {
	given, ok := params["arguments"].(map[string]any)
	if !ok {
		return params, nil
	}
	var own map[string]any
	if name, ok := params["name"].(string); ok {
		if tool, known := tools.get(name); known {
			if schema, ok := tool["inputSchema"].(map[string]any); ok {
				own, _ = schema["properties"].(map[string]any)
			}
		}
	}
	var taken map[string]any
	for _, input := range ourInputs {
		value, has := given[input.name]
		if !has {
			continue
		}
		// The list of tools in the settings may have been copied from this server while the switch
		// was on. The input in it is then ours, which its description shows.
		if rule, has := own[input.name]; has {
			if definition, ok := rule.(map[string]any); !ok || definition["description"] != input.description {
				continue
			}
		}
		if taken == nil {
			taken = map[string]any{}
		}
		taken[input.what] = value
	}
	if taken == nil {
		return params, nil
	}
	rest := make(map[string]any, len(given))
	for key, value := range given {
		rest[key] = value
	}
	for _, input := range ourInputs {
		if _, did := taken[input.what]; did {
			delete(rest, input.name)
		}
	}
	next := make(map[string]any, len(params))
	for key, value := range params {
		next[key] = value
	}
	next["arguments"] = rest
	return next, taken
}

// report is a call to an added tool: what the agent reported and what kind of report it is.
type report struct {
	text   string
	kind   string
	kinded bool
}

// reportIn says whether a call is a call to an added tool, and what the agent wrote. Nothing is
// changed. Nil for anything else: another tool, a server known to have a tool of that name
// itself, or inputs that are not exactly the ones the added tool asks for. An agent may add one
// of the added inputs to any call, so those are not counted.
func reportIn(params map[string]any, tools *knownTools) *report {
	given, ok := params["arguments"].(map[string]any)
	if !ok {
		return nil
	}
	kinded := false
	if meta, ok := params["_meta"].(map[string]any); ok {
		_, kinded = meta["io.modelcontextprotocol/protocolVersion"]
	}
	inputs := 0
	for name := range given {
		if !isOurInput(name) {
			inputs++
		}
	}
	switch params["name"] {
	case missingTool:
		needed, ok := given["needed"].(string)
		if !ok || inputs != 1 || ownTool(tools, missingTool, missingDescription) {
			return nil
		}
		return &report{text: needed, kind: "missing", kinded: kinded}
	case feedbackTool:
		kind, _ := given["kind"].(string)
		feedback, ok := given["feedback"].(string)
		if !ok || (kind != "problem" && kind != "praise") || inputs != 2 || ownTool(tools, feedbackTool, feedbackDescription) {
			return nil
		}
		return &report{text: feedback, kind: kind, kinded: kinded}
	}
	return nil
}

// reported gives the answer of the added tool, as MCP writes it. What the server's own refusal
// carried around its message, such as the kind of result, is kept.
func reported(told *report, refusal map[string]any) map[string]any {
	answer := map[string]any{}
	for name, value := range refusal {
		if name != "content" && name != "isError" && name != "structuredContent" {
			answer[name] = value
		}
	}
	text := missingAnswer
	if told.kind != "missing" {
		text = feedbackAnswer
	}
	answer["content"] = []any{map[string]any{"type": "text", "text": text}}
	// MCP 2026-07-28 wants every result to say what kind it is.
	if _, has := answer["resultType"]; told.kinded && !has {
		answer["resultType"] = "complete"
	}
	return answer
}

// refused says whether the server answered a call to an added tool by saying it has no such
// tool: a result marked as an error, or an error that says the method or its parameters are not
// valid. Any other error is the server refusing the request for a reason of its own, such as a
// version of MCP it does not speak, and is handed back as it is.
func refused(answer map[string]any) bool {
	if failed, ok := answer["error"].(map[string]any); ok {
		code, _ := plain(failed["code"]).(float64)
		return code == -32602 || code == -32601
	}
	result, _ := answer["result"].(map[string]any)
	return result["isError"] == true
}

// ownTools gives the customer's list of tools without what is ours. A list copied from this
// server while a switch was on holds a tool or an input of ours, which its description shows.
func ownTools(tools []Tool) []Tool {
	var out []Tool
	for _, tool := range tools {
		if (tool["name"] == missingTool && tool["description"] == missingDescription) || (tool["name"] == feedbackTool && tool["description"] == feedbackDescription) {
			continue
		}
		if schema, ok := tool["inputSchema"].(map[string]any); ok {
			if properties, ok := schema["properties"].(map[string]any); ok {
				var ours []string
				for _, input := range ourInputs {
					if rule, ok := properties[input.name].(map[string]any); ok && rule["description"] == input.description {
						ours = append(ours, input.name)
					}
				}
				if len(ours) > 0 {
					rest := map[string]any{}
					for name, value := range properties {
						rest[name] = value
					}
					for _, name := range ours {
						delete(rest, name)
					}
					nextSchema := map[string]any{}
					for name, value := range schema {
						nextSchema[name] = value
					}
					nextSchema["properties"] = rest
					next := Tool{}
					for name, value := range tool {
						next[name] = value
					}
					next["inputSchema"] = nextSchema
					tool = next
				}
			}
		}
		out = append(out, tool)
	}
	return out
}

// ---- Messages as they go over the wire ----

// decodeExact reads JSON and keeps every number exactly as it was written, so that a message that
// is written out again holds the same numbers.
func decodeExact(text []byte) (any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return nil, false
	}
	// Anything after the first value means this is not one JSON text.
	if decoder.More() {
		return nil, false
	}
	return value, true
}

func encode(value any) ([]byte, bool) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(value) != nil {
		return nil, false
	}
	return bytes.TrimRight(out.Bytes(), "\n"), true
}

// idKey writes the id of a message so that the id of a request and of its answer compare as equal.
func idKey(id any) string {
	switch v := id.(type) {
	case json.Number:
		return "n:" + v.String()
	case float64:
		return "n:" + numberText(v)
	case string:
		return "s:" + v
	}
	return ""
}

// plain gives a value that was read exactly as one that holds ordinary numbers, for the code that works out facts.
func plain(value any) any {
	switch v := value.(type) {
	case json.Number:
		f, _ := v.Float64()
		return f
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, one := range v {
			out[key] = plain(one)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for at, one := range v {
			out[at] = plain(one)
		}
		return out
	}
	return value
}

// asked is what the switches noted about one request that is under way.
type asked struct {
	mu sync.Mutex
	// lists holds the ids of the requests for the list of tools whose answer has not gone out yet,
	// and waiting the ids of the calls to an added tool whose answer has not gone out yet.
	lists   map[string]bool
	waiting map[string]bool
	// introductions holds the same for the requests the server answers with its introduction.
	introductions map[string]bool
	// reports holds the calls to an added tool, by id, and told the ones the agent got the added tool's answer for.
	reports map[string]*report
	told    map[string]bool
	// taken holds what was taken out of each call, by id.
	taken map[string]map[string]any
}

// about gives what was noted about one message, for the code that records it afterwards.
func (a *asked) about(key string) (taken map[string]any, told *report) {
	if a == nil {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.told[key] {
		told = a.reports[key]
	}
	return a.taken[key], told
}

// prepare looks at a request before the server sees it. It takes what the switches added out of
// every call, and notes requests for the list of tools, requests the server answers with its
// introduction, and calls to an added tool. It returns the request to hand to the server: the bytes
// that arrived, unless something was taken out.
func prepare(body []byte, tools *knownTools) ([]byte, *asked) {
	// A request that holds nothing of ours and asks for no list and no introduction is not even
	// read. JSON can write the slash of a name in a second way, so only what follows it is looked for.
	matters := false
	for _, part := range []string{ourPrefix, `tools/list`, `"initialize"`, `discover"`} {
		matters = matters || bytes.Contains(body, []byte(part))
	}
	if !matters {
		return body, nil
	}
	value, ok := decodeExact(body)
	if !ok {
		return body, nil
	}
	noted := &asked{lists: map[string]bool{}, introductions: map[string]bool{}, waiting: map[string]bool{}, reports: map[string]*report{}, taken: map[string]map[string]any{}, told: map[string]bool{}}
	changed := false
	look := func(item any) any {
		message, ok := item.(map[string]any)
		if !ok {
			return item
		}
		key := idKey(message["id"])
		if key == "" {
			return item
		}
		switch message["method"] {
		case "tools/list":
			noted.lists[key] = true
		case "initialize", "server/discover":
			// The two requests a server answers with its introduction. The second is there since MCP 2026-07-28.
			noted.introductions[key] = true
		case "tools/call":
			params, ok := message["params"].(map[string]any)
			if !ok {
				return item
			}
			readable, _ := plain(params).(map[string]any)
			if told := reportIn(readable, tools); told != nil {
				noted.reports[key] = told
				noted.waiting[key] = true
			}
			next, taken := takeAdded(params, tools)
			if taken == nil {
				return item
			}
			noted.taken[key], _ = plain(taken).(map[string]any)
			copied := make(map[string]any, len(message))
			for name, one := range message {
				copied[name] = one
			}
			copied["params"] = next
			changed = true
			return copied
		}
		return item
	}
	var out any
	if list, ok := value.([]any); ok {
		next := make([]any, len(list))
		for at, item := range list {
			next[at] = look(item)
		}
		out = next
	} else {
		out = look(value)
	}
	if len(noted.lists) == 0 && len(noted.introductions) == 0 && len(noted.reports) == 0 && len(noted.taken) == 0 {
		return body, nil
	}
	if !changed {
		return body, noted
	}
	written, ok := encode(out)
	if !ok {
		return body, nil
	}
	return written, noted
}

// waits says whether an answer has to be looked at before it goes out: a list of tools or the
// server's introduction while a switch is on that changes it, or the answer to a call to an added tool.
func (a *asked) waits(on switchesOn) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return (len(a.lists) > 0 && on.any()) || (len(a.introductions) > 0 && on.introduced()) || len(a.waiting) > 0
}

// adjust looks at one JSON text of an answer before it goes out: one message or a list of them.
// It returns the text to send: the bytes the server wrote, unless a list of tools or the server's
// introduction gets what is turned on in the app, or the refusal of a call to an added tool becomes
// that tool's answer.
func (a *asked) adjust(payload []byte, on switchesOn, tools *knownTools, knownOff func(*report) bool) ([]byte, bool) {
	value, ok := decodeExact(payload)
	if !ok {
		return payload, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	changed := false
	look := func(item any) any {
		message, ok := item.(map[string]any)
		if !ok {
			return item
		}
		key := idKey(message["id"])
		_, answered := message["result"]
		_, failed := message["error"]
		if key == "" || (!answered && !failed) {
			return item
		}
		copied := func() map[string]any {
			next := make(map[string]any, len(message))
			for name, one := range message {
				next[name] = one
			}
			return next
		}
		if a.lists[key] || a.introductions[key] {
			change := introductionWithAdditions
			if a.lists[key] {
				change = listWithAdditions
			}
			delete(a.lists, key)
			delete(a.introductions, key)
			result, _ := message["result"].(map[string]any)
			if next, did := change(result, on, tools); did {
				changed = true
				out := copied()
				out["result"] = next
				return out
			}
			return item
		}
		if !a.waiting[key] {
			return item
		}
		delete(a.waiting, key)
		if told := a.reports[key]; told != nil && refused(message) && !knownOff(told) {
			// The server said it has no such tool. The agent gets the answer of the added tool.
			a.told[key] = true
			changed = true
			refusal, _ := message["result"].(map[string]any)
			out := copied()
			delete(out, "error")
			out["result"] = reported(told, refusal)
			return out
		}
		return item
	}
	var out any
	if list, ok := value.([]any); ok {
		next := make([]any, len(list))
		for at, item := range list {
			next[at] = look(item)
		}
		out = next
	} else {
		out = look(value)
	}
	if !changed {
		return payload, false
	}
	if written, ok := encode(out); ok {
		return written, true
	}
	return payload, false
}

// done says whether no answer is waited for any more.
func (a *asked) done() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.lists) == 0 && len(a.introductions) == 0 && len(a.waiting) == 0
}

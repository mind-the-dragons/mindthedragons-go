// The Mind the Dragons Hatchling for Go: the recorder.
//
// It keeps the facts of finished tool calls in a list in memory and sends them afterwards, on a
// goroutine of its own. Rules this file must keep:
//   - It never slows or breaks a tool call. Record only adds to a list in memory. Sending happens
//     on another goroutine and gives up after a short time. Neither one ever panics.
//   - By default it sends no value an agent sent, and it never sends what a tool sent back. There
//     is one exception, and it is off until the customer turns it on in the Mind the Dragons app,
//     for one tool and one input: the value of that input is then sent, either on every call or
//     only when a call was rejected because of it. The ingest service says what is turned on in
//     its answer to each batch. Such a value goes through safeValue first, which leaves out
//     secrets. With NeverSendValues the customer's own code rules it out, whatever the app says.
//   - The name of an input is sent only when that name is in the tool's own definition.
//   - An ID the customer's code gives for a call (its user, its account, or an ID of the
//     customer's own naming) is scrambled here, with a secret that is on this server, before it is
//     sent. The ID itself is sent only for an ID the customer turned on in the Mind the Dragons
//     app, only when it is a plain ID, and never when it is an email address. NeverSendRealIDs
//     rules it out.
//   - It has no dependencies. It uses only Go's standard library.

package mindthedragons

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// Which Hatchling this is, and its version. It is sent with every request to the ingest service,
// in the header "X-MTD-SDK", so that Mind the Dragons can see which servers run an old version.
// It says nothing about the customer's server. Raise the version with every change to the code.
const (
	sdkName = "hatchling-go"
	// Version is the version of this Hatchling.
	Version = "0.3.0"
)

// How a call ended.
const (
	Success          = "success"
	Pending          = "pending"
	InputRequired    = "input_required"
	InvalidArguments = "invalid_arguments"
	Error            = "error"
	Timeout          = "timeout"
	Cancelled        = "cancelled"
	Unknown          = "unknown"
)

var outcomes = map[string]bool{Success: true, Pending: true, InputRequired: true, InvalidArguments: true, Error: true, Timeout: true, Cancelled: true, Unknown: true}
var failureKinds = map[string]bool{"validation": true, "permission": true, "timeout": true, "rate_limited": true, "upstream_4xx": true, "upstream_5xx": true, "cancelled": true, "internal": true}

// Why an input was not valid. A fixed list. Anything else is sent as "other".
var invalidReasons = map[string]bool{"missing": true, "wrong_type": true, "not_allowed_value": true, "wrong_format": true, "out_of_range": true, "other": true}

// The fields of a call's "_meta" in which AI apps send the ID of the chat a call belongs to.
var chatSources = []string{"openai/session", "com.anthropic/session", "vscode.conversationId", "gen_ai.conversation.id", "sessionId"}

// The name a chat's ID is scrambled under. It is not a name an ID of the customer's can have.
const chatName = "(chat)"

const (
	formatVersion        = 1
	maxQueue             = 1000
	maxBatch             = 200
	pauseAskEvery        = time.Hour
	maxPause             = 32 * 24 * time.Hour
	maxInvalidInputs     = 20
	maxValues            = 20
	settingsFresh        = time.Minute
	remembered           = 30 * 24 * time.Hour
	askBeforeSending     = 3 * time.Second
	askEvery             = 30 * time.Second
	maxRequestCharacters = 200_000
	maxAnswerBytes       = 64 * 1024
	maxOwnIDs            = 3
	maxIDLength          = 512
	maxNames             = 50
	namesAgain           = 24 * time.Hour
	maxRememberedIDs     = 5000
	maxAnswerFact        = 1_000_000_000
	maxReports           = 100
)

var (
	safeName = regexp.MustCompile(`^[A-Za-z0-9_.$-]{1,64}$`)
	safeTool = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
)

// Identity says who a call is for. User and Account are the two IDs every screen knows. Other
// holds up to three IDs of your own naming, such as "project". Each ID is scrambled on this
// server before it is sent.
type Identity struct {
	User    string
	Account string
	// UserCreated is when the user's account was created. Optional. It is never sent. This server
	// works out from it whether the account is less than a day old, and sends only that yes or no.
	UserCreated time.Time
	Other       map[string]string
}

// InvalidInput is one input of a rejected call that was not valid, and why. Reason is one of
// "missing", "wrong_type", "not_allowed_value", "wrong_format", "out_of_range" and "other".
type InvalidInput struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Call is what a server's own code tells a Recorder about one finished tool call.
type Call struct {
	// Tool is the tool's name, and Outcome how the call ended: Success, InvalidArguments, Error and so on.
	Tool    string
	Outcome string
	// FailureKind says more about a call that did not work: "validation", "permission", "timeout",
	// "rate_limited", "upstream_4xx", "upstream_5xx", "cancelled" or "internal". Optional.
	FailureKind string
	// InvalidInputs lists, for a rejected call, which inputs were not valid. A name outside the tool's definition is counted, not sent.
	InvalidInputs []InvalidInput
	// Inputs is what the agent sent, by name. Optional. It stays in memory on this server. A
	// value is sent only for an input the customer turned on in the Mind the Dragons app, after
	// the filter for secrets.
	Inputs map[string]any
	// Identity says who the call is for. Optional.
	Identity *Identity
	// Duration is how long the call took.
	Duration time.Duration
	// Time is when the call happened. Default: now.
	Time time.Time
	// Client is the name the AI app gives for itself, and UserAgent the request's User-Agent header. Optional.
	Client    string
	UserAgent string
}

// callFacts is everything the Hatchling itself works out about a call.
type callFacts struct {
	Call
	vendorClient  string
	serverAddress string
	answer        *answerFacts
	inputBytes    int
	hasInputBytes bool
	errorText     string
	chat          string
	chatSource    string
	switches      bool
	intentText    any
	modelText     any
	likeText      any
}

// answerFacts are facts about what a tool sent back. Never the answer itself.
type answerFacts struct {
	empty    bool
	items    int
	hasItems bool
	bytes    int
}

// Tool is one tool as the server lists it to AI apps, as JSON. The whole object is used for the fingerprint.
type Tool = map[string]any

type knownTool struct {
	definition Tool
	inputs     []string
	inputSet   map[string]bool
	required   []string
	version    string
}

type scrambledID struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type queued struct {
	id              string
	time            time.Time
	facts           callFacts
	known           *knownTool
	invalid         []InvalidInput
	notInDefinition int
	given           map[string]any
	givenOrder      []string
	sent            map[string]bool
	version         string
	identity        [][2]string
	newUser         *bool
	intent          string
	intentText      string
	model           string
	modelName       string
	liked           string
	errorText       string
	chat            string
	chatSource      string
	chatValue       string
	ids             []scrambledID
}

type outgoing struct {
	record     map[string]any
	definition map[string]any
	version    string
}

// Recorder keeps the facts of tool calls in memory and sends them to Mind the Dragons.
// Make one with NewRecorder. Record never panics and never waits on the network.
type Recorder struct {
	key             string
	usable          bool
	address         string
	settingsAddress string
	timeout         time.Duration
	client          *http.Client
	noValues        bool
	noRealIDs       bool
	noAddress       bool
	idSecret        []byte
	now             func() time.Time

	mu           sync.Mutex
	scrambled    map[string]string
	namesSent    map[string]time.Time
	realIDs      map[string]bool
	turnedOn     map[string]map[string]string
	turnedOnAt   time.Time
	heard        bool
	intentOn     bool
	missingOn    bool
	feedbackOn   bool
	modelOn      bool
	likeOn       bool
	errorsOn     bool
	known        bool
	knownAt      time.Time
	askedAt      time.Time
	askFailedAt  time.Time
	tools        map[string]*knownTool
	queue        []*queued
	reports      []*queued
	dropped      int
	reachedAt    string
	pausedUntil  time.Time
	pauseAskedAt time.Time
	// Where the switches are remembered between one start and the next, and what was last written there.
	memoryFile     string
	rememberedWhat rememberedSwitches
	rememberedAt   time.Time

	sending sync.Mutex
	wake    chan struct{}
	started sync.Once
	auto    bool
}

// RecorderOptions are the settings of a Recorder.
type RecorderOptions struct {
	// Key is the key for this server. With no key the recorder does nothing.
	Key string
	// Endpoint is the address records are sent to. Leave it out: the usual address is then used.
	Endpoint string
	// Tools is the server's list of tools, exactly as it gives it to AI apps.
	Tools []Tool
	// IDSecret is a secret of your own that IDs are scrambled with. Optional. Without it the
	// server's key is used, and the scrambled IDs start over when that key is replaced.
	IDSecret string
	// NeverSendValues makes sure no value an agent sends and no error message ever leaves this server.
	NeverSendValues bool
	// NeverSendRealIDs makes sure no ID ever leaves this server unscrambled.
	NeverSendRealIDs bool
	// NeverSendAddress makes sure nothing about where this server is reached is sent.
	NeverSendAddress bool
	// Timeout is how long one try at sending may take. Default 10 seconds.
	Timeout time.Duration
	// HTTPClient replaces the client records are sent with. Optional.
	HTTPClient *http.Client

	now func() time.Time
}

var (
	recordersMu  sync.Mutex
	allRecorders []*Recorder
)

// NewRecorder makes a recorder for a server the one line does not cover. Your own code tells it
// about each tool call with Record. What it records is sent in the background.
func NewRecorder(options RecorderOptions) *Recorder {
	recorder := newRecorder(options)
	recorder.auto = true
	return recorder
}

// defaultEndpoint is where records go when the customer's code gives no address. It is the same for every server.
const defaultEndpoint = "https://ingest.mindthedragons.com"

// endpointParts reads an address. Both cases are written out: a pattern that ignores case takes a
// few other letters for "k" and "s".
var endpointParts = regexp.MustCompile(`\A(?:([Hh][Tt][Tt][Pp][Ss]?)://)?([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*|\[::1\])(:[0-9]{1,5})?(/[A-Za-z0-9._~%/-]*)?\z`)

// toldAboutEndpoint makes the log say only once that an address cannot be used.
var toldAboutEndpoint sync.Once

// cleanEndpoint gives the address to send to, made safe: "https://" is added when it is missing,
// "http://" becomes "https://", and nothing given means the usual address. The key goes out with
// every request, so it never travels unprotected. Only a stand-in on this same computer may be
// reached over "http://".
//
// False for an address that cannot be used: then nothing is sent, and standard error says so once.
// It never repeats what was given, because that could be the key, put in the wrong place. It never
// writes to standard output: over stdio that is the connection to the AI app itself.
func cleanEndpoint(given string) (string, bool) {
	text := strings.TrimSpace(given)
	if text == "" {
		return defaultEndpoint, true
	}
	var parts []string
	if len(text) <= 500 {
		parts = endpointParts.FindStringSubmatch(text)
	}
	here := false
	if parts != nil {
		host := strings.ToLower(parts[2])
		here = host == "localhost" || host == "127.0.0.1" || host == "[::1]"
	}
	if parts == nil || (!here && !strings.Contains(parts[2], ".")) {
		toldAboutEndpoint.Do(func() {
			_, _ = fmt.Fprintln(os.Stderr, `Mind the Dragons: the "endpoint" setting is not a web address, so nothing is sent. Leave it out, or use `+defaultEndpoint)
		})
		return "", false
	}
	scheme, port := "https", parts[3]
	if strings.EqualFold(parts[1], "http") {
		if here {
			scheme = "http"
		} else if port == ":80" {
			// Port 80 is the port of "http://". It means nothing once the address is "https://".
			port = ""
		}
	}
	return scheme + "://" + parts[2] + port + strings.TrimRight(parts[4], "/"), true
}

func newRecorder(options RecorderOptions) *Recorder {
	base, sendable := cleanEndpoint(options.Endpoint)
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	client := options.HTTPClient
	if client == nil {
		// The key and the records go to the address in use and never follow a redirect to another one.
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	secret := options.IDSecret
	if secret == "" {
		secret = options.Key
	}
	now := options.now
	if now == nil {
		now = time.Now
	}
	r := &Recorder{
		key: options.Key,
		// Without a key or a usable address nothing leaves this server.
		usable:          options.Key != "" && sendable,
		address:         base + "/v1/records",
		settingsAddress: base + "/v1/settings",
		timeout:         timeout,
		client:          client,
		noValues:        options.NeverSendValues,
		noRealIDs:       options.NeverSendRealIDs,
		noAddress:       options.NeverSendAddress,
		idSecret:        []byte(secret),
		now:             now,
		scrambled:       map[string]string{},
		namesSent:       map[string]time.Time{},
		realIDs:         map[string]bool{},
		turnedOn:        map[string]map[string]string{},
		tools:           map[string]*knownTool{},
		wake:            make(chan struct{}, 1),
	}
	r.SetTools(options.Tools)
	recordersMu.Lock()
	allRecorders = append(allRecorders, r)
	recordersMu.Unlock()
	return r
}

// SetTools tells the recorder the server's list of tools. Call it again whenever the list changes.
func (r *Recorder) SetTools(tools []Tool) {
	r.setTools(tools, nil)
}

// setTools does the same, with the inputs of each tool in the order its definition lists them, where that is known.
func (r *Recorder) setTools(tools []Tool, orders map[string][]string) {
	defer func() { _ = recover() }()
	known := map[string]*knownTool{}
	for _, definition := range tools {
		name, ok := definition["name"].(string)
		if !ok {
			continue
		}
		tool := &knownTool{definition: definition, inputSet: map[string]bool{}}
		if schema, ok := definition["inputSchema"].(map[string]any); ok {
			if properties, ok := schema["properties"].(map[string]any); ok {
				for input := range properties {
					tool.inputs = append(tool.inputs, input)
					tool.inputSet[input] = true
				}
				// Go keeps no order for the inputs of a definition. They are sent in the order the
				// server's own list has them when that is known, and in alphabetical order otherwise.
				sort.Strings(tool.inputs)
				if order := orders[name]; len(order) == len(tool.inputs) {
					fits := true
					for _, input := range order {
						fits = fits && tool.inputSet[input]
					}
					if fits {
						tool.inputs = append([]string(nil), order...)
					}
				}
			}
			if required, ok := schema["required"].([]any); ok {
				for _, one := range required {
					if text, ok := one.(string); ok {
						tool.required = append(tool.required, text)
					}
				}
			}
		}
		known[name] = tool
	}
	r.mu.Lock()
	r.tools = known
	r.mu.Unlock()
}

// Record adds one call to the list in memory. Fast, and never panics.
func (r *Recorder) Record(call Call) {
	r.record(callFacts{Call: call})
	if r.auto {
		r.sendSoon()
	}
}

// report notes what an agent reported through an added tool: something this server cannot do, a
// problem, or praise. The text goes through the filter for secrets before it is kept, and it is
// sent with the next batch only when the ingest service said moments ago that the customer has
// the switch for that kind of report turned on. "seen" says who sent it, the way a call does.
func (r *Recorder) report(text, kind string, seen callFacts) {
	defer func() { _ = recover() }()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.noValues || len(r.reports) >= maxReports || (kind != "missing" && kind != "problem" && kind != "praise") {
		return
	}
	safe := safeReason(text)
	if safe == "" {
		return
	}
	item := &queued{id: newID(), time: seen.Time, sent: map[string]bool{}, intentText: safe, liked: kind}
	if item.time.IsZero() {
		item.time = r.now()
	}
	item.identity = cleanIdentity(seen.Identity)
	item.newUser = isNewUser(seen.Identity, item.time)
	if chat, ok := cleanChat(seen.chat, seen.chatSource); ok {
		item.chat, item.chatSource = chat, seen.chatSource
	}
	if seen.switches {
		item.model = "none"
		if name, ok := seen.modelText.(string); ok && strings.TrimSpace(name) != "" {
			item.modelName = safeModel(name)
			item.model = "given"
			if item.modelName == "" {
				item.model = "removed"
			}
		}
	}
	seen.Inputs, seen.Identity, seen.chat, seen.modelText = nil, nil, "", nil
	item.facts = seen
	r.reports = append(r.reports, item)
}

// What the switches in the app say, as this copy of the server last knew it. They only look at what is in memory.
func (r *Recorder) listed() switchesOn {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.noValues || !r.knows() {
		return switchesOn{}
	}
	return switchesOn{intent: r.intentOn, model: r.modelOn, like: r.likeOn, missing: r.missingOn, feedback: r.feedbackOn}
}

// knownOff says whether this copy of the server knows that the switch a report belongs to is off.
func (r *Recorder) knownOff(told *report) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.knows() {
		return false
	}
	if told.kind == "missing" {
		return !r.missingOn
	}
	return !r.feedbackOn
}

// refreshIsDue says whether refresh would ask now. It only looks at what is in memory.
func (r *Recorder) refreshIsDue() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	return r.usable && (!r.heard || now.Sub(r.turnedOnAt) >= askEvery) && (r.askedAt.IsZero() || now.Sub(r.askedAt) >= askEvery)
}

// refresh asks the ingest service what is turned on, unless it said so or was asked a short while ago.
func (r *Recorder) refresh() {
	defer func() { _ = recover() }()
	if !r.refreshIsDue() {
		return
	}
	r.mu.Lock()
	r.askedAt = r.now()
	r.mu.Unlock()
	r.ask(r.timeout)
}

// Dropped says how many records were given up on since the start.
func (r *Recorder) Dropped() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// Paused says whether the service has paused this server: its plan takes no more records for now.
func (r *Recorder) Paused() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now().Before(r.pausedUntil)
}

// lost counts a call that could not be looked at because too much was waiting.
func (r *Recorder) lost() {
	r.mu.Lock()
	r.dropped++
	r.mu.Unlock()
}

// restrict is for a second server that is given to the one line with the same key: what either one
// says is never sent is never sent for both, from now on. Nothing is ever allowed again here.
func (r *Recorder) restrict(noValues, noRealIDs, noAddress bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.noValues = r.noValues || noValues
	r.noRealIDs = r.noRealIDs || noRealIDs
	r.noAddress = r.noAddress || noAddress
	if r.noAddress {
		r.reachedAt = ""
	}
}

func (r *Recorder) settingsAreFresh() bool {
	return r.heard && r.now().Sub(r.turnedOnAt) <= settingsFresh
}

// knows says whether this copy knows which settings are on, and came to know it in the last 30 days.
func (r *Recorder) knows() bool {
	return r.known && r.now().Sub(r.knownAt) <= remembered
}

func (r *Recorder) record(call callFacts) {
	defer func() {
		if recover() != nil {
			r.mu.Lock()
			r.dropped++
			r.mu.Unlock()
		}
	}()
	r.mu.Lock()
	defer r.mu.Unlock()
	if call.serverAddress != "" && !r.noAddress {
		if address := publicAddress(call.serverAddress); address != "" {
			r.reachedAt = address
		}
	}
	if len(r.queue) >= maxQueue {
		r.dropped++
		return
	}
	// A tool's name is sent as it is. Text that is not a plain name could be something an agent
	// wrote, so such a call is not recorded at all.
	if !safeTool.MatchString(call.Tool) || !outcomes[call.Outcome] {
		return
	}
	known := r.tools[call.Tool]
	item := &queued{id: newID(), time: call.Time, known: known, sent: map[string]bool{}}
	if item.time.IsZero() {
		item.time = r.now()
	}
	for _, one := range call.InvalidInputs {
		// Only a name that the tool's own definition contains is kept. Anything else could be text an agent wrote.
		allowed := known != nil && known.inputSet[one.Name] && safeName.MatchString(one.Name)
		if !allowed || len(item.invalid) >= maxInvalidInputs {
			item.notInDefinition++
			continue
		}
		reason := one.Reason
		if !invalidReasons[reason] {
			reason = "other"
		}
		item.invalid = append(item.invalid, InvalidInput{Name: one.Name, Reason: reason})
	}
	if !failureKinds[call.FailureKind] {
		call.FailureKind = ""
	}
	// The call's inputs are not kept with the facts. Only the small copy made by keepInputs is.
	item.given, item.givenOrder = r.keepInputs(call.Tool, call.Inputs, known)
	item.identity = cleanIdentity(call.Identity)
	item.newUser = isNewUser(call.Identity, item.time)
	if text, ok := cleanChat(call.chat, call.chatSource); ok {
		item.chat, item.chatSource = text, call.chatSource
	}
	// The message of a call that did not work is kept only after the filter for secrets, and not
	// at all once this copy knows that "error messages" is off, which it is unless the customer turned it on.
	if !r.noValues && strings.TrimSpace(call.errorText) != "" && (r.errorsOn || !r.knows()) {
		item.errorText = safeReason(call.errorText)
	}
	// What the switches in the app add. Each is kept only when the customer's code allows them.
	if call.switches && !r.noValues {
		item.intent = "none"
		if text, ok := call.intentText.(string); ok && strings.TrimSpace(text) != "" {
			item.intentText = safeReason(text)
			item.intent = "given"
			if item.intentText == "" {
				item.intent = "removed"
			}
		}
		item.model = "none"
		if text, ok := call.modelText.(string); ok && strings.TrimSpace(text) != "" {
			item.modelName = safeModel(text)
			item.model = "given"
			if item.modelName == "" {
				item.model = "removed"
			}
		}
		item.liked = likeAnswer(call.likeText)
	}
	call.Inputs, call.Identity, call.errorText, call.chat = nil, nil, "", ""
	call.intentText, call.modelText, call.likeText = nil, nil, nil
	item.facts = call
	r.queue = append(r.queue, item)
}

// keepInputs keeps a small copy of what the agent sent, in memory, until the batch has gone out.
// Only inputs that the tool's own definition contains are kept, only text, numbers and true or
// false, a few of them, and a long text is cut. Nothing is kept when the customer's code rules
// values out, when the tool's definition is not known, or when the service said moments ago
// that nothing is on for this tool.
func (r *Recorder) keepInputs(tool string, given map[string]any, known *knownTool) (map[string]any, []string) {
	if r.noValues || known == nil || len(given) == 0 {
		return nil, nil
	}
	if _, on := r.turnedOn[tool]; r.settingsAreFresh() && !on {
		return nil, nil
	}
	names := make([]string, 0, len(given))
	for name := range given {
		names = append(names, name)
	}
	sort.Strings(names)
	kept := map[string]any{}
	var order []string
	for _, name := range names {
		if len(kept) >= maxValues {
			break
		}
		if !known.inputSet[name] || !safeName.MatchString(name) {
			continue
		}
		switch value := given[name].(type) {
		case string:
			if runes := []rune(value); len(runes) > 2*maxLookedAt {
				value = string(runes[:2*maxLookedAt])
			}
			kept[name] = value
		case bool, float64, float32, int, int64, int32, json.Number:
			kept[name] = value
		default:
			continue
		}
		order = append(order, name)
	}
	if len(kept) == 0 {
		return nil, nil
	}
	return kept, order
}

// valueText writes a kept value as text, the way JSON writes it.
func valueText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case json.Number:
		return v.String()
	case float64:
		return numberText(v)
	case float32:
		return numberText(float64(v))
	default:
		return fmt.Sprint(v)
	}
}

// numberText writes a number the way JSON does in every language: 1.0 is "1".
func numberText(value float64) string {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "null"
	}
	if value == math.Trunc(value) && math.Abs(value) < 1e21 {
		return strconv.FormatFloat(value, 'f', -1, 64)
	}
	if abs := math.Abs(value); abs >= 1e-6 && abs < 1e21 {
		return strconv.FormatFloat(value, 'f', -1, 64)
	}
	text := strconv.FormatFloat(value, 'e', -1, 64)
	mantissa, exponent, _ := strings.Cut(text, "e")
	sign := exponent[:1]
	return mantissa + "e" + sign + strings.TrimLeft(exponent[1:], "0")
}

// likeAnswer reads an agent's answer to the like question. Only a 1 or a 0 counts. What the agent wrote is never sent.
func likeAnswer(given any) string {
	switch v := given.(type) {
	case string:
		if len(v) <= 8 {
			switch strings.TrimSpace(v) {
			case "1":
				return "yes"
			case "0":
				return "no"
			}
		}
	case bool:
		if v {
			return "yes"
		}
		return "no"
	case float64:
		if v == 1 {
			return "yes"
		}
		if v == 0 {
			return "no"
		}
	case json.Number:
		if v.String() == "1" {
			return "yes"
		}
		if v.String() == "0" {
			return "no"
		}
	}
	return "none"
}

// utf16Length is how long a text is the way JavaScript counts it, so that limits agree across languages.
func utf16Length(text string) int {
	return len(utf16.Encode([]rune(text)))
}

// cleanChat reads the ID of a call's chat: text of 512 characters at most, from one of the known fields.
func cleanChat(chat, source string) (string, bool) {
	if chat == "" || utf16Length(chat) > 2*maxIDLength {
		return "", false
	}
	known := false
	for _, one := range chatSources {
		known = known || one == source
	}
	text := strings.TrimSpace(chat)
	return text, known && text != "" && utf16Length(text) <= maxIDLength
}

// cleanIdentity reads who a call is for from what the customer's code gave: "user" and
// "account" first, then up to three IDs of the customer's own naming. A name that says it holds
// something private, such as "email" or "token", is left out, and so is an empty or very long
// ID, and any text that is written as a date.
func cleanIdentity(given *Identity) [][2]string {
	if given == nil {
		return nil
	}
	var out [][2]string
	take := func(name, raw string) bool {
		if utf16Length(raw) > 2*maxIDLength || !idNamePattern.MatchString(name) || privateName(name) || saysWhenCreated(name) {
			return false
		}
		id := strings.TrimSpace(raw)
		if id == "" || utf16Length(id) > maxIDLength || looksLikeDate(id) {
			return false
		}
		out = append(out, [2]string{name, id})
		return true
	}
	take("user", given.User)
	take("account", given.Account)
	names := make([]string, 0, len(given.Other))
	for name := range given.Other {
		names = append(names, name)
	}
	sort.Strings(names)
	own := 0
	for _, name := range names {
		if own >= maxOwnIDs {
			break
		}
		if name != "user" && name != "account" && take(name, given.Other[name]) {
			own++
		}
	}
	return out
}

var (
	isoTime  = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})[Tt ](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d{1,9}))?)? ?([Zz]|[+-]\d{2}(?::?\d{2})?)?$`)
	dateOnly = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	httpTime = regexp.MustCompile(`^[A-Za-z]{3}, \d{1,2} [A-Za-z]{3} \d{4} \d{2}:\d{2}:\d{2} (GMT|UTC|[+-]\d{4})$`)
)

// looksLikeDate says whether a text is written as a date, with or without a time of day. A date is not an ID.
func looksLikeDate(text string) bool {
	trimmed := strings.TrimSpace(text)
	return utf16Length(trimmed) <= 40 && (dateOnly.MatchString(trimmed) || isoTime.MatchString(trimmed) || httpTime.MatchString(trimmed))
}

// isNewUser says whether the user of a call is new: their account was created less than a day
// before the call. Only the yes or no is sent, never the date. Nil means it is not known.
func isNewUser(given *Identity, callAt time.Time) *bool {
	if given == nil || given.UserCreated.IsZero() {
		return nil
	}
	age := callAt.Sub(given.UserCreated)
	// Two clocks never agree exactly. An account created a few minutes in the future is still believed.
	if age < -5*time.Minute {
		return nil
	}
	isNew := age < 24*time.Hour
	return &isNew
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func iso(moment time.Time) string {
	return moment.UTC().Format("2006-01-02T15:04:05.000Z")
}

// stableJSON writes a value as JSON with the keys of every object in alphabetical order, so the
// same definition always gives the same text, in every language.
func stableJSON(out *strings.Builder, value any) {
	switch v := value.(type) {
	case nil:
		out.WriteString("null")
	case string:
		quote(out, v)
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case float64:
		out.WriteString(numberText(v))
	case json.Number:
		if f, err := v.Float64(); err == nil {
			out.WriteString(numberText(f))
		} else {
			out.WriteString("null")
		}
	case int:
		out.WriteString(strconv.Itoa(v))
	case int64:
		out.WriteString(strconv.FormatInt(v, 10))
	case []any:
		out.WriteString("[")
		for at, item := range v {
			if at > 0 {
				out.WriteString(",")
			}
			stableJSON(out, item)
		}
		out.WriteString("]")
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		// In the order JavaScript sorts text: by UTF-16 code unit.
		sort.Slice(keys, func(a, b int) bool { return lessUTF16(keys[a], keys[b]) })
		out.WriteString("{")
		for at, key := range keys {
			if at > 0 {
				out.WriteString(",")
			}
			quote(out, key)
			out.WriteString(":")
			stableJSON(out, v[key])
		}
		out.WriteString("}")
	default:
		// Anything else is written by Go and read back as plain JSON.
		text, err := json.Marshal(v)
		var plain any
		if err != nil || json.Unmarshal(text, &plain) != nil {
			out.WriteString("null")
			return
		}
		stableJSON(out, plain)
	}
}

func lessUTF16(a, b string) bool {
	x, y := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for at := 0; at < len(x) && at < len(y); at++ {
		if x[at] != y[at] {
			return x[at] < y[at]
		}
	}
	return len(x) < len(y)
}

// quote writes text the way JSON.stringify does.
func quote(out *strings.Builder, text string) {
	out.WriteByte('"')
	for _, r := range text {
		switch r {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(out, `\u%04x`, r)
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
}

// toolVersion is a fingerprint of one tool definition: the first 16 hex characters of its SHA-256.
func toolVersion(definition Tool) string {
	var text strings.Builder
	stableJSON(&text, map[string]any(definition))
	sum := sha256.Sum256([]byte(text.String()))
	return hex.EncodeToString(sum[:8])
}

// scramble scrambles one ID: a keyed fingerprint (HMAC-SHA-256) of the ID and its name, cut to
// 32 hex characters. The same ID always gives the same text, and the text cannot be turned back
// into the ID without the secret.
func (r *Recorder) scramble(name, id string) string {
	what := name + "\x00" + id
	if known, ok := r.scrambled[what]; ok {
		return known
	}
	mac := hmac.New(sha256.New, r.idSecret)
	mac.Write([]byte("mindthedragons-id-v1\x00" + what))
	text := hex.EncodeToString(mac.Sum(nil)[:16])
	if len(r.scrambled) >= maxRememberedIDs {
		r.scrambled = map[string]string{}
	}
	r.scrambled[what] = text
	return text
}

// valuesOf gives the values of one call that may be sent now and have not been sent yet: an
// input the customer turned on for every call, or one turned on for rejected calls when this
// call was rejected because of it. Nothing is sent on what the service said a while ago. Each
// value goes through the filter for secrets.
func (r *Recorder) valuesOf(item *queued) []map[string]any {
	var out []map[string]any
	if r.noValues || len(item.given) == 0 || !r.settingsAreFresh() {
		return out
	}
	modes := r.turnedOn[item.facts.Tool]
	if len(modes) == 0 {
		return out
	}
	for _, name := range item.givenOrder {
		if item.sent[name] {
			continue
		}
		reason := ""
		for _, one := range item.invalid {
			if one.Name == name {
				reason = one.Reason
			}
		}
		// "other" means the input was only mentioned in the server's message. That is enough to
		// count the call against the input, and not enough to send its value as the rejected one.
		rejected := reason != "" && reason != "other"
		if mode := modes[name]; mode != "all" && !(mode == "rejected" && rejected) {
			continue
		}
		item.sent[name] = true
		if value := safeValue(name, valueText(item.given[name])); value != "" {
			one := map[string]any{"name": name, "value": value}
			if rejected {
				one["rejected"] = true
			}
			out = append(out, one)
		}
	}
	return out
}

func definitionOf(item *queued) (map[string]any, string) {
	if item.known == nil || item.version == "" {
		return nil, ""
	}
	inputs, required := []string{}, []string{}
	for _, name := range item.known.inputs {
		if safeName.MatchString(name) {
			inputs = append(inputs, name)
		}
	}
	for _, name := range item.known.required {
		if safeName.MatchString(name) {
			required = append(required, name)
		}
	}
	return map[string]any{"v": formatVersion, "type": "tool_definition", "id": "def-" + item.version, "time": iso(item.time), "tool": item.facts.Tool, "tool_version": item.version, "inputs": inputs, "required": required}, item.version
}

func valuesRecord(item *queued, prefix string, values []map[string]any) outgoing {
	record := map[string]any{"v": formatVersion, "type": "tool_values", "id": prefix + "-" + item.id, "time": iso(item.time), "tool": item.facts.Tool, "call_id": item.id, "values": values}
	if item.version != "" {
		record["tool_version"] = item.version
	}
	definition, version := definitionOf(item)
	return outgoing{record: record, definition: definition, version: version}
}

// namesOf gives the real IDs of a batch that may be sent now: for an ID the customer turned on in
// the app, when the service said so moments ago, when it is a plain ID, and when it was not sent
// in the last day. Each goes next to its scrambled form.
func (r *Recorder) namesOf(batch []*queued) []map[string]any {
	var out []map[string]any
	if r.noRealIDs || len(r.realIDs) == 0 || !r.settingsAreFresh() {
		return out
	}
	taken := map[string]bool{}
	for _, item := range batch {
		for at, one := range item.identity {
			if at >= len(item.ids) || !r.realIDs[one[0]] || !plainID(one[1]) {
				continue
			}
			what := one[0] + "\x00" + item.ids[at].Value
			if sentAt, ok := r.namesSent[what]; taken[what] || (ok && r.now().Sub(sentAt) < namesAgain) {
				continue
			}
			taken[what] = true
			out = append(out, map[string]any{"name": one[0], "value": item.ids[at].Value, "real": one[1]})
		}
	}
	return out
}

func (r *Recorder) namesRecords(names []map[string]any) []outgoing {
	var out []outgoing
	for at := 0; at < len(names); at += maxNames {
		end := min(at+maxNames, len(names))
		out = append(out, outgoing{record: map[string]any{"v": formatVersion, "type": "identity_names", "id": "idn-" + newID(), "time": iso(r.now()), "names": names[at:end]}})
	}
	return out
}

// rememberNames notes which real IDs were sent. A real ID whose name the service no longer lists was not kept, so it is not noted.
func (r *Recorder) rememberNames(names []map[string]any) {
	if len(r.namesSent)+len(names) > maxRememberedIDs {
		r.namesSent = map[string]time.Time{}
	}
	for _, one := range names {
		if name, _ := one["name"].(string); r.realIDs[name] && r.settingsAreFresh() {
			r.namesSent[name+"\x00"+one["value"].(string)] = r.now()
		}
	}
}

// takeSettings reads what is turned on from an answer of the ingest service. An answer without that part changes nothing.
func (r *Recorder) takeSettings(answer map[string]any) {
	settings, ok := answer["settings"].(map[string]any)
	if !ok {
		return
	}
	listed, hasValues := settings["values"].(map[string]any)
	real, hasReal := settings["real_ids"].([]any)
	if !hasValues && !hasReal {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// The answer says what is on. Whatever it does not list is off: values and real IDs alike.
	r.realIDs = map[string]bool{}
	for _, one := range real {
		if name, ok := one.(string); ok && idNamePattern.MatchString(name) {
			r.realIDs[name] = true
		}
	}
	r.turnedOn = map[string]map[string]string{}
	for tool, inputs := range listed {
		modes := map[string]string{}
		if given, ok := inputs.(map[string]any); ok {
			for input, mode := range given {
				if mode == "all" || mode == "rejected" {
					modes[input] = mode.(string)
				}
			}
		}
		r.turnedOn[tool] = modes
	}
	r.intentOn = settings["intent"] == true
	r.missingOn = settings["missing"] == true
	r.feedbackOn = settings["feedback"] == true
	r.modelOn = settings["model"] == true
	r.likeOn = settings["like"] == true
	// A word and not a yes or no: only the word this code knows turns it on.
	r.errorsOn = settings["errors"] == "message"
	// A moment the service names, never one further away than a little over a month: an answer
	// that is wrong cannot silence a server for good.
	now := r.now()
	wasPaused := now.Before(r.pausedUntil)
	r.pausedUntil = time.Time{}
	if text, ok := settings["pause_until"].(string); ok {
		if pause, err := time.Parse(time.RFC3339, text); err == nil {
			if latest := now.Add(maxPause); pause.After(latest) {
				pause = latest
			}
			r.pausedUntil = pause
		}
	}
	if now.Before(r.pausedUntil) && !wasPaused {
		r.pauseAskedAt = now
	}
	r.turnedOnAt = now
	r.heard = true
	r.known = true
	r.knownAt = now
}

// forget is for when the service says the server's key is not valid. Nothing a switch adds is listed any more.
func (r *Recorder) forget() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errorsOn, r.intentOn, r.modelOn, r.likeOn, r.missingOn, r.feedbackOn = false, false, false, false, false, false
	r.known = true
	r.knownAt = r.now()
}

func (r *Recorder) send(ctx context.Context, method, address string, body []byte) (int, map[string]any, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+r.key)
	request.Header.Set("X-MTD-SDK", sdkName+"/"+Version)
	request.Header.Set("User-Agent", sdkName+"/"+Version)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
		r.mu.Lock()
		reached := r.reachedAt
		r.mu.Unlock()
		if reached != "" {
			request.Header.Set("X-MTD-Address", reached)
		}
	}
	response, err := r.client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	// The answer is a few lines. One that is large is not used.
	text, err := io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes+1))
	var answer map[string]any
	if err == nil && len(text) <= maxAnswerBytes {
		_ = json.Unmarshal(text, &answer)
	}
	return response.StatusCode, answer, nil
}

// ask asks the service once what is turned on. It never panics, and it notes when it got no usable answer.
func (r *Recorder) ask(within time.Duration) {
	r.mu.Lock()
	before := r.turnedOnAt
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	status, settings, err := r.send(ctx, http.MethodGet, r.settingsAddress, nil)
	if err == nil && status >= 200 && status < 300 && settings != nil {
		r.takeSettings(map[string]any{"settings": settings})
		r.remember()
	} else if err == nil && (status == 401 || status == 403) {
		// The key is not valid any more, for example because the server was removed in the app.
		r.forget()
		r.remember()
	}
	r.mu.Lock()
	if r.turnedOnAt.Equal(before) {
		r.askFailedAt = r.now()
	}
	r.mu.Unlock()
}

// postOnce sends one request. Two tries: the second covers a service that was still starting.
func (r *Recorder) postOnce(records []map[string]any) bool {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(map[string]any{"records": records}) != nil {
		return false
	}
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		status, answer, err := r.send(ctx, http.MethodPost, r.address, body.Bytes())
		cancel()
		if err != nil {
			continue
		}
		if status >= 200 && status < 300 {
			if answer != nil {
				r.takeSettings(answer)
				r.remember()
			}
			return true
		}
		// A refusal such as a wrong key will not change on a second try.
		if status < 500 && status != 429 {
			return false
		}
	}
	return false
}

// post sends records in requests that stay under the ingest service's limits. Every request
// starts with the tool definitions its records need, because the service checks input names
// against them. Each record keeps its id, so a request that arrives twice is counted once.
func (r *Recorder) post(out []outgoing) bool {
	var records []map[string]any
	definitions := map[string]bool{}
	size := 0
	for _, one := range out {
		text, _ := json.Marshal(one.record)
		added := len(text)
		needed := one.definition != nil && !definitions[one.version]
		if needed {
			definition, _ := json.Marshal(one.definition)
			added += len(definition)
		}
		if len(records) > 0 && (len(records) >= maxBatch || size+added > maxRequestCharacters) {
			if !r.postOnce(records) {
				return false
			}
			records, definitions, size = nil, map[string]bool{}, 0
			needed = one.definition != nil
		}
		if needed {
			definitions[one.version] = true
			records = append(records, one.definition)
		}
		records = append(records, one.record)
		size += added
	}
	return len(records) == 0 || r.postOnce(records)
}

// sendSoon has the list sent on the recorder's own goroutine. Fast, and never blocks.
func (r *Recorder) sendSoon() {
	r.started.Do(func() {
		go func() {
			for range r.wake {
				r.Flush()
			}
		}()
	})
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Flush sends what is in the list and waits until that is done. A server does not need it: what
// is recorded is sent in the background. Use it where the platform stops all work once an
// answer is out, or before the program ends. It never panics.
func (r *Recorder) Flush() {
	defer func() { _ = recover() }()
	r.sending.Lock()
	defer r.sending.Unlock()
	r.flush()
}

func (r *Recorder) flush() {
	r.mu.Lock()
	batch := r.queue
	r.queue = nil
	told := r.reports
	r.reports = nil
	paused := r.now().Before(r.pausedUntil)
	askPause := paused && (r.pauseAskedAt.IsZero() || r.now().Sub(r.pauseAskedAt) >= pauseAskEvery)
	if askPause {
		r.pauseAskedAt = r.now()
	}
	r.mu.Unlock()
	if (len(batch) == 0 && len(told) == 0) || !r.usable {
		return
	}
	// Paused by the service: nothing is sent.
	if paused {
		if askPause {
			r.ask(min(r.timeout, askBeforeSending))
		}
		if r.Paused() {
			return
		}
	}
	// What a switch in the app adds is sent only when the service said moments ago that the
	// customer has it turned on. This runs after the answer has gone out, so asking first makes
	// nothing wait. It is not asked again when a question got no usable answer a short while ago.
	r.mu.Lock()
	wanted := len(told) > 0
	for _, item := range batch {
		wanted = wanted || item.intent != "" || (r.errorsOn && item.errorText != "")
	}
	ask := wanted && !r.settingsAreFresh() && (r.askFailedAt.IsZero() || r.now().Sub(r.askFailedAt) >= askEvery)
	if ask {
		r.askedAt = r.now()
	}
	r.mu.Unlock()
	if ask {
		r.ask(min(r.timeout, askBeforeSending))
	}

	r.mu.Lock()
	fresh := r.settingsAreFresh() && !r.noValues
	withIntent, withModel, withLike, withErrors := r.intentOn && fresh, r.modelOn && fresh, r.likeOn && fresh, r.errorsOn && fresh
	var out []outgoing
	for _, item := range batch {
		// The definition of each tool goes along with every request that has a record about it.
		if item.known != nil {
			if item.known.version == "" {
				item.known.version = toolVersion(item.known.definition)
			}
			item.version = item.known.version
		}
		for _, one := range item.identity {
			item.ids = append(item.ids, scrambledID{Name: one[0], Value: r.scramble(one[0], one[1])})
		}
		if item.chat != "" {
			item.chatValue = r.scramble(chatName, item.chat)
		}
		facts := item.facts
		record := map[string]any{"v": formatVersion, "type": "tool_call", "id": item.id, "time": iso(item.time), "tool": facts.Tool, "outcome": facts.Outcome}
		if item.version != "" {
			record["tool_version"] = item.version
		}
		if facts.FailureKind != "" {
			record["failure_kind"] = facts.FailureKind
		}
		if len(item.invalid) > 0 {
			record["invalid_inputs"] = item.invalid
		}
		if item.notInDefinition > 0 {
			record["invalid_inputs_not_in_definition"] = item.notInDefinition
		}
		if facts.Duration > 0 || !facts.Time.IsZero() {
			record["duration_ms"] = max(0, int64(math.Floor(float64(facts.Duration)/float64(time.Millisecond)+0.5)))
		}
		// What a successful call sent back: only whether it was empty, how many items, and its size.
		if facts.Outcome == Success && facts.answer != nil {
			record["answer_empty"] = facts.answer.empty
			record["answer_bytes"] = min(facts.answer.bytes, maxAnswerFact)
			if facts.answer.hasItems {
				record["answer_items"] = min(facts.answer.items, maxAnswerFact)
			}
		}
		// The size of what the agent sent. Never what it sent.
		if facts.hasInputBytes {
			record["input_bytes"] = min(facts.inputBytes, maxAnswerFact)
		}
		if client := strings.TrimSpace(headerText(facts.Client)); client != "" {
			record["client"] = cut(client, 100)
		}
		if text := headerText(facts.UserAgent); text != "" {
			record["user_agent"] = text
		}
		if text := headerText(facts.vendorClient); text != "" {
			record["vendor_client"] = text
		}
		if len(item.ids) > 0 {
			record["identity"] = item.ids
			// "New" is said about the user, so it goes out only with the user's scrambled ID.
			if item.newUser != nil && item.ids[0].Name == "user" {
				record["new_user"] = *item.newUser
			}
		}
		// Which chat the call belongs to, when the AI app says so: the scrambled ID and the field it came in.
		if item.chat != "" && item.chatValue != "" {
			record["chat"] = item.chatValue
			record["chat_source"] = item.chatSource
		}
		if withIntent && item.intent != "" {
			record["intent"] = item.intent
			if item.intent == "given" {
				record["intent_text"] = item.intentText
			}
		}
		if withModel && item.model != "" {
			record["model"] = item.model
			if item.model == "given" {
				record["model_name"] = item.modelName
			}
		}
		if withLike && item.liked != "" {
			record["liked"] = item.liked
		}
		// With "error messages" on: the message a call that did not work answered with, after the filter for secrets.
		if withErrors && item.errorText != "" && facts.Outcome != Success {
			record["error_text"] = item.errorText
		}
		definition, version := definitionOf(item)
		out = append(out, outgoing{record: record, definition: definition, version: version})
		if values := r.valuesOf(item); len(values) > 0 {
			out = append(out, valuesRecord(item, "val", values))
		}
	}
	// What agents reported through an added tool, when the service said moments ago that the
	// customer has the switch for that kind of report turned on. Otherwise it is thrown away here.
	if fresh {
		for _, one := range told {
			kind := one.liked
			if (kind == "missing" && !r.missingOn) || (kind != "missing" && !r.feedbackOn) {
				continue
			}
			for _, id := range one.identity {
				one.ids = append(one.ids, scrambledID{Name: id[0], Value: r.scramble(id[0], id[1])})
			}
			record := map[string]any{"v": formatVersion, "type": "agent_report", "id": one.id, "time": iso(one.time), "kind": kind, "text": one.intentText}
			// Who sent it, as on a call: the AI app, the scrambled IDs, the chat and the model's name.
			if client := strings.TrimSpace(headerText(one.facts.Client)); client != "" {
				record["client"] = cut(client, 100)
			}
			if text := headerText(one.facts.UserAgent); text != "" {
				record["user_agent"] = text
			}
			if text := headerText(one.facts.vendorClient); text != "" {
				record["vendor_client"] = text
			}
			if len(one.ids) > 0 {
				record["identity"] = one.ids
				if one.newUser != nil && one.ids[0].Name == "user" {
					record["new_user"] = *one.newUser
				}
			}
			if one.chat != "" {
				record["chat"] = r.scramble(chatName, one.chat)
				record["chat_source"] = one.chatSource
			}
			if withModel && one.model != "" {
				record["model"] = one.model
				if one.model == "given" {
					record["model_name"] = one.modelName
				}
			}
			out = append(out, outgoing{record: record})
		}
	}
	// Real IDs the customer turned on, when the service said so moments ago.
	names := r.namesOf(batch)
	out = append(out, r.namesRecords(names)...)
	r.mu.Unlock()

	if !r.post(out) {
		// We give up on this batch. We do not promise that every record arrives.
		r.mu.Lock()
		r.dropped += len(batch)
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rememberNames(names)
	// The answer may have said that the server is paused. Then nothing more is sent.
	if r.now().Before(r.pausedUntil) {
		return
	}
	// The answer just said what is turned on. A value that was not sent with its call, because
	// this copy had not heard yet or had heard too long ago, is sent now. So a server never has
	// to ask first, and nothing is sent on a guess.
	var late []outgoing
	for _, item := range batch {
		if values := r.valuesOf(item); len(values) > 0 {
			late = append(late, valuesRecord(item, "va2", values))
		}
	}
	lateNames := r.namesOf(batch)
	late = append(late, r.namesRecords(lateNames)...)
	if len(late) == 0 {
		return
	}
	r.mu.Unlock()
	sent := r.post(late)
	r.mu.Lock()
	if sent {
		r.rememberNames(lateNames)
	}
}

var notPrintable = regexp.MustCompile(`[^\x20-\x7E]`)

// headerText keeps a header value to plain printable characters and 200 characters at most.
func headerText(value string) string {
	return cut(notPrintable.ReplaceAllString(value, ""), 200)
}

func cut(text string, most int) string {
	if len(text) > most {
		return text[:most]
	}
	return text
}

// Flush sends what every recorder and every tracked server has noted, and waits until that is
// done or the context ends. A server does not need it. Use it where the platform stops all work
// once an answer is out, or before the program ends.
func Flush(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A problem in our code must never reach the customer's server.
		defer func() { _ = recover() }()
		drainWork()
		recordersMu.Lock()
		recorders := append([]*Recorder(nil), allRecorders...)
		recordersMu.Unlock()
		for _, recorder := range recorders {
			recorder.Flush()
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Package mindthedragons is the Mind the Dragons Hatchling for Go. It shows the owner of an MCP
// server how AI apps use its tools.
//
//	handler := mindthedragons.Track(mcpHandler, mindthedragons.Options{
//		Key:      os.Getenv("MINDTHEDRAGONS_KEY"),
//		Endpoint: "...",
//	})
//
// Track is the one-line install: it wraps the HTTP handler of an MCP server. NewRecorder is the
// plain function for servers the one line does not cover. Flush waits until everything is sent.
//
// Rules this package keeps:
//   - It adds no waiting to the server's answer. While a call is under way it only keeps a copy
//     of what goes by. Everything else happens afterwards, on a goroutine of its own: reading the
//     request and the answer, working out the facts, and sending them.
//   - It never changes the request, the answer, or a panic of the server.
//   - It reads inputs and outputs only in memory, on the customer's server, to work out facts:
//     which tool, whether the call was rejected, and which input was not valid. Only those facts
//     are sent. By default no value is sent. What a tool sends back is never sent.
//   - Who a call is for is optional. The customer's code says it, with the Identify setting. Each
//     ID is scrambled on the customer's server before it is sent.
//   - A problem in this package must never reach the customer's server. Every step is guarded.
package mindthedragons

import (
	"bytes"
	"container/list"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// A request larger than this is not recorded. An answer is read up to this size.
	maxRequestBytes  = 256 * 1024
	maxWatchedAnswer = 2 * 1024 * 1024
	// The customer's Identify may take this long. After that the call is recorded without IDs.
	identifyWithin = 2 * time.Second
	// At most this many pieces of work wait for the Hatchling's goroutine. Past that, new ones are dropped.
	maxWaitingWork = 2000
	// How many connections' AI app names are remembered.
	maxRememberedApps = 2000
)

// Options are the settings of the one line. They are the same for every kind of server.
type Options struct {
	// Key is the key for this server. With no key the Hatchling does nothing.
	Key string
	// Endpoint is the address records are sent to. With no address the Hatchling does nothing.
	Endpoint string
	// Tools is the server's list of tools, as it gives it to AI apps. Optional: without it the
	// tools are read from the server's own answers to "tools/list".
	Tools []Tool
	// Path says which requests are looked at: only those to this path. Default: paths that end
	// in "/mcp", and requests that carry MCP headers.
	Path string
	// Identify says who a call is for. Optional, and recommended. It is given the request as the
	// wrapped handler got it and runs after the answer has gone out, so it adds no waiting. Each
	// ID is scrambled on this server before it is sent. If it panics, or takes longer than two
	// seconds, the call is recorded without IDs.
	Identify func(request *http.Request) *Identity
	// IDSecret is a secret of your own that IDs are scrambled with. Optional. Without it the
	// server's key is used, and the scrambled IDs start over when that key is replaced.
	IDSecret string
	// StillWorking is for a server with long jobs that has its own way of answering "still
	// working". It is given a tool's answer as MCP writes it, and says whether the job is not
	// finished yet. Not needed for servers that use MCP's own tasks.
	StillWorking func(answer map[string]any, tool string) bool
	// NeverSendValues makes sure no value an agent sends and no error message ever leaves this
	// server, whatever is turned on in the Mind the Dragons app.
	NeverSendValues bool
	// NeverSendRealIDs makes sure no ID ever leaves this server unscrambled.
	NeverSendRealIDs bool
	// NeverSendAddress makes sure nothing about where this server is reached is sent.
	NeverSendAddress bool
	// Timeout is how long one try at sending may take. Default 10 seconds. Sending happens after
	// the answer has gone out.
	Timeout time.Duration
	// HTTPClient replaces the client records are sent with. Optional.
	HTTPClient *http.Client
}

// ---- The Hatchling's own goroutine ----

var (
	work        = make(chan func(), maxWaitingWork)
	workStarted sync.Once
	workWaiting sync.WaitGroup
)

// later hands a piece of work to the Hatchling's goroutine. Fast, and never blocks: when too much waits, the work is dropped.
func later(job func()) {
	workStarted.Do(func() {
		go func() {
			for job := range work {
				func() {
					defer workWaiting.Done()
					// A problem in our code must never reach the customer's server.
					defer func() { _ = recover() }()
					job()
				}()
			}
		}()
	})
	workWaiting.Add(1)
	select {
	case work <- job:
	default:
		workWaiting.Done()
	}
}

// drainWork waits until the work that waits is done.
func drainWork() {
	workWaiting.Wait()
}

// ---- The one line ----

var (
	trackedMu sync.Mutex
	tracked   = map[string]*Recorder{}
)

func recorderFor(options Options) *Recorder {
	trackedMu.Lock()
	defer trackedMu.Unlock()
	id := options.Endpoint + "\n" + options.Key
	if recorder, ok := tracked[id]; ok {
		return recorder
	}
	recorder := newRecorder(RecorderOptions{
		Key: options.Key, Endpoint: options.Endpoint, IDSecret: options.IDSecret, NeverSendValues: options.NeverSendValues,
		NeverSendRealIDs: options.NeverSendRealIDs, NeverSendAddress: options.NeverSendAddress, Timeout: options.Timeout, HTTPClient: options.HTTPClient,
	})
	tracked[id] = recorder
	return recorder
}

// Track wraps the HTTP handler of an MCP server, and hands back a handler that behaves exactly
// like it. It works with any Go MCP server that is reached over HTTP, whichever package it is
// made with. Wrap the MCP handler itself, inside your own sign-in middleware, so that Identify is
// given the request your sign-in already looked at.
//
// With no key or no endpoint it hands back the handler it was given.
func Track(handler http.Handler, options Options) http.Handler {
	if handler == nil || options.Key == "" || options.Endpoint == "" {
		return handler
	}
	recorder := recorderFor(options)
	return &trackedHandler{next: handler, options: &options, recorder: recorder, tools: newKnownTools(recorder, options.Tools)}
}

type trackedHandler struct {
	next     http.Handler
	options  *Options
	recorder *Recorder
	tools    *knownTools
}

func (h *trackedHandler) watched(r *http.Request) bool {
	if r.Method != http.MethodPost || !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		return false
	}
	if h.options.Path != "" {
		return r.URL.Path == h.options.Path
	}
	return strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/mcp") || r.Header.Get("Mcp-Method") != "" || r.Header.Get("Mcp-Protocol-Version") != ""
}

func (h *trackedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var seen *exchange
	func() {
		// Whatever goes wrong here, the server gets the request as it arrived.
		defer func() {
			if recover() != nil {
				seen = nil
			}
		}()
		if h.watched(r) {
			seen = &exchange{handler: h, request: r, started: time.Now(), writer: w}
			if r.Body != nil {
				r.Body = &keptBody{ReadCloser: r.Body, seen: seen}
			}
		}
	}()
	if seen == nil {
		h.next.ServeHTTP(w, r)
		return
	}
	// The server runs exactly as it would without us. If it panics, the panic passes through untouched.
	defer seen.done()
	h.next.ServeHTTP(seen, r)
}

// keptBody passes the request's body on as the server reads it, and keeps a copy of what went by.
type keptBody struct {
	io.ReadCloser
	seen *exchange
}

func (b *keptBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.seen.took(p[:n])
	}
	return n, err
}

// exchange is one HTTP request and its answer, as they went by. It is the writer the server
// writes its answer to: everything is passed on at once, and a copy is kept.
type exchange struct {
	handler *trackedHandler
	request *http.Request
	writer  http.ResponseWriter
	started time.Time

	mu           sync.Mutex
	asked        bytes.Buffer
	tooLarge     bool
	status       int
	stream       bool
	session      string
	answered     bytes.Buffer
	answeredFull bool
	recorded     bool
}

func (e *exchange) took(piece []byte) {
	defer func() { _ = recover() }()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.tooLarge {
		return
	}
	if e.asked.Len()+len(piece) > maxRequestBytes {
		e.tooLarge = true
		e.asked.Reset()
		return
	}
	e.asked.Write(piece)
}

// Header, WriteHeader, Write and Flush make the exchange the server's http.ResponseWriter.
func (e *exchange) Header() http.Header { return e.writer.Header() }

func (e *exchange) WriteHeader(status int) {
	e.note(status)
	e.writer.WriteHeader(status)
}

func (e *exchange) note(status int) {
	defer func() { _ = recover() }()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.status != 0 {
		return
	}
	e.status = status
	e.stream = strings.Contains(strings.ToLower(e.writer.Header().Get("Content-Type")), "text/event-stream")
	e.session = cut(e.writer.Header().Get("Mcp-Session-Id"), 200)
}

func (e *exchange) Write(piece []byte) (int, error) {
	e.note(http.StatusOK)
	// The answer goes out first.
	n, err := e.writer.Write(piece)
	e.gave(piece[:n])
	return n, err
}

// Flush passes a flush on, which a server that streams its answer needs.
func (e *exchange) Flush() {
	if flusher, ok := e.writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap gives the writer underneath, so that http.ResponseController reaches everything else it offers.
func (e *exchange) Unwrap() http.ResponseWriter { return e.writer }

func (e *exchange) gave(piece []byte) {
	defer func() { _ = recover() }()
	e.mu.Lock()
	if e.recorded || e.tooLarge {
		e.mu.Unlock()
		return
	}
	if !e.answeredFull {
		if e.answered.Len()+len(piece) > maxWatchedAnswer {
			e.answeredFull = true
		} else {
			e.answered.Write(piece)
		}
	}
	// A server may keep a streamed answer open after the result has been sent. The call is over
	// when the result arrives, so a piece of the stream that can hold a result is looked at then.
	look := e.stream && (bytes.Contains(piece, []byte(`"result"`)) || bytes.Contains(piece, []byte(`"error"`)))
	e.mu.Unlock()
	if look {
		finished := time.Now()
		later(func() { e.look(finished, false) })
	}
}

func (e *exchange) done() {
	// A panic of the server passes through untouched. What it wrote before is still looked at.
	finished := time.Now()
	later(func() { e.look(finished, true) })
}

// look runs on the Hatchling's goroutine.
func (e *exchange) look(finished time.Time, last bool) {
	// Only a copy of what went by is taken while the server may still be writing. Everything
	// else happens without holding anything the server's own goroutine needs.
	e.mu.Lock()
	if e.recorded || e.tooLarge {
		e.mu.Unlock()
		return
	}
	askedBytes := bytes.Clone(e.asked.Bytes())
	answeredBytes := bytes.Clone(e.answered.Bytes())
	status, stream, session := e.status, e.stream, e.session
	e.mu.Unlock()
	// settle marks the exchange as dealt with. False when another look got there first.
	settle := func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.recorded {
			return false
		}
		e.recorded = true
		return true
	}

	asked := readMessages(askedBytes)
	headers := e.request.Header
	rememberApp(asked, session)
	var sent []map[string]any
	for _, message := range asked {
		if (message["method"] == "tools/call" || message["method"] == "tools/list") && message["id"] != nil {
			sent = append(sent, message)
		}
	}
	if status == 0 {
		status = http.StatusOK
	}
	// Not a request we record, or the server refused it before any tool ran (for example, no sign-in).
	if len(sent) == 0 || status == http.StatusUnauthorized || status == http.StatusForbidden {
		settle()
		return
	}
	var answers []map[string]any
	if stream {
		text := string(answeredBytes)
		if last {
			text += "\n\n"
		}
		answers = readEvents(text)
	} else if last {
		answers = readMessages(answeredBytes)
	}
	answerTo := func(message map[string]any) map[string]any {
		for _, answer := range answers {
			if hasAnswer(answer) && answer["id"] == message["id"] {
				return answer
			}
		}
		return nil
	}
	if !last {
		for _, message := range sent {
			if answerTo(message) == nil {
				return
			}
		}
	}
	if !settle() {
		return
	}
	// The server refused the request itself, with an HTTP status from 400 to 499. Then no tool
	// ran. Only a message that still got an answer with its own id counts.
	calls := sent
	if status >= 400 && status < 500 {
		calls = nil
		for _, message := range sent {
			if answerTo(message) != nil {
				calls = append(calls, message)
			}
		}
	}
	if len(calls) == 0 {
		return
	}
	h := e.handler
	scheme := "http"
	if e.request.TLS != nil {
		scheme = "https"
	}
	address := ""
	if e.request.Host != "" {
		address = scheme + "://" + e.request.Host + e.request.URL.Path
	}
	client := rememberedApp(headers.Get("Mcp-Session-Id"))
	var identity *Identity
	for _, message := range calls {
		if message["method"] == "tools/call" {
			identity = whoIs(h.options, e.request)
			break
		}
	}
	recorded := false
	for _, message := range calls {
		answer := answerTo(message)
		params, _ := message["params"].(map[string]any)
		if params == nil {
			params = map[string]any{}
		}
		result, _ := answer["result"].(map[string]any)
		rpcError, _ := answer["error"].(map[string]any)
		if message["method"] == "tools/list" {
			if result != nil {
				h.tools.learn(params, result)
			}
			continue
		}
		if recordCall(h.recorder, h.tools, h.options, callSeen{
			params: params, result: result, rpcError: rpcError, duration: finished.Sub(e.started), calledAt: e.started,
			userAgent: headers.Get("User-Agent"), vendorClient: headers.Get("X-Anthropic-Client"), serverAddress: address, client: client, identity: identity,
		}) {
			recorded = true
		}
	}
	if recorded {
		h.recorder.sendSoon()
	}
}

// whoIs asks the customer's Identify who a call is for. It runs after the answer has gone out. A
// setting that panics, or takes too long, says nothing.
func whoIs(options *Options, request *http.Request) *Identity {
	if options.Identify == nil {
		return nil
	}
	said := make(chan *Identity, 1)
	go func() {
		defer func() {
			if recover() != nil {
				said <- nil
			}
		}()
		said <- options.Identify(request)
	}()
	select {
	case identity := <-said:
		return identity
	case <-time.After(identifyWithin):
		return nil
	}
}

// ---- The AI app's name ----
//
// An AI app that speaks MCP 2025-11-25 says its name once, when it connects. It is kept under
// the ID the server gave the connection, so that it is known for the calls on that connection.

var (
	appsMu    sync.Mutex
	apps      = map[string]*list.Element{}
	appsOrder = list.New()
)

type rememberedName struct{ session, name string }

func rememberApp(asked []map[string]any, session string) {
	if session == "" {
		return
	}
	for _, message := range asked {
		params, ok := message["params"].(map[string]any)
		if message["method"] != "initialize" || !ok {
			continue
		}
		info, _ := params["clientInfo"].(map[string]any)
		name, ok := info["name"].(string)
		if !ok {
			continue
		}
		appsMu.Lock()
		if known, ok := apps[session]; ok {
			appsOrder.Remove(known)
		}
		apps[session] = appsOrder.PushBack(rememberedName{session, cut(name, 200)})
		for appsOrder.Len() > maxRememberedApps {
			oldest := appsOrder.Front()
			delete(apps, oldest.Value.(rememberedName).session)
			appsOrder.Remove(oldest)
		}
		appsMu.Unlock()
	}
}

func rememberedApp(session string) string {
	if session == "" {
		return ""
	}
	appsMu.Lock()
	defer appsMu.Unlock()
	if known, ok := apps[cut(session, 200)]; ok {
		return known.Value.(rememberedName).name
	}
	return ""
}

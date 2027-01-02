// Package mindthedragons is the Mind the Dragons Hatchling for Go. It shows the owner of an MCP
// server how AI apps use its tools.
//
//	handler := mindthedragons.Track(mcpHandler, mindthedragons.Options{
//		Key: os.Getenv("MINDTHEDRAGONS_KEY"),
//	})
//
// Track is the one-line install: it wraps the HTTP handler of an MCP server. NewRecorder is the
// plain function for servers the one line does not cover. Flush waits until everything is sent.
//
// Rules this package keeps:
//   - It adds no waiting to the server's answer. While a call is under way it only keeps a copy
//     of what goes by. Everything else happens afterwards, on a goroutine of its own: reading the
//     request and the answer, working out the facts, and sending them.
//   - It never changes the request, the answer, or a panic of the server. The one exception is
//     what the switches in the Mind the Dragons app add, which the customer's own code has to
//     allow first with AllowAppSwitches (see switches.go). Without it, nothing in this package
//     touches a request or an answer.
//   - It reads inputs and outputs only in memory, on the customer's server, to work out facts:
//     which tool, whether the call was rejected, and which input was not valid. Only those facts
//     are sent. By default no value is sent. What a tool sends back is never sent.
//   - Who a call is for is optional. The customer's code says it, with the Identify setting. Each
//     ID is scrambled on the customer's server before it is sent.
//   - A problem in this package must never reach the customer's server. Every step is guarded.
package mindthedragons

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"container/list"
	"context"
	"io"
	"net/http"
	"strconv"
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
	// At most this many pieces of work wait for the Hatchling's goroutine, and they hold at most this
	// many bytes of requests and answers. Past that, new ones are dropped and counted.
	maxWaitingWork  = 2000
	maxWaitingBytes = 32 * 1024 * 1024
	// How many connections' AI app names are remembered.
	maxRememberedApps = 2000
	// With the switches allowed, a request up to this size is read before the server runs. A larger one is passed on as it arrived.
	maxSwitchRequest = 1024 * 1024
)

// Options are the settings of the one line. They are the same for every kind of server.
type Options struct {
	// Key is the key for this server. With no key the Hatchling does nothing.
	Key string
	// Endpoint is the address records are sent to. Leave it out: the usual address is then used.
	// With one that is not a web address the Hatchling does nothing, and standard error says so once.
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
	// AllowAppSwitches allows the switches in the Mind the Dragons app that add an input or a
	// tool to this server: likes, reasons for calls, AI model name, what is missing and feedback.
	// Each is turned on and off in the app. Without it nothing ever touches a request or an answer.
	//
	// While likes, reasons for calls, what is missing or feedback is on, the introduction this
	// server sends to an AI app that connects ("instructions") also has a few sentences that ask
	// agents for them. They come after your own opening lines. Your own text is not changed.
	AllowAppSwitches bool
	// NeverSendValues makes sure no value an agent sends and no error message ever leaves this
	// server, whatever is turned on in the Mind the Dragons app. It also rules out the switches
	// that add an input or a tool.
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

// job is one piece of work, and how many bytes of requests and answers it holds on to.
type job struct {
	run  func()
	size int
}

var (
	workMu      sync.Mutex
	work        []job
	workBytes   int
	workRunning bool
)

// later hands a piece of work to the Hatchling's goroutine. Fast, and never blocks. False when too
// much waits: the work is then dropped.
func later(size int, run func()) bool {
	workMu.Lock()
	defer workMu.Unlock()
	if len(work) >= maxWaitingWork || workBytes+size > maxWaitingBytes {
		return false
	}
	addWork(job{run: run, size: size})
	return true
}

// addWork puts a piece of work at the end of the list. It is called with workMu held.
func addWork(next job) {
	work = append(work, next)
	workBytes += next.size
	if !workRunning {
		workRunning = true
		go doWork()
	}
}

// doWork does what waits, one piece at a time, and ends when nothing is left.
func doWork() {
	for {
		workMu.Lock()
		if len(work) == 0 {
			work, workRunning = nil, false
			workMu.Unlock()
			return
		}
		next := work[0]
		work[0] = job{}
		work = work[1:]
		workMu.Unlock()
		func() {
			// A problem in our code must never reach the customer's server.
			defer func() { _ = recover() }()
			next.run()
		}()
		workMu.Lock()
		workBytes -= next.size
		workMu.Unlock()
	}
}

// drainWork waits until everything that waits now is done. What is added in the meantime is not waited for.
func drainWork() {
	done := make(chan struct{})
	workMu.Lock()
	addWork(job{run: func() { close(done) }})
	workMu.Unlock()
	<-done
}

// ---- The one line ----

var (
	trackedMu sync.Mutex
	tracked   = map[string]*Recorder{}
)

func recorderFor(options Options) *Recorder {
	trackedMu.Lock()
	defer trackedMu.Unlock()
	// IDs that are scrambled with another secret are sent by a recorder of their own.
	id := options.Endpoint + "\n" + options.Key + "\n" + options.IDSecret
	if recorder, ok := tracked[id]; ok {
		recorder.restrict(options.NeverSendValues, options.NeverSendRealIDs, options.NeverSendAddress)
		return recorder
	}
	recorder := newRecorder(RecorderOptions{
		Key: options.Key, Endpoint: options.Endpoint, IDSecret: options.IDSecret, NeverSendValues: options.NeverSendValues,
		NeverSendRealIDs: options.NeverSendRealIDs, NeverSendAddress: options.NeverSendAddress, Timeout: options.Timeout, HTTPClient: options.HTTPClient,
	})
	tracked[id] = recorder
	return recorder
}

// readyToSend gives the settings with the address in its safe form, which everything afterwards
// uses. False when there is no key, or the address is a wrong one: nothing can be sent then.
func readyToSend(options Options) (Options, bool) {
	if options.Key == "" {
		return options, false
	}
	endpoint, ok := cleanEndpoint(options.Endpoint)
	options.Endpoint = endpoint
	return options, ok
}

// core is what the one line needs for one server, however that server is reached.
type core struct {
	options  *Options
	recorder *Recorder
	tools    *knownTools
	// switches says whether the customer's code allows the switches that change what agents see.
	switches bool
}

func newCore(options Options) *core {
	recorder := recorderFor(options)
	switches := options.AllowAppSwitches && !options.NeverSendValues
	given := options.Tools
	if switches && given != nil {
		given = ownTools(given)
	}
	c := &core{options: &options, recorder: recorder, tools: newKnownTools(recorder, given), switches: switches}
	if switches {
		// What an earlier start of this server knew about the switches is read at once.
		recorder.useMemory(memoryFolderFor(), options.Endpoint)
	}
	// A server that allows the switches asks at once what is turned on, on the Hatchling's
	// goroutine, so that it knows before an AI app asks for the list of tools.
	c.hear()
	return c
}

// hear has the ingest service asked, on the Hatchling's goroutine, what is turned on in the app.
// The recorder asks only when it has not heard or asked for a while. Nothing waits for it.
func (c *core) hear() {
	defer func() { _ = recover() }()
	if c.switches && c.recorder.refreshIsDue() {
		later(0, c.recorder.refresh)
	}
}

// finish records one call or one report, on the Hatchling's goroutine. Returns whether anything was noted.
func (c *core) finish(seen callSeen, taken map[string]any, told *report) bool {
	if told != nil {
		// The agent got the answer of an added tool. What it reported says who sent it, the way a call does.
		facts := callFacts{Call: Call{Time: seen.calledAt, UserAgent: seen.userAgent, Identity: seen.identity}}
		facts.vendorClient = seen.vendorClient
		facts.Client, facts.chat, facts.chatSource = sentBy(seen.params, seen.client)
		facts.switches, facts.modelText = true, modelSaid(seen.params, taken["model"])
		c.recorder.report(told.text, told.kind, facts)
		return true
	}
	seen.switches, seen.taken = c.switches, taken
	return recordCall(c.recorder, c.tools, c.options, seen)
}

// Track wraps the HTTP handler of an MCP server, and hands back a handler that behaves exactly
// like it. It works with any Go MCP server that is reached over HTTP, whichever package it is
// made with. Wrap the MCP handler itself, inside your own sign-in middleware, so that Identify is
// given the request your sign-in already looked at.
//
// With no key it hands back the handler it was given.
func Track(handler http.Handler, options Options) http.Handler {
	options, ready := readyToSend(options)
	if handler == nil || !ready {
		return handler
	}
	return &trackedHandler{next: handler, core: newCore(options)}
}

type trackedHandler struct {
	next http.Handler
	*core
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
		if !h.watched(r) {
			return
		}
		seen = &exchange{handler: h, request: r, started: time.Now(), writer: w, note: &note{}}
		if h.switches {
			h.hear()
			seen.prepare()
		} else if r.Body != nil {
			r.Body = &keptBody{ReadCloser: r.Body, seen: seen}
		}
	}()
	if seen == nil {
		h.next.ServeHTTP(w, r)
		return
	}
	// The server runs exactly as it would without us. If it panics, the panic passes through untouched.
	defer seen.done()
	h.next.ServeHTTP(seen, r.WithContext(context.WithValue(r.Context(), noteKey{}, seen.note)))
	seen.completed = true
}

// ---- Who a call is for, said from inside a tool ----

type noteKey struct{}

// note is what a server's own code noted with Identify for the request that is under way.
type note struct {
	mu       sync.Mutex
	identity *Identity
}

// Identify says who the call under way is for, from inside a tool: give it the context your tool
// was called with. It only notes the IDs in memory. It adds no waiting and never panics. It adds
// to what the Identify setting says, and wins where both name the same ID. It works when your
// MCP package hands the request's context on to your tool. Where it does not, it does nothing.
func Identify(ctx context.Context, identity Identity) {
	defer func() { _ = recover() }()
	if ctx == nil {
		return
	}
	noted, ok := ctx.Value(noteKey{}).(*note)
	if !ok || noted == nil {
		return
	}
	noted.mu.Lock()
	defer noted.mu.Unlock()
	noted.identity = merged(noted.identity, &identity)
}

// merged adds what "more" says to what "base" says. "more" wins where both name the same ID.
func merged(base, more *Identity) *Identity {
	if more == nil {
		return base
	}
	out := Identity{Other: map[string]string{}}
	for _, one := range []*Identity{base, more} {
		if one == nil {
			continue
		}
		if one.User != "" {
			out.User = one.User
		}
		if one.Account != "" {
			out.Account = one.Account
		}
		if !one.UserCreated.IsZero() {
			out.UserCreated = one.UserCreated
		}
		for name, value := range one.Other {
			out.Other[name] = value
		}
	}
	return &out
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

	note *note

	mu           sync.Mutex
	asked        bytes.Buffer
	tooLarge     bool
	status       int
	stream       bool
	session      string
	packed       string
	answered     bytes.Buffer
	answeredFull bool
	answeredAt   time.Time
	recorded     bool

	// What the switches noted about the request, and the answer while it is held back to be looked at.
	switched    *asked
	holding     bool
	wroteHeader bool
	held        bytes.Buffer
	completed   bool
}

// prepare reads the request before the server runs, with the switches allowed, so that what a
// switch added to a call can be taken out of it. The server reads the request too, so this adds
// no waiting. A request that is too large to read is handed on as it arrived.
func (e *exchange) prepare() {
	r := e.request
	if r.Body == nil {
		return
	}
	rest := r.Body
	body, err := io.ReadAll(io.LimitReader(rest, maxSwitchRequest+1))
	if err != nil || len(body) > maxSwitchRequest {
		r.Body = &joinedBody{Reader: io.MultiReader(bytes.NewReader(body), rest), Closer: rest}
		e.tooLarge = true
		return
	}
	next, noted := body, (*asked)(nil)
	func() {
		defer func() {
			if recover() != nil {
				next, noted = body, nil
			}
		}()
		next, noted = prepare(body, e.handler.tools)
	}()
	e.switched = noted
	if len(next) > maxRequestBytes {
		e.tooLarge = true
	} else {
		e.asked.Write(next)
	}
	if len(next) != len(body) {
		r.ContentLength = int64(len(next))
		if r.Header.Get("Content-Length") != "" {
			r.Header.Set("Content-Length", strconv.Itoa(len(next)))
		}
	}
	r.Body = &joinedBody{Reader: bytes.NewReader(next), Closer: rest}
	e.holding = noted.waits(e.handler.recorder.listed())
}

// joinedBody is a request body that is read from memory and closed where it came from.
type joinedBody struct {
	io.Reader
	io.Closer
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
	if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols && !e.wroteHeader {
		// Word sent ahead of the answer, such as "early hints". The answer itself still comes.
		e.writer.WriteHeader(status)
		return
	}
	e.note1(status)
	if e.wroteHeader {
		return
	}
	e.wroteHeader = true
	// An answer is only ever changed when the server sent it as plain JSON or as a stream, not
	// packed, and with a status that says the request itself was taken: 200, or the 400 or 404
	// some servers give a call to a tool they do not have. Anything else goes out as it is.
	if e.holding {
		encoding := strings.ToLower(e.writer.Header().Get("Content-Encoding"))
		if (encoding != "" && encoding != "identity") || !(status == http.StatusOK || (!e.stream && (status == http.StatusBadRequest || status == http.StatusNotFound))) {
			e.holding = false
		}
	}
	// An answer that is looked at before it goes out, and is not a stream, is sent whole at the
	// end, so its first line waits until then. Everything else goes out at once.
	if e.holding && !e.stream {
		return
	}
	e.writer.WriteHeader(status)
}

func (e *exchange) note1(status int) {
	defer func() { _ = recover() }()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.status != 0 {
		return
	}
	e.status = status
	e.stream = strings.Contains(strings.ToLower(e.writer.Header().Get("Content-Type")), "text/event-stream")
	e.session = cut(e.writer.Header().Get("Mcp-Session-Id"), 200)
	e.packed = strings.ToLower(strings.TrimSpace(e.writer.Header().Get("Content-Encoding")))
}

func (e *exchange) Write(piece []byte) (int, error) {
	if !e.wroteHeader {
		e.WriteHeader(http.StatusOK)
	}
	if !e.holding {
		// The answer goes out first.
		n, err := e.writer.Write(piece)
		e.gave(piece[:n])
		return n, err
	}
	// The answer is looked at first, and only then noted for the Hatchling's goroutine, so that
	// what was done with it is known when that goroutine reads it.
	err := e.hold(piece)
	e.gave(piece)
	if err != nil {
		return 0, err
	}
	return len(piece), nil
}

// hold keeps a piece of an answer that is looked at before it goes out. A stream goes out event
// by event, each one as soon as it is complete. Anything else goes out whole at the end.
func (e *exchange) hold(piece []byte) (err error) {
	defer func() {
		if recover() != nil {
			err = e.release()
		}
	}()
	e.held.Write(piece)
	if e.held.Len() > maxWatchedAnswer {
		return e.release()
	}
	if !e.stream {
		return nil
	}
	for e.holding {
		end := eventEndIn(e.held.Bytes())
		if end < 0 {
			return nil
		}
		event := e.held.Next(end)
		if _, err := e.writer.Write(e.adjustEvent(event)); err != nil {
			return err
		}
		if e.switched.done() {
			return e.release()
		}
	}
	return nil
}

// release sends what is held as the server wrote it, and stops holding.
func (e *exchange) release() error {
	if !e.holding {
		return nil
	}
	e.holding = false
	if !e.stream {
		e.writer.WriteHeader(e.statusOr200())
	}
	if e.held.Len() == 0 {
		return nil
	}
	_, err := e.writer.Write(e.held.Bytes())
	e.held.Reset()
	return err
}

func (e *exchange) statusOr200() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.status == 0 {
		return http.StatusOK
	}
	return e.status
}

// adjustEvent gives one event of a stream as it goes out: byte for byte as the server wrote it,
// unless it is the answer to a request for the list of tools, the server's introduction, or the
// answer to a call to an added tool.
func (e *exchange) adjustEvent(event []byte) (out []byte) {
	out = event
	defer func() {
		if recover() != nil {
			out = event
		}
	}()
	text := string(event)
	ending := "\n"
	if strings.Contains(text, "\r\n") {
		ending = "\r\n"
	} else if strings.Contains(text, "\r") {
		ending = "\r"
	}
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\n")
	var data []string
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(rest, " "))
		}
	}
	if len(data) == 0 {
		return event
	}
	payload := []byte(strings.Join(data, "\n"))
	h := e.handler
	next, changed := e.switched.adjust(payload, h.recorder.listed(), h.tools, h.recorder.knownOff)
	if !changed {
		return event
	}
	var written []string
	placed := false
	for _, line := range lines {
		if !strings.HasPrefix(line, "data:") {
			written = append(written, line)
		} else if !placed {
			written = append(written, "data: "+string(next))
			placed = true
		}
	}
	return []byte(strings.Join(written, ending))
}

// eventEndIn says where the first event of an event stream ends: just after its empty line. -1 when it has not all arrived.
func eventEndIn(text []byte) int {
	for at := 0; at < len(text); at++ {
		sign := text[at]
		if sign != '\n' && sign != '\r' {
			continue
		}
		// The end of a line: a line feed, a carriage return, or the two together.
		next := at + 1
		if sign == '\r' {
			if next >= len(text) {
				return -1
			}
			if text[next] == '\n' {
				next++
			}
		}
		if next >= len(text) {
			return -1
		}
		if text[next] == '\n' {
			return next + 1
		}
		if text[next] == '\r' {
			if next+1 >= len(text) {
				return -1
			}
			if text[next+1] == '\n' {
				return next + 2
			}
			return next + 1
		}
		at = next - 1
	}
	return -1
}

// Flush passes a flush on, which a server that streams its answer needs.
func (e *exchange) Flush() {
	if e.holding && !e.stream {
		return
	}
	if flusher, ok := e.writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap gives the writer underneath, so that http.ResponseController reaches everything else it offers.
func (e *exchange) Unwrap() http.ResponseWriter { return e.writer }

// send sends an answer that was held back whole: as the server wrote it, unless it holds the
// answer to a request for the list of tools, the server's introduction, or the answer to a call to
// an added tool.
func (e *exchange) send() {
	if !e.holding {
		return
	}
	e.holding = false
	body := e.held.Bytes()
	if e.stream {
		// What is left of a stream is an event that never ended. It goes out as it is.
		if len(body) > 0 {
			_, _ = e.writer.Write(body)
		}
		return
	}
	status := e.statusOr200()
	func() {
		defer func() { _ = recover() }()
		if !strings.Contains(strings.ToLower(e.writer.Header().Get("Content-Type")), "json") || len(bytes.TrimSpace(body)) == 0 {
			return
		}
		h := e.handler
		on := h.recorder.listed()
		if status != http.StatusOK {
			// A server that refused the request lists nothing. Only the refusal of a call to an added tool is looked at.
			on = switchesOn{}
		}
		next, changed := e.switched.adjust(bytes.TrimSpace(body), on, h.tools, h.recorder.knownOff)
		if !changed {
			return
		}
		if e.writer.Header().Get("Content-Length") != "" {
			e.writer.Header().Set("Content-Length", strconv.Itoa(len(next)))
		}
		// The agent gets the answer of the added tool, so the request counts as taken.
		body, status = next, http.StatusOK
	}()
	e.writer.WriteHeader(status)
	if len(body) > 0 {
		_, _ = e.writer.Write(body)
	}
}

func (e *exchange) gave(piece []byte) {
	defer func() { _ = recover() }()
	e.mu.Lock()
	if e.recorded || e.tooLarge {
		e.mu.Unlock()
		return
	}
	finished := time.Now()
	e.answeredAt = finished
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
	size := e.asked.Len() + e.answered.Len()
	e.mu.Unlock()
	if look {
		// When too much waits, the call is looked at when the answer is over.
		later(size, func() { e.look(finished, false) })
	}
}

func (e *exchange) done() {
	// A panic of the server passes through untouched. What it wrote before is still looked at.
	finished := time.Now()
	if e.completed {
		e.send()
	}
	e.mu.Lock()
	if e.recorded || e.tooLarge {
		e.mu.Unlock()
		return
	}
	if e.stream && e.packed != "" && !e.answeredAt.IsZero() {
		// Nobody can see in a packed stream when the result went by. Its last piece is the closest.
		finished = e.answeredAt
	}
	size, isCall := e.asked.Len()+e.answered.Len(), bytes.Contains(e.asked.Bytes(), []byte(`"tools/call"`))
	e.mu.Unlock()
	if !later(size, func() { e.look(finished, true) }) && isCall {
		e.handler.recorder.lost()
	}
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
	status, stream, session, packed := e.status, e.stream, e.session, e.packed
	e.mu.Unlock()
	if packed != "" {
		answeredBytes = unpack(answeredBytes, packed)
	}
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
			// What the setting says, then what the tool's own code noted. The note wins.
			e.note.mu.Lock()
			noted := e.note.identity
			e.note.mu.Unlock()
			identity = merged(whoIs(h.options, e.request), noted)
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
				h.tools.learn(params, result, inputOrders(answeredBytes, stream))
			}
			continue
		}
		taken, told := e.switched.about(idKey(message["id"]))
		if h.finish(callSeen{
			params: params, result: result, rpcError: rpcError, duration: finished.Sub(e.started), calledAt: e.started,
			userAgent: headers.Get("User-Agent"), vendorClient: headers.Get("X-Anthropic-Client"), serverAddress: address, client: client, identity: identity,
		}, taken, told) {
			recorded = true
		}
	}
	if recorded {
		h.recorder.sendSoon()
	}
}

// unpack gives a packed answer as it was before it was packed: at most as much of it as is looked
// at of any other answer. An answer that cannot be unpacked comes back as it is.
func unpack(answer []byte, packed string) []byte {
	var text []byte
	switch packed {
	case "gzip", "x-gzip":
		// What was read before an error is kept: a stream that was cut off has no proper end.
		if from, err := gzip.NewReader(bytes.NewReader(answer)); err == nil {
			text, _ = io.ReadAll(io.LimitReader(from, maxWatchedAnswer))
		}
	case "deflate":
		if from, err := zlib.NewReader(bytes.NewReader(answer)); err == nil {
			text, _ = io.ReadAll(io.LimitReader(from, maxWatchedAnswer))
		} else if bare, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(answer)), maxWatchedAnswer)); err == nil {
			// Some servers leave out the wrapping around it.
			text = bare
		}
	}
	if len(text) == 0 {
		return answer
	}
	return text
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

// memoryFolderFor gives the folder the switches are remembered in. Tests put it elsewhere.
var memoryFolderFor = memoryFolder

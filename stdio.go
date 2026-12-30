// The one line for a server that is not reached over HTTP: one that talks over standard input
// and output, or over any other pair of a reader and a writer.
//
// MCP writes one message on each line there. The reader and the writer that TrackStdio hands
// back pass every line on as it is, and keep a copy of what went by. With the switches allowed,
// a line that holds something of ours is written out again without it.

package mindthedragons

import (
	"bufio"
	"bytes"
	"io"
	"sync"
	"time"
)

// A line longer than this is passed on and not looked at.
const maxStdioLine = 1024 * 1024

// TrackStdio wraps the reader a server gets its messages from and the writer it answers on, and
// hands back a pair that behaves exactly like them. Give the pair to your MCP package in the
// place of standard input and output.
//
// A server over standard input and output has no HTTP request: Identify is called with nil.
// With no key or no endpoint it hands back what it was given.
func TrackStdio(in io.Reader, out io.Writer, options Options) (io.ReadCloser, io.WriteCloser) {
	reader, writer := asReadCloser(in), asWriteCloser(out)
	if in == nil || out == nil || options.Key == "" || options.Endpoint == "" {
		return reader, writer
	}
	session := &stdioSession{core: newCore(options), waiting: map[string]*stdioAsked{}}
	return &stdioReader{session: session, from: bufio.NewReaderSize(in, 64*1024), closer: reader}, &stdioWriter{session: session, to: writer}
}

func asReadCloser(in io.Reader) io.ReadCloser {
	if closer, ok := in.(io.ReadCloser); ok {
		return closer
	}
	return io.NopCloser(in)
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func asWriteCloser(out io.Writer) io.WriteCloser {
	if closer, ok := out.(io.WriteCloser); ok {
		return closer
	}
	return nopWriteCloser{out}
}

// stdioAsked is one request that waits for its answer.
type stdioAsked struct {
	method  string
	params  map[string]any
	started time.Time
	noted   *asked
}

type stdioSession struct {
	*core
	mu sync.Mutex
	// client is the name the AI app gave when it connected. waiting holds the requests that wait
	// for their answer, by id. Both are only touched on the Hatchling's goroutine.
	client  string
	waiting map[string]*stdioAsked
	// held holds what the switches noted about requests whose answer has to be looked at before it goes out.
	held []*asked
}

type stdioReader struct {
	session *stdioSession
	from    *bufio.Reader
	closer  io.Closer
	ready   []byte
}

func (r *stdioReader) Read(p []byte) (int, error) {
	if len(r.ready) == 0 {
		line, err := r.from.ReadBytes('\n')
		if len(line) == 0 {
			return 0, err
		}
		r.ready = r.session.took(line)
	}
	n := copy(p, r.ready)
	r.ready = r.ready[n:]
	return n, nil
}

func (r *stdioReader) Close() error { return r.closer.Close() }

// took looks at one line the server is about to read, and gives the line to hand to the server.
func (s *stdioSession) took(line []byte) (out []byte) {
	out = line
	// Whatever goes wrong here, the server gets the line as it arrived.
	defer func() {
		if recover() != nil {
			out = line
		}
	}()
	if len(line) > maxStdioLine {
		return line
	}
	started := time.Now()
	text := bytes.TrimRight(line, "\r\n")
	var noted *asked
	if s.switches {
		s.hear()
		next, about := prepare(text, s.tools)
		noted = about
		if len(next) != len(text) {
			out = append(append([]byte(nil), next...), line[len(text):]...)
			text = next
		}
		if noted.waits(s.recorder.listed()) {
			s.mu.Lock()
			s.held = append(s.held, noted)
			s.mu.Unlock()
		}
	}
	kept := bytes.Clone(text)
	if !later(len(kept), func() { s.sawRequest(kept, noted, started) }) && bytes.Contains(kept, []byte(`"tools/call"`)) {
		s.recorder.lost()
	}
	return out
}

// sawRequest runs on the Hatchling's goroutine.
func (s *stdioSession) sawRequest(text []byte, noted *asked, started time.Time) {
	for _, message := range readMessages(text) {
		params, _ := message["params"].(map[string]any)
		if params == nil {
			params = map[string]any{}
		}
		method, _ := message["method"].(string)
		if method == "initialize" {
			// The AI app says its name once, when it connects.
			if info, ok := params["clientInfo"].(map[string]any); ok {
				if name, ok := info["name"].(string); ok {
					s.client = name
				}
			}
			continue
		}
		key := idKey(message["id"])
		if key == "" || (method != "tools/call" && method != "tools/list") {
			continue
		}
		if len(s.waiting) >= 1000 {
			// Past that many calls without an answer, the calls that wait are forgotten.
			s.waiting = map[string]*stdioAsked{}
		}
		s.waiting[key] = &stdioAsked{method: method, params: params, started: started, noted: noted}
	}
}

type stdioWriter struct {
	session *stdioSession
	to      io.WriteCloser
	mu      sync.Mutex
	partial []byte
}

func (w *stdioWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, p...)
	for {
		end := bytes.IndexByte(w.partial, '\n')
		if end < 0 {
			break
		}
		line := w.partial[:end+1]
		if _, err := w.to.Write(w.session.gave(line)); err != nil {
			return 0, err
		}
		w.partial = w.partial[end+1:]
	}
	if len(w.partial) == 0 {
		w.partial = nil
	} else if len(w.partial) > maxStdioLine {
		// A line this long is not looked at. What has arrived of it goes out, and so does the rest.
		_, err := w.to.Write(w.partial)
		w.partial = nil
		if err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *stdioWriter) Close() error {
	w.mu.Lock()
	if len(w.partial) > 0 {
		_, _ = w.to.Write(w.partial)
		w.partial = nil
	}
	w.mu.Unlock()
	return w.to.Close()
}

// gave looks at one line the server wrote, and gives the line to send.
func (s *stdioSession) gave(line []byte) (out []byte) {
	out = line
	// Whatever goes wrong here, the AI app gets the line as the server wrote it.
	defer func() {
		if recover() != nil {
			out = line
		}
	}()
	finished := time.Now()
	text := bytes.TrimRight(line, "\r\n")
	if len(text) == 0 || len(line) > maxStdioLine {
		return line
	}
	// The line as the server wrote it is what is looked at afterwards.
	kept := bytes.Clone(text)
	s.mu.Lock()
	held := s.held
	s.mu.Unlock()
	if len(held) > 0 {
		var still []*asked
		for _, noted := range held {
			if next, changed := noted.adjust(text, s.recorder.listed(), s.tools, s.recorder.knownOff); changed {
				text = next
				out = append(append([]byte(nil), next...), line[len(bytes.TrimRight(line, "\r\n")):]...)
			}
			if !noted.done() {
				still = append(still, noted)
			}
		}
		s.mu.Lock()
		// Requests that arrived in the meantime are kept.
		s.held = append(still, s.held[len(held):]...)
		s.mu.Unlock()
	}
	if !later(len(kept), func() { s.sawAnswer(kept, finished) }) && (bytes.Contains(kept, []byte(`"result"`)) || bytes.Contains(kept, []byte(`"error"`))) {
		s.recorder.lost()
	}
	return out
}

// sawAnswer runs on the Hatchling's goroutine.
func (s *stdioSession) sawAnswer(text []byte, finished time.Time) {
	recorded := false
	for _, answer := range readMessages(text) {
		key := idKey(answer["id"])
		request := s.waiting[key]
		if key == "" || request == nil || !hasAnswer(answer) {
			continue
		}
		delete(s.waiting, key)
		result, _ := answer["result"].(map[string]any)
		rpcError, _ := answer["error"].(map[string]any)
		if request.method == "tools/list" {
			if result != nil {
				s.tools.learn(request.params, result, inputOrders(text, false))
			}
			continue
		}
		taken, told := request.noted.about(key)
		if s.finish(callSeen{
			params: request.params, result: result, rpcError: rpcError, duration: finished.Sub(request.started), calledAt: request.started,
			client: s.client, identity: whoIs(s.options, nil),
		}, taken, told) {
			recorded = true
		}
	}
	if recorded {
		s.recorder.sendSoon()
	}
}

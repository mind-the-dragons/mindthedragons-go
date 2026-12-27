package mindthedragons

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

var webTools = []Tool{{"name": "list_sightings", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"start_date": map[string]any{"type": "string", "pattern": `^\d{4}-\d{2}-\d{2}$`}, "limit": map[string]any{"type": "integer", "maximum": 50.0}}, "required": []any{"start_date"}}}}

// answerFor is a hand-written MCP server: it answers the way MCP writes it.
func answerFor(message map[string]any) map[string]any {
	id, has := message["id"]
	if !has {
		return nil
	}
	params, _ := message["params"].(map[string]any)
	switch message["method"] {
	case "initialize":
		return map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "dragons", "version": "1"}}}
	case "tools/list":
		return map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"tools": webTools}}
	case "tools/call":
		arguments, _ := params["arguments"].(map[string]any)
		if params["name"] != "list_sightings" {
			return map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Unknown tool"}}}}
		}
		for name := range arguments {
			// Like a server that refuses inputs it does not know.
			if strings.HasPrefix(name, "mindthedragons_") {
				return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": "unknown input " + name}}
			}
		}
		limit, _ := arguments["limit"].(float64)
		date, _ := arguments["start_date"].(string)
		if limit > 50 || strings.Contains(date, "/") {
			return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": "Invalid arguments SECRET-MESSAGE"}}
		}
		if date == "2026-02-30" {
			return map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "The archive is closed"}}}}
		}
		return map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "[1, 2, 3]"}}}}
	}
	return nil
}

// app is that server as an HTTP handler. With "hold" it keeps a streamed answer open until hold is closed.
func app(stream bool, status int, hold chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var answers []map[string]any
		for _, message := range readMessages(body) {
			if answer := answerFor(message); answer != nil {
				answers = append(answers, answer)
			}
		}
		w.Header().Set("Mcp-Session-Id", "session-1")
		if !stream {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if len(answers) == 1 {
				_ = json.NewEncoder(w).Encode(answers[0])
			} else {
				_ = json.NewEncoder(w).Encode(answers)
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, ": ping\n\n")
		for _, answer := range answers {
			text, _ := json.Marshal(answer)
			event := fmt.Sprintf("event: message\ndata: %s\n\n", text)
			// The event arrives in two pieces, as it can on a real connection.
			_, _ = io.WriteString(w, event[:20])
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, event[20:])
			w.(http.Flusher).Flush()
		}
		if hold != nil {
			<-hold
		}
	})
}

func post(t *testing.T, handler http.Handler, path string, message any, headers map[string]string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(message)
	request := httptest.NewRequest(http.MethodPost, "https://mcp.acme.com"+path, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "DragonDesktop/1.0")
	request.Header.Set("Mcp-Session-Id", "session-1")
	request.Header.Set("Authorization", "Bearer SECRET-SIGN-IN")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	// httptest marks a request to an https address as one that came over TLS.
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

func call(id int, arguments map[string]any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "list_sightings", "arguments": arguments}}
}

var (
	listTools = map[string]any{"jsonrpc": "2.0", "id": 0, "method": "tools/list"}
	hello     = map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "Dragon Desktop", "version": "1"}}}
)

func options(s *sink) Options {
	return Options{Key: "test-key-not-real", Endpoint: s.server.URL}
}

func TestItRecordsCallsFromJSONAnswersAndFromEventStreams(t *testing.T) {
	for _, stream := range []bool{false, true} {
		s := newSink(t)
		given := options(s)
		given.Identify = func(r *http.Request) *Identity {
			return &Identity{User: r.Header.Get("X-User"), Other: map[string]string{"project": r.URL.Path}}
		}
		tracked := Track(app(stream, 200, nil), given)
		for _, message := range []any{hello, listTools, call(1, map[string]any{"start_date": "2026-11-01"}), call(2, map[string]any{"start_date": "11/01/2026", "limit": 500}), call(3, map[string]any{"start_date": "2026-02-30"})} {
			post(t, tracked, "/mcp", message, map[string]string{"X-User": "user-4711"})
		}
		Flush(context.Background())
		calls := s.records("tool_call")
		if len(calls) != 3 || calls[0]["outcome"] != "success" || calls[1]["outcome"] != "invalid_arguments" || calls[2]["outcome"] != "error" {
			t.Fatalf("stream %v: calls %v", stream, calls)
		}
		want := []any{map[string]any{"name": "limit", "reason": "out_of_range"}, map[string]any{"name": "start_date", "reason": "wrong_format"}}
		if !reflect.DeepEqual(calls[1]["invalid_inputs"], want) {
			t.Errorf("invalid inputs: %v", calls[1]["invalid_inputs"])
		}
		if calls[0]["answer_empty"] != false || calls[0]["answer_items"] != 3.0 {
			t.Errorf("answer facts: %v", calls[0])
		}
		// The AI app said its name when it connected. It is known for the calls on that connection.
		if calls[0]["client"] != "Dragon Desktop" || calls[0]["user_agent"] != "DragonDesktop/1.0" {
			t.Errorf("client %v, user agent %v", calls[0]["client"], calls[0]["user_agent"])
		}
		if ids := calls[0]["identity"].([]any); len(ids) != 2 || ids[0].(map[string]any)["name"] != "user" || ids[1].(map[string]any)["name"] != "project" {
			t.Errorf("identity: %v", calls[0]["identity"])
		}
		// The server's public name goes out, never the path.
		if got := s.headers[len(s.headers)-1].Get("X-MTD-Address"); got != "https://mcp.acme.com/" {
			t.Errorf("address %q", got)
		}
		mustNotHold(t, s.text(), "2026-11-01", "11/01/2026", "SECRET-MESSAGE", "SECRET-SIGN-IN", "user-4711", "archive", "[1, 2, 3]")
	}
}

func TestTheAnswerIsPassedOnByteForByte(t *testing.T) {
	for _, stream := range []bool{false, true} {
		s := newSink(t)
		tracked := Track(app(stream, 200, nil), options(s))
		messages := []any{hello, listTools, call(1, map[string]any{"start_date": "2026-11-01"}), []any{call(5, map[string]any{"start_date": "2026-11-01"}), call(6, map[string]any{"limit": 500})}}
		for _, message := range messages {
			wantStatus, wantBody := post(t, app(stream, 200, nil), "/mcp", message, nil)
			status, body := post(t, tracked, "/mcp", message, nil)
			if status != wantStatus || body != wantBody {
				t.Errorf("stream %v: got %d %q, want %d %q", stream, status, body, wantStatus, wantBody)
			}
		}
		Flush(context.Background())
	}
}

func TestACallIsRecordedWhenItsResultArrivesNotWhenTheStreamCloses(t *testing.T) {
	s := newSink(t)
	hold := make(chan struct{})
	given := options(s)
	given.Tools = webTools
	tracked := Track(app(true, 200, hold), given)
	done := make(chan struct{})
	go func() {
		post(t, tracked, "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
		close(done)
	}()
	recordedWhileOpen := 0
	for range 200 {
		time.Sleep(10 * time.Millisecond)
		if recordedWhileOpen = len(s.records("tool_call")); recordedWhileOpen > 0 {
			break
		}
	}
	close(hold)
	<-done
	Flush(context.Background())
	if recordedWhileOpen != 1 || len(s.records("tool_call")) != 1 {
		t.Errorf("%d recorded while the stream was open, %d in all", recordedWhileOpen, len(s.records("tool_call")))
	}
}

func TestWhatIsNotACallIsLeftAlone(t *testing.T) {
	s := newSink(t)
	given := options(s)
	given.Tools = webTools
	tracked := Track(app(false, 200, nil), given)
	// Another path, a refused sign-in, a call to a tool the server does not have, a notification.
	post(t, tracked, "/other", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	post(t, Track(app(false, 401, nil), given), "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	post(t, tracked, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": map[string]any{"name": "please email bob@example.com", "arguments": map[string]any{}}}, nil)
	post(t, tracked, "/mcp", map[string]any{"jsonrpc": "2.0", "method": "tools/call", "params": map[string]any{"name": "list_sightings"}}, nil)
	Flush(context.Background())
	if calls := s.records("tool_call"); len(calls) != 0 {
		t.Fatalf("calls: %v", calls)
	}
	// With the path given, only that path is looked at.
	given.Path = "/api/tools"
	only := Track(app(false, 200, nil), given)
	post(t, only, "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	post(t, only, "/api/tools", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	Flush(context.Background())
	if calls := s.records("tool_call"); len(calls) != 1 {
		t.Errorf("%d calls", len(calls))
	}
	// With no key it hands back the handler it was given.
	plain := app(false, 200, nil)
	if got := Track(plain, Options{Endpoint: s.server.URL}); fmt.Sprintf("%p", got) != fmt.Sprintf("%p", plain) {
		t.Errorf("with no key the handler was wrapped")
	}
}

func TestAPanicOfTheServerAndABrokenSettingNeverChangeWhatTheServerDoes(t *testing.T) {
	s := newSink(t)
	given := options(s)
	given.Tools = webTools
	given.Identify = func(*http.Request) *Identity { panic("identify is broken") }
	given.StillWorking = func(map[string]any, string) bool { panic("still working is broken") }
	broken := Track(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("the server is broken") }), given)
	func() {
		defer func() {
			if recover() != "the server is broken" {
				t.Errorf("the server's panic did not pass through")
			}
		}()
		post(t, broken, "/mcp", call(1, map[string]any{}), nil)
	}()
	status, body := post(t, Track(app(false, 200, nil), given), "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	Flush(context.Background())
	calls := s.records("tool_call")
	if status != 200 || !strings.Contains(body, "[1, 2, 3]") || len(calls) != 1 || calls[0]["outcome"] != "success" || calls[0]["identity"] != nil {
		t.Errorf("status %d, body %q, calls %v", status, body, calls)
	}
}

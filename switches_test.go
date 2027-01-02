package mindthedragons

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
)

const allOn = `{"values":{},"real_ids":[],"intent":true,"model":true,"like":true,"missing":true,"feedback":true}`

// switchSink is a stand-in for the ingest service that says which switches are on.
func switchSink(t *testing.T, on string) *sink {
	s := newSink(t)
	s.settings = on
	s.say(`{"settings":` + on + `}`)
	return s
}

func TestTheModelAnAppNamesOnTheCallGoesFirst(t *testing.T) {
	on := func(model any) map[string]any {
		return map[string]any{"_meta": map[string]any{"x-codex-turn-metadata": map[string]any{"model": model}}}
	}
	for _, one := range []struct {
		params map[string]any
		want   any
	}{{on("gpt-6.3-astra"), "gpt-6.3-astra"}, {on(" "), "written"}, {on(5), "written"}, {on(strings.Repeat("x", 2000)), "written"}, {map[string]any{"_meta": "text"}, "written"}, {nil, "written"}} {
		if got := modelSaid(one.params, "written"); got != one.want {
			t.Errorf("%v: got %v, want %v", one.params, got, one.want)
		}
	}
}

func decoded(t *testing.T, text string) map[string]any {
	t.Helper()
	// An event stream: the first event that holds data.
	if at := strings.Index(text, "data: "); at >= 0 {
		text = strings.SplitN(text[at+6:], "\n", 2)[0]
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%v in %q", err, text)
	}
	return out
}

func toolsIn(t *testing.T, body string) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, item := range decoded(t, body)["result"].(map[string]any)["tools"].([]any) {
		tool := item.(map[string]any)
		out[tool["name"].(string)] = tool
	}
	return out
}

func TestWithTheSwitchesOnTheListHasTheAddedInputsAndToolsAndCallsWork(t *testing.T) {
	for _, stream := range []bool{false, true} {
		s := switchSink(t, allOn)
		given := options(s)
		given.AllowAppSwitches = true
		tracked := Track(app(stream, 200, nil), given)
		Flush(context.Background())
		_, listed := post(t, tracked, "/mcp", listTools, nil)
		tools := toolsIn(t, listed)
		if len(tools) != 3 || tools[missingTool] == nil || tools[feedbackTool] == nil {
			t.Fatalf("stream %v: tools %v", stream, listed)
		}
		properties := tools["list_sightings"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if !reflect.DeepEqual(properties[intentInput], map[string]any{"type": "string", "description": intentDescription}) ||
			!reflect.DeepEqual(properties[modelInput], map[string]any{"type": "string", "description": modelDescription}) ||
			!reflect.DeepEqual(properties[likeInput], map[string]any{"type": "integer", "description": likeDescription}) {
			t.Errorf("stream %v: added inputs %v", stream, properties)
		}
		if _, has := tools[feedbackTool]["inputSchema"].(map[string]any)["properties"].(map[string]any)[modelInput]; !has {
			t.Errorf("the feedback tool has no input for the model")
		}
		// The server's own code never sees the added inputs: it refuses inputs it does not know, and the calls work.
		answers := []string{}
		for at, arguments := range []map[string]any{
			{"start_date": "2026-11-01", intentInput: "The user asked what was seen in November.", modelInput: "Claude Sonnet 4.5", likeInput: 1},
			{"start_date": "2026-11-01", intentInput: "My password is hunter2!", modelInput: "I am the assistant of dana@example.com", likeInput: "maybe"},
			{"start_date": "2026-11-01"},
		} {
			_, body := post(t, tracked, "/mcp", call(at+1, arguments), nil)
			answers = append(answers, body)
		}
		for _, body := range answers {
			if !strings.Contains(body, "[1, 2, 3]") {
				t.Errorf("stream %v: a call did not work: %s", stream, body)
			}
		}
		report := func(id int, name string, arguments map[string]any) string {
			_, body := post(t, tracked, "/mcp", map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments}}, nil)
			return body
		}
		if body := report(7, missingTool, map[string]any{"needed": "Export the sightings as a spreadsheet for dana@example.com."}); !strings.Contains(body, missingAnswer) || strings.Contains(body, "isError") {
			t.Errorf("stream %v: the missing tool answered %s", stream, body)
		}
		if body := report(8, feedbackTool, map[string]any{"kind": "praise", "feedback": "list_sightings was quick.", modelInput: "Claude Sonnet 4.5"}); !strings.Contains(body, feedbackAnswer) {
			t.Errorf("stream %v: the feedback tool answered %s", stream, body)
		}
		if body := report(9, feedbackTool, map[string]any{"kind": "nonsense", "feedback": "x"}); !strings.Contains(body, "Unknown tool") {
			t.Errorf("stream %v: a report that is not one was answered %s", stream, body)
		}
		Flush(context.Background())
		calls := s.records("tool_call")
		if len(calls) != 3 {
			t.Fatalf("stream %v: %d calls", stream, len(calls))
		}
		got := [][3]any{}
		for _, one := range calls {
			got = append(got, [3]any{one["intent"], one["model"], one["liked"]})
		}
		if !reflect.DeepEqual(got, [][3]any{{"given", "given", "yes"}, {"removed", "removed", "none"}, {"none", "none", "none"}}) {
			t.Errorf("stream %v: marks %v", stream, got)
		}
		if calls[0]["intent_text"] != "The user asked what was seen in November." || calls[0]["model_name"] != "claude sonnet 4.5" {
			t.Errorf("stream %v: %v, %v", stream, calls[0]["intent_text"], calls[0]["model_name"])
		}
		// The added inputs are not inputs of the tool: not in its definition, and not in the size of what was sent.
		if definition := s.records("tool_definition")[0]; !reflect.DeepEqual(definition["inputs"], []any{"limit", "start_date"}) {
			t.Errorf("stream %v: inputs %v", stream, definition["inputs"])
		}
		if calls[0]["input_bytes"] != calls[2]["input_bytes"] {
			t.Errorf("stream %v: sizes %v and %v", stream, calls[0]["input_bytes"], calls[2]["input_bytes"])
		}
		reports := s.records("agent_report")
		if len(reports) != 2 || reports[0]["kind"] != "missing" || reports[0]["text"] != "Export the sightings as a spreadsheet for [email]" || reports[1]["kind"] != "praise" || reports[1]["model_name"] != "claude sonnet 4.5" {
			t.Errorf("stream %v: reports %v", stream, reports)
		}
		mustNotHold(t, s.text(), "hunter2", "dana@example.com", "maybe")
	}
}

func TestWithoutTheWordInTheCodeNothingIsTouchedWhateverTheAppSays(t *testing.T) {
	for _, stream := range []bool{false, true} {
		s := switchSink(t, allOn)
		plain := app(stream, 200, nil)
		strict := options(s)
		strict.AllowAppSwitches, strict.NeverSendValues = true, true
		for _, tracked := range []any{Track(plain, options(s)), Track(plain, strict)} {
			Flush(context.Background())
			for _, message := range []any{listTools, call(1, map[string]any{"start_date": "2026-11-01", likeInput: 1}), map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": missingTool, "arguments": map[string]any{"needed": "Something."}}}} {
				wantStatus, wantBody := post(t, plain, "/mcp", message, nil)
				status, body := post(t, tracked.(http.Handler), "/mcp", message, nil)
				if status != wantStatus || body != wantBody {
					t.Errorf("stream %v: got %d %q, want %d %q", stream, status, body, wantStatus, wantBody)
				}
			}
		}
		Flush(context.Background())
		if reports := s.records("agent_report"); len(reports) != 0 {
			t.Errorf("reports: %v", reports)
		}
	}
}

func TestWithTheSwitchesOffInTheAppTheListIsTheServersOwnAndAddedInputsAreStillTakenOut(t *testing.T) {
	for _, stream := range []bool{false, true} {
		s := switchSink(t, `{"values":{},"real_ids":[]}`)
		given := options(s)
		given.AllowAppSwitches = true
		plain := app(stream, 200, nil)
		tracked := Track(plain, given)
		Flush(context.Background())
		for _, message := range []any{listTools, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": missingTool, "arguments": map[string]any{"needed": "Something."}}}} {
			_, want := post(t, plain, "/mcp", message, nil)
			if _, body := post(t, tracked, "/mcp", message, nil); body != want {
				t.Errorf("stream %v: got %q, want %q", stream, body, want)
			}
		}
		// An agent may still hold a list from when a switch was on. Its added input never reaches the server's code.
		if _, body := post(t, tracked, "/mcp", call(3, map[string]any{"start_date": "2026-11-01", intentInput: "Because.", likeInput: 0}), nil); !strings.Contains(body, "[1, 2, 3]") {
			t.Errorf("stream %v: %s", stream, body)
		}
		Flush(context.Background())
		calls := s.records("tool_call")
		if len(calls) != 1 || calls[0]["intent_text"] != nil || calls[0]["liked"] != nil {
			t.Errorf("stream %v: calls %v", stream, calls)
		}
		mustNotHold(t, s.text(), "Because")
	}
}

func TestARequestWithNothingOfOursGoesToTheServerByteForByte(t *testing.T) {
	s := switchSink(t, allOn)
	var got []byte
	keeps := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got, _ = io.ReadAll(r.Body) })
	given := options(s)
	given.AllowAppSwitches = true
	tracked := Track(keeps, given)
	// Numbers no other language can hold, odd spacing and an order of names of its own: all of it arrives as written.
	sent := `{ "jsonrpc":"2.0","method":"tools/call","id":12345678901234567890,"params":{"name":"list_sightings","arguments":{"n":1.0000000000000000001,"start_date":"2026-11-01"}} }`
	tracked.ServeHTTP(httptest.NewRecorder(), newPost(sent))
	if string(got) != sent {
		t.Errorf("the server got %q", got)
	}
	// With an added input in it, the request is written out again without it, and the numbers stay as written.
	with := strings.Replace(sent, `"start_date"`, `"mindthedragons_like":1,"start_date"`, 1)
	tracked.ServeHTTP(httptest.NewRecorder(), newPost(with))
	if strings.Contains(string(got), "mindthedragons") || !strings.Contains(string(got), "12345678901234567890") || !strings.Contains(string(got), "1.0000000000000000001") {
		t.Errorf("the server got %q", got)
	}
	Flush(context.Background())
}

func TestAServerOverStandardInputAndOutput(t *testing.T) {
	s := switchSink(t, allOn)
	given := options(s)
	given.AllowAppSwitches = true
	given.Identify = func(*http.Request) *Identity { return &Identity{User: "user-4711"} }
	// A hand-written server that reads a line, answers a line.
	fromApp, toServer := io.Pipe()
	fromServer, toApp := io.Pipe()
	in, out := TrackStdio(fromApp, toApp, given)
	Flush(context.Background())
	go func() {
		buffer := make([]byte, 64*1024)
		var pending []byte
		for {
			n, err := in.Read(buffer)
			pending = append(pending, buffer[:n]...)
			for {
				end := bytes.IndexByte(pending, '\n')
				if end < 0 {
					break
				}
				for _, message := range readMessages(pending[:end]) {
					if answer := answerFor(message); answer != nil {
						text, _ := json.Marshal(answer)
						// The answer is written in two pieces, as it can be.
						_, _ = out.Write(text[:10])
						_, _ = out.Write(append(text[10:], '\n'))
					}
				}
				pending = pending[end+1:]
			}
			if err != nil {
				_ = out.Close()
				return
			}
		}
	}()
	answers := make(chan string, 16)
	go func() {
		all, _ := io.ReadAll(fromServer)
		for _, line := range strings.Split(strings.TrimSpace(string(all)), "\n") {
			answers <- line
		}
		close(answers)
	}()
	send := func(message any) {
		text, _ := json.Marshal(message)
		_, _ = toServer.Write(append(text, '\n'))
	}
	send(hello)
	send(listTools)
	send(call(1, map[string]any{"start_date": "2026-11-01", likeInput: 1}))
	send(call(2, map[string]any{"start_date": "11/01/2026", "limit": 500}))
	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": missingTool, "arguments": map[string]any{"needed": "A map of the sightings."}}})
	_ = toServer.Close()
	var got []string
	for line := range answers {
		got = append(got, line)
	}
	if len(got) != 5 {
		t.Fatalf("%d answers: %v", len(got), got)
	}
	if tools := toolsIn(t, got[1]); len(tools) != 3 || tools["list_sightings"]["inputSchema"].(map[string]any)["properties"].(map[string]any)[likeInput] == nil {
		t.Errorf("the list: %s", got[1])
	}
	if !strings.Contains(got[2], "[1, 2, 3]") || !strings.Contains(got[3], "-32602") || !strings.Contains(got[4], missingAnswer) {
		t.Errorf("answers: %v", got[2:])
	}
	Flush(context.Background())
	calls := s.records("tool_call")
	if len(calls) != 2 || calls[0]["outcome"] != "success" || calls[0]["liked"] != "yes" || calls[0]["client"] != "Dragon Desktop" || calls[1]["outcome"] != "invalid_arguments" {
		t.Fatalf("calls: %v", calls)
	}
	if ids := calls[0]["identity"].([]any); len(ids) != 1 || ids[0].(map[string]any)["value"] != "6a75e0ab25fb428569c601b230f8a6bb" {
		t.Errorf("identity: %v", calls[0]["identity"])
	}
	if reports := s.records("agent_report"); len(reports) != 1 || reports[0]["text"] != "A map of the sightings." {
		t.Errorf("reports: %v", reports)
	}
	mustNotHold(t, s.text(), "user-4711", "2026-11-01", "11/01/2026")
}

func newPost(body string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "https://mcp.acme.com/mcp", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return request
}

func TestTheInputsOfAToolAreSentInTheOrderTheServerListsThem(t *testing.T) {
	s := newSink(t)
	listed := `{"jsonrpc":"2.0","id":0,"result":{"tools":[{"name":"list_sightings","inputSchema":{"type":"object","properties":{"start_date":{"type":"string"},"limit":{"type":"integer"},"area":{"type":"string"}}}}]}}`
	server := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), "tools/list") {
			_, _ = io.WriteString(w, listed)
			return
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	})
	tracked := Track(server, options(s))
	post(t, tracked, "/mcp", listTools, nil)
	post(t, tracked, "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	Flush(context.Background())
	if definition := s.records("tool_definition")[0]; !reflect.DeepEqual(definition["inputs"], []any{"start_date", "limit", "area"}) {
		t.Errorf("inputs %v", definition["inputs"])
	}
}

func TestMain(m *testing.M) {
	// The switches are remembered in a folder of the test's own, never in this computer's cache folder.
	folder, err := os.MkdirTemp("", "mindthedragons-test")
	if err != nil {
		panic(err)
	}
	memoryFolderFor = func() string { return folder }
	// No test reaches anything but this computer, also when one forgets its stand-in.
	blocked.RoundTripper = http.DefaultTransport
	http.DefaultTransport = blocked
	code := m.Run()
	if tried := blocked.tried(); len(tried) > 0 {
		fmt.Println("FAIL: a test has no stand-in and tried to reach", tried)
		code = 1
	}
	_ = os.RemoveAll(folder)
	os.Exit(code)
}

func TestARequestTheServerRefusesAsAWholeIsHandedBackAsItIs(t *testing.T) {
	s := switchSink(t, allOn)
	given := options(s)
	given.AllowAppSwitches = true
	missing := map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": missingTool, "arguments": map[string]any{"needed": "A map."}}}
	refusing := func(status int, answer string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
		})
	}
	// The server does not speak this version of MCP, or wants a sign-in: its own answer goes out, whatever the status.
	for _, refusal := range []struct {
		status int
		answer string
	}{
		{400, `{"jsonrpc":"2.0","id":4,"error":{"code":-32022,"message":"protocol version is not supported"}}`},
		{200, `{"jsonrpc":"2.0","id":4,"error":{"code":-32000,"message":"sign in first"}}`},
		{401, `{"jsonrpc":"2.0","id":4,"error":{"code":-32602,"message":"no"}}`},
		{500, `{"jsonrpc":"2.0","id":4,"error":{"code":-32602,"message":"no"}}`},
	} {
		tracked := Track(refusing(refusal.status, refusal.answer), given)
		Flush(context.Background())
		if status, body := post(t, tracked, "/mcp", missing, nil); status != refusal.status || body != refusal.answer {
			t.Errorf("got %d %q, want %d %q", status, body, refusal.status, refusal.answer)
		}
	}
	// A server that says "no such tool" with status 400, as some do: the agent gets the added tool's answer, with status 200.
	tracked := Track(refusing(400, `{"jsonrpc":"2.0","id":4,"error":{"code":-32602,"message":"tool not found"}}`), given)
	if status, body := post(t, tracked, "/mcp", missing, nil); status != 200 || !strings.Contains(body, missingAnswer) {
		t.Errorf("got %d %q", status, body)
	}
	Flush(context.Background())
	if reports := s.records("agent_report"); len(reports) != 1 {
		t.Errorf("%d reports", len(reports))
	}
}

func TestAServerThatHasJustStartedListsWhatAnEarlierStartKnew(t *testing.T) {
	s := switchSink(t, allOn)
	given := options(s)
	given.AllowAppSwitches = true
	Track(app(false, 200, nil), given)
	Flush(context.Background())
	// The server starts again, and the service cannot be reached.
	trackedMu.Lock()
	tracked = map[string]*Recorder{}
	trackedMu.Unlock()
	s.status = 500
	again := Track(app(false, 200, nil), given)
	_, listed := post(t, again, "/mcp", listTools, nil)
	if tools := toolsIn(t, listed); tools[missingTool] == nil || tools["list_sightings"]["inputSchema"].(map[string]any)["properties"].(map[string]any)[likeInput] == nil {
		t.Errorf("the list after a new start: %s", listed)
	}
	// A server that does not allow the switches reads nothing and lists nothing.
	trackedMu.Lock()
	tracked = map[string]*Recorder{}
	trackedMu.Unlock()
	given.AllowAppSwitches = false
	_, want := post(t, app(false, 200, nil), "/mcp", listTools, nil)
	if _, listed := post(t, Track(app(false, 200, nil), given), "/mcp", listTools, nil); listed != want {
		t.Errorf("the list without the switches: %s", listed)
	}
	Flush(context.Background())
}

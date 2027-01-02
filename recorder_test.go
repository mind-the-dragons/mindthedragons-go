package mindthedragons

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// sink stands in for the ingest service. It keeps every request and answers what a test tells it to.
type sink struct {
	mu       sync.Mutex
	server   *httptest.Server
	methods  []string
	headers  []http.Header
	bodies   []string
	answer   string
	settings string
	status   int
	clock    time.Time
}

func newSink(t *testing.T) *sink {
	s := &sink{answer: "{}", settings: "{}", status: 200, clock: time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.methods = append(s.methods, r.Method)
		s.headers = append(s.headers, r.Header.Clone())
		if r.Method == http.MethodPost {
			s.bodies = append(s.bodies, string(body))
		}
		w.WriteHeader(s.status)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, s.settings)
		} else {
			_, _ = io.WriteString(w, s.answer)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *sink) say(answer string) {
	s.mu.Lock()
	s.answer = answer
	s.mu.Unlock()
}

func (s *sink) records(kind string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, body := range s.bodies {
		var sent struct {
			Records []map[string]any `json:"records"`
		}
		_ = json.Unmarshal([]byte(body), &sent)
		for _, record := range sent.Records {
			if kind == "" || record["type"] == kind {
				out = append(out, record)
			}
		}
	}
	return out
}

func (s *sink) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.bodies, "\n")
}

func (s *sink) requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.methods)
}

func (s *sink) recorder(options RecorderOptions) *Recorder {
	options.Key, options.Endpoint = "test-key-not-real", s.server.URL
	options.now = func() time.Time { return s.clock }
	return newRecorder(options)
}

func toolFrom(t *testing.T, text string) Tool {
	var tool Tool
	if err := json.Unmarshal([]byte(text), &tool); err != nil {
		t.Fatal(err)
	}
	return tool
}

const sightings = `{"name":"list_sightings","description":"List dragon sightings — from a start date on.","inputSchema":{"type":"object","properties":{"start_date":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":50.5,"default":10}},"required":["start_date"]}}`

func mustNotHold(t *testing.T, text string, never ...string) {
	t.Helper()
	for _, one := range never {
		if strings.Contains(text, one) {
			t.Errorf("%q was sent", one)
		}
	}
}

func TestTheSameRecordsAsTheHatchlingForJavaScript(t *testing.T) {
	s := newSink(t)
	tool := toolFrom(t, sightings)
	if got := toolVersion(tool); got != "fb460d2fd4c1fcd7" {
		t.Fatalf("fingerprint %s", got)
	}
	recorder := s.recorder(RecorderOptions{Tools: []Tool{tool}})
	facts := callFacts{Call: Call{
		Tool: "list_sightings", Outcome: InvalidArguments, FailureKind: "validation",
		InvalidInputs: []InvalidInput{{"limit", "out_of_range"}, {"made_up", "x"}},
		Identity:      &Identity{User: "user-4711", Account: "42", Other: map[string]string{"project": "p-1", "email": "a@b.co"}},
		Duration:      12500 * time.Microsecond, Client: "Dragon Desktop", UserAgent: "node",
		Time: time.Date(2026, 12, 27, 8, 23, 17, 387000000, time.UTC),
	}, inputBytes: 48, hasInputBytes: true, chat: "chat-123", chatSource: "openai/session"}
	recorder.record(facts)
	recorder.Flush()
	records := s.records("")
	if len(records) != 2 {
		t.Fatalf("%d records", len(records))
	}
	call := records[1]
	call["id"] = "ID"
	var want map[string]any
	_ = json.Unmarshal([]byte(`{"v":1,"type":"tool_call","id":"ID","time":"2026-12-27T08:23:17.387Z","tool":"list_sightings","tool_version":"fb460d2fd4c1fcd7","outcome":"invalid_arguments","failure_kind":"validation","invalid_inputs":[{"name":"limit","reason":"out_of_range"}],"invalid_inputs_not_in_definition":1,"duration_ms":13,"input_bytes":48,"client":"Dragon Desktop","user_agent":"node","identity":[{"name":"user","value":"6a75e0ab25fb428569c601b230f8a6bb"},{"name":"account","value":"c984e3e559a935e403bf3fb1a9100829"},{"name":"project","value":"39f954a1d2afb2728a404ada762763b9"}],"chat":"6da0461ceb36b10a7b89d4f869bbdb3f","chat_source":"openai/session"}`), &want)
	if !reflect.DeepEqual(call, want) {
		t.Errorf("the call:\n got %v\nwant %v", call, want)
	}
	definition := records[0]
	if definition["id"] != "def-fb460d2fd4c1fcd7" || !reflect.DeepEqual(definition["inputs"], []any{"limit", "start_date"}) || !reflect.DeepEqual(definition["required"], []any{"start_date"}) {
		t.Errorf("the definition: %v", definition)
	}
	if got := s.headers[0].Get("X-MTD-SDK"); got != "hatchling-go/"+Version {
		t.Errorf("X-MTD-SDK %q", got)
	}
	if got := s.headers[0].Get("Authorization"); got != "Bearer test-key-not-real" {
		t.Errorf("Authorization %q", got)
	}
	mustNotHold(t, s.text(), "user-4711", "p-1", "chat-123", "a@b.co", "made_up")
}

func TestNoValueLeavesByDefault(t *testing.T) {
	s := newSink(t)
	recorder := s.recorder(RecorderOptions{Tools: []Tool{toolFrom(t, sightings)}})
	recorder.record(callFacts{Call: Call{Tool: "list_sightings", Outcome: Success, Inputs: map[string]any{"start_date": "2026-11-01 SECRET-VALUE"}}, answer: &answerFacts{items: 3, hasItems: true, bytes: 120}, errorText: "boom SECRET-MESSAGE"})
	recorder.Record(Call{Tool: "please email bob@example.com the Q3 numbers", Outcome: Error})
	recorder.Record(Call{Tool: "list_sightings", Outcome: "nonsense"})
	recorder.Flush()
	calls := s.records("tool_call")
	if len(calls) != 1 || calls[0]["answer_empty"] != false || calls[0]["answer_items"] != 3.0 || calls[0]["answer_bytes"] != 120.0 {
		t.Fatalf("calls: %v", calls)
	}
	mustNotHold(t, s.text(), "SECRET-VALUE", "SECRET-MESSAGE", "bob@example.com", "2026-11-01")
}

func TestAValueGoesOutOnlyForAnInputThatIsTurnedOn(t *testing.T) {
	s := newSink(t)
	s.say(`{"settings":{"values":{"list_sightings":{"start_date":"all","limit":"rejected"}},"real_ids":[]}}`)
	recorder := s.recorder(RecorderOptions{Tools: []Tool{toolFrom(t, sightings)}})
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success, Inputs: map[string]any{"start_date": "write to dana@example.com", "limit": 500.0, "other": "x"}})
	recorder.Flush()
	// The call went out first. The answer said what is on, and the value followed in a second request.
	values := s.records("tool_values")
	if len(values) != 1 || !strings.HasPrefix(values[0]["id"].(string), "va2-") || !reflect.DeepEqual(values[0]["values"], []any{map[string]any{"name": "start_date", "value": "write to [email]"}}) {
		t.Fatalf("values: %v", values)
	}
	// From then on the value goes in the same request as its call. A rejected input's value is marked.
	recorder.Record(Call{Tool: "list_sightings", Outcome: InvalidArguments, InvalidInputs: []InvalidInput{{"limit", "out_of_range"}}, Inputs: map[string]any{"start_date": "2026-11-01", "limit": 500.0}})
	recorder.Flush()
	values = s.records("tool_values")
	want := []any{map[string]any{"name": "limit", "value": "500", "rejected": true}, map[string]any{"name": "start_date", "value": "2026-11-01"}}
	if len(values) != 2 || !strings.HasPrefix(values[1]["id"].(string), "val-") || !reflect.DeepEqual(values[1]["values"], want) {
		t.Fatalf("values: %v", values)
	}
	// What the service said is trusted for one minute only.
	s.clock = s.clock.Add(61 * time.Second)
	s.say("{}")
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success, Inputs: map[string]any{"start_date": "2026-12-01"}})
	recorder.Flush()
	if len(s.records("tool_values")) != 2 {
		t.Errorf("a value went out on what the service said a while ago")
	}
	// And never with NeverSendValues.
	other := newSink(t)
	other.say(`{"settings":{"values":{"list_sightings":{"start_date":"all"}},"real_ids":[],"errors":"message"}}`)
	strict := other.recorder(RecorderOptions{Tools: []Tool{toolFrom(t, sightings)}, NeverSendValues: true})
	for range 2 {
		strict.record(callFacts{Call: Call{Tool: "list_sightings", Outcome: Error, Inputs: map[string]any{"start_date": "2026-11-01"}}, errorText: "The archive is closed"})
		strict.Flush()
	}
	if len(other.records("tool_values")) != 0 {
		t.Errorf("a value went out with NeverSendValues")
	}
	mustNotHold(t, other.text(), "archive", "2026-11-01")
}

func TestAnErrorMessageGoesOutOnlyWhileThatSwitchIsOn(t *testing.T) {
	s := newSink(t)
	s.say(`{"settings":{"values":{},"real_ids":[],"errors":"message"}}`)
	recorder := s.recorder(RecorderOptions{Tools: []Tool{toolFrom(t, sightings)}})
	for range 2 {
		recorder.record(callFacts{Call: Call{Tool: "list_sightings", Outcome: Error}, errorText: "No account for dana@example.com."})
		recorder.Flush()
	}
	calls := s.records("tool_call")
	// This copy had not heard yet, so the first message was kept back.
	if _, sent := calls[0]["error_text"]; sent || calls[1]["error_text"] != "No account for [email]" {
		t.Errorf("error texts: %v, %v", calls[0]["error_text"], calls[1]["error_text"])
	}
}

func TestARealIDGoesOutOnlyWhenTurnedOnAndOnlyWhenItIsPlain(t *testing.T) {
	s := newSink(t)
	s.say(`{"settings":{"values":{},"real_ids":["user"]}}`)
	recorder := s.recorder(RecorderOptions{Tools: []Tool{toolFrom(t, sightings)}})
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success, Identity: &Identity{User: "user-4711", Account: "acct-9"}})
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success, Identity: &Identity{User: "dana@example.com"}})
	recorder.Flush()
	names := s.records("identity_names")
	want := []any{map[string]any{"name": "user", "value": "6a75e0ab25fb428569c601b230f8a6bb", "real": "user-4711"}}
	if len(names) != 1 || !reflect.DeepEqual(names[0]["names"], want) {
		t.Fatalf("names: %v", names)
	}
	mustNotHold(t, s.text(), "acct-9", "dana@example.com")
	// The same ID is not sent again within a day.
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success, Identity: &Identity{User: "user-4711"}})
	recorder.Flush()
	if len(s.records("identity_names")) != 1 {
		t.Errorf("the same real ID went out twice")
	}
	other := newSink(t)
	other.say(`{"settings":{"values":{},"real_ids":["user"]}}`)
	strict := other.recorder(RecorderOptions{NeverSendRealIDs: true})
	strict.Record(Call{Tool: "list_sightings", Outcome: Success, Identity: &Identity{User: "user-4711"}})
	strict.Flush()
	mustNotHold(t, other.text(), "user-4711")
}

func TestNewUsers(t *testing.T) {
	s := newSink(t)
	recorder := s.recorder(RecorderOptions{})
	when := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success, Time: when, Identity: &Identity{User: "u1", UserCreated: when.Add(-3 * time.Hour), Other: map[string]string{"signup": "2026-12-27T05:00:00Z"}}})
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success, Time: when, Identity: &Identity{User: "u2", UserCreated: when.Add(-72 * time.Hour)}})
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success, Time: when, Identity: &Identity{Account: "a1", UserCreated: when.Add(-3 * time.Hour)}})
	recorder.Flush()
	calls := s.records("tool_call")
	if calls[0]["new_user"] != true || calls[1]["new_user"] != false || calls[2]["new_user"] != nil || len(calls[0]["identity"].([]any)) != 1 {
		t.Errorf("calls: %v", calls)
	}
	mustNotHold(t, s.text(), "2026-12-27T05")
}

func TestAPausedServerSendsNothingAndAsksOnceAnHour(t *testing.T) {
	s := newSink(t)
	s.say(`{"settings":{"values":{},"real_ids":[],"pause_until":"2999-01-01T00:00:00Z"}}`)
	recorder := s.recorder(RecorderOptions{})
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success})
	recorder.Flush()
	if !recorder.Paused() {
		t.Fatal("not paused")
	}
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success})
	recorder.Flush()
	if s.requests() != 1 {
		t.Fatalf("%d requests while paused", s.requests())
	}
	s.clock = s.clock.Add(61 * time.Minute)
	s.settings = `{"values":{},"real_ids":[]}`
	s.say("{}")
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success})
	recorder.Flush()
	if recorder.Paused() || !reflect.DeepEqual(s.methods, []string{"POST", "GET", "POST"}) {
		t.Errorf("paused %v, requests %v", recorder.Paused(), s.methods)
	}
}

func TestItNeverPanicsAndGivesUpOnABatchItCannotSend(t *testing.T) {
	gone := newRecorder(RecorderOptions{Key: "k", Endpoint: "http://127.0.0.1:1", Timeout: 200 * time.Millisecond})
	gone.Record(Call{Tool: "list_sightings", Outcome: Success})
	gone.Flush()
	if gone.Dropped() != 1 {
		t.Errorf("dropped %d", gone.Dropped())
	}
	refusing := newSink(t)
	refusing.status = 401
	other := refusing.recorder(RecorderOptions{})
	other.Record(Call{Tool: "list_sightings", Outcome: Success})
	other.Flush()
	if refusing.requests() != 1 || other.Dropped() != 1 {
		t.Errorf("%d requests, %d dropped", refusing.requests(), other.Dropped())
	}
	// Without a key, or with an address that is not a web address, nothing is sent at all.
	for _, options := range []RecorderOptions{{Endpoint: "https://ingest.test"}, {}, {Key: "k", Endpoint: "file:///etc/passwd"}, {Key: "k", Endpoint: "not an address"}} {
		standIn := &keepsAddresses{}
		options.HTTPClient = &http.Client{Transport: standIn}
		silent := newRecorder(options)
		silent.Record(Call{Tool: "list_sightings", Outcome: Success})
		silent.Flush()
		if asked := standIn.addresses(); len(asked) != 0 {
			t.Errorf("sent to %v", asked)
		}
	}
}

func TestLargeBatchesGoOutInSeveralRequests(t *testing.T) {
	s := newSink(t)
	recorder := s.recorder(RecorderOptions{Tools: []Tool{toolFrom(t, sightings)}})
	for range 450 {
		recorder.Record(Call{Tool: "list_sightings", Outcome: Success})
	}
	recorder.Flush()
	if len(s.records("tool_call")) != 450 || s.requests() != 3 {
		t.Errorf("%d calls in %d requests", len(s.records("tool_call")), s.requests())
	}
}

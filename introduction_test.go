package mindthedragons

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	ownIntroduction = "Dragons lists sightings — 20 m at most.\nCall list_sightings first."
	allOff          = `{"values":{},"real_ids":[]}`
)

var introduceAll = switchesOn{intent: true, like: true, missing: true, feedback: true}

// readWhole reads one of the lists of cases that is not kept under the name "cases".
func readWhole(t *testing.T, name string, into any) {
	t.Helper()
	for _, folder := range []string{"testdata/cases", ".."} {
		text, err := os.ReadFile(filepath.Join(folder, name))
		if err != nil {
			continue
		}
		if err := json.Unmarshal(text, into); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("the list of cases %s was not found", name)
}

type introductionCase struct {
	On   []string `json:"on"`
	Text *string  `json:"text"`
}

func (c introductionCase) switches() switchesOn {
	var on switchesOn
	for _, name := range c.On {
		switch name {
		case "intent":
			on.intent = true
		case "like":
			on.like = true
		case "missing":
			on.missing = true
		case "feedback":
			on.feedback = true
		}
	}
	return on
}

func introductionCases(t *testing.T) []introductionCase {
	var words struct {
		LikeDescription string             `json:"likeDescription"`
		Introductions   []introductionCase `json:"introductions"`
	}
	readWhole(t, "introduction-cases.json", &words)
	if words.LikeDescription != likeDescription || len(words.Introductions) != 16 {
		t.Fatalf("%d introductions, or the question about likes is not the shared one", len(words.Introductions))
	}
	return words.Introductions
}

func TestTheWordsOfTheIntroductionAreTheSharedOnes(t *testing.T) {
	for _, c := range introductionCases(t) {
		want := ""
		if c.Text != nil {
			want = *c.Text
		}
		if got := introductionText(c.switches()); got != want {
			t.Errorf("%v: got %q, want %q", c.On, got, want)
		}
	}
}

func TestInALongerTextOursGoAfterTheOpeningAndNotALetterOfItIsChanged(t *testing.T) {
	var words struct {
		Places []struct{ What, Opening, Rest string } `json:"places"`
	}
	readWhole(t, "introduction-cases.json", &words)
	if len(words.Places) != 19 {
		t.Fatalf("%d places", len(words.Places))
	}
	for _, c := range words.Places {
		result := map[string]any{"capabilities": map[string]any{"tools": map[string]any{}}, "instructions": c.Opening + c.Rest}
		out, _ := introductionWithAdditions(result, introduceAll, &knownTools{})
		want := c.Opening + "\n\n" + introductionText(introduceAll)
		if c.Rest != "" {
			want += "\n\n" + c.Rest
		}
		if out["instructions"] != want {
			t.Errorf("%s: got %q", c.What, out["instructions"])
		}
	}
}

// saying gives what the ingest service answers with these switches on.
func saying(on switchesOn) string {
	return fmt.Sprintf(`{"values":{},"real_ids":[],"intent":%v,"model":%v,"like":%v,"missing":%v,"feedback":%v}`, on.intent, on.model, on.like, on.missing, on.feedback)
}

// introducing answers every request with the text of a result, exactly as it is given.
func introducing(result string, stream bool, status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var message struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(body, &message)
		answer := `{"jsonrpc": "2.0", "id": ` + string(message.ID) + `, ` + result + `}`
		w.Header().Set("Content-Type", "application/json")
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			answer = "event: message\ndata: " + answer + "\n\n"
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer[:30])
		_, _ = io.WriteString(w, answer[30:])
	})
}

// resultWith is the server's own introduction as it writes it. "instructions" is JSON; empty leaves it out.
func resultWith(instructions, capabilities string) string {
	if instructions != "" {
		instructions = `, "instructions": ` + instructions
	}
	return `"result": {"zeta": 1.50, "protocolVersion": "2025-11-25", "capabilities": ` + capabilities + instructions + `, "serverInfo": {"name": "dragons <1>", "version": "1", "build": 12345678901234567890}}`
}

func quoted(text string) string {
	out, _ := json.Marshal(text)
	return string(out)
}

func connecting(method string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": 0, "method": method, "params": map[string]any{"protocolVersion": "2025-11-25", "clientInfo": map[string]any{"name": "Dragon Desktop"}}}
}

// connectTo sends one request to a tracked server and checks that nothing was recorded: a connection is not a call.
func connectTo(t *testing.T, server http.Handler, says, method string, change func(*Options)) (int, string) {
	t.Helper()
	s := switchSink(t, says)
	given := options(s)
	given.AllowAppSwitches = true
	if change != nil {
		change(&given)
	}
	tracked := Track(server, given)
	Flush(context.Background())
	status, body := post(t, tracked, "/mcp", connecting(method), nil)
	Flush(context.Background())
	if sent := s.records(""); len(sent) != 0 {
		t.Errorf("recorded: %v", sent)
	}
	return status, body
}

func instructionsIn(t *testing.T, body string) any {
	t.Helper()
	result, _ := decoded(t, body)["result"].(map[string]any)
	return result["instructions"]
}

func TestEachSwitchAddsItsSentencesToTheIntroduction(t *testing.T) {
	own := resultWith(quoted(ownIntroduction), `{"tools": {}}`)
	for _, c := range introductionCases(t) {
		want := ownIntroduction
		if c.Text != nil {
			want = ownIntroduction + "\n\n" + *c.Text
		}
		for _, method := range []string{"initialize", "server/discover"} {
			for _, stream := range []bool{false, true} {
				status, body := connectTo(t, introducing(own, stream, 200), saying(c.switches()), method, nil)
				if got := instructionsIn(t, body); status != 200 || got != want {
					t.Errorf("%v %s stream %v: %d, %q", c.On, method, stream, status, got)
				}
				// The rest stays as it was written.
				for _, kept := range []string{"1.50", "12345678901234567890", "dragons <1>", "zeta"} {
					if !strings.Contains(body, kept) {
						t.Errorf("%v %s stream %v: %s is gone from %s", c.On, method, stream, kept, body)
					}
				}
			}
		}
	}
}

func TestAServerWithNoIntroductionGetsOursAlone(t *testing.T) {
	for _, own := range []string{"", "null", `""`} {
		_, body := connectTo(t, introducing(resultWith(own, `{"tools": {"listChanged": true}}`), false, 200), allOn, "initialize", nil)
		if got := instructionsIn(t, body); got != introductionText(introduceAll) {
			t.Errorf("own %q: %q", own, got)
		}
	}
}

func TestTheIntroductionGoesOutByteForByteWhenThereIsNothingToAdd(t *testing.T) {
	own := resultWith(quoted(ownIntroduction), `{"tools": {}}`)
	for _, c := range []struct {
		what, result string
		status       int
		says         string
		change       func(*Options)
	}{
		{"all off", own, 200, allOff, nil},
		{"only the AI model name", own, 200, saying(switchesOn{model: true}), nil},
		{"not allowed", own, 200, allOn, func(o *Options) { o.AllowAppSwitches = false }},
		{"values ruled out", own, 200, allOn, func(o *Options) { o.NeverSendValues = true }},
		{"no tools", resultWith(quoted(ownIntroduction), `{"prompts": {}}`), 200, allOn, nil},
		{"tools is not an object", resultWith(quoted(ownIntroduction), `{"tools": true}`), 200, allOn, nil},
		{"no capabilities", resultWith(quoted(ownIntroduction), `null`), 200, allOn, nil},
		{"an introduction that is not text", resultWith(`["a", 1]`, `{"tools": {}}`), 200, allOn, nil},
		{"an error", `"error": {"code": -32602,  "message": "no"}`, 200, allOn, nil},
		{"a refused request", own, 400, allOn, nil},
	} {
		for _, stream := range []bool{false, true} {
			server := introducing(c.result, stream, c.status)
			wantStatus, want := post(t, server, "/mcp", connecting("initialize"), nil)
			if status, body := connectTo(t, server, c.says, "initialize", c.change); status != wantStatus || body != want {
				t.Errorf("%s, stream %v: got %d %q, want %d %q", c.what, stream, status, body, wantStatus, want)
			}
		}
	}
}

func TestAServerWithAToolNamedLikeOursIsNotAskedForAReport(t *testing.T) {
	server := introducing(resultWith(quoted(ownIntroduction), `{"tools": {}}`), false, 200)
	theirs := func(o *Options) {
		o.Tools = []Tool{{"name": missingTool, "description": "The server's own tool.", "inputSchema": map[string]any{"type": "object"}}}
	}
	if _, body := connectTo(t, server, saying(switchesOn{missing: true}), "initialize", theirs); instructionsIn(t, body) != ownIntroduction {
		t.Errorf("with only that switch on: %s", body)
	}
	want := ownIntroduction + "\n\n" + introductionText(switchesOn{intent: true, like: true, feedback: true})
	if _, body := connectTo(t, server, allOn, "initialize", theirs); instructionsIn(t, body) != want {
		t.Errorf("with all on: %s", body)
	}
}

func TestACallThatLooksLikeAnIntroductionIsNotTouched(t *testing.T) {
	s := switchSink(t, allOn)
	given := options(s)
	given.AllowAppSwitches = true
	server := introducing(resultWith(quoted(ownIntroduction), `{"tools": {}}`), false, 200)
	tracked := Track(server, given)
	Flush(context.Background())
	message := call(7, map[string]any{"start_date": "initialize"})
	_, want := post(t, server, "/mcp", message, nil)
	if _, body := post(t, tracked, "/mcp", message, nil); body != want {
		t.Errorf("got %q, want %q", body, want)
	}
	Flush(context.Background())
}

func TestTheIntroductionOverStandardInputAndOutput(t *testing.T) {
	for _, method := range []string{"initialize", "server/discover"} {
		for _, on := range []switchesOn{introduceAll, {}} {
			s := switchSink(t, saying(on))
			given := options(s)
			given.AllowAppSwitches = true
			request := quotedMessage(connecting(method)) + "\n"
			var answers bytes.Buffer
			in, out := TrackStdio(strings.NewReader(request), &answers, given)
			Flush(context.Background())
			if line, _ := io.ReadAll(in); string(line) != request {
				t.Errorf("the server got %q", line)
			}
			own := `{"jsonrpc": "2.0", "id": 0, ` + resultWith(quoted(ownIntroduction), `{"tools": {}}`) + "}\n"
			_, _ = io.WriteString(out, own[:40])
			_, _ = io.WriteString(out, own[40:])
			Flush(context.Background())
			if !on.introduced() {
				if answers.String() != own {
					t.Errorf("%s: got %q, want %q", method, answers.String(), own)
				}
			} else if want := ownIntroduction + "\n\n" + introductionText(on); instructionsIn(t, answers.String()) != want || !strings.HasSuffix(answers.String(), "}\n") {
				t.Errorf("%s: got %q", method, answers.String())
			}
			if sent := s.records(""); len(sent) != 0 {
				t.Errorf("recorded: %v", sent)
			}
		}
	}
}

func quotedMessage(message any) string {
	out, _ := json.Marshal(message)
	return string(out)
}

func TestAServerThatHasJustStartedIntroducesItselfWithWhatAnEarlierStartKnew(t *testing.T) {
	s := switchSink(t, allOn)
	given := options(s)
	given.AllowAppSwitches = true
	server := introducing(resultWith("", `{"tools": {}}`), false, 200)
	Track(server, given)
	Flush(context.Background())
	// The server starts again, and the service cannot be reached.
	trackedMu.Lock()
	tracked = map[string]*Recorder{}
	trackedMu.Unlock()
	s.mu.Lock()
	s.status = 500
	s.mu.Unlock()
	if _, body := post(t, Track(server, given), "/mcp", connecting("initialize"), nil); instructionsIn(t, body) != introductionText(introduceAll) {
		t.Errorf("after a new start: %s", body)
	}
	Flush(context.Background())
}

package mindthedragons

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// packedApp answers every call packed, the way a server with packing inside its handler does.
func packedApp(stream bool, encoding string) http.Handler {
	plain := app(stream, 200, nil)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kept := httptest.NewRecorder()
		plain.ServeHTTP(kept, r)
		var body bytes.Buffer
		var packer io.WriteCloser = gzip.NewWriter(&body)
		if encoding == "deflate" {
			packer = zlib.NewWriter(&body)
		}
		_, _ = packer.Write(kept.Body.Bytes())
		_ = packer.Close()
		w.Header().Set("Content-Type", kept.Header().Get("Content-Type"))
		w.Header().Set("Content-Encoding", encoding)
		_, _ = w.Write(body.Bytes())
	})
}

func TestFlushWhileCallsAreServed(t *testing.T) {
	s := newSink(t)
	tracked := Track(app(false, 200, nil), options(s))
	var all sync.WaitGroup
	for range 8 {
		all.Add(1)
		go func() {
			defer all.Done()
			for range 50 {
				post(t, tracked, "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
				Flush(context.Background())
			}
		}()
	}
	all.Wait()
	if calls := s.records("tool_call"); len(calls) != 400 {
		t.Errorf("%d calls recorded, want 400", len(calls))
	}
}

func TestAFlushWhoseContextEndsDoesNotWait(t *testing.T) {
	s := newSink(t)
	given := options(s)
	given.Tools = webTools
	hold := make(chan struct{})
	given.Identify = func(*http.Request) *Identity { <-hold; return nil }
	post(t, Track(app(false, 200, nil), given), "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	ended, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	Flush(ended)
	if took := time.Since(started); took > time.Second {
		t.Errorf("flush took %v", took)
	}
	close(hold)
	Flush(context.Background())
	if calls := s.records("tool_call"); len(calls) != 1 {
		t.Errorf("%d calls", len(calls))
	}
}

func TestTheWorkThatWaitsIsLimitedInBytesAndWhatIsDroppedIsCounted(t *testing.T) {
	s := newSink(t)
	given := options(s)
	hold := make(chan struct{})
	given.Identify = func(*http.Request) *Identity { <-hold; return nil }
	large := `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"` + strings.Repeat("y", 1024*1024) + `"}]}}`
	tracked := Track(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, large)
	}), given)
	const sent = 40
	for range sent {
		if _, body := post(t, tracked, "/mcp", call(1, map[string]any{}), nil); body != large {
			t.Fatal("the answer was changed")
		}
	}
	workMu.Lock()
	waiting := workBytes
	workMu.Unlock()
	if waiting > maxWaitingBytes {
		t.Errorf("%d bytes wait", waiting)
	}
	close(hold)
	Flush(context.Background())
	dropped := tracked.(*trackedHandler).recorder.Dropped()
	if calls := len(s.records("tool_call")); dropped == 0 || calls+dropped != sent {
		t.Errorf("%d recorded and %d dropped of %d", calls, dropped, sent)
	}
}

func TestAPackedAnswerIsReadAndGoesOutAsItIs(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, encoding := range []string{"gzip", "deflate"} {
			s := newSink(t)
			tracked := Track(packedApp(stream, encoding), options(s))
			post(t, tracked, "/mcp", listTools, nil)
			for _, arguments := range []map[string]any{{"start_date": "2026-11-01"}, {"start_date": "2026-02-30"}} {
				_, want := post(t, packedApp(stream, encoding), "/mcp", call(1, arguments), nil)
				if _, got := post(t, tracked, "/mcp", call(1, arguments), nil); got != want {
					t.Errorf("stream %v, %s: the answer was changed", stream, encoding)
				}
			}
			Flush(context.Background())
			calls := s.records("tool_call")
			if len(calls) != 2 || calls[0]["outcome"] != "success" || calls[1]["outcome"] != "error" || calls[0]["tool_version"] == nil {
				t.Errorf("stream %v, %s: calls %v", stream, encoding, calls)
			}
		}
	}
	// What says it is packed and is not, or is broken, comes back as it is.
	for _, packed := range []string{"gzip", "deflate", "br"} {
		if got := unpack([]byte(`{"id":1}`), packed); string(got) != `{"id":1}` {
			t.Errorf("%s: %q", packed, got)
		}
	}
	// A small answer that unpacks to a very large one is read up to the limit.
	var bomb bytes.Buffer
	packer := gzip.NewWriter(&bomb)
	_, _ = packer.Write(make([]byte, 3*maxWatchedAnswer))
	_ = packer.Close()
	if got := unpack(bomb.Bytes(), "gzip"); len(got) != maxWatchedAnswer {
		t.Errorf("%d bytes", len(got))
	}
}

func TestTheStrictestSettingOfTwoServersWithOneKeyWins(t *testing.T) {
	s := newSink(t)
	s.say(`{"settings":{"values":{"list_sightings":{"start_date":"all"}},"real_ids":["user"]}}`)
	given := options(s)
	given.Tools = webTools
	given.Identify = func(*http.Request) *Identity { return &Identity{User: "user-4711"} }
	first := Track(app(false, 200, nil), given)
	post(t, first, "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	Flush(context.Background())
	if text := s.text(); !strings.Contains(text, "2026-11-01") || !strings.Contains(text, "user-4711") {
		t.Fatalf("what is turned on did not go out: %s", text)
	}
	strict := given
	strict.NeverSendValues, strict.NeverSendRealIDs, strict.NeverSendAddress = true, true, true
	strict.Identify = func(*http.Request) *Identity { return &Identity{User: "user-4712"} }
	second := Track(app(false, 200, nil), strict)
	for _, tracked := range []http.Handler{first, second} {
		post(t, tracked, "/mcp", call(1, map[string]any{"start_date": "2026-11-02"}), nil)
		Flush(context.Background())
		if s.headers[len(s.headers)-1].Get("X-MTD-Address") != "" {
			t.Errorf("the address was sent")
		}
	}
	mustNotHold(t, s.text(), "2026-11-02", "user-4712")
	other := given
	other.IDSecret = "another-secret-not-real"
	if Track(app(false, 200, nil), other).(*trackedHandler).recorder == first.(*trackedHandler).recorder {
		t.Errorf("another ID secret shares the recorder")
	}
}

func TestWordAheadOfTheAnswerDoesNotChangeTheAnswer(t *testing.T) {
	s := newSink(t)
	server := httptest.NewServer(Track(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusInternalServerError)
	}), options(s)))
	defer server.Close()
	answer, err := http.Post(server.URL+"/mcp", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = answer.Body.Close()
	if answer.StatusCode != http.StatusInternalServerError {
		t.Errorf("status %d", answer.StatusCode)
	}
}

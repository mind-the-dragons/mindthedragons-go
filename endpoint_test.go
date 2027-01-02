package mindthedragons

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
)

const (
	keyInTheWrongPlace = "mtd_a_key_in_the_wrong_place"
	endpointLine       = `Mind the Dragons: the "endpoint" setting is not a web address, so nothing is sent. Leave it out, or use https://ingest.mindthedragons.com` + "\n"
)

// onlyThisComputer refuses every request to another computer, and notes that it was tried. TestMain
// puts it in the place of Go's usual way out, and fails the run when anything was noted.
type onlyThisComputer struct {
	http.RoundTripper
	mu    sync.Mutex
	hosts []string
}

var blocked = &onlyThisComputer{}

func (o *onlyThisComputer) RoundTrip(request *http.Request) (*http.Response, error) {
	if host := request.URL.Hostname(); host != "127.0.0.1" && host != "localhost" && host != "::1" {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.hosts = append(o.hosts, host)
		return nil, errors.New("no test may reach another computer")
	}
	return o.RoundTripper.RoundTrip(request)
}

func (o *onlyThisComputer) tried() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.hosts...)
}

// keepsAddresses stands in for the network: it notes the address of each request and answers it itself.
type keepsAddresses struct {
	mu   sync.Mutex
	seen []string
}

func (k *keepsAddresses) RoundTrip(request *http.Request) (*http.Response, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.seen = append(k.seen, request.URL.String())
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: request}, nil
}

func (k *keepsAddresses) addresses() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.seen...)
}

// said gives what goes to standard error and to standard output while something runs.
func said(t *testing.T, run func()) (string, string) {
	t.Helper()
	keptErr, keptOut, keptOnce := os.Stderr, os.Stdout, &toldAboutEndpoint
	*keptOnce = sync.Once{}
	errReader, errWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outReader, outWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr, os.Stdout = errWriter, outWriter
	func() {
		defer func() { os.Stderr, os.Stdout = keptErr, keptOut }()
		run()
	}()
	_, _ = errWriter.Close(), outWriter.Close()
	errText, _ := io.ReadAll(errReader)
	outText, _ := io.ReadAll(outReader)
	return string(errText), string(outText)
}

func TestEveryAddressInTheSharedListOfCases(t *testing.T) {
	var cases []struct {
		Given   *string `json:"given"`
		SendsTo *string `json:"sendsTo"`
	}
	readWhole(t, "endpoint-cases.json", &cases)
	if len(cases) < 20 {
		t.Fatalf("only %d cases", len(cases))
	}
	said(t, func() {
		for _, c := range cases {
			given, want := "", ""
			if c.Given != nil {
				given = *c.Given
			}
			if c.SendsTo != nil {
				want = *c.SendsTo
			}
			if got, ok := cleanEndpoint(given); got != want || ok != (c.SendsTo != nil) {
				t.Errorf("%q: got %q %v, want %q", given, got, ok, want)
			}
		}
		// Letters that only look like the right ones, line breaks, and texts that are too long.
		for _, given := range []string{"http\u017f://example.test", "https://\u212aey.example.test", "https://example.test\n\n.x", "https://example.test\xff", strings.Repeat("a.", 400) + "b", strings.Repeat("a-", 100_000)} {
			if got, ok := cleanEndpoint(given); ok {
				t.Errorf("%.40q is used as %.40q", given, got)
			}
		}
	})
}

func TestWithOnlyAKeyRecordsGoToTheUsualAddress(t *testing.T) {
	// Everything goes to the stand-in. Nothing reaches the network.
	standIn := &keepsAddresses{}
	client := &http.Client{Transport: standIn}
	tracked := Track(app(false, 200, nil), Options{Key: "only-a-key", HTTPClient: client, AllowAppSwitches: true})
	post(t, tracked, "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	// The tools are not known yet, so this call is recorded once they are.
	post(t, tracked, "/mcp", listTools, nil)
	post(t, tracked, "/mcp", call(2, map[string]any{"start_date": "2026-11-01"}), nil)
	own := newRecorder(RecorderOptions{Key: "only-a-key-either", HTTPClient: client})
	own.Record(Call{Tool: "list_sightings", Outcome: Success})
	own.Flush()
	Flush(context.Background())
	kinds := map[string]bool{}
	for _, address := range standIn.addresses() {
		kinds[address] = true
	}
	if !reflect.DeepEqual(kinds, map[string]bool{"https://ingest.mindthedragons.com/v1/records": true, "https://ingest.mindthedragons.com/v1/settings": true}) {
		t.Errorf("sent to %v", kinds)
	}
}

func TestTheSameAddressWrittenInTwoWaysIsOneRecorder(t *testing.T) {
	client := &http.Client{Transport: &keepsAddresses{}}
	one := Track(app(false, 200, nil), Options{Key: "two-ways", Endpoint: "HTTP://two-ways.test:80/", HTTPClient: client}).(*trackedHandler)
	other := Track(app(false, 200, nil), Options{Key: "two-ways", Endpoint: "two-ways.test", HTTPClient: client}).(*trackedHandler)
	if one.recorder != other.recorder || one.options.Endpoint != "https://two-ways.test" {
		t.Errorf("two recorders, or %q", one.options.Endpoint)
	}
}

func TestAWrongAddressSendsNothingNeverBreaksTheServerAndIsSaidOnce(t *testing.T) {
	standIn := &keepsAddresses{}
	wrong := Options{Key: "k", Endpoint: keyInTheWrongPlace, HTTPClient: &http.Client{Transport: standIn}, AllowAppSwitches: true}
	plain := app(false, 200, nil)
	wantStatus, want := post(t, plain, "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil)
	onError, onOutput := said(t, func() {
		for range 3 {
			tracked := Track(plain, wrong)
			if _, wrapped := tracked.(*trackedHandler); wrapped {
				t.Errorf("the handler was wrapped")
			}
			if status, body := post(t, tracked, "/mcp", call(1, map[string]any{"start_date": "2026-11-01"}), nil); status != wantStatus || body != want {
				t.Errorf("got %d %q", status, body)
			}
		}
		var out strings.Builder
		in, writer := TrackStdio(strings.NewReader("a line\n"), &out, wrong)
		line, _ := io.ReadAll(in)
		_, _ = writer.Write(line)
		if out.String() != "a line\n" {
			t.Errorf("the line became %q", out.String())
		}
		own := newRecorder(RecorderOptions{Key: "k", Endpoint: "ftp://ingest.test", HTTPClient: wrong.HTTPClient})
		own.Record(Call{Tool: "list_sightings", Outcome: Success})
		own.refresh()
		own.Flush()
		Flush(context.Background())
	})
	if onError != endpointLine || onOutput != "" {
		t.Errorf("standard error %q, standard output %q", onError, onOutput)
	}
	if asked := standIn.addresses(); len(asked) != 0 {
		t.Errorf("sent to %v", asked)
	}
}

func TestAWrongAddressDoesNoHarmWithoutAStandardError(t *testing.T) {
	kept := os.Stderr
	defer func() { os.Stderr = kept }()
	closed, err := os.CreateTemp(t.TempDir(), "closed")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	for _, missing := range []*os.File{nil, closed} {
		toldAboutEndpoint = sync.Once{}
		os.Stderr = missing
		if _, ok := cleanEndpoint(keyInTheWrongPlace); ok {
			t.Errorf("a key is used as an address")
		}
	}
}

// A redirect is not followed, so the key and the records never go to another address.
func TestARedirectIsNotFollowed(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path]++
		mu.Unlock()
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer service.Close()
	recorder := newRecorder(RecorderOptions{Key: "k", Endpoint: service.URL})
	recorder.Record(Call{Tool: "list_sightings", Outcome: Success})
	recorder.Flush()
	mu.Lock()
	defer mu.Unlock()
	if seen["/v1/records"] == 0 || seen["/elsewhere"] != 0 {
		t.Errorf("asked for %v", seen)
	}
}

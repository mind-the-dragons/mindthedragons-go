package mindthedragons

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readCases reads one of the lists of cases that every Hatchling and the ingest service share.
func readCases(t *testing.T, name string, into any) {
	t.Helper()
	for _, folder := range []string{"testdata/cases", ".."} {
		text, err := os.ReadFile(filepath.Join(folder, name))
		if err != nil {
			continue
		}
		var file struct {
			Cases json.RawMessage `json:"cases"`
		}
		if err := json.Unmarshal(text, &file); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(file.Cases, into); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("the list of cases %s was not found", name)
}

func TestValuesAgainstTheSharedCases(t *testing.T) {
	var cases []struct {
		Name  string   `json:"name"`
		Parts []string `json:"parts"`
		Want  *string  `json:"want"`
	}
	readCases(t, "safe-value-cases.json", &cases)
	if len(cases) < 100 {
		t.Fatalf("only %d cases", len(cases))
	}
	for _, c := range cases {
		want := ""
		if c.Want != nil {
			want = *c.Want
		}
		if got := safeValue(c.Name, strings.Join(c.Parts, "")); got != want {
			t.Errorf("%q %q: got %q, want %q", c.Name, c.Parts, got, want)
		}
	}
}

func TestReasonsAgainstTheSharedCases(t *testing.T) {
	var cases []struct {
		Parts []string `json:"parts"`
		Want  *string  `json:"want"`
	}
	readCases(t, "safe-reason-cases.json", &cases)
	if len(cases) < 30 {
		t.Fatalf("only %d cases", len(cases))
	}
	for _, c := range cases {
		want := ""
		if c.Want != nil {
			want = *c.Want
		}
		if got := safeReason(strings.Join(c.Parts, "")); got != want {
			t.Errorf("%q: got %q, want %q", c.Parts, got, want)
		}
	}
}

func TestModelNamesAgainstTheSharedCases(t *testing.T) {
	var cases []struct {
		Parts []string `json:"parts"`
		Want  *string  `json:"want"`
	}
	readCases(t, "model-name-cases.json", &cases)
	if len(cases) < 30 {
		t.Fatalf("only %d cases", len(cases))
	}
	for _, c := range cases {
		want := ""
		if c.Want != nil {
			want = *c.Want
		}
		if got := safeModel(strings.Join(c.Parts, "")); got != want {
			t.Errorf("%q: got %q, want %q", c.Parts, got, want)
		}
	}
}

func TestPlainIDsAgainstTheSharedCases(t *testing.T) {
	var cases []struct {
		Parts []string `json:"parts"`
		Want  bool     `json:"want"`
	}
	readCases(t, "plain-id-cases.json", &cases)
	if len(cases) < 30 {
		t.Fatalf("only %d cases", len(cases))
	}
	for _, c := range cases {
		if got := plainID(strings.Join(c.Parts, "")); got != c.Want {
			t.Errorf("%q: got %v, want %v", c.Parts, got, c.Want)
		}
	}
}

func TestAddressesAgainstTheSharedCases(t *testing.T) {
	var cases []struct {
		Seen string `json:"seen"`
		Sent string `json:"sent"`
	}
	readCases(t, "address-cases.json", &cases)
	if len(cases) < 30 {
		t.Fatalf("only %d cases", len(cases))
	}
	for _, c := range cases {
		if got := publicAddress(c.Seen); got != c.Sent {
			t.Errorf("%q: got %q, want %q", c.Seen, got, c.Sent)
		}
	}
}

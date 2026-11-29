package enforce

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"purser-hook/internal/contextio"
)

func TestCodeMapNativeExtractorPanicDegradesOnlyThatFile(t *testing.T) {
	repo, state := nativeMapRepo(t, map[string]string{"panic.js": "odd source", "valid.go": "package valid\n"})
	extractors := map[string]codeMapSymbolExtractor{
		"javascript": func([]byte) ([]codeMapSymbol, error) { panic("parser panic") },
		"go": func([]byte) ([]codeMapSymbol, error) {
			return []codeMapSymbol{{Line: 1, Kind: "function", Name: "Valid", Signature: "func Valid()"}}, nil
		},
	}
	_, status := refreshCodeMapNative(repo, state, time.Second, extractors, nil)
	if status != "FRESH" {
		t.Fatalf("code map status = %s, want FRESH", status)
	}
	manifestPath := filepath.Join(state, "projects", contextio.ProjectKey(repo), "code-map", "manifest.json")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Entries map[string]codeMapNativeEntry `json:"entries"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if got := manifest.Entries["panic.js"]; got.Coverage != "unavailable" {
		t.Fatalf("panicking file coverage = %q, want unavailable", got.Coverage)
	}
	if got := manifest.Entries["valid.go"]; got.Coverage != "native" || len(got.Symbols) != 1 || got.Symbols[0][2] != "Valid" {
		t.Fatalf("other file was not extracted natively: %#v", got)
	}
}

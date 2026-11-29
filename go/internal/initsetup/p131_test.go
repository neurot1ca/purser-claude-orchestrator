package initsetup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"purser-hook/internal/contextio"
)

func TestP131RemoveMultilineCoderRoutesPreservesCRLFAndFollowingKeys(t *testing.T) {
	input := "[coding]\r\nroutes = {\r\n  normal = [\r\n    \"one\",\r\n    \"\"\"two\r\n] still text\"\"\"\r\n  ]\r\n}\r\ncoder_agent = \"claude\"\r\n\r\n[reviewer]\r\nselected = { model = \"x\" }\r\n"
	got := removeCoderRoutes(input)
	if strings.Contains(got, "routes =") || strings.Contains(got, "still text") || !strings.Contains(got, "coder_agent = \"claude\"\r\n") || !strings.Contains(got, "[reviewer]\r\n") {
		t.Fatalf("route removal corrupted following TOML: %q", got)
	}
}

func TestP131UpsertAndRemoveKeyConsumeMultilineValues(t *testing.T) {
	input := "[trust]\r\npaths = [\r\n  \"one\",\r\n  \"\"\"two\r\n] inside string\"\"\"\r\n]\r\nkeep = true\r\n[reviewer]\r\nselected = {\r\n model = \"old\",\r\n effort = \"low\"\r\n}\r\n"
	got := upsert(input, "trust", "paths", "[\"new\"]", "\r\n")
	if strings.Contains(got, "inside string") || !strings.Contains(got, "paths = [\"new\"]\r\nkeep = true\r\n") {
		t.Fatalf("upsert left part of old multiline value: %q", got)
	}
	got = removeKey(got, "reviewer", "selected", "\r\n")
	if strings.Contains(got, "effort = \"low\"") || !strings.Contains(got, "[reviewer]\r\n") {
		t.Fatalf("key removal left part of multiline value: %q", got)
	}
}

func TestP131AgyCoderEffortUsesRequestedValue(t *testing.T) {
	text := ""
	if err := editConfig(&text, map[string]any{}, "", options{coder: "agy", model: "gemini-3.8-flash-high", effort: "high"}, "\n"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, `effort = "high"`) {
		t.Fatalf("agy routes ignored requested effort: %s", text)
	}
}

func TestP131GitignoreArtifactsLiveInStateDirectory(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	path := filepath.Join(root, ".gitignore")
	if err := os.WriteFile(path, []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateGitignoreLocked(path, func([]byte) ([]byte, error) { return []byte("new\n"), nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
		t.Fatalf("repository lockfile exists: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != ".gitignore" {
		t.Fatalf("repository artifacts = %#v", entries)
	}
	entries, err = os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 2 {
		t.Fatalf("state artifacts missing lock or backup: %#v", entries)
	}
}

func TestP131WriteCursorModelsPreservesOtherAgents(t *testing.T) {
	state := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	cachePath := filepath.Join(state, "model-resolution.json")
	if err := os.WriteFile(cachePath, []byte(`{"agents":{"agy":["gemini-3.8-flash-high"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := contextio.LockFile(cachePath + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		writeCursorModels([]string{"claude-sonnet-4-5"})
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("cache writer bypassed model-resolution lock")
	case <-time.After(100 * time.Millisecond):
	}
	if err := lock(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cache writer did not finish after lock release")
	}
	var cache struct {
		Agents map[string][]string `json:"agents"`
	}
	raw, err := os.ReadFile(cachePath)
	if err != nil || json.Unmarshal(raw, &cache) != nil {
		t.Fatalf("read cache: %v", err)
	}
	if strings.Join(cache.Agents["agy"], ",") != "gemini-3.8-flash-high" || strings.Join(cache.Agents["cursor"], ",") != "claude-sonnet-4-5" {
		t.Fatalf("cache agents = %#v", cache.Agents)
	}
}

package enforce

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPreDecisionNilRootSkipsFallbackQuestion(t *testing.T) {
	scratch := preTempDir(t)
	home, codexHome := filepath.Join(scratch, "home"), filepath.Join(scratch, "codex")
	cwd, state := filepath.Join(scratch, "outside-git"), filepath.Join(scratch, "state")
	for _, dir := range []string{home, codexHome, cwd} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(scratch))
	if root, _ := resolveCandidate(cwd); root != nil {
		t.Fatalf("test cwd unexpectedly resolved to git root %q", *root)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOMEDRIVE", "")
	t.Setenv("HOMEPATH", "")
	t.Setenv("CODEX_HOME", codexHome)
	pluginRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PLUGIN_ROOT", pluginRoot)
	if err := os.MkdirAll(filepath.Join(home, ".orchestrator"), 0700); err != nil {
		t.Fatal(err)
	}
	config := "[coding]\ncoder_agent = \"codex\"\n\n[fallback]\nagent = \"agy\"\nmodel = \"gemini-3.8-flash-high\"\nfamily = \"google\"\n"
	if err := os.WriteFile(filepath.Join(home, ".orchestrator", "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	snapshot := map[string]any{"timestamp": now.Format(time.RFC3339Nano), "payload": map[string]any{"rate_limits": map[string]any{
		"primary": map[string]any{"window_minutes": 300, "used_percent": 96, "resets_at": now.Add(time.Hour).Unix()},
	}}}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	quotaPath := filepath.Join(codexHome, "sessions", now.Format("2006"), now.Format("01"), now.Format("02"), "rollout-quota.jsonl")
	if err := os.MkdirAll(filepath.Dir(quotaPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(quotaPath, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	event := map[string]any{
		"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex", "session_id": "nil-root-session",
		"tool_use_id": "nil-root-use", "cwd": cwd,
		"tool_input": map[string]any{"cwd": cwd, "prompt": "ORCH|task=nil-root|phase=implementation|route=subtle|scope=src\nDo the work."},
	}
	response, err := Pre(event, state)
	if err != nil {
		t.Fatal(err)
	}
	reason := stringValue(mapValue(response["hookSpecificOutput"])["permissionDecisionReason"])
	if !strings.HasPrefix(reason, "LOW_CODEX_QUOTA:") {
		t.Fatalf("nil-root fallback changed quota decision or failed: %#v", response)
	}
}

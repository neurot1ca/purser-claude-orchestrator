package enforce

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestP103PreApplyValidatesJobIDAndResolvedState(t *testing.T) {
	root := t.TempDir()
	id := strings.Repeat("a", 64)
	jobDir := filepath.Join(root, "codex_exec_mcp", "jobs")
	if err := os.MkdirAll(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeJob := func(state string) {
		t.Helper()
		data, _ := json.Marshal(map[string]any{"jobId": id, "applyState": state})
		if err := os.WriteFile(filepath.Join(jobDir, id+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	apply := func(jobID string) map[string]any {
		return preApply(map[string]any{"tool_input": map[string]any{"jobId": jobID, "resolved": true}}, root)
	}
	if got := mapValue(mapValue(apply("../outside")["hookSpecificOutput"]))["permissionDecision"]; got != "deny" {
		t.Fatalf("traversal job id decision = %v", got)
	}
	writeJob("applied")
	if got := mapValue(mapValue(apply(id)["hookSpecificOutput"]))["permissionDecision"]; got != "deny" {
		t.Fatalf("resolved applied job decision = %v", got)
	}
	writeJob("conflict")
	subagent := preApply(map[string]any{"agent_id": "agent-1", "tool_input": map[string]any{"jobId": id, "resolved": true}}, root)
	if got := mapValue(subagent["hookSpecificOutput"])["permissionDecision"]; got != "deny" {
		t.Fatalf("subagent resolved conflict job decision = %v", got)
	}
	if got := apply(id); len(got) != 0 {
		t.Fatalf("resolved conflict job should be allowed without a denial response: %#v", got)
	}
}

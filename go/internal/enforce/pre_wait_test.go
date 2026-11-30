package enforce

import "testing"

func TestPreWaitAllowsOnlyReadOnlyWait(t *testing.T) {
	for _, tool := range []string{"mcp__plugin_purser_codex-main__codex_wait", "mcp__codex-main__codex_wait",
		"mcp__plugin_purser_codex-main__codex_waitExtra", "mcp__other__codex_wait"} {
		got, err := Pre(map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool}, t.TempDir())
		allowed := stringValue(mapValue(got["hookSpecificOutput"])["permissionDecision"]) == "allow"
		if err != nil || allowed != (tool == "mcp__plugin_purser_codex-main__codex_wait" || tool == "mcp__codex-main__codex_wait") {
			t.Fatalf("%s: response=%v error=%v", tool, got, err)
		}
	}
}

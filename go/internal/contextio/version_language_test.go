package contextio

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVersionUpdateInstructionUsesUserLanguage(t *testing.T) {
	if got := lifecycleGuidance(map[string]any{"version_pending": map[string]any{"version": "9.9.9"}}); !strings.Contains(got, "in the user's language") {
		t.Fatalf("SessionStart version instruction missing user's language: %s", got)
	}

	root, home, repo := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PURSER_STATE_DIR", root)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	session := "version-language"
	statePath := filepath.Join(root, "projects", repositoryProjectKey(repo), "telemetry", "compaction_advisor.json")
	if err := writeAdvisorState(statePath, map[string]any{"session_id": session, "version_pending": map[string]any{"version": "9.9.9"}}); err != nil {
		t.Fatal(err)
	}
	text := func(role, value string) map[string]any {
		return map[string]any{"type": role, "message": map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": value}}}}
	}
	records := []map[string]any{
		text("user", "devam"),
		text("assistant", "Devam ediyorum."),
	}
	var transcript strings.Builder
	for _, record := range records {
		line, _ := json.Marshal(record)
		transcript.Write(line)
		transcript.WriteString("\n")
	}
	transcriptPath := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(transcriptPath, []byte(transcript.String()), 0600); err != nil {
		t.Fatal(err)
	}
	out := Stop(map[string]any{"cwd": repo, "session_id": session, "transcript_path": transcriptPath, "last_assistant_message": "Devam ediyorum."}, time.Now())
	if !strings.Contains(string(out), "in the user's language") {
		t.Fatalf("Stop version instruction missing user's language: %s", out)
	}
}

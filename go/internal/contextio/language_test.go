package contextio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNoticeLanguagePhrase(t *testing.T) {
	if got := noticeLanguagePhrase("Turkish"); got != "in Turkish" {
		t.Fatalf("known language phrase = %q, want %q", got, "in Turkish")
	}
	if got := noticeLanguagePhrase(""); got != "in the user's language (English if unclear)" {
		t.Fatalf("unknown language phrase = %q, want English fallback", got)
	}
}

func TestSessionStartLanguageFallback(t *testing.T) {
	tests := []struct {
		name    string
		global  string
		project string
		want    string
		avoid   string
	}{
		{name: "global language", global: "Turkish", want: "Reply to the user in Turkish."},
		{name: "project language wins", global: "Turkish", project: "User language: German\n", want: "Reply to the user in German"},
		{name: "project English suppresses global instruction", global: "Turkish", project: "User language: English\n", avoid: "Reply to the user in Turkish"},
		{name: "no recorded language", want: "Reply in the language the user writes in."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateRoot := t.TempDir()
			t.Setenv("PURSER_STATE_DIR", stateRoot)
			repo := updateSessionTestRepo(t)
			if tt.global != "" {
				RecordUserLanguage(stateRoot, tt.global)
			}
			if tt.project != "" {
				handoff := filepath.Join(stateRoot, "projects", repositoryProjectKey(repo), "telemetry", "purser-handoff.md")
				if err := os.MkdirAll(filepath.Dir(handoff), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(handoff, []byte(tt.project), 0600); err != nil {
					t.Fatal(err)
				}
			}
			context := string(SessionStart(map[string]any{
				"hook_event_name": "SessionStart", "session_id": "language-test", "source": "startup", "cwd": repo,
			}))
			if !strings.Contains(context, tt.want) {
				t.Fatalf("SessionStart context %q does not contain %q", context, tt.want)
			}
			if tt.avoid != "" && strings.Contains(context, tt.avoid) {
				t.Fatalf("SessionStart context %q contains %q", context, tt.avoid)
			}
		})
	}
}

func TestRecordUserLanguageAcceptsEnglishAndIgnoresPlaceholders(t *testing.T) {
	root := t.TempDir()
	RecordUserLanguage(root, "English")
	RecordUserLanguage(root, "<language>")
	if got := lastUserLanguage(root); got != "English" {
		t.Fatalf("lastUserLanguage() = %q, want English", got)
	}
}

func TestMissingSessionHandoffUsesOnlyProjectLanguage(t *testing.T) {
	for _, source := range []string{"legacy", "newest session"} {
		t.Run(source, func(t *testing.T) {
			root, repo := t.TempDir(), updateSessionTestRepo(t)
			t.Setenv("PURSER_STATE_DIR", root)
			project := repositoryProjectKey(repo)
			other := filepath.Join(root, "projects", project, "telemetry", "purser-handoff.md")
			if source == "newest session" {
				older := sessionHandoffPath(root, project, "older-session")
				if err := os.WriteFile(older, []byte("User language: Turkish\n"), 0600); err != nil {
					t.Fatal(err)
				}
				setHandoffModTime(t, older, time.Now().Add(-time.Hour))
				other = sessionHandoffPath(root, project, "other-session")
			}
			if err := os.MkdirAll(filepath.Dir(other), 0700); err != nil {
				t.Fatal(err)
			}
			foreign := "# Purser handoff\n## Goal\nUser language: German\nForeign goal\n## Decisions\nForeign decision\n## Next\nForeign next\n"
			if err := os.WriteFile(other, []byte(foreign), 0600); err != nil {
				t.Fatal(err)
			}
			event := map[string]any{"session_id": "new-session", "source": "compact", "cwd": repo}
			for _, hook := range []string{"SessionStart", "UserPromptSubmit"} {
				RecordUserLanguage(root, "Turkish")
				var got string
				if hook == "SessionStart" {
					got = sessionStartContext(t, event)
				} else {
					got = string(UserPromptSubmit(event, time.Now()))
				}
				if !strings.Contains(got, "Reply to the user in German") || strings.Contains(got, "Foreign") {
					t.Fatalf("%s lost project language or restored foreign narrative: %s", hook, got)
				}
			}
			if _, err := os.Stat(sessionHandoffPath(root, project, "new-session")); !os.IsNotExist(err) {
				t.Fatalf("language fallback created session handoff: %v", err)
			}
			if data, err := os.ReadFile(other); err != nil || string(data) != foreign {
				t.Fatalf("language fallback changed other handoff: %q, %v", data, err)
			}
		})
	}
}

package contextio

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func consultWakeFixture(t *testing.T, root, project, state string, age time.Duration, answer bool) (string, string) {
	t.Helper()
	id := strings.Repeat("a", 64)
	dir := filepath.Join(root, "projects", project, "consults", id)
	jobs := filepath.Join(root, "codex_exec_mcp", "jobs")
	for _, path := range []string{dir, jobs} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	hash := strings.Repeat("c", 64)
	job := map[string]any{"jobId": id, "consultProjectKey": project, "consultSession": "origin", "consultQuestionSHA256": hash,
		"state": state, "finishedAt": time.Now().Add(-age).Unix(), "deadlineAt": time.Now().Add(time.Minute - age).Unix()}
	reservation := map[string]any{"job": id, "session": "origin", "project_key": project, "question_sha256": hash,
		"generation": 1, "model": "gpt-test", "effort": "high"}
	jobPath := filepath.Join(jobs, id+".json")
	for path, value := range map[string]any{jobPath: job, filepath.Join(dir, "reservation.json"): reservation} {
		if err := writeJSONAtomically(path, value); err != nil {
			t.Fatal(err)
		}
	}
	if answer {
		if err := writeJSONAtomically(filepath.Join(dir, "metadata.json"), consultNoticeMeta{
			Job: id, Session: "origin", QuestionSHA256: hash, Generation: 1, Model: "gpt-test", Effort: "high", Status: "complete", Bytes: 1,
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "answer.md"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, jobPath
}

func TestConsultWakeStates(t *testing.T) {
	project := strings.Repeat("b", 16)
	for _, tc := range []struct {
		name, state, session, want string
		age                        time.Duration
		answer                     bool
	}{
		{"ready", "SUCCEEDED", "origin", "ready", 0, true},
		{"queued", "QUEUED", "origin", "pending", 0, false},
		{"running", "RUNNING", "origin", "pending", 0, false},
		{"expired", "RUNNING", "origin", "none", 2 * time.Minute, false},
		{"publishing", "SUCCEEDED", "origin", "pending", 0, false},
		{"publication grace expired", "SUCCEEDED", "origin", "none", time.Minute, false},
		{"empty", "", "origin", "none", 0, false},
		{"foreign", "SUCCEEDED", "other", "none", 0, true},
		{"orphan", "SUCCEEDED", "origin", "none", 0, true},
		{"acknowledged", "SUCCEEDED", "origin", "none", 0, true},
		{"invalid", "SUCCEEDED", "origin", "none", 0, true},
		{"failed", "FAILED", "origin", "ready", time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.state != "" {
				dir, job := consultWakeFixture(t, root, project, tc.state, tc.age, tc.answer)
				switch tc.name {
				case "orphan":
					if err := os.Remove(job); err != nil {
						t.Fatal(err)
					}
				case "acknowledged":
					if err := writeJSONAtomically(filepath.Join(dir, "notice.json"), map[string]any{
						"job": filepath.Base(dir), "session": tc.session, "acknowledged": true,
					}); err != nil {
						t.Fatal(err)
					}
				case "invalid":
					if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(`{"session":"foreign"}`), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := ConsultWake(root, project, tc.session, "token", false); got != tc.want {
				t.Fatalf("wake = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConsultWakeConcurrentClaimAndRelease(t *testing.T) {
	root, project := t.TempDir(), strings.Repeat("b", 16)
	consultWakeFixture(t, root, project, "SUCCEEDED", 0, true)
	wake := func(token string, release bool) string { return ConsultWake(root, project, "origin", token, release) }
	type result struct{ owner, status string }
	start := make(chan struct{})
	results := make(chan result, 8)
	for i := range cap(results) {
		go func() {
			owner := string(rune('a' + i))
			<-start
			results <- result{owner, wake(owner, false)}
		}()
	}
	close(start)
	winner := ""
	for range cap(results) {
		got := <-results
		if got.status == "ready" {
			if winner != "" {
				t.Fatalf("two processes claimed the same consult: %s and %s", winner, got.owner)
			}
			winner = got.owner
		} else if got.status != "none" {
			t.Fatalf("losing claim = %q", got.status)
		}
	}
	if winner == "" {
		t.Fatal("no process claimed the consult")
	}
	wake("wrong-owner", true)
	if got := wake("retry", false); got != "none" {
		t.Fatalf("foreign release enabled another wake: %s", got)
	}
	wake(winner, true)
	if got := wake("retry", false); got != "ready" {
		t.Fatalf("released wake = %q", got)
	}
	wake(winner, true)
	wake("retry", true)
	if got := wake("third", false); got != "none" {
		t.Fatalf("attempt ceiling failed: %q", got)
	}
}

func TestConsultWakeMarkerOnlyAnnounces(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		user       bool
	}{
		{"bare", consultWakeMarker, false},
		{"wrapped LF", "The purser plugin sent a message:\n" + consultWakeMarker + "\n\nClaude Code explanation.", false},
		{"wrapped CRLF", "The purser plugin sent a message:\r\n" + consultWakeMarker + "\r\n\r\nClaude Code explanation.", false},
		{"quoted by user", "What does \"" + consultWakeMarker + "\" mean?", true},
		{"quoted wrapper", "> The purser plugin sent a message:\n> " + consultWakeMarker, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PURSER_STATE_DIR", root)
			repo := projectRoot(map[string]any{"cwd": "."})
			consultWakeFixture(t, root, repositoryProjectKey(repo), "SUCCEEDED", 0, true)
			record := map[string]any{"type": "user", "message": map[string]any{"content": tc.text}}
			if !tc.user {
				record["origin"] = map[string]any{"kind": "plugin", "name": "purser"}
			}
			if genuineTranscriptUser(record) != tc.user || (formatRecentTurns([]map[string]any{record}) != "") != tc.user {
				t.Fatal("incorrect user turn classification")
			}
			out := UserPromptSubmit(map[string]any{"cwd": repo, "session_id": "origin", "prompt": tc.text}, time.Now())
			if !strings.Contains(string(out), "answer.md") || strings.Contains(string(out), "Show only the consult notices") == tc.user {
				t.Fatalf("prompt output = %s", out)
			}
			transcript := filepath.Join(root, "transcript.jsonl")
			data, _ := json.Marshal(record)
			if err := os.WriteFile(transcript, data, 0600); err != nil {
				t.Fatal(err)
			}
			// Remove the prompt's journal so Stop must independently classify
			// the transcript before creating any context telemetry.
			journal := filepath.Join(root, "context_io", "turns", sessionKey("origin")+".json")
			if tc.user {
				if err := os.Remove(journal); err != nil {
					t.Fatal(err)
				}
			}
			Stop(map[string]any{"cwd": repo, "session_id": "origin", "transcript_path": transcript, "last_assistant_message": "notice"}, time.Now())
			_, err := os.Stat(filepath.Join(root, "context_io", "completed", sessionKey("origin")))
			if tc.user && err != nil || !tc.user && !os.IsNotExist(err) {
				t.Fatalf("Stop user turn classification: %v", err)
			}
			if !tc.user {
				if _, err := os.Stat(filepath.Join(root, "context_io")); !os.IsNotExist(err) {
					t.Fatalf("marker recorded a user turn: %v", err)
				}
			}
		})
	}
}

func TestConsultClaimWriteFailureRemovesOnlyCreatedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wake.claim")
	prior := openConsultClaimFile
	t.Cleanup(func() { openConsultClaimFile = prior })
	openConsultClaimFile = func(path string, flags int, mode os.FileMode) (*os.File, error) {
		file, err := os.OpenFile(path, flags, mode)
		if err != nil {
			return nil, err
		}
		// A closed handle makes both WriteString and Close fail.
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		return file, nil
	}
	if err := createConsultClaim(path, "owner"); err == nil {
		t.Fatal("closed claim handle unexpectedly succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("failed claim remained: %v", err)
	}
	openConsultClaimFile = prior
	if err := createConsultClaim(path, "other-owner"); err != nil {
		t.Fatal(err)
	}
	if err := createConsultClaim(path, "owner"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing claim error = %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "other-owner" {
		t.Fatalf("another process's claim changed: %q, %v", data, err)
	}
}

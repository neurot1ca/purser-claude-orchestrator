package jobs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"purser-hook/internal/contextio"
)

func TestConsultPublicationPreservesLargeAnswerBytes(t *testing.T) {
	root := t.TempDir()
	r := NewConsultReservation(strings.Repeat("a", 64), "origin", strings.Repeat("b", 16), root, "question", 3, "codex", "gpt-test", "high")
	answer := append([]byte(" \t雪\r\n"), bytes.Repeat([]byte("answer🙂\r\n"), 125000)...)
	answer = append(answer, []byte("\r\n  \t")...)
	if err := publishConsult(root, r, answer, "complete"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "projects", r.ProjectKey, "consults", r.Job)
	got, err := os.ReadFile(filepath.Join(dir, "answer.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, answer) {
		t.Fatal("published answer bytes changed")
	}
	hash := sha256.Sum256(answer)
	var meta ConsultMetadata
	data, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if err != nil || json.Unmarshal(data, &meta) != nil {
		t.Fatalf("metadata: %v", err)
	}
	if meta.Status != "complete" || meta.Bytes != len(answer) || meta.SHA256 != hex.EncodeToString(hash[:]) || meta.Generation != r.Generation {
		t.Fatalf("metadata mismatch: %#v", meta)
	}
}

func TestConsultStartPersistsOwnedPromptBeforeFailedSpawn(t *testing.T) {
	state, repo := t.TempDir(), filepath.Join(t.TempDir(), "repo space 雪")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitStart(t, repo, "init", "-q")
	oldLauncher := consultLauncher
	t.Cleanup(func() { consultLauncher = oldLauncher })
	question := "\r\nWhy? 雪  \t"
	spawnErr := errors.New("fixture spawn failure")
	var jobID, launchToken string
	consultLauncher = func(id string, generation int64, hostToken string) error {
		jobID = id
		launchToken = hostToken
		launch, err := os.ReadFile(filepath.Join(state, "codex_exec_mcp", "jobs", id+".launch"))
		if err != nil {
			t.Fatal(err)
		}
		var envelope struct {
			Args map[string]any `json:"args"`
		}
		if json.Unmarshal(launch, &envelope) != nil {
			t.Fatal("invalid launch payload")
		}
		want := consultInstructionV1 + "\n\n--- BEGIN USER QUESTION (verbatim) ---\n" + question + "\n--- END USER QUESTION ---\n"
		if envelope.Args["prompt"] != want || strings.Contains(envelope.Args["label"].(string), question) {
			t.Fatal("consult prompt or label differs from the required payload")
		}
		var record map[string]any
		jobData, err := os.ReadFile(filepath.Join(state, "codex_exec_mcp", "jobs", id+".json"))
		if err != nil || json.Unmarshal(jobData, &record) != nil || record["consultSession"] != "session" || record["taskId"] != nil {
			t.Fatalf("consult job record is not isolated: %s, %v", jobData, err)
		}
		project := contextio.ProjectKey(repo)
		reservationPath, _ := consultPath(state, project, id, "reservation.json")
		if _, err = os.Stat(reservationPath); err != nil {
			t.Fatalf("reservation missing before spawn: %v", err)
		}
		var index map[string]any
		indexData, err := os.ReadFile(filepath.Join(state, "async_jobs", id+".json"))
		if err != nil || json.Unmarshal(indexData, &index) != nil || index["jobId"] != id || index["project_key"] != project || index["session_id"] != "session" || index["label"] != "Consult" || index["route"] != "consult" || strings.Contains(string(indexData), question) {
			t.Fatalf("invalid consult board index %s: %v", indexData, err)
		}
		return spawnErr
	}
	if _, err := StartConsult(state, "session", repo, question, "codex", "gpt-test-astra", "high"); !errors.Is(err, spawnErr) {
		t.Fatalf("start error = %v, want spawn failure", err)
	}
	capture := filepath.Join(t.TempDir(), "advisor stdin")
	t.Setenv("PURSER_HOST_FAKE_WORKER", "1")
	t.Setenv("PURSER_HOST_FAKE_MODE", "stdin")
	t.Setenv("PURSER_HOST_FAKE_STDIN_CAPTURE", capture)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(state, "codex_exec_mcp", "jobs")
	_, err = RunHostGeneration(dir, jobID, 1, launchToken, HostOptions{StateRoot: state, HostContained: runtime.GOOS == "windows", WorkerCommand: func(args LaunchArgs) ([]string, error) {
		return []string{executable, "-test.run=TestHostFakeWorker", "--", args.OutputPath}, nil
	}})
	if err != nil {
		t.Fatalf("consult host: %v", err)
	}
	got, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	want := consultInstructionV1 + "\n\n--- BEGIN USER QUESTION (verbatim) ---\n" + question + "\n--- END USER QUESTION ---\n"
	if string(got) != want {
		t.Fatalf("advisor stdin = %q, want %q", got, want)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoteJobRepositoryIsolation(t *testing.T) {
	state, repoA, repoB := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	for _, repo := range []string{repoA, repoB} {
		if err := exec.Command("git", "init", "-q", repo).Run(); err != nil {
			t.Fatal(err)
		}
	}
	id := strings.Repeat("d", 64)
	jobDir := filepath.Join(state, "codex_exec_mcp", "jobs")
	if err := os.MkdirAll(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	job := map[string]any{"jobId": id, "repoRoot": repoB, "worktreePath": repoB, "snapshot": "HEAD"}
	data, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(jobDir, id+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	remote := &remoteConfig{repo: repoA, session: "remote-isolation-test"}
	if got := remoteHostDiff(remote, map[string]any{"jobId": id}); got["isError"] != true {
		t.Fatalf("host_diff accepted another repository's job: %#v", got)
	}
	var output bytes.Buffer
	server := &mcpServer{out: &output, remote: remote, calls: map[string]*mcpCall{"1": {cancel: func() {}}}}
	params := map[string]json.RawMessage{
		"name":      json.RawMessage(`"codex_apply"`),
		"arguments": json.RawMessage(`{"jobId":"` + id + `","acceptOnly":true}`),
	}
	server.runCall(context.Background(), "1", json.RawMessage(`1`), params, func() {})
	if !strings.Contains(output.String(), "job repository does not match pinned repository") {
		t.Fatalf("codex_apply did not deny another repository's job: %s", output.String())
	}
	delete(job, "repoRoot")
	data, err = json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(jobDir, id+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if got := remoteHostDiff(remote, map[string]any{"jobId": id}); got["isError"] != true {
		t.Fatalf("host_diff accepted another repository's job without repoRoot: %#v", got)
	}
}

func TestRemoteHostDiffLeavesWorktreeIndexUntouched(t *testing.T) {
	state, repo := t.TempDir(), t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	gitMCPTest(t, repo, "init", "-q")
	gitMCPTest(t, repo, "config", "user.name", "fixture")
	gitMCPTest(t, repo, "config", "user.email", "fixture@example.invalid")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitMCPTest(t, repo, "add", "tracked.txt")
	gitMCPTest(t, repo, "commit", "-m", "base")
	snapshot := strings.TrimSpace(string(gitMCPOutput(t, repo, "rev-parse", "HEAD")))
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	index, err := gitIndexPath(repo)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("e", 64)
	jobDir := filepath.Join(state, "codex_exec_mcp", "jobs")
	if err = os.MkdirAll(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"repoRoot": repo, "worktreePath": repo, "snapshot": snapshot})
	if err = os.WriteFile(filepath.Join(jobDir, id+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	got := remoteHostDiff(&remoteConfig{repo: repo}, map[string]any{"jobId": id})
	if got["isError"] == true || !strings.Contains(got["content"].([]any)[0].(map[string]any)["text"].(string), "untracked.txt") {
		t.Fatalf("host_diff did not return untracked change: %#v", got)
	}
	after, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("host_diff modified the worktree's real Git index")
	}
}

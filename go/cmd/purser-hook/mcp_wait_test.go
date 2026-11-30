package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"purser-hook/internal/waiter"
)

func TestMCPCodexWait(t *testing.T) {
	owner, err := waiter.PinOwner(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PURSER_SESSION_OWNER", owner.String())
	t.Setenv("PURSER_WAIT_MAX_SECONDS", "1")
	root := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", root)
	repo := filepath.Join(root, "repo")
	repoHash := sha256.Sum256([]byte(strings.ToLower(repo)))
	id := strings.Repeat("a", 64)
	jobPath := filepath.Join(root, "codex_exec_mcp", "jobs", id+".json")
	indexPath := filepath.Join(root, "async_jobs", id+".json")
	write := func(t *testing.T, path string, fields map[string]any) []byte {
		t.Helper()
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return data
	}
	for _, tc := range []struct {
		name, state, kind, owner, want string
		isError                        bool
	}{
		{name: "done", state: "SUCCEEDED", owner: owner.String(), want: "purser-wait " + id + " SUCCEEDED"},
		{name: "bounded", state: "RUNNING", owner: owner.String(), want: "purser-wait " + id + " STILL_WAITING"},
		{name: "validation after adoption", state: "SUCCEEDED", kind: "validation", owner: "1:1",
			want: `purser-validation {"failing_tests":["TestExample"],"reason":"failed","status":"fail"}`},
		{name: "wrong owner", state: "SUCCEEDED", owner: "1:1", want: "SESSION_OWNER_MISMATCH: this job was started by another Claude session; call codex_result with adopt=true after the user agrees.", isError: true},
		{name: "validation wrong owner", state: "SUCCEEDED", kind: "validation", owner: owner.String(),
			want: "purser-validation SESSION_OWNER_MISMATCH", isError: true},
		{name: "legacy validation", state: "SUCCEEDED", kind: "validation", owner: owner.String(),
			want: `purser-validation {"failing_tests":["TestExample"],"reason":"failed","status":"fail"}`},
		{name: "cancel request", state: "RUNNING", owner: owner.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want == "" {
				t.Setenv("PURSER_WAIT_MAX_SECONDS", "50")
			}
			before := write(t, jobPath, map[string]any{"jobId": id, "state": tc.state, "repoRoot": repo,
				"deadlineAt": time.Now().Add(time.Hour).Unix(), "signalToken": "secret"})
			write(t, indexPath, map[string]any{"jobId": id, "session_owner": tc.owner})
			args := map[string]string{"jobId": id}
			if tc.kind != "" {
				args["kind"] = tc.kind
				validationOwner := owner.String()
				if tc.isError {
					validationOwner = "1:1"
				}
				if tc.name == "legacy validation" {
					validationOwner = ""
				}
				receipt := map[string]any{"job_id": id, "session_owner": validationOwner, "status": "fail", "reason": "failed", "failing_tests": []string{"TestExample"}}
				if tc.name == "legacy validation" {
					delete(receipt, "session_owner")
				}
				write(t, filepath.Join(root, "apply_validation", hex.EncodeToString(repoHash[:]), id+".json"), receipt)
			}
			raw, _ := json.Marshal(args)
			var output bytes.Buffer
			server := &mcpServer{out: &output, ctx: t.Context()}
			server.handle(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"codex_wait","arguments":%s}}`, raw))
			if tc.want == "" {
				server.handle([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`))
			}
			if tc.want == "" {
				done := make(chan struct{})
				go func() {
					server.work.Wait()
					close(done)
				}()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("cancelled wait did not return")
				}
				if output.Len() != 0 {
					t.Fatalf("cancelled request returned %s", &output)
				}
				return
			}
			server.work.Wait()
			var reply struct {
				Result struct {
					Content []struct{ Text string }
					IsError bool
				}
			}
			if err := json.Unmarshal(output.Bytes(), &reply); err != nil {
				t.Fatalf("decode reply: %v, output %s", err, &output)
			}
			if reply.Result.IsError != tc.isError || len(reply.Result.Content) != 1 ||
				(reply.Result.Content[0].Text != tc.want && !(tc.kind == "" && tc.isError && strings.Contains(reply.Result.Content[0].Text, tc.want))) {
				t.Fatalf("unexpected reply: %s", &output)
			}
			after, err := os.ReadFile(jobPath)
			if tc.kind == "" && tc.state == "SUCCEEDED" && !tc.isError {
				var observed map[string]any
				if err := json.Unmarshal(after, &observed); err != nil {
					t.Fatal(err)
				}
				if observed["waiterObservedTerminalState"] != tc.state || observed["waiterObservedTerminalAt"] == nil {
					t.Fatalf("terminal observation missing: %s", after)
				}
				delete(observed, "waiterObservedTerminalState")
				delete(observed, "waiterObservedTerminalAt")
				after, err = json.Marshal(observed)
			}
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("wait changed the job record: %s, %v", after, err)
			}
		})
	}
}

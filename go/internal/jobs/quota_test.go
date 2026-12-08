package jobs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"purser-hook/internal/contextio"
	"purser-hook/internal/lease"
)

func TestQuotaResumeInProcess(t *testing.T) {
	testQuotaResumeInProcess(t, false)
}

func TestQuotaResumeRestoresReleasedLease(t *testing.T) {
	testQuotaResumeInProcess(t, true)
}

func TestQuotaWaitDoesNotBlockAdmission(t *testing.T) {
	root := admissionTempDir(t)
	setupAdmission(t, root, "lease_not_held")
	id := admissionJobID()
	dir := filepath.Join(root, "codex_exec_mcp", "jobs")
	now := time.Now().UTC()
	writeHostTestJSON(t, filepath.Join(dir, id+".json"), map[string]any{
		"jobId": id, "call": "queued-call", "state": "QUEUED", "generation": 1, "ownershipToken": "owner",
		"signalToken": "signal", "leaseQueued": true, "notBefore": now.Add(20 * time.Second).Format(time.RFC3339Nano),
		"deadlineAt": float64(now.Add(5*time.Second).UnixNano()) / 1e9,
	})
	writeHostTestJSON(t, filepath.Join(dir, id+".launch"), map[string]any{
		"name": "codex-reply", "args": map[string]any{"cwd": filepath.Join(root, "repo"), "threadId": "original-thread", "prompt": "Work"},
	})
	done := make(chan error, 1)
	go func() {
		_, err := RunHostGeneration(dir, id, 1, "owner", HostOptions{HostContained: true})
		done <- err
	}()
	store := lease.New(filepath.Join(root, "projects", "project"))
	until := time.Now().Add(3 * time.Second)
	for {
		state, err := store.OwnerState(admissionOwner(), float64(time.Now().UnixNano())/1e9)
		if err != nil {
			t.Fatal(err)
		}
		if state == "RELEASED" {
			break
		}
		if time.Now().After(until) {
			t.Fatal("quota wait kept its queued lease")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if result := store.Release("blocker", float64(time.Now().UnixNano())/1e9); result.Status != "OK" {
		t.Fatal(result)
	}
	other := "claude-job"
	if result := store.Acquire("claude-owner", "other-task", []string{"src"}, lease.AcquireOptions{JobID: &other}, float64(time.Now().UnixNano())/1e9); result.Status != "OK" || result.Code != "LEASE_ACQUIRED" {
		t.Fatalf("quota wait delayed another agent's admission: %#v", result)
	}
	// Cancellation ends the real host timer without starting a worker.
	job := readJobWithRetry(t.Context(), dir, id)
	var port int
	job.Get("signalPort", &port)
	if ack, err := SignalCancel(fmt.Sprintf("127.0.0.1:%d", port), id, "signal", time.Second); err != nil || !ack {
		t.Fatalf("cancel waiting host: %t, %v", ack, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestQuotaWaitRejectsInvalidBounds(t *testing.T) {
	for _, value := range []string{"invalid", time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339Nano)} {
		root := scratch(t)
		dir := filepath.Join(root, "codex_exec_mcp", "jobs")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		writeHostTestJSON(t, filepath.Join(dir, hostTestID+".json"), map[string]any{
			"jobId": hostTestID, "state": "QUEUED", "generation": 1, "ownershipToken": "owner", "signalToken": "signal",
			"notBefore": value, "deadlineAt": float64(time.Now().Add(3*time.Second).UnixNano()) / 1e9,
		})
		writeHostTestJSON(t, filepath.Join(dir, hostTestID+".launch"), map[string]any{
			"name": "codex-reply", "args": map[string]any{"cwd": root, "threadId": "thread", "prompt": "Work"},
		})
		started := time.Now()
		_, err := RunHostGeneration(dir, hostTestID, 1, "owner", HostOptions{HostContained: true})
		if err != nil {
			t.Fatal(err)
		}
		job := recordMap(readJobWithRetry(t.Context(), dir, hostTestID))
		if job["state"] != "FAILED" || job["errorCode"] != "CODEX_FAILED" ||
			!strings.Contains(nonemptyString(job["message"]), "no more than 61 minutes") || time.Since(started) >= 2*time.Second {
			t.Fatalf("invalid wait did not fail promptly: %#v", job)
		}
	}
}

func testQuotaResumeInProcess(t *testing.T, releaseLease bool) {
	root := admissionTempDir(t)
	setupAdmission(t, root, "bind")
	id := admissionJobID()
	dir := filepath.Join(root, "codex_exec_mcp", "jobs")
	path := filepath.Join(dir, id+".json")
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	if err := os.MkdirAll(worktree, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	reset := now.Add(5 * time.Second)
	home := filepath.Join(root, "codex")
	sessionDir := filepath.Join(home, "sessions", now.Format("2006"), now.Format("01"), now.Format("02"))
	if err := os.MkdirAll(sessionDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeHostTestJSON(t, filepath.Join(sessionDir, "rollout-quota.jsonl"), map[string]any{
		"timestamp": now.Format(time.RFC3339Nano), "payload": map[string]any{"rate_limits": map[string]any{
			"primary": map[string]any{"window_minutes": 300, "used_percent": 100, "resets_at": float64(reset.UnixNano()) / 1e9},
		}},
	})
	writeHostTestJSON(t, path, map[string]any{
		"jobId": id, "call": "queued-call", "state": "QUEUED", "generation": 1, "ownershipToken": "owner",
		"signalToken": "signal", "leaseQueued": true, "threadId": "original-thread",
		"deadlineAt": float64(now.Add(30*time.Second).UnixNano()) / 1e9, "worktreePath": worktree, "repoRoot": repo,
	})
	writeHostTestJSON(t, filepath.Join(dir, id+".launch"), map[string]any{
		"name": "codex-reply", "agent": "codex", "args": map[string]any{
			"cwd": worktree, "prompt": "Initial reply", "threadId": "original-thread",
		},
	})
	t.Setenv("CODEX_HOME", home)
	t.Setenv("PURSER_HOST_FAKE_WORKER", "1")
	t.Setenv("PURSER_QUOTA_RESUME_TEST", root)
	t.Setenv("PURSER_QUOTA_RELEASE_TEST", fmt.Sprint(releaseLease))
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pendingPath := filepath.Join(root, "pending", admissionOwner()+".json")
	var baseline []byte
	launches := 0
	finished := make(chan error, 1)
	go func() {
		_, err := RunHostGeneration(dir, id, 1, "owner", HostOptions{
			HostContained: true, WorkerCommand: func(args LaunchArgs) ([]string, error) {
				launches++
				if launches == 2 {
					current := recordMap(readJobWithRetry(t.Context(), dir, id))
					if current["generation"] != float64(2) || current["ownershipToken"] == "owner" ||
						time.Now().Before(reset.Add(contextio.CodexQuotaResetMargin)) ||
						args.ThreadID != "original-thread" || args.Name != "codex-reply" || args.Cwd != worktree {
						return nil, fmt.Errorf("invalid quota relaunch: %#v, %#v", current, args)
					}
				}
				return []string{executable, "-test.run=^TestQuotaLimitWorker$", "--", filepath.Join(root, "prompts")}, nil
			},
		})
		finished <- err
	}()
	// Keep the admitted baseline for comparison after the resumed worker finishes.
	until := time.Now().Add(hostTestWaitBudget(10 * time.Second))
	for {
		job := readJob(dir, id)
		if job == nil {
			if time.Now().After(until) {
				t.Fatal("job record remained unavailable")
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		current := recordMap(job)
		if current["quotaResume"] == true {
			baseline, err = os.ReadFile(pendingPath)
			if err != nil {
				// Windows can briefly lock the file via antivirus or another goroutine.
				if time.Now().After(until) {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
				continue
			}
			if releaseLease {
				state, err := lease.New(filepath.Join(root, "projects", "project")).OwnerState(admissionOwner(), float64(time.Now().UnixNano())/1e9)
				if err != nil || state != "RELEASED" {
					t.Fatalf("first worker did not release its lease: %s, %v", state, err)
				}
			}
			break
		}
		if time.Now().After(until) {
			t.Fatal("job did not requeue")
		}
		time.Sleep(10 * time.Millisecond)
	}
	receipt := awaitHost(root, id, time.Second)["structuredContent"].(map[string]any)
	if receipt["state"] != "QUEUED" {
		t.Errorf("quota relaunch was not acknowledged: %#v", receipt)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(75 * time.Second):
		t.Fatal("in-process quota resume did not finish")
	}
	current := recordMap(readJobWithRetry(t.Context(), dir, id))
	after, err := os.ReadFile(pendingPath)
	// The finished worker's pending file can stay briefly locked on Windows too.
	for deadline := time.Now().Add(hostTestWaitBudget(10 * time.Second)); err != nil && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		after, err = os.ReadFile(pendingPath)
	}
	if err != nil || !bytes.Equal(baseline, after) || launches != 2 || current["state"] != "SUCCEEDED" ||
		current["notBefore"] != nil || current["threadId"] != "original-thread" || current["worktreePath"] != worktree {
		t.Fatalf("quota resume result: %#v, launches=%d, baseline unchanged=%t, err=%v", current, launches, bytes.Equal(baseline, after), err)
	}
}

func TestStartPersistsQuotaWait(t *testing.T) {
	root := scratch(t)
	reset := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	_, job, err := Start(root, map[string]any{
		"call": "1edae157-4123-4ecd-91c7-43c4a03ba453", "prompt": "Work",
		"cwd": root, "timeoutSeconds": 5, "quotaResetAt": reset.Format(time.RFC3339),
	}, StartOptions{})
	if err != nil || job == nil {
		t.Fatalf("start: %v, %v", job, err)
	}
	values := recordMap(job)
	notBefore := reset.Add(contextio.CodexQuotaResetMargin)
	if values["state"] != "QUEUED" || values["notBefore"] != notBefore.Format(time.RFC3339) ||
		values["message"] != contextio.CodexQuotaWaitMessage(reset) || math.Abs(numberOr(values["deadlineAt"], 0)-float64(notBefore.Unix()+5)) > 1e-5 {
		t.Fatalf("quota reservation: %#v", values)
	}
}

func TestQuotaResumeAfterRestart(t *testing.T) {
	root, worktree := scratch(t), scratch(t)
	repo := filepath.Join(root, "repo")
	dir := filepath.Join(root, "codex_exec_mcp", "jobs")
	path := filepath.Join(dir, hostTestID+".json")
	now := time.Now().UTC()
	reset := now.Add(30 * time.Minute).Truncate(time.Second)
	home := filepath.Join(root, "codex")
	t.Setenv("CODEX_HOME", home)
	t.Setenv("PURSER_HOST_FAKE_WORKER", "1")
	sessionDir := filepath.Join(home, "sessions", now.Format("2006"), now.Format("01"), now.Format("02"))
	for _, directory := range []string{dir, sessionDir, repo} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeHostTestJSON(t, filepath.Join(sessionDir, "rollout-quota.jsonl"),
		map[string]any{"timestamp": now.Format(time.RFC3339Nano), "payload": map[string]any{"rate_limits": map[string]any{
			"primary": map[string]any{"window_minutes": 300, "used_percent": 100, "resets_at": reset.Unix()},
		}}})
	writeHostTestJSON(t, path, map[string]any{
		"jobId": hostTestID, "state": "QUEUED", "generation": 1, "ownershipToken": "owner", "signalToken": "signal",
		"deadlineAt": float64(now.Add(5 * time.Minute).Unix()), "threadId": "original-thread", "worktreePath": worktree, "repoRoot": repo,
	})
	writeHostTestJSON(t, filepath.Join(dir, hostTestID+".launch"), map[string]any{
		"name": "codex-reply", "agent": "codex", "args": map[string]any{
			"cwd": worktree, "prompt": "Initial reply", "threadId": "original-thread",
		},
	})
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(root, "prompts")
	type launch struct {
		args LaunchArgs
		at   time.Time
	}
	launches := make(chan launch, 3)
	opt := HostOptions{HostContained: true, WorkerCommand: func(args LaunchArgs) ([]string, error) {
		launches <- launch{args, time.Now()}
		return []string{executable, "-test.run=^TestQuotaLimitWorker$", "--", capture}, nil
	}}
	result, err := runHostGeneration(dir, hostTestID, 1, "owner", opt)
	if err != nil || result["status"] != "quota_queued" {
		t.Fatalf("first limit hit: %#v, %v", result, err)
	}
	job := readJob(dir, hostTestID)
	values := recordMap(job)
	if values["state"] != "QUEUED" || values["notBefore"] != reset.Add(contextio.CodexQuotaResetMargin).Format(time.RFC3339) ||
		values["quotaResume"] != true || values["threadId"] != "original-thread" || values["worktreePath"] != worktree {
		t.Fatalf("quota requeue: %#v", values)
	}
	// Shorten only the persisted wait so the restart exercises a real timer.
	notBefore := time.Now().UTC().Add(2 * time.Second)
	if err := job.Set("notBefore", notBefore.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, job); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	if outcome := RecoverJob(root, hostTestID, float64(time.Now().UnixNano())/1e9, RecoverOptions{
		ProcessAlive: func(int, int64) string { return "DEAD" },
		LaunchHost: func(dir, id string, generation int64, token string) error {
			go func() {
				_, err := RunHostGeneration(dir, id, generation, token, opt)
				finished <- err
			}()
			return nil
		},
	}); outcome != "RECOVERED" {
		t.Fatalf("recovery: %s", outcome)
	}
	receipt := awaitHost(root, hostTestID, time.Second)["structuredContent"].(map[string]any)
	if receipt["state"] != "QUEUED" || receipt["message"] != contextio.CodexQuotaWaitMessage(reset) {
		t.Errorf("waiting receipt: %#v", receipt)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(hostTestWaitBudget(10 * time.Second)):
		t.Fatal("replacement did not finish")
	}
	values = recordMap(readJob(dir, hostTestID))
	if values["state"] != "FAILED" || values["errorCode"] != "CODEX_FAILED" ||
		!strings.Contains(nonemptyString(values["message"]), reset.Format("2006-01-02 15:04:05 UTC")) || len(launches) != 2 {
		t.Fatalf("second limit hit: %#v, launches=%d", values, len(launches))
	}
	<-launches
	resume := <-launches
	if resume.at.Before(notBefore) || resume.args.Name != "codex-reply" || resume.args.ThreadID != "original-thread" || resume.args.Cwd != worktree {
		t.Fatalf("resumed launch: %#v", resume)
	}
	prompts, err := os.ReadFile(capture)
	if err != nil || !strings.Contains(string(prompts), "You were interrupted by the Codex usage limit") {
		t.Fatalf("resume prompt: %q, %v", prompts, err)
	}
}

func TestQuotaLimitWorker(t *testing.T) {
	if os.Getenv("PURSER_HOST_FAKE_WORKER") != "1" {
		return
	}
	prompt, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	if root := os.Getenv("PURSER_QUOTA_RESUME_TEST"); root != "" {
		previous, _ := os.ReadFile(os.Args[len(os.Args)-1])
		if len(previous) > 0 {
			if !strings.Contains(string(prompt), "You were interrupted by the Codex usage limit") {
				t.Fatal("missing quota continuation prompt")
			}
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "thread.started", "thread_id": "original-thread"})
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "turn.completed"})
			os.Exit(0)
		}
		if os.Getenv("PURSER_QUOTA_RELEASE_TEST") == "true" {
			result := lease.New(filepath.Join(root, "projects", "project")).Release(admissionOwner(), float64(time.Now().UnixNano())/1e9)
			if result.Status != "OK" {
				t.Fatalf("release admission lease: %#v", result)
			}
		}
	}
	if err := os.WriteFile(os.Args[len(os.Args)-1], prompt, 0600); err != nil {
		t.Fatal(err)
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "error", "message": "You've hit your usage limit. Try again at 5:51 PM."})
	os.Exit(1)
}

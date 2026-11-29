package jobs

import "purser-hook/internal/testutil"

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"purser-hook/internal/contextio"
	"purser-hook/internal/enforce"
	"purser-hook/internal/lease"
	"purser-hook/internal/ledger"
)

func TestApplyReturnsReadyMilestonesAndRefreshesCachedReadiness(t *testing.T) {
	id := strings.Repeat("a", 64)
	root, repo, _, _ := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
	artifact := filepath.Join(t.TempDir(), "plan.md")
	write(t, artifact, "### M1\n**Dependency:** none\n**Write paths:**\n- first.go\n### M2\n**Dependency:** M1\n**Write paths:**\n- second.go\n")
	if _, err := contextio.AcceptPlan(root, repo, "plan", artifact, []int{1, 2}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "codex_exec_mcp", "jobs", id+".json")
	job, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := job.Set("taskId", "plan-m1of2"); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, job); err != nil {
		t.Fatal(err)
	}
	if _, _, err := contextio.BindPlanJob(root, repo, "plan-m1of2", id); err != nil {
		t.Fatal(err)
	}
	response := applyAtCurrentRevision(t, root, id)
	result, ok := response["structuredContent"].(map[string]any)
	if !ok || response["isError"] != false || result["applied"] != true {
		t.Fatalf("apply failed: %#v", response)
	}
	_, ok = result["ready_milestones"].([]contextio.ReadyMilestone)
	validation, valid := result["validation"].(map[string]any)
	if ok || !valid || validation["status"] != "pending" {
		t.Fatalf("apply released dependent before host validation: %#v", result)
	}
	if result["waiter"] == nil || !strings.Contains(result["next"].(string), "in the background") {
		t.Fatalf("pending apply did not provide a background waiter: %#v", result)
	}
	state, err := contextio.ReadPlanForTask(root, repo, "plan")
	if err != nil {
		t.Fatal(err)
	}
	if len(state.ReadyMilestones) != 0 {
		t.Fatalf("pending host validation left ready milestones: %+v", state.ReadyMilestones)
	}
	if err := contextio.RecordPlanValidation(root, repo, "plan-m1of2", id, "PASS"); err != nil {
		t.Fatal(err)
	}
	ready, err := contextio.PlanReadiness(root, repo, "plan-m1of2")
	if err != nil || len(ready) != 1 || ready[0].ID != "M2" {
		t.Fatalf("passing host validation did not release dependent: %v %v", ready, err)
	}
	state, err = contextio.ReadPlanForTask(root, repo, "plan")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := contextio.UpdatePlan(root, repo, "plan", state.Revision, "stop", ""); err != nil {
		t.Fatal(err)
	}
	response = Apply(root, map[string]any{"jobId": id})
	repeated, ok := response["structuredContent"].(map[string]any)
	if !ok || response["isError"] != false || repeated["applied"] != true {
		t.Fatalf("cached apply failed: %#v", response)
	}
	if _, stale := repeated["ready_milestones"]; stale {
		t.Fatalf("cached apply returned stopped work: %#v", repeated)
	}
}

func TestApplyPlanRecordingFailureIsVisibleWithoutFailingApply(t *testing.T) {
	id := strings.Repeat("b", 64)
	root, repo, _, _ := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
	artifact := filepath.Join(t.TempDir(), "plan.md")
	write(t, artifact, "### M1\n**Dependency:** none\n**Write paths:**\n- first.go\n")
	if _, err := contextio.AcceptPlan(root, repo, "plan", artifact, []int{1}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "codex_exec_mcp", "jobs", id+".json")
	job, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := job.Set("taskId", "plan-m1of1"); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, job); err != nil {
		t.Fatal(err)
	}
	response := applyAtCurrentRevision(t, root, id)
	result, ok := response["structuredContent"].(map[string]any)
	if !ok || response["isError"] != false || result["applied"] != true {
		t.Fatalf("apply failed: %#v", response)
	}
	if result["applied"] != true || result["plan_warning"] == nil || result["plan_warning"] == "" {
		t.Fatalf("plan recording failure was hidden or failed apply: %#v", result)
	}
}

func TestLaterApplyPreservesNewerConflictingCommit(t *testing.T) {
	root, repo, worktree, snapshot := handAppliedAdmissionFixture(t, false)
	handAppliedGit(t, repo, "add", "src/file.txt")
	handAppliedGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "newer job")
	reviewedSnapshot, err := ledger.CheckoutSnapshot(repo)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("8", 64)
	path := filepath.Join(root, "codex_exec_mcp", "jobs", id+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	writeHandAppliedJSON(t, path, map[string]any{"jobId": id, "state": "SUCCEEDED", "repoRoot": repo, "worktreePath": worktree, "snapshot": snapshot, "reviewedSnapshot": reviewedSnapshot})
	result := applyAtCurrentRevision(t, root, id)["structuredContent"].(map[string]any)
	if result["applied"] != false || len(result["conflicts"].([]string)) == 0 {
		t.Fatalf("stale patch was not rejected: %#v", result)
	}
	content, err := os.ReadFile(filepath.Join(repo, "src", "file.txt"))
	if err != nil || string(content) != "different\n" {
		t.Fatalf("newer content changed: %q, %v", content, err)
	}
}

func TestApplyPythonOracle(t *testing.T) {
	path := filepath.Join("..", "..", "..", ".claude", "hooks", "orchestrator", "tests", "fixtures", "go_jobs_apply", "oracle.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name     string         `json:"name"`
			Setup    map[string]any `json:"setup"`
			Snapshot string         `json:"snapshot"`
			Reviewed any            `json:"reviewedSnapshot"`
			Result   map[string]any `json:"result"`
			IsError  *bool          `json:"isError"`
			Record   map[string]any `json:"record"`
			Checkout string         `json:"checkout"`
			Index    map[string]any `json:"index"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(b, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			base := t.TempDir()
			repo := filepath.Join(base, "repo")
			state := filepath.Join(base, "state")
			worktree := filepath.Join(base, "worktree")
			if err := os.Mkdir(repo, 0700); err != nil {
				t.Fatal(err)
			}
			git(t, repo, "init", "-q")
			write(t, filepath.Join(repo, "tracked.txt"), "base\n")
			git(t, repo, "add", "--all")
			git(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "base")
			git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
			snapshot, err := ledger.CheckoutSnapshot(worktree)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot != c.Snapshot {
				t.Fatalf("snapshot got %q want %q", snapshot, c.Snapshot)
			}
			write(t, filepath.Join(worktree, "tracked.txt"), c.Setup["worktree"].(string))
			write(t, filepath.Join(repo, "tracked.txt"), c.Setup["repo"].(string))
			reviewedSnapshot, err := ledger.CheckoutSnapshot(repo)
			if err != nil {
				t.Fatal(err)
			}
			jobID := sha256.Sum256([]byte(c.Name))
			id := hex.EncodeToString(jobID[:])
			job := map[string]any{"jobId": id, "state": c.Setup["state"], "repoRoot": repo, "worktreePath": worktree, "snapshot": snapshot}
			job["reviewedSnapshot"] = reviewedSnapshot
			if c.Reviewed != nil {
				job["reviewedSnapshot"] = c.Reviewed
				job["snapshotRevision"] = float64(2)
			}
			jobDir := filepath.Join(state, "codex_exec_mcp", "jobs")
			if err := os.MkdirAll(jobDir, 0700); err != nil {
				t.Fatal(err)
			}
			encoded, _ := json.Marshal(job)
			write(t, filepath.Join(jobDir, id+".json"), string(encoded))
			if c.Reviewed != nil {
				index := filepath.Join(state, "async_jobs", id+".json")
				if err := os.MkdirAll(filepath.Dir(index), 0700); err != nil {
					t.Fatal(err)
				}
				write(t, index, `{"stage":"APPLY"}`)
			}
			revision, err := changedPathsDigest(worktree, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			result := Apply(state, map[string]any{"jobId": id, "revision": revision})
			if c.Setup["repeat"] == true {
				result = Apply(state, map[string]any{"jobId": id})
			}
			var got map[string]any
			rb, _ := json.Marshal(result["structuredContent"])
			_ = json.Unmarshal(rb, &got)
			if got["worktreePath"] != nil {
				got["worktreePath"] = "WORKTREE"
			}
			delete(got, "validation")
			delete(got, "waiter")
			delete(got, "next")
			if !reflect.DeepEqual(got, c.Result) {
				t.Errorf("result got %#v want %#v", got, c.Result)
			}
			if c.IsError != nil && result["isError"] != *c.IsError {
				t.Errorf("isError got %#v want %#v", result["isError"], *c.IsError)
			}
			stored, err := os.ReadFile(filepath.Join(jobDir, id+".json"))
			if err != nil {
				t.Fatal(err)
			}
			var record map[string]any
			if err := json.Unmarshal(stored, &record); err != nil {
				t.Fatal(err)
			}
			delete(record, "acceptance")
			if c.Reviewed == nil {
				delete(record, "reviewedSnapshot")
			}
			delete(record, "appliedAt")
			delete(record, "applyValidation")
			record["repoRoot"] = "REPO"
			record["worktreePath"] = "WORKTREE"
			if apply, ok := record["applyResult"].(map[string]any); ok && apply["worktreePath"] != nil {
				apply["worktreePath"] = "WORKTREE"
			}
			if !reflect.DeepEqual(record, c.Record) {
				t.Errorf("record got %#v want %#v", record, c.Record)
			}
			checkout, err := os.ReadFile(filepath.Join(repo, "tracked.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.ReplaceAll(string(checkout), "\r\n", "\n") != c.Checkout {
				t.Errorf("checkout got %q want %q", checkout, c.Checkout)
			}
			if c.Index != nil {
				index, err := os.ReadFile(filepath.Join(state, "async_jobs", id+".json"))
				if err != nil {
					t.Fatal(err)
				}
				var gotIndex map[string]any
				_ = json.Unmarshal(index, &gotIndex)
				if !reflect.DeepEqual(gotIndex, c.Index) {
					t.Errorf("index got %#v want %#v", gotIndex, c.Index)
				}
				if _, err := os.Stat(filepath.Join(state, "async_jobs", id+".owner-lock")); err != nil {
					t.Errorf("review refresh owner lock missing: %v", err)
				}
			}
		})
	}
}

func acceptanceJob(t *testing.T, state, id string) (string, string, string, string) {
	t.Helper()
	base := t.TempDir()
	repo, worktree := filepath.Join(base, "repo"), filepath.Join(base, "worktree")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "tracked.txt"), "base\n")
	git(t, repo, "add", "--all")
	git(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "base")
	git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
	snapshot := strings.TrimSpace(string(gitOutput(t, worktree, "rev-parse", "HEAD^{tree}")))
	write(t, filepath.Join(worktree, "tracked.txt"), "changed\n")
	jobDir := filepath.Join(state, "codex_exec_mcp", "jobs")
	if err := os.MkdirAll(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	job := map[string]any{"jobId": id, "state": "SUCCEEDED", "repoRoot": repo, "worktreePath": worktree,
		"snapshot": snapshot, "reviewedSnapshot": snapshot}
	encoded, _ := json.Marshal(job)
	write(t, filepath.Join(jobDir, id+".json"), string(encoded))
	return state, repo, worktree, snapshot
}

func applyAtCurrentRevision(t *testing.T, state, id string) map[string]any {
	t.Helper()
	job := readJob(filepath.Join(state, "codex_exec_mcp", "jobs"), id)
	var worktree, snapshot string
	if job == nil || !job.Get("worktreePath", &worktree) || !job.Get("snapshot", &snapshot) {
		t.Fatalf("job %s has no worktree snapshot", id)
	}
	revision, err := changedPathsDigest(worktree, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return Apply(state, map[string]any{"jobId": id, "revision": revision})
}

func TestApplyRefreshesOnlyOtherInFlightMainCheckoutBaselines(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	state, repo, worktree, _ := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), a)
	baseline := enforce.CaptureMainCheckoutBaseline(repo, nil)
	for _, tc := range []struct{ id, jobState, stage, root string }{
		{a, "SUCCEEDED", "RUNNING", repo}, {b, "RUNNING", "RUNNING", repo},
		{strings.Repeat("c", 64), "SUCCEEDED", "RUNNING", repo},
		{strings.Repeat("d", 64), "RUNNING", "RUNNING", t.TempDir()},
		{strings.Repeat("e", 64), "SUCCEEDED", "CONSUMED", repo},
	} {
		index, _ := json.Marshal(map[string]any{"jobId": tc.id, "call_key": tc.id, "stage": tc.stage})
		write(t, filepath.Join(state, "async_jobs", tc.id+".json"), string(index))
		pending, _ := json.Marshal(map[string]any{"job_id": tc.id, "main_checkout_baseline": baseline})
		write(t, filepath.Join(state, "pending", tc.id+".json"), string(pending))
		if tc.id != a {
			job, _ := json.Marshal(map[string]any{"jobId": tc.id, "state": tc.jobState, "repoRoot": tc.root, "worktreePath": worktree})
			write(t, filepath.Join(state, "codex_exec_mcp", "jobs", tc.id+".json"), string(job))
		}
	}
	result := applyAtCurrentRevision(t, state, a)
	if structured, _ := result["structuredContent"].(map[string]any); structured["applied"] != true {
		t.Fatalf("apply failed: %#v", result)
	}
	for _, id := range []string{a, b, strings.Repeat("c", 64), strings.Repeat("d", 64), strings.Repeat("e", 64)} {
		pending, err := Read(filepath.Join(state, "pending", id+".json"))
		var got map[string]any
		if err != nil || !pending.Get("main_checkout_baseline", &got) {
			t.Fatalf("read pending baseline: %v", err)
		}
		want := baseline
		if id == b || id == strings.Repeat("c", 64) {
			want = enforce.RefreshMainCheckoutBaseline(repo, baseline, []string{"tracked.txt"})
		}
		encoded, _ := json.Marshal(want)
		var normalized map[string]any
		if json.Unmarshal(encoded, &normalized) != nil || !reflect.DeepEqual(got, normalized) {
			t.Fatalf("job %s baseline = %#v, want %#v", id, got, normalized)
		}
	}
}

func TestApplyRefreshesInFlightPlanBaselineWithoutHidingLaterEdit(t *testing.T) {
	applyID, planID := strings.Repeat("a", 64), strings.Repeat("f", 64)
	state, repo, _, _ := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), applyID)
	baseline := ledger.CaptureBaseline(repo, nil, 0)
	index, _ := json.Marshal(map[string]any{"jobId": planID, "call_key": planID, "stage": "RUNNING"})
	write(t, filepath.Join(state, "async_jobs", planID+".json"), string(index))
	job, _ := json.Marshal(map[string]any{"jobId": planID, "state": "RUNNING", "repoRoot": repo})
	write(t, filepath.Join(state, "codex_exec_mcp", "jobs", planID+".json"), string(job))
	pending, _ := json.Marshal(map[string]any{"job_id": planID, "phase": "plan", "baseline": baseline})
	write(t, filepath.Join(state, "pending", planID+".json"), string(pending))

	result := applyAtCurrentRevision(t, state, applyID)
	if result["structuredContent"].(map[string]any)["applied"] != true {
		t.Fatalf("apply failed: %#v", result)
	}
	readPending, err := Read(filepath.Join(state, "pending", planID+".json"))
	var refreshed map[string]any
	if err != nil || !readPending.Get("baseline", &refreshed) {
		t.Fatalf("read refreshed plan baseline: %v", err)
	}
	delta := ledger.ComputeDelta(repo, refreshed, nil)
	if delta["status"] != ledger.OK || len(delta["changed_paths"].([]string)) != 0 {
		t.Fatalf("own apply remains in plan delta: %#v", delta)
	}

	write(t, filepath.Join(repo, "tracked.txt"), "manual edit after apply\n")
	delta = ledger.ComputeDelta(repo, refreshed, nil)
	changed, _ := delta["changed_paths"].([]string)
	if delta["status"] != ledger.OK || !reflect.DeepEqual(changed, []string{"tracked.txt"}) {
		t.Fatalf("later manual edit was hidden: %#v", delta)
	}
}

func TestApplyAcceptanceAndForegroundPaths(t *testing.T) {
	t.Run("main acceptance then apply", func(t *testing.T) {
		id := strings.Repeat("a", 64)
		state, _, worktree, snapshot := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
		revision, err := changedPathsDigest(worktree, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		accepted := Apply(state, map[string]any{"jobId": id, "acceptOnly": true, "sessionId": "session-main", "revision": revision})
		if accepted["structuredContent"].(map[string]any)["accepted"] != true {
			t.Fatalf("acceptance failed: %#v", accepted)
		}
		applied := Apply(state, map[string]any{"jobId": id})
		if applied["structuredContent"].(map[string]any)["applied"] != true {
			t.Fatalf("apply after acceptance failed: %#v", applied)
		}
	})
	t.Run("acceptance revision stale after worktree drift", func(t *testing.T) {
		id := strings.Repeat("b", 64)
		state, _, worktree, snapshot := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
		revision, err := changedPathsDigest(worktree, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		Apply(state, map[string]any{"jobId": id, "acceptOnly": true, "sessionId": "session-main", "revision": revision})
		write(t, filepath.Join(worktree, "new.txt"), "drift\n")
		got := Apply(state, map[string]any{"jobId": id})["structuredContent"].(map[string]any)
		if got["reason"] != "main Claude has not accepted this revision" {
			t.Fatalf("stale acceptance was not rejected: %#v", got)
		}
		retry := Apply(state, map[string]any{"jobId": id})["structuredContent"].(map[string]any)
		if retry["reason"] != "main Claude has not accepted this revision" {
			t.Fatalf("retry after stale acceptance was not rejected: %#v", retry)
		}
	})
	t.Run("plain apply without acceptance or revision is denied", func(t *testing.T) {
		id := strings.Repeat("c", 64)
		state, _, _, _ := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
		got := Apply(state, map[string]any{"jobId": id})["structuredContent"].(map[string]any)
		if got["applied"] != false || got["reason"] != "main Claude has not accepted this revision" {
			t.Fatalf("unaccepted plain apply was not denied: %#v", got)
		}
	})
	t.Run("matching plain revision accepts and applies", func(t *testing.T) {
		id := strings.Repeat("9", 64)
		state, _, worktree, snapshot := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
		revision, err := changedPathsDigest(worktree, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		response := Apply(state, map[string]any{"jobId": id, "revision": revision, "sessionId": "session-main"})
		got := response["structuredContent"].(map[string]any)
		if got["applied"] != true || response["isError"] == true {
			t.Fatalf("matching revision did not accept and apply: %#v", response)
		}
	})
	t.Run("stale plain revision is denied", func(t *testing.T) {
		id := strings.Repeat("7", 64)
		state, _, worktree, snapshot := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
		revision, err := changedPathsDigest(worktree, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		got := Apply(state, map[string]any{"jobId": id, "revision": revision + "stale", "sessionId": "session-main"})["structuredContent"].(map[string]any)
		if got["applied"] != false || got["reason"] != "main Claude has not accepted this revision" {
			t.Fatalf("stale revision was not denied: %#v", got)
		}
	})
	t.Run("string acceptOnly is rejected before apply", func(t *testing.T) {
		id := strings.Repeat("e", 64)
		state, _, worktree, _ := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
		got := Apply(state, map[string]any{"jobId": id, "acceptOnly": "true"})
		result := got["structuredContent"].(map[string]any)
		if result["applied"] != false || got["isError"] != true || result["reason"] != "acceptOnly must be a boolean; use true to record acceptance without applying." {
			t.Fatalf("malformed acceptOnly was not rejected: %#v", got)
		}
		content, err := os.ReadFile(filepath.Join(worktree, "tracked.txt"))
		if err != nil || string(content) != "changed\n" {
			t.Fatalf("malformed acceptOnly reached apply: %q, %v", content, err)
		}
	})
	t.Run("accepted false is an error", func(t *testing.T) {
		got := applyToolResult(map[string]any{"accepted": false, "reason": "rejected"})
		if got["isError"] != true || got["structuredContent"].(map[string]any)["reason"] != "rejected" {
			t.Fatalf("accepted false was not reported as an error: %#v", got)
		}
	})
	t.Run("stale acceptance text", func(t *testing.T) {
		id := strings.Repeat("f", 64)
		state, _, worktree, snapshot := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
		revision, err := changedPathsDigest(worktree, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		got := Apply(state, map[string]any{"jobId": id, "acceptOnly": true, "sessionId": "session-main", "revision": revision + "stale"})
		result := got["structuredContent"].(map[string]any)
		if got["isError"] != true || result["accepted"] != false || result["reason"] != "Reviewed revision is unavailable or stale. Call codex_result, review the refreshed bundle, then retry acceptance." {
			t.Fatalf("stale acceptance text mismatch: %#v", got)
		}
	})
}

func TestApplyRecordsOnlyOwningPlan(t *testing.T) {
	id := strings.Repeat("d", 64)
	state, repo, _, _ := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), id)
	artifact := filepath.Join(t.TempDir(), "plan.md")
	write(t, artifact, "accepted")
	for _, planID := range []string{"plan-a", "plan-b"} {
		if _, err := contextio.AcceptPlan(state, repo, planID, artifact, []int{1}); err != nil {
			t.Fatal(err)
		}
	}
	taskID := "plan-a-m1of1-p1c"
	if _, matched, err := contextio.BindPlanJob(state, repo, taskID, id); err != nil || !matched {
		t.Fatalf("bind owning plan: matched=%v err=%v", matched, err)
	}
	jobPath := filepath.Join(state, "codex_exec_mcp", "jobs", id+".json")
	var job map[string]any
	data, err := os.ReadFile(jobPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &job); err != nil {
		t.Fatal(err)
	}
	job["taskId"] = taskID
	data, err = json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	write(t, jobPath, string(data))
	planBytes := func() []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(state, "projects", contextio.ProjectKey(repo), "active_plan.json"))
		if err != nil {
			t.Fatal(err)
		}
		var collection struct {
			Plans []json.RawMessage `json:"plans"`
		}
		if err := json.Unmarshal(data, &collection); err != nil {
			t.Fatal(err)
		}
		for _, raw := range collection.Plans {
			var plan struct {
				TaskID string `json:"task_id"`
			}
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatal(err)
			}
			if plan.TaskID == "plan-b" {
				return raw
			}
		}
		t.Fatal("plan B missing from collection")
		return nil
	}
	beforeBBytes := planBytes()
	result := applyAtCurrentRevision(t, state, id)["structuredContent"].(map[string]any)
	if result["applied"] != true {
		t.Fatalf("apply failed: %#v", result)
	}
	afterBBytes := planBytes()
	if string(afterBBytes) != string(beforeBBytes) {
		t.Fatalf("applying plan A changed plan B:\nbefore %s\nafter  %s", beforeBBytes, afterBBytes)
	}
}

func TestApplyCachedRepeatRecordsDecisionAndReleasesLease(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	worktree := filepath.Join(base, "worktree")
	state := filepath.Join(base, "state")
	jobID := "cached-job"
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(worktree, 0700); err != nil {
		t.Fatal(err)
	}
	jobDir := filepath.Join(state, "codex_exec_mcp", "jobs")
	job := map[string]any{
		"jobId": jobID, "state": "SUCCEEDED", "taskId": "task-1",
		"repoRoot": repo, "worktreePath": worktree, "applyState": "applied",
		"applyResult": map[string]any{"applied": true, "paths": []any{"tracked.txt"}},
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(jobDir, jobID+".json"), string(encoded))

	var decisions, releases int
	options := ApplyOptions{
		RecordDecision: func(got map[string]any, decision, kind, sourceJobID string) {
			decisions++
			if got["taskId"] != "task-1" || decision != "accepted" || kind != "apply" || sourceJobID != jobID {
				t.Errorf("unexpected decision: job=%#v decision=%q kind=%q sourceJobID=%q", got, decision, kind, sourceJobID)
			}
		},
		ReleaseScopeLease: func(gotState, gotJobID string) bool {
			releases++
			if gotState != state || gotJobID != jobID {
				t.Errorf("unexpected lease release: state=%q jobID=%q", gotState, gotJobID)
			}
			return true
		},
	}
	result := Apply(state, map[string]any{"jobId": jobID}, options)
	if result["structuredContent"] == nil {
		t.Fatalf("missing cached result: %#v", result)
	}
	if decisions != 1 || releases != 1 {
		t.Fatalf("side effects: decision calls=%d lease releases=%d; want 1 each", decisions, releases)
	}
}

func TestApplyCachedRepeatReleasesLeaseAfterWorktreeRemoval(t *testing.T) {
	jobID := strings.Repeat("c", 64)
	state, repo, worktree, snapshot := acceptanceJob(t, filepath.Join(t.TempDir(), "state"), jobID)
	revision, err := changedPathsDigest(worktree, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	project, owner := "0123456789abcdef", strings.Repeat("e", 64)
	store := lease.New(filepath.Join(state, "projects", project))
	if got := store.Acquire(owner, "apply-task", []string{"src"}, lease.AcquireOptions{JobID: &jobID}, 100); got.Status != "OK" {
		t.Fatalf("seed active scope lease: %#v", got)
	}
	job := map[string]any{
		"jobId": jobID, "state": "SUCCEEDED", "repoRoot": repo,
		"worktreePath": worktree, "applyState": "applied",
		"applyResult": map[string]any{"applied": true, "paths": []any{"tracked.txt"}},
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(state, "codex_exec_mcp", "jobs", jobID+".json"), string(encoded))
	index, err := json.Marshal(map[string]any{"jobId": jobID, "project_key": project, "call_key": owner})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(state, "async_jobs", jobID+".json"), string(index))
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatal(err)
	}

	result := Apply(state, map[string]any{"jobId": jobID, "revision": revision})
	if result["structuredContent"] == nil {
		t.Fatalf("missing cached result: %#v", result)
	}
	data, err := os.ReadFile(filepath.Join(state, "projects", project, "scope_leases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	owners := value["owners"].(map[string]any)
	if got := owners[owner].(map[string]any)["state"]; got != "RELEASED" {
		t.Fatalf("scope lease state = %v, want RELEASED", got)
	}
}

func TestApplyFreshSuccessReleasesActiveScopeLease(t *testing.T) {
	base := t.TempDir()
	state, repo, worktree := filepath.Join(base, "state"), filepath.Join(base, "repo"), filepath.Join(base, "worktree")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "tracked.txt"), "base\n")
	git(t, repo, "add", "--all")
	git(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "base")
	git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
	snapshot, err := ledger.CheckoutSnapshot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(worktree, "tracked.txt"), "worker change\n")
	jobID := strings.Repeat("b", 64)
	project, owner := "0123456789abcdef", strings.Repeat("f", 64)
	store := lease.New(filepath.Join(state, "projects", project))
	if got := store.Acquire(owner, "apply-task", []string{"src"}, lease.AcquireOptions{JobID: &jobID}, 100); got.Status != "OK" {
		t.Fatalf("seed active scope lease: %#v", got)
	}
	index, err := json.Marshal(map[string]any{"jobId": jobID, "project_key": project, "call_key": owner})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(state, "async_jobs", jobID+".json"), string(index))
	job := map[string]any{
		"jobId": jobID, "state": "SUCCEEDED", "repoRoot": repo,
		"worktreePath": worktree, "snapshot": snapshot, "reviewedSnapshot": snapshot,
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(state, "codex_exec_mcp", "jobs", jobID+".json"), string(encoded))
	data, err := os.ReadFile(filepath.Join(state, "projects", project, "scope_leases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	owners := value["owners"].(map[string]any)
	if got := owners[owner].(map[string]any)["state"]; got != "ACTIVE" {
		t.Fatalf("seed scope lease state = %v, want ACTIVE", got)
	}

	result := applyAtCurrentRevision(t, state, jobID)
	if structured, _ := result["structuredContent"].(map[string]any); structured["applied"] != true {
		t.Fatalf("fresh apply failed: %#v", result)
	}
	data, err = os.ReadFile(filepath.Join(state, "projects", project, "scope_leases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	owners = value["owners"].(map[string]any)
	if got := owners[owner].(map[string]any)["state"]; got != "RELEASED" {
		t.Fatalf("scope lease state = %v, want RELEASED", got)
	}
}

func TestApplyFreshSuccessPersistsReviewerDecisionCountsOnce(t *testing.T) {
	base := t.TempDir()
	state, repo, worktree := filepath.Join(base, "state"), filepath.Join(base, "repo"), filepath.Join(base, "worktree")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "tracked.txt"), "base\n")
	git(t, repo, "add", "--all")
	git(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "base")
	git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
	snapshot, err := ledger.CheckoutSnapshot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(worktree, "tracked.txt"), "worker change\n")
	jobID := strings.Repeat("a", 64)
	head := strings.TrimSpace(string(gitOutput(t, repo, "rev-parse", "HEAD")))
	job := map[string]any{
		"jobId": jobID, "state": "SUCCEEDED", "taskId": "decision-task", "jobPhase": "implementation",
		"repoRoot": repo, "worktreePath": worktree, "snapshot": snapshot, "reviewedSnapshot": snapshot, "head": head,
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(state, "codex_exec_mcp", "jobs", jobID+".json"), string(encoded))
	revision, err := changedPathsDigest(worktree, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"jobId": jobID, "revision": revision, "reviewer1Valid": json.Number("3"), "reviewer1False": json.Number("1")}
	result := Apply(state, args)
	structured, _ := result["structuredContent"].(map[string]any)
	if structured["applied"] != true {
		t.Fatalf("fresh apply failed: %#v", result)
	}
	eventPath := filepath.Join(state, "telemetry", "events", "by_task", "decision-task.jsonl")
	countDecisionEvents := func(data []byte) int {
		count := 0
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			var event map[string]any
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			if event["event_type"] == "CLAUDE_DECISION_RECORDED" {
				count++
			}
		}
		return count
	}
	data, err := os.ReadFile(eventPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if got := countDecisionEvents(data); got != 1 {
		t.Fatalf("fresh apply emitted %d decision events, want 1: %s", got, data)
	}
	var event map[string]any
	for _, line := range lines {
		var candidate map[string]any
		if err := json.Unmarshal([]byte(line), &candidate); err != nil {
			t.Fatal(err)
		}
		if candidate["event_type"] == "CLAUDE_DECISION_RECORDED" {
			event = candidate
			break
		}
	}
	payload, _ := event["payload"].(map[string]any)
	if payload["reviewer1_valid_count"] != float64(3) || payload["reviewer1_false_count"] != float64(1) {
		t.Fatalf("reviewer counts were not persisted from fresh codex_apply: %#v", payload)
	}
	var applyPayload map[string]any
	applyEvents := 0
	for _, line := range lines {
		var candidate map[string]any
		if err := json.Unmarshal([]byte(line), &candidate); err != nil {
			t.Fatal(err)
		}
		if candidate["event_type"] == "APPLY_RECORDED" {
			applyEvents++
			applyPayload, _ = candidate["payload"].(map[string]any)
		}
	}
	if applyEvents != 1 || applyPayload["job_id"] != jobID || applyPayload["applied_paths_count"] != float64(1) || applyPayload["base_head"] != head || applyPayload["validation_status"] == "" {
		t.Fatalf("apply outcome telemetry missing or incomplete: count=%d payload=%#v", applyEvents, applyPayload)
	}
	result = Apply(state, args)
	if structured, _ := result["structuredContent"].(map[string]any); structured["applied"] != true {
		t.Fatalf("replayed apply failed: %#v", result)
	}
	data, err = os.ReadFile(eventPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := countDecisionEvents(data); got != 2 {
		t.Fatalf("Python-compatible replay decision count = %d, want 2", got)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := testutil.Hide(exec.Command("git", args...))
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_DATE=2000-01-01T00:00:00+00:00", "GIT_COMMITTER_DATE=2000-01-01T00:00:00+00:00")
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, b)
	}
}
func write(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

package contextio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlanMissingLinkedJobStopsBlockingAfterBindingGracePeriod(t *testing.T) {
	root, repo, artifact := planFixture(t)
	if err := os.WriteFile(artifact, []byte(readyPlanArtifact), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := AcceptPlan(root, repo, "graph", artifact, []int{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, matched, err := BindPlanJob(root, repo, "graph-m1of3", "missing-job"); err != nil || !matched {
		t.Fatalf("bind missing job = %v, %v", matched, err)
	}
	path := filepath.Join(root, "projects", state.ProjectKey, "active_plan.json")
	old := time.Now().Add(-11 * time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	got, err := ReadPlanForTask(root, repo, "graph")
	if err != nil {
		t.Fatal(err)
	}
	boundAt := got.LinkedJobBoundAt["missing-job"]
	if boundAt.IsZero() || !hasOpenLinkedJob(root, got, 1) {
		t.Fatal("fresh binding with old plan mtime must keep missing job open")
	}
	if _, _, err := BindPlanJob(root, repo, "graph-m1of3", "missing-job"); err != nil {
		t.Fatal(err)
	}
	got, err = ReadPlanForTask(root, repo, "graph")
	if err != nil {
		t.Fatal(err)
	}
	if !got.LinkedJobBoundAt["missing-job"].Equal(boundAt) {
		t.Fatal("rebinding the same job reset its binding timestamp")
	}
	delete(got.LinkedJobBoundAt, "missing-job")
	if !hasOpenLinkedJob(root, got, 1) {
		t.Fatal("legacy link without binding timestamp must remain open")
	}
	got.LinkedJobBoundAt["missing-job"] = old
	if err := writePlans(path, []*PlanState{got}); err != nil {
		t.Fatal(err)
	}
	got, err = ReadPlanForTask(root, repo, "graph")
	if err != nil {
		t.Fatal(err)
	}
	ready := readyMilestones(root, got, []*PlanState{got})
	if len(ready) == 0 || ready[0].ID != "M1" {
		t.Fatalf("missing linked job permanently blocked milestone: %+v", ready)
	}
	setLinkedJobs(got, nil)
	if len(got.LinkedJobBoundAt) != 0 {
		t.Fatal("unlinking job retained its binding timestamp")
	}
}

func TestMilestoneValidationNeedsAttentionUntilPass(t *testing.T) {
	for _, status := range []string{"SKIPPED", "FAILED", "TIMEOUT"} {
		t.Run(status, func(t *testing.T) {
			root, repo, artifact := planFixture(t)
			if err := os.WriteFile(artifact, []byte(readyPlanArtifact), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := AcceptPlan(root, repo, "graph", artifact, []int{1, 2, 3}); err != nil {
				t.Fatal(err)
			}
			if _, matched, err := BindPlanJob(root, repo, "graph-m1of3", "job-1"); err != nil || !matched {
				t.Fatalf("bind = %v, %v", matched, err)
			}
			if err := RecordPlanApply(root, repo, "graph-m1of3", "job-1"); err != nil {
				t.Fatal(err)
			}
			if err := RecordPlanValidation(root, repo, "graph-m1of3", "job-1", status); err != nil {
				t.Fatal(err)
			}
			state, err := ReadPlanForTask(root, repo, "graph")
			if err != nil {
				t.Fatal(err)
			}
			if containsMilestone(state.CompletedMilestones, 1) || planDependenciesDone(state, 3) {
				t.Fatalf("%s validation released dependent milestone: %+v", status, state)
			}
			if containsReady(state.ReadyMilestones, "M3") || containsReady(state.ReadyMilestones, "M1") != (status != "SKIPPED") {
				t.Fatalf("%s validation readiness = %+v", status, state.ReadyMilestones)
			}
			if !strings.Contains(state.PendingNextAction, "M1 host validation "+status+" needs attention") || !strings.Contains(state.PendingNextAction, "re-run host validation or re-dispatch") {
				t.Fatalf("%s validation wait is silent: %q", status, state.PendingNextAction)
			}
			if err := RecordPlanValidation(root, repo, "graph-m1of3", "job-1", "PASS"); err != nil {
				t.Fatal(err)
			}
			state, err = ReadPlanForTask(root, repo, "graph")
			if err != nil {
				t.Fatal(err)
			}
			if !containsMilestone(state.CompletedMilestones, 1) || !containsReady(state.ReadyMilestones, "M3") || strings.Contains(state.PendingNextAction, "needs attention") {
				t.Fatalf("passing revalidation did not settle attention state: %+v", state)
			}
		})
	}
}

func TestReadyMilestonesToleratesMissingJobsDirectory(t *testing.T) {
	root, repo, artifact := planFixture(t)
	if err := os.WriteFile(artifact, []byte(readyPlanArtifact), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := AcceptPlan(root, repo, "graph", artifact, []int{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	ready := readyMilestones(root, state, []*PlanState{state})
	if len(ready) == 0 {
		t.Fatal("missing jobs directory suppressed ready milestones")
	}
}

func TestReadyMilestonesSkipsJobRecordThatVanishedAfterListing(t *testing.T) {
	root, repo, artifact := planFixture(t)
	if err := os.WriteFile(artifact, []byte(readyPlanArtifact), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := AcceptPlan(root, repo, "graph", artifact, []int{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	jobs := filepath.Join(root, "codex_exec_mcp", "jobs")
	if err := os.MkdirAll(jobs, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "pruned-job.json"), filepath.Join(jobs, "pruned-job.json")); err != nil {
		t.Skipf("cannot create dangling symlink fixture: %v", err)
	}
	ready := readyMilestones(root, state, []*PlanState{state})
	if len(ready) == 0 {
		t.Fatal("vanished job record suppressed ready milestones")
	}
}

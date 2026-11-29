package learning

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestP127ReviewerVerdictsAndRuneTruncation(t *testing.T) {
	for verdict, want := range map[string]string{
		"NO_MATERIAL_FINDING_IN_REVIEWED_SCOPE": "passed",
		"CHANGES_REQUIRED":                      "failed",
		"UNCERTAIN":                             "uncertain",
		"PASS":                                  "passed",
		"FAIL":                                  "failed",
	} {
		record := makeRecord(map[string]any{"reviewerOutcome": map[string]any{"execution_status": "COMPLETED", "verdict": verdict}}, map[string]any{}, float64(1))
		if record["review"] != want {
			t.Errorf("verdict %s normalized to %v, want %s", verdict, record["review"], want)
		}
	}
	if got := truncate("😀éx", 2); got != "😀é" {
		t.Fatalf("truncate split rune or counted bytes: %q", got)
	}
}

func TestP103ReadJobFactsValidatesPathIDsAndPreservesSendBacks(t *testing.T) {
	root := t.TempDir()
	id := strings.Repeat("b", 64)
	if err := os.MkdirAll(filepath.Join(root, "projects", "project-a", "telemetry", "tasks"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "projects", "project-a", "telemetry", "tasks", "task-a.json"), []byte(`{"project_key":"project-a","task_id":"task-a","claude_acceptance":{"send_backs":3}}`), 0600); err != nil {
		t.Fatal(err)
	}
	facts := ReadJobFacts(root, map[string]any{"jobId": id, "taskId": "task-a", "project_key": "project-a", "threadId": "thread-a"})
	if record := makeRecord(map[string]any{}, facts, float64(1)); numberFloat(record["send_backs"]) != 3 {
		t.Fatalf("telemetry send-backs lost: %#v", record)
	}
	if record := makeRecord(map[string]any{}, map[string]any{"threadId": "thread-a", "reply_send_backs": 2}, float64(1)); record["send_backs"] != nil {
		t.Fatalf("send-backs inferred without telemetry: %#v", record)
	}
	unsafe := ReadJobFacts(root, map[string]any{"jobId": id, "taskId": "../task-a", "project_key": "project-a"})
	if unsafe["task_assessment"] != nil {
		t.Fatalf("unsafe task id loaded task assessment: %#v", unsafe)
	}
	traversal := ReadJobFacts(root, map[string]any{"jobId": "../outside", "taskId": "task-a", "project_key": "project-a"})
	if traversal["task_assessment"] != nil || traversal["project_key"] != nil {
		t.Fatalf("unsafe job id should not inspect persisted facts: %#v", traversal)
	}
}

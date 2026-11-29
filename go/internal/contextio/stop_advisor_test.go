package contextio

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestTranscriptTaskResultIDWithoutHash(t *testing.T) {
	for _, result := range []map[string]any{
		{"content": "Task 1 created"},
		{"content": "Task #1 created"},
	} {
		if got := transcriptTaskResultIDFor(result); got != "1" {
			t.Errorf("transcriptTaskResultIDFor(%v) = %q, want 1", result, got)
		}
	}
	records := []map[string]any{
		{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "name": "TaskCreate", "id": "create-1", "input": map[string]any{"subject": "work"}}}}},
		{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "create-1", "content": "Task 1 created"}}}},
		{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "name": "TaskUpdate", "input": map[string]any{"taskId": "1", "status": "completed"}}}}},
	}
	if got := openTranscriptTasks(records); len(got) != 0 {
		t.Fatalf("openTranscriptTasks = %v, want completed task omitted", got)
	}
}

func TestLifecycleDeliveryPreservesReplacedNotices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compaction_advisor.json")
	const session = "lifecycle-race"
	if err := updateAdvisorState(path, session, func(state map[string]any) {
		state["maintenance_pending"] = map[string]any{"notice_file": "report.json", "text": "old report"}
		state["version_pending"] = map[string]any{"version": "1.0"}
		state["fallback_pending"] = map[string]any{"line": "old question", "model": "model-x", "project": "repo"}
	}); err != nil {
		t.Fatal(err)
	}
	selected := readAdvisorState(path, session)
	if lifecycleGuidance(selected) == "" {
		t.Fatal("no lifecycle content selected")
	}
	// Replace content under the same file/model identity, and queue a new notice,
	// after selecting the hook output but before recording its delivery.
	if err := updateAdvisorState(path, session, func(state map[string]any) {
		state["maintenance_pending"].(map[string]any)["text"] = "new report"
		state["fallback_pending"].(map[string]any)["line"] = "new question"
		state["leader_pending"] = map[string]any{"model": "new-leader", "successes": 1, "sample_count": 1}
	}); err != nil {
		t.Fatal(err)
	}
	if err := updateAdvisorState(path, session, func(latest map[string]any) { markLifecycleDelivered(latest, selected) }); err != nil {
		t.Fatal(err)
	}
	state := readAdvisorState(path, session)
	for _, field := range []string{"maintenance_pending", "fallback_pending", "leader_pending"} {
		if state[field].(map[string]any)["delivered"] == true {
			t.Errorf("unshown %s marked delivered", field)
		}
	}
	if state["version_pending"].(map[string]any)["delivered"] != true {
		t.Error("unchanged version notice was not marked delivered")
	}
}

func TestPromptRetryContextConsumesRetryQueuedWhileWaiting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compaction_advisor.json")
	const session = "retry-race"
	if err := updateAdvisorState(path, session, func(state map[string]any) {
		state["codex_retry_pending"], state["codex_retry_count"] = "old retry", 2
	}); err != nil {
		t.Fatal(err)
	}
	release, err := LockFile(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			_ = release()
		}
	}()
	done := make(chan string, 1)
	go func() { done <- promptRetryContext(path, session) }()
	select {
	case got := <-done:
		t.Fatalf("retry reader completed while writer held lock: %q", got)
	case <-time.After(100 * time.Millisecond):
	}
	// Act as the writer that owns the lock and publishes a replacement retry.
	state := readAdvisorState(path, session)
	state["codex_retry_pending"] = "new retry"
	if err := writeJSONAtomically(path, state); err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	release = nil
	select {
	case got := <-done:
		if want := "Previous turn ended with an unfinished Purser step: new retry"; got != want {
			t.Fatalf("retry context = %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retry reader did not finish after lock release")
	}
	state = readAdvisorState(path, session)
	if state["codex_retry_pending"] != false || number(state["codex_retry_count"]) != 0 {
		t.Fatalf("consumed retry was not cleared: %v", state)
	}
}

func TestTranscriptTurnStartUsesLastCompactBoundary(t *testing.T) {
	records := []map[string]any{
		{"type": "user"},
		{"type": "assistant"},
		{"type": "system", "subtype": "compact_boundary"},
		{"type": "assistant"},
	}
	if got := transcriptTurnStart(records); got != 2 {
		t.Fatalf("transcriptTurnStart = %d, want last compact boundary at 2", got)
	}
}

func TestFallbackAnchorShownWithOtherAnchors(t *testing.T) {
	reply := "> ⚓ **Codex: model-x ready**\n> ⚓ **Job board updated**\n"
	if !fallbackAnchorShown(reply, "model-x") {
		t.Fatal("fallback anchor was not recognized when another anchor was present")
	}
}

func TestConcurrentAdvisorUpdatesPreserveFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compaction_advisor.json")
	const session = "session"
	if err := updateAdvisorState(path, session, func(state map[string]any) {
		state["last_plan_pointer"] = "plan-a"
		state["last_suggested_context"] = 100
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			field := fmt.Sprintf("writer_%d", i)
			if err := updateAdvisorState(path, session, func(state map[string]any) { state[field] = i }); err != nil {
				t.Errorf("writer %d: %v", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	state := readAdvisorState(path, session)
	if state["last_plan_pointer"] != "plan-a" || number(state["last_suggested_context"]) != 100 {
		t.Fatalf("initial advisor fields were lost: %s", data)
	}
	for i := 0; i < 8; i++ {
		field := fmt.Sprintf("writer_%d", i)
		if number(state[field]) != i {
			t.Errorf("%s = %v, want %d", field, state[field], i)
		}
	}
}

func TestAdvisorStateChangesPreserveConcurrentNumericUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compaction_advisor.json")
	const session = "numeric-change"
	state := readAdvisorState(path, session)
	state["reminder_messages"] = 1
	before := cloneAdvisorState(state)
	if err := updateAdvisorState(path, session, func(latest map[string]any) {
		latest["reminder_messages"] = 2
	}); err != nil {
		t.Fatal(err)
	}
	state["last_task_id"] = "new-task"
	if err := writeAdvisorStateChanges(path, session, before, state); err != nil {
		t.Fatal(err)
	}
	latest := readAdvisorState(path, session)
	if number(latest["reminder_messages"]) != 2 || latest["last_task_id"] != "new-task" {
		t.Fatalf("concurrent numeric update or local change lost: %v", latest)
	}
}

func TestAdvisorStateChangesDeleteRemovedKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compaction_advisor.json")
	const session = "deleted-key"
	if err := updateAdvisorState(path, session, func(state map[string]any) {
		state["last_plan_pointer"] = "old-plan"
	}); err != nil {
		t.Fatal(err)
	}
	state := readAdvisorState(path, session)
	before := cloneAdvisorState(state)
	delete(state, "last_plan_pointer")
	if err := writeAdvisorStateChanges(path, session, before, state); err != nil {
		t.Fatal(err)
	}
	if value, exists := readAdvisorState(path, session)["last_plan_pointer"]; exists {
		t.Fatalf("deleted plan pointer remains: %v", value)
	}
}

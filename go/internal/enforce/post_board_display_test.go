package enforce

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"purser-hook/internal/contextio"
)

func TestPostBoardCountsOnlyConfirmedFinishedDisplays(t *testing.T) {
	for _, assistantIDs := range []bool{false, true} {
		t.Run(fmt.Sprintf("assistantIDs=%t", assistantIDs), func(t *testing.T) {
			testPostBoardDisplays(t, assistantIDs)
		})
	}
}

func testPostBoardDisplays(t *testing.T, assistantIDs bool) {
	root := preTempDir(t)
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PURSER_STATE_DIR", root)
	contextio.RecordUserLanguage(root, "Turkish")
	project := contextio.ProjectKey(repo)
	event := map[string]any{"cwd": repo, "session_id": "board-display", "stop_hook_active": true,
		"transcript_path": filepath.Join(root, "transcript.jsonl")}
	id, activeID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, job := range []map[string]any{
		{"jobId": id, "state": "SUCCEEDED", "label": "Finished", "boardDisplayCount": 0, "finishedAt": time.Now().Unix()},
		{"jobId": activeID, "state": "RUNNING", "label": "Active", "boardDisplayCount": 0},
	} {
		job["repoRoot"], job["call"] = repo, "call"
		jobID := stringValue(job["jobId"])
		if err := atomicAdmissionJSON(filepath.Join(root, "codex_exec_mcp", "jobs", jobID+".json"), job); err != nil {
			t.Fatal(err)
		}
		if err := atomicAdmissionJSON(filepath.Join(root, "async_jobs", jobID+".json"), map[string]any{
			"jobId": jobID, "call": "call", "project_key": project,
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int) {
		t.Helper()
		job := readBoardJSON(filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"))
		if got := int(boardNumber(job["boardDisplayCount"])); got != want {
			t.Fatalf("display count = %d, want %d", got, want)
		}
	}
	for display := 1; display <= 2; display++ {
		// A bounded transcript tail may put distinct user turns at the same index.
		transcript := fmt.Sprintf("{\"type\":\"user\",\"uuid\":\"user-%d\",\"message\":{\"role\":\"user\",\"content\":\"Next\"}}\n", display)
		if assistantIDs {
			transcript = "{\"type\":\"user\",\"uuid\":\"same-user\",\"message\":{\"role\":\"user\",\"content\":\"Next\"}}\n"
		}
		if err := os.WriteFile(stringValue(event["transcript_path"]), []byte(transcript), 0600); err != nil {
			t.Fatal(err)
		}
		queuePostReceipt(root, event, repo, "Dispatch receipt")
		board := postProjectJobBoard(root, event, repo, project)
		if !strings.Contains(board, "Finished") {
			t.Fatal("finished job missing from board")
		}
		pending := mapValue(readPostReceiptState(postReceiptStatePath(root, repo), "board-display")["dispatch_pending"])
		ids, _ := pending["board_job_ids"].([]any)
		if len(ids) != 1 || ids[0] != id {
			t.Fatalf("finished board IDs = %v", ids)
		}
		event["last_assistant_message"] = "No board shown."
		contextio.Stop(event, time.Now())
		check(display - 1)
		visible, _, _ := strings.Cut(board, "\nRender this job board ")
		visible = strings.NewReplacer(
			"Purser jobs:", "Purser işleri:",
			"⚓ Task | Model | State | ETA | Review | Apply", "⚓ Görev | Model | Durum | Süre | İnceleme | Uygulama",
			"coding", "kodlanıyor", "coded · fetching result", "kodlandı · sonuç alınıyor",
		).Replace(visible)
		if assistantIDs {
			record, err := json.Marshal(map[string]any{"type": "assistant", "uuid": fmt.Sprintf("delivery-%d", display), "message": map[string]any{"content": visible}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stringValue(event["transcript_path"]), append([]byte(transcript), record...), 0600); err != nil {
				t.Fatal(err)
			}
		}
		event["last_assistant_message"] = visible
		contextio.Stop(event, time.Now())
		check(display)
		// A missing receipt keeps the board pending, without recounting it.
		event["last_assistant_message"] = visible + "\nDispatch receipt"
		contextio.Stop(event, time.Now())
		check(display)
		if state := readPostReceiptState(postReceiptStatePath(root, repo), "board-display"); state["dispatch_pending"] != nil {
			t.Fatal("translated board and receipt did not clear the Stop reminder")
		}
		// Recreate pending state, as after a failed state write or cached receipt.
		if err := atomicAdmissionJSON(postReceiptStatePath(root, repo), map[string]any{
			"session_id": "board-display", "dispatch_pending": pending,
		}); err != nil {
			t.Fatal(err)
		}
		contextio.Stop(event, time.Now())
		check(display)
	}
	board := postProjectJobBoard(root, event, repo, project)
	if strings.Contains(board, "Finished") || !strings.Contains(board, "Active") {
		t.Fatalf("board after two displays = %q", board)
	}
	active := readBoardJSON(filepath.Join(root, "codex_exec_mcp", "jobs", activeID+".json"))
	if boardNumber(active["boardDisplayCount"]) != 0 {
		t.Fatal("active job counted as a finished display")
	}
	job := readBoardJSON(filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"))
	job["boardDisplayCount"], job["finishedAt"] = 0, time.Now().Add(-time.Hour).Unix()
	job["applyState"], job["appliedAt"] = "applied", time.Now().Unix()
	if err := atomicAdmissionJSON(filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), job); err != nil {
		t.Fatal(err)
	}
	if board := postProjectJobBoard(root, event, repo, project); strings.Contains(board, "Finished") {
		t.Fatal("recent apply revived a job finished an hour ago")
	}
}

package enforce

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"purser-hook/internal/review"
)

func TestSchedulePostReviewReadsShippedNestedGateAndProfileOverride(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", ".claude", "hooks", "orchestrator", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var loaded map[string]any
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatal(err)
	}

	newReview := func(resolved postProfile) map[string]any {
		bundle := baseBundle("")
		bundle["thread_id"] = "thread"
		bundle["worker_validation"] = map[string]any{"status": "PASS"}
		bundle["delta"] = map[string]any{"status": "OK", "changed_file_count": 1, "changed_line_count": 1, "changed_paths": []any{"src/file.go"}}
		schedulePostReview(t.TempDir(), map[string]any{"phase": "implementation", "route": "normal", "task_contract_grounded": true}, bundle,
			resolved, nil, loaded, time.Second, true, true)
		return bundle
	}

	bundle := newReview(postProfile{})
	if bundle["reviewer1_skipped_reason"] != review.BelowThreshold {
		t.Fatalf("nested shipped threshold reason = %v, want %s", bundle["reviewer1_skipped_reason"], review.BelowThreshold)
	}

	resolved := postProfile{Stored: true, SkipMaxFiles: intAddr(0), SkipMaxLines: intAddr(0)}
	bundle = newReview(resolved)
	if bundle["reviewer1_skipped_reason"] != nil {
		t.Fatalf("stricter profile override skipped reviewer: %v", bundle["reviewer1_skipped_reason"])
	}
}

func TestPostAsyncDispatchRunsConfiguredChecks(t *testing.T) {
	pluginRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PLUGIN_ROOT", pluginRoot)
	t.Setenv("USERPROFILE", t.TempDir())
	state, repo, event, _, pending, original, _, _, _ := newAsyncSuccessCase(t, "configured_checks")
	if err := os.WriteFile(filepath.Join(repo, "src", "file.go"), []byte("package src\n// async delta\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pending["profile_checks"] = []any{map[string]any{
		"name": "configured async check", "argv": []any{"go", "version"}, "when": []any{"src/**"}, "timeout_seconds": 10,
	}}
	if err := writeAsyncObject(pendingPathForAsync(state, original), pending); err != nil {
		t.Fatal(err)
	}
	response, err := postAsyncDispatch(event, state)
	if err != nil {
		t.Fatal(err)
	}
	bundle := responseBundle(t, response)
	checks := mapValue(bundle["hook_checks"])
	results, _ := checks["results"].([]any)
	if checks["status"] != "PASS" || len(results) != 1 || mapValue(results[0])["name"] != "configured async check" {
		t.Fatalf("async configured checks = %#v", checks)
	}
}

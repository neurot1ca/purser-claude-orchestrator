package review

import (
	"strings"
	"testing"
)

func TestP131AgyReviewerEffortIsValidatedAndPassed(t *testing.T) {
	adapter, err := ReviewerAdapter("agy")
	if err != nil {
		t.Fatal(err)
	}
	config := map[string]any{
		"reviewer1_executable":      "agy",
		"reviewer1_model_requested": "gemini-3.8-flash-high",
		"reviewer1_effort":          "high",
	}
	command, err := adapter.BuildCommand("review", map[string]any{"type": "object"}, config, CommandOptions{})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(command, "\x00")
	if !strings.Contains(joined, "--effort\x00high") {
		t.Fatalf("agy command does not carry reviewer effort: %#v", command)
	}
	config["reviewer1_effort"] = "xhigh"
	if _, err := adapter.BuildCommand("review", map[string]any{"type": "object"}, config, CommandOptions{}); err == nil {
		t.Fatal("unsupported agy reviewer effort was accepted")
	}
}

package review

import "testing"

func TestReviewerFamilyUsesModelSlugBehindOpenCodeGateway(t *testing.T) {
	opencode, err := ReviewerAdapter("opencode")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		model string
		want  string
	}{
		{"github-copilot/claude-sonnet-4", "anthropic"},
		{"amazon-bedrock/anthropic.claude-3-7-sonnet", "anthropic"},
		{"vertex/gemini-2.5", "google"},
		{"openrouter/anthropic/claude-sonnet-4", "anthropic"},
		{"anthropic/claude-sonnet-4", "anthropic"},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := opencode.Family(tt.model); got != tt.want {
				t.Fatalf("Family(%q) = %q, want %q", tt.model, got, tt.want)
			}
		})
	}
}

func TestCursorReviewerFamilyRecognizesCaseInsensitiveSlugs(t *testing.T) {
	cursorAdapter, err := ReviewerAdapter("cursor")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		model string
		want  string
	}{
		{"SoNnEt-4", "anthropic"},
		{"OPUS-4", "anthropic"},
		{"Haiku-3.5", "anthropic"},
		{"O1", "openai"},
		{"o3-mini", "openai"},
		{"O4-mini", "openai"},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := cursorAdapter.Family(tt.model); got != tt.want {
				t.Fatalf("Family(%q) = %q, want %q", tt.model, got, tt.want)
			}
		})
	}
}

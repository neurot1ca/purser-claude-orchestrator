package models

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdvisor(t *testing.T) {
	cases := []struct {
		name, listing string
		config        map[string]any
		model, effort string
		wantError     bool
	}{
		{"latest numeric Astra", `{"models":[{"slug":"gpt-6-astra","visibility":"list","supported_reasoning_levels":[{"effort":"high"}]},{"slug":"gpt-6.2-astra","visibility":"list","supported_reasoning_levels":[{"effort":"xhigh"}]},{"slug":"gpt-99-astra-fast","visibility":"list","supported_reasoning_levels":[{"effort":"xhigh"}]},{"slug":"vendor/gpt-90-astra","visibility":"list","supported_reasoning_levels":[{"effort":"xhigh"}]}]}`, nil, "gpt-6.2-astra", "xhigh", false},
		{"same model effort fallback", `{"models":[{"slug":"gpt-6.2-astra","visibility":"list","supported_reasoning_levels":[{"effort":"high"}]}]}`, nil, "gpt-6.2-astra", "high", false},
		{"no different model fallback", `{"models":[{"slug":"gpt-6-astra","visibility":"list","supported_reasoning_levels":[{"effort":"high"}]},{"slug":"gpt-6.2-astra","visibility":"list","supported_reasoning_levels":[{"effort":"low"}]}]}`, nil, "", "", true},
		{"exact explicit selection", `{"models":[{"slug":"gpt-6.2-astra","visibility":"list","supported_reasoning_levels":[{"effort":"low"}]}]}`, map[string]any{"advisor": map[string]any{"agent": "codex", "model": "gpt-6.2-astra", "effort": "low"}}, "gpt-6.2-astra", "low", false},
		{"non Codex", `{}`, map[string]any{"advisor": map[string]any{"agent": "claude"}}, "", "", true},
		{"model unavailable", `{"models":[{"slug":"gpt-6-astra","visibility":"list","supported_reasoning_levels":[{"effort":"high"}]}]}`, map[string]any{"advisor": map[string]any{"model": "gpt-6.2-astra"}}, "", "", true},
		{"missing capability data", `{"models":[{"slug":"gpt-6-astra","visibility":"list","supported_reasoning_levels":[]}]}`, nil, "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "missing capability data" {
				oldLookPath, oldRun := lookPath, runListingCommand
				t.Cleanup(func() { lookPath, runListingCommand = oldLookPath, oldRun })
				lookPath = func(string) (string, error) { return "mock-codex", nil }
				runListingCommand = func(context.Context, *exec.Cmd) ([]byte, error) { return []byte(tc.listing), nil }
			}
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			if err := os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(tc.listing), 0600); err != nil {
				t.Fatal(err)
			}
			model, effort, err := SelectAdvisor(tc.config)
			if tc.wantError {
				if err == nil {
					t.Fatalf("selection = %q/%q, want error", model, effort)
				}
				return
			}
			if err != nil || model != tc.model || effort != tc.effort {
				t.Fatalf("selection = %q/%q, %v", model, effort, err)
			}
		})
	}
	t.Setenv("CODEX_HOME", t.TempDir())
	oldLookPath, oldRun := lookPath, runListingCommand
	t.Cleanup(func() { lookPath, runListingCommand = oldLookPath, oldRun })
	lookPath = func(string) (string, error) { return "", errors.New("not installed") }
	if _, _, err := SelectAdvisor(map[string]any{"advisor": map[string]any{"agent": "codex"}}); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("missing listing error = %v", err)
	}
}

func TestAdvisorRejectsNonTable(t *testing.T) {
	if _, _, err := SelectAdvisor(map[string]any{"advisor": "codex"}); err == nil || err.Error() != "advisor configuration must be a table" {
		t.Fatalf("non-table advisor error = %v", err)
	}
}

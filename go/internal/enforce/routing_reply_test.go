package enforce

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"purser-hook/internal/ledger"
)

func TestReplyRouteAdoptionAndMismatch(t *testing.T) {
	configBytes, err := os.ReadFile("../../../.claude/hooks/orchestrator/config.json")
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	decoder := json.NewDecoder(bytes.NewReader(configBytes))
	decoder.UseNumber()
	if err := decoder.Decode(&config); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name, recordedRoute, requestedRoute, requestedPhase, basis string
		wantCode, wantRoute, wantMessage                           string
	}{
		{name: "lower route adopted without a second basis", recordedRoute: "consequential", requestedRoute: "normal", requestedPhase: "implementation", wantCode: "VALID", wantRoute: "consequential"},
		{name: "equal route unchanged", recordedRoute: "normal", requestedRoute: "normal", requestedPhase: "implementation", wantCode: "VALID", wantRoute: "normal"},
		{name: "higher route refused with correction", recordedRoute: "subtle", requestedRoute: "normal", requestedPhase: "implementation", basis: "design choice remains", wantCode: "THREAD_ROUTE_MISMATCH", wantMessage: "recorded for route subtle; this codex-reply requests route normal. Resend with route=subtle on this thread, or start a fresh thread (mode new) to escalate."},
		{name: "unknown route refused", recordedRoute: "subtle", requestedRoute: "operation", requestedPhase: "implementation", wantCode: "THREAD_ROUTE_MISMATCH"},
		{name: "phase mismatch remains refused", recordedRoute: "subtle", requestedRoute: "subtle", requestedPhase: "operation", wantCode: "THREAD_PHASE_MISMATCH"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "repo")
			if err := os.MkdirAll(root, 0700); err != nil {
				t.Fatal(err)
			}
			runtimeRoot := filepath.Join(t.TempDir(), "runtime")
			threadID := "reply-thread"
			record := ledger.BuildSessionRecord("reply-task", &threadID, tc.recordedRoute, "gpt-6.1-sol", "high", map[string]any{
				"phase": "implementation", "scope": []any{"src/a.go"}, "label": "reply task",
			})
			if saved := ledger.Save(filepath.Join(runtimeRoot, "projects", projectKey(&root)), record); saved.Status != ledger.OK {
				t.Fatalf("save thread record: %#v", saved)
			}

			prompt := "ORCH|task=reply-task|phase=" + tc.requestedPhase + "|route=" + tc.requestedRoute + "|reason=continue"
			if tc.basis != "" {
				prompt += "|basis=" + tc.basis
			}
			prompt += "|scope=src/a.go\nContinue."
			got := RecoverReply(map[string]any{"tool_input": map[string]any{"threadId": threadID, "prompt": prompt}}, runtimeRoot, &root, config)
			if got.Code != tc.wantCode {
				t.Fatalf("recovery code = %q, want %q (%s)", got.Code, tc.wantCode, got.Message)
			}
			if tc.wantRoute != "" {
				if got.Parsed.Route == nil || *got.Parsed.Route != tc.wantRoute {
					t.Fatalf("parsed route = %v, want %q", got.Parsed.Route, tc.wantRoute)
				}
				if got.Route.Route != tc.wantRoute {
					t.Fatalf("resolved route = %v, want %q", got.Route.Route, tc.wantRoute)
				}
			}
			if tc.wantMessage != "" && !strings.Contains(got.Message, tc.wantMessage) {
				t.Fatalf("message = %q, want it to contain %q", got.Message, tc.wantMessage)
			}
		})
	}
}

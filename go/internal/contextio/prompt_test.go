package contextio

import (
	"strings"
	"testing"
)

func TestFreshSessionNudgeWorkClassModels(t *testing.T) {
	for _, want := range []string{
		"runbook, release, CI rerun, measurement and known-cause fix use claude-sonnet-5-5 at medium",
		"unknown-cause bug investigation and design use claude-opus-5-5 at medium",
		"when unclear, omit both so the session inherits this one",
		"open a fresh session for code changes, bug investigations and multi-file work. Its first message must be short and self-contained: wanted result, repository and any open job or validation ID, decisions already made, remaining work, and what to report back.",
		"check its result first: archive it with `archive_session` only if its work is committed or complete, nothing awaits the user, and no related job or validation is pending; otherwise leave it and tell the user.",
		"Pass model and effort to `start_session` by work class:",
	} {
		if !strings.Contains(freshSessionNudgeText, want) {
			t.Errorf("freshSessionNudgeText does not contain %q", want)
		}
	}
}

func TestSessionGuidanceIncludesFreshSessionFallback(t *testing.T) {
	const fallback = "If `start_session` is unavailable or refuses, continue here through `purser:dispatcher`; never ask the user to start it, and continue accepted plan milestones without asking unless a real product or text decision is needed."
	for name, guidance := range map[string]string{
		"routing":             routingGuidance,
		"fresh session nudge": freshSessionNudgeText,
	} {
		if !strings.Contains(guidance, fallback) {
			t.Errorf("%s guidance does not contain the fresh-session fallback", name)
		}
	}
}

func TestPlanningHint(t *testing.T) {
	tests := []struct {
		name   string
		prompt string
		want   bool
	}{
		{name: "plain planning word", prompt: "Please plan the migration", want: true},
		{name: "Turkish planning word", prompt: "Bunu planlayalım", want: true},
		{name: "Turkish phrase without planning word", prompt: "işleri başlatmakta sorun mu yaşıyor", want: false},
		{name: "planning word only in system reminder", prompt: "Question\n<system-reminder>Investigate unreliable /purser:plan offer</system-reminder>", want: false},
		{name: "unclosed system reminder drops rest", prompt: "Question\n<system-reminder>Investigate unreliable /purser:plan offer", want: false},
		{name: "command mid-sentence", prompt: "Please run /purser:plan when ready", want: false},
		{name: "command at start", prompt: "/purser:plan write a proposal", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := planningHint(tt.prompt); got != tt.want {
				t.Fatalf("planningHint(%q) = %t, want %t", tt.prompt, got, tt.want)
			}
		})
	}
}

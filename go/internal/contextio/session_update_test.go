package contextio

import "purser-hook/internal/testutil"

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func updateSessionTestRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if output, err := testutil.Hide(exec.Command("git", "init", "--quiet", repo)).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	return repo
}

func sessionStartContext(t *testing.T, event map[string]any) string {
	t.Helper()
	var output map[string]any
	if err := json.Unmarshal(SessionStart(event), &output); err != nil {
		t.Fatalf("SessionStart output: %v", err)
	}
	hook, _ := output["hookSpecificOutput"].(map[string]any)
	context, _ := hook["additionalContext"].(string)
	return context
}

func TestSessionStartSubagentCompactSkipsMainHandoffAndAdvisor(t *testing.T) {
	stateRoot := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", stateRoot)
	repo := updateSessionTestRepo(t)
	telemetry := filepath.Join(stateRoot, "projects", repositoryProjectKey(repo), "telemetry")
	if err := os.MkdirAll(telemetry, 0700); err != nil {
		t.Fatal(err)
	}
	handoff := filepath.Join(telemetry, "purser-handoff.md")
	advisor := filepath.Join(telemetry, "compaction_advisor.json")
	for path, content := range map[string][]byte{
		handoff: []byte("MAIN HANDOFF MUST NOT BE RESTORED\n"),
		advisor: []byte(`{"session_id":"main-session","sentinel":"unchanged"}`),
	} {
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, identity := range []map[string]any{
		{"agent_id": "agent-child"},
		{"transcript_path": `C:\Users\test\session\subagents\agent-child.jsonl`},
	} {
		event := map[string]any{"hook_event_name": "SessionStart", "session_id": "child-session", "source": "compact", "cwd": repo}
		for key, value := range identity {
			event[key] = value
		}
		if got := SessionStart(event); got != nil {
			t.Fatalf("subagent SessionStart compact output = %q, want nil", got)
		}
	}
	for path, want := range map[string]string{handoff: "MAIN HANDOFF MUST NOT BE RESTORED\n", advisor: `{"session_id":"main-session","sentinel":"unchanged"}`} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("subagent SessionStart changed %s: %q", filepath.Base(path), got)
		}
	}
}

func TestSessionStartCompactAgentTypeOnlyRestoresMainHandoff(t *testing.T) {
	stateRoot := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", stateRoot)
	t.Setenv("USERPROFILE", t.TempDir())
	repo := updateSessionTestRepo(t)
	handoff := sessionHandoffPath(stateRoot, repositoryProjectKey(repo), "main-session")
	if err := os.MkdirAll(filepath.Dir(handoff), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(handoff, []byte("# Purser handoff\n## Goal\nMAIN SESSION HANDOFF MARKER\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got := SessionStart(map[string]any{"hook_event_name": "SessionStart", "session_id": "main-session", "source": "compact", "cwd": repo, "agent_type": "worker"})
	if !strings.Contains(string(got), "MAIN SESSION HANDOFF MARKER") {
		t.Fatalf("main SessionStart compact did not restore handoff: %q", got)
	}
}

func TestSessionStartConfiguredCoderGuidance(t *testing.T) {
	const want = coderGuidance
	for _, source := range []string{"startup", "resume", "compact", "clear"} {
		t.Run(source, func(t *testing.T) {
			stateRoot := t.TempDir()
			t.Setenv("PURSER_STATE_DIR", stateRoot)
			repo := updateSessionTestRepo(t)
			rolesPath := filepath.Join(stateRoot, "projects", repositoryProjectKey(repo), "roles.toml")
			if err := os.MkdirAll(filepath.Dir(rolesPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rolesPath, []byte("[roles]\ncoder = \"codex\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			event := map[string]any{"hook_event_name": "SessionStart", "session_id": "coder-guidance-" + source, "source": source, "cwd": repo}
			got := sessionStartContext(t, event)
			if !strings.Contains(got, want) || !strings.Contains(got, routingGuidance) {
				t.Fatalf("SessionStart context missing configured coder guidance: %q", got)
			}
			if strings.Count(got, routingGuidance) != 1 {
				t.Fatalf("SessionStart context must include routing guidance once: %q", got)
			}
			if len([]byte(routingGuidance)) > 2304 {
				t.Fatalf("SessionStart routing guidance exceeds 2.25 KiB UTF-8: %d", len([]byte(routingGuidance)))
			}
			for _, required := range []string{"Skip ToolSearch and the Skill when guidance suffices", "task, phase, and route are required", "bounded repo-relative `scope` (never the whole repository)", "After the ORCH line, write the body with `Objective:`, optional `Verified context:`, and an `Acceptance criteria:` list including the important failure case and a focused check.", "do not read implementation code or patch it yourself first with Edit/Write or Bash", "basis=design:<choice>", "short user-language `label`", "Route=operation runbooks (CI reruns, measurements, releases, tests)", "one synchronous `codex` call without a dispatcher or fresh session", "otherwise dispatch in the background and await its result", "new dispatcher agent calling `codex_start` with `mode=reply` on the job's existing worker thread, keeping task and thread identity", "focused validation", "only for missing guidance or exceptional cases", "older clients without loaded tools can use the Skill fallback"} {
				if !strings.Contains(routingGuidance, required) {
					t.Errorf("routing guidance missing %q", required)
				}
			}
		})
	}
	t.Run("roles absent", func(t *testing.T) {
		stateRoot := t.TempDir()
		t.Setenv("PURSER_STATE_DIR", stateRoot)
		repo := updateSessionTestRepo(t)
		got := sessionStartContext(t, map[string]any{"hook_event_name": "SessionStart", "session_id": "coder-guidance-absent", "source": "startup", "cwd": repo})
		if strings.Contains(got, want) || strings.Contains(got, routingGuidance) {
			t.Fatalf("SessionStart context unexpectedly contains configured coder guidance: %q", got)
		}
	})
}

func TestSessionStartFreshDesktopSkipsOnlyHandoff(t *testing.T) {
	for _, tt := range []struct {
		name, source, transcript string
		wantHandoff              bool
	}{
		{name: "fresh startup", source: "startup", transcript: "{\"type\":\"bridge-session\",\"session_id\":\"desktop\"}\n", wantHandoff: false},
		{name: "ordinary startup", source: "startup", transcript: "{\"type\":\"queue-operation\"}\n", wantHandoff: true},
		{name: "missing transcript", source: "startup", wantHandoff: true},
		{name: "resume", source: "resume", transcript: "{\"type\":\"bridge-session\"}\n", wantHandoff: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stateRoot := t.TempDir()
			t.Setenv("PURSER_STATE_DIR", stateRoot)
			repo := updateSessionTestRepo(t)
			key := repositoryProjectKey(repo)
			projectState := filepath.Join(stateRoot, "projects", key)
			rolesPath := filepath.Join(projectState, "roles.toml")
			if err := os.MkdirAll(filepath.Dir(rolesPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rolesPath, []byte("[roles]\ncoder = \"codex\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			handoffPath := sessionHandoffPath(stateRoot, key, "fresh-desktop-test")
			if err := os.MkdirAll(filepath.Dir(handoffPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(handoffPath, []byte("# Purser handoff\n## Goal\nCurrent work.\n## State\nCurrent state.\n<!-- PURSER:STATE:START -->\nState marker.\n<!-- PURSER:STATE:END -->\n"), 0600); err != nil {
				t.Fatal(err)
			}
			transcriptPath := ""
			if tt.transcript != "" {
				transcriptPath = filepath.Join(t.TempDir(), "transcript with spaces.jsonl")
				if err := os.WriteFile(transcriptPath, []byte(tt.transcript), 0600); err != nil {
					t.Fatal(err)
				}
			}
			event := map[string]any{"hook_event_name": "SessionStart", "session_id": "fresh-desktop-test", "source": tt.source, "cwd": repo}
			if transcriptPath != "" {
				event["transcript_path"] = transcriptPath
			}
			if tt.source == "resume" && freshDesktopSession(event) {
				t.Fatal("resume was classified as a fresh desktop startup")
			}
			got := sessionStartContext(t, event)
			containsHandoff := strings.Contains(got, "A Purser handoff from an earlier session exists") || strings.Contains(got, handoffHeader) || strings.Contains(got, "PURSER:STATE:") || strings.Contains(got, "Full file:")
			if containsHandoff != tt.wantHandoff {
				t.Fatalf("handoff presence = %v, want %v: %q", containsHandoff, tt.wantHandoff, got)
			}
			if !strings.Contains(got, coderGuidance) || !strings.Contains(got, routingGuidance) {
				t.Fatalf("SessionStart omitted configured guidance: %q", got)
			}
		})
	}
}

func TestSessionStartPluginVersionNoticeParity(t *testing.T) {
	stateRoot := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", stateRoot)
	repo := updateSessionTestRepo(t)
	plugin := t.TempDir()
	t.Setenv("CLAUDE_PLUGIN_ROOT", plugin)
	manifest := filepath.Join(plugin, ".claude-plugin", "plugin.json")
	if err := os.MkdirAll(filepath.Dir(manifest), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(manifest, `{"version":"2.0.0"}`)
	changelog := filepath.Join(plugin, "CHANGELOG.md")
	write(changelog, "## 2.0.0 — 2026-09-28\n\n- First change.\n- Second change.\n## 1.9.0 — 2026-09-20\n- Old change.\n")
	versionPath := filepath.Join(stateRoot, "plugin-version.json")
	statePath := filepath.Join(stateRoot, "projects", repositoryProjectKey(repo), "telemetry", "compaction_advisor.json")
	event := map[string]any{"hook_event_name": "SessionStart", "session_id": "session-update", "source": "startup", "cwd": repo}

	first := sessionStartContext(t, event)
	if strings.Contains(first, "Purser upgraded") {
		t.Fatalf("first install unexpectedly announced version: %s", first)
	}
	var recorded map[string]any
	data, err := os.ReadFile(versionPath)
	if err != nil || json.Unmarshal(data, &recorded) != nil || recorded["announced_version"] != "2.0.0" {
		t.Fatalf("first install version state = %s, err=%v", data, err)
	}
	state := readAdvisorState(statePath, "session-update")
	if state["version_pending"] != nil {
		t.Fatalf("first install queued version notice: %#v", state["version_pending"])
	}
	if repeated := sessionStartContext(t, event); strings.Contains(repeated, "Purser upgraded") {
		t.Fatalf("unchanged version unexpectedly announced: %s", repeated)
	}

	write(versionPath, `{"announced_version":"1.8.0"}`)
	changed := sessionStartContext(t, event)
	want := "On your next reply, put exactly one notice line first, then handle the user's request in full; the notice never replaces the task. Render the notice in the user's language (English if unclear), translating from English, in this form: `> ⚓ **Purser upgraded to 2.0.0:** <one short sentence summarizing the bullets>`. Keep ⚓ and 2.0.0. Source bullets (summarize them in one short sentence):\n- First change.\n- Second change."
	if !strings.Contains(changed, want) || strings.Contains(changed, "Old change.") {
		t.Fatalf("version notice differs from Python notice: %q", changed)
	}
	if repeated := sessionStartContext(t, event); strings.Contains(repeated, "Purser upgraded") {
		t.Fatalf("delivered version notice repeated: %s", repeated)
	}
	state = readAdvisorState(statePath, "session-update")
	pending, ok := state["version_pending"].(map[string]any)
	if !ok || pending["version"] != "2.0.0" {
		t.Fatalf("version pending state = %#v", state["version_pending"])
	}
	newSession := map[string]any{"hook_event_name": "SessionStart", "session_id": "session-update-new", "source": "startup", "cwd": repo}
	if repeated := sessionStartContext(t, newSession); strings.Contains(repeated, "Purser upgraded") {
		t.Fatalf("delivered version notice repeated in a new session: %s", repeated)
	}
}

func TestSessionStartReportsModelChangeOnce(t *testing.T) {
	stateRoot := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", stateRoot)
	repo := updateSessionTestRepo(t)
	path := filepath.Join(stateRoot, "model-version-notice.json")
	if err := os.WriteFile(path, []byte(`{"report":{"current":"gpt-6-luna","new":"gpt-6.1-luna","delivered":false}}`), 0600); err != nil {
		t.Fatal(err)
	}
	event := map[string]any{"hook_event_name": "SessionStart", "session_id": "model-report", "source": "startup", "cwd": repo}
	want := "> ⚓ **Purser now uses `gpt-6.1-luna` (was `gpt-6-luna`).**"
	first := sessionStartContext(t, event)
	if !strings.Contains(first, want) || strings.Contains(strings.ToLower(first), "adopt") || strings.Contains(strings.ToLower(first), "decline") || strings.Contains(strings.ToLower(first), "yes") {
		t.Fatalf("model report output = %q", first)
	}
	if repeated := sessionStartContext(t, event); strings.Contains(repeated, want) {
		t.Fatalf("model report repeated: %q", repeated)
	}
}

func TestSessionStartMechanicalLeaderNoticeParity(t *testing.T) {
	stateRoot := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", stateRoot)
	t.Setenv("CLAUDE_PLUGIN_ROOT", t.TempDir())
	repo := updateSessionTestRepo(t)
	leaderPath := filepath.Join(stateRoot, "opencode", "leader.json")
	if err := os.MkdirAll(filepath.Dir(leaderPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leaderPath, []byte(`{"model":"vendor/free-model","successes":7,"sample_count":9,"announced":false}`), 0600); err != nil {
		t.Fatal(err)
	}
	inventoryPath := filepath.Join(stateRoot, "opencode", "candidates.json")
	if err := os.WriteFile(inventoryPath, []byte(`{"candidates":[{"id":"vendor/free-model","status":"measured","mechanical_samples":[true,true,true,true,true,true,true,false,false]},{"id":"vendor/old","status":"measured","mechanical_samples":[true,true,true,true,false,false,false,false,false]}],"race":{"started":true,"finished":true,"winner":"vendor/free-model","finished_at":"2026-10-16T00:00:00Z","stage":"newcomer_vs_leader","entrants":["vendor/free-model","vendor/old"],"samples":{"vendor/free-model":[true,true,true]},"notice_claim_ids":[]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	event := map[string]any{"hook_event_name": "SessionStart", "session_id": "session-leader", "source": "startup", "cwd": repo}
	context := sessionStartContext(t, event)
	want := "On your next reply, render exactly one line in the user's language (English if unclear), translating from the English text and keeping ⚓, markdown, model names, numbers, and commands unchanged, in this form: " +
		"> ⚓ **Free model ranking changed:** `vendor/free-model` succeeded in 7 of its last 9 attempts and moved to the top of the ranking. Mechanical tasks will go to this model first."
	if !strings.Contains(context, want) {
		t.Fatalf("leader notice differs from Python notice: %q", context)
	}
	statePath := filepath.Join(stateRoot, "projects", repositoryProjectKey(repo), "telemetry", "compaction_advisor.json")
	state := readAdvisorState(statePath, "session-leader")
	pending, ok := state["leader_pending"].(map[string]any)
	if !ok || pending["model"] != "vendor/free-model" || pending["successes"] != float64(7) || pending["sample_count"] != float64(9) {
		t.Fatalf("leader pending state = %#v", state["leader_pending"])
	}
}

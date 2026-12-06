package enforce

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"purser-hook/internal/contextio"
	"purser-hook/internal/testutil"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"purser-hook/internal/lease"
	"purser-hook/internal/ledger"
	"purser-hook/internal/policy"
)

func TestAppendPreCodeMapScopedExcerpt(t *testing.T) {
	mapPath := filepath.Join(t.TempDir(), "map.txt")
	content := "# Code map v5\nParser: native\nCovered languages: go\n\n" +
		"pkg/a.go\n  1 function A()\n\n" +
		"pkg/nested/b.go\n  2 function B()\n\n" +
		"pkg-other/c.go\n  3 function C()\n"
	if err := os.WriteFile(mapPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, scope, want, notWant string
	}{
		{name: "directory", scope: "pkg", want: "pkg/nested/b.go", notWant: "pkg-other/c.go"},
		{name: "file", scope: "pkg/a.go", want: "pkg/a.go", notWant: "pkg/nested/b.go"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := appendPreCodeMap("task", mapPath, "FRESH", []string{test.scope})
			if !strings.Contains(got, "CODE_MAP="+mapPath+" STATUS=FRESH (scoped excerpt below)\n") || !strings.Contains(got, test.want) || strings.Contains(got, test.notWant) {
				t.Fatalf("unexpected scoped prompt:\n%s", got)
			}
		})
	}
}

func TestAllScopeIgnoredCheckHasTimeoutAndFailsSafe(t *testing.T) {
	old := runIgnoreCheck
	t.Cleanup(func() { runIgnoreCheck = old })
	called := false
	runIgnoreCheck = func(ctx context.Context, _ *exec.Cmd) ([]byte, error) {
		called = true
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if allScopeIgnored(t.TempDir(), []string{"ignored.txt"}) {
		t.Fatal("timed out ignore check was treated as ignored")
	}
	if !called {
		t.Fatal("ignore check was not executed")
	}
}

func TestDispatchSandboxAndPreDecisionUpdate(t *testing.T) {
	tests := []struct {
		name, phase, route, agent string
		explicitSandbox           bool
		initialSandbox            string
		initialApproval           string
		wantSandbox               string
		wantApproval              string
		wantRestricted            bool
	}{
		{name: "implementation defaults writable", phase: "implementation", route: "subtle", agent: "codex", wantSandbox: "workspace-write", wantApproval: "never", wantRestricted: true},
		{name: "operation behavior is unchanged", phase: "operation", route: "operation", agent: "codex"},
		{name: "research operation stays writable", phase: "operation", route: "research", agent: "codex", wantSandbox: "workspace-write", wantApproval: "never", wantRestricted: true},
		{name: "plan stays read only", phase: "plan", route: "plan_standard", agent: "codex", wantSandbox: "read-only", wantApproval: "never", wantRestricted: true},
		{name: "explicit implementation sandbox is kept", phase: "implementation", route: "subtle", agent: "codex", explicitSandbox: true, initialSandbox: "danger-full-access", initialApproval: "on-request", wantSandbox: "danger-full-access", wantApproval: "on-request"},
		{name: "claude implementation behavior is unchanged", phase: "implementation", route: "subtle", agent: "claude"},
		{name: "claude research stays read only", phase: "operation", route: "research", agent: "claude", wantSandbox: "read-only", wantApproval: "never", wantRestricted: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			updated := map[string]any{"sandbox": tc.initialSandbox, "approval-policy": tc.initialApproval}
			sandbox, approval, restricted := dispatchSandbox(tc.phase, tc.route, tc.agent, tc.explicitSandbox)
			if restricted {
				updated["sandbox"], updated["approval-policy"] = sandbox, approval
			}
			if restricted != tc.wantRestricted || updated["sandbox"] != tc.wantSandbox || updated["approval-policy"] != tc.wantApproval {
				t.Fatalf("updated sandbox = %v/%v restricted=%v, want %q/%q restricted=%v", updated["sandbox"], updated["approval-policy"], restricted, tc.wantSandbox, tc.wantApproval, tc.wantRestricted)
			}
		})
	}
}

func TestResearchReroutesAgyToCodex(t *testing.T) {
	config := map[string]any{"coder_agent": "agy", "routes": map[string]any{"research": "research-config"}}
	researchConfig, agent := researchCoderConfig(config)
	if agent != "codex" || researchConfig["coder_agent"] != "codex" {
		t.Fatalf("research agy fallback = %q / %#v, want codex", agent, researchConfig)
	}
	if config["coder_agent"] != "agy" || stringValue(mapValue(researchConfig["routes"])["research"]) != "research-config" {
		t.Fatalf("research fallback mutated unrelated config: original=%#v adjusted=%#v", config, researchConfig)
	}
	if _, agent := researchCoderConfig(map[string]any{"coder_agent": "claude"}); agent != "claude" {
		t.Fatalf("research changed configured non-agy coder to %q", agent)
	}
}

func TestDispatchSandboxNonOperationResearchStaysReadOnly(t *testing.T) {
	for _, phase := range []string{"plan", "implementation", ""} {
		if sandbox, approval, restricted := dispatchSandbox(phase, "research", "codex", false); !restricted || sandbox != "read-only" || approval != "never" {
			t.Fatalf("research phase %q sandbox = %q/%q restricted=%v", phase, sandbox, approval, restricted)
		}
	}
}

func TestAppendPreCodeMapExcerptCapKeepsWholeSections(t *testing.T) {
	mapPath := filepath.Join(t.TempDir(), "map.txt")
	large := strings.Repeat("x", 3200)
	content := "# Code map v5\nParser: native\nCovered languages: go\n\na.go\n  " + large +
		"\n\nb.go\n  " + large + "\n\nc.go\n  " + large + "\n"
	if err := os.WriteFile(mapPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	got := appendPreCodeMap("task", mapPath, "STALE", []string{"."})
	if len([]byte(got[strings.Index(got, "CODE_MAP="):])) > preCodeMapExcerptMaxBytes {
		t.Fatalf("excerpt exceeds %d bytes", preCodeMapExcerptMaxBytes)
	}
	if !strings.Contains(got, "a.go\n  "+large+"\n... (2 more files in "+mapPath+")") || strings.Contains(got, "b.go") {
		t.Fatalf("excerpt did not retain whole sections and report omitted files:\n%s", got)
	}
}

func TestAppendPreCodeMapFallsBackToPointer(t *testing.T) {
	mapPath := filepath.Join(t.TempDir(), "map.txt")
	if err := os.WriteFile(mapPath, []byte("# Code map\n\nother.go\n  1 function Other\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, status string
		scope        []string
	}{
		{name: "no scope", status: "FRESH"},
		{name: "no matching sections", status: "FRESH", scope: []string{"missing"}},
		{name: "unavailable", status: "UNAVAILABLE", scope: []string{"."}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := appendPreCodeMap("task", mapPath, test.status, test.scope)
			want := "task\nCODE_MAP=" + mapPath + " STATUS=" + test.status
			if got != want {
				t.Fatalf("got %q want %q", got, want)
			}
		})
	}
}

func TestAppendPrePlanShapeIsPlanOnlyAndIdempotent(t *testing.T) {
	block := appendPrePlanShape("task", "plan")
	if strings.Count(block, prePlanShapeMarker) != 1 || !strings.Contains(block, "Summary:") || !strings.Contains(block, "Milestones") ||
		!strings.Contains(block, "### M<N>") || !strings.Contains(block, "**Dependency:**") || !strings.Contains(block, "**Write paths:**") || !strings.Contains(block, "32 KiB") {
		t.Fatalf("plan shape block missing or duplicated:\n%s", block)
	}
	if got := appendPrePlanShape(block, "plan"); got != block {
		t.Fatalf("existing plan shape block changed or duplicated:\n%s", got)
	}
	if got := appendPrePlanShape("implementation", "implementation"); strings.Contains(got, prePlanShapeMarker) {
		t.Fatalf("implementation prompt received plan shape:\n%s", got)
	}
}

func TestPreReplyUsesRecordedModelBeforeCompatibility(t *testing.T) {
	root, repo, state := setupRecordedReply(t, "gpt-6-luna", "high", "gpt-6.1-sol", "medium")
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("PURSER_STATE_DIR", state)
	t.Setenv("CODEX_HOME", root)
	t.Setenv("CLAUDE_PLUGIN_ROOT", root)
	got, err := Pre(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex-reply",
		"tool_input": map[string]any{"threadId": "thread-p63", "prompt": "ORCH|task=task-recorded|phase=implementation|route=subtle|reason=continue|basis=continue implementation|scope=src/a.go\nContinue.", "label": "saved label"},
		"cwd":        repo, "session_id": "recorded-model", "tool_use_id": "recorded-model"}, state)
	if err != nil {
		t.Fatal(err)
	}
	if decision := mapValue(got["hookSpecificOutput"])["permissionDecision"]; decision == "deny" {
		t.Fatalf("reply was denied before recorded model restoration: %#v", got)
	}
}

func TestPreReplyUsesRecordedEffortBeforeCompatibility(t *testing.T) {
	oldSupport := supportsPreCoderEffort
	supportsPreCoderEffort = func(model, effort string) bool { return model == "gpt-6-luna" && effort == "high" }
	t.Cleanup(func() { supportsPreCoderEffort = oldSupport })
	root, repo, state := setupRecordedReply(t, "gpt-6-luna", "medium", "gpt-6-luna", "high")
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("PURSER_STATE_DIR", state)
	t.Setenv("CODEX_HOME", root)
	t.Setenv("CLAUDE_PLUGIN_ROOT", root)
	got, err := Pre(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex-reply",
		"tool_input": map[string]any{"threadId": "thread-p63", "prompt": "ORCH|task=task-recorded|phase=implementation|route=subtle|reason=continue|basis=continue implementation|scope=src/a.go\nContinue.", "label": "saved label"},
		"cwd":        repo, "session_id": "recorded-effort", "tool_use_id": "recorded-effort"}, state)
	if err != nil {
		t.Fatal(err)
	}
	if decision := mapValue(got["hookSpecificOutput"])["permissionDecision"]; decision == "deny" {
		t.Fatalf("reply was denied before recorded effort restoration: %#v", got)
	}
}

func TestPreReplyKeepsRecordedAgyThreadAfterCoderRoleSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, task, model, effort, denial string
	}{
		{name: "recorded owner", task: "task-recorded", model: "gemini-4-argon", effort: "medium"},
		{name: "task mismatch", task: "different-task", model: "gemini-4-argon", effort: "medium", denial: "THREAD_TASK_MISMATCH:"},
		{name: "foreign model", task: "task-recorded", model: "gpt-6-luna", effort: "high", denial: "THREAD_AGENT_MISMATCH:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, repo, state := setupRecordedReply(t, "gpt-6-luna", "high", tc.model, tc.effort)
			for key, value := range map[string]string{"HOME": root, "USERPROFILE": root, "PURSER_STATE_DIR": state, "CODEX_HOME": root, "CLAUDE_PLUGIN_ROOT": root} {
				t.Setenv(key, value)
			}
			project := filepath.Join(state, "projects", projectKey(&repo))
			record := ledger.FindByThreadID(project, "thread-p63")
			mapValue(record["live_thread"])["agent"] = "agy"
			if saved := ledger.Save(project, record); saved.Status != ledger.OK {
				t.Fatalf("record agy owner: %#v", saved)
			}
			if err := os.WriteFile(filepath.Join(project, "roles.toml"), []byte("schema_version = 1\n[roles]\ncoder = \"codex\"\n[coding]\ncoder_agent = \"codex\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			event := map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex_start",
				"tool_input": map[string]any{"mode": "reply", "threadId": "thread-p63", "prompt": "ORCH|task=" + tc.task + "|phase=implementation|route=subtle|reason=fix|scope=src/a.go\nContinue the review fix."},
				"cwd":        repo, "session_id": "role-switch", "tool_use_id": "role-switch"}
			got, err := Pre(event, state)
			if err != nil {
				t.Fatal(err)
			}
			hook := mapValue(got["hookSpecificOutput"])
			if tc.denial != "" {
				if hook["permissionDecision"] != "deny" || !strings.HasPrefix(stringValue(hook["permissionDecisionReason"]), tc.denial) {
					t.Fatalf("wanted %s, got %#v", tc.denial, got)
				}
				return
			}
			updated := mapValue(hook["updatedInput"])
			if hook["permissionDecision"] == "deny" || updated["agent"] != "agy" || updated["mode"] != "reply" || updated["threadId"] != "thread-p63" {
				t.Fatalf("reply lost recorded owner: %#v", got)
			}
			pending, err := readAsyncObject(mustPendingPath(t, state, event))
			if err != nil {
				t.Fatal(err)
			}
			if pending["agent"] != "agy" || pending["model"] != tc.model || pending["effort"] != tc.effort {
				t.Fatalf("dispatch lost recorded model/effort: %#v", pending)
			}
		})
	}
}

func TestPreDeniesAgyResearchReply(t *testing.T) {
	root, repo, state := setupRecordedReply(t, "gpt-6-luna", "high", "gemini-test", "high")
	for key, value := range map[string]string{"HOME": root, "USERPROFILE": root, "PURSER_STATE_DIR": state, "CODEX_HOME": root, "CLAUDE_PLUGIN_ROOT": root} {
		t.Setenv(key, value)
	}
	project := filepath.Join(state, "projects", projectKey(&repo))
	record := ledger.FindByThreadID(project, "thread-p63")
	live := mapValue(record["live_thread"])
	live["agent"], live["route"], live["phase"] = "agy", "research", "operation"
	if saved := ledger.Save(project, record); saved.Status != ledger.OK {
		t.Fatalf("update recorded research thread: %#v", saved)
	}
	got, err := Pre(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex_start",
		"tool_input": map[string]any{"mode": "reply", "threadId": "thread-p63", "prompt": "Continue research."},
		"cwd":        repo, "session_id": "agy-research-reply", "tool_use_id": "agy-research-reply"}, state)
	if err != nil {
		t.Fatal(err)
	}
	hook := mapValue(got["hookSpecificOutput"])
	if hook["permissionDecision"] != "deny" || hook["updatedInput"] != nil || hook["permissionDecisionReason"] != "Start a fresh research job; existing agy research threads cannot be resumed." {
		t.Fatalf("agy research reply was not denied with a fresh-job instruction: %#v", got)
	}
}

func TestPreBareReplyThreadBusyWindow(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		finishedAt  float64
		prompt      string
		wantDeny    bool
	}{
		{name: "running", state: "RUNNING", wantDeny: true},
		{name: "just finished", state: "FAILED", finishedAt: float64(time.Now().UnixNano()) / 1e9, wantDeny: true},
		{name: "idle past window", state: "SUCCEEDED", finishedAt: float64(time.Now().Add(-bareReplyRecentTerminalWindow-time.Second).UnixNano()) / 1e9},
		{name: "orch reply", state: "RUNNING", prompt: "ORCH|task=task-recorded|phase=implementation|route=subtle|reason=continue|basis=continue implementation|scope=src/a.go\nContinue.", wantDeny: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, repo, stateRoot := setupRecordedReply(t, "gpt-6-luna", "high", "gpt-6-luna", "high")
			for key, value := range map[string]string{"HOME": root, "USERPROFILE": root, "PURSER_STATE_DIR": stateRoot, "CODEX_HOME": root, "CLAUDE_PLUGIN_ROOT": root} {
				t.Setenv(key, value)
			}
			jobs := filepath.Join(stateRoot, "codex_exec_mcp", "jobs")
			if err := os.MkdirAll(jobs, 0700); err != nil {
				t.Fatal(err)
			}
			job := map[string]any{"jobId": "fixture", "state": tc.state, "threadId": "thread-p63"}
			if tc.finishedAt != 0 {
				job["finishedAt"] = tc.finishedAt
			}
			data, err := json.Marshal(job)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(jobs, "fixture.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			prompt := tc.prompt
			if prompt == "" {
				prompt = "Continue."
			}
			got, err := Pre(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex_start",
				"tool_input": map[string]any{"mode": "reply", "threadId": "thread-p63", "prompt": prompt},
				"cwd":        repo, "session_id": "bare-reply-" + tc.name, "tool_use_id": "bare-reply-" + tc.name}, stateRoot)
			if err != nil {
				t.Fatal(err)
			}
			hook := mapValue(got["hookSpecificOutput"])
			denied := hook["permissionDecision"] == "deny"
			if denied != tc.wantDeny {
				t.Fatalf("denied=%v, want %v: %#v", denied, tc.wantDeny, got)
			}
			if tc.wantDeny && !strings.HasPrefix(stringValue(hook["permissionDecisionReason"]), "BARE_REPLY_THREAD_BUSY: ") {
				t.Fatalf("wrong refusal: %#v", got)
			}
		})
	}
}

func setupRecordedReply(t *testing.T, routeModel, routeEffort, recordedModel, recordedEffort string) (string, string, string) {
	t.Helper()
	root := preTempDir(t)
	repo, state := filepath.Join(root, "repo"), filepath.Join(root, "state")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	seedPreThread(t, repo, state)
	project := filepath.Join(state, "projects", projectKey(&repo))
	record := ledger.FindByThreadID(project, "thread-p63")
	mapValue(record["live_thread"])["model"], mapValue(record["live_thread"])["effort"] = recordedModel, recordedEffort
	if saved := ledger.Save(project, record); saved.Status != ledger.OK {
		t.Fatalf("update recorded thread: %#v", saved)
	}
	data, err := os.ReadFile("../../../.claude/hooks/orchestrator/config.json")
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	entry := mapValue(mapValue(config["routes"])["subtle"])
	entry["model"], entry["effort"] = routeModel, routeEffort
	configRoot := filepath.Join(root, ".claude", "hooks", "orchestrator")
	if err := os.MkdirAll(configRoot, 0700); err != nil {
		t.Fatal(err)
	}
	data, err = json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root, repo, state
}

func TestPlanMilestoneLabel(t *testing.T) {
	suffix := " [ci-go-plan-5/5]"
	longTurkish := strings.Repeat("ğ", 90)
	alreadySuffixed := strings.Repeat("ş", 90) + suffix
	for _, test := range []struct {
		name, taskID, label, want string
	}{
		{name: "plan milestone", taskID: "ci-go-plan-m5of5", label: "CI green on 3 OSes", want: "CI green on 3 OSes [ci-go-plan-5/5]"},
		{name: "non-plan", taskID: "ci-go", label: "CI green on 3 OSes", want: "CI green on 3 OSes"},
		{name: "already suffixed", taskID: "ci-go-plan-m5of5", label: "CI green on 3 OSes [ci-go-plan-5/5]", want: "CI green on 3 OSes [ci-go-plan-5/5]"},
		{name: "already suffixed long Turkish", taskID: "ci-go-plan-m5of5", label: alreadySuffixed, want: strings.Repeat("ş", 80-utf8.RuneCountInString(suffix)) + suffix},
		{name: "unsuffixed long plan", taskID: "ci-go-plan-m5of5", label: longTurkish, want: strings.Repeat("ğ", 80-utf8.RuneCountInString(suffix)) + suffix},
		{name: "long non-plan", taskID: "ci-go", label: "  " + longTurkish + "  ", want: strings.Repeat("ğ", 80)},
		{name: "short unchanged", taskID: "ci-go", label: "kısa", want: "kısa"},
		{name: "empty", taskID: "ci-go-plan-m5of5", label: "", want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := planMilestoneLabel(test.taskID, test.label); got != test.want {
				t.Fatalf("planMilestoneLabel(%q, %q) = %q, want %q", test.taskID, test.label, got, test.want)
			}
		})
	}
}

func TestPreDecisionsP63Fixture(t *testing.T) {
	data, err := os.ReadFile("../../../.claude/hooks/orchestrator/tests/fixtures/go_policy/pre_decisions.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Oracle string `json:"oracle"`
		Cases  []struct {
			Name     string         `json:"name"`
			Tool     string         `json:"tool"`
			Input    map[string]any `json:"input"`
			State    string         `json:"state"`
			Expected map[string]any `json:"expected"`
		} `json:"cases"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err = decoder.Decode(&fixture); err != nil || fixture.Oracle != "Python codex.pre_tool_use" {
		t.Fatalf("fixture decode: %v %q", err, fixture.Oracle)
	}
	for _, item := range fixture.Cases {
		t.Run(item.Name, func(t *testing.T) {
			if item.Expected == nil {
				t.Fatal("Python oracle fixture has no expected decision")
			}
			scratch := preTempDir(t)
			repo := filepath.Join(scratch, "repo")
			if err := os.MkdirAll(repo, 0700); err != nil {
				t.Fatal(err)
			}
			if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("Claude runs the full suite once before acceptance.\n"), 0600); err != nil {
				t.Fatal(err)
			}
			home, runtimeRoot := filepath.Join(scratch, "home"), filepath.Join(scratch, "state")
			if err := os.MkdirAll(home, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("HOMEDRIVE", "")
			t.Setenv("HOMEPATH", "")
			pluginRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("PURSER_STATE_DIR", runtimeRoot)
			t.Setenv("CLAUDE_PLUGIN_ROOT", pluginRoot)
			t.Setenv("CODEX_HOME", filepath.Join(scratch, "codex"))
			input := replaceRepo(item.Input, repo)
			if item.State == "thread" {
				seedPreThread(t, repo, runtimeRoot)
			}
			if item.State == "fallback" {
				if err := os.MkdirAll(filepath.Join(home, ".orchestrator"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, ".orchestrator", "config.toml"), []byte("[fallback]\nagent = \"agy\"\nmodel = \"gemini-3.8-flash-high\"\nfamily = \"google\"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				seedFallback(t, repo, runtimeRoot)
			}
			event := map[string]any{"hook_event_name": "PreToolUse", "tool_name": item.Tool, "tool_input": input,
				"session_id": "session-p63", "tool_use_id": "use-p63"}
			got, gotErr := Pre(event, runtimeRoot)
			if item.Tool == "mcp__codex-main__codex_start" {
				output := mapValue(got["hookSpecificOutput"])
				if gotErr != nil || mapValue(output["updatedInput"]) == nil || output["permissionDecision"] != nil {
					t.Fatalf("async start was not durably admitted: %#v %v", got, gotErr)
				}
				pending, _ := pendingPath(runtimeRoot, event)
				if raw, readErr := os.ReadFile(pending); readErr != nil || !strings.Contains(string(raw), `"async_ready":true`) || strings.Contains(string(raw), `"dispatcherAgentId"`) {
					t.Fatalf("async start pending record is not ready: %v %s", readErr, raw)
				}
				event["agent_id"] = "dispatcher-1"
				if _, err := Pre(event, runtimeRoot); err != nil {
					t.Fatal(err)
				}
				raw, readErr := os.ReadFile(pending)
				var saved map[string]any
				if readErr != nil || json.Unmarshal(raw, &saved) != nil || saved["dispatcherAgentId"] != "dispatcher-1" {
					t.Fatalf("subagent start pending record lost dispatcher identity: %v %s", readErr, raw)
				}
				return
			}
			want := replaceFixtureProjectKey(item.Expected, projectKey(&repo))
			gotNormalized := replaceTemporaryRoot(got, scratch)
			gotJSON, _ := canonicalJSON(gotNormalized)
			wantJSON, _ := canonicalJSON(want)
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("Pre decision mismatch\n got: %s\nwant: %s\nerr: %v", gotJSON, wantJSON, gotErr)
			}
		})
	}
}

func TestPreTelemetryScopePathCount(t *testing.T) {
	scratch := preTempDir(t)
	repo, runtimeRoot := filepath.Join(scratch, "repo"), filepath.Join(scratch, "state")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	home, _ := filepath.Abs(filepath.Join(scratch, "home"))
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	pluginRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PURSER_STATE_DIR", runtimeRoot)
	t.Setenv("CLAUDE_PLUGIN_ROOT", pluginRoot)
	t.Setenv("CODEX_HOME", filepath.Join(scratch, "codex"))
	for _, tc := range []struct {
		name, phase, route, scope string
		wantCount                 float64
	}{
		{name: "implementation", phase: "implementation", route: "normal", scope: "src/a.go,src/b.go", wantCount: 2},
		{name: "operation", phase: "operation", route: "operation", wantCount: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := []string{"task=" + tc.name, "phase=" + tc.phase, "route=" + tc.route}
			if tc.route == "normal" {
				fields = append(fields, "reason=new_task", "basis=specific boundary", "scope="+tc.scope)
			}
			event := map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex", "tool_use_id": "scope-count-call",
				"session_id": "scope-count-session", "cwd": repo, "tool_input": map[string]any{"prompt": "ORCH|" + strings.Join(fields, "|") + "\nImplement.", "label": "scope count"}}
			if _, err := Pre(event, runtimeRoot); err != nil {
				t.Fatalf("Pre: %v", err)
			}
			path := filepath.Join(runtimeRoot, "telemetry", "events", "by_task", tc.name+".jsonl")
			file, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			seen := []string{}
			for _, line := range bytes.Split(bytes.TrimSpace(file), []byte{'\n'}) {
				var observation map[string]any
				if err := json.Unmarshal(line, &observation); err != nil {
					t.Fatal(err)
				}
				if observation["event_type"] != "TASK_ROUTE_SELECTED" && observation["event_type"] != "IMPLEMENTER_STARTED" {
					continue
				}
				payload := mapValue(observation["payload"])
				if payload["scope_path_count"] != tc.wantCount || payload["scope"] != nil {
					t.Fatalf("unexpected scope telemetry: %#v", payload)
				}
				seen = append(seen, observation["event_type"].(string))
			}
			if strings.Join(seen, ",") != "TASK_ROUTE_SELECTED,IMPLEMENTER_STARTED" {
				t.Fatalf("scope event types = %#v", seen)
			}
		})
	}
}

func TestPreTelemetryEnvelopeIdentityAndRepositoryBranch(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/feature/telemetry\n"), 0600); err != nil {
		t.Fatal(err)
	}
	preEmit(root, map[string]any{"session_id": "session", "tool_use_id": "tool-call-id", "agent_id": "agent-7", "agent_type": "reviewer"}, &repo,
		"task", "unresolved", "TASK_ROUTE_SELECTED", map[string]any{"phase": "implementation", "route": "normal", "model": "gpt-6-sol", "effort": "medium", "routing_enforced": true, "fresh_thread": true, "reply_call": false})
	path := filepath.Join(root, "telemetry", "events", "by_task", "task.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &event); err != nil {
		t.Fatal(err)
	}
	if event["session_id"] != "session" || event["repo"] != filepath.Base(repo) || event["branch"] != normalizeObservationID("feature/telemetry", "branch") || event["agent_id"] != "agent-7" || event["agent_type"] != "reviewer" {
		t.Fatalf("observation envelope = %#v", event)
	}
	if strings.Contains(string(data), "tool-call-id") {
		t.Fatalf("tool call id leaked into observation: %s", data)
	}
}

func TestPreTelemetryDetachedOrUnreadableBranchIsNull(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(string) error
	}{
		{name: "detached", setup: func(path string) error {
			return os.WriteFile(path, []byte("1e85bd1f4fa2d73c1ae011388c3504663a892db5\n"), 0600)
		}},
		{name: "unreadable", setup: func(path string) error { return os.Mkdir(path, 0700) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := tc.setup(filepath.Join(repo, ".git", "HEAD")); err != nil {
				t.Fatal(err)
			}
			preEmit(root, map[string]any{"session_id": "session"}, &repo, "task", "unresolved", "TASK_ROUTE_SELECTED",
				map[string]any{"phase": "implementation", "route": "normal", "model": "gpt-6-sol", "effort": "medium", "routing_enforced": true, "fresh_thread": true, "reply_call": false})
			data, err := os.ReadFile(filepath.Join(root, "telemetry", "events", "by_task", "task.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var event map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(data), &event); err != nil {
				t.Fatal(err)
			}
			if event["branch"] != nil {
				t.Fatalf("branch = %#v, want null", event["branch"])
			}
		})
	}
}

func TestPreWorktreeReplyQueuesOnlyOnHotOverlap(t *testing.T) {
	for _, tc := range []struct {
		name, scope string
		wantQueued  bool
		retired     bool
	}{
		{name: "overlapping active lease", scope: "tests/", wantQueued: true},
		{name: "non-overlapping reply", scope: "docs/", wantQueued: false},
		{name: "retired worktree", scope: "docs/", retired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scratch := preTempDir(t)
			repo, runtimeRoot := filepath.Join(scratch, "repo"), filepath.Join(scratch, "state")
			if err := os.MkdirAll(repo, 0700); err != nil {
				t.Fatal(err)
			}
			if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			home := filepath.Join(scratch, "home")
			if err := os.MkdirAll(home, 0700); err != nil {
				t.Fatal(err)
			}
			pluginRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("PURSER_STATE_DIR", runtimeRoot)
			t.Setenv("CLAUDE_PLUGIN_ROOT", pluginRoot)
			t.Setenv("CODEX_HOME", filepath.Join(scratch, "codex"))
			thread := "worktree-reply"
			project := projectKey(&repo)
			prior := ledger.BuildSessionRecord("reply-task", &thread, "normal", "gpt-6.1-sol", "medium", map[string]any{
				"phase": "implementation", "scope": []any{"tests/"}, "label": "worktree reply",
			})
			if saved := ledger.Save(filepath.Join(runtimeRoot, "projects", project), prior); saved.Status != ledger.OK {
				t.Fatalf("seed thread session: %#v", saved)
			}
			shimRoot := filepath.Join(runtimeRoot, "codex_exec_mcp", "threads")
			threadSum := sha256.Sum256([]byte(thread))
			threadRecord := map[string]any{"thread_id": thread, "cwd": repo, "config_args": []any{}, "repoRoot": repo}
			if tc.retired {
				git(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-qm", "base")
			} else {
				threadRecord["worktreePath"] = repo
			}
			if err := atomicAdmissionJSON(filepath.Join(shimRoot, hex.EncodeToString(threadSum[:])+".json"), threadRecord); err != nil {
				t.Fatal(err)
			}
			store := lease.New(filepath.Join(runtimeRoot, "projects", project))
			now := float64(time.Now().UnixNano()) / 1e9
			if got := store.Acquire("active-owner", "other-task", []string{"tests/"}, lease.AcquireOptions{}, now); got.Status != "OK" {
				t.Fatalf("seed active lease: %#v", got)
			}
			if err := store.RecordConflicts([]string{"tests/hot.py"}, now); err != nil {
				t.Fatal(err)
			}
			prompt := "ORCH|task=reply-task|phase=implementation|route=normal|reason=continue|basis=continue implementation|scope=" + tc.scope + "\nContinue."
			event := map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex_start",
				"tool_use_id": "worktree-reply-" + tc.name, "session_id": "worktree-reply-session", "cwd": repo,
				"tool_input": map[string]any{"mode": "reply", "threadId": thread, "prompt": prompt, "label": "worktree reply"}}
			got, err := Pre(event, runtimeRoot)
			if err != nil {
				t.Fatalf("Pre: %v", err)
			}
			updated := mapValue(mapValue(got["hookSpecificOutput"])["updatedInput"])
			if updated == nil {
				t.Fatalf("async reply was not admitted: %#v", got)
			}
			if queued := updated["leaseQueued"] == true; queued != tc.wantQueued {
				t.Fatalf("leaseQueued=%v, want %v; input=%#v", queued, tc.wantQueued, updated)
			}
			if tc.retired {
				path, err := pendingPath(runtimeRoot, event)
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var pending map[string]any
				if err := json.Unmarshal(data, &pending); err != nil {
					t.Fatal(err)
				}
				worktree := filepath.Join(scratch, "replacement")
				git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
				snapshot, err := testutil.Hide(exec.Command("git", "-C", worktree, "rev-parse", "HEAD^{tree}")).Output()
				if err != nil {
					t.Fatal(err)
				}
				pending["worktree_path"], pending["worktree_snapshot"] = worktree, strings.TrimSpace(string(snapshot))
				if err := os.WriteFile(filepath.Join(repo, "outside.txt"), []byte("escaped edit\n"), 0600); err != nil {
					t.Fatal(err)
				}
				bundle := baseBundle("")
				if _, err := assemblePostDelta(repo, pending, bundle, nil, nil); err != nil {
					t.Fatal(err)
				}
				schedulePostReview(repo, pending, bundle, postProfile{}, nil, nil, time.Second, true, true)
				if bundle["reviewer1_skipped_reason"] != mainCheckoutChangedCode || bundle["claude_review_mode"] != "FULL" {
					t.Fatalf("reply reported a clean no-delta: %#v", bundle)
				}
				for _, finding := range bundle["findings"].([]any) {
					if mapValue(finding)["code"] == "IMPLEMENTATION_NO_DELTA" {
						t.Fatalf("reply reported a clean no-delta: %#v", bundle)
					}
				}
			}
		})
	}
}

func TestPreCoderEffortOverrideOnlyForSupportedNewCodexStarts(t *testing.T) {
	oldSupport := supportsPreCoderEffort
	t.Cleanup(func() { supportsPreCoderEffort = oldSupport })
	for _, tc := range []struct {
		name, override, wantEffort string
		supported, reply           bool
	}{
		{name: "supported start keeps routed model", override: "xhigh", wantEffort: "xhigh", supported: true},
		{name: "unsupported falls back", override: "xhigh", wantEffort: "medium"},
		{name: "reply ignores override", override: "low", wantEffort: "high", reply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scratch := preTempDir(t)
			repo, state := filepath.Join(scratch, "repo"), filepath.Join(scratch, "state")
			if err := os.MkdirAll(repo, 0700); err != nil {
				t.Fatal(err)
			}
			if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			home := filepath.Join(scratch, "home")
			if err := os.MkdirAll(home, 0700); err != nil {
				t.Fatal(err)
			}
			pluginRoot := filepath.Join(scratch, "plugin")
			configSource, err := filepath.Abs(filepath.Join("..", "..", "..", ".claude", "hooks", "orchestrator", "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			for key, value := range map[string]string{"HOME": home, "USERPROFILE": home, "HOMEDRIVE": "", "HOMEPATH": "", "PURSER_STATE_DIR": state, "CLAUDE_PLUGIN_ROOT": pluginRoot, "CODEX_HOME": filepath.Join(scratch, "codex")} {
				t.Setenv(key, value)
			}
			if err := contextio.SetCoderEffort(state, projectKey(&repo), tc.override); err != nil {
				t.Fatal(err)
			}
			configData, err := os.ReadFile(configSource)
			if err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(pluginRoot, ".claude", "hooks", "orchestrator", "config.json")
			if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, configData, 0600); err != nil {
				t.Fatal(err)
			}
			tool, task, route, thread := "mcp__codex-main__codex_start", "effort-task", "normal", ""
			mode := "new"
			if tc.reply {
				seedPreThread(t, repo, state)
				tool, task, route, thread, mode = "mcp__codex-main__codex-reply", "task-recorded", "subtle", "thread-p63", "reply"
			}
			prompt := "ORCH|task=" + task + "|phase=implementation|route=" + route + "|reason=new_task|basis=design:bounded effort test|scope=src/a.go\nImplement."
			input := map[string]any{"mode": mode, "cwd": repo, "prompt": prompt}
			if thread != "" {
				input["threadId"] = thread
			}
			event := map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_use_id": "effort-" + tc.name,
				"session_id": "effort-session", "cwd": repo, "tool_input": input}
			supportsPreCoderEffort = func(model, effort string) bool {
				return tc.supported && model != "" && effort == tc.override
			}
			got, err := Pre(event, state)
			if err != nil {
				t.Fatal(err)
			}
			output := mapValue(got["hookSpecificOutput"])
			if output["permissionDecision"] == "deny" {
				t.Fatalf("effort case denied: %#v", got)
			}
			if !strings.Contains(stringValue(got["systemMessage"]), " / "+tc.wantEffort) {
				t.Fatalf("dispatch effort = %q, want %q: %#v", got["systemMessage"], tc.wantEffort, got)
			}
			if !tc.reply && mapValue(output["updatedInput"])["model"] != "gpt-6.1-sol" {
				t.Fatalf("effort override changed routed model: %#v", output["updatedInput"])
			}
		})
	}
}

func TestPreLatestModelDispatchAndRepliesKeepRoute(t *testing.T) {
	for _, liveModel := range []string{"", "gpt-6.1-sol", "gpt-6.3-sol", "gpt-6.2-luna"} {
		t.Run("live="+liveModel, func(t *testing.T) {
			root := preTempDir(t)
			repo, state := filepath.Join(root, "repo"), filepath.Join(root, "state")
			if err := os.MkdirAll(repo, 0700); err != nil {
				t.Fatal(err)
			}
			if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			t.Setenv("HOME", root)
			t.Setenv("USERPROFILE", root)
			t.Setenv("PURSER_STATE_DIR", state)
			t.Setenv("CODEX_HOME", root)
			t.Setenv("CLAUDE_PLUGIN_ROOT", root)
			data, err := os.ReadFile("../../../.claude/hooks/orchestrator/config.json")
			if err != nil {
				t.Fatal(err)
			}
			var config map[string]any
			if err := json.Unmarshal(data, &config); err != nil {
				t.Fatal(err)
			}
			floor := "gpt-6.1-sol"
			basis := "model resolution"
			if liveModel != "" {
				floor = "gpt-6.2-sol"
			} else {
				basis = "design:model resolution"
			}
			mapValue(mapValue(config["routes"])["normal"])["model"] = floor
			data, _ = json.Marshal(config)
			path := filepath.Join(root, ".claude", "hooks", "orchestrator", "config.json")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "models_cache.json"), []byte(`{"models":[{"slug":"gpt-6.2-sol","visibility":"list"}]}`), 0600); err != nil {
				t.Fatal(err)
			}
			tool := "mcp__codex-main__codex"
			input := map[string]any{"prompt": "ORCH|task=task-recorded|phase=implementation|route=normal|reason=new_task|basis=" + basis + "|scope=src/a.go\nImplement.", "label": "latest model", "cwd": repo}
			want := "gpt-6.2-sol"
			if liveModel != "" {
				seedPreThread(t, repo, state)
				thread := "thread-p63"
				record := ledger.BuildSessionRecord("task-recorded", &thread, "normal", liveModel, "medium", map[string]any{"phase": "implementation", "scope": []any{"src/a.go"}, "label": "latest model"})
				if saved := ledger.Save(filepath.Join(state, "projects", projectKey(&repo)), record); saved.Status != ledger.OK {
					t.Fatal(saved)
				}
				tool, input["threadId"], want = "mcp__codex-main__codex-reply", thread, liveModel
			}
			got, err := Pre(map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": input, "cwd": repo, "session_id": "latest", "tool_use_id": "latest"}, state)
			if err != nil {
				t.Fatal(err)
			}
			output := mapValue(got["hookSpecificOutput"])
			if liveModel == "gpt-6.2-luna" {
				if !strings.HasPrefix(stringValue(output["permissionDecisionReason"]), "MODEL_MISMATCH:") {
					t.Fatalf("different family admitted: %#v", got)
				}
			} else if output["permissionDecision"] == "deny" || !strings.Contains(stringValue(got["systemMessage"]), "-> "+want+" / ") ||
				(liveModel == "" && mapValue(output["updatedInput"])["model"] != want) {
				t.Fatalf("wanted model %s, got %#v", want, got)
			}
		})
	}
}

func TestPreCursorUnresolvedLatestModelDenied(t *testing.T) {
	scratch := preTempDir(t)
	repo, state := filepath.Join(scratch, "repo"), filepath.Join(scratch, "state")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	home := filepath.Join(scratch, "home")
	if err := os.MkdirAll(filepath.Join(home, ".orchestrator"), 0700); err != nil {
		t.Fatal(err)
	}
	pluginRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"HOME": home, "USERPROFILE": home, "HOMEDRIVE": "", "HOMEPATH": "", "PURSER_STATE_DIR": state, "CLAUDE_PLUGIN_ROOT": pluginRoot, "CODEX_HOME": filepath.Join(scratch, "codex")} {
		t.Setenv(key, value)
	}
	routes := ""
	for _, name := range []string{"mechanical", "operation", "subtle", "normal", "consequential", "plan_standard", "escalated"} {
		routes += "[coding.routes." + name + "]\nmodel = \"latest:claude-opus-high\"\neffort = \"none\"\n"
	}
	config := "[roles]\ncoder = \"cursor\"\n[coding]\ncoder_agent = \"cursor\"\n" + routes
	if err := os.WriteFile(filepath.Join(home, ".orchestrator", "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	event := map[string]any{
		"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex_start", "tool_use_id": "cursor-unresolved", "session_id": "cursor-session", "cwd": repo,
		"tool_input": map[string]any{"mode": "new", "cwd": repo, "prompt": "ORCH|task=cursor-unresolved|phase=implementation|route=normal|reason=new_task|basis=design:bounded change|scope=src/a.go\nImplement."},
	}
	got, err := Pre(event, state)
	if err != nil {
		t.Fatal(err)
	}
	output := mapValue(got["hookSpecificOutput"])
	if output["permissionDecision"] != "deny" || !strings.Contains(stringValue(output["permissionDecisionReason"]), "Cursor model latest:claude-opus-high is not resolved yet") {
		t.Fatalf("unresolved Cursor selector was not denied clearly: %#v", got)
	}
}

func TestPreCodexStartRejectsFinishedTaskID(t *testing.T) {
	scratch := preTempDir(t)
	repo, runtimeRoot := filepath.Join(scratch, "repo"), filepath.Join(scratch, "state")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	home := filepath.Join(scratch, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	pluginRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOMEDRIVE", "")
	t.Setenv("HOMEPATH", "")
	t.Setenv("PURSER_STATE_DIR", runtimeRoot)
	t.Setenv("CLAUDE_PLUGIN_ROOT", pluginRoot)
	t.Setenv("CODEX_HOME", filepath.Join(scratch, "codex"))
	thread := "finished-thread"
	record := ledger.BuildSessionRecord("task-finished", &thread, "normal", "gpt-6-sol", "medium", map[string]any{
		"phase": "implementation", "scope": []any{"src/a.go"}, "label": "finished task",
	})
	record["last_outcome"] = map[string]any{"codex_quota": map[string]any{"remaining": 27.0, "limit": 60.0}}
	if saved := ledger.Save(filepath.Join(runtimeRoot, "projects", projectKey(&repo)), record); saved.Status != ledger.OK {
		t.Fatalf("seed finished task: %#v", saved)
	}
	prompt := "ORCH|task=task-finished|phase=implementation|route=normal|reason=new_task|basis=specific boundary|scope=src/a.go\nContinue."
	event := map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex_start",
		"tool_use_id": "finished-start", "session_id": "finished-session", "cwd": repo,
		"tool_input": map[string]any{"mode": "new", "prompt": prompt, "label": "finished task"}}
	got, gotErr := Pre(event, runtimeRoot)
	if gotErr != nil {
		t.Fatal(gotErr)
	}
	output := mapValue(got["hookSpecificOutput"])
	if output["permissionDecision"] != "deny" || stringValue(output["permissionDecisionReason"]) !=
		"TASK_ALREADY_FINISHED: This task already finished; use a fresh task id." {
		t.Fatalf("finished task denial: %#v", output)
	}
	t.Run("implementation no delta", func(t *testing.T) {
		record["last_outcome"] = map[string]any{"findings": []any{map[string]any{"code": "IMPLEMENTATION_NO_DELTA"}}}
		if saved := ledger.Save(filepath.Join(runtimeRoot, "projects", projectKey(&repo)), record); saved.Status != ledger.OK {
			t.Fatalf("seed no-delta task: %#v", saved)
		}
		got, gotErr := Pre(event, runtimeRoot)
		if gotErr != nil {
			t.Fatal(gotErr)
		}
		output := mapValue(got["hookSpecificOutput"])
		if output["permissionDecision"] != "deny" || stringValue(output["permissionDecisionReason"]) !=
			"TASK_ALREADY_FINISHED: This task finished with no delta; continue on the existing thread with codex_start(mode=reply, threadId=finished-thread) to resume in its worktree." {
			t.Fatalf("no-delta task denial: %#v", output)
		}
	})
}

func TestPreCodexStartUsesMeasuredRouteETA(t *testing.T) {
	for _, tc := range []struct {
		name     string
		samples  int
		orchETA  string
		inputETA int
		wantETA  int
	}{
		{name: "measured median", samples: 10, wantETA: 6},
		{name: "too few samples", samples: 9, wantETA: 5},
		{name: "explicit ORCH eta", samples: 10, orchETA: "|eta=4m", wantETA: 4},
		{name: "explicit input eta", samples: 10, inputETA: 7, wantETA: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scratch := preTempDir(t)
			repo, state := filepath.Join(scratch, "repo"), filepath.Join(scratch, "state")
			if err := os.MkdirAll(repo, 0700); err != nil {
				t.Fatal(err)
			}
			if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			home := filepath.Join(scratch, "home")
			if err := os.MkdirAll(home, 0700); err != nil {
				t.Fatal(err)
			}
			pluginRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
			if err != nil {
				t.Fatal(err)
			}
			for key, value := range map[string]string{"HOME": home, "USERPROFILE": home, "HOMEDRIVE": "", "HOMEPATH": "", "PURSER_STATE_DIR": state, "CLAUDE_PLUGIN_ROOT": pluginRoot, "CODEX_HOME": filepath.Join(scratch, "codex")} {
				t.Setenv(key, value)
			}
			if tc.samples > 0 {
				stamp := time.Now().UTC().Format(time.RFC3339Nano)
				path := filepath.Join(state, "telemetry", "events", time.Now().UTC().Format("2006-01"), "session_eta.jsonl")
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				file, err := os.Create(path)
				if err != nil {
					t.Fatal(err)
				}
				encoder := json.NewEncoder(file)
				for i := 1; i <= tc.samples; i++ {
					item := map[string]any{"event_type": "IMPLEMENTER_FINISHED", "project_key": projectKey(&repo), "ts_utc": stamp,
						"payload": map[string]any{"route": "normal", "phase": "implementation", "implementer": "codex-main", "duration_ms": i * 60000}}
					if err := encoder.Encode(item); err != nil {
						file.Close()
						t.Fatal(err)
					}
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			}
			prompt := "ORCH|task=eta-task|phase=implementation|route=normal|reason=new_task|basis=design:bounded change|scope=src/a.go" + tc.orchETA + "\nImplement."
			input := map[string]any{"mode": "new", "cwd": repo, "prompt": prompt}
			if tc.inputETA != 0 {
				input["etaMinutes"] = tc.inputETA
			}
			event := map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex_start", "tool_use_id": "eta-" + tc.name,
				"session_id": "eta-session", "cwd": repo, "tool_input": input}
			got, err := Pre(event, state)
			if err != nil {
				t.Fatal(err)
			}
			updated := mapValue(mapValue(got["hookSpecificOutput"])["updatedInput"])
			if gotETA, ok := intValue(updated["etaMinutes"]); !ok || gotETA != tc.wantETA {
				t.Fatalf("start ETA = %v, want %d; response %#v", updated["etaMinutes"], tc.wantETA, got)
			}
			data, err := os.ReadFile(filepath.Join(state, "telemetry", "events", "by_task", "eta-task.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var observation map[string]any
				if err := json.Unmarshal([]byte(line), &observation); err != nil {
					t.Fatal(err)
				}
				if eta := mapValue(observation["payload"])["eta_minutes"]; eta != float64(tc.wantETA) {
					t.Fatalf("%s ETA = %v, want %d", observation["event_type"], eta, tc.wantETA)
				}
			}
		})
	}
}

func TestRouteDurationDefaultUsesMeasuredRouteMedians(t *testing.T) {
	for route, want := range map[string]int{
		"mechanical": 2, "subtle": 3, "normal": 5, "consequential": 8,
		"operation": 3, "plan_standard": 4, "research": 1,
	} {
		if got := routeDurationDefault(route); got != want {
			t.Errorf("routeDurationDefault(%q) = %d, want %d", route, got, want)
		}
	}
}

func TestPreInvalidOrchWithoutTask(t *testing.T) {
	scratch := preTempDir(t)
	plugin, _ := filepath.Abs("../../..")
	for key, value := range map[string]string{"HOME": scratch, "USERPROFILE": scratch, "HOMEDRIVE": "", "HOMEPATH": "", "CLAUDE_PLUGIN_ROOT": plugin} {
		t.Setenv(key, value)
	}
	event := map[string]any{"tool_name": "mcp__codex-main__codex_start", "tool_input": map[string]any{
		"mode": "new", "prompt": "ORCH|phase=implementation|route=subtle|reason=new_task|basis=design boundary|scope=src/a.go\nImplement."}}
	got, err := preDecision(event, scratch, nil)
	if err != nil {
		t.Fatal(err)
	}
	hook := mapValue(got["hookSpecificOutput"])
	if hook["permissionDecision"] != "deny" || !strings.HasPrefix(stringValue(hook["permissionDecisionReason"]), "MISSING_REQUIRED_KEY:") {
		t.Fatalf("expected normal parse denial: %#v", got)
	}
}

func TestPreDeniesEmptyOrchBrief(t *testing.T) {
	for _, tc := range []struct {
		name, tool, mode, threadID, prompt string
		wantDeny                           bool
	}{
		{name: "LF after codex ORCH", tool: "mcp__codex-main__codex", prompt: "ORCH|task=empty-brief|phase=implementation|route=subtle|reason=new_task|basis=design boundary|scope=src/a.go\n", wantDeny: true},
		{name: "CRLF after codex_start ORCH", tool: "mcp__codex-main__codex_start", mode: "new", prompt: "ORCH|task=empty-brief|phase=implementation|route=subtle|reason=new_task|basis=design boundary|scope=src/a.go\r\n", wantDeny: true},
		{name: "spaces after ORCH", tool: "mcp__codex-main__codex_start", mode: "new", prompt: "ORCH|task=empty-brief|phase=implementation|route=subtle|reason=new_task|basis=design boundary|scope=src/a.go\n \t ", wantDeny: true},
		{name: "reply mode", tool: "mcp__codex-main__codex_start", mode: "reply", prompt: "ORCH|task=task-recorded|phase=implementation|route=subtle|reason=continue|basis=continue implementation|scope=src/a.go\r\n", wantDeny: true},
		{name: "codex-reply", tool: "mcp__codex-main__codex-reply", threadID: "thread-p63", prompt: "ORCH|task=task-recorded|phase=implementation|route=subtle|reason=continue|basis=continue implementation|scope=src/a.go\n", wantDeny: true},
		{name: "brief body", tool: "mcp__codex-main__codex_start", mode: "new", prompt: "ORCH|task=empty-brief|phase=implementation|route=subtle|reason=new_task|basis=design boundary|scope=src/a.go\nImplement the change.", wantDeny: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, repo, state := setupRecordedReply(t, "gpt-6-luna", "high", "gpt-6-luna", "high")
			for key, value := range map[string]string{"HOME": root, "USERPROFILE": root, "PURSER_STATE_DIR": state, "CODEX_HOME": root, "CLAUDE_PLUGIN_ROOT": root} {
				t.Setenv(key, value)
			}
			input := map[string]any{"prompt": tc.prompt, "cwd": repo}
			if tc.mode != "" {
				input["mode"] = tc.mode
			}
			if tc.threadID != "" || tc.mode == "reply" {
				input["threadId"] = tc.threadID
				if tc.mode == "reply" {
					input["threadId"] = "thread-p63"
				}
			}
			got, err := Pre(map[string]any{"hook_event_name": "PreToolUse", "tool_name": tc.tool,
				"tool_input": input, "cwd": repo, "session_id": "empty-brief", "tool_use_id": "empty-brief-" + tc.name}, state)
			if err != nil {
				t.Fatal(err)
			}
			hook := mapValue(got["hookSpecificOutput"])
			denied := hook["permissionDecision"] == "deny"
			if denied != tc.wantDeny {
				t.Fatalf("denied = %v, want %v: %#v", denied, tc.wantDeny, got)
			}
			if tc.wantDeny && !strings.HasPrefix(stringValue(hook["permissionDecisionReason"]), "EMPTY_BRIEF:") {
				t.Fatalf("empty brief denial code = %q", hook["permissionDecisionReason"])
			}
		})
	}
}

func TestDenyPreRoutingHelpTargetsORCHErrors(t *testing.T) {
	malformed := mapValue(mapValue(denyPre("MALFORMED_ORCH_LINE", "Each ORCH field must use key=value syntax.")["hookSpecificOutput"]))
	if reason := stringValue(malformed["permissionDecisionReason"]); !strings.Contains(reason, "Prepend this as the FIRST line") {
		t.Fatalf("malformed ORCH denial is missing routing help: %q", reason)
	}

	scope := mapValue(mapValue(denyPre("INVALID_SCOPE", "Scope must contain repository-relative paths without traversal.")["hookSpecificOutput"]))
	if reason := stringValue(scope["permissionDecisionReason"]); strings.Contains(reason, "Prepend this as the FIRST line") || !strings.Contains(reason, "Replace absolute or traversing paths") {
		t.Fatalf("scope denial should give only its targeted repair: %q", reason)
	}
}

func TestDenyPreIncludesCorrectedOrchLine(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", ".claude", "hooks", "orchestrator", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	config := map[string]any{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&config); err != nil {
		t.Fatal(err)
	}
	parsed := policy.ParseOrchPrompt("ORCH|task=task-1|phase=implemetation|route=subtle", config)
	if parsed.Valid {
		t.Fatal("misspelled phase unexpectedly accepted")
	}
	denied := denyPre(parsed.Code, parsed.DenialMessage())
	hook := mapValue(denied["hookSpecificOutput"])
	reason := stringValue(hook["permissionDecisionReason"])
	if !strings.Contains(reason, "Corrected: ORCH|task=task-1|phase=implementation|route=subtle|scope=<paths>") {
		t.Fatalf("deny reason is missing the corrected ORCH line: %q", reason)
	}
}

func TestPreRouteDiscipline(t *testing.T) {
	for _, tc := range []struct {
		name, route, basis, requested, wantRoute, wantModel, wantEffort string
	}{
		{name: "plain basis downgrades", route: "normal", basis: "bounded task", wantRoute: "subtle", wantModel: "gpt-6-luna", wantEffort: "high"},
		{name: "open design keeps normal", route: "normal", basis: "design: choose retry strategy", wantRoute: "normal", wantModel: "gpt-6.1-sol", wantEffort: "medium"},
		{name: "user request keeps consequential", route: "consequential", basis: "bounded task", requested: "user", wantRoute: "consequential", wantModel: "gpt-6.1-sol", wantEffort: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scratch := preTempDir(t)
			repo, state := filepath.Join(scratch, "repo"), filepath.Join(scratch, "state")
			if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			plugin, _ := filepath.Abs("../../..")
			for key, value := range map[string]string{"HOME": scratch, "USERPROFILE": scratch, "HOMEDRIVE": "", "HOMEPATH": "", "PURSER_STATE_DIR": state, "CLAUDE_PLUGIN_ROOT": plugin, "CODEX_HOME": scratch} {
				t.Setenv(key, value)
			}
			requested := ""
			if tc.requested != "" {
				requested = "|requested=" + tc.requested
			}
			prompt := "ORCH|task=route-task|phase=implementation|route=" + tc.route + "|reason=continue|basis=" + tc.basis + requested + "|scope=src/a.go\nImplement."
			event := map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__codex-main__codex_start", "tool_use_id": tc.name,
				"session_id": "route-session", "cwd": repo, "tool_input": map[string]any{"mode": "new", "cwd": repo, "prompt": prompt}}
			got, err := Pre(event, state)
			if err != nil {
				t.Fatal(err)
			}
			hook := mapValue(got["hookSpecificOutput"])
			updated := mapValue(hook["updatedInput"])
			if hook["permissionDecision"] == "deny" || updated["route"] != tc.wantRoute || updated["jobModel"] != tc.wantModel || updated["jobEffort"] != tc.wantEffort {
				t.Fatalf("effective route/model/effort: %#v", got)
			}
			if tc.wantRoute == "subtle" {
				path, _ := pendingPath(state, event)
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var pending map[string]any
				if json.Unmarshal(data, &pending) != nil || pending["previous_route"] != "normal" || pending["new_route"] != "subtle" || pending["route_adjustment_reason"] != "no_open_design_decision_or_user_request" {
					t.Fatalf("downgrade receipt: %s", data)
				}
			}
		})
	}
}

func TestPreFailedTaskRetryDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, disposition, category, route, model, effort, mode, deny string
		finished, corrupt, sync, duplicate                            bool
	}{
		{name: "first", route: "subtle"},
		{name: "luna override", category: "rejected_after_sendback", route: "subtle", model: "gpt-6-luna", effort: "low"},
		{name: "requested consequential preserved", category: "rejected_after_sendback", route: "consequential", model: "gpt-6-luna", effort: "low"},
		{name: "escalated floor", category: "rejected_after_sendback", route: "escalated", model: "gpt-6.1-sol", effort: "high"},
		{name: "corrupt dispatch", route: "subtle", corrupt: true},
		{name: "corrupt reuse", route: "subtle", corrupt: true, finished: true, deny: "TASK_ALREADY_FINISHED:"},
		{name: "cancelled reuse", route: "subtle", disposition: "cancelled", finished: true},
		{name: "discarded reuse", route: "subtle", disposition: "discarded", finished: true},
		{name: "failed reuse", route: "subtle", disposition: "failed", category: "failed_abandonment", finished: true},
		{name: "host failed reuse", route: "subtle", disposition: "failed", finished: true},
		{name: "started protected", route: "subtle", disposition: "started", finished: true, deny: "TASK_ALREADY_FINISHED:"},
		{name: "accepted protected", route: "subtle", disposition: "accepted", finished: true, deny: "TASK_ALREADY_FINISHED:"},
		{name: "applied protected", route: "subtle", disposition: "applied", finished: true, deny: "TASK_ALREADY_FINISHED:"},
		{name: "unresolved protected", route: "subtle", disposition: "NO_MATERIAL_FINDING_IN_REVIEWED_SCOPE", finished: true, deny: "TASK_ALREADY_FINISHED:"},
		{name: "async reply fresh", route: "consequential", category: "rejected_after_sendback", mode: "reply"},
		{name: "sync reply denied", route: "subtle", category: "rejected_after_sendback", mode: "reply", sync: true, deny: "Start a fresh job for this task with route=normal and basis=prior luna attempt failed after send-back."},
		{name: "duplicate denied", route: "subtle", disposition: "applied", finished: true, duplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scratch := preTempDir(t)
			repo, state := filepath.Join(scratch, "repo"), filepath.Join(scratch, "state")
			if out, err := testutil.Hide(exec.Command("git", "init", "-q", repo)).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			plugin, _ := filepath.Abs("../../..")
			for key, value := range map[string]string{"HOME": scratch, "USERPROFILE": scratch, "HOMEDRIVE": "", "HOMEPATH": "", "PURSER_STATE_DIR": state, "CLAUDE_PLUGIN_ROOT": plugin, "CODEX_HOME": scratch} {
				t.Setenv(key, value)
			}
			if tc.finished || tc.mode == "reply" {
				seedPreThread(t, repo, state)
				if tc.finished {
					path, _ := ledger.PathForTask(filepath.Join(state, "projects", projectKey(&repo)), "task-recorded")
					record := ledger.Load(path, "task-recorded").Record
					record["last_outcome"] = map[string]any{"status": "finished"}
					if saved := ledger.Save(filepath.Dir(filepath.Dir(path)), record); saved.Status != ledger.OK {
						t.Fatal(saved)
					}
				}
			}
			attempt := TaskAttempt{ProjectKey: projectKey(&repo), TaskID: "task-recorded", LatestJobID: "prior-job", TerminalDisposition: tc.disposition}
			if tc.category != "" {
				attempt.Failure = &TaskFailureEvidence{JobID: "prior-job", Category: tc.category, Model: "gpt-6.2-luna"}
			}
			if tc.category != "" || tc.disposition != "" || tc.corrupt {
				if err := SaveTaskAttempt(state, attempt); err != nil {
					t.Fatal(err)
				}
			}
			if tc.corrupt {
				if err := os.WriteFile(taskAttemptPath(state, attempt.ProjectKey, attempt.TaskID), []byte(`{"terminal_disposition":"cancelled","failure":`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			input := map[string]any{"mode": "new", "cwd": repo, "label": "retry task", "prompt": "ORCH|task=task-recorded|phase=implementation|route=" + tc.route + "|reason=new_task|basis=design boundary|scope=src/a.go|eta=7m\nImplement."}
			tool := "mcp__codex-main__codex_start"
			if tc.mode == "reply" {
				input["mode"], input["threadId"], input["cwd"] = "reply", "thread-p63", scratch
			}
			if tc.sync {
				tool = "mcp__codex-main__codex-reply"
			}
			if tc.model != "" {
				input["model"], input["config"] = tc.model, map[string]any{"model_reasoning_effort": tc.effort}
			}
			event := map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": input, "cwd": repo, "session_id": "retry", "tool_use_id": "retry"}
			key, _ := callKey(event)
			call := codexCallUUID(key)
			if tc.duplicate {
				digest := sha256.Sum256([]byte(call))
				path := filepath.Join(state, "codex_exec_mcp", "jobs", hex.EncodeToString(digest[:])+".json")
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				data, _ := json.Marshal(map[string]any{"jobId": hex.EncodeToString(digest[:]), "state": "SUCCEEDED"})
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Pre(event, state)
			if err != nil {
				t.Fatal(err)
			}
			hook := mapValue(got["hookSpecificOutput"])
			if tc.corrupt {
				data, _ := os.ReadFile(filepath.Join(state, "telemetry", "events", "by_task", "task-recorded.jsonl"))
				if bytes.Count(data, []byte(`"code":"TASK_ATTEMPT_UNREADABLE"`)) != 1 {
					t.Fatalf("corrupt attempt observation: %s", data)
				}
			}
			if tc.duplicate {
				if hook["permissionDecision"] != "deny" {
					t.Fatalf("duplicate was not denied: %#v", got)
				}
				return
			}
			if tc.deny != "" {
				text := stringValue(hook["permissionDecisionReason"])
				if hook["permissionDecision"] != "deny" || !strings.HasPrefix(text, tc.deny) || (tc.sync && text != tc.deny) {
					t.Fatalf("denial: %#v", got)
				}
				return
			}
			updated := mapValue(hook["updatedInput"])
			wantRoute, wantModel, wantEffort := tc.route, "gpt-6-luna", "high"
			if tc.category != "" {
				wantModel = "gpt-6.1-sol"
				if tc.route == "escalated" {
					wantEffort = "xhigh"
				} else if tc.route == "consequential" {
					wantEffort = "high"
				} else {
					wantRoute, wantEffort = "normal", "medium"
				}
				basis := "Prior luna implementation attempt prior-job was rejected after send-back."
				if tc.category == "failed_abandonment" {
					basis = "Prior luna implementation attempt prior-job was cancelled as failed."
				}
				header := "ORCH|task=task-recorded|phase=implementation|route=" + wantRoute + "|reason=repeated_failure|basis=" + basis + "|scope=src/a.go|eta=7m\nImplement."
				context := stringValue(hook["additionalContext"])
				if !strings.HasPrefix(stringValue(updated["prompt"]), header) ||
					!strings.Contains(context, `translated from: "> ⚓ **gpt-6.2-luna failed more than once on retry task; `+wantModel+` will take over this job.**"`) || got["systemMessage"] != nil {
					t.Fatalf("rewritten header/receipt: %#v", got)
				}
			} else if strings.Contains(stringValue(hook["additionalContext"]), "failed more than once") {
				t.Fatalf("ordinary start included escalation receipt: %#v", got)
			}
			if hook["permissionDecision"] == "deny" || updated["route"] != wantRoute || updated["jobModel"] != wantModel || updated["jobEffort"] != wantEffort || updated["mode"] != "new" || updated["model"] != wantModel || mapValue(updated["config"])["model_reasoning_effort"] != wantEffort {
				t.Fatalf("effective dispatch: %#v", got)
			}
			if tc.mode == "reply" && (updated["threadId"] != nil || updated["cwd"] != repo) {
				t.Fatalf("fresh reply retained thread/cwd: %#v", updated)
			}
			path, _ := pendingPath(state, event)
			data, _ := os.ReadFile(path)
			var pending map[string]any
			if json.Unmarshal(data, &pending) != nil || pending["route"] != wantRoute || pending["model"] != wantModel || pending["effort"] != wantEffort {
				t.Fatalf("pending dispatch: %s", data)
			}
		})
	}
}

func replaceFixtureProjectKey(value any, project string) any {
	switch value := value.(type) {
	case string:
		return strings.ReplaceAll(value, "__PROJECT_KEY__", project)
	case map[string]any:
		for key, item := range value {
			value[key] = replaceFixtureProjectKey(item, project)
		}
		return value
	case []any:
		for i, item := range value {
			value[i] = replaceFixtureProjectKey(item, project)
		}
		return value
	default:
		return value
	}
}

func replaceRepo(input map[string]any, repo string) map[string]any {
	copy := make(map[string]any, len(input))
	for key, value := range input {
		if value == "__REPO__" {
			value = repo
		}
		copy[key] = value
	}
	return copy
}
func replaceTemporaryRoot(value any, scratch string) any {
	switch value := value.(type) {
	case string:
		value = strings.ReplaceAll(value, scratch, "__TMP_ROOT__")
		if strings.Contains(value, "__TMP_ROOT__") {
			value = strings.ReplaceAll(value, `\`, "/")
		}
		return value
	case map[string]any:
		for key, item := range value {
			value[key] = replaceTemporaryRoot(item, scratch)
		}
		return value
	case []any:
		for i, item := range value {
			value[i] = replaceTemporaryRoot(item, scratch)
		}
		return value
	default:
		return value
	}
}
func seedPreThread(t *testing.T, repo, runtimeRoot string) {
	t.Helper()
	project := filepath.Join(runtimeRoot, "projects", projectKey(&repo))
	thread := "thread-p63"
	record := ledger.BuildSessionRecord("task-recorded", &thread, "subtle", "gpt-6-luna", "high", map[string]any{
		"phase": "implementation", "scope": []any{"src/a.go"}, "label": "saved label", "task_contract_grounded": false,
	})
	if result := ledger.Save(project, record); result.Status != ledger.OK {
		t.Fatalf("seed ledger: %#v", result)
	}
	sum := sha256.Sum256([]byte(thread))
	path := filepath.Join(runtimeRoot, "threads", hex.EncodeToString(sum[:])+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(map[string]any{"thread_id": thread, "project_root": repo})
	if err := os.WriteFile(path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
}
func seedFallback(t *testing.T, repo, runtimeRoot string) {
	t.Helper()
	project := filepath.Join(runtimeRoot, "projects", projectKey(&repo))
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	state := map[string]any{"active_coder": "fallback", "triggering_evidence": map[string]any{"type": "RATE_LIMITED", "trigger_id": "rate-1", "switched_at": "99999999999", "retryAfterSeconds": 3600}, "reset_cycle_marker": nil, "last_probe_time": nil}
	encoded, _ := json.Marshal(state)
	if err := os.WriteFile(filepath.Join(project, "active-coder.json"), encoded, 0600); err != nil {
		t.Fatal(err)
	}
}

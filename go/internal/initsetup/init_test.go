package initsetup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"purser-hook/internal/contextio"
	"purser-hook/internal/policy"
	"purser-hook/internal/profile"
)

func TestCursorReviewerSetupDiscoveryUsesAgentCLIAndListedChoices(t *testing.T) {
	home, root, restore := initTestEnvironment(t)
	defer restore()
	bin := t.TempDir()
	writeFakeCursorCLI(t, bin, "cursor-agent", "Available models\ngpt-5.6-codex-high - GPT\nclaude-opus-5-5-high - Claude\ngemini-3.8-flash-high - Gemini\ngrok-4.7-high - Grok\ncomposer-2.5 - Composer\nauto - Automatic\n")
	t.Setenv("PATH", bin)
	got, err := detect(home, root)
	if err != nil {
		t.Fatal(err)
	}
	agents := got["agents"].(map[string]any)
	cursorAgent, ok := agents["cursor"].(map[string]any)
	if !ok {
		t.Fatalf("Cursor CLI not detected: %#v", agents["cursor"])
	}
	if cursorAgent["available"] != true {
		t.Fatalf("Cursor CLI not detected: %#v", cursorAgent)
	}
	models := cursorAgent["models"].([]any)
	if !containsStringValue(models, "gpt-5.6-codex-high") || !containsStringValue(models, "auto") {
		t.Fatalf("Cursor models = %#v", models)
	}
	options := cursorAgent["options"].([]any)
	labels := []any{}
	for _, item := range options {
		labels = append(labels, item.(map[string]any)["label"])
	}
	if !containsStringValue(models, "claude-opus-5-5-high") || len(labels) != 5 || !containsStringValue(labels, "latest:gpt-codex-high") || labels[len(labels)-1] != "auto" {
		t.Fatalf("Cursor options = %#v", options)
	}
	for _, label := range labels {
		if label != "auto" && !strings.HasPrefix(label.(string), "latest:") {
			t.Fatalf("Cursor option was not a family selector: %#v", options)
		}
	}
}

func TestCursorSetupDoesNotTreatEditorLauncherAsAgentCLI(t *testing.T) {
	home, root, restore := initTestEnvironment(t)
	defer restore()
	bin := t.TempDir()
	writeFakeCursorCLI(t, bin, "cursor", "Available models\ngpt-5.6-sol-high - GPT\n")
	t.Setenv("PATH", bin)
	got, err := detect(home, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := got["agents"].(map[string]any)["cursor"]; present {
		t.Fatalf("editor launcher enabled Cursor: %#v", got["agents"])
	}
}

func TestCursorSetupListingFailureIsUnavailable(t *testing.T) {
	home, root, restore := initTestEnvironment(t)
	defer restore()
	bin := t.TempDir()
	writeFakeCursorCLI(t, bin, "cursor-agent", "")
	t.Setenv("PATH", bin)
	got, err := detect(home, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := got["agents"].(map[string]any)["cursor"]; present {
		t.Fatalf("failed Cursor listing was shown: %#v", got["agents"])
	}
}

func TestInitReviewerOptionsIncludeInstalledClaude(t *testing.T) {
	home, root, restore := initTestEnvironment(t)
	defer restore()
	bin := t.TempDir()
	writeFakeCursorCLI(t, bin, "claude", "Claude Code 1.0\n")
	t.Setenv("PATH", bin)
	got, err := detect(home, root)
	if err != nil {
		t.Fatal(err)
	}
	options := got["reviewer_options"].([]map[string]any)
	if len(options) != 1 || options[0]["agent"] != "claude" || options[0]["model"] != "claude-haiku-5-5" {
		t.Fatalf("Claude reviewer option = %#v", options)
	}
}

func TestClaudeReviewerModelAliasesAreAccepted(t *testing.T) {
	bin := t.TempDir()
	writeFakeCursorCLI(t, bin, "claude", "Claude Code 1.0\n")
	t.Setenv("PATH", bin)
	for _, model := range []string{"haiku", "sonnet", "opus"} {
		t.Run(model, func(t *testing.T) {
			if err := validateSelection(options{coder: "codex", reviewer: "claude", reviewerModel: model}, t.TempDir()); err != nil {
				t.Fatalf("validateSelection rejected %q: %v", model, err)
			}
		})
	}
}

func TestResolveProjectRootFollowsDirectorySymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "project")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	want, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	got, err := resolveProjectRoot(link)
	if err != nil || got != want {
		t.Fatalf("resolveProjectRoot(%q) = %q, %v; want %q", link, got, err, want)
	}
}

func writeFakeCursorCLI(t *testing.T, dir, name, output string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if runtime.GOOS == "windows" {
		path += ".cmd"
		body := "@echo off\r\nif \"%1\"==\"models\" (\r\necho " + strings.ReplaceAll(output, "\n", "\necho ") + "\r\n)\r\n"
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	body := "#!/bin/sh\nprintf '%s' " + shellQuote(output) + "\n"
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func TestClaudeCoderPlanAndApply(t *testing.T) {
	shippedConfig, err := filepath.Abs(filepath.Join("..", "..", "..", ".claude", "hooks", "orchestrator", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	home, root, restore := initTestEnvironment(t)
	defer restore()
	state := os.Getenv("PURSER_STATE_DIR")
	configPath := filepath.Join(home, ".orchestrator", "config.toml")
	var plan bytes.Buffer
	if code := Run(&plan, &bytes.Buffer{}, []string{"--plan", "--coder", "claude", "--reviewer", "agy"}); code != 0 {
		t.Fatalf("plan failed: %s", plan.String())
	}
	if strings.Contains(strings.ToLower(plan.String()), "python") {
		t.Errorf("plan unexpectedly mentions Python:\n%s", plan.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".orchestrator", "python")); !os.IsNotExist(err) {
		t.Errorf("plan unexpectedly created ~/.orchestrator/python (stat error: %v)", err)
	}
	for _, route := range []string{
		"mechanical -> haiku / none", "subtle -> sonnet / medium", "normal -> sonnet / medium",
		"consequential -> opus / high", "escalated -> opus / xhigh", "operation -> haiku / none",
		"plan_standard -> opus / high",
	} {
		if !strings.Contains(plan.String(), route) {
			t.Errorf("plan does not list %q:\n%s", route, plan.String())
		}
	}

	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	prior := "schema_version = 1\n\n[roles]\ncoder = \"codex\"\n\n[coding]\ncoder_agent = \"codex\"\n\n[coding.routes.normal]\nmodel = \"gpt-6.1-sol\"\neffort = \"medium\"\n"
	if err := os.WriteFile(configPath, []byte(prior), 0o600); err != nil {
		t.Fatal(err)
	}
	pythonPath := filepath.Join(home, ".orchestrator", "python")
	pythonPrior := []byte("user-owned locator\r\nwith exact bytes\n")
	if err := os.WriteFile(pythonPath, pythonPrior, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, []string{"--apply", "--coder", "claude", "--reviewer", "agy"}); code != 0 {
		t.Fatal("apply failed")
	}
	pythonAfter, err := os.ReadFile(pythonPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pythonAfter, pythonPrior) {
		t.Errorf("existing ~/.orchestrator/python changed: got %q, want %q", pythonAfter, pythonPrior)
	}
	loaded, err := policy.LoadCoderConfigForRepository(shippedConfig, configPath, root)
	if err != nil {
		t.Fatalf("generated config does not load: %v", err)
	}
	if got := loaded["coder_agent"]; got != "claude" {
		t.Errorf("coder_agent = %v, want claude", got)
	}
	rolePath := profile.ProjectRolesPath(state, root)
	raw, err := os.ReadFile(rolePath)
	if err != nil {
		t.Fatal(err)
	}
	user, _, err := profile.DecodeTOML(raw)
	if err != nil {
		t.Fatal(err)
	}
	roles, _ := user["roles"].(map[string]any)
	if roles["coder"] != "claude" {
		t.Errorf("roles.coder = %v, want claude", roles["coder"])
	}
	coding, _ := user["coding"].(map[string]any)
	if _, exists := coding["routes"]; exists {
		t.Error("Claude config should use built-in routes without a [coding.routes] table")
	}
}

func TestEditConfigReplacesCodingRoutesSubtable(t *testing.T) {
	text := "[roles]\ncoder = \"codex\"\nreviewer = \"none\"\n\n[coding]\ncoder_agent = \"codex\"\n\n[coding.routes.normal]\nmodel = \"old-model\"\neffort = \"medium\"\n"
	values, _, err := profile.DecodeTOML([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if err := editConfig(&text, values, "", options{coder: "agy", model: "gemini-4-argon", reviewer: "none"}, "\n"); err != nil {
		t.Fatal(err)
	}
	parsed, _, err := profile.DecodeTOML([]byte(text))
	if err != nil {
		t.Fatalf("updated config does not parse: %v\n%s", err, text)
	}
	routes := parsed["coding"].(map[string]any)["routes"].(map[string]any)
	if routes["normal"].(map[string]any)["model"] != "gemini-4-argon" || strings.Contains(text, "old-model") {
		t.Fatalf("routes = %#v, config = %s", routes, text)
	}
}

func TestListModelsMarksRouteRecommendations(t *testing.T) {
	listing := discovered{source: "codex debug models", models: []map[string]any{
		{"id": "gpt-6-luna", "efforts": []string{"low", "high"}},
		{"id": "gpt-6.1-sol", "efforts": []string{"medium", "high", "xhigh"}},
		{"id": "gpt-6-astra", "efforts": []string{"high"}},
	}}
	got := modelList(listing, map[string]string{"gpt-6-luna": "high", "gpt-6.1-sol": "medium"})
	models := got["models"].([]map[string]any)
	if models[0]["recommended"] != true || models[0]["recommended_effort"] != "high" {
		t.Errorf("luna recommendation = %#v", models[0])
	}
	if models[1]["recommended"] != true || models[1]["recommended_effort"] != "medium" {
		t.Errorf("sol recommendation = %#v", models[1])
	}
	if models[2]["recommended"] != false || models[2]["recommended_effort"] != nil {
		t.Errorf("astra recommendation = %#v", models[2])
	}
}

func TestDetectAcceptsCodexModelWithoutModeOrEffort(t *testing.T) {
	_, _, restore := initTestEnvironment(t)
	defer restore()
	path := t.TempDir()
	t.Setenv("PATH", path)
	var output, errOutput bytes.Buffer
	if code := Run(&output, &errOutput, []string{"--detect", "--json", "--coder", "codex", "--model", "gpt-6-luna"}); code != 0 {
		t.Fatalf("detect returned %d: %s", code, errOutput.String())
	}
	var detected map[string]any
	if err := json.Unmarshal(output.Bytes(), &detected); err != nil {
		t.Fatalf("invalid detect output %q: %v", output.String(), err)
	}
}

func TestCompactDetectionBoundsCatalogsAndPayload(t *testing.T) {
	models := make([]any, 2000)
	options := make([]any, 2000)
	reviewerOptions := make([]map[string]any, 2000)
	for i := range models {
		id := fmt.Sprintf("provider/large-model-%04d", i)
		models[i] = id
		options[i] = map[string]any{"label": id, "models": []string{id}, "recommended": i == 900}
		reviewerOptions[i] = map[string]any{"agent": "opencode", "model": id, "label": id, "family": "provider"}
	}
	agent := map[string]any{"available": true, "path": "/tools/opencode", "version": "1.2.3", "models": models, "options": options}
	detected := map[string]any{"agents": map[string]any{"opencode": agent}, "reviewer_options": reviewerOptions}
	compactDetection(detected)
	raw, err := json.Marshal(detected)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) >= 8*1024 {
		t.Fatalf("compact detection is %d bytes, want under 8192", len(raw))
	}
	for _, key := range []string{"models", "path", "version", "model_count", "option_count"} {
		if _, exists := agent[key]; exists {
			t.Fatalf("unused %s in compact detection: %#v", key, agent)
		}
	}
	gotOptions := agent["options"].([]any)
	if len(gotOptions) != detectOptionLimit || gotOptions[0].(map[string]any)["recommended"] != true {
		t.Fatalf("picker options = %#v", gotOptions)
	}
	if got := len(detected["reviewer_options"].([]map[string]any)); got != detectOptionLimit {
		t.Fatalf("reviewer options = %d, want %d", got, detectOptionLimit)
	}
}

func TestInitCommandAppliesAnswersDirectly(t *testing.T) {
	command, err := os.ReadFile(filepath.Join("..", "..", "..", "commands", "init.md"))
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(command)
	apply := strings.Index(prompt, "run `init --apply --json --coder CODER --reviewer AGENT` directly")
	check := strings.Index(prompt, "run the same bundled binary with `check`")
	if apply < 0 || check <= apply || strings.Contains(prompt, "--plan") || strings.Contains(prompt, "confirmation") {
		t.Fatal("init command must apply the selections directly, then run check")
	}

	_, root, restore := initTestEnvironment(t)
	defer restore()
	var output, stderr bytes.Buffer
	args := []string{"--apply", "--json", "--coder", "claude", "--reviewer", "none", "--scaffold-profile"}
	if code := Run(&output, &stderr, args); code != 0 {
		t.Fatalf("direct apply returned %d: %s", code, stderr.String())
	}
	var result struct{ Status, Scope string }
	if err := json.Unmarshal(output.Bytes(), &result); err != nil || result.Status != "applied" || result.Scope != "project" {
		t.Fatalf("direct apply returned %s: %v", output.String(), err)
	}
	for _, path := range []string{
		profile.ProjectRolesPath(profile.StateRoot(), root),
		filepath.Join(root, ".orchestrator", "profile.toml"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCodexReviewerOptionsUseNewestTierModelsAndOmitMissingTier(t *testing.T) {
	models := []map[string]any{
		{"id": "gpt-6-sol"}, {"id": "gpt-6.1-sol"}, {"id": "gpt-6-luna"}, {"id": "gpt-6.1-luna"}, {"id": "gpt-6-astra"},
	}
	got := codexReviewerOptions(models)
	if len(got) != 2 || got[0]["model"] != "gpt-6.1-sol" || got[0]["effort"] != "low" || got[1]["model"] != "gpt-6.1-luna" || got[1]["effort"] != "medium" {
		t.Fatalf("reviewer options = %#v", got)
	}
	got = codexReviewerOptions(models[:2])
	if len(got) != 1 || got[0]["model"] != "gpt-6.1-sol" || got[0]["effort"] != "low" {
		t.Fatalf("reviewer options without Luna = %#v", got)
	}
}

func TestReviewerEffortFlagWritesConfig(t *testing.T) {
	home, root, restore := initTestEnvironment(t)
	defer restore()
	bin := t.TempDir()
	raw, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	name := "claude"
	if strings.EqualFold(filepath.Ext(os.Args[0]), ".exe") {
		name += ".exe"
	}
	claude := filepath.Join(bin, name)
	if err := os.WriteFile(claude, raw, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	var output, errOutput bytes.Buffer
	args := []string{"--apply", "--coder", "claude", "--reviewer", "claude", "--reviewer-model", "claude-haiku-5-5", "--reviewer-effort", "low"}
	if code := Run(&output, &errOutput, args); code != 0 {
		t.Fatalf("apply returned %d: %s", code, errOutput.String())
	}
	rolePath := profile.ProjectRolesPath(os.Getenv("PURSER_STATE_DIR"), root)
	config, err := os.ReadFile(rolePath)
	if err != nil {
		t.Fatal(err)
	}
	values, _, err := profile.DecodeTOML(config)
	if err != nil {
		t.Fatal(err)
	}
	selected := values["reviewer"].(map[string]any)["selected"].(map[string]any)
	if selected["model"] != "claude-haiku-5-5" || selected["effort"] != "low" {
		t.Fatalf("persisted reviewer selection = %#v (home %s)", selected, home)
	}
}

func TestPlanAndApplyRejectInconsistentModelFlagsEqually(t *testing.T) {
	_, _, restore := initTestEnvironment(t)
	defer restore()
	for _, operation := range []string{"--plan", "--apply"} {
		args := []string{operation, "--coder", "codex", "--reviewer", "none", "--mode", "balanced", "--model", "gpt-6-luna"}
		if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, args); code != 2 {
			t.Errorf("%s returned %d for balanced mode with a manual model; want 2", operation, code)
		}
	}
}

func TestPlanAcceptsMaintenanceWithOpenCodeCoder(t *testing.T) {
	_, _, restore := initTestEnvironment(t)
	defer restore()
	var output, errOutput bytes.Buffer
	if code := Run(&output, &errOutput, []string{"--plan", "--coder", "opencode", "--reviewer", "none", "--maintenance"}); code == 2 || strings.Contains(errOutput.String(), "maintenance reports can only be configured") {
		t.Fatalf("--maintenance was rejected for OpenCode: exit %d: %s", code, errOutput.String())
	}
}

func TestApplyInNonGitDirectorySkipsMaintenanceAndWritesConfig(t *testing.T) {
	_, root, restore := initTestEnvironment(t)
	defer restore()
	t.Setenv("PATH", t.TempDir())
	var output, errOutput bytes.Buffer
	args := []string{"--apply", "--json", "--coder", "codex", "--reviewer", "none", "--no-maintenance"}
	if code := Run(&output, &errOutput, args); code != 0 {
		t.Fatalf("apply returned %d: %s", code, errOutput.String())
	}
	rolesPath := profile.ProjectRolesPath(os.Getenv("PURSER_STATE_DIR"), root)
	if raw, err := os.ReadFile(rolesPath); err != nil || !strings.Contains(string(raw), `coder = "codex"`) {
		t.Fatalf("project roles were not written for %s: %q, %v", root, raw, err)
	}
	var applied map[string]any
	if err := json.Unmarshal(output.Bytes(), &applied); err != nil {
		t.Fatalf("invalid apply output %q: %v", output.String(), err)
	}
	skipped, ok := applied["skipped"].([]any)
	if !ok || len(skipped) != 1 || skipped[0] != "maintenance reports: project is not in a Git repository" {
		t.Fatalf("skipped steps = %#v", applied["skipped"])
	}
}

func TestAutoCompactInit(t *testing.T) {
	_, _, restore := initTestEnvironment(t)
	defer restore()
	state := os.Getenv("PURSER_STATE_DIR")
	marker := filepath.Join(state, "auto-compact.json")
	baseArgs := []string{"--coder", "claude", "--reviewer", "agy"}

	for _, tc := range []struct {
		flag string
		want bool
	}{{"--auto-compact", true}, {"--no-auto-compact", false}} {
		t.Run(tc.flag, func(t *testing.T) {
			planArgs := append([]string{"--plan"}, append(baseArgs, tc.flag)...)
			var plan bytes.Buffer
			if code := Run(&plan, &bytes.Buffer{}, planArgs); code != 0 {
				t.Fatalf("plan failed with %d: %s", code, plan.String())
			}
			wantPlan := "Automatic /compact: disabled for this user"
			if tc.want {
				wantPlan = "Automatic /compact: enabled for this user"
			}
			if !strings.Contains(plan.String(), wantPlan) {
				t.Errorf("plan missing %q:\n%s", wantPlan, plan.String())
			}
			applyArgs := append([]string{"--apply"}, append(baseArgs, tc.flag)...)
			if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, applyArgs); code != 0 {
				t.Fatalf("apply failed with %d", code)
			}
			var saved struct {
				Enabled bool `json:"enabled"`
			}
			raw, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &saved); err != nil {
				t.Fatalf("invalid auto-compact marker %q: %v", raw, err)
			}
			if saved.Enabled != tc.want {
				t.Errorf("saved enabled = %t, want %t", saved.Enabled, tc.want)
			}
		})
	}

	original := []byte("{\"enabled\":true}\n")
	if err := os.WriteFile(marker, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, append([]string{"--apply"}, baseArgs...)); code != 0 {
		t.Fatalf("apply without auto-compact choice failed with %d", code)
	}
	after, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Errorf("apply without choice changed auto-compact file: got %q, want %q", after, original)
	}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, append(append([]string{"--plan"}, baseArgs...), "--auto-compact", "--no-auto-compact")); code != 2 {
		t.Errorf("conflicting auto-compact flags returned %d, want usage error 2", code)
	}

	for _, want := range []any{nil, true, false} {
		if want != nil {
			raw, _ := json.Marshal(map[string]bool{"enabled": want.(bool)})
			if err := os.WriteFile(marker, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		var output bytes.Buffer
		args := []string{"--detect", "--json"}
		if code := Run(&output, &bytes.Buffer{}, args); code != 0 {
			t.Fatalf("detect failed with %d: %s", code, output.String())
		}
		var detected map[string]any
		if err := json.Unmarshal(output.Bytes(), &detected); err != nil {
			t.Fatalf("invalid detect output %q: %v", output.String(), err)
		}
		if got, ok := detected["auto_compact_enabled"]; !ok || got != want {
			t.Errorf("auto_compact_enabled = %#v (present %t), want %#v", got, ok, want)
		}
	}
}

func TestApplyPermissionAddsOnceAndPreservesSettings(t *testing.T) {
	home, _, restore := initTestEnvironment(t)
	defer restore()
	path := filepath.Join(contextio.ClaudeConfigDirFor(home), "settings.json")
	original := `{"model":"keep","permissions":{"allow":["Read","Write"],"deny":["Bash"]},"other":true}`
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--apply", "--coder", "claude", "--reviewer", "agy", "--apply-permission"}
	var plan bytes.Buffer
	if code := Run(&plan, &bytes.Buffer{}, []string{"--plan", "--coder", "claude", "--reviewer", "agy", "--apply-permission"}); code != 0 {
		t.Fatalf("plan returned %d: %s", code, plan.String())
	}
	if !strings.Contains(plan.String(), "Claude apply permission: enabled for this user") {
		t.Fatalf("plan omitted permission change: %s", plan.String())
	}
	for range 2 {
		if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, args); code != 0 {
			t.Fatalf("apply-permission returned %d", code)
		}
	}
	var unchangedPlan bytes.Buffer
	if code := Run(&unchangedPlan, &bytes.Buffer{}, []string{"--plan", "--coder", "claude", "--reviewer", "agy", "--apply-permission"}); code != 0 {
		t.Fatalf("unchanged plan returned %d: %s", code, unchangedPlan.String())
	}
	if strings.Contains(unchangedPlan.String(), "Claude apply permission:") {
		t.Fatalf("unchanged plan reported a permission change: %s", unchangedPlan.String())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	permissions := settings["permissions"].(map[string]any)
	allow := permissions["allow"].([]any)
	if len(allow) != 3 || allow[0] != "Read" || allow[1] != "Write" || allow[2] != "mcp__plugin_purser_codex-main__codex_apply" || permissions["deny"].([]any)[0] != "Bash" || settings["model"] != "keep" || settings["other"] != true {
		t.Fatalf("settings were not preserved/idempotent: %s", raw)
	}
	var detectedOutput bytes.Buffer
	if code := Run(&detectedOutput, &bytes.Buffer{}, []string{"--detect", "--json"}); code != 0 {
		t.Fatalf("detect returned %d: %s", code, detectedOutput.String())
	}
	var detected map[string]any
	if err := json.Unmarshal(detectedOutput.Bytes(), &detected); err != nil || detected["apply_permission_enabled"] != true {
		t.Fatalf("apply_permission_enabled = %#v, error %v", detected["apply_permission_enabled"], err)
	}
}

func TestApplyPermissionRemovesOnlyExactEntry(t *testing.T) {
	home, _, restore := initTestEnvironment(t)
	defer restore()
	path := filepath.Join(contextio.ClaudeConfigDirFor(home), "settings.json")
	original := `{"permissions":{"allow":["Read","mcp__plugin_purser_codex-main__codex_applyExtra","mcp__plugin_purser_codex-main__codex_apply","Write"]},"other":true}`
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, []string{"--apply", "--coder", "claude", "--reviewer", "agy", "--no-apply-permission"}); code != 0 {
		t.Fatalf("no-apply-permission returned %d", code)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	allow := settings["permissions"].(map[string]any)["allow"].([]any)
	if len(allow) != 3 || allow[0] != "Read" || allow[1] != "mcp__plugin_purser_codex-main__codex_applyExtra" || allow[2] != "Write" || settings["other"] != true {
		t.Fatalf("unrelated permission entries changed: %s", raw)
	}
	var detectedOutput bytes.Buffer
	if code := Run(&detectedOutput, &bytes.Buffer{}, []string{"--detect", "--json"}); code != 0 {
		t.Fatalf("detect returned %d: %s", code, detectedOutput.String())
	}
	var detected map[string]any
	if err := json.Unmarshal(detectedOutput.Bytes(), &detected); err != nil || detected["apply_permission_enabled"] != nil {
		t.Fatalf("apply_permission_enabled = %#v, error %v", detected["apply_permission_enabled"], err)
	}
}

func TestApplyPermissionRejectsNonObjectSettings(t *testing.T) {
	home, _, restore := initTestEnvironment(t)
	defer restore()
	path := filepath.Join(contextio.ClaudeConfigDirFor(home), "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	if code := Run(&bytes.Buffer{}, &errOut, []string{"--apply", "--coder", "claude", "--reviewer", "agy", "--apply-permission"}); code == 0 || !strings.Contains(errOut.String(), "Claude settings must contain a JSON object") {
		t.Fatalf("apply-permission returned %d, error %q", code, errOut.String())
	}
}

func TestEnableConciseUsesActiveClaudeConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, tc := range []struct {
		name, configDir string
	}{
		{name: "explicit", configDir: filepath.Join(t.TempDir(), "claude-config")},
		{name: "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", tc.configDir)
			dir := tc.configDir
			if dir == "" {
				dir = filepath.Join(home, ".claude")
			}
			var out, errOut bytes.Buffer
			if code := enableConcise(&out, &errOut); code != 0 {
				t.Fatalf("enableConcise returned %d: %s", code, errOut.String())
			}
			data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
			if err != nil {
				t.Fatal(err)
			}
			var settings map[string]any
			if err := json.Unmarshal(data, &settings); err != nil || settings["outputStyle"] != "Concise" {
				t.Fatalf("settings = %s, error = %v", data, err)
			}
		})
	}
}

func TestPlanDoesNotWriteAndShowsHandoff(t *testing.T) {
	home, root, restore := initTestEnvironment(t)
	defer restore()
	state := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	var out, errOut bytes.Buffer
	args := []string{"--plan", "--coder", "codex", "--reviewer", "none", "--trust", "--scaffold-profile"}
	if code := Run(&out, &errOut, args); code != 0 {
		t.Fatalf("plan returned %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "---") || !strings.Contains(out.String(), "+++") || !strings.Contains(out.String(), "schema_version = 1") {
		t.Fatalf("plan did not contain the expected diff and profile: %s", out.String())
	}
	handoff := filepath.Join(stateRootPath(), "projects", contextio.ProjectKey(mustCwd()), "telemetry", "purser-handoff.md")
	if !strings.Contains(out.String(), "Create "+handoff+":") {
		t.Errorf("plan omitted handoff path %q: %s", handoff, out.String())
	}
	if _, err := os.Stat(handoff); !os.IsNotExist(err) {
		t.Errorf("plan created handoff (stat error: %v)", err)
	}
	for _, path := range []string{filepath.Join(home, ".orchestrator"), filepath.Join(root, ".orchestrator")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("plan created %s (stat error: %v)", path, err)
		}
	}
}

func TestApplyPreservesExistingConfigBytesAndBacksUp(t *testing.T) {
	original := []byte("schema_version = 1\r\n# keep comment\r\n[telemetry]\r\nvault_root = \"C:/vault\" # keep exact\r\n[roles]\r\ncoder = \"claude\"\r\n[trust]\r\npaths = []\r\n")
	home, _, restore := initTestEnvironment(t)
	defer restore()
	config := filepath.Join(home, ".orchestrator", "config.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, original, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := Run(&out, &errOut, []string{"--apply", "--coder", "codex", "--reviewer", "none", "--trust"}); code != 0 {
		t.Fatalf("apply returned %d: %s", code, errOut.String())
	}
	changed, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(changed, []byte("# keep comment\r\n[telemetry]\r\nvault_root = \"C:/vault\" # keep exact\r\n")) {
		t.Errorf("unrelated CRLF bytes or comments changed:\n%s", changed)
	}
	projectRolesPath := profile.ProjectRolesPath(os.Getenv("PURSER_STATE_DIR"), mustCwd())
	projectRoles, err := os.ReadFile(projectRolesPath)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, err := profile.DecodeTOML(projectRoles)
	if err != nil {
		t.Fatal(err)
	}
	roles, _ := parsed["roles"].(map[string]any)
	if roles["orchestrator"] != "claude-code" || roles["coder"] != "codex" || roles["reviewer"] != "none" {
		t.Errorf("saved roles = %#v", roles)
	}
	global, _, err := profile.DecodeTOML(changed)
	if err != nil {
		t.Fatal(err)
	}
	trust, _ := global["trust"].(map[string]any)
	paths, _ := trust["paths"].([]any)
	resolvedRoot, err := resolveProjectRoot(mustCwd())
	if err != nil {
		t.Fatal(err)
	}
	if !containsStringValue(paths, resolvedRoot) {
		t.Errorf("project path %q missing from trust paths: %#v", resolvedRoot, paths)
	}
	backups, err := filepath.Glob(config + ".bak-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("backup files = %v, error = %v; want one backup", backups, err)
	}
	backupBytes, err := os.ReadFile(backups[0])
	if err != nil || !bytes.Equal(backupBytes, original) {
		t.Errorf("backup = %q, error = %v; want original bytes", backupBytes, err)
	}
}

func TestInvalidConfigIsUntouchedAndCreatesNoBackup(t *testing.T) {
	home, _, restore := initTestEnvironment(t)
	defer restore()
	config := filepath.Join(home, ".orchestrator", "config.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte("schema_version = 1\n[bad\n")
	if err := os.WriteFile(config, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, []string{"--apply", "--coder", "codex", "--reviewer", "none", "--trust"}); code == 0 {
		t.Fatal("apply accepted invalid config")
	}
	after, err := os.ReadFile(config)
	if err != nil || !bytes.Equal(after, original) {
		t.Errorf("config after failed apply = %q, error = %v", after, err)
	}
	backups, err := filepath.Glob(config + ".bak-*")
	if err != nil || len(backups) != 0 {
		t.Errorf("failed apply created backups %v (error %v)", backups, err)
	}
}

func TestSecondApplyIsNoopAndKeepsExistingHandoff(t *testing.T) {
	home, _, restore := initTestEnvironment(t)
	defer restore()
	state := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	args := []string{"--apply", "--coder", "claude", "--reviewer", "none", "--trust", "--scaffold-profile"}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, args); code != 0 {
		t.Fatal("first apply failed")
	}
	config := filepath.Join(home, ".orchestrator", "config.toml")
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	profilePath := filepath.Join(mustCwd(), ".orchestrator", "profile.toml")
	profileBytes, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	rolePath := profile.ProjectRolesPath(state, mustCwd())
	roleBytes, err := os.ReadFile(rolePath)
	if err != nil {
		t.Fatal(err)
	}
	handoff := filepath.Join(state, "projects", contextio.ProjectKey(mustCwd()), "telemetry", "purser-handoff.md")
	if err := os.WriteFile(handoff, []byte("user handoff; keep it\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Run(&out, &bytes.Buffer{}, args); code != 0 {
		t.Fatalf("second apply failed: %s", out.String())
	}
	after, err := os.ReadFile(config)
	if err != nil || !bytes.Equal(after, before) {
		t.Errorf("second apply changed config: %v", err)
	}
	afterProfile, err := os.ReadFile(profilePath)
	if err != nil || !bytes.Equal(afterProfile, profileBytes) {
		t.Errorf("second apply changed profile: %v", err)
	}
	afterRoles, roleErr := os.ReadFile(rolePath)
	if roleErr != nil || !bytes.Equal(afterRoles, roleBytes) {
		t.Errorf("second apply changed project roles: got %q, want %q, error %v", afterRoles, roleBytes, roleErr)
	}
	if !strings.HasPrefix(out.String(), "No changes.\nHandoff: ") {
		t.Errorf("second apply output = %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".orchestrator", "python")); !os.IsNotExist(err) {
		t.Errorf("apply created Python locator (stat error: %v)", err)
	}
	if got, err := os.ReadFile(handoff); err != nil || string(got) != "user handoff; keep it\n" {
		t.Errorf("existing handoff = %q, error = %v", got, err)
	}
}

func TestApplyCreatesHandoffWithKnownUserLanguage(t *testing.T) {
	_, _, restore := initTestEnvironment(t)
	defer restore()
	state := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	if err := os.WriteFile(filepath.Join(state, "user-language.json"), []byte(`{"language":"Turkish"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--apply", "--coder", "claude", "--reviewer", "none", "--trust"}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, args); code != 0 {
		t.Fatal("apply failed")
	}
	handoff := filepath.Join(state, "projects", contextio.ProjectKey(mustCwd()), "telemetry", "purser-handoff.md")
	content, err := os.ReadFile(handoff)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "User language: Turkish") || strings.Contains(string(content), "<the language the user writes in>") {
		t.Fatalf("handoff language not filled: %s", content)
	}
}

func TestTrustOnlyGlobalChangeReportsAppliedThenNoChanges(t *testing.T) {
	_, _, restore := initTestEnvironment(t)
	defer restore()
	args := []string{"--apply", "--coder", "claude", "--reviewer", "none"}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, args); code != 0 {
		t.Fatal("initial apply failed")
	}
	var first bytes.Buffer
	trustArgs := append(args, "--trust")
	if code := Run(&first, &bytes.Buffer{}, trustArgs); code != 0 {
		t.Fatalf("trust apply failed: %s", first.String())
	}
	if !strings.HasPrefix(first.String(), "Applied.\nHandoff: ") {
		t.Fatalf("trust-only apply output = %q", first.String())
	}
	var second bytes.Buffer
	if code := Run(&second, &bytes.Buffer{}, trustArgs); code != 0 {
		t.Fatalf("second trust apply failed: %s", second.String())
	}
	if !strings.HasPrefix(second.String(), "No changes.\nHandoff: ") {
		t.Fatalf("second trust apply output = %q", second.String())
	}
}

func TestRoleChangeOnCompleteProjectRolesReportsAppliedThenNoChanges(t *testing.T) {
	_, root, restore := initTestEnvironment(t)
	defer restore()
	state := os.Getenv("PURSER_STATE_DIR")
	rolePath := profile.ProjectRolesPath(state, root)
	if err := os.MkdirAll(filepath.Dir(rolePath), 0o700); err != nil {
		t.Fatal(err)
	}
	complete := "schema_version = 1\n\n[roles]\norchestrator = \"claude-code\"\ncoder = \"claude\"\nreviewer = \"none\"\n\n[coding]\ncoder_agent = \"claude\"\n"
	if err := os.WriteFile(rolePath, []byte(complete), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--apply", "--coder", "codex", "--reviewer", "none"}
	var first bytes.Buffer
	if code := Run(&first, &bytes.Buffer{}, args); code != 0 {
		t.Fatalf("role change failed: %s", first.String())
	}
	if !strings.HasPrefix(first.String(), "Applied.\nHandoff: ") {
		t.Fatalf("role change output = %q", first.String())
	}
	var second bytes.Buffer
	if code := Run(&second, &bytes.Buffer{}, args); code != 0 {
		t.Fatalf("second role apply failed: %s", second.String())
	}
	if !strings.HasPrefix(second.String(), "No changes.\nHandoff: ") {
		t.Fatalf("second role apply output = %q", second.String())
	}
}

func TestConciseOfferIsClaimedOnce(t *testing.T) {
	home, _, restore := initTestEnvironment(t)
	defer restore()
	args := []string{"--apply", "--coder", "claude", "--reviewer", "none"}
	var first bytes.Buffer
	if code := Run(&first, &bytes.Buffer{}, args); code != 0 {
		t.Fatalf("first apply failed: %s", first.String())
	}
	if !strings.Contains(first.String(), "Concise reply style offer due.") {
		t.Errorf("first apply omitted offer: %s", first.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".orchestrator", "reply-style-suggestion-shown")); err != nil {
		t.Errorf("offer marker missing: %v", err)
	}
	var second bytes.Buffer
	if code := Run(&second, &bytes.Buffer{}, args); code != 0 {
		t.Fatalf("second apply failed: %s", second.String())
	}
	if strings.Contains(second.String(), "Concise reply style offer due.") {
		t.Errorf("second apply repeated offer: %s", second.String())
	}
}

func TestGlobalConciseStyleSuppressesOfferAndProjectStyleTakesPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, global, project string
		wantOffer             bool
	}{
		{name: "global concise", global: `{"outputStyle":"Concise"}`},
		{name: "project override", global: `{"outputStyle":"Concise"}`, project: `{"outputStyle":"Explanatory"}`, wantOffer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, root, restore := initTestEnvironment(t)
			defer restore()
			globalPath := filepath.Join(home, ".claude", "settings.json")
			if err := os.MkdirAll(filepath.Dir(globalPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(globalPath, []byte(tc.global), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.project != "" {
				projectPath := filepath.Join(root, ".claude", "settings.json")
				if err := os.MkdirAll(filepath.Dir(projectPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(projectPath, []byte(tc.project), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			if code := Run(&out, &bytes.Buffer{}, []string{"--apply", "--coder", "claude", "--reviewer", "none"}); code != 0 {
				t.Fatalf("apply failed: %s", out.String())
			}
			gotOffer := strings.Contains(out.String(), "Concise reply style offer due.")
			if gotOffer != tc.wantOffer {
				t.Errorf("offer due = %t, want %t; output: %s", gotOffer, tc.wantOffer, out.String())
			}
			marker := filepath.Join(home, ".orchestrator", "reply-style-suggestion-shown")
			_, err := os.Stat(marker)
			if tc.wantOffer && err != nil {
				t.Errorf("expected offer marker: %v", err)
			}
			if !tc.wantOffer && !os.IsNotExist(err) {
				t.Errorf("global Concise style created marker (stat error: %v)", err)
			}
		})
	}
}

func TestEnableConcisePreservesSettingsAndReportsProjectOverride(t *testing.T) {
	home, root, restore := initTestEnvironment(t)
	defer restore()
	settings := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte("{\n  \"other\": {\"keep\": true},\n  \"outputStyle\": \"Explanatory\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(root, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, []byte(`{"outputStyle":"Explanatory"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Run(&out, &bytes.Buffer{}, []string{"--enable-concise-style"}); code != 0 {
		t.Fatalf("enable concise failed: %s", out.String())
	}
	var saved map[string]any
	raw, err := os.ReadFile(settings)
	if err != nil || json.Unmarshal(raw, &saved) != nil {
		t.Fatalf("settings = %s, error = %v", raw, err)
	}
	other, _ := saved["other"].(map[string]any)
	if saved["outputStyle"] != "Concise" || other["keep"] != true {
		t.Errorf("settings update lost or failed to set values: %#v", saved)
	}
	if !strings.Contains(strings.ToLower(out.String()), "project") || !strings.Contains(strings.ToLower(out.String()), "override") {
		t.Errorf("output did not report project override: %s", out.String())
	}
	var unchanged map[string]any
	projectBytes, err := os.ReadFile(shared)
	if err != nil || json.Unmarshal(projectBytes, &unchanged) != nil || unchanged["outputStyle"] != "Explanatory" {
		t.Errorf("shared project settings changed: %s, error %v", projectBytes, err)
	}
}

func TestExistingProfileIsNeverOverwritten(t *testing.T) {
	_, root, restore := initTestEnvironment(t)
	defer restore()
	profilePath := filepath.Join(root, ".orchestrator", "profile.toml")
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte("existing content\n")
	if err := os.WriteFile(profilePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, []string{"--apply", "--coder", "codex", "--reviewer", "none", "--scaffold-profile"}); code != 0 {
		t.Fatal("apply failed")
	}
	after, err := os.ReadFile(profilePath)
	if err != nil || !bytes.Equal(after, original) {
		t.Errorf("profile = %q, error = %v; want original bytes", after, err)
	}
}

func TestScaffoldProfileAddsGitignoreRuleAndPreservesCRLF(t *testing.T) {
	_, root, restore := initTestEnvironment(t)
	defer restore()
	initProfileIgnoreRepo(t, root)
	original := []byte("# keep\r\n/build/\r\n")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), original, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--apply", "--coder", "codex", "--reviewer", "none", "--scaffold-profile"}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, args); code != 0 {
		t.Fatalf("apply returned %d", code)
	}
	ignorePath := filepath.Join(root, ".gitignore")
	updated, err := os.ReadFile(ignorePath)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte(nil), original...), []byte("/.orchestrator/profile.toml\r\n")...)
	if !bytes.Equal(updated, want) {
		t.Fatalf(".gitignore = %q, want %q", updated, want)
	}
	initProfileIgnoreGit(t, root, "check-ignore", "-q", "--no-index", "--", ".orchestrator/profile.toml")
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, args); code != 0 {
		t.Fatalf("second apply returned %d", code)
	}
	after, err := os.ReadFile(ignorePath)
	if err != nil || !bytes.Equal(after, updated) {
		t.Fatalf("second apply changed .gitignore: %q, error %v", after, err)
	}
}

func TestScaffoldProfileCoveringIgnoreRuleIsUnchanged(t *testing.T) {
	_, root, restore := initTestEnvironment(t)
	defer restore()
	initProfileIgnoreRepo(t, root)
	ignorePath := filepath.Join(root, ".gitignore")
	original := []byte("# keep\n.orchestrator/\n")
	if err := os.WriteFile(ignorePath, original, 0600); err != nil {
		t.Fatal(err)
	}
	var plan bytes.Buffer
	if code := Run(&plan, &bytes.Buffer{}, []string{"--plan", "--coder", "codex", "--reviewer", "none", "--scaffold-profile"}); code != 0 {
		t.Fatalf("plan returned %d", code)
	}
	if strings.Contains(plan.String(), "Add /.orchestrator/profile.toml to ") {
		t.Fatalf("plan adds a redundant rule: %s", plan.String())
	}
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, []string{"--apply", "--coder", "codex", "--reviewer", "none", "--scaffold-profile"}); code != 0 {
		t.Fatalf("apply returned %d", code)
	}
	after, err := os.ReadFile(ignorePath)
	if err != nil || !bytes.Equal(after, original) {
		t.Fatalf("covering .gitignore changed: %q, error %v", after, err)
	}
	initProfileIgnoreGit(t, root, "check-ignore", "-q", "--no-index", "--", ".orchestrator/profile.toml")
}

func TestScaffoldProfilePlanIsReadOnlyAndTrackedProfileIsPreserved(t *testing.T) {
	_, root, restore := initTestEnvironment(t)
	defer restore()
	initProfileIgnoreRepo(t, root)
	var plan bytes.Buffer
	if code := Run(&plan, &bytes.Buffer{}, []string{"--plan", "--coder", "codex", "--reviewer", "none", "--scaffold-profile"}); code != 0 {
		t.Fatalf("plan returned %d", code)
	}
	if !strings.Contains(plan.String(), "Add /.orchestrator/profile.toml to ") {
		t.Fatalf("plan omitted ignore rule: %s", plan.String())
	}
	if _, err := os.Stat(filepath.Join(root, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("plan wrote .gitignore (stat error: %v)", err)
	}
	profilePath := filepath.Join(root, ".orchestrator", "profile.toml")
	if err := os.MkdirAll(filepath.Dir(profilePath), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte("# tracked profile\n")
	if err := os.WriteFile(profilePath, original, 0600); err != nil {
		t.Fatal(err)
	}
	initProfileIgnoreGit(t, root, "add", ".orchestrator/profile.toml")
	if code := Run(&bytes.Buffer{}, &bytes.Buffer{}, []string{"--apply", "--coder", "codex", "--reviewer", "none", "--scaffold-profile"}); code != 0 {
		t.Fatalf("apply returned %d", code)
	}
	got, err := os.ReadFile(profilePath)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("tracked profile = %q, error %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("tracked profile caused .gitignore write (stat error: %v)", err)
	}
}

func TestScaffoldProfileGitignoreWriteFailureIsReported(t *testing.T) {
	_, root, restore := initTestEnvironment(t)
	defer restore()
	initProfileIgnoreRepo(t, root)
	resolvedRoot, err := resolveProjectRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	ignorePath := filepath.Join(resolvedRoot, ".gitignore")
	if err := os.WriteFile(ignorePath, []byte("# preserve\n"), 0600); err != nil {
		t.Fatal(err)
	}
	artifact, err := gitignoreArtifactPath(ignorePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(artifact+".lock", 0700); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	if code := Run(&bytes.Buffer{}, &errOut, []string{"--apply", "--coder", "codex", "--reviewer", "none", "--scaffold-profile"}); code == 0 {
		t.Fatal("apply succeeded despite .gitignore lock failure")
	}
	if !strings.Contains(errOut.String(), ".gitignore") {
		t.Fatalf("write failure was not explicit: %s", errOut.String())
	}
}

func initProfileIgnoreRepo(t *testing.T, root string) {
	t.Helper()
	initProfileIgnoreGit(t, root, "init", "-q")
}

func initProfileIgnoreGit(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}

func TestProjectRoleApplyLeavesGlobalConfigUntouched(t *testing.T) {
	home, root, restore := initTestEnvironment(t)
	defer restore()
	state := t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	otherRoot := t.TempDir()
	otherRolePath := profile.ProjectRolesPath(state, otherRoot)
	otherRoles := []byte("schema_version = 1\n\n[roles]\ncoder = \"opencode\"\n")
	if err := os.MkdirAll(filepath.Dir(otherRolePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherRolePath, otherRoles, 0o600); err != nil {
		t.Fatal(err)
	}
	globalPath := filepath.Join(home, ".orchestrator", "config.toml")
	global := []byte("schema_version = 1\n\n[roles]\ncoder = \"codex\"\nreviewer = \"agy\"\n\n[coding]\ncoder_agent = \"codex\"\n")
	if err := os.MkdirAll(filepath.Dir(globalPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(globalPath, global, 0o600); err != nil {
		t.Fatal(err)
	}
	var acknowledgement bytes.Buffer
	if code := Run(&acknowledgement, &bytes.Buffer{}, []string{"--apply", "--coder", "claude", "--reviewer", "none", "--json"}); code != 0 {
		t.Fatal("apply failed")
	}
	var ack map[string]any
	if err := json.Unmarshal(acknowledgement.Bytes(), &ack); err != nil || ack["scope"] != "project" || ack["roles_path"] != profile.ProjectRolesPath(state, root) {
		t.Fatalf("acknowledgement = %s, error = %v", acknowledgement.String(), err)
	}
	if after, err := os.ReadFile(globalPath); err != nil || !bytes.Equal(after, global) {
		t.Fatalf("global config = %q, error = %v; want original bytes", after, err)
	}
	if after, err := os.ReadFile(otherRolePath); err != nil || !bytes.Equal(after, otherRoles) {
		t.Fatalf("other project roles = %q, error = %v; want original bytes", after, err)
	}
	rolePath := profile.ProjectRolesPath(state, root)
	values, err := profile.ResolveUserConfig(state, root, globalPath)
	if err != nil {
		t.Fatal(err)
	}
	roles := values["roles"].(map[string]any)
	if roles["coder"] != "claude" || roles["reviewer"] != "none" {
		t.Fatalf("effective roles = %#v", roles)
	}
	if _, err := os.Stat(rolePath); err != nil {
		t.Fatalf("project roles file was not written: %v", err)
	}
}

func TestProjectRolePathResolvesSymlinkRoot(t *testing.T) {
	state, root := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "project-link")
	if err := os.Symlink(root, alias); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	if got, want := profile.ProjectRolesPath(state, alias), profile.ProjectRolesPath(state, root); got != want {
		t.Fatalf("symlink project roles path = %q, want %q", got, want)
	}
}

func TestProjectRoleConcurrentUpdatesKeepBothSections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roles.toml")
	if err := os.WriteFile(path, []byte("schema_version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, section := range []string{"fallback", "mechanical"} {
		section := section
		go func() {
			<-start
			errs <- updateLocked(path, func(raw []byte) ([]byte, error) {
				values, _, err := profile.DecodeTOML(raw)
				if err != nil {
					return nil, err
				}
				values[section] = map[string]any{"enabled": true}
				return encodeRoleSections(values, "fallback", "mechanical")
			})
		}()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	values, _, err := profile.DecodeTOML(raw)
	if err != nil {
		t.Fatal(err)
	}
	if values["fallback"] == nil || values["mechanical"] == nil {
		t.Fatalf("concurrent role update lost a section: %#v", values)
	}
}

func initTestEnvironment(t *testing.T) (home, root string, restore func()) {
	t.Helper()
	home, root = t.TempDir(), t.TempDir()
	state := t.TempDir()
	for _, value := range os.Environ() {
		key, _, ok := strings.Cut(value, "=")
		if ok && strings.HasPrefix(key, "PURSER_") {
			t.Setenv(key, "")
		}
	}
	t.Setenv("PURSER_STATE_DIR", state)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("APPDATA", "")
	t.Setenv("LOCALAPPDATA", "")
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	return home, root, func() {
		if err := os.Chdir(oldWD); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	}
}

func containsStringValue(values []any, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

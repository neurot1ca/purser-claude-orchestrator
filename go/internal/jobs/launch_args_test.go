package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestLaunchArgsDecodesMCPLaunchHyphenatedOptions(t *testing.T) {
	launchData := []byte(`{"name":"codex","agent":"codex","args":{"prompt":"do the work","approval-policy":"never","developer-instructions":"developer","base-instructions":"base","compact-prompt":"compact"}}`)
	var launch struct {
		Args json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(launchData, &launch); err != nil {
		t.Fatal(err)
	}
	var args LaunchArgs
	if err := json.Unmarshal(launch.Args, &args); err != nil {
		t.Fatal(err)
	}
	if args.ApprovalPolicy == nil || *args.ApprovalPolicy != "never" ||
		args.DeveloperInstructions == nil || *args.DeveloperInstructions != "developer" ||
		args.BaseInstructions == nil || *args.BaseInstructions != "base" ||
		args.CompactPrompt == nil || *args.CompactPrompt != "compact" {
		t.Fatalf("decoded launch args = %#v, want all four MCP options", args)
	}
}

func TestLaunchArgsHyphenatedOptionsTakePrecedence(t *testing.T) {
	data := []byte(`{"approval_policy":"underscored","approval-policy":"hyphenated"}`)
	var args LaunchArgs
	if err := json.Unmarshal(data, &args); err != nil {
		t.Fatal(err)
	}
	if args.ApprovalPolicy == nil || *args.ApprovalPolicy != "hyphenated" {
		t.Fatalf("approval policy = %v, want hyphenated spelling to win", args.ApprovalPolicy)
	}
}

func TestFlattenConfigPythonValues(t *testing.T) {
	got, err := FlattenConfig(OrderedObject{
		{Key: "nested", Value: OrderedObject{
			{Key: "text", Value: "quote \" slash \\ line\n雪"},
			{Key: "enabled", Value: true},
			{Key: "count", Value: json.Number("7")},
			{Key: "ratio", Value: json.Number("1.25")},
			{Key: "large_ratio", Value: json.Number("1000000.0")},
			{Key: "small_ratio", Value: json.Number("1e-5")},
			{Key: "items", Value: []any{"x", false, json.Number("2")}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`nested.text="quote \" slash \\ line\n雪"`, "nested.enabled=true", "nested.count=7", "nested.ratio=1.25", "nested.large_ratio=1000000.0", "nested.small_ratio=1e-05", `nested.items=["x", false, 2]`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestBuildCodexCommandNewAndResume(t *testing.T) {
	dev, base, approval := "dev", "base", "never"
	baseArgs := LaunchArgs{
		BinaryOverride: `"codex"`, Name: "codex", Cwd: `C:\work`, Model: "gpt-test",
		Config: OrderedObject{
			{Key: "model_reasoning_effort", Value: "high"},
			{Key: "sandbox_workspace_write", Value: OrderedObject{{Key: "writable_roots", Value: []any{`C:\Go cache`}}}},
		},
		Sandbox:    "workspace-write",
		OutputPath: `C:\temp\last.txt`, DeveloperInstructions: &dev, BaseInstructions: &base,
		ApprovalPolicy: &approval, Images: []string{`C:\temp\image.png`},
	}
	got, err := BuildCodexCommand(baseArgs)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"codex", "exec", "--json", "--skip-git-repo-check", "-m", "gpt-test",
		"-c", `model_reasoning_effort="high"`, "-c", `sandbox_workspace_write.writable_roots=["C:\\Go cache"]`,
		"-c", `developer_instructions="dev"`,
		"-c", `base_instructions="base"`, "-c", `approval_policy="never"`,
		"-s", "workspace-write", "-C", `C:\work`, "--image", `C:\temp\image.png`,
		"-o", `C:\temp\last.txt`, "-"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}

	baseArgs.Name, baseArgs.ThreadID, baseArgs.Cwd = "codex-reply", "thread-1", `C:\reply worktree`
	got, err = BuildCodexCommand(baseArgs)
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"codex", "exec", "-s", "workspace-write", "-C", `C:\reply worktree`,
		"resume", "--json", "--skip-git-repo-check", "-m", "gpt-test",
		"-c", `model_reasoning_effort="high"`, "-c", `sandbox_workspace_write.writable_roots=["C:\\Go cache"]`,
		"-c", `developer_instructions="dev"`,
		"-c", `base_instructions="base"`, "-c", `approval_policy="never"`,
		"--image", `C:\temp\image.png`, "-o", `C:\temp\last.txt`, "thread-1", "-"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestBuildCodexCommandOmitsAbsentOptionsAndKeepsPromptOffArgv(t *testing.T) {
	got, err := BuildCodexCommand(LaunchArgs{BinaryOverride: "codex", Name: "codex-reply", ThreadID: "thread"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"codex", "exec", "resume", "--json", "--skip-git-repo-check", "-o", ".", "thread", "-"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestBuildCodexResearchDisablesExternalIntegrations(t *testing.T) {
	args := LaunchArgs{BinaryOverride: `"codex"`, Name: "codex", Cwd: `C:\work`, Sandbox: "read-only", OutputPath: `C:\temp\last.txt`}
	research, err := BuildCodexCommand(args)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"features.apps=false", "features.plugins=false", "features.browser_use=false", "features.browser_use_external=false", "features.computer_use=false"}
	for _, value := range want {
		if !containsPair(research, "-c", value) {
			t.Errorf("read-only launch is missing -c %s: %#v", value, research)
		}
	}

	args.Name, args.ThreadID = "codex-reply", "plan-thread"
	reply, err := BuildCodexCommand(args)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := []string{"codex", "exec", "-s", "read-only", "-C", args.Cwd, "resume"}
	if len(reply) < len(wantPrefix) || !reflect.DeepEqual(reply[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("read-only reply argv = %#v, want prefix %#v", reply, wantPrefix)
	}

	args.Sandbox = "workspace-write"
	implementation, err := BuildCodexCommand(args)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range want {
		if containsPair(implementation, "-c", value) {
			t.Errorf("implementation launch unexpectedly has -c %s: %#v", value, implementation)
		}
	}
}

func TestBuildCodexReadOnlyMCPOverrides(t *testing.T) {
	for _, mode := range []string{"CODEX_HOME", "relative CODEX_HOME", "user home"} {
		t.Run(mode, func(t *testing.T) {
			root := scratch(t)
			userHome := filepath.Join(root, "user")
			t.Setenv("HOME", userHome)
			t.Setenv("USERPROFILE", userHome)
			codexHome := filepath.Join(root, "selected config")
			switch mode {
			case "CODEX_HOME":
				t.Setenv("CODEX_HOME", codexHome)
			case "relative CODEX_HOME":
				t.Setenv("CODEX_HOME", "selected config")
			case "user home":
				t.Setenv("CODEX_HOME", "")
				codexHome = filepath.Join(userHome, ".codex")
			}
			if err := os.MkdirAll(codexHome, 0700); err != nil {
				t.Fatal(err)
			}
			for file, data := range map[string]string{
				"config.toml":          "[mcp_servers.base]\ncommand = 'unused'\n[mcp_servers.\"dotted.server\"]\ncommand = 'unused'\n[mcp_servers.\"space server\"]\ncommand = 'unused'\n",
				"research.config.toml": "[mcp_servers.from_profile]\ncommand = 'unused'\n[mcp_servers.base]\nenabled = true\n",
			} {
				if err := os.WriteFile(filepath.Join(codexHome, file), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			args := LaunchArgs{BinaryOverride: `["codex","--profile","research"]`, Name: "codex", Cwd: root, Sandbox: "read-only"}
			for _, sandbox := range []string{"read-only", "workspace-write"} {
				args.Sandbox = sandbox
				command, err := BuildCodexCommand(args)
				if err != nil {
					t.Fatal(err)
				}
				var overrides []string
				for i := 0; i+1 < len(command); i++ {
					if command[i] == "-c" && strings.HasPrefix(command[i+1], "mcp_servers") {
						overrides = append(overrides, command[i+1])
					}
				}
				var want []string
				if sandbox == "read-only" {
					want = []string{`mcp_servers={"dotted.server"={enabled=false},"space server"={enabled=false}}`, "mcp_servers.base.enabled=false", "mcp_servers.from_profile.enabled=false"}
				}
				if !reflect.DeepEqual(overrides, want) {
					t.Fatalf("%s overrides = %#v, want %#v", sandbox, overrides, want)
				}
			}
		})
	}
}

func TestBuildCodexReadOnlyProjectMCPOverrides(t *testing.T) {
	root := scratch(t)
	codexHome := filepath.Join(root, "home")
	t.Setenv("CODEX_HOME", codexHome)
	outerRepo := filepath.Join(root, "outer")
	innerRepo := filepath.Join(outerRepo, "inner")
	parentDir := filepath.Join(innerRepo, "parent")
	midDir := filepath.Join(parentDir, "mid")
	cwd := filepath.Join(midDir, "cwd")
	for _, dir := range []string{
		codexHome,
		filepath.Join(outerRepo, ".git"),
		filepath.Join(outerRepo, ".codex"),
		filepath.Join(innerRepo, ".git"),
		filepath.Join(innerRepo, ".codex"),
		filepath.Join(parentDir, ".codex"),
		filepath.Join(midDir, ".codex"),
		filepath.Join(cwd, ".codex"),
	} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, data := range map[string]string{
		filepath.Join(codexHome, "config.toml"):            "[mcp_servers.home_base]\ncommand = 'unused'\n[profiles.research.mcp_servers.home_profile]\ncommand = 'unused'\n[profiles.other.mcp_servers.ignored_profile]\ncommand = 'unused'\n",
		filepath.Join(outerRepo, ".codex", "config.toml"):  "[mcp_servers.outer_ignored]\ncommand = 'unused'\n",
		filepath.Join(innerRepo, ".codex", "config.toml"):  "[mcp_servers.repo_root]\ncommand = 'unused'\n[profiles.research.mcp_servers.\"repo.profile\"]\ncommand = 'unused'\n",
		filepath.Join(parentDir, ".codex", "config.toml"): "[mcp_servers.parent_srv]\ncommand = 'unused'\n[mcp_servers.\"parent space\"]\ncommand = 'unused'\n",
		filepath.Join(midDir, ".codex", "config.toml"):     "=unparsable",
		filepath.Join(cwd, ".codex", "config.toml"):        "[mcp_servers.cwd_srv]\ncommand = 'unused'\n[mcp_servers.\"cwd.dotted\"]\ncommand = 'unused'\n[profiles.other.mcp_servers.cwd_ignored]\ncommand = 'unused'\n",
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	command, err := BuildCodexCommand(LaunchArgs{BinaryOverride: `["codex","--profile=research"]`, Name: "codex", Cwd: cwd, Sandbox: "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	var overrides []string
	for i := 0; i+1 < len(command); i++ {
		if command[i] == "-c" && strings.HasPrefix(command[i+1], "mcp_servers") {
			overrides = append(overrides, command[i+1])
		}
	}
	want := []string{
		`mcp_servers={"cwd.dotted"={enabled=false},"parent space"={enabled=false},"repo.profile"={enabled=false}}`,
		"mcp_servers.cwd_srv.enabled=false",
		"mcp_servers.home_base.enabled=false",
		"mcp_servers.home_profile.enabled=false",
		"mcp_servers.parent_srv.enabled=false",
		"mcp_servers.repo_root.enabled=false",
	}
	if !reflect.DeepEqual(overrides, want) {
		t.Fatalf("overrides = %#v, want %#v", overrides, want)
	}
}

func TestBuildCodexReadOnlyUnavailableConfig(t *testing.T) {
	for _, unavailable := range []string{"missing", "unreadable"} {
		t.Run(unavailable, func(t *testing.T) {
			root := scratch(t)
			t.Setenv("CODEX_HOME", root)
			if unavailable == "unreadable" {
				// A directory reliably fails os.ReadFile on every supported OS.
				if err := os.Mkdir(filepath.Join(root, "config.toml"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			command, err := BuildCodexCommand(LaunchArgs{BinaryOverride: `"codex"`, Name: "codex", Cwd: root, Sandbox: "read-only"})
			if err != nil {
				t.Fatalf("%s config failed launch: %v", unavailable, err)
			}
			for _, arg := range command {
				if strings.HasPrefix(arg, "mcp_servers") {
					t.Fatalf("%s config emitted MCP overrides: %#v", unavailable, command)
				}
			}
		})
	}
}

func containsPair(args []string, key, value string) bool {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == key && args[index+1] == value {
			return true
		}
	}
	return false
}

func TestResolveCodexPrefixWindowsLaunchers(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows launcher resolution")
	}
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	launcher := filepath.Join(binDir, "codex.cmd")
	entry := filepath.Join(binDir, "node_modules", "@openai", "codex", "bin", "codex.js")
	node := filepath.Join(root, "node.exe")
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{launcher, entry, node, filepath.Join(binDir, "codex.exe")} {
		if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+binDir)
	got, err := ResolveCodexPrefix(filepath.Join(binDir, "codex"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{node, entry}) {
		t.Fatalf(".cmd: got %#v", got)
	}
	got, err = ResolveCodexPrefix(filepath.Join(binDir, "codex.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{filepath.Join(binDir, "codex.exe")}) {
		t.Fatalf(".exe: got %#v", got)
	}
}

func TestLaunchArgsMissingBinary(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("PURSER_CODEX_BIN", "")
	if _, err := ResolveCodexPrefix(""); err == nil || err.Error() != "Codex executable was not found" {
		t.Fatalf("error = %v, want missing executable error", err)
	}
}

type launchFixture struct {
	Name     string     `json:"name"`
	Input    LaunchArgs `json:"input"`
	Expected []string   `json:"expected"`
	Error    string     `json:"error"`
}

type launchFixtureFile struct {
	Cases []launchFixture `json:"cases"`
}

func TestLaunchArgsPythonFixtures(t *testing.T) {
	path := filepath.Join("..", "..", "..", ".claude", "hooks", "orchestrator", "tests", "fixtures", "go_jobs_launch_args", "launch_args.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read Python launch argument fixtures: %v", err)
	}
	var fixture launchFixtureFile
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("Python launch argument fixture has no cases")
	}
	for _, test := range fixture.Cases {
		t.Run(test.Name, func(t *testing.T) {
			tmp := t.TempDir()
			test.Input.OutputPath = materializeLaunchPath(test.Input.OutputPath, tmp)
			got, err := BuildCodexCommand(test.Input)
			if test.Error != "" {
				if err == nil || !strings.Contains(err.Error(), test.Error) {
					t.Fatalf("error = %v, want substring %q", err, test.Error)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := make([]string, len(test.Expected))
			for i, arg := range test.Expected {
				want[i] = materializeLaunchPath(arg, tmp)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %#v, want %#v", got, want)
			}
		})
	}
}

func materializeLaunchPath(value, root string) string {
	if !strings.HasPrefix(value, "__TMP__/") {
		return value
	}
	return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(value, "__TMP__/")))
}

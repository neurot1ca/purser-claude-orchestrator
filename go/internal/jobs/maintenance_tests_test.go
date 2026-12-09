package jobs

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"purser-hook/internal/proc"
	"purser-hook/internal/testcoverage"
)

func TestMaintenanceTestDeltaGuards(t *testing.T) {
	root := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	baselineRaw, err := exec.Command("git", "-C", root, "mktree").Output()
	if err != nil {
		t.Fatalf("empty baseline tree: %v", err)
	}
	baseline := strings.TrimSpace(string(baselineRaw))
	write := func(path, body string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	identity := MaintenanceTestIdentity{JobID: "job-1", RecordedID: "job-1", RecordedBy: "host", Module: "."}
	check := func(paths ...string) error {
		t.Helper()
		return ValidateMaintenanceTestDelta(root, map[string]any{"status": "OK", "baseline_head": baseline, "changed_paths": paths}, identity)
	}
	write("pkg/example_test.go", "package pkg\nimport \"testing\"\nfunc TestExample(t *testing.T) { if 1 != 1 { t.Error(\"bad\") } }\n")
	write("pkg/production.go", "package pkg\n")
	if err := check("pkg/example_test.go"); err != nil {
		t.Fatalf("valid test delta rejected: %v", err)
	}
	if err := check("pkg/production.go"); err == nil {
		t.Fatal("production change accepted")
	}
	identity.RecordedBy = "prompt"
	if err := ValidateMaintenanceTestDelta(root, map[string]any{"status": "OK", "baseline_head": baseline, "changed_paths": []string{"pkg/example_test.go"}}, identity); err == nil {
		t.Fatal("untrusted maintenance identity accepted")
	}
	identity.RecordedBy = "host"
	identity.Module = "pkg"
	if err := check("outside/example_test.go"); err == nil {
		t.Fatal("out-of-module test accepted")
	}
	identity.Module = "."
	write("go.mod", "module \"example.test/root\" // selected module\n\ngo 1.20\n")
	write("nested/go.mod", "module example.test/nested\n\ngo 1.20\n")
	write("nested/production.go", "package nested\n")
	write("nested/nested_test.go", "package nested\nimport \"testing\"\nfunc TestNested(t *testing.T) { if 1 != 1 { t.Error(\"bad\") } }\n")
	if err := check("nested/nested_test.go"); err == nil {
		t.Fatal("nested module test accepted for parent module")
	}
	write("pkg/vacuous_test.go", "package pkg\nimport \"testing\"\nfunc TestVacuous(t *testing.T) { t.Skip(\"always\") }\n")
	if err := check("pkg/vacuous_test.go"); err == nil {
		t.Fatal("unconditional skipped test accepted")
	}
}

func TestAddedMaintenanceTestsParsesQuotedModuleWithTrailingComment(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module \"example.test/quoted\" // selected module\n\ngo 1.20\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "production.go"), []byte("package pkg\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "added_test.go"), []byte("package pkg\nimport \"testing\"\nfunc TestAdded(t *testing.T) { if 1 != 1 { t.Error(\"bad\") } }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := addedMaintenanceTests(root, ".", "go", map[string]any{"changed_paths": []string{"pkg/added_test.go"}})
	if err != nil || strings.Join(got, ",") != "example.test/quoted/pkg/TestAdded" {
		t.Fatalf("tests=%v err=%v", got, err)
	}
}

func TestPythonMaintenanceDeltaGuards(t *testing.T) {
	python := hostPythonWithCoverage()
	if python == "" {
		t.Skip("Python interpreter unavailable for AST validation")
	}
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		out, err := proc.Hide(exec.Command("git", append([]string{"-C", root}, args...)...)).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "user.name", "fixture")
	run("config", "user.email", "fixture@example.invalid")
	write := func(path, body string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	testBody := "def test_existing():\n    assert True\n"
	write("backend/pyproject.toml", "[project]\nname='backend'\n")
	write("backend/tests/test_existing.py", testBody)
	write("backend/test_root.py", testBody)
	write("backend/nested/pyproject.toml", "[project]\nname='nested'\n")
	write("backend/nested/tests/test_nested.py", "def test_nested(): assert True\n")
	run("add", "-A")
	run("commit", "-qm", "baseline")
	baseline := run("rev-parse", "HEAD")
	id := MaintenanceTestIdentity{JobID: "job", RecordedID: "job", RecordedBy: "host", Module: "backend", Ecosystem: "python", Interpreter: python}
	check := func(path string) error {
		t.Helper()
		return ValidateMaintenanceTestDelta(root, map[string]any{"status": "OK", "baseline_head": baseline, "changed_paths": []string{path}}, id)
	}
	write("backend/tests/test_new.py", "def test_new():\n    assert 1 == 1\n")
	if err := check("backend/tests/test_new.py"); err != nil {
		t.Fatalf("valid Python test rejected: %v", err)
	}
	write("backend/new_directory/test_new.py", "def test_new():\n    assert 1 == 1\n")
	if err := check("backend/new_directory/test_new.py"); err != nil {
		t.Fatalf("root baseline test did not allow a descendant directory: %v", err)
	}
	write("backend/tests/test_no_outcome.py", "def test_new():\n    value = 1\n")
	if err := check("backend/tests/test_no_outcome.py"); err == nil {
		t.Fatal("test without outcome check accepted")
	}
	write("backend/tests/conftest.py", "")
	if err := check("backend/tests/conftest.py"); err == nil {
		t.Fatal("conftest accepted")
	}
	write("outside/tests/test_new.py", "def test_new(): assert True\n")
	if err := check("outside/tests/test_new.py"); err == nil {
		t.Fatal("outside project test accepted")
	}
	write("backend/nested/tests/test_new.py", "def test_new(): assert True\n")
	if err := check("backend/nested/tests/test_new.py"); err == nil {
		t.Fatal("nested project test accepted")
	}
	write("backend/tests/test_existing.py", "def test_existing():\n    assert False\n")
	if err := check("backend/tests/test_existing.py"); err == nil {
		t.Fatal("existing test edit accepted")
	}
}

func TestJavaScriptMaintenanceDeltaRejectsManifestAndSnapshot(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		out, err := proc.Hide(exec.Command("git", append([]string{"-C", root}, args...)...)).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "user.name", "fixture")
	run("config", "user.email", "fixture@example.invalid")
	for path, body := range map[string]string{"pkg/package.json": "{}", "pkg/app.js": "exports.value=1;", "pkg/app.test.js": "test('old',()=>expect(1).toBe(1));"} {
		write(t, filepath.Join(root, path), body)
	}
	run("add", "-A")
	run("commit", "-qm", "baseline")
	baseline := run("rev-parse", "HEAD")
	id := MaintenanceTestIdentity{JobID: "job", RecordedID: "job", RecordedBy: "host", Module: "pkg", Ecosystem: "javascript", JavaScript: &testcoverage.JavaScriptConfig{PackageRoot: "pkg"}}
	check := func(path string) error {
		t.Helper()
		return ValidateMaintenanceTestDelta(root, map[string]any{"status": "OK", "baseline_head": baseline, "changed_paths": []string{path}}, id)
	}
	write(t, filepath.Join(root, "pkg", "package.json"), `{"scripts":{"test":"changed"}}`)
	if err := check("pkg/package.json"); err == nil {
		t.Fatal("package.json delta accepted")
	}
	write(t, filepath.Join(root, "pkg", "view.test.js.snap"), "snapshot")
	if err := check("pkg/view.test.js.snap"); err == nil {
		t.Fatal("snapshot delta accepted")
	}
}

func TestRustMaintenanceDeltaAllowsOnlyNewPackageIntegrationTests(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		out, err := proc.Hide(exec.Command("git", append([]string{"-C", root}, args...)...)).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "user.name", "fixture")
	run("config", "user.email", "fixture@example.invalid")
	write(t, filepath.Join(root, "Cargo.toml"), "[package]\nname='fixture'\nversion='0.1.0'\n")
	write(t, filepath.Join(root, "Cargo.lock"), "version = 3\n")
	write(t, filepath.Join(root, "src", "lib.rs"), "pub fn value() -> i32 { 1 }\n")
	write(t, filepath.Join(root, "tests", "old.rs"), "#[test]\nfn old() { assert_eq!(1, 1); }\n")
	run("add", "-A")
	run("commit", "-qm", "baseline")
	baseline := run("rev-parse", "HEAD")
	id := MaintenanceTestIdentity{JobID: "job", RecordedID: "job", RecordedBy: "host", Ecosystem: "rust", Rust: &testcoverage.RustConfig{Crate: "fixture"}}
	check := func(path string) error {
		t.Helper()
		return ValidateMaintenanceTestDelta(root, map[string]any{"status": "OK", "baseline_head": baseline, "changed_paths": []string{path}}, id)
	}
	write(t, filepath.Join(root, "tests", "new.rs"), "#[test]\nfn new_test() { assert_eq!(1, 1); }\n")
	if err := check("tests/new.rs"); err != nil {
		t.Fatalf("valid Rust integration test rejected: %v", err)
	}
	for _, path := range []string{"src/lib.rs", "tests/old.rs", "tests/nested/new.rs", "Cargo.toml", "Cargo.lock", "outside/tests/new.rs"} {
		if err := check(path); err == nil {
			t.Errorf("unsafe Rust changed path %q accepted", path)
		}
	}
}

func TestRustMaintenanceDeltaSubdirectoryScope(t *testing.T) {
	root := jobsScratchDir(t, "rust-delta-")
	git(t, root, "init", "-q")
	write(t, filepath.Join(root, "rustpkg", "Cargo.toml"), "[package]\nname='fixture'\nversion='0.1.0'\n")
	git(t, root, "add", "-A")
	data, err := proc.Hide(exec.Command("git", "-C", root, "write-tree")).Output()
	if err != nil {
		t.Fatal(err)
	}
	baseline := strings.TrimSpace(string(data))
	write(t, filepath.Join(root, "rustpkg", "tests", "added.rs"), "#[test] fn added() { assert!(true); }\n")
	id := MaintenanceTestIdentity{JobID: "job", RecordedID: "job", RecordedBy: "host", Module: "rustpkg", Ecosystem: "rust", Rust: &testcoverage.RustConfig{Crate: "fixture"}}
	for _, path := range []string{"rustpkg/tests/added.rs", "x.rs", "outside/tests/added.rs"} {
		err := ValidateMaintenanceTestDelta(root, map[string]any{"status": "OK", "baseline_head": baseline, "changed_paths": []string{path}}, id)
		if (err == nil) != (path == "rustpkg/tests/added.rs") {
			t.Errorf("path=%q err=%v", path, err)
		}
	}
}

func TestMaintenanceTestPathRecognition(t *testing.T) {
	for _, path := range []string{"x_test.go", "test_a.py", "a_test.py", "a.test.ts", "a.spec.js", "testdata/fixture.json"} {
		if !maintenanceTestPath(path) {
			t.Errorf("test path not recognized: %s", path)
		}
	}
	for _, path := range []string{"main.go", "config.json", "package.json", "a.testdata.js"} {
		if maintenanceTestPath(path) {
			t.Errorf("non-test path recognized: %s", path)
		}
	}
}

func TestMaintenanceModeUsesGitFilemode(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		out, err := proc.Hide(exec.Command("git", append([]string{"-C", root}, args...)...)).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	path := filepath.Join(root, "mode_test.go")
	if err := os.WriteFile(path, []byte("package example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", "mode_test.go")
	run("update-index", "--chmod=+x", "mode_test.go")
	baseline := run("write-tree")
	run("config", "core.filemode", "false")
	if err := checkMaintenanceMode(root, baseline, "mode_test.go"); err != nil {
		t.Fatalf("Git reports no mode change with core.filemode=false: %v", err)
	}
	t.Run("executable mode change", func(t *testing.T) {
		run("update-index", "--chmod=-x", "mode_test.go")
		baseline := run("write-tree")
		if err := os.Chmod(path, 0755); err != nil {
			t.Skipf("cannot set executable filesystem mode: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&0111 == 0 {
			t.Skip("filesystem cannot express an executable mode")
		}
		run("config", "core.filemode", "true")
		if err := checkMaintenanceMode(root, baseline, "mode_test.go"); err == nil {
			t.Fatal("Git executable mode change was accepted")
		}
	})
}

func TestMaintenanceTestHistoryAndExecutedIdentityCount(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	path := filepath.Join(root, "pkg_test.go")
	old := "package pkg\nimport \"testing\"\nfunc TestStable(t *testing.T) { t.Error(\"a\"); t.Fatal(\"b\") }\n"
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", "pkg_test.go")
	run("-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")
	base := strings.TrimSpace(run("rev-parse", "HEAD"))
	current := "package pkg\nimport \"testing\"\nfunc TestStable(t *testing.T) { t.Error(\"a\") }\n"
	if err := os.WriteFile(path, []byte(current), 0600); err != nil {
		t.Fatal(err)
	}
	if err := compareMaintenanceGoTests(root, base, "pkg_test.go", path); err == nil {
		t.Fatal("weakened prior test accepted")
	}
	if got := CountExecutedMaintenanceTests([]string{"TestA", "TestB", "TestA"}, []string{"TestA", "TestA", "TestB/case1", "unknown"}); got != 1 {
		t.Fatalf("executed identities=%d want 1", got)
	}
}

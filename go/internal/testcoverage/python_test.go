package testcoverage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPythonDiscoveryUsesTrackedTestsAndNearestProject(t *testing.T) {
	root := t.TempDir()
	if err := exec.Command("git", "init", root).Run(); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"src/app.py":               "def value(): return 1\n",
		"tests/test_app.py":        "def test_value(): assert True\n",
		"nested/pyproject.toml":    "[project]\nname='nested'\n",
		"nested/pkg.py":            "def value(): return 2\n",
		"nested/tests/test_pkg.py": "def test_pkg(): assert True\n",
		"ignored/test_ignored.py":  "def test_ignored(): assert True\n",
	} {
		writePythonFile(t, root, name, body)
	}
	if err := exec.Command("git", "-C", root, "add", "src/app.py", "tests/test_app.py", "nested").Run(); err != nil {
		t.Fatal(err)
	}
	projects, err := discoverPythonProjects(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 2 || projects[0].root != "." || projects[1].root != "nested" {
		t.Fatalf("projects = %#v", projects)
	}
	if strings.Join(projects[0].tests, ",") != "tests/test_app.py" || strings.Join(projects[1].tests, ",") != "nested/tests/test_pkg.py" {
		t.Fatalf("test ownership = %#v", projects)
	}
}

func TestMeasureProjectSelectionAndTrust(t *testing.T) {
	for _, tc := range []struct {
		name            string
		python, trusted bool
		status          string
	}{
		{name: "untrusted Go only at target", status: "target_reached"},
		{name: "untrusted Python project", python: true, status: "unknown"},
		{name: "both at target", python: true, trusted: true, status: "target_reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.trusted {
				pythonWithCoverage(t)
			}
			root := t.TempDir()
			files := map[string]string{
				"go.mod":      "module selectionfixture\n\ngo 1.23\n",
				"app.go":      "package fixture\nfunc Value() int { return 1 }\n",
				"app_test.go": "package fixture\nimport \"testing\"\nfunc TestValue(t *testing.T) { if Value() != 1 { t.Fatal(\"bad\") } }\n",
			}
			if tc.python {
				files["python/pytest.ini"] = "[pytest]\n"
				files["python/app.py"] = "def value(): return 1\n"
				files["python/test_app.py"] = "from app import value\ndef test_value(): assert value() == 1\n"
			}
			writePythonProject(t, root, files)
			got := MeasureProject(context.Background(), root, root, tc.trusted, 3*time.Minute, 90)
			if got.Status != tc.status {
				t.Fatalf("selection=%+v", got)
			}
			trustReason := strings.Contains(got.Reason, "Python measurement needs the project to be trusted")
			if trustReason != (tc.python && !tc.trusted) {
				t.Fatalf("unexpected trust reason: %+v", got)
			}
			if !tc.python && got.Ecosystem != "go" {
				t.Fatalf("Go-only evidence changed ecosystem: %+v", got)
			}
		})
	}
}

func TestPythonCoverageGainAndStrictJSON(t *testing.T) {
	coverage := func(lines ...int) []byte {
		var encoded []string
		for _, line := range lines {
			encoded = append(encoded, fmt.Sprint(line))
		}
		return []byte(fmt.Sprintf(`{"files":{"app.py":{"executed_lines":%s,"missing_lines":[]}}}`, "["+strings.Join(encoded, ",")+"]"))
	}
	if gain, err := AttributedPythonGain(coverage(1), coverage(1, 2), coverage(1, 2)); err != nil || gain != 1 {
		t.Fatalf("gain=%d err=%v", gain, err)
	}
	if _, _, _, err := parsePythonJSON([]byte(`{"files":{"../outside.py":{"executed_lines":[1],"missing_lines":[]}}}`), ".", []string{"app.py"}); err == nil {
		t.Fatal(err)
	}
	if _, _, _, err := parsePythonJSON([]byte(`{"files":{"app.py":{"executed_lines":[1],"missing_lines":[1]}}}`), ".", nil); err == nil {
		t.Fatal("conflicting coverage line accepted")
	}
}

func TestPythonJUnitPathsAndBoundaries(t *testing.T) {
	root := t.TempDir()
	p := pythonProject{root: "nested", nested: []string{"nested/child"}}
	for _, file := range []string{"tests/test_x.py", filepath.Join(root, "nested", "tests", "test_x.py")} {
		data := []byte(fmt.Sprintf(`<testsuites><testsuite><testcase file="%s" classname="TestX" name="test_ok"/><testcase file="%s" classname="TestX" name="test_skip"><skipped/></testcase><testcase file="%s" classname="TestX" name="test_bad"><failure/></testcase></testsuite></testsuites>`, file, file, file))
		passed, failed, skipped, err := parseJUnitDetails(data, root, p, []string{"nested/tests/test_x.py"})
		if err != nil || strings.Join(passed, ",") != "tests/test_x.py/TestX/test_ok" || failed != "tests/test_x.py/TestX/test_bad" || skipped != "tests/test_x.py/TestX/test_skip" {
			t.Fatalf("passed=%v failed=%q skipped=%q err=%v", passed, failed, skipped, err)
		}
	}
	for _, file := range []string{"child/tests/test_other.py", "../outside.py", "tests/test_other.py"} {
		data := []byte(fmt.Sprintf(`<testsuites><testsuite><testcase file="%s" name="test_other"/></testsuite></testsuites>`, file))
		if _, _, _, err := parseJUnitDetails(data, root, p, []string{"nested/tests/test_x.py"}); err == nil {
			t.Fatalf("accepted outside case %s", file)
		}
	}
}

func TestPythonJUnitProjectNameIsNotStrippedFromProjectRelativePath(t *testing.T) {
	root := t.TempDir()
	p := pythonProject{root: "backend"}
	data := []byte(`<testsuites><testsuite><testcase file="backend/tests/test_x.py" classname="test_x" name="test_ok"/></testsuite></testsuites>`)
	passed, failed, skipped, err := parseJUnitDetails(data, root, p, []string{"backend/backend/tests/test_x.py"})
	if err != nil || failed != "" || skipped != "" || len(passed) != 1 || passed[0] != "backend/tests/test_x.py/test_x/test_ok" {
		t.Fatalf("passed=%v failed=%q skipped=%q err=%v", passed, failed, skipped, err)
	}
}

func TestPythonJSONRequiresExactProductionFiles(t *testing.T) {
	data := []byte(`{"files":{"app.py":{"executed_lines":[1],"missing_lines":[]}}}`)
	for _, expected := range [][]string{{"app.py", "missing.py"}, {"other.py"}} {
		if _, _, _, err := parsePythonJSON(data, ".", expected); err == nil {
			t.Fatalf("accepted file mismatch: %v", expected)
		}
	}
	data, err := os.ReadFile(filepath.Join("testdata", "python.json"))
	if err != nil {
		t.Fatal(err)
	}
	if c, _, _, err := parsePythonJSON(data, "", nil); err != nil || c != (Counts{Covered: 3, Executable: 4}) {
		t.Fatalf("fixture counts=%+v err=%v", c, err)
	}
}

func TestMeasurePythonRealNestedWorktree(t *testing.T) {
	python := pythonWithCoverage(t)
	worktree := filepath.Join(t.TempDir(), "worktree with spaces")
	repository := filepath.Join(t.TempDir(), "main checkout")
	writePythonProject(t, worktree, map[string]string{
		"pytest.ini":                             "[pytest]\n",
		"app.py":                                 "def value(): return 1\n",
		"tests/test_parent.py":                   "from app import value\ndef test_parent(): assert value()==1\n",
		"nested/pyproject.toml":                  "[project]\nname='fixture'\n",
		"nested/src/coveragefixture/__init__.py": "",
		"nested/src/coveragefixture/types.py":    "def choose(value):\n    if value:\n        return 1\n    return 0\n",
		"nested/src/coveragefixture/unused.py":   "def never_imported():\n    return 10\n",
		"nested/tests/test_core.py":              "from coveragefixture.types import choose\ndef test_choose(): assert choose(True)==1\n",
		"nested/child/pytest.ini":                "[pytest]\n",
		"nested/child/appchild.py":               "value=1\n",
		"nested/child/tests/test_child.py":       "def test_child(): assert False, 'nested project must not be collected'\n",
	})
	venv := filepath.Join(repository, "nested", ".venv")
	cmd := exec.Command(python, "-m", "venv", "--without-pip", "--system-site-packages", venv)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create repository venv: %v %s", err, out)
	}
	other := t.TempDir()
	writePythonFile(t, other, "coveragefixture/__init__.py", "")
	writePythonFile(t, other, "coveragefixture/types.py", "def choose(value): return 99\n")
	t.Setenv("PYTHONPATH", other)
	t.Setenv("PYTEST_ADDOPTS", "--invalid-host-option")
	t.Setenv("COVERAGE_RCFILE", filepath.Join(other, "does-not-exist"))
	t.Setenv("COVERAGE_PROCESS_START", filepath.Join(other, "does-not-exist"))
	initial := gitStatus(t, worktree)
	parent := MeasurePythonProject(context.Background(), worktree, repository, 2*time.Minute, 0)
	if parent.Status != "measured" || parent.Scope != "." {
		t.Fatalf("parent collected nested projects: %+v", parent)
	}
	before := MeasurePythonProject(context.Background(), worktree, repository, 2*time.Minute, 99)
	if before.Status != "measured" || before.Scope != "nested" {
		t.Fatalf("nested baseline: %+v", before)
	}
	expectedPython := filepath.Join(venv, "bin", "python")
	if runtime.GOOS == "windows" {
		expectedPython = filepath.Join(venv, "Scripts", "python.exe")
	}
	if before.Python.Interpreter != expectedPython {
		t.Fatalf("selected %q, want repository venv %q", before.Python.Interpreter, expectedPython)
	}
	if before.Counts.Executable != 6 {
		t.Fatalf("unimported production denominator: %+v", before.Counts)
	}
	if gitStatus(t, worktree) != initial {
		t.Fatal("baseline changed worktree")
	}
	record, err := json.Marshal(before.Python)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err = json.Unmarshal(record, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 4 {
		t.Fatalf("unbounded durable config: %s", record)
	}
	writePythonFile(t, worktree, "nested/tests/test_new.py", "from coveragefixture.types import choose\ndef test_new(): assert choose(False)==0\n")
	unchanged := gitStatus(t, worktree)
	after := MeasurePythonProjectAt(context.Background(), worktree, before, time.Minute)
	if !Compatible(before, after) || after.Counts.Covered <= before.Counts.Covered || len(after.Tests) != 2 {
		t.Fatalf("after-run missed untracked test: %+v", after)
	}
	first, _, err := MeasurePythonTests(context.Background(), worktree, before, []string{"nested/tests/test_new.py"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	second, passed, err := MeasurePythonTests(context.Background(), worktree, before, []string{"nested/tests/test_new.py"}, time.Minute)
	if err != nil || len(passed) != 1 {
		t.Fatalf("identities=%v err=%v", passed, err)
	}
	if gain, err := AttributedPythonGain([]byte(before.Raw), first, second); err != nil || gain != 1 {
		t.Fatalf("gain=%d err=%v", gain, err)
	}
	if gitStatus(t, worktree) != unchanged {
		t.Fatal("after/targeted runs changed worktree")
	}
}

func TestMeasurePythonRejectsMixedPassSkipTarget(t *testing.T) {
	pythonWithCoverage(t)
	root := filepath.Join(t.TempDir(), "skip fixture")
	writePythonProject(t, root, map[string]string{"pyproject.toml": "[project]\nname='fixture'\n", "app.py": "def value(): return 1\n", "tests/test_ok.py": "from app import value\ndef test_value(): assert value() == 1\n"})
	before := MeasurePythonProject(context.Background(), root, root, time.Minute, 0)
	if before.Status != "measured" {
		t.Fatalf("baseline=%+v", before)
	}
	writePythonFile(t, root, "tests/test_skip.py", "import pytest\ndef test_pass(): assert 1 == 1\ndef test_skip(): pytest.skip('skip only')\n")
	if err := exec.Command("git", "-C", root, "add", "tests/test_skip.py").Run(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := MeasurePythonTests(context.Background(), root, before, []string{"tests/test_skip.py"}, time.Minute); err == nil || !strings.Contains(err.Error(), "test_skip") {
		t.Fatalf("skipped target error=%v", err)
	}
}

func TestMeasurePythonRejectsEditablePathOutsideWorktree(t *testing.T) {
	pythonWithCoverage(t)
	root := filepath.Join(t.TempDir(), "worktree")
	writePythonProject(t, root, map[string]string{
		"pyproject.toml":              "[project]\nname='fixture'\n",
		"src/coveragefixture/core.py": "def value(): return 1\n",
		"tests/test_core.py":          "from coveragefixture.core import value\ndef test_value(): assert value() == 1\n",
	})
	other := filepath.Join(t.TempDir(), "editable checkout")
	writePythonFile(t, other, "coveragefixture/__init__.py", "")
	writePythonFile(t, other, "coveragefixture/core.py", "def value(): return 99\n")
	t.Setenv("PYTHONPATH", other)
	got := MeasurePythonProject(context.Background(), root, root, time.Minute, 0)
	if got.Status != unknown || !strings.Contains(got.Reason, "resolved outside worktree") {
		t.Fatalf("external checkout was measured: %+v", got)
	}
}

func TestValidatePythonTestsRecognizesChecksAndSkipAPIs(t *testing.T) {
	python := pythonWithCoverage(t)
	root := t.TempDir()
	cases := []struct {
		name, body string
		valid      bool
	}{
		{"method helper and production skip", "class TestReader:\n def helper(self, value):\n  import pytest\n  with pytest.raises(ValueError): int(value)\n async def test_read(self):\n  reader.skip()\n  self.helper('bad')\n", true},
		{"BOM and imported outcome", "\ufefffrom pytest import raises as expect\ndef helper():\n with expect(ValueError): int('bad')\ndef test_value(): helper()\n", true},
		{"constant helper", "def helper(): assert True\ndef test_value(): helper()\n", false},
		{"pytest mark", "import pytest as p\n@p.mark.xfail\ndef test_value(): assert value == 1\n", false},
		{"unittest alias", "from unittest import skipIf as disabled\n@disabled(True, 'reason')\ndef test_value(): assert value == 1\n", false},
		{"self skip", "class TestValue:\n def test_value(self):\n  self.skipTest('reason')\n  self.assertEqual(value, 1)\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(root, "test_added.py")
			if err := os.WriteFile(file, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			err := ValidatePythonTests(context.Background(), python, []string{file})
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
		})
	}
}

func TestPythonSelectionToolFallbackAndTarget(t *testing.T) {
	root := t.TempDir()
	writePythonProject(t, root, map[string]string{
		"a/pytest.ini": "[pytest]\n", "a/app.py": "value=1\n", "a/test_app.py": "def test_value(): assert value\n",
		"b/pytest.ini": "[pytest]\n", "b/app.py": "value=1\n", "b/test_app.py": "def test_value(): assert value\n",
	})
	executable := filepath.Join("bin", "python")
	if runtime.GOOS == "windows" {
		executable = filepath.Join("Scripts", "python.exe")
	}
	for _, project := range []string{"a", "b"} {
		writePythonFile(t, root, filepath.Join(project, ".venv", executable), "stub")
	}
	probe := func(_ context.Context, path string) (string, bool, bool, bool, bool, error) {
		return "3", strings.Contains(path, filepath.Join("b", ".venv")), true, false, false, nil
	}
	measure := func(_ context.Context, p pythonProject, cfg PythonConfig, _ string, _ time.Duration) Evidence {
		return Evidence{Ecosystem: "python", Scope: p.root, Status: "measured", Counts: Counts{Covered: 1, Executable: 2}, Python: &cfg}
	}
	got := measurePythonProject(context.Background(), root, root, time.Minute, 90, probe, measure)
	if got.Status != "measured" || got.Scope != "b" || !strings.Contains(strings.Join(got.NotMeasured, ";"), "pytest is unavailable") {
		t.Fatalf("fallback=%+v", got)
	}
	goodProbe := func(context.Context, string) (string, bool, bool, bool, bool, error) {
		return "3", true, true, false, false, nil
	}
	got = measurePythonProject(context.Background(), root, root, time.Minute, 50, goodProbe, measure)
	if got.Status != "target_reached" {
		t.Fatalf("target=%+v", got)
	}
}

func pythonWithCoverage(t *testing.T) string {
	t.Helper()
	var probeErrors []string
	missingTools := false
	for _, name := range []string{"python3", "python"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if dir == "" {
				continue
			}
			path := filepath.Join(dir, name)
			if !fileUsable(path) {
				continue
			}
			_, pytest, coverage, _, _, err := probePython(context.Background(), path)
			if err != nil {
				probeErrors = append(probeErrors, path+": "+err.Error())
				continue
			}
			if pytest && coverage {
				return path
			}
			missingTools = true
		}
	}
	if !missingTools && len(probeErrors) > 0 {
		t.Fatalf("Python tool probe failed: %s", strings.Join(probeErrors, "; "))
	}
	t.Skip("real pytest/coverage unavailable: no local Python has both pytest and coverage.py")
	return ""
}

func writePythonProject(t *testing.T, root string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		writePythonFile(t, root, name, content)
	}
	if err := exec.Command("git", "init", root).Run(); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("git", "-C", root, "add", ".").Run(); err != nil {
		t.Fatal(err)
	}
}

func writePythonFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func gitStatus(t *testing.T, root string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "status", "--porcelain", "--ignored", "--untracked-files=all").Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

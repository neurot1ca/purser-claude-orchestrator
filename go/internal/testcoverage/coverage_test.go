package testcoverage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMeasureProjectRequiresEveryPresentEcosystemToReachTarget(t *testing.T) {
	for _, tc := range []struct {
		name, goStatus, pythonStatus, jsStatus, rustStatus, want string
		goPresent, rustPresent                                   bool
	}{
		{"Python unknown", "target_reached", "unknown", "target_reached", "target_reached", "unknown", true, true},
		{"Go unknown", "unknown", "target_reached", "target_reached", "target_reached", "unknown", true, true},
		{"Rust unknown", "target_reached", "target_reached", "target_reached", "unknown", "unknown", true, true},
		{"all reached", "target_reached", "target_reached", "target_reached", "target_reached", "target_reached", true, true},
		{"Go absent", "unknown", "target_reached", "target_reached", "target_reached", "target_reached", false, true},
		{"Rust below target", "target_reached", "target_reached", "target_reached", "measured", "measured", true, true},
		{"no Rust package", "target_reached", "target_reached", "target_reached", "unknown", "target_reached", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := jsScratch(t)
			if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			writePythonProject(t, root, map[string]string{
				"python/pytest.ini": "[pytest]\n", "python/app.py": "value=1\n", "python/test_app.py": "def test_value(): assert True\n",
				"js/package.json": "{}", "js/app.js": "exports.value=1;", "js/app.test.js": "test('value',()=>{});",
			})
			if tc.rustPresent {
				writePythonProject(t, root, map[string]string{"rust/Cargo.toml": "[package]\nname='test-crate'\nversion='0.1.0'\n"})
				if out, err := exec.Command("git", "-C", root, "add", "-A").CombinedOutput(); err != nil {
					t.Fatalf("git add: %v %s", err, out)
				}
			}
			var calls []string
			measure := func(ecosystem, status string) Evidence {
				calls = append(calls, ecosystem)
				return Evidence{Ecosystem: ecosystem, Status: status, Reason: ecosystem + " " + status, NotMeasured: []string{ecosystem + " detail"}}
			}
			got := measureProject(context.Background(), root, root, true, time.Minute, 90,
				func(context.Context, string, time.Duration, float64) (Evidence, bool) {
					return measure("go", tc.goStatus), tc.goPresent
				},
				func(context.Context, string, string, time.Duration, float64) Evidence {
					return measure("python", tc.pythonStatus)
				},
				func(context.Context, string, string, time.Duration, float64) Evidence {
					return measure("javascript", tc.jsStatus)
				},
				func(context.Context, string, string, time.Duration, float64) Evidence {
					return measure("rust", tc.rustStatus)
				})
			wantCalls := "go,python,javascript"
			if tc.rustPresent {
				wantCalls += ",rust"
			}
			wantEcosystem := "javascript"
			if tc.rustPresent {
				wantEcosystem = "rust"
			}
			if got.Status != tc.want || got.Ecosystem != wantEcosystem || strings.Join(calls, ",") != wantCalls {
				t.Fatalf("selection=%+v calls=%v; want %s %s", got, calls, wantEcosystem, tc.want)
			}
			if tc.want == "unknown" {
				reasons := strings.Join(got.NotMeasured, "; ")
				for _, want := range []string{"go " + tc.goStatus, "python " + tc.pythonStatus, "javascript " + tc.jsStatus, "rust " + tc.rustStatus, "go detail", "python detail", "javascript detail", "rust detail"} {
					if !strings.Contains(reasons, want) {
						t.Errorf("NotMeasured=%v omits %q", got.NotMeasured, want)
					}
				}
			}
		})
	}
}

func TestMeasureProjectRequiresTrustForRust(t *testing.T) {
	root := jsScratch(t)
	jsGit(t, root, "init", "-q")
	writePythonProject(t, root, map[string]string{"Cargo.toml": "[package]\nname='trusted-fixture'\nversion='0.1.0'\n"})
	jsGit(t, root, "add", "-A")
	trustCalls := 0
	got := measureProject(context.Background(), root, root, false, time.Minute, 90,
		func(context.Context, string, time.Duration, float64) (Evidence, bool) {
			return Unknown("go", "", GoFlags), false
		},
		func(context.Context, string, string, time.Duration, float64) Evidence {
			t.Fatal("Python measurement ran without a candidate")
			return Evidence{}
		},
		func(context.Context, string, string, time.Duration, float64) Evidence {
			t.Fatal("JavaScript measurement ran without a candidate")
			return Evidence{}
		},
		func(context.Context, string, string, time.Duration, float64) Evidence {
			trustCalls++
			return Evidence{Ecosystem: "rust", Status: "measured"}
		})
	if got.Ecosystem != "rust" || got.Status != "unknown" || !strings.Contains(got.Reason, "Rust measurement needs the project to be trusted") || trustCalls != 0 {
		t.Fatalf("untrusted Rust selection=%+v Rust measurement calls=%d", got, trustCalls)
	}
}

func TestRustSelectionNotMeasuredContainsOnlyOtherCandidateReasons(t *testing.T) {
	root := jsScratch(t)
	writePythonProject(t, root, map[string]string{
		"rustpkg/Cargo.toml": "[package]\nname='fixture'\nversion='0.1.0'\n",
		"rustpkg/src/lib.rs": "pub fn value() -> i32 { 1 }\n",
	})
	got := measureProject(context.Background(), root, root, true, time.Minute, 90,
		measureGoModule, MeasurePythonProject, MeasureJavaScriptPackage,
		func(context.Context, string, string, time.Duration, float64) Evidence {
			return Evidence{Ecosystem: "rust", Scope: "rustpkg", Status: "measured"}
		})
	if got.Status != "measured" || strings.Join(got.NotMeasured, ",") != "Go: no Go modules found" {
		t.Fatalf("Rust selection=%+v", got)
	}
}

func TestGoCoverDeduplicatesOverlappingBlockSpans(t *testing.T) {
	data := []byte("mode: set\npkg/a.go:1.1,3.2 2 1\npkg/a.go:2.1,4.2 1 0\n")
	got, err := ParseGoCover(data, ".")
	if err != nil {
		t.Fatal(err)
	}
	if got != (Counts{Covered: 3, Executable: 4}) {
		t.Fatalf("counts = %+v", got)
	}
}

func TestCoverageFixtureParsersNormalizeCounts(t *testing.T) {
	// The Go fixture is actual go test -coverprofile output: three covered
	// span lines (4-6) and one missing line (7), despite 2/3 statement coverage.
	for name, parse := range map[string]func([]byte) (Counts, error){
		"go.coverprofile": func(data []byte) (Counts, error) { return ParseGoCover(data, ".") },
		"javascript.lcov": ParseLCOV,
	} {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := parse(data)
		if err != nil || got != (Counts{Covered: 3, Executable: 4}) {
			t.Fatalf("%s counts=%+v error=%v", name, got, err)
		}
	}
}

func TestGoCoverRejectsMalformedColumn(t *testing.T) {
	if _, err := ParseGoCover([]byte("mode: set\npkg/a.go:1.bad,2.2 1 1\n"), "."); err == nil {
		t.Fatal("malformed coverprofile column accepted")
	}
}

func TestLCOVRejectsTruncatedTotals(t *testing.T) {
	for _, totals := range []string{"LF:2\nLH:1\n", "LF:1\nLH:2\n"} {
		if _, err := ParseLCOV([]byte("SF:a.js\nDA:1,1\n" + totals + "end_of_record\n")); err == nil {
			t.Fatal("DA records disagreeing with LF/LH accepted")
		}
	}
}

func TestLCOVAcceptsBranchTotals(t *testing.T) {
	data := []byte("TN:\nSF:a.js\nDA:1,1\nLF:1\nLH:1\nBRF:2\nBRH:1\nend_of_record\n")
	got, err := ParseLCOV(data)
	if err != nil || got != (Counts{Covered: 1, Executable: 1}) {
		t.Fatalf("counts=%+v error=%v", got, err)
	}
}

func TestAttributedJavaScriptGainUsesRepeatedLCOVLines(t *testing.T) {
	before := []byte("SF:pkg/a.js\nDA:1,1\nLF:1\nLH:1\nend_of_record\n")
	first := []byte("SF:pkg/a.js\nDA:1,1\nDA:2,1\nLF:2\nLH:2\nend_of_record\n")
	second := []byte("SF:pkg/a.js\nDA:1,1\nDA:2,1\nLF:2\nLH:2\nend_of_record\n")
	got, err := AttributedJavaScriptGain(before, first, second)
	if err != nil || got != 1 {
		t.Fatalf("gain=%d err=%v", got, err)
	}
}

func TestDiscoverJavaScriptPackagesUsesTrackedFilesAndNearestPackage(t *testing.T) {
	root := jsScratch(t)
	if err := os.MkdirAll(filepath.Join(root, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "nested", "src"), 0700); err != nil {
		t.Fatal(err)
	}
	writeCoverageFixture(t, root, map[string]string{
		"package.json": `{"scripts":{"test":"jest"}}`, "src/a.js": "export const a=1\n", "src/a.test.js": "test('a',()=>expect(1).toBe(1))\n",
		"nested/package.json": `{}`, "nested/src/b.js": "export const b=1\n", "nested/src/b.test.ts": "test('b',()=>expect(1).toBe(1))\n",
	})
	for name, body := range map[string]string{
		"src/appconfig.js": "value()", "src/tool.config.js": "value()", "src/.babelrc.js": "value()", "src/types.d.ts": "type X=number", "src/types.d.mts": "type X=number", "src/types.d.cts": "type X=number",
		"__mocks__/mock.js": "value()", "docs/sample.js": "value()", "tests/helper.js": "value()", "examples/example.ts": "value()", "test/helper.js": "value()",
		"__tests__/plain.mts": "test('a',()=>{})", "no-tests/package.json": "{}", "no-tests/app.js": "value()", "python/test_app.py": "assert True",
	} {
		writePythonFile(t, root, name, body)
	}
	if out, err := exec.Command("git", "init", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if out, err := exec.Command("git", "-C", root, "add", ".").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(root, "ignored"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ignored", "not-a-test.js"), []byte("test('x',()=>{})\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := discoverJSPackages(context.Background(), root)
	if err != nil || len(got) != 2 {
		t.Fatalf("packages=%+v err=%v", got, err)
	}
	if got[0].root != "." || got[1].root != "nested" || len(got[0].production) != 2 || len(got[1].production) != 1 || len(got[0].tests) != 2 {
		t.Fatalf("discovery=%+v", got)
	}
}

func TestMalformedOrIncompleteCoverageIsRejected(t *testing.T) {
	for _, parse := range []func() error{
		func() error { _, err := ParseGoCover([]byte("mode: set\npkg/a.go:bad\n"), "."); return err },
		func() error { _, err := ParseGoCover([]byte("mode: set\n"), "."); return err },
		func() error { _, err := ParseLCOV([]byte("SF:a.js\nDA:1,1\n")); return err },
	} {
		if parse() == nil {
			t.Fatal("malformed/incomplete evidence accepted")
		}
	}
}

func TestComparisonRejectsDenominatorOrScopeMismatch(t *testing.T) {
	before := Evidence{Ecosystem: "go", Scope: "./pkg", Flags: GoFlags, Counts: Counts{Covered: 3, Executable: 5}, Status: "measured", LinesHash: "same-lines"}
	after := before
	after.Counts = Counts{Covered: 4, Executable: 5}
	if !Compatible(before, after) {
		t.Fatal("compatible improvement rejected")
	}
	after.Counts.Executable++
	if Compatible(before, after) {
		t.Fatal("denominator mismatch accepted")
	}
	after = before
	after.Counts.Covered++
	after.Scope = "./other"
	if Compatible(before, after) {
		t.Fatal("scope mismatch accepted")
	}
}

func TestCompatibilityRejectsChangedExecutableLineSet(t *testing.T) {
	before := Evidence{Ecosystem: "go", Scope: "module", Flags: GoFlags, Counts: Counts{Covered: 2, Executable: 4}, Status: "measured", LinesHash: "old"}
	after := before
	after.Counts.Covered = 3
	after.LinesHash = "changed"
	if Compatible(before, after) {
		t.Fatal("coverage improvement with changed executable lines accepted")
	}
}

func TestMeasureGoModuleMixedRepository(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go tool unavailable")
	}
	root := filepath.Join(t.TempDir(), "repo with spaces")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	writeCoverageFixture(t, root, map[string]string{"helper.sh": "#!/bin/sh\n", "helper.py": "print('helper')\n", "helper.js": "console.log('helper')\n", "package.json": "{}\n", "pyproject.toml": "[project]\nname='fixture'\n", "helper.ts": "export const value = 1\n"})
	got := MeasureGoModule(context.Background(), root, 5*time.Minute, 101)
	if got.Status != "measured" {
		t.Fatalf("MeasureProject status=%q; want measured with helper scripts", got.Status)
	}
	if strings.Join(got.NotMeasured, "; ") != "JavaScript (2 files); Python (2 files); Shell scripts (1 files); TypeScript (1 files)" {
		t.Fatalf("foreign files not inventoried: %#v", got.NotMeasured)
	}
}

func TestMeasureGoModuleReportsUnavailableOfflineModule(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go tool unavailable")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module unavailablefixture\n\ngo 1.20\n\nrequire example.invalid/missing v1.0.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "broken.go"), []byte("package broken\nimport _ \"example.invalid/missing\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "broken_test.go"), []byte("package broken\nimport \"testing\"\nfunc TestBroken(t *testing.T) {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got := MeasureGoModule(context.Background(), root, 5*time.Minute, 90)
	if got.Status != unknown || !strings.Contains(got.Reason, "offline") || !strings.Contains(got.Reason, "example.invalid/missing") {
		t.Fatalf("evidence=%+v; want concrete offline reason", got)
	}
}

func TestMeasureGoTestsRunsOnlyExactIdentities(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go tool unavailable")
	}
	root := filepath.Join(t.TempDir(), "exact tests")
	writeCoverageFixture(t, root, map[string]string{"shape_test.go": `package shape
import "testing"
func TestChoose(t *testing.T) { if Choose(true) != 1 { t.Fatal("bad") } }
func TestOther(t *testing.T) { t.Fatal("must not run") }
`})
	if err := os.MkdirAll(filepath.Join(root, "other"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "other", "other.go"), []byte("package other\nfunc Value() int { return 1 }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "other", "other_test.go"), []byte("package other\nimport \"testing\"\nfunc TestValue(t *testing.T) { if Value()!=1 { t.Fatal(\"bad\") } }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOFLAGS", "-covermode=atomic")
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	profile, passed, err := MeasureGoTests(context.Background(), root, goPath, []string{"coveragefixture/TestChoose", "coveragefixture/other/TestValue"}, 30*time.Second)
	if err != nil || strings.Join(passed, ",") != "coveragefixture/TestChoose,coveragefixture/other/TestValue" || strings.Count(string(profile), "mode: atomic") != 1 {
		t.Fatalf("passed=%v err=%v", passed, err)
	}
	if _, covered, err := GoCoverLines(profile, root); err != nil || len(covered) == 0 {
		t.Fatalf("targeted profile covered=%v err=%v", covered, err)
	}
}

func writeCoverageFixture(t *testing.T, root string, extra map[string]string) {
	t.Helper()
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":   "module coveragefixture\n\ngo 1.20\n",
		"shape.go": "package shape\nfunc Choose(ok bool) int { if ok { return 1 }; return 0 }\n",
		"shape_test.go": `package shape
import ("os"; "testing")
func TestChoose(t *testing.T) {
 if Choose(true) != 1 { t.Fatal("unexpected choice") }
 if path := os.Getenv("COVERAGE_RUNS"); path != "" {
  if err := os.WriteFile(path, append(readRuns(path), []byte("run\n")...), 0600); err != nil { t.Fatal(err) }
 }
}
func readRuns(path string) []byte { data, _ := os.ReadFile(path); return data }
`,
	}
	for name, content := range extra {
		files[name] = content
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func TestGoFailureDiagnostics(t *testing.T) {
	reason := goFailure([]byte(`{"Action":"fail","Package":"fixture/pkg","Test":"TestBroken"}`), nil, fmt.Errorf("exit status 1"))
	if !strings.Contains(reason, "fixture/pkg/TestBroken") {
		t.Fatal(reason)
	}
	reason = goFailure(nil, []byte("source.go:3: undefined: missing"), fmt.Errorf("exit status 1"))
	if !strings.Contains(reason, "undefined: missing") {
		t.Fatal(reason)
	}
	if len(goFailure(nil, []byte(strings.Repeat("x", 10000)), fmt.Errorf("exit status 1"))) > 2003 {
		t.Fatal("unbounded diagnostic")
	}
	reasons := make([]string, 30)
	for i := range reasons {
		reasons[i] = fmt.Sprintf("module-%d: %s", i, strings.Repeat("é", 1000))
	}
	bounded := boundedReasons(reasons)
	if len(bounded) != 9 || len(strings.Join(bounded, "; ")) > 3300 || !utf8.ValidString(strings.Join(bounded, "; ")) {
		t.Fatalf("module diagnostics are not bounded UTF-8: %v", bounded)
	}
}

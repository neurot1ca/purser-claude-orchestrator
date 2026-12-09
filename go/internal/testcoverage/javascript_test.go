package testcoverage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func jsScratch(t *testing.T) string {
	t.Helper()
	base, err := filepath.Abs("../../../.tmp")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "jest tests ")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func jsGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	out, e := cmd.CombinedOutput()
	if e != nil {
		t.Fatalf("git %v: %v %s", args, e, out)
	}
	return string(out)
}

func jsFixture(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	base := jsScratch(t)
	repo := filepath.Join(base, "main checkout")
	worktree := filepath.Join(base, "job worktree")
	writePythonProject(t, repo, files)
	jsGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture")
	jsGit(t, repo, "worktree", "add", "-qb", "job", worktree)
	return repo, worktree
}

func jsRealFixture(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	modules := os.Getenv("PURSER_TEST_JEST_MODULES")
	if modules == "" {
		t.Skip("real Jest unavailable: PURSER_TEST_JEST_MODULES is unset")
	}
	if !fileUsable(filepath.Join(modules, "jest", "bin", "jest.js")) {
		t.Fatal("PURSER_TEST_JEST_MODULES does not contain Jest")
	}
	files[".gitignore"] = "node_modules/\n"
	repo, wt := jsFixture(t, files)
	link := filepath.Join(repo, "node_modules")
	if e := createJSDirectoryLink(modules, link); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if e := unlinkNodeModules([]string{link}); e != nil {
			t.Error(e)
		}
	})
	return repo, wt
}

func TestJavaScriptSelectionFallbackAndTarget(t *testing.T) {
	repo, wt := jsFixture(t, map[string]string{"a/package.json": "{}", "a/app.js": "value()", "a/app.test.js": "test('a',()=>{})", "b/package.json": "{}", "b/app.js": "value()", "b/app.test.js": "test('b',()=>{})"})
	measure := func(_ context.Context, p jsPackage, cfg JavaScriptConfig, _ string) Evidence {
		return Evidence{Status: "measured", Scope: p.root, Counts: Counts{Covered: 1, Executable: 2}, JavaScript: &cfg}
	}
	for _, reason := range []string{"Node is unavailable on PATH", "Jest is unavailable"} {
		resolve := func(p jsPackage, _ string) (JavaScriptConfig, string) {
			if p.root == "a" {
				return JavaScriptConfig{}, reason
			}
			return JavaScriptConfig{}, ""
		}
		got := measureJavaScriptPackage(context.Background(), wt, repo, time.Second, 90, resolve, measure)
		if got.Status != "measured" || got.Scope != "b" || !strings.Contains(strings.Join(got.NotMeasured, ";"), reason) {
			t.Fatalf("fallback=%+v", got)
		}
	}
	got := measureJavaScriptPackage(context.Background(), wt, repo, time.Second, 50, func(jsPackage, string) (JavaScriptConfig, string) { return JavaScriptConfig{}, "" }, measure)
	if got.Status != "target_reached" {
		t.Fatalf("target=%+v", got)
	}
	t.Setenv("PATH", "")
	if _, reason := resolveJest(jsPackage{root: "a"}, repo); !strings.Contains(reason, "Node") {
		t.Fatal(reason)
	}
}

func TestMeasureProjectFallsThroughGoPythonJavaScriptWhenUntrusted(t *testing.T) {
	repo, wt := jsFixture(t, map[string]string{
		"go.mod":                 "module [invalid\n",
		"main.go":                "package main\nfunc value() int { return 1 }\n",
		"main_test.go":           "package main\nimport \"testing\"\nfunc TestValue(t *testing.T) { if value()!=1 { t.Fatal() } }\n",
		"backend/pyproject.toml": "[project]\nname='backend'\n",
		"backend/app.py":         "def value(): return 1\n",
		"backend/test_app.py":    "def test_value(): assert True\n",
		"pkg/package.json":       "{}",
		"pkg/app.js":             "exports.value=1;\n",
		"pkg/app.test.js":        "test('value',()=>expect(require('./app').value).toBe(1));\n",
	})
	got := MeasureProject(context.Background(), wt, repo, false, 30*time.Second, 90)
	if got.Ecosystem != "javascript" || !strings.Contains(got.Reason, "JavaScript measurement needs the project to be trusted") {
		t.Fatalf("selection=%+v", got)
	}
	joined := strings.Join(got.NotMeasured, "; ")
	for _, want := range []string{"Go:", "Python measurement needs the project to be trusted", "JavaScript measurement needs the project to be trusted"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("selection reasons %q omit %q", joined, want)
		}
	}
}

func TestJavaScriptMissingJestAndVitestReasons(t *testing.T) {
	root := jsScratch(t)
	bin := filepath.Join(root, "bin")
	name := "node"
	if runtime.GOOS == "windows" {
		name = "node.exe"
	}
	writePythonFile(t, bin, name, "not executed")
	if e := os.Chmod(filepath.Join(bin, name), 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATH", bin)
	writePythonFile(t, root, "a/package.json", `{"devDependencies":{"vitest":"*"}}`)
	if _, reason := resolveJest(jsPackage{root: "a"}, root); !strings.Contains(reason, "Vitest is not supported") {
		t.Fatal(reason)
	}
	if _, reason := resolveJest(jsPackage{root: "b"}, root); !strings.Contains(reason, "Jest is unavailable") {
		t.Fatal(reason)
	}
	writePythonFile(t, root, "node_modules/jest/bin/jest.js", "stub")
	if cfg, reason := resolveJest(jsPackage{root: "b"}, root); reason != "" || cfg.JestEntry == "" {
		t.Fatalf("cfg=%+v reason=%s", cfg, reason)
	}
}

func TestJavaScriptLinksLifecycle(t *testing.T) {
	base := jsScratch(t)
	repo := filepath.Join(base, "repo")
	wt := filepath.Join(base, "wt")
	writePythonFile(t, repo, "node_modules/intact", "ok")
	writePythonFile(t, repo, "nested/node_modules/intact", "ok")
	writePythonFile(t, wt, "nested/node_modules/existing", "keep")
	links, e := linkNodeModules(wt, repo, "nested")
	if e != nil {
		t.Fatal(e)
	}
	if len(links) != 1 {
		t.Fatalf("links=%v", links)
	}
	if e = unlinkNodeModules(links); e != nil {
		t.Fatal(e)
	}
	if !fileUsable(filepath.Join(wt, "nested/node_modules/existing")) || !fileUsable(filepath.Join(repo, "node_modules/intact")) {
		t.Fatal("existing modules changed")
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic swallowed")
			}
		}()
		_ = withNodeModules(wt, repo, "nested", func() error { panic("fixture panic") })
	}()
	if _, e = os.Lstat(filepath.Join(wt, "node_modules")); !os.IsNotExist(e) {
		t.Fatal("panic leaked link")
	}
	e = withNodeModules(wt, repo, "nested", func() error { return errors.New("run failed") })
	if e == nil || !strings.Contains(e.Error(), "run failed") {
		t.Fatal(e)
	}
	if _, e = os.Lstat(filepath.Join(wt, "node_modules")); !os.IsNotExist(e) {
		t.Fatal("failure leaked link")
	}
	// An unlink failure must be retained even when execution already failed.
	e = withNodeModules(wt, repo, "nested", func() error {
		if e := os.Remove(filepath.Join(wt, "node_modules")); e != nil {
			return e
		}
		writePythonFile(t, wt, "node_modules/locked", "x")
		return errors.New("run failed")
	})
	if e == nil || !strings.Contains(e.Error(), "run failed") || !strings.Contains(e.Error(), "cleanup failed") {
		t.Fatal(e)
	}
}

func TestJavaScriptWorkspaceDependencyRejected(t *testing.T) {
	repo, wt := jsFixture(t, map[string]string{"package.json": `{"dependencies":{"workspace":"*"}}`, "src/a.js": "value()", "a.test.js": "test('a',()=>{})", "packages/lib/package.json": "{}", "packages/lib/a.js": "value()"})
	if e := os.MkdirAll(filepath.Join(repo, "node_modules"), 0700); e != nil {
		t.Fatal(e)
	}
	link := filepath.Join(repo, "node_modules/workspace")
	if e := createJSDirectoryLink(filepath.Join(repo, "packages/lib"), link); e != nil {
		t.Fatal(e)
	}
	defer unlinkNodeModules([]string{link})
	ps, e := discoverJSPackages(context.Background(), wt)
	if e != nil {
		t.Fatal(e)
	}
	if e = rejectJSWorkspaceLinks(ps[0], repo); e == nil || !strings.Contains(e.Error(), "workspace dependency") {
		t.Fatal(e)
	}
}

func TestJavaScriptLCOVMappingAndReports(t *testing.T) {
	wt := jsScratch(t)
	writePythonFile(t, wt, "pkg/src/App.ts", "export const x=1")
	writePythonFile(t, wt, "pkg/src/type.ts", "export interface X {}")
	p := jsPackage{root: "pkg", production: []string{"pkg/src/App.ts", "pkg/src/type.ts"}}
	raw := []byte("SF:src\\App.ts\nDA:1,1\nLF:1\nLH:1\nend_of_record\nSF:src/type.ts\nLF:0\nLH:0\nend_of_record\n")
	data, c, lines, _, e := normalizeJSPackageLCOV(raw, wt, p, []string{"pkg/src/App.ts"})
	if e != nil || c.Executable != 1 || lines[0] != "src/App.ts:1" || !strings.Contains(string(data), "SF:src/App.ts") {
		t.Fatalf("c=%+v lines=%v err=%v", c, lines, e)
	}
	for _, source := range []string{"dist/App.js", "../outside.js"} {
		_, _, _, _, e := normalizeJSPackageLCOV([]byte("SF:"+source+"\nDA:1,1\nLF:1\nLH:1\nend_of_record\n"), wt, p, nil)
		if e == nil {
			t.Fatalf("accepted %s", source)
		}
	}
	if _, _, _, _, e = normalizeJSPackageLCOV(raw, wt, p, []string{"pkg/src/omitted.ts"}); e == nil {
		t.Fatal("omitted source accepted")
	}
	for _, raw := range []string{`{"configs":[{}],"globalConfig":{"projects":["other"]}}`, `{"configs":[{},{}]}`, `garbage`} {
		if _, e := parseJestConfig([]byte(raw)); e == nil {
			t.Fatal("bad config accepted")
		}
	}
	var report jsJSON
	jsonData := `{"testResults":[{"name":` + strconvJSON(filepath.Join(wt, "pkg", "a.test.js")) + `,"status":"focused","assertionResults":[{"fullName":"passes","status":"passed"},{"fullName":"skips","status":"pending"}]}]}`
	if e = json.Unmarshal([]byte(jsonData), &report); e != nil {
		t.Fatal(e)
	}
	if ids, e := jestPasses(report, wt, p, nil); e != nil || len(ids) != 1 {
		t.Fatalf("ids=%v err=%v", ids, e)
	}
	if _, e := jestPasses(report, wt, p, []string{"pkg/a.test.js"}); e == nil || !strings.Contains(e.Error(), "skips") {
		t.Fatal(e)
	}
	report.TestResults[0].Name = filepath.Join(wt, "outside.test.js")
	if _, e := jestPasses(report, wt, p, nil); e == nil {
		t.Fatal("outside suite accepted")
	}
}

func strconvJSON(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestJavaScriptPathAliases(t *testing.T) {
	base := jsScratch(t)
	root := filepath.Join(base, "long package path")
	alias := filepath.Join(base, "alias")
	writePythonFile(t, root, "src/App.js", "exports.x=1")
	writePythonFile(t, root, "src/App.test.js", "test('a',()=>{})")
	if e := createJSDirectoryLink(root, alias); e != nil {
		t.Fatal(e)
	}
	defer unlinkNodeModules([]string{alias})
	var report jsJSON
	raw := `{"testResults":[{"name":` + strconvJSON(filepath.Join(root, "src/App.test.js")) + `,"status":"passed","assertionResults":[{"fullName":"case","status":"passed"}]}]}`
	if e := json.Unmarshal([]byte(raw), &report); e != nil {
		t.Fatal(e)
	}
	if ids, e := jestPasses(report, alias, jsPackage{root: "."}, nil); e != nil || len(ids) != 1 || ids[0] != "src/App.test.js case" {
		t.Fatalf("ids=%v err=%v", ids, e)
	}
	lcov := []byte("SF:" + filepath.Join(root, "src/App.js") + "\nDA:1,1\nLF:1\nLH:1\nend_of_record\n")
	if _, _, lines, _, e := normalizeJSPackageLCOV(lcov, alias, jsPackage{root: ".", production: []string{"src/App.js"}}, []string{"src/App.js"}); e != nil || lines[0] != "src/App.js:1" {
		t.Fatalf("lines=%v err=%v", lines, e)
	}
}

func TestJavaScriptRealBaselineAndTargetedGain(t *testing.T) {
	repo, wt := jsRealFixture(t, map[string]string{
		"pkg/package.json":      "{}",
		"pkg/src/appconfig.js":  "exports.choose = function(ok) {\n if (ok) {\n  return 1;\n }\n return 0;\n};\n",
		"pkg/src/unimported.js": "exports.other = function() {\n return 2;\n};\n",
		"pkg/src/[special].js":  "exports.value = 42;\n",
		"pkg/src/a.test.js":     "const {choose}=require('./appconfig'); test('yes',()=>expect(choose(true)).toBe(1)); test.skip('skip',()=>{});\n",
	})
	initial := gitStatus(t, wt)
	before := MeasureJavaScriptPackage(context.Background(), wt, repo, time.Minute, 100)
	if before.Status != "measured" || before.Scope != "pkg" || !strings.Contains(before.Raw, "SF:src/unimported.js") || before.Counts.Covered >= before.Counts.Executable {
		t.Fatalf("baseline=%+v", before)
	}
	if !before.JavaScript.OwnCoveragePatterns {
		t.Fatal("own collection not recorded")
	}
	if !strings.Contains(before.Raw, "SF:src/[special].js") {
		t.Fatal("glob metacharacter source omitted")
	}
	writePythonFile(t, wt, "pkg/src/added.test.js", "const {choose}=require('./appconfig'); const check=(x)=>expect(x).toBe(0); test.each([false])('no %s',(v)=>check(choose(v)));\n")
	unchanged := gitStatus(t, wt)
	node, args, _, e := JavaScriptTestInvocation(wt, before, []string{"pkg/src/added.test.js"})
	if e != nil || node == "" || !strings.Contains(strings.Join(args, " "), "--ci") {
		t.Fatalf("invocation=%v err=%v", args, e)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--coverage=false") || strings.Contains(joined, "--rootDir") || !strings.Contains(joined, "--runTestsByPath") {
		t.Fatalf("post-apply invocation changed Jest project rules: %v", args)
	}
	if e := ValidateJavaScriptTests(context.Background(), before, []string{filepath.Join(wt, "pkg/src/added.test.js")}); e != nil {
		t.Fatal(e)
	}
	a, _, e := MeasureJavaScriptTests(context.Background(), wt, before, []string{"pkg/src/added.test.js"}, time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	b, passed, e := MeasureJavaScriptTests(context.Background(), wt, before, []string{"pkg/src/added.test.js"}, time.Minute)
	if e != nil || len(passed) != 1 {
		t.Fatalf("passed=%v err=%v", passed, e)
	}
	if gain, e := AttributedJavaScriptGain([]byte(before.Raw), a, b); e != nil || gain != 1 {
		t.Fatalf("gain=%d err=%v", gain, e)
	}
	after := MeasureJavaScriptPackageAt(context.Background(), wt, before, time.Minute)
	if !Compatible(before, after) || after.Counts.Covered <= before.Counts.Covered {
		t.Fatalf("after=%+v", after)
	}
	writePythonFile(t, wt, "pkg/src/skipped.test.js", "test.skip('skipped only',()=>{});")
	if _, _, e := MeasureJavaScriptTests(context.Background(), wt, before, []string{"pkg/src/skipped.test.js"}, time.Minute); e == nil || !strings.Contains(e.Error(), "skipped only") {
		t.Fatal(e)
	}
	if e := os.Remove(filepath.Join(wt, "pkg/src/skipped.test.js")); e != nil {
		t.Fatal(e)
	}
	if gitStatus(t, wt) != unchanged {
		t.Fatal("runs changed worktree")
	}
	if e := os.Remove(filepath.Join(wt, "pkg/src/added.test.js")); e != nil {
		t.Fatal(e)
	}
	if gitStatus(t, wt) != initial {
		t.Fatal("baseline changed worktree")
	}
	if _, e := os.Lstat(filepath.Join(wt, "node_modules")); !os.IsNotExist(e) {
		t.Fatal("worktree link remains")
	}
	if !fileUsable(filepath.Join(repo, "node_modules/jest/bin/jest.js")) {
		t.Fatal("main dependencies removed")
	}
}

func TestJavaScriptRealTypeScript(t *testing.T) {
	repo, wt := jsRealFixture(t, map[string]string{
		"package.json":       "{}",
		"jest.config.cjs":    `module.exports={transform:{'^.+\\.tsx?$':['ts-jest',{diagnostics:false,tsconfig:{module:'commonjs',ignoreDeprecations:'6.0'}}]},collectCoverageFrom:['src/**/*.ts','!src/excluded.ts'],coverageThreshold:{global:{lines:100}}};`,
		"src/choose.ts":      "export function choose(ok: boolean): number {\n if(ok) {\n  return 1;\n }\n return 0;\n}\n",
		"src/types.ts":       "export interface Shape { value: number }\n",
		"src/excluded.ts":    "export const excluded=123;\n",
		"src/choose.test.ts": "import {choose} from './choose'; test('yes',()=>expect(choose(true)).toBe(1));\n",
	})
	before := MeasureJavaScriptPackage(context.Background(), wt, repo, time.Minute, 0)
	if before.Status != "measured" || !strings.Contains(before.Raw, "SF:src/choose.ts") || strings.Contains(before.Raw, "SF:src/choose.js") || before.JavaScript.OwnCoveragePatterns {
		t.Fatalf("TypeScript baseline=%+v", before)
	}
}

func TestJavaScriptRealTimeoutCleanup(t *testing.T) {
	repo, wt := jsRealFixture(t, map[string]string{"package.json": "{}", "app.js": "exports.x=1;", "app.test.js": `test('hang',()=>{ const {spawn}=require('child_process'); const fs=require('fs'); const child=spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{stdio:'ignore'}); fs.writeFileSync(process.env.PURSER_JEST_CHILD_PID,String(child.pid)); while(true){} });`})
	pidFile := filepath.Join(filepath.Dir(repo), "child.pid")
	t.Setenv("PURSER_JEST_CHILD_PID", pidFile)
	initial := gitStatus(t, wt)
	before := MeasureJavaScriptPackage(context.Background(), wt, repo, 5*time.Second, 0)
	if before.Status != "unknown" || !strings.Contains(before.Reason, "timed out") {
		t.Fatalf("timeout=%+v", before)
	}
	if gitStatus(t, wt) != initial {
		t.Fatal("timeout changed worktree")
	}
	if _, e := os.Lstat(filepath.Join(wt, "node_modules")); !os.IsNotExist(e) {
		t.Fatal("timeout leaked link")
	}
	if !fileUsable(filepath.Join(repo, "node_modules/jest/bin/jest.js")) {
		t.Fatal("main dependencies removed")
	}
	pid, e := os.ReadFile(pidFile)
	if e != nil {
		t.Fatalf("test did not reach child process launch: %v", e)
	}
	if e := exec.Command("node", "-e", "try { process.kill(Number(process.argv[1]),0); process.exitCode=1; } catch(e) { if(e.code!=='ESRCH') process.exitCode=2; }", string(pid)).Run(); e != nil {
		_ = exec.Command("node", "-e", "try { process.kill(Number(process.argv[1])); } catch(e) {}", string(pid)).Run()
		t.Fatalf("timeout left child process %s alive", pid)
	}
}

func TestJavaScriptRealValidator(t *testing.T) {
	repo, wt := jsRealFixture(t, map[string]string{"package.json": "{}", "app.js": "exports.x=1;", "app.test.js": "test('a',()=>{})"})
	cfg, reason := resolveJest(jsPackage{root: "."}, repo)
	if reason != "" {
		t.Fatal(reason)
	}
	before := Evidence{JavaScript: &cfg}
	cases := []struct {
		name, body string
		valid      bool
	}{
		{"each helper", `const check = x => expect(x).toBe(2); test.each([1])('a', v => check(v));`, true},
		{"regex and member methods", `test('a',()=>{ /x/.test(value); object.only(); object.skip(); expect(value).toEqual(2); });`, true},
		{"missing matcher", `test('a',()=>expect(value));`, false},
		{"binary constant", `test('a',()=>expect(1+1).toBe(2));`, false},
		{"array constant", `test('a',()=>expect([]).toEqual([]));`, false},
		{"failing", `test.failing('a',()=>expect(value).toBe(2));`, false},
		{"skip", `test.skip('a',()=>expect(value).toBe(2));`, false},
		{"assertion-free", `test('a',()=>{});`, false},
		{"it each", `function check(x) { assert.equal(x, 2); } it.each([2])('a', v=>check(v));`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(wt, "added.test.ts")
			writePythonFile(t, wt, "added.test.ts", tc.body)
			e := ValidateJavaScriptTests(context.Background(), before, []string{file})
			if (e == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, e)
			}
		})
	}
}

func TestJavaScriptRealFailureReportsAndCollection(t *testing.T) {
	repo, wt := jsRealFixture(t, map[string]string{
		"package.json": "{}", "app.js": "exports.x=1;",
		"jest.config.cjs": `console.error('fixture config warning'); module.exports={testMatch:['**/*.test.js']};`,
		"app.test.js":     "test('initial',()=>expect(require('./app').x).toBe(1));",
	})
	before := MeasureJavaScriptPackage(context.Background(), wt, repo, time.Minute, 0)
	if before.Status != "measured" {
		t.Fatalf("config stderr corrupted JSON: %+v", before)
	}
	writePythonFile(t, wt, "ignored.spec.js", "test('ignored',()=>expect(require('./app').x).toBe(1));")
	if _, _, e := MeasureJavaScriptTests(context.Background(), wt, before, []string{"ignored.spec.js"}, time.Minute); e == nil || !strings.Contains(e.Error(), "ignored.spec.js") {
		t.Fatalf("uncollected=%v", e)
	}
	writePythonFile(t, wt, "app.test.js", "test('first failing case',()=>expect(require('./app').x).toBe(9));")
	failed := MeasureJavaScriptPackageAt(context.Background(), wt, before, time.Minute)
	if failed.Status != "unknown" || !strings.Contains(failed.Reason, "first failing case") {
		t.Fatalf("test failure=%+v", failed)
	}
	writePythonFile(t, wt, "app.test.js", "require('./missing-module'); test('unreachable',()=>{});")
	failed = MeasureJavaScriptPackageAt(context.Background(), wt, before, time.Minute)
	if failed.Status != "unknown" || !strings.Contains(failed.Reason, "app.test.js") || !strings.Contains(failed.Reason, "suite failed") {
		t.Fatalf("suite failure=%+v", failed)
	}
}

func TestJavaScriptRealParserDependencyChain(t *testing.T) {
	repo, _ := jsRealFixture(t, map[string]string{"package.json": "{}", "app.js": "exports.x=1;", "app.test.js": "test('a',()=>{})"})
	node, e := exec.LookPath("node")
	if e != nil {
		t.Fatal(e)
	}
	root := jsScratch(t)
	jest := filepath.Join(root, "jest")
	bridge := filepath.Join(root, ".pnpm/bridge/node_modules/bridge")
	writePythonFile(t, jest, "bin/jest.js", "")
	writePythonFile(t, jest, "package.json", `{"dependencies":{"bridge":"*"}}`)
	writePythonFile(t, bridge, "package.json", `{"main":"index.js","dependencies":{"@babel/parser":"*"}}`)
	writePythonFile(t, bridge, "index.js", `throw new Error('must not import bridge code');`)
	for _, dir := range []string{filepath.Join(jest, "node_modules"), filepath.Join(bridge, "node_modules/@babel")} {
		if e = os.MkdirAll(dir, 0700); e != nil {
			t.Fatal(e)
		}
	}
	bridgeLink := filepath.Join(jest, "node_modules/bridge")
	parserLink := filepath.Join(bridge, "node_modules/@babel/parser")
	if e = createJSDirectoryLink(bridge, bridgeLink); e != nil {
		t.Fatal(e)
	}
	defer unlinkNodeModules([]string{bridgeLink})
	if e = createJSDirectoryLink(filepath.Join(repo, "node_modules/@babel/parser"), parserLink); e != nil {
		t.Fatal(e)
	}
	defer unlinkNodeModules([]string{parserLink})
	file := filepath.Join(root, "added.test.js")
	writePythonFile(t, root, "added.test.js", "test('a',()=>expect(value).toBe(2));")
	before := Evidence{JavaScript: &JavaScriptConfig{Node: node, JestEntry: filepath.Join(jest, "bin/jest.js"), RepositoryRoot: root}}
	if e = ValidateJavaScriptTests(context.Background(), before, []string{file}); e != nil {
		t.Fatal(e)
	}
	if e = unlinkNodeModules([]string{parserLink}); e != nil {
		t.Fatal(e)
	}
	if e = ValidateJavaScriptTests(context.Background(), before, []string{file}); e == nil || !strings.Contains(e.Error(), "@babel/parser could not be resolved") {
		t.Fatalf("missing parser=%v", e)
	}
}

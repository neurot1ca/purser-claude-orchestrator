package testcoverage

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"purser-hook/internal/fsretry"
	"purser-hook/internal/proc"
)

const JavaScriptFlags = "node <jest-entry> --ci --runInBand --watchman=false --coverage --coverageReporters=lcovonly --json --outputFile=<scratch>"

type jsPackage struct {
	root                       string
	tests, production, tracked []string
}
type jsConfig struct {
	RootDir                    string   `json:"rootDir"`
	CollectCoverageFrom        []string `json:"collectCoverageFrom"`
	CoveragePathIgnorePatterns []string `json:"coveragePathIgnorePatterns"`
}
type jsJSON struct {
	TestResults []struct {
		Name             string `json:"name"`
		Status           string `json:"status"`
		Message          string `json:"message"`
		AssertionResults []struct {
			FullName string `json:"fullName"`
			Status   string `json:"status"`
		} `json:"assertionResults"`
	} `json:"testResults"`
}

// MeasureJavaScriptPackage measures the first tracked Jest package below target.
func MeasureJavaScriptPackage(ctx context.Context, worktree, repository string, timeout time.Duration, target float64) Evidence {
	return measureJavaScriptPackage(ctx, worktree, repository, timeout, target, resolveJest, runJavaScriptEvidence)
}

func measureJavaScriptPackage(ctx context.Context, worktree, repository string, timeout time.Duration, target float64, resolve func(jsPackage, string) (JavaScriptConfig, string), measure func(context.Context, jsPackage, JavaScriptConfig, string) Evidence) Evidence {
	r := Unknown("javascript", "", JavaScriptFlags)
	if timeout <= 0 {
		r.Reason = "maintenance deadline expired before JavaScript project selection"
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	packages, err := discoverJSPackages(ctx, worktree)
	if err != nil {
		r.Reason = "JavaScript project discovery failed: " + shortReason(err.Error())
		return r
	}
	if len(packages) == 0 {
		r.Reason = "no tracked JavaScript package tests found"
		return r
	}
	var reasons []string
	reached := 0
	for _, p := range packages {
		cfg, reason := resolve(p, repository)
		if reason != "" {
			reasons = append(reasons, shortReason(p.root+" ("+reason+")"))
			continue
		}
		measured := measure(ctx, p, cfg, worktree)
		if measured.Status != "measured" {
			reasons = append(reasons, shortReason(p.root+" ("+measured.Reason+")"))
			continue
		}
		if target > 0 && 100*float64(measured.Counts.Covered)/float64(measured.Counts.Executable) >= target {
			reached++
			reasons = append(reasons, p.root+" (target already reached)")
			continue
		}
		measured.NotMeasured = boundedReasons(reasons)
		return measured
	}
	if target > 0 && reached == len(packages) {
		r.Status = "target_reached"
		r.Reason = "maintenance coverage target already reached"
		r.NotMeasured = boundedReasons(reasons)
		return r
	}
	r.NotMeasured = boundedReasons(reasons)
	r.Reason = "no usable JavaScript package below target: " + strings.Join(r.NotMeasured, "; ")
	return r
}

// MeasureJavaScriptPackageAt repeats a recorded measurement after changes.
func MeasureJavaScriptPackageAt(ctx context.Context, worktree string, before Evidence, timeout time.Duration) Evidence {
	r := Unknown("javascript", before.Scope, before.Flags)
	if before.JavaScript == nil {
		r.Reason = "recorded JavaScript measurement configuration is unavailable"
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	p, err := rediscoverJSPackage(ctx, worktree, before.Scope)
	if err != nil {
		r.Reason = shortReason(err.Error())
		return r
	}
	cfg := *before.JavaScript
	return runJavaScriptEvidence(ctx, p, cfg, worktree)
}

// MeasureJavaScriptTests runs only the supplied test paths with coverage enabled.
func MeasureJavaScriptTests(ctx context.Context, worktree string, before Evidence, testFiles []string, timeout time.Duration) ([]byte, []string, error) {
	if before.JavaScript == nil {
		return nil, nil, errors.New("recorded JavaScript measurement configuration is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	p, err := rediscoverJSPackage(ctx, worktree, before.Scope)
	if err != nil {
		return nil, nil, err
	}
	cfg := *before.JavaScript
	files, err := jsTestPaths(worktree, p, testFiles)
	if err != nil {
		return nil, nil, err
	}
	data, _, passed, reason, err := executeJestEvidence(ctx, p, &cfg, worktree, files)
	if err != nil {
		return nil, passed, errors.New(reason)
	}
	return data, passed, nil
}

// JavaScriptTestInvocation returns node, arguments and environment for a later targeted run without coverage.
func JavaScriptTestInvocation(worktree string, before Evidence, testFiles []string) (string, []string, []string, error) {
	if before.Ecosystem != "javascript" || before.JavaScript == nil || len(testFiles) == 0 {
		return "", nil, nil, errors.New("recorded JavaScript configuration and test files are required")
	}
	cfg := *before.JavaScript
	p, err := rediscoverJSPackage(context.Background(), worktree, cfg.PackageRoot)
	if err != nil {
		return "", nil, nil, err
	}
	files, err := jsTestPaths(worktree, p, testFiles)
	if err != nil {
		return "", nil, nil, err
	}
	args := []string{cfg.JestEntry, "--ci", "--runInBand", "--watchman=false", "--coverage=false", "--runTestsByPath"}
	for _, f := range files {
		args = append(args, filepath.Join(worktree, filepath.FromSlash(f)))
	}
	return cfg.Node, args, jsEnv(), nil
}

func jsTestPaths(worktree string, p jsPackage, files []string) ([]string, error) {
	if len(files) == 0 {
		return nil, errors.New("no targeted JavaScript test files")
	}
	out := uniqueSorted(files)
	for i, f := range out {
		if filepath.IsAbs(f) || f == ".." || strings.HasPrefix(filepath.ToSlash(filepath.Clean(f)), "../") {
			return nil, fmt.Errorf("invalid targeted JavaScript test path %q", f)
		}
		f = filepath.ToSlash(filepath.Clean(f))
		path := filepath.Join(worktree, filepath.FromSlash(f))
		if !withinPythonDir(p.root, f) || !isJSTest(f) || !fileUsable(path) || !withinPath(filepath.Join(worktree, filepath.FromSlash(p.root)), path) {
			return nil, fmt.Errorf("targeted JavaScript test is outside package or unavailable: %s", f)
		}
		for dir := filepath.Dir(path); dir != filepath.Join(worktree, filepath.FromSlash(p.root)); dir = filepath.Dir(dir) {
			if fileUsable(filepath.Join(dir, "package.json")) {
				return nil, fmt.Errorf("targeted JavaScript test belongs to nested package: %s", f)
			}
			if filepath.Dir(dir) == dir {
				return nil, errors.New("targeted JavaScript path outside package")
			}
		}
		out[i] = f
	}
	return out, nil
}

func discoverJSPackages(ctx context.Context, root string) ([]jsPackage, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	cmd := proc.Hide(exec.CommandContext(ctx, "git", "ls-files", "-z"))
	cmd.Dir = abs
	proc.ConfigureProcessTreeKill(cmd)
	raw, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var files []string
	packages := map[string]bool{}
	for _, v := range strings.Split(string(raw), "\x00") {
		if v == "" {
			continue
		}
		f := filepath.ToSlash(filepath.Clean(v))
		files = append(files, f)
		if strings.EqualFold(filepath.Base(f), "package.json") {
			packages[filepath.ToSlash(filepath.Dir(f))] = true
		}
	}
	owners := map[string][]string{}
	for _, f := range files {
		if isJSTest(f) {
			owner := nearestPythonProject(filepath.ToSlash(filepath.Dir(f)), packages)
			if owner != "" {
				owners[owner] = append(owners[owner], f)
			}
		}
	}
	var dirs []string
	for d := range owners {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	if runtime.GOOS == "windows" {
		sort.Slice(dirs, func(i, j int) bool { return strings.ToLower(dirs[i]) < strings.ToLower(dirs[j]) })
	}
	out := make([]jsPackage, 0, len(dirs))
	for _, d := range dirs {
		p := jsPackage{root: d, tests: owners[d], tracked: files}
		for _, f := range files {
			if !withinPythonDir(d, f) || nearestPythonProject(filepath.ToSlash(filepath.Dir(f)), packages) != d || !isJSFile(f) || isJSExcluded(f, d) {
				continue
			}
			p.production = append(p.production, f)
		}
		sort.Strings(p.tests)
		sort.Strings(p.production)
		out = append(out, p)
	}
	return out, nil
}
func hasUnderTestsDir(f string) bool {
	for _, s := range strings.Split(filepath.ToSlash(filepath.Dir(f)), "/") {
		if s == "__tests__" {
			return true
		}
	}
	return false
}
func isJSTest(f string) bool {
	b := strings.ToLower(filepath.Base(f))
	ext := filepath.Ext(b)
	allowed := map[string]bool{".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".mjs": true, ".cjs": true, ".mts": true, ".cts": true}
	return allowed[ext] && (strings.HasSuffix(b, ".test"+ext) || strings.HasSuffix(b, ".spec"+ext) || hasUnderTestsDir(f))
}
func isJSFile(f string) bool {
	switch strings.ToLower(filepath.Ext(f)) {
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts":
		return true
	}
	return false
}
func isJSExcluded(f, root string) bool {
	rel := pythonProjectRelative(root, f)
	low := strings.ToLower(rel)
	if strings.HasSuffix(low, ".d.ts") || strings.HasSuffix(low, ".d.mts") || strings.HasSuffix(low, ".d.cts") || isJSTest(f) {
		return true
	}
	for _, part := range strings.Split(filepath.ToSlash(filepath.Dir(rel)), "/") {
		switch strings.ToLower(part) {
		case "__tests__", "__mocks__", "test", "tests", "docs", "examples":
			return true
		}
	}
	b := strings.ToLower(filepath.Base(f))
	if strings.Contains(b, ".config.") || strings.HasPrefix(b, ".") && strings.HasSuffix(strings.TrimSuffix(b, filepath.Ext(b)), "rc") {
		return true
	}
	return false
}
func rediscoverJSPackage(ctx context.Context, root, scope string) (jsPackage, error) {
	ps, e := discoverJSPackages(ctx, root)
	if e != nil {
		return jsPackage{}, e
	}
	for _, p := range ps {
		if p.root == scope {
			return p, nil
		}
	}
	return jsPackage{}, fmt.Errorf("recorded JavaScript package %s is unavailable", scope)
}

func resolveJest(p jsPackage, repository string) (JavaScriptConfig, string) {
	node, err := exec.LookPath("node")
	if err != nil {
		return JavaScriptConfig{}, "Node is unavailable on PATH"
	}
	node, err = filepath.Abs(node)
	if err != nil {
		return JavaScriptConfig{}, "Node path cannot be resolved"
	}
	mainRoot, err := filepath.Abs(repository)
	if err != nil {
		return JavaScriptConfig{}, "repository path cannot be resolved"
	}
	pkg := filepath.Join(mainRoot, filepath.FromSlash(p.root))
	for dir := pkg; ; dir = filepath.Dir(dir) {
		candidate := filepath.Join(dir, "node_modules", "jest", "bin", "jest.js")
		if fileUsable(candidate) {
			return JavaScriptConfig{Node: node, JestEntry: candidate, PackageRoot: p.root, RepositoryRoot: mainRoot}, ""
		}
		if dir == mainRoot || filepath.Dir(dir) == dir {
			break
		}
	}
	data, _ := os.ReadFile(filepath.Join(pkg, "package.json"))
	if strings.Contains(strings.ToLower(string(data)), "vitest") {
		return JavaScriptConfig{}, "Vitest is not supported; Jest is unavailable"
	}
	return JavaScriptConfig{}, "Jest is unavailable in package and repository node_modules"
}

func runJavaScriptEvidence(ctx context.Context, p jsPackage, cfg JavaScriptConfig, worktree string) Evidence {
	r := Unknown("javascript", p.root, JavaScriptFlags)
	r.JavaScript = &cfg
	if len(p.production) == 0 {
		r.Reason = "no tracked JavaScript production files"
		return r
	}
	started := time.Now()
	data, report, passed, reason, err := executeJestEvidence(ctx, p, &cfg, worktree, nil)
	r.Duration = time.Since(started)
	if err != nil {
		r.Reason = shortReason(reason)
		return r
	}
	c, lines, _, err := parseLCOV(data)
	if err != nil {
		r.Reason = "invalid Jest LCOV: " + shortReason(err.Error())
		return r
	}
	hash := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	r.Counts = c
	r.LinesHash = fmt.Sprintf("%x", hash)
	r.Raw = string(data)
	r.JSONOutput = string(report)
	r.Tests = passed
	r.Status = "measured"
	return r
}

func executeJestEvidence(ctx context.Context, p jsPackage, cfg *JavaScriptConfig, worktree string, files []string) (lcov, jsonData []byte, passed []string, reason string, err error) {
	scratch, err := os.MkdirTemp("", "purser-jest-")
	if err != nil {
		return nil, nil, nil, "Jest scratch directory unavailable", err
	}
	defer os.RemoveAll(scratch)
	err = withNodeModules(worktree, cfg.RepositoryRoot, p.root, func() error {
		if e := rejectJSWorkspaceLinks(p, cfg.RepositoryRoot); e != nil {
			return e
		}
		show := runJest(ctx, worktree, p, *cfg, scratch, []string{"--showConfig", "--json", "--cacheDirectory=" + filepath.Join(scratch, "cache")})
		if ctx.Err() != nil {
			return errors.New("Jest measurement timed out")
		}
		if show.err != nil {
			return fmt.Errorf("Jest --showConfig failed: %s", shortReason(string(show.stderr)))
		}
		effective, e := parseJestConfig(show.output)
		if e != nil {
			return e
		}
		pkg := filepath.Join(worktree, filepath.FromSlash(p.root))
		if !withinPath(pkg, effective.RootDir) {
			return errors.New("Jest rootDir is outside package")
		}
		cfg.OwnCoveragePatterns = len(effective.CollectCoverageFrom) == 0
		patterns := effective.CollectCoverageFrom
		if cfg.OwnCoveragePatterns {
			for _, f := range p.production {
				rel, e := filepath.Rel(effective.RootDir, filepath.Join(worktree, filepath.FromSlash(f)))
				if e != nil {
					return e
				}
				patterns = append(patterns, escapeJSGlob(filepath.ToSlash(rel)))
			}
		}
		expected, e := selectedJSFiles(ctx, *cfg, worktree, p, effective, patterns)
		if e != nil {
			return e
		}
		args := []string{"--ci", "--runInBand", "--watchman=false", "--coverage", "--coverageReporters=lcovonly", "--coverageDirectory=" + filepath.Join(scratch, "coverage"), "--json", "--outputFile=" + filepath.Join(scratch, "jest.json"), "--cacheDirectory=" + filepath.Join(scratch, "cache"), "--coverageThreshold={}"}
		if cfg.OwnCoveragePatterns {
			encoded, _ := json.Marshal(patterns)
			args = append(args, "--collectCoverageFrom="+string(encoded))
		}
		if len(files) > 0 {
			args = append(args, "--runTestsByPath")
			for _, f := range files {
				args = append(args, filepath.Join(worktree, filepath.FromSlash(f)))
			}
		}
		run := runJest(ctx, worktree, p, *cfg, scratch, args)
		if ctx.Err() != nil {
			return errors.New("Jest measurement timed out")
		}
		jsonData, e = readRetry(filepath.Join(scratch, "jest.json"))
		if e != nil {
			if len(files) > 0 {
				return fmt.Errorf("targeted JavaScript files were not collected or Jest failed: %s; %s", strings.Join(files, ", "), shortReason(string(run.stderr)))
			}
			if run.err != nil {
				return fmt.Errorf("Jest run failed: %s", shortReason(string(run.stderr)))
			}
			return errors.New("Jest JSON report unavailable")
		}
		var report jsJSON
		if json.Unmarshal(jsonData, &report) != nil {
			return errors.New("malformed Jest JSON report")
		}
		passed, e = jestPasses(report, worktree, p, files)
		if e != nil {
			return e
		}
		if run.err != nil {
			return fmt.Errorf("Jest run failed: %s", shortReason(string(run.stderr)))
		}
		data, e := readRetry(filepath.Join(scratch, "coverage", "lcov.info"))
		if e != nil {
			return errors.New("Jest LCOV report unavailable")
		}
		lcov, _, _, _, e = normalizeJSPackageLCOV(data, worktree, p, expected)
		return e
	})
	if err != nil {
		if ctx.Err() != nil {
			err = errors.Join(errors.New("Jest measurement timed out"), err)
		}
		reason = shortReason(err.Error())
		lcov = nil
	}
	return
}

type jestRun struct {
	output, stderr []byte
	err            error
}

func runJest(ctx context.Context, worktree string, p jsPackage, cfg JavaScriptConfig, scratch string, args []string) jestRun {
	cmd := proc.Hide(exec.CommandContext(ctx, cfg.Node, append([]string{cfg.JestEntry}, args...)...))
	cmd.Dir = filepath.Join(worktree, filepath.FromSlash(p.root))
	cmd.Env = jsEnv()
	for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
		cmd.Env = replaceEnv(cmd.Env, key, scratch)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	proc.ConfigureProcessTreeKill(cmd)
	out, err := cmd.Output()
	return jestRun{out, stderr.Bytes(), err}
}
func jsEnv() []string {
	env := replaceEnv(os.Environ(), "CI", "true")
	for _, key := range []string{"NODE_OPTIONS", "NODE_PATH", "NODE_V8_COVERAGE"} {
		env = replaceEnv(env, key, "")
	}
	return env
}
func parseJestConfig(raw []byte) (jsConfig, error) {
	var wrap struct {
		Configs      []jsConfig `json:"configs"`
		GlobalConfig struct {
			Projects []any `json:"projects"`
		} `json:"globalConfig"`
	}
	if json.Unmarshal(raw, &wrap) != nil {
		return jsConfig{}, errors.New("Jest effective configuration is unavailable")
	}
	if len(wrap.Configs) != 1 || len(wrap.GlobalConfig.Projects) > 0 {
		return jsConfig{}, errors.New("multi-project Jest configuration is not supported")
	}
	return wrap.Configs[0], nil
}
func jestPasses(r jsJSON, worktree string, p jsPackage, requested []string) ([]string, error) {
	var ids []string
	wanted, seen := map[string]bool{}, map[string]int{}
	for _, f := range requested {
		wanted[pythonProjectRelative(p.root, f)] = true
	}
	pkg := filepath.Join(worktree, filepath.FromSlash(p.root))
	for _, suite := range r.TestResults {
		file, err := jsRelativePath(pkg, suite.Name)
		if err != nil {
			return ids, errors.New("Jest reported a test outside package: " + suite.Name)
		}
		if len(requested) > 0 && !wanted[file] {
			return ids, fmt.Errorf("Jest ran unexpected test file %s", file)
		}
		for _, test := range suite.AssertionResults {
			seen[file]++
			if test.Status != "passed" && test.Status != "pending" && test.Status != "todo" || len(requested) > 0 && test.Status != "passed" {
				return ids, fmt.Errorf("%s: %s (%s)", file, test.FullName, test.Status)
			}
			if test.Status == "passed" {
				ids = append(ids, file+" "+test.FullName)
			}
		}
		if suite.Status != "passed" && suite.Status != "focused" && suite.Status != "pending" || suite.Message != "" && len(suite.AssertionResults) == 0 {
			return ids, fmt.Errorf("%s: suite failed: %s", file, shortReason(suite.Message))
		}
	}
	for _, f := range requested {
		local := pythonProjectRelative(p.root, f)
		if seen[local] == 0 {
			return ids, fmt.Errorf("targeted JavaScript file reported no tests: %s", local)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("Jest reported zero passing tests")
	}
	return uniqueSorted(ids), nil
}
func escapeJSGlob(path string) string {
	var out strings.Builder
	for _, c := range path {
		if strings.ContainsRune(`\*?[]{}()!+@`, c) {
			out.WriteRune('\\')
		}
		out.WriteRune(c)
	}
	return out.String()
}

// jsRelativePath resolves filesystem aliases on both sides and preserves source spelling.
func jsRelativePath(root, path string) (string, error) {
	root, e := filepath.Abs(root)
	if e != nil {
		return "", e
	}
	path = filepath.FromSlash(strings.ReplaceAll(path, "\\", "/"))
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	if real, e := jsRealPath(root); e == nil {
		root = real
	}
	if real, e := jsRealPath(path); e == nil {
		path = real
	}
	rel, e := filepath.Rel(root, path)
	if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("path outside package")
	}
	return filepath.ToSlash(rel), nil
}
func withinPath(root, path string) bool { _, e := jsRelativePath(root, path); return e == nil }

func readRetry(path string) ([]byte, error) {
	var b []byte
	err := fsretry.Retry(func() error { var e error; b, e = os.ReadFile(path); return e }, 500*time.Millisecond)
	return b, err
}
func linkNodeModules(worktree, repository, scope string) (links []string, err error) {
	repository, err = filepath.Abs(repository)
	if err != nil {
		return nil, err
	}
	worktree, err = filepath.Abs(worktree)
	if err != nil {
		return nil, err
	}
	pkg := filepath.Join(repository, filepath.FromSlash(scope))
	if !withinPath(repository, pkg) {
		return nil, errors.New("node_modules package outside repository")
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, unlinkNodeModules(links))
			links = nil
		}
	}()
	for dir := pkg; ; dir = filepath.Dir(dir) {
		src := filepath.Join(dir, "node_modules")
		if st, e := os.Stat(src); e == nil && st.IsDir() {
			rel, e := filepath.Rel(repository, dir)
			if e != nil {
				return links, e
			}
			dst := filepath.Join(worktree, rel, "node_modules")
			if _, e = os.Lstat(dst); os.IsNotExist(e) {
				if e = os.MkdirAll(filepath.Dir(dst), 0700); e != nil {
					return links, e
				}
				if e = createJSDirectoryLink(src, dst); e != nil {
					return links, e
				}
				links = append(links, dst)
			} else if e != nil {
				return links, e
			}
		}
		if jsPathEqual(dir, repository) || filepath.Dir(dir) == dir {
			break
		}
	}
	return links, nil
}
func withNodeModules(worktree, repository, scope string, run func() error) (err error) {
	links, err := linkNodeModules(worktree, repository, scope)
	if err != nil {
		return err
	}
	defer func() {
		cleanup := unlinkNodeModules(links)
		if recovered := recover(); recovered != nil {
			if cleanup != nil {
				panic(fmt.Sprintf("%v; node_modules link cleanup failed: %v", recovered, cleanup))
			}
			panic(recovered)
		}
		if cleanup != nil {
			err = errors.Join(err, fmt.Errorf("node_modules link cleanup failed: %w", cleanup))
		}
	}()
	return run()
}
func unlinkNodeModules(paths []string) error {
	var failures []error
	for i := len(paths) - 1; i >= 0; i-- {
		err := fsretry.Retry(func() error {
			e := os.Remove(paths[i])
			if os.IsNotExist(e) {
				return nil
			}
			return e
		}, 500*time.Millisecond)
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
func normalizeJSPackageLCOV(data []byte, worktree string, p jsPackage, expected []string) ([]byte, Counts, []string, []string, error) {
	pkg := filepath.Join(worktree, filepath.FromSlash(p.root))
	seen := map[string]bool{}
	var out strings.Builder
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "SF:") {
			source := strings.TrimPrefix(line, "SF:")
			path := filepath.FromSlash(strings.ReplaceAll(source, "\\", "/"))
			if !filepath.IsAbs(path) {
				path = filepath.Join(pkg, path)
			}
			if !withinPath(pkg, path) {
				return nil, Counts{}, nil, nil, errors.New("LCOV source outside worktree package")
			}
			mapped := ""
			for _, f := range p.production {
				tracked := filepath.Join(worktree, filepath.FromSlash(f))
				a, ae := os.Stat(tracked)
				b, be := os.Stat(path)
				if ae == nil && be == nil && os.SameFile(a, b) {
					mapped = pythonProjectRelative(p.root, f)
					break
				}
				rel, e := jsRelativePath(pkg, path)
				if e == nil && jsPathEqual(rel, pythonProjectRelative(p.root, f)) {
					mapped = pythonProjectRelative(p.root, f)
					break
				}
			}
			if mapped == "" {
				return nil, Counts{}, nil, nil, fmt.Errorf("LCOV source does not map to tracked original JavaScript/TypeScript source: %s (transpiled-only reports are unsupported)", source)
			}
			seen[mapped] = true
			line = "SF:" + mapped
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	for _, file := range expected {
		local := pythonProjectRelative(p.root, file)
		if !seen[local] {
			return nil, Counts{}, nil, nil, fmt.Errorf("LCOV omitted production file %s", local)
		}
	}
	normalized := []byte(out.String())
	c, lines, covered, e := parseLCOV(normalized)
	if e != nil {
		return nil, Counts{}, nil, nil, fmt.Errorf("invalid or empty Jest LCOV: %w", e)
	}
	return normalized, c, lines, covered, nil
}
func jsPathEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// AttributedJavaScriptGain counts LCOV lines repeated by both targeted runs.
func AttributedJavaScriptGain(before, first, second []byte) (int, error) {
	_, _, base, e := parseLCOV(before)
	if e != nil {
		return 0, e
	}
	_, _, a, e := parseLCOV(first)
	if e != nil {
		return 0, e
	}
	_, _, b, e := parseLCOV(second)
	if e != nil {
		return 0, e
	}
	bm, twice := map[string]bool{}, map[string]bool{}
	for _, v := range base {
		bm[v] = true
	}
	for _, v := range b {
		twice[v] = true
	}
	n := 0
	for _, v := range a {
		if twice[v] && !bm[v] {
			n++
		}
	}
	return n, nil
}

// ValidateJavaScriptTests checks outcome assertions with Jest's bundled Babel parser.
func ValidateJavaScriptTests(ctx context.Context, before Evidence, files []string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if before.JavaScript == nil {
		return errors.New("recorded JavaScript configuration is unavailable")
	}
	cfg := *before.JavaScript
	if len(files) == 0 {
		return errors.New("no JavaScript test files to validate")
	}
	for _, file := range files {
		base := strings.ToLower(filepath.Base(file))
		if !isJSTest(file) || (!strings.Contains(base, ".test.") && !strings.Contains(base, ".spec.")) {
			return fmt.Errorf("new test file must use .test or .spec: %s", file)
		}
		if _, e := os.Stat(file); e != nil {
			return e
		}
	}
	args := []string{"-e", javaScriptHelper, cfg.JestEntry, "validate"}
	args = append(args, files...)
	cmd := proc.Hide(exec.CommandContext(ctx, cfg.Node, args...))
	cmd.Dir = cfg.RepositoryRoot
	proc.ConfigureProcessTreeKill(cmd)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return errors.New("JavaScript test validation timed out")
	}
	msg := shortReason(string(out))
	if strings.Contains(msg, "@babel/parser could not be resolved") {
		return errors.New("@babel/parser could not be resolved from Jest dependencies")
	}
	return fmt.Errorf("JavaScript test validation failed: %s", msg)
}

//go:embed javascript_helper.js
var javaScriptHelper string

func selectedJSFiles(ctx context.Context, cfg JavaScriptConfig, worktree string, p jsPackage, effective jsConfig, patterns []string) ([]string, error) {
	input := struct {
		Root     string   `json:"root"`
		Files    []string `json:"files"`
		Patterns []string `json:"patterns"`
		Ignore   []string `json:"ignore"`
	}{effective.RootDir, append([]string(nil), p.production...), patterns, effective.CoveragePathIgnorePatterns}
	for i, f := range input.Files {
		input.Files[i] = filepath.Join(worktree, filepath.FromSlash(f))
	}
	raw, _ := json.Marshal(input)
	cmd := proc.Hide(exec.CommandContext(ctx, cfg.Node, "-e", javaScriptHelper, cfg.JestEntry, "selected"))
	cmd.Stdin = bytes.NewReader(raw)
	cmd.Env = jsEnv()
	proc.ConfigureProcessTreeKill(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("Jest collection rule could not be checked: %s", shortReason(stderr.String()))
	}
	var files []string
	if json.Unmarshal(out, &files) != nil {
		return nil, errors.New("invalid Jest collection rule result")
	}
	var result []string
	for _, f := range files {
		rel, e := jsRelativePath(worktree, f)
		if e != nil {
			return nil, e
		}
		result = append(result, rel)
	}
	return result, nil
}
func rejectJSWorkspaceLinks(p jsPackage, repository string) error {
	// Follow declared dependencies without loading their code. Installed workspace
	// aliases must not redirect measured sources into the main checkout.
	dirs := map[string]bool{}
	for _, f := range p.tracked {
		dir := filepath.ToSlash(filepath.Dir(f))
		for {
			dirs[dir] = true
			if dir == "." {
				break
			}
			dir = filepath.ToSlash(filepath.Dir(dir))
		}
	}
	queue := []string{filepath.Join(repository, filepath.FromSlash(p.root))}
	visited := map[string]bool{}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		real, e := jsRealPath(dir)
		if e != nil {
			continue
		}
		if visited[real] {
			continue
		}
		visited[real] = true
		raw, e := os.ReadFile(filepath.Join(dir, "package.json"))
		if e != nil {
			continue
		}
		var manifest struct{ Dependencies, DevDependencies, OptionalDependencies, PeerDependencies map[string]json.RawMessage }
		if json.Unmarshal(raw, &manifest) != nil {
			continue
		}
		for _, deps := range []map[string]json.RawMessage{manifest.Dependencies, manifest.DevDependencies, manifest.OptionalDependencies, manifest.PeerDependencies} {
			for name := range deps {
				if strings.Contains(name, "..") || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
					return fmt.Errorf("invalid package dependency %q", name)
				}
				for ancestor := dir; ; ancestor = filepath.Dir(ancestor) {
					candidate := filepath.Join(ancestor, "node_modules", filepath.FromSlash(name))
					if fileUsable(filepath.Join(candidate, "package.json")) {
						resolved, e := jsRealPath(candidate)
						if e != nil {
							return e
						}
						rel, e := jsRelativePath(repository, resolved)
						if e == nil && dirs[rel] {
							return fmt.Errorf("workspace dependency %s resolves to tracked main repository directory %s", name, rel)
						}
						queue = append(queue, resolved)
						break
					}
					if filepath.Dir(ancestor) == ancestor {
						break
					}
				}
			}
		}
	}
	return nil
}

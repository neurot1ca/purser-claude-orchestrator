package testcoverage

import (
	"context"
	"crypto/sha256"
	"encoding/xml"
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

const PythonFlags = "coverage run --rcfile=<scratch> -m pytest; coverage json; pytest -p no:cacheprovider -p no:randomly; junit xunit1"

type pythonProject struct {
	root                       string
	tests, production, sources []string
	nested                     []string
}

// MeasurePythonProject measures tracked Python projects in repository order.
func MeasurePythonProject(ctx context.Context, worktree, repository string, timeout time.Duration, target float64) Evidence {
	return measurePythonProject(ctx, worktree, repository, timeout, target, probePython, runPythonEvidence)
}

func measurePythonProject(ctx context.Context, worktree, repository string, timeout time.Duration, target float64, probe func(context.Context, string) (string, bool, bool, bool, bool, error), measure func(context.Context, pythonProject, PythonConfig, string, time.Duration) Evidence) Evidence {
	result := Unknown("python", "", PythonFlags)
	if timeout <= 0 {
		result.Reason = "maintenance deadline expired before Python project selection"
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	projects, err := discoverPythonProjects(ctx, worktree)
	if err != nil {
		result.Reason = "Python project discovery failed: " + shortReason(err.Error())
		return result
	}
	if len(projects) == 0 {
		result.Reason = "no tracked Python tests or project markers found"
		return result
	}
	var reasons []string
	targetReached := 0
	for _, project := range projects {
		cfg, reason := resolvePython(ctx, project, repository, probe)
		if reason != "" {
			reasons = append(reasons, shortReason(project.root+" ("+reason+")"))
			continue
		}
		measured := measure(ctx, project, cfg, worktree, timeout)
		if measured.Status != "measured" {
			reasons = append(reasons, shortReason(project.root+" ("+measured.Reason+")"))
			continue
		}
		if target > 0 && 100*float64(measured.Counts.Covered)/float64(measured.Counts.Executable) >= target {
			targetReached++
			reasons = append(reasons, project.root+" (target already reached)")
			continue
		}
		measured.NotMeasured = boundedReasons(reasons)
		return measured
	}
	if target > 0 && targetReached == len(projects) {
		result.Status = "target_reached"
		result.Reason = "maintenance coverage target already reached"
		result.NotMeasured = boundedReasons(reasons)
		return result
	}
	result.NotMeasured = boundedReasons(reasons)
	result.Reason = "no usable Python project below target: " + strings.Join(result.NotMeasured, "; ")
	return result
}

// MeasurePythonProjectAt repeats a prior Python measurement in a changed worktree.
func MeasurePythonProjectAt(ctx context.Context, worktree string, before Evidence, timeout time.Duration) Evidence {
	result := Unknown("python", before.Scope, before.Flags)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if before.Python == nil {
		result.Reason = "recorded Python measurement configuration is unavailable"
		return result
	}
	cfg := *before.Python
	project, err := rediscoverPythonProject(ctx, worktree, cfg.ProjectRoot)
	if err != nil {
		result.Reason = shortReason(err.Error())
		return result
	}
	return runPythonEvidence(ctx, project, cfg, worktree, timeout)
}

// MeasurePythonTests runs only the added files and requires every case to pass.
func MeasurePythonTests(ctx context.Context, worktree string, before Evidence, testFiles []string, timeout time.Duration) ([]byte, []string, error) {
	if timeout <= 0 || ctx.Err() != nil {
		return nil, nil, errors.New("maintenance deadline expired before targeted Python tests")
	}
	if before.Python == nil {
		return nil, nil, errors.New("recorded Python measurement configuration is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cfg := *before.Python
	files := uniqueSorted(testFiles)
	if len(files) == 0 {
		return nil, nil, errors.New("no targeted Python test files")
	}
	for i, file := range files {
		if filepath.IsAbs(file) || filepath.Clean(file) == ".." || strings.HasPrefix(filepath.ToSlash(filepath.Clean(file)), "../") {
			return nil, nil, fmt.Errorf("invalid targeted Python test path %q", file)
		}
		files[i] = filepath.ToSlash(filepath.Clean(file))
		if cfg.ProjectRoot != "." && !withinPythonDir(cfg.ProjectRoot, files[i]) {
			return nil, nil, fmt.Errorf("targeted Python test is outside recorded project: %s", file)
		}
	}
	project, err := rediscoverPythonProject(ctx, worktree, cfg.ProjectRoot)
	if err != nil {
		return nil, nil, err
	}
	data, passed, _, err := executePython(ctx, worktree, project, cfg, timeout, files)
	if err == nil {
		for _, file := range files {
			local := pythonProjectRelative(cfg.ProjectRoot, file)
			found := false
			for _, identity := range passed {
				if withinPythonDir(local, identity) {
					found = true
					break
				}
			}
			if !found {
				return nil, passed, fmt.Errorf("targeted Python file reported no passing test: %s", local)
			}
		}
	}
	return data, passed, err
}

// PythonTestInvocation builds the same isolated pytest invocation for post-apply validation.
// Files are repository-relative paths; returned paths and environment are rooted at worktree.
func PythonTestInvocation(worktree string, before Evidence, testFiles []string) (string, []string, []string, error) {
	if before.Ecosystem != "python" || before.Python == nil || len(testFiles) == 0 {
		return "", nil, nil, errors.New("recorded Python measurement configuration and test files are required")
	}
	cfg := *before.Python
	project, err := rediscoverPythonProject(context.Background(), worktree, cfg.ProjectRoot)
	if err != nil {
		return "", nil, nil, err
	}
	files := uniqueSorted(testFiles)
	args := pythonTestArgs(worktree, project, cfg)
	for _, file := range files {
		clean := filepath.ToSlash(filepath.Clean(file))
		if filepath.IsAbs(file) || clean == ".." || strings.HasPrefix(clean, "../") || cfg.ProjectRoot != "." && !withinPythonDir(cfg.ProjectRoot, clean) {
			return "", nil, nil, fmt.Errorf("invalid targeted Python test path %q", file)
		}
		args = append(args, pythonProjectRelative(cfg.ProjectRoot, clean))
	}
	return filepath.Join(worktree, filepath.FromSlash(cfg.ProjectRoot)), args, pythonEnv(worktree, project), nil
}

func pythonTestArgs(worktree string, project pythonProject, cfg PythonConfig) []string {
	args := []string{"-m", "pytest", "--rootdir=" + filepath.Join(worktree, filepath.FromSlash(project.root)), "-o", "junit_family=xunit1", "-p", "no:cacheprovider", "-p", "no:randomly"}
	for _, nested := range project.nested {
		args = append(args, "--ignore="+filepath.Join(worktree, filepath.FromSlash(nested)))
	}
	if cfg.PytestCov {
		args = append(args, "--no-cov")
	}
	if cfg.XDist {
		args = append(args, "-n", "0")
	}
	return args
}

func rediscoverPythonProject(ctx context.Context, worktree, scope string) (pythonProject, error) {
	projects, err := discoverPythonProjects(ctx, worktree)
	if err != nil {
		return pythonProject{}, err
	}
	for _, p := range projects {
		if p.root == scope {
			return p, nil
		}
	}
	return pythonProject{}, fmt.Errorf("recorded Python project %s is unavailable", scope)
}

func discoverPythonProjects(ctx context.Context, root string) ([]pythonProject, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	cmd := proc.Hide(exec.CommandContext(ctx, "git", "ls-files", "-z"))
	cmd.Dir = abs
	proc.ConfigureProcessTreeKill(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var tracked []string
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" && strings.HasSuffix(strings.ToLower(name), ".py") {
			tracked = append(tracked, filepath.ToSlash(filepath.Clean(name)))
		}
	}
	markers := map[string]bool{}
	markerNames := map[string]bool{"pyproject.toml": true, "pytest.ini": true, "setup.cfg": true, "tox.ini": true, "setup.py": true}
	for _, name := range strings.Split(string(out), "\x00") {
		if markerNames[strings.ToLower(filepath.Base(name))] {
			markers[filepath.ToSlash(filepath.Dir(filepath.Clean(name)))] = true
		}
	}
	projects := map[string]bool{}
	for dir := range markers {
		projects[dir] = true
	}
	for _, file := range tracked {
		if isPythonTest(file) {
			owner := nearestPythonProject(filepath.ToSlash(filepath.Dir(file)), projects)
			if owner == "" {
				owner = "."
			}
			projects[owner] = true
		}
	}
	var dirs []string
	for dir := range projects {
		dirs = append(dirs, dir)
	}
	sort.Slice(dirs, func(i, j int) bool {
		a, b := dirs[i], dirs[j]
		if runtime.GOOS == "windows" {
			a, b = strings.ToLower(a), strings.ToLower(b)
		}
		if a == b {
			return dirs[i] < dirs[j]
		}
		return a < b
	})
	var result []pythonProject
	for _, dir := range dirs {
		p := pythonProject{root: dir}
		for _, file := range tracked {
			if !withinPythonDir(dir, file) {
				continue
			}
			owner := nearestPythonProject(filepath.ToSlash(filepath.Dir(file)), projects)
			if owner != dir && !(dir == "." && owner == "") {
				continue
			}
			base := strings.ToLower(filepath.Base(file))
			if isPythonTest(file) {
				p.tests = append(p.tests, file)
				continue
			}
			if base == "conftest.py" || base == "setup.py" || base == "noxfile.py" || excludedPythonDir(pythonProjectRelative(dir, file)) {
				continue
			}
			p.production = append(p.production, file)
		}
		if len(p.tests) == 0 {
			continue
		}
		sort.Strings(p.tests)
		sort.Strings(p.production)
		if existsTrackedDir(tracked, filepath.ToSlash(filepath.Join(dir, "src"))) {
			p.sources = append(p.sources, filepath.ToSlash(filepath.Join(dir, "src")))
		}
		p.sources = append(p.sources, dir)
		result = append(result, p)
	}
	for i := range result {
		for _, nested := range result {
			if nested.root != result[i].root && withinPythonDir(result[i].root, nested.root) {
				result[i].nested = append(result[i].nested, nested.root)
			}
		}
	}
	return result, nil
}

func isPythonTest(f string) bool {
	b := strings.ToLower(filepath.Base(f))
	return strings.HasPrefix(b, "test_") || strings.HasSuffix(b, "_test.py")
}
func excludedPythonDir(f string) bool {
	for _, part := range strings.Split(filepath.ToSlash(filepath.Dir(f)), "/") {
		switch strings.ToLower(part) {
		case "test", "tests", "docs", "examples":
			return true
		}
	}
	return false
}
func withinPythonDir(dir, file string) bool {
	if runtime.GOOS == "windows" {
		dir, file = strings.ToLower(dir), strings.ToLower(file)
	}
	if dir == "." {
		return true
	}
	return file == dir || strings.HasPrefix(file, strings.TrimSuffix(dir, "/")+"/")
}
func nearestPythonProject(dir string, projects map[string]bool) string {
	for {
		if projects[dir] {
			return dir
		}
		if dir == "." || dir == "" {
			return ""
		}
		parent := filepath.ToSlash(filepath.Dir(dir))
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
func existsTrackedDir(files []string, dir string) bool {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	for _, f := range files {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

func resolvePython(ctx context.Context, p pythonProject, repository string, probe func(context.Context, string) (string, bool, bool, bool, bool, error)) (PythonConfig, string) {
	root := filepath.Join(repository, filepath.FromSlash(p.root))
	var candidates []string
	for _, venv := range []string{filepath.Join(root, ".venv"), filepath.Join(root, "venv"), filepath.Join(repository, ".venv"), filepath.Join(repository, "venv")} {
		python := filepath.Join(venv, "bin", "python")
		if runtime.GOOS == "windows" {
			python = filepath.Join(venv, "Scripts", "python.exe")
		}
		if fileUsable(python) {
			candidates = append(candidates, python)
		}
	}
	for _, name := range []string{"python3", "python"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if dir == "" {
				continue
			}
			path := filepath.Join(dir, name)
			if fileUsable(path) {
				candidates = append(candidates, path)
			}
		}
	}
	var reasons []string
	seenCandidates := map[string]bool{}
	for _, python := range candidates {
		key := python
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if seenCandidates[key] {
			continue
		}
		seenCandidates[key] = true
		if ctx.Err() != nil {
			return PythonConfig{}, "measurement deadline expired"
		}
		python, err := filepath.Abs(python)
		if err != nil {
			reasons = append(reasons, "interpreter path cannot be resolved")
			continue
		}
		cfg := PythonConfig{Interpreter: python, ProjectRoot: p.root}
		_, pytest, cov, pcov, xdist, err := probe(ctx, python)
		if err != nil {
			reasons = append(reasons, "interpreter probe failed")
			continue
		}
		if !pytest {
			reasons = append(reasons, "pytest is unavailable")
			continue
		}
		if !cov {
			reasons = append(reasons, "coverage.py is unavailable")
			continue
		}
		cfg.PytestCov, cfg.XDist = pcov, xdist
		return cfg, ""
	}
	if len(reasons) == 0 {
		return PythonConfig{}, "Python interpreter is unavailable"
	}
	return PythonConfig{}, strings.Join(uniqueSorted(reasons), ", ")
}

func fileUsable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
func probePython(ctx context.Context, python string) (string, bool, bool, bool, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	code := `import importlib.util,sys; print(".".join(map(str,sys.version_info[:3]))); print(int(importlib.util.find_spec("pytest") is not None),int(importlib.util.find_spec("coverage") is not None),int(importlib.util.find_spec("pytest_cov") is not None),int(importlib.util.find_spec("xdist") is not None))`
	cmd := proc.Hide(exec.CommandContext(ctx, python, "-c", code))
	cmd.Dir = os.TempDir()
	cmd.Env = replaceEnv(os.Environ(), "PYTHONPATH", "")
	cmd.Env = replaceEnv(cmd.Env, "PYTHONDONTWRITEBYTECODE", "1")
	proc.ConfigureProcessTreeKill(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", false, false, false, false, err
	}
	lines := strings.Fields(string(out))
	if len(lines) < 5 {
		return "", false, false, false, false, errors.New("short interpreter probe")
	}
	return lines[0], lines[1] == "1", lines[2] == "1", lines[3] == "1", lines[4] == "1", nil
}

func pythonEnv(worktree string, p pythonProject) []string {
	env := os.Environ()
	paths := []string{}
	for _, s := range p.sources {
		paths = append(paths, filepath.Join(worktree, filepath.FromSlash(s)))
	}
	old := os.Getenv("PYTHONPATH")
	if old != "" {
		paths = append(paths, strings.Split(old, string(os.PathListSeparator))...)
	}
	env = replaceEnv(env, "PYTHONPATH", strings.Join(uniquePaths(paths), string(os.PathListSeparator)))
	env = replaceEnv(env, "PYTHONDONTWRITEBYTECODE", "1")
	for _, key := range []string{"PYTEST_ADDOPTS", "COVERAGE_RCFILE", "COVERAGE_PROCESS_START"} {
		env = replaceEnv(env, key, "")
	}
	return env
}
func replaceEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := env[:0]
	for _, v := range env {
		if !strings.HasPrefix(strings.ToUpper(v), strings.ToUpper(prefix)) {
			out = append(out, v)
		}
	}
	return append(out, prefix+value)
}

func uniquePaths(paths []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		key := filepath.Clean(path)
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, path)
		}
	}
	return out
}

func verifyPythonProvenance(ctx context.Context, worktree string, p pythonProject, cfg PythonConfig) error {
	mods := map[string]bool{}
	for _, file := range p.production {
		rel := pythonProjectRelative(p.root, file)
		for _, source := range p.sources {
			local := pythonProjectRelative(p.root, source)
			if local != "." && strings.HasPrefix(rel, local+"/") {
				rel = strings.TrimPrefix(rel, local+"/")
				break
			}
		}
		parts := strings.Split(strings.TrimSuffix(rel, ".py"), "/")
		if parts[len(parts)-1] == "__init__" {
			parts = parts[:len(parts)-1]
		}
		if len(parts) > 0 && parts[0] != "." {
			mods[strings.Split(parts[0], ".")[0]] = true
		}
	}
	var names []string
	for n := range mods {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return errors.New("no top-level production modules")
	}
	code := `import importlib.util,os,sys; root=os.path.normcase(os.path.realpath(sys.argv[1])); names=sys.argv[2:]; bad=[]
def inside(p):
 try: return os.path.commonpath([root,os.path.normcase(os.path.realpath(p))])==root
 except ValueError: return False
for n in names:
 s=importlib.util.find_spec(n)
 if s is None: bad.append(n+" (not importable)"); continue
 loc=list(s.submodule_search_locations or [])
 paths=loc or ([s.origin] if s.origin else [])
 if not paths or any(not inside(p) for p in paths): bad.append(n+" (resolved outside worktree)")
if bad: print("\n".join(bad)); sys.exit(3)`
	args := append([]string{"-c", code, filepath.Join(worktree, filepath.FromSlash(p.root))}, names...)
	cmd := proc.Hide(exec.CommandContext(ctx, cfg.Interpreter, args...))
	cmd.Dir = filepath.Join(worktree, filepath.FromSlash(p.root))
	cmd.Env = pythonEnv(worktree, p)
	proc.ConfigureProcessTreeKill(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return errors.New("Python production provenance failed: " + shortReason(strings.TrimSpace(string(out))))
	}
	return nil
}

func runPythonEvidence(ctx context.Context, p pythonProject, cfg PythonConfig, worktree string, timeout time.Duration) Evidence {
	result := Unknown("python", p.root, PythonFlags)
	result.Python = &cfg
	if len(p.production) == 0 {
		result.Reason = "no tracked Python production files"
		return result
	}
	started := time.Now()
	data, passed, junit, err := executePython(ctx, worktree, p, cfg, timeout, nil)
	result.Duration = time.Since(started)
	if err != nil {
		result.Reason = shortReason(err.Error())
		return result
	}
	expected := make([]string, 0, len(p.production))
	for _, file := range p.production {
		expected = append(expected, pythonProjectRelative(p.root, file))
	}
	c, lines, _, err := parsePythonJSON(data, filepath.Join(worktree, filepath.FromSlash(p.root)), expected)
	if err != nil {
		result.Reason = "invalid Python coverage JSON: " + shortReason(err.Error())
		return result
	}
	h := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	result.Counts = c
	result.Status = "measured"
	result.Raw = string(data)
	result.Tests = passed
	result.JSONOutput = string(junit)
	result.LinesHash = fmt.Sprintf("%x", h[:])
	return result
}

type junitSuites struct {
	XMLName xml.Name     `xml:"testsuites"`
	Suites  []junitSuite `xml:"testsuite"`
}
type junitSuite struct {
	Cases  []junitCase  `xml:"testcase"`
	Suites []junitSuite `xml:"testsuite"`
}
type junitCase struct {
	File    string    `xml:"file,attr"`
	Class   string    `xml:"classname,attr"`
	Name    string    `xml:"name,attr"`
	Failure *struct{} `xml:"failure"`
	Error   *struct{} `xml:"error"`
	Skipped *struct{} `xml:"skipped"`
}

func executePython(ctx context.Context, worktree string, p pythonProject, cfg PythonConfig, timeout time.Duration, files []string) ([]byte, []string, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := verifyPythonProvenance(ctx, worktree, p, cfg); err != nil {
		return nil, nil, nil, err
	}
	scratch, err := os.MkdirTemp("", "purser-python-coverage-")
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	root := filepath.Join(worktree, filepath.FromSlash(p.root))
	rc := filepath.Join(scratch, "coverage.rc")
	cov := filepath.Join(scratch, "coverage.json")
	junit := filepath.Join(scratch, "junit.xml")
	db := filepath.Join(scratch, ".coverage")
	var source []string
	for _, s := range p.sources {
		source = append(source, pythonProjectRelative(p.root, s))
	}
	text := "[run]\nbranch = false\nrelative_files = true\nsource =\n"
	for _, s := range source {
		text += "    " + filepath.ToSlash(s) + "\n"
	}
	text += "\n[report]\ninclude_namespace_packages = true\ninclude =\n"
	for _, s := range p.production {
		text += "    " + filepath.ToSlash(pythonProjectRelative(p.root, s)) + "\n"
	}
	if err = os.WriteFile(rc, []byte(text), 0600); err != nil {
		return nil, nil, nil, err
	}
	args := append([]string{"-m", "coverage", "run", "--rcfile=" + rc}, pythonTestArgs(worktree, p, cfg)...)
	args = append(args, "--junitxml="+junit, "--basetemp="+filepath.Join(scratch, "pytest-tmp"))
	for _, file := range files {
		args = append(args, pythonProjectRelative(p.root, file))
	}
	cmd := proc.Hide(exec.CommandContext(ctx, cfg.Interpreter, args...))
	cmd.Dir = root
	cmd.Env = pythonEnv(worktree, p)
	cmd.Env = replaceEnv(cmd.Env, "COVERAGE_FILE", db)
	proc.ConfigureProcessTreeKill(cmd)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		tests := readJUnit(junit, ctx, worktree, p)
		if tests != "" {
			return nil, nil, nil, fmt.Errorf("Python test failed: %s", tests)
		}
		return nil, nil, nil, fmt.Errorf("Python test run failed: %s", shortReason(strings.TrimSpace(string(out))))
	}
	args = []string{"-m", "coverage", "json", "--rcfile=" + rc, "-o", cov}
	cmd = proc.Hide(exec.CommandContext(ctx, cfg.Interpreter, args...))
	cmd.Dir = root
	cmd.Env = pythonEnv(worktree, p)
	cmd.Env = replaceEnv(cmd.Env, "COVERAGE_FILE", db)
	proc.ConfigureProcessTreeKill(cmd)
	reportOut, err := cmd.CombinedOutput()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("coverage.py JSON report failed: %s; pytest output: %s", shortReason(strings.TrimSpace(string(reportOut))), shortReason(strings.TrimSpace(string(out))))
	}
	window := 2 * time.Second
	if d, ok := ctx.Deadline(); ok && time.Until(d) < window {
		window = time.Until(d)
	}
	var data, jdata []byte
	err = fsretry.Retry(func() error { data, err = os.ReadFile(cov); return err }, window)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("coverage.py JSON unavailable: %w", err)
	}
	err = fsretry.Retry(func() error { jdata, err = os.ReadFile(junit); return err }, window)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("JUnit XML unavailable: %w", err)
	}
	passed, fail, skipped, caseErr := parseJUnitDetails(jdata, worktree, p, files)
	if caseErr != nil {
		return nil, nil, jdata, caseErr
	}
	if fail != "" {
		return nil, passed, jdata, fmt.Errorf("Python test failed: %s", fail)
	}
	if len(files) > 0 && skipped != "" {
		return nil, passed, jdata, fmt.Errorf("targeted Python test did not pass: %s", skipped)
	}
	if len(passed) == 0 {
		if skipped != "" {
			return nil, nil, jdata, fmt.Errorf("Python tests did not pass: %s", skipped)
		}
		return nil, nil, jdata, errors.New("Python test run reported no passing test identities")
	}
	expected := make([]string, 0, len(p.production))
	for _, file := range p.production {
		expected = append(expected, pythonProjectRelative(p.root, file))
	}
	if _, _, _, err := parsePythonJSON(data, root, expected); err != nil {
		return nil, passed, jdata, err
	}
	return data, passed, jdata, nil
}

func readJUnit(path string, ctx context.Context, worktree string, p pythonProject) string {
	var b []byte
	w := time.Second
	if d, ok := ctx.Deadline(); ok && time.Until(d) < w {
		w = time.Until(d)
	}
	_ = fsretry.Retry(func() error { var e error; b, e = os.ReadFile(path); return e }, w)
	_, fail, _, _ := parseJUnitDetails(b, worktree, p, nil)
	return fail
}
func parseJUnitDetails(data []byte, worktree string, p pythonProject, allowed []string) ([]string, string, string, error) {
	var suites junitSuites
	if err := xml.Unmarshal(data, &suites); err != nil {
		return nil, "", "", fmt.Errorf("invalid JUnit XML: %w", err)
	}
	allow := map[string]bool{}
	for _, f := range allowed {
		key := filepath.ToSlash(filepath.Clean(f))
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		allow[key] = true
	}
	var passed []string
	var failure string
	var skipped string
	root := filepath.Join(worktree, filepath.FromSlash(p.root))
	var walk func([]junitSuite) error
	walk = func(ss []junitSuite) error {
		for _, s := range ss {
			for _, c := range s.Cases {
				if c.Name == "" {
					return errors.New("JUnit case has no name")
				}
				file := c.File
				if file == "" {
					return fmt.Errorf("JUnit case %s has no file identity", c.Name)
				}
				if filepath.IsAbs(file) {
					rel, e := filepath.Rel(root, file)
					if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						return fmt.Errorf("JUnit case %s is outside worktree", c.Name)
					}
					file = rel
				}
				file = filepath.ToSlash(filepath.Clean(file))
				if file == ".." || strings.HasPrefix(file, "../") {
					return fmt.Errorf("JUnit case %s is outside project", c.Name)
				}
				repoFile := pythonRepoPath(p.root, file)
				for _, nested := range p.nested {
					if withinPythonDir(nested, repoFile) {
						return fmt.Errorf("JUnit case %s belongs to nested project", c.Name)
					}
				}
				allowedKey := repoFile
				if runtime.GOOS == "windows" {
					allowedKey = strings.ToLower(allowedKey)
				}
				if len(allow) > 0 && !allow[allowedKey] {
					return fmt.Errorf("JUnit reported case outside targeted files: %s", file)
				}
				id := file + "/" + c.Class + "/" + c.Name
				if c.Failure != nil || c.Error != nil {
					if failure == "" {
						failure = id
					}
					continue
				}
				if c.Skipped != nil {
					if skipped == "" {
						skipped = id
					}
					continue
				}
				passed = append(passed, id)
			}
			if err := walk(s.Suites); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(suites.Suites); err != nil {
		return nil, "", "", err
	}
	passed = uniqueSorted(passed)
	return passed, failure, skipped, nil
}

func pythonProjectRelative(project, file string) string {
	file = filepath.ToSlash(filepath.Clean(file))
	project = filepath.ToSlash(filepath.Clean(project))
	if project != "." && len(file) == len(project) && withinPythonDir(project, file) {
		return "."
	}
	if project != "." && withinPythonDir(project, file) {
		return file[len(project)+1:]
	}
	return file
}

func pythonRepoPath(project, file string) string {
	project = filepath.ToSlash(filepath.Clean(project))
	file = filepath.ToSlash(filepath.Clean(file))
	if project == "." {
		return file
	}
	return filepath.ToSlash(filepath.Join(project, file))
}

// ValidatePythonTests statically verifies outcome checks in added Python tests.
func ValidatePythonTests(ctx context.Context, python string, files []string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if python == "" || len(files) == 0 {
		return errors.New("Python interpreter and test files are required")
	}
	code := `import ast,sys
funcs=(ast.FunctionDef,ast.AsyncFunctionDef)
def dotted(n):
 if isinstance(n,ast.Name): return aliases.get(n.id,n.id)
 if isinstance(n,ast.Attribute): return dotted(n.value)+"."+n.attr
 return ""
def nodes(n):
 for child in ast.iter_child_nodes(n):
  if isinstance(child,funcs+(ast.ClassDef,)): continue
  yield child
  yield from nodes(child)
def constant(n):
 try: ast.literal_eval(n); return True
 except (ValueError,TypeError,SyntaxError): return False
def outcome(n):
 if isinstance(n,ast.Assert): return not constant(n.test)
 if not isinstance(n,ast.Call): return False
 name=dotted(n.func)
 return name in ("pytest.raises","pytest.warns","pytest.fail","self.fail") or name.startswith("self.assert")
def skip(n):
 name=dotted(n.func if isinstance(n,ast.Call) else n)
 return name in ("pytest.skip","pytest.mark.skip","pytest.mark.skipif","pytest.mark.xfail","unittest.expectedFailure","self.skipTest") or name.startswith("unittest.skip")
for path in sys.argv[1:]:
 try:
  with open(path,encoding="utf-8-sig") as f: tree=ast.parse(f.read(),filename=path)
 except Exception as e: print(path+": parse failed: "+str(e));sys.exit(2)
 aliases={}
 for n in ast.walk(tree):
  if isinstance(n,ast.Import):
   for a in n.names:
    if a.name in ("pytest","unittest"): aliases[a.asname or a.name]=a.name
  if isinstance(n,ast.ImportFrom) and n.module in ("pytest","unittest"):
   for a in n.names: aliases[a.asname or a.name]=n.module+"."+a.name
 parents={child:n for n in ast.walk(tree) for child in ast.iter_child_nodes(n)}
 helpers=[n for n in ast.walk(tree) if isinstance(n,funcs)]
 good={n for n in helpers if any(outcome(x) for x in nodes(n))}
 bad={n for n in helpers if any(skip(x) for x in nodes(n))}
 def calls(n):
  scope=parents[n]
  for x in nodes(n):
   if not isinstance(x,ast.Call): continue
   name=dotted(x.func)
   owner=tree
   if name.startswith("self."): name=name[5:]; owner=scope
   for helper in helpers:
    if helper.name==name and parents[helper] is owner: yield helper
 for _ in helpers:
  old=(len(good),len(bad))
  for n in helpers:
   called=set(calls(n))
   if called & good: good.add(n)
   if called & bad: bad.add(n)
  if old==(len(good),len(bad)): break
 module_skip=any(isinstance(n,(ast.Assign,ast.AnnAssign)) and any(isinstance(x,ast.Name) and x.id=="pytestmark" for x in ast.walk(n)) and any(skip(x) for x in ast.walk(n)) for n in tree.body)
 for n in (n for n in ast.walk(tree) if isinstance(n,funcs) and n.name.startswith("test")):
  blocked=module_skip or n in bad
  parent=parents.get(n)
  while parent is not None:
   if isinstance(parent,ast.ClassDef): blocked=blocked or any(skip(x) for d in parent.decorator_list for x in ast.walk(d))
   parent=parents.get(parent)
  if blocked or n not in good: print(path+":"+n.name+" lacks an allowed outcome check or has a skip marker");sys.exit(3)`
	args := append([]string{"-I", "-c", code}, files...)
	cmd := proc.Hide(exec.CommandContext(ctx, python, args...))
	proc.ConfigureProcessTreeKill(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("Python test validation failed: %s", shortReason(strings.TrimSpace(string(out))))
	}
	return nil
}

// Package testcoverage measures executable source lines from local coverage
// artifacts. It never interprets Go's statement percentage as line coverage.
package testcoverage

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"purser-hook/internal/fsretry"
	"purser-hook/internal/proc"
)

const unknown = "unknown"

var coverPosition = regexp.MustCompile(`^([0-9]+)\.([0-9]+),([0-9]+)\.([0-9]+)$`)

type Counts struct {
	Covered    int
	Executable int
}

// Evidence binds counts to the exact measured scope and invocation contract.
type Evidence struct {
	Ecosystem   string
	Scope       string
	Flags       string
	Counts      Counts
	Status      string
	Reason      string
	GoPath      string
	LinesHash   string
	Tests       []string `json:"-"`
	NotMeasured []string
	Raw         string `json:"-"`
	Duration    time.Duration
	JSONOutput  string            `json:"-"`
	Python      *PythonConfig     `json:"python,omitempty"`
	JavaScript  *JavaScriptConfig `json:"javascript,omitempty"`
	Rust        *RustConfig       `json:"rust,omitempty"`
}

// PythonConfig preserves the paths and options needed to repeat a Python
// measurement in the same job worktree.
type PythonConfig struct {
	Interpreter string `json:"interpreter"`
	ProjectRoot string `json:"project_root"`
	PytestCov   bool   `json:"pytest_cov"`
	XDist       bool   `json:"xdist"`
}

// JavaScriptConfig records the package and Jest paths needed for a later targeted run.
type JavaScriptConfig struct {
	Node                string `json:"node"`
	JestEntry           string `json:"jest_entry"`
	PackageRoot         string `json:"package_root"`
	RepositoryRoot      string `json:"repository_root"`
	OwnCoveragePatterns bool   `json:"own_coverage_patterns"`
}

// RustConfig records the Cargo package needed for a later targeted run.
type RustConfig struct {
	Cargo    string `json:"cargo"`
	Crate    string `json:"crate"`
	Manifest string `json:"manifest"`
	Lock     string `json:"lock"`
}

func Unknown(ecosystem, scope, flags string) Evidence {
	return Evidence{Ecosystem: ecosystem, Scope: scope, Flags: flags, Status: unknown}
}

// ParseGoCover counts each source line intersected by a statement block once.
// A line is covered when any intersecting block has a positive execution count.
// This is a block-span line convention, not Go's statement coverage metric.
func ParseGoCover(data []byte, root string) (Counts, error) {
	counts, _, err := parseGoCover(data, root)
	return counts, err
}

// GoCoverLines returns the executable and covered source-line identities.
func GoCoverLines(data []byte, root string) (executable, covered []string, err error) {
	_, executable, covered, err = parseGoCoverLines(data, root)
	return
}

// AttributedGoGain counts lines covered in both targeted runs but not in the baseline.
func AttributedGoGain(before, first, second []byte, root string) (int, error) {
	_, baselineCovered, err := GoCoverLines(before, root)
	if err != nil {
		return 0, err
	}
	_, firstCovered, err := GoCoverLines(first, root)
	if err != nil {
		return 0, err
	}
	_, secondCovered, err := GoCoverLines(second, root)
	if err != nil {
		return 0, err
	}
	baseline, repeated := make(map[string]bool, len(baselineCovered)), make(map[string]bool, len(secondCovered))
	for _, line := range baselineCovered {
		baseline[line] = true
	}
	for _, line := range secondCovered {
		repeated[line] = true
	}
	gained := 0
	for _, line := range firstCovered {
		if repeated[line] && !baseline[line] {
			gained++
		}
	}
	return gained, nil
}

func parseGoCover(data []byte, root string) (Counts, []string, error) {
	counts, executable, _, err := parseGoCoverLines(data, root)
	return counts, executable, err
}

func parseGoCoverLines(data []byte, root string) (Counts, []string, []string, error) {
	lines := map[string]map[int]bool{}
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	first := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if first {
			first = false
			if line != "mode: set" && line != "mode: count" && line != "mode: atomic" {
				return Counts{}, nil, nil, fmt.Errorf("invalid coverprofile mode")
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return Counts{}, nil, nil, fmt.Errorf("malformed coverprofile block")
		}
		fileField := strings.Join(fields[:len(fields)-2], " ")
		separator := strings.LastIndex(fileField, ":")
		if separator <= 0 {
			return Counts{}, nil, nil, fmt.Errorf("malformed coverprofile span")
		}
		fileName, positions := fileField[:separator], fileField[separator+1:]
		match := coverPosition.FindStringSubmatch(positions)
		if match == nil {
			return Counts{}, nil, nil, fmt.Errorf("malformed coverprofile position")
		}
		var position [4]int
		for i := range position {
			n, err := strconv.Atoi(match[i+1])
			if err != nil || n < 1 {
				return Counts{}, nil, nil, fmt.Errorf("invalid coverprofile position")
			}
			position[i] = n
		}
		start, end := position[0], position[2]
		count, err3 := strconv.Atoi(fields[len(fields)-1])
		if end < start || (end == start && position[3] < position[1]) || count < 0 || err3 != nil {
			return Counts{}, nil, nil, fmt.Errorf("invalid coverprofile values")
		}
		statements, statementErr := strconv.Atoi(fields[len(fields)-2])
		if statementErr != nil || statements < 1 {
			return Counts{}, nil, nil, fmt.Errorf("invalid coverprofile statement count")
		}
		file := filepath.Clean(strings.ReplaceAll(fileName, "\\", "/"))
		if filepath.IsAbs(file) {
			rel, err := filepath.Rel(root, file)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return Counts{}, nil, nil, fmt.Errorf("coverprofile file outside scope")
			}
			file = rel
		}
		file = filepath.ToSlash(file)
		if lines[file] == nil {
			lines[file] = map[int]bool{}
		}
		for n := start; n <= end; n++ {
			if count > 0 {
				lines[file][n] = true
			} else if _, exists := lines[file][n]; !exists {
				lines[file][n] = false
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Counts{}, nil, nil, err
	}
	if first || len(lines) == 0 {
		return Counts{}, nil, nil, fmt.Errorf("incomplete coverprofile")
	}
	var result Counts
	var executable, covered []string
	for file, fileLines := range lines {
		for line, lineCovered := range fileLines {
			key := file + ":" + strconv.Itoa(line)
			executable = append(executable, key)
			result.Executable++
			if lineCovered {
				result.Covered++
				covered = append(covered, key)
			}
		}
	}
	if result.Executable == 0 {
		return Counts{}, nil, nil, fmt.Errorf("empty coverprofile scope")
	}
	sort.Strings(executable)
	sort.Strings(covered)
	return result, executable, covered, nil
}

func ParseLCOV(data []byte) (Counts, error) {
	c, _, _, err := parseLCOV(data)
	return c, err
}

func parseLCOV(data []byte) (Counts, []string, []string, error) {
	seen := map[string]int{}
	file := ""
	var record map[int]bool
	lf, lh := -1, -1
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "SF:"):
			if file != "" {
				return Counts{}, nil, nil, fmt.Errorf("unterminated LCOV source")
			}
			file = strings.TrimPrefix(line, "SF:")
			if file == "" {
				return Counts{}, nil, nil, fmt.Errorf("empty LCOV source")
			}
			record = map[int]bool{}
			lf, lh = -1, -1
		case strings.HasPrefix(line, "DA:"):
			if file == "" {
				return Counts{}, nil, nil, fmt.Errorf("LCOV line outside source")
			}
			parts := strings.Split(strings.TrimPrefix(line, "DA:"), ",")
			if len(parts) < 2 {
				return Counts{}, nil, nil, fmt.Errorf("malformed LCOV line")
			}
			n, e1 := strconv.Atoi(parts[0])
			count, e2 := strconv.Atoi(parts[1])
			if e1 != nil || e2 != nil || n < 1 || count < 0 {
				return Counts{}, nil, nil, fmt.Errorf("invalid LCOV line values")
			}
			key := filepath.ToSlash(filepath.Clean(file)) + ":" + strconv.Itoa(n)
			if old, ok := seen[key]; ok && old != count {
				return Counts{}, nil, nil, fmt.Errorf("conflicting LCOV duplicate")
			}
			seen[key] = count
			record[n] = count > 0
		case strings.HasPrefix(line, "LF:") || strings.HasPrefix(line, "LH:"):
			n, err := strconv.Atoi(line[3:])
			if file == "" || err != nil || n < 0 {
				return Counts{}, nil, nil, fmt.Errorf("invalid LCOV totals")
			}
			declared := &lf
			if strings.HasPrefix(line, "LH:") {
				declared = &lh
			}
			if *declared != -1 {
				return Counts{}, nil, nil, fmt.Errorf("duplicate LCOV total")
			}
			*declared = n
		case line == "end_of_record":
			if file == "" {
				return Counts{}, nil, nil, fmt.Errorf("LCOV record without source")
			}
			hits := 0
			for _, covered := range record {
				if covered {
					hits++
				}
			}
			if lf != len(record) || lh != hits {
				return Counts{}, nil, nil, fmt.Errorf("incomplete LCOV record: DA disagrees with LF/LH")
			}
			file = ""
		case line == "" || strings.HasPrefix(line, "BRDA:") || strings.HasPrefix(line, "BRF:") || strings.HasPrefix(line, "BRH:") || strings.HasPrefix(line, "FN:") || strings.HasPrefix(line, "FNDA:") || strings.HasPrefix(line, "FNF:") || strings.HasPrefix(line, "FNH:") || strings.HasPrefix(line, "TN:"):
			// Other valid LCOV records do not contribute executable-line counts.
		default:
			return Counts{}, nil, nil, fmt.Errorf("malformed LCOV record")
		}
	}
	if file != "" || len(seen) == 0 {
		return Counts{}, nil, nil, fmt.Errorf("incomplete LCOV evidence")
	}
	var c Counts
	var executable, covered []string
	for _, n := range seen {
		c.Executable++
		if n > 0 {
			c.Covered++
		}
	}
	for key, n := range seen {
		executable = append(executable, key)
		if n > 0 {
			covered = append(covered, key)
		}
	}
	sort.Strings(executable)
	sort.Strings(covered)
	return c, executable, covered, nil
}

func parsePythonJSON(data []byte, root string, expected []string) (Counts, []string, []string, error) {
	var report struct {
		Files map[string]struct {
			Executed []int `json:"executed_lines"`
			Missing  []int `json:"missing_lines"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &report); err != nil || len(report.Files) == 0 {
		return Counts{}, nil, nil, fmt.Errorf("malformed or incomplete coverage.py JSON")
	}
	expectedSet := map[string]bool{}
	for _, file := range expected {
		file = filepath.ToSlash(filepath.Clean(file))
		if runtime.GOOS == "windows" {
			file = strings.ToLower(file)
		}
		expectedSet[file] = true
	}
	seen := map[string]bool{}
	files := map[string]bool{}
	for name, f := range report.Files {
		if name == "" || f.Executed == nil || f.Missing == nil {
			return Counts{}, nil, nil, fmt.Errorf("incomplete coverage.py source data")
		}
		clean := filepath.Clean(filepath.FromSlash(strings.ReplaceAll(name, "\\", "/")))
		if filepath.IsAbs(clean) {
			if root == "" {
				return Counts{}, nil, nil, fmt.Errorf("absolute coverage.py source outside scope")
			}
			var err error
			clean, err = filepath.Rel(root, clean)
			if err != nil || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				return Counts{}, nil, nil, fmt.Errorf("coverage.py source outside scope")
			}
		}
		file := filepath.ToSlash(clean)
		if file == ".." || strings.HasPrefix(file, "../") {
			return Counts{}, nil, nil, fmt.Errorf("coverage.py source outside scope")
		}
		if runtime.GOOS == "windows" {
			file = strings.ToLower(file)
		}
		if files[file] {
			return Counts{}, nil, nil, fmt.Errorf("duplicate coverage.py source %s", file)
		}
		files[file] = true
		fileLines := map[int]bool{}
		for _, n := range f.Executed {
			if _, duplicate := fileLines[n]; n < 1 || duplicate {
				return Counts{}, nil, nil, fmt.Errorf("invalid executed line")
			}
			fileLines[n] = true
		}
		for _, n := range f.Missing {
			if _, duplicate := fileLines[n]; n < 1 || duplicate {
				return Counts{}, nil, nil, fmt.Errorf("invalid missing line")
			}
			fileLines[n] = false
		}
		for n, hit := range fileLines {
			seen[file+":"+strconv.Itoa(n)] = hit
		}
	}
	if len(expectedSet) > 0 {
		for file := range expectedSet {
			if !files[file] {
				return Counts{}, nil, nil, fmt.Errorf("coverage.py omitted production file %s", file)
			}
		}
		for file := range files {
			if !expectedSet[file] {
				return Counts{}, nil, nil, fmt.Errorf("coverage.py included unexpected file %s", file)
			}
		}
	}
	var c Counts
	var executable, covered []string
	for id, hit := range seen {
		executable = append(executable, id)
		c.Executable++
		if hit {
			covered = append(covered, id)
			c.Covered++
		}
	}
	if c.Executable == 0 {
		return Counts{}, nil, nil, fmt.Errorf("empty coverage.py scope")
	}
	sort.Strings(executable)
	sort.Strings(covered)
	return c, executable, covered, nil
}

// AttributedPythonGain counts lines covered by both targeted runs and absent
// from the baseline.
func AttributedPythonGain(before, first, second []byte) (int, error) {
	_, _, baseline, err := parsePythonJSON(before, "", nil)
	if err != nil {
		return 0, err
	}
	_, _, a, err := parsePythonJSON(first, "", nil)
	if err != nil {
		return 0, err
	}
	_, _, b, err := parsePythonJSON(second, "", nil)
	if err != nil {
		return 0, err
	}
	base, twice := map[string]bool{}, map[string]bool{}
	for _, id := range baseline {
		base[id] = true
	}
	for _, id := range b {
		twice[id] = true
	}
	n := 0
	for _, id := range a {
		if twice[id] && !base[id] {
			n++
		}
	}
	return n, nil
}

// MeasureProject selects Go, Python, JavaScript, then Rust projects when trusted.
func MeasureProject(ctx context.Context, worktree, repository string, trusted bool, timeout time.Duration, target float64) Evidence {
	measureRust := func(ctx context.Context, worktree, _ string, timeout time.Duration, target float64) Evidence {
		return MeasureRustPackage(ctx, worktree, timeout, target)
	}
	return measureProject(ctx, worktree, repository, trusted, timeout, target, measureGoModule, MeasurePythonProject, MeasureJavaScriptPackage, measureRust)
}

func measureProject(ctx context.Context, worktree, repository string, trusted bool, timeout time.Duration, target float64,
	measureGo func(context.Context, string, time.Duration, float64) (Evidence, bool),
	measurePython, measureJavaScript, measureRust func(context.Context, string, string, time.Duration, float64) Evidence,
) Evidence {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	goEvidence, goCandidates := measureGo(ctx, worktree, timeout, target)
	if goEvidence.Status == "measured" {
		return goEvidence
	}
	projects, err := discoverPythonProjects(ctx, worktree)
	pythonEvidence := goEvidence
	if err != nil || len(projects) > 0 {
		reasons := append([]string(nil), goEvidence.NotMeasured...)
		reasons = append(reasons, "Go: "+shortReason(goEvidence.Reason))
		pythonEvidence = Unknown("python", "", PythonFlags)
		if err != nil {
			pythonEvidence.Reason = "Python project discovery failed: " + shortReason(err.Error())
		} else if !trusted {
			pythonEvidence.Reason = "Python measurement needs the project to be trusted"
		} else {
			remaining := timeout
			if deadline, ok := ctx.Deadline(); ok {
				remaining = time.Until(deadline)
			}
			pythonEvidence = measurePython(ctx, worktree, repository, remaining, target)
		}
		pythonEvidence.NotMeasured = boundedReasons(append(reasons, pythonEvidence.NotMeasured...))
		if pythonEvidence.Status == "measured" {
			return pythonEvidence
		}
	}
	packages, jsErr := discoverJSPackages(ctx, worktree)
	jsPresent := jsErr != nil || len(packages) > 0
	jsEvidence := pythonEvidence
	if jsPresent {
		reasons := append([]string(nil), pythonEvidence.NotMeasured...)
		if pythonEvidence.Ecosystem == "python" {
			reasons = append(reasons, "Python: "+shortReason(pythonEvidence.Reason))
		} else {
			reasons = append(reasons, "Go: "+shortReason(goEvidence.Reason))
		}
		jsEvidence = Unknown("javascript", "", JavaScriptFlags)
		if jsErr != nil {
			jsEvidence.Reason = "JavaScript project discovery failed: " + shortReason(jsErr.Error())
		} else if !trusted {
			jsEvidence.Reason = "JavaScript measurement needs the project to be trusted"
		} else {
			remaining := timeout
			if deadline, ok := ctx.Deadline(); ok {
				remaining = time.Until(deadline)
			}
			jsEvidence = measureJavaScript(ctx, worktree, repository, remaining, target)
		}
		jsEvidence.NotMeasured = boundedReasons(append(reasons, jsEvidence.NotMeasured...))
		if jsEvidence.Status == "measured" {
			return jsEvidence
		}
	}
	rustPackages, rustErr := discoverRustPackages(ctx, worktree)
	rustPresent := rustErr != nil || len(rustPackages) > 0
	if !jsPresent && !rustPresent {
		if pythonEvidence.Ecosystem == "go" {
			return pythonEvidence
		}
		if pythonEvidence.Status == "target_reached" && (goEvidence.Status == "target_reached" || !goCandidates) {
			return pythonEvidence
		}
		return unknownProjectEvidence(goEvidence, pythonEvidence)
	}
	if jsPresent && !rustPresent {
		if jsEvidence.Status == "target_reached" && (goEvidence.Status == "target_reached" || !goCandidates) && (pythonEvidence.Ecosystem != "python" || pythonEvidence.Status == "target_reached") {
			return jsEvidence
		}
		return unknownProjectEvidence(goEvidence, pythonEvidence, jsEvidence)
	}
	reasons := append([]string(nil), jsEvidence.NotMeasured...)
	if jsEvidence.Ecosystem == "javascript" {
		reasons = append(reasons, "JavaScript: "+shortReason(jsEvidence.Reason))
	} else if pythonEvidence.Ecosystem == "python" {
		reasons = append(reasons, "Python: "+shortReason(pythonEvidence.Reason))
	} else {
		reasons = append(reasons, "Go: "+shortReason(goEvidence.Reason))
	}
	rustEvidence := Unknown("rust", "", RustFlags)
	if rustErr != nil {
		rustEvidence.Reason = "Rust project discovery failed: " + shortReason(rustErr.Error())
	} else if !trusted {
		rustEvidence.Reason = "Rust measurement needs the project to be trusted"
	} else {
		remaining := timeout
		if deadline, ok := ctx.Deadline(); ok {
			remaining = time.Until(deadline)
		}
		rustEvidence = measureRust(ctx, worktree, repository, remaining, target)
	}
	rustEvidence.NotMeasured = boundedReasons(append(reasons, rustEvidence.NotMeasured...))
	if rustEvidence.Status == "measured" {
		return rustEvidence
	}
	if jsPresent {
		if rustEvidence.Status == "target_reached" && (goEvidence.Status == "target_reached" || !goCandidates) && (pythonEvidence.Ecosystem != "python" || pythonEvidence.Status == "target_reached") && jsEvidence.Status == "target_reached" {
			return rustEvidence
		}
		return unknownProjectEvidence(goEvidence, pythonEvidence, jsEvidence, rustEvidence)
	}
	if rustEvidence.Status == "target_reached" && (goEvidence.Status == "target_reached" || !goCandidates) && (pythonEvidence.Ecosystem != "python" || pythonEvidence.Status == "target_reached") {
		return rustEvidence
	}
	return unknownProjectEvidence(goEvidence, pythonEvidence, rustEvidence)
}

func unknownProjectEvidence(evidence ...Evidence) Evidence {
	last := evidence[len(evidence)-1]
	reasons := append([]string(nil), last.NotMeasured...)
	reasons = append(reasons, last.Ecosystem+": "+shortReason(last.Reason))
	result := Unknown(last.Ecosystem, "", last.Flags)
	result.NotMeasured = boundedReasons(reasons)
	result.Reason = "no usable project below target: " + strings.Join(result.NotMeasured, "; ")
	return result
}

// MeasureAfter repeats the selected ecosystem measurement in a changed worktree.
func MeasureAfter(ctx context.Context, worktree string, before Evidence, timeout time.Duration) Evidence {
	switch before.Ecosystem {
	case "go":
		return MeasureGoModuleAt(ctx, filepath.Join(worktree, filepath.FromSlash(before.Scope)), before.Scope, before.GoPath, timeout, before.NotMeasured)
	case "python":
		return MeasurePythonProjectAt(ctx, worktree, before, timeout)
	case "javascript":
		return MeasureJavaScriptPackageAt(ctx, worktree, before, timeout)
	case "rust":
		return MeasureRustPackageAt(ctx, worktree, before, timeout)
	default:
		result := Unknown(before.Ecosystem, before.Scope, before.Flags)
		result.Reason = "unsupported maintenance measurement ecosystem"
		return result
	}
}

// MeasureAddedTests runs only the host-selected added tests for the measured ecosystem.
func MeasureAddedTests(ctx context.Context, worktree string, before Evidence, files []string, timeout time.Duration) ([]byte, []string, error) {
	switch before.Ecosystem {
	case "go":
		return MeasureGoTests(ctx, filepath.Join(worktree, filepath.FromSlash(before.Scope)), before.GoPath, files, timeout)
	case "python":
		return MeasurePythonTests(ctx, worktree, before, files, timeout)
	case "javascript":
		return MeasureJavaScriptTests(ctx, worktree, before, files, timeout)
	case "rust":
		return MeasureRustTests(ctx, worktree, before, files, timeout)
	default:
		return nil, nil, errors.New("unsupported maintenance measurement ecosystem")
	}
}

// AttributedGain dispatches coverage attribution using the recorded ecosystem.
func AttributedGain(evidence Evidence, before, first, second []byte, root string) (int, error) {
	switch evidence.Ecosystem {
	case "go":
		return AttributedGoGain(before, first, second, root)
	case "python":
		return AttributedPythonGain(before, first, second)
	case "javascript":
		return AttributedJavaScriptGain(before, first, second)
	case "rust":
		return AttributedRustGain(before, first, second)
	default:
		return 0, errors.New("unsupported maintenance measurement ecosystem")
	}
}

const GoFlags = "go test -count=1 -timeout=0 -coverprofile -mod=readonly; GOTOOLCHAIN=local; GOPROXY=off; GOSUMDB=off"

// MeasureGoModule measures Go modules in repository path order and
// returns the first usable module that is below target.
func MeasureGoModule(ctx context.Context, root string, timeout time.Duration, target float64) Evidence {
	result, _ := measureGoModule(ctx, root, timeout, target)
	return result
}

func measureGoModule(ctx context.Context, root string, timeout time.Duration, target float64) (Evidence, bool) {
	result := Unknown("go", "", GoFlags)
	if timeout <= 0 {
		result.Reason = "maintenance deadline expired before Go module selection"
		return result, true
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	absRoot, err := filepath.Abs(root)
	if err != nil {
		result.Reason = "repository path cannot be resolved"
		return result, true
	}
	goPath, err := exec.LookPath("go")
	if err != nil {
		result.Reason = "Go executable is unavailable"
		return result, true
	}
	goPath, err = filepath.Abs(goPath)
	if err != nil {
		result.Reason = "Go executable path cannot be resolved"
		return result, true
	}
	var modules []string
	var other []string
	var goSources []string
	err = filepath.WalkDir(absRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", ".tmp", "testdata", "vendor", "node_modules", ".venv", "__pycache__":
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			other = append(other, "symlink:"+relativePath(absRoot, path))
			return nil
		}
		if entry.Name() == "go.mod" {
			modules = append(modules, filepath.Dir(path))
			return nil
		}
		switch entry.Name() {
		case "package.json", "pyproject.toml", "setup.cfg", "Cargo.toml":
			other = append(other, relativePath(absRoot, path))
			return nil
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".go":
			goSources = append(goSources, path)
		case ".py", ".pyw", ".pyi", ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts", ".vue", ".svelte", ".rs", ".rb", ".java", ".kt", ".c", ".cc", ".cpp", ".h", ".hpp", ".s", ".cs", ".php", ".swift", ".lua", ".bash", ".zsh", ".ps1", ".bat", ".cmd", ".sh":
			other = append(other, relativePath(absRoot, path))
		case "":
			f, openErr := os.Open(path)
			if openErr != nil {
				return openErr
			}
			var prefix [2]byte
			n, readErr := f.Read(prefix[:])
			closeErr := f.Close()
			if readErr != nil && readErr != io.EOF {
				return readErr
			}
			if closeErr != nil {
				return closeErr
			}
			if n == 2 && string(prefix[:]) == "#!" {
				other = append(other, relativePath(absRoot, path))
			}
		}
		return nil
	})
	if err != nil {
		result.Reason = "repository inventory failed: " + err.Error()
		return result, true
	}
	for i := range other {
		other[i] = filepath.ToSlash(other[i])
	}
	sort.Strings(other)
	result.NotMeasured = other
	sort.Slice(modules, func(i, j int) bool {
		actualFirst, actualSecond := filepath.ToSlash(modules[i]), filepath.ToSlash(modules[j])
		first, second := actualFirst, actualSecond
		if runtime.GOOS == "windows" {
			first, second = strings.ToLower(first), strings.ToLower(second)
		}
		if first == second {
			return actualFirst < actualSecond
		}
		return first < second
	})
	if len(modules) == 0 {
		result.NotMeasured = nil
		result.Reason = "no Go modules found"
		return result, len(goSources) != 0
	}
	var reasons []string
	measuredAtTarget := 0
	var lastDuration time.Duration
	for _, module := range modules {
		if ctx.Err() != nil || timeout <= 0 {
			break
		}
		remaining := timeout
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < remaining {
			remaining = time.Until(deadline)
		}
		minimum := time.Minute + 30*time.Second + lastDuration*3/2
		if target > 0 && remaining < minimum {
			reasons = append(reasons, relativePath(absRoot, module)+" (insufficient time for baseline, worker, and verification)")
			break
		}
		moduleRel := relativePath(absRoot, module)
		moduleOther := append([]string(nil), other...)
		for _, source := range goSources {
			rel, relErr := filepath.Rel(module, source)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || hasNestedModule(module, source, modules) {
				moduleOther = append(moduleOther, relativePath(absRoot, source))
			}
		}
		measured := MeasureGoModuleAt(ctx, module, moduleRel, goPath, remaining, summarizeUnmeasured(moduleOther))
		if measured.Duration > 0 {
			lastDuration = measured.Duration
		}
		if measured.Status != "measured" {
			if len(modules) == 1 {
				return measured, true
			}
			reasons = append(reasons, shortReason(moduleRel+" ("+measured.Reason+")"))
			continue
		}
		if target > 0 && 100*float64(measured.Counts.Covered)/float64(measured.Counts.Executable) >= target {
			measuredAtTarget++
			reasons = append(reasons, moduleRel+" (target already reached)")
			continue
		}
		measured.NotMeasured = boundedModuleReasons(measured.NotMeasured, reasons, modules, absRoot, module)
		return measured, true
	}
	if target > 0 && measuredAtTarget == len(modules) {
		result.Status = "target_reached"
		result.NotMeasured = boundedReasons(reasons)
		result.Reason = "maintenance coverage target already reached"
		return result, true
	}
	result.NotMeasured = boundedReasons(reasons)
	if ctx.Err() != nil {
		result.Reason = "maintenance deadline or cancellation stopped Go module selection"
	} else {
		result.Reason = "no usable Go module below target: " + strings.Join(result.NotMeasured, "; ")
	}
	return result, true
}

func hasNestedModule(module, source string, modules []string) bool {
	for _, nested := range modules {
		if nested == module {
			continue
		}
		rel, err := filepath.Rel(module, nested)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && (source == nested || strings.HasPrefix(source, nested+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

func shortReason(reason string) string {
	if reason == "" {
		return "baseline unavailable"
	}
	reason = strings.ReplaceAll(strings.ReplaceAll(reason, "\n", " "), "\r", " ")
	if len(reason) > 400 {
		end := 397
		for !utf8.RuneStart(reason[end]) {
			end--
		}
		return reason[:end] + "..."
	}
	return reason
}

func boundedReasons(reasons []string) []string {
	const limit = 8
	for i := range reasons {
		reasons[i] = shortReason(reasons[i])
	}
	if len(reasons) <= limit {
		return reasons
	}
	return append(append([]string(nil), reasons[:limit]...), fmt.Sprintf("... and %d more", len(reasons)-limit))
}

func boundedModuleReasons(existing, reasons []string, modules []string, root, selected string) []string {
	for _, module := range modules {
		if module != selected {
			found := false
			for _, reason := range reasons {
				if strings.HasPrefix(reason, relativePath(root, module)+" ") {
					found = true
					break
				}
			}
			if !found {
				reasons = append(reasons, relativePath(root, module)+" (not selected)")
			}
		}
	}
	return append(existing, boundedReasons(reasons)...)
}

// MeasureGoModuleAt reuses a previously selected module and resolved Go tool.
func MeasureGoModuleAt(ctx context.Context, module, scope, goPath string, timeout time.Duration, notMeasured []string) Evidence {
	result := Unknown("go", scope, GoFlags+"; GOWORK=off; -json")
	result.GoPath, result.NotMeasured = goPath, append([]string(nil), notMeasured...)
	if goPath == "" {
		result.Reason = "resolved Go executable is unavailable"
		return result
	}
	return runGoEvidence(ctx, module, scope, goPath, timeout, result)
}

// MeasureGoTests runs only the named top-level tests, grouped by exact package
// identity, and returns their combined coverprofile and passing identities.
func MeasureGoTests(ctx context.Context, module, goPath string, identities []string, timeout time.Duration) ([]byte, []string, error) {
	if timeout <= 0 || ctx.Err() != nil {
		return nil, nil, errors.New("maintenance deadline expired before targeted Go tests")
	}
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	groups := map[string][]string{}
	for _, identity := range identities {
		at := strings.LastIndexByte(identity, '/')
		if at <= 0 || at == len(identity)-1 || strings.Contains(identity[at+1:], "/") {
			return nil, nil, fmt.Errorf("invalid targeted Go test identity %q", identity)
		}
		groups[identity[:at]] = append(groups[identity[:at]], identity[at+1:])
	}
	packages := make([]string, 0, len(groups))
	for pkg := range groups {
		packages = append(packages, pkg)
	}
	sort.Strings(packages)
	var combined []byte
	mode := ""
	var passed []string
	for _, pkg := range packages {
		if deadlineCtx.Err() != nil {
			return nil, nil, deadlineCtx.Err()
		}
		names := uniqueSorted(groups[pkg])
		quoted := make([]string, len(names))
		for i, name := range names {
			quoted[i] = regexp.QuoteMeta(name)
		}
		scratch := filepath.Join(module, ".tmp", "testcoverage")
		if err := os.MkdirAll(scratch, 0700); err != nil {
			return nil, nil, err
		}
		profile, err := os.CreateTemp(scratch, "go-target-cover-*.out")
		if err != nil {
			return nil, nil, err
		}
		profilePath := profile.Name()
		if err = profile.Close(); err != nil {
			_ = os.Remove(profilePath)
			return nil, nil, err
		}
		args := []string{"test", "-json", "-count=1", "-timeout=0", "-coverprofile=" + profilePath, "-mod=readonly", "-run", "^(" + strings.Join(quoted, "|") + ")$", pkg}
		cmd := proc.Hide(exec.CommandContext(deadlineCtx, goPath, args...))
		cmd.Dir = module
		cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off")
		proc.ConfigureProcessTreeKill(cmd)
		output, runErr := cmd.Output()
		if runErr != nil {
			_ = os.Remove(profilePath)
			var stderr []byte
			if exit, ok := runErr.(*exec.ExitError); ok {
				stderr = exit.Stderr
			}
			return nil, nil, fmt.Errorf("targeted Go tests failed in %s: %s", pkg, goFailure(output, stderr, runErr))
		}
		decoder := json.NewDecoder(strings.NewReader(string(output)))
		for {
			var event struct{ Action, Package, Test string }
			err = decoder.Decode(&event)
			if err == io.EOF {
				break
			}
			if err != nil {
				_ = os.Remove(profilePath)
				return nil, nil, fmt.Errorf("targeted Go test emitted invalid JSON: %w", err)
			}
			if event.Action == "pass" && event.Test != "" && event.Package != "" && !strings.Contains(event.Test, "/") {
				passed = append(passed, event.Package+"/"+event.Test)
			}
		}
		var profileData []byte
		window := 2 * time.Second
		if deadline, ok := deadlineCtx.Deadline(); ok && time.Until(deadline) < window {
			window = time.Until(deadline)
		}
		err = fsretry.Retry(func() (readErr error) { profileData, readErr = os.ReadFile(profilePath); return readErr }, window)
		_ = os.Remove(profilePath)
		if err != nil {
			return nil, nil, fmt.Errorf("targeted Go coverage profile unavailable: %w", err)
		}
		if len(profileData) == 0 {
			return nil, nil, errors.New("targeted Go coverage profile is empty")
		}
		header, body, ok := strings.Cut(string(profileData), "\n")
		if !ok || (header != "mode: set" && header != "mode: count" && header != "mode: atomic") {
			return nil, nil, errors.New("invalid targeted Go coverage mode")
		}
		if len(combined) == 0 {
			mode = header
			combined = append(combined, profileData...)
		} else {
			if header != mode {
				return nil, nil, errors.New("targeted Go coverage mode changed")
			}
			combined = append(combined, []byte(body)...)
		}
	}
	passed = uniqueSorted(passed)
	if len(passed) != len(uniqueSorted(identities)) {
		return nil, passed, errors.New("one or more targeted Go tests did not pass")
	}
	return combined, passed, nil
}

func relativePath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

func runGoEvidence(ctx context.Context, module, scope, goPath string, timeout time.Duration, result Evidence) Evidence {
	if timeout <= 0 {
		result.Reason = "maintenance deadline expired before Go measurement"
		return result
	}
	abs, err := filepath.Abs(module)
	if err != nil {
		result.Reason = "Go module path cannot be resolved"
		return result
	}
	scratch := filepath.Join(abs, ".tmp", "testcoverage")
	if err = os.MkdirAll(scratch, 0700); err != nil {
		result.Reason = "coverage scratch unavailable: " + err.Error()
		return result
	}
	profile, err := os.CreateTemp(scratch, "go-cover-*.out")
	if err != nil {
		result.Reason = "coverage file unavailable: " + err.Error()
		return result
	}
	profilePath := profile.Name()
	if profile.Close() != nil {
		_ = os.Remove(profilePath)
		result.Reason = "coverage file cannot be closed"
		return result
	}
	defer os.Remove(profilePath)
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := []string{"test", "-json", "-count=1", "-timeout=0", "-coverprofile=" + profilePath, "-mod=readonly", "./..."}
	cmd := proc.Hide(exec.CommandContext(commandCtx, goPath, args...))
	cmd.Dir = abs
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off")
	proc.ConfigureProcessTreeKill(cmd)
	started := time.Now()
	output, runErr := cmd.Output()
	result.Duration = time.Since(started)
	if runErr != nil {
		var stderr []byte
		if exit, ok := runErr.(*exec.ExitError); ok {
			stderr = exit.Stderr
		}
		result.Reason = "Go module cannot run offline with GOWORK=off: " + goFailure(output, stderr, runErr)
		return result
	}
	var tests []string
	decoder := json.NewDecoder(strings.NewReader(string(output)))
	for {
		var event struct{ Action, Package, Test string }
		err = decoder.Decode(&event)
		if err == io.EOF {
			break
		}
		if err != nil {
			result.Reason = "Go test emitted invalid JSON: " + err.Error()
			return result
		}
		if event.Action == "pass" && event.Test != "" && event.Package != "" && !strings.ContainsAny(event.Test, "/ \t\r\n") {
			tests = append(tests, event.Package+"/"+event.Test)
		}
	}
	tests = uniqueSorted(tests)
	var data []byte
	window := 2 * time.Second
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < window {
		window = time.Until(deadline)
	}
	if err = fsretry.Retry(func() (readErr error) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		data, readErr = os.ReadFile(profilePath)
		return readErr
	}, window); err != nil {
		result.Reason = "coverage profile unavailable: " + err.Error()
		return result
	}
	counts, lines, err := parseGoCover(data, abs)
	if err != nil {
		result.Reason = "invalid Go coverage profile: " + err.Error()
		return result
	}
	if len(tests) == 0 {
		result.Reason = "Go coverage run reported no passing test identities"
		return result
	}
	result.Counts, result.Status, result.Raw, result.Tests, result.JSONOutput = counts, "measured", string(data), tests, string(output)
	hash := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	result.LinesHash = fmt.Sprintf("%x", hash[:])
	return result
}

func uniqueSorted(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

// Compatible checks whether two measurements cover the same executable lines.
func Compatible(before, after Evidence) bool {
	return before.Status == "measured" && after.Status == "measured" && before.Ecosystem == after.Ecosystem && before.Scope != "" && before.Scope == after.Scope && before.Flags != "" && before.Flags == after.Flags && before.Counts.Executable > 0 && before.Counts.Executable == after.Counts.Executable && before.Counts.Covered >= 0 && before.Counts.Covered <= before.Counts.Executable && after.Counts.Covered >= 0 && after.Counts.Covered <= after.Counts.Executable && (before.Ecosystem != "go" || before.LinesHash != "" && before.LinesHash == after.LinesHash && (before.GoPath == "" || before.GoPath == after.GoPath)) && (before.Ecosystem != "python" || before.LinesHash != "" && before.LinesHash == after.LinesHash) && (before.Ecosystem != "rust" || before.LinesHash != "" && before.LinesHash == after.LinesHash)
}

// summarizeUnmeasured keeps repository size out of durable job records.
func summarizeUnmeasured(paths []string) []string {
	counts := map[string]int{}
	for _, path := range paths {
		language := "Other"
		switch strings.ToLower(filepath.Ext(path)) {
		case ".ts", ".tsx", ".mts", ".cts":
			language = "TypeScript"
		case ".js", ".jsx", ".mjs", ".cjs":
			language = "JavaScript"
		case ".py", ".pyw", ".pyi":
			language = "Python"
		case ".go":
			language = "Go outside selected module"
		case ".rs":
			language = "Rust"
		case ".sh", ".bash", ".zsh", ".ps1", ".bat", ".cmd":
			language = "Shell scripts"
		}
		switch filepath.Base(path) {
		case "package.json":
			language = "JavaScript"
		case "pyproject.toml", "setup.cfg":
			language = "Python"
		case "Cargo.toml":
			language = "Rust"
		}
		counts[language]++
	}
	var result []string
	for language, count := range counts {
		result = append(result, fmt.Sprintf("%s (%d files)", language, count))
	}
	sort.Strings(result)
	return result
}

func goFailure(output, stderr []byte, failure error) string {
	var details []string
	decoder := json.NewDecoder(strings.NewReader(string(output)))
	for {
		var event struct{ Action, Package, Test, Output string }
		if decoder.Decode(&event) != nil {
			break
		}
		if event.Action == "fail" {
			details = append(details, event.Package+"/"+event.Test)
		}
		if event.Action == "build-output" || event.Action == "output" && (strings.Contains(event.Output, "[build failed]") || strings.Contains(event.Output, "--- FAIL:")) {
			details = append(details, strings.TrimSpace(event.Output))
		}
	}
	details = uniqueSorted(details)
	text := strings.Join(details, "; ")
	if len(stderr) != 0 {
		text += "; " + strings.TrimSpace(string(stderr))
	}
	if text == "" {
		text = failure.Error()
	}
	if len(text) > 2000 {
		end := 2000
		for !utf8.RuneStart(text[end]) {
			end--
		}
		text = text[:end] + "..."
	}
	return text
}

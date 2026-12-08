// Package testcoverage measures executable source lines from local coverage
// artifacts. It never interprets Go's statement percentage as line coverage.
package testcoverage

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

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
	JSONOutput  string `json:"-"`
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

func parseGoCover(data []byte, root string) (Counts, []string, error) {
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
				return Counts{}, nil, fmt.Errorf("invalid coverprofile mode")
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return Counts{}, nil, fmt.Errorf("malformed coverprofile block")
		}
		fileField := strings.Join(fields[:len(fields)-2], " ")
		separator := strings.LastIndex(fileField, ":")
		if separator <= 0 {
			return Counts{}, nil, fmt.Errorf("malformed coverprofile span")
		}
		fileName, positions := fileField[:separator], fileField[separator+1:]
		match := coverPosition.FindStringSubmatch(positions)
		if match == nil {
			return Counts{}, nil, fmt.Errorf("malformed coverprofile position")
		}
		var position [4]int
		for i := range position {
			n, err := strconv.Atoi(match[i+1])
			if err != nil || n < 1 {
				return Counts{}, nil, fmt.Errorf("invalid coverprofile position")
			}
			position[i] = n
		}
		start, end := position[0], position[2]
		count, err3 := strconv.Atoi(fields[len(fields)-1])
		if end < start || (end == start && position[3] < position[1]) || count < 0 || err3 != nil {
			return Counts{}, nil, fmt.Errorf("invalid coverprofile values")
		}
		statements, statementErr := strconv.Atoi(fields[len(fields)-2])
		if statementErr != nil || statements < 1 {
			return Counts{}, nil, fmt.Errorf("invalid coverprofile statement count")
		}
		file := filepath.Clean(strings.ReplaceAll(fileName, "\\", "/"))
		if filepath.IsAbs(file) {
			rel, err := filepath.Rel(root, file)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return Counts{}, nil, fmt.Errorf("coverprofile file outside scope")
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
		return Counts{}, nil, err
	}
	if first || len(lines) == 0 {
		return Counts{}, nil, fmt.Errorf("incomplete coverprofile")
	}
	var result Counts
	var executable []string
	for file, fileLines := range lines {
		for line, covered := range fileLines {
			executable = append(executable, file+":"+strconv.Itoa(line))
			result.Executable++
			if covered {
				result.Covered++
			}
		}
	}
	if result.Executable == 0 {
		return Counts{}, nil, fmt.Errorf("empty coverprofile scope")
	}
	sort.Strings(executable)
	return result, executable, nil
}

func ParseLCOV(data []byte) (Counts, error) {
	seen := map[string]int{}
	file := ""
	var record map[int]bool
	lf, lh := -1, -1
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "SF:"):
			if file != "" {
				return Counts{}, fmt.Errorf("unterminated LCOV source")
			}
			file = strings.TrimPrefix(line, "SF:")
			if file == "" {
				return Counts{}, fmt.Errorf("empty LCOV source")
			}
			record = map[int]bool{}
			lf, lh = -1, -1
		case strings.HasPrefix(line, "DA:"):
			if file == "" {
				return Counts{}, fmt.Errorf("LCOV line outside source")
			}
			parts := strings.Split(strings.TrimPrefix(line, "DA:"), ",")
			if len(parts) < 2 {
				return Counts{}, fmt.Errorf("malformed LCOV line")
			}
			n, e1 := strconv.Atoi(parts[0])
			count, e2 := strconv.Atoi(parts[1])
			if e1 != nil || e2 != nil || n < 1 || count < 0 {
				return Counts{}, fmt.Errorf("invalid LCOV line values")
			}
			key := filepath.ToSlash(filepath.Clean(file)) + ":" + strconv.Itoa(n)
			if old, ok := seen[key]; ok && old != count {
				return Counts{}, fmt.Errorf("conflicting LCOV duplicate")
			}
			seen[key] = count
			record[n] = count > 0
		case strings.HasPrefix(line, "LF:") || strings.HasPrefix(line, "LH:"):
			n, err := strconv.Atoi(line[3:])
			if file == "" || err != nil || n < 0 {
				return Counts{}, fmt.Errorf("invalid LCOV totals")
			}
			declared := &lf
			if strings.HasPrefix(line, "LH:") {
				declared = &lh
			}
			if *declared != -1 {
				return Counts{}, fmt.Errorf("duplicate LCOV total")
			}
			*declared = n
		case line == "end_of_record":
			if file == "" {
				return Counts{}, fmt.Errorf("LCOV record without source")
			}
			hits := 0
			for _, covered := range record {
				if covered {
					hits++
				}
			}
			if lf != len(record) || lh != hits {
				return Counts{}, fmt.Errorf("incomplete LCOV record: DA disagrees with LF/LH")
			}
			file = ""
		case line == "" || strings.HasPrefix(line, "BRDA:") || strings.HasPrefix(line, "BRF:") || strings.HasPrefix(line, "BRH:") || strings.HasPrefix(line, "FN:") || strings.HasPrefix(line, "FNDA:") || strings.HasPrefix(line, "FNF:") || strings.HasPrefix(line, "FNH:") || strings.HasPrefix(line, "TN:"):
			// Other valid LCOV records do not contribute executable-line counts.
		default:
			return Counts{}, fmt.Errorf("malformed LCOV record")
		}
	}
	if file != "" || len(seen) == 0 {
		return Counts{}, fmt.Errorf("incomplete LCOV evidence")
	}
	var c Counts
	for _, n := range seen {
		c.Executable++
		if n > 0 {
			c.Covered++
		}
	}
	return c, nil
}

// ParsePythonJSON reads coverage.py's JSON report, counting each file's line
// universe from executed and missing lines and deduplicating source paths.
func ParsePythonJSON(data []byte) (Counts, error) {
	// Keep parsing dependency-free while accepting only the coverage.py shape.
	var report struct {
		Files map[string]struct {
			Executed []int `json:"executed_lines"`
			Missing  []int `json:"missing_lines"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &report); err != nil || len(report.Files) == 0 {
		return Counts{}, fmt.Errorf("malformed or incomplete coverage.py JSON")
	}
	seen := map[string]bool{}
	for file, f := range report.Files {
		if file == "" {
			return Counts{}, fmt.Errorf("empty coverage.py source")
		}
		if f.Executed == nil || f.Missing == nil {
			return Counts{}, fmt.Errorf("incomplete coverage.py line data")
		}
		for _, n := range f.Executed {
			if n < 1 {
				return Counts{}, fmt.Errorf("invalid executed line")
			}
			seen[filepath.ToSlash(filepath.Clean(file))+":"+strconv.Itoa(n)] = true
		}
		for _, n := range f.Missing {
			if n < 1 {
				return Counts{}, fmt.Errorf("invalid missing line")
			}
			key := filepath.ToSlash(filepath.Clean(file)) + ":" + strconv.Itoa(n)
			if _, ok := seen[key]; !ok {
				seen[key] = false
			}
		}
	}
	var c Counts
	for _, covered := range seen {
		c.Executable++
		if covered {
			c.Covered++
		}
	}
	if c.Executable == 0 {
		return Counts{}, fmt.Errorf("empty coverage.py scope")
	}
	return c, nil
}

const GoFlags = "go test -count=1 -timeout=0 -coverprofile -mod=readonly; GOTOOLCHAIN=local; GOPROXY=off; GOSUMDB=off"

// MeasureGoModule selects one Go module in a mixed repository and measures it
// with a single offline invocation. The returned selection can be reused after
// the worker without rediscovery or resolving a different Go executable.
func MeasureGoModule(ctx context.Context, root string, timeout time.Duration) Evidence {
	result := Unknown("go", "", GoFlags)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		result.Reason = "repository path cannot be resolved"
		return result
	}
	goPath, err := exec.LookPath("go")
	if err != nil {
		result.Reason = "Go executable is unavailable"
		return result
	}
	goPath, err = filepath.Abs(goPath)
	if err != nil {
		result.Reason = "Go executable path cannot be resolved"
		return result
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
		return result
	}
	for i := range other {
		other[i] = filepath.ToSlash(other[i])
	}
	sort.Strings(other)
	result.NotMeasured = other
	if len(modules) != 1 {
		result.Reason = fmt.Sprintf("expected exactly one Go module, found %d", len(modules))
		return result
	}
	module := modules[0]
	moduleRel, err := filepath.Rel(absRoot, module)
	if err != nil {
		result.Reason = "Go module is outside repository"
		return result
	}
	moduleRel = filepath.ToSlash(moduleRel)

	for _, source := range goSources {
		rel, relErr := filepath.Rel(module, source)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			other = append(other, relativePath(absRoot, source))
		}
	}
	for i := range other {
		other[i] = filepath.ToSlash(other[i])
	}
	sort.Strings(other)
	return MeasureGoModuleAt(ctx, module, moduleRel, goPath, timeout, summarizeUnmeasured(other))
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

func compatible(before, after Evidence) bool {
	return before.Status == "measured" && after.Status == "measured" && before.Ecosystem == after.Ecosystem && before.Scope != "" && before.Scope == after.Scope && before.Flags != "" && before.Flags == after.Flags && before.Counts.Executable > 0 && before.Counts.Executable == after.Counts.Executable && before.Counts.Covered >= 0 && before.Counts.Covered <= before.Counts.Executable && after.Counts.Covered >= 0 && after.Counts.Covered <= after.Counts.Executable && (before.Ecosystem != "go" || before.LinesHash != "" && before.LinesHash == after.LinesHash && (before.GoPath == "" || before.GoPath == after.GoPath))
}

func Compare(before, after Evidence) bool {
	return compatible(before, after) && after.Counts.Covered > before.Counts.Covered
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
		text = text[:2000] + "..."
	}
	return text
}

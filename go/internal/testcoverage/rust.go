package testcoverage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"purser-hook/internal/fsretry"
	"purser-hook/internal/proc"
)

const RustFlags = "cargo llvm-cov nextest --locked --offline --lcov; fresh target-dir; job-owned JUnit config"

type rustPackage struct {
	root, crate string
}

// MeasureRustPackage measures the first tracked Cargo package below target.
func MeasureRustPackage(ctx context.Context, worktree string, timeout time.Duration, target float64) Evidence {
	r := Unknown("rust", "", RustFlags)
	if timeout <= 0 {
		r.Reason = "maintenance deadline expired before Rust project selection"
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ps, err := discoverRustPackages(ctx, worktree)
	if err != nil {
		r.Reason = "Rust project discovery failed: " + shortReason(err.Error())
		return r
	}
	if len(ps) == 0 {
		r.Reason = "no tracked Rust Cargo packages found"
		return r
	}
	var reasons []string
	var reached Evidence
	for _, p := range ps {
		measured := runRustEvidence(ctx, worktree, p, nil)
		if measured.Status != "measured" {
			reasons = append(reasons, p.root+" ("+rustFailureDetail(measured.Reason)+")")
			continue
		}
		if target > 0 && 100*float64(measured.Counts.Covered)/float64(measured.Counts.Executable) >= target {
			reached = measured
			continue
		}
		return measured
	}
	if len(reasons) > 0 {
		r.Reason = "no usable Rust package below target: " + strings.Join(reasons, "; ")
	} else if reached.Status == "measured" {
		reached.Status = "target_reached"
		return reached
	} else {
		r.Reason = "no Rust package below target"
	}
	return r
}

// MeasureRustPackageAt repeats a recorded package measurement.
func MeasureRustPackageAt(ctx context.Context, worktree string, before Evidence, timeout time.Duration) Evidence {
	r := Unknown("rust", before.Scope, RustFlags)
	if before.Rust == nil {
		r.Reason = "recorded Rust measurement configuration is unavailable"
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	p, err := rediscoverRustPackage(ctx, worktree, before.Scope)
	if err != nil {
		r.Reason = shortReason(err.Error())
		return r
	}
	manifest := filepath.Join(worktree, filepath.FromSlash(p.root), "Cargo.toml")
	if p.crate != before.Rust.Crate || rustFileHash(manifest) != before.Rust.Manifest || rustFileHash(filepath.Join(filepath.Dir(manifest), "Cargo.lock")) != before.Rust.Lock {
		r.Reason = "Rust package manifest or lockfile changed after baseline"
		return r
	}
	r = runRustEvidence(ctx, worktree, p, before.Rust)
	if r.Status == "measured" && r.LinesHash != before.LinesHash {
		r.Status = unknown
		r.Reason = "Rust executable line set changed after baseline"
	}
	return r
}

// MeasureRustTests runs only newly added integration-test targets twice via its caller.
func MeasureRustTests(ctx context.Context, worktree string, before Evidence, testFiles []string, timeout time.Duration) ([]byte, []string, error) {
	if before.Rust == nil {
		return nil, nil, errors.New("recorded Rust measurement configuration is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	p, err := rediscoverRustPackage(ctx, worktree, before.Scope)
	if err != nil {
		return nil, nil, err
	}
	files, targets, err := rustTestFiles(worktree, p, testFiles)
	if err != nil {
		return nil, nil, err
	}
	if err = rustChangesAllowed(ctx, worktree, p, files, before.Rust); err != nil {
		return nil, nil, err
	}
	data, junit, err := executeRust(ctx, worktree, p, before.Rust, targets)
	if err != nil {
		return nil, nil, err
	}
	passed, err := parseRustJUnit(junit, p.crate, targets)
	if err != nil {
		return nil, nil, err
	}
	if len(passed) == 0 {
		return nil, nil, errors.New("JUnit reported no passing cases in new Rust integration targets")
	}
	return data, passed, nil
}

func discoverRustPackages(ctx context.Context, root string) ([]rustPackage, error) {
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
	files := strings.Split(string(raw), "\x00")
	var out []rustPackage
	for _, f := range files {
		if f == "" {
			continue
		}
		f = filepath.ToSlash(filepath.Clean(f))
		if filepath.Base(f) != "Cargo.toml" || rustExcluded(f) {
			continue
		}
		manifest := filepath.Join(abs, filepath.FromSlash(f))
		b, e := os.ReadFile(manifest)
		if e != nil {
			continue
		}
		crate := rustPackageName(b)
		if crate == "" {
			continue
		}
		p := rustPackage{root: filepath.ToSlash(filepath.Dir(f)), crate: crate}
		if p.root == "." {
			p.root = ""
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if runtime.GOOS == "windows" {
			return strings.ToLower(out[i].root) < strings.ToLower(out[j].root)
		}
		return out[i].root < out[j].root
	})
	return out, nil
}

func rustExcluded(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		switch strings.ToLower(part) {
		case "target", "vendor", "vendored", "third_party":
			return true
		}
	}
	return false
}

func rustPackageName(data []byte) string {
	section := ""
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		if section == "package" {
			parts := strings.SplitN(line, "=", 2)
			if len(parts) != 2 || strings.TrimSpace(parts[0]) != "name" {
				continue
			}
			value := strings.TrimSpace(strings.SplitN(parts[1], "#", 2)[0])
			if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') {
				if end := strings.IndexByte(value[1:], value[0]); end >= 0 {
					return value[1 : end+1]
				}
			}
		}
	}
	return ""
}

func rediscoverRustPackage(ctx context.Context, root, scope string) (rustPackage, error) {
	ps, err := discoverRustPackages(ctx, root)
	if err != nil {
		return rustPackage{}, err
	}
	for _, p := range ps {
		if p.root == scope {
			return p, nil
		}
	}
	return rustPackage{}, fmt.Errorf("recorded Rust package %s is unavailable", scope)
}

func runRustEvidence(ctx context.Context, worktree string, p rustPackage, cfg *RustConfig) Evidence {
	r := Unknown("rust", p.root, RustFlags)
	if cfg == nil {
		cargo, err := exec.LookPath("cargo")
		if err != nil {
			r.Reason = "cargo is unavailable"
			return r
		}
		cargo, err = filepath.Abs(cargo)
		if err != nil {
			r.Reason = "cargo path cannot be resolved"
			return r
		}
		cfg = &RustConfig{Cargo: cargo, Crate: p.crate}
	}
	r.Rust = cfg
	manifest := filepath.Join(worktree, filepath.FromSlash(p.root), "Cargo.toml")
	if cfg.Manifest == "" {
		cfg.Manifest = rustFileHash(manifest)
	}
	if cfg.Lock == "" {
		cfg.Lock = rustFileHash(filepath.Join(filepath.Dir(manifest), "Cargo.lock"))
	}
	data, junit, err := executeRust(ctx, worktree, p, cfg, nil)
	if err != nil {
		r.Reason = err.Error()
		return r
	}
	r.Tests, err = parseRustJUnit(junit, p.crate, nil)
	if err != nil || len(r.Tests) == 0 {
		r.Reason = "Rust full run reported no passing tests or invalid JUnit"
		return r
	}
	r.JSONOutput = string(junit)
	c, lines, _, err := parseRustLCOV(data, filepath.Join(worktree, filepath.FromSlash(p.root)))
	if err != nil {
		r.Reason = "invalid Rust LCOV: " + shortReason(err.Error())
		return r
	}
	h := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	r.Counts, r.LinesHash, r.Raw, r.Status = c, hex.EncodeToString(h[:]), string(data), "measured"
	return r
}

func executeRust(ctx context.Context, worktree string, p rustPackage, cfg *RustConfig, targets []string) ([]byte, []byte, error) {
	if _, err := exec.LookPath("cargo"); err != nil {
		return nil, nil, errors.New("cargo is unavailable")
	}
	for _, tool := range []string{"llvm-cov", "nextest"} {
		cmd := proc.Hide(exec.CommandContext(ctx, cfg.Cargo, tool, "--version"))
		cmd.Dir = filepath.Join(worktree, filepath.FromSlash(p.root))
		proc.ConfigureProcessTreeKill(cmd)
		if err := cmd.Run(); err != nil {
			return nil, nil, rustRunFailure("", err, tool)
		}
	}
	scratch, err := os.MkdirTemp("", "purser-rust-")
	if err != nil {
		return nil, nil, fmt.Errorf("Rust scratch directory unavailable: %w", err)
	}
	defer os.RemoveAll(scratch)
	config := filepath.Join(scratch, "nextest.toml")
	junitPath := filepath.Join(scratch, "junit.xml")
	if err = os.WriteFile(config, []byte("[profile.default.junit]\npath = "+strconv.Quote(junitPath)+"\n"), 0600); err != nil {
		return nil, nil, err
	}
	lcov, targetDir := filepath.Join(scratch, "lcov.info"), filepath.Join(scratch, "target")
	args := []string{"llvm-cov", "nextest", "--locked", "--offline", "--lcov", "--output-path", lcov, "--tool-config-file", "nextest:" + config}
	if len(targets) > 0 {
		for _, target := range targets {
			args = append(args, "--test", target)
		}
	}
	cmd := proc.Hide(exec.CommandContext(ctx, cfg.Cargo, args...))
	cmd.Dir = filepath.Join(worktree, filepath.FromSlash(p.root))
	cmd.Env = replaceEnv(os.Environ(), "CARGO_TARGET_DIR", targetDir)
	proc.ConfigureProcessTreeKill(cmd)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		if ctx.Err() != nil {
			return nil, nil, errors.New("Rust test run timed out")
		}
		return nil, nil, rustRunFailure(string(out), runErr, "run")
	}
	var data, junit []byte
	if err = readRetryInto(lcov, &data, ctx); err != nil {
		return nil, nil, fmt.Errorf("Rust LCOV report unavailable: %w", err)
	}
	if err = readRetryInto(junitPath, &junit, ctx); err != nil {
		return nil, nil, fmt.Errorf("JUnit report unavailable: %w", err)
	}
	if _, _, _, err = parseRustLCOV(data, filepath.Join(worktree, filepath.FromSlash(p.root))); err != nil {
		return nil, nil, fmt.Errorf("invalid Rust LCOV: %w", err)
	}
	return data, junit, nil
}

func readRetryInto(path string, out *[]byte, ctx context.Context) error {
	window := 2 * time.Second
	if d, ok := ctx.Deadline(); ok && time.Until(d) < window {
		window = time.Until(d)
	}
	return fsretry.Retry(func() error { var err error; *out, err = os.ReadFile(path); return err }, window)
}

func parseRustLCOV(data []byte, packageRoot string) (Counts, []string, []string, error) {
	var normalized strings.Builder
	root, err := filepath.Abs(packageRoot)
	if err != nil {
		return Counts{}, nil, nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "SF:") {
			name := strings.TrimSpace(strings.TrimPrefix(line, "SF:"))
			if !filepath.IsAbs(name) {
				return Counts{}, nil, nil, fmt.Errorf("LCOV source path is not absolute: %s", name)
			}
			rel, e := filepath.Rel(root, filepath.Clean(name))
			if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return Counts{}, nil, nil, fmt.Errorf("LCOV source is outside Cargo package: %s", name)
			}
			rel = filepath.ToSlash(rel)
			if !strings.HasPrefix(rel, "src/") {
				return Counts{}, nil, nil, fmt.Errorf("LCOV source is outside package src/: %s", rel)
			}
			line = "SF:" + rel
		}
		normalized.WriteString(line)
		normalized.WriteByte('\n')
	}
	return parseLCOV([]byte(normalized.String()))
}

type rustJUnit struct {
	Suites []rustJUnitSuite `xml:"testsuite"`
}
type rustJUnitSuite struct {
	Name   string           `xml:"name,attr"`
	Cases  []rustJUnitCase  `xml:"testcase"`
	Suites []rustJUnitSuite `xml:"testsuite"`
}
type rustJUnitCase struct {
	Name    string    `xml:"name,attr"`
	Failure *struct{} `xml:"failure"`
	Error   *struct{} `xml:"error"`
	Skipped *struct{} `xml:"skipped"`
}

func parseRustJUnit(data []byte, crate string, targets []string) ([]string, error) {
	var report rustJUnit
	if err := xml.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("JUnit is missing or unparsable: %w", err)
	}
	allowed := map[string]bool{}
	for _, t := range targets {
		allowed[crate+"::"+t] = true
	}
	var passed []string
	var walk func([]rustJUnitSuite) error
	walk = func(suites []rustJUnitSuite) error {
		for _, s := range suites {
			if s.Name == "" {
				return errors.New("JUnit suite has no name")
			}
			for _, c := range s.Cases {
				if c.Name == "" {
					return errors.New("JUnit case has no name")
				}
				if (allowed[s.Name] || len(targets) == 0 && (s.Name == crate || strings.HasPrefix(s.Name, crate+"::"))) && c.Failure == nil && c.Error == nil && c.Skipped == nil {
					passed = append(passed, s.Name+"/"+c.Name)
				}
			}
			if err := walk(s.Suites); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(report.Suites); err != nil {
		return nil, err
	}
	return uniqueSorted(passed), nil
}

func rustTestFiles(root string, p rustPackage, files []string) ([]string, []string, error) {
	if len(files) == 0 {
		return nil, nil, errors.New("no targeted Rust integration tests")
	}
	files = uniqueSorted(files)
	targets := []string{}
	for i, f := range files {
		if filepath.IsAbs(f) || f == ".." || strings.HasPrefix(filepath.ToSlash(filepath.Clean(f)), "../") {
			return nil, nil, fmt.Errorf("invalid Rust test path %q", f)
		}
		f = filepath.ToSlash(filepath.Clean(f))
		local := f
		if p.root != "" {
			prefix := p.root + "/"
			if !strings.HasPrefix(f, prefix) {
				return nil, nil, fmt.Errorf("Rust test is outside package: %s", f)
			}
			local = strings.TrimPrefix(f, prefix)
		}
		if filepath.ToSlash(filepath.Dir(local)) != "tests" || filepath.Ext(local) != ".rs" {
			return nil, nil, fmt.Errorf("Rust added tests must be integration files directly under tests/: %s", f)
		}
		if !fileUsable(filepath.Join(root, filepath.FromSlash(f))) {
			return nil, nil, fmt.Errorf("Rust test file unavailable: %s", f)
		}
		files[i] = f
		targets = append(targets, strings.TrimSuffix(filepath.Base(f), ".rs"))
	}
	return files, uniqueSorted(targets), nil
}

func rustChangesAllowed(ctx context.Context, root string, p rustPackage, files []string, cfg *RustConfig) error {
	manifest := filepath.Join(root, filepath.FromSlash(p.root), "Cargo.toml")
	if rustFileHash(manifest) != cfg.Manifest || rustFileHash(filepath.Join(filepath.Dir(manifest), "Cargo.lock")) != cfg.Lock {
		return errors.New("Rust changed-file gate rejected Cargo.toml or Cargo.lock changes")
	}
	cmd := proc.Hide(exec.CommandContext(ctx, "git", "status", "--porcelain=v1", "--untracked-files=all", "-z"))
	cmd.Dir = root
	proc.ConfigureProcessTreeKill(cmd)
	b, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("Rust changed-file gate failed: %w", err)
	}
	allowed := map[string]bool{}
	for _, f := range files {
		allowed[filepath.ToSlash(filepath.Clean(f))] = true
	}
	for _, item := range strings.Split(string(b), "\x00") {
		if item == "" {
			continue
		}
		if len(item) < 4 {
			return errors.New("Rust changed-file gate found malformed git status")
		}
		status, path := item[:2], filepath.ToSlash(filepath.Clean(item[3:]))
		if status == "??" && allowed[path] {
			continue
		}
		if status == "A " && allowed[path] {
			continue
		}
		return fmt.Errorf("Rust changed-file gate rejected %s", path)
	}
	return nil
}

func rustFileHash(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func rustRunFailure(output string, err error, tool string) error {
	if err != nil && tool == "llvm-cov" {
		return errors.New("cargo-llvm-cov is unavailable")
	}
	if err != nil && tool == "nextest" {
		return errors.New("cargo-nextest is unavailable")
	}
	msg := strings.ToLower(output)
	if strings.Contains(msg, "llvm-tools") || strings.Contains(msg, "llvm tools") {
		return errors.New("llvm-tools component is unavailable: " + rustFailureDetail(output))
	}
	return errors.New("offline locked Rust test run failed (dependencies may not be cached): " + rustFailureDetail(output))
}

func rustFailureDetail(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			if len(line) > 400 {
				line = line[len(line)-400:]
			}
			return line
		}
	}
	return "test command failed"
}

// AttributedRustGain counts source lines covered by both targeted runs but not baseline.
func AttributedRustGain(before, first, second []byte) (int, error) {
	_, _, base, err := parseLCOV(before)
	if err != nil {
		return 0, err
	}
	_, _, a, err := parseLCOV(first)
	if err != nil {
		return 0, err
	}
	_, _, b, err := parseLCOV(second)
	if err != nil {
		return 0, err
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

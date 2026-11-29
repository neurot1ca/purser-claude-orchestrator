package enforce

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"purser-hook/internal/fsretry"
	"purser-hook/internal/proc"
)

const mechanicalShadowTimeout = 45 * time.Second
const mechanicalShadowLockMaxAge = mechanicalShadowTimeout + 600*time.Second
const mechanicalShadowCopyMaxSize = 50 << 20

// RunMechanicalShadowJob executes one detached mechanical shadow job.
func RunMechanicalShadowJob(jobPath string) bool {
	return runMechanicalShadowJob(context.Background(), jobPath, "", mechanicalShadowTimeout)
}

type mechanicalShadowRecord struct {
	Model           string `json:"model"`
	Prompt          string `json:"prompt"`
	Repository      string `json:"repository"`
	Scratch         string `json:"scratch"`
	AcceptedOutcome string `json:"accepted_outcome"`
	ProjectKey      string `json:"project_key"`
	StateRoot       string `json:"state_root"`
}

type mechanicalShadowJob struct {
	Model      string
	Prompt     string
	Repository string
	Scratch    string
}

type mechanicalShadowOutcome struct {
	Stdout   string
	ExitCode int
	TimedOut bool
}

func runMechanicalShadowJob(ctx context.Context, jobPath, executable string, timeout time.Duration) bool {
	var job mechanicalShadowRecord
	data, err := os.ReadFile(jobPath)
	if err != nil || json.Unmarshal(data, &job) != nil {
		return false
	}
	emitMechanicalShadowObservation(job.StateRoot, job.ProjectKey, "MECHANICAL_SHADOW_STARTED", nil)
	lock := filepath.Join(filepath.Dir(jobPath), "running.lock")
	_ = os.WriteFile(lock, []byte(strconv.Itoa(os.Getpid())), 0600)
	outcome, err := runMechanicalShadow(ctx, mechanicalShadowJob{Model: job.Model, Prompt: job.Prompt, Repository: job.Repository, Scratch: job.Scratch}, executable, timeout)
	success, valid := mechanicalShadowSample(outcome, err, job.AcceptedOutcome)
	if valid {
		_, _ = mechanicalShadowRecordSample(job.StateRoot, job.Model, success)
		_ = recordMechanicalRaceSample(job.StateRoot, job.Model, success)
	}
	_ = os.RemoveAll(job.Scratch)
	_ = os.Remove(jobPath)
	_ = os.Remove(lock)
	emitMechanicalShadowObservation(job.StateRoot, job.ProjectKey, "MECHANICAL_SHADOW_FINISHED", map[string]any{"success": success})
	return success
}

func mechanicalShadowSample(outcome mechanicalShadowOutcome, runErr error, accepted string) (bool, bool) {
	if runErr != nil || outcome.ExitCode != 0 || outcome.TimedOut {
		return false, false
	}
	report, err := mechanicalShadowReport(outcome.Stdout)
	if err != nil {
		return false, false
	}
	return mechanicalReportsAgree(report, accepted), true
}

func emitMechanicalShadowObservation(root, project, eventType string, payload map[string]any) {
	preEmit(root, map[string]any{}, nil, "", project, eventType, payload)
}

func mechanicalShadowRecordSample(root, model string, success bool) ([2]int, error) {
	rank := func() (int, error) {
		data, err := os.ReadFile(filepath.Join(root, "opencode", "candidates.json"))
		if err != nil {
			return -1, err
		}
		var value struct {
			Candidates []map[string]any `json:"candidates"`
		}
		if err = json.Unmarshal(data, &value); err != nil {
			return -1, err
		}
		for i, candidate := range value.Candidates {
			if candidate["id"] == model {
				return i, nil
			}
		}
		return -1, nil
	}
	before, err := rank()
	if err != nil {
		return [2]int{-1, -1}, err
	}
	if err = recordMechanicalSample(root, model, success); err != nil {
		return [2]int{-1, -1}, err
	}
	after, err := rank()
	return [2]int{before, after}, err
}

func mechanicalShadowReport(stdout string) (string, error) {
	var texts []string
	completed := false
	for _, line := range strings.Split(stdout, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return "", err
		}
		if event["type"] == "error" {
			return "", fmt.Errorf("OpenCode reported an error")
		}
		part, _ := event["part"].(map[string]any)
		if event["type"] == "text" && part != nil {
			if text, ok := part["text"].(string); ok {
				texts = append(texts, text)
			}
		}
		if event["type"] == "step_finish" && part != nil && part["reason"] == "stop" {
			completed = true
		}
	}
	report := strings.TrimSpace(strings.Join(texts, ""))
	if !completed || report == "" {
		return "", fmt.Errorf("OpenCode returned no completed report")
	}
	return report, nil
}

func mechanicalReportsAgree(candidate, accepted string) bool {
	var verdict func(string) (string, []string, bool)
	verdict = func(raw string) (string, []string, bool) {
		var value struct {
			Verdict string   `json:"verdict"`
			Paths   []string `json:"changed_paths"`
		}
		if json.Unmarshal([]byte(raw), &value) != nil || (value.Verdict != "PASS" && value.Verdict != "FAIL") {
			return "", nil, false
		}
		return value.Verdict, value.Paths, true
	}
	left, leftPaths, lok := verdict(candidate)
	right, rightPaths, rok := verdict(accepted)
	if !lok || !rok || left != right || len(leftPaths) != len(rightPaths) {
		return false
	}
	seen := make(map[string]bool, len(leftPaths))
	for _, path := range leftPaths {
		seen[path] = true
	}
	for _, path := range rightPaths {
		if !seen[path] {
			return false
		}
	}
	return true
}

func mechanicalShadowTokens(stdout string) map[string]any {
	totals := map[string]any{}
	keys := map[string][2]string{"input_tokens": {"input", "input_tokens"}, "output_tokens": {"output", "output_tokens"}, "total_tokens": {"total", "total_tokens"}}
	for _, line := range strings.Split(stdout, "\n") {
		var event struct {
			Type string `json:"type"`
			Part struct {
				Tokens map[string]json.RawMessage `json:"tokens"`
			} `json:"part"`
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Type != "step_finish" {
			continue
		}
		for target, sources := range keys {
			for _, source := range sources {
				raw, ok := event.Part.Tokens[source]
				if !ok {
					continue
				}
				var value int
				if json.Unmarshal(raw, &value) != nil || value < 0 {
					break
				}
				previous, _ := totals[target].(int)
				totals[target] = previous + value
				break
			}
		}
	}
	return totals
}

func recoverStaleMechanicalShadow(shadows string, now time.Time) (bool, error) {
	lock := filepath.Join(shadows, "running.lock")
	info, err := os.Stat(lock)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	pidBytes, readErr := os.ReadFile(lock)
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	age := now.Sub(info.ModTime())
	stale := age > mechanicalShadowLockMaxAge || age > 30*time.Second && readErr == nil && parseErr == nil && !mechanicalShadowPIDAlive(pid)
	if !stale {
		return false, nil
	}
	for _, pattern := range []string{"*.json", "run-*"} {
		matches, _ := filepath.Glob(filepath.Join(shadows, pattern))
		for _, path := range matches {
			_ = os.RemoveAll(path)
		}
	}
	return true, os.Remove(lock)
}

func runMechanicalShadow(ctx context.Context, job mechanicalShadowJob, executable string, timeout time.Duration) (mechanicalShadowOutcome, error) {
	var outcome mechanicalShadowOutcome
	source, err := filepath.Abs(job.Repository)
	if err != nil {
		return outcome, err
	}
	scratch, err := filepath.Abs(job.Scratch)
	if err != nil {
		return outcome, err
	}
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return outcome, err
	}
	if pathsOverlap(source, scratch) {
		return outcome, fmt.Errorf("mechanical shadow scratch overlaps repository")
	}
	scratch, err = resolveMechanicalPath(scratch)
	if err != nil {
		return outcome, err
	}
	if pathsOverlap(source, scratch) {
		return outcome, fmt.Errorf("mechanical shadow scratch overlaps repository")
	}
	if executable == "" {
		executable, err = exec.LookPath("opencode")
		if err != nil {
			return outcome, err
		}
	}
	if timeout <= 0 {
		timeout = mechanicalShadowTimeout
	}
	if err = os.MkdirAll(filepath.Dir(scratch), 0700); err != nil {
		return outcome, err
	}
	if err = os.Mkdir(scratch, 0700); err != nil {
		return outcome, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	if err = copyMechanicalShadow(source, scratch); err != nil {
		return outcome, err
	}
	permissions := map[string]string{"edit": "ask", "write": "ask", "bash": "ask", "webfetch": "ask", "task": "ask", "external_directory": "ask"}
	config, err := json.Marshal(map[string]any{
		"permission": permissions,
		"agent":      map[string]any{"purser-shadow": map[string]any{"mode": "primary", "permission": permissions}},
	})
	if err != nil {
		return outcome, err
	}
	argv := []string{"run", "--format", "json", "--model", job.Model, "--agent", "purser-shadow", "--dir", scratch, job.Prompt}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := proc.Hide(exec.CommandContext(commandCtx, executable, argv...))
	cmd.Dir = scratch
	cmd.Env = append(os.Environ(), "OPENCODE_CONFIG_CONTENT="+string(config))
	cmd.Stdin, cmd.Stderr = nil, io.Discard
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	proc.ConfigureProcessTreeKill(cmd)
	err = cmd.Run()
	outcome.Stdout = stdout.String()
	outcome.TimedOut = commandCtx.Err() == context.DeadlineExceeded
	if cmd.ProcessState != nil {
		outcome.ExitCode = cmd.ProcessState.ExitCode()
	} else if err != nil {
		return outcome, err
	}
	return outcome, nil
}

func copyMechanicalShadow(source, scratch string) error {
	output, err := proc.Hide(exec.Command("git", "-C", source, "ls-files", "-z")).Output()
	if err != nil {
		return err
	}
	files := strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
	type shadowFile struct {
		source, destination string
		mode                os.FileMode
	}
	tracked := make([]shadowFile, 0, len(files))
	total := int64(0)
	for _, name := range files {
		if name == "" {
			continue
		}
		path := filepath.Join(source, filepath.FromSlash(name))
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported mechanical shadow input: %s", name)
		}
		total += info.Size()
		if total > mechanicalShadowCopyMaxSize {
			return fmt.Errorf("mechanical shadow input exceeds %d bytes", mechanicalShadowCopyMaxSize)
		}
		tracked = append(tracked, shadowFile{path, filepath.Join(scratch, filepath.FromSlash(name)), info.Mode().Perm()})
	}
	for _, file := range tracked {
		data, err := os.ReadFile(file.source)
		if err != nil {
			return err
		}
		if err = os.MkdirAll(filepath.Dir(file.destination), 0700); err != nil {
			return err
		}
		if err = fsretry.Retry(func() error { return os.WriteFile(file.destination, data, file.mode) }, 2*time.Second); err != nil {
			return err
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	inside := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
	}
	return inside(a, b) || inside(b, a)
}

func resolveMechanicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	ancestor := filepath.Dir(abs)
	for {
		if _, err = os.Stat(ancestor); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", err
		}
		ancestor = parent
	}
	resolved, err := filepath.EvalSymlinks(ancestor)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(ancestor, abs)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, rel), nil
}

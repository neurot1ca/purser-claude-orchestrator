package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"purser-hook/internal/contextio"
	"purser-hook/internal/enforce"
	"purser-hook/internal/lease"
	"purser-hook/internal/pluginroot"
	"purser-hook/internal/proc"
	"purser-hook/internal/profile"
	"purser-hook/internal/testcoverage"
	"purser-hook/internal/waiter"
)

const (
	validationOutputLimit = 1 << 20
	validationTimeout     = 10 * time.Minute
)

func validationBudget(packageCount int) time.Duration {
	if packageCount <= 4 {
		return validationTimeout
	}
	budget := validationTimeout + time.Duration(packageCount-4)*90*time.Second
	if budget > 30*time.Minute {
		return 30 * time.Minute
	}
	return budget
}

var launchApplyValidation = LaunchDetached
var runApplyValidationCommand = runValidationCommand
var validationLookPath = exec.LookPath
var applyValidationExecutable = resolveApplyValidationExecutable
var applyValidationTestLaunches atomic.Int64
var applyValidationTestCommands atomic.Int64

const applyValidationChildEnv = "PURSER_APPLY_VALIDATION_CHILD"

// DisableApplyValidationForTests prevents package tests from starting detached
// validators or running real validation commands.
func DisableApplyValidationForTests() {
	launchApplyValidation = func([]string, []string, string) (int, int64, error) {
		applyValidationTestLaunches.Add(1)
		return 0, 0, nil
	}
	runApplyValidationCommand = func(string, []string, []string, time.Duration, io.Writer, *applyValidation) error {
		applyValidationTestCommands.Add(1)
		return nil
	}
}

func resolveApplyValidationExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	if isGoTestExecutable(executable) {
		executable, err = exec.LookPath("purser-hook")
		if err != nil {
			return "", errors.New("purser-hook executable is unavailable")
		}
	}
	if isGoTestExecutable(executable) {
		return "", errors.New("refusing to launch a Go test executable for apply validation")
	}
	return executable, nil
}

func isGoTestExecutable(executable string) bool {
	return strings.Contains(strings.ToLower(filepath.Base(executable)), ".test")
}

type applyValidation struct {
	TaskID         string         `json:"task_id,omitempty"`
	Route          string         `json:"route,omitempty"`
	Model          string         `json:"model,omitempty"`
	StartedAt      string         `json:"started_at,omitempty"`
	FinishedAt     string         `json:"finished_at,omitempty"`
	JobID          string         `json:"job_id"`
	SessionOwner   string         `json:"session_owner,omitempty"`
	Repository     string         `json:"repository"`
	Revision       string         `json:"revision"`
	Snapshot       string         `json:"snapshot"`
	TestedSnapshot string         `json:"tested_snapshot,omitempty"`
	Paths          []string       `json:"paths"`
	Packages       []string       `json:"packages,omitempty"`
	Status         string         `json:"status"`
	Reason         string         `json:"reason,omitempty"`
	ValidationNote string         `json:"validation_note,omitempty"`
	PriorStatus    string         `json:"prior_status,omitempty"`
	PriorReason    string         `json:"prior_reason,omitempty"`
	PluginStatus   string         `json:"plugin_test_status,omitempty"`
	PluginReason   string         `json:"plugin_test_reason,omitempty"`
	Commands       []string       `json:"commands,omitempty"`
	Counts         map[string]int `json:"counts,omitempty"`
	FailedTests    []string       `json:"failing_tests,omitempty"`
	FailedPackages []string       `json:"failing_packages,omitempty"`
	Lint           string         `json:"lint,omitempty"`
	RunningPackage string         `json:"running_package,omitempty"`
	CoveredBy      string         `json:"covered_by,omitempty"`
	UpdatedAt      string         `json:"updated_at"`
	PID            int            `json:"pid,omitempty"`
	Identity       int64          `json:"identity,omitempty"`
	TreeReceipt    string         `json:"tree_receipt,omitempty"`
	Maintenance    bool           `json:"maintenance_test_job,omitempty"`
	carriedRecords map[string]string
	testsRan       bool
}

// enqueueAppliedValidation is the single idempotent enqueue point for every successful apply outcome.
func enqueueAppliedValidation(stateRoot string, job map[string]any, value map[string]any) {
	if value["applied"] != true || os.Getenv(applyValidationChildEnv) == "1" {
		return
	}
	id, _ := job["jobId"].(string)
	repo, _ := job["repoRoot"].(string)
	paths := validationPaths(value["paths"])
	if id == "" || repo == "" {
		return
	}
	result := map[string]any{"status": "launch_error", "reason": "validation could not be enqueued"}
	defer func() {
		value["validation"] = result
		addValidationWaiter(value, result, id)
		if result["status"] == "launch_error" {
			if _, err := readApplyValidation(validationRecordPath(stateRoot, validationRepositoryKey(repo), id)); err != nil {
				persistApplyValidationSummary(stateRoot, id, result)
			}
		}
		if status, ok := result["status"].(string); ok {
			_ = contextio.RecordPlanValidation(stateRoot, repo, stringValue(job["taskId"]), id,
				mapValidationState(status, stringValue(result["reason"])))
		}
	}()
	revision, snapshot, err := checkoutRevision(repo)
	if err != nil {
		result["reason"] = err.Error()
		return
	}
	key := validationRepositoryKey(repo)
	dir := filepath.Join(stateRoot, "apply_validation", key)
	if err = os.MkdirAll(dir, 0700); err != nil {
		result["reason"] = err.Error()
		return
	}
	path := filepath.Join(dir, id+".json")
	lock, err := lease.Lock(filepath.Join(dir, "enqueue.lock"))
	if err != nil {
		result["reason"] = err.Error()
		return
	}
	defer func() { _ = lock() }()
	if prior, e := readApplyValidation(path); e == nil {
		if prior.Status == "pending" || prior.Status == "running" || prior.Status == "unconfirmed" {
			result = validationSummary(prior)
			return
		}
		if prior.TreeReceipt != "" {
			if stopped, stopErr := treeStopped(filepath.Dir(path), prior.JobID, prior.TreeReceipt); !stopped {
				result = validationSummary(prior)
				result["status"], result["reason"] = "unconfirmed", stopErr.Error()
				return
			}
		}
	}
	invalidatePriorApplyValidations(stateRoot, dir, id, snapshot)
	if prior, readErr := readApplyValidation(path); readErr == nil && prior.Snapshot == snapshot {
		result = validationSummary(prior)
		return
	}
	record := applyValidation{JobID: id, TaskID: stringValue(job["taskId"]), Route: stringValue(job["route"]), Model: stringValue(job["model"]), Repository: repo, Revision: revision, Snapshot: snapshot, Paths: paths, Maintenance: job["maintenance_test_job"] == true,
		SessionOwner: os.Getenv("PURSER_SESSION_OWNER"),
		Status:       "pending", Counts: map[string]int{}, FailedTests: []string{}, UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if err = writeApplyValidation(path, record); err != nil {
		result["reason"] = err.Error()
		return
	}
	_ = contextio.RecordPlanValidation(stateRoot, repo, stringValue(job["taskId"]), id, "PENDING")
	executable, err := applyValidationExecutable()
	if err != nil || isGoTestExecutable(executable) {
		if err == nil {
			err = errors.New("refusing to launch a Go test executable for apply validation")
		}
		record.Status = "launch_error"
		record.Reason = err.Error()
		_ = writeApplyValidation(path, record)
		result = validationSummary(record)
		return
	}
	executable = pluginroot.RuntimeCopy(stateRoot, executable)
	env := setValidationChildEnv(os.Environ())
	pid, identity, err := launchApplyValidation([]string{executable, "validate-apply", stateRoot, key, id}, env, repo)
	if err != nil {
		record.Status = "launch_error"
		record.Reason = err.Error()
		record.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		_ = writeApplyValidation(path, record)
		result = validationSummary(record)
		_ = contextio.RecordPlanValidation(stateRoot, repo, stringValue(job["taskId"]), id, "LAUNCH_ERROR")
		return
	}
	record.PID, record.Identity = pid, identity
	_ = recordApplyValidationProcess(path, pid, identity)
	result = validationSummary(record)
}

// WaitApplyValidation observes the durable apply-validation record until it is
// terminal or the bounded wait expires. Read errors are retried because records
// are atomically replaced and Windows can briefly deny reads during replacement.
func WaitApplyValidation(stateRoot, key, id string) WaitResult {
	return waitApplyValidation(context.Background(), stateRoot, key, id, "")
}

// ObserveApplyValidation locates the receipt through the job's durable repository.
func ObserveApplyValidation(ctx context.Context, stateRoot, id, owner string, maxSeconds int64) WaitResult {
	if len(id) != 64 || !validJobID(id) {
		return WaitResult{Lines: []string{"purser-validation INVALID_ARGUMENT"}, ExitCode: 2}
	}
	var repository string
	job := readJobWithRetry(ctx, filepath.Join(stateRoot, "codex_exec_mcp", "jobs"), id)
	if job == nil || !job.Get("repoRoot", &repository) || repository == "" {
		return WaitResult{Lines: []string{"purser-validation UNKNOWN_JOB"}, ExitCode: 2}
	}
	return waitApplyValidation(ctx, stateRoot, validationRepositoryKey(repository), id, owner, maxSeconds)
}

func addValidationWaiter(value, validation map[string]any, id string) bool {
	switch validation["status"] {
	case "pending", "running", "unconfirmed":
		value["waiter"] = waiter.MCPCall(id, "validation")
		value["next"] = "Call the tool in waiter. Repeat on STILL_WAITING. Use its terminal result to report host validation."
		return true
	}
	return false
}

func waitApplyValidation(ctx context.Context, stateRoot, key, id, owner string, maxSeconds ...int64) WaitResult {
	if !validJobID(id) || len(id) != 64 || len(key) != 64 {
		return WaitResult{Lines: []string{"purser-validation INVALID_ARGUMENT"}, ExitCode: 2}
	}
	if _, err := hex.DecodeString(key); err != nil {
		return WaitResult{Lines: []string{"purser-validation INVALID_ARGUMENT"}, ExitCode: 2}
	}
	started := time.Now()
	maxWaitSeconds := waitMaxSeconds(maxSeconds)
	path := validationRecordPath(stateRoot, key, id)
	for ctx.Err() == nil {
		record, err := readApplyValidation(path)
		if err == nil && record.JobID == id {
			// Receipts from before MCP waiting have no owner. Local callers retain
			// the CLI's compatibility behavior; remote callers check the async index.
			if owner != "" && record.SessionOwner != "" && record.SessionOwner != owner {
				return WaitResult{Lines: []string{"purser-validation SESSION_OWNER_MISMATCH"}, ExitCode: 2}
			}
			if record.Status != "pending" && record.Status != "running" && record.Status != "unconfirmed" {
				line, _ := json.Marshal(map[string]any{"status": record.Status, "reason": record.Reason, "failing_tests": boundedValidationIdentifiers(record.FailedTests)})
				return WaitResult{Lines: []string{"purser-validation " + string(line)}, ExitCode: 0}
			}
		}
		remaining := time.Duration(maxWaitSeconds)*time.Second - time.Since(started)
		if remaining <= 0 {
			return WaitResult{Lines: []string{"purser-validation STILL_WAITING"}, ExitCode: 0}
		}
		waitPoll(ctx, min(100*time.Millisecond, remaining))
	}
	return WaitResult{Lines: []string{"purser-validation SESSION_ENDED"}, ExitCode: 0}
}

func persistApplyValidationSummary(stateRoot, id string, result map[string]any) {
	if stateRoot == "" || id == "" || result == nil {
		return
	}
	path := filepath.Join(stateRoot, "codex_exec_mcp", "jobs", id+".json")
	job, err := Read(path)
	if err != nil {
		return
	}
	if err = job.Set("applyValidation", result); err == nil {
		_ = Write(path, job)
	}
}

func invalidatePriorApplyValidations(stateRoot, dir, currentID, snapshot string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if id == currentID {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		record, err := readApplyValidation(path)
		if err != nil || record.Snapshot == snapshot || record.Status == "pending" || record.Status == "running" || record.Status == "unconfirmed" || record.Status == "interrupted" || record.Status == "stale" {
			continue
		}
		markApplyValidationStale(stateRoot, path, &record, "a later apply changed the repository checkout")
	}
}

func markApplyValidationStale(stateRoot, path string, record *applyValidation, reason string) {
	unlock, err := lease.Lock(path + ".lock")
	if err != nil {
		return
	}
	current, err := readApplyValidation(path)
	if err == nil && current.Status != "pending" && current.Status != "running" && current.Status != "unconfirmed" && current.Status != "stale" {
		if current.PriorStatus == "" {
			current.PriorStatus, current.PriorReason = current.Status, current.Reason
		}
		current.Status, current.Reason = "stale", reason
		if writeApplyValidationUnlocked(path, current) == nil {
			*record = current
		} else {
			err = errors.New("validation record write failed")
		}
	}
	_ = unlock()
	if err != nil || record.Status != "stale" {
		return
	}
	jobPath := filepath.Join(stateRoot, "codex_exec_mcp", "jobs", record.JobID+".json")
	if job, e := Read(jobPath); e == nil {
		values := recordMap(job)
		_ = job.Set("applyValidation", validationSummary(*record))
		_ = Write(jobPath, job)
		_ = contextio.RecordPlanValidation(stateRoot, record.Repository, stringValue(values["taskId"]), record.JobID, "STALE")
	}
}

// ApplyValidationResult refreshes a durable result against the live checkout before returning it.
func ApplyValidationResult(stateRoot, repository, jobID string) map[string]any {
	path := validationRecordPath(stateRoot, validationRepositoryKey(repository), jobID)
	record, err := readApplyValidation(path)
	if err != nil {
		return nil
	}
	_, snapshot, err := checkoutRevision(repository)
	if err != nil {
		markApplyValidationStale(stateRoot, path, &record, "repository checkout could not be verified after validation")
		return validationSummary(record)
	}
	if snapshot != record.Snapshot && record.Status != "pending" && record.Status != "running" && record.Status != "unconfirmed" {
		markApplyValidationStale(stateRoot, path, &record, "repository checkout changed after validation")
	}
	return validationSummary(record)
}

// MaintenanceApplyValidation returns the terminal status and revision recorded
// for a maintenance job by the host validator.
func MaintenanceApplyValidation(stateRoot, repository, jobID string) (string, string, error) {
	record, err := readApplyValidation(validationRecordPath(stateRoot, validationRepositoryKey(repository), jobID))
	if err != nil {
		return "", "", err
	}
	if record.JobID != jobID || !record.Maintenance || !sameApplyProjectPath(record.Repository, repository) {
		return "", "", errors.New("host validation record does not match the maintenance job")
	}
	return record.Status, record.Revision, nil
}

func validationSummary(r applyValidation) map[string]any {
	value := map[string]any{"status": r.Status, "counts": r.Counts, "failing_tests": boundedValidationIdentifiers(r.FailedTests), "reason": r.Reason, "packages": boundedValidationIdentifiers(r.Packages)}
	if r.PriorStatus != "" {
		value["prior_status"] = r.PriorStatus
	}
	if r.PriorReason != "" {
		value["prior_reason"] = r.PriorReason
	}
	if r.Lint != "" {
		value["lint"] = r.Lint
	}
	if r.PluginStatus != "" {
		value["plugin_test"] = map[string]any{"status": r.PluginStatus, "reason": r.PluginReason}
	}
	return value
}

func boundedValidationIdentifiers(values []string) []string {
	const maxIdentifiers, maxLength = 100, 512
	if len(values) > maxIdentifiers {
		values = values[:maxIdentifiers]
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if len(value) > maxLength {
			value = value[:maxLength]
		}
		out = append(out, strings.ToValidUTF8(value, ""))
	}
	return out
}

func validationPaths(value any) []string {
	switch paths := value.(type) {
	case []string:
		return append([]string(nil), paths...)
	case []any:
		out := make([]string, 0, len(paths))
		for _, path := range paths {
			if text, ok := path.(string); ok {
				out = append(out, text)
			}
		}
		return out
	default:
		return nil
	}
}

func validationRepositoryKey(repo string) string {
	root, _ := filepath.Abs(repo)
	h := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(root))))
	return hex.EncodeToString(h[:])
}

func validationRecordPath(root, key, id string) string {
	return filepath.Join(root, "apply_validation", key, id+".json")
}

func readApplyValidation(path string) (applyValidation, error) {
	var value applyValidation
	b, err := os.ReadFile(path)
	if err != nil {
		return value, err
	}
	err = json.Unmarshal(b, &value)
	return value, err
}

func writeApplyValidation(path string, value applyValidation) (err error) {
	unlock, err := lease.Lock(path + ".lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	return writeApplyValidationUnlocked(path, value)
}

func writeApplyValidationUnlocked(path string, value applyValidation) error {
	value.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return atomicWrite(path, b)
}

func recordApplyValidationProcess(path string, pid int, identity int64) (err error) {
	unlock, err := lease.Lock(path + ".lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	record, err := readApplyValidation(path)
	if err != nil {
		return err
	}
	if record.Status != "pending" && record.Status != "running" {
		return nil
	}
	record.PID, record.Identity = pid, identity
	return writeApplyValidationUnlocked(path, record)
}

func checkoutRevision(repo string) (string, string, error) {
	backoff := gitRetryBackoff[:]
	for {
		revision, snapshot, err := checkoutRevisionOnce(repo, &backoff)
		if err == nil || !errors.Is(err, errGitIndexLocked) || !waitGitRetry(&backoff) {
			return revision, snapshot, err
		}
	}
}

var errGitIndexLocked = errors.New("git index locked")
var gitRetryBackoff = [...]time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1500 * time.Millisecond}

func checkoutRevisionOnce(repo string, backoff *[]time.Duration) (string, string, error) {
	head, err := runGitWithBackoff(repo, nil, backoff, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	revision := string(bytes.TrimSpace(head))
	index, err := runGitWithBackoff(repo, nil, backoff, "rev-parse", "--git-path", "index")
	if err != nil {
		return "", "", err
	}
	indexPath := string(bytes.TrimSpace(index))
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(repo, indexPath)
	}
	if _, err = os.Stat(indexPath + ".lock"); err == nil {
		return "", "", fmt.Errorf("%w: %s.lock", errGitIndexLocked, indexPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	indexData, err := os.ReadFile(indexPath)
	if err != nil {
		return "", "", err
	}
	tempIndex, err := os.CreateTemp(filepath.Dir(indexPath), "purser-validation-index-")
	if err != nil {
		return "", "", err
	}
	tempPath := tempIndex.Name()
	if err = tempIndex.Close(); err != nil {
		removeErr := os.Remove(tempPath)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		return "", "", errors.Join(err, removeErr)
	}
	defer func() { _ = os.Remove(tempPath) }()
	if err = os.WriteFile(tempPath, indexData, 0600); err != nil {
		return "", "", err
	}
	env := replaceValidationEnv(os.Environ(), "GIT_INDEX_FILE", tempPath)
	// --modified also includes tracked files replaced by directories.
	deleted, err := runGitWithBackoff(repo, env, backoff, "ls-files", "--deleted", "--modified", "-z")
	if err != nil {
		return "", "", err
	}
	if len(deleted) > 0 {
		candidates := make(map[string]bool)
		for _, path := range strings.Split(string(deleted), "\x00") {
			candidates[path] = true
		}
		staged, err := runGitWithBackoff(repo, env, backoff, "ls-files", "--stage", "-z")
		if err != nil {
			return "", "", err
		}
		for _, entry := range strings.Split(string(staged), "\x00") {
			header, path, ok := strings.Cut(entry, "\t")
			if !ok || !candidates[path] || strings.HasPrefix(header, "160000 ") {
				continue
			}
			info, statErr := os.Lstat(filepath.Join(repo, filepath.FromSlash(path)))
			if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return "", "", statErr
			}
			if statErr == nil && info.IsDir() {
				return "", "", fmt.Errorf("tracked file replaced by directory: %s", path)
			}
		}
	}
	if _, err = runGitWithBackoff(repo, env, backoff, "add", "-A"); err != nil {
		return "", "", err
	}
	if _, err = runGitWithBackoff(repo, env, backoff, "add", "--renormalize", "--", "."); err != nil {
		return "", "", err
	}
	tree, err := runGitWithBackoff(repo, env, backoff, "write-tree")
	if err != nil {
		return "", "", err
	}
	snapshot := strings.TrimSpace(string(tree))
	return revision, snapshot, nil
}

func runGit(repo string, env []string, args ...string) ([]byte, error) {
	backoff := gitRetryBackoff[:]
	return runGitWithBackoff(repo, env, &backoff, args...)
}

func waitGitRetry(backoff *[]time.Duration) bool {
	if len(*backoff) == 0 {
		return false
	}
	delay := (*backoff)[0]
	*backoff = (*backoff)[1:]
	time.Sleep(delay)
	return true
}

func runGitWithBackoff(repo string, env []string, backoff *[]time.Duration, args ...string) ([]byte, error) {
	for {
		cmd := proc.Hide(exec.Command("git", args...))
		cmd.Dir, cmd.Env = repo, env
		output, err := cmd.Output()
		if err == nil {
			return output, nil
		}
		var exitErr *exec.ExitError
		stderr := ""
		if errors.As(err, &exitErr) {
			stderr = strings.TrimSpace(string(exitErr.Stderr))
		}
		if isTransientGitLockFailure(stderr) && waitGitRetry(backoff) {
			continue
		}
		if stderr == "" {
			stderr = strings.TrimSpace(err.Error())
		}
		return nil, fmt.Errorf("git %s failed: %s", strings.Join(args, " "), stderr)
	}
}

func isTransientGitLockFailure(stderr string) bool {
	message := strings.ToLower(stderr)
	return strings.Contains(message, ".lock") || strings.Contains(message, "cannot lock ref") ||
		strings.Contains(message, "another git process seems to be running")
}

func replaceValidationEnv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		i := strings.IndexByte(entry, '=')
		if i <= 0 || validationEnvKey(entry[:i], runtime.GOOS) != validationEnvKey(key, runtime.GOOS) {
			out = append(out, entry)
		}
	}
	return append(out, key+"="+value)
}

func validationEnvKey(key, goos string) string {
	if goos == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

func validationPackageSnapshot(repo string, packages []string) (string, error) {
	roots := map[string]struct{}{}
	for _, spec := range packages {
		parts := strings.SplitN(spec, "|", 2)
		if len(parts) != 2 {
			continue
		}
		root := parts[0]
		pkg := parts[1]
		if pkg == "." || strings.HasPrefix(pkg, "./") {
			root = filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(pkg, "./")))
		}
		absolute, err := filepath.Abs(root)
		if err != nil {
			return "", err
		}
		relative, err := filepath.Rel(repo, absolute)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
			return "", errors.New("validation package escapes repository")
		}
		roots[filepath.ToSlash(filepath.Clean(relative))] = struct{}{}
	}
	ordered := make([]string, 0, len(roots))
	for root := range roots {
		ordered = append(ordered, root)
	}
	sort.Strings(ordered)
	h := sha256.New()
	for _, root := range ordered {
		files, err := runGit(repo, nil, "ls-files", "-z", "--", root)
		if err != nil {
			return "", err
		}
		for _, raw := range bytes.Split(files, []byte{0}) {
			if len(raw) == 0 {
				continue
			}
			name := filepath.FromSlash(string(raw))
			data, readErr := os.ReadFile(filepath.Join(repo, name))
			_, _ = h.Write(raw)
			_, _ = h.Write([]byte{0})
			if readErr == nil {
				_, _ = h.Write(data)
			} else if errors.Is(readErr, os.ErrNotExist) {
				_, _ = h.Write([]byte("<deleted>"))
			} else {
				return "", readErr
			}
			_, _ = h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// RunApplyValidation is the private detached worker entry point.
func RunApplyValidation(stateRoot, key, id string) (resultErr error) {
	if !validJobID(id) || len(id) != 64 || len(key) != 64 {
		return errors.New("invalid apply validation identity")
	}
	if _, err := hex.DecodeString(key); err != nil {
		return errors.New("invalid apply validation repository key")
	}
	path := validationRecordPath(stateRoot, key, id)
	record, err := readApplyValidation(path)
	if err != nil {
		return err
	}
	if record.JobID != id || record.Status != "pending" {
		return errors.New("validation is not pending")
	}
	lock, err := contextio.LockFileBlocking(filepath.Join(stateRoot, "apply_validation", key, "repository.lock"))
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, lock()) }()
	record, err = readApplyValidation(path)
	if err != nil {
		return err
	}
	if record.JobID != id || record.Status != "pending" {
		return errors.New("validation is not pending")
	}
	cacheUser, err := acquireCacheUser(stateRoot)
	if err != nil {
		return err
	}
	defer cacheUser()
	record.Status = "running"
	record.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err = writeApplyValidation(path, record); err != nil {
		return err
	}
	_, snapshot, err := checkoutRevision(record.Repository)
	if err != nil {
		return finishValidation(stateRoot, path, &record, "launch_error", err.Error())
	}
	if snapshot != record.Snapshot {
		return finishValidation(stateRoot, path, &record, "stale", "checkout changed before validation started")
	}
	// Maintenance validates only its own patch; earlier unvalidated paths need
	// the generic checks, so the next ordinary apply carries them.
	if !record.Maintenance {
		if err = carryUnvalidatedApplyPaths(path, &record); err != nil {
			return finishValidation(stateRoot, path, &record, "launch_error", err.Error())
		}
	}
	goRoot, modules, packages, err := "", []string(nil), []string(nil), error(nil)
	maintenanceGo := ""
	var maintenanceCommand *maintenanceValidationCommand
	if record.Maintenance {
		var selected maintenanceValidation
		selected, err = selectMaintenanceValidation(stateRoot, record)
		goRoot, modules, packages, maintenanceGo = selected.root, selected.modules, selected.packages, selected.goPath
		maintenanceCommand = selected.command
	} else {
		goRoot, modules, packages, err = selectValidationPackages(stateRoot, record.Repository, record.Paths)
	}
	validationState, validationReason := "", ""
	if err != nil {
		validationState, validationReason = validationFailureState(err), err.Error()
		if record.Maintenance {
			validationState = "failed"
		}
	}
	record.Packages = boundedValidationIdentifiers(packages)
	if len(packages) > 0 {
		record.TestedSnapshot, err = validationPackageSnapshot(record.Repository, record.Packages)
		if err != nil {
			return finishValidation(stateRoot, path, &record, "stale", "validated checkout snapshot could not be recorded")
		}
		if err = writeApplyValidation(path, record); err != nil {
			return err
		}
	}
	profileConfig := profile.LoadProfile(record.Repository)
	customCommand := ""
	if !record.Maintenance && profileConfig.ValidationCommand != nil {
		customCommand = *profileConfig.ValidationCommand
	}
	ecosystemCommands := []ecosystemValidationCommand{}
	if !record.Maintenance && customCommand == "" {
		ecosystemCommands = selectEcosystemValidationCommands(record.Repository, record.Paths)
	}
	if len(packages) == 0 && !touchesPlugin(record.Paths) && customCommand == "" && len(ecosystemCommands) == 0 && maintenanceCommand == nil && validationState == "" {
		return finishValidation(stateRoot, path, &record, "skipped", "no Go packages or plugin paths were changed")
	}
	logPath := filepath.Join(filepath.Dir(path), id+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return finishValidation(stateRoot, path, &record, "launch_error", err.Error())
	}
	defer func() {
		if closeErr := logFile.Close(); closeErr != nil && resultErr != nil {
			resultErr = errors.Join(resultErr, closeErr)
		}
	}()
	for _, module := range modules {
		env := moduleValidationEnvironment(stateRoot, module, record.Maintenance)
		if len(packages) > 0 {
			pkgs := packagesForModule(packages, goRoot, module)
			if len(pkgs) > 0 {
				args := append([]string{"vet", "-p", "2"}, pkgs...)
				commandArgs := args
				if record.Maintenance {
					commandArgs = append([]string{maintenanceGo, "vet", "-mod=readonly", "-p", "2"}, pkgs...)
				}
				recordedArgs := args
				if record.Maintenance {
					recordedArgs = commandArgs[1:]
				}
				record.Commands = appendValidationCommand(record.Commands, "go "+strings.Join(recordedArgs, " "))
				if err = runApplyValidationCommand(module, env, commandArgs, validationBudget(len(pkgs)), logFile, nil); err != nil {
					if errors.Is(err, errTreeUnconfirmed) {
						return finishValidation(stateRoot, path, &record, "unconfirmed", err.Error())
					}
					setValidationOutcome(&validationState, &validationReason, validationFailureState(err), "go vet failed")
				}
			}
		}
	}
	if len(packages) > 0 {
		for _, module := range modules {
			env := moduleValidationEnvironment(stateRoot, module, record.Maintenance)
			pkgs := packagesForModule(packages, goRoot, module)
			if len(pkgs) == 0 {
				continue
			}
			args := append([]string{"test", "-p", "2", "-json"}, pkgs...)
			commandArgs := args
			if record.Maintenance {
				commandArgs = append([]string{maintenanceGo, "test", "-mod=readonly", "-p", "2", "-json"}, pkgs...)
			}
			recordedArgs := args
			if record.Maintenance {
				recordedArgs = commandArgs[1:]
			}
			record.Commands = appendValidationCommand(record.Commands, "go "+strings.Join(recordedArgs, " "))
			if err = runApplyValidationCommand(module, env, commandArgs, validationBudget(len(pkgs)), logFile, &record); err != nil {
				if errors.Is(err, errTreeUnconfirmed) {
					return finishValidation(stateRoot, path, &record, "unconfirmed", err.Error())
				}
				setValidationOutcome(&validationState, &validationReason, validationFailureState(err), validationCommandFailureReason("go test", err, &record))
			} else if validationState == "" && record.Reason != "" {
				validationReason = record.Reason
			}
			record.testsRan = record.testsRan || err == nil || validationFailureState(err) == "failed"
		}

		if !record.Maintenance {
			if lint, lookErr := validationLookPath(lintExecutableName()); lookErr == nil {
				// Revision is the pre-apply commit: checkoutRevision reads HEAD before the job's changes are committed.
				record.Lint = runApplyValidationLint(record.Repository, lint, record.Revision, validationEnvironment(stateRoot))
			}
		}
	}
	if maintenanceCommand != nil {
		check := maintenanceCommand
		record.Commands = appendValidationCommand(record.Commands, check.label+" "+strings.Join(check.args[1:], " "))
		if err = runApplyValidationCommand(check.dir, check.env, check.args, validationBudget(0), logFile, nil); err != nil {
			if errors.Is(err, errTreeUnconfirmed) {
				return finishValidation(stateRoot, path, &record, "unconfirmed", err.Error())
			}
			setValidationOutcome(&validationState, &validationReason, validationFailureState(err), check.label+" failed")
		}
		record.testsRan = record.testsRan || err == nil || validationFailureState(err) == "failed"
	}
	if customCommand != "" {
		shell, shellArgs, tool := validationShell(customCommand)
		if binary, lookErr := validationLookPath(shell); lookErr != nil {
			setValidationOutcome(&validationState, &validationReason, "skipped", tool+" is unavailable")
		} else {
			args := append([]string{binary}, shellArgs...)
			record.Commands = appendValidationCommand(record.Commands, tool+" -c "+customCommand)
			if err = runApplyValidationCommand(record.Repository, validationEnvironment(stateRoot), args, validationBudget(0), logFile, nil); err != nil {
				if errors.Is(err, errTreeUnconfirmed) {
					return finishValidation(stateRoot, path, &record, "unconfirmed", err.Error())
				}
				setValidationOutcome(&validationState, &validationReason, validationFailureState(err), "validation command failed")
			}
			record.testsRan = record.testsRan || err == nil || validationFailureState(err) == "failed"
		}
	} else {
		for _, check := range ecosystemCommands {
			binary, lookErr := validationLookPath(check.tool)
			if lookErr != nil && check.tool == "python" {
				check.tool = "python3"
				binary, lookErr = validationLookPath(check.tool)
			}
			if lookErr != nil {
				setValidationOutcome(&validationState, &validationReason, "skipped", check.tool+" is unavailable")
				continue
			}
			args := []string{binary}
			args = append(args, check.args...)
			record.Commands = appendValidationCommand(record.Commands, check.tool+" "+strings.Join(check.args, " "))
			if err = runApplyValidationCommand(check.dir, validationEnvironment(stateRoot), args, validationBudget(0), logFile, nil); err != nil {
				if errors.Is(err, errTreeUnconfirmed) {
					return finishValidation(stateRoot, path, &record, "unconfirmed", err.Error())
				}
				setValidationOutcome(&validationState, &validationReason, validationFailureState(err), check.label+" failed")
			}
			record.testsRan = record.testsRan || err == nil || validationFailureState(err) == "failed"
		}
	}
	if !record.Maintenance && touchesPlugin(record.Paths) {
		env := validationEnvironment(stateRoot)
		claude, lookErr := validationLookPath("claude")
		if lookErr != nil {
			record.PluginStatus, record.PluginReason = "skipped", "claude binary is unavailable"
			setValidationOutcome(&validationState, &validationReason, "skipped", record.PluginReason)
		} else {
			files, listErr := trackedPluginTestFiles(record.Repository)
			if listErr != nil {
				record.PluginStatus, record.PluginReason = validationFailureState(listErr), "claude plugin test failed"
				setValidationOutcome(&validationState, &validationReason, record.PluginStatus, record.PluginReason)
			} else if len(files) == 0 {
				record.PluginStatus, record.PluginReason = "skipped", "no tracked plugin test files"
				setValidationOutcome(&validationState, &validationReason, "skipped", record.PluginReason)
			} else {
				record.PluginStatus = "passed"
				for _, file := range files {
					args := []string{claude, "plugin", "test", "--file", file, "."}
					record.Commands = appendValidationCommand(record.Commands, "claude plugin test --file "+file)
					if err = runApplyValidationCommand(record.Repository, env, args, validationBudget(0), logFile, nil); err != nil {
						if errors.Is(err, errTreeUnconfirmed) {
							return finishValidation(stateRoot, path, &record, "unconfirmed", err.Error())
						}
						record.PluginStatus, record.PluginReason = validationFailureState(err), "claude plugin test failed"
						setValidationOutcome(&validationState, &validationReason, record.PluginStatus, record.PluginReason)
					}
					record.testsRan = record.testsRan || err == nil || validationFailureState(err) == "failed"
				}
			}
		}
	}
	if validationState != "" {
		return finishValidation(stateRoot, path, &record, validationState, validationReason)
	}
	return finishValidation(stateRoot, path, &record, "passed", validationReason)
}

func lintExecutableName() string {
	if runtime.GOOS == "windows" {
		return "golangci-lint.exe"
	}
	return "golangci-lint"
}

func runApplyValidationLint(repository, executable, revision string, env []string) string {
	if len(revision) != 40 && len(revision) != 64 {
		return "skipped: no base revision"
	}
	if _, err := hex.DecodeString(revision); err != nil {
		return "skipped: no base revision"
	}
	args := []string{executable, "run", "--new-from-rev=" + revision, "--output.json.path=stdout"}
	var output bytes.Buffer
	err := runApplyValidationCommand(repository, env, args, 2*time.Minute, &output, nil)
	if errors.Is(err, context.DeadlineExceeded) {
		return "skipped: timeout"
	}
	var result struct {
		Issues []struct {
			FromLinter string `json:"FromLinter"`
		} `json:"Issues"`
	}
	if json.Unmarshal(output.Bytes(), &result) != nil || (err != nil && len(result.Issues) == 0) {
		if err != nil {
			return "skipped: error"
		}
		return "skipped: invalid output"
	}
	if len(result.Issues) == 0 {
		return "clean"
	}
	counts := make(map[string]int)
	for _, issue := range result.Issues {
		if issue.FromLinter != "" {
			counts[issue.FromLinter]++
		}
	}
	linters := make([]string, 0, len(counts))
	for linter := range counts {
		linters = append(linters, linter)
	}
	sort.Strings(linters)
	parts := make([]string, 0, len(linters))
	for _, linter := range linters {
		parts = append(parts, fmt.Sprintf("%s %d", linter, counts[linter]))
	}
	line := fmt.Sprintf("%d new issues: %s", len(result.Issues), strings.Join(parts, ", "))
	if len(line) > 120 {
		line = line[:120]
	}
	return line
}

func carryUnvalidatedApplyPaths(path string, current *applyValidation) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	paths := append([]string(nil), current.Paths...)
	current.carriedRecords = map[string]string{}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" || entry.Name() == filepath.Base(path) {
			continue
		}
		priorPath := filepath.Join(filepath.Dir(path), entry.Name())
		unlock, lockErr := lease.Lock(priorPath + ".lock")
		if lockErr != nil {
			continue
		}
		prior, readErr := readApplyValidation(priorPath)
		_ = unlock()
		if readErr != nil {
			continue
		}
		if prior.CoveredBy != "" || prior.Repository != current.Repository || prior.Snapshot == current.Snapshot ||
			(prior.Status != "pending" && prior.Status != "stale" && prior.Status != "superseded") {
			continue
		}
		paths = append(paths, prior.Paths...)
		current.carriedRecords[priorPath] = prior.Snapshot
	}
	for i, value := range paths {
		paths[i] = filepath.ToSlash(filepath.Clean(filepath.FromSlash(value)))
	}
	sort.Strings(paths)
	current.Paths = uniqueStrings(paths)
	return nil
}

func validationFailureState(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) || errors.Is(err, os.ErrNotExist) {
		return "launch_error"
	}
	return "failed"
}

func validationCommandFailureReason(label string, err error, record *applyValidation) string {
	if errors.Is(err, context.DeadlineExceeded) {
		if record != nil && record.RunningPackage != "" {
			return label + " timed out while package " + record.RunningPackage + " was running"
		}
		return label + " timed out"
	}
	if record != nil && len(record.FailedPackages) == 0 && len(record.FailedTests) == 0 {
		return label + " failed: " + err.Error() + "; no failing package found in output"
	}
	return label + " failed"
}

// RecoverApplyValidations marks detached checks left without a live owner as interrupted.
func RecoverApplyValidations(stateRoot string) {
	base := filepath.Join(stateRoot, "apply_validation")
	keys, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, entry := range keys {
		if entry.IsDir() {
			dir := filepath.Join(base, entry.Name())
			unlock, lockErr := lease.Lock(filepath.Join(dir, "enqueue.lock"))
			if lockErr != nil {
				continue
			}
			recoverApplyValidationsInDirectory(stateRoot, dir)
			_ = unlock()
		}
	}
}

func recoverApplyValidationsInDirectory(stateRoot, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" || entry.Name() == "enqueue.lock" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		unlock, lockErr := lease.Lock(path + ".lock")
		if lockErr != nil {
			continue
		}
		record, readErr := readApplyValidation(path)
		if readErr != nil || record.Status != "pending" && record.Status != "running" && record.Status != "unconfirmed" || record.PID > 0 && record.Identity > 0 && recoveryProcessState(record.PID, uint64(record.Identity)) != "DEAD" {
			_ = unlock()
			continue
		}
		if record.TreeReceipt != "" {
			if stopped, stopErr := treeStopped(filepath.Dir(path), record.JobID, record.TreeReceipt); !stopped {
				record.Status, record.Reason = "unconfirmed", stopErr.Error()
				_ = writeApplyValidationUnlocked(path, record)
				_ = unlock()
				continue
			}
		}
		record.Status, record.Reason = "interrupted", "validation process no longer matches its recorded identity"
		writeErr := writeApplyValidationUnlocked(path, record)
		_ = unlock()
		if writeErr != nil {
			continue
		}
		jobPath := filepath.Join(stateRoot, "codex_exec_mcp", "jobs", record.JobID+".json")
		if job, e := Read(jobPath); e == nil {
			task := stringValue(recordMap(job)["taskId"])
			_ = job.Set("applyValidation", validationSummary(record))
			_ = Write(jobPath, job)
			_ = contextio.RecordPlanValidation(stateRoot, record.Repository, task, record.JobID, "INTERRUPTED")
		}
	}
}

func finishValidation(root, path string, record *applyValidation, status, reason string) error {
	// Preserve the test outcome before freshness checks can invalidate the receipt.
	if status == "passed" || status == "failed" || status == "timeout" {
		if record.FinishedAt == "" {
			record.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		started, startErr := time.Parse(time.RFC3339Nano, record.StartedAt)
		finished, _ := time.Parse(time.RFC3339Nano, record.FinishedAt)
		payload := map[string]any{
			"job_id": record.JobID, "applied_snapshot": record.Snapshot, "applied_revision": record.Revision,
			"validation_status": status, "validation_reason": strings.ToValidUTF8(reason[:min(len(reason), 4200)], ""),
			"failing_tests": boundedValidationIdentifiers(record.FailedTests), "packages": boundedValidationIdentifiers(record.Packages),
		}
		if startErr == nil && !finished.Before(started) {
			payload["duration_ms"] = finished.Sub(started).Milliseconds()
		}
		for name, value := range map[string]string{"route": record.Route, "model": record.Model} {
			if value != "" {
				payload[name] = value
			}
		}
		identity := record.JobID + ":" + record.Snapshot + ":" + record.StartedAt
		_ = enforce.EmitApplyValidationObservation(root, record.Repository, record.TaskID, identity, record.FinishedAt, payload)
	}
	_, currentSnapshot, err := checkoutRevision(record.Repository)
	packageSnapshot := ""
	if err == nil && record.TestedSnapshot != "" {
		packageSnapshot, err = validationPackageSnapshot(record.Repository, record.Packages)
	}
	if err == nil && status != "launch_error" && status != "unconfirmed" && status != "stale" && (currentSnapshot != record.Snapshot || packageSnapshot != record.TestedSnapshot) {
		status = "stale"
		reason = "checkout changed during validation"
	} else if err != nil && status == "passed" {
		status = "stale"
		reason = "checkout snapshot could not be verified after validation"
	}
	if current, readErr := readApplyValidation(path); readErr == nil {
		record.TreeReceipt = current.TreeReceipt
	}
	record.Status, record.Reason = status, reason
	completed := record.testsRan && (status == "passed" || status == "failed")
	if completed {
		// Later applies can mark this receipt stale without undoing its completed tests.
		record.CoveredBy = record.JobID
	}
	if err = writeApplyValidation(path, *record); err != nil {
		return err
	}
	if completed {
		for priorPath, snapshot := range record.carriedRecords {
			unlock, lockErr := lease.Lock(priorPath + ".lock")
			if lockErr != nil {
				continue
			}
			prior, readErr := readApplyValidation(priorPath)
			if readErr == nil && prior.Snapshot == snapshot && prior.CoveredBy == "" {
				prior.CoveredBy = record.JobID
				_ = writeApplyValidationUnlocked(priorPath, prior)
			}
			_ = unlock()
		}
	}
	jobPath := filepath.Join(root, "codex_exec_mcp", "jobs", record.JobID+".json")
	if job, e := Read(jobPath); e == nil {
		values := recordMap(job)
		_ = job.Set("applyValidation", validationSummary(*record))
		_ = Write(jobPath, job)
		_ = contextio.RecordPlanValidation(root, record.Repository, stringValue(values["taskId"]), record.JobID, mapValidationState(status, reason))
	}
	if status == "failed" || status == "timeout" {
		summarizeApplyValidationFailure(record, strings.TrimSuffix(path, ".json")+".log")
	}
	return nil
}

func mapValidationState(status, reason string) string {
	if status == "passed" {
		return "PASS"
	}
	return strings.ToUpper(status)
}

// summarizeApplyValidationFailure is the hook for the separately owned failure summarizer.
func summarizeApplyValidationFailure(_ *applyValidation, _ string) {}

type limitedCapture struct {
	mu       sync.Mutex
	file     io.Writer
	limit    int64
	kept     int64
	head     int64
	tail     []byte
	overflow bool
	closed   bool
}

func (w *limitedCapture) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return len(p), nil
	}
	n := len(p)
	if w.kept < w.head {
		take := int64(n)
		if take > w.head-w.kept {
			take = w.head - w.kept
		}
		written, err := w.file.Write(p[:take])
		w.kept += int64(written)
		if err != nil {
			return written, err
		}
		p = p[take:]
	}
	if len(p) > 0 {
		const marker = "\n...[validation output truncated; tail follows]...\n"
		capacity := int(w.limit - int64(len(marker)))
		if capacity > 0 {
			tailLimit := capacity - int(w.head)
			if tailLimit > 0 {
				w.tail = append(w.tail, p...)
				if len(w.tail) > tailLimit {
					w.overflow = true
					w.tail = append(w.tail[:0], w.tail[len(w.tail)-tailLimit:]...)
				}
			}
		}
	}
	return n, nil
}

func (w *limitedCapture) Finish() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.overflow {
		marker := []byte("\n...[validation output truncated; tail follows]...\n")
		if _, err := w.file.Write(marker); err != nil {
			return err
		}
	}
	_, err := w.file.Write(w.tail)
	return err
}

func runValidationCommand(dir string, env, args []string, timeout time.Duration, log io.Writer, record *applyValidation) (resultErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	bin := "go"
	if len(args) > 0 && filepath.IsAbs(args[0]) {
		bin, args = args[0], args[1:]
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	proc.ConfigureProcessTreeKill(cmd)
	proc.ConfigureBelowNormalPriority(cmd)
	capture := &limitedCapture{file: log, limit: validationOutputLimit}
	if file, ok := log.(*os.File); ok {
		if info, statErr := file.Stat(); statErr == nil {
			capture.kept = info.Size()
		}
	}
	if capture.kept > capture.limit {
		capture.kept = capture.limit
	}
	available := capture.limit - capture.kept
	capture.head = capture.kept + available/2
	parsed := &testJSONCapture{record: record}
	if record != nil {
		cmd.Stdout = io.MultiWriter(capture, parsed)
	} else {
		cmd.Stdout = capture
	}
	cmd.Stderr = capture
	var overriddenExit error
	defer func() {
		if finishErr := capture.Finish(); finishErr != nil {
			if overriddenExit != nil {
				record.ValidationNote = ""
				resultErr = overriddenExit
			} else if resultErr != nil {
				resultErr = errors.Join(resultErr, finishErr)
			}
		}
	}()
	receiptPath := ""
	if file, ok := log.(*os.File); ok {
		validationPath := strings.TrimSuffix(file.Name(), ".log") + ".json"
		current, readErr := readApplyValidation(validationPath)
		if readErr == nil {
			prepared, prepareErr := prepareTreeReceipt(filepath.Dir(validationPath), current.JobID, current.TreeReceipt)
			if prepareErr != nil {
				return prepareErr
			}
			receiptPath = prepared
			current.TreeReceipt = receiptPath
			if err := writeApplyValidation(validationPath, current); err != nil {
				return err
			}
			if record != nil {
				record.TreeReceipt = receiptPath
			}
		}
	}
	supervised, err := startSupervisedCommand(ctx, cmd, receiptPath)
	if err != nil {
		if receiptPath != "" {
			err = errors.Join(err, writeTreeReceipt(receiptPath, true, err))
		}
		return err
	}
	r, err := supervised.wait()
	if record != nil {
		parsed.Finish()
	}
	if !r.Confirmed {
		return errors.Join(err, errTreeUnconfirmed)
	}

	if ctx.Err() != nil && record != nil && parsed.allPackagesSucceeded() {
		record.Reason = "passed; leftover child process held output"
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if record != nil && !capture.overflow {
		if note := abnormalGoTestExitOverride(err, parsed, validationCommandPackages(args), runtime.GOOS); note != "" {
			overriddenExit = err
			record.ValidationNote = note
			return nil
		}
	}
	return err
}

func validationCommandPackages(args []string) []string {
	for i, arg := range args {
		if arg == "-json" {
			packages := append([]string(nil), args[i+1:]...)
			for _, pkg := range packages {
				if strings.HasPrefix(pkg, "-") || strings.Contains(pkg, "...") || pkg == "." {
					return nil
				}
			}
			return packages
		}
	}
	return nil
}

func abnormalGoTestExitOverride(err error, capture *testJSONCapture, selected []string, goos string) string {
	if goos != "windows" || len(selected) == 0 || capture == nil || capture.record == nil {
		return ""
	}
	capture.Finish()
	if capture.invalidStream || capture.buildFailure {
		return ""
	}
	exit, ok := err.(workerExitError)
	if !ok || (exit.code != -1 && int64(exit.code) != 0xffffffff) {
		return ""
	}
	if capture.record.Counts["packages_failed"] != 0 || capture.record.Counts["tests_failed"] != 0 || len(capture.running) != 0 {
		return ""
	}
	if len(capture.packages) != len(selected) {
		return ""
	}
	seen := make(map[string]bool, len(selected))
	for _, pkg := range selected {
		matched := ""
		for got := range capture.packages {
			if got == pkg || strings.HasSuffix(got, "/"+strings.TrimPrefix(pkg, "./")) {
				if matched != "" {
					return ""
				}
				matched = got
			}
		}
		if matched == "" || (capture.packages[matched] != "pass" && capture.packages[matched] != "skip") || seen[matched] {
			return ""
		}
		seen[matched] = true
	}
	return "go_test_root_exit_minus_one_all_packages_passed"
}

func setValidationChildEnv(env []string) []string {
	filtered := make([]string, 0, len(env)+1)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, applyValidationChildEnv) {
			filtered = append(filtered, entry)
		}
	}
	return append(filtered, applyValidationChildEnv+"=1")
}

type testJSONCapture struct {
	record        *applyValidation
	pending       []byte
	running       []string
	packages      map[string]string
	discardLine   bool
	invalidStream bool
	buildFailure  bool
}

func (b *testJSONCapture) allPackagesSucceeded() bool {
	for _, action := range b.packages {
		if action != "pass" && action != "skip" {
			return false
		}
	}
	return len(b.packages) > 0 && len(b.running) == 0 && b.record.Counts["packages_failed"] == 0 && b.record.Counts["tests_failed"] == 0
}

func (b *testJSONCapture) Write(value []byte) (int, error) {
	original := len(value)
	for len(value) > 0 {
		end := bytes.IndexByte(value, '\n')
		if end < 0 {
			if b.discardLine {
				break
			}
			if len(b.pending)+len(value) <= validationOutputLimit {
				b.pending = append(b.pending, value...)
			} else {
				b.pending = b.pending[:0]
				b.discardLine = true
				b.invalidStream = true
			}
			break
		}
		if b.discardLine {
			b.discardLine = false
			b.pending = b.pending[:0]
			value = value[end+1:]
			continue
		}
		if len(b.pending)+end > validationOutputLimit {
			b.pending = b.pending[:0]
			b.discardLine = false
			value = value[end+1:]
			continue
		}
		b.pending = append(b.pending, value[:end]...)
		parseTestJSONLine(b.pending, b)
		b.pending = b.pending[:0]
		value = value[end+1:]
	}
	return original, nil
}

func (b *testJSONCapture) Finish() {
	if len(b.pending) > 0 {
		parseTestJSONLine(b.pending, b)
		b.pending = nil
	}
}

func parseTestJSONLine(data []byte, capture *testJSONCapture) {
	record := capture.record
	if record.Counts == nil {
		record.Counts = map[string]int{}
	}
	var event struct {
		Action  string
		Test    string
		Package string
		Output  string
	}
	if json.Unmarshal(bytes.TrimSpace(data), &event) != nil {
		if len(bytes.TrimSpace(data)) > 0 {
			capture.invalidStream = true
		}
		return
	}
	if event.Action == "build-fail" || (event.Action == "output" && strings.HasPrefix(strings.TrimSpace(event.Output), "# ")) {
		capture.buildFailure = true
	}
	if event.Test != "" {
		switch event.Action {
		case "pass":
			record.Counts["tests_passed"]++
		case "fail":
			record.Counts["tests_failed"]++
			if len(record.FailedTests) < 100 {
				record.FailedTests = append(record.FailedTests, event.Test)
			}
		case "skip":
			record.Counts["tests_skipped"]++
		}
	} else if event.Package != "" {
		if event.Action == "output" {
			fields := strings.Fields(event.Output)
			if len(fields) >= 2 && fields[1] == event.Package && strings.HasPrefix(event.Output, fields[0]) {
				switch fields[0] {
				case "ok":
					event.Action = "pass"
				case "FAIL":
					event.Action = "fail"
				}
			}
		}
		if capture.packages == nil {
			capture.packages = map[string]string{}
		}
		previous := capture.packages[event.Package]
		switch event.Action {
		case "start", "run":
			capture.packages[event.Package] = "run"
			found := false
			for _, running := range capture.running {
				if running == event.Package {
					found = true
					break
				}
			}
			if !found {
				capture.running = append(capture.running, event.Package)
			}
			record.RunningPackage = event.Package
		case "pass":
			if previous != "pass" && previous != "fail" {
				capture.packages[event.Package] = "pass"
				record.Counts["packages_passed"]++
			}
			capture.finishPackage(event.Package)
		case "skip":
			if previous != "skip" && previous != "fail" {
				capture.packages[event.Package] = "skip"
				record.Counts["packages_skipped"]++
			}
			capture.finishPackage(event.Package)
		case "fail":
			if previous == "fail" {
				break
			}
			capture.packages[event.Package] = "fail"
			record.Counts["packages_failed"]++
			capture.finishPackage(event.Package)
			if len(record.FailedPackages) < 100 {
				record.FailedPackages = append(record.FailedPackages, event.Package)
			}
		}
	}
	sort.Strings(record.FailedTests)
	sort.Strings(record.FailedPackages)
}

func (b *testJSONCapture) finishPackage(pkg string) {
	for i, running := range b.running {
		if running == pkg {
			b.running = append(b.running[:i], b.running[i+1:]...)
			break
		}
	}
	if len(b.running) == 0 {
		b.record.RunningPackage = ""
	} else {
		b.record.RunningPackage = b.running[len(b.running)-1]
	}
}

func validationEnvironment(root string) []string {
	values := map[string]string{}
	for _, entry := range os.Environ() {
		if i := strings.IndexByte(entry, '='); i > 0 {
			values[entry[:i]] = entry[i+1:]
		}
	}
	for key := range values {
		if validationEnvKey(key, runtime.GOOS) == validationEnvKey("GOTELEMETRY", runtime.GOOS) ||
			validationEnvKey(key, runtime.GOOS) == validationEnvKey("GOCACHE", runtime.GOOS) {
			delete(values, key)
		}
	}
	values["GOTELEMETRY"] = "off"
	values["GOCACHE"] = filepath.Join(root, "cache", "go-build")
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+values[k])
	}
	return out
}

func moduleValidationEnvironment(root, module string, maintenance ...bool) []string {
	env := validationEnvironment(root)
	if len(maintenance) > 0 && maintenance[0] {
		env = replaceValidationEnv(env, "GOTOOLCHAIN", "local")
		env = replaceValidationEnv(env, "GOPROXY", "off")
		env = replaceValidationEnv(env, "GOSUMDB", "off")
		env = replaceValidationEnv(env, "GOWORK", "off")
	}
	if _, err := os.Stat(filepath.Join(module, "go.mod")); errors.Is(err, os.ErrNotExist) {
		for i, entry := range env {
			keyEnd := strings.IndexByte(entry, '=')
			if keyEnd > 0 && validationEnvKey(entry[:keyEnd], runtime.GOOS) == validationEnvKey("GO111MODULE", runtime.GOOS) {
				env[i] = "GO111MODULE=off"
				return env
			}
		}
		env = append(env, "GO111MODULE=off")
	}
	return env
}

type ecosystemValidationCommand struct {
	label string
	tool  string
	dir   string
	args  []string
}

type maintenanceValidation struct {
	root, goPath      string
	modules, packages []string
	command           *maintenanceValidationCommand
}

type maintenanceValidationCommand struct {
	label, dir string
	args, env  []string
}

func selectMaintenanceValidation(stateRoot string, record applyValidation) (maintenanceValidation, error) {
	job := readJobWithRetry(context.Background(), filepath.Join(stateRoot, "codex_exec_mcp", "jobs"), record.JobID)
	if job == nil {
		return maintenanceValidation{}, errors.New("maintenance validation evidence is missing or unreadable")
	}
	var evidence MaintenanceTestRun
	if !job.Get("maintenanceTests", &evidence) || evidence.JobID != record.JobID {
		return maintenanceValidation{}, errors.New("maintenance validation evidence is missing or unreadable")
	}
	repo, err := filepath.Abs(record.Repository)
	if err != nil {
		return maintenanceValidation{}, fmt.Errorf("maintenance repository path is invalid: %w", err)
	}
	if evidence.Before.Ecosystem == "python" {
		if strings.TrimSpace(evidence.Before.Scope) == "" {
			return maintenanceValidation{}, errors.New("maintenance Python project is unavailable")
		}
		if evidence.Before.Python == nil || strings.TrimSpace(evidence.Before.Python.Interpreter) == "" {
			return maintenanceValidation{}, errors.New("maintenance Python interpreter is unavailable")
		}
		if evidence.Before.Python.ProjectRoot != evidence.Before.Scope {
			return maintenanceValidation{}, errors.New("maintenance Python project does not match measured scope")
		}
		projectRel := filepath.Clean(filepath.FromSlash(evidence.Before.Python.ProjectRoot))
		if filepath.IsAbs(projectRel) || projectRel == ".." || strings.HasPrefix(projectRel, ".."+string(os.PathSeparator)) {
			return maintenanceValidation{}, errors.New("maintenance Python project is outside the repository")
		}
		project, err := filepath.Abs(filepath.Join(repo, projectRel))
		if err != nil || !validationPathWithin(repo, project) {
			return maintenanceValidation{}, errors.New("maintenance Python project is outside the repository")
		}
		if info, statErr := os.Stat(project); statErr != nil || !info.IsDir() {
			return maintenanceValidation{}, errors.New("maintenance Python project no longer exists")
		}
		if info, statErr := os.Stat(evidence.Before.Python.Interpreter); statErr != nil || info.IsDir() {
			return maintenanceValidation{}, errors.New("maintenance Python interpreter no longer exists")
		}
		for _, name := range record.Paths {
			path := filepath.Clean(filepath.FromSlash(name))
			if filepath.IsAbs(path) || !validationPathWithin(project, filepath.Join(repo, path)) || !maintenancePythonTestPath(path) {
				return maintenanceValidation{}, fmt.Errorf("changed path %q is outside the selected Python tests", name)
			}
		}
		dir, args, env, err := testcoverage.PythonTestInvocation(repo, evidence.Before, record.Paths)
		if err != nil {
			return maintenanceValidation{}, err
		}
		return maintenanceValidation{command: &maintenanceValidationCommand{label: "python", dir: dir, args: append([]string{evidence.Before.Python.Interpreter}, args...), env: env}}, nil
	}
	if evidence.Before.Ecosystem == "javascript" {
		cfg := evidence.Before.JavaScript
		if strings.TrimSpace(evidence.Before.Scope) == "" || cfg == nil || cfg.PackageRoot != evidence.Before.Scope {
			return maintenanceValidation{}, errors.New("maintenance JavaScript package is unavailable")
		}
		projectRel := filepath.Clean(filepath.FromSlash(cfg.PackageRoot))
		if filepath.IsAbs(projectRel) || projectRel == ".." || strings.HasPrefix(projectRel, ".."+string(os.PathSeparator)) {
			return maintenanceValidation{}, errors.New("maintenance JavaScript package is outside the repository")
		}
		project, projectErr := filepath.Abs(filepath.Join(repo, projectRel))
		if projectErr != nil || !validationPathWithin(repo, project) {
			return maintenanceValidation{}, errors.New("maintenance JavaScript package is outside the repository")
		}
		if info, statErr := os.Stat(project); statErr != nil || !info.IsDir() {
			return maintenanceValidation{}, errors.New("maintenance JavaScript package no longer exists")
		}
		if info, statErr := os.Stat(cfg.Node); statErr != nil || info.IsDir() {
			return maintenanceValidation{}, errors.New("maintenance Node executable no longer exists")
		}
		if info, statErr := os.Stat(cfg.JestEntry); statErr != nil || info.IsDir() {
			return maintenanceValidation{}, errors.New("maintenance Jest entry no longer exists")
		}
		for _, name := range record.Paths {
			path := filepath.Clean(filepath.FromSlash(name))
			base := strings.ToLower(filepath.Base(path))
			if filepath.IsAbs(path) || !validationPathWithin(project, filepath.Join(repo, path)) || !maintenanceJavaScriptTestPath(path) || !strings.Contains(base, ".test.") && !strings.Contains(base, ".spec.") {
				return maintenanceValidation{}, fmt.Errorf("changed path %q is outside the selected JavaScript tests", name)
			}
		}
		node, args, env, err := testcoverage.JavaScriptTestInvocation(repo, evidence.Before, record.Paths)
		if err != nil {
			return maintenanceValidation{}, err
		}
		return maintenanceValidation{command: &maintenanceValidationCommand{label: "javascript", dir: project, args: append([]string{node}, args...), env: env}}, nil
	}
	if evidence.Before.Ecosystem == "rust" {
		cfg := evidence.Before.Rust
		if cfg == nil || strings.TrimSpace(cfg.Crate) == "" {
			return maintenanceValidation{}, errors.New("maintenance Rust package is unavailable")
		}
		projectRel := filepath.Clean(filepath.FromSlash(evidence.Before.Scope))
		if filepath.IsAbs(projectRel) || projectRel == ".." || strings.HasPrefix(projectRel, ".."+string(os.PathSeparator)) {
			return maintenanceValidation{}, errors.New("maintenance Rust package is outside the repository")
		}
		project, projectErr := filepath.Abs(filepath.Join(repo, projectRel))
		if projectErr != nil || !validationPathWithin(repo, project) {
			return maintenanceValidation{}, errors.New("maintenance Rust package is outside the repository")
		}
		if info, statErr := os.Stat(project); statErr != nil || !info.IsDir() {
			return maintenanceValidation{}, errors.New("maintenance Rust package no longer exists")
		}
		if info, statErr := os.Stat(cfg.Cargo); statErr != nil || info.IsDir() {
			return maintenanceValidation{}, errors.New("maintenance Cargo executable no longer exists")
		}
		args := []string{"nextest", "run", "--locked", "--offline"}
		for _, name := range record.Paths {
			path := filepath.Clean(filepath.FromSlash(name))
			full := filepath.Join(repo, path)
			packagePath, relErr := filepath.Rel(project, full)
			if filepath.IsAbs(path) || relErr != nil || !validationPathWithin(project, full) || !maintenanceRustTestPath(packagePath) {
				return maintenanceValidation{}, fmt.Errorf("changed path %q is outside the selected Rust integration tests", name)
			}
			args = append(args, "--test", strings.TrimSuffix(filepath.Base(path), ".rs"))
		}
		if len(record.Paths) == 0 {
			return maintenanceValidation{}, errors.New("maintenance record has no added Rust integration tests")
		}
		return maintenanceValidation{command: &maintenanceValidationCommand{label: "rust", dir: project, args: append([]string{cfg.Cargo}, args...)}}, nil
	}
	if strings.TrimSpace(evidence.Before.Scope) == "" {
		return maintenanceValidation{}, errors.New("maintenance evidence names no Go module")
	}
	if strings.TrimSpace(evidence.Before.GoPath) == "" {
		return maintenanceValidation{}, errors.New("maintenance evidence names no Go executable")
	}
	scope := filepath.Clean(filepath.FromSlash(evidence.Before.Scope))
	if filepath.IsAbs(scope) || scope == ".." || strings.HasPrefix(scope, ".."+string(os.PathSeparator)) {
		return maintenanceValidation{}, errors.New("maintenance evidence names a module outside the repository")
	}
	module, err := filepath.Abs(filepath.Join(repo, scope))
	if err != nil || !validationPathWithin(repo, module) {
		return maintenanceValidation{}, errors.New("maintenance evidence names a module outside the repository")
	}
	if _, err = os.Stat(filepath.Join(module, "go.mod")); err != nil {
		return maintenanceValidation{}, errors.New("maintenance module has no go.mod")
	}
	goPath, err := filepath.Abs(evidence.Before.GoPath)
	if err != nil {
		return maintenanceValidation{}, errors.New("maintenance Go executable path is invalid")
	}
	if info, statErr := os.Stat(goPath); statErr != nil || info.IsDir() {
		return maintenanceValidation{}, errors.New("maintenance Go executable no longer exists")
	}
	packages := make([]string, 0, len(record.Paths))
	for _, name := range record.Paths {
		path := filepath.Clean(filepath.FromSlash(name))
		if filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, ".."+string(os.PathSeparator)) {
			return maintenanceValidation{}, fmt.Errorf("changed path %q is outside the maintenance module", name)
		}
		full := filepath.Join(repo, path)
		if !validationPathWithin(module, full) {
			return maintenanceValidation{}, fmt.Errorf("changed path %q is outside the maintenance module", name)
		}
		for dir := filepath.Dir(full); validationPathWithin(module, dir) && !validationSamePath(module, dir); dir = filepath.Dir(dir) {
			if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
				return maintenanceValidation{}, fmt.Errorf("changed path %q belongs to a nested Go module", name)
			}
		}
		if strings.HasSuffix(strings.ToLower(filepath.Base(path)), "_test.go") {
			rel, relErr := filepath.Rel(module, filepath.Dir(full))
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				return maintenanceValidation{}, fmt.Errorf("changed path %q is outside the maintenance module", name)
			}
			pkg := "./" + filepath.ToSlash(rel)
			if rel == "." {
				pkg = "."
			}
			packages = append(packages, pkg)
		}
	}
	sort.Strings(packages)
	packages = uniqueStrings(packages)
	if len(packages) == 0 {
		return maintenanceValidation{}, errors.New("maintenance record has no changed test files in its recorded module")
	}
	specs := make([]string, 0, len(packages))
	for _, pkg := range packages {
		specs = append(specs, module+"|"+pkg)
	}
	return maintenanceValidation{root: repo, modules: []string{module}, packages: specs, goPath: goPath}, nil
}

func maintenanceRustTestPath(path string) bool {
	return filepath.ToSlash(filepath.Dir(path)) == "tests" && filepath.Ext(path) == ".rs"
}

func maintenanceJavaScriptTestPath(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	switch strings.ToLower(filepath.Ext(path)) {
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts":
		return strings.Contains(base, ".test.") || strings.Contains(base, ".spec.")
	default:
		return false
	}
}

func validationPathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel))
}

func validationSamePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func validationShell(command string) (string, []string, string) {
	if runtime.GOOS == "windows" {
		return "cmd", []string{"/C", command}, "cmd"
	}
	return "sh", []string{"-c", command}, "sh"
}

func selectEcosystemValidationCommands(root string, paths []string) []ecosystemValidationCommand {
	paths = append([]string(nil), paths...)
	sort.Strings(paths)
	selected := map[string]ecosystemValidationCommand{}
	for _, name := range paths {
		clean := filepath.Clean(filepath.FromSlash(name))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
			continue
		}
		ext := strings.ToLower(filepath.Ext(clean))
		base := strings.ToLower(filepath.Base(clean))
		if ext == ".py" && selected["python"].tool == "" {
			if dir, ok := nearestValidationManifest(root, filepath.Dir(clean), []string{"pyproject.toml", "setup.cfg", "pytest.ini", "tox.ini"}); ok {
				selected["python"] = ecosystemValidationCommand{label: "python -m pytest -q", tool: "python", dir: dir, args: []string{"-m", "pytest", "-q"}}
			}
		}
		if (ext == ".js" || ext == ".jsx" || ext == ".ts" || ext == ".tsx" || ext == ".mjs" || ext == ".cjs") && selected["javascript"].tool == "" {
			if dir, ok := nearestValidationManifest(root, filepath.Dir(clean), []string{"package.json"}); ok && hasNpmTest(filepath.Join(dir, "package.json")) {
				selected["javascript"] = ecosystemValidationCommand{label: "npm test --silent", tool: "npm", dir: dir, args: []string{"test", "--silent"}}
			}
		}
		if (ext == ".rs" || base == "cargo.toml") && selected["rust"].tool == "" {
			start := filepath.Dir(clean)
			if base == "cargo.toml" {
				start = filepath.Dir(clean)
			}
			if dir, ok := nearestValidationManifest(root, start, []string{"Cargo.toml"}); ok {
				selected["rust"] = ecosystemValidationCommand{label: "cargo test", tool: "cargo", dir: dir, args: []string{"test"}}
			}
		}
	}
	commands := make([]ecosystemValidationCommand, 0, len(selected))
	for _, ecosystem := range []string{"python", "javascript", "rust"} {
		if command, ok := selected[ecosystem]; ok {
			commands = append(commands, command)
		}
	}
	return commands
}

func nearestValidationManifest(root, relativeDir string, names []string) (string, bool) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	dir := filepath.Join(root, relativeDir)
	for {
		for _, name := range names {
			if info, statErr := os.Stat(filepath.Join(dir, name)); statErr == nil && !info.IsDir() {
				return dir, true
			}
		}
		if filepath.Clean(dir) == filepath.Clean(root) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", false
}

func hasNpmTest(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var manifest struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return false
	}
	test, ok := manifest.Scripts["test"]
	return ok && strings.TrimSpace(test) != "" && strings.TrimSpace(test) != `echo "Error: no test specified" && exit 1`
}

func appendValidationCommand(commands []string, command string) []string {
	if len(commands) >= 20 {
		return commands
	}
	if len(command) > 512 {
		command = command[:512]
	}
	return append(commands, command)
}

func setValidationOutcome(status, reason *string, candidate, candidateReason string) {
	rank := func(value string) int {
		switch value {
		case "timeout":
			return 4
		case "failed", "launch_error":
			return 3
		case "skipped":
			return 1
		default:
			return 0
		}
	}
	if rank(candidate) > rank(*status) {
		*status, *reason = candidate, candidateReason
	}
}

func selectValidationPackages(stateRoot, repo string, paths []string) (string, []string, []string, error) {
	modules := map[string]bool{}
	dirs := map[string]bool{}
	for _, name := range paths {
		clean := filepath.Clean(filepath.FromSlash(name))
		elements := strings.Split(filepath.ToSlash(clean), "/")
		ignored := false
		for _, element := range elements[:len(elements)-1] {
			if element == "testdata" || element == "vendor" || strings.HasPrefix(element, "_") || strings.HasPrefix(element, ".") {
				ignored = true
				break
			}
		}
		if ignored {
			continue
		}
		full := filepath.Join(repo, clean)
		if _, err := os.Stat(filepath.Dir(full)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if filepath.Base(clean) == "go.mod" || filepath.Base(clean) == "go.work" {
			modules[filepath.Dir(full)] = true
			continue
		}
		if filepath.Ext(clean) != ".go" {
			continue
		}
		dir := filepath.Dir(full)
		for {
			if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
				modules[dir] = true
				break
			}
			if dir == repo {
				modules[repo] = true
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				modules[repo] = true
				break
			}
			dir = parent
		}
		pkg := filepath.Dir(full)
		for {
			if info, err := os.Stat(pkg); err == nil && info.IsDir() {
				break
			}
			parent := filepath.Dir(pkg)
			if parent == pkg {
				break
			}
			pkg = parent
		}
		dirs[pkg] = true
	}
	if len(modules) == 0 && len(dirs) > 0 {
		modules[repo] = true
	}
	mods := make([]string, 0, len(modules))
	for m := range modules {
		mods = append(mods, m)
	}
	sort.Strings(mods)
	packages := []string{}
	for _, mod := range mods {
		moduleTouched := false
		for _, p := range paths {
			if filepath.Dir(filepath.Join(repo, filepath.FromSlash(p))) == mod && (filepath.Base(p) == "go.mod" || filepath.Base(p) == "go.work") {
				moduleTouched = true
			}
		}
		if moduleTouched {
			if _, statErr := os.Stat(filepath.Join(mod, "go.mod")); errors.Is(statErr, os.ErrNotExist) {
				found, walkErr := goPackageDirectories(mod)
				if walkErr != nil {
					return "", nil, nil, walkErr
				}
				for _, dir := range found {
					rel, _ := filepath.Rel(mod, dir)
					pkg := "./" + filepath.ToSlash(rel)
					if rel == "." {
						pkg = "."
					}
					packages = append(packages, mod+"|"+pkg)
				}
			} else {
				cmd := proc.Hide(exec.Command("go", "list", "./..."))
				cmd.Dir = mod
				cmd.Env = validationEnvironment(stateRoot)
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if err != nil {
					if message := strings.TrimSpace(stderr.String()); message != "" {
						return "", nil, nil, fmt.Errorf("%w: %s", err, message)
					}
					return "", nil, nil, err
				}
				for _, line := range strings.Fields(string(out)) {
					packages = append(packages, mod+"|"+line)
				}
			}
			continue
		}
		for dir := range dirs {
			if dir == mod || strings.HasPrefix(dir, mod+string(os.PathSeparator)) {
				rel, err := filepath.Rel(mod, dir)
				if err != nil {
					continue
				}
				if _, err = os.Stat(filepath.Join(dir, "go.mod")); err == nil && dir != mod {
					continue
				}
				importPath := "./" + filepath.ToSlash(rel)
				if rel == "." {
					importPath = "."
				}
				packages = append(packages, mod+"|"+importPath)
			}
		}
	}
	sort.Strings(packages)
	packages = uniqueStrings(packages)
	bare := make([]string, 0, len(packages))
	roots := make([]string, 0, len(mods))
	for _, m := range mods {
		roots = append(roots, m)
	}
	for _, p := range packages {
		parts := strings.SplitN(p, "|", 2)
		bare = append(bare, p)
		_ = parts
	}
	return repo, roots, bare, nil
}

func goPackageDirectories(root string) ([]string, error) {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path != root {
			if name := entry.Name(); name == ".git" || name == "vendor" || name == ".tmp" {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return filepath.SkipDir
			}
		}
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".go" {
			dirs = append(dirs, filepath.Dir(path))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(dirs)
	return uniqueStrings(dirs), nil
}

func packagesForModule(packages []string, root, module string) []string {
	out := []string{}
	for _, p := range packages {
		parts := strings.SplitN(p, "|", 2)
		if len(parts) == 2 && filepath.Clean(parts[0]) == filepath.Clean(module) {
			out = append(out, parts[1])
		}
	}
	return out
}
func uniqueStrings(in []string) []string {
	out := in[:0]
	for _, s := range in {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}
func touchesPlugin(paths []string) bool {
	for _, p := range paths {
		p = filepath.ToSlash(p)
		if strings.HasPrefix(p, "hooks/") || strings.Contains(p, "/hooks/") || strings.Contains(p, "mod/") || strings.HasPrefix(p, "mod/") {
			return true
		}
	}
	return false
}

func trackedPluginTestFiles(repo string) ([]string, error) {
	output, err := runGit(repo, nil, "ls-files", "-z", "--", "*.test.ts", "*.test.tsx")
	if err != nil {
		return nil, err
	}
	if len(output) == 0 {
		return nil, nil
	}
	files := strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
	existing := files[:0]
	for _, file := range files {
		if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(file))); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		existing = append(existing, file)
	}
	sort.Strings(existing)
	return existing, nil
}

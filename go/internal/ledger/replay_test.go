package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPrepareJobReplayStagesOnlyWorkerPatchPaths(t *testing.T) {
	base := gitTempDir(t)
	repo, worker := filepath.Join(base, "repo"), filepath.Join(base, "worker")
	snapshot := initReplayRepository(t, repo, "")
	git(t, repo, "worktree", "add", "--detach", worker, "HEAD")
	writePatchTestFile(t, filepath.Join(worker, "tracked.txt"), []byte("worker\n"))
	writePatchTestFile(t, filepath.Join(repo, "other.txt"), []byte("outside scope\n"))
	var addArgs [][]string
	runner := func(root string, args []string, timeout time.Duration, operation string, input []byte, env map[string]string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "add" && args[1] == "-A" && operation != "capturing current checkout state" {
			addArgs = append(addArgs, append([]string(nil), args...))
		}
		return runGit(root, args, timeout, operation, input, env)
	}
	result, err := prepareJobReplay(repo, worker, snapshot, filepath.Join(base, "recovery"), nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if result["status"] != "prepared" {
		t.Fatalf("unexpected replay result: %#v", result)
	}
	if len(addArgs) == 0 {
		t.Fatalf("expected worker patch staging calls, got %#v", addArgs)
	}
	for _, args := range addArgs {
		if len(args) < 4 || args[2] != "--" || strings.Join(args[3:], " ") != ":(literal)tracked.txt" {
			t.Fatalf("replay preparation used unexpected add arguments: %#v", addArgs)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(worker, "other.txt")); string(got) != "outside scope\n" {
		t.Fatalf("outside-scope checkout content was lost from replay snapshot: %q", got)
	}
}

func TestPrepareJobReplayRetriesStateReplacement(t *testing.T) {
	base := gitTempDir(t)
	repo, worker := filepath.Join(base, "repo"), filepath.Join(base, "worker")
	snapshot := initReplayRepository(t, repo, "")
	git(t, repo, "worktree", "add", "--detach", worker, "HEAD")
	writePatchTestFile(t, filepath.Join(worker, "tracked.txt"), []byte("worker change\n"))
	writePatchTestFile(t, filepath.Join(repo, "other.txt"), []byte("main change\n"))
	oldReplace := replaceFile
	t.Cleanup(func() { replaceFile = oldReplace })
	attempts := 0
	replaceFile = func(src, dst string) error {
		if filepath.Base(dst) == "state.json" && attempts == 0 {
			attempts++
			return os.ErrPermission
		}
		return os.Rename(src, dst)
	}
	result, err := prepareJobReplay(repo, worker, snapshot, filepath.Join(base, "recovery"), nil, runGit)
	if err != nil {
		t.Fatal(err)
	}
	if result["status"] != "prepared" || attempts != 1 {
		t.Fatalf("result = %#v, transient replacements = %d", result, attempts)
	}
}

func TestPrepareJobReplayMatchesSnapshotOutsideJobPaths(t *testing.T) {
	base := gitTempDir(t)
	repo, worker := filepath.Join(base, "repo"), filepath.Join(base, "worker")
	initReplayRepository(t, repo, "")
	writePatchTestFile(t, filepath.Join(repo, "removed.txt"), []byte("remove me\n"))
	writePatchTestFile(t, filepath.Join(repo, ".gitignore"), []byte("removed.txt\n"))
	git(t, repo, "add", ".gitignore")
	git(t, repo, "add", "-f", "removed.txt")
	git(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "initial removed path")
	snapshot := stringsOutput(t, repo, "rev-parse", "HEAD^{tree}")
	git(t, repo, "worktree", "add", "--detach", worker, "HEAD")
	writePatchTestFile(t, filepath.Join(repo, "other.txt"), []byte("newer\n"))
	writePatchTestFile(t, filepath.Join(repo, "later.txt"), []byte("main addition\n"))
	writePatchTestFile(t, filepath.Join(repo, ".gitignore"), nil)
	if err := os.Remove(filepath.Join(repo, "removed.txt")); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "main moved")
	writePatchTestFile(t, filepath.Join(worker, "tracked.txt"), []byte("worker\n"))
	prepared, err := PrepareJobReplay(repo, worker, snapshot, filepath.Join(base, "recovery"))
	if err != nil || prepared["status"] != "prepared" {
		t.Fatalf("prepare=%#v err=%v", prepared, err)
	}
	current := prepared["snapshot"].(string)
	delta := ComputeJobDelta(worker, current)
	if delta["status"] != OK || !reflect.DeepEqual(delta["changed_paths"], []string{"tracked.txt"}) {
		t.Fatalf("non-job paths leaked into replay delta: %#v", delta)
	}
	patch, err := JobPatch(worker, current)
	if err != nil {
		t.Fatal(err)
	}
	if paths, err := JobPatchPaths(worker, patch); err != nil || !reflect.DeepEqual(paths, []string{"tracked.txt"}) {
		t.Fatalf("patch paths=%v err=%v", paths, err)
	}
	if applied := ApplyJobPatch(repo, patch); applied["applied"] != true {
		t.Fatalf("apply=%#v", applied)
	}
	if got := stringsOutput(t, repo, "diff", "--name-only", "HEAD"); got != "tracked.txt" {
		t.Fatalf("apply changed non-job paths: %q", got)
	}
}

func TestPrepareJobReplayRetryFromAppliedPreparingStatePreservesIgnoredFiles(t *testing.T) {
	base := gitTempDir(t)
	repo, worker := filepath.Join(base, "repo"), filepath.Join(base, "worker")
	initReplayRepository(t, repo, "")
	writePatchTestFile(t, filepath.Join(repo, ".gitignore"), []byte(".tmp/\n"))
	git(t, repo, "add", ".gitignore")
	git(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "ignore worker cache")
	snapshot := stringsOutput(t, repo, "rev-parse", "HEAD^{tree}")
	git(t, repo, "worktree", "add", "--detach", worker, "HEAD")
	if err := os.WriteFile(filepath.Join(worker, "tracked.txt"), []byte("job result\n"), 0600); err != nil {
		t.Fatal(err)
	}
	patch, err := JobPatch(worker, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	recovery := filepath.Join(base, "recovery")
	if err = os.Mkdir(recovery, 0700); err != nil {
		t.Fatal(err)
	}
	if err = copyReplayTree(worker, filepath.Join(recovery, "worker-tree")); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(recovery, "worker.patch"), []byte(patch), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := json.Marshal(map[string]any{"state": "PREPARING", "snapshot": snapshot, "target": snapshot, "paths": []string{"tracked.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(recovery, "state.json"), state, 0600); err != nil {
		t.Fatal(err)
	}
	ignoredFile := filepath.Join(worker, ".tmp", "go-build-cache", "cache.bin")
	if err = os.MkdirAll(filepath.Dir(ignoredFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(ignoredFile, []byte("cache"), 0600); err != nil {
		t.Fatal(err)
	}
	untrackedFile := filepath.Join(worker, "scratch.txt")
	if err = os.WriteFile(untrackedFile, []byte("scratch"), 0600); err != nil {
		t.Fatal(err)
	}
	restored := false
	runner := func(root string, args []string, timeout time.Duration, operation string, input []byte, env map[string]string) ([]byte, error) {
		if operation == "restoring worker index" {
			restored = true
		}
		return runGit(root, args, timeout, operation, input, env)
	}
	result, err := prepareJobReplay(repo, worker, snapshot, recovery, nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if result["status"] != "prepared" {
		t.Fatalf("retry did not prepare: %#v", result)
	}
	if !restored {
		t.Fatal("retry did not restore the saved worker tree")
	}
	if got, err := os.ReadFile(filepath.Join(worker, "tracked.txt")); err != nil || string(got) != "job result\n" {
		t.Fatalf("retry produced wrong worker tree: %q, %v", got, err)
	}
	if got, err := os.ReadFile(ignoredFile); err != nil || string(got) != "cache" {
		t.Fatalf("ignored cache file did not survive restore: got %q, err %v", got, err)
	}
	if _, err := os.Stat(untrackedFile); !os.IsNotExist(err) {
		t.Fatalf("non-ignored untracked file survived restore: err %v", err)
	}
}

func TestPrepareJobReplayFailureRestoresWorkerDiff(t *testing.T) {
	base := gitTempDir(t)
	repo, worker := filepath.Join(base, "repo"), filepath.Join(base, "worker")
	snapshot := initReplayRepository(t, repo, "")
	git(t, repo, "worktree", "add", "--detach", worker, "HEAD")
	writePatchTestFile(t, filepath.Join(worker, "tracked.txt"), []byte("worker change\n"))
	writePatchTestFile(t, filepath.Join(worker, "new-worker-test.go"), []byte("package worker\n"))
	writePatchTestFile(t, filepath.Join(repo, "other.txt"), []byte("main change\n"))
	patch, err := JobPatch(worker, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	runner := func(root string, args []string, timeout time.Duration, operation string, input []byte, env map[string]string) ([]byte, error) {
		out, runErr := runGit(root, args, timeout, operation, input, env)
		if operation == "applying replay result" {
			return out, fmt.Errorf("simulated apply failure after mutation")
		}
		return out, runErr
	}
	_, err = prepareJobReplay(repo, worker, snapshot, filepath.Join(base, "recovery"), nil, runner)
	if err == nil {
		t.Fatal("replay unexpectedly succeeded")
	}
	got, err := JobPatch(worker, snapshot)
	if err != nil || got != patch {
		t.Fatalf("failed replay changed worker diff: err=%v\n got=%q\nwant=%q", err, got, patch)
	}
}

func TestPrepareJobReplayFailurePreservesWorkerWhenIgnoredReadonlyTreeExists(t *testing.T) {
	base := gitTempDir(t)
	repo, worker := filepath.Join(base, "repo"), filepath.Join(base, "worker")
	initReplayRepository(t, repo, "")
	writePatchTestFile(t, filepath.Join(repo, ".gitignore"), []byte(".tmp/\n"))
	git(t, repo, "add", ".gitignore")
	git(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "ignore temp")
	snapshot := stringsOutput(t, repo, "rev-parse", "HEAD^{tree}")
	git(t, repo, "worktree", "add", "--detach", worker, "HEAD")
	writePatchTestFile(t, filepath.Join(worker, "tracked.txt"), []byte("worker change\n"))
	ignored := filepath.Join(worker, ".tmp", "nested", "repo", ".git", "objects", "2c", "object")
	if err := os.MkdirAll(filepath.Dir(ignored), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ignored, []byte("git object"), 0444); err != nil {
		t.Fatal(err)
	}
	recovery := filepath.Join(base, "recovery")
	if err := os.Mkdir(recovery, 0700); err != nil {
		t.Fatal(err)
	}
	if err := copyReplayTree(worker, filepath.Join(recovery, "worker-tree")); err != nil {
		t.Fatal(err)
	}
	patch, err := JobPatch(worker, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(recovery, "worker.patch"), []byte(patch), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := json.Marshal(map[string]any{"state": "PREPARING", "snapshot": snapshot, "target": snapshot, "paths": []string{"tracked.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(recovery, "state.json"), state, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(recovery, "worker-tree", ".tmp")); !os.IsNotExist(err) {
		t.Fatalf("ignored .tmp tree was copied into replay recovery: err=%v", err)
	}
	failed := false
	runner := func(root string, args []string, timeout time.Duration, operation string, input []byte, env map[string]string) ([]byte, error) {
		if operation == "clearing replay worktree" && !failed {
			failed = true
			out, runErr := runGit(root, args, timeout, operation, input, env)
			if runErr != nil {
				return out, runErr
			}
			return out, fmt.Errorf("simulated replay preparation failure after clearing worker tree")
		}
		return runGit(root, args, timeout, operation, input, env)
	}
	if _, err = prepareJobReplay(repo, worker, snapshot, recovery, nil, runner); err == nil {
		t.Fatal("replay unexpectedly succeeded")
	}
	got, err := JobPatch(worker, snapshot)
	if err != nil || got != patch {
		t.Fatalf("failed replay lost worker changes: err=%v\n got=%q\nwant=%q", err, got, patch)
	}
	if data, err := os.ReadFile(ignored); err != nil || string(data) != "git object" {
		t.Fatalf("ignored read-only file changed: data=%q err=%v", data, err)
	}
}

func TestPrepareJobReplayThreeWayStagesAddedFile(t *testing.T) {
	base := gitTempDir(t)
	repo, worker := filepath.Join(base, "repo"), filepath.Join(base, "worker")
	snapshot := initReplayRepository(t, repo, "")
	git(t, repo, "worktree", "add", "--detach", worker, "HEAD")
	if err := os.WriteFile(filepath.Join(worker, "new.txt"), []byte("job added\n"), 0600); err != nil {
		t.Fatal(err)
	}
	patch, err := JobPatch(worker, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	conflicts := []string{}
	merged, err := tryThreeWayJobPatch(repo, "", []string{"new.txt"}, []byte(patch), &conflicts)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged) == 0 || len(conflicts) != 0 {
		t.Fatalf("three-way merge did not produce the added file patch: merged=%q conflicts=%v", merged, conflicts)
	}
}

func TestPrepareJobReplayWhenTargetAlreadyContainsNewOwnershipLock(t *testing.T) {
	base := gitTempDir(t)
	repo, worker := filepath.Join(base, "repo"), filepath.Join(base, "worker")
	snapshot := initReplayRepository(t, repo, "")
	git(t, repo, "worktree", "add", "--detach", worker, "HEAD")
	lockPath := filepath.Join("worktree_ownership", strings.Repeat("a", 64)+".owner-lock")
	writePatchTestFile(t, filepath.Join(repo, lockPath), nil)
	git(t, repo, "add", "--", lockPath)
	writePatchTestFile(t, filepath.Join(worker, lockPath), nil)
	directCheckFailed := false
	runner := func(root string, args []string, timeout time.Duration, operation string, input []byte, env map[string]string) ([]byte, error) {
		out, runErr := runGit(root, args, timeout, operation, input, env)
		if operation == "checking direct replay" && runErr != nil {
			directCheckFailed = true
		}
		return out, runErr
	}
	result, err := prepareJobReplay(repo, worker, snapshot, filepath.Join(base, "recovery"), nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if !directCheckFailed || result["status"] != "prepared" {
		t.Fatalf("direct-check fallback with target ownership lock failed: directCheckFailed=%v result=%#v", directCheckFailed, result)
	}
}

func TestPrepareJobReplayPythonFixture(t *testing.T) {
	file := filepath.Join("testdata", "replay.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []struct {
			Name          string              `json:"name"`
			Seed          string              `json:"seed"`
			BaseTracked   string              `json:"base_tracked"`
			Resolver      string              `json:"resolver"`
			Script        string              `json:"script"`
			TargetChanges []map[string]string `json:"target_changes"`
			WorkerChanges []map[string]string `json:"worker_changes"`
			Result        map[string]any      `json:"result"`
			Recovery      map[string]any      `json:"recovery"`
		} `json:"cases"`
	}
	if err = json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			base := gitTempDir(t)
			repo, worker := filepath.Join(base, "repo"), filepath.Join(base, "worker")
			snapshot := initReplayRepository(t, repo, c.BaseTracked)
			git(t, repo, "worktree", "add", "--detach", worker, "HEAD")
			applyReplayChanges(t, repo, c.TargetChanges)
			applyReplayChanges(t, worker, c.WorkerChanges)
			target, err := checkoutSnapshotWithGit(repo, nil, runGit)
			if err != nil {
				t.Fatal(err)
			}
			recovery := filepath.Join(base, "recovery")
			if c.Seed != "" {
				if err = os.Mkdir(recovery, 0700); err != nil {
					t.Fatal(err)
				}
				if c.Seed == "UNREADABLE" {
					err = os.WriteFile(filepath.Join(recovery, "state.json"), []byte("{bad json"), 0600)
				} else {
					state := map[string]any{"state": c.Seed, "snapshot": snapshot, "target": target, "paths": []string{"tracked.txt"}, "conflicts": []string{"tracked.txt"}}
					if c.Seed == "PREPARED" {
						state["resolved_conflicts"] = []string{}
					}
					if c.Seed == "PREPARING" {
						delete(state, "conflicts")
						patch, e := JobPatch(worker, snapshot)
						if e != nil {
							t.Fatal(e)
						}
						if e = os.WriteFile(filepath.Join(recovery, "worker.patch"), []byte(patch), 0600); e == nil {
							err = copyReplayTree(worker, filepath.Join(recovery, "worker-tree"))
						}
					}
					if c.Seed == "RESOLVING" {
						err = copyReplayTree(worker, filepath.Join(recovery, "worker-tree"))
					}
					if err == nil {
						var b []byte
						b, err = json.Marshal(state)
						if err == nil {
							err = os.WriteFile(filepath.Join(recovery, "state.json"), b, 0600)
						}
					}
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			resolver := func(conflicts []string, current string) (bool, error) {
				switch c.Resolver {
				case "clean":
					if err := os.WriteFile(filepath.Join(worker, "tracked.txt"), []byte("resolved\n"), 0600); err != nil {
						return false, err
					}
				case "markers":
					if err := os.WriteFile(filepath.Join(worker, "tracked.txt"), []byte("<<<<<<< ours\n=======\n>>>>>>> theirs\n"), 0600); err != nil {
						return false, err
					}
				case "raises":
					return false, os.ErrInvalid
				}
				return true, nil
			}
			runner := replayGitRunner(runGit)
			if c.Script == "ls_tree_error" {
				runner = func(root string, args []string, timeout time.Duration, operation string, input []byte, env map[string]string) ([]byte, error) {
					if operation == "checking replay source path" {
						return nil, &inspectionError{Code: "GIT_FAILED", Message: "scripted ls-tree inspection failure"}
					}
					return runGit(root, args, timeout, operation, input, env)
				}
			}
			got, runErr := prepareJobReplay(repo, worker, snapshot, recovery, resolver, runner)
			if runErr != nil {
				t.Fatal(runErr)
			}
			normalizationTarget := target
			if target == snapshot && (c.Result["status"] != "prepared" || c.Seed == "PREPARED") {
				normalizationTarget = ""
			}
			if err = assertReplayFixture(got, c.Result, snapshot, normalizationTarget); err != nil {
				t.Fatal(err)
			}
			if err = assertReplayFixture(replayArtifacts(t, recovery), c.Recovery, snapshot, normalizationTarget); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func applyReplayChanges(t *testing.T, root string, changes []map[string]string) {
	t.Helper()
	for _, c := range changes {
		writePatchTestFile(t, filepath.Join(root, filepath.FromSlash(c["path"])), []byte(c["content"]))
	}
}

func initReplayRepository(t *testing.T, root, tracked string) string {
	t.Helper()
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "-q")
	if tracked == "" {
		tracked = "base\n"
	}
	writePatchTestFile(t, filepath.Join(root, "tracked.txt"), []byte(tracked))
	writePatchTestFile(t, filepath.Join(root, "other.txt"), []byte("other\n"))
	git(t, root, "add", "--all")
	git(t, root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "fixture")
	git(t, root, "config", "core.autocrlf", "false")
	return stringsOutput(t, root, "rev-parse", "HEAD^{tree}")
}
func replayArtifacts(t *testing.T, root string) map[string]any {
	t.Helper()
	files := []string{}
	state := any(nil)
	patch := false
	tree := []any{}
	entries, e := os.ReadDir(root)
	if e == nil {
		for _, x := range entries {
			files = append(files, x.Name())
		}
	} else if !os.IsNotExist(e) {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(root, "worker.patch")); e == nil {
		patch = true
	}
	if _, e = os.Stat(filepath.Join(root, "state.json")); e == nil {
		b, x := os.ReadFile(filepath.Join(root, "state.json"))
		var decoded map[string]any
		if x == nil {
			x = json.Unmarshal(b, &decoded)
		}
		if x == nil {
			state = decoded
		} else {
			state = "<UNREADABLE>"
		}
	}
	base := filepath.Join(root, "worker-tree")
	if e = filepath.WalkDir(base, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		i, e := os.Lstat(p)
		if e != nil {
			return e
		}
		r, _ := filepath.Rel(base, p)
		if i.Mode()&os.ModeSymlink != 0 {
			v, x := os.Readlink(p)
			if x == nil {
				tree = append(tree, map[string]any{"path": filepath.ToSlash(r), "symlink": v})
			}
			return x
		}
		if i.Mode().IsRegular() {
			b, x := os.ReadFile(p)
			if x != nil {
				return x
			}
			h := sha256.Sum256(b)
			tree = append(tree, map[string]any{"path": filepath.ToSlash(r), "sha256": hex.EncodeToString(h[:])})
		}
		return nil
	}); e != nil && !os.IsNotExist(e) {
		t.Fatal(e)
	}
	return map[string]any{"files": files, "state": state, "worker_patch": patch, "worker_tree": tree}
}
func assertReplayFixture(got, want any, snapshot, target string) error {
	a, _ := json.Marshal(normalizeReplay(got, snapshot, target))
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		return &replayMismatch{string(a), string(b)}
	}
	return nil
}
func normalizeReplay(v any, snapshot, target string) any {
	switch x := v.(type) {
	case map[string]any:
		o := map[string]any{}
		for k, v := range x {
			o[k] = normalizeReplay(v, snapshot, target)
		}
		return o
	case []any:
		o := make([]any, len(x))
		for i, v := range x {
			o[i] = normalizeReplay(v, snapshot, target)
		}
		return o
	case []string:
		o := make([]any, len(x))
		for i, v := range x {
			o[i] = normalizeReplay(v, snapshot, target)
		}
		return o
	case string:
		if x == target && target != "" {
			return "<TARGET>"
		}
		if x == snapshot {
			return "<SNAPSHOT>"
		}
		return x
	}
	return v
}

type replayMismatch struct{ got, want string }

func (e *replayMismatch) Error() string {
	return "replay fixture mismatch\n got: " + e.got + "\nwant: " + e.want
}

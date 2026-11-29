package jobs

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

func TestCleanupStaleCorruptJobDoesNotBlockSweep(t *testing.T) {
	root := t.TempDir()
	jobsDir := filepath.Join(root, "codex_exec_mcp", "jobs")
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		t.Fatal(err)
	}
	corrupt := filepath.Join(jobsDir, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-cleanupRetention - time.Hour)
	if err := os.Chtimes(corrupt, old, old); err != nil {
		t.Fatal(err)
	}
	id := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	cleanupJob(t, root, id, "SUCCEEDED", nil)
	ownerLock := filepath.Join(jobsDir, id+".owner-lock")
	if err := os.WriteFile(ownerLock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	oldTemp := filepath.Join(tmp, "go-build-old")
	if err := os.Mkdir(oldTemp, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldTemp, old, old); err != nil {
		t.Fatal(err)
	}
	if err := cleanupJobs(root, tmp, cleanupNow(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldTemp); err != nil {
		t.Fatalf("unowned Go build directory removed: %v", err)
	}
	quarantined, err := filepath.Glob(corrupt + ".corrupt-*")
	if err != nil || len(quarantined) != 1 {
		t.Fatalf("corrupt record was not quarantined: %v %v", quarantined, err)
	}
	_, err = os.Stat(ownerLock)
	if runtime.GOOS == "windows" {
		if err != nil {
			t.Fatalf("Windows ownership marker should remain: %v", err)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("unheld terminal ownership marker remains: %v", err)
	}
}

func TestCleanupCorruptOwnerPreservesWorktree(t *testing.T) {
	for _, data := range []string{"{", `{"jobId":"wrong","state":"SUCCEEDED","applyState":"applied"}`} {
		t.Run(data, func(t *testing.T) {
			root := t.TempDir()
			repo := cleanupRepo(t, root)
			id := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			owned := cleanupWT(t, root, repo, id[:12])
			unrelated := cleanupWT(t, root, repo, "unrelated")
			jobPath := filepath.Join(root, "codex_exec_mcp", "jobs", id+".json")
			prep := filepath.Join(root, "preparations", id, "revision-1")
			for _, path := range []string{filepath.Dir(jobPath), prep} {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(jobPath, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			statePath := filepath.Join(prep, "state.json")
			if err := os.WriteFile(statePath, []byte(`{"state":"PREPARED"}`), 0600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-30 * 24 * time.Hour)
			for _, path := range []string{owned, unrelated, jobPath, prep, statePath} {
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}
			// The second pass proves quarantine still preserves ownership.
			for pass := 0; pass < 2; pass++ {
				if err := cleanupJobs(root, t.TempDir(), cleanupNow(), false); err != nil {
					t.Fatal(err)
				}
				for _, path := range []string{owned, prep} {
					if _, err := os.Stat(path); err != nil {
						t.Fatalf("corrupt owner's artifact removed on pass %d: %s: %v", pass, path, err)
					}
				}
				if _, err := os.Stat(unrelated); !os.IsNotExist(err) {
					t.Fatalf("unrelated stale worktree retained after quarantine on pass %d: %v", pass, err)
				}
			}
		})
	}
}

func TestCleanupExpiredQuarantineAllowsPreparationRetirement(t *testing.T) {
	root := t.TempDir()
	id := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	jobsDir := filepath.Join(root, "codex_exec_mcp", "jobs")
	prep := filepath.Join(root, "preparations", id, "revision-1")
	for _, path := range []string{jobsDir, prep} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	now := cleanupNow()
	old := now.Add(-30 * 24 * time.Hour)
	quarantine := filepath.Join(jobsDir, id+".json.corrupt-"+strconv.FormatInt(old.Unix(), 10))
	if err := os.WriteFile(quarantine, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(prep, "state.json")
	if err := os.WriteFile(statePath, []byte(`{"state":"PREPARED"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{statePath, prep} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := cleanupJobs(root, t.TempDir(), now, false); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{quarantine, prep} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expired quarantine blocked retirement of %s: %v", path, err)
		}
	}
}

func TestCleanupTerminalJobLockPreservesHeldMarker(t *testing.T) {
	dir := t.TempDir()
	id := "held"
	lock, err := AcquireOwnership(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	cleanupTerminalJobLock(dir, id)
	if _, err := os.Stat(filepath.Join(dir, id+".owner-lock")); err != nil {
		t.Fatalf("held ownership marker was removed: %v", err)
	}
}

func TestMakeCleanupWritableDoesNotSkipParentAfterFileSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("keep"), 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "link")); err != nil {
		t.Skipf("file symlink unavailable: %v", err)
	}
	readonly := filepath.Join(root, "readonly")
	if err := os.WriteFile(readonly, []byte("change mode"), 0400); err != nil {
		t.Fatal(err)
	}
	if !makeCleanupWritable(root) {
		t.Fatal("makeCleanupWritable reported failure")
	}
	info, err := os.Stat(readonly)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0200 == 0 {
		t.Fatal("file after symlink was skipped")
	}
	targetInfo, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if targetInfo.Mode().Perm()&0200 != 0 {
		t.Fatalf("symlink target was followed: mode=%v", targetInfo.Mode().Perm())
	}
}

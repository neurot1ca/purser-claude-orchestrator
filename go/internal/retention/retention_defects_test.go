package retention

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

func TestRetireLastPreparationRevisionRemovesOwnerDirectory(t *testing.T) {
	root := t.TempDir()
	id := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	prep := filepath.Join(root, "preparations", id, "revision-1")
	putFile(t, filepath.Join(prep, "state.json"), []byte(`{"state":"PREPARED"}`), 1000)
	job := []byte(`{"jobId":"` + id + `","state":"SUCCEEDED","finishedAt":1000,"applyState":"applied"}`)
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), job, 1000)
	RetirePreparations(root, 1000+maxPrepAge+1, false)
	if _, err := os.Stat(filepath.Join(root, "preparations", id)); !os.IsNotExist(err) {
		t.Fatalf("empty preparation owner directory remains: %v", err)
	}
}

func TestRemoveStateTreeReadOnlyFile(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "preparations", "old", "read-only")
	putFile(t, target, []byte("remove"), 1000)
	if err := os.Chmod(target, 0400); err != nil {
		t.Fatal(err)
	}
	if !removeStateTree(filepath.Dir(target), filepath.Join(root, "preparations")) {
		t.Fatal("failed to remove read-only preparation tree")
	}
}

func TestRemoveNodeRetriesTransientFileLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locked")
	putFile(t, path, []byte("remove"), 1000)
	previous := removeRetainedFile
	t.Cleanup(func() { removeRetainedFile = previous })
	calls := 0
	removeRetainedFile = func(path string) error {
		calls++
		if calls == 1 {
			if runtime.GOOS == "windows" {
				return syscall.Errno(32) // transient sharing violation (antivirus scan)
			}
			return os.ErrPermission
		}
		return previous(path)
	}
	removed := removeNode(path)
	if !removed || calls < 2 {
		t.Fatalf("transient removal was not retried: removed=%v attempts=%d", removed, calls)
	}
}

func TestRemoveStateTreeWindowsJunction(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows junction coverage")
	}
	root := t.TempDir()
	base := filepath.Join(root, "preparations")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(base, "junction")
	if err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", junction, target).Run(); err != nil {
		t.Skipf("junction unavailable: %v", err)
	}
	if !removeStateTree(junction, base) {
		t.Fatal("failed to remove junction")
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("junction target was removed: %v", err)
	}
}

func TestRemoveStateTreeSymlinkDoesNotChangeTargetMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink mode semantics are covered on POSIX; Windows reparse tests cover deletion")
	}
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("keep"), 0400); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "preparations", "link")
	if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if !removeStateTree(link, filepath.Join(root, "preparations")) {
		t.Fatal("failed to remove symlink")
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0400 {
		t.Fatalf("target mode changed to %o", info.Mode().Perm())
	}
}

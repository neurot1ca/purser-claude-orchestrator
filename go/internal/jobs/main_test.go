package jobs

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"purser-hook/internal/testutil"
)

func TestMain(m *testing.M) {
	home, _ := os.UserHomeDir()
	for key, dir := range map[string]string{"RUSTUP_HOME": ".rustup", "CARGO_HOME": ".cargo"} {
		path := filepath.Join(home, dir)
		if info, err := os.Stat(path); home != "" && os.Getenv(key) == "" && err == nil && info.IsDir() {
			_ = os.Setenv(key, path)
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "supervisor" {
		os.Exit(DurableSupervisorMain(os.Args[2:]))
	}
	// Host validation inherits this recursion guard; tests exercise enqueue with
	// detached launches disabled below, including an explicit child-guard test.
	_ = os.Unsetenv(applyValidationChildEnv)
	DisableApplyValidationForTests()
	// Exercise count boundaries without production-sized filesystem fixtures
	// and the resulting Go test-cache input replay after the tests finish.
	maxJobRecords, maxWorktrees = 2, 2
	// Keep repeated Git lookups from logging every miss on the host's PATH.
	if git, err := exec.LookPath("git"); err == nil {
		_ = os.Setenv("PATH", filepath.Dir(git)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	applyValidationExecutable = func() (string, error) { return "purser-hook", nil }
	if os.Getenv("PURSER_HOST_FAKE_WORKER") == "1" {
		os.Exit(m.Run())
	}
	os.Exit(testutil.RunIsolated(m))
}

func jobsScratchDir(t *testing.T, pattern string) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".tmp"))
	if err != nil || os.MkdirAll(root, 0700) != nil {
		t.Fatal("create repository test scratch directory")
	}
	dir, err := os.MkdirTemp(root, pattern)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			_ = os.Chmod(path, 0700)
			return nil
		})
		_ = os.RemoveAll(dir)
	})
	return dir
}

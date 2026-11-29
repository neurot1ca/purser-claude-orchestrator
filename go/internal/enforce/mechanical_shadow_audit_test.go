package enforce

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMechanicalShadowStructuredOutcome(t *testing.T) {
	accepted := `{"verdict":"PASS","changed_paths":["a.go","b.go"]}`
	if !mechanicalReportsAgree(`{"verdict":"PASS","changed_paths":["b.go","a.go"]}`, accepted) || mechanicalReportsAgree("parroted accepted report", accepted) || mechanicalReportsAgree(`{"verdict":"FAIL","changed_paths":["a.go","b.go"]}`, accepted) || strings.Contains(mechanicalVerificationPrompt(map[string]any{"implementer_report": "secret report"}), "secret report") {
		t.Fatal("structured verdict/path comparison failed")
	}
}
func TestMechanicalShadowExclusiveLock(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "running.lock")
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("O_EXCL=%v", err)
	}
}
func TestMechanicalShadowCopiesTrackedFilesWithinCap(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %s: %v", out, err)
		}
	}
	git("init", "--quiet")
	longName := filepath.Join(strings.Repeat("d", 40), strings.Repeat("e", 40), "long.txt")
	for name, data := range map[string]string{"src/tracked.go": "tracked", longName: "long", "untracked.bin": "omit"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "src/tracked.go", filepath.ToSlash(longName))
	if os.Symlink(filepath.Join(root, "src", "tracked.go"), filepath.Join(root, "src", "link")) == nil {
		git("add", "src/link")
	}
	scratch := t.TempDir()
	if err := copyMechanicalShadow(root, scratch); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"src/tracked.go": "tracked", longName: "long"} {
		if got, err := os.ReadFile(filepath.Join(scratch, name)); err != nil || string(got) != want {
			t.Fatalf("copy %s=%q,%v", name, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(scratch, "untracked.bin")); !os.IsNotExist(err) {
		t.Fatalf("untracked file copied: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(scratch, "src/link")); !os.IsNotExist(err) {
		t.Fatalf("symlink copied: %v", err)
	}
	_ = os.WriteFile(filepath.Join(root, "large.bin"), make([]byte, mechanicalShadowCopyMaxSize+1), 0600)
	git("add", "large.bin")
	if err := copyMechanicalShadow(root, t.TempDir()); err == nil {
		t.Fatal("copy exceeded size cap")
	}
}
func TestMechanicalRaceUsesEqualRecentWindowsAndCheckedTypes(t *testing.T) {
	history := make([]any, 13)
	for i := range history {
		history[i] = true
	}
	inventory := map[string]any{"candidates": []any{map[string]any{"id": "leader", "mechanical_samples": history}}}
	race := map[string]any{"stage": "newcomer_vs_leader", "leader": "leader", "samples": map[string]any{}}
	got, ok := mechanicalRaceScore(inventory, race, "leader")
	want, _ := MechanicalScore([]bool{true, true, true, true, true, true, true, true, true, true})
	if !ok || got != want {
		t.Fatalf("leader score=%v,%v want %v", got, ok, want)
	}
	if _, ok = mechanicalRaceScore(map[string]any{"candidates": "bad"}, race, "leader"); ok || stringValue(nil) != "" {
		t.Fatal("malformed candidate list passed")
	}
}

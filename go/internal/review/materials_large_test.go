package review

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLargeMaterialsPathspecsAndMissingFile(t *testing.T) {
	root := t.TempDir()
	materialGit(t, root, "init", "-q")
	materialGit(t, root, "config", "core.autocrlf", "false")
	for i := 0; i < 540; i++ {
		name := filepath.Join(root, fmt.Sprintf("file-%03d-%s.txt", i, strings.Repeat("x", 45)))
		if err := os.WriteFile(name, []byte("before\r\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	materialGit(t, root, "add", ".")
	materialGit(t, root, "commit", "-qm", "baseline")
	paths := make([]string, 540)
	for i := range paths {
		paths[i] = ":(literal)" + fmt.Sprintf("file-%03d-%s.txt", i, strings.Repeat("x", 45))
	}
	got, err := runGitPathspecs(context.Background(), root, []string{"diff", "--name-only", "HEAD"}, paths)
	if err != nil || got != "" {
		t.Fatalf("batched pathspec diff = %q, %v", got, err)
	}
	deleted, err := newFileDiffContext(context.Background(), root, "gone.txt")
	if err != nil || !strings.Contains(deleted, "DELETED FILE") {
		t.Fatalf("missing file diff = %q, %v", deleted, err)
	}
}

func TestGitOutputIsCappedAndSanitized(t *testing.T) {
	root := t.TempDir()
	materialGit(t, root, "init", "-q")
	materialGit(t, root, "config", "core.autocrlf", "false")
	path := filepath.Join(root, "large.txt")
	content := "invalid UTF-8: \xff\n" + strings.Repeat("ASCII text line\n", gitOutputLimit/len("ASCII text line\n")+1)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := newFileDiffContext(context.Background(), root, "large.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "GIT OUTPUT TRUNCATED") {
		t.Fatal("large git output was not marked truncated")
	}
	if !utf8.ValidString(got) || !strings.Contains(got, "invalid UTF-8: �") {
		t.Fatal("diff was not sanitized to valid UTF-8")
	}
}

package main

import (
	"os"
	"path/filepath"
	"testing"

	"purser-hook/internal/enforce"
)

func TestReleaseCodeMapCompletionRequiresOwnerToken(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "completion.lock")
	if err := os.WriteFile(marker, []byte("owner-a"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := enforce.ReleaseCodeMapCompletion(marker, "owner-b"); err == nil {
		t.Fatal("released another owner's marker")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "owner-a" {
		t.Fatalf("foreign marker changed: %q, %v", data, err)
	}
	if err := enforce.ReleaseCodeMapCompletion(marker, "owner-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("owned marker remains: %v", err)
	}
}

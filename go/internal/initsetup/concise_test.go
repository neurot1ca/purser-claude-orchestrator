package initsetup

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestEnableConciseRejectsUnreadableSettings(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, ".claude")
	settingsPath := filepath.Join(configDir, "settings.json")
	if err := os.MkdirAll(settingsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinelPath := filepath.Join(settingsPath, "keep")
	if err := os.WriteFile(sentinelPath, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)

	var out, errOut bytes.Buffer
	if code := enableConcise(&out, &errOut); code == 0 || errOut.Len() == 0 {
		t.Fatalf("enableConcise returned %d with error %q; want an error", code, errOut.String())
	}
	if data, err := os.ReadFile(sentinelPath); err != nil || string(data) != "unchanged" {
		t.Fatalf("settings path changed: data %q, error %v", data, err)
	}
}

package enforce

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestPostOutputFieldUsesConfiguredHookField(t *testing.T) {
	plugin := t.TempDir()
	configPath := filepath.Join("..", "..", "..", ".claude", "hooks", "orchestrator", "config.json")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	config["post_tool_output_field"] = "updatedMCPToolOutput"
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(plugin, ".claude", "hooks", "orchestrator", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PLUGIN_ROOT", plugin)
	t.Setenv("USERPROFILE", t.TempDir())
	if got := postOutputField(t.TempDir()); got != "updatedMCPToolOutput" {
		t.Fatalf("post output field = %q, want configured MCP output field", got)
	}
}

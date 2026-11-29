package enforce

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEvidenceShellEditsInvalidateEarlierPass(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command any
		rerun   bool
		want    int
	}{
		{name: "sed in bash", command: `bash -lc 'cd src; sed -i s/old/new/ a.go'`},
		{name: "gofmt in PowerShell", command: `pwsh -Command 'cd src; gofmt -w a.go'`},
		{name: "perl", command: `perl -pi -e 's/old/new/' a.go`},
		{name: "python in bash", command: `bash -lc 'python -c "open(\"a.py\",\"w\").write(\"x\")"'`},
		{name: "python in PowerShell", command: []any{`C:\Program Files\PowerShell\7\pwsh.exe`, "-Command", `C:\Python\python.exe -c "open('a.py','w').write('x')"`}},
		{name: "read only", command: `gofmt -l a.go`, want: 1},
		{name: "fresh test after edit", command: `gofmt -w a.go`, rerun: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CODEX_HOME", t.TempDir())
			day := time.Now()
			folder := filepath.Join(os.Getenv("CODEX_HOME"), "sessions", day.Format("2006"), day.Format("01"), day.Format("02"))
			if err := os.MkdirAll(folder, 0700); err != nil {
				t.Fatal(err)
			}
			commands := []any{"go test ./...", tc.command}
			if tc.rerun {
				commands = append(commands, "go test ./...")
			}
			var transcript []byte
			for _, command := range commands {
				event := map[string]any{"type": "event_msg", "payload": map[string]any{
					"type": "item_completed", "item": map[string]any{"type": "command_execution", "command": command, "exit_code": 0},
				}}
				data, err := json.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				transcript = append(transcript, append(data, '\n')...)
			}
			if err := os.WriteFile(filepath.Join(folder, "rollout-shell-evidence.jsonl"), transcript, 0600); err != nil {
				t.Fatal(err)
			}
			evidence, failed := postReadTestEvidence("evidence")
			if len(evidence) != tc.want || failed {
				t.Fatalf("evidence=%#v failed=%v; want %d runs, no failure", evidence, failed, tc.want)
			}
		})
	}
}

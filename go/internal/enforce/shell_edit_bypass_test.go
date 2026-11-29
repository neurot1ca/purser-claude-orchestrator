package enforce

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestShellEditBypassTargets(t *testing.T) {
	tempTarget := filepath.Join(t.TempDir(), "outside.go")
	tests := []struct {
		name, tool, command string
		want                []string
	}{
		{"unknown cwd keeps relative redirect", "Bash", `cd "$PWD" && echo x > a.go`, []string{"a.go"}},
		{"git show redirect", "Bash", `git show HEAD:main.go > b.go`, []string{"b.go"}},
		{"git apply", "Bash", `git apply change.patch`, []string{".git-apply.go"}},
		{"PowerShell sed", "PowerShell", `sed -i 's/a/b/' main.go`, []string{"main.go"}},
		{"PowerShell python", "PowerShell", `python -c "open('main.py','w').write('x')"`, []string{"main.py"}},
		{"PowerShell node", "PowerShell", `node -e "require('fs').writeFileSync('main.js','x')"`, []string{"main.js"}},
		{"PowerShell tee", "PowerShell", `Write-Output x | tee main.ts`, []string{"main.ts"}},
		{"PowerShell combined redirect", "PowerShell", `Write-Output x &> main.go`, []string{"main.go"}},
		{"PowerShell sc alias", "PowerShell", `sc main.go x`, []string{"main.go"}},
		{"PowerShell ac alias", "PowerShell", `ac -Path main.go x`, []string{"main.go"}},
		{"new redirect", "Bash", `cat > new.go`, []string{"new.go"}},
		{"uppercase extension", "Bash", `cat > Main.GO`, []string{"Main.GO"}},
		{"read only git", "Bash", `git status --short`, nil},
		{"null redirect", "Bash", `echo x > /dev/null`, nil},
		{"outside temp redirect", "Bash", `echo x > ` + tempTarget, []string{tempTarget}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, trivial := shellEditTargets(tt.tool, tt.command)
			if trivial || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("shellEditTargets() = %#v, %v; want %#v, false", got, trivial, tt.want)
			}
		})
	}

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	outside, inside := editRelative(repo, tempTarget)
	if inside {
		t.Fatalf("OS temp target should remain outside repository: %q, %v", outside, inside)
	}
}

func TestEditRecoverySkipsCorruptGlobalIndex(t *testing.T) {
	for _, tc := range []struct {
		name, record string
	}{
		{"corrupt", "{"},
		{"foreign project", `{"project_key":"foreign","session_id":"session"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			jobs := filepath.Join(state, "async_jobs")
			if err := os.Mkdir(jobs, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(jobs, "unrelated.json"), []byte(tc.record), 0600); err != nil {
				t.Fatal(err)
			}
			allowed, err := editRecovery(context.Background(), state, "project", "session")
			if err != nil || allowed {
				t.Fatalf("unrelated index should be skipped: allowed=%v error=%v", allowed, err)
			}
		})
	}
}

package ledger

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestOutOfScopePythonFixture(t *testing.T) {
	file := filepath.Join("testdata", "out_of_scope.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name                string          `json:"name"`
			Scope               []string        `json:"scope"`
			PreChanges          []fixtureChange `json:"pre_changes"`
			StageBeforeBaseline []string        `json:"stage_before_baseline"`
			Changes             []fixtureChange `json:"changes"`
			CommitChanges       bool            `json:"commit_changes"`
			Baseline            map[string]any  `json:"baseline"`
			Result              json.RawMessage `json:"result"`
		}
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, test := range fixture.Cases {
		t.Run(test.Name, func(t *testing.T) {
			root := initGitRepository(t)
			for name, content := range map[string]string{"scope/tracked.txt": "base\n", "outside/tracked.txt": "outside\n"} {
				path := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0666); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0666); err != nil {
					t.Fatal(err)
				}
			}
			git(t, root, "add", "--all")
			t.Setenv("GIT_AUTHOR_DATE", "2000-01-01T00:00:00+00:00")
			t.Setenv("GIT_COMMITTER_DATE", "2000-01-01T00:00:00+00:00")
			git(t, root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "fixture")
			for _, change := range test.PreChanges {
				writeFixtureChange(t, root, change)
			}
			if len(test.StageBeforeBaseline) > 0 {
				git(t, root, append([]string{"add"}, test.StageBeforeBaseline...)...)
			}
			for _, change := range test.Changes {
				writeFixtureChange(t, root, change)
			}
			if test.CommitChanges {
				git(t, root, "add", "--all")
				git(t, root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "after baseline")
			}
			assertBaselineExpected(t, DetectOutOfScopeModifications(root, test.Baseline, test.Scope), test.Result)
		})
	}
}

func TestOutOfScopePreexistingDirtyFileChangedAgain(t *testing.T) {
	root := initGitRepository(t)
	path := filepath.Join(root, "outside", "tracked.txt")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("committed\r\n"), 0666); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "--all")
	git(t, root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "fixture")
	if err := os.WriteFile(path, []byte("dirty\r\n"), 0666); err != nil {
		t.Fatal(err)
	}
	baseline := serializedBaseline(t, CaptureBaseline(root, []string{"scope"}, 1))
	if baseline["status"] != OK {
		t.Fatalf("baseline status = %#v", baseline)
	}
	if err := os.WriteFile(path, []byte("modified again\r\n"), 0666); err != nil {
		t.Fatal(err)
	}
	result := DetectOutOfScopeModifications(root, baseline, []string{"scope"})
	if result["status"] != OK || !reflect.DeepEqual(result["paths"], []string{"outside/tracked.txt"}) {
		t.Fatalf("out-of-scope result = %#v", result)
	}
}

func TestOutOfScopeRenameChecksOriginalPath(t *testing.T) {
	root := initGitRepository(t)
	path := filepath.Join(root, "secrets", "key.go")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("package secrets\nconst key = \"value\"\n"), 0666); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "--all")
	git(t, root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "fixture")
	baseline := serializedBaseline(t, CaptureBaseline(root, []string{"in_scope"}, 1))
	if baseline["status"] != OK {
		t.Fatalf("baseline status = %#v", baseline)
	}
	if err := os.MkdirAll(filepath.Join(root, "in_scope"), 0700); err != nil {
		t.Fatal(err)
	}
	git(t, root, "mv", "secrets/key.go", "in_scope/key.go")
	result := DetectOutOfScopeModifications(root, baseline, []string{"in_scope"})
	if result["status"] != OK || !reflect.DeepEqual(result["paths"], []string{"secrets/key.go"}) {
		t.Fatalf("out-of-scope result = %#v", result)
	}
}

func TestOutOfScopePreexistingWithoutFingerprints(t *testing.T) {
	for _, name := range []string{"untracked", "missing_snapshots", "rename"} {
		t.Run(name, func(t *testing.T) {
			root := initGitRepository(t)
			writeFixtureChange(t, root, fixtureChange{Path: "outside/tracked.txt", Content: "base\r\n"})
			git(t, root, "add", "--all")
			git(t, root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "fixture")
			switch name {
			case "untracked":
				writeFixtureChange(t, root, fixtureChange{Path: "outside/new.txt", Content: "preexisting\r\n"})
			case "missing_snapshots":
				writeFixtureChange(t, root, fixtureChange{Path: "outside/tracked.txt", Content: "dirty\r\n"})
			case "rename":
				if err := os.MkdirAll(filepath.Join(root, "scope"), 0700); err != nil {
					t.Fatal(err)
				}
				git(t, root, "mv", "outside/tracked.txt", "scope/renamed.txt")
			}
			baseline := serializedBaseline(t, CaptureBaseline(root, []string{"scope"}, 1))
			if baseline["status"] != OK {
				t.Fatalf("baseline status = %#v", baseline)
			}
			switch name {
			case "untracked":
				delete(baseline["tracked_snapshots"].(map[string]any), "outside/new.txt")
			case "missing_snapshots":
				delete(baseline, "tracked_snapshots")
			case "rename":
				delete(baseline["tracked_snapshots"].(map[string]any), "outside/tracked.txt")
			}
			result := DetectOutOfScopeModifications(root, baseline, []string{"scope"})
			if result["status"] != OK || !reflect.DeepEqual(result["paths"], []string{}) {
				t.Fatalf("out-of-scope result = %#v", result)
			}
		})
	}
}

func serializedBaseline(t *testing.T, baseline map[string]any) map[string]any {
	t.Helper()
	data, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

type fixtureChange struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func writeFixtureChange(t *testing.T, root string, change fixtureChange) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(change.Path))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(change.Content), 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
}

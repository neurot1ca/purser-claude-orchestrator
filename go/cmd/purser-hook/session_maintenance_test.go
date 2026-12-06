package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"purser-hook/internal/testutil"
	"strconv"
	"strings"
	"testing"
	"time"

	"purser-hook/internal/contextio"
)

func saveSessionMaintenanceHooks(t *testing.T) {
	t.Helper()
	oldCleanup := requestCleanup
	oldStart := startSessionMaintenance
	oldContext, oldWrite := contextSessionStart, writeSessionOutput
	t.Cleanup(func() {
		requestCleanup = oldCleanup
		startSessionMaintenance = oldStart
		contextSessionStart, writeSessionOutput = oldContext, oldWrite
	})
}

func writeMaintenanceOptIn(t *testing.T, state, root string) {
	t.Helper()
	dir := filepath.Join(state, "projects", contextio.ProjectKey(root), "maintenance")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "opt-in.json"), []byte(`{"enabled":true,"project_root":`+quoteJSON(root)+`}`), 0600); err != nil {
		t.Fatal(err)
	}
}

func quoteJSON(value string) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func TestMaintenanceReportWakeRequiresMatchingOptIn(t *testing.T) {
	saveSessionMaintenanceHooks(t)
	t.Setenv("PYTHONUTF8", "")
	if err := os.Unsetenv("PYTHONUTF8"); err != nil {
		t.Fatal(err)
	}
	state, root, plugin := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	config := filepath.Join(plugin, ".claude", "hooks", "orchestrator", "config.json")
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PLUGIN_ROOT", plugin)
	plugin, err := filepath.EvalSymlinks(plugin)
	if err != nil {
		t.Fatal(err)
	}
	if output, err := testutil.Hide(exec.Command("git", "-C", root, "init", "-q")).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	starts := 0
	startSessionMaintenance = func(args, env []string, _ string) error {
		starts++
		if len(args) != 5 || args[0] == "" || args[1] != "maintenance" || args[2] != "check" || args[3] != "--repo" || args[4] != resolved {
			t.Fatalf("spawn args = %#v", args)
		}
		pluginRootSet := false
		for _, value := range env {
			if value == "PYTHONUTF8=1" {
				t.Fatal("Go maintenance launch must not set Python environment")
			}
			if value == "CLAUDE_PLUGIN_ROOT="+plugin {
				pluginRootSet = true
			}
		}
		if !pluginRootSet {
			t.Fatalf("detached maintenance launch omitted plugin root %q: %#v", plugin, env)
		}
		return nil
	}
	wakeMaintenanceReport(root)
	if starts != 0 {
		t.Fatalf("without opt-in: starts=%d", starts)
	}
	writeMaintenanceOptIn(t, state, resolved)
	wakeMaintenanceReport(root)
	if starts != 1 {
		t.Fatalf("with opt-in: starts=%d", starts)
	}
}

func TestStopMaintenanceReportWakePrechecksAndThrottles(t *testing.T) {
	saveSessionMaintenanceHooks(t)
	root, state := t.TempDir(), t.TempDir()
	if output, err := testutil.Hide(exec.Command("git", "-C", root, "init", "-q")).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PURSER_STATE_DIR", state)
	directory := filepath.Join(state, "projects", contextio.ProjectKey(root), "maintenance")
	event := map[string]any{"cwd": root}
	starts := 0
	startSessionMaintenance = func(args, env []string, _ string) error { starts++; return nil }
	stop := func() { safeSessionMaintenanceStep(func() { stopMaintenance(event) }) }

	stop()
	if starts != 0 {
		t.Fatal("launched without opt-in")
	}
	writeMaintenanceOptIn(t, state, root)
	if err := os.WriteFile(filepath.Join(directory, "last-run.json"), []byte(`{"completed_at":`+strconv.FormatInt(time.Now().Unix(), 10)+`}`), 0600); err != nil {
		t.Fatal(err)
	}
	stop()
	if starts != 0 {
		t.Fatal("launched within cadence")
	}
	if err := os.Remove(filepath.Join(directory, "last-run.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "last-wake.json"), []byte(`{"at":`+strconv.FormatInt(time.Now().Unix(), 10)+`}`), 0600); err != nil {
		t.Fatal(err)
	}
	stop()
	if starts != 0 {
		t.Fatal("launched within Stop throttle")
	}
	if err := os.Remove(filepath.Join(directory, "last-wake.json")); err != nil {
		t.Fatal(err)
	}
	stop()
	if starts != 1 {
		t.Fatalf("eligible Stop launches = %d, want 1", starts)
	}
	stop()
	if starts != 1 {
		t.Fatalf("immediate repeat launches = %d, want 1", starts)
	}
}

func TestSessionMaintenanceCleansJobsWithoutRepository(t *testing.T) {
	saveSessionMaintenanceHooks(t)
	called := false
	t.Setenv("PURSER_STATE_DIR", t.TempDir())
	requestCleanup = func(root string) error {
		called = true
		if root != stateRoot() {
			t.Fatalf("cleanup root = %q", root)
		}
		return nil
	}
	sessionMaintenance(map[string]any{})
	if !called {
		t.Fatal("cleanup was not called")
	}
}

func TestSessionStartOutputSurvivesMaintenancePanic(t *testing.T) {
	saveSessionMaintenanceHooks(t)
	t.Setenv("PURSER_STATE_DIR", t.TempDir())
	output := []byte("session context")
	contextSessionStart = func(map[string]any) []byte { return output }
	written := []byte(nil)
	writeSessionOutput = func(data []byte) { written = append(written, data...) }
	startSessionMaintenance = func([]string, []string, string) error { panic("maintenance failure") }
	cleanupCalled := false
	requestCleanup = func(string) error { cleanupCalled = true; return nil }
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	handleSessionStart(map[string]any{"cwd": wd})
	if string(written) != string(output) || !cleanupCalled {
		t.Fatalf("output=%q cleanupCalled=%v", written, cleanupCalled)
	}
}

func TestSessionStartLaunchesCatalogRefreshAfterOutput(t *testing.T) {
	saveSessionMaintenanceHooks(t)
	state, repo := t.TempDir(), t.TempDir()
	t.Setenv("PURSER_STATE_DIR", state)
	t.Setenv("PURSER_TEST_DISABLE_CHILD_LAUNCH", "")
	if output, err := testutil.Hide(exec.Command("git", "-C", repo, "init", "-q")).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	resolved, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	written := ""
	contextSessionStart = func(map[string]any) []byte { return []byte("ready") }
	writeSessionOutput = func(data []byte) { written = string(data) }
	started := false
	startSessionMaintenance = func(args, env []string, dir string) error {
		if written != "ready" {
			t.Fatal("catalog worker launch ran before SessionStart output")
		}
		if len(args) != 6 || args[1] != "catalog-refresh" || args[2] != "--state-root" || args[3] != state || args[4] != "--repo" || args[5] != resolved || dir != "" {
			t.Fatalf("launch args=%q dir=%q", args, dir)
		}
		foundPath := false
		for _, value := range env {
			if strings.HasPrefix(value, "PATH=") {
				foundPath = true
			}
		}
		if !foundPath {
			t.Fatal("launch environment lost PATH")
		}
		started = true
		return nil
	}
	t.Setenv("PURSER_DISABLE_CATALOG_REFRESH", "1")
	launchCatalogRefresh(resolved)
	if started {
		t.Fatal("catalog refresh launched while disabled")
	}
	t.Setenv("PURSER_DISABLE_CATALOG_REFRESH", "")
	requestCleanup = func(string) error { return nil }
	handleSessionStart(map[string]any{"cwd": repo})
	if !started {
		t.Fatal("catalog refresh child was not launched")
	}
}

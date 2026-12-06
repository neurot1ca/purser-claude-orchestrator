package retention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func putFile(t *testing.T, path string, data []byte, stamp int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	when := unixTime(stamp)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

func unixTime(seconds int64) time.Time { return time.Unix(seconds, 0) }

func TestRetentionSuperseded(t *testing.T) {
	t.Run("eligible", func(t *testing.T) {
		root := t.TempDir()
		id := strings.Repeat("a", 64)
		wt := filepath.Join(root, "wt", "shared")
		job := map[string]any{"jobId": id, "state": "SUPERSEDED", "finishedAt": 1000, "worktreePath": wt}
		data, err := json.Marshal(job)
		if err != nil {
			t.Fatal(err)
		}
		putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), data, 1000)
		prep := filepath.Join(root, "preparations", id, "revision-1")
		putFile(t, filepath.Join(prep, "state.json"), []byte(`{"state":"PREPARED"}`), 1000)
		RetirePreparations(root, 1000+maxPrepAge+1, false)
		_, err = os.Stat(prep)
		if !os.IsNotExist(err) {
			t.Errorf("eligible residue retained: %v", err)
		}
	})
}

func TestRemoveOldPrefixedEntries(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	for _, name := range []string{"purser-young", "purser-old", "other-old"} {
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-48 * time.Hour)
		if name == "purser-young" {
			stamp = now.Add(-time.Hour)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	RemoveOldPrefixedEntries(root, now, 24*time.Hour, []string{"purser-"})
	for name, wantPresent := range map[string]bool{"purser-young": true, "purser-old": false, "other-old": true} {
		_, err := os.Stat(filepath.Join(root, name))
		if wantPresent && err != nil {
			t.Errorf("%s was removed: %v", name, err)
		}
		if !wantPresent && !os.IsNotExist(err) {
			t.Errorf("old matching entry %s remains: %v", name, err)
		}
	}
}

func TestRemoveOldPrefixedEntriesKeepsRecentNestedFile(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	dir := filepath.Join(root, "go-build-active")
	buildDir := filepath.Join(dir, "b001")
	putFile(t, filepath.Join(buildDir, "jobs.test"), []byte("running"), now.Unix())
	old := now.Add(-48 * time.Hour)
	for _, path := range []string{dir, buildDir} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	RemoveOldPrefixedEntries(root, now.Add(23*time.Hour), 24*time.Hour, []string{"go-build"})
	if _, err := os.Stat(filepath.Join(dir, "b001", "jobs.test")); err != nil {
		t.Fatalf("recent nested file removed: %v", err)
	}
}

func TestRemoveOldPrefixedEntriesDoesNotFollowSymlink(t *testing.T) {
	root := t.TempDir()
	external := filepath.Join(t.TempDir(), "fresh")
	entry := filepath.Join(root, "go-build-stale")
	link := filepath.Join(entry, "external")
	if err := os.MkdirAll(entry, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(external, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	now := time.Now().Add(48 * time.Hour)
	if err := os.Chtimes(external, now.Add(time.Hour), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	RemoveOldPrefixedEntries(root, now, 24*time.Hour, []string{"go-build"})
	if _, err := os.Stat(entry); !os.IsNotExist(err) {
		t.Fatalf("stale entry was kept by a fresh symlink target: %v", err)
	}
}

func TestPruneClaudeWorkOwnershipAndLimits(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	owned := func(n int) string {
		return filepath.Join(root, "project-"+strings.Repeat("a", 60)+fmt.Sprintf("%04x", n)+".json")
	}
	old := now.Add(-8 * 24 * time.Hour)
	putFile(t, owned(1), []byte("old"), old.Unix())
	for i := 0; i < 2048; i++ {
		putFile(t, owned(i+2), []byte("record"), now.Add(-20*time.Minute).Unix())
	}
	transcript := filepath.Join(root, "session.jsonl")
	putFile(t, transcript, []byte("transcript"), old.Unix())
	link := filepath.Join(root, "project-"+strings.Repeat("c", 64)+".json")
	linkCreated := os.Symlink(transcript, link) == nil
	oldRemove := removeRetainedFile
	attempts := 0
	removeRetainedFile = func(path string) error {
		attempts++
		if attempts == 1 {
			return os.ErrPermission
		}
		return oldRemove(path)
	}
	t.Cleanup(func() { removeRetainedFile = oldRemove })
	if !PruneClaudeWork(root, now, 8*1024, "", time.Now().Add(time.Second)) {
		t.Fatal("room was not reclaimed")
	}
	if attempts < 2 {
		t.Fatal("transient deletion failure was not retried")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	ownedCount := 0
	for _, entry := range entries {
		if claudeWorkName.MatchString(entry.Name()) {
			info, e := os.Lstat(filepath.Join(root, entry.Name()))
			if e == nil && info.Mode().IsRegular() && !isReparseInfo(info) {
				ownedCount++
			}
		}
	}
	if ownedCount != 2047 {
		t.Fatalf("owned files remaining = %d, want 2047", ownedCount)
	}
	if _, err = os.Stat(transcript); err != nil {
		t.Fatalf("transcript was removed: %v", err)
	}
	if linkCreated {
		if _, err = os.Lstat(link); err != nil {
			t.Fatalf("observer symlink was removed: %v", err)
		}
	}

	byteRoot := t.TempDir()
	for i := 0; i < 2; i++ {
		path := filepath.Join(byteRoot, "project-"+strings.Repeat("b", 63)+strconv.Itoa(i)+".json")
		f, e := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
		if e != nil {
			t.Fatal(e)
		}
		if e = f.Truncate(8 * 1024 * 1024); e != nil {
			t.Fatal(e)
		}
		_ = f.Close()
		when := now.Add(-20 * time.Minute)
		_ = os.Chtimes(path, when, when)
	}
	if !PruneClaudeWork(byteRoot, now, 8*1024*1024, "", time.Now().Add(time.Second)) {
		t.Fatal("byte limit was not reclaimed")
	}
	byteEntries, _ := os.ReadDir(byteRoot)
	if len(byteEntries) != 1 {
		t.Fatalf("byte limit left %d records, want 1", len(byteEntries))
	}
}

func TestPruneClaudeWorkReplacementAtCountLimit(t *testing.T) {
	root, now := t.TempDir(), time.Now()
	var replacing string
	for i := 0; i < claudeWorkMaxFiles; i++ {
		path := filepath.Join(root, fmt.Sprintf("project-%064x.json", i))
		putFile(t, path, []byte("old"), now.Add(-20*time.Minute).Unix())
		replacing = path
	}
	oldNow, oldRemove := claudeWorkNow, removeRetainedFile
	t.Cleanup(func() { claudeWorkNow, removeRetainedFile = oldNow, oldRemove })
	claudeWorkNow = func() time.Time { return now }
	removeRetainedFile = func(string) error { t.Fatal("replacement attempted to evict a record"); return nil }
	if !PruneClaudeWork(root, now, 4, replacing, now.Add(time.Second)) {
		t.Fatal("replacement at count limit was rejected")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != claudeWorkMaxFiles {
		t.Fatalf("replacement changed record count: %d, %v", len(entries), err)
	}
}

func TestPruneClaudeWorkSharedUpdateDeadline(t *testing.T) {
	root, start := t.TempDir(), time.Now()
	for i := 0; i < 3; i++ {
		putFile(t, filepath.Join(root, fmt.Sprintf("project-%064x.json", i)), []byte("locked"), start.Add(-8*24*time.Hour).Unix())
	}
	deadline := start.Add(100 * time.Millisecond)
	now := start.Add(60 * time.Millisecond) // Earlier update steps consumed this budget.
	oldNow, oldRemove := claudeWorkNow, removeRetainedFile
	t.Cleanup(func() { claudeWorkNow, removeRetainedFile = oldNow, oldRemove })
	claudeWorkNow = func() time.Time { return now }
	attempts := 0
	removeRetainedFile = func(string) error {
		attempts++
		now = deadline // The first locked file consumes the remaining allowance.
		return os.ErrPermission
	}
	if PruneClaudeWork(root, start, 1, "", deadline) {
		t.Fatal("expired update was admitted")
	}
	if attempts != 1 || now.Sub(start) != 100*time.Millisecond {
		t.Fatalf("locked files received separate retry budgets: attempts=%d elapsed=%s", attempts, now.Sub(start))
	}
	// Publication and temporary cleanup receive the same exhausted deadline.
	for i := 0; i < 2; i++ {
		if err := RetryClaudeWork(deadline, func() error { t.Fatal("operation ran after deadline"); return nil }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired retry = %v", err)
		}
	}
}

func TestSafeRootAllowsSymlinkedTempAncestor(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	root := filepath.Join(real, "state")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	if !safeRoot(filepath.Join(alias, "state")) {
		t.Fatal("root under a symlinked temporary ancestor was rejected")
	}
}

func TestPluginCacheKeepsRunningAndNewestOtherVersion(t *testing.T) {
	root := t.TempDir()
	cache := filepath.Join(root, "marketplace", "purser")
	for _, version := range []string{"1.0.0", "1.2.0", "1.1.9"} {
		if err := os.MkdirAll(filepath.Join(cache, version), 0700); err != nil {
			t.Fatal(err)
		}
	}
	PrunePluginCache(filepath.Join(cache, "1.0.0", "bin", "purser.exe"))
	for _, version := range []string{"1.0.0", "1.2.0"} {
		if _, err := os.Stat(filepath.Join(cache, version)); err != nil {
			t.Errorf("version %s was removed: %v", version, err)
		}
	}
}

func TestPluginCacheRemovesOlderVersions(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "market", "purser")
	for _, version := range []string{"2.0.0", "1.9.9", "1.10.0"} {
		if err := os.MkdirAll(filepath.Join(cache, version), 0700); err != nil {
			t.Fatal(err)
		}
	}
	PrunePluginCache(filepath.Join(cache, "2.0.0", "bin", "purser.exe"))
	if _, err := os.Stat(filepath.Join(cache, "1.9.9")); !os.IsNotExist(err) {
		t.Fatalf("old version remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cache, "1.10.0")); err != nil {
		t.Fatalf("newest rollback version was removed: %v", err)
	}
}

func TestPluginCacheIgnoresNonSemverAndLinks(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "market", "purser")
	for _, name := range []string{"current", "1.0", "1.0.0-beta", "2.0.0"} {
		if err := os.MkdirAll(filepath.Join(cache, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	target := t.TempDir()
	marker := filepath.Join(target, "keep")
	if err := os.WriteFile(marker, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(cache, "3.0.0")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	PrunePluginCache(filepath.Join(cache, "1.0.0", "bin", "purser.exe"))
	for _, name := range []string{"current", "1.0", "1.0.0-beta", "3.0.0"} {
		if _, err := os.Lstat(filepath.Join(cache, name)); err != nil {
			t.Errorf("ignored entry %s changed: %v", name, err)
		}
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "safe" {
		t.Fatalf("symlink target changed: %q %v", data, err)
	}
}

func TestPluginCacheRemovesLeftoverPruneDirectory(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "market", "purser")
	if err := os.MkdirAll(filepath.Join(cache, "2.0.0"), 0700); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(cache, ".1.0.0.prune")
	putFile(t, filepath.Join(leftover, "hooks", "hook.js"), []byte("old"), 1000)

	PrunePluginCache(filepath.Join(cache, "2.0.0", "bin", "purser.exe"))
	if _, err := os.Lstat(leftover); !os.IsNotExist(err) {
		t.Fatalf("leftover prune directory remains: %v", err)
	}
}

func TestPluginCacheRenameFailureLeavesVersionIntact(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "market", "purser")
	for _, version := range []string{"3.0.0", "2.0.0", "1.0.0"} {
		if err := os.MkdirAll(filepath.Join(cache, version), 0700); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(cache, "1.0.0", "hooks", "hook.js")
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("must survive"), 0600); err != nil {
		t.Fatal(err)
	}

	originalRename := renamePluginPath
	renamePluginPath = func(oldPath, newPath string) error {
		if oldPath == filepath.Join(cache, "1.0.0") {
			return os.ErrPermission
		}
		return originalRename(oldPath, newPath)
	}
	t.Cleanup(func() { renamePluginPath = originalRename })

	PrunePluginCache(filepath.Join(cache, "3.0.0", "bin", "purser.exe"))
	if data, err := os.ReadFile(marker); err != nil || string(data) != "must survive" {
		t.Fatalf("version contents changed after rename failure: %q %v", data, err)
	}
}

func TestPluginCacheSkipsNonPluginLayout(t *testing.T) {
	root := t.TempDir()
	for _, executable := range []string{
		filepath.Join(root, "dev", "purser.exe"),
		filepath.Join(root, "market", "not-purser", "1.0.0", "bin", "purser.exe"),
	} {
		PrunePluginCache(executable)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("non-plugin layout was modified: %v", err)
	}
}

func TestAgePrunesExpiredAllowlistedFiles(t *testing.T) {
	root := t.TempDir()
	old := filepath.Join(root, "old.cache")
	recent := filepath.Join(root, "recent.cache")
	putFile(t, old, []byte("old"), 1000)
	putFile(t, recent, []byte("recent"), 2000)
	p := policy{maxAgeDays: 1, maxFiles: -1, maxBytes: -1, deleteGlobs: []string{"*.cache"}}
	if prune(root, p, 1000+86400+1) {
		t.Fatal("remaining files unexpectedly exceed policy")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expired file remains: %v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("recent file was removed: %v", err)
	}
}

func TestSizePrunesOldestEligibleFilesFirst(t *testing.T) {
	root := t.TempDir()
	oldest := filepath.Join(root, "oldest.cache")
	newest := filepath.Join(root, "newest.cache")
	putFile(t, oldest, []byte("1234"), 1000)
	putFile(t, newest, []byte("5678"), 2000)
	p := policy{maxAgeDays: -1, maxFiles: -1, maxBytes: 4, deleteGlobs: []string{"*.cache"}}
	if prune(root, p, 3000) {
		t.Fatal("remaining files unexpectedly exceed byte limit")
	}
	if _, err := os.Stat(oldest); !os.IsNotExist(err) {
		t.Fatalf("oldest file remains: %v", err)
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("newest file was removed: %v", err)
	}
}

func TestAgeThenCountAndBytePruning(t *testing.T) {
	root := t.TempDir()
	now := int64(2_000_000)
	old := filepath.Join(root, "expired.cache")
	oldest := filepath.Join(root, "oldest.cache")
	middle := filepath.Join(root, "middle.cache")
	newest := filepath.Join(root, "newest.cache")
	putFile(t, old, []byte("x"), now-90_000)
	putFile(t, oldest, []byte("x"), now-3_000)
	putFile(t, middle, []byte("x"), now-2_000)
	putFile(t, newest, []byte("x"), now-1_000)
	p := policy{maxAgeDays: 1, maxFiles: 2, maxBytes: 1, deleteGlobs: []string{"*.cache"}}
	if prune(root, p, float64(now)) {
		t.Fatal("remaining files unexpectedly exceed policy")
	}
	for _, path := range []string{old, oldest, middle} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("eligible older file remains %s: %v", path, err)
		}
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("newest file was removed: %v", err)
	}
}

func TestPruneDeletesOnlyClosedPatternAndProtectsRecentAndLocks(t *testing.T) {
	root := t.TempDir()
	cache := filepath.Join(root, "closed.cache")
	durable := filepath.Join(root, "valuable.json")
	recent := filepath.Join(root, "recent.cache")
	lock := filepath.Join(root, "held.lock")
	putFile(t, cache, []byte("generated"), 1000)
	putFile(t, durable, []byte("durable"), 1000)
	putFile(t, recent, []byte("recent"), 1970)
	putFile(t, lock, []byte("lock"), 1000)
	p := policy{maxAgeDays: 0, maxFiles: 0, maxBytes: 0, deleteGlobs: []string{"*.cache"}}
	if !prune(root, p, 2000) {
		t.Fatal("protected files exceeding the limits were not reported")
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Errorf("closed-pattern cache remains: %v", err)
	}
	for _, path := range []string{durable, recent, lock} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("protected file %s changed: %v", path, err)
		}
	}
}

func TestAppendOnlyDiagnosticsAreNotRotated(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "diagnostics.jsonl")
	original := []byte("old\naaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\nnewest\n")
	putFile(t, path, original, 1000)
	p := byteLimit(12)
	if !prune(path, p, 2000) {
		t.Fatal("oversized append-only diagnostics were not reported")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != string(original) {
		t.Fatalf("append-only diagnostics changed: %q %v", data, err)
	}
}

func TestUnknownEntriesUseDefaultAndWarnWithoutDeleting(t *testing.T) {
	root := t.TempDir()
	entries := []string{
		"new-state/stale", "new-state/nested/stale", "debug.log",
		"changes.patch", "MIGRATED_FROM.txt", "release.ps1",
	}
	for _, entry := range entries {
		putFile(t, filepath.Join(root, filepath.FromSlash(entry)), []byte("keep"), 1000)
	}
	PruneState(root, 1000+31*86400, false)
	for _, entry := range entries {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(entry))); err != nil {
			t.Fatalf("unknown entry was removed: %s: %v", entry, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "telemetry", "telemetry_health.json"))
	if err != nil {
		t.Fatalf("unknown-directory warning missing: %v", err)
	}
	var health map[string]any
	if err := json.Unmarshal(data, &health); err != nil {
		t.Fatal(err)
	}
	if health["status"] != "DEGRADED" || health["last_error_code"] != "RETENTION_UNKNOWN_OWNERSHIP" {
		t.Fatalf("unexpected health warning: %#v", health)
	}
	component := health["components"].(map[string]any)["retention"].(map[string]any)
	if component["last_error_code"] != "RETENTION_UNKNOWN_OWNERSHIP" || component["path_class"] != "state-root-entry" {
		t.Fatalf("unknown entry was misattributed: %#v", component)
	}
	if health["lifetime_failure_count"] != float64(1) {
		t.Fatalf("same-pass ownership warnings were not coalesced: %#v", health)
	}
}

func TestPurserProducedRootEntriesAreRegistered(t *testing.T) {
	root := t.TempDir()
	entries := []string{
		"cache/tmp/job/output", "cleanup/child.json", "gear-advice/claims/id.json",
		"receipt_deliveries/id.json", "diagnostics/reviewer/id.json", "review_diffs/id.diff",
		"hook-activity.json", "model-resolution.json", "model-resolution.json.lock",
		"model-version-notice.json.lock", "codex-cli-version.json.lock",
		"update-check.json", "update-check.json.lock", "user-language.json",
		"catalog-refresh.lock", "catalog-refresh-error.json", "catalog-refresh-error.json.tmp",
		"remote-token", "remote.env", "remote-dev/config.json", "remote-pids", "auto-compact.log",
	}
	for _, entry := range entries {
		p, ok := registry[strings.SplitN(entry, "/", 2)[0]]
		if !ok || len(p.deleteGlobs) != 0 {
			t.Fatalf("producer-owned entry lacks a protected policy: %s: %#v", entry, p)
		}
		putFile(t, filepath.Join(root, filepath.FromSlash(entry)), []byte("owned"), 1000)
	}
	PruneState(root, 1000+31*86400, false)
	for _, entry := range entries {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(entry))); err != nil {
			t.Errorf("producer-owned entry was pruned: %s: %v", entry, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "telemetry", "telemetry_health.json"))
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	if err := json.Unmarshal(data, &health); err != nil {
		t.Fatal(err)
	}
	if health["status"] != "OK" || health["lifetime_failure_count"] != float64(0) {
		t.Fatalf("producer-owned entries reported as unknown: %#v", health)
	}
}

func TestOwnerManagedStateIsUntouched(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"preparations", "wt", "marketplace", "telemetry", "codex_exec_mcp", "async_jobs", "pending"} {
		putFile(t, filepath.Join(root, name, "old"), []byte("owned"), 1000)
	}
	PruneState(root, 1000+100*86400, false)
	for _, name := range []string{"preparations", "wt", "marketplace", "telemetry", "codex_exec_mcp", "async_jobs", "pending"} {
		if _, err := os.Stat(filepath.Join(root, name, "old")); err != nil {
			t.Errorf("owner-managed entry %s was changed: %v", name, err)
		}
	}
}

func TestMCPHandoffsDoNotTriggerUnknownDirectoryWarning(t *testing.T) {
	root := t.TempDir()
	putFile(t, filepath.Join(root, "mcp-handoffs", "old.json"), []byte("owned"), 1000)
	PruneState(root, 1000+31*86400, false)
	data, err := os.ReadFile(filepath.Join(root, "telemetry", "telemetry_health.json"))
	if err != nil {
		t.Fatalf("successful retention check was not recorded: %v", err)
	}
	var health map[string]any
	if err := json.Unmarshal(data, &health); err != nil {
		t.Fatal(err)
	}
	if health["status"] != "OK" || health["lifetime_failure_count"] != float64(0) {
		t.Fatalf("owner-managed MCP handoffs triggered a retention warning: %#v", health)
	}
}

func TestRetentionProjectsPreserveConfigurationWhenOverLimit(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "projects", "0123456789abcdef", "profile.toml")
	putFile(t, profile, []byte("profile"), 1000)
	previous, existed := registry["projects"]
	registry["projects"] = limits(0, 0)
	t.Cleanup(func() {
		if existed {
			registry["projects"] = previous
		} else {
			delete(registry, "projects")
		}
	})
	PruneState(root, 1000+86400, false)
	if _, err := os.Stat(profile); err != nil {
		t.Fatalf("warn-only project profile was removed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "telemetry", "telemetry_health.json"))
	if err != nil {
		t.Fatalf("over-limit warning missing: %v", err)
	}
	var health map[string]any
	if err := json.Unmarshal(data, &health); err != nil {
		t.Fatal(err)
	}
	if health["last_error_code"] != "RETENTION_LIMIT_BREACH" {
		t.Fatalf("unexpected warning: %#v", health)
	}
	component := health["components"].(map[string]any)["retention"].(map[string]any)
	if component["path_class"] != "state-root-entry-projects" {
		t.Fatalf("over-limit entry was not identified: %#v", component)
	}
}

func TestRetentionThreadAndPlanFilesAgeOut(t *testing.T) {
	const now = int64(100 * 86400)
	for _, item := range []struct{ name, extension string }{{"threads", ".json"}, {"plans", ".md"}} {
		t.Run(item.name, func(t *testing.T) {
			root := t.TempDir()
			old := filepath.Join(root, "old"+item.extension)
			recent := filepath.Join(root, "recent"+item.extension)
			putFile(t, old, []byte("old"), now-91*86400)
			putFile(t, recent, []byte("recent"), now-86400)
			if result := pruneResult(root, registry[item.name], float64(now)); result.overLimit || result.deletionFailed {
				t.Fatalf("age pruning failed: %#v", result)
			}
			if _, err := os.Stat(old); !os.IsNotExist(err) {
				t.Fatalf("expired file remains: %v", err)
			}
			if _, err := os.Stat(recent); err != nil {
				t.Fatalf("recent file was removed: %v", err)
			}
		})
	}
}

func TestRetentionGenericAllowlistPreservesOwnerManagedArtifacts(t *testing.T) {
	ownership := registry["worktree_ownership"]
	if ownership.owner != "worktree-retirement" || ownership.maxAgeDays != 3 {
		t.Fatalf("worktree ownership policy = %#v", ownership)
	}
	allowed := map[string]string{"model-catalog": "catalog.json", "threads": "*.json", "plans": "*.md"}
	for name, p := range registry {
		if pattern, ok := allowed[name]; ok {
			if len(p.deleteGlobs) != 1 || p.deleteGlobs[0] != pattern {
				t.Fatalf("%s allowlist = %#v", name, p.deleteGlobs)
			}
			continue
		}
		if len(p.deleteGlobs) != 0 {
			t.Errorf("unexpected production delete allowlist for %q: %#v", name, p.deleteGlobs)
		}
	}
}

func TestRetentionValidationAges(t *testing.T) {
	for _, c := range []struct {
		status       string
		days         int64
		log, summary bool
	}{
		{"passed", 4, false, true}, {"passed", 15, false, false},
		{"failed", 4, true, true}, {"error", 15, false, false},
		{"running", 15, true, true}, {"pending", 15, true, true}, {"unknown", 15, true, true},
	} {
		t.Run(c.status+fmt.Sprint(c.days), func(t *testing.T) {
			root := t.TempDir()
			id := strings.Repeat("a", 64)
			base := filepath.Join(root, "apply_validation", "0123456789abcdef", id)
			putFile(t, base+".json", []byte(`{"job_id":"`+id+`","status":"`+c.status+`"}`), 1000)
			putFile(t, base+".log", []byte("output"), 1000)
			PruneState(root, float64(1000+c.days*86400), false)
			if pathExists(base+".log") != c.log || pathExists(base+".json") != c.summary {
				t.Fatal("incorrect validation retention split")
			}
		})
	}
}

func TestRetentionArtifactOwnership(t *testing.T) {
	for _, protection := range []string{"", "pending", "thread", "running", "malformed", "lock"} {
		t.Run(protection, func(t *testing.T) {
			root := t.TempDir()
			id, key := strings.Repeat("a", 64), strings.Repeat("b", 64)
			index := filepath.Join(root, "async_jobs", id+".json")
			putFile(t, index, []byte(`{"jobId":"`+id+`","call_key":"`+key+`","stage":"CONSUMED"}`), 1000)
			state := "SUCCEEDED"
			if protection == "running" {
				state = "RUNNING"
			}
			putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), []byte(`{"jobId":"`+id+`","state":"`+state+`","applyState":"applied"}`), 1000)
			bundle := filepath.Join(root, "bundle_artifacts", key+".json")
			raw := filepath.Join(root, "raw_tool_outputs", key+".json")
			putFile(t, bundle, []byte(`{"task_id":"task","raw_output_path":`+strconv.Quote(raw)+`}`), 1000)
			putFile(t, raw, []byte(`{}`), 1000)
			putFile(t, filepath.Join(root, "bundle_artifacts", "unknown.json"), []byte(`{}`), 1000)
			if protection == "pending" {
				putFile(t, filepath.Join(root, "pending", key+".json"), []byte(`{}`), 1000)
			}
			if protection == "thread" {
				putFile(t, filepath.Join(root, "threads", "thread.json"), []byte(`{"job_id":"`+id+`"}`), 1000)
			}
			if protection == "malformed" {
				putFile(t, filepath.Join(root, "threads", "thread.json"), []byte(`{`), 1000)
			}
			if protection == "lock" {
				unlock, err := jobsLock(index)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}
			PruneState(root, 1000+15*86400, false)
			protected := protection == "pending" || protection == "running" || protection == "lock"
			if pathExists(bundle) != protected || pathExists(raw) != protected || !pathExists(filepath.Join(root, "bundle_artifacts", "unknown.json")) {
				t.Fatal("artifact ownership protection failed")
			}
			data, err := os.ReadFile(filepath.Join(root, "telemetry", "telemetry_health.json"))
			if err != nil {
				t.Fatal(err)
			}
			var health map[string]any
			if err := json.Unmarshal(data, &health); err != nil {
				t.Fatal(err)
			}
			retention := health["components"].(map[string]any)["retention"].(map[string]any)
			if retention["status"] != "OK" {
				t.Fatalf("protected artifact age reported as breach: %#v", retention)
			}
		})
	}
}

func TestRetentionDisposableProject(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "projects", "0123456789abcdef")
	putFile(t, filepath.Join(base, "code-map", "map.txt"), []byte("cache"), 1000)
	putFile(t, filepath.Join(base, "code-map", "manifest.json"), []byte(`{}`), 1000)
	putFile(t, filepath.Join(base, "profile.toml"), []byte("configuration"), 1000)
	PruneState(root, 1000+15*86400, false)
	if pathExists(filepath.Join(base, "code-map", "map.txt")) || !pathExists(filepath.Join(base, "profile.toml")) {
		t.Fatal("disposable project classification failed")
	}
	putFile(t, filepath.Join(base, "code-map", "map.txt"), []byte("cache"), 1000)
	putFile(t, filepath.Join(base, "active_plan.json"), []byte(`{}`), 1000)
	PruneState(root, 1000+15*86400, false)
	if !pathExists(filepath.Join(base, "code-map", "map.txt")) {
		t.Fatal("active project cache removed")
	}
}

func TestRetentionArtifactByteLimits(t *testing.T) {
	root := t.TempDir()
	id, key := strings.Repeat("a", 64), strings.Repeat("b", 64)
	newID, newKey := strings.Repeat("c", 64), strings.Repeat("d", 64)
	bundle := filepath.Join(root, "bundle_artifacts", key+".json")
	raw := filepath.Join(root, "raw_tool_outputs", key+".json")
	newBundle := filepath.Join(root, "bundle_artifacts", newKey+".json")
	newRaw := filepath.Join(root, "raw_tool_outputs", newKey+".json")
	bundleData := []byte(`{"task_id":"task","raw_output_path":` + strconv.Quote(raw) + `}`)
	newBundleData := []byte(`{"task_id":"task","raw_output_path":` + strconv.Quote(newRaw) + `}`)
	for _, class := range []string{"bundle_artifacts", "projects"} {
		previous := registry[class]
		p := previous
		if class == "bundle_artifacts" {
			p.maxBytes = int64(len(bundleData))
		} else {
			p.maxBytes = 1
		}
		registry[class] = p
		t.Cleanup(func() { registry[class] = previous })
	}
	putFile(t, filepath.Join(root, "async_jobs", id+".json"), []byte(`{"jobId":"`+id+`","call_key":"`+key+`","stage":"CONSUMED"}`), 1000)
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), []byte(`{"jobId":"`+id+`","state":"SUCCEEDED","applyState":"applied"}`), 1000)
	putFile(t, bundle, bundleData, 1000)
	putFile(t, raw, []byte(`{}`), 1000)
	putFile(t, filepath.Join(root, "async_jobs", newID+".json"), []byte(`{"jobId":"`+newID+`","call_key":"`+newKey+`","stage":"CONSUMED"}`), 2000)
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", newID+".json"), []byte(`{"jobId":"`+newID+`","state":"SUCCEEDED","applyState":"applied"}`), 2000)
	putFile(t, newBundle, newBundleData, 2000)
	putFile(t, newRaw, []byte(`{}`), 2000)
	project := filepath.Join(root, "projects", "0123456789abcdef")
	cache := filepath.Join(project, "code-map", "map.txt")
	profile := filepath.Join(project, "profile.toml")
	putFile(t, cache, []byte("regenerable cache"), 1000)
	putFile(t, profile, []byte("configuration"), 1000)
	PruneState(root, 1000+86400, false)
	if pathExists(bundle) || pathExists(raw) || !pathExists(newBundle) || !pathExists(newRaw) || pathExists(cache) || !pathExists(profile) {
		t.Fatal("byte limits failed oldest-first pruning or removed configuration")
	}
}

func TestRetentionBytePressureKeepsUnappliedSuccess(t *testing.T) {
	root := t.TempDir()
	previous := registry["bundle_artifacts"]
	registry["bundle_artifacts"] = policy{maxAgeDays: 7, maxFiles: -1, maxBytes: 1}
	t.Cleanup(func() { registry["bundle_artifacts"] = previous })
	id, key := strings.Repeat("a", 64), strings.Repeat("b", 64)
	putFile(t, filepath.Join(root, "async_jobs", id+".json"), []byte(`{"jobId":"`+id+`","call_key":"`+key+`","stage":"CONSUMED"}`), 1000)
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), []byte(`{"jobId":"`+id+`","state":"SUCCEEDED"}`), 1000)
	raw := filepath.Join(root, "raw_tool_outputs", key+".json")
	bundle := filepath.Join(root, "bundle_artifacts", key+".json")
	putFile(t, raw, []byte(`{}`), 1000)
	putFile(t, bundle, []byte(`{"task_id":"task","raw_output_path":`+strconv.Quote(raw)+`}`), 1000)
	PruneState(root, 1000+601, false)
	if !pathExists(bundle) || !pathExists(raw) {
		t.Fatal("unapplied successful job artifacts were removed under byte pressure")
	}
}

func TestRetentionRawBytePressure(t *testing.T) {
	root := t.TempDir()
	previous := registry["raw_tool_outputs"]
	p := previous
	p.maxBytes = 1
	registry["raw_tool_outputs"] = p
	t.Cleanup(func() { registry["raw_tool_outputs"] = previous })
	id, key := strings.Repeat("a", 64), strings.Repeat("b", 64)
	putFile(t, filepath.Join(root, "async_jobs", id+".json"), []byte(`{"jobId":"`+id+`","call_key":"`+key+`","stage":"CONSUMED"}`), 1000)
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), []byte(`{"jobId":"`+id+`","state":"SUCCEEDED","applyState":"applied"}`), 1000)
	raw := filepath.Join(root, "raw_tool_outputs", key+".json")
	bundle := filepath.Join(root, "bundle_artifacts", key+".json")
	putFile(t, raw, []byte(`{}`), 1000)
	putFile(t, bundle, []byte(`{"task_id":"task","raw_output_path":`+strconv.Quote(raw)+`}`), 1000)
	PruneState(root, 1000+601, false)
	if pathExists(raw) || !pathExists(bundle) {
		t.Fatal("raw byte pressure did not retire just the eligible raw output")
	}
}

func TestRetentionArtifactByteLimitsKeepLive(t *testing.T) {
	for _, protection := range []string{"live", "unreadable"} {
		t.Run(protection, func(t *testing.T) {
			root := t.TempDir()
			for _, class := range []string{"bundle_artifacts", "projects"} {
				previous := registry[class]
				p := previous
				p.maxBytes = 1
				registry[class] = p
				t.Cleanup(func() { registry[class] = previous })
			}
			id, key, liveID := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
			putFile(t, filepath.Join(root, "async_jobs", id+".json"), []byte(`{"jobId":"`+id+`","call_key":"`+key+`","stage":"CONSUMED"}`), 1000)
			putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), []byte(`{"jobId":"`+id+`","state":"SUCCEEDED","applyState":"applied"}`), 1000)
			putFile(t, filepath.Join(root, "async_jobs", liveID+".json"), []byte(`{"jobId":"`+liveID+`","call_key":"`+key+`","project_key":"0123456789abcdef"}`), 1000)
			job := []byte(`{"jobId":"` + liveID + `","state":"RUNNING"}`)
			if protection == "unreadable" {
				job = []byte(`{`)
			}
			putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", liveID+".json"), job, 1000)
			bundle := filepath.Join(root, "bundle_artifacts", key+".json")
			raw := filepath.Join(root, "raw_tool_outputs", key+".json")
			putFile(t, bundle, []byte(`{"task_id":"task","raw_output_path":`+strconv.Quote(raw)+`}`), 1000)
			putFile(t, raw, []byte(`{}`), 1000)
			cache := filepath.Join(root, "projects", "0123456789abcdef", "code-map", "map.txt")
			putFile(t, cache, []byte("regenerable cache"), 1000)
			PruneState(root, 1000+15*86400, false)
			if !pathExists(bundle) || !pathExists(raw) || !pathExists(cache) {
				t.Fatal("live or ambiguous reference lost artifacts under age/byte pressure")
			}
		})
	}
}

func TestRetentionBlockedDeletionRetries(t *testing.T) {
	root := t.TempDir()
	id := strings.Repeat("a", 64)
	base := filepath.Join(root, "apply_validation", "0123456789abcdef", id)
	putFile(t, base+".json", []byte(`{"job_id":"`+id+`","status":"passed"}`), 1000)
	putFile(t, base+".log", []byte("output"), 1000)
	previous := removeRetainedFile
	t.Cleanup(func() { removeRetainedFile = previous })
	removeRetainedFile = func(string) error { return os.ErrPermission }
	PruneState(root, 1000+15*86400, false)
	if !pathExists(base+".log") || !pathExists(base+".json") {
		t.Fatal("blocked deletion lost retry evidence")
	}
	removeRetainedFile = previous
	PruneState(root, 1000+15*86400, false)
	if pathExists(base+".log") || pathExists(base+".json") {
		t.Fatal("blocked deletion not retried")
	}
}

func TestRetentionArtifactLinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	id := strings.Repeat("a", 64)
	putFile(t, filepath.Join(outside, id+".json"), []byte(`{"job_id":"`+id+`","status":"passed"}`), 1000)
	putFile(t, filepath.Join(outside, id+".log"), []byte("external"), 1000)
	if err := os.Symlink(outside, filepath.Join(root, "apply_validation")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	PruneState(root, 1000+15*86400, false)
	if !pathExists(filepath.Join(outside, id+".log")) {
		t.Fatal("followed artifact link")
	}
}

func TestDirectoryPoliciesKeepOwnerManagedAndDeleteOnlyCatalogCache(t *testing.T) {
	root := t.TempDir()
	putFile(t, filepath.Join(root, "preparations", "job", "old"), []byte("owned"), 1000)
	putFile(t, filepath.Join(root, "model-catalog", "catalog.json"), []byte("cache"), 1000)
	putFile(t, filepath.Join(root, "model-catalog", "valuable.json"), []byte("durable"), 1000)
	PruneState(root, 1000+31*86400, false)
	if _, err := os.Stat(filepath.Join(root, "preparations", "job", "old")); err != nil {
		t.Fatalf("owner-managed preparation changed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "model-catalog", "catalog.json")); !os.IsNotExist(err) {
		t.Fatalf("expired allowlisted cache remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "model-catalog", "valuable.json")); err != nil {
		t.Fatalf("non-allowlisted file was removed: %v", err)
	}
}

func TestCeilingWarningWritesHealthOncePerDailyStamp(t *testing.T) {
	root := t.TempDir()
	previous := stateRootMaxBytes
	stateRootMaxBytes = 0
	t.Cleanup(func() { stateRootMaxBytes = previous })
	const now = float64(2_000_000)
	checkRootCeiling(root, now)
	checkRootCeiling(root, now+60)
	stamp := filepath.Join(root, CeilingStamp)
	if _, err := os.Stat(stamp); err != nil {
		t.Fatalf("daily stamp missing: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "telemetry", "telemetry_health.json"))
	if err != nil {
		t.Fatalf("health warning missing: %v", err)
	}
	var health map[string]any
	if err = json.Unmarshal(data, &health); err != nil {
		t.Fatal(err)
	}
	if health["last_error_code"] != "RETENTION_LIMIT_BREACH" || health["lifetime_failure_count"] != float64(1) {
		t.Fatalf("warning = %#v", health)
	}
}

func TestRetirementDoesNotFollowPreparationSymlink(t *testing.T) {
	root := t.TempDir()
	id := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	generation := filepath.Join(root, "preparations", id, "revision-1")
	putFile(t, filepath.Join(generation, "state.json"), []byte(`{"state":"PREPARED"}`), 1000)
	external := t.TempDir()
	keep := filepath.Join(external, "keep.txt")
	putFile(t, keep, []byte("outside"), 1000)
	link := filepath.Join(generation, "external")
	if err := os.Symlink(external, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), []byte(`{"jobId":"`+id+`","state":"SUCCEEDED","applyState":"applied"}`), 1000)
	putFile(t, filepath.Join(root, "async_jobs", id+".json"), []byte(`{"stage":"CONSUMED"}`), 1000)
	RetirePreparations(root, 2000, false)
	if _, err := os.Stat(generation); !os.IsNotExist(err) {
		t.Fatalf("completed generation remains: %v", err)
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "outside" {
		t.Fatalf("outside target changed: data=%q err=%v", data, err)
	}
}

func TestPreparationRetiresCompletedAndOldOrphanButKeepsProtectedStates(t *testing.T) {
	root := t.TempDir()
	completed := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	preparing := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	orphanOld := "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	orphanYoung := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	completedPath := filepath.Join(root, "preparations", completed, "revision-1")
	preparingPath := filepath.Join(root, "preparations", preparing, "revision-1")
	orphanOldPath := filepath.Join(root, "preparations", orphanOld, "revision-1")
	orphanYoungPath := filepath.Join(root, "preparations", orphanYoung, "revision-1")
	for _, item := range []struct{ path, state string }{{completedPath, "PREPARED"}, {preparingPath, "PREPARING"}, {orphanOldPath, "PREPARED"}, {orphanYoungPath, "PREPARED"}} {
		putFile(t, filepath.Join(item.path, "state.json"), []byte(`{"state":"`+item.state+`"}`), 1000)
		if item.path == orphanOldPath {
			if err := os.Chtimes(item.path, unixTime(1000), unixTime(1000)); err != nil {
				t.Fatal(err)
			}
		}
	}
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", completed+".json"), []byte(`{"jobId":"`+completed+`","state":"SUCCEEDED","applyState":"applied"}`), 1000)
	putFile(t, filepath.Join(root, "async_jobs", completed+".json"), []byte(`{"stage":"CONSUMED"}`), 1000)
	RetirePreparations(root, 1000+maxPrepAge+1, false)
	for _, path := range []string{completedPath, orphanOldPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("eligible preparation remains %s: %v", path, err)
		}
	}
	for _, path := range []string{preparingPath, orphanYoungPath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("protected preparation was removed %s: %v", path, err)
		}
	}
}

func TestPreparationProtectionIsPerGeneration(t *testing.T) {
	root := t.TempDir()
	id := "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	old := filepath.Join(root, "preparations", id, "revision-1")
	protected := filepath.Join(root, "preparations", id, "revision-2")
	putFile(t, filepath.Join(old, "state.json"), []byte(`{"state":"PREPARED"}`), 1000)
	putFile(t, filepath.Join(protected, "state.json"), []byte(`{"state":"PREPARING"}`), 1000+maxPrepAge)
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), []byte(`{"jobId":"`+id+`","state":"SUCCEEDED","applyState":"applied"}`), 1000)
	putFile(t, filepath.Join(root, "async_jobs", id+".json"), []byte(`{"stage":"CONSUMED"}`), 1000)
	RetirePreparations(root, 1000+maxPrepAge+1, false)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("eligible generation remains: %v", err)
	}
	if _, err := os.Stat(protected); err != nil {
		t.Fatalf("protected generation removed: %v", err)
	}
}

func TestPreparationKeepsRecentConflictAndRetiresOldTerminalConflict(t *testing.T) {
	root := t.TempDir()
	recent := "1111111111111111111111111111111111111111111111111111111111111111"
	old := "2222222222222222222222222222222222222222222222222222222222222222"
	recentPath := filepath.Join(root, "preparations", recent, "revision-1")
	oldPath := filepath.Join(root, "preparations", old, "revision-1")
	putFile(t, filepath.Join(recentPath, "state.json"), []byte(`{"state":"CONFLICT"}`), 2000)
	putFile(t, filepath.Join(oldPath, "state.json"), []byte(`{"state":"CONFLICT"}`), 1000)
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", recent+".json"), []byte(`{"jobId":"`+recent+`","state":"SUCCEEDED","finishedAt":2000}`), 2000)
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", old+".json"), []byte(`{"jobId":"`+old+`","state":"SUCCEEDED","finishedAt":1000}`), 1000)
	RetirePreparations(root, 1000+maxPrepAge+1, false)
	if _, err := os.Stat(recentPath); err != nil {
		t.Fatalf("recent conflict was removed: %v", err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old terminal conflict remains: %v", err)
	}
}

func TestPreparationByteWalkOnlyRunsWhenRequested(t *testing.T) {
	root := t.TempDir()
	id := "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	path := filepath.Join(root, "preparations", id, "revision-1")
	putFile(t, filepath.Join(path, "state.json"), []byte(`{"state":"PREPARING"}`), 1000)
	previous := maxPrepBytes
	maxPrepBytes = 0
	t.Cleanup(func() { maxPrepBytes = previous })
	RetirePreparations(root, 2000, false)
	if _, err := os.Stat(filepath.Join(root, "telemetry", "telemetry_health.json")); !os.IsNotExist(err) {
		t.Fatalf("byte warning emitted without byte check: %v", err)
	}
	RetirePreparations(root, 2000, true)
	data, err := os.ReadFile(filepath.Join(root, "telemetry", "telemetry_health.json"))
	if err != nil {
		t.Fatalf("byte check did not warn: %v", err)
	}
	var health map[string]any
	if err = json.Unmarshal(data, &health); err != nil {
		t.Fatal(err)
	}
	if health["last_error_code"] != "RETENTION_LIMIT_BREACH" {
		t.Fatalf("unexpected byte warning: %#v", health)
	}
}

func TestPreparationRetiresTimedOutUnappliedJob(t *testing.T) {
	root := t.TempDir()
	id := "3333333333333333333333333333333333333333333333333333333333333333"
	path := filepath.Join(root, "preparations", id, "revision-1")
	putFile(t, filepath.Join(path, "state.json"), []byte(`{"state":"PREPARED"}`), 1000)
	putFile(t, filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), []byte(`{"jobId":"`+id+`","state":"TIMED_OUT","applyState":"unapplied","finishedAt":1000}`), 1000)
	putFile(t, filepath.Join(root, "async_jobs", id+".json"), []byte(`{"stage":"CONSUMED"}`), 1000)
	RetirePreparations(root, 1000+maxPrepAge+86400, false)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("TIMED_OUT unapplied preparation remains: %v", err)
	}
}

func TestTaskRetryEvidenceSurvivesRetention(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "task_retries", "attempt.json")
	putFile(t, path, []byte(`{"failure":{"category":"failed_abandonment"}}`), 1000)
	PruneState(root, 1000+365*86400, false)
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "failed_abandonment") {
		t.Fatalf("sticky retry evidence was pruned: data=%q err=%v", data, err)
	}
}

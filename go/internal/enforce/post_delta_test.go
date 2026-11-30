package enforce

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"purser-hook/internal/testutil"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"purser-hook/internal/ledger"
)

func TestAssemblePostDeltaPythonFixture(t *testing.T) {
	path := filepath.Join("..", "..", "..", ".claude", "hooks", "orchestrator", "tests", "fixtures", "go_policy", "post_delta.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Case              map[string]any `json:"case"`
			Baseline          map[string]any `json:"baseline"`
			Snapshot          string         `json:"snapshot"`
			Expected          map[string]any `json:"expected"`
			PostToolUseResult map[string]any `json:"post_tool_use_result"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, test := range fixture.Cases {
		name, _ := test.Case["name"].(string)
		t.Run(name, func(t *testing.T) {
			root := postDeltaRepo(t)
			changes, _ := test.Case["changes"].([]any)
			for _, raw := range changes {
				change, _ := raw.(map[string]any)
				name, _ := change["path"].(string)
				content, _ := change["content"].(string)
				file := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			pending := map[string]any{"phase": test.Case["phase"], "scope": test.Case["scope"], "baseline": test.Baseline, "lease_owner": test.Case["lease_owner"]}
			if test.Case["worktree"] == true {
				pending["worktree_path"], pending["worktree_snapshot"] = root, test.Snapshot
			}
			protected, _ := test.Case["protected_paths"].([]any)
			protectedPaths := make([]string, 0, len(protected))
			for _, item := range protected {
				if path, ok := item.(string); ok {
					protectedPaths = append(protectedPaths, path)
				}
			}
			owners := []map[string]any{}
			if raw, ok := test.Case["owners"].([]any); ok {
				for _, owner := range raw {
					if typed, valid := owner.(map[string]any); valid {
						owners = append(owners, typed)
					}
				}
			}
			bundle := baseBundle("")
			got, assembleErr := assemblePostDelta(root, pending, bundle, protectedPaths, owners)
			if test.Case["filter_failure"] == true {
				// The fixture records Python's internal PostToolUse fallback. Check
				// the checked Git boundary separately because the failure is injected
				// after Python has computed the worktree delta.
				if assembleErr != nil {
					t.Fatal(assembleErr)
				}
				findings, _ := test.PostToolUseResult["findings"].([]any)
				if len(findings) != 1 {
					t.Fatalf("Python PostToolUse failure result lacks findings: %#v", test.PostToolUseResult)
				}
				finding, ok := findings[0].(map[string]any)
				if !ok || finding["code"] != "INTERNAL_POST_ERROR" || finding["message"] == "" {
					t.Fatalf("Python PostToolUse failure result mismatch: %#v", findings)
				}
				bad := filepath.Join(root, ".git")
				if err := os.RemoveAll(bad); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(bad, []byte("invalid"), 0600); err != nil {
					t.Fatal(err)
				}
				_, checkedErr := ledgerFilterFailure(root)
				if checkedErr == nil {
					t.Fatal("checked filter must return Git failure")
				}
				return
			}
			if assembleErr != nil {
				t.Fatal(assembleErr)
			}
			if name == "worktree_job_delta" {
				if got["baseline_tree"] != test.Snapshot || got["baseline_head"] != nil {
					t.Errorf("worktree baseline bundle fields = baseline_tree:%v baseline_head:%v", got["baseline_tree"], got["baseline_head"])
				}
				delta, _ := got["delta"].(map[string]any)
				if delta["baseline_head"] != test.Snapshot {
					t.Errorf("internal delta baseline_head = %v, want snapshot %s", delta["baseline_head"], test.Snapshot)
				}
			}
			for field, want := range test.Expected {
				gotJSON, _ := json.Marshal(got[field])
				wantJSON, _ := json.Marshal(want)
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("%s mismatch\n got: %s\nwant: %s", field, gotJSON, wantJSON)
				}
			}
		})
	}
}

func TestAssemblePostDeltaKeepsRevisionWhenBaselineIsIncomplete(t *testing.T) {
	root := postDeltaRepo(t)
	cmd := testutil.Hide(exec.Command("git", "-C", root, "rev-parse", "HEAD^{tree}"))
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	snapshot := strings.TrimSpace(string(out))
	if err := os.WriteFile(filepath.Join(root, "scope", "file.txt"), []byte("worker change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pending := map[string]any{
		"phase": "implementation", "scope": []string{"scope"},
		"baseline":      map[string]any{"status": "UNKNOWN", "code": "MANIFEST_BUDGET_EXCEEDED"},
		"worktree_path": root, "worktree_snapshot": snapshot,
	}
	bundle := baseBundle("")
	if _, err := assemblePostDelta(root, pending, bundle, nil, nil); err != nil {
		t.Fatal(err)
	}
	digest, ok := bundle["changed_paths_sha256"].(string)
	if !ok || len(digest) != 64 {
		t.Fatalf("incomplete baseline lost readable worktree revision: %#v", bundle["changed_paths_sha256"])
	}
	compact, _, err := compactBundle(bundle, 1)
	if err != nil {
		t.Fatal(err)
	}
	if compact["changed_paths_sha256"] != digest {
		t.Fatalf("compact incomplete packet lost revision: %#v", compact["changed_paths_sha256"])
	}
}

func TestAssemblePostDeltaReportsMainCheckoutChangesDuringWorktreeJob(t *testing.T) {
	repo := postDeltaRepo(t)
	worktree := filepath.Join(t.TempDir(), "worktree")
	git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
	mainBaseline := CaptureMainCheckoutBaseline(repo, nil)
	worktreeBaseline := postScopeBaseline(t, worktree, []string{"scope"})
	snapshotOut, err := testutil.Hide(exec.Command("git", "-C", worktree, "rev-parse", "HEAD^{tree}")).Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "outside", "file.txt"), []byte("caller edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pending := map[string]any{
		"phase": "implementation", "scope": []string{"scope"}, "baseline": worktreeBaseline, "lease_owner": "fixture-owner",
		"worktree_path": worktree, "worktree_snapshot": strings.TrimSpace(string(snapshotOut)),
		"main_checkout_baseline": mainBaseline,
	}
	bundle := baseBundle("")
	if _, err := assemblePostDelta(repo, pending, bundle, nil, nil); err != nil {
		t.Fatal(err)
	}
	if bundle["force_full_review"] != true {
		t.Fatalf("main checkout change did not force FULL review: %#v", bundle)
	}
	findings, _ := bundle["findings"].([]any)
	if len(findings) != 1 {
		t.Fatalf("unexpected findings: %#v", findings)
	}
	finding := findings[0].(map[string]any)
	if finding["code"] != "MAIN_CHECKOUT_CHANGED_DURING_WORKTREE_JOB" || finding["message"] != "Main checkout changed during this worktree job: outside/file.txt. The worker may have written outside its worktree, or someone else edited these files." || finding["path_count"] != 1 || finding["truncated"] != false {
		t.Fatalf("main checkout finding = %#v", finding)
	}
	if got := finding["paths"].([]string); len(got) != 1 || got[0] != "outside/file.txt" {
		t.Fatalf("reported paths = %#v", got)
	}
}

func TestRefreshMainCheckoutBaselineAfterApply(t *testing.T) {
	for _, workerWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("worker_write_%t", workerWrite), func(t *testing.T) {
			repo := postDeltaRepo(t)
			baseline := CaptureMainCheckoutBaseline(repo, nil)
			applied := "scope/file.txt"
			if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(applied)), []byte("host applied change\n"), 0600); err != nil {
				t.Fatal(err)
			}
			// A separate outside write must survive the targeted refresh.
			if err := os.WriteFile(filepath.Join(repo, "outside", "file.txt"), []byte("outside write\n"), 0600); err != nil {
				t.Fatal(err)
			}
			path := applied
			if runtime.GOOS == "windows" {
				path = strings.ToUpper(strings.ReplaceAll(path, "/", `\`))
			}
			refreshed := RefreshMainCheckoutBaseline(repo, baseline, []string{path})
			if refreshed == nil {
				t.Fatal("refresh failed")
			}
			want := []string{"outside/file.txt"}
			if workerWrite {
				if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(applied)), []byte("later worker write with different size\n"), 0600); err != nil {
					t.Fatal(err)
				}
				want = append(want, applied)
			}
			bundle := baseBundle("")
			inspectMainCheckout(repo, refreshed, nil, map[string]any{}, bundle)
			findings := bundle["findings"].([]any)
			if len(findings) != 1 || findings[0].(map[string]any)["code"] != "MAIN_CHECKOUT_CHANGED_DURING_WORKTREE_JOB" || !reflect.DeepEqual(findings[0].(map[string]any)["paths"], want) {
				t.Fatalf("findings = %#v, want changed paths %v", findings, want)
			}
		})
	}
	t.Run("windows_previous_key_spelling", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("case-insensitive matching is Windows-only")
		}
		repo := postDeltaRepo(t)
		path := "scope/file.txt"
		previousKey := strings.ToUpper(path)
		baseline := CaptureMainCheckoutBaseline(repo, []map[string]string{{"path": previousKey, "state": " M"}})
		if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(path)), []byte("host applied change\n"), 0600); err != nil {
			t.Fatal(err)
		}
		refreshed := RefreshMainCheckoutBaseline(repo, baseline, []string{path})
		if refreshed == nil {
			t.Fatal("refresh failed")
		}
		statuses, ok := postStatusEntries(refreshed["status_entries"])
		if !ok || len(statuses) != 1 || statuses[previousKey] != " M" {
			t.Fatalf("current status not preserved under previous key: %#v", statuses)
		}
		fingerprint, err := mainCheckoutFingerprint(repo, path)
		fingerprints := refreshed["fingerprints"].(map[string]any)
		if err != nil || len(fingerprints) != 1 || fingerprints[previousKey] != fingerprint {
			t.Fatalf("fingerprint not refreshed under previous key: %#v, %v", fingerprints, err)
		}
	})
}

func TestRefreshMainCheckoutBaselineFailureKeepsEvidence(t *testing.T) {
	repo := postDeltaRepo(t)
	baseline := CaptureMainCheckoutBaseline(repo, nil)
	before, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if got := RefreshMainCheckoutBaseline(repo, baseline, []string{"scope/file.txt", "../outside.txt"}); got != nil {
		t.Fatalf("invalid fingerprint path produced replacement: %#v", got)
	}
	after, err := json.Marshal(baseline)
	if err != nil || string(after) != string(before) {
		t.Fatalf("failed refresh mutated baseline: %s, %v", after, err)
	}
}

func TestAssemblePostDeltaOffersScopedMainCheckoutRecoveryWhenWorktreeIsEmpty(t *testing.T) {
	repo := postDeltaRepo(t)
	worktree := filepath.Join(t.TempDir(), "worktree")
	git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
	mainBaseline := CaptureMainCheckoutBaseline(repo, nil)
	worktreeBaseline := postScopeBaseline(t, worktree, []string{"scope"})
	// Legacy records without base-commit evidence still offer manual recovery.
	delete(worktreeBaseline, "head")
	snapshotOut, err := testutil.Hide(exec.Command("git", "-C", worktree, "rev-parse", "HEAD^{tree}")).Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "scope", "file.txt"), []byte("worker wrote main checkout\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pending := map[string]any{
		"phase": "implementation", "scope": []string{"scope"}, "baseline": worktreeBaseline, "lease_owner": "fixture-owner",
		"worktree_path": worktree, "worktree_snapshot": strings.TrimSpace(string(snapshotOut)),
		"main_checkout_baseline": mainBaseline,
	}
	bundle := baseBundle("")
	if _, err := assemblePostDelta(repo, pending, bundle, nil, nil); err != nil {
		t.Fatal(err)
	}
	findings := bundle["findings"].([]any)
	if len(findings) != 1 {
		t.Fatalf("findings = %#v", findings)
	}
	message := findings[0].(map[string]any)["message"].(string)
	if !strings.Contains(message, "within the job scope") || !strings.Contains(message, "Claude may adopt them after review") {
		t.Fatalf("recovery guidance missing from finding: %q", message)
	}
}

func TestAssemblePostDeltaLeavesBundleCleanWhenMainCheckoutUnchanged(t *testing.T) {
	repo := postDeltaRepo(t)
	worktree := filepath.Join(t.TempDir(), "worktree")
	git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "outside", "file.txt"), []byte("preexisting dirty content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mainBaseline := CaptureMainCheckoutBaseline(repo, nil)
	// Committing existing content must not be treated as a checkout write.
	git(t, repo, "add", "outside/file.txt")
	git(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "main advances")
	worktreeBaseline := postScopeBaseline(t, worktree, []string{"scope"})
	snapshotOut, err := testutil.Hide(exec.Command("git", "-C", worktree, "rev-parse", "HEAD^{tree}")).Output()
	if err != nil {
		t.Fatal(err)
	}
	pending := map[string]any{
		"phase": "implementation", "scope": []string{"scope"}, "baseline": worktreeBaseline, "lease_owner": "fixture-owner",
		"worktree_path": worktree, "worktree_snapshot": strings.TrimSpace(string(snapshotOut)),
		"main_checkout_baseline": mainBaseline,
	}
	bundle := baseBundle("")
	if _, err := assemblePostDelta(repo, pending, bundle, nil, nil); err != nil {
		t.Fatal(err)
	}
	if bundle["force_full_review"] != false {
		t.Fatalf("unchanged checkout forced FULL review: %#v", bundle)
	}
	findings, _ := bundle["findings"].([]any)
	for _, raw := range findings {
		if raw.(map[string]any)["code"] == "MAIN_CHECKOUT_CHANGED_DURING_WORKTREE_JOB" || raw.(map[string]any)["code"] == "MAIN_CHECKOUT_STATUS_UNKNOWN" {
			t.Fatalf("clean main checkout added a finding: %#v", findings)
		}
	}
	if _, exists := bundle["main_checkout_changes"]; exists {
		t.Fatalf("clean main checkout added a change field: %#v", bundle)
	}
}

func TestAssemblePostDeltaReportsAlreadyDirtyMainCheckoutFile(t *testing.T) {
	repo := postDeltaRepo(t)
	worktree := filepath.Join(t.TempDir(), "worktree")
	git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
	file := filepath.Join(repo, "outside", "file.txt")
	if err := os.WriteFile(file, []byte("already dirty\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, pending := BuildPendingCall(PendingCallInput{
		Repository: &repo, Worktree: true, Phase: "implementation", Scope: []string{"scope"}, ManifestBudgetSeconds: 1,
	})
	// Exercise the persisted baseline representation used by post enforcement.
	encoded, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &pending); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ledger.CheckoutSnapshot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	pending["worktree_path"], pending["worktree_snapshot"], pending["lease_owner"] = worktree, snapshot, "fixture-owner"
	if err := os.WriteFile(file, []byte("already dirty, changed during the job\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bundle := baseBundle("")
	if _, err := assemblePostDelta(repo, pending, bundle, nil, nil); err != nil {
		t.Fatal(err)
	}
	findings := bundle["findings"].([]any)
	if bundle["force_full_review"] != true || len(findings) != 1 {
		t.Fatalf("dirty file change did not produce a FULL-review finding: %#v", bundle)
	}
	finding := findings[0].(map[string]any)
	paths, _ := finding["paths"].([]string)
	if finding["code"] != "MAIN_CHECKOUT_CHANGED_DURING_WORKTREE_JOB" || len(paths) != 1 || paths[0] != "outside/file.txt" {
		t.Fatalf("dirty file finding = %#v", finding)
	}
}

func TestAssemblePostDeltaTruncatedMainCheckoutBaselineIsUnknown(t *testing.T) {
	repo := postDeltaRepo(t)
	worktree := filepath.Join(t.TempDir(), "worktree")
	git(t, repo, "worktree", "add", "--detach", worktree, "HEAD")
	for i := 0; i <= mainCheckoutPathCap; i++ {
		if err := os.WriteFile(filepath.Join(repo, fmt.Sprintf("dirty-%03d.txt", i)), []byte("untracked\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, pending := BuildPendingCall(PendingCallInput{
		Repository: &repo, Worktree: true, Phase: "implementation", Scope: []string{"scope"}, ManifestBudgetSeconds: 1,
	})
	baseline := pending["main_checkout_baseline"].(map[string]any)
	if baseline["truncated"] != true || len(baseline["fingerprints"].(map[string]any)) != mainCheckoutPathCap || len(baseline["status_entries"].([]map[string]string)) != mainCheckoutPathCap {
		t.Fatalf("main checkout baseline was not bounded: %#v", baseline)
	}
	if err := os.WriteFile(filepath.Join(repo, fmt.Sprintf("dirty-%03d.txt", mainCheckoutPathCap)), []byte("unrecorded change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ledger.CheckoutSnapshot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	pending["worktree_path"], pending["worktree_snapshot"], pending["lease_owner"] = worktree, snapshot, "fixture-owner"
	bundle := baseBundle("")
	if _, err := assemblePostDelta(repo, pending, bundle, nil, nil); err != nil {
		t.Fatal(err)
	}
	findings := bundle["findings"].([]any)
	if bundle["force_full_review"] != true || len(findings) != 1 {
		t.Fatalf("truncated baseline did not force UNKNOWN/FULL review: %#v", bundle)
	}
	finding := findings[0].(map[string]any)
	if finding["code"] != "MAIN_CHECKOUT_STATUS_UNKNOWN" || finding["truncated"] != true {
		t.Fatalf("truncated baseline finding = %#v", finding)
	}
}

func TestOutOfScopeDirGlobAllowsNestedFiles(t *testing.T) {
	root := postDeltaRepo(t)
	scope := []string{"System/Second Brain/Migration/**"}
	baseline := postScopeBaseline(t, root, scope)
	path := filepath.Join(root, "System", "Second Brain", "Migration", "Skills", "brain-setup", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result := ledger.DetectOutOfScopeModifications(root, baseline, scope)
	if result["status"] != "OK" {
		t.Fatalf("out-of-scope inspection failed: %#v", result)
	}
	if got := anyStringList(result["paths"]); len(got) != 0 {
		t.Fatalf("in-scope nested path reported outside scope: %v", got)
	}
}

func TestOutOfScopeDirGlobStillFlagsOutsideFiles(t *testing.T) {
	root := postDeltaRepo(t)
	scope := []string{"System/Second Brain/Migration/**"}
	baseline := postScopeBaseline(t, root, scope)
	path := filepath.Join(root, "System", "Second Brain", "Other", "file.md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result := ledger.DetectOutOfScopeModifications(root, baseline, scope)
	if result["status"] != "OK" {
		t.Fatalf("out-of-scope inspection failed: %#v", result)
	}
	if got := anyStringList(result["paths"]); len(got) != 1 || got[0] != "System/Second Brain/Other/file.md" {
		t.Fatalf("outside path result = %v", got)
	}
}

func TestOutOfScopeDirGlobNormalizesSeparatorsAndWhitespace(t *testing.T) {
	root := postDeltaRepo(t)
	scope := []string{" System\\Second Brain\\Migration\\ "}
	baseline := postScopeBaseline(t, root, scope)
	path := filepath.Join(root, "System", "Second Brain", "Migration", "Skills", "brain-setup", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result := ledger.DetectOutOfScopeModifications(root, baseline, scope)
	if result["status"] != "OK" {
		t.Fatalf("out-of-scope inspection failed: %#v", result)
	}
	if got := anyStringList(result["paths"]); len(got) != 0 {
		t.Fatalf("space or separator in-scope path reported outside scope: %v", got)
	}
}

func TestCompactBundleMandatoryFallbackKeepsChangedPathPreview(t *testing.T) {
	paths := []any{}
	for i := 0; i < 29; i++ {
		paths = append(paths, fmt.Sprintf("System/Second Brain/Migration/file-%02d.md", i))
	}
	bundle := map[string]any{
		"task_id": "task-overflow", "changed_paths": paths,
		"findings": []any{}, "implementer_report": "",
		"large_optional": strings.Repeat("x", 256),
	}
	compact, _, err := compactBundle(bundle, 1)
	if err != nil {
		t.Fatal(err)
	}
	preview, _ := compact["changed_paths"].([]any)
	if compact["changed_path_count"] != 29 || len(preview) == 0 || len(preview) > 10 {
		t.Fatalf("mandatory fallback lost changed path preview: count=%v paths=%v", compact["changed_path_count"], preview)
	}
}

func postDeltaRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	cmd := testutil.Hide(exec.Command("git", "init", "-q", root))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	for name, content := range map[string]string{"scope/file.txt": "base\n", "outside/file.txt": "base\n", "secrets/key.txt": "base\n"} {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(t, root, "add", "--all")
	commit := testutil.Hide(exec.Command("git", "-C", root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture"))
	commit.Env = append(os.Environ(), "GIT_AUTHOR_DATE=2000-01-01T00:00:00+00:00", "GIT_COMMITTER_DATE=2000-01-01T00:00:00+00:00")
	if out, err := commit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v: %s", err, out)
	}
	return root
}

func postScopeBaseline(t *testing.T, root string, scope []string) map[string]any {
	t.Helper()
	data, err := json.Marshal(ledger.CaptureBaseline(root, scope, 1))
	if err != nil {
		t.Fatal(err)
	}
	var baseline map[string]any
	if err := json.Unmarshal(data, &baseline); err != nil {
		t.Fatal(err)
	}
	return baseline
}

func ledgerFilterFailure(root string) (map[string]any, error) {
	return ledger.FilterJobDeltaChecked(root, map[string]any{"status": "OK", "changed_paths": []string{"scope/file.txt"}})
}

package ledger

import (
	"maps"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// DetectOutOfScopeModifications mirrors Python ledger.detect_out_of_scope_modifications.
func DetectOutOfScopeModifications(repoRoot string, baseline map[string]any, scope []string) map[string]any {
	if len(scope) == 0 {
		return map[string]any{"status": "OK", "code": "NO_SCOPE_DECLARED", "paths": []string{}}
	}
	if baseline != nil {
		if _, exists := baseline["tracked_snapshots"]; !exists {
			baseline = maps.Clone(baseline)
			baseline["tracked_snapshots"] = map[string]any{}
		}
	}
	if baseline == nil || !baselineValid(baseline) {
		return map[string]any{"status": "UNKNOWN", "code": "BASELINE_INVALID", "message": "A valid baseline was not provided for out-of-scope inspection.", "paths": []string{}}
	}
	normalized, err := normalizeScope(scope)
	if err != nil {
		if failure, ok := err.(*inspectionError); ok {
			return outOfScopeUnknown(failure.Code, failure.Message)
		}
		return outOfScopeUnknown("SCOPE_NORMALIZATION_FAILED", err.Error())
	}
	if len(normalized) == 0 {
		return map[string]any{"status": "OK", "code": "NO_SCOPE_DECLARED", "paths": []string{}}
	}
	root, err := filepath.Abs(repoRoot)
	if err != nil {
		return outOfScopeFailure(err)
	}
	statuses, err := statusEntries(root, 10*time.Second)
	if err != nil {
		return outOfScopeFailure(err)
	}
	baselineStatuses, ok := mapsList(baseline["status_entries"])
	if !ok {
		return outOfScopeUnknown("OUT_OF_SCOPE_INSPECTION_FAILED", "baseline status entries were malformed")
	}
	preexisting := make(map[string]bool, len(baselineStatuses))
	for _, entry := range baselineStatuses {
		path, pathOK := entry["path"].(string)
		if !pathOK {
			return outOfScopeUnknown("OUT_OF_SCOPE_INSPECTION_FAILED", "baseline status entries were malformed")
		}
		state, _ := entry["state"].(string)
		preexisting[outOfScopePathKey(path)+"\x00"+state] = true
	}
	baselineSnapshots, _ := baseline["tracked_snapshots"].(map[string]any)
	outside := make(map[string]bool)
	for _, entry := range statuses {
		path, state := entry["path"], entry["state"]
		paths := []string{path}
		if original := entry["original_path"]; original != "" {
			paths = append(paths, original)
		}
		unchangedStatus := preexisting[outOfScopePathKey(path)+"\x00"+state]
		for _, candidate := range paths {
			if unchangedStatus {
				baselineSnapshot, ok := outOfScopeSnapshot(baselineSnapshots, candidate)
				if !ok {
					continue
				}
				currentSnapshot, err := filesystemFingerprint(filepath.Join(root, filepath.FromSlash(candidate)))
				if err != nil {
					return outOfScopeFailure(err)
				}
				if sameJSON(baselineSnapshot, currentSnapshot) {
					continue
				}
			}
			if !pathInScope(candidate, normalized) {
				outside[candidate] = true
			}
		}
	}
	baselineHead := baseline["head"].(string)
	if baselineHead != "" {
		raw, err := runGit(root, []string{"rev-parse", "--verify", "HEAD"}, 10*time.Second, "reading current HEAD", nil, nil)
		if err != nil {
			return outOfScopeFailure(err)
		}
		currentHead := strings.TrimSpace(decodeGitPath(raw))
		if currentHead != baselineHead {
			paths, _, err := deltaDiff(root, []string{baselineHead, currentHead}, "committed out-of-scope check")
			if err != nil {
				return outOfScopeFailure(err)
			}
			for path := range paths {
				if !pathInScope(path, normalized) {
					outside[path] = true
				}
			}
		}
	}
	return map[string]any{"status": "OK", "code": "OUT_OF_SCOPE_CHECK_COMPLETED", "paths": sortedKeys(outside)}
}

func outOfScopePathKey(path string) string {
	path = strings.ReplaceAll(path, `\`, "/")
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

func outOfScopeSnapshot(snapshots map[string]any, path string) (any, bool) {
	for candidate, value := range snapshots {
		if outOfScopePathKey(candidate) != outOfScopePathKey(path) {
			continue
		}
		snapshot, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		fingerprint, ok := snapshot["worktree"]
		return fingerprint, ok
	}
	return nil, false
}

func pathInScope(path string, scope []string) bool {
	path = strings.ReplaceAll(path, `\`, "/")
	for _, item := range scope {
		item = strings.ReplaceAll(item, `\`, "/")
		candidate := path
		if runtime.GOOS == "windows" {
			candidate, item = strings.ToLower(candidate), strings.ToLower(item)
		}
		if item == "." || candidate == item || strings.HasPrefix(candidate, strings.TrimRight(item, "/")+"/") {
			return true
		}
		if strings.HasSuffix(item, "/**") {
			directory := strings.TrimSuffix(item, "/**")
			if candidate == directory || strings.HasPrefix(candidate, directory+"/") {
				return true
			}
		}
		if item == "**" {
			return true
		}
	}
	return false
}

func outOfScopeUnknown(code, message string) map[string]any {
	return map[string]any{"status": "UNKNOWN", "code": code, "message": message, "paths": []string{}}
}

func outOfScopeFailure(err error) map[string]any {
	if failure, ok := err.(*inspectionError); ok {
		return outOfScopeUnknown(failure.Code, failure.Message)
	}
	return outOfScopeUnknown("OUT_OF_SCOPE_INSPECTION_FAILED", err.Error())
}

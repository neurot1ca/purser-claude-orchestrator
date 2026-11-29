package enforce

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"purser-hook/internal/lease"
)

func TestAsyncRecoveryIndexWithoutIDs(t *testing.T) {
	root := t.TempDir()
	event := map[string]any{"session_id": "no-ids-session", "tool_use_id": "no-ids-call"}
	key, err := callKey(event)
	if err != nil {
		t.Fatal(err)
	}
	index := map[string]any{"stage": "FINALIZING"}
	pending := map[string]any{"task_id": "no-ids-task"}
	indexPath := filepath.Join(root, "async_jobs", key+".json")
	raw := filepath.Join(root, "raw_tool_outputs", key+".json")
	if err := atomicWrite(raw, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	bundle := baseBundle("")
	bundle["task_id"], bundle["raw_output_path"] = pending["task_id"], raw
	for path, value := range map[string]map[string]any{
		indexPath: index,
		filepath.Join(root, "bundle_artifacts", key+".json"): bundle,
	} {
		encoded, err := canonicalJSON(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := atomicWrite(path, encoded); err != nil {
			t.Fatal(err)
		}
	}
	response, handled, err := recoverAsyncFinalizing(root, event, index, pending, 8000, 1200)
	if err != nil || !handled || response == nil {
		t.Fatalf("recovery response=%#v handled=%v err=%v", response, handled, err)
	}
	persisted, err := readAsyncObject(indexPath)
	if err != nil || persisted["stage"] != "CONSUMED" || persisted["lease_released"] != true || !reflect.DeepEqual(persisted["response"], response) {
		t.Fatalf("event-key index=%#v err=%v", persisted, err)
	}
	if _, handled, err := recoverAsyncFinalizing(root, event, persisted, pending, 8000, 1200); err != nil || !handled {
		t.Fatalf("consumed replay handled=%v err=%v", handled, err)
	}
	if _, err := os.Stat(filepath.Join(root, "async_jobs", ".json")); !os.IsNotExist(err) {
		t.Fatalf("unexpected empty-key index: %v", err)
	}
}

func TestAsyncFinalizingRecoveryRetriesLeaseRelease(t *testing.T) {
	for _, name := range []string{"publication_failure", "after_publication", "lease_release_failure", "release_marker_failure"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			event := map[string]any{"session_id": "retry-session", "tool_use_id": "retry-call"}
			key, err := callKey(event)
			if err != nil {
				t.Fatal(err)
			}
			task, project, owner := "retry-task", "retry-project", "retry-owner"
			pending := map[string]any{"task_id": task, "project_key": project, "lease_owner": owner}
			index := map[string]any{"call_key": key, "jobId": key, "project_key": project, "stage": "FINALIZING", "review_refresh_required": false}
			artifact := filepath.Join(root, "bundle_artifacts", key+".json")
			raw := filepath.Join(root, "raw_tool_outputs", key+".json")
			if err := os.MkdirAll(filepath.Dir(artifact), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(raw), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(raw, []byte(`{}`), 0600); err != nil {
				t.Fatal(err)
			}
			bundle := baseBundle("")
			bundle["task_id"], bundle["raw_output_path"] = task, raw
			if runtime.GOOS == "windows" {
				bundle["raw_output_path"] = strings.ToUpper(raw)
			}
			encoded, err := canonicalJSON(bundle)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(artifact, encoded, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "async_jobs"), 0700); err != nil {
				t.Fatal(err)
			}
			indexPath := filepath.Join(root, "async_jobs", key+".json")
			if err := writeAsyncObject(indexPath, index); err != nil {
				t.Fatal(err)
			}
			pendingPath, err := pendingPath(root, event)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(pendingPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := writeAsyncObject(pendingPath, pending); err != nil {
				t.Fatal(err)
			}
			projectRoot := filepath.Join(root, "projects", project)
			if acquired := lease.New(projectRoot).Acquire(owner, task, []string{"src"}, lease.AcquireOptions{}, float64(time.Now().Unix())); acquired.Status != "OK" {
				t.Fatalf("seed lease: %#v", acquired)
			}
			leasePath := filepath.Join(projectRoot, "scope_leases.json")
			leaseData, err := os.ReadFile(leasePath)
			if err != nil {
				t.Fatal(err)
			}
			originalWrite := writeAsyncRecoveryIndex
			t.Cleanup(func() { writeAsyncRecoveryIndex = originalWrite })
			writes := 0
			writeAsyncRecoveryIndex = func(path string, data []byte) error {
				writes++
				if name == "publication_failure" && writes == 1 || name == "release_marker_failure" && writes == 2 {
					return os.ErrPermission
				}
				if err := originalWrite(path, data); err != nil {
					return err
				}
				if name == "after_publication" && writes == 1 {
					// Simulate interruption immediately after the first durable write.
					return os.ErrClosed
				}
				return nil
			}
			if name == "lease_release_failure" {
				if err := os.WriteFile(leasePath, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, handled, err := recoverAsyncFinalizing(root, event, index, pending, 8000, 1200); err == nil || handled {
				t.Fatalf("injected failure handled=%v err=%v", handled, err)
			}
			persisted, err := readAsyncObject(indexPath)
			if err != nil {
				t.Fatal(err)
			}
			wantStage := "CONSUMED"
			if name == "publication_failure" {
				wantStage = "FINALIZING"
			}
			if persisted["stage"] != wantStage || persisted["lease_released"] == true {
				t.Fatalf("failure checkpoint=%#v", persisted)
			}
			if wantStage == "CONSUMED" && persisted["lease_released"] != false {
				t.Fatalf("release not explicitly pending: %#v", persisted)
			}
			if name == "publication_failure" || name == "after_publication" {
				if index["stage"] != "FINALIZING" || index["review_refresh_required"] != false {
					t.Fatalf("failed publication changed in-memory index: %#v", index)
				}
			} else if !reflect.DeepEqual(index, persisted) {
				t.Fatalf("in-memory checkpoint=%#v differs from persisted=%#v", index, persisted)
			}
			if _, err := os.Stat(pendingPath); err != nil {
				t.Fatalf("failure lost pending state: %v", err)
			}
			if name == "lease_release_failure" {
				if err := os.WriteFile(leasePath, leaseData, 0600); err != nil {
					t.Fatal(err)
				}
			}
			storedLease, err := readAsyncObject(leasePath)
			wantLease := "ACTIVE"
			if name == "release_marker_failure" {
				wantLease = "RELEASED"
			}
			if err != nil || mapValue(mapValue(storedLease["owners"])[owner])["state"] != wantLease {
				t.Fatalf("lease state after failure=%#v err=%v; want %s", storedLease, err, wantLease)
			}
			writeAsyncRecoveryIndex = originalWrite
			index = persisted
			pending, err = readAsyncObject(pendingPath)
			if err != nil {
				t.Fatal(err)
			}
			response, handled, err := recoverAsyncFinalizing(root, event, index, pending, 8000, 1200)
			if err != nil || !handled || response == nil {
				t.Fatalf("retry response=%#v handled=%v err=%v", response, handled, err)
			}
			persisted, err = readAsyncObject(indexPath)
			if err != nil || persisted["stage"] != "CONSUMED" || persisted["lease_released"] != true {
				t.Fatalf("successful retry persisted index=%#v err=%v", persisted, err)
			}
			if _, exists := index["review_refresh_required"]; exists || !reflect.DeepEqual(index, persisted) {
				t.Fatalf("in-memory index=%#v differs from persisted=%#v", index, persisted)
			}
			if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
				t.Fatalf("pending record remains after successful cleanup: %v", err)
			}
		})
	}
}

func TestAsyncConsumedRecoveryFinishesCleanup(t *testing.T) {
	root := t.TempDir()
	event := map[string]any{"session_id": "consumed-session", "tool_use_id": "consumed-call"}
	key, err := callKey(event)
	if err != nil {
		t.Fatal(err)
	}
	project, owner := "consumed-project", "consumed-owner"
	pending := map[string]any{"task_id": "consumed-task", "project_key": project, "lease_owner": owner}
	index := map[string]any{"call_key": key, "project_key": project, "stage": "CONSUMED", "response": map[string]any{"cached": true}}
	projectRoot := filepath.Join(root, "projects", project)
	if acquired := lease.New(projectRoot).Acquire(owner, "consumed-task", []string{"src"}, lease.AcquireOptions{}, float64(time.Now().Unix())); acquired.Status != "OK" {
		t.Fatalf("seed lease: %#v", acquired)
	}
	pendingFile, err := pendingPath(root, event)
	if err != nil {
		t.Fatal(err)
	}
	// A nonempty directory simulates a pending record that cannot be removed.
	if err := os.MkdirAll(pendingFile, 0700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(pendingFile, "blocker")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, handled, err := recoverAsyncFinalizing(root, event, index, pending, 8000, 1200); err == nil || handled {
		t.Fatalf("failed pending removal handled=%v err=%v", handled, err)
	}
	index, err = readAsyncObject(filepath.Join(root, "async_jobs", key+".json"))
	if err != nil || index["stage"] != "CONSUMED" || index["lease_released"] != true {
		t.Fatalf("cleanup checkpoint=%#v err=%v", index, err)
	}
	leasePath := filepath.Join(projectRoot, "scope_leases.json")
	released, err := readAsyncObject(leasePath)
	if err != nil || mapValue(mapValue(released["owners"])[owner])["state"] != "RELEASED" {
		t.Fatalf("legacy CONSUMED lease not released: %#v, %v", released, err)
	}
	// A durable release marker must prevent another lease-store access.
	if err := os.WriteFile(leasePath, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		response, handled, err := recoverAsyncFinalizing(root, event, index, pending, 8000, 1200)
		if err != nil || !handled || response["cached"] != true {
			t.Fatalf("consumed cleanup replay=%#v handled=%v err=%v", response, handled, err)
		}
	}
	if _, err := os.Stat(pendingFile); !os.IsNotExist(err) {
		t.Fatalf("pending record remains: %v", err)
	}
}

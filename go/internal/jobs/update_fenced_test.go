package jobs

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestUpdateFencedCancellationWinsLivenessAndHostWrites(t *testing.T) {
	for _, update := range []string{"liveness", "host"} {
		t.Run(update, func(t *testing.T) {
			root := scratch(t)
			id, token := "0123456789abcdef0123456789abcdef", "owner-token"
			path := filepath.Join(root, id+".json")
			record, err := Decode([]byte(`{"jobId":"` + id + `","state":"RUNNING","generation":1,"ownershipToken":"` + token + `"}`))
			if err != nil {
				t.Fatal(err)
			}
			if err = Write(path, record); err != nil {
				t.Fatal(err)
			}

			// Model the caller's stale read before cancellation commits.
			stale, err := Read(path)
			if err != nil {
				t.Fatal(err)
			}
			generation := int64(1)
			if err = finishJob(root, id, "CANCELLED", "CANCELLED", nil, "cancelled", 1, FinishOptions{Generation: &generation, Token: token}); err != nil {
				t.Fatal(err)
			}

			switch update {
			case "liveness":
				activity := NewLivenessActivity(stale, "codex", 900, 2)
				if written, checkpointErr := CheckpointLiveness(path, generation, token, activity, 2, true, true); checkpointErr != nil || written {
					t.Fatalf("checkpoint = (%v, %v), want (false, nil)", written, checkpointErr)
				}
			case "host":
				err = UpdateFenced(path, generation, token, []string{"QUEUED", "RUNNING"}, func(current *Record) error {
					var staleState string
					stale.Get("state", &staleState)
					if err := current.Set("worktreePath", "stale-worktree"); err != nil {
						return err
					}
					return current.Set("observedState", staleState)
				})
				if !errors.Is(err, ErrJobStateConflict) {
					t.Fatalf("host update error = %v, want state conflict", err)
				}
			}

			current, err := Read(path)
			if err != nil {
				t.Fatal(err)
			}
			var state string
			current.Get("state", &state)
			if state != "CANCELLED" {
				t.Fatalf("job state = %q, want CANCELLED", state)
			}
			if _, exists := current.values["worktreePath"]; exists {
				t.Fatal("stale host update wrote worktreePath")
			}
		})
	}
}

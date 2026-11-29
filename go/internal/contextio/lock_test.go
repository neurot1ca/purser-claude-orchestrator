package contextio

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLockFileWaitsForOwnerWithoutWritingBeforeLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.lock")
	owner, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := tryLock(owner); err != nil {
		t.Fatal(err)
	}
	waiter := make(chan error, 1)
	go func() {
		unlock, err := LockFile(path)
		if err == nil {
			err = unlock()
		}
		waiter <- err
	}()
	select {
	case err := <-waiter:
		t.Fatalf("waiter finished while owner held lock: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := Unlock(owner); err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waiter:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not acquire lock after owner released it")
	}
}

//go:build !windows

package jobs

import (
	"syscall"
	"testing"
)

func TestAcquireOwnershipRetriesFlockEINTR(t *testing.T) {
	old := ownershipFlock
	t.Cleanup(func() { ownershipFlock = old })
	calls := map[int]int{}
	ownershipFlock = func(fd int, how int) error {
		calls[how]++
		if calls[how] == 1 {
			return syscall.EINTR
		}
		return old(fd, how)
	}
	lock, err := AcquireOwnership(t.TempDir(), "retry")
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if calls[syscall.LOCK_EX] != 2 || calls[syscall.LOCK_UN] != 2 {
		t.Fatalf("flock calls = %v, want one retry per operation", calls)
	}
}

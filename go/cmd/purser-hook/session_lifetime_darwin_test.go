//go:build darwin

package main

import (
	"syscall"
	"testing"
)

func TestRetryKeventAfterInterrupt(t *testing.T) {
	calls := 0
	n, err := retryKevent(func() (int, error) {
		calls++
		if calls == 1 {
			return 0, syscall.EINTR
		}
		return 1, nil
	})
	if err != nil || n != 1 || calls != 2 {
		t.Fatalf("retryKevent = (%d, %v) after %d calls", n, err, calls)
	}
}

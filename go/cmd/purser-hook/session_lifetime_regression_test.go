package main

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"purser-hook/internal/waiter"
)

func TestMonitorSessionOwnerGoneDuringRegistration(t *testing.T) {
	owner, err := waiter.PinOwner(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	original := registerSessionOwner
	t.Cleanup(func() { registerSessionOwner = original })
	registerSessionOwner = func(context.Context, waiter.Owner, chan struct{}, io.Writer) error {
		return os.ErrNotExist
	}
	done, err := monitorSessionOwner(context.Background(), owner, io.Discard)
	if err != nil {
		t.Fatalf("owner exit during registration treated as unavailable: %v", err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("owner disappearance did not close monitor")
	}
}

func TestMonitorSessionOwnerAlreadyGone(t *testing.T) {
	original := registerSessionOwner
	t.Cleanup(func() { registerSessionOwner = original })
	called := false
	registerSessionOwner = func(context.Context, waiter.Owner, chan struct{}, io.Writer) error {
		called = true
		return nil
	}
	done, err := monitorSessionOwner(context.Background(), waiter.Owner{PID: 1<<31 - 1, Created: 1}, io.Discard)
	if err != nil {
		t.Fatalf("missing owner treated as monitor failure: %v", err)
	}
	if called {
		t.Fatal("monitor registration ran for an owner that no longer exists")
	}
	select {
	case <-done:
	default:
		t.Fatal("missing owner monitor was not closed")
	}
}

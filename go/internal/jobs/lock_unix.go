//go:build !windows

package jobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type OwnershipLock struct{ file *os.File }

var ownershipFlock = syscall.Flock

func flockRetry(fd int, how int) error {
	for {
		err := ownershipFlock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func AcquireOwnership(dir, jobID string, contexts ...context.Context) (*OwnershipLock, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, jobID+".owner-lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_EX
	if len(contexts) > 0 {
		mode |= syscall.LOCK_NB
	}
	for {
		err := flockRetry(int(f.Fd()), mode)
		if err == nil {
			break
		}
		f.Close()
		if len(contexts) == 0 || !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
		waitPoll(contexts[0], 20*time.Millisecond)
		if err := contexts[0].Err(); err != nil {
			return nil, err
		}
		f, err = os.OpenFile(filepath.Join(dir, jobID+".owner-lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
	}
	return &OwnershipLock{file: f}, nil
}

func (l *OwnershipLock) Release() error {
	err := flockRetry(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

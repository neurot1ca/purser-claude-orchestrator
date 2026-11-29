package contextio

import (
	"os"
	"path/filepath"
	"time"
)

// LockFile acquires the same one-byte OS lock used by contextio callers.
func LockFile(path string) (func() error, error) {
	return lockFile(path, false)
}

// LockFileBlocking waits for another owner to release the file lock.
func LockFileBlocking(path string) (func() error, error) {
	return lockFile(path, true)
}

// TryLock acquires the lock and initializes its byte only after ownership is
// established. Windows uses mandatory byte-range locks, so writing first can
// fail with a lock violation while another process owns the file.
func TryLock(f *os.File) error {
	if err := tryLock(f); err != nil {
		return err
	}
	if info, err := f.Stat(); err != nil {
		_ = unlock(f)
		return err
	} else if info.Size() == 0 {
		if _, err = f.WriteAt([]byte("0"), 0); err != nil {
			_ = unlock(f)
			return err
		}
	}
	return nil
}

func lockFile(path string, blocking bool) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(10 * time.Second)
	var f *os.File
	var err error
	for {
		f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err == nil || !retryableLockOpenError(err) || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}
	if blocking {
		if err = lockBlocking(f); err == nil {
			return unlockFile(f), nil
		}
		_ = f.Close()
		return nil, err
	}
	for {
		if err = TryLock(f); err == nil {
			return unlockFile(f), nil
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func unlockFile(f *os.File) func() error {
	return func() error {
		unlockErr := Unlock(f)
		closeErr := f.Close()
		if unlockErr != nil {
			return unlockErr
		}
		return closeErr
	}
}

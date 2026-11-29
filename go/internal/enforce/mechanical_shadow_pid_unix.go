//go:build !windows

package enforce

import (
	"errors"
	"syscall"
)
func mechanicalShadowPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM) || !errors.Is(err, syscall.ESRCH)
}

//go:build windows

package jobs

import (
	"errors"
	"syscall"
)

func processNotFound(err error) bool {
	return errors.Is(err, syscall.Errno(87)) // ERROR_INVALID_PARAMETER from OpenProcess.
}

//go:build windows

package enforce

import "syscall"

var shadowKernel = syscall.NewLazyDLL("kernel32.dll")
var shadowOpenProcess = shadowKernel.NewProc("OpenProcess")
var shadowWaitProcess = shadowKernel.NewProc("WaitForSingleObject")
var shadowCloseHandle = shadowKernel.NewProc("CloseHandle")

func mechanicalShadowPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, _, openErr := shadowOpenProcess.Call(0x00100000|0x00000400, 0, uintptr(uint32(pid)))
	if handle == 0 {
		return openErr == syscall.Errno(5) || openErr != syscall.Errno(87)
	}
	wait, _, _ := shadowWaitProcess.Call(handle, 0)
	_, _, _ = shadowCloseHandle.Call(handle)
	return wait != 0
}

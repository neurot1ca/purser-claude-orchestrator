//go:build windows

package jobs

import (
	"os/exec"
	"testing"

	"purser-hook/internal/proc"
)

func hostLeafIdentity(pid int) (int64, bool) {
	identity, alive, err := processIdentity(uint32(pid))
	return identity, err == nil && alive
}

func TestValidationSupervisionPreservesWindowsLaunchOptions(t *testing.T) {
	cmd := exec.Command("go", "test")
	proc.ConfigureProcessTreeKill(cmd)
	proc.ConfigureBelowNormalPriority(cmd)
	launch := proc.Launch{}
	proc.CopyLaunchOptions(cmd, &launch)
	if !launch.HideWindow || launch.CreationFlags&0x08000000 == 0 || launch.CreationFlags&0x00004000 == 0 {
		t.Fatalf("supervised launch lost flags: %#v", launch)
	}
}

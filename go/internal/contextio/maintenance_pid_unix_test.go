//go:build !windows

package contextio

import "testing"

func TestMaintenancePIDAliveRejectsNonpositivePID(t *testing.T) {
	for _, pid := range []int{0, -1} {
		if maintenancePIDAlive(pid) {
			t.Errorf("maintenancePIDAlive(%d) = true", pid)
		}
	}
}

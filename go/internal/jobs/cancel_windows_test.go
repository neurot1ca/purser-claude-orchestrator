//go:build windows

package jobs

import (
	"encoding/json"
	"os"
	"syscall"
	"testing"
)

func TestStopRecordedProcessesTreatsMissingWindowsProcessAsExited(t *testing.T) {
	identity, alive, err := processIdentity(uint32(os.Getpid()))
	if err != nil || !alive {
		t.Fatalf("current process identity: alive=%t err=%v", alive, err)
	}
	data, err := json.Marshal(map[string]any{"hostPid": os.Getpid(), "hostCreatedAt": identity})
	if err != nil {
		t.Fatal(err)
	}
	record, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	old := findCancelProcess
	t.Cleanup(func() { findCancelProcess = old })
	findCancelProcess = func(int) (*os.Process, error) { return nil, syscall.Errno(87) }
	if !stopRecordedProcesses(record) {
		t.Fatal("confirmed process exit was reported as unconfirmed")
	}
	findCancelProcess = func(int) (*os.Process, error) { return nil, syscall.ERROR_ACCESS_DENIED }
	if stopRecordedProcesses(record) {
		t.Fatal("access denied was treated as an exited process")
	}
}

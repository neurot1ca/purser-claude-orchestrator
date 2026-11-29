//go:build windows

package jobs

import "purser-hook/internal/testutil"

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDetachedHelper(t *testing.T) {
	// The child inherits the launcher's environment, so test for it first.
	if os.Getenv("PURSER_DETACH_LAUNCHER") == "1" && os.Getenv("PURSER_DETACH_CHILD") != "1" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		env := append(os.Environ(), "PURSER_DETACH_CHILD=1")
		pid, identity, err := LaunchDetached([]string{exe, "-test.run=^TestDetachedHelper$"}, env, "")
		if err != nil {
			if errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
				fmt.Println("DETACH_UNAVAILABLE_ACCESS_DENIED")
				return
			}
			t.Fatal(err)
		}
		fmt.Printf("%d %d\n", pid, identity)
		return
	}
	if os.Getenv("PURSER_DETACH_CHILD") == "1" {
		consoleWindow, _, _ := kernel32.NewProc("GetConsoleWindow").Call()
		visible, _, _ := user32.NewProc("IsWindowVisible").Call(consoleWindow)
		if visible != 0 {
			_ = os.WriteFile(os.Getenv("PURSER_DETACH_CONSOLE_MARKER"), nil, 0600)
		}
		for os.Getenv("PURSER_DETACH_RELEASE") == "" {
			time.Sleep(10 * time.Millisecond)
		}
		for {
			if _, err := os.Stat(os.Getenv("PURSER_DETACH_RELEASE")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestDetachedSurvivesLauncherExitAndChecksCreationIdentity(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Skip("GitHub Actions runs tests inside a kill-on-close job object; detachment is verified on interactive desktops only")
	}
	window, _, _ := getShellWindow.Call()
	if window == 0 {
		t.Skip("desktop shell parent unavailable; cannot verify detachment from the launcher's job")
	}
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	consoleMarker := filepath.Join(dir, "console-window")
	launcher := testutil.Hide(exec.Command(os.Args[0], "-test.run=^TestDetachedHelper$"))
	launcher.Env = append(os.Environ(),
		"PURSER_DETACH_LAUNCHER=1",
		"PURSER_DETACH_RELEASE="+release,
		"PURSER_DETACH_CONSOLE_MARKER="+consoleMarker,
	)
	output, err := launcher.CombinedOutput()
	if err != nil {
		t.Fatalf("launcher failed: %v: %s", err, output)
	}
	if strings.Contains(string(output), "DETACH_UNAVAILABLE_ACCESS_DENIED") {
		t.Skip("Windows job policy denied CREATE_BREAKAWAY_FROM_JOB")
	}
	fields := strings.Fields(strings.SplitN(string(output), "\n", 2)[0])
	if len(fields) != 2 {
		t.Fatalf("unexpected launcher result %q", output)
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatal(err)
	}
	identity, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0600)
		// The child runs this test binary; go test cannot delete it until the child exits.
		for deadline := time.Now().Add(10 * time.Second); IdentityMatches(pid, identity) && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
	})
	if !IdentityMatches(pid, identity) {
		actual, alive, inspectErr := processIdentity(uint32(pid))
		t.Fatalf("creation identity did not match the live detached process: pid=%d expected=%d actual=%d alive=%t err=%v", pid, identity, actual, alive, inspectErr)
	}
	if _, err := os.Stat(consoleMarker); err == nil {
		t.Fatal("detached child has a visible console window")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}

	fixturePath := filepath.Join("testdata", "codex_exec_records", "running.json")
	fixtureData, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Files map[string]string `json:"files"`
	}
	if err := json.Unmarshal(fixtureData, &fixture); err != nil {
		t.Fatal(err)
	}
	var pythonRecord map[string]json.RawMessage
	for name, content := range fixture.Files {
		if strings.HasSuffix(name, ".json") {
			if err := json.Unmarshal([]byte(content), &pythonRecord); err == nil && pythonRecord["hostPid"] != nil {
				break
			}
		}
	}
	if pythonRecord["hostPid"] == nil || pythonRecord["hostCreatedAt"] == nil {
		t.Fatal("fixture is missing Python host identity keys")
	}
	goRecord, err := json.Marshal(struct {
		PID       int   `json:"hostPid"`
		CreatedAt int64 `json:"hostCreatedAt"`
	}{pid, identity})
	if err != nil {
		t.Fatal(err)
	}
	var actual map[string]json.RawMessage
	if err := json.Unmarshal(goRecord, &actual); err != nil {
		t.Fatal(err)
	}
	if len(actual) != 2 || actual["hostPid"] == nil || actual["hostCreatedAt"] == nil {
		t.Fatalf("Go host identity fields differ from Python record keys: %s", goRecord)
	}

	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && IdentityMatches(pid, identity) {
		time.Sleep(10 * time.Millisecond)
	}
	if IdentityMatches(pid, identity) {
		t.Fatal("creation identity still matched after the detached process exited")
	}
}

func TestDetachedStartRetriesOnlyParentlessBreakawayDenial(t *testing.T) {
	for _, test := range []struct {
		name   string
		parent bool
		err    error
		calls  int
	}{
		{"parentless access denied", false, syscall.ERROR_ACCESS_DENIED, 2},
		{"desktop parent access denied", true, syscall.ERROR_ACCESS_DENIED, 1},
		{"other launch failure", false, syscall.ERROR_FILE_NOT_FOUND, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			oldParent, oldStart := detachedParentLookup, detachedStart
			t.Cleanup(func() { detachedParentLookup, detachedStart = oldParent, oldStart })
			var parent syscall.Handle
			if test.parent {
				var err error
				parent, err = syscall.OpenProcess(processCreateProcess|processDupHandle, false, uint32(os.Getpid()))
				if err != nil {
					t.Fatal(err)
				}
			}
			detachedParentLookup = func() (syscall.Handle, error) { return parent, nil }
			var previous *exec.Cmd
			calls := 0
			detachedStart = func(command *exec.Cmd) error {
				calls++
				wantFlags := uint32(createNewProcessGroup | 0x08000000 | 0x00004000) // no window, below normal
				if calls == 1 {
					wantFlags |= createBreakawayFromJob
				}
				if command == previous || command.SysProcAttr.CreationFlags != wantFlags || !command.SysProcAttr.HideWindow || command.SysProcAttr.ParentProcess != parent {
					t.Fatalf("attempt %d: reused=%t attributes=%+v", calls, command == previous, command.SysProcAttr)
				}
				previous = command
				return &os.PathError{Op: "fork/exec", Path: command.Path, Err: test.err}
			}
			_, _, err := LaunchDetached([]string{os.Args[0], "validate-apply"}, os.Environ(), "")
			if !errors.Is(err, test.err) || calls != test.calls {
				t.Fatalf("calls=%d, err=%v; want calls=%d, err=%v", calls, err, test.calls, test.err)
			}
		})
	}
}

func TestDetachedLaunchWithoutDesktopParent(t *testing.T) {
	if os.Getenv("PURSER_DETACH_NO_PARENT_CHILD") == "1" {
		return
	}
	old := detachedParentLookup
	detachedParentLookup = func() (syscall.Handle, error) { return 0, nil }
	t.Cleanup(func() { detachedParentLookup = old })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PURSER_DETACH_NO_PARENT_CHILD", "1")
	env := os.Environ()
	pid, identity, err := LaunchDetached([]string{exe, "-test.run=^TestDetachedLaunchWithoutDesktopParent$"}, env, "")
	if err != nil {
		t.Fatalf("launch without shell parent: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for IdentityMatches(pid, identity) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if IdentityMatches(pid, identity) {
		t.Fatal("parentless detached test process did not exit")
	}
}

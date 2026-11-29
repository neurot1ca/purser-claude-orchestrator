package review

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestNativeEmptyNonAgyModelDoesNotFallBackToGemini(t *testing.T) {
	root, executable := nativeFixture(t)
	args := nativeArgs(root, executable, NoMaterialFinding)
	args["reviewer_agent"], args["reviewer_model"] = "codex", ""
	codexPath := filepath.Join(filepath.Dir(executable), "codex"+executableSuffix())
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexPath, binary, 0700); err != nil {
		t.Fatal(err)
	}
	args["reviewer_executable"] = codexPath
	isolateReviewerPath(t)
	t.Setenv("MOCK_OUTPUT", `{"type":"item.completed","item":{"type":"agent_message","text":"{\"result\":\"NO_MATERIAL_FINDING_IN_REVIEWED_SCOPE\",\"validation\":\"PASS\",\"findings\":[]}"}}`+"\n"+`{"type":"turn.completed"}`)
	got, err := RunBridge(context.Background(), root, args, 30*time.Second)
	if err != nil || got.Outcome != "completed" || got.Attributes["reviewer1_model_requested"] != "UNAVAILABLE" {
		t.Fatalf("empty Codex model = %#v, %v; want provider default without Gemini fallback", got, err)
	}
	if got.Attributes["reviewer1_model_requested"] == pinnedModel {
		t.Fatalf("empty Codex model fell back to Gemini: %#v", got.Attributes)
	}
	adapter, _ := ReviewerAdapter("codex")
	command, err := adapter.BuildCommand("review", map[string]any{"type": "object"}, map[string]any{
		"reviewer1_executable": codexPath, "reviewer1_model_requested": "",
	}, CommandOptions{WorkingDirectory: t.TempDir()})
	if err != nil || flagValue(command, "-m") != "" {
		t.Fatalf("empty Codex model command = %#v, %v; want provider default", command, err)
	}
}

func TestReviewerExecutableResolvesProviderShims(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows shim resolution")
	}
	for _, provider := range []string{"agy", "opencode", "codex", "claude", "cursor"} {
		for _, ext := range []string{".cmd", ".ps1"} {
			t.Run(provider+ext, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), reviewerCommands[provider]+ext)
				writeShimForTest(t, path)
				got, err := ReviewerExecutable(map[string]any{"reviewer1_executable": path}, provider)
				if err != nil || got != path {
					t.Fatalf("ReviewerExecutable = %q, %v; want %q", got, err, path)
				}
			})
		}
	}
}

func TestReviewerShimMissingIsReportedBeforePowerShell(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows shim launch")
	}
	path := filepath.Join(t.TempDir(), "codex.cmd")
	_, err := runSupervised(context.Background(), []string{path}, "", os.Environ(), nil, io.Discard, io.Discard)
	if !os.IsNotExist(err) {
		t.Fatalf("missing shim error = %v, want os.ErrNotExist", err)
	}
}

func TestReviewerExecutableRequiresUnixExecuteBit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable mode")
	}
	dir := t.TempDir()
	for _, provider := range []string{"agy", "opencode", "codex", "claude", "cursor"} {
		path := filepath.Join(dir, reviewerCommands[provider])
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0111 == 0 {
			t.Fatalf("stub %s is not executable: info=%v err=%v", provider, info, err)
		}
		got, err := ReviewerExecutable(map[string]any{"reviewer1_executable": path}, provider)
		if err != nil || got != path {
			t.Fatalf("executable %s = %q, %v", provider, got, err)
		}
	}
}

func writeShimForTest(t *testing.T, path string) {
	t.Helper()
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		err = os.WriteFile(path, []byte("@echo off\r\nexit /b 0\r\n"), 0600)
		if err == nil {
			return
		}
		if runtime.GOOS != "windows" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal(err)
}

func TestReviewerExecutableUsesPATHEXT(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("PATHEXT lookup")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "codex.cmd")
	writeShimForTest(t, path)
	t.Setenv("PATH", dir)
	t.Setenv("PATHEXT", ".CMD;.EXE")
	got, err := exec.LookPath("codex")
	if err != nil || !strings.EqualFold(got, path) {
		t.Fatalf("LookPath(codex) = %q, %v; want %q", got, err, path)
	}
}

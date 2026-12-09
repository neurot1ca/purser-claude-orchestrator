package testcoverage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestJavaScriptWindowsShortPathsAndTransientLocks(t *testing.T) {
	root := filepath.Join(jsScratch(t), "long package directory")
	writePythonFile(t, root, "App.js", "exports.x=1")
	name, e := syscall.UTF16PtrFromString(root)
	if e != nil {
		t.Fatal(e)
	}
	short := make([]uint16, 32768)
	n, e := syscall.GetShortPathName(name, &short[0], uint32(len(short)))
	if e != nil || n >= uint32(len(short)) {
		t.Fatalf("GetShortPathName: %v", e)
	}
	if rel, e := jsRelativePath(syscall.UTF16ToString(short[:n]), filepath.Join(root, "App.js")); e != nil || rel != "App.js" {
		t.Fatalf("short path=%q err=%v", rel, e)
	}
	// An antivirus-style exclusive handle must be retried for reports and links.
	report := filepath.Join(root, "report.json")
	writePythonFile(t, root, "report.json", "{}")
	lock := func(path string) syscall.Handle {
		p, e := syscall.UTF16PtrFromString(path)
		if e != nil {
			t.Fatal(e)
		}
		h, e := syscall.CreateFile(p, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if e != nil {
			t.Fatal(e)
		}
		return h
	}
	h := lock(report)
	done := make(chan struct{})
	go func() { time.Sleep(75 * time.Millisecond); syscall.CloseHandle(h); close(done) }()
	data, e := readRetry(report)
	<-done
	if e != nil || string(data) != "{}" {
		t.Fatalf("read=%q err=%v", data, e)
	}
	link := filepath.Join(root, "node_modules")
	if e = createJSDirectoryLink(filepath.Dir(root), link); e != nil {
		t.Fatal(e)
	}
	h = lock(link)
	done = make(chan struct{})
	go func() { time.Sleep(75 * time.Millisecond); syscall.CloseHandle(h); close(done) }()
	e = unlinkNodeModules([]string{link})
	<-done
	if e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Dir(root)); e != nil {
		t.Fatal("link target removed")
	}
}

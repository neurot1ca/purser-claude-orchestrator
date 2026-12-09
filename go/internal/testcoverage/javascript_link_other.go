//go:build !windows

package testcoverage

import (
	"os"
	"path/filepath"
)

func createJSDirectoryLink(source, destination string) error { return os.Symlink(source, destination) }

func jsRealPath(path string) (string, error) { return filepath.EvalSymlinks(path) }

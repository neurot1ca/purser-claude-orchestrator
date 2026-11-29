//go:build !windows

package jobs

func processNotFound(error) bool { return false }

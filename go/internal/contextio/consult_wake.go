package contextio

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"purser-hook/internal/fsretry"
)

func isConsultWakePrompt(text string) bool {
	if text == consultWakeMarker {
		return true
	}
	lines := strings.SplitN(strings.ReplaceAll(text, "\r\n", "\n"), "\n", 3)
	return len(lines) >= 2 && lines[0] == "The purser plugin sent a message:" && lines[1] == consultWakeMarker
}

var openConsultClaimFile = os.OpenFile

// ConsultWake claims available notices or releases the first attempt owned by token.
func ConsultWake(root, project, session, token string, release bool) string {
	if release && token == "" {
		return "none"
	}
	ready := false
	pending := scanConsults(root, project, session, !release, func(notice consultNotice) {
		first := filepath.Join(notice.dir, "wake.claim")
		released := filepath.Join(notice.dir, "wake.released")
		if release {
			owner, err := consultRead(first)
			if err == nil && string(owner) == token {
				_ = createConsultClaim(released, "")
			}
			return
		}

		// Keep both attempt markers permanently. A late release can open only
		// the second attempt, and can never clear another poller's claim.
		err := createConsultClaim(first, token)
		if errors.Is(err, os.ErrExist) {
			err = fsretry.Retry(func() error { _, err := os.Stat(released); return err }, 2*time.Second)
			if err != nil {
				return
			}
			err = createConsultClaim(filepath.Join(notice.dir, "wake.retry"), "")
		}
		ready = ready || err == nil
	})
	switch {
	case release:
		return "none"
	case ready:
		return "ready"
	case pending:
		return "pending"
	default:
		return "none"
	}
}

func createConsultClaim(path, owner string) error {
	var file *os.File
	err := fsretry.Retry(func() error {
		var err error
		file, err = openConsultClaimFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		return err
	}, 2*time.Second)
	if err != nil {
		return err
	}
	_, err = file.WriteString(owner)
	err = errors.Join(err, file.Close())
	if err != nil {
		err = errors.Join(err, fsretry.Retry(func() error { return os.Remove(path) }, 2*time.Second))
	}
	return err
}

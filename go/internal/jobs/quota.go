package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"purser-hook/internal/contextio"
	"purser-hook/internal/lease"
)

var codexUsageLimit = regexp.MustCompile(`(?i)you['’]ve hit your usage limit|\busage_limit_reached\b`)

func releaseQuotaAdmission(root, id string) (bool, error) {
	index, err := Read(filepath.Join(root, "async_jobs", id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // Deferred starts have no admission lease before publication.
	}
	if err != nil {
		return false, err
	}
	values := recordMap(index)
	call, owner := nonemptyString(values["call"]), nonemptyString(values["call_key"])
	project := nonemptyString(values["project_key"])
	if values["jobId"] != id || hexHash(call) != id || filepath.Base(owner) != owner || owner == "" || owner == "." || owner == ".." ||
		filepath.Base(project) != project || project == "" || project == "." || project == ".." {
		return false, errors.New("quota wait ownership is unavailable")
	}
	path := filepath.Join(root, "pending", owner+".json")
	pending, err := Read(path)
	if err != nil {
		return false, err
	}
	fields := recordMap(pending)
	if fields["job_id"] != id || fields["async_call"] != call || fields["project_key"] != values["project_key"] {
		return false, errors.New("quota wait admission is unavailable")
	}
	if fields["lease_owner"] == nil {
		return false, nil
	}
	if fields["lease_owner"] != owner {
		return false, errors.New("quota wait lease owner is unavailable")
	}
	if err := pending.Set("lease_queued", true); err != nil {
		return false, err
	}
	if err := Write(path, pending); err != nil {
		return false, err
	}
	released := lease.New(filepath.Join(root, "projects", project)).Release(owner, float64(time.Now().UnixNano())/1e9)
	if released.Status != "OK" && released.Code != "LEASE_OWNER_MISSING" {
		return false, fmt.Errorf("quota wait lease release: %s", released.Code)
	}
	return true, nil
}

func quotaLimitReset(now time.Time) (reset time.Time, eligible bool) {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return time.Time{}, false
		}
		home = filepath.Join(userHome, ".codex")
	}
	quota, _ := contextio.LatestQuota(home, now)
	if weekly, _ := quota["7d_used_pct"].(float64); weekly >= 100 {
		return contextio.CodexQuotaReset(quota, "7d", now), false
	}
	reset = contextio.CodexQuotaReset(quota, "5h", now)
	used, _ := quota["5h_used_pct"].(float64)
	return reset, !reset.IsZero() && reset.Sub(now) <= contextio.CodexQuotaWaitLimit && used >= 95
}

func requeueQuotaResume(path string, generation int64, token string, reset, now time.Time, deadline float64) error {
	notBefore := reset.Add(contextio.CodexQuotaResetMargin)
	return UpdateFenced(path, generation, token, []string{"RUNNING"}, func(job *Record) error {
		for _, key := range []string{"pid", "startedAt", "exitCode", "errorCode", "stallDetectedAt", "liveness", "launchFailureEvidence"} {
			job.Delete(key)
		}
		for key, value := range map[string]any{
			"state": "QUEUED", "quotaResume": true,
			"quotaResetAt": reset.UTC().Format(time.RFC3339Nano),
			"notBefore":    notBefore.UTC().Format(time.RFC3339Nano),
			"deadlineAt":   deadline + notBefore.Sub(now).Seconds(),
			"message":      contextio.CodexQuotaWaitMessage(reset),
		} {
			if err := job.Set(key, value); err != nil {
				return err
			}
		}
		return nil
	})
}

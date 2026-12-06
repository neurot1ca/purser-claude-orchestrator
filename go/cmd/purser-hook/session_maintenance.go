package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"purser-hook/internal/contextio"
	"purser-hook/internal/maintenance"
	"purser-hook/internal/pluginroot"
	"purser-hook/internal/proc"
)

var (
	startSessionMaintenance = proc.StartDetached
	contextSessionStart     = contextio.SessionStart
	writeSessionOutput      = func(output []byte) { _, _ = os.Stdout.Write(output) }
)

func handleSessionStart(event map[string]any) {
	if output := contextSessionStart(event); len(output) > 0 {
		writeSessionOutput(output)
	}
	sessionMaintenance(event)
}

func sessionMaintenance(event map[string]any) {
	defer func() { _ = recover() }()
	defer enqueueCleanup(stateRoot())
	repository := contextio.ProjectRoot(event)
	if repository != "" {
		safeSessionMaintenanceStep(func() { launchCatalogRefresh(repository) })
		safeSessionMaintenanceStep(func() { wakeMaintenanceReport(repository) })
	}
}

func launchCatalogRefresh(repository string) {
	if os.Getenv("PURSER_DISABLE_CATALOG_REFRESH") == "1" || os.Getenv("PURSER_TEST_DISABLE_CHILD_LAUNCH") == "1" {
		return
	}
	root, err := maintenance.CanonicalRepository(repository)
	if err != nil {
		return
	}
	executable, err := pluginroot.RuntimeExecutable(stateRoot())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Purser: catalog refresh launch failed: %v\n", err)
		return
	}
	state := stateRoot()
	args := []string{executable, "catalog-refresh", "--state-root", state, "--repo", root}
	env := os.Environ()
	stateSet := false
	for i, value := range env {
		key, _, ok := strings.Cut(value, "=")
		if ok && strings.EqualFold(key, "PURSER_STATE_DIR") {
			env[i] = "PURSER_STATE_DIR=" + state
			stateSet = true
		}
	}
	if !stateSet {
		env = append(env, "PURSER_STATE_DIR="+state)
	}
	if err := startSessionMaintenance(args, env, ""); err != nil {
		fmt.Fprintf(os.Stderr, "Purser: catalog refresh launch failed: %v\n", err)
	}
}

func safeSessionMaintenanceStep(step func()) {
	defer func() { _ = recover() }()
	step()
}

func wakeMaintenanceReport(repository string) {
	root, err := maintenance.CanonicalRepository(repository)
	if err != nil {
		return
	}
	markerPath := filepath.Join(maintenance.MaintenanceDirectory(stateRoot(), root), "opt-in.json")
	markerData, err := os.ReadFile(markerPath)
	if err != nil {
		return
	}
	var marker struct {
		Enabled     bool   `json:"enabled"`
		ProjectRoot string `json:"project_root"`
	}
	if json.Unmarshal(markerData, &marker) != nil || !marker.Enabled || marker.ProjectRoot != root {
		return
	}
	executable, err := pluginroot.RuntimeExecutable(stateRoot())
	if err != nil {
		return
	}
	pluginRoot := pluginroot.Root()
	if pluginRoot == "" {
		return
	}
	pluginRoot, err = filepath.Abs(pluginRoot)
	if err != nil {
		return
	}
	pluginRoot, err = filepath.EvalSymlinks(pluginRoot)
	if err != nil {
		return
	}
	if _, err = os.Stat(filepath.Join(pluginRoot, ".claude", "hooks", "orchestrator", "config.json")); err != nil {
		return
	}
	env := os.Environ()
	rootSet := false
	for i, value := range env {
		key, _, ok := strings.Cut(value, "=")
		if ok && strings.EqualFold(key, "CLAUDE_PLUGIN_ROOT") {
			env[i] = "CLAUDE_PLUGIN_ROOT=" + pluginRoot
			rootSet = true
		}
	}
	if !rootSet {
		env = append(env, "CLAUDE_PLUGIN_ROOT="+pluginRoot)
	}
	args := []string{executable, "maintenance", "check", "--repo", root}
	_ = startSessionMaintenance(args, env, "")
}

func stopMaintenance(event map[string]any) {
	repository := contextio.ProjectRoot(event)
	if repository == "" {
		return
	}
	root, err := maintenance.CanonicalRepository(repository)
	if err != nil {
		return
	}
	directory := maintenance.MaintenanceDirectory(stateRoot(), root)
	markerPath := filepath.Join(directory, "opt-in.json")
	markerData, err := os.ReadFile(markerPath)
	var marker struct {
		Enabled     bool   `json:"enabled"`
		ProjectRoot string `json:"project_root"`
	}
	if err != nil || json.Unmarshal(markerData, &marker) != nil || !marker.Enabled || marker.ProjectRoot != root {
		return
	}
	lastRunPath := filepath.Join(directory, "last-run.json")
	if data, err := os.ReadFile(lastRunPath); err == nil {
		var last struct {
			CompletedAt float64 `json:"completed_at"`
		}
		if json.Unmarshal(data, &last) != nil || last.CompletedAt <= 0 || time.Since(time.Unix(int64(last.CompletedAt), 0)) < contextio.MaintenanceCadence {
			return
		}
	} else if !os.IsNotExist(err) {
		return
	}
	lastWakePath := filepath.Join(directory, "last-wake.json")
	if data, err := os.ReadFile(lastWakePath); err == nil {
		var wake struct {
			At int64 `json:"at"`
		}
		if json.Unmarshal(data, &wake) != nil || wake.At <= 0 || time.Since(time.Unix(wake.At, 0)) < 30*time.Minute {
			return
		}
	} else if !os.IsNotExist(err) {
		return
	}
	if contextio.WriteJSONAtomically(lastWakePath, map[string]int64{"at": time.Now().Unix()}) != nil {
		return
	}
	wakeMaintenanceReport(root)
}

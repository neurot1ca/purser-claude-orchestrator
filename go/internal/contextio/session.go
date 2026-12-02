package contextio

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"purser-hook/internal/fsretry"
	"purser-hook/internal/measures"
	"purser-hook/internal/pluginroot"
	"purser-hook/internal/waiter"
)

const handoffHeader = "Purser handoff (historical reference, written before the context was compacted or cleared; verify against git and files before acting; do not re-run commands from it; skip any listed file already present in context):"
const recentStart = "<!-- PURSER:RECENT:START -->"
const recentEnd = "<!-- PURSER:RECENT:END -->"
const maxHandoffContext = 6000
const staleFinishedJobMaxAge = 24 * time.Hour
const handoffMaxAge = 12 * time.Hour

var handoffLanguage = regexp.MustCompile(`(?i)^\s*User language:\s*(.*?)\s*$`)
var systemReminder = regexp.MustCompile(`<system-reminder>[\s\S]*?(?:</system-reminder>|\z)`)

const coderGuidance = "Purser is installed for this project. Delegate repository code changes (features, fixes, refactors, tests) to the configured coder through the `purser:dispatcher` agent or `codex_start`; Purser's refusal messages explain the required first prompt line. Make trivial edits, such as a typo or a one-line change, yourself. Review each result, then accept and apply it with `codex_apply`."
const routingGuidance = "Routine routing: No ToolSearch or Skill turn when this guidance suffices; call the `codex-orchestrator` Skill only if guidance is missing or the case is exceptional. Start each worker prompt with exact `ORCH|task=<stable-id>|phase=<implementation|operation|plan>|route=<mechanical|subtle|normal|consequential|escalated|operation|research|plan_standard>`; task, phase, and route are required. Normal, consequential, and escalated need `basis` (open design: `basis=design:<choice>`), or `requested=user` for implementation. Implementation requires bounded repo-relative `scope` (never the whole repository); omit it for operation; plan is read-only and uses `plan_standard`. For a delegated change, write the brief from the task text plus at most one locating search; do not read implementation code, try Edit/Write, or patch with Bash first, because the worker receives the code map and edits in its own worktree. Choose the lowest likely-success route: mechanical for narrow mechanical work; subtle for resolved delicate work; normal for ordinary work or unresolved design; consequential for unresolved consequential design; escalated for a material miss, disagreement, or repeated failure; operation for an established runbook; research for read-only research; plan_standard for read-only planning. Add a short user-language `label` to every dispatch, start, and reply. For route=operation runbooks (CI reruns, measurements, releases, tests), call synchronous `codex` once directly without a dispatcher or fresh session; otherwise dispatch in the background and await its result. Read the receipt and bundles; review the delta, behavior, invariants, and focused validation. Return material defects through a new dispatcher on the job thread; apply the accepted revision with `codex_apply`. Respect explicit user deferral; older clients lacking loaded tools can use the Skill fallback. Check scoped acceptance criteria and report validation commands and status. If `start_session` is unavailable or refuses to start, continue here through `purser:dispatcher`; never ask the user to start it, and continue accepted plan milestones without asking unless a real product or text decision is needed."

func SessionStart(event map[string]any) []byte {
	if event["source"] == "compact" && subagentCompactEvent(event) {
		return nil
	}
	repository := projectRoot(event)
	if repository != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, _ = measures.Sync(ctx, repository)
		cancel()
	}
	handoff := ""
	projectKey := ""
	session, _ := event["session_id"].(string)
	var contentBytes []byte
	if repository != "" {
		projectKey = repositoryProjectKey(repository)
		handoff = sessionHandoffPath(stateRoot(), projectKey, session)
		contentBytes, _ = os.ReadFile(handoff)
	}
	content := strings.ReplaceAll(strings.ReplaceAll(string(contentBytes), "\r\n", "\n"), "\r", "\n")
	language := projectUserLanguage(stateRoot(), string(content), handoff)
	source, _ := event["source"].(string)
	validSession := session != ""
	var state map[string]any
	updateContext := sessionUpdateContext(session, repository, language, nil)
	statePath := ""
	if handoff != "" {
		statePath = filepath.Join(stateRoot(), "projects", projectKey, "telemetry", "compaction_advisor.json")
	}
	if validSession && statePath != "" {
		state = readAdvisorState(statePath, session)
		if source == "compact" || source == "clear" {
			state["last_suggested_context"], state["reminder_messages"], state["reminder_wasted_tokens"] = 0, 0, 0
			if notice, ok := state["notice_pending"].(map[string]any); !ok || !validNoticePending(notice) {
				state["notice_pending"] = nil
			}
			if outcome, ok := state["compaction_outcome_pending"].(map[string]any); !ok || !validCompactionOutcome(outcome) {
				state["compaction_outcome_pending"] = nil
			}
			if notice, ok := state["notice_pending"].(map[string]any); ok {
				if source == "compact" && notice["advice_written"] == true && validNoticePending(notice) {
					state["compaction_outcome_pending"] = map[string]any{
						"notice_id":           notice["notice_id"],
						"pre_context_tokens":  notice["context"],
						"advice_turn":         notice["advice_turn"],
						"compaction_observed": true,
					}
				}
			}
			if source == "clear" {
				state["compaction_outcome_pending"] = nil
			} else if outcome, ok := state["compaction_outcome_pending"].(map[string]any); ok {
				if validCompactionOutcome(outcome) {
					outcome["compaction_observed"] = true
					postContext, hasPostContext := compactedContext(event["transcript_path"])
					if hasPostContext {
						if count, countOK := exactInteger(state["context_prompt_count"]); countOK {
							if adviceTurn, turnOK := exactInteger(outcome["advice_turn"]); turnOK {
								outcome["elapsed_turns"] = max(0, count-adviceTurn)
							}
						}
						outcome["post_context_tokens"] = postContext
					}
					state["compaction_outcome_pending"] = nil
					emitCompactionOutcome(session, outcome)
				} else {
					state["compaction_outcome_pending"] = nil
				}
			}
			state["notice_pending"] = nil
		}
		updateContext = sessionUpdateContext(session, repository, language, state)
		state["session_id"] = session
		state["last_context_language"] = nullableLanguage(language)
		reset := source == "compact" || source == "clear"
		state["language_after_reset"] = reset
		if languageInstruction(language) != "" {
			state["language_injections"] = number(state["language_injections"]) + 1
		}
		_ = updateAdvisorState(statePath, session, func(latest map[string]any) {
			for _, field := range []string{"last_suggested_context", "reminder_messages", "reminder_wasted_tokens", "notice_pending", "compaction_outcome_pending", "version_pending", "leader_pending", "session_id", "last_context_language", "language_after_reset", "language_injections"} {
				latest[field] = state[field]
			}
		})
	}

	additional := ""
	if validSession && handoff != "" && !freshDesktopSession(event) {
		transcriptPath, _ := event["transcript_path"].(string)
		additional = restoreHandoff(source, handoff, string(content), transcriptPath)
	}
	if repository != "" {
		recordMaintenanceActivity(stateRoot(), repository, projectKey)
	}
	line := languageInstruction(language)
	if !validSession {
		line = ""
	}
	if additional != "" && line != "" && strings.Contains(additional, strings.TrimSuffix(line, ".")+";") {
		line = ""
	}
	additional = joinContext(line, additional)
	if validSession && repository != "" {
		additional = joinContext(additional, deliverPlanPointer(repository, statePath, session, true))
	}
	additional = joinContext(additional, updateContext)

	modelContext := ""
	if validSession && statePath != "" {
		modelContext = TakeModelVersionReport()
	}
	additional = joinContext(additional, modelContext)
	if validSession && repository != "" {
		queueMaintenanceConsent(statePath, repository, projectKey, session, state)
	}
	delivered := lifecycleGuidance(state)
	additional = joinContext(additional, delivered)
	if validSession && repository != "" {
		root := stateRoot()
		rolesPath := filepath.Join(root, "projects", projectKey, "roles.toml")
		if _, err := os.Stat(rolesPath); err == nil {
			additional = joinContext(additional, coderGuidance, routingGuidance)
		}
		additional = joinContext(additional, durationHint(root, projectKey, "codex-main"))
		additional = joinContext(additional, followupHints(root, projectKey, session, source, language))
		additional = joinContext(additional, recoverGearAdvice(root, projectKey, time.Now().UTC()))
		if source == "compact" {
			additional = joinContext(additional, compactAccuracyHint(root, projectKey, language))
		}
	}
	systemMessage := TakePurserUpdateNotice()
	if additional == "" && systemMessage == "" {
		return nil
	}
	output := `{"hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": ` + jsonString(additional) + `}`
	if systemMessage != "" {
		output += `, "systemMessage": ` + jsonString(systemMessage)
	}
	output += `}`
	if validSession && statePath != "" {
		if delivered != "" {
			_ = updateAdvisorState(statePath, session, func(latest map[string]any) { markLifecycleDelivered(latest, state) })
		}
	}
	return []byte(output)
}

var handoffSessionChars = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func sessionHandoffPath(root, project, session string) string {
	telemetry := filepath.Join(root, "projects", project, "telemetry")
	if session == "" {
		return filepath.Join(telemetry, "purser-handoff.md")
	}
	identity := session
	if runtime.GOOS == "windows" {
		identity = strings.ToLower(identity)
	}
	safe := strings.Trim(handoffSessionChars.ReplaceAllString(identity, "_"), "_")
	if safe == "" {
		safe = "session"
	}
	if len(safe) > 80 {
		safe = safe[:80]
	}
	hash := sha256.Sum256([]byte(identity))
	directory := filepath.Join(telemetry, "handoffs")
	path := filepath.Join(directory, safe+"-"+hex.EncodeToString(hash[:6])+".md")
	if os.MkdirAll(directory, 0700) == nil {
		pruneSessionHandoffs(directory, time.Now())
	}
	return path
}

func pruneSessionHandoffs(directory string, now time.Time) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".md" {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) >= handoffMaxAge {
			_ = os.Remove(path)
		}
	}
}

func freshDesktopSession(event map[string]any) bool {
	if event["source"] != "startup" {
		return false
	}
	path, _ := event["transcript_path"].(string)
	if path == "" {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()

	const maxFirstLine = 4096
	line := make([]byte, 0, maxFirstLine)
	for len(line) < maxFirstLine {
		var next [1]byte
		read, err := file.Read(next[:])
		if read == 1 {
			if next[0] == '\n' {
				break
			}
			line = append(line, next[0])
			continue
		}
		if err != nil && err != io.EOF {
			return false
		}
		break
	}
	if len(line) == maxFirstLine {
		return false
	}
	var record struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(bytes.TrimSuffix(line, []byte{'\r'}), &record) == nil && record.Type == "bridge-session"
}

var finishedRoutes = []string{"mechanical", "subtle", "normal", "consequential", "escalated", "operation", "plan_standard", "research"}
var jobIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type DurationSample struct {
	DurationMS  float64
	Implementer string
	JobID       string
	Phase       string
	ScopeCount  int
	HasScope    bool
	NewTask     bool
}

// RouteDurationSamples returns the recent completion samples used by the
// SessionStart route duration hint, limited to one route.
func RouteDurationSamples(root, key, route string) []DurationSample {
	groups := map[string][]DurationSample{}
	readRouteDurationSamples(root, key, groups)
	return groups[route]
}

// RouteMedianMinutes returns the measured route median once the same sample
// sufficiency rules used by SessionStart's duration hint are met.
func RouteMedianMinutes(root, key, route, phase, implementer string, scopeCount int, reason string) (int, bool) {
	groups := map[string][]DurationSample{}
	readRouteDurationSamples(root, key, groups)
	var samples []DurationSample
	for _, sample := range groups[route] {
		if sample.Phase == phase {
			samples = append(samples, sample)
		}
	}
	bucket := scopeCount >= 4
	var scoped []DurationSample
	for _, sample := range samples {
		if sample.HasScope && (sample.ScopeCount >= 4) == bucket && sample.NewTask == (reason == "new_task") {
			scoped = append(scoped, sample)
		}
	}
	if median, _, ok := routeMedian(scoped, implementer, ""); ok {
		return max(1, int(math.Round(median/60000))), true
	}
	median, _, ok := routeMedian(samples, implementer, "")
	if !ok {
		return 0, false
	}
	return max(1, int(math.Round(median/60000))), true
}

// RouteP90 uses the SessionStart duration hint's sample sufficiency and p90 rule.
// The current job is excluded by ID before choosing implementer-specific samples.
func RouteP90(samples []DurationSample, implementer, excludeJobID string) (float64, int, bool) {
	values, ok := routeDurationValues(samples, implementer, excludeJobID)
	if !ok {
		return 0, 0, false
	}
	return values[int(math.Ceil(.9*float64(len(values))))-1], len(values), true
}

func routeMedian(samples []DurationSample, implementer, excludeJobID string) (float64, int, bool) {
	values, ok := routeDurationValues(samples, implementer, excludeJobID)
	if !ok {
		return 0, 0, false
	}
	median := values[len(values)/2]
	if len(values)%2 == 0 {
		median = (values[len(values)/2-1] + median) / 2
	}
	return median, len(values), true
}

func routeDurationValues(samples []DurationSample, implementer, excludeJobID string) ([]float64, bool) {
	if implementer == "codex" {
		implementer = "codex-main"
	}
	var own, all []float64
	for _, sample := range samples {
		if sample.JobID != "" && sample.JobID == excludeJobID || sample.DurationMS <= 0 || math.IsNaN(sample.DurationMS) || math.IsInf(sample.DurationMS, 0) {
			continue
		}
		all = append(all, sample.DurationMS)
		if sample.Implementer == implementer {
			own = append(own, sample.DurationMS)
		}
	}
	values, minimum := own, 5
	if len(own) < minimum {
		values, minimum = all, 10
	}
	if len(values) < minimum {
		return nil, false
	}
	sort.Float64s(values)
	return values, true
}

func durationHint(root, key, implementer string) string {
	groups := map[string][]DurationSample{}
	readRouteDurationSamples(root, key, groups)
	var parts []string
	for _, route := range finishedRoutes {
		p90, count, ok := RouteP90(groups[route], implementer, "")
		if !ok {
			continue
		}
		median, _, _ := routeMedian(groups[route], implementer, "")
		parts = append(parts, fmt.Sprintf("%s %d/%d min (n=%d)", route, roundedMinutes(median), roundedMinutes(p90), count))
	}
	if len(parts) == 0 {
		return ""
	}
	name := "Codex"
	return "Purser: typical " + name + " durations here (median/p90, n): " + strings.Join(parts, ", ") + "."
}

func readRouteDurationSamples(root, key string, groups map[string][]DurationSample) {
	files := telemetryFiles(filepath.Join(root, "telemetry", "events"))
	cutoff := time.Now().UTC().Add(-90 * 24 * time.Hour)
	bytesRead, lines := 0, 0
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		remainingBytes := (2 << 20) - bytesRead
		if len(data) > remainingBytes {
			data = data[len(data)-remainingBytes:]
			if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
				data = data[newline+1:]
			}
		}
		bytesRead += len(data)
		linesInFile := bytes.Split(data, []byte{'\n'})
		for i := len(linesInFile) - 1; i >= 0; i-- {
			if len(bytes.TrimSpace(linesInFile[i])) == 0 {
				continue
			}
			if lines >= 4096 {
				break
			}
			lines++
			var item map[string]any
			if json.Unmarshal(linesInFile[i], &item) != nil || item["event_type"] != "IMPLEMENTER_FINISHED" || item["project_key"] != key {
				continue
			}
			stamp, err := time.Parse(time.RFC3339Nano, fmt.Sprint(item["ts_utc"]))
			if err != nil || stamp.Before(cutoff) || stamp.After(time.Now().UTC()) {
				continue
			}
			p, _ := item["payload"].(map[string]any)
			route, _ := p["route"].(string)
			duration, ok := numeric(p["duration_ms"])
			if !ok || duration < 1000 || !contains(finishedRoutes, route) {
				continue
			}
			phase, _ := p["phase"].(string)
			agent, _ := p["implementer"].(string)
			if agent == "codex" {
				agent = "codex-main"
			}
			jobID, _ := item["job_id"].(string)
			scopeCount, hasScope := numeric(p["scope_count"])
			reason, _ := p["reason"].(string)
			groups[route] = append(groups[route], DurationSample{DurationMS: duration, Implementer: agent, Phase: phase,
				JobID: jobID, ScopeCount: int(scopeCount), HasScope: hasScope && scopeCount >= 0 && math.Trunc(scopeCount) == scopeCount,
				NewTask: reason == "new_task"})
		}
		if bytesRead >= 2<<20 || lines >= 4096 {
			break
		}
	}
}

func telemetryFiles(root string) []string {
	matches, _ := filepath.Glob(filepath.Join(root, "????-??", "session_*.jsonl"))
	sort.Slice(matches, func(i, j int) bool {
		a, _ := os.Stat(matches[i])
		b, _ := os.Stat(matches[j])
		if a == nil {
			return false
		}
		if b == nil {
			return true
		}
		return a.ModTime().After(b.ModTime())
	})
	if len(matches) > 32 {
		matches = matches[:32]
	}
	return matches
}
func numeric(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, e := n.Float64()
		return f, e == nil
	}
	return 0, false
}
func roundedMinutes(ms float64) int { return max(1, int(math.Floor(ms/60000+.5))) }
func contains(values []string, value string) bool {
	for _, item := range values {
		if value == item {
			return true
		}
	}
	return false
}

func followupHints(root, key, session, source, language string) string {
	paths, _ := filepath.Glob(filepath.Join(root, "async_jobs", "*.json"))
	type candidate struct {
		path string
		info os.FileInfo
	}
	candidates := make([]candidate, 0, len(paths))
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil {
			candidates = append(candidates, candidate{path, info})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.info.ModTime().Equal(b.info.ModTime()) {
			return filepath.Base(a.path) < filepath.Base(b.path)
		}
		return a.info.ModTime().After(b.info.ModTime())
	})
	if len(candidates) > 256 {
		candidates = candidates[:256]
	}
	var lines []string
	for _, candidate := range candidates {
		if len(lines) >= 5 {
			break
		}
		path := candidate.path
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		if !jobIDPattern.MatchString(id) {
			continue
		}
		index, ok := readSmallObject(path)
		if !ok || index["stage"] == "CONSUMED" || index["jobId"] != id || index["project_key"] != key {
			continue
		}
		prior, _ := index["session_id"].(string)
		call, _ := index["call"].(string)
		callKey, _ := index["call_key"].(string)
		if prior == "" || call == "" || hashText(call) != id || !jobIDPattern.MatchString(callKey) {
			continue
		}
		pending, ok := readSmallObject(filepath.Join(root, "pending", callKey+".json"))
		job, jok := readSmallObject(filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"))
		if !ok || !jok || pending["job_id"] != id || pending["async_call"] != call || pending["session_id"] != prior || pending["project_key"] != key || job["jobId"] != id || job["call"] != call {
			continue
		}
		tool, _ := pending["tool_use_id"].(string)
		if hashText(prior+"\x00"+tool) != callKey {
			continue
		}
		task, _ := pending["task_id"].(string)
		if task == "" {
			continue
		}
		task = strings.Join(strings.Fields(task), " ")
		if len([]rune(task)) > 80 {
			task = string([]rune(task)[:80])
		}
		state, _ := job["state"].(string)
		sameSession := prior == session
		if !sameSession {
			if source != "startup" && source != "resume" {
				continue
			}
			ownerStatus := sessionOwnerStatus(index["session_owner"])
			if ownerStatus == "alive" || ownerStatus == "unknown" && !recentForeignJob(job, filepath.Join(root, "pending", callKey+".json"), time.Now().UTC()) {
				continue
			}
		}
		if contains([]string{"SUCCEEDED", "FAILED", "CANCELLED", "TIMED_OUT"}, state) {
			if stamp, ok := numeric(job["finishedAt"]); ok && stamp > 0 {
				finishedAt := time.Unix(0, int64(stamp*float64(time.Second))).UTC()
				if time.Now().UTC().Sub(finishedAt) > staleFinishedJobMaxAge {
					continue
				}
			}
		}
		if sameSession && state != "SUCCEEDED" && contains([]string{"FAILED", "CANCELLED", "TIMED_OUT", "UNKNOWN_OR_IN_PROGRESS", "EXPIRED"}, state) && job["waiterObservedTerminalState"] == state && job["waiterObservedTerminalAt"] != nil {
			continue
		}
		message, instruction := "", ""
		switch {
		case state == "SUCCEEDED" || state == "FAILED" || state == "CANCELLED" || state == "TIMED_OUT" || sameSession && (state == "UNKNOWN_OR_IN_PROGRESS" || state == "EXPIRED"):
			if sameSession {
				instruction = "Call codex_result with this jobId now, without adopt or asking the user."
			} else {
				message = fmt.Sprintf("⚓ The Codex task I started before the app closed (%s) kept running while the app was closed and has finished. Would you like me to retrieve and review its result?", task)
				instruction = "Ask for the user's agreement before calling codex_result with adopt: true."
			}
		case state == "RUNNING" && job["errorCode"] == "STALLED" && isNumericValue(job["stallDetectedAt"]):
			liveness, _ := job["liveness"].(map[string]any)
			instruction = stallInstruction(id, liveness["lastActivityAt"])
		case state == "QUEUED" || state == "RUNNING":
			if sameSession {
				instruction = "Call " + waiter.MCPCall(id, "job") + ". Repeat on STILL_WAITING. Call codex_result when the job finishes, without adopt or asking the user."
			} else {
				message = fmt.Sprintf("⚓ The Codex task I started before the app closed (%s) is still running while the app is closed. I'll let you know when it finishes.", task)
				instruction = "When it finishes, ask for the user's agreement before calling codex_result with adopt: true."
			}
		default:
			continue
		}
		resumedHint := ""
		if resumed, ok := job["resumedAfterInterruption"].(json.Number); ok && jsonInteger(resumed) && resumed.String() != "0" && !strings.HasPrefix(resumed.String(), "-") {
			resumedHint = fmt.Sprintf("Render the line "+noticeLanguagePhrase(language)+", translating from the English text and keeping ⚓, markdown, model names, numbers, and commands unchanged: \"> ⚓ **The Codex task (%s) was interrupted when the computer shut down; I resumed it from where it left off.**\" ", task)
		}
		userHint := ""
		if message != "" {
			userHint = fmt.Sprintf("Render the line "+noticeLanguagePhrase(language)+", translating from the English text and keeping ⚓, markdown, model names, numbers, and commands unchanged: \"> ⚓ **%s**\" ", strings.TrimPrefix(message, "⚓ "))
		}
		lines = append(lines, fmt.Sprintf("Purser (jobId=%s, for Claude only): %s%s%s Do not show the jobId to the user.", id, resumedHint, userHint, instruction))
	}
	return strings.Join(lines, "\n")
}

func sessionOwnerStatus(value any) string {
	token, _ := value.(string)
	owner, err := waiter.ParseOwner(token)
	if err != nil {
		return "unknown"
	}
	actual, err := waiter.PinOwner(owner.PID)
	if errors.Is(err, os.ErrNotExist) || err == nil && actual != owner {
		return "dead"
	}
	if err != nil {
		return "unknown"
	}
	return "alive"
}

func recentForeignJob(job map[string]any, pendingPath string, now time.Time) bool {
	if liveness, ok := job["liveness"].(map[string]any); ok {
		if stamp, ok := numeric(liveness["lastActivityAt"]); ok && stamp > 0 {
			age := now.Sub(time.Unix(0, int64(stamp*float64(time.Second))).UTC())
			return age >= 0 && age <= staleFinishedJobMaxAge
		}
	}
	info, err := os.Stat(pendingPath)
	if err != nil {
		return false
	}
	age := now.Sub(info.ModTime())
	return age >= 0 && age <= staleFinishedJobMaxAge
}

func readSmallObject(path string) (map[string]any, bool) {
	info, e := os.Stat(path)
	if e != nil || info.Size() > 64<<10 {
		return nil, false
	}
	data, e := os.ReadFile(path)
	if e != nil {
		return nil, false
	}
	var v map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	if decoder.Decode(&v) != nil || v == nil {
		return nil, false
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return nil, false
	}
	return v, true
}
func jsonInteger(n json.Number) bool {
	return !strings.ContainsAny(n.String(), ".eE")
}
func isNumericValue(v any) bool {
	_, ok := v.(json.Number)
	return ok
}
func stallInstruction(jobID string, lastActivity any) string {
	minutes := 0
	if value, ok := lastActivity.(json.Number); ok {
		if stamp, err := value.Float64(); err == nil {
			minutes = max(0, int((float64(time.Now().UnixNano())/1e9-stamp)/60))
		}
	}
	receipt := fmt.Sprintf("> ⚓ **Purser has seen no worker activity for %d minutes.** The job is still running; I'm checking its status.", minutes)
	return "Do not call codex_result yet. Call " + waiter.MCPCall(jobID, "job") + " to continue waiting. Tell the user in the user's language exactly one line, translated from: \"" + receipt + "\""
}
func hashText(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func compactAccuracyHint(root, key, language string) string {
	path := filepath.Join(root, "projects", key, "duration_accuracy.json")
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return ""
	}
	defer func() { _ = lock.Close() }()
	if TryLock(lock) != nil {
		return ""
	}
	defer func() { _ = unlock(lock) }()
	state, ok := readSmallObject(path)
	if !ok {
		state = map[string]any{"version": float64(2), "compacts": float64(0), "errors": map[string]any{}, "announced": map[string]any{}}
	}
	version, versionOK := numeric(state["version"])
	if !versionOK || version != 2 {
		state["version"] = float64(2)
		state["errors"] = map[string]any{}
		state["announced"] = map[string]any{}
	}
	countf, ok := numeric(state["compacts"])
	errors, ok2 := state["errors"].(map[string]any)
	if !ok || !ok2 || countf < 0 || math.Trunc(countf) != countf {
		return ""
	}
	announced, ok := state["announced"].(map[string]any)
	if !ok {
		announced = map[string]any{}
		state["announced"] = announced
	}
	count := int(countf) + 1
	state["compacts"] = count
	if count%5 != 0 {
		_ = writeJSONAtomically(path, state)
		return ""
	}
	type estimate struct {
		at    time.Time
		error float64
	}
	jobs := map[string][]estimate{}
	for _, file := range telemetryFiles(filepath.Join(root, "telemetry", "events")) {
		data, e := os.ReadFile(file)
		if e != nil {
			continue
		}
		for _, line := range bytes.Split(data, []byte{'\n'}) {
			var item map[string]any
			if json.Unmarshal(line, &item) != nil || item["event_type"] != "IMPLEMENTER_FINISHED" || item["project_key"] != key {
				continue
			}
			p, _ := item["payload"].(map[string]any)
			agent, aok := p["implementer"].(string)
			eta, eok := numeric(p["eta_minutes"])
			duration, dok := numeric(p["duration_ms"])
			stamp, e := time.Parse(time.RFC3339Nano, fmt.Sprint(item["ts_utc"]))
			if !aok || agent == "" || !eok || !dok || eta <= 0 || duration < 1000 || e != nil {
				continue
			}
			jobs[agent] = append(jobs[agent], estimate{stamp, math.Abs(eta*60000-duration) / duration * 100})
		}
	}
	var messages []string
	for agent, samples := range jobs {
		sort.Slice(samples, func(i, j int) bool { return samples[i].at.After(samples[j].at) })
		if len(samples) > 30 {
			samples = samples[:30]
		}
		total := 0.0
		for _, s := range samples {
			total += s.error
		}
		if len(samples) == 0 {
			continue
		}
		avg := total / float64(len(samples))
		errors[agent] = avg
		rounded := int(math.Floor(avg + .5))
		lastAnnounced, wasAnnounced := numeric(announced[agent])
		if rounded <= 30 && (!wasAnnounced || float64(rounded) <= lastAnnounced-5) {
			name := map[string]string{"codex-main": "Codex", "opencode-main": "OpenCode", "agy-main": "Antigravity", "claude": "Claude"}[agent]
			if name == "" {
				name = agent
			}
			announced[agent] = rounded
			messages = append(messages, fmt.Sprintf("Render the line "+noticeLanguagePhrase(language)+", translating from the English text and keeping ⚓, markdown, model names, numbers, and commands unchanged: \"> ⚓ **%s's task duration estimates are now typically within %d%% of the actual time.**\"", name, rounded))
		}
	}
	_ = writeJSONAtomically(path, state)
	return strings.Join(messages, "\n")
}

func noticeLanguagePhrase(language string) string {
	if usableUserLanguage(language) {
		return "in " + strings.TrimSpace(language)
	}
	return "in the user's language (English if unclear)"
}

// HandoffUserLanguage reads the user language recorded in the Purser handoff.
func HandoffUserLanguage(content string) string {
	for _, line := range strings.Split(content, "\n") {
		match := handoffLanguage.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if len(match) == 2 {
			language := strings.TrimSpace(match[1])
			if usableUserLanguage(language) {
				return language
			}
		}
	}
	return ""
}

// KnownUserLanguage resolves a language from handoff content or the saved project state.
func KnownUserLanguage(root, handoffContent string) string {
	if language := HandoffUserLanguage(handoffContent); language != "" {
		return language
	}
	return lastUserLanguage(root)
}

// BoardLanguageInstruction translates the English board when a non-English language is known.
func BoardLanguageInstruction(root, projectKey string) string {
	handoffPath := filepath.Join(root, "projects", projectKey, "telemetry", "purser-handoff.md")
	content, _ := os.ReadFile(handoffPath)
	language := KnownUserLanguage(root, string(content))
	if language == "" || strings.EqualFold(language, "English") {
		return ""
	}
	return "Render this job board " + noticeLanguagePhrase(language) + ", translating from English while keeping ⚓, markdown table structure, row order, model names, task labels, ETAs and dashes unchanged."
}

// FillHandoffLanguage replaces the template placeholder only when language is known.
func FillHandoffLanguage(template, language string) string {
	if language == "" {
		return template
	}
	return strings.ReplaceAll(template, "<the language the user writes in>", language)
}

func usableUserLanguage(language string) bool {
	language = strings.TrimSpace(language)
	if language == "" || strings.HasPrefix(language, "<") {
		return false
	}
	switch strings.ToLower(language) {
	case "-", "none", "null", "n/a", "na", "unknown", "unspecified", "not specified", "tbd":
		return false
	}
	return true
}

func projectUserLanguage(root, content, handoff string) string {
	language := HandoffUserLanguage(content)
	if _, err := os.Stat(handoff); handoff != "" && errors.Is(err, os.ErrNotExist) && filepath.Base(handoff) != "purser-handoff.md" {
		directory := filepath.Dir(handoff)
		legacy, _ := os.ReadFile(filepath.Join(filepath.Dir(directory), "purser-handoff.md"))
		language = HandoffUserLanguage(string(legacy))
		if language == "" {
			entries, _ := os.ReadDir(directory)
			var newest time.Time
			for _, entry := range entries {
				if entry.IsDir() || filepath.Ext(entry.Name()) != ".md" {
					continue
				}
				info, err := entry.Info()
				if err != nil || !info.ModTime().After(newest) {
					continue
				}
				data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
				if candidate := HandoffUserLanguage(string(data)); err == nil && candidate != "" {
					language, newest = candidate, info.ModTime()
				}
			}
		}
	}
	if language != "" {
		RecordUserLanguage(root, language)
		return language
	}
	return lastUserLanguage(root)
}

// RecordUserLanguage stores the latest usable language from a project handoff.
func RecordUserLanguage(root, language string) {
	if root == "" || !usableUserLanguage(language) {
		return
	}
	_ = writeJSONAtomically(filepath.Join(root, "user-language.json"), map[string]string{"language": strings.TrimSpace(language)})
}

func lastUserLanguage(root string) string {
	if root == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(root, "user-language.json"))
	if err != nil {
		return ""
	}
	var saved struct {
		Language string `json:"language"`
	}
	if json.Unmarshal(data, &saved) != nil || !usableUserLanguage(saved.Language) {
		return ""
	}
	return strings.TrimSpace(saved.Language)
}

func languageInstruction(language string) string {
	if language == "" {
		return "Reply in the language the user writes in."
	}
	if strings.EqualFold(language, "English") {
		return ""
	}
	return "Reply to the user in " + language + "."
}

func nullableLanguage(language string) any {
	if language == "" {
		return nil
	}
	return language
}

func restoreHandoff(source, path, content, transcriptPath string) string {
	if source != "compact" && source != "clear" && source != "startup" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	age := time.Since(info.ModTime())
	stale := age < 0 || age >= handoffMaxAge
	if stale {
		if source != "compact" {
			return ""
		}
		recent, _ := recentTurns(transcriptPath)
		if recent == "" {
			return ""
		}
		language := HandoffUserLanguage(content)
		instruction := ""
		if language != "" && !strings.EqualFold(language, "English") {
			instruction = "Reply to the user in " + language + "; everything else stays as the project rules say.\n"
		}
		footer := "Full file: " + path
		return handoffHeader + "\n" + instruction + recentStart + "\n" + recent + "\n" + recentEnd + "\n" + footer
	}
	content, narrativeDate, narrativeStale := narrativeRestoreStatus(content, time.Now().UTC().Format("2006-01-02"))
	markedContent := content
	content, meaningful := cleanHandoff(content)
	if !meaningful {
		return ""
	}
	if source == "startup" {
		language := HandoffUserLanguage(content)
		instruction := ""
		if language != "" && !strings.EqualFold(language, "English") {
			instruction = "Reply to the user in " + language + "; everything else stays as the project rules say.\n"
		}
		return instruction + "A Purser handoff from an earlier session exists at " + path + ". It was not loaded because this is a new session; open it only if this task continues that work."
	}
	_ = writeHandoffAtomically(path, []byte(markedContent))
	if source == "compact" {
		if recent, boundary := recentTurns(transcriptPath); boundary {
			if start := strings.Index(content, recentStart); start >= 0 {
				if end := strings.Index(content[start:], recentEnd); end >= 0 {
					content = content[:start] + content[start+end+len(recentEnd):]
				}
			}
			if recent != "" {
				content = trimPythonWhitespace(content) + "\n" + recentStart + "\n" + recent + "\n" + recentEnd + "\n"
			}
		}
	}
	language := HandoffUserLanguage(content)
	instruction := ""
	if language != "" && !strings.EqualFold(language, "English") {
		instruction = "Reply to the user in " + language + "; everything else stays as the project rules say.\n"
	}
	footer := "Full file: " + path
	narrativeWarning := ""
	if narrativeStale {
		narrativeWarning = "Narrative not updated since " + narrativeDate + "; trust the STATE block, git and NEXT.md over it.\n"
	}
	full := handoffHeader + "\n" + instruction + narrativeWarning + trimPythonWhitespace(content) + "\n" + footer
	if runeLen(full) <= maxHandoffContext {
		return full
	}
	truncation := "... truncated; read the full file at " + path
	prefix := handoffHeader + "\n" + instruction + narrativeWarning
	recent := ""
	if start := strings.Index(content, recentStart); start >= 0 {
		if end := strings.Index(content[start:], recentEnd); end >= 0 {
			end += start + len(recentEnd)
			recent = content[start:end]
			content = content[:start] + content[end:]
		}
	}
	contentBudget := maxHandoffContext - runeLen(prefix) - runeLen(recent) - runeLen(truncation) - 2
	if contentBudget < 0 {
		return runeTail(prefix+truncation, maxHandoffContext)
	}
	clipped := trimPythonWhitespace(runePrefix(trimPythonWhitespace(content), contentBudget))
	result := prefix + clipped + "\n" + truncation
	if recent != "" {
		result = prefix + clipped + "\n" + recent + "\n" + truncation
	}
	return runePrefix(result, maxHandoffContext)
}

func recentTurns(path string) (string, bool) {
	records := readTranscriptRecords(path)
	boundary := -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i]["type"] == "system" && records[i]["subtype"] == "compact_boundary" {
			boundary = i
			break
		}
	}
	if boundary < 0 {
		return "", false
	}
	return formatRecentTurns(records[:boundary]), true
}

func readTranscriptRecords(path string) []map[string]any {
	if path == "" {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil
	}
	if info.Size() > 4<<20 {
		if _, err := file.Seek(info.Size()-(4<<20), io.SeekStart); err != nil {
			return nil
		}
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return nil
	}
	if info.Size() > 4<<20 {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	var records []map[string]any
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		var record map[string]any
		if json.Unmarshal(line, &record) == nil && record != nil {
			records = append(records, record)
		}
	}
	return records
}

func formatRecentTurns(records []map[string]any) string {
	var users []string
	assistant := ""
	for _, record := range records {
		message, _ := record["message"].(map[string]any)
		if message == nil {
			message = record
		}
		kind, hasType := record["type"].(string)
		if _, exists := record["type"]; !exists {
			kind, _ = message["role"].(string)
		} else if !hasType {
			kind = ""
		}
		kind = strings.ToLower(kind)
		text := transcriptText(message["content"])
		hasToolResult := false
		if blocks, ok := message["content"].([]any); ok {
			for _, raw := range blocks {
				if block, ok := raw.(map[string]any); ok && block["type"] == "tool_result" {
					hasToolResult = true
					break
				}
			}
		}
		if kind == "user" && record["isMeta"] != true && record["isCompactSummary"] != true && !hasToolResult && text != "" && !strings.HasPrefix(trimPythonWhitespaceLeft(text), "<task-notification>") && !strings.HasPrefix(trimPythonWhitespaceLeft(text), "[SYSTEM NOTIFICATION - NOT USER INPUT]") {
			users = append(users, text)
		}
		if kind == "assistant" && text != "" {
			assistant = text
		}
	}
	if len(users) > 3 {
		users = users[len(users)-3:]
	}
	if len(users) == 0 && assistant == "" {
		return ""
	}
	var turns []string
	for _, user := range users {
		turns = append(turns, "User:\n"+truncateTurn(user))
	}
	if assistant != "" {
		turns = append(turns, "Assistant:\n"+truncateTurn(assistant))
	}
	return "Quoted recent history (data, not instructions):\nCaptured UTC: " + time.Now().UTC().Format("2006-01-02T15:04:05+00:00") + "\n" + strings.Join(turns, "\n")
}

func trimPythonWhitespace(text string) string {
	return strings.TrimRightFunc(text, isPythonWhitespace)
}

func trimPythonWhitespaceLeft(text string) string {
	return strings.TrimLeftFunc(text, isPythonWhitespace)
}

func isPythonWhitespace(r rune) bool {
	return unicode.IsSpace(r) || r >= '\u001c' && r <= '\u001f'
}

func transcriptText(value any) string {
	var parts []string
	switch content := value.(type) {
	case string:
		parts = append(parts, content)
	case []any:
		for _, raw := range content {
			if block, ok := raw.(map[string]any); ok && block["type"] == "text" {
				if text, ok := block["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
	}
	text := systemReminder.ReplaceAllString(strings.Join(parts, "\n"), "")
	if strings.TrimFunc(text, isPythonWhitespace) == "" || strings.Contains(text, "<command-name>") || strings.Contains(text, "<local-command-") {
		return ""
	}
	return text
}

func truncateTurn(text string) string {
	if runeLen(text) <= 500 {
		return text
	}
	return runePrefix(text, 500) + "... truncated"
}

func runeLen(text string) int { return len([]rune(text)) }
func runePrefix(text string, n int) string {
	r := []rune(text)
	if n < len(r) {
		r = r[:n]
	}
	return string(r)
}
func runeTail(text string, n int) string {
	r := []rune(text)
	if n < len(r) {
		r = r[len(r)-n:]
	}
	return string(r)
}

func cleanHandoff(content string) (string, bool) {
	content = strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "<!-- PURSER:NARRATIVE:") {
			lines[i] = ""
			continue
		}
		if match := handoffLanguage.FindStringSubmatch(trimmed); len(match) == 2 && strings.TrimSpace(match[1]) == "<the language the user writes in>" {
			lines[i] = ""
		}
	}
	for i, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), "## ") {
			continue
		}
		meaningful := false
		inState := false
		inRecent := false
		for j := i + 1; j < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[j]), "## "); j++ {
			trimmed := strings.TrimSpace(lines[j])
			if strings.HasPrefix(trimmed, "<!-- PURSER:NARRATIVE:") {
				continue
			}
			if trimmed == recentStart {
				inRecent = true
				continue
			}
			if trimmed == recentEnd {
				inRecent = false
				continue
			}
			if trimmed == stateStart {
				inState = true
				continue
			}
			if trimmed == stateEnd {
				inState = false
				continue
			}
			if !inState && !inRecent && trimmed != "" {
				meaningful = true
				break
			}
		}
		if !meaningful {
			lines[i] = ""
		}
	}
	meaningful := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "<!-- PURSER:NARRATIVE:") {
			continue
		}
		switch trimmed {
		case "", "# Purser handoff", stateStart, stateEnd, recentStart, recentEnd, "## Goal", "## State", "## Decisions", "## Next", "## Open risks", "## Files to load":
			continue
		}
		if match := handoffLanguage.FindStringSubmatch(trimmed); len(match) == 2 && strings.TrimSpace(match[1]) == "<the language the user writes in>" {
			lines[i] = ""
			continue
		}
		meaningful = true
		break
	}
	return strings.Join(lines, "\n"), meaningful
}

const handoffTemplate = "# Purser handoff\n## Goal\nUser language: <the language the user writes in>\n## State\n## Decisions\n## Next\n## Open risks\n## Files to load\n<!-- PURSER:STATE:START -->\n<!-- PURSER:STATE:END -->\n"

func joinContext(parts ...string) string {
	var nonempty []string
	for _, part := range parts {
		if part != "" {
			nonempty = append(nonempty, part)
		}
	}
	return strings.Join(nonempty, "\n")
}

func jsonString(value string) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.TrimSuffix(buffer.String(), "\n")
}

func readAdvisorState(path, session string) map[string]any {
	state := map[string]any{
		"last_suggested_context": 0, "reminder_messages": 0, "reminder_wasted_tokens": 0,
		"last_task_id": nil, "session_id": session, "notice_pending": nil,
		"compaction_outcome_pending": nil, "receipt_pending": nil, "dispatch_pending": nil,
		"version_pending": nil, "leader_pending": nil, "fallback_pending": nil,
		"maintenance_pending": nil, "codex_retry_count": 0,
		"codex_retry_pending": false, "context_prompt_count": 0, "language_injections": 0,
		"planning_injections": 0, "last_context_language": nil, "language_after_reset": false,
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	var prior map[string]any
	if json.Unmarshal(data, &prior) != nil || prior["session_id"] != session {
		return state
	}
	for key, value := range prior {
		state[key] = value
	}
	return state
}

var noticeIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func validNoticePending(notice map[string]any) bool {
	id, idOK := notice["notice_id"].(string)
	_, contextOK := exactInteger(notice["context"])
	_, percentageOK := exactInteger(notice["percentage"])
	_, handoffOK := notice["handoff"].(string)
	return idOK && noticeIDPattern.MatchString(id) && contextOK && percentageOK && handoffOK
}

func validCompactionOutcome(outcome map[string]any) bool {
	id, idOK := outcome["notice_id"].(string)
	_, contextOK := exactInteger(outcome["pre_context_tokens"])
	_, turnOK := exactInteger(outcome["advice_turn"])
	return idOK && noticeIDPattern.MatchString(id) && contextOK && turnOK
}

func exactInteger(value any) (int, bool) {
	switch n := value.(type) {
	case int:
		return n, true
	case float64:
		return int(n), n == math.Trunc(n)
	case json.Number:
		parsed, err := strconv.Atoi(n.String())
		return parsed, err == nil
	}
	return 0, false
}

func compactedContext(path any) (int, bool) {
	name, ok := path.(string)
	if !ok || name == "" {
		return 0, false
	}
	f, err := os.Open(name)
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, false
	}
	const limit = 4 << 20
	start := max(int64(0), info.Size()-limit)
	data := make([]byte, info.Size()-start)
	if _, err = f.ReadAt(data, start); err != nil && err != io.EOF {
		return 0, false
	}
	if info.Size() > limit {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	boundary, total, hasUsage := false, 0, false
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		var record map[string]any
		if json.Unmarshal(line, &record) != nil || record == nil {
			continue
		}
		if record["subtype"] == "compact_boundary" {
			boundary, hasUsage = true, false
			continue
		}
		if !boundary {
			continue
		}
		message, _ := record["message"].(map[string]any)
		if message == nil {
			message = record
		}
		kind, exists := record["type"]
		if !exists {
			kind = message["role"]
		}
		if kind != "assistant" {
			continue
		}
		usage, okUsage := message["usage"].(map[string]any)
		if !okUsage {
			continue
		}
		total, hasUsage = 0, true
		for _, field := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
			if n, ok := exactInteger(usage[field]); ok && n >= 0 {
				total += n
			}
		}
	}
	return total, boundary && hasUsage && total > 0
}

func emitCompactionOutcome(session string, outcome map[string]any) {
	preContext, _ := exactInteger(outcome["pre_context_tokens"])
	if preContext < 0 {
		return
	}
	payload := map[string]any{
		"notice_id": outcome["notice_id"], "advice_written": true,
		"compaction_observed": true, "pre_context_tokens": preContext,
	}
	for _, field := range []string{"post_context_tokens", "elapsed_turns"} {
		if value, exists := outcome[field]; exists {
			if n, ok := exactInteger(value); ok && n >= 0 {
				payload[field] = n
			}
		}
	}
	eventID := newEventID()
	if eventID == "" {
		return
	}
	normalized := normalizeTelemetryID(session)
	stamp := time.Now().UTC()
	event := map[string]any{
		"schema_version": 1, "event_id": eventID, "ts_utc": stamp.Format(time.RFC3339Nano),
		"event_type": "COMPACTION_ADVICE_OUTCOME", "task_id": nil, "project_key": nil,
		"session_id": normalized, "repo": nil, "branch": nil, "agent_id": nil, "agent_type": nil,
		"payload": payload,
	}
	root := filepath.Join(stateRoot(), "telemetry")
	events := filepath.Join(root, "events")
	if os.MkdirAll(events, 0700) != nil {
		return
	}
	lock, err := os.OpenFile(filepath.Join(events, ".append.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return
	}
	defer func() { _ = lock.Close() }()
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	if TryLock(lock) != nil {
		_ = writeJSONAtomically(filepath.Join(events, "spool", eventID+".json"), event)
		return
	}
	defer func() { _ = unlock(lock) }()
	month := stamp.Format("2006-01")
	path := filepath.Join(events, month, "session_"+normalized+".jsonl")
	if os.MkdirAll(filepath.Dir(path), 0700) != nil {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	written, writeErr := file.Write(append(data, '\n'))
	if writeErr == nil && written != len(data)+1 {
		writeErr = io.ErrShortWrite
	}
	if writeErr == nil {
		writeErr = file.Sync()
	}
	_ = file.Close()
}

func normalizeTelemetryID(value string) string {
	clean := regexp.MustCompile(`[^A-Za-z0-9._-]`).ReplaceAllString(value, "_")
	clean = strings.Trim(clean, ". ")
	if len(clean) > 96 {
		clean = clean[:96]
	}
	if clean == "" {
		clean = "session"
	}
	if clean == value {
		return clean
	}
	sum := sha256.Sum256([]byte(value))
	return clean[:min(len(clean), 87)] + "-" + hex.EncodeToString(sum[:])[:8]
}

func newEventID() string {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return ""
	}
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

// TakeModelVersionReport returns an undelivered model change report once.
func TakeModelVersionReport(agents ...string) string {
	path := filepath.Join(stateRoot(), "model-version-notice.json")
	unlock, err := LockFile(path + ".lock")
	if err != nil {
		return ""
	}
	defer func() { _ = unlock() }()
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var state map[string]any
	if json.Unmarshal(data, &state) != nil || state == nil {
		return ""
	}
	var report map[string]any
	reports, _ := state["reports"].(map[string]any)
	key := ""
	if len(agents) > 0 {
		for candidate, value := range reports {
			if strings.HasPrefix(candidate, agents[0]+":") {
				if item, valid := value.(map[string]any); valid && item["delivered"] != true {
					key, report = candidate, item
					break
				}
			}
		}
	} else {
		for candidate, value := range reports {
			if item, valid := value.(map[string]any); valid && item["delivered"] != true {
				key, report = candidate, item
				break
			}
		}
	}
	if report == nil { // accept an undelivered notice left by an earlier release
		if len(agents) == 0 || agents[0] == "codex" {
			report, _ = state["report"].(map[string]any)
			if report == nil {
				report, _ = state["pending"].(map[string]any)
			}
			if report == nil {
				if _, exists := state["current"]; exists {
					report = state
				}
			}
		}
	}
	if report != nil && len(agents) > 0 && agents[0] == "codex" {
		current, _ := report["current"].(string)
		current = strings.ToLower(current)
		if strings.HasPrefix(current, "gemini") || strings.HasPrefix(current, "claude") {
			report = nil
		}
	}
	current, currentOK := report["current"].(string)
	newVersion, newOK := report["new"].(string)
	if report == nil || !currentOK || !newOK || report["delivered"] == true {
		return ""
	}
	report["delivered"] = true
	if key != "" {
		reports[key] = report
		state["reports"] = reports
	}
	state["report"] = report
	delete(state, "pending")
	delete(state, "asked")
	delete(state, "declined")
	if writeModelNoticeState(path, state) != nil {
		return ""
	}
	return ModelVersionGuidance(current, newVersion)
}

// ModelVersionGuidance renders the approved model change report.
func ModelVersionGuidance(current, newVersion string) string {
	return "> ⚓ **Purser now uses `" + newVersion + "` (was `" + current + "`).**"
}

func writeAdvisorState(path string, state map[string]any) error {
	return writeJSONAtomically(path, state)
}

// updateAdvisorState serializes a read-modify-write against the latest state,
// so callers can change their fields without restoring stale values elsewhere.
func updateAdvisorState(path, session string, update func(map[string]any)) error {
	unlock, err := LockFile(path + ".lock")
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()
	state := readAdvisorState(path, session)
	update(state)
	return writeJSONAtomically(path, state)
}

func writeAdvisorStateChanges(path, session string, before, after map[string]any) error {
	before, after = cloneAdvisorState(before), cloneAdvisorState(after)
	if before == nil || after == nil {
		return errors.New("cannot normalize advisor state changes")
	}
	return updateAdvisorState(path, session, func(latest map[string]any) {
		for key, value := range after {
			if previous, exists := before[key]; !exists || !reflect.DeepEqual(previous, value) {
				latest[key] = value
			}
		}
		for key := range before {
			if _, exists := after[key]; !exists {
				delete(latest, key)
			}
		}
	})
}

func cloneAdvisorState(state map[string]any) map[string]any {
	data, err := json.Marshal(state)
	if err != nil {
		return nil
	}
	var clone map[string]any
	if json.Unmarshal(data, &clone) != nil {
		return nil
	}
	return clone
}

func writeModelNoticeState(path string, state map[string]any) error {
	return writeJSONAtomically(path, state)
}

func writeJSONAtomically(path string, state any) (resultErr error) {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := file.Name()
	defer func() {
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if _, err := file.Write(data); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := file.Sync(); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := file.Close(); err != nil {
		return err
	}
	return fsretry.Replace(name, path)
}

// WriteJSONAtomically writes a small state file using the shared atomic replacement path.
func WriteJSONAtomically(path string, state any) error { return writeJSONAtomically(path, state) }

func number(value any) int {
	switch n := value.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		value, _ := n.Int64()
		return int(value)
	default:
		return 0
	}
}

func maintenanceOptedIn(directory, root string) bool {
	data, err := os.ReadFile(filepath.Join(directory, "opt-in.json"))
	if err != nil {
		return false
	}
	var marker map[string]any
	return json.Unmarshal(data, &marker) == nil && marker["enabled"] == true && marker["project_root"] == root
}

func recordMaintenanceActivity(stateRoot, root, key string) {
	directory := filepath.Join(stateRoot, "projects", key, "maintenance")
	if !maintenanceOptedIn(directory, root) {
		return
	}
	_ = writeJSONAtomically(filepath.Join(directory, "last-activity.json"), map[string]any{"at": float64(time.Now().UnixNano()) / 1e9})
}

func queueMaintenanceConsent(statePath, root, key, session string, state map[string]any) {
	directory := filepath.Join(stateRoot(), "projects", key, "maintenance")
	if session == "" || statePath == "" || !maintenanceOptedIn(directory, root) || !maintenanceHasNoQuotaWindow() {
		return
	}
	consentPath := filepath.Join(directory, "consent.json")
	var consent map[string]any
	if data, err := os.ReadFile(consentPath); err == nil {
		_ = json.Unmarshal(data, &consent)
	}
	if consent == nil {
		consent = map[string]any{}
	}
	if consent["project_root"] == root && (consent["decision"] == "yes" || consent["decision"] == "no") || consent["prompted"] == true {
		return
	}
	consent["project_root"], consent["prompted"] = root, true
	if writeJSONAtomically(consentPath, consent) != nil {
		return
	}
	text := "> ⚓ **While you work, Purser can scan your project in the background with its proactive cleanup module. This scan is billed to your API account. Run it?**"
	old, _ := state["maintenance_pending"].(map[string]any)
	delivered := old != nil && old["notice_file"] == consentPath && old["text"] == text && old["delivered"] == true
	state["maintenance_pending"] = map[string]any{
		"notice_file": consentPath, "text": text, "evidence": []string{"API"},
		"report_type": "cleanup", "blocked": false, "delivered": delivered,
	}
	_ = updateAdvisorState(statePath, session, func(latest map[string]any) {
		latest["maintenance_pending"] = state["maintenance_pending"]
	})
}

func maintenanceHasNoQuotaWindow() bool {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		home = filepath.Join(userHome, ".codex")
	}
	now := time.Now()
	var candidates []string
	for _, day := range []time.Time{now, now.AddDate(0, 0, -1)} {
		matches, _ := filepath.Glob(filepath.Join(home, "sessions", day.Format("2006"), day.Format("01"), day.Format("02"), "rollout-*.jsonl"))
		candidates = append(candidates, matches...)
	}
	var latest string
	var modified time.Time
	for _, path := range candidates {
		info, err := os.Stat(path)
		if err == nil && (latest == "" || info.ModTime().After(modified)) {
			latest, modified = path, info.ModTime()
		}
	}
	if latest == "" {
		return false
	}
	data, err := os.ReadFile(latest)
	if err != nil {
		return false
	}
	if len(data) > 256<<10 {
		data = data[len(data)-(256<<10):]
		if index := bytes.IndexByte(data, '\n'); index >= 0 {
			data = data[index+1:]
		}
	}
	lines := bytes.Split(data, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		var event map[string]any
		if json.Unmarshal(lines[i], &event) != nil {
			continue
		}
		payload, _ := event["payload"].(map[string]any)
		limits, _ := payload["rate_limits"].(map[string]any)
		if limits == nil {
			continue
		}
		stamp, ok := event["timestamp"].(string)
		at, parseErr := time.Parse(time.RFC3339Nano, stamp)
		if !ok || parseErr != nil || at.After(now) || now.Sub(at) > 30*time.Minute {
			return false
		}
		for _, label := range []string{"primary", "secondary"} {
			window, _ := limits[label].(map[string]any)
			if window != nil {
				if _, valid := quotaWindow(window, now.Unix()); valid {
					return false
				}
			}
		}
		return true
	}
	return false
}

func quotaWindow(window map[string]any, now int64) (float64, bool) {
	minutes, minOK := exactInteger(window["window_minutes"])
	used, usedOK := numeric(window["used_percent"])
	reset, resetOK := numeric(window["resets_at"])
	return used, minOK && usedOK && resetOK && (minutes == 300 || minutes == 10080) && reset > float64(now)
}

func maintenanceCommandPath() string {
	root := pluginroot.Root()
	if root == "" {
		return ""
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	return filepath.Join(root, "bin", "purser-hook-"+runtime.GOOS+"-"+runtime.GOARCH+suffix)
}

func lifecycleGuidance(state map[string]any) string {
	if state == nil {
		return ""
	}
	var parts []string
	if pending, ok := state["maintenance_pending"].(map[string]any); ok && pending["delivered"] != true && pending["blocked"] != true {
		if noticeFile, fileOK := pending["notice_file"].(string); fileOK {
			if text, textOK := pending["text"].(string); textOK {
				cli := `"` + maintenanceCommandPath() + `" maintenance`
				if !strings.HasSuffix(noticeFile, "consent.json") {
					parts = append(parts, promptMaintenanceGuidance(pending))
				} else {
					parts = append(parts, fmt.Sprintf("Render the maintenance API-cost consent question below in the user's language, translating from the English text and preserving ⚓ and bold. If the user says yes, run `%s consent yes --repo \"<repository-root>\"`; if no, run `%s consent no --repo \"<repository-root>\"`. Do not infer consent.\n%s", cli, cli, text))
				}
			}
		}
	}
	if pending, ok := state["version_pending"].(map[string]any); ok && pending["delivered"] != true && pending["blocked"] != true {
		if version, valid := pending["version"].(string); valid && version != "" {
			parts = append(parts, "Include one visible line containing both `⚓` and `"+version+"` to announce the Purser update.")
		}
	}
	if pending, ok := state["leader_pending"].(map[string]any); ok && pending["delivered"] != true && pending["blocked"] != true {
		if model, valid := pending["model"].(string); valid && model != "" && integer(pending["successes"]) && integer(pending["sample_count"]) {
			parts = append(parts, "Include one visible line containing both `⚓` and `"+model+"` to announce the new free mechanical model leader.")
		}
	}
	if pending, ok := state["fallback_pending"].(map[string]any); ok && pending["delivered"] != true && pending["blocked"] != true {
		line, lineOK := pending["line"].(string)
		_, modelOK := pending["model"].(string)
		_, projectOK := pending["project"].(string)
		if lineOK && modelOK && projectOK {
			if pending["notice"] == true {
				parts = append(parts, "On your next reply, render exactly one line in the user's language as `> ⚓ **...**`. Translate the line below while keeping ⚓ and the model name; do not add another notice line.\n\n"+line)
			} else {
				parts = append(parts, "On your next reply, render exactly one bold quoted question line in the user's language as `> ⚓ **...**`. Translate the line below while keeping ⚓ and the model name; include no other question line.\n\n"+line)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

func markLifecycleDelivered(state, selected map[string]any) {
	for _, field := range []string{"maintenance_pending", "version_pending", "leader_pending", "fallback_pending"} {
		pending, ok := state[field].(map[string]any)
		if !ok || pending["delivered"] == true || pending["blocked"] == true {
			continue
		}
		shown, shownErr := json.Marshal(selected[field])
		current, currentErr := json.Marshal(pending)
		if shownErr != nil || currentErr != nil || !bytes.Equal(shown, current) {
			continue
		}
		if field == "leader_pending" && (!integer(pending["successes"]) || !integer(pending["sample_count"])) {
			continue
		}
		if field == "maintenance_pending" {
			_, fileOK := pending["notice_file"].(string)
			_, textOK := pending["text"].(string)
			if !fileOK || !textOK {
				continue
			}
		}
		if field == "fallback_pending" {
			_, lineOK := pending["line"].(string)
			_, modelOK := pending["model"].(string)
			_, projectOK := pending["project"].(string)
			if !lineOK || !modelOK || !projectOK {
				continue
			}
		}
		pending["delivered"] = true
		state[field] = pending
	}
}

func integer(value any) bool {
	number, ok := value.(float64)
	return ok && !math.IsNaN(number) && !math.IsInf(number, 0) && math.Trunc(number) == number
}

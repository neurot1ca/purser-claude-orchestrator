package contextio

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

const stopSuffix = "\n\nYour previous reply is already visible to the user: write only the lines requested above, without repeating any of its text."

var anchorLine = regexp.MustCompile(`(?m)^(?:\*\*⚓ .+\*\*|> ⚓ \*\*.+\*\*|\*\*> ⚓ \*\*.+\*\*\*\*)$`)

var stopTaskFinalizer func(root, session, transcriptPath string)
var stopBoardProvider func(root, projectKey string) (string, []string)

// SetStopTaskFinalizer registers the enforcement package's observational Stop finalizer.
func SetStopTaskFinalizer(finalize func(root, session, transcriptPath string)) {
	stopTaskFinalizer = finalize
}

// SetStopBoardProvider registers the delivery-time job board snapshot reader.
func SetStopBoardProvider(provider func(root, projectKey string) (string, []string)) {
	stopBoardProvider = provider
}

// Stop handles context lifecycle notices and the registered enforcement Stop finalizer.
func Stop(event map[string]any, started time.Time) []byte {
	repository := projectRoot(event)
	session := str(event["session_id"])
	if event["stop_hook_active"] != true && session != "" && stopTaskFinalizer != nil {
		defer func() {
			defer func() { _ = recover() }() // Finalization is observational and must not affect Stop.
			stopTaskFinalizer(stateRoot(), session, str(event["transcript_path"]))
		}()
	}
	if repository == "" || session == "" {
		stopTurn(event, started)
		return nil
	}
	records := readTranscriptRecords(str(event["transcript_path"]))
	latestUser := transcriptTurnStart(records)
	consultWake := false
	for _, record := range records[latestUser+1:] {
		if transcriptRecordType(record) == "user" && isConsultWakePrompt(transcriptMessageText(record)) {
			consultWake = true
			break
		}
	}
	if !consultWake {
		stopTurn(event, started)
	}
	path := filepath.Join(stateRoot(), "projects", repositoryProjectKey(repository), "telemetry", "compaction_advisor.json")
	state := readAdvisorState(path, session)
	baseline := cloneAdvisorState(state)
	persistChanges := func() error {
		err := writeAdvisorStateChanges(path, session, baseline, state)
		baseline = cloneAdvisorState(state)
		return err
	}
	for _, field := range []string{"notice_pending", "maintenance_pending", "receipt_pending", "dispatch_pending", "version_pending", "leader_pending", "fallback_pending"} {
		pending, ok := state[field].(map[string]any)
		if !ok || !validStopPending(field, pending) {
			state[field] = nil
		}
	}
	var turn []string
	for _, record := range records[latestUser+1:] {
		if transcriptRecordType(record) == "assistant" {
			recordMessage, _ := record["message"].(map[string]any)
			if recordMessage == nil {
				recordMessage = record
			}
			if text := transcriptText(recordMessage["content"]); text != "" {
				turn = append(turn, text)
			}
		}
	}
	message := ""
	if last, exists := event["last_assistant_message"]; exists {
		message = str(last)
	} else if len(turn) > 0 {
		message = turn[len(turn)-1]
	}
	if message == "" {
		for i := len(records) - 1; i > latestUser; i-- {
			if transcriptRecordType(records[i]) != "assistant" {
				continue
			}
			recordMessage, _ := records[i]["message"].(map[string]any)
			if recordMessage == nil {
				recordMessage = records[i]
			}
			message = transcriptText(recordMessage["content"])
			break
		}
	}
	questionTurn := assistantEndsWithQuestion(message)
	joined := strings.Join(turn, "\n")
	if message != "" && !strings.Contains(joined, message) {
		joined += "\n" + message
	}
	consultNotice := consultNotices(stateRoot(), repositoryProjectKey(repository), session, joined)
	changed := false
	clear := func(field string) { state[field] = nil; changed = true }
	if notice, ok := state["notice_pending"].(map[string]any); ok && validNoticePending(notice) {
		for _, line := range strings.Split(joined, "\n") {
			if strings.HasPrefix(line, "> ⚓") {
				clear("notice_pending")
				break
			}
		}
	}
	if pending, ok := state["maintenance_pending"].(map[string]any); ok {
		if evidence, ok := pending["evidence"].([]any); ok {
			for _, item := range evidence {
				if s := str(item); s != "" && strings.Contains(joined, s) {
					clear("maintenance_pending")
					confirmMaintenanceNotice(str(pending["notice_file"]))
					break
				}
			}
		}
	}
	if dispatch, ok := state["dispatch_pending"].(map[string]any); ok {
		lines, valid := dispatch["lines"].([]any)
		board, hasBoard := dispatch["board"].(string)
		if valid {
			all := true
			for _, line := range lines {
				if str(line) == "" || !strings.Contains(joined, str(line)) {
					all = false
				}
			}
			// Confirm the board independently of any still-missing dispatch lines.
			boardShown := hasBoard && boardDisplayed(joined, board)
			if boardShown {
				// Tail-relative indexes repeat once the bounded transcript reader rolls over.
				identity := fmt.Sprintf("%s\x00%d", str(event["transcript_path"]), latestUser)
				if latestUser >= 0 && str(records[latestUser]["uuid"]) != "" {
					identity = str(records[latestUser]["uuid"])
				}
				// Distinct assistant deliveries within one turn count independently;
				// a Stop retry observing the same delivery must not count it again.
				for _, record := range records[latestUser+1:] {
					if transcriptRecordType(record) != "assistant" || str(record["uuid"]) == "" {
						continue
					}
					content, _ := record["message"].(map[string]any)
					if content == nil {
						content = record
					}
					if boardDisplayed(transcriptText(content["content"]), board) {
						identity = str(record["uuid"])
					}
				}
				display := sha256.Sum256([]byte(session + "\x00" + identity))
				markBoardDisplayed(dispatch, hex.EncodeToString(display[:]))
			}
			if all && (!hasBoard || boardShown) {
				clear("dispatch_pending")
			}
		}
	}
	if pending, ok := state["version_pending"].(map[string]any); ok && str(pending["version"]) != "" && strings.Contains(joined, "⚓") && strings.Contains(joined, str(pending["version"])) {
		clear("version_pending")
		_ = writeJSONAtomically(filepath.Join(stateRoot(), "plugin-version.json"), map[string]any{"announced_version": pending["version"]})
	}
	if pending, ok := state["leader_pending"].(map[string]any); ok && str(pending["model"]) != "" {
		for _, line := range strings.Split(joined, "\n") {
			if strings.Contains(line, "⚓") && strings.Contains(line, str(pending["model"])) {
				clear("leader_pending")
				markLeaderAnnounced(str(pending["model"]))
				break
			}
		}
	}
	if pending, ok := state["fallback_pending"].(map[string]any); ok && fallbackAnchorShown(joined, str(pending["model"])) {
		markFallbackShown(str(pending["project"]), session)
		clear("fallback_pending")
	}
	if event["stop_hook_active"] == true {
		if changed {
			_ = persistChanges()
		}
		return nil
	}
	var retryReason string
	if latestUser >= 0 {
		if changed {
			_ = persistChanges()
		}
		if !questionTurn {
			retryReason = persistCodexRetry(path, session, codexRetryReason(records, latestUser, repository))
		}
		state = readAdvisorState(path, session)
		baseline = cloneAdvisorState(state)
	}
	var reasons []string
	kinds := map[string]bool{}
	add := func(kind, reason string) { reasons = append(reasons, reason); kinds[kind] = true }
	if consultNotice != "" {
		add("consult", consultNotice)
	}
	planReason := ""
	if latestUser >= 0 {
		if plans, err := ReconcilePlans(stateRoot(), repository); err == nil {
			type readyPlan struct {
				taskID     string
				count      int
				artifact   string
				milestones []string
			}
			byPlan := map[string]*readyPlan{}
			for _, plan := range plans {
				if plan.UserStopped || plan.Gate != "" {
					continue
				}
				for _, ready := range plan.ReadyMilestones {
					if planMilestoneDispatched(records, latestUser, plan.TaskID, milestoneNumber(ready.ID)) {
						continue
					}
					entry := byPlan[plan.TaskID]
					if entry == nil {
						entry = &readyPlan{taskID: plan.TaskID, count: len(plan.AcceptedMilestones), artifact: plan.ArtifactPath}
						byPlan[plan.TaskID] = entry
					}
					entry.milestones = append(entry.milestones, ready.ID)
				}
			}
			var eligible []string
			for _, plan := range byPlan {
				sort.Strings(plan.milestones)
				eligible = append(eligible, fmt.Sprintf("%s (%d accepted) %s#%s", plan.taskID, plan.count, plan.artifact, strings.Join(plan.milestones, ",")))
			}
			sort.Strings(eligible)
			readySet := strings.Join(eligible, "; ")
			reminded, _ := state["plan_ready_set_reminded"].(map[string]any)
			remindedUser, remindedUserOK := 0, false
			if reminded != nil {
				remindedUser, remindedUserOK = exactInteger(reminded["user_index"])
			}
			if readySet != "" && !questionTurn && (!remindedUserOK || remindedUser != latestUser || str(reminded["ready_set"]) != readySet) {
				state["plan_ready_set_reminded"] = map[string]any{"user_index": latestUser, "ready_set": readySet}
				planReason = "This turn, start every listed ready pass through a separate purser:dispatcher agent, in parallel. Use normal routing and review: " + readySet
			}
		}
	}
	todosReason := ""
	if latestUser >= 0 && !questionTurn && planReason == "" {
		openTitles := openTranscriptTasks(records)
		if len(openTitles) > 0 {
			openSet := strings.Join(openTitles, "; ")
			reminded, _ := state["todos_reminded"].(map[string]any)
			remindedUser, remindedUserOK := exactInteger(reminded["user_index"])
			if !remindedUserOK || remindedUser != latestUser || str(reminded["open_set"]) != openSet {
				state["todos_reminded"] = map[string]any{"user_index": latestUser, "open_set": openSet}
				shown := make([]string, min(3, len(openTitles)))
				for i, title := range openTitles[:len(shown)] {
					shown[i] = runePrefix(title, 60)
				}
				more := ""
				if remaining := len(openTitles) - len(shown); remaining > 0 {
					more = fmt.Sprintf(", +%d more", remaining)
				}
				todosReason = "Approved work is still open in your task list: " + strings.Join(shown, ", ") + more + ". Continue it now unless it needs a real user decision; if an item is obsolete, mark it completed or remove it."
			}
		}
	}
	if notice, ok := state["notice_pending"].(map[string]any); ok && validNoticePending(notice) && notice["blocked"] != true {
		if !noticeUsesAutoCompact(notice) {
			notice["blocked"] = true
			add("compaction", "End your reply with a line `---` followed by this exact four-line blockquote, translated into the user's language while keeping the markdown exactly:\n"+stopBlockquote(notice))
		}
	}
	if pending, ok := state["maintenance_pending"].(map[string]any); ok && pending["blocked"] != true {
		pending["blocked"] = true
		add("maintenance", maintenanceGuidance(pending))
	}
	if pending, ok := state["dispatch_pending"].(map[string]any); ok && pending["blocked"] != true {
		if advice := dispatchAdvice(pending, repositoryProjectKey(repository)); advice != "" {
			pending["blocked"] = true
			add("dispatch", advice)
		}
	}
	if pending, ok := state["version_pending"].(map[string]any); ok && str(pending["version"]) != "" && pending["blocked"] != true {
		pending["blocked"] = true
		add("version", "Include one visible line in the user's language containing both `⚓` and `"+str(pending["version"])+"` to announce the Purser update.")
	}
	if pending, ok := state["leader_pending"].(map[string]any); ok && str(pending["model"]) != "" && pending["blocked"] != true {
		pending["blocked"] = true
		add("leader", "Include one visible line containing both `⚓` and `"+str(pending["model"])+"` to announce the new free mechanical model leader.")
	}
	if pending, ok := state["fallback_pending"].(map[string]any); ok && (pending["notice"] == true || pending["blocked"] != true) {
		pending["blocked"] = true
		add("fallback", fallbackGuidance(pending))
	}
	if retryReason != "" {
		reasons = append([]string{retryReason}, reasons...)
		kinds["dispatch"] = true
	}
	if planReason != "" {
		reasons = append(reasons, planReason)
		kinds["plan"] = true
	}
	if todosReason != "" {
		reasons = append(reasons, todosReason)
		kinds["todos"] = true
	}
	if changed || len(reasons) > 0 {
		if persistChanges() != nil {
			return nil
		}
	}
	if pending, ok := state["version_pending"].(map[string]any); ok && pending["blocked"] == true && len(reasons) > 0 {
		_ = writeJSONAtomically(filepath.Join(stateRoot(), "plugin-version.json"), map[string]any{"announced_version": pending["version"]})
	}
	if len(reasons) == 0 {
		return nil
	}
	keys := make([]string, 0, len(kinds))
	for kind := range kinds {
		keys = append(keys, kind)
	}
	sort.Strings(keys)
	emitStopBlocked(session, keys, len(reasons))
	return []byte(`{"decision": "block", "reason": ` + jsonString(strings.Join(reasons, "\n\n")+stopSuffix) + `}`)
}

func stopBlockquote(n map[string]any) string {
	context := number(n["context"])
	percentage := number(n["percentage"])
	return fmt.Sprintf("> ⚓ **Context passed %dK. Purser prepared your handoff.**\n> *Type `/compact` now to save **~%d%%** on every later message!*\n> *The ship stays dry: decisions and the next step will be read from the handoff Purser prepared. Nothing is lost.*\n> *Handoff: `%s`*", context/1000, percentage, str(n["handoff"]))
}

func autoCompactModActive() bool {
	if autoCompactExplicitlyDisabled() {
		return false
	}
	info, err := os.Stat(filepath.Join(StateRoot(), "auto-compact.log"))
	if err != nil {
		return false
	}
	age := time.Since(info.ModTime())
	return age >= 0 && age <= 30*time.Minute
}

func autoCompactExplicitlyDisabled() bool {
	value := strings.ToLower(os.Getenv("PURSER_AUTO_COMPACT_TOKENS"))
	return value == "0" || value == "off"
}

func noticeUsesAutoCompact(notice map[string]any) bool {
	return !autoCompactExplicitlyDisabled() && (notice["auto_compact"] == true || autoCompactModActive())
}

func fallbackGuidance(p map[string]any) string {
	if p["notice"] == true {
		return "On your next reply, render exactly one line in the user's language as `> ⚓ **...**`. Translate the line below while keeping ⚓ and the model name; do not add another notice line.\n\n" + str(p["line"])
	}
	return "On your next reply, render exactly one bold quoted question line in the user's language as `> ⚓ **...**`. Translate the line below while keeping ⚓ and the model name; include no other question line.\n\n" + str(p["line"])
}

func dispatchAdvice(p map[string]any, projectKey string) string {
	lines, ok := p["lines"].([]any)
	if !ok {
		return ""
	}
	board, hasBoard := p["board"].(string)
	if hasBoard && stopBoardProvider != nil {
		var ids []string
		board, ids = stopBoardProvider(stateRoot(), projectKey)
		p["board_job_ids"] = stringValues(ids)
		if board == "" {
			p["board"] = nil
			hasBoard = false
		} else {
			p["board"] = board
		}
	}
	instruction := BoardLanguageInstruction(stateRoot(), projectKey)
	if instruction == "" {
		instruction = "Include this latest job board verbatim:"
	}
	if len(lines) == 0 {
		if hasBoard {
			return instruction + "\n" + board
		}
		return ""
	}
	parts := make([]string, 0, len(lines))
	for _, line := range lines {
		parts = append(parts, str(line))
	}
	advice := "Write one line in the user's language as `> ⚓ **Codex: ...**`, including every exact dispatch receipt line below verbatim:\n" + strings.Join(parts, "\n")
	if hasBoard {
		advice += "\n" + instruction + "\n" + board
	}
	return advice
}

func stringValues(values []string) []any {
	result := make([]any, len(values))
	for i, value := range values {
		result[i] = value
	}
	return result
}

func validStopPending(field string, p map[string]any) bool {
	switch field {
	case "notice_pending":
		return validNoticePending(p)
	case "receipt_pending":
		_, effort := p["effort"].(string)
		return str(p["model"]) != "" && effort
	case "dispatch_pending":
		lines, ok := p["lines"].([]any)
		if !ok {
			return false
		}
		for _, line := range lines {
			if str(line) == "" {
				return false
			}
		}
		if p["board"] != nil {
			if _, ok := p["board"].(string); !ok {
				return false
			}
		}
		if ids, ok := p["board_job_ids"].([]any); ok {
			for _, id := range ids {
				if _, ok := id.(string); !ok {
					return false
				}
			}
		} else if p["board_job_ids"] != nil {
			return false
		}
		return true
	case "version_pending":
		return str(p["version"]) != ""
	case "leader_pending":
		_, successOK := exactInteger(p["successes"])
		_, samplesOK := exactInteger(p["sample_count"])
		return str(p["model"]) != "" && successOK && samplesOK
	case "fallback_pending":
		_, lineOK := p["line"].(string)
		_, projectOK := p["project"].(string)
		_, modelOK := p["model"].(string)
		return lineOK && projectOK && modelOK
	case "maintenance_pending":
		_, fileOK := p["notice_file"].(string)
		_, textOK := p["text"].(string)
		evidence, listOK := p["evidence"].([]any)
		if !fileOK || !textOK || !listOK {
			return false
		}
		for _, item := range evidence {
			if str(item) == "" {
				return false
			}
		}
		return true
	}
	return false
}

var boardCell = regexp.MustCompile(`(?:\\.|[^|])+`)

// boardDisplayed checks preserved table fields rather than translated headings and states.
func boardDisplayed(reply, board string) bool {
	rows := strings.Split(strings.TrimSpace(board), "\n")
	if len(rows) < 4 {
		return false
	}
	rows = rows[1:] // The English master title is not part of display evidence.
	cells := func(line string) []string {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "> |") || !strings.HasSuffix(line, "|") {
			return nil
		}
		parts := boardCell.FindAllString(strings.TrimSuffix(strings.TrimPrefix(line, "> |"), "|"), -1)
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		return parts
	}
	lines := strings.Split(reply, "\n")
	for i, line := range lines {
		header := cells(line)
		if len(header) != 6 || !strings.HasPrefix(header[0], "⚓") || i+len(rows) > len(lines) {
			continue
		}
		matched := true
		for j := 1; j < len(rows); j++ {
			want, got := cells(rows[j]), cells(lines[i+j])
			if len(want) != 6 || len(got) != 6 || want[0] != got[0] || want[1] != got[1] || want[3] != got[3] {
				matched = false
				break
			}
		}
		if matched && (i+len(rows) == len(lines) || cells(lines[i+len(rows)]) == nil) {
			return true
		}
	}
	return false
}

func markBoardDisplayed(dispatch map[string]any, display string) {
	ids, _ := dispatch["board_job_ids"].([]any)
	for _, value := range ids {
		id := str(value)
		if len(id) != 64 || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(id) {
			continue
		}
		path := filepath.Join(stateRoot(), "codex_exec_mcp", "jobs", id+".json")
		job, ok := readSmallObject(path)
		if !ok || job["jobId"] != id || job["state"] == "QUEUED" || job["state"] == "RUNNING" {
			continue
		}
		func() {
			if root := str(job["repoRoot"]); root != "" {
				root = resolve(root)
				// Match the apply writer's lock identity on each platform.
				if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
					root = strings.ToLower(root)
				}
				digest := sha256.Sum256([]byte(root))
				lockPath := filepath.Join(stateRoot(), "codex_exec_mcp", "apply", hex.EncodeToString(digest[:])+".lock")
				if os.MkdirAll(filepath.Dir(lockPath), 0700) != nil {
					return
				}
				lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
				if err != nil {
					return
				}
				if TryLock(lock) != nil {
					_ = lock.Close()
					return
				}
				defer func() { _ = unlock(lock); _ = lock.Close() }()
			}
			// Worker/cancel writers use the job owner lock, apply writers the repo lock.
			release, err := LockFile(strings.TrimSuffix(path, ".json") + ".owner-lock")
			if err != nil {
				return
			}
			defer func() { _ = release() }()
			job, ok = readSmallObject(path)
			if !ok || job["jobId"] != id || job["state"] == "QUEUED" || job["state"] == "RUNNING" || job["boardLastDisplayTurn"] == display {
				return
			}
			job["boardDisplayCount"] = number(job["boardDisplayCount"]) + 1
			job["boardLastDisplayTurn"] = display
			_ = writeJSONAtomically(path, job)
		}()
	}
}

func markLeaderAnnounced(model string) {
	path := filepath.Join(stateRoot(), "opencode", "leader.json")
	leader, ok := readSmallObject(path)
	if ok && leader["model"] == model {
		leader["announced"] = true
		_ = writeJSONAtomically(path, leader)
	}
}

func markFallbackShown(project, session string) {
	updateFallbackQuestion(project, session, true, false)
}

func maintenanceGuidance(p map[string]any) string {
	cli := `"` + maintenanceCommandPath() + `" maintenance`
	if strings.HasSuffix(str(p["notice_file"]), "consent.json") {
		return "Render the maintenance API-cost consent question below in the user's language, translating from the English text and preserving ⚓ and bold. If the user says yes, run `" + cli + ` consent yes --repo "<repository-root>"` + "`; if no, run `" + cli + ` consent no --repo "<repository-root>"` + "`. Do not infer consent.\n" + str(p["text"])
	}
	noticeFile := str(p["notice_file"])
	instruction := "Render the completed maintenance notice below in the user's language, translating from the English text and keeping ⚓, count, paths, and table. " +
		"If the user wants the module off (or uses the equivalent in their language, including `kapat`), run `" + cli + ` opt-out --repo "<repository-root>"` + "`. " +
		"If the user says not to show it again this cycle, run `" + cli + ` skip-second-show --repo "<repository-root>" --report "` + noticeFile + `"` + "`. "
	if p["report_type"] == nil || p["report_type"] == "cleanup" {
		instruction += "If they answer `clean up` or its equivalent in the user's language (including `temizle`), dispatch one ordinary Codex implementation job routed as subtle. " +
			"Re-verify every listed item against current HEAD and remove exactly the still-unused listed items; " +
			"skip each item that is no longer unused and explain why. After successful cleanup, run `" + cli + ` mark-done --repo "<repository-root>" --report "` + noticeFile + `"` + "` and include one `--acted \"<path_line>\"` argument per item actually removed, copying each `path_line` exactly from the report. Do not invent items or edit unlisted code. " +
			"Any `temizle` cleanup must land as ONE separate commit containing only that cleanup; a single `git revert` must undo it.\n"
	}
	if p["report_type"] == "test-gaps" {
		instruction += maintenanceApplyInstruction(cli, noticeFile)
	}
	return instruction + str(p["text"])
}

func confirmMaintenanceNotice(path string) {
	if path == "" {
		return
	}
	notice, ok := readSmallObject(path)
	if !ok {
		return
	}
	cycle := str(notice["pending_cycle"])
	if cycle == "" {
		cycle = "no-window"
	}
	show := number(notice["pending_show"])
	if show == 0 {
		show = 1
	}
	skip := notice["pending_skip_second"] == true
	delete(notice, "pending_cycle")
	delete(notice, "pending_show")
	delete(notice, "pending_skip_second")
	notice["pending"] = false
	if cycle == "no-window" {
		notice["shown"] = true
	} else {
		cycles, ok := notice["cycles"].(map[string]any)
		if !ok {
			cycles = map[string]any{}
			notice["cycles"] = cycles
		}
		state, ok := cycles[cycle].(map[string]any)
		if !ok {
			state = map[string]any{}
			cycles[cycle] = state
		}
		state["shows"] = max(number(state["shows"]), show)
		notice["last_shown_cycle"] = cycle
		if skip {
			state["skip_second"] = true
		}
	}
	_ = writeJSONAtomically(path, notice)
}

func emitStopBlocked(session string, kinds []string, count int) {
	root := filepath.Join(stateRoot(), "telemetry", "events")
	stamp := time.Now().UTC()
	id := newEventID()
	if id == "" {
		return
	}
	event := map[string]any{"schema_version": 1, "event_id": id, "ts_utc": stamp.Format(time.RFC3339Nano), "event_type": "STOP_BLOCKED", "task_id": nil, "project_key": nil, "session_id": normalizeTelemetryID(session), "repo": nil, "branch": nil, "agent_id": nil, "agent_type": nil, "payload": map[string]any{"reason_kinds": kinds, "reason_count": count}}
	path := filepath.Join(root, stamp.Format("2006-01"), "session_"+normalizeTelemetryID(session)+".jsonl")
	if os.MkdirAll(root, 0700) != nil {
		return
	}
	lock, err := os.OpenFile(filepath.Join(root, ".append.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return
	}
	defer func() { _ = lock.Close() }()
	if TryLock(lock) != nil {
		return
	}
	defer func() { _ = unlock(lock) }()
	_ = appendEventOnce(path, event)
}

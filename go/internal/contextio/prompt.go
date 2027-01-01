package contextio

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var consultStarter func(session, cwd, question string) (string, error)

// SetConsultStarter wires the hook-owned consult launch without coupling prompt parsing to its host.
func SetConsultStarter(start func(session, cwd, question string) (string, error)) {
	consultStarter = start
}

// StartConsult formats the shared receipt for typed and Skill-triggered consults.
func StartConsult(session, cwd, question string) string {
	if strings.TrimSpace(question) == "" {
		return "Usage: /purser:consult <question>"
	}
	if consultStarter == nil {
		return "Consult unavailable: no consult starter is wired."
	}
	receipt, err := consultStarter(session, cwd, question)
	if err != nil {
		return "Consult could not start: " + err.Error()
	}
	return "Consult started (" + receipt + "). The full answer will be linked when ready. Do not answer, research, or summarize the question yourself; acknowledge the consult in one line only."
}

// SkillPostToolUse handles only a successful call to the exact consult Skill.
func SkillPostToolUse(event map[string]any) []byte {
	input, _ := event["tool_input"].(map[string]any)
	if input["skill"] != "purser:consult" {
		return nil
	}
	args, _ := input["args"].(string)
	context := StartConsult(str(event["session_id"]), projectRoot(event), args)
	return []byte(`{"hookSpecificOutput":{"hookEventName":"PostToolUse","additionalContext":` + jsonString(context) + `}}`)
}

var planningWord = regexp.MustCompile(`(?i)\b(?:plans?|planning|planned|planla\w*|planı\w*|planın\w*|plan[ıiuü]\w*)\b`)
var planToken = regexp.MustCompile(`(?i)/purser:plan\b`)

const planningHintText = "Before drafting any plan yourself, ask the user whether to run /purser:plan (the coder writes it, saving your tokens); do not write the plan in chat first."

const freshSessionNudgeTokens = 150000

const freshSessionNudgeText = "Purser: long session. If `start_session` is available, open a fresh session for code changes, bug investigations and multi-file work. Its first message must be short and self-contained: wanted result, repository and any open job or validation ID, decisions already made, remaining work, and what to report back. Answer short questions and single edits here. If `start_session` is unavailable or refuses, continue here through `purser:dispatcher`; never ask the user to start it, and continue accepted plan milestones without asking unless a real product or text decision is needed. When that session ends, check its result first: archive it with `archive_session` only if its work is committed or complete, nothing awaits the user, and no related job or validation is pending; otherwise leave it and tell the user. Pass model and effort to `start_session` by work class: runbook, release, CI rerun, measurement and known-cause fix use claude-sonnet-5-5 at medium; unknown-cause bug investigation and design use claude-opus-5-5 at medium; when unclear, omit both so the session inherits this one."

func UserPromptSubmit(event map[string]any, processStart time.Time) []byte {
	if isConsultWakePrompt(str(event["prompt"])) {
		notice := ""
		if repository := projectRoot(event); repository != "" {
			notice = consultNoticeContext(stateRoot(), repositoryProjectKey(repository), str(event["session_id"]), "", true)
		}
		additional := "This is Purser's consult wake marker. Show only the consult notices below, then stop. Do not repeat the marker."
		return []byte(`{"hookSpecificOutput": {"hookEventName": "UserPromptSubmit", "additionalContext": ` + jsonString(joinContext(additional, notice)) + `}}`)
	}
	recordPromptTurn(event, processStart)
	repository := projectRoot(event)
	consultContext := ""
	if question, matched := consultQuestion(event["prompt"]); matched {
		consultContext = StartConsult(str(event["session_id"]), repository, question)
	}
	key := ""
	statePath := ""
	language := ""
	if repository != "" {
		key = repositoryProjectKey(repository)
		session, _ := event["session_id"].(string)
		handoff := sessionHandoffPath(stateRoot(), key, session)
		content := ""
		if data, err := os.ReadFile(handoff); err == nil {
			content = string(data)
		}
		language = projectUserLanguage(stateRoot(), content, handoff)
		statePath = filepath.Join(stateRoot(), "projects", key, "telemetry", "compaction_advisor.json")
		recordMaintenanceActivity(stateRoot(), repository, key)
		if session != "" {
			queueMaintenanceNotice(statePath, repository, key, session)
		}
	}
	if statePath != "" {
		if session, _ := event["session_id"].(string); session != "" {
			markFallbackAnswerable(repository, session)
			var records []map[string]any
			var advice string
			if os.Getenv("CLAUDE_CODE_ENTRYPOINT") == "claude-desktop" {
				records = readTranscriptRecords(stringValue(event["transcript_path"]))
				advice = compactionAdviceWithRecords(event, repository, statePath, session, records)
			} else {
				advice = compactionAdvice(event, repository, statePath, session)
			}
			nudge := freshSessionNudge(records, statePath, session)
			retry := promptRetryContext(statePath, session)
			consult := consultNotices(stateRoot(), key, session, "")
			planPointer := deliverPlanPointer(repository, statePath, session, false)
			languageLine, injectPlan := contextInjections(statePath, session, language, planningHint(event["prompt"]), true)
			planLine := ""
			if injectPlan {
				planLine = planningHintText
			}
			state := readAdvisorState(statePath, session)
			lifecycle := lifecycleGuidance(state)
			additional := joinContext(languageLine, advice, retry, planLine, lifecycle, planPointer, nudge, consult, consultContext)
			if additional == "" {
				return nil
			}
			output := `{"hookSpecificOutput": {"hookEventName": "UserPromptSubmit", "additionalContext": ` + jsonString(additional) + `}}`
			if lifecycle != "" {
				_ = updateAdvisorState(statePath, session, func(latest map[string]any) { markLifecycleDelivered(latest, state) })
			}
			return []byte(output)
		}
	}
	languageLine := languageInstruction(language)
	consult := ""
	if repository != "" {
		consult = consultNotices(stateRoot(), repositoryProjectKey(repository), str(event["session_id"]), "")
	}
	planLine := ""
	if planningHint(event["prompt"]) {
		planLine = planningHintText
	}
	additional := joinContext(languageLine, planLine, consult, consultContext)
	if additional == "" {
		return nil
	}
	return []byte(`{"hookSpecificOutput": {"hookEventName": "UserPromptSubmit", "additionalContext": ` + jsonString(additional) + `}}`)
}

func consultQuestion(value any) (string, bool) {
	prompt, ok := value.(string)
	const command = "/purser:consult"
	if !ok || !strings.HasPrefix(prompt, command) || len(prompt) == len(command) {
		return "", ok && prompt == command
	}
	separator, size := utf8.DecodeRuneInString(prompt[len(command):])
	if !unicode.IsSpace(separator) {
		return "", false
	}
	return prompt[len(command)+size:], true
}

func freshSessionNudge(records []map[string]any, statePath, session string) (result string) {
	defer func() {
		if recover() != nil {
			result = ""
		}
	}()
	if os.Getenv("CLAUDE_CODE_ENTRYPOINT") != "claude-desktop" || statePath == "" || session == "" || len(records) == 0 {
		return ""
	}
	state := readAdvisorState(statePath, session)
	context := transcriptUsageContext(records)
	if context < freshSessionNudgeTokens {
		if state["fresh_session_nudged"] == true {
			_ = updateAdvisorState(statePath, session, func(latest map[string]any) { latest["fresh_session_nudged"] = false })
		}
		return ""
	}
	if state["fresh_session_nudged"] == true {
		return ""
	}
	if updateAdvisorState(statePath, session, func(latest map[string]any) { latest["fresh_session_nudged"] = true }) != nil {
		return ""
	}
	return freshSessionNudgeText
}

// RecordAdviceWritten records delivery only after the caller has written the
// returned hook output successfully.
func RecordAdviceWritten(event map[string]any, output []byte) {
	defer func() { _ = recover() }()
	repository := projectRoot(event)
	session, _ := event["session_id"].(string)
	if repository == "" || session == "" || len(output) == 0 {
		return
	}
	var response map[string]any
	if json.Unmarshal(output, &response) != nil {
		return
	}
	hook, _ := response["hookSpecificOutput"].(map[string]any)
	context, _ := hook["additionalContext"].(string)
	if context == "" {
		return
	}
	path := filepath.Join(stateRoot(), "projects", repositoryProjectKey(repository), "telemetry", "compaction_advisor.json")
	state := readAdvisorState(path, session)
	notice, ok := state["notice_pending"].(map[string]any)
	if !ok || !validNoticePending(notice) || notice["advice_written"] == true {
		return
	}
	if strings.Contains(context, compactionNoticeAdvice(notice, stringSlice(notice["triggers"]))) {
		recordAdviceWritten(path, session)
	}
}

func planningHint(value any) bool {
	prompt, ok := value.(string)
	if !ok {
		return false
	}
	prompt = systemReminder.ReplaceAllString(prompt, " ")
	return !planToken.MatchString(prompt) && planningWord.MatchString(prompt)
}

func recordPromptTurn(event map[string]any, processStart time.Time) {
	started := time.Now()
	key := sessionKey(event["session_id"])
	if key == "" {
		return
	}
	base := filepath.Join(stateRoot(), "context_io")
	journal := filepath.Join(base, "turns", key+".json")
	lockPath := filepath.Join(base, "locks", key+".lock")
	contention := filepath.Join(base, "contention", key)
	if os.MkdirAll(filepath.Dir(lockPath), 0700) != nil {
		return
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	deadline := time.Now().Add(50 * time.Millisecond)
	for time.Now().Before(deadline) {
		if TryLock(f) == nil {
			defer func() { _ = unlock(f) }()
			turn, reason := loadTurn(journal)
			if turn != nil {
				reason = "PRIOR_TURN_MISSING_STOP"
			}
			turn = newTurn(reason)
			if _, err := os.Stat(contention); err == nil {
				setReason(turn, "STATE_CONTENTION")
			}
			recordLatency(turn, time.Since(started).Microseconds(), time.Since(processStart).Microseconds())
			if isOSError(writeTurn(journal, turn)) {
				markContention(contention)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	markContention(contention)
}

func contextInjections(statePath, session, language string, planning, promptTurn bool) (string, bool) {
	if os.MkdirAll(filepath.Dir(statePath), 0700) != nil {
		return "", false
	}
	lock, err := os.OpenFile(statePath+".injections.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", false
	}
	defer func() { _ = lock.Close() }()
	if TryLock(lock) != nil {
		return "", false
	}
	defer func() { _ = unlock(lock) }()
	instruction := languageInstruction(language)
	state := readAdvisorState(statePath, session)
	if promptTurn {
		count := number(state["context_prompt_count"]) + 1
		state["context_prompt_count"] = count
		previous, _ := state["last_context_language"].(string)
		current := nullableLanguage(language)
		injectLanguage := instruction != "" && (state["language_after_reset"] == true || !strings.EqualFold(language, previous) || count%20 == 0)
		state["language_after_reset"] = false
		state["last_context_language"] = current
		if injectLanguage {
			state["language_injections"] = number(state["language_injections"]) + 1
		}
		if !injectLanguage {
			instruction = ""
		}
	}
	injectPlan := planning && number(state["planning_injections"]) == 0
	if injectPlan {
		state["planning_injections"] = number(state["planning_injections"]) + 1
	}
	if updateAdvisorState(statePath, session, func(latest map[string]any) {
		for _, field := range []string{"context_prompt_count", "last_context_language", "language_after_reset", "language_injections", "planning_injections"} {
			latest[field] = state[field]
		}
	}) != nil {
		return instruction, false
	}
	return instruction, injectPlan
}

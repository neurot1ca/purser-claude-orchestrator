package contextio

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestConsultPromptPreservesQuestionAndRejectsNearMatch(t *testing.T) {
	old := consultStarter
	defer func() { consultStarter = old }()
	want := "  first line\r\n雪 🙂  "
	called := false
	SetConsultStarter(func(session, cwd, question string) (string, error) {
		called = true
		if session != "s" || cwd == "" || question != want {
			t.Fatalf("starter args = %q %q %q", session, cwd, question)
		}
		return "job (gpt-test/high)", nil
	})
	out := UserPromptSubmit(map[string]any{"prompt": "/purser:consult " + want, "session_id": "s", "cwd": "."}, time.Now())
	if !called || !strings.Contains(string(out), "one line only") {
		t.Fatalf("consult output=%s called=%v", out, called)
	}
	called = false
	empty := UserPromptSubmit(map[string]any{"prompt": "/purser:consult \t", "session_id": "s", "cwd": "."}, time.Now())
	if called || !strings.Contains(string(empty), "Usage:") {
		t.Fatalf("empty consult started or lacked usage: %s", empty)
	}
	SetConsultStarter(nil)
	unavailable := UserPromptSubmit(map[string]any{"prompt": "/purser:consult q", "session_id": "s", "cwd": "."}, time.Now())
	if !strings.Contains(string(unavailable), "Consult unavailable") {
		t.Fatalf("unwired consult output=%s", unavailable)
	}
	if _, matched := consultQuestion("/purser:consultant question"); matched {
		t.Fatal("near match accepted")
	}
}

func TestConsultSkillPostToolUseSharesStartAndReceipt(t *testing.T) {
	old := consultStarter
	defer func() { consultStarter = old }()
	want := "  exact\nquestion 🙂  "
	calls := 0
	SetConsultStarter(func(session, cwd, question string) (string, error) {
		calls++
		if session != "s" || question != want || cwd == "" {
			t.Fatalf("starter args = %q %q %q", session, cwd, question)
		}
		return "job (model / effort)", nil
	})
	other := SkillPostToolUse(map[string]any{"cwd": ".", "tool_input": map[string]any{"skill": "other", "args": want}})
	if len(other) != 0 || calls != 0 {
		t.Fatalf("other Skill handled: output=%s calls=%d", other, calls)
	}
	out := SkillPostToolUse(map[string]any{"cwd": ".", "session_id": "s", "tool_input": map[string]any{"skill": "purser:consult", "args": want}})
	if calls != 1 || !strings.Contains(string(out), "Consult started (job (model / effort))") {
		t.Fatalf("consult output=%s calls=%d", out, calls)
	}
	calls = 0
	out = SkillPostToolUse(map[string]any{"tool_input": map[string]any{"skill": "purser:consult"}})
	if calls != 0 || !strings.Contains(string(out), "Usage: /purser:consult <question>") {
		t.Fatalf("missing args output=%s calls=%d", out, calls)
	}
}

func TestConsultTerminalNoticeAndAcknowledgement(t *testing.T) {
	root := t.TempDir()
	project, id, session := strings.Repeat("b", 16), strings.Repeat("a", 64), "origin"
	questionHash := strings.Repeat("c", 64)
	dir := filepath.Join(root, "projects", project, "consults", id)
	write := func(path string, value any) {
		data, _ := json.Marshal(value)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), map[string]any{"jobId": id, "state": "SUCCEEDED", "consultProjectKey": project, "consultSession": session, "consultQuestionSHA256": questionHash})
	write(filepath.Join(dir, "reservation.json"), map[string]any{"job": id, "session": session, "generation": 1, "project_key": project, "question_sha256": questionHash, "model": "gpt-test", "effort": "high"})
	write(filepath.Join(dir, "metadata.json"), map[string]any{"job": id, "session": session, "generation": 1, "question_sha256": questionHash, "model": "gpt-test", "effort": "high", "status": "complete", "bytes": 1})
	_ = os.WriteFile(filepath.Join(dir, "answer.md"), []byte("x"), 0600)
	notice := consultNotices(root, project, session, "")
	if !strings.Contains(notice, "done (gpt-test, high)") || !strings.Contains(notice, "answer.md") {
		t.Fatalf("notice=%q", notice)
	}
	metaPath := filepath.Join(dir, "metadata.json")
	metadata, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"), map[string]any{"jobId": id, "state": "FAILED", "consultProjectKey": project, "consultSession": session, "consultQuestionSHA256": questionHash})
	for _, invalid := range []string{"", `{"job":"` + id + `","status":"partial",`, strings.Replace(string(metadata), `"origin"`, `"other"`, 1), strings.Replace(string(metadata), `"complete"`, `"unknown"`, 1)} {
		if invalid == "" {
			err = os.Remove(metaPath)
		} else {
			err = os.WriteFile(metaPath, []byte(invalid), 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		got := consultNotices(root, project, session, "")
		if !strings.Contains(got, "failed (gpt-test, high) [consult:"+id+"]") || strings.Contains(got, "answer.md") {
			t.Fatalf("invalid metadata %q produced %q", invalid, got)
		}
	}
	if err := os.WriteFile(metaPath, metadata, 0600); err != nil {
		t.Fatal(err)
	}
	if got := consultNotices(root, project, session, notice); got != "" {
		t.Fatalf("acknowledged notice repeated: %q", got)
	}
	answerURL := strings.TrimPrefix(strings.TrimSuffix(strings.SplitN(strings.SplitN(notice, "\n", 2)[1], "](", 2)[1], ">)"), "<")
	for _, reply := range []string{
		"[answer.md](" + answerURL + ")",
		"[any label](<" + answerURL + ">)",
	} {
		if err := os.Remove(filepath.Join(dir, "notice.json")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if got := consultNotices(root, project, session, reply); got != "" {
			t.Fatalf("answer link did not acknowledge notice: reply=%q notice=%q", reply, got)
		}
	}
	for _, reply := range []string{"[answer.md](file:///different/answer.md)", "I will open answer.md"} {
		if err := os.Remove(filepath.Join(dir, "notice.json")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if got := consultNotices(root, project, session, reply); got == "" {
			t.Fatalf("unrelated mention acknowledged notice: reply=%q", reply)
		}
	}
	if got := consultNotices(root, project, session, "[consult:"+id+"]"); got != "" {
		t.Fatalf("consult id did not acknowledge notice: %q", got)
	}
	if err := os.Remove(metaPath); err != nil {
		t.Fatal(err)
	}
	if got := consultNotices(root, project, session, ""); got != "" {
		t.Fatalf("acknowledged consult with missing metadata repeated: %q", got)
	}
	if foreign := consultNotices(root, project, "other-session", ""); foreign != "" {
		t.Fatalf("foreign session got notice: %q", foreign)
	}
	if link := consultMarkdownLink(filepath.Join(root, "雪 folder", "answer file.md")); !strings.Contains(link, "%20") || !strings.Contains(link, "%E9%9B%AA") {
		t.Fatalf("link lacks URL escaping: %s", link)
	}
	answer := filepath.Join(root, "雪 folder", "answer file.md")
	if err := os.MkdirAll(filepath.Dir(answer), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(answer, []byte("answer"), 0600); err != nil {
		t.Fatal(err)
	}
	link := consultMarkdownLink(answer)
	urlText := strings.TrimPrefix(strings.TrimSuffix(strings.SplitN(link, "](", 2)[1], ">)"), "<")
	for _, destination := range []string{"[short label](" + urlText + ")", "[short label](<" + urlText + ">)"} {
		if !consultAnswerLinked(destination, answer) {
			t.Fatalf("file URL did not match answer path on %s: %q expected=%q", runtime.GOOS, destination, answer)
		}
	}
	caseChanged := strings.Replace(urlText, "answer%20file.md", "ANSWER%20FILE.MD", 1)
	_, caseErr := os.Stat(strings.Replace(answer, "answer file.md", "ANSWER FILE.MD", 1))
	wantCaseMatch := runtime.GOOS == "windows" || runtime.GOOS == "darwin" && caseErr == nil
	if got := consultAnswerLinked("[short label](<"+caseChanged+">)", answer); got != wantCaseMatch {
		t.Fatalf("path case match=%v want %v on %s: %q", got, wantCaseMatch, runtime.GOOS, caseChanged)
	}
}

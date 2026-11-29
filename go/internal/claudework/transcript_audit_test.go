package claudework

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTranscriptAuditStringContentKeepsUsage(t *testing.T) {
	r := transcriptRecord(t, "session")
	event := `{"type":"assistant","message":{"id":"m1","role":"assistant","usage":{"input_tokens":11,"output_tokens":3,"cache_read_input_tokens":4,"cache_creation_input_tokens":2},"content":"plain text"}}`
	if err := os.WriteFile(r.TranscriptPath, []byte(event+"\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ExtractTranscript(&r)
	if r.Usage == nil || r.Usage.Completeness != "complete" || r.Usage.OutputTokens == nil || *r.Usage.OutputTokens != 3 {
		t.Fatalf("string content dropped usage: %+v", r.Usage)
	}
}

func TestTranscriptAuditAggregateSizeAndGrowingDuplicate(t *testing.T) {
	r := transcriptRecord(t, "session")
	padding := `{"type":"user","message":{"content":"` + strings.Repeat("x", 600000) + `"}}` + "\n"
	usage := func(output int) string {
		return `{"type":"assistant","message":{"id":"m1","role":"assistant","usage":{"input_tokens":11,"output_tokens":` + string(rune('0'+output)) + `,"cache_read_input_tokens":4,"cache_creation_input_tokens":2}}}` + "\n"
	}
	data := padding + padding + usage(3) + usage(8)
	if err := os.WriteFile(r.TranscriptPath, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	ExtractTranscript(&r)
	if r.Usage == nil || r.Usage.Completeness != "complete" || r.Usage.OutputTokens == nil || *r.Usage.OutputTokens != 8 {
		t.Fatalf("aggregate transcript or growing duplicate lost usage: %+v", r.Usage)
	}
}

func TestTranscriptAuditSkipsOnlyOversizedLine(t *testing.T) {
	r := transcriptRecord(t, "session")
	valid := `{"type":"assistant","model":"later-model","message":{"id":"m1","role":"assistant","usage":{"input_tokens":11,"output_tokens":3,"cache_read_input_tokens":4,"cache_creation_input_tokens":2}}}`
	data := strings.Repeat("x", transcriptLimit+1) + "\r\n" + valid + "\r\n"
	if err := os.WriteFile(r.TranscriptPath, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	ExtractTranscript(&r)
	if r.Model != "later-model" || r.MetadataStatus != "partial" {
		t.Fatalf("oversized line stopped later transcript processing: %+v", r)
	}
}

func TestTranscriptAuditReconcileUnprefixedAgentFile(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	session, agent := "session-1", "agent-1"
	path := filepath.Join(root, session, "subagents", agent+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	content := `{"type":"user","message":{"content":"[Request interrupted by user]"}}` + "\r\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	mtime := now.Add(-time.Hour)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	record := Record{ProjectKey: "project", Kind: "subagent", SessionID: &session, AgentID: &agent, State: "running", MetadataStatus: "partial", ObservedAt: now.Format(time.RFC3339), TranscriptPath: path}
	if err := Update(root, record); err != nil {
		t.Fatal(err)
	}
	Reconcile(root, "project", now)
	storedPath, err := Path(root, record.ProjectKey, record)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(storedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.State != "interrupted" {
		t.Fatalf("unprefixed transcript not reconciled: %s", record.State)
	}
}

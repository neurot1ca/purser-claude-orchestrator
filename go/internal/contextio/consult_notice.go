package contextio

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"purser-hook/internal/fsretry"
)

type consultNoticeMeta struct {
	Job            string `json:"job"`
	Session        string `json:"session"`
	Generation     int64  `json:"generation"`
	QuestionSHA256 string `json:"question_sha256"`
	Model          string `json:"model"`
	Effort         string `json:"effort"`
	Status         string `json:"status"`
	Bytes          int    `json:"bytes"`
}

var consultJobID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func consultNotices(root, project, session, reply string) string {
	if len(project) != 16 || session == "" {
		return ""
	}
	for _, c := range project {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return ""
		}
	}
	consults := filepath.Join(root, "projects", project, "consults")
	var entries []os.DirEntry
	if fsretry.Retry(func() error { var err error; entries, err = os.ReadDir(consults); return err }, 2*time.Second) != nil {
		return ""
	}
	var lines []string
	for _, entry := range entries {
		id := entry.Name()
		if !entry.IsDir() || !consultJobID.MatchString(id) {
			continue
		}
		dir := filepath.Join(consults, id)
		statePath := filepath.Join(dir, "notice.json")
		state := readConsultJSON(statePath)
		if state["acknowledged"] == true && state["job"] == id && state["session"] == session {
			continue
		}
		job := readConsultJSON(filepath.Join(root, "codex_exec_mcp", "jobs", id+".json"))
		if job["jobId"] != id || job["consultProjectKey"] != project || job["consultSession"] != session || job["state"] != "SUCCEEDED" && job["state"] != "FAILED" && job["state"] != "TIMED_OUT" && job["state"] != "CANCELLED" {
			continue
		}
		var meta consultNoticeMeta
		data, err := consultRead(filepath.Join(dir, "metadata.json"))
		validMetadata := err == nil && json.Unmarshal(data, &meta) == nil
		reservation := readConsultJSON(filepath.Join(dir, "reservation.json"))
		if reservation["job"] != id || reservation["session"] != session || reservation["project_key"] != project {
			continue
		}
		questionHash, _ := job["consultQuestionSHA256"].(string)
		if questionHash == "" || reservation["question_sha256"] != questionHash {
			continue
		}
		validMetadata = validMetadata && meta.Job == id && meta.Session == session && meta.QuestionSHA256 == questionHash && meta.Generation == int64(number(reservation["generation"])) && meta.Model == reservation["model"] && meta.Effort == reservation["effort"] && (meta.Status == "complete" || meta.Status == "partial")
		if !validMetadata {
			meta = consultNoticeMeta{}
		}
		if meta.Model == "" {
			meta.Model, _ = reservation["model"].(string)
		}
		if meta.Effort == "" {
			meta.Effort, _ = reservation["effort"].(string)
		}
		answer := filepath.Join(dir, "answer.md")
		info, statErr := os.Stat(answer)
		partial := meta.Status == "partial" || job["state"] != "SUCCEEDED"
		var line string
		if validMetadata && statErr == nil && (!partial || info.Size() > 0) {
			label := "done"
			if partial {
				label = "failed (partial)"
			}
			line = label + " (" + meta.Model + ", " + meta.Effort + "): " + consultMarkdownLink(answer)
		} else {
			line = "failed (" + meta.Model + ", " + meta.Effort + ") [consult:" + id + "]"
		}
		if reply != "" && (strings.Contains(reply, "[consult:"+id+"]") || validMetadata && statErr == nil && strings.Contains(reply, consultMarkdownLink(answer))) {
			_ = writeJSONAtomically(statePath, map[string]any{"job": id, "session": session, "acknowledged": true})
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return "Show each consult notice below as one line. Do not read or summarize its answer file unless the user asks.\n" + strings.Join(lines, "\n")
}

func consultRead(path string) ([]byte, error) {
	var data []byte
	err := fsretry.Retry(func() error { var err error; data, err = os.ReadFile(path); return err }, 2*time.Second)
	return data, err
}

func readConsultJSON(path string) map[string]any {
	data, err := consultRead(path)
	var value map[string]any
	if err != nil || json.Unmarshal(data, &value) != nil {
		return nil
	}
	return value
}

func consultMarkdownLink(path string) string {
	abs, _ := filepath.Abs(path)
	label := strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "\n", " ", "\r", " ").Replace(abs)
	if runtime.GOOS == "windows" {
		abs = "/" + filepath.ToSlash(abs)
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	return "[" + label + "](<" + u.String() + ">)"
}

package contextio

import (
	"encoding/json"
	"errors"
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
var consultMarkdownDestination = regexp.MustCompile(`\]\((?:<([^>]+)>|([^)\s]+))\)`)

const (
	consultWakeMarker = "⚓ consult ✓"
	consultWakeGrace  = 30 * time.Second
)

type consultNotice struct {
	dir, line, link string
}

func consultNotices(root, project, session, reply string) string {
	return consultNoticeContext(root, project, session, reply, false)
}

func consultNoticeContext(root, project, session, reply string, wake bool) string {
	var lines []string
	scanConsults(root, project, session, wake, func(notice consultNotice) {
		id := filepath.Base(notice.dir)
		if strings.Contains(reply, "[consult:"+id+"]") || notice.link != "" && consultAnswerLinked(reply, filepath.Join(notice.dir, "answer.md")) {
			_ = writeJSONAtomically(filepath.Join(notice.dir, "notice.json"), map[string]any{"job": id, "session": session, "acknowledged": true})
			return
		}
		lines = append(lines, notice.line)
	})
	if len(lines) == 0 {
		return ""
	}
	return "Show each consult notice below as one line. Do not read or summarize its answer file unless the user asks.\n" + strings.Join(lines, "\n")
}

func consultAnswerLinked(reply, answer string) bool {
	expected, err := filepath.Abs(answer)
	if err != nil {
		return false
	}
	expected = filepath.Clean(expected)
	for _, match := range consultMarkdownDestination.FindAllStringSubmatch(reply, -1) {
		destination := match[1]
		if destination == "" {
			destination = match[2]
		}
		u, err := url.Parse(destination)
		if err != nil || !strings.EqualFold(u.Scheme, "file") || u.Host != "" && !strings.EqualFold(u.Host, "localhost") || u.RawQuery != "" || u.Fragment != "" {
			continue
		}
		path := u.Path
		if runtime.GOOS == "windows" && len(path) >= 3 && path[0] == '/' && path[2] == ':' {
			path = path[1:]
		}
		path = filepath.Clean(filepath.FromSlash(path))
		if runtime.GOOS == "windows" {
			if strings.EqualFold(path, expected) {
				return true
			}
		} else if path == expected {
			return true
		}
		if info, err := consultStat(path); err == nil {
			if expectedInfo, err := consultStat(expected); err == nil && os.SameFile(info, expectedInfo) {
				return true
			}
		}
	}
	return false
}

// scanConsults shares ownership and artifact checks between normal notices and wake polling.
func scanConsults(root, project, session string, wake bool, visit func(consultNotice)) (pending bool) {
	if len(project) != 16 || session == "" {
		return false
	}
	for _, c := range project {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	consults := filepath.Join(root, "projects", project, "consults")
	var entries []os.DirEntry
	if fsretry.Retry(func() error { var err error; entries, err = os.ReadDir(consults); return err }, 2*time.Second) != nil {
		return false
	}
	now := float64(time.Now().UnixNano()) / 1e9
	for _, entry := range entries {
		id := entry.Name()
		if !entry.IsDir() || !consultJobID.MatchString(id) {
			continue
		}
		dir := filepath.Join(consults, id)
		reservation, reservationErr := readConsultJSON(filepath.Join(dir, "reservation.json"))
		ownsReservation := reservation["job"] == id && reservation["session"] == session && reservation["project_key"] == project
		jobPath := filepath.Join(root, "codex_exec_mcp", "jobs", id+".json")
		if !ownsReservation && !(wake && consultAccessError(reservationErr)) {
			continue
		}
		job, jobErr := readConsultJSON(jobPath)
		if job["jobId"] != id || job["consultProjectKey"] != project || job["consultSession"] != session {
			if wake && ownsReservation && consultAccessError(jobErr) {
				if info, err := consultStat(jobPath); err == nil {
					age := time.Since(info.ModTime())
					pending = pending || age >= 0 && age < consultWakeGrace
				}
			}
			continue
		}
		if !ownsReservation {
			pending = pending || recentConsultFinish(job, now)
			continue
		}
		state, stateErr := readConsultJSON(filepath.Join(dir, "notice.json"))
		if state["acknowledged"] == true && state["job"] == id && state["session"] == session {
			continue
		}
		questionHash, _ := job["consultQuestionSHA256"].(string)
		if questionHash == "" || reservation["question_sha256"] != questionHash {
			continue
		}
		switch job["state"] {
		case "QUEUED", "RUNNING":
			deadline, _ := job["deadlineAt"].(float64)
			pending = pending || wake && now < deadline
			continue
		case "SUCCEEDED", "FAILED", "TIMED_OUT", "CANCELLED":
		default:
			continue
		}

		var meta consultNoticeMeta
		data, err := consultRead(filepath.Join(dir, "metadata.json"))
		validMetadata := err == nil && json.Unmarshal(data, &meta) == nil
		validMetadata = validMetadata && meta.Job == id && meta.Session == session && meta.QuestionSHA256 == questionHash && meta.Generation == int64(number(reservation["generation"])) && meta.Model == reservation["model"] && meta.Effort == reservation["effort"] && (meta.Status == "complete" || meta.Status == "partial")
		answer := filepath.Join(dir, "answer.md")
		info, statErr := consultStat(answer)
		if wake {
			recent := recentConsultFinish(job, now)
			if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
				pending = pending || recent && consultAccessError(stateErr)
				continue
			}
			if err == nil && !validMetadata || statErr == nil && !info.Mode().IsRegular() {
				continue
			}
			incomplete := validMetadata && statErr == nil && info.Size() != int64(meta.Bytes)
			if incomplete || err != nil || statErr != nil {
				pending = pending || recent
				if incomplete || recent || job["state"] == "SUCCEEDED" || err != nil && !errors.Is(err, os.ErrNotExist) || statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
					continue
				}
			}
		}
		if !validMetadata {
			meta = consultNoticeMeta{}
		}
		if meta.Model == "" {
			meta.Model, _ = reservation["model"].(string)
		}
		if meta.Effort == "" {
			meta.Effort, _ = reservation["effort"].(string)
		}
		partial := meta.Status == "partial" || job["state"] != "SUCCEEDED"
		notice := consultNotice{dir: dir}
		if validMetadata && statErr == nil {
			notice.link = consultMarkdownLink(answer)
		}
		if validMetadata && statErr == nil && (!partial || info.Size() > 0) {
			label := "done"
			if partial {
				label = "failed (partial)"
			}
			notice.line = label + " (" + meta.Model + ", " + meta.Effort + "): " + notice.link
		} else {
			notice.line = "failed (" + meta.Model + ", " + meta.Effort + ") [consult:" + id + "]"
		}
		visit(notice)
	}
	return pending
}

func recentConsultFinish(job map[string]any, now float64) bool {
	finished, _ := job["finishedAt"].(float64)
	return finished > 0 && finished <= now && now-finished < consultWakeGrace.Seconds()
}

func consultAccessError(err error) bool {
	var pathErr *os.PathError
	return errors.As(err, &pathErr) && !errors.Is(err, os.ErrNotExist)
}

func consultStat(path string) (os.FileInfo, error) {
	var info os.FileInfo
	err := fsretry.Retry(func() error { var err error; info, err = os.Stat(path); return err }, 2*time.Second)
	return info, err
}

func consultRead(path string) ([]byte, error) {
	var data []byte
	err := fsretry.Retry(func() error { var err error; data, err = os.ReadFile(path); return err }, 2*time.Second)
	return data, err
}

func readConsultJSON(path string) (map[string]any, error) {
	data, err := consultRead(path)
	var value map[string]any
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(data, &value)
	if err != nil {
		return nil, err
	}
	return value, nil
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

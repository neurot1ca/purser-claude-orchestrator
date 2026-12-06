package jobs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

type ConsultReservation struct {
	Job            string `json:"job"`
	Session        string `json:"session"`
	Generation     int64  `json:"generation"`
	ProjectKey     string `json:"project_key"`
	RepoRoot       string `json:"repo_root"`
	QuestionSHA256 string `json:"question_sha256"`
	Agent          string `json:"agent"`
	Model          string `json:"model"`
	Effort         string `json:"effort"`
}

type ConsultMetadata struct {
	Job            string `json:"job"`
	Session        string `json:"session"`
	Generation     int64  `json:"generation"`
	QuestionSHA256 string `json:"question_sha256"`
	Model          string `json:"model"`
	Effort         string `json:"effort"`
	Status         string `json:"status"`
	Bytes          int    `json:"bytes"`
	SHA256         string `json:"sha256"`
}

// NewConsultReservation constructs the host contract from resolved plain-string settings.
func NewConsultReservation(job, session, projectKey, repoRoot, question string, generation int64, agent, model, effort string) ConsultReservation {
	hash := sha256.Sum256([]byte(question))
	return ConsultReservation{job, session, generation, projectKey, repoRoot, hex.EncodeToString(hash[:]), agent, model, effort}
}
func consultPath(stateRoot, projectKey, job, leaf string) (string, error) {
	if len(projectKey) != 16 || len(job) != 64 || !validJobID(job) {
		return "", errors.New("invalid consult path component")
	}
	for _, c := range projectKey {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", errors.New("invalid consult path component")
		}
	}
	if leaf != "answer.md" && leaf != "metadata.json" && leaf != "reservation.json" {
		return "", errors.New("invalid consult artifact")
	}
	base := filepath.Join(stateRoot, "projects", projectKey, "consults", job)
	path := filepath.Join(base, leaf)
	return path, nil
}

func loadConsultReservation(stateRoot, projectKey, job string, generation int64, session, repoRoot, questionHash, agent, model, effort string) (*ConsultReservation, error) {
	path, err := consultPath(stateRoot, projectKey, job, "reservation.json")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r ConsultReservation
	if json.Unmarshal(data, &r) != nil {
		return nil, errors.New("invalid consult reservation")
	}
	want := ConsultReservation{Job: job, Session: session, Generation: generation, ProjectKey: projectKey, RepoRoot: repoRoot, QuestionSHA256: questionHash, Agent: agent, Model: model, Effort: effort}
	if r != want {
		return nil, errors.New("consult reservation does not match launch")
	}
	return &r, nil
}

func publishConsult(stateRoot string, r ConsultReservation, data []byte, status string) error {
	answer, err := consultPath(stateRoot, r.ProjectKey, r.Job, "answer.md")
	if err != nil {
		return err
	}
	metaPath := filepath.Join(filepath.Dir(answer), "metadata.json")
	if err = os.Remove(metaPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = atomicWrite(answer, data); err != nil {
		return err
	}
	hash := sha256.Sum256(data)
	meta, _ := json.Marshal(ConsultMetadata{r.Job, r.Session, r.Generation, r.QuestionSHA256, r.Model, r.Effort, status, len(data), hex.EncodeToString(hash[:])})
	if err = atomicWrite(metaPath, meta); err != nil {
		_ = os.Remove(answer)
		return err
	}
	return nil
}

func settleInterruptedConsult(stateRoot, jobID string, job *Record, generation int64, token string, now float64) string {
	values := recordMap(job)
	project, _ := values["consultProjectKey"].(string)
	read := func(name string) ([]byte, error) {
		path, err := consultPath(stateRoot, project, jobID, name)
		if err != nil {
			return nil, err
		}
		return os.ReadFile(path)
	}
	data, err := read("reservation.json")
	var r ConsultReservation
	if err != nil || json.Unmarshal(data, &r) != nil || r.Job != jobID || r.Generation != generation || r.ProjectKey != project {
		return "UNCONFIRMED"
	}
	if metaData, metaErr := read("metadata.json"); metaErr == nil {
		var meta ConsultMetadata
		answer, answerErr := read("answer.md")
		hash := sha256.Sum256(answer)
		if answerErr == nil && json.Unmarshal(metaData, &meta) == nil && meta.Status == "complete" && meta.Job == jobID && meta.Session == r.Session && meta.Generation == generation && meta.QuestionSHA256 == r.QuestionSHA256 && meta.Model == r.Model && meta.Effort == r.Effort && meta.SHA256 == hex.EncodeToString(hash[:]) && meta.Bytes == len(answer) {
			if finishJob(filepath.Join(stateRoot, "codex_exec_mcp", "jobs"), jobID, "SUCCEEDED", "", nil, "", now, FinishOptions{Generation: &generation, Token: token}) == nil {
				_ = os.Remove(stagePath(stateRoot, jobID))
				return "FINALIZED"
			}
			return "UNCONFIRMED"
		}
	}
	stage := stagePath(stateRoot, jobID)
	answer, _ := os.ReadFile(stage)
	if publishConsult(stateRoot, r, answer, "partial") != nil {
		return "UNCONFIRMED"
	}
	if finishJob(filepath.Join(stateRoot, "codex_exec_mcp", "jobs"), jobID, "FAILED", "CONSULT_PARTIAL", nil, "Consult was interrupted; any available answer is partial", now, FinishOptions{Generation: &generation, Token: token}) != nil {
		return "UNCONFIRMED"
	}
	_ = os.Remove(stage)
	return "FINALIZED"
}

func stagePath(stateRoot, job string) string {
	return filepath.Join(stateRoot, "codex_exec_mcp", "jobs", job+".consult-last-message")
}

package main

import (
	"purser-hook/internal/contextio"
	"purser-hook/internal/jobs"
	"purser-hook/internal/models"
)

func wireConsultStarter() {
	jobs.SetConsultLauncher(func(id string, generation int64, token string) error {
		return launchHost(stateRoot(), id, generation, token)
	})
	contextio.SetConsultStarter(startConsult)
}

func startConsult(session, cwd, question string) (string, error) {
	config, err := gearConfig(cwd)
	if err != nil {
		return "", err
	}
	model, effort, err := models.SelectAdvisor(config)
	if err != nil {
		return "", err
	}
	if _, err = jobs.StartConsult(stateRoot(), session, cwd, question, "codex", model, effort); err != nil {
		return "", err
	}
	return model + " / " + effort, nil
}

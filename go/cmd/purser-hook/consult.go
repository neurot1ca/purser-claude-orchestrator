package main

import (
	"flag"
	"fmt"
	"io"

	"purser-hook/internal/contextio"
	"purser-hook/internal/jobs"
	"purser-hook/internal/models"
)

func consultWakeMain(args []string) {
	flags := flag.NewFlagSet("consult-wake", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	cwd := flags.String("cwd", "", "")
	session := flags.String("session", "", "")
	token := flags.String("token", "", "")
	release := flags.Bool("release", false, "")
	status := "none"
	if flags.Parse(args) == nil && flags.NArg() == 0 && (!*release || *token != "") {
		if repo := contextio.ProjectRoot(map[string]any{"cwd": *cwd}); repo != "" {
			status = contextio.ConsultWake(stateRoot(), contextio.ProjectKey(repo), *session, *token, *release)
		}
	}
	fmt.Println(status)
}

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

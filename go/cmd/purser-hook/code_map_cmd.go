package main

import (
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"purser-hook/internal/contextio"
	"purser-hook/internal/enforce"
)

func codeMapMain(args []string) (exitCode int) {
	flags := flag.NewFlagSet("code-map", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	repo := flags.String("repo", "", "repository path")
	budgetSeconds := flags.Float64("budget-seconds", 60, "completion budget in seconds")
	completionToken := flags.String("completion-token", "", "internal completion ownership token")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *repo == "" || *budgetSeconds <= 0 || math.IsNaN(*budgetSeconds) || math.IsInf(*budgetSeconds, 0) {
		return codeMapError(fmt.Errorf("usage: purser-hook code-map --repo <path> [--budget-seconds N]"))
	}
	if *budgetSeconds > 60 {
		*budgetSeconds = 60
	}
	root, err := filepath.Abs(*repo)
	if err != nil {
		return codeMapError(err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return codeMapError(err)
	}
	marker := filepath.Join(stateRoot(), "projects", contextio.ProjectKey(root), "code-map", "completion.lock")
	if *completionToken != "" {
		data, readErr := os.ReadFile(marker)
		if readErr != nil || string(data) != *completionToken {
			return codeMapError(fmt.Errorf("completion marker ownership changed"))
		}
		defer func() {
			if err := enforce.ReleaseCodeMapCompletion(marker, *completionToken); err != nil {
				fmt.Fprintf(os.Stderr, "Code map completion marker removal failed: %v\n", err)
				exitCode = 1
			}
		}()
	}
	path, status := enforce.RunCodeMapCompletion(root, stateRoot(), time.Duration(*budgetSeconds*float64(time.Second)))
	if _, err = fmt.Fprintf(os.Stdout, "CODE_MAP=%s STATUS=%s\n", path, status); err != nil {
		return 1
	}
	if status == "UNAVAILABLE" {
		return 1
	}
	return 0
}

func codeMapError(err error) int {
	_, _ = fmt.Fprintln(os.Stderr, "Code map completion failed: "+err.Error())
	return 2
}

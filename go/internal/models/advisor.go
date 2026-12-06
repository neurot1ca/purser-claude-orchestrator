package models

import (
	"encoding/json"
	"errors"
	"regexp"
)

var advisorAstra = regexp.MustCompile(`^gpt-([0-9]+(?:\.[0-9]+)*)-astra$`)

// SelectAdvisor resolves the optional advisor role and verifies its model and effort.
func SelectAdvisor(config map[string]any) (string, string, error) {
	role, exists := config["advisor"].(map[string]any)
	if _, present := config["advisor"]; present && !exists {
		return "", "", errors.New("advisor configuration must be a table")
	}
	agent := "codex"
	if value, ok := role["agent"]; ok {
		var valid bool
		agent, valid = value.(string)
		if !valid || agent != "codex" {
			return "", "", errors.New("advisor agent must be codex")
		}
	}
	model, explicit := role["model"].(string)
	if role["model"] != nil && !explicit || explicit && model == "" {
		return "", "", errors.New("advisor model must be a non-empty string")
	}
	effort, hasEffort := role["effort"].(string)
	if role["effort"] != nil && !hasEffort {
		return "", "", errors.New("advisor effort must be a string")
	}
	data, err := codexCapabilityListing()
	if err != nil {
		return "", "", errors.New("advisor Codex model listing unavailable: " + err.Error())
	}
	if _, err = parseListing("codex", string(data)); err != nil {
		return "", "", errors.New("advisor Codex model listing invalid: " + err.Error())
	}
	var listing struct {
		Models []struct {
			Slug       string `json:"slug"`
			Visibility string `json:"visibility"`
			Levels     []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if err = json.Unmarshal(data, &listing); err != nil || listing.Models == nil {
		return "", "", errors.New("advisor Codex capability data unavailable")
	}
	if !explicit {
		version := ""
		for _, item := range listing.Models {
			parts := advisorAstra.FindStringSubmatch(item.Slug)
			if item.Visibility != "list" || len(parts) != 2 {
				continue
			}
			if model == "" || compareVersionNumbers(parts[1], version) > 0 {
				model, version = item.Slug, parts[1]
			}
		}
		if model == "" {
			return "", "", errors.New("no visible Codex Astra advisor model")
		}
	}
	for _, item := range listing.Models {
		if item.Slug != model || item.Visibility != "list" {
			continue
		}
		if hasEffort {
			for _, level := range item.Levels {
				if level.Effort == effort {
					return model, effort, nil
				}
			}
			return "", "", errors.New("advisor model does not support configured effort " + effort)
		}
		for _, preferred := range []string{"xhigh", "high"} {
			for _, level := range item.Levels {
				if level.Effort == preferred {
					return model, preferred, nil
				}
			}
		}
		return "", "", errors.New("advisor model supports neither xhigh nor high effort")
	}
	return "", "", errors.New("advisor model unavailable: " + model)
}

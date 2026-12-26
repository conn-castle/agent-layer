package main

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/quota"
)

var quotaSelector = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

func quotaUsage(message string) error {
	return &agentdispatch.ExitError{Code: agentdispatch.ExitUsage, Message: message}
}

// Validate every selector before reading project configuration or credentials.
func (o dispatchQuotaFlags) sources() ([]quota.Source, error) {
	if o.timeout <= 0 || o.timeout > time.Minute {
		return nil, quotaUsage("quota timeout must be greater than zero and at most 1m")
	}
	if o.retries < 0 || o.retries > 5 {
		return nil, quotaUsage("quota --retries must be between 0 and 5")
	}
	targets := agentdispatch.TargetNames(nil)
	agents := o.agents
	if len(agents) == 0 && len(o.profiles) == 0 {
		agents = targets
	}
	sources := make([]quota.Source, 0, len(agents)+len(o.profiles))
	for _, name := range agents {
		agent := strings.ToLower(strings.TrimSpace(name))
		if !slices.Contains(targets, agent) {
			return nil, quotaUsage("unknown dispatch agent in --agent")
		}
		sources = append(sources, quota.Source{Selector: agent, Agent: agent})
	}
	for _, argument := range o.profiles {
		label, value, assigned := strings.Cut(argument, "=")
		agent, file, split := strings.Cut(value, ":")
		agent = strings.ToLower(strings.TrimSpace(agent))
		if !assigned || !split || !quotaSelector.MatchString(label) || !slices.Contains(targets, agent) || strings.TrimSpace(file) == "" || strings.ContainsRune(file, 0) {
			return nil, quotaUsage("quota profile must be LABEL=AGENT:FILE")
		}
		sources = append(sources, quota.Source{Selector: label, Agent: agent, File: file})
	}
	selectors := make(map[string]*quota.Source, len(sources))
	for i := range sources {
		source := &sources[i]
		if selectors[source.Selector] != nil {
			return nil, quotaUsage("quota selectors must be unique")
		}
		selectors[source.Selector] = source
	}
	for _, argument := range o.expected {
		source, value := quotaAssignment(selectors, argument)
		if source == nil || source.Expected != "" {
			return nil, quotaUsage("quota --expect-account requires one SELECTOR=ID per selected account")
		}
		source.Expected = value
	}
	for _, argument := range o.models {
		source, value := quotaAssignment(selectors, argument)
		if source == nil {
			return nil, quotaUsage("quota --model requires SELECTOR=MODEL for a selected account")
		}
		source.Models = append(source.Models, value)
	}
	return sources, nil
}

func quotaAssignment(selectors map[string]*quota.Source, argument string) (*quota.Source, string) {
	key, value, assigned := strings.Cut(argument, "=")
	if !assigned || strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\x00\r\n") {
		return nil, ""
	}
	// Profile labels are exact. Only project agents accept normalized names.
	source := selectors[key]
	if source == nil {
		source = selectors[strings.ToLower(strings.TrimSpace(key))]
		if source == nil || source.File != "" {
			return nil, ""
		}
	}
	return source, value
}

func (o dispatchQuotaFlags) bindProject(sources []quota.Source, cfg config.Config) ([]quota.Source, error) {
	enabled := agentdispatch.TargetNames(&cfg)
	selected := sources[:0]
	var modelErr error
	for _, source := range sources {
		if source.File == "" {
			source.Disabled = !slices.Contains(enabled, source.Agent)
			if source.Disabled && len(o.agents) == 0 {
				if source.Expected != "" {
					return nil, quotaUsage("quota --expect-account names an agent that is not enabled")
				}
				if len(source.Models) != 0 {
					modelErr = quotaUsage("quota --model names an agent that is not enabled")
				}
				continue
			}
			source.ConfiguredModel = agentoptions.ConfiguredValue(cfg, source.Agent, agentoptions.KindModel)
		}
		selected = append(selected, source)
	}
	return selected, modelErr
}

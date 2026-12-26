package quota

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
)

const (
	// DefaultTimeout bounds subscription telemetry by default.
	DefaultTimeout = 15 * time.Second
	// MaxTimeout is the longest supported telemetry query.
	MaxTimeout = time.Minute

	// DefaultRetries counts extra HTTP attempts per quota read.
	DefaultRetries = 3
	// MaxRetries bounds additional attempts for each HTTP read.
	MaxRetries = 5
)

var (
	quotaSelector   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	supportedAgents = []string{
		agentCodex,
		agentClaude,
		agentAntigravity,
		agentGrok,
		agentMuse,
	}
)

// UsageError reports invalid caller-supplied quota selection arguments.
type UsageError struct {
	Message string
}

// Error returns the usage error message without echoing sensitive flag values.
func (e *UsageError) Error() string { return e.Message }

// Selection is a validated set of project agents, detached profiles, and model/account checks.
type Selection struct {
	sources  []Source
	expected map[string]string
	models   map[string][]string
	project  bool
}

// ParseSelection checks quota CLI selectors before any provider or project reads.
func ParseSelection(agents, profiles, expected, models []string, timeout time.Duration, retries int) (Selection, error) {
	if timeout <= 0 || timeout > MaxTimeout {
		return Selection{}, &UsageError{Message: "quota timeout must be greater than zero and at most 1m"}
	}
	if retries < 0 || retries > MaxRetries {
		return Selection{}, &UsageError{Message: "quota --retries must be between 0 and 5"}
	}
	selection := Selection{
		expected: make(map[string]string), models: make(map[string][]string),
		project: len(agents) > 0 || len(profiles) == 0,
	}
	for _, name := range agents {
		agent, ok := lookupAgent(name)
		if !ok {
			return Selection{}, &UsageError{Message: "unknown dispatch agent in --agent"}
		}
		selection.sources = append(selection.sources, Source{Selector: agent, Agent: agent})
	}
	for _, argument := range profiles {
		label, value, assigned := strings.Cut(argument, "=")
		agentName, file, split := strings.Cut(value, ":")
		agent, ok := lookupAgent(agentName)
		if !assigned || !split || !quotaSelector.MatchString(label) || !ok || strings.TrimSpace(file) == "" || strings.ContainsRune(file, 0) {
			return Selection{}, &UsageError{Message: "quota profile must be LABEL=AGENT:FILE"}
		}
		selection.sources = append(selection.sources, Source{Selector: label, Agent: agent, File: file})
	}
	selectors := make(map[string]bool)
	agentSelectors := make(map[string]bool)
	for _, source := range selection.sources {
		if selectors[source.Selector] {
			return Selection{}, &UsageError{Message: "quota selectors must be unique"}
		}
		selectors[source.Selector] = true
		if source.File == "" {
			agentSelectors[source.Selector] = true
		}
	}
	if len(selection.sources) == 0 {
		for _, agent := range supportedAgents {
			selectors[agent] = true
			agentSelectors[agent] = true
		}
	}
	for _, argument := range expected {
		key, value, ok := quotaAssignment(selectors, agentSelectors, argument)
		if !ok || selection.expected[key] != "" {
			return Selection{}, &UsageError{Message: "quota --expect-account requires one SELECTOR=ID per selected account"}
		}
		selection.expected[key] = value
	}
	for _, argument := range models {
		key, value, ok := quotaAssignment(selectors, agentSelectors, argument)
		if !ok {
			return Selection{}, &UsageError{Message: "quota --model requires SELECTOR=MODEL for a selected account"}
		}
		selection.models[key] = append(selection.models[key], value)
	}
	return selection, nil
}

func quotaAssignment(selectors, agentSelectors map[string]bool, argument string) (string, string, bool) {
	key, value, assigned := strings.Cut(argument, "=")
	if !assigned || strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\x00\r\n") {
		return "", "", false
	}
	if !selectors[key] {
		agent, ok := lookupAgent(key)
		if !ok || !agentSelectors[agent] {
			return "", "", false
		}
		key = agent
	}
	return key, value, true
}

// NeedsProject reports whether quota reads need the current Agent Layer project.
func (s Selection) NeedsProject() bool { return s.project }

// Sources binds project requests to enabled agents and their configured models.
func (s Selection) Sources(project *config.ProjectConfig) ([]Source, error) {
	sources := append([]Source(nil), s.sources...)
	if len(sources) == 0 && project != nil {
		for _, agent := range supportedAgents {
			if agentEnabled(project.Config, agent) {
				sources = append(sources, Source{Selector: agent, Agent: agent})
			}
		}
	}
	matched := make(map[string]bool)
	for i := range sources {
		source := &sources[i]
		matched[source.Selector] = true
		source.Expected = s.expected[source.Selector]
		source.Models = s.models[source.Selector]
		if source.File == "" && project != nil {
			source.ConfiguredModel = configuredModel(project.Config, source.Agent)
			source.Disabled = !agentEnabled(project.Config, source.Agent)
		}
	}
	for selector := range s.expected {
		if !matched[selector] {
			return nil, &UsageError{Message: "quota --expect-account names an agent that is not enabled"}
		}
	}
	for selector := range s.models {
		if !matched[selector] {
			return nil, &UsageError{Message: "quota --model names an agent that is not enabled"}
		}
	}
	if project == nil && s.project {
		return nil, errors.New("quota project is required")
	}
	return sources, nil
}

func lookupAgent(name string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(name))
	if !Supported(normalized) {
		return "", false
	}
	return normalized, true
}

func agentEnabled(cfg config.Config, agent string) bool {
	switch agent {
	case agentCodex:
		return config.IsAgentEnabled(cfg.Agents.Codex.Enabled)
	case agentClaude:
		return config.IsAgentEnabled(cfg.Agents.Claude.Enabled)
	case agentAntigravity:
		return config.IsAgentEnabled(cfg.Agents.Antigravity.Enabled)
	case agentGrok:
		return config.IsAgentEnabled(cfg.Agents.Grok.Enabled)
	case agentMuse:
		return config.IsAgentEnabled(cfg.Agents.Muse.Enabled)
	default:
		return false
	}
}

func configuredModel(cfg config.Config, agent string) string {
	switch agent {
	case agentCodex:
		return strings.TrimSpace(cfg.Agents.Codex.Model)
	case agentClaude:
		return strings.TrimSpace(cfg.Agents.Claude.Model)
	case agentAntigravity:
		return strings.TrimSpace(cfg.Agents.Antigravity.Model)
	case agentGrok:
		return strings.TrimSpace(cfg.Agents.Grok.Model)
	case agentMuse:
		return strings.TrimSpace(cfg.Agents.Muse.Model)
	default:
		return ""
	}
}

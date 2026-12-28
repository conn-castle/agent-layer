package wizard

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// AgentID constants matching config keys
const (
	AgentAntigravity  = "antigravity"
	AgentClaude       = "claude"
	AgentClaudeVSCode = "claude_vscode"
	AgentCodex        = "codex"
	AgentVSCode       = "vscode"
	AgentCopilotCLI   = "copilot_cli"
	AgentGrok         = "grok"
	AgentMuse         = "muse"
)

// supportedAgentKeys returns the config field keys for agent enablement in UI order.
func supportedAgentKeys() []string {
	return []string{
		"agents.antigravity.enabled",
		"agents.claude.enabled",
		"agents.claude_vscode.enabled",
		"agents.codex.enabled",
		"agents.vscode.enabled",
		"agents.copilot_cli.enabled",
		"agents.grok.enabled",
		"agents.muse.enabled",
	}
}

// SupportedAgents returns the agent IDs the wizard can configure.
// Order matches the config field catalog registration order.
func SupportedAgents() []string {
	keys := supportedAgentKeys()
	agents := make([]string, len(keys))
	for i, key := range keys {
		f, ok := config.LookupField(key)
		if !ok {
			// Defensive: key must exist in catalog.
			panic("wizard: agent field " + key + " not in config catalog")
		}
		// Extract agent ID from "agents.<id>.enabled"
		agents[i] = extractAgentID(f.Key)
	}
	return agents
}

// extractAgentID extracts the agent ID from a key like "agents.codex.enabled".
func extractAgentID(key string) string {
	// "agents." = 7 chars, ".enabled" = 8 chars
	return key[7 : len(key)-8]
}

// ApprovalModeFieldOptions returns approval mode options from the config field catalog.
// Panics if the approvals.mode field is not in the catalog (programming error).
func ApprovalModeFieldOptions() []config.FieldOption {
	f, ok := config.LookupField("approvals.mode")
	if !ok {
		panic("wizard: approvals.mode field not in config catalog")
	}
	return f.Options
}

var discoverModelsFunc = agentoptions.DiscoverModels

// modelLookup is one agent's live model discovery, shared across visits to the
// model step. Closing done publishes the result to the picker.
type modelLookup struct {
	done    chan struct{}
	out     io.Writer
	options []string
	err     error
}

// prefetchModels starts a lookup for each selected agent that has none yet.
func prefetchModels(ctx context.Context, project *config.ProjectConfig, choices *Choices, cleanup *agentoptions.DiscoveryCleanup, out io.Writer) {
	if choices.modelLookups == nil {
		choices.modelLookups = make(map[string]*modelLookup)
	}
	for agent, selected := range choices.EnabledAgents {
		if !selected || choices.modelLookups[agent] != nil || !agentoptions.HasModelDiscovery(agent) {
			continue
		}
		lookup := &modelLookup{done: make(chan struct{}), out: out}
		choices.modelLookups[agent] = lookup
		go func() {
			defer close(lookup.done)
			lookup.options, lookup.err = discoverModelsFunc(agent, agentoptions.DiscoveryRequest{
				Context: ctx, Project: project, ConfigValues: true, Cleanup: cleanup,
			})
		}()
	}
}

func selectModel(ui UI, lookup *modelLookup, title string, value *string) error {
	if script := ui.Script(); script != nil {
		return selectOptionalValue(ui, title, script.ModelOptions(title), value)
	}
	var options []string
	if lookup != nil {
		select {
		case <-lookup.done:
		default:
			_, _ = fmt.Fprintf(lookup.out, messages.WizardDiscoveringModelsFmt, title)
			<-lookup.done
		}
		if lookup.err != nil {
			if err := ui.Note(fmt.Sprintf(messages.WizardDiscoveryFailureFmt, title), fmt.Sprintf(messages.WizardDiscoveryFallbackFmt, lookup.err)); err != nil {
				return err
			}
		}
		options = lookup.options
	}
	if *value != "" && !slices.Contains(options, *value) {
		options = append([]string{*value}, options...)
	}
	return selectOptionalValue(ui, title, options, value)
}

func reasoningEffortOptions(agent string) []string {
	return agentoptions.Values(agent, agentoptions.KindReasoningEffort, agentoptions.DiscoveryRequest{})
}

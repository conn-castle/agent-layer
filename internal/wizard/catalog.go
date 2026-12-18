package wizard

import (
	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/config"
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

func selectModel(ui UI, title string, value *string) error {
	// Scripted answers are explicit configuration, not a request for suggestions.
	if scripted, ok := ui.(*ScriptedUI); ok {
		answer, _, found := lookupScriptedAnswer(scripted.answers.Select, title)
		if !found {
			return missingScriptedAnswer("select", title)
		}
		return selectOptionalValue(ui, title, []string{answer}, value)
	}
	var options []string
	if *value != "" {
		options = []string{*value}
	}
	return selectOptionalValue(ui, title, options, value)
}

func reasoningEffortOptions(agent string) []string {
	return agentoptions.Values(agent, agentoptions.KindReasoningEffort, agentoptions.DiscoveryRequest{})
}

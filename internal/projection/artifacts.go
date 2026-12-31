package projection

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
)

// Canonical repo-relative paths (slash-separated) for client-generated artifacts.
const (
	AntigravityMCPConfigPath         = ".agy/antigravity-cli/mcp_config.json"
	AntigravityMigratedMCPConfigPath = ".agy/config/mcp_config.json"
	AntigravitySettingsPath          = ".agy/antigravity-cli/settings.json"
	ClaudeSettingsPath               = ".claude/settings.json"
	ClaudeLocalSettingsPath          = ".claude/settings.local.json"
	ClaudeSkillsDir                  = ".claude/skills"
	CodexConfigPath                  = ".codex/config.toml"
	CodexRulesPath                   = ".codex/rules/default.rules"
	CopilotMCPConfigPath             = ".copilot/mcp-config.json"
	GrokConfigPath                   = ".grok/config.toml"
	GrokChimeHookPath                = ".grok/hooks/agent-layer-chime.json"
	MuseHooksPath                    = ".muse/hooks.json"
	MusePolicyReceiptPath            = ".muse/agent-layer-policy.json"
	MuseSettingsPath                 = ".muse-config/muse/settings.json"
	ProjectMCPPath                   = ".mcp.json"
	SharedSkillsDir                  = ".agents/skills"
	VSCodeMCPConfigPath              = ".vscode/mcp.json"
	VSCodeSettingsPath               = ".vscode/settings.json"
)

// Canonical provenance markers embedded in client-generated artifacts.
const (
	// GeneratedFileMarker is the header token embedded in Agent Layer-generated files.
	GeneratedFileMarker = "GENERATED FILE"
	// GrokConfigGeneratedPrefix starts every generated .grok/config.toml.
	GrokConfigGeneratedPrefix = "# " + GeneratedFileMarker + "\n"
	// grokConfigLegacyPrefix started .grok/config.toml in earlier releases.
	grokConfigLegacyPrefix = "# " + GeneratedFileMarker + " — MAY CONTAIN SECRETS\n"
	// CodexRulesGeneratedPrefix starts every generated .codex/rules/default.rules.
	CodexRulesGeneratedPrefix = "# " + GeneratedFileMarker + "\n# Source: .agent-layer/commands.allow\n"
	// ProjectMCPGeneratedBy is the "_generatedBy" marker value in .mcp.json and policy receipts.
	ProjectMCPGeneratedBy = "agent-layer"
	// ClaudeManagedLocalSettingsKey is the .claude/settings.local.json key naming the settings Agent Layer added.
	ClaudeManagedLocalSettingsKey = "agentLayerManagedSettings"
	// MuseManagedMCPKey is the settings.json key tracking legacy Agent Layer-managed Muse MCP servers.
	MuseManagedMCPKey = "agentLayerManagedMcpServers"
	// MuseApprovalHookCommandPrefix is the command prefix for Agent Layer's Muse MCP approval hook.
	MuseApprovalHookCommandPrefix = "al hook muse-mcp "
	// MuseApprovalHookMarker is the command suffix marker for Agent Layer's Muse MCP approval hook.
	MuseApprovalHookMarker = " # agent-layer-mcp-approvals"
)

// ClaudeEnabled reports whether either Claude integration (CLI or VS Code) is enabled.
func ClaudeEnabled(agents config.AgentsConfig) bool {
	return config.IsAgentEnabled(agents.Claude.Enabled) || config.IsAgentEnabled(agents.ClaudeVSCode.Enabled)
}

// VSCodeSettingsEnabled reports whether either VS Code integration that writes
// .vscode/settings.json is enabled.
func VSCodeSettingsEnabled(agents config.AgentsConfig) bool {
	return config.IsAgentEnabled(agents.VSCode.Enabled) || config.IsAgentEnabled(agents.ClaudeVSCode.Enabled)
}

// ProjectMCPEnabled reports whether any client that consumes the shared root
// .mcp.json projection is enabled.
func ProjectMCPEnabled(agents config.AgentsConfig) bool {
	return ClaudeEnabled(agents) || config.IsAgentEnabled(agents.Muse.Enabled)
}

// HasGeneratedFileMarker checks retired outputs where the marker may follow frontmatter.
func HasGeneratedFileMarker(data []byte) bool {
	return bytes.Contains(data, []byte(GeneratedFileMarker))
}

// IsGeneratedGrokConfig reports whether data is a generated .grok/config.toml.
func IsGeneratedGrokConfig(data []byte) bool {
	return bytes.HasPrefix(data, []byte(GrokConfigGeneratedPrefix)) ||
		bytes.HasPrefix(data, []byte(grokConfigLegacyPrefix))
}

// IsGeneratedCodexRules reports whether data is a generated .codex/rules/default.rules.
func IsGeneratedCodexRules(data []byte) bool {
	return bytes.HasPrefix(data, []byte(CodexRulesGeneratedPrefix))
}

// IsGeneratedProjectMCP reports whether data is a generated .mcp.json.
// Unparseable content is not ownership proof.
func IsGeneratedProjectMCP(data []byte) bool {
	var document struct {
		GeneratedBy string `json:"_generatedBy"`
	}
	return json.Unmarshal(data, &document) == nil && document.GeneratedBy == ProjectMCPGeneratedBy
}

// IsMuseApprovalHandler reports whether a PermissionRequest handler runs our MCP approval hook.
func IsMuseApprovalHandler(handler any) bool {
	object, _ := handler.(map[string]any)
	command, _ := object["command"].(string)
	return strings.HasPrefix(command, MuseApprovalHookCommandPrefix) && strings.HasSuffix(command, MuseApprovalHookMarker)
}

// HasMuseApprovalHook reports whether a Muse hooks document contains Agent
// Layer's MCP approval hook. A damaged document that retains the hook text
// counts as owned, so cleanup fails loudly instead of stranding the hook.
func HasMuseApprovalHook(data []byte) bool {
	if !bytes.Contains(data, []byte(MuseApprovalHookCommandPrefix)) || !bytes.Contains(data, []byte(MuseApprovalHookMarker)) {
		return false
	}
	// Decode into maps: struct fields would also match differently cased user keys.
	var document map[string]any
	if json.Unmarshal(data, &document) != nil {
		return true
	}
	hooksValue, present := document["hooks"]
	hooks, ok := hooksValue.(map[string]any)
	if !ok {
		return present
	}
	entriesValue, present := hooks["PermissionRequest"]
	entries, ok := entriesValue.([]any)
	if !ok {
		return present
	}
	for _, value := range entries {
		entry, _ := value.(map[string]any)
		handlers, ok := entry["hooks"].([]any)
		if !ok || slices.ContainsFunc(handlers, IsMuseApprovalHandler) {
			return true
		}
	}
	return false
}

// ManagedNames returns the exact names from a decoded ownership marker. Legacy
// Muse sync copied project keys verbatim, including whitespace.
// A single invalid entry invalidates the entire ownership record.
func ManagedNames(marker any) []string {
	entries, ok := marker.([]any)
	if !ok || len(entries) == 0 {
		return nil
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		name, ok := entry.(string)
		if !ok || name == "" {
			return nil
		}
		names[i] = name
	}
	return names
}

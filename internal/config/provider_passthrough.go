package config

import (
	"path/filepath"

	"github.com/google/shlex"
)

// ProviderPassthrough stores raw provider-native config from an `agent_specific`
// TOML table. It is an escape hatch for settings Agent Layer does not model;
// Agent Layer-owned settings belong in typed fields.
type ProviderPassthrough = map[string]any

const (
	// CodexApprovalPolicyKey is the top-level Codex config key for approval mode.
	CodexApprovalPolicyKey = "approval_policy"
	// CodexMCPServersKey is the top-level Codex config key for MCP servers.
	CodexMCPServersKey = "mcp_servers"
	// CodexModelKey is the top-level Codex config key for model selection.
	CodexModelKey = "model"
	// CodexReasoningEffortKey is the top-level Codex config key for reasoning effort.
	CodexReasoningEffortKey = "model_reasoning_effort"
	// CodexProjectsKey is the top-level Codex config key for trusted projects.
	CodexProjectsKey = "projects"
	// CodexSandboxModeKey is the top-level Codex config key for sandbox mode.
	CodexSandboxModeKey = "sandbox_mode"
	// CodexWebSearchKey is the top-level Codex config key for web search.
	CodexWebSearchKey = "web_search"

	// CodexSandboxReadOnly denies all writes. Codex applies it by default to
	// `codex exec`, so headless dispatch inherits it unless it is set.
	CodexSandboxReadOnly = "read-only"
	// CodexSandboxWorkspaceWrite permits writes inside the working directory and
	// temporary directories. It matches Codex's own default preset for a
	// version-controlled folder and still protects `.git` and denies network.
	CodexSandboxWorkspaceWrite = "workspace-write"
	// CodexSandboxDangerFullAccess disables the sandbox entirely.
	CodexSandboxDangerFullAccess = "danger-full-access"
	// CodexFeatureAppsKey is the Codex [features] key controlling built-in apps.
	CodexFeatureAppsKey = "apps"
	// PluginsKey is the provider-native key used for plugin settings.
	PluginsKey = "plugins"
	// ClaudeProjectedStatuslinePath is the workspace-relative generated script.
	ClaudeProjectedStatuslinePath = ".claude/claude-statusline.sh"
)

var codexBrowserFeatureKeys = []string{browserUseFeatureKey, "in_app_browser", "computer_use"}

// CodexManagedTopLevelKeys returns top-level .codex/config.toml keys managed by
// Agent Layer. The returned slice is caller-owned.
func CodexManagedTopLevelKeys() []string {
	return []string{
		CodexApprovalPolicyKey,
		CodexMCPServersKey,
		CodexModelKey,
		CodexReasoningEffortKey,
		CodexProjectsKey,
		CodexSandboxModeKey,
		CodexWebSearchKey,
	}
}

// CodexBrowserFeatureKeys returns the Codex [features] keys controlled by the
// browser/computer-use wizard toggle.
func CodexBrowserFeatureKeys() []string {
	return append([]string(nil), codexBrowserFeatureKeys...)
}

// CodexKnownManagedFeatureKeys returns Codex [features] keys Agent Layer knows
// how to remove when absent from the current projection.
func CodexKnownManagedFeatureKeys() []string {
	keys := make([]string, 0, 2+len(codexBrowserFeatureKeys))
	keys = append(keys, CodexFeatureAppsKey)
	keys = append(keys, PluginsKey)
	keys = append(keys, codexBrowserFeatureKeys...)
	return keys
}

// HasProviderPassthroughKey returns true when passthrough defines a top-level key.
func HasProviderPassthroughKey(passthrough map[string]any, key string) bool {
	if len(passthrough) == 0 {
		return false
	}
	_, ok := passthrough[key]
	return ok
}

// OverridesStatuslineCommand reports whether Claude passthrough replaces the
// generated command. Other fields in a statusLine table merge into defaults.
func (c ClaudeConfig) OverridesStatuslineCommand() bool {
	statusline, exists := c.AgentSpecific["statusLine"]
	if !exists {
		return false
	}
	fields, isTable := statusline.(map[string]any)
	return !isTable || HasProviderPassthroughKey(fields, "command")
}

// UsesStatuslineSource reports whether Claude uses the managed script directly
// or names its projected path as a literal word in an override command.
func (c ClaudeConfig) UsesStatuslineSource(workspaceRoot string) bool {
	if !c.OverridesStatuslineCommand() {
		return true
	}
	fields, _ := c.AgentSpecific["statusLine"].(map[string]any)
	command, _ := fields["command"].(string)
	words, err := shlex.Split(command)
	if err != nil {
		return false
	}
	relative := filepath.FromSlash(ClaudeProjectedStatuslinePath)
	absolute, absErr := filepath.Abs(filepath.Join(workspaceRoot, relative))
	for _, word := range words {
		path := filepath.Clean(word)
		if path == relative || (absErr == nil && path == absolute) {
			return true
		}
	}
	return false
}

// OverridesStatusline reports whether Codex passthrough defines a native field list.
func (c CodexConfig) OverridesStatusline() bool {
	tui, _ := c.AgentSpecific["tui"].(map[string]any)
	return HasProviderPassthroughKey(tui, "status_line")
}

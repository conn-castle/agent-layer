package config

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
)

// MCP transport type constants.
const (
	TransportHTTP  = "http"
	TransportStdio = "stdio"

	HTTPTransportSSE        = "sse"
	HTTPTransportStreamable = "streamable"
)

// isValidApprovalMode checks the value against the config field catalog.
func isValidApprovalMode(mode string) bool {
	field, ok := LookupField(approvalsModeKey)
	if !ok {
		return false
	}
	return slices.ContainsFunc(field.Options, func(opt FieldOption) bool { return opt.Value == mode })
}

// validClients lists clients that can appear in mcp.servers[].clients.
// "claude_vscode" is intentionally absent — the Claude VS Code extension shares
// .mcp.json with Claude CLI, so "claude" covers both.
// See Decision p12-unified-vscode-launcher.
var validClients = map[string]struct{}{
	agentAntigravity: {},
	agentClaude:      {},
	"vscode":         {},
	agentCodex:       {},
	"copilot":        {},
	agentGrok:        {},
	agentMuse:        {},
}

var validHTTPTransports = map[string]struct{}{
	HTTPTransportSSE:        {},
	HTTPTransportStreamable: {},
}

var validWarningNoiseModes = map[string]struct{}{
	"":        {},
	"default": {},
	"reduce":  {},
	"quiet":   {},
}

// Validate ensures the config is complete and consistent.
func (c *Config) Validate(path string) error {
	if !isValidApprovalMode(c.Approvals.Mode) {
		return fmt.Errorf(messages.ConfigApprovalsModeInvalidFmt, path)
	}

	// Retired model state must remain visible to transition gates even when
	// required enabled fields are missing from a partially configured project.
	if err := validateAntigravityModelSource(path, c.Agents.Antigravity); err != nil {
		return err
	}
	if c.Agents.Antigravity.Enabled == nil {
		return fmt.Errorf(messages.ConfigAntigravityEnabledRequiredFmt, path)
	}
	if c.Agents.Claude.Enabled == nil {
		return fmt.Errorf(messages.ConfigClaudeEnabledRequiredFmt, path)
	}
	if c.Agents.ClaudeVSCode.Enabled == nil {
		return fmt.Errorf(messages.ConfigClaudeVSCodeEnabledRequiredFmt, path)
	}
	if c.Agents.Codex.Enabled == nil {
		return fmt.Errorf(messages.ConfigCodexEnabledRequiredFmt, path)
	}
	if c.Agents.VSCode.Enabled == nil {
		return fmt.Errorf(messages.ConfigVSCodeEnabledRequiredFmt, path)
	}
	if c.Agents.CopilotCLI.Enabled == nil {
		return fmt.Errorf(messages.ConfigCopilotCLIEnabledRequiredFmt, path)
	}
	if c.Agents.Grok.Enabled == nil {
		return fmt.Errorf(messages.ConfigGrokEnabledRequiredFmt, path)
	}
	if err := validateGrokAgentSpecific(path, c.Agents.Grok); err != nil {
		return err
	}
	if err := validateAgentAuthMethods(path, c.Agents); err != nil {
		return err
	}
	if strings.TrimSpace(c.Agents.CopilotCLI.ReasoningEffort) != "" {
		return fmt.Errorf(messages.ConfigCopilotCLIReasoningEffortUnsupportedFmt, path)
	}
	if c.Dispatch.MaxDepth != nil && *c.Dispatch.MaxDepth <= 0 {
		return fmt.Errorf(messages.ConfigDispatchMaxDepthInvalidFmt, path)
	}
	if err := validateDispatchSessionRetention(path, c.Dispatch); err != nil {
		return err
	}
	if days := c.Dispatch.ReservationExpiryDays; days != nil && (*days <= 0 || dispatchDaysOverflow(*days)) {
		return fmt.Errorf(messages.ConfigDispatchReservationExpiryInvalidFmt, path)
	}
	if err := validateDispatchMCPTimeouts(path, c.Dispatch); err != nil {
		return err
	}

	// Model and reasoning-effort validation: agent model values
	// (agents.antigravity.model, agents.claude.model, agents.codex.model) and
	// reasoning-effort values (agents.claude.reasoning_effort,
	// agents.codex.reasoning_effort) are intentionally NOT validated here. The
	// field catalog (fields.go) defines known options with AllowCustom: true,
	// meaning arbitrary strings are accepted. The downstream client is the
	// authority on which model and effort combinations are valid — Claude Code
	// applies reasoning effort where the active model supports it and ignores it
	// otherwise. See Decision config-field-catalog.
	// (Copilot CLI is the lone exception above: it exposes no reasoning-effort control at
	// all, so a value there is rejected outright.)

	seenServerIDs := make(map[string]int, len(c.MCP.Servers))
	for i, server := range c.MCP.Servers {
		if server.ID == "" {
			return fmt.Errorf(messages.ConfigMcpServerIDRequiredFmt, path, i)
		}
		if server.ID == agentLayerServerID {
			return fmt.Errorf(messages.ConfigMcpServerIDReservedFmt, path, i)
		}
		if firstIndex, ok := seenServerIDs[server.ID]; ok {
			return fmt.Errorf(messages.ConfigMcpServerIDDuplicateFmt, path, i, server.ID, firstIndex)
		}
		seenServerIDs[server.ID] = i
		if server.Enabled == nil {
			return fmt.Errorf(messages.ConfigMcpServerEnabledRequiredFmt, path, i)
		}
		switch server.Transport {
		case TransportHTTP:
			// Silently strip stdio-only fields; they are meaningless for HTTP.
			c.MCP.Servers[i].Command = ""
			c.MCP.Servers[i].Args = nil
			c.MCP.Servers[i].Env = nil
			if server.URL == "" {
				return fmt.Errorf(messages.ConfigMcpServerURLRequiredFmt, path, i)
			}
			if server.HTTPTransport != "" {
				if _, ok := validHTTPTransports[server.HTTPTransport]; !ok {
					return fmt.Errorf(messages.ConfigMcpServerHTTPTransportInvalidFmt, path, i)
				}
			}
			if server.Auth != "" && server.Auth != MCPAuthOAuth {
				return fmt.Errorf(messages.ConfigMcpServerAuthInvalidFmt, path, i)
			}
		case TransportStdio:
			// Silently strip HTTP-only fields; they are meaningless for stdio.
			c.MCP.Servers[i].HTTPTransport = ""
			c.MCP.Servers[i].URL = ""
			c.MCP.Servers[i].Headers = nil
			c.MCP.Servers[i].Auth = ""
			if server.Command == "" {
				return fmt.Errorf(messages.ConfigMcpServerCommandRequiredFmt, path, i)
			}
			if keys := ReferencedAPIKeyEnvVars(server.Command); len(keys) > 0 {
				return fmt.Errorf("%s: mcp.servers[%d].command must not reference agent API key %s; pass agent API keys via mcp.servers[%d].env instead", path, i, strings.Join(keys, ", "), i)
			}
			if keys := ReferencedAPIKeyEnvVars(server.Args...); len(keys) > 0 {
				return fmt.Errorf("%s: mcp.servers[%d].args must not reference agent API key %s; pass agent API keys via mcp.servers[%d].env instead", path, i, strings.Join(keys, ", "), i)
			}
		default:
			return fmt.Errorf(messages.ConfigMcpServerTransportInvalidFmt, path, i)
		}

		for _, client := range server.Clients {
			if _, ok := validClients[client]; !ok {
				return fmt.Errorf(messages.ConfigMcpServerClientInvalidFmt, path, i, client)
			}
		}
		for _, goos := range server.OS {
			if !slices.Contains(supportedMCPServerOSes, goos) {
				return fmt.Errorf(messages.ConfigMcpServerOSInvalidFmt, path, i, goos, strings.Join(supportedMCPServerOSes, ", "))
			}
		}
	}
	if err := validateVSCodeRootMCP(path, *c); err != nil {
		return err
	}

	if err := ValidateInstructions(path, c.Instructions); err != nil {
		return err
	}
	if err := validateSkills(path, c.Skills); err != nil {
		return err
	}
	if err := validateUserConfigSettings(path, c.UserConfig); err != nil {
		return err
	}

	if err := validateWarnings(path, c.Warnings); err != nil {
		return err
	}

	return nil
}

// validateVSCodeRootMCP prevents VS Code from importing servers that its own
// client selection excludes. VS Code discovers the generated root .mcp.json and
// ignores its enabled fields; that file holds the Claude projection when either
// Claude integration is enabled and the Muse projection when Muse is enabled.
func validateVSCodeRootMCP(path string, cfg Config) error {
	if !IsAgentEnabled(cfg.Agents.VSCode.Enabled) {
		return nil
	}

	museConsumesRoot := IsAgentEnabled(cfg.Agents.Muse.Enabled)
	claudeConsumesRoot := IsAgentEnabled(cfg.Agents.Claude.Enabled) || IsAgentEnabled(cfg.Agents.ClaudeVSCode.Enabled)
	for i, server := range cfg.MCP.Servers {
		if !IsAgentEnabled(server.Enabled) || server.AppliesToClient("vscode") {
			continue
		}
		entersRoot := (museConsumesRoot && server.AppliesToClient(agentMuse)) ||
			(claudeConsumesRoot && server.AppliesToClient(agentClaude))
		if entersRoot {
			return fmt.Errorf(messages.ConfigMcpServerVSCodeRootFileFmt, path, server.ID, i)
		}
	}
	return nil
}

func validateAgentAuthMethods(path string, agents AgentsConfig) error {
	checks := []struct {
		name  string
		value string
	}{
		{agentAntigravity, agents.Antigravity.AuthMethod},
		{agentClaude, agents.Claude.AuthMethod},
		{agentCodex, agents.Codex.AuthMethod},
		{agentGrok, agents.Grok.AuthMethod},
		{agentMuse, agents.Muse.AuthMethod},
	}
	for _, check := range checks {
		switch check.value {
		case "", AuthMethodSubscription, AuthMethodAPIKey:
		default:
			return fmt.Errorf(messages.ConfigAgentAuthMethodInvalidFmt, path, check.name, check.value)
		}
	}
	return nil
}

func validateAntigravityModelSource(path string, cfg AntigravityConfig) error {
	if HasProviderPassthroughKey(cfg.AgentSpecific, "model") {
		return fmt.Errorf("%w: "+messages.ConfigAntigravityAgentSpecificModelInvalidFmt, ErrConfigNeedsUpgrade, path)
	}
	return nil
}

func validateGrokAgentSpecific(path string, cfg GrokConfig) error {
	if HasProviderPassthroughKey(cfg.AgentSpecific, "permission") {
		return fmt.Errorf(messages.ConfigGrokAgentSpecificReservedKeyFmt, path, "permission", "use approvals.mode and commands.allow")
	}
	if HasProviderPassthroughKey(cfg.AgentSpecific, "mcp_servers") {
		return fmt.Errorf(messages.ConfigGrokAgentSpecificReservedKeyFmt, path, "mcp_servers", "use [[mcp.servers]]")
	}
	if HasProviderPassthroughKey(cfg.AgentSpecific, "hooks") {
		return fmt.Errorf(messages.ConfigGrokAgentSpecificReservedKeyFmt, path, "hooks", "use notifications.chime or .grok/hooks")
	}
	keys := make([]string, 0, len(cfg.AgentSpecific))
	for key := range cfg.AgentSpecific {
		if key != PluginsKey {
			keys = append(keys, key)
		}
	}
	if len(keys) > 0 {
		sort.Strings(keys)
		return fmt.Errorf(messages.ConfigGrokAgentSpecificReservedKeyFmt, path, keys[0], "Grok project config only loads plugins; put user-level settings in GROK_HOME/config.toml")
	}
	return nil
}

// validateDispatchSessionRetention rejects non-positive day counts and values
// that cannot be represented as time.Duration.
func validateDispatchSessionRetention(path string, limits DispatchLimits) error {
	if limits.SessionRetentionDays == nil {
		return nil
	}
	days := *limits.SessionRetentionDays
	if days <= 0 || dispatchDaysOverflow(days) {
		return fmt.Errorf(messages.ConfigDispatchSessionRetentionInvalidFmt, path)
	}
	return nil
}

// validateDispatchMCPTimeouts rejects non-positive minute values and any hard
// tool timeout that does not leave recovery headroom above the bounded wait.
// Omitted values resolve to their documented product defaults first, so an
// existing config that sets only one of the two is validated against the value
// Agent Dispatch will actually use.
func validateDispatchMCPTimeouts(path string, limits DispatchLimits) error {
	if limits.MCPWaitTimeoutMinutes != nil && *limits.MCPWaitTimeoutMinutes <= 0 {
		return fmt.Errorf(messages.ConfigDispatchMCPWaitTimeoutInvalidFmt, path)
	}
	if limits.MCPToolTimeoutMinutes != nil && *limits.MCPToolTimeoutMinutes <= 0 {
		return fmt.Errorf(messages.ConfigDispatchMCPToolTimeoutInvalidFmt, path)
	}
	wait := dispatchMCPWaitTimeoutMinutes(limits)
	tool := dispatchMCPToolTimeoutMinutes(limits)
	if tool <= wait {
		return fmt.Errorf(messages.ConfigDispatchMCPTimeoutOrderInvalidFmt, path, tool, wait)
	}
	return nil
}

// validateWarnings validates optional warning thresholds.
// path is used for error context; warnings carries the thresholds; returns an error when a threshold is non-positive.
func validateWarnings(path string, warnings WarningsConfig) error {
	mode := strings.ToLower(strings.TrimSpace(warnings.NoiseMode))
	if _, ok := validWarningNoiseModes[mode]; !ok {
		return fmt.Errorf(messages.ConfigWarningNoiseModeInvalidFmt, path, warnings.NoiseMode)
	}

	thresholds := []struct {
		name  string
		value *int
	}{
		{"warnings.instruction_token_threshold", warnings.InstructionTokenThreshold},
		{"warnings.mcp_server_threshold", warnings.MCPServerThreshold},
		{"warnings.mcp_tools_total_threshold", warnings.MCPToolsTotalThreshold},
		{"warnings.mcp_server_tools_threshold", warnings.MCPServerToolsThreshold},
		{"warnings.mcp_schema_tokens_total_threshold", warnings.MCPSchemaTokensTotalThreshold},
		{"warnings.mcp_schema_tokens_server_threshold", warnings.MCPSchemaTokensServerThreshold},
	}
	for _, threshold := range thresholds {
		if threshold.value != nil && *threshold.value <= 0 {
			return fmt.Errorf(messages.ConfigWarningThresholdInvalidFmt, path, threshold.name)
		}
	}
	return nil
}

func validateUserConfigSettings(path string, uc UserConfigSettings) error {
	for i, name := range uc.ExcludeInstructions {
		if err := validateUserConfigExcludeEntry(path, "user_config.exclude_instructions", i, name); err != nil {
			return err
		}
	}
	for i, name := range uc.ExcludeSkills {
		if err := validateUserConfigExcludeEntry(path, "user_config.exclude_skills", i, name); err != nil {
			return err
		}
	}
	return nil
}

func validateUserConfigExcludeEntry(path string, field string, index int, value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fmt.Errorf("%s: %s[%d] must not be empty", path, field, index)
	}
	if trimmed != value {
		return fmt.Errorf("%s: %s[%d] %q must not have leading or trailing whitespace", path, field, index, value)
	}
	if value == "." || value == ".." || strings.ContainsAny(value, `/\`) {
		return fmt.Errorf("%s: %s[%d] %q must be an item name without path separators", path, field, index, value)
	}
	return nil
}

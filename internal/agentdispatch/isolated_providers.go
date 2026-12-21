package agentdispatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/quota"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

const (
	isolatedStageSubdir      = "isolated"
	isolatedAgyDir           = isolatedSandboxHome + "/.agy"
	isolatedGrokDir          = isolatedSandboxHome + "/.grok"
	isolatedCodexDir         = isolatedSandboxHome + "/.codex"
	isolatedClaudeSettings   = isolatedSandboxRunDir + "/claude-settings.json"
	isolatedClaudeMCPConfig  = isolatedSandboxRunDir + "/claude-mcp.json"
	isolatedMusePromptFile   = isolatedSandboxRunDir + "/prompt.txt"
	isolatedMuseHooksSandbox = isolatedSandboxWorkspace + "/.muse/hooks.json"
	isolatedGrokAgentProfile = isolatedGrokDir + "/isolated-agent.md"
	isolatedCodexConfigTOML  = "[analytics]\nenabled = false\n"
	isolatedAgyAgentMarkdown = "---\nname: isolated\ndescription: Isolated dispatch agent with no built-in tools\ntools: []\n---\nYou are running in an isolated sandbox without built-in tools or host filesystem access. Use only the tools explicitly provided in this session.\n"
	isolatedGrokConfigTOML   = "disable_web_search = true\n" +
		"[cli]\nauto_update = false\n" +
		"[features]\nbackend_tools = false\ntelemetry = false\nask_user_question = false\n" +
		"[managed_mcps]\nenabled = false\ngateway_tools_enabled = false\n" +
		"[subagents]\nenabled = false\n" +
		"[memory]\nenabled = false\n" +
		"[telemetry]\ntrace_upload = false\notel_enabled = false\n" +
		"[compat.claude]\nrules = false\nskills = false\nhooks = false\nagents = false\npermissions = false\nmcp = false\n" +
		"[compat.codex]\nrules = false\nskills = false\nhooks = false\nagents = false\npermissions = false\nmcp = false\n" +
		"[compat.cursor]\nrules = false\nskills = false\nhooks = false\nagents = false\npermissions = false\nmcp = false\n"
)

type isolatedBuildCtx struct {
	project      *config.ProjectConfig
	workDir      string
	env          []string
	prompt       []byte
	model        string
	effort       string
	targetPinned bool
	mode         string
	sessionID    string
	overrides    sessionOverrides
	staged       stagedSessionMCP
	stageDir     string
	persistHome  string
	run          *dispatchRun
}

func (b isolatedBuildCtx) login(agent, model string) quota.IsolatedCredentialRequest {
	return quota.IsolatedCredentialRequest{
		Agent: agent, Project: b.project, WorkDir: b.workDir, Env: b.env, Model: model, MinRemaining: isolatedDispatchMinRemaining,
	}
}

// bridges runs each attached session MCP server's host wrapper behind a
// sandbox socket.
func (b isolatedBuildCtx) bridges(verifyHandshake bool) []isolatedMCPBridge {
	bridges := make([]isolatedMCPBridge, 0, len(b.overrides.MCP))
	for _, srv := range normalizeSessionMCPServers(b.overrides.MCP) {
		bridges = append(bridges, isolatedMCPBridge{
			ServerName: srv.Name, Executable: b.staged.Executable,
			Args: sessionMCPWrapperArgsWithSpec(b.run.Dir, srv.Name, b.staged.SpecPath, b.staged.Digest, verifyHandshake),
		})
	}
	return bridges
}

// isolatedMCPBridgeArgs is the in-sandbox stdio command that relays one
// session MCP server's socket.
func isolatedMCPBridgeArgs(serverName string) []string {
	return []string{IsolatedBridgeCommand, isolatedBridgeFlagMCPSocket, isolatedSandboxMCPSocketPath(serverName)}
}

// allowedSkills returns the explicitly allowlisted repository skills; an
// isolated session exposes no others.
func (b isolatedBuildCtx) allowedSkills() []config.Skill {
	var allowed []config.Skill
	for _, skill := range b.project.Skills {
		if b.overrides.Skills != nil && slices.Contains(*b.overrides.Skills, skill.Name) {
			allowed = append(allowed, skill)
		}
	}
	return allowed
}

// stageSkills writes the allowlisted skills as regular files and returns their
// directory and count. The directory exists even when empty so it can mask a
// provider's home skill directory.
func (b isolatedBuildCtx) stageSkills() (string, int, error) {
	skills := b.allowedSkills()
	skillsDir := filepath.Join(b.stageDir, "skills")
	err := os.MkdirAll(skillsDir, 0o700)
	for _, skill := range skills {
		if err == nil {
			err = os.Mkdir(filepath.Join(skillsDir, skill.Name), 0o700)
		}
		if err == nil {
			err = skilltree.Materialize(skill.Tree, filepath.Join(skillsDir, skill.Name))
		}
	}
	if err != nil {
		return "", 0, wrapExitError(ExitConfig, "stage isolated session skills", err)
	}
	return skillsDir, len(skills), nil
}

func buildIsolatedProviderCommand(
	target targetMeta, project *config.ProjectConfig, workDir string, env []string, prompt []byte,
	model, effort string, targetPinned bool, mode, sessionID string, overrides sessionOverrides, run *dispatchRun,
) (providerCommand, error) {
	if target.Name == AgentCodex && mode == dispatchModeResume {
		return providerCommand{}, exitError(ExitUnavailable, "isolated Codex threads are ephemeral and cannot be resumed")
	}
	var persistHome string
	if isolatedNeedsPersistHome(target.Name) {
		var err error
		if persistHome, err = privateIsolatedHomeDir(project.Root, overrides.IsolatedHomeID); err != nil {
			return providerCommand{}, err
		}
	}
	stageDir, err := resetOverlayDir(run.Dir, isolatedStageSubdir, "", "isolated dispatch staging")
	if err != nil {
		return providerCommand{}, err
	}
	var staged stagedSessionMCP
	if len(overrides.MCP) > 0 {
		staged, err = stageSessionMCPSpec(run.Dir, workDir, env, overrides.MCP)
		if err != nil {
			return providerCommand{}, err
		}
	}
	ctx := isolatedBuildCtx{
		project: project, workDir: workDir, env: env, prompt: prompt,
		model: model, effort: effort, targetPinned: targetPinned,
		mode: mode, sessionID: sessionID, overrides: overrides,
		staged: staged, stageDir: stageDir, persistHome: persistHome, run: run,
	}
	cmd := providerCommand{
		Path: target.Binary, Env: env, Provider: target.Name, UseACP: usesACP(target.Name),
		RunMode: mode, SessionID: sessionID, SessionMCPServers: sessionMCPServerNames(overrides.MCP),
	}
	switch target.Name {
	case AgentClaude:
		return buildIsolatedClaudeCommand(cmd, ctx)
	case AgentCodex:
		return buildIsolatedCodexCommand(cmd, ctx)
	case AgentAntigravity:
		return buildIsolatedAntigravityCommand(cmd, ctx)
	case AgentGrok:
		return buildIsolatedGrokCommand(cmd, ctx)
	case AgentMuse:
		return buildIsolatedMuseCommand(cmd, ctx)
	default:
		return providerCommand{}, exitError(ExitUsage, fmt.Sprintf("unsupported isolated dispatch provider %q", target.Name))
	}
}

func buildIsolatedACPMCPServerSpecs(servers []SessionMCPServer) []acpMCPServerSpec {
	specs := make([]acpMCPServerSpec, 0, len(servers))
	for _, srv := range normalizeSessionMCPServers(servers) {
		specs = append(specs, acpMCPServerSpec{Name: srv.Name, Command: isolatedSandboxBridge, Args: isolatedMCPBridgeArgs(srv.Name), Env: []acpEnvVar{}})
	}
	return specs
}

// formatCodexIsolatedSkillsInstructions inlines the allowlisted skills, since
// isolated Codex has no filesystem to load them from.
func formatCodexIsolatedSkillsInstructions(skills []config.Skill) string {
	var b strings.Builder
	for _, skill := range skills {
		for _, file := range skill.Tree.Files() {
			if file.Path == skillEntryFile {
				fmt.Fprintf(&b, "\n<skill name=%q>\n%s\n</skill>\n", skill.Name, bytes.TrimRight(file.Data, "\n"))
			}
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "Allowlisted skills for this isolated session:\n" + b.String()
}

func writeIsolatedStageFile(path string, content []byte, label string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", wrapExitError(ExitConfig, "create directory for "+label, err)
	}
	if err := fsutil.WriteFileAtomic(path, content, 0o600); err != nil {
		return "", wrapExitError(ExitConfig, "write "+label, err)
	}
	return path, nil
}

func buildIsolatedClaudeCommand(cmd providerCommand, b isolatedBuildCtx) (providerCommand, error) {
	if err := requireFreshSessionID("Claude", b.mode, b.sessionID); err != nil {
		return providerCommand{}, err
	}
	lineage, err := claudeLineageSupported(b.run.Record.ProviderVersion)
	if err != nil {
		return providerCommand{}, exitError(ExitConfig, err.Error())
	}
	cmd.Model = resolveSetting(b.model, b.project.Config.Agents.Claude.Model, !b.targetPinned)
	cmd.Effort = resolveSetting(b.effort, b.project.Config.Agents.Claude.ReasoningEffort, !b.targetPinned && !config.HasProviderPassthroughKey(b.project.Config.Agents.Claude.AgentSpecific, "effortLevel"))
	cmd.ClaudeLineage = lineage

	settingsPath, err := writeIsolatedStageFile(filepath.Join(b.stageDir, "claude-settings.json"), []byte(`{"disableAllHooks":true,"autoMemoryEnabled":false}`+"\n"), "isolated Claude settings")
	if err != nil {
		return providerCommand{}, err
	}
	mcpDoc := claudeSessionMCPConfigDoc{MCPServers: make(map[string]claudeSessionMCPEntry, len(b.overrides.MCP))}
	for _, srv := range normalizeSessionMCPServers(b.overrides.MCP) {
		mcpDoc.MCPServers[srv.Name] = claudeSessionMCPEntry{Type: config.TransportStdio, Command: isolatedSandboxBridge, Args: isolatedMCPBridgeArgs(srv.Name)}
	}
	mcpBytes, err := json.Marshal(mcpDoc)
	if err != nil {
		return providerCommand{}, wrapExitError(ExitConfig, "encode isolated Claude MCP config", err)
	}
	mcpPath, err := writeIsolatedStageFile(filepath.Join(b.stageDir, "claude-mcp.json"), append(mcpBytes, '\n'), "isolated Claude MCP config")
	if err != nil {
		return providerCommand{}, err
	}
	skillsDir, skillCount, err := b.stageSkills()
	if err != nil {
		return providerCommand{}, err
	}
	mounts := []isolatedMount{
		{HostPath: settingsPath, SandboxPath: isolatedClaudeSettings},
		{HostPath: mcpPath, SandboxPath: isolatedClaudeMCPConfig},
	}

	args := []string{"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages"}
	if lineage {
		args = append(args, "--forward-subagent-text")
	}
	if b.mode == dispatchModeResume {
		args = append(args, "--resume", b.sessionID)
	} else {
		args = append(args, "--session-id", b.sessionID)
	}
	args = appendFlag(args, "--model", cmd.Model)
	args = appendFlag(args, "--effort", cmd.Effort)
	args = append(args, "--tools", "", "--strict-mcp-config", "--mcp-config", isolatedClaudeMCPConfig, "--settings", isolatedClaudeSettings, "--no-chrome", "--permission-mode", claudePermissionModeDontAsk)
	if skillCount > 0 {
		mounts = append(mounts, isolatedMount{HostPath: skillsDir, SandboxPath: isolatedSandboxWorkspace + "/.claude/skills"})
		args = append(args, "--setting-sources", "project")
	} else {
		args = append(args, "--setting-sources", "", "--disable-slash-commands")
	}
	for _, rule := range projection.MCPRules(sessionMCPServerNames(b.overrides.MCP), projection.ClaudeMCPRule) {
		args = append(args, "--allowedTools", rule)
	}
	cmd.Args = args
	cmd.Isolated = &isolatedLaunchSpec{
		Login: b.login(AgentClaude, cmd.Model), Path: cmd.Path, Args: args,
		PersistHomeDir: b.persistHome, Mounts: mounts, MCPBridges: b.bridges(false),
		Env: []string{
			"CLAUDE_CODE_AUTO_CONNECT_IDE=false", "ENABLE_CLAUDEAI_MCP_SERVERS=false",
			"DISABLE_TELEMETRY=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
			"CLAUDE_CODE_DISABLE_AUTO_MEMORY=1", claudePrintBackgroundWaitCeilingEnv + "=" + claudePrintBackgroundWaitCeilingValue,
		},
	}
	return cmd, nil
}

func buildIsolatedCodexCommand(cmd providerCommand, b isolatedBuildCtx) (providerCommand, error) {
	cmd.Model = resolveSetting(b.model, b.project.Config.Agents.Codex.Model, !b.targetPinned && !config.HasProviderPassthroughKey(b.project.Config.Agents.Codex.AgentSpecific, config.CodexModelKey))
	cmd.Effort = resolveSetting(b.effort, b.project.Config.Agents.Codex.ReasoningEffort, !b.targetPinned && !config.HasProviderPassthroughKey(b.project.Config.Agents.Codex.AgentSpecific, config.CodexReasoningEffortKey))
	cfgPath, err := writeIsolatedStageFile(filepath.Join(b.stageDir, "codex-config.toml"), []byte(isolatedCodexConfigTOML), "isolated Codex config.toml")
	if err != nil {
		return providerCommand{}, err
	}
	cmd.Args = []string{"app-server", stdioFlag}
	cmd.CodexIsolated = &codexIsolatedConfig{
		DeveloperInstructions: formatCodexIsolatedSkillsInstructions(b.allowedSkills()),
		MCPServers:            b.bridges(false),
	}
	cmd.Isolated = &isolatedLaunchSpec{
		Login:  b.login(AgentCodex, cmd.Model),
		Path:   cmd.Path,
		Args:   cmd.Args,
		Mounts: []isolatedMount{{HostPath: cfgPath, SandboxPath: isolatedCodexDir + "/config.toml"}},
		Env:    []string{"CODEX_HOME=" + isolatedCodexDir},
	}
	return cmd, nil
}

func buildIsolatedAntigravityCommand(cmd providerCommand, b isolatedBuildCtx) (providerCommand, error) {
	cmd.Model = resolveSetting(b.model, b.project.Config.Agents.Antigravity.Model, true)
	if derivedEffort, ok := antigravitySlugEffort(cmd.Model); ok {
		if configured := strings.TrimSpace(b.effort); configured != "" && configured != derivedEffort {
			return providerCommand{}, exitError(ExitConfig, fmt.Sprintf("Antigravity model %q requires reasoning effort %q, got %q", cmd.Model, derivedEffort, configured))
		}
		cmd.Effort = derivedEffort
	} else {
		cmd.Effort = strings.TrimSpace(b.effort)
	}
	files := []struct {
		rel, dest, label string
		data             []byte
	}{
		{"agy/isolated.md", isolatedAgyDir + "/config/agents/isolated.md", "isolated Antigravity agent profile", []byte(isolatedAgyAgentMarkdown)},
		{"agy/.migrated", isolatedAgyDir + "/config/.migrated", "isolated Antigravity migration guard", nil},
		{"agy/" + agyMCPConfigFile, isolatedAgyDir + "/config/" + agyMCPConfigFile, "isolated Antigravity MCP config", []byte(`{"mcpServers":{}}` + "\n")},
		{"agy/settings.json", isolatedAgyDir + "/antigravity-cli/settings.json", "isolated Antigravity settings", []byte(`{"permissions":{"allow":[]}}` + "\n")},
	}
	mounts := make([]isolatedMount, 0, len(files)+2)
	for _, f := range files {
		p, err := writeIsolatedStageFile(filepath.Join(b.stageDir, f.rel), f.data, f.label)
		if err != nil {
			return providerCommand{}, err
		}
		mounts = append(mounts, isolatedMount{HostPath: p, SandboxPath: f.dest})
	}
	skillsDir, skillCount, err := b.stageSkills()
	if err != nil {
		return providerCommand{}, err
	}
	mounts = append(mounts, isolatedMount{HostPath: skillsDir, SandboxPath: isolatedAgyDir + "/config/skills"})
	if skillCount > 0 {
		mounts = append(mounts, isolatedMount{HostPath: skillsDir, SandboxPath: isolatedSandboxWorkspace + "/.agents/skills"})
	}
	cmd.Args = []string{"acp", stdioFlag, "--gemini_dir=" + isolatedAgyDir, "--agent", "isolated", "--include-default-customizations=false", "--disable-telemetry", "--sandbox"}
	cmd.ACP = &acpLaunchConfig{
		WorkDir: isolatedSandboxWorkspace, Isolated: true, SessionMCPServers: cmd.SessionMCPServers,
		MCPServers: buildIsolatedACPMCPServerSpecs(b.overrides.MCP), HandshakeNonce: b.staged.Nonce, Authenticate: false,
	}
	cmd.Isolated = &isolatedLaunchSpec{
		Login: b.login(AgentAntigravity, cmd.Model), Path: cmd.Path, Args: cmd.Args,
		PersistHomeDir: b.persistHome, Mounts: mounts, MCPBridges: b.bridges(true),
		Env: []string{"AGY_CLI_DISABLE_AUTO_UPDATE=1"},
	}
	return cmd, nil
}

func buildIsolatedGrokCommand(cmd providerCommand, b isolatedBuildCtx) (providerCommand, error) {
	cmd.Model = resolveSetting(b.model, b.project.Config.Agents.Grok.Model, !b.targetPinned)
	cmd.Effort = resolveSetting(b.effort, b.project.Config.Agents.Grok.ReasoningEffort, !b.targetPinned)
	cfgPath, err := writeIsolatedStageFile(filepath.Join(b.stageDir, "grok", grokConfigFileName), []byte(isolatedGrokConfigTOML), "isolated Grok config.toml")
	if err != nil {
		return providerCommand{}, err
	}
	toolsFlag, profileTools := "", "[]"
	if len(b.overrides.MCP) > 0 {
		toolsFlag, profileTools = "search_tool,use_tool", "[search_tool, use_tool]"
	}
	profileBody := fmt.Sprintf("---\nname: isolated\ndescription: Isolated dispatch profile\ntools: %s\n---\nYou are running in an isolated sandbox without built-in tools or host filesystem access. Use only the tools explicitly provided in this session.\n", profileTools)
	profilePath, err := writeIsolatedStageFile(filepath.Join(b.stageDir, "grok", "isolated-agent.md"), []byte(profileBody), "isolated Grok agent profile")
	if err != nil {
		return providerCommand{}, err
	}
	skillsDir, _, err := b.stageSkills()
	if err != nil {
		return providerCommand{}, err
	}
	args := []string{
		"--no-auto-update", "--no-memory", "--disable-web-search", "--no-subagents",
		"--permission-mode", "default", "--tools", toolsFlag,
		"agent", "--no-leader", "--agent-profile", isolatedGrokAgentProfile,
	}
	args = appendFlag(args, "--model", cmd.Model)
	args = appendFlag(args, "--reasoning-effort", cmd.Effort)
	args = append(args, "stdio")

	cmd.Args = args
	cmd.ACP = &acpLaunchConfig{
		WorkDir: isolatedSandboxWorkspace, Isolated: true, SessionMCPServers: cmd.SessionMCPServers,
		MCPServers: buildIsolatedACPMCPServerSpecs(b.overrides.MCP), HandshakeNonce: b.staged.Nonce, Authenticate: true,
	}
	cmd.Isolated = &isolatedLaunchSpec{
		Login: b.login(AgentGrok, cmd.Model), Path: cmd.Path, Args: args, PersistHomeDir: b.persistHome,
		Mounts: []isolatedMount{
			{HostPath: cfgPath, SandboxPath: isolatedGrokDir + "/" + grokConfigFileName},
			{HostPath: profilePath, SandboxPath: isolatedGrokAgentProfile},
			{HostPath: skillsDir, SandboxPath: isolatedGrokDir + "/skills"},
		},
		MCPBridges: b.bridges(true),
		Env: []string{
			"GROK_HOME=" + isolatedGrokDir, "GROK_MEMORY=0", "GROK_SUBAGENTS=0",
			"GROK_TELEMETRY_ENABLED=0", "GROK_TELEMETRY_TRACE_UPLOAD=0", "GROK_EXTERNAL_OTEL=0",
			"GROK_DISABLE_AUTOUPDATER=1", "GROK_MANAGED_MCPS_ENABLED=0", "GROK_MANAGED_MCP_GATEWAY_TOOLS_ENABLED=0",
			"GROK_BACKEND_SEARCH=0", "GROK_ASK_USER_QUESTION=0", "GROK_CLAUDE_AGENTS_ENABLED=false", grokSandboxEnv + "=off",
		},
	}
	return cmd, nil
}

func buildIsolatedMuseCommand(cmd providerCommand, b isolatedBuildCtx) (providerCommand, error) {
	if err := requireFreshSessionID("Muse", b.mode, b.sessionID); err != nil {
		return providerCommand{}, err
	}
	promptPath, err := writeDispatchPromptFile(b.run, b.prompt, "Muse")
	if err != nil {
		return providerCommand{}, err
	}
	cmd.Model = resolveSetting(b.model, b.project.Config.Agents.Muse.Model, !b.targetPinned)
	cmd.Effort = resolveSetting(b.effort, b.project.Config.Agents.Muse.ReasoningEffort, !b.targetPinned)
	cmd.ObserveMuseApprovals = true

	args := []string{
		execSubcommand, jsonFlag, promptFileFlag, isolatedMusePromptFile,
		"--workspace", isolatedSandboxWorkspace, "--preset", "empty", "--session-id", b.sessionID,
		"--disable-web-tools", "--disable-reminders", "--disable-request-user-input",
		"--disable-write", "--disable-shell", "--no-foreign-personal-context",
		"--approval-mode", "untrusted", "--approval-judge", "off",
		"-c", "telemetry.enabled=false", "-c", "feature_config.enabled=false", "-c", "local_session_messaging.enabled=false",
	}
	args = appendFlag(args, "--model", cmd.Model)
	args = appendFlag(args, "--reasoning-effort", cmd.Effort)

	mounts := []isolatedMount{{HostPath: promptPath, SandboxPath: isolatedMusePromptFile}}
	if len(cmd.SessionMCPServers) > 0 {
		for _, name := range cmd.SessionMCPServers {
			bridgeArgs, _ := json.Marshal(isolatedMCPBridgeArgs(name))
			args = append(args, "-c", fmt.Sprintf(`mcpServers.%s={"command":%q,"args":%s,"mode":"required"}`, name, isolatedSandboxBridge, bridgeArgs))
		}
		// The bridge answers Muse's permission hook, approving only these servers' tools.
		hook := strings.Join([]string{isolatedSandboxBridge, IsolatedBridgeCommand, isolatedBridgeFlagMuseMCPAllow, strings.Join(cmd.SessionMCPServers, ",")}, " ")
		hooks := fmt.Appendf(nil, `{"hooks":{"PermissionRequest":[{"matcher":"mcp__.*","hooks":[{"type":"command","command":%q}]}]}}`+"\n", hook)
		hooksPath, err := writeIsolatedStageFile(filepath.Join(b.stageDir, "muse-hooks.json"), hooks, "isolated Muse PermissionRequest hooks")
		if err != nil {
			return providerCommand{}, err
		}
		mounts = append(mounts, isolatedMount{HostPath: hooksPath, SandboxPath: isolatedMuseHooksSandbox})
	}
	skillsDir, skillCount, err := b.stageSkills()
	if err != nil {
		return providerCommand{}, err
	}
	if skillCount > 0 {
		mounts = append(mounts, isolatedMount{HostPath: skillsDir, SandboxPath: isolatedSandboxWorkspace + "/.agents/skills"})
	}
	if len(cmd.SessionMCPServers) > 0 || skillCount > 0 {
		args = append(args, "--trust-workspace")
	}

	cmd.Args = args
	cmd.Isolated = &isolatedLaunchSpec{
		Login: b.login(AgentMuse, cmd.Model), Path: cmd.Path, Args: args,
		PersistHomeDir: b.persistHome, Mounts: mounts, MCPBridges: b.bridges(false),
		Env: []string{
			"XDG_CONFIG_HOME=" + isolatedSandboxHome + "/.config",
			"XDG_DATA_HOME=" + isolatedSandboxHome + "/.local/share",
			"XDG_STATE_HOME=" + isolatedSandboxHome + "/.local/state",
			"TBH_DISABLE_FEATURE_CONFIG=1",
		},
	}
	return cmd, nil
}

// museIsolatedServeSpec constructs an offline, credential-free isolated sandbox
// spec for `muse serve` sharing the conversation's private home directory so
// approval observation and recovery baseline queries run inside the sandbox.
func museIsolatedServeSpec(command providerCommand) isolatedLaunchSpec {
	return isolatedLaunchSpec{
		Login: quota.IsolatedCredentialRequest{Agent: AgentMuse}, Offline: true,
		Path: command.Path, PersistHomeDir: command.Isolated.PersistHomeDir,
		Args: []string{
			"serve", "--preset", "empty", "--disable-write", "--disable-shell", "--disable-request-user-input",
			"-c", "telemetry.enabled=false", "-c", "feature_config.enabled=false", "-c", "local_session_messaging.enabled=false",
		},
		Env: []string{
			// Point XDG_CONFIG_HOME at an empty tmpfs path so muse serve never
			// tries to parse the 0-byte placeholder left by --ro-bind-data on
			// /home/agent/.config/muse/auth.json while still reading shared
			// session state from XDG_DATA_HOME/XDG_STATE_HOME.
			"XDG_CONFIG_HOME=/tmp/muse-serve-config",
			"XDG_DATA_HOME=" + isolatedSandboxHome + "/.local/share",
			"XDG_STATE_HOME=" + isolatedSandboxHome + "/.local/state",
			"TBH_DISABLE_FEATURE_CONFIG=1",
		},
	}
}

package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/executableimage"
)

const (
	sandboxAlBinPath       = "/opt/bin/al"
	sandboxWorkDir         = "/sandbox/work"
	sandboxHomeDir         = "/sandbox/home"
	sandboxCfgDir          = "/sandbox/cfg"
	sandboxSockDir         = "/sandbox/sock"
	sandboxProxySockPath   = sandboxSockDir + "/proxy.sock"
	isolatedBaseSystemText = "You are running in isolated dispatch mode with no access to the host workstation, host files, or general network. Use only the explicitly authorized job tools and skill instructions provided to you."
)

// isolatedRuntime owns the host-side proxy, trusted MCP server host/pool,
// in-memory credential pipe FDs, and per-run staging directory for one isolated
// dispatch invocation.
type isolatedRuntime struct {
	proxy     *isolatedConnectProxy
	mcpHost   *isolatedMCPHost
	codexPool *codexIsolatedMCPPool
	authFiles []*os.File
	runIsoDir string
	sockDir   string
	closeOnce sync.Once
	closeErr  error
}

// Close tears down the host-side proxy, trusted MCP servers, auth pipes, and sockets.
func (r *isolatedRuntime) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		var errs []error
		for _, f := range r.authFiles {
			if f != nil {
				_ = f.Close()
			}
		}
		if r.proxy != nil {
			if err := r.proxy.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if r.mcpHost != nil {
			if err := r.mcpHost.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if r.codexPool != nil {
			if err := r.codexPool.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if r.sockDir != "" {
			if err := os.RemoveAll(r.sockDir); err != nil {
				errs = append(errs, err)
			}
		}
		r.closeErr = errors.Join(errs...)
	})
	return r.closeErr
}

func buildIsolatedProviderCommand(
	target targetMeta,
	project *config.ProjectConfig,
	sessionName string,
	workDir string,
	hostEnv []string,
	prompt []byte,
	model string,
	effort string,
	targetPinned bool,
	mode string,
	sessionID string,
	overrides sessionOverrides,
	run *dispatchRun,
	lookPath func(string) (string, error),
) (providerCommand, *isolatedRuntime, error) {
	if project == nil || run == nil {
		return providerCommand{}, nil, exitError(ExitConfig, "build isolated dispatch provider command without project or run")
	}
	if len(prompt) > MaxStdinPromptBytes {
		return providerCommand{}, nil, exitError(ExitUsage, fmt.Sprintf("dispatch prompt is %d bytes; the maximum is %d bytes", len(prompt), MaxStdinPromptBytes))
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if err := validateIsolatedStart(context.Background(), target.Name, lookPath); err != nil {
		return providerCommand{}, nil, err
	}
	if err := validateSessionMCPServersForProject(project, target, overrides.MCP); err != nil {
		return providerCommand{}, nil, err
	}
	if _, err := validateSessionSkills(project, target, overrides.Skills, "", false); err != nil {
		return providerCommand{}, nil, err
	}
	skills, err := resolveIsolatedSkillInstructions(project, overrides.Skills)
	if err != nil {
		return providerCommand{}, nil, err
	}
	bwrapPath, err := lookPath(isolatedBwrapBinary)
	if err != nil {
		return providerCommand{}, nil, exitError(ExitUnavailable, "`bwrap` (Bubblewrap) not found on PATH")
	}
	providerHostBin, err := lookPath(target.Binary)
	if err != nil {
		return providerCommand{}, nil, exitError(ExitUnavailable, fmt.Sprintf("`%s` not found on PATH", target.Binary))
	}
	resolvedProviderBin, err := resolveIsolatedProviderBinary(target.Name, providerHostBin)
	if err != nil {
		return providerCommand{}, nil, err
	}
	selfBin, err := executableimage.Self()
	if err != nil {
		return providerCommand{}, nil, wrapExitError(ExitConfig, "resolve Agent Layer binary for isolated mode", err)
	}
	if resolvedSelf, evalErr := filepath.EvalSymlinks(selfBin); evalErr == nil {
		selfBin = resolvedSelf
	}
	authProj, err := resolveIsolatedAuthProjection(target.Name, project, hostEnv)
	if err != nil {
		return providerCommand{}, nil, err
	}
	caBundlePath, err := resolveIsolatedCABundleFunc()
	if err != nil {
		return providerCommand{}, nil, err
	}

	effectiveWorkDir := workDir
	if effectiveWorkDir == "" {
		effectiveWorkDir = project.EffectiveWorkspaceRoot()
	}

	// Stage per-run isolated directories (work, cfg) inside the private run
	// directory, and a short 0700 socket directory under /tmp so Unix domain
	// socket paths stay well within Linux's 108-byte sun_path limit.
	runIsoDir := filepath.Join(run.Dir, isolatedRunDirName)
	workStageDir := filepath.Join(runIsoDir, "work")
	cfgStageDir := filepath.Join(runIsoDir, "cfg")
	sockStageDir, err := os.MkdirTemp("", "al-iso-*")
	if err != nil {
		return providerCommand{}, nil, wrapExitError(ExitConfig, "create isolated socket directory", err)
	}
	if err := os.Chmod(sockStageDir, 0o700); err != nil { // #nosec G302 -- directory requires owner execute bit for socket traversal.
		_ = os.RemoveAll(sockStageDir)
		return providerCommand{}, nil, wrapExitError(ExitConfig, "chmod isolated socket directory", err)
	}
	var homeStageDir string
	if target.Name == AgentCodex {
		// Codex isolated threads are ephemeral; never retain home across runs.
		homeStageDir = filepath.Join(runIsoDir, "home")
	} else {
		sessDir, dirErr := isolatedSessionDir(project.Root, sessionName)
		if dirErr != nil {
			_ = os.RemoveAll(sockStageDir)
			return providerCommand{}, nil, dirErr
		}
		homeStageDir = filepath.Join(sessDir, "home")
	}
	for _, dir := range []string{runIsoDir, workStageDir, cfgStageDir, homeStageDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			_ = os.RemoveAll(sockStageDir)
			return providerCommand{}, nil, wrapExitError(ExitConfig, "create isolated sandbox directory", err)
		}
	}
	// Stage private minimal name-service config so the sandbox never reads
	// host /etc/hosts or /etc/nsswitch.conf.
	if err := os.WriteFile(filepath.Join(cfgStageDir, "hosts"), []byte("127.0.0.1 localhost\n::1 localhost\n"), 0o600); err != nil {
		_ = os.RemoveAll(sockStageDir)
		return providerCommand{}, nil, wrapExitError(ExitConfig, "write isolated hosts file", err)
	}
	if err := os.WriteFile(filepath.Join(cfgStageDir, "nsswitch.conf"), []byte("hosts: files\n"), 0o600); err != nil {
		_ = os.RemoveAll(sockStageDir)
		return providerCommand{}, nil, wrapExitError(ExitConfig, "write isolated nsswitch config", err)
	}
	// Record the short socket directory path so post-crash cleanup/pruning can
	// reclaim it even if the worker exited abruptly.
	if err := os.WriteFile(filepath.Join(runIsoDir, isolatedSockDirMarker), []byte(sockStageDir), 0o600); err != nil {
		_ = os.RemoveAll(sockStageDir)
		return providerCommand{}, nil, wrapExitError(ExitConfig, "record isolated socket directory", err)
	}
	// Pre-create parent directories inside homeStageDir (0700) so Bubblewrap
	// --ro-bind-data mounts the in-memory credential projection cleanly without
	// ever writing credential bytes to disk.
	relAuth := strings.TrimPrefix(authProj.SandboxPath, sandboxHomeDir+"/")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(homeStageDir, filepath.FromSlash(relAuth))), 0o700); err != nil {
		_ = os.RemoveAll(sockStageDir)
		return providerCommand{}, nil, wrapExitError(ExitConfig, "create isolated auth mount parent", err)
	}
	authPipe, err := newIsolatedDataPipe(authProj.Data)
	if err != nil {
		_ = os.RemoveAll(sockStageDir)
		return providerCommand{}, nil, err
	}

	rt := &isolatedRuntime{runIsoDir: runIsoDir, sockDir: sockStageDir, authFiles: []*os.File{authPipe}}
	cleanupOnErr := func(cause error) (providerCommand, *isolatedRuntime, error) {
		_ = rt.Close()
		return providerCommand{}, nil, cause
	}

	proxy, err := startIsolatedConnectProxy(filepath.Join(sockStageDir, "proxy.sock"), isolatedAllowedHosts(target.Name), nil)
	if err != nil {
		return cleanupOnErr(err)
	}
	rt.proxy = proxy

	sandboxProviderBin := "/opt/bin/" + target.Name
	cmd := providerCommand{
		Path:              bwrapPath,
		Provider:          target.Name,
		RunMode:           mode,
		SessionID:         sessionID,
		SessionMCPServers: sessionMCPServerNames(overrides.MCP),
		Isolated:          true,
		IsolatedRuntime:   rt,
	}

	skillsBlock := formatIsolatedSkillsBlock(skills)
	var innerArgs []string
	var innerEnv map[string]string

	switch target.Name {
	case AgentClaude:
		if err := requireFreshSessionID("Claude", mode, sessionID); err != nil {
			return cleanupOnErr(err)
		}
		lineage, err := claudeLineageSupported(run.Record.ProviderVersion)
		if err != nil {
			return cleanupOnErr(exitError(ExitConfig, err.Error()))
		}
		if len(overrides.MCP) > 0 {
			mcpHost, _, err := startIsolatedMCPHost(run.Dir, sockStageDir, effectiveWorkDir, hostEnv, overrides.MCP, false)
			if err != nil {
				return cleanupOnErr(err)
			}
			rt.mcpHost = mcpHost
		}
		if err := writeIsolatedClaudeMCPConfig(filepath.Join(cfgStageDir, "mcp.json"), overrides.MCP); err != nil {
			return cleanupOnErr(err)
		}
		resolvedModel := resolveSetting(model, project.Config.Agents.Claude.Model, !targetPinned)
		resolvedEffort := resolveSetting(effort, project.Config.Agents.Claude.ReasoningEffort, !targetPinned && !config.HasProviderPassthroughKey(project.Config.Agents.Claude.AgentSpecific, "effortLevel"))
		cmd.Model = resolvedModel
		cmd.Effort = resolvedEffort
		cmd.ClaudeLineage = lineage

		innerArgs = []string{
			sandboxProviderBin,
			"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		}
		if lineage {
			innerArgs = append(innerArgs, "--forward-subagent-text")
		}
		if mode == dispatchModeResume {
			innerArgs = append(innerArgs, "--resume", sessionID)
		} else {
			innerArgs = append(innerArgs, "--session-id", sessionID)
		}
		innerArgs = appendFlag(innerArgs, "--model", resolvedModel)
		innerArgs = appendFlag(innerArgs, "--effort", resolvedEffort)
		innerArgs = append(innerArgs,
			"--tools", "",
			"--setting-sources", "",
			"--disable-slash-commands",
			"--no-chrome",
			"--strict-mcp-config",
			"--mcp-config", sandboxCfgDir+"/mcp.json",
			"--permission-mode", claudePermissionModeDontAsk,
		)
		for _, srv := range normalizeSessionMCPServers(overrides.MCP) {
			innerArgs = append(innerArgs, "--allowedTools", "mcp__"+srv.Name+"__*")
		}
		sysPrompt := isolatedBaseSystemText
		if skillsBlock != "" {
			sysPrompt += "\n\n" + skillsBlock
		}
		if err := os.WriteFile(filepath.Join(cfgStageDir, "system-prompt.md"), []byte(sysPrompt), 0o600); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "write isolated Claude system prompt", err))
		}
		innerArgs = append(innerArgs, "--append-system-prompt-file", sandboxCfgDir+"/system-prompt.md")
		innerEnv = map[string]string{
			"CLAUDE_CONFIG_DIR":                        sandboxHomeDir + "/.claude-config",
			"ENABLE_CLAUDEAI_MCP_SERVERS":              jsonFalseLiteral,
			"CLAUDE_CODE_AUTO_CONNECT_IDE":             jsonFalseLiteral,
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
			"DISABLE_TELEMETRY":                        "1",
			"CLAUDE_CODE_DISABLE_AUTO_MEMORY":          "1",
			"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS":     "1",
			claudePrintBackgroundWaitCeilingEnv:        claudePrintBackgroundWaitCeilingValue,
		}

	case AgentCodex:
		if mode == dispatchModeResume {
			return cleanupOnErr(exitError(ExitUnavailable, "isolated Codex conversations are ephemeral and cannot be resumed; start a new isolated dispatch instead"))
		}
		pool, dynamicTools, err := startCodexIsolatedMCPPool(context.Background(), run.Dir, effectiveWorkDir, hostEnv, overrides.MCP)
		if err != nil {
			return cleanupOnErr(err)
		}
		rt.codexPool = pool

		resolvedModel := resolveSetting(model, project.Config.Agents.Codex.Model, !targetPinned && !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexModelKey))
		resolvedEffort := resolveSetting(effort, project.Config.Agents.Codex.ReasoningEffort, !targetPinned && !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexReasoningEffortKey))
		cmd.Model = resolvedModel
		cmd.Effort = resolvedEffort
		cmd.UseCodexIsolated = true
		cmd.CodexIsolated = &codexIsolatedConfig{
			Model:                 resolvedModel,
			Effort:                resolvedEffort,
			BaseInstructions:      isolatedBaseSystemText,
			DeveloperInstructions: skillsBlock,
			DynamicTools:          dynamicTools,
			MCPPool:               pool,
		}
		codexHome := filepath.Join(homeStageDir, ".codex")
		if err := os.MkdirAll(codexHome, 0o700); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "create isolated Codex home", err))
		}
		codexCfg := "cli_auth_credentials_store = \"file\"\n\n[analytics]\n" + tomlEnabledFalse + "\n"
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(codexCfg), 0o600); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "write isolated Codex config", err))
		}
		innerArgs = []string{sandboxProviderBin, "app-server", flagStdio}
		innerEnv = map[string]string{
			"CODEX_HOME": sandboxHomeDir + "/.codex",
		}

	case AgentAntigravity:
		resolvedModel := resolveSetting(model, project.Config.Agents.Antigravity.Model, true)
		cmd.Model = resolvedModel
		if derivedEffort, ok := antigravitySlugEffort(resolvedModel); ok {
			configured := strings.TrimSpace(effort)
			if configured != "" && configured != derivedEffort {
				return cleanupOnErr(exitError(ExitConfig, fmt.Sprintf("Antigravity model %q requires reasoning effort %q, got %q", resolvedModel, derivedEffort, configured)))
			}
			cmd.Effort = derivedEffort
		} else {
			cmd.Effort = strings.TrimSpace(effort)
		}
		var staged stagedSessionMCP
		if len(overrides.MCP) > 0 {
			var mcpHost *isolatedMCPHost
			mcpHost, staged, err = startIsolatedMCPHost(run.Dir, sockStageDir, effectiveWorkDir, hostEnv, overrides.MCP, true)
			if err != nil {
				return cleanupOnErr(err)
			}
			rt.mcpHost = mcpHost
		}
		agyAgentDir := filepath.Join(workStageDir, ".agents", "agents")
		if err := os.MkdirAll(agyAgentDir, 0o700); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "create isolated Antigravity agent dir", err))
		}
		agentDoc := "---\nname: isolated\ndescription: Isolated dispatch agent\ntools: []\n---\n" + isolatedBaseSystemText + "\n"
		if skillsBlock != "" {
			agentDoc += "\n" + skillsBlock
		}
		if err := os.WriteFile(filepath.Join(agyAgentDir, "isolated.md"), []byte(agentDoc), 0o600); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "write isolated Antigravity agent profile", err))
		}
		innerArgs = []string{
			sandboxProviderBin, "acp", flagStdio,
			"--gemini_dir=" + sandboxHomeDir + "/.agy",
			"--agent", "isolated",
			"--disable-telemetry",
			"--include-default-customizations=false",
			"--sandbox",
		}
		innerEnv = map[string]string{
			"AGY_CLI_DISABLE_AUTO_UPDATE": "1",
		}
		cmd.UseACP = true
		cmd.ACP = buildIsolatedACPLaunchConfig(target, overrides.MCP, staged.Nonce)

	case AgentGrok:
		resolvedModel := resolveSetting(model, project.Config.Agents.Grok.Model, !targetPinned)
		resolvedEffort := resolveSetting(effort, project.Config.Agents.Grok.ReasoningEffort, !targetPinned)
		cmd.Model = resolvedModel
		cmd.Effort = resolvedEffort
		var staged stagedSessionMCP
		if len(overrides.MCP) > 0 {
			var mcpHost *isolatedMCPHost
			mcpHost, staged, err = startIsolatedMCPHost(run.Dir, sockStageDir, effectiveWorkDir, hostEnv, overrides.MCP, true)
			if err != nil {
				return cleanupOnErr(err)
			}
			rt.mcpHost = mcpHost
		}
		grokHome := filepath.Join(homeStageDir, ".grok")
		if err := os.MkdirAll(grokHome, 0o700); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "create isolated Grok home", err))
		}
		grokConfig := strings.Join([]string{
			"disable_web_search = true",
			"[features]",
			"backend_tools = false",
			`telemetry = "off"`,
			"title_refresh = false",
			"[managed_mcps]",
			tomlEnabledFalse,
			"gateway_tools_enabled = false",
			"[subagents]",
			tomlEnabledFalse,
			"[memory]",
			tomlEnabledFalse,
			"[telemetry]",
			"trace_upload = false",
			"otel_enabled = false",
			"[compat.claude]",
			"agents = false",
			"",
		}, "\n")
		if err := os.WriteFile(filepath.Join(grokHome, "config.toml"), []byte(grokConfig), 0o600); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "write isolated Grok config", err))
		}
		trustedFolders := "[\"" + sandboxWorkDir + "\"]\ntrusted = true\n"
		if err := os.WriteFile(filepath.Join(grokHome, "trusted_folders.toml"), []byte(trustedFolders), 0o600); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "write isolated Grok trusted folders", err))
		}
		toolsLine := "tools: \"\""
		if len(overrides.MCP) > 0 {
			toolsLine = "tools: search_tool, use_tool"
		}
		profileDoc := "---\nname: isolated\ndescription: Isolated dispatch agent\n" + toolsLine + "\n---\n" + isolatedBaseSystemText + "\n"
		if skillsBlock != "" {
			profileDoc += "\n" + skillsBlock
		}
		if err := os.WriteFile(filepath.Join(cfgStageDir, "isolated-agent.md"), []byte(profileDoc), 0o600); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "write isolated Grok agent profile", err))
		}
		innerArgs = []string{
			sandboxProviderBin,
			"--no-auto-update",
			"--no-memory",
			"--permission-mode", "default",
			"agent",
			"--no-leader",
			"--agent-profile", sandboxCfgDir + "/isolated-agent.md",
		}
		innerArgs = appendFlag(innerArgs, "--model", resolvedModel)
		innerArgs = appendFlag(innerArgs, "--reasoning-effort", resolvedEffort)
		innerArgs = append(innerArgs, "stdio")
		innerEnv = map[string]string{
			"GROK_HOME":                  sandboxHomeDir + "/.grok",
			"GROK_BACKEND_SEARCH":        "0",
			"GROK_TELEMETRY_ENABLED":     "0",
			"GROK_SUBAGENTS":             "0",
			"GROK_MANAGED_MCPS_ENABLED":  "0",
			"GROK_MEMORY":                "0",
			"GROK_CLAUDE_AGENTS_ENABLED": jsonFalseLiteral,
		}
		cmd.UseACP = true
		cmd.ACP = buildIsolatedACPLaunchConfig(target, overrides.MCP, staged.Nonce)

	case AgentMuse:
		if err := requireFreshSessionID("Muse", mode, sessionID); err != nil {
			return cleanupOnErr(err)
		}
		if len(overrides.MCP) > 0 {
			mcpHost, _, err := startIsolatedMCPHost(run.Dir, sockStageDir, effectiveWorkDir, hostEnv, overrides.MCP, false)
			if err != nil {
				return cleanupOnErr(err)
			}
			rt.mcpHost = mcpHost
		}
		if err := os.WriteFile(filepath.Join(cfgStageDir, "prompt.txt"), prompt, 0o600); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "write isolated Muse prompt", err))
		}
		agentsDoc := isolatedBaseSystemText + "\n"
		if skillsBlock != "" {
			agentsDoc += "\n" + skillsBlock
		}
		if err := os.WriteFile(filepath.Join(workStageDir, "AGENTS.md"), []byte(agentsDoc), 0o600); err != nil {
			return cleanupOnErr(wrapExitError(ExitConfig, "write isolated Muse instructions", err))
		}
		resolvedModel := resolveSetting(model, project.Config.Agents.Muse.Model, !targetPinned)
		resolvedEffort := resolveSetting(effort, project.Config.Agents.Muse.ReasoningEffort, !targetPinned)
		cmd.Model = resolvedModel
		cmd.Effort = resolvedEffort
		innerArgs = []string{
			sandboxProviderBin,
			execSubcommand, flagJSON,
			promptFileFlag, sandboxCfgDir + "/prompt.txt",
			"--workspace", sandboxWorkDir,
			"--preset", "empty",
			"--trust-workspace",
			"--session-id", sessionID,
			"--disable-web-tools",
			"--disable-reminders",
			"--disable-request-user-input",
			"--disable-write",
			"--disable-shell",
			"--no-foreign-personal-context",
			"--approval-mode", "never",
			"--approval-judge", "off",
			"-c", "telemetry.enabled=false",
			"-c", "feature_config.enabled=false",
			"-c", "local_session_messaging.enabled=false",
		}
		innerArgs = appendFlag(innerArgs, "--model", resolvedModel)
		innerArgs = appendFlag(innerArgs, "--reasoning-effort", resolvedEffort)
		for _, srv := range normalizeSessionMCPServers(overrides.MCP) {
			cfgVal, err := json.Marshal(map[string]any{
				jsonCommandKey: sandboxAlBinPath,
				jsonArgsKey:    []string{isolatedMCPBridgeSubcommand, flagSock, sandboxSockDir + "/" + isolatedMCPSockName(srv.Name)},
			})
			if err != nil {
				return cleanupOnErr(wrapExitError(ExitConfig, "encode isolated Muse MCP server config", err))
			}
			innerArgs = append(innerArgs, "-c", "mcpServers."+srv.Name+"="+string(cfgVal))
		}
		innerEnv = map[string]string{
			"MUSE_NO_AUTO_UPDATE": "1",
		}
		cmd.MuseServeArgs = buildIsolatedMuseServeArgs(resolvedProviderBin, homeStageDir)

	default:
		return cleanupOnErr(exitError(ExitUsage, fmt.Sprintf("unsupported isolated dispatch provider %q", target.Name)))
	}

	bwrapArgs := buildBwrapArgs(selfBin, resolvedProviderBin, sandboxProviderBin, caBundlePath, homeStageDir, workStageDir, cfgStageDir, sockStageDir, authProj.SandboxPath, innerEnv, innerArgs)
	cmd.Args = bwrapArgs
	cmd.ExtraFiles = []*os.File{authPipe}
	// Host env for bwrap itself is minimal; --clearenv wipes everything inside the sandbox.
	cmd.Env = []string{isolatedHostPathEnv, isolatedHostLangEnv}
	return cmd, rt, nil
}

func buildIsolatedACPLaunchConfig(target targetMeta, sessionMCP []SessionMCPServer, handshakeNonce string) *acpLaunchConfig {
	specs := make([]acpMCPServerSpec, 0, len(sessionMCP))
	for _, srv := range normalizeSessionMCPServers(sessionMCP) {
		specs = append(specs, acpMCPServerSpec{
			Name:    srv.Name,
			Command: sandboxAlBinPath,
			Args:    []string{isolatedMCPBridgeSubcommand, flagSock, sandboxSockDir + "/" + isolatedMCPSockName(srv.Name)},
			Env:     []acpEnvVar{},
		})
	}
	return &acpLaunchConfig{
		WorkDir:           sandboxWorkDir,
		Isolated:          true,
		SessionMCPServers: sessionMCPServerNames(sessionMCP),
		MCPServers:        specs,
		HandshakeNonce:    handshakeNonce,
		Authenticate:      target.Name == AgentGrok,
	}
}

func writeIsolatedClaudeMCPConfig(path string, servers []SessionMCPServer) error {
	doc := map[string]any{
		"mcpServers": map[string]any{},
	}
	serversMap := doc["mcpServers"].(map[string]any)
	for _, srv := range normalizeSessionMCPServers(servers) {
		serversMap[srv.Name] = map[string]any{
			jsonTypeKey:    "stdio",
			jsonCommandKey: sandboxAlBinPath,
			jsonArgsKey:    []string{isolatedMCPBridgeSubcommand, flagSock, sandboxSockDir + "/" + isolatedMCPSockName(srv.Name)},
		}
	}
	return writeJSONAtomic(path, doc)
}

func buildBwrapArgs(
	selfBin string,
	providerBin string,
	sandboxProviderBin string,
	caBundlePath string,
	homeDir string,
	workDir string,
	cfgDir string,
	sockDir string,
	authSandboxPath string,
	extraEnv map[string]string,
	innerArgs []string,
) []string {
	args := []string{
		bwrapUnshareAllFlag,
		bwrapDieWithParentFlag,
		bwrapClearenvFlag,
		bwrapSetenvFlag, envPath, sandboxBinDir,
		bwrapSetenvFlag, envHome, sandboxHomeDir,
		bwrapSetenvFlag, "XDG_CONFIG_HOME", sandboxHomeDir + "/.config",
		bwrapSetenvFlag, "XDG_DATA_HOME", sandboxHomeDir + "/.local/share",
		bwrapSetenvFlag, "XDG_STATE_HOME", sandboxHomeDir + "/.local/state",
		bwrapSetenvFlag, "XDG_CACHE_HOME", sandboxHomeDir + "/.cache",
		bwrapSetenvFlag, envTmpDir, sandboxTmpDir,
		bwrapSetenvFlag, envLang, sandboxLangValue,
		bwrapSetenvFlag, "SSL_CERT_FILE", sandboxCACertPath,
	}
	// Deterministic sorted env keys.
	if len(extraEnv) > 0 {
		keys := make([]string, 0, len(extraEnv))
		for k := range extraEnv {
			keys = append(keys, k)
		}
		sortStrings(keys)
		for _, k := range keys {
			args = append(args, bwrapSetenvFlag, k, extraEnv[k])
		}
	}
	args = appendBwrapRuntimeLibMounts(args)
	args = append(args,
		"--ro-bind", caBundlePath, sandboxCACertPath,
		"--ro-bind", caBundlePath, sandboxRHELCACertPath,
		"--ro-bind", filepath.Join(cfgDir, "hosts"), "/etc/hosts",
		"--ro-bind", filepath.Join(cfgDir, "nsswitch.conf"), "/etc/nsswitch.conf",
		"--ro-bind", selfBin, sandboxAlBinPath,
		"--ro-bind", providerBin, sandboxProviderBin,
		"--bind", homeDir, sandboxHomeDir,
		"--ro-bind", workDir, sandboxWorkDir,
		"--ro-bind", cfgDir, sandboxCfgDir,
		"--bind", sockDir, sandboxSockDir,
		// ExtraFiles[0] maps to child FD 3; Bubblewrap copies the minimal
		// in-memory subscription projection into a read-only tmpfs file.
		"--ro-bind-data", "3", authSandboxPath,
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", sandboxTmpDir,
		"--chdir", sandboxWorkDir,
		sandboxAlBinPath,
		isolatedExecSubcommand,
		"--proxy-sock", sandboxProxySockPath,
		"--",
	)
	args = append(args, innerArgs...)
	return args
}

func sortStrings(items []string) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j] < items[j-1]; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}

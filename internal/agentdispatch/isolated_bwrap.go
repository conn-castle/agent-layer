package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/executableimage"
	"github.com/conn-castle/agent-layer/internal/quota"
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
// in-memory credential descriptor, and socket directory for one isolated
// dispatch invocation.
type isolatedRuntime struct {
	proxy     *isolatedConnectProxy
	mcpHost   *isolatedMCPHost
	codexPool *codexIsolatedMCPPool
	authFile  *os.File
	sockDir   string
	closeOnce sync.Once
	closeErr  error
}

// Close tears down the host-side proxy, trusted MCP servers, credential descriptor, and sockets.
func (r *isolatedRuntime) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		_ = r.authFile.Close()
		r.codexPool.Close()
		r.closeErr = errors.Join(r.proxy.Close(), r.mcpHost.Close(), os.RemoveAll(r.sockDir))
	})
	return r.closeErr
}

// buildIsolatedProviderCommand stages the private sandbox files and trusted
// host-side services for one isolated invocation and returns the Bubblewrap
// command. The returned command's IsolatedRuntime must be closed by the caller.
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
) (providerCommand, error) {
	if project == nil || run == nil {
		return providerCommand{}, exitError(ExitConfig, "build isolated dispatch provider command without project or run")
	}
	if len(prompt) > MaxStdinPromptBytes {
		return providerCommand{}, exitError(ExitUsage, fmt.Sprintf("dispatch prompt is %d bytes; the maximum is %d bytes", len(prompt), MaxStdinPromptBytes))
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if err := validateIsolatedStart(context.Background(), target.Name, lookPath); err != nil {
		return providerCommand{}, err
	}
	if err := validateSessionMCPServersForProject(project, target, overrides.MCP); err != nil {
		return providerCommand{}, err
	}
	if _, err := validateSessionSkills(project, target, overrides.Skills, "", false); err != nil {
		return providerCommand{}, err
	}
	skills, err := resolveIsolatedSkillInstructions(project, overrides.Skills)
	if err != nil {
		return providerCommand{}, err
	}
	bwrapPath, err := lookPath(isolatedBwrapBinary)
	if err != nil {
		return providerCommand{}, exitError(ExitUnavailable, "`bwrap` (Bubblewrap) not found on PATH")
	}
	providerHostBin, err := lookPath(target.Binary)
	if err != nil {
		return providerCommand{}, exitError(ExitUnavailable, fmt.Sprintf("`%s` not found on PATH", target.Binary))
	}
	resolvedProviderBin, err := resolveIsolatedProviderBinary(target.Name, providerHostBin)
	if err != nil {
		return providerCommand{}, err
	}
	selfBin, err := executableimage.Self()
	if err != nil {
		return providerCommand{}, wrapExitError(ExitConfig, "resolve Agent Layer binary for isolated mode", err)
	}
	if resolvedSelf, evalErr := filepath.EvalSymlinks(selfBin); evalErr == nil {
		selfBin = resolvedSelf
	}
	// Project ONLY the selected provider's subscription access credential into
	// memory; missing, invalid, or expiring credentials fail closed.
	authProj, err := quota.ProjectIsolatedSubscriptionAuth(target.Name, project, hostEnv, isolatedAuthMinRemaining, isolatedNowFunc())
	if err != nil {
		return providerCommand{}, withFailureKind(exitError(ExitTargetFailure, err.Error()), FailureKindAuthRequired)
	}
	caBundlePath, err := resolveIsolatedCABundleFunc()
	if err != nil {
		return providerCommand{}, err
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
	// Codex isolated threads are ephemeral; never retain home across runs.
	homeStageDir := filepath.Join(runIsoDir, "home")
	if target.Name != AgentCodex {
		sessDir, dirErr := isolatedSessionDir(project.Root, sessionName)
		if dirErr != nil {
			return providerCommand{}, dirErr
		}
		homeStageDir = filepath.Join(sessDir, "home")
	}
	sockStageDir, err := os.MkdirTemp("", "al-iso-*")
	if err != nil {
		return providerCommand{}, wrapExitError(ExitConfig, "create isolated socket directory", err)
	}
	rt := &isolatedRuntime{sockDir: sockStageDir}
	fail := func(cause error) (providerCommand, error) {
		_ = rt.Close()
		return providerCommand{}, cause
	}
	// Pre-create the credential mount parent inside homeStageDir so Bubblewrap
	// --ro-bind-data mounts the in-memory projection without ever writing
	// credential bytes to disk.
	authMountParent := filepath.Dir(filepath.Join(homeStageDir, strings.TrimPrefix(authProj.SandboxPath, sandboxHomeDir)))
	for _, dir := range []string{workStageDir, cfgStageDir, authMountParent} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fail(wrapExitError(ExitConfig, "create isolated sandbox directory", err))
		}
	}
	// Record the short socket directory path so post-crash cleanup/pruning can
	// reclaim it even if the worker exited abruptly.
	if err := os.WriteFile(filepath.Join(runIsoDir, isolatedSockDirMarker), []byte(sockStageDir), 0o600); err != nil {
		return fail(wrapExitError(ExitConfig, "record isolated socket directory", err))
	}
	if rt.authFile, err = newIsolatedDataFD(authProj.Data); err != nil {
		return fail(err)
	}
	if rt.proxy, err = startIsolatedConnectProxy(filepath.Join(sockStageDir, "proxy.sock"), isolatedAllowedHosts(target.Name), nil); err != nil {
		return fail(err)
	}
	// Antigravity and Grok speak ACP and verify the job MCP handshake nonce;
	// Codex reaches job tools through app-server dynamic tools instead.
	useACP := target.Name == AgentAntigravity || target.Name == AgentGrok
	var staged stagedSessionMCP
	if target.Name != AgentCodex {
		if rt.mcpHost, staged, err = startIsolatedMCPHost(run.Dir, sockStageDir, effectiveWorkDir, hostEnv, overrides.MCP, useACP); err != nil {
			return fail(err)
		}
	}

	sandboxProviderBin := sandboxBinDir + "/" + target.Name
	cmd := providerCommand{
		Path:              bwrapPath,
		Provider:          target.Name,
		RunMode:           mode,
		SessionID:         sessionID,
		SessionMCPServers: sessionMCPServerNames(overrides.MCP),
		Isolated:          true,
		IsolatedRuntime:   rt,
		ExtraFiles:        []*os.File{rt.authFile},
		// Host env for bwrap itself is minimal; --clearenv wipes everything inside the sandbox.
		Env: []string{isolatedHostPathEnv, isolatedHostLangEnv},
	}
	if useACP {
		cmd.UseACP = true
		cmd.ACP = buildIsolatedACPLaunchConfig(target, overrides.MCP, staged.Nonce)
	}

	skillsBlock := formatIsolatedSkillsBlock(skills)
	instructions := isolatedBaseSystemText + "\n"
	if skillsBlock != "" {
		instructions += "\n" + skillsBlock
	}
	// Private minimal name-service config so the sandbox never reads host
	// /etc/hosts or /etc/nsswitch.conf, plus provider files staged below.
	files := map[string]string{
		filepath.Join(cfgStageDir, "hosts"):         "127.0.0.1 localhost\n::1 localhost\n",
		filepath.Join(cfgStageDir, "nsswitch.conf"): "hosts: files\n",
	}
	var innerArgs []string
	var innerEnv map[string]string

	switch target.Name {
	case AgentClaude:
		if err := requireFreshSessionID("Claude", mode, sessionID); err != nil {
			return fail(err)
		}
		lineage, err := claudeLineageSupported(run.Record.ProviderVersion)
		if err != nil {
			return fail(exitError(ExitConfig, err.Error()))
		}
		mcpServers := map[string]any{}
		for _, name := range cmd.SessionMCPServers {
			mcpServers[name] = map[string]any{jsonTypeKey: "stdio", jsonCommandKey: sandboxAlBinPath, jsonArgsKey: isolatedMCPBridgeArgs(name)}
		}
		mcpConfig, err := json.Marshal(map[string]any{"mcpServers": mcpServers})
		if err != nil {
			return fail(wrapExitError(ExitConfig, "encode isolated Claude MCP config", err))
		}
		files[filepath.Join(cfgStageDir, "mcp.json")] = string(mcpConfig) + "\n"
		files[filepath.Join(cfgStageDir, "system-prompt.md")] = instructions
		cmd.Model = resolveSetting(model, project.Config.Agents.Claude.Model, !targetPinned)
		cmd.Effort = resolveSetting(effort, project.Config.Agents.Claude.ReasoningEffort, !targetPinned && !config.HasProviderPassthroughKey(project.Config.Agents.Claude.AgentSpecific, "effortLevel"))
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
		innerArgs = appendFlag(innerArgs, "--model", cmd.Model)
		innerArgs = appendFlag(innerArgs, "--effort", cmd.Effort)
		innerArgs = append(innerArgs,
			"--tools", "",
			"--setting-sources", "",
			"--disable-slash-commands",
			"--no-chrome",
			"--strict-mcp-config",
			"--mcp-config", sandboxCfgDir+"/mcp.json",
			"--permission-mode", claudePermissionModeDontAsk,
		)
		for _, name := range cmd.SessionMCPServers {
			innerArgs = append(innerArgs, "--allowedTools", "mcp__"+name+"__*")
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
			return fail(exitError(ExitUnavailable, "isolated Codex conversations are ephemeral and cannot be resumed; start a new isolated dispatch instead"))
		}
		pool, dynamicTools, err := startCodexIsolatedMCPPool(context.Background(), run.Dir, effectiveWorkDir, hostEnv, overrides.MCP)
		if err != nil {
			return fail(err)
		}
		rt.codexPool = pool

		cmd.Model = resolveSetting(model, project.Config.Agents.Codex.Model, !targetPinned && !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexModelKey))
		cmd.Effort = resolveSetting(effort, project.Config.Agents.Codex.ReasoningEffort, !targetPinned && !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexReasoningEffortKey))
		cmd.UseCodexIsolated = true
		cmd.CodexIsolated = &codexIsolatedConfig{
			Model:                 cmd.Model,
			Effort:                cmd.Effort,
			BaseInstructions:      isolatedBaseSystemText,
			DeveloperInstructions: skillsBlock,
			DynamicTools:          dynamicTools,
			MCPPool:               pool,
		}
		files[filepath.Join(homeStageDir, ".codex", "config.toml")] = "cli_auth_credentials_store = \"file\"\n\n[analytics]\n" + tomlEnabledFalse + "\n"
		innerArgs = []string{sandboxProviderBin, "app-server", flagStdio}
		innerEnv = map[string]string{
			"CODEX_HOME": sandboxHomeDir + "/.codex",
		}

	case AgentAntigravity:
		cmd.Model = resolveSetting(model, project.Config.Agents.Antigravity.Model, true)
		cmd.Effort = strings.TrimSpace(effort)
		if derivedEffort, ok := antigravitySlugEffort(cmd.Model); ok {
			if cmd.Effort != "" && cmd.Effort != derivedEffort {
				return fail(exitError(ExitConfig, fmt.Sprintf("Antigravity model %q requires reasoning effort %q, got %q", cmd.Model, derivedEffort, cmd.Effort)))
			}
			cmd.Effort = derivedEffort
		}
		files[filepath.Join(workStageDir, ".agents", "agents", "isolated.md")] = "---\nname: isolated\ndescription: Isolated dispatch agent\ntools: []\n---\n" + instructions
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

	case AgentGrok:
		cmd.Model = resolveSetting(model, project.Config.Agents.Grok.Model, !targetPinned)
		cmd.Effort = resolveSetting(effort, project.Config.Agents.Grok.ReasoningEffort, !targetPinned)
		grokHome := filepath.Join(homeStageDir, ".grok")
		files[filepath.Join(grokHome, "config.toml")] = strings.Join([]string{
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
		files[filepath.Join(grokHome, "trusted_folders.toml")] = "[\"" + sandboxWorkDir + "\"]\ntrusted = true\n"
		toolsLine := "tools: \"\""
		if len(overrides.MCP) > 0 {
			toolsLine = "tools: search_tool, use_tool"
		}
		files[filepath.Join(cfgStageDir, "isolated-agent.md")] = "---\nname: isolated\ndescription: Isolated dispatch agent\n" + toolsLine + "\n---\n" + instructions
		innerArgs = []string{
			sandboxProviderBin,
			"--no-auto-update",
			"--no-memory",
			"--permission-mode", "default",
			"agent",
			"--no-leader",
			"--agent-profile", sandboxCfgDir + "/isolated-agent.md",
		}
		innerArgs = appendFlag(innerArgs, "--model", cmd.Model)
		innerArgs = appendFlag(innerArgs, "--reasoning-effort", cmd.Effort)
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

	case AgentMuse:
		if err := requireFreshSessionID("Muse", mode, sessionID); err != nil {
			return fail(err)
		}
		files[filepath.Join(cfgStageDir, "prompt.txt")] = string(prompt)
		files[filepath.Join(workStageDir, "AGENTS.md")] = instructions
		cmd.Model = resolveSetting(model, project.Config.Agents.Muse.Model, !targetPinned)
		cmd.Effort = resolveSetting(effort, project.Config.Agents.Muse.ReasoningEffort, !targetPinned)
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
		innerArgs = appendFlag(innerArgs, "--model", cmd.Model)
		innerArgs = appendFlag(innerArgs, "--reasoning-effort", cmd.Effort)
		for _, name := range cmd.SessionMCPServers {
			cfgVal, err := json.Marshal(map[string]any{jsonCommandKey: sandboxAlBinPath, jsonArgsKey: isolatedMCPBridgeArgs(name)})
			if err != nil {
				return fail(wrapExitError(ExitConfig, "encode isolated Muse MCP server config", err))
			}
			innerArgs = append(innerArgs, "-c", "mcpServers."+name+"="+string(cfgVal))
		}
		innerEnv = map[string]string{
			"MUSE_NO_AUTO_UPDATE": "1",
		}
		cmd.MuseServeArgs = buildIsolatedMuseServeArgs(resolvedProviderBin, homeStageDir)

	default:
		return fail(exitError(ExitUsage, fmt.Sprintf("unsupported isolated dispatch provider %q", target.Name)))
	}

	for name, content := range files {
		err := os.MkdirAll(filepath.Dir(name), 0o700)
		if err == nil {
			err = os.WriteFile(name, []byte(content), 0o600)
		}
		if err != nil {
			return fail(wrapExitError(ExitConfig, "stage isolated sandbox file "+filepath.Base(name), err))
		}
	}

	env := append(slices.Clone(isolatedSandboxEnv), "SSL_CERT_FILE", sandboxCACertPath)
	for _, key := range slices.Sorted(maps.Keys(innerEnv)) {
		env = append(env, key, innerEnv[key])
	}
	cmd.Args = append(bwrapSandboxArgs(env...),
		"--ro-bind", caBundlePath, sandboxCACertPath,
		"--ro-bind", caBundlePath, sandboxRHELCACertPath,
		"--ro-bind", filepath.Join(cfgStageDir, "hosts"), "/etc/hosts",
		"--ro-bind", filepath.Join(cfgStageDir, "nsswitch.conf"), "/etc/nsswitch.conf",
		"--ro-bind", selfBin, sandboxAlBinPath,
		"--ro-bind", resolvedProviderBin, sandboxProviderBin,
		"--bind", homeStageDir, sandboxHomeDir,
		"--ro-bind", workStageDir, sandboxWorkDir,
		"--ro-bind", cfgStageDir, sandboxCfgDir,
		"--bind", sockStageDir, sandboxSockDir,
		// ExtraFiles[0] maps to child FD 3; Bubblewrap copies the minimal
		// in-memory subscription projection into a read-only tmpfs file.
		"--ro-bind-data", "3", authProj.SandboxPath,
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", sandboxTmpDir,
		"--chdir", sandboxWorkDir,
		sandboxAlBinPath,
		isolatedExecSubcommand,
		"--proxy-sock", sandboxProxySockPath,
		"--",
	)
	cmd.Args = append(cmd.Args, innerArgs...)
	return cmd, nil
}

// isolatedMCPBridgeArgs is the in-sandbox command line that bridges a
// provider's stdio MCP transport to the trusted host socket for serverName.
func isolatedMCPBridgeArgs(serverName string) []string {
	return []string{isolatedMCPBridgeSubcommand, flagSock, sandboxSockDir + "/" + isolatedMCPSockName(serverName)}
}

func buildIsolatedACPLaunchConfig(target targetMeta, sessionMCP []SessionMCPServer, handshakeNonce string) *acpLaunchConfig {
	specs := make([]acpMCPServerSpec, 0, len(sessionMCP))
	for _, srv := range normalizeSessionMCPServers(sessionMCP) {
		specs = append(specs, acpMCPServerSpec{
			Name:    srv.Name,
			Command: sandboxAlBinPath,
			Args:    isolatedMCPBridgeArgs(srv.Name),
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

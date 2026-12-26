package agentdispatch

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/antigravity"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/clients/muse"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/quota"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/updatewarn"
	"github.com/conn-castle/agent-layer/internal/version"
)

const (
	dispatchModeFresh      = "fresh"
	dispatchModeResume     = "resume"
	dispatchModeFork       = "fork"
	statusUnknown          = "unknown"
	processStatusAlive     = "alive"
	processStatusDead      = "dead"
	processStatusZombie    = "zombie"
	providerVersionTimeout = 10 * time.Second
	maxRetainedAnswerBytes = 256 * 1024 * 1024
	// claudePrintBackgroundWaitCeilingEnv removes headless Claude's wait limit
	// for background subagents and workflows. Bash has a separate exit grace;
	// interactive Claude launches do not use this override.
	claudePrintBackgroundWaitCeilingEnv   = "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"
	claudePrintBackgroundWaitCeilingValue = "0"
	truncatedAnswerNotice                 = "\n\n[Agent Layer truncated this final answer after retaining 256 MiB. Resume the conversation and ask the agent to summarize the final answer in another turn.]\n"
	// Keep grokEventDataTruncatedNotice and grokToolUpdateTruncatedNotice for
	// selectiveJSONReader bounded field truncation compatibility.
	grokEventDataTruncatedNotice    = "\n\n[Agent Layer truncated this Grok text event after retaining 64 KiB.]\n"
	claudePermissionModeAcceptEdits = "acceptEdits"
	claudePermissionModeDontAsk     = "dontAsk"
	claudePermissionsPassthroughKey = "permissions"
	claudeDefaultModePassthroughKey = "defaultMode"
	permissionDenialsKey            = "permission_denials"
	toolNameKey                     = "tool_name"
	toolUseIDKey                    = "tool_use_id"
	claudeSafetyCheckReason         = "safetyCheck"
	textDeltaActivity               = "text_delta"
	thoughtActivity                 = "thought"
	grokToolUpdateType              = "tool_call_update"
	jsonUsageKey                    = "usage"
	jsonPayloadKey                  = "payload"
	museModelsKey                   = "models"
	usageInputTokenKey              = "input_tokens"
	usageOutputTokenKey             = "output_tokens"
	grokToolUpdateTruncatedNotice   = "\n\n[Agent Layer truncated this Grok tool update after retaining 512 bytes.]\n"
	antigravityEffortLow            = "low"
	antigravityEffortMedium         = "medium"
	antigravityEffortHigh           = "high"
	execSubcommand                  = "exec"
	promptFileFlag                  = "--prompt-file"
	jsonFlag                        = "--json"
	stdioFlag                       = "--stdio"
	rpcInitializedMethod            = "initialized"
	jsonRPCKey                      = "jsonrpc"
	jsonRPCVersion                  = "2.0"
	jsonMethodKey                   = "method"
	jsonParamsKey                   = "params"
	jsonSessionIDCamelKey           = "sessionId"
	jsonThreadIDKey                 = "threadId"
	jsonCWDKey                      = "cwd"
	jsonClientInfoKey               = "clientInfo"
	jsonVersionKey                  = "version"
	grokSandboxEnv                  = "GROK_SANDBOX"
)

// codexDispatchSandboxMode resolves the Codex sandbox for a non-YOLO dispatch.
// Codex has no separate edit-approval rule, so the sandbox is what grants or
// denies unprompted edits; it therefore tracks whether commands are approved.
func codexDispatchSandboxMode(cfg config.Config, commandsAllow []string) string {
	if projection.BuildApprovals(cfg, commandsAllow).AllowCommands {
		return config.CodexSandboxWorkspaceWrite
	}
	return config.CodexSandboxReadOnly
}

// claudeDispatchPermissionMode resolves the Claude permission mode for a
// non-YOLO dispatch, mirroring codexDispatchSandboxMode.
func claudeDispatchPermissionMode(cfg config.Config, commandsAllow []string) string {
	if projection.BuildApprovals(cfg, commandsAllow).AllowCommands {
		return claudePermissionModeAcceptEdits
	}
	return claudePermissionModeDontAsk
}

// claudeDefaultPermissionModePinned reports whether the project pinned an
// explicit Claude permission mode, which dispatch must not override.
func claudeDefaultPermissionModePinned(passthrough config.ProviderPassthrough) bool {
	permissions, ok := passthrough[claudePermissionsPassthroughKey].(map[string]any)
	if !ok {
		return false
	}
	_, ok = permissions[claudeDefaultModePassthroughKey]
	return ok
}

var versionPattern = regexp.MustCompile(`\b(?:v)?(\d+\.\d+\.\d+)\b`)

type providerCommand struct {
	Fork                 *forkSource
	Path                 string
	Args                 []string
	Env                  []string
	WorkDir              string
	SessionID            string
	LogPath              string
	Provider             string
	RunMode              string
	Model                string
	Effort               string
	ClaudeLineage        bool
	ClaudeYOLO           bool
	ObserveMuseApprovals bool
	MuseBaseline         *museRecoveryBaseline
	SessionMCPServers    []string
	RedactSecrets        []string
	UseACP               bool
	ACP                  *acpLaunchConfig
	Isolated             *isolatedProviderLaunch
}

type providerEvent struct {
	checkpoint      *string // An empty ID invalidates an earlier partial answer.
	Kind            string
	ReceivedAt      time.Time `json:",omitempty"`
	RootID          string    `json:",omitempty"`
	CandidateID     string    `json:",omitempty"`
	BackgroundID    string    `json:",omitempty"`
	Cursor          string    `json:",omitempty"`
	Sequence        string    `json:",omitempty"`
	CompletionScope string    `json:",omitempty"`
	LineageSource   string    `json:",omitempty"`
	SessionID       string
	Answer          string
	Activity        string
	Reason          string
	// Usage is the invocation usage reported so far. usageSessionTotal marks
	// Claude totals that also cover earlier invocations of the session.
	Recovery          *museRecoveryBaseline      `json:",omitempty"`
	Lifecycle         *providerLifecycleSnapshot `json:",omitempty"`
	Usage             *Usage                     `json:",omitempty"`
	ToleratedDenial   *toleratedClaudeDenial     `json:",omitempty"`
	usageSessionTotal bool
	// preExecutionRejection marks a structured provider failure proven to occur
	// before any model turn, streaming output, tool execution, or usage.
	preExecutionRejection bool
	// failureKind carries a structured provider failure classification without
	// serializing internal classification fields into provider.events.
	failureKind string
}

const (
	eventSession      = "session"
	eventAnswer       = "answer"
	eventProgress     = "progress"
	eventComplete     = "complete"
	eventFailure      = "failure"
	eventContinuation = "continuation"
	museRootLinked    = "session.run.linked"
	museSessionRead   = "session/read"

	museRecoveredRoot = "session/read_after_launch"
	museRunStreamKind = "run"

	codexAgentMessageType  = "agent_message"
	codexItemCompletedType = "item.completed"
	invalidStructuredEvent = "invalid_structured_event"
)

var supportedProviderVersions = map[string]string{
	AgentClaude:      claudeTestedVersion,
	AgentCodex:       "0.144.1",
	AgentAntigravity: "1.5.1",
	AgentGrok:        grok.SupportedVersion,
	AgentMuse:        muse.SupportedVersion,
}

const (
	claudeTestedVersion         = "2.1.207"
	claudeLineageMinimumVersion = "2.1.211"
)

func claudeLineageSupported(providerVersion string) (bool, error) {
	comparison, err := version.Compare(providerVersion, claudeLineageMinimumVersion)
	if err != nil {
		return false, fmt.Errorf("claude reported version %q, which cannot be evaluated for descendant lineage: %w", providerVersion, err)
	}
	return comparison >= 0, nil
}

func providerVersion(path string, agent string) (string, error) {
	return providerVersionWithContext(context.Background(), path, agent)
}

func providerVersionWithContext(parent context.Context, path string, agent string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, providerVersionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version") // #nosec G204 -- path is resolved from the static provider registry.
	cmd.Env = config.WithoutAPIKeyEnvVars(os.Environ())
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", fmt.Errorf("read %s version: %w", agent, ctx.Err())
	}
	if err != nil {
		return "", fmt.Errorf("read %s version: %w", agent, err)
	}
	return parseProviderVersion(agent, string(output))
}

func parseProviderVersion(agent, output string) (string, error) {
	match := versionPattern.FindStringSubmatch(output)
	if len(match) != 2 {
		return "", fmt.Errorf("read %s version: no semantic version in provider output", agent)
	}
	return match[1], nil
}

// providerVersionCompatibility is the canonical compatibility comparison
// shared by option availability (buildTargetOptions) and execution gating
// (requireSupportedVersion). An installed version equal to the tested pin is
// compatible with no warning; a newer semantic version is compatible with a
// single warning naming both versions; an older or non-semantic version
// returns an error. The agent must exist in supportedProviderVersions.
func providerVersionCompatibility(agent string, installed string) (string, error) {
	tested := supportedProviderVersions[agent]
	comparison, err := version.Compare(installed, tested)
	if err != nil {
		return "", fmt.Errorf("%s reported version %q, which is not a semantic version; the Agent Dispatch tested version is %s", agent, installed, tested)
	}
	switch {
	case comparison < 0:
		return "", fmt.Errorf("%s version %s is older than the Agent Dispatch tested version %s and is not supported; install the tested version or update Agent Layer after compatibility evidence is available", agent, installed, tested)
	case comparison > 0:
		return fmt.Sprintf("warning: %s version %s is newer than the Agent Dispatch tested version %s; attempting dispatch optimistically", agent, installed, tested), nil
	default:
		return "", nil
	}
}

func requireSupportedVersion(path string, agent string, lookup func(string, string) (string, error)) (string, error) {
	if lookup == nil {
		lookup = providerVersion
	}
	installed, err := lookup(path, agent)
	if err != nil {
		return "", exitError(ExitUnavailable, fmt.Sprintf("cannot verify %s version before dispatch: %v", agent, err))
	}
	if _, ok := supportedProviderVersions[agent]; !ok {
		return "", exitError(ExitUsage, fmt.Sprintf("unsupported dispatch provider %q", agent))
	}
	if _, compatErr := providerVersionCompatibility(agent, installed); compatErr != nil {
		return "", exitError(ExitUnavailable, compatErr.Error())
	}
	return installed, nil
}

type sessionOverrides struct {
	MCP    []SessionMCPServer
	Skills *[]string
}

func buildProviderCommand(
	target targetMeta,
	project *config.ProjectConfig,
	env []string,
	prompt []byte,
	model string,
	effort string,
	targetPinned bool,
	mode string,
	sessionID string,
	run *dispatchRun,
	diagnostics io.Writer,
) (providerCommand, error) {
	return buildProviderCommandForSession(target, project, "", env, prompt, model, effort, targetPinned, mode, sessionID, sessionOverrides{}, run, diagnostics)
}

func validateProviderCommandInputs(project *config.ProjectConfig, target targetMeta, prompt []byte, overrides sessionOverrides, run *dispatchRun) error {
	if project == nil || run == nil {
		return exitError(ExitConfig, "build dispatch provider command without project or run")
	}
	if len(prompt) > MaxStdinPromptBytes {
		return exitError(ExitUsage, fmt.Sprintf("dispatch prompt is %d bytes; the maximum is %d bytes", len(prompt), MaxStdinPromptBytes))
	}
	if err := validateSessionMCPServersForProject(project, target, overrides.MCP); err != nil {
		return err
	}
	if _, err := validateSessionSkills(project, target, overrides.Skills, "", false); err != nil {
		return err
	}
	return nil
}

func buildProviderCommandForSession(
	target targetMeta,
	project *config.ProjectConfig,
	workDir string,
	env []string,
	prompt []byte,
	model string,
	effort string,
	targetPinned bool,
	mode string,
	sessionID string,
	overrides sessionOverrides,
	run *dispatchRun,
	diagnostics io.Writer,
) (providerCommand, error) {
	if err := validateProviderCommandInputs(project, target, prompt, overrides, run); err != nil {
		return providerCommand{}, err
	}
	effectiveWorkDir := workDir
	if effectiveWorkDir == "" {
		effectiveWorkDir = project.EffectiveWorkspaceRoot()
	}
	policy, err := loadBenchmarkPolicy(env)
	if err != nil {
		return providerCommand{}, err
	}
	apiKey, err := project.APIKey(target.Name, env)
	if err != nil {
		return providerCommand{}, exitError(ExitConfig, err.Error())
	}
	command := providerCommand{Path: target.Binary, Env: env, Provider: target.Name, UseACP: usesACP(target.Name), RunMode: mode, SessionMCPServers: sessionMCPServerNames(overrides.MCP)}
	if mode == dispatchModeFork {
		command.Fork = run.Record.Fork
	}
	switch target.Name {
	case AgentClaude:
		command, err = buildClaudeCommand(command, project, effectiveWorkDir, model, effort, targetPinned, mode, sessionID, overrides, run, policy.active, diagnostics)
	case AgentCodex:
		benchmarkWorkspace, _ := clients.GetEnv(env, config.EnvBenchmarkWorkspace)
		command, err = buildCodexCommand(command, project, effectiveWorkDir, model, effort, targetPinned, mode, sessionID, overrides, run, policy.active || benchmarkWorkspace != "", diagnostics)
	case AgentAntigravity:
		command, err = buildAntigravityCommand(command, target, project, effectiveWorkDir, model, effort, sessionID, overrides, run)
	case AgentGrok:
		command, err = buildGrokCommand(command, target, project, effectiveWorkDir, model, effort, targetPinned, sessionID, overrides, run, policy.active, diagnostics)
	case AgentMuse:
		command, err = buildMuseCommand(command, project, effectiveWorkDir, prompt, model, effort, targetPinned, mode, sessionID, overrides, run)
	default:
		return providerCommand{}, exitError(ExitUsage, fmt.Sprintf("unsupported dispatch provider %q", target.Name))
	}
	if err != nil || apiKey == "" {
		return command, err
	}
	// Apply billing credentials last, after provider settings and session
	// overlays, so neither can reintroduce a conflicting login.
	switch target.Name {
	case AgentClaude:
		command.Env = claude.ApplyAPIKeyEnv(command.Env, apiKey)
	case AgentCodex:
		command.Args = append(codex.APIKeyArgs(), command.Args...)
		command.Env = clients.SetEnv(codex.ClearAuthEnv(command.Env), codex.EnvAPIKey, apiKey)
	case AgentAntigravity:
		command.Env = clients.SetUniqueEnv(command.Env, antigravity.EnvAPIKey, apiKey)
	case AgentGrok:
		home, _ := clients.GetEnv(command.Env, grok.EnvHome)
		command.Env = grok.ApplyAPIKeyEnv(command.Env, home, apiKey)
	case AgentMuse:
		command.Env = clients.SetUniqueEnv(command.Env, muse.EnvAPIKey, apiKey)
	}
	return command, nil
}

// claudeSessionCommand builds only the flags shared by host and isolated
// Claude. Each launcher supplies its own environment, tools and permissions.
func claudeSessionCommand(command providerCommand, project *config.ProjectConfig, model, effort string, targetPinned, suppressConfigEffort bool, mode, sessionID, version string) (providerCommand, error) {
	if err := requireFreshSessionID("Claude", mode, sessionID); err != nil {
		return providerCommand{}, err
	}
	lineage, err := claudeLineageSupported(version)
	if err != nil {
		return providerCommand{}, exitError(ExitConfig, err.Error())
	}
	args := []string{"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages"}
	if lineage {
		args = append(args, "--forward-subagent-text")
	}
	switch mode {
	case dispatchModeFork:
		args = append(args, "--resume", command.Fork.SessionID, "--fork-session", "--session-id", sessionID, "--resume-session-at", command.Fork.Checkpoint)
	case dispatchModeResume:
		args = append(args, "--resume", sessionID)
	default:
		args = append(args, "--session-id", sessionID)
	}
	resolvedModel := resolveSetting(model, project.Config.Agents.Claude.Model, !targetPinned)
	args = appendFlag(args, "--model", resolvedModel)
	resolvedEffort := resolveSetting(effort, project.Config.Agents.Claude.ReasoningEffort, !targetPinned && !suppressConfigEffort)
	args = appendFlag(args, "--effort", resolvedEffort)
	command.Model = resolvedModel
	command.Effort = resolvedEffort
	command.Args = args
	command.SessionID = sessionID
	command.ClaudeLineage = lineage
	return command, nil
}

func buildClaudeCommand(command providerCommand, project *config.ProjectConfig, workDir string, model, effort string, targetPinned bool, mode, sessionID string, overrides sessionOverrides, run *dispatchRun, benchmarkActive bool, diagnostics io.Writer) (providerCommand, error) {
	suppressConfigEffort := config.HasProviderPassthroughKey(project.Config.Agents.Claude.AgentSpecific, "effortLevel")
	command, err := claudeSessionCommand(command, project, model, effort, targetPinned, suppressConfigEffort, mode, sessionID, run.Record.ProviderVersion)
	if err != nil {
		return providerCommand{}, err
	}
	args := command.Args
	// Claude can discover MCP servers before --print reads project settings.
	// Session MCP staging uses the original dispatch environment below.
	claudeEnv, err := applyClaudeDispatchEnv(command.Env, project.Config.Agents.Claude.AgentSpecific)
	if err != nil {
		return providerCommand{}, err
	}
	if len(overrides.MCP) > 0 {
		staged, err := stageSessionMCPSpec(run.Dir, workDir, command.Env, overrides.MCP)
		if err != nil {
			return providerCommand{}, err
		}
		mcpConfigPath, err := stageClaudeSessionMCPConfig(run.Dir, staged, overrides.MCP)
		if err != nil {
			return providerCommand{}, err
		}
		args = append(args, "--mcp-config", mcpConfigPath)
	}
	if scope, active := resolveSessionSkillScope(project, workDir, overrides.Skills); active {
		settingsPath, err := stageClaudeSessionSkillsSettings(run.Dir, scope.allSkills, scope.allowed)
		if err != nil {
			return providerCommand{}, err
		}
		args = append(args, "--settings", settingsPath)
	}
	if project.Config.Approvals.Mode == config.ApprovalModeYOLO {
		args = append(args, "--dangerously-skip-permissions")
		command.ClaudeYOLO = true
	} else {
		if !claudeDefaultPermissionModePinned(project.Config.Agents.Claude.AgentSpecific) {
			args = append(args, "--permission-mode", claudeDispatchPermissionMode(project.Config, project.CommandsAllow))
		}
		// Claude ignores a project's permissions.allow rules until the
		// workspace trust dialog is accepted, and that dialog never appears
		// under --print. The generated settings file alone would leave every
		// approval inert, so the same rules are delivered on the command line.
		// The flag repeats rather than joining on "," so a command pattern
		// containing a comma cannot corrupt the list.
		seenRule := make(map[string]bool)
		for _, rule := range projection.ClaudeAllowRules(
			project.Config,
			project.CommandsAllow,
			projection.EffectiveServerIDs(project.Config, projection.ClientClaude),
		) {
			seenRule[rule] = true
			args = append(args, "--allowedTools", rule)
		}
		for _, rule := range projection.MCPRules(sessionMCPServerNames(overrides.MCP), projection.ClaudeMCPRule) {
			if seenRule[rule] {
				continue
			}
			seenRule[rule] = true
			args = append(args, "--allowedTools", rule)
		}
	}
	if benchmarkActive {
		args = append(args, "--disallowedTools", "WebSearch,WebFetch")
	}
	command.Args = args
	command.Env = claude.ConfigureEnvironmentForWorkspace(project.Root, project.EffectiveWorkspaceRoot(), claudeEnv, project.Config.Agents.Claude, diagnostics)
	command.Env = clients.UnsetEnv(command.Env, claudePrintBackgroundWaitCeilingEnv)
	command.Env = clients.SetEnv(command.Env, claudePrintBackgroundWaitCeilingEnv, claudePrintBackgroundWaitCeilingValue)
	return command, nil
}

// applyClaudeDispatchEnv overlays [agents.claude.agent_specific.env] on env,
// skipping keys owned by Agent Layer, credential isolation, or the OS loader.
// The caller keeps the background wait ceiling authoritative.
func applyClaudeDispatchEnv(env []string, settings config.ProviderPassthrough) ([]string, error) {
	const path = "agents.claude.agent_specific.env"
	raw, present := settings["env"]
	if !present {
		return env, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, exitError(ExitConfig, path+" must be a table of strings")
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return nil, exitError(ExitConfig, path+" contains an invalid environment variable name")
		}
		value, ok := values[key].(string)
		if !ok || strings.ContainsRune(value, 0) {
			return nil, exitError(ExitConfig, fmt.Sprintf("%s key %q must be a string without NUL bytes", path, key))
		}
		if strings.HasPrefix(key, "AL_") || strings.HasPrefix(key, "HERDR_") ||
			strings.HasPrefix(key, "LD_") || strings.HasPrefix(key, "DYLD_") ||
			slices.Contains([]string{"CLAUDE_CONFIG_DIR", "CLAUDE_SECURESTORAGE_CONFIG_DIR", envHome}, key) ||
			len(gitenv.FilterDiscovery([]string{key + "="})) == 0 {
			continue
		}
		env = clients.SetUniqueEnv(env, key, value)
	}
	return env, nil
}

// Check only fresh conversations. Inconclusive status commands leave the
// decision to the provider. Never expose provider diagnostic text.
func checkFreshLogin(command providerCommand, project *config.ProjectConfig) error {
	if !quota.LoginFileMissing(command.Provider, project, command.WorkDir, command.Env) {
		return nil
	}
	if command.Provider == AgentMuse {
		return withFailureKind(exitError(ExitTargetFailure, "Muse login file is missing. Sign in and continue this handle."), FailureKindAuthRequired)
	}
	ctx, cancel := context.WithTimeout(context.Background(), providerVersionTimeout)
	defer cancel()
	args := []string{"login", "status"}
	if command.Provider == AgentClaude {
		args = []string{"auth", "status", jsonFlag}
	}
	cmd := exec.CommandContext(ctx, command.Path, args...) // #nosec G204 -- same provider as dispatch.
	cmd.Dir, cmd.Env, cmd.WaitDelay = command.WorkDir, command.Env, time.Second
	if command.Provider == AgentCodex {
		output, err := cmd.CombinedOutput()
		if err != nil && ctx.Err() == nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1 {
			checkErr := exitError(ExitTargetFailure, "Codex login status check failed. Check your configuration and sign-in with `al codex login status`, then continue this handle.")
			if codexLoginStatusNotLoggedIn(output) {
				return withFailureKind(checkErr, FailureKindAuthRequired)
			}
			return checkErr
		}
		return nil
	}
	var status struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	output, err := cmd.Output()
	if ctx.Err() == nil && (err == nil || (cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1)) &&
		json.Unmarshal(output, &status) == nil && status.LoggedIn != nil && !*status.LoggedIn {
		return withFailureKind(exitError(ExitTargetFailure, "Claude reports no login. Sign in and continue this handle."), FailureKindAuthRequired)
	}
	return nil
}

func codexLoginStatusNotLoggedIn(output []byte) bool {
	for _, line := range strings.Split(string(output), "\n") {
		if strings.TrimSpace(line) == "Not logged in" {
			return true
		}
	}
	return false
}

func buildCodexCommand(command providerCommand, project *config.ProjectConfig, workDir string, model, effort string, targetPinned bool, mode, sessionID string, overrides sessionOverrides, run *dispatchRun, disableWebSearch bool, diagnostics io.Writer) (providerCommand, error) {
	args := []string{execSubcommand}
	if mode == dispatchModeResume {
		args = append(args, "resume")
	}
	args = append(args, jsonFlag)
	if mode == dispatchModeResume {
		args = append(args, sessionID)
	}
	resolvedModel := resolveSetting(model, project.Config.Agents.Codex.Model, !targetPinned && !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexModelKey))
	args = appendFlag(args, "--model", resolvedModel)
	resolvedEffort := resolveSetting(effort, project.Config.Agents.Codex.ReasoningEffort, !targetPinned && !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexReasoningEffortKey))
	if resolvedEffort != "" {
		args = append(args, "-c", "model_reasoning_effort="+resolvedEffort)
	}
	command.Model = resolvedModel
	command.Effort = resolvedEffort
	if project.Config.Approvals.Mode == config.ApprovalModeYOLO {
		if !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexApprovalPolicyKey) {
			args = append(args, "-c", "approval_policy=never")
		}
		if !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexSandboxModeKey) {
			args = append(args, "-c", config.CodexSandboxModeKey+"="+config.CodexSandboxDangerFullAccess)
		}
		if !disableWebSearch && !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexWebSearchKey) {
			args = append(args, "-c", "web_search=live")
		}
	} else if !config.HasProviderPassthroughKey(project.Config.Agents.Codex.AgentSpecific, config.CodexSandboxModeKey) {
		// `codex exec` defaults to a read-only sandbox, unlike the interactive
		// TUI, which starts a version-controlled folder at workspace-write.
		// Without this the sandbox silently contradicts approvals.mode: an
		// allowlisted command is approved and then fails on its first write.
		args = append(args, "-c", config.CodexSandboxModeKey+"="+codexDispatchSandboxMode(project.Config, project.CommandsAllow))
	}
	if disableWebSearch {
		args = append(args, "-c", config.CodexWebSearchKey+"=disabled")
	}
	if len(overrides.MCP) > 0 {
		staged, err := stageSessionMCPSpec(run.Dir, workDir, command.Env, overrides.MCP)
		if err != nil {
			return providerCommand{}, err
		}
		for _, server := range normalizeSessionMCPServers(overrides.MCP) {
			args = append(args, "-c", codexSessionMCPConfigArg(run.Dir, staged, server.Name))
		}
	}
	if scope, active := resolveSessionSkillScope(project, workDir, overrides.Skills); active {
		cfgArg, err := codexSessionSkillsConfigArg(workDir, scope)
		if err != nil {
			return providerCommand{}, err
		}
		if cfgArg != "" {
			args = append(args, "-c", cfgArg)
		}
	}
	args = append(args, "-")
	command.Args = args
	command.Env = codex.ConfigureEnvironmentForWorkspace(project.Root, project.EffectiveWorkspaceRoot(), command.Env, project.Config.Agents.Codex, diagnostics)
	if err := codex.EnsureSelectedHome(project.Root, command.Env, project.Config.Agents.Codex); err != nil {
		return providerCommand{}, &ExitError{Code: ExitConfig, Err: err}
	}
	command.SessionID = sessionID
	return command, nil
}

func resolveAntigravityModelEffort(project *config.ProjectConfig, model, effort string, inherit bool) (string, string, error) {
	resolvedModel := resolveSetting(model, project.Config.Agents.Antigravity.Model, inherit)
	derivedEffort, ok := antigravitySlugEffort(resolvedModel)
	if !ok {
		return resolvedModel, strings.TrimSpace(effort), nil
	}
	if configured := strings.TrimSpace(effort); configured != "" && configured != derivedEffort {
		return "", "", exitError(ExitConfig, fmt.Sprintf("Antigravity model %q requires reasoning effort %q, got %q", resolvedModel, derivedEffort, configured))
	}
	// The exact benchmark model slug selects its thinking tier. Passing a
	// second effort flag risks contradictory client behavior.
	return resolvedModel, derivedEffort, nil
}

func buildAntigravityCommand(command providerCommand, target targetMeta, project *config.ProjectConfig, workDir string, model, effort, sessionID string, overrides sessionOverrides, run *dispatchRun) (providerCommand, error) {
	baseArgs, err := antigravity.BaseArgs(project.Root, project.Config)
	if err != nil {
		return providerCommand{}, wrapExitError(ExitConfig, "prepare Antigravity launch", err)
	}
	args := append([]string{"acp", stdioFlag}, baseArgs...)
	if project.Config.Approvals.Mode != config.ApprovalModeYOLO {
		args = append(args, "--sandbox")
	}
	// A fork and its continuations keep the source's unset model.
	command.Model, command.Effort, err = resolveAntigravityModelEffort(project, model, effort, run.Record.Fork == nil)
	if err != nil {
		return providerCommand{}, err
	}
	var staged stagedSessionMCP
	if len(overrides.MCP) > 0 {
		staged, err = stageSessionMCPSpec(run.Dir, workDir, command.Env, overrides.MCP)
		if err != nil {
			return providerCommand{}, err
		}
	}
	apiKeyAuth := config.UsesAPIKeyAuth(project.Config, target.Name)
	if scope, active := resolveSessionSkillScope(project, workDir, overrides.Skills); active || apiKeyAuth {
		overlayDir, err := stageAntigravityGeminiDirOverlay(project.Root, run.Dir, scope, apiKeyAuth)
		if err != nil {
			return providerCommand{}, err
		}
		args = replaceGeminiDirArg(args, overlayDir)
	}
	command.Args = args
	command.Env = antigravity.ConfigureEnvironment(command.Env)
	command.SessionID = sessionID
	command.ACP = buildACPLaunchConfig(target, project, workDir, staged, overrides.MCP, run.Dir)
	return command, nil
}

func buildGrokCommand(command providerCommand, target targetMeta, project *config.ProjectConfig, workDir string, model, effort string, targetPinned bool, sessionID string, overrides sessionOverrides, run *dispatchRun, benchmarkActive bool, diagnostics io.Writer) (providerCommand, error) {
	args := []string{"--no-auto-update"}
	if config.GrokDisableMemory(project.Config.Agents.Grok) {
		args = append(args, "--no-memory")
	}
	if benchmarkActive {
		args = append(args, "--disable-web-search")
	}
	if project.Config.Approvals.Mode != config.ApprovalModeYOLO {
		// Pin default permission mode so user or project bypassPermissions /
		// broad allow settings cannot bypass ACP session/request_permission.
		args = append(args, "--permission-mode", "default")
	}
	args = append(args, "agent", "--no-leader")
	resolvedModel := resolveSetting(model, project.Config.Agents.Grok.Model, !targetPinned)
	args = appendFlag(args, "--model", resolvedModel)
	resolvedEffort := resolveSetting(effort, project.Config.Agents.Grok.ReasoningEffort, !targetPinned)
	args = appendFlag(args, "--reasoning-effort", resolvedEffort)
	command.Model = resolvedModel
	command.Effort = resolvedEffort
	if project.Config.Approvals.Mode == config.ApprovalModeYOLO {
		args = append(args, "--always-approve")
	}
	args = append(args, "stdio")
	if err := grok.EnsureHome(project.Root); err != nil {
		return providerCommand{}, wrapExitError(ExitConfig, "prepare Grok home", err)
	}
	env := grok.ConfigureEnvironmentForWorkspace(project.Root, project.EffectiveWorkspaceRoot(), command.Env, project.Config.Agents.Grok, diagnostics)
	switch {
	case project.Config.Approvals.Mode == config.ApprovalModeYOLO:
		env = clients.UnsetEnv(env, grokSandboxEnv)
	case projection.BuildApprovals(project.Config, project.CommandsAllow).AllowCommands:
		env = clients.SetEnv(env, grokSandboxEnv, grok.SandboxWorkspace)
	default:
		env = clients.SetEnv(env, grokSandboxEnv, grok.SandboxReadOnly)
	}
	var staged stagedSessionMCP
	if len(overrides.MCP) > 0 {
		var err error
		staged, err = stageSessionMCPSpec(run.Dir, workDir, command.Env, overrides.MCP)
		if err != nil {
			return providerCommand{}, err
		}
	}
	if scope, active := resolveSessionSkillScope(project, workDir, overrides.Skills); active {
		var err error
		env, err = stageGrokSessionSkillsHome(project.Root, run.Dir, env, scope)
		if err != nil {
			return providerCommand{}, err
		}
	}
	command.Args = args
	command.Env = env
	command.SessionID = sessionID
	command.ACP = buildACPLaunchConfig(target, project, workDir, staged, overrides.MCP, run.Dir)
	return command, nil
}

func buildMuseCommand(command providerCommand, project *config.ProjectConfig, workDir string, prompt []byte, model, effort string, targetPinned bool, mode, sessionID string, overrides sessionOverrides, run *dispatchRun) (providerCommand, error) {
	if err := requireFreshSessionID("Muse", mode, sessionID); err != nil {
		return providerCommand{}, err
	}
	promptPath, err := writeDispatchPromptFile(run, prompt, "Muse")
	if err != nil {
		return providerCommand{}, err
	}
	args := []string{execSubcommand, jsonFlag, promptFileFlag, promptPath, "--workspace", project.EffectiveWorkspaceRoot(), "--trust-workspace", "--session-id", sessionID, "--user-input-auto-resolve"}
	resolvedModel := resolveSetting(model, project.Config.Agents.Muse.Model, !targetPinned)
	args = appendFlag(args, "--model", resolvedModel)
	resolvedEffort := resolveSetting(effort, project.Config.Agents.Muse.ReasoningEffort, !targetPinned)
	args = appendFlag(args, "--reasoning-effort", resolvedEffort)
	if project.Config.Approvals.Mode == config.ApprovalModeYOLO {
		args = append(args, "--yolo")
	} else {
		args = append(args, "--approval-mode", "untrusted", "--approval-judge", "off")
		command.ObserveMuseApprovals = true
	}
	if len(overrides.MCP) > 0 {
		staged, err := stageSessionMCPSpec(run.Dir, workDir, command.Env, overrides.MCP)
		if err != nil {
			return providerCommand{}, err
		}
		for _, server := range normalizeSessionMCPServers(overrides.MCP) {
			wrapper := sessionMCPWrapperArgsWithSpec(run.Dir, server.Name, staged.SpecPath, staged.Digest, false)
			cfgArg, err := museSessionMCPConfigArg(server.Name, staged.Executable, wrapper)
			if err != nil {
				return providerCommand{}, err
			}
			args = append(args, "-c", cfgArg)
		}
	}
	if scope, active := resolveSessionSkillScope(project, workDir, overrides.Skills); active {
		cfgArg, err := museSessionSkillsConfigArg(project.EffectiveWorkspaceRoot(), project.Skills, scope)
		if err != nil {
			return providerCommand{}, err
		}
		args = append(args, "-c", cfgArg)
	}
	command.Args = args
	command.SessionID = sessionID
	command.Model = resolvedModel
	command.Effort = resolvedEffort
	return command, nil
}

func resolveSetting(explicit, configured string, inherit bool) string {
	value := strings.TrimSpace(explicit)
	if value == "" && inherit {
		value = strings.TrimSpace(configured)
	}
	return value
}

func appendFlag(args []string, flag, value string) []string {
	if value != "" {
		args = append(args, flag, value)
	}
	return args
}

func requireFreshSessionID(provider string, mode, sessionID string) error {
	if mode == dispatchModeFresh && sessionID == "" {
		return exitError(ExitConfig, "new "+provider+" dispatch requires a caller-assigned session ID")
	}
	return nil
}

func writeDispatchPromptFile(run *dispatchRun, prompt []byte, provider string) (string, error) {
	path := filepath.Join(run.Dir, "prompt.txt")
	if err := os.WriteFile(path, prompt, 0o600); err != nil {
		return "", wrapExitError(ExitConfig, "write "+provider+" dispatch prompt", err)
	}
	return path, nil
}

func antigravitySlugEffort(model string) (string, bool) {
	for _, effort := range []string{antigravityEffortLow, antigravityEffortMedium, antigravityEffortHigh} {
		if strings.HasSuffix(strings.TrimSpace(model), "-"+effort) {
			return effort, true
		}
	}
	return "", false
}

func antigravityEffortMatchesSlug(agent, model, effort string) bool {
	if agent != AgentAntigravity {
		return false
	}
	derived, ok := antigravitySlugEffort(model)
	return ok && derived == strings.ToLower(strings.TrimSpace(effort))
}

func usesACP(agent string) bool {
	return agent == AgentAntigravity || agent == AgentGrok
}

// Claude can emit synthetic assistant messages for authentication failures.
// Only a top-level turn with real content confirms the assigned session.
const claudeAssistantEventType = "assistant"

func claudeAssistantTurn(record structuredRecord) bool {
	v := record.Fields
	message, _ := mapValueV013(v, jsonMessageKey)
	if v[jsonTypeKey] != claudeAssistantEventType || record.Claude.InvalidReason != "" || record.Claude.ParentToolUseID.Present ||
		v[jsonErrorKey] != nil || claudeResultIsErrorV013(v) || v["isApiErrorMessage"] == true || message[modelParameter] == "<synthetic>" {
		return false
	}
	for _, block := range record.Claude.Content {
		if block.Type.Value == "text" || block.Type.Value == "tool_use" {
			return true
		}
	}
	return false
}

// claudeAuthFailureTracker recognizes a Claude invocation that fails with
// structured "error": "authentication_failed" and a terminal error result
// (is_error: true, subtype: "success") before any model turn, streaming output,
// tool activity, or usage. Any other event, including one from another session
// or any record after the terminal result, permanently disqualifies the run.
type claudeAuthFailureTracker struct {
	expectedSession   string
	disqualified      bool
	authFailedSeen    bool
	rejectionEmitted  bool
	sessionAuthFailed bool
}

// reduce marks the failure event of the error result that completes the sequence.
func (t *claudeAuthFailureTracker) reduce(record structuredRecord, events []providerEvent) []providerEvent {
	fields, claude := record.Fields, record.Claude
	id, _ := firstStringV013(fields, "session_id", jsonSessionIDCamelKey)
	if id != "" && id == t.expectedSession && claude.InvalidReason == "" && !claude.ParentToolUseID.Present {
		for _, event := range events {
			if event.Kind == eventAnswer || event.Kind == eventComplete ||
				(event.Kind == eventProgress && event.Activity == textDeltaActivity) {
				t.sessionAuthFailed = false
				break
			}
		}
		switch fields[jsonTypeKey] {
		case claudeAssistantEventType:
			if fields[jsonErrorKey] == "authentication_failed" {
				t.sessionAuthFailed = true
			} else if (fields[jsonErrorKey] != nil && fields[jsonErrorKey] != "") || claudeAssistantTurn(record) {
				t.sessionAuthFailed = false
			}
		case jsonResultKey:
			if t.sessionAuthFailed && claudeResultIsErrorV013(fields) && len(events) == 1 && events[0].Kind == eventFailure {
				events[0].failureKind = FailureKindAuthRequired
			}
			t.sessionAuthFailed = false
		}
	}
	if t.rejectionEmitted {
		t.disqualified = true
		if len(events) == 0 {
			return []providerEvent{{Kind: eventProgress, Activity: "unexpected_trailing_event"}}
		}
		return events
	}
	if t.disqualified || id == "" || id != t.expectedSession || claude.InvalidReason != "" ||
		claude.UsageReported || claude.ParentToolUseID.Present || claude.TaskID.Present || claude.ToolUseID.Present {
		t.disqualified = true
		return events
	}
	for _, event := range events {
		if event.Kind == eventSession || event.Kind == eventAnswer || event.Kind == eventComplete ||
			(event.Kind == eventFailure && fields[jsonTypeKey] != jsonResultKey) ||
			(event.Kind == eventProgress && event.Activity == textDeltaActivity) {
			t.disqualified = true
			return events
		}
	}
	expected := false
	switch fields[jsonTypeKey] {
	case claudeSystemEventType:
		switch fields["subtype"] {
		case "init":
			expected = !t.authFailedSeen
		case jsonStatusKey:
			expected = true
		case "hook_started", "hook_progress", "hook_response":
			// Only SessionStart hooks before the rejection and Stop hooks after
			// it are consistent with a pre-execution auth failure; unnamed hooks
			// and UserPromptSubmit/tool hooks mean prompt or tool handoff ran.
			if claude.HookEvent.Present && claude.HookEvent.Valid {
				switch claude.HookEvent.Value {
				case "SessionStart":
					expected = !t.authFailedSeen
				case "Stop":
					expected = t.authFailedSeen
				}
			}
		}
	case claudeAssistantEventType:
		expected = !t.authFailedSeen && fields[jsonErrorKey] == "authentication_failed"
		for _, block := range claude.Content {
			expected = expected && block.Type.Valid && block.Type.Value == jsonTextKey && !block.ID.Present && !block.Name.Present
		}
		t.authFailedSeen = expected
	case jsonResultKey:
		isErr, _ := fields["is_error"].(bool)
		turnsOK := !claude.NumTurns.Present || (claude.NumTurns.Valid && (claude.NumTurns.Value == "0" || claude.NumTurns.Value == "1"))
		rejected := t.authFailedSeen && isErr && fields["subtype"] == "success" && len(claude.PermissionDenials) == 0 && turnsOK &&
			len(events) == 1 && events[0].Kind == eventFailure
		if rejected {
			events[0].preExecutionRejection = true
			t.rejectionEmitted = true
			expected = true
		}
	}
	t.disqualified = !expected
	return events
}

// toleratedClaudeDenial records a denied tool call that did not fail the dispatch.
type toleratedClaudeDenial struct {
	ToolName   string
	ToolUseID  string
	ReasonType string
}

// claudeDenialTracker decides whether a terminal result's denials fail the
// dispatch. Claude Code's built-in safety check can block one call even under
// YOLO; Claude sees that as a tool error and can carry on, so it says nothing
// about misconfigured approvals. Whether Claude did recover is not inferred.
type claudeDenialTracker struct {
	yolo            bool
	expectedSession string
	// events holds the session's permission_denied events by tool-use ID.
	events map[string]*claudeDenialEvent
	// resultSeen reports a successful terminal result.
	resultSeen bool
}

type claudeDenialEvent struct {
	tool   string
	other  bool // Not a well-formed safety check.
	listed bool // Listed by a terminal result.
}

func (t *claudeDenialTracker) observe(record structuredRecord) {
	session, _ := firstStringV013(record.Fields, "session_id", jsonSessionIDCamelKey)
	if record.Fields[jsonTypeKey] != claudeSystemEventType || record.Fields["subtype"] != "permission_denied" || session != t.expectedSession {
		return
	}
	claude := record.Claude
	event := t.events[claude.ToolUseID.Value]
	if event == nil {
		event = &claudeDenialEvent{tool: claude.ToolName.Value}
		t.events[claude.ToolUseID.Value] = event
	}
	if claude.InvalidReason != "" || strings.TrimSpace(claude.ToolUseID.Value) == "" || claude.DecisionReasonType.Value != claudeSafetyCheckReason {
		event.other = true
	}
}

// reduce returns one progress event per listed denial when all are tolerated,
// or a single failure. Listed denials and permission_denied events must line up.
// An event has to be listed only once, because Claude does not document whether
// each result's list covers earlier results in the same stream.
func (t *claudeDenialTracker) reduce(denials []claudePermissionDenial) (events []providerEvent, tolerated bool) {
	t.resultSeen = true
	for _, denial := range denials {
		event := t.events[denial.ToolUseID.Value]
		if !t.yolo || event == nil || event.other {
			return claudeDenialFailure(denial.ToolName.Value), false
		}
		event.listed = true
		events = append(events, providerEvent{Kind: eventProgress, Activity: "claude_safety_check_denial_tolerated", ToleratedDenial: &toleratedClaudeDenial{
			ToolName: cmp.Or(denial.ToolName.Value, event.tool), ToolUseID: denial.ToolUseID.Value, ReasonType: claudeSafetyCheckReason,
		}})
	}
	for _, event := range t.events {
		if event.other || !event.listed {
			return claudeDenialFailure(event.tool), false
		}
	}
	return events, true
}

func claudeDenialFailure(tool string) []providerEvent {
	example := ""
	if tool != "" {
		example = fmt.Sprintf(" (for example %s)", tool)
	}
	// The remedy is not always a wider allowlist: a deny rule or managed
	// policy denies a call whatever approvals.mode says, and Agent Layer
	// itself denies AskUserQuestion, so the message points at the effective
	// permissions rather than prescribing one fix.
	reason := fmt.Sprintf("Claude denied at least one tool call%s, so the dispatch could not do the requested work. Check the effective Claude permissions before dispatching again: approvals.mode and .agent-layer/commands.allow decide what is allowed, and a deny rule or managed policy overrides both.", example)
	return []providerEvent{{Kind: eventFailure, Reason: reason}}
}

func reduceClaudeEvent(expected string, record structuredRecord, denials *claudeDenialTracker) []providerEvent {
	value := record.Fields
	denials.observe(record)
	events := make([]providerEvent, 0, 2)
	if text, ok := claudeTextDeltaV013(value); ok && text != "" {
		events = append(events, providerEvent{Kind: eventProgress, Activity: textDeltaActivity})
	}
	eventType, _ := value[jsonTypeKey].(string)
	if eventType != jsonResultKey {
		if len(events) == 0 && eventType != "" {
			activity := eventType
			if nested, ok := mapValueV013(value, "event"); ok {
				if nestedType, _ := nested[jsonTypeKey].(string); nestedType != "" {
					activity = nestedType
				}
			}
			events = append(events, providerEvent{Kind: eventProgress, Activity: activity})
		}
		return events
	}
	if claudeResultIsErrorV013(value) {
		reason, _ := value[jsonResultKey].(string)
		if reason == "" {
			reason = "Claude reported a terminal failure"
		}
		return append(events, providerEvent{Kind: eventFailure, Reason: reason})
	}
	// Claude reports a run whose tool calls were all denied as a success, with
	// is_error false and a fluent final answer. Treating that as completion
	// hides work that never happened, so only tolerated denials get past here.
	denialEvents, tolerated := denials.reduce(record.Claude.PermissionDenials)
	events = append(events, denialEvents...)
	if !tolerated {
		return events
	}
	id, _ := firstStringV013(value, "session_id", jsonSessionIDCamelKey)
	if id == "" || id != expected {
		return append(events, providerEvent{Kind: eventFailure, Reason: "Claude terminal result did not return the caller-assigned session ID"})
	}
	answer, _ := value[jsonResultKey].(string)
	if answer == "" {
		return append(events, providerEvent{Kind: eventFailure, Reason: "Claude terminal result did not contain a final answer"})
	}
	events = append(events, providerEvent{Kind: eventSession, SessionID: id}, providerEvent{Kind: eventAnswer, Answer: answer}, providerEvent{Kind: eventComplete})
	return events
}

// claudeTaskTracker withholds completion from a successful Claude result while
// a Claude-managed task is still running, so an earlier result must not start
// the shutdown grace that would kill the work. Claude can stop background Bash
// at exit even with claudePrintBackgroundWaitCeilingEnv set to zero; an earlier
// answer cannot stand as success if a task then stops or fails without a reply.
type claudeTaskTracker struct {
	outstanding        map[string]struct{}
	completionPending  bool
	pendingTaskFailure string
}

func (t *claudeTaskTracker) reduce(record structuredRecord, events []providerEvent) []providerEvent {
	eventType, _ := record.Fields[jsonTypeKey].(string)
	if eventType == claudeSystemEventType && record.Claude.TaskID.Valid && strings.TrimSpace(record.Claude.TaskID.Value) != "" {
		switch subtype, _ := record.Fields["subtype"].(string); subtype {
		case lineageKindTaskStarted:
			t.outstanding[record.Claude.TaskID.Value] = struct{}{}
		case "task_notification":
			t.finishTask(record.Claude.TaskID.Value, record.Claude.Status.Value)
		case "task_updated":
			if patch, ok := mapValueV013(record.Fields, "patch"); ok {
				status, _ := patch[jsonStatusKey].(string)
				switch status {
				case dispatchStateCompleted, dispatchStateFailed, claudeTaskStatusStopped, "killed":
					if status == "killed" {
						status = claudeTaskStatusStopped
					}
					t.finishTask(record.Claude.TaskID.Value, status)
				}
			}
		}
		return events
	}
	if len(events) == 0 || events[len(events)-1].Kind != eventComplete {
		return events
	}
	// A later validated result can acknowledge the failure or report recovery.
	t.pendingTaskFailure = ""
	t.completionPending = len(t.outstanding) > 0
	if t.completionPending {
		events[len(events)-1] = providerEvent{Kind: eventProgress, Activity: "claude_waiting_for_background_tasks"}
	}
	return events
}

func (t *claudeTaskTracker) finishTask(id, status string) {
	_, tracked := t.outstanding[id]
	if tracked && t.completionPending && (status == dispatchStateFailed || status == claudeTaskStatusStopped) {
		t.pendingTaskFailure = status
	}
	delete(t.outstanding, id)
}

func reduceCodexEvent(value map[string]any) []providerEvent {
	eventType, _ := value[jsonTypeKey].(string)
	switch eventType {
	case "thread.started":
		id, _ := firstStringV013(value, "thread_id", "threadId", "id")
		if id == "" {
			// Ignore a duplicate/incomplete lifecycle notification. The shared
			// completion invariant still rejects the run unless a separate
			// thread.started event supplied an exact thread ID.
			return nil
		}
		return []providerEvent{{Kind: eventSession, SessionID: id}}
	case "turn.completed":
		return []providerEvent{{Kind: eventComplete}}
	case "turn.failed", "turn.aborted":
		reason := codexEventReason(value)
		if reason == "" {
			reason = "Codex reported a terminal failure"
		}
		return []providerEvent{{Kind: eventFailure, Reason: reason}}
	case jsonErrorKey:
		// Codex also emits error events for stream retries it recovers from
		// ("Reconnecting... 2/5 (request timed out)"). A fatal error still ends
		// the turn with turn.failed or a nonzero exit, so the error is kept as a
		// diagnostic for those failure paths instead of ending the dispatch.
		return []providerEvent{{Kind: eventProgress, Activity: eventType, Reason: codexEventReason(value)}}
	case codexAgentMessageType:
		if answer, ok := firstStringV013(value, jsonMessageKey, jsonTextKey); ok {
			return []providerEvent{{Kind: eventAnswer, Answer: answer}}
		}
	case codexItemCompletedType:
		if item, ok := mapValueV013(value, "item"); ok {
			if itemType, _ := item[jsonTypeKey].(string); itemType == codexAgentMessageType {
				if answer, found := firstStringV013(item, jsonMessageKey, jsonTextKey); found {
					return []providerEvent{{Kind: eventAnswer, Answer: answer}}
				}
			}
		}
	}
	if eventType != "" {
		return []providerEvent{{Kind: eventProgress, Activity: eventType}}
	}
	return nil
}

func codexEventReason(value map[string]any) string {
	reason, _ := firstStringV013(value, jsonMessageKey, jsonReasonKey, jsonErrorKey)
	if reason == "" {
		if details, ok := mapValueV013(value, jsonErrorKey); ok {
			reason, _ = firstStringV013(details, jsonMessageKey, jsonReasonKey)
		}
	}
	return reason
}

type museReducer struct {
	expectedSession    string
	rootRunID          string
	terminalSeen       bool
	awaitingBackground bool
	backgroundRunID    string
	recovery           *museRecoveryBaseline
	lineageSource      string
	candidateRunID     string
	// rootRuns lists every root run of this invocation. usageByRun holds the
	// latest run.usage snapshot for each run in the stream.
	rootRuns   []string
	usageByRun map[string]*Usage
}

func (m *museReducer) setRoot(runID string) {
	m.rootRunID = runID
	if !slices.Contains(m.rootRuns, runID) {
		m.rootRuns = append(m.rootRuns, runID)
	}
}

// usage totals the invocation's root runs. A run without telemetry leaves
// the totals unknown, which an empty Usage reports.
func (m *museReducer) usage() *Usage {
	var total *Usage
	for _, id := range m.rootRuns {
		run := m.usageByRun[id]
		if run == nil {
			return &Usage{}
		}
		total = addUsage(total, run)
	}
	return total
}

func (m *museReducer) reduce(value map[string]any) []providerEvent {
	if fmt.Sprint(value["schema_version"]) != "1" {
		return []providerEvent{{Kind: eventFailure, Reason: "Muse event has unsupported or missing schema_version"}}
	}
	stream, _ := mapValueV013(value, "stream")
	streamKind, _ := stream[jsonKindKey].(string)
	streamID, _ := stream["id"].(string)
	if streamKind == eventSession && streamID != "" && streamID != m.expectedSession {
		return []providerEvent{{Kind: eventFailure, Reason: "Muse event returned a different provider session ID"}}
	}
	payloadType, _ := value["payload_type"].(string)
	payload, _ := mapValueV013(value, jsonPayloadKey)
	commandID, _ := payload["command_id"].(string)
	runStream, _ := mapValueV013(payload, "run_stream")
	runKind, _ := runStream[jsonKindKey].(string)
	runID, _ := runStream["id"].(string)
	if payloadType == "run.usage" && streamID == m.expectedSession && runKind == museRunStreamKind && runID != "" && runID == commandID {
		if m.usageByRun == nil {
			m.usageByRun = make(map[string]*Usage)
		}
		m.usageByRun[runID] = museUsage(payload)
		return []providerEvent{{Kind: eventProgress, Activity: payloadType, Usage: m.usage()}}
	}
	// A text-bearing terminal closes a provider turn, but an authenticated
	// background command can still continue the workflow in this invocation.
	if payloadType == "runtime.command.accepted" && m.terminalSeen &&
		streamKind == eventSession && streamID == m.expectedSession &&
		payload["client_id"] == "muse-runtime-background-terminal" && payload["command_kind"] == "turn.submit" {
		if commandID == "" || commandID == m.rootRunID || (m.backgroundRunID != "" && m.backgroundRunID != commandID) {
			return []providerEvent{{Kind: eventFailure, Reason: "Muse background command has invalid or conflicting root identity"}}
		}
		m.backgroundRunID = commandID
		m.awaitingBackground = true
		return []providerEvent{{Kind: eventContinuation, Activity: "muse_background_announced"}}
	}
	if (payloadType == museRootLinked || strings.HasPrefix(payloadType, "run.terminal.")) && (streamKind != eventSession || streamID != m.expectedSession) {
		return []providerEvent{{Kind: eventFailure, Reason: "Muse root event omitted the expected session stream"}}
	}
	if payloadType == museRootLinked {
		if runKind != museRunStreamKind || runID == "" || commandID == "" || runID != commandID {
			return []providerEvent{{Kind: eventFailure, Reason: "Muse root run linkage is invalid"}}
		}
		if m.rootRunID != "" && m.rootRunID != runID {
			if !m.terminalSeen || !m.awaitingBackground || runID != m.backgroundRunID {
				return []providerEvent{{Kind: eventFailure, Reason: "Muse stream linked multiple root runs without a background continuation"}}
			}
			m.terminalSeen = false
			m.awaitingBackground = false
			m.backgroundRunID = ""
		}
		m.setRoot(runID)
		m.lineageSource = museRootLinked
		return []providerEvent{{Kind: eventSession, SessionID: streamID}, {Kind: eventProgress, Activity: payloadType, Usage: m.usage()}}
	}
	if payloadType == "task.stream.linked" && m.rootRunID == "" && m.candidateRunID == "" && streamKind == eventSession && streamID == m.expectedSession && commandID != "" && commandID == runID && runKind == museRunStreamKind {
		m.candidateRunID = runID
	}
	if !strings.HasPrefix(payloadType, "run.terminal.") {
		if payloadType != "" {
			return []providerEvent{{Kind: eventProgress, Activity: payloadType}}
		}
		return nil
	}
	// Resume stdout may begin after the root link. Only an active/interrupted
	// turn read from the provider's durable session before launch can seed it.
	if m.rootRunID == "" && m.recovery != nil && m.recovery.verifyRoot != nil && runID != "" && runID == commandID && runKind == museRunStreamKind && runID == m.candidateRunID && runID != m.recovery.RootID {
		observed, err := m.recovery.verifyRoot(runID)
		if err != nil {
			return []providerEvent{{Kind: eventFailure, Reason: "Muse resumed terminal has no authoritative root/cursor evidence: " + singleLineMuseText(err.Error())}}
		}
		m.recovery = observed
	}
	if m.rootRunID == "" && m.recovery != nil && m.recovery.RootID != "" {
		m.setRoot(m.recovery.RootID)
		m.lineageSource = museSessionRead
		if m.recovery.Source != "" {
			m.lineageSource = m.recovery.Source
		}
	}
	if m.terminalSeen {
		return []providerEvent{{Kind: eventFailure, Reason: "Muse stream has multiple root terminal events"}}
	}
	if m.rootRunID == "" || runKind != museRunStreamKind || runID != m.rootRunID || commandID != m.rootRunID {
		return []providerEvent{{Kind: eventFailure, Reason: "Muse terminal event does not belong to the linked root run"}}
	}
	m.terminalSeen = true
	terminal, _ := payload["terminal"].(string)
	if m.lineageSource == museRecoveredRoot && terminal != m.recovery.TerminalState {
		return []providerEvent{{Kind: eventFailure, Reason: "Muse terminal conflicts with authoritative recovered state"}}
	}
	usage := m.usage()
	if payloadType != "run.terminal.completed" || terminal != "completed" {
		reason, _ := payload[jsonReasonKey].(string)
		if reason == "" {
			reason = "Muse reported terminal state " + terminal
		}
		return []providerEvent{{Kind: eventFailure, Reason: reason, Usage: usage}}
	}
	answer, _ := payload[jsonTextKey].(string)
	if answer == "" {
		// This is turn completion, not invocation completion. Do not trigger
		// termination or the provider shutdown deadline while its workflow runs.
		m.awaitingBackground = true
		return []providerEvent{{Kind: eventProgress, Activity: "muse_waiting_for_background_answer", Usage: usage}}
	}
	events := []providerEvent{{Kind: eventAnswer, Answer: answer, Usage: usage}, {Kind: eventComplete}}
	if m.recovery != nil && m.lineageSource != museRootLinked {
		events = append([]providerEvent{{Kind: eventSession, SessionID: m.expectedSession}}, events...)
	}
	return events
}

// claudeSessionMCPTracker enforces no silent degradation for Claude
// session-scoped MCP servers. Claude Code continues running even when an
// --mcp-config server fails to start; this tracker inspects system/init and
// immediately fails the invocation if any required session server is missing or
// not connected, or if Claude finishes without confirming startup.
type claudeSessionMCPTracker struct {
	expected  []string
	confirmed bool
}

func (t *claudeSessionMCPTracker) reduce(record structuredRecord, events []providerEvent) []providerEvent {
	if len(t.expected) == 0 {
		return events
	}
	eventType, _ := record.Fields[jsonTypeKey].(string)
	subtype, _ := record.Fields["subtype"].(string)
	if eventType == claudeSystemEventType && subtype == "init" {
		statuses := make(map[string]string, len(record.Claude.MCPServers))
		for _, srv := range record.Claude.MCPServers {
			statuses[srv.Name] = srv.Status
		}
		for _, name := range t.expected {
			status, ok := statuses[name]
			if !ok {
				return []providerEvent{{
					Kind:   eventFailure,
					Reason: fmt.Sprintf("Claude session MCP server %q was not initialized (missing from Claude init mcp_servers); check the server command and configuration", name),
				}}
			}
			if status != "connected" {
				return []providerEvent{{
					Kind:   eventFailure,
					Reason: fmt.Sprintf("Claude session MCP server %q failed to start (status: %q); check the server command, arguments, and environment", name, status),
				}}
			}
		}
		t.confirmed = true
		return events
	}
	if !t.confirmed {
		for _, event := range events {
			if event.Kind == eventComplete || event.Kind == eventAnswer {
				return []providerEvent{{
					Kind:   eventFailure,
					Reason: fmt.Sprintf("Claude produced output without confirming startup of required session MCP servers (%s)", strings.Join(t.expected, ", ")),
				}}
			}
		}
	}
	return events
}

func readStructuredEventsWithLineage(reader io.Reader, rawWriter io.Writer, agent string, expectedSession string, claudeLineage bool, consume func(providerEvent) error, consumeLineage func(claudeLineageEvidence) error, recovery ...*museRecoveryBaseline) error {
	return readStructuredEventsWithSessionMCP(reader, rawWriter, agent, expectedSession, claudeLineage, false, nil, consume, consumeLineage, recovery...)
}

func readStructuredEventsWithSessionMCP(reader io.Reader, rawWriter io.Writer, agent string, expectedSession string, claudeLineage bool, claudeYOLO bool, expectedSessionMCP []string, consume func(providerEvent) error, consumeLineage func(claudeLineageEvidence) error, recovery ...*museRecoveryBaseline) error {
	source := bufio.NewReaderSize(io.TeeReader(reader, rawWriter), structuredJSONBufferBytes)
	parser := newSelectiveJSONReader()
	if len(expectedSessionMCP) > 0 {
		parser.expectedMCPServers = make(map[string]struct{}, len(expectedSessionMCP))
		for _, name := range expectedSessionMCP {
			parser.expectedMCPServers[name] = struct{}{}
		}
	}
	normalizer := claudeLineageNormalizer{ignoredTasks: make(map[string]struct{})}
	museState := museReducer{expectedSession: expectedSession}
	if len(recovery) > 0 {
		museState.recovery = recovery[0]
		if museState.recovery != nil && museState.recovery.SessionID != expectedSession {
			return fmt.Errorf("muse recovery baseline belongs to another session")
		}
	}
	// All emitted records, including EOF/protocol diagnostics, carry local
	// receipt time and the current reducer ownership state.
	consumeEvent := consume
	consume = func(event providerEvent) error {
		if event.ReceivedAt.IsZero() {
			event.ReceivedAt = time.Now().UTC()
		}
		if agent == AgentMuse {
			if event.RootID == "" {
				event.RootID = museState.rootRunID
			}
			if event.BackgroundID == "" {
				event.BackgroundID = museState.backgroundRunID
			}
			if event.CandidateID == "" {
				event.CandidateID = museState.candidateRunID
			}
			if event.LineageSource == "" {
				event.LineageSource = museState.lineageSource
			}
		}
		return consumeEvent(event)
	}
	var claudeTotal *Usage
	var claudeTurnSeen bool
	claudeTasks := claudeTaskTracker{outstanding: make(map[string]struct{})}
	claudeSessionMCP := claudeSessionMCPTracker{expected: expectedSessionMCP}
	claudeAuthFailure := claudeAuthFailureTracker{expectedSession: expectedSession}
	claudeDenials := claudeDenialTracker{yolo: claudeYOLO, expectedSession: expectedSession, events: make(map[string]*claudeDenialEvent)}
	finish := func() error {
		if agent == AgentMuse && museState.awaitingBackground {
			return consume(providerEvent{Kind: eventFailure, Reason: "Muse completed without a final answer"})
		}
		if agent == AgentClaude && claudeTasks.completionPending {
			if claudeTasks.pendingTaskFailure != "" {
				return consume(providerEvent{Kind: eventFailure, Reason: fmt.Sprintf("Claude background task reported %s after the latest successful result; Claude exited without a later result", claudeTasks.pendingTaskFailure)})
			}
			if len(claudeSessionMCP.expected) > 0 && !claudeSessionMCP.confirmed {
				return consume(providerEvent{Kind: eventFailure, Reason: fmt.Sprintf("Claude completed without confirming startup of required session MCP servers (%s)", strings.Join(claudeSessionMCP.expected, ", "))})
			}
		}
		// No result can list a denial reported since the latest one. A stream
		// without a result already fails for that reason, which a denial must
		// not hide.
		if claudeDenials.resultSeen {
			if failure, tolerated := claudeDenials.reduce(nil); !tolerated {
				return consume(failure[0])
			}
		}
		if claudeTasks.completionPending {
			// The stream ended without a later result, so the latest
			// successful result is the final answer.
			return consume(providerEvent{Kind: eventComplete})
		}
		return nil
	}
	emitInvalid := func(reason string) error {
		if !claudeLineage || consumeLineage == nil {
			return nil
		}
		return consumeLineage(claudeLineageEvidence{Kind: lineageKindInvalid, Reason: reason})
	}
	for {
		line := &structuredJSONLineReader{source: source}
		parser.reset(line)
		record, err := parser.next()
		if err == io.EOF {
			if line.sourceErr != nil {
				return line.sourceErr
			}
			if line.sourceEOF {
				return finish()
			}
			continue
		}
		if err != nil {
			if discardErr := parser.discard(); discardErr != nil && discardErr != io.EOF {
				return fmt.Errorf("read %s structured event after parse failure: %w", agent, discardErr)
			}
			if line.sourceErr != nil {
				return line.sourceErr
			}
			if consumeErr := consume(providerEvent{Kind: eventProgress, Activity: invalidStructuredEvent, Reason: err.Error()}); consumeErr != nil {
				return consumeErr
			}
			claudeAuthFailure.disqualified = true
			if invalidErr := emitInvalid(lineageReasonEvidenceMalformed); invalidErr != nil {
				return invalidErr
			}
			if line.sourceEOF {
				return finish()
			}
			continue
		}
		receivedAt := time.Now().UTC()
		trailing, trailingErr := parser.next()
		if trailingErr != io.EOF {
			if line.sourceErr != nil {
				return line.sourceErr
			}
			if trailingErr == nil {
				trailingErr = fmt.Errorf("structured JSONL record contains multiple values: %#v", trailing)
			}
			if discardErr := parser.discard(); discardErr != nil && discardErr != io.EOF {
				return discardErr
			}
			if line.sourceErr != nil {
				return line.sourceErr
			}
			if consumeErr := consume(providerEvent{Kind: eventProgress, Activity: invalidStructuredEvent, Reason: trailingErr.Error()}); consumeErr != nil {
				return consumeErr
			}
			claudeAuthFailure.disqualified = true
			if invalidErr := emitInvalid(lineageReasonEvidenceMalformed); invalidErr != nil {
				return invalidErr
			}
			continue
		}
		var events []providerEvent
		var lineageEvents []claudeLineageEvidence
		switch agent {
		case AgentClaude:
			if claudeLineage && consumeLineage != nil {
				if record.Claude.InvalidReason != "" {
					lineageEvents = []claudeLineageEvidence{{Kind: lineageKindInvalid, Reason: record.Claude.InvalidReason}}
				} else {
					lineageEvents = normalizer.reduce(record)
				}
			}
			id, _ := firstStringV013(record.Fields, "session_id", jsonSessionIDCamelKey)
			events = reduceClaudeEvent(expectedSession, record, &claudeDenials)
			assistant := id != "" && id == expectedSession && claudeAssistantTurn(record)
			if assistant && len(events) > 0 {
				id, _ := firstStringV013(record.Fields, "uuid")
				events[0].checkpoint = &id
			}
			if !claudeTurnSeen && assistant {
				claudeTurnSeen = true
				events = append([]providerEvent{{Kind: eventSession, SessionID: id}}, events...)
			}
			events = claudeAuthFailure.reduce(record, claudeSessionMCP.reduce(record, claudeTasks.reduce(record, events)))
			if record.Fields[jsonTypeKey] == jsonResultKey && id != "" && id == expectedSession && len(events) > 0 {
				// The first event carries usage so that a cancellation recorded
				// while the result is processed still keeps what it spent.
				usage, sessionTotal := claudeUsage(record.Fields)
				if !sessionTotal {
					claudeTotal = addUsage(claudeTotal, usage)
					usage = claudeTotal
				}
				events[0].Usage, events[0].usageSessionTotal = usage, sessionTotal
			}
		case AgentCodex:
			events = reduceCodexEvent(record.Fields)
		case AgentMuse:
			events = museState.reduce(record.Fields)
			for i := range events {
				events[i].RootID = museState.rootRunID
				events[i].BackgroundID = museState.backgroundRunID
				events[i].CandidateID = museState.candidateRunID
				events[i].Cursor, _ = record.Fields["id"].(string)
				if sequence := record.Fields["sequence"]; sequence != nil {
					events[i].Sequence = fmt.Sprint(sequence)
				}
				events[i].LineageSource = museState.lineageSource
				if museState.lineageSource == museRecoveredRoot {
					events[i].Recovery = museState.recovery
				}
				if events[i].Kind == eventComplete {
					events[i].CompletionScope = "provider_turn"
				}
			}
		default:
			return fmt.Errorf("unsupported structured dispatch provider %q", agent)
		}
		for _, event := range events {
			event.ReceivedAt = receivedAt
			if err := consume(event); err != nil {
				return err
			}
		}
		for _, lineageEvent := range lineageEvents {
			if err := consumeLineage(lineageEvent); err != nil {
				return err
			}
		}
	}
}

func compatibleTargetVersion(path string, target targetMeta, lookup func(string, string) (string, error)) (targetMeta, string, error) {
	installed, err := requireSupportedVersion(path, target.Name, lookup)
	if err != nil {
		return targetMeta{}, "", err
	}
	target.Binary = path
	return target, installed, nil
}

func dispatchEnvironment(base []string, project *config.ProjectConfig, dispatchRun *dispatchRun, depth int, maxDepth int) []string {
	info := &run.Info{ID: dispatchRun.Record.ID, Dir: dispatchRun.Dir}
	env := clients.BuildEnv(base, project.Env, info)
	// A dispatched worker belongs to its own conversation, never the caller's
	// HerdR pane or session MCP wrapper environment. Remove both namespaces
	// before the native child and its hooks can inherit them.
	env = withoutHerdREnvironment(env)
	env = withoutSessionMCPEnvironment(env)
	env = withoutInjectedGrokSessionEnv(env)
	env = clients.SetEnv(env, clients.EnvDispatchActive, fmt.Sprintf("%d", depth))
	if maxDepth > 0 {
		env = clients.SetEnv(env, clients.EnvDispatchMaxDepth, fmt.Sprintf("%d", maxDepth))
	}
	return clients.SetEnv(env, updatewarn.EnvSuppress, "1")
}

func withoutHerdREnvironment(environment []string) []string {
	result := make([]string, 0, len(environment))
	for _, entry := range environment {
		if !strings.HasPrefix(entry, "HERDR_") {
			result = append(result, entry)
		}
	}
	return result
}

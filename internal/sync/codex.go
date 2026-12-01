package sync

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envref"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

const codexHeader = `# GENERATED FILE — MAY CONTAIN SECRETS
# This file is gitignored. Do not commit or share it.
# Source: .agent-layer/config.toml
# Regenerate: al sync

`

const codexHeaderWithStatusline = `# GENERATED FILE — MAY CONTAIN SECRETS
# This file is gitignored. Do not commit or share it.
# Sources:
# - .agent-layer/config.toml
# - .agent-layer/codex-statusline.toml
# Regenerate: al sync

`

const codexPartialHeader = `# PARTIALLY GENERATED FILE - MAY CONTAIN SECRETS
# This file is gitignored. Do not commit or share it.
# Agent Layer refreshes known managed entries from .agent-layer/config.toml.
# Agent Layer-owned entries (model, approvals, statusline, feature toggles, mcp_servers, and this repo's project trust) are refreshed or replaced from source; unrelated Codex/user runtime entries are preserved.
# Removed arbitrary passthrough entries outside known Agent Layer-owned paths may need manual cleanup.
# Regenerate managed entries: al sync

`

const (
	codexAgentLayerToolNamespace     = "mcp__agent_layer"
	codexCodeModeKey                 = "code_mode"
	codexDirectOnlyToolNamespacesKey = "direct_only_tool_namespaces"
)

// writeCodexConfigWithCLISettings projects shared Codex configuration while
// allowing callers to exclude terminal-only settings for IDE-only use.
func writeCodexConfigWithCLISettings(sys System, root string, project *config.ProjectConfig, includeCLISettings bool) error {
	return writeCodexConfigAtTarget(sys, root, root, root, project, project.PlaceholderEnv(), includeCLISettings, nil)
}

// writeCodexConfigForWorkspace writes the disposable project layer under
// workspaceRoot and, in linked Git worktrees with local_config_dir enabled,
// also patches main's shared CODEX_HOME config when main's home is effective
// (or main's .codex already exists).
func writeCodexConfigForWorkspace(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig, codexEnabled bool) error {
	linked := filepath.Clean(configRoot) != filepath.Clean(workspaceRoot)
	if linked {
		if err := ensureWorkspacePathContained(sys, workspaceRoot, filepath.Join(workspaceRoot, ".codex", "config.toml"), false); err != nil {
			return err
		}
	}
	if err := writeCodexConfigAtTarget(sys, workspaceRoot, configRoot, workspaceRoot, project, project.PlaceholderEnv(), codexEnabled, nil); err != nil {
		return err
	}
	if !linked || !config.CodexLocalConfigDirEnabled(project.Config.Agents.Codex) {
		return nil
	}
	mainCodexDir := filepath.Join(configRoot, ".codex")
	mainCodexExists := false
	if _, err := sys.Stat(mainCodexDir); err == nil {
		mainCodexExists = true
	}
	if !codexHomeTargetsMain(configRoot, workspaceRoot) && !mainCodexExists {
		return nil
	}
	wtTrusted, err := codexTrustedProjectRoot(workspaceRoot)
	if err != nil {
		return err
	}
	return writeCodexConfigAtTarget(sys, configRoot, configRoot, workspaceRoot, project, project.ConfigPlaceholderEnv(), codexEnabled, []string{wtTrusted})
}

func writeCodexConfigAtTarget(
	sys System,
	targetRoot string,
	configRoot string,
	workspaceRoot string,
	project *config.ProjectConfig,
	placeholderEnv map[string]string,
	includeCLISettings bool,
	extraTrustedRoots []string,
) error {
	managed, err := buildCodexManagedConfigAtTarget(sys, targetRoot, configRoot, workspaceRoot, project, placeholderEnv, includeCLISettings, extraTrustedRoots)
	if err != nil {
		return err
	}

	codexDir := filepath.Join(targetRoot, ".codex")
	if err := sys.MkdirAll(codexDir, 0o700); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, codexDir, err)
	}

	path := filepath.Join(targetRoot, ".codex", "config.toml")
	existing, err := readExistingCodexConfig(sys, path)
	if err != nil {
		return err
	}
	content, err := mergeCodexConfig(path, existing, managed)
	if err != nil {
		return err
	}
	if err := sys.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}

	return nil
}

// codexHomeTargetsMain reports whether the process CODEX_HOME environment would
// resolve to main's shared <configRoot>/.codex directory (rather than an
// explicit foreign CODEX_HOME override).
func codexHomeTargetsMain(configRoot, workspaceRoot string) bool {
	current := os.Getenv("CODEX_HOME")
	if current == "" {
		return true
	}
	canonicalSame := func(a, b string) bool {
		resolve := func(p string) string {
			abs, err := filepath.Abs(p)
			if err != nil {
				return filepath.Clean(p)
			}
			if realPath, err := filepath.EvalSymlinks(abs); err == nil {
				return filepath.Clean(realPath)
			}
			return filepath.Clean(abs)
		}
		return resolve(a) == resolve(b)
	}
	mainHome := filepath.Join(configRoot, ".codex")
	wtHome := filepath.Join(workspaceRoot, ".codex")
	cleaned := filepath.Clean(current)
	if !filepath.IsAbs(current) && cleaned == ".codex" {
		if _, err := os.Lstat(".codex"); os.IsNotExist(err) {
			return true
		}
		return canonicalSame(cleaned, mainHome) || canonicalSame(cleaned, wtHome)
	}
	return canonicalSame(current, mainHome) || canonicalSame(current, wtHome)
}

// codexHerdRTitleDisabledWarning reads the just-synced project-local config,
// so both an explicit Agent Layer opt-out and a native Codex opt-out use the
// same warning pipeline and launch rendering. It never reads CODEX_HOME.
func codexHerdRTitleDisabledWarning(sys System, root string) (*warnings.Warning, error) {
	path := filepath.Join(root, ".codex", "config.toml")
	content, err := readExistingCodexConfig(sys, path)
	if err != nil {
		return nil, err
	}
	disabled, err := herdr.CodexTitleDisabled([]byte(content))
	if err != nil {
		return nil, fmt.Errorf(messages.SyncCodexExistingConfigInvalidFmt, path, err)
	}
	if !disabled {
		return nil, nil
	}
	return &warnings.Warning{
		Code:     warnings.CodeCodexHerdRTitleDisabled,
		Subject:  "tui.terminal_title",
		Message:  messages.WarningsCodexHerdRTitleDisabled,
		Fix:      messages.WarningsCodexHerdRTitleDisabledFix,
		Source:   warnings.SourceInternal,
		Severity: warnings.SeverityWarning,
	}, nil
}

// writeCodexRules generates .codex/rules/default.rules.
func writeCodexRules(sys System, root string, project *config.ProjectConfig) error {
	content := buildCodexRules(project)
	codexDir := filepath.Join(root, ".codex")
	if err := sys.MkdirAll(codexDir, 0o700); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, codexDir, err)
	}
	rulesDir := filepath.Join(codexDir, "rules")
	if err := sys.MkdirAll(rulesDir, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, rulesDir, err)
	}
	path := filepath.Join(rulesDir, "default.rules")
	if err := sys.WriteFileAtomic(path, []byte(content), 0o644); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

func buildCodexManagedConfigWithSystem(sys System, root string, project *config.ProjectConfig, includeCLISettings bool) (codexManagedConfig, error) {
	return buildCodexManagedConfigAtTarget(sys, root, root, root, project, project.PlaceholderEnv(), includeCLISettings, nil)
}

func buildCodexManagedConfigAtTarget(
	sys System,
	targetRoot string,
	configRoot string,
	workspaceRoot string,
	project *config.ProjectConfig,
	placeholderEnv map[string]string,
	includeCLISettings bool,
	extraTrustedRoots []string,
) (codexManagedConfig, error) {
	trustedRoot, err := codexTrustedProjectRoot(targetRoot)
	if err != nil {
		return codexManagedConfig{}, err
	}

	chimeEnabled := config.NotificationsChimeEnabled(project.Config)
	if err := ensureNoLegacyAgentSpecificChime(
		"agents.codex.agent_specific.hooks",
		project.Config.Agents.Codex.AgentSpecific[hooksKey],
		agentLayerCodexChimeCommand,
	); err != nil {
		return codexManagedConfig{}, err
	}

	agentSpecific, _, err := codexAgentSpecificForOutput(sys, configRoot, project.Config.Agents.Codex, includeCLISettings)
	if err != nil {
		return codexManagedConfig{}, err
	}
	if _, ok := projection.BuiltInDispatchServer(project.Config, projection.ClientCodex); ok {
		agentSpecific, err = injectCodexAgentLayerDirectToolNamespace(agentSpecific)
		if err != nil {
			return codexManagedConfig{}, err
		}
	}

	var builder strings.Builder
	builder.WriteString(codexPartialHeader)

	if includeCLISettings {
		if project.Config.Agents.Codex.Model != "" && !config.HasProviderPassthroughKey(agentSpecific, config.CodexModelKey) {
			fmt.Fprintf(&builder, "model = %q\n", project.Config.Agents.Codex.Model)
		}
		if project.Config.Agents.Codex.ReasoningEffort != "" && !config.HasProviderPassthroughKey(agentSpecific, config.CodexReasoningEffortKey) {
			fmt.Fprintf(&builder, "model_reasoning_effort = %q\n", project.Config.Agents.Codex.ReasoningEffort)
		}
	}
	if project.Config.Approvals.Mode == config.ApprovalModeYOLO {
		if !config.HasProviderPassthroughKey(agentSpecific, config.CodexApprovalPolicyKey) {
			builder.WriteString("approval_policy = \"never\"\n")
		}
		if !config.HasProviderPassthroughKey(agentSpecific, config.CodexSandboxModeKey) {
			fmt.Fprintf(&builder, "sandbox_mode = %q\n", config.CodexSandboxDangerFullAccess)
		}
		if !config.HasProviderPassthroughKey(agentSpecific, config.CodexWebSearchKey) {
			builder.WriteString("web_search = \"live\"\n")
		}
	}

	herdREnabled := config.IsAgentEnabled(project.Config.Agents.Codex.Enabled)

	// Write agent-specific root keys/tables before managed MCP tables so any
	// scalar overrides remain at the TOML root.
	managedHookEvents := codexManagedHookEvents(chimeEnabled, herdREnabled)
	// Normalize a copy only for rendering; the merge reads title precedence
	// directly from the original agent_specific and native configuration.
	outputSpecific := agentSpecific
	if herdREnabled {
		title, err := codexManagedTerminalTitle(agentSpecific, nil)
		if err != nil {
			return codexManagedConfig{}, err
		}
		outputSpecific = maps.Clone(agentSpecific)
		if outputSpecific == nil {
			outputSpecific = map[string]any{}
		}
		tui, _ := agentSpecific[codexTUIKey].(map[string]any)
		tui = maps.Clone(tui)
		if tui == nil {
			tui = map[string]any{}
		}
		tui[codexTerminalTitleKey] = title
		outputSpecific[codexTUIKey] = tui
	}

	if err := appendCodexAgentSpecific(&builder, withoutEmptyCodexHookEvents(outputSpecific, managedHookEvents)); err != nil {
		return codexManagedConfig{}, err
	}
	if err := appendCodexTrustedProject(&builder, trustedRoot, agentSpecific); err != nil {
		return codexManagedConfig{}, err
	}
	for _, extraRoot := range extraTrustedRoots {
		if extraRoot == "" || extraRoot == trustedRoot {
			continue
		}
		if err := appendCodexTrustedProject(&builder, extraRoot, agentSpecific); err != nil {
			return codexManagedConfig{}, err
		}
	}

	if chimeEnabled {
		appendCodexSectionBreak(&builder)
		appendCodexChimeBlock(&builder)
	}
	// Shared main-home Codex config (<configRoot>/.codex/config.toml) must stay
	// independent of worktree-rooted development executables so main and sibling
	// worktrees never execute a deleted worktree's dev binary. Worktree-local
	// disposable layers (<workspaceRoot>/.codex/config.toml) honor dev builds
	// rooted in either checkout.
	devRoot := configRoot
	if filepath.Clean(targetRoot) != filepath.Clean(configRoot) {
		devRoot = workspaceRoot
	}
	if herdREnabled {
		var command string
		var err error
		if filepath.Clean(targetRoot) == filepath.Clean(configRoot) {
			command, err = herdrCommand("codex", configRoot)
		} else {
			command, err = herdrCommandForWorkspace("codex", configRoot, workspaceRoot)
		}
		if err != nil {
			return codexManagedConfig{}, err
		}
		appendCodexSectionBreak(&builder)
		builder.WriteString(codexHerdRBeginMarker)
		builder.WriteByte('\n')
		builder.WriteString("[[hooks.SessionStart]]\n[[hooks.SessionStart.hooks]]\n")
		builder.WriteString(`type = "command"` + "\n")
		fmt.Fprintf(&builder, "command = %q\n", command)
		fmt.Fprintf(&builder, "timeout = %d\n", herdrTimeout)
		builder.WriteString("[[hooks.UserPromptSubmit]]\n[[hooks.UserPromptSubmit.hooks]]\n")
		builder.WriteString(`type = "command"` + "\n")
		fmt.Fprintf(&builder, "command = %q\n", command)
		fmt.Fprintf(&builder, "timeout = %d\n", herdrTimeout)
		builder.WriteString(codexHerdREndMarker + "\n")
	}

	var resolved []projection.ResolvedMCPServer
	if config.HasProviderPassthroughKey(agentSpecific, config.CodexMCPServersKey) {
		builtIn, ok, err := projection.RootedBuiltInDispatchServerForRoots(project.Config, projection.ClientCodex, targetRoot, devRoot, dispatchLauncherOptions(sys))
		if err != nil {
			return codexManagedConfig{}, err
		}
		if ok {
			servers, isTable := agentSpecific[config.CodexMCPServersKey].(map[string]any)
			if !isTable {
				return codexManagedConfig{}, errors.New("agents.codex.agent_specific.mcp_servers must be a table")
			}
			if _, exists := servers[projection.BuiltInDispatchServerID]; exists {
				return codexManagedConfig{}, fmt.Errorf("agents.codex.agent_specific.mcp_servers.%s is reserved for Agent Dispatch", projection.BuiltInDispatchServerID)
			}
			resolved = []projection.ResolvedMCPServer{builtIn}
		}
	} else {
		// Use placeholder syntax for initial resolution (needed for bearer_token_env_var extraction).
		var err error
		resolved, err = projection.EffectiveMCPServersForRoots(
			project.Config,
			placeholderEnv,
			projection.ClientCodex,
			devRoot,
			projection.ClientPlaceholderResolver("${%s}"),
			dispatchLauncherOptions(sys),
		)
		if err != nil {
			return codexManagedConfig{}, err
		}

	}

	if len(resolved) > 0 {
		appendCodexSectionBreak(&builder)
	}
	for i, server := range resolved {
		if i > 0 {
			builder.WriteString("\n")
		}
		fmt.Fprintf(&builder, "[mcp_servers.%q]\n", server.ID)
		switch server.Transport {
		case config.TransportHTTP:
			if err := writeCodexHTTPServer(&builder, server, placeholderEnv); err != nil {
				return codexManagedConfig{}, err
			}
		case config.TransportStdio:
			if err := writeCodexStdioServer(&builder, server, placeholderEnv); err != nil {
				return codexManagedConfig{}, err
			}
		default:
			return codexManagedConfig{}, fmt.Errorf(messages.MCPServerUnsupportedTransportFmt, server.ID, server.Transport)
		}
	}

	return codexManagedConfig{
		Content:           builder.String(),
		TrustedRoot:       trustedRoot,
		ExtraTrustedRoots: extraTrustedRoots,
		ProjectRoot:       configRoot,
		WorkspaceRoot:     devRoot,
		AgentSpecific:     agentSpecific,
		ChimeEnabled:      chimeEnabled,
		HerdREnabled:      herdREnabled,
	}, nil
}

// codexManagedHookEvents lists the hook events that receive a managed
// [[hooks.<event>]] array table: Stop for the chime, and SessionStart plus
// UserPromptSubmit for HerdR.
func codexManagedHookEvents(chimeEnabled bool, herdREnabled bool) []string {
	var events []string
	if chimeEnabled {
		events = append(events, codexStopKey)
	}
	if herdREnabled {
		events = append(events, codexSessionStartKey, codexUserPromptKey)
	}
	return events
}

// isEmptyCodexHookList reports whether value is an explicitly empty hook list.
func isEmptyCodexHookList(value any) bool {
	entries, ok := value.([]any)
	return ok && len(entries) == 0
}

// withoutEmptyCodexHookEvents returns agentSpecific without explicitly empty
// hooks.<event> lists for events that also receive a managed [[hooks.<event>]]
// array table. TOML cannot declare `<event> = []` alongside that array table,
// and an empty user list contributes no handlers, so the managed entry alone is
// the combined list. agentSpecific itself is left unchanged for the merge path.
func withoutEmptyCodexHookEvents(agentSpecific map[string]any, events []string) map[string]any {
	hooks, ok := agentSpecific[hooksKey].(map[string]any)
	if !ok {
		return agentSpecific
	}
	var filtered map[string]any
	for _, event := range events {
		if !isEmptyCodexHookList(hooks[event]) {
			continue
		}
		if filtered == nil {
			filtered = maps.Clone(hooks)
		}
		delete(filtered, event)
	}
	if filtered == nil {
		return agentSpecific
	}
	out := maps.Clone(agentSpecific)
	if len(filtered) == 0 {
		delete(out, hooksKey)
	} else {
		out[hooksKey] = filtered
	}
	return out
}

// injectCodexAgentLayerDirectToolNamespace keeps Agent Dispatch outside Codex
// code mode. Otherwise a long-running MCP wait is wrapped in a yielding exec
// cell, forcing repeated model turns merely to keep waiting.
func injectCodexAgentLayerDirectToolNamespace(agentSpecific map[string]any) (map[string]any, error) {
	if agentSpecific == nil {
		agentSpecific = make(map[string]any)
	}
	features, err := codexAgentSpecificTable(agentSpecific, codexFeaturesKey, "agents.codex.agent_specific.features")
	if err != nil {
		return nil, err
	}
	codeMode, err := codexAgentSpecificTable(features, codexCodeModeKey, "agents.codex.agent_specific.features.code_mode")
	if err != nil {
		return nil, err
	}

	var namespaces []string
	if configured, ok := codeMode[codexDirectOnlyToolNamespacesKey]; ok {
		switch values := configured.(type) {
		case []string:
			namespaces = append(namespaces, values...)
		case []any:
			for _, value := range values {
				namespace, ok := value.(string)
				if !ok {
					return nil, fmt.Errorf("agents.codex.agent_specific.features.code_mode.%s must contain only strings", codexDirectOnlyToolNamespacesKey)
				}
				namespaces = append(namespaces, namespace)
			}
		default:
			return nil, fmt.Errorf("agents.codex.agent_specific.features.code_mode.%s must be an array of strings", codexDirectOnlyToolNamespacesKey)
		}
	}
	if slices.Contains(namespaces, codexAgentLayerToolNamespace) {
		codeMode[codexDirectOnlyToolNamespacesKey] = namespaces
		return agentSpecific, nil
	}
	codeMode[codexDirectOnlyToolNamespacesKey] = append(namespaces, codexAgentLayerToolNamespace)
	return agentSpecific, nil
}

func codexAgentSpecificTable(parent map[string]any, key string, path string) (map[string]any, error) {
	if value, ok := parent[key]; ok {
		table, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s must be a table", path)
		}
		return table, nil
	}
	table := make(map[string]any)
	parent[key] = table
	return table, nil
}

func codexTrustedProjectRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errors.New(messages.SyncCodexTrustRootRequired)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf(messages.SyncCodexTrustRootResolveFailedFmt, root, err)
	}
	if err := validateCodexTrustedProjectRoot(absRoot); err != nil {
		return "", err
	}
	canonicalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf(messages.SyncCodexTrustRootResolveFailedFmt, absRoot, err)
	}
	if err := validateCodexTrustedProjectRoot(canonicalRoot); err != nil {
		return "", err
	}
	return canonicalRoot, nil
}

func validateCodexTrustedProjectRoot(root string) error {
	// fmt %q (used to encode the `[projects.<root>]` TOML key) emits Go escapes
	// for control characters (e.g. \x00, \a, \v, \x1b, \x85) and for invalid
	// UTF-8 bytes (e.g. \xff) that are NOT valid TOML basic-string escapes. A
	// repo root containing such a byte would yield a .codex/config.toml that
	// Codex rejects in its entirety (silent loss of model, approval, and MCP
	// settings, not just the trust block). Fail loud instead.
	//
	// Check invalid UTF-8 first: on Unix, paths are arbitrary byte sequences, and
	// strings.IndexFunc decodes invalid bytes as utf8.RuneError (which is not a
	// control rune), so the control-char scan alone would miss them.
	if !utf8.ValidString(root) {
		return fmt.Errorf(messages.SyncCodexTrustRootInvalidUTF8Fmt, root)
	}
	if idx := strings.IndexFunc(root, unicode.IsControl); idx >= 0 {
		bad, _ := utf8.DecodeRuneInString(root[idx:])
		return fmt.Errorf(messages.SyncCodexTrustRootControlCharFmt, root, bad)
	}
	return nil
}

func appendCodexTrustedProject(builder *strings.Builder, repoRoot string, agentSpecific map[string]any) error {
	definesProject, err := codexAgentSpecificDefinesProject(agentSpecific, repoRoot)
	if err != nil {
		return err
	}
	if definesProject {
		return nil
	}
	appendCodexSectionBreak(builder)
	fmt.Fprintf(builder, "[projects.%q]\n", repoRoot)
	builder.WriteString("trust_level = \"trusted\"\n")
	return nil
}

func appendCodexSectionBreak(builder *strings.Builder) {
	content := builder.String()
	if content == "" || strings.HasSuffix(content, "\n\n") {
		return
	}
	if strings.HasSuffix(content, "\n") {
		builder.WriteString("\n")
		return
	}
	builder.WriteString("\n\n")
}

func appendCodexChimeBlock(builder *strings.Builder) {
	builder.WriteString(codexChimeBeginMarker)
	builder.WriteByte('\n')
	builder.WriteString("[[hooks.Stop]]\n")
	builder.WriteString("[[hooks.Stop.hooks]]\n")
	builder.WriteString("type = \"command\"\n")
	fmt.Fprintf(builder, "command = %q\n", agentLayerCodexChimeCommand)
	fmt.Fprintf(builder, "timeout = %d\n", agentLayerChimeTimeout)
	builder.WriteString(codexChimeEndMarker)
	builder.WriteByte('\n')
}

func codexAgentSpecificDefinesProject(agentSpecific map[string]any, repoRoot string) (bool, error) {
	projects, ok := agentSpecific[codexProjectsKey]
	if !ok {
		return false, nil
	}
	projectsMap, ok := projects.(map[string]any)
	if !ok {
		return false, errors.New(messages.SyncCodexAgentSpecificProjectsTableConflict)
	}
	for projectPath, entry := range projectsMap {
		if _, ok := entry.(map[string]any); !ok {
			return false, fmt.Errorf(messages.SyncCodexAgentSpecificProjectEntryTableFmt, projectPath)
		}
	}
	_, ok = projectsMap[repoRoot]
	return ok, nil
}

func writeCodexHTTPServer(builder *strings.Builder, server projection.ResolvedMCPServer, env map[string]string) error {
	if len(server.Headers) > 0 {
		headerSpec, err := splitCodexHeaders(server.Headers)
		if err != nil {
			return fmt.Errorf(messages.SyncMCPServerErrorFmt, server.ID, err)
		}
		if headerSpec.BearerTokenEnvVar != "" {
			fmt.Fprintf(builder, "bearer_token_env_var = %q\n", headerSpec.BearerTokenEnvVar)
		}
		if len(headerSpec.EnvHeaders) > 0 {
			fmt.Fprintf(builder, "env_http_headers = %s\n", tomlInlineTable(headerSpec.EnvHeaders))
		}
		if len(headerSpec.HTTPHeaders) > 0 {
			fmt.Fprintf(builder, "http_headers = %s\n", tomlInlineTable(headerSpec.HTTPHeaders))
		}
	}
	// Resolve actual values in the URL (Codex doesn't support ${VAR} placeholders in URLs).
	resolvedURL, err := config.SubstituteEnvVars(server.URL, env)
	if err != nil {
		return fmt.Errorf(messages.MCPServerURLFmt, server.ID, err)
	}
	fmt.Fprintf(builder, "url = %q\n", resolvedURL)
	return nil
}

func writeCodexStdioServer(builder *strings.Builder, server projection.ResolvedMCPServer, env map[string]string) error {
	// Resolve actual values in command (Codex doesn't support ${VAR} placeholders).
	resolvedCommand, err := config.SubstituteEnvVars(server.Command, env)
	if err != nil {
		return fmt.Errorf(messages.MCPServerCommandFmt, server.ID, err)
	}
	fmt.Fprintf(builder, "command = %q\n", resolvedCommand)

	if len(server.Args) > 0 {
		resolvedArgs := make([]string, 0, len(server.Args))
		for _, arg := range server.Args {
			resolvedArg, err := config.SubstituteEnvVars(arg, env)
			if err != nil {
				return fmt.Errorf(messages.SyncMCPServerArgFailedFmt, server.ID, err)
			}
			resolvedArgs = append(resolvedArgs, resolvedArg)
		}
		fmt.Fprintf(builder, "args = %s\n", tomlStringArray(resolvedArgs))
	}

	if len(server.Env) > 0 {
		// Resolve actual values in env vars (Codex doesn't support ${VAR} placeholders).
		resolvedEnv := make(map[string]string, len(server.Env))
		for key, value := range server.Env {
			resolvedValue, err := config.SubstituteEnvVars(value, env)
			if err != nil {
				return fmt.Errorf(messages.MCPServerEnvFmt, server.ID, key, err)
			}
			resolvedEnv[key] = resolvedValue
		}
		fmt.Fprintf(builder, "env = %s\n", tomlInlineTable(resolvedEnv))
	}

	if server.ID == projection.BuiltInDispatchServerID {
		// Dispatched clients need the coordinator's Codex home and proxy.
		dispatchEnv := append(projection.BuiltInDispatchEnvVars(),
			"CODEX_HOME", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
			"http_proxy", "https_proxy", "no_proxy")
		fmt.Fprintf(builder, "env_vars = %s\n", tomlStringArray(dispatchEnv))
	}

	// Codex is the only supported client with a documented per-server execution
	// timeout, so the built-in Agent Dispatch server projects its hard bound
	// natively. Every other client relies on the server-side guard alone.
	if server.ToolTimeoutSeconds > 0 {
		fmt.Fprintf(builder, "tool_timeout_sec = %d\n", server.ToolTimeoutSeconds)
	}

	return nil
}

type codexHeaderSpec struct {
	BearerTokenEnvVar string
	EnvHeaders        map[string]string
	HTTPHeaders       map[string]string
}

// splitCodexHeaders classifies headers into Codex-supported groups.
// headers are raw header values with ${VAR} placeholders preserved.
func splitCodexHeaders(headers map[string]string) (codexHeaderSpec, error) {
	spec := codexHeaderSpec{
		EnvHeaders:  make(map[string]string),
		HTTPHeaders: make(map[string]string),
	}
	for key, value := range headers {
		if strings.EqualFold(key, "Authorization") {
			if envVar, ok := envref.BearerPlaceholder(value); ok {
				spec.BearerTokenEnvVar = envVar
				continue
			}
			if envVar, ok := envref.ExactPlaceholder(value); ok {
				spec.EnvHeaders[key] = envVar
				continue
			}
			if len(envref.Names(value)) == 0 {
				spec.HTTPHeaders[key] = value
				continue
			}
			return codexHeaderSpec{}, fmt.Errorf(messages.SyncCodexAuthorizationPlaceholderUnsupportedFmt)
		}

		if envVar, ok := envref.ExactPlaceholder(value); ok {
			spec.EnvHeaders[key] = envVar
			continue
		}
		if len(envref.Names(value)) == 0 {
			spec.HTTPHeaders[key] = value
			continue
		}
		return codexHeaderSpec{}, fmt.Errorf(messages.SyncCodexHeaderPlaceholderUnsupportedFmt, key)
	}
	if len(spec.EnvHeaders) == 0 {
		spec.EnvHeaders = nil
	}
	if len(spec.HTTPHeaders) == 0 {
		spec.HTTPHeaders = nil
	}
	return spec, nil
}

func tomlStringArray(values []string) string {
	escaped := make([]string, 0, len(values))
	for _, value := range values {
		escaped = append(escaped, fmt.Sprintf("%q", value))
	}
	return "[" + strings.Join(escaped, ", ") + "]"
}

func tomlInlineTable(values map[string]string) string {
	if len(values) == 0 {
		return "{}"
	}
	keys := slices.Sorted(maps.Keys(values))
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%q = %q", key, values[key]))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func buildCodexRules(project *config.ProjectConfig) string {
	var builder strings.Builder
	builder.WriteString("# GENERATED FILE\n")
	builder.WriteString("# Source: .agent-layer/commands.allow\n")
	builder.WriteString("# Regenerate: al sync\n")
	builder.WriteString("\n")

	approvals := projection.BuildApprovals(project.Config, project.CommandsAllow)
	if !approvals.AllowCommands {
		return builder.String()
	}

	for _, cmd := range approvals.Commands {
		fields := strings.Fields(cmd)
		if len(fields) == 0 {
			continue
		}
		parts := make([]string, 0, len(fields))
		for _, field := range fields {
			parts = append(parts, fmt.Sprintf("%q", field))
		}
		fmt.Fprintf(&builder,
			"prefix_rule(pattern=[%s], decision=\"allow\", justification=\"agent-layer allowlist\")\n",
			strings.Join(parts, ", "),
		)
	}

	return builder.String()
}

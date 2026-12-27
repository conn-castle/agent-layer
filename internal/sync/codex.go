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
	"github.com/conn-castle/agent-layer/internal/linkedworktree"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/providertrust"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

const codexHeader = `# ` + projection.GeneratedFileMarker + ` — MAY CONTAIN SECRETS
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
	_, err := PolicyForEnv(nil).writeCodexConfigAtTarget(sys, root, root, root, project, project.PlaceholderEnv(), includeCLISettings)
	return err
}

func shouldWriteMainCodexHome(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig, vscodeEnabled bool) bool {
	cfg := project.Config.Agents.Codex
	if !linkedworktree.IsLinked(configRoot, workspaceRoot) || !config.CodexLocalConfigDirEnabled(cfg) {
		return false
	}
	_, err := sys.Stat(filepath.Join(configRoot, ".codex"))
	return err == nil || vscodeEnabled || providertrust.CodexHomeTargetsMain(configRoot, workspaceRoot, os.Environ(), project.Env, cfg)
}

// writeCodexConfigForWorkspace writes the disposable project layer under
// workspaceRoot and, in linked Git worktrees with local_config_dir enabled,
// also patches main's shared CODEX_HOME config when main's home is effective
// (for Codex CLI or VS Code) or main's .codex already exists. Whenever it
// refreshes main's shared home for the Codex CLI it also refreshes main's
// approval rules: native Codex loads rules from its home as well as from
// trusted project layers, so a command removed from commands.allow would
// otherwise stay approved through main's stale default.rules. When Codex CLI
// is disabled, sync.go owns generated-rules cleanup in both roots.
func (p Policy) writeCodexConfigForWorkspace(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig, codexEnabled, writeMain bool) (*warnings.Warning, error) {
	warning, err := p.writeCodexConfigAtTarget(sys, workspaceRoot, configRoot, workspaceRoot, project, project.PlaceholderEnv(), codexEnabled)
	if err != nil || !writeMain {
		return warning, err
	}
	warning, err = p.writeCodexConfigAtTarget(sys, configRoot, configRoot, workspaceRoot, project, project.ConfigPlaceholderEnv(), codexEnabled)
	if err != nil {
		return nil, err
	}
	if !codexEnabled {
		return warning, nil
	}
	return warning, writeCodexRules(sys, configRoot, project)
}

func (p Policy) writeCodexConfigAtTarget(
	sys System,
	targetRoot string,
	configRoot string,
	workspaceRoot string,
	project *config.ProjectConfig,
	placeholderEnv map[string]string,
	includeCLISettings bool,
) (*warnings.Warning, error) {
	managed, err := p.buildCodexManagedConfigAtTarget(sys, targetRoot, configRoot, workspaceRoot, project, placeholderEnv, includeCLISettings)
	if err != nil {
		return nil, err
	}

	if err := ensureCodexDir(sys, targetRoot, filepath.Join(targetRoot, ".codex"), 0o700); err != nil {
		return nil, err
	}

	path, err := checkedCodexConfigPath(sys, targetRoot)
	if err != nil {
		return nil, err
	}
	existing, err := readExistingCodexConfig(sys, path)
	if err != nil {
		return nil, err
	}
	content, warning, err := mergeCodexConfig(path, existing, managed)
	if err != nil {
		return nil, err
	}
	if err := sys.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
		return nil, fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}

	return warning, nil
}

// codexHerdRTitleDisabledWarning reads the just-synced project-local config,
// so both an explicit Agent Layer opt-out and a native Codex opt-out use the
// same warning pipeline and launch rendering. It never reads CODEX_HOME.
func codexHerdRTitleDisabledWarning(sys System, root string) (*warnings.Warning, error) {
	path, err := checkedCodexConfigPath(sys, root)
	if err != nil {
		return nil, err
	}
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

const codexRulesGeneratedPrefix = "# " + projection.GeneratedFileMarker + "\n# Source: .agent-layer/commands.allow\n"

// writeCodexRules generates .codex/rules/default.rules.
func writeCodexRules(sys System, root string, project *config.ProjectConfig) error {
	content := buildCodexRules(project)
	codexDir := filepath.Join(root, ".codex")
	if err := ensureCodexDir(sys, root, codexDir, 0o700); err != nil {
		return err
	}
	if err := ensureCodexDir(sys, root, filepath.Join(codexDir, "rules"), 0o755); err != nil {
		return err
	}
	path := filepath.Join(root, projection.CodexRulesPath)
	if err := sys.WriteFileAtomic(path, []byte(content), 0o644); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

// Check required destinations before sync changes any output. Use Lstat to
// distinguish missing entries from dangling links.
func preflightCodexOutputs(sys System, root string, rules bool) error {
	home := filepath.Join(root, ".codex")
	dirs := []string{home}
	if rules {
		dirs = append(dirs, filepath.Join(home, "rules"))
	}
	for _, dir := range dirs {
		if _, err := sys.Lstat(dir); os.IsNotExist(err) {
			break
		} else if err != nil {
			return fmt.Errorf(messages.InstallFailedStatFmt, dir, err)
		}
		if err := checkCodexDir(sys, root, dir); err != nil {
			return err
		}
	}
	_, err := checkedCodexConfigPath(sys, root)
	return err
}

// A merge reads through a file link before atomically replacing it. Validate
// the target but keep the original path for publication.
func checkedCodexConfigPath(sys System, root string) (string, error) {
	path := filepath.Join(root, projection.CodexConfigPath)
	if _, err := sys.Lstat(path); os.IsNotExist(err) {
		return path, nil
	} else if err != nil {
		return "", fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	return path, requireCodexPathInRoot(root, path)
}

// ensureCodexDir creates dir and refuses one that resolves outside root, so a
// linked .codex or .codex/rules cannot redirect generated output.
func ensureCodexDir(sys System, root, dir string, perm os.FileMode) error {
	if err := sys.MkdirAll(dir, perm); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, dir, err)
	}
	return checkCodexDir(sys, root, dir)
}

// cleanCodexRules removes an Agent Layer-generated .codex/rules/default.rules
// file, following in-root directory symlinks without deleting outside root,
// failing on broken/unreadable symlinks, or removing file symlinks or
// user-authored rules.
func cleanCodexRules(sys System, root string) error {
	codexDir := filepath.Join(root, ".codex")
	rulesDir := filepath.Join(codexDir, "rules")
	for _, dir := range []string{codexDir, rulesDir} {
		info, err := sys.Lstat(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf(messages.InstallFailedStatFmt, dir, err)
		}
		if info.Mode()&os.ModeSymlink != 0 && checkCodexDir(sys, root, dir) == nil {
			continue
		}
		if !info.IsDir() {
			return nil
		}
	}
	path := filepath.Join(root, projection.CodexRulesPath)
	info, err := sys.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	data, err := sys.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf(messages.SyncReadFailedFmt, path, err)
	}
	if !strings.HasPrefix(string(data), codexRulesGeneratedPrefix) {
		return nil
	}
	if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(messages.SyncRemoveFailedFmt, path, err)
	}
	return nil
}

// checkCodexDir requires an existing directory inside the intended checkout.
func checkCodexDir(sys System, root, dir string) error {
	info, err := sys.Stat(dir)
	if err != nil {
		return fmt.Errorf(messages.InstallFailedStatFmt, dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a Codex directory at %s", dir)
	}
	return requireCodexPathInRoot(root, dir)
}

func requireCodexPathInRoot(root, path string) error {
	realRoot, err := resolveCodexPath(root)
	if err != nil {
		return err
	}
	resolved, err := resolveCodexPath(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(realRoot, resolved)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("refusing Codex path %s: it resolves outside checkout %s. Move the link aside and rerun al sync", path, root)
	}
	return nil
}

func resolveCodexPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("locate Codex path %s: %w", path, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve Codex path %s: %w", path, err)
	}
	return resolved, nil
}

func buildCodexManagedConfigWithSystem(sys System, root string, project *config.ProjectConfig, includeCLISettings bool) (codexManagedConfig, error) {
	return PolicyForEnv(nil).buildCodexManagedConfigAtTarget(sys, root, root, root, project, project.PlaceholderEnv(), includeCLISettings)
}

func (p Policy) buildCodexManagedConfigAtTarget(
	sys System,
	targetRoot string,
	configRoot string,
	workspaceRoot string,
	project *config.ProjectConfig,
	placeholderEnv map[string]string,
	includeCLISettings bool,
) (codexManagedConfig, error) {
	trustedRoot, err := codexTrustedProjectRoot(targetRoot)
	if err != nil {
		return codexManagedConfig{}, err
	}
	sharedTarget := filepath.Clean(targetRoot) == filepath.Clean(configRoot)
	var worktreeTrustRoot string
	if sharedTarget && filepath.Clean(workspaceRoot) != filepath.Clean(configRoot) {
		worktreeTrustRoot, err = codexTrustedProjectRoot(workspaceRoot)
		if err != nil {
			return codexManagedConfig{}, err
		}
	}

	chimeEnabled := config.NotificationsChimeEnabled(project.Config)
	if err := ensureNoLegacyAgentSpecificChime(
		"agents.codex.agent_specific.hooks",
		project.Config.Agents.Codex.AgentSpecific[hooksKey],
		agentLayerCodexChimeCommand,
	); err != nil {
		return codexManagedConfig{}, err
	}

	agentSpecific, _, err := codexAgentSpecificForOutput(sys, configRoot, &project.Config, includeCLISettings)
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
	}
	// Codex web search runs on the provider server, outside the benchmark egress proxy.
	if p.DisableCodexWebSearch {
		delete(agentSpecific, config.CodexWebSearchKey)
		builder.WriteString("web_search = \"disabled\"\n")
	} else if project.Config.Approvals.Mode == config.ApprovalModeYOLO && !config.HasProviderPassthroughKey(agentSpecific, config.CodexWebSearchKey) {
		builder.WriteString("web_search = \"live\"\n")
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
	if err := appendCodexTrustedProject(&builder, trustedRoot, agentSpecific, false); err != nil {
		return codexManagedConfig{}, err
	}
	if worktreeTrustRoot != "" && worktreeTrustRoot != trustedRoot {
		if err := appendCodexTrustedProject(&builder, worktreeTrustRoot, agentSpecific, true); err != nil {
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
	// rooted in either checkout. The MCP builders below take the target root and
	// configRoot as their two provenance roots, which yields main only for the
	// shared home and worktree plus main for the worktree layer. The HerdR hook
	// pairs configRoot with hookDevRoot for the same result.
	hookDevRoot := configRoot
	if !sharedTarget {
		hookDevRoot = workspaceRoot
	}
	if herdREnabled {
		var command string
		var err error
		if sharedTarget {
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

	launcherOpts := p.dispatchLauncherOptions()
	if sharedTarget && (project.IsLinkedWorktree() || projectroot.HasLiveLinkedWorktrees(configRoot)) {
		launcherOpts.SharedHome = true
	}
	var resolved []projection.ResolvedMCPServer
	if config.HasProviderPassthroughKey(agentSpecific, config.CodexMCPServersKey) {
		builtIn, ok, err := projection.RootedBuiltInDispatchServerForRoots(project.Config, projection.ClientCodex, targetRoot, configRoot, launcherOpts)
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
			configRoot,
			projection.ClientPlaceholderResolver("${%s}"),
			launcherOpts,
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
			var forwarded []string
			if server.ID == projection.BuiltInDispatchServerID {
				forwarded = append(projection.BuiltInDispatchEnvVars(), "CODEX_HOME", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy")
				forwarded = append(forwarded, config.RequiredAPIKeyEnvVars(project.Config)...)
			} else {
				// Codex can forward same-name variables directly. Resolve renamed
				// or interpolated billing keys in the runtime MCP launcher.
				for key, value := range server.Env {
					if value == "${"+key+"}" || len(config.ReferencedAPIKeyEnvVars(value)) == 0 {
						continue
					}
					refs := config.RequiredEnvVarsForMCPServer(config.MCPServer{Command: server.Command, Args: server.Args, Env: server.Env})
					forwarded = append(projection.BuiltInDispatchEnvVars(), refs...)
					slices.Sort(forwarded)
					forwarded = slices.Compact(forwarded)
					wrapped, err := projection.RootedMCPExecServer(projection.ClientCodex, server.ID, targetRoot, configRoot, launcherOpts)
					if err != nil {
						return codexManagedConfig{}, fmt.Errorf(messages.SyncMCPServerErrorFmt, server.ID, err)
					}
					server = wrapped
					break
				}
			}
			if err := writeCodexStdioServer(&builder, server, placeholderEnv, forwarded); err != nil {
				return codexManagedConfig{}, err
			}
		default:
			return codexManagedConfig{}, fmt.Errorf(messages.MCPServerUnsupportedTransportFmt, server.ID, server.Transport)
		}
	}

	return codexManagedConfig{
		Content:            builder.String(),
		TrustedRoot:        trustedRoot,
		WorktreeTrustRoot:  worktreeTrustRoot,
		PruneWorktreeTrust: sharedTarget,
		ProjectRoot:        configRoot,
		WorkspaceRoot:      hookDevRoot,
		AgentSpecific:      agentSpecific,
		ChimeEnabled:       chimeEnabled,
		HerdREnabled:       herdREnabled,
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
	// Go quoting (used to encode the `[projects.<root>]` TOML key) emits Go escapes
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

func appendCodexTrustedProject(builder *strings.Builder, repoRoot string, agentSpecific map[string]any, trackedWorktreeTrust bool) error {
	definesProject, err := codexAgentSpecificDefinesProject(agentSpecific, repoRoot)
	if err != nil {
		return err
	}
	if definesProject {
		return nil
	}
	appendCodexSectionBreak(builder)
	block := renderProjectBlock(repoRoot, map[string]any{providertrust.CodexTrustLevelKey: providertrust.CodexTrustLevelTrusted}, trackedWorktreeTrust)
	builder.WriteString(strings.Join(block, "\n") + "\n")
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
	if keys := config.ReferencedAPIKeyEnvVars(server.URL); len(keys) > 0 {
		return fmt.Errorf("mcp server %s: url references %s, which cannot be resolved at runtime in Codex config; refuse to write agent API keys to generated files", server.ID, strings.Join(keys, ", "))
	}
	// Resolve actual values in the URL (Codex doesn't support ${VAR} placeholders in URLs).
	resolvedURL, err := config.SubstituteEnvVars(server.URL, env)
	if err != nil {
		return fmt.Errorf(messages.MCPServerURLFmt, server.ID, err)
	}
	fmt.Fprintf(builder, "url = %q\n", resolvedURL)
	return nil
}

func writeCodexStdioServer(builder *strings.Builder, server projection.ResolvedMCPServer, env map[string]string, forwarded []string) error {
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
		// Resolve actual values in env vars (Codex doesn't support ${VAR} placeholders),
		// keeping exact same-name AL_*_API_KEY references in env_vars for runtime lookup.
		resolvedEnv := make(map[string]string, len(server.Env))
		for _, key := range slices.Sorted(maps.Keys(server.Env)) {
			value := server.Env[key]
			if config.IsAgentAPIKeyEnvVar(key) && value == "${"+key+"}" {
				forwarded = append(forwarded, key)
				continue
			}
			resolvedValue, err := config.SubstituteEnvVars(value, env)
			if err != nil {
				return fmt.Errorf(messages.MCPServerEnvFmt, server.ID, key, err)
			}
			resolvedEnv[key] = resolvedValue
		}
		if len(resolvedEnv) > 0 {
			fmt.Fprintf(builder, "env = %s\n", tomlInlineTable(resolvedEnv))
		}
	}

	if len(forwarded) > 0 {
		fmt.Fprintf(builder, "env_vars = %s\n", tomlStringArray(forwarded))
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
	builder.WriteString(codexRulesGeneratedPrefix)
	builder.WriteString("# Regenerate: al sync\n\n")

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

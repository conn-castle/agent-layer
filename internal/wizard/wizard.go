package wizard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aymanbagabas/go-udiff"
	"github.com/fatih/color"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envfile"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/skilltree"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// ErrBack indicates that the user pressed Esc to return from a wizard form.
var ErrBack = errors.New("wizard back requested")

var (
	errWizardBack      = ErrBack
	errWizardCancelled = errors.New("wizard cancelled")
)

// runner carries the wizard's injected dependencies.
type runner struct {
	sys               install.System
	syncDir           func(dir string) error
	loadProjectConfig func(root string) (*config.ProjectConfig, error)
	loadConfigLenient func(path string) (*config.Config, error)
	discoverModels    func(agent string, req agentoptions.DiscoveryRequest) ([]string, error)
}

func newRunner() *runner {
	return &runner{
		sys:               install.RealSystem{},
		syncDir:           fsutil.SyncDir,
		loadProjectConfig: loadWizardProjectConfig,
		loadConfigLenient: config.LoadConfigLenient,
		discoverModels:    agentoptions.DiscoverModels,
	}
}

// RunWithWriter starts the interactive wizard and writes user-facing output to out.
// pinVersion is written to .agent-layer/al.version when install is needed.
func RunWithWriter(ctx context.Context, root string, ui UI, runSync SyncFunc, pinVersion string, out io.Writer) error {
	return newRunner().runWithWriter(ctx, root, ui, runSync, pinVersion, out, false)
}

// RunAfterFreshInitWithWriter runs the wizard immediately after `al init`
// created the bare operational layout, using fresh agent and statusline defaults.
func RunAfterFreshInitWithWriter(ctx context.Context, root string, ui UI, runSync SyncFunc, pinVersion string, out io.Writer) error {
	return newRunner().runWithWriter(ctx, root, ui, runSync, pinVersion, out, true)
}

func (r *runner) runWithWriter(ctx context.Context, root string, ui UI, runSync SyncFunc, pinVersion string, out io.Writer, freshInitDefaults bool) (err error) {
	if err := install.CheckWizardSource(root, r.sys); err != nil {
		return err
	}
	if out == nil {
		out = os.Stdout
	}
	var script Script
	if ui != nil {
		script = ui.Script()
	}
	if script != nil {
		script.SetOutput(out)
		// Declined install and other successful early exits must also reject
		// answers for prompts that were never consumed.
		defer func() {
			if err == nil {
				err = script.AssertComplete()
			}
		}()
	}
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	envPath := filepath.Join(root, ".agent-layer", ".env")

	proceed, freshInstall, err := r.ensureWizardConfig(ctx, root, configPath, ui, pinVersion, out)
	if err != nil {
		if errors.Is(err, errWizardBack) || errors.Is(err, errWizardCancelled) {
			_, _ = fmt.Fprintln(out, messages.WizardExitWithoutChanges)
			return nil
		}
		return err
	}
	if !proceed {
		return nil
	}

	var cfg *config.ProjectConfig
	if freshInstall && script != nil {
		// Use the exact install defaults without creating a scaffold.
		var defaults *config.Config
		defaults, err = config.LoadTemplateConfig()
		if err == nil {
			cfg = &config.ProjectConfig{Config: *defaults, Root: root}
		}
	} else {
		cfg, err = r.loadProjectConfig(root)
	}
	if err != nil {
		if !errors.Is(err, config.ErrConfigValidation) {
			// Non-validation failure (env, instructions, skills, etc.) —
			// lenient config fallback would not help; propagate the real error.
			return fmt.Errorf(messages.WizardLoadConfigFailedFmt, err)
		}
		if errors.Is(err, config.ErrConfigNeedsUpgrade) {
			// The config contains a legacy key that only `al upgrade` can
			// migrate. The wizard's config patch preserves unknown sections
			// verbatim, so proceeding would dead-end at sync. Redirect instead
			// of promising a fix the wizard cannot deliver.
			_, _ = fmt.Fprintf(out, messages.WizardConfigNeedsUpgradeFmt+"\n", err)
			return nil
		}
		// Config has validation errors (e.g., missing required fields from a
		// newer version). Fall back to lenient loading so the wizard can still
		// run and help the user fix the config.
		lenientCfg, lenientErr := r.loadConfigLenient(configPath)
		if lenientErr != nil {
			// TOML syntax error or file unreadable — can't recover.
			return fmt.Errorf(messages.WizardLoadConfigFailedFmt, lenientErr)
		}
		_, _ = fmt.Fprintf(out, messages.ConfigLenientLoadInfoFmt+"\n", "the wizard", err)
		env, envErr := config.LoadEnv(envPath)
		if envErr != nil {
			return fmt.Errorf(messages.WizardLoadConfigFailedFmt, envErr)
		}
		cfg = &config.ProjectConfig{Config: *lenientCfg, Root: root, Env: config.WithBuiltInEnv(env, root)}
	}

	choices, err := initializeChoices(cfg)
	if err != nil {
		return err
	}

	if freshInstall || freshInitDefaults {
		applyFreshSetupDefaults(choices)
	}

	err = r.runPrompts(ctx, cfg, ui, choices, out)
	if err == nil {
		err = r.confirmAndApply(ctx, root, configPath, envPath, ui, choices, runSync, out, freshInstall, pinVersion)
	}
	if errors.Is(err, errWizardCancelled) || errors.Is(err, errWizardBack) {
		if !freshInstall {
			_, _ = fmt.Fprintln(out, messages.WizardExitWithoutChanges)
		}
		return nil
	}
	return err
}

func applyFreshSetupDefaults(choices *Choices) {
	choices.EnabledAgents[AgentAntigravity] = true
	choices.Statusline = true
}

func (r *runner) ensureWizardConfig(ctx context.Context, root, configPath string, ui UI, pinVersion string, out io.Writer) (bool, bool, error) {
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		agentLayerPath := filepath.Join(root, ".agent-layer")
		if info, agentLayerErr := os.Stat(agentLayerPath); agentLayerErr == nil {
			if !info.IsDir() {
				return false, false, fmt.Errorf(messages.RootPathNotDirFmt, agentLayerPath)
			}
			return false, false, fmt.Errorf(messages.WizardPartialInstallUpgradeRequired)
		} else if !os.IsNotExist(agentLayerErr) {
			return false, false, agentLayerErr
		}

		confirm := true
		if err := ui.Confirm(messages.WizardInstallPrompt, &confirm); err != nil {
			return false, false, err
		}
		if !confirm {
			_, _ = fmt.Fprintln(out, messages.WizardExitWithoutChanges)
			return false, false, nil
		}

		if ui.Script() == nil {
			if err := r.installWizardConfig(ctx, root, pinVersion, out); err != nil {
				return false, false, err
			}
		}
		return true, true, nil
	} else if err != nil {
		return false, false, err
	}

	return true, false, nil
}

func (r *runner) installWizardConfig(ctx context.Context, root, pinVersion string, out io.Writer) error {
	if err := install.Run(root, install.Options{Context: ctx, PinVersion: pinVersion, System: r.sys}); err != nil {
		return fmt.Errorf(messages.WizardInstallFailedFmt, err)
	}
	_, _ = fmt.Fprintln(out, messages.WizardInstallComplete)
	return nil
}

func initializeChoices(cfg *config.ProjectConfig) (*Choices, error) {
	choices := NewChoices()

	defaultServers, err := loadDefaultMCPServers()
	if err != nil {
		return nil, fmt.Errorf(messages.WizardLoadDefaultMCPServersFailedFmt, err)
	}
	choices.DefaultMCPServers = defaultServers

	cliSkills, err := templates.LoadCLISkillCatalog()
	if err != nil {
		return nil, err
	}
	choices.CLISkillsCatalog = cliSkills
	choices.UserConfigEnabled = config.UserConfigEnabled(cfg.Config)
	for _, entry := range cliSkills {
		choices.EnabledCLISkills[entry.ID] = catalogSkillIsManagedOnDisk(cfg.Root, entry)
	}
	warningDefaults, err := loadWarningDefaults()
	if err != nil {
		return nil, fmt.Errorf(messages.WizardLoadWarningDefaultsFailedFmt, err)
	}
	choices.InstructionTokenThreshold = warningDefaults.InstructionTokenThreshold
	choices.MCPServerThreshold = warningDefaults.MCPServerThreshold
	choices.MCPToolsTotalThreshold = warningDefaults.MCPToolsTotalThreshold
	choices.MCPServerToolsThreshold = warningDefaults.MCPServerToolsThreshold
	choices.MCPSchemaTokensTotalThreshold = warningDefaults.MCPSchemaTokensTotalThreshold
	choices.MCPSchemaTokensServerThreshold = warningDefaults.MCPSchemaTokensServerThreshold

	choices.ApprovalMode = cfg.Config.Approvals.Mode
	if choices.ApprovalMode == "" {
		choices.ApprovalMode = config.ApprovalModeAll
	}

	agentConfigs := []agentEnabledConfig{
		{id: AgentAntigravity, enabled: cfg.Config.Agents.Antigravity.Enabled},
		{id: AgentClaude, enabled: cfg.Config.Agents.Claude.Enabled},
		{id: AgentClaudeVSCode, enabled: cfg.Config.Agents.ClaudeVSCode.Enabled},
		{id: AgentCodex, enabled: cfg.Config.Agents.Codex.Enabled},
		{id: AgentVSCode, enabled: cfg.Config.Agents.VSCode.Enabled},
		{id: AgentCopilotCLI, enabled: cfg.Config.Agents.CopilotCLI.Enabled},
		{id: AgentGrok, enabled: cfg.Config.Agents.Grok.Enabled},
		{id: AgentMuse, enabled: cfg.Config.Agents.Muse.Enabled},
	}
	setEnabledAgentsFromConfig(choices.EnabledAgents, agentConfigs)

	for agent := range agentModelPromptTitles {
		choices.AgentModels[agent] = AgentModelChoice{
			Model:     agentoptions.ConfiguredValue(cfg.Config, agent, agentoptions.KindModel),
			Reasoning: agentoptions.ConfiguredValue(cfg.Config, agent, agentoptions.KindReasoningEffort),
		}
	}
	if cfg.Config.Agents.Claude.LocalConfigDir != nil {
		choices.ClaudeLocalConfigDir = *cfg.Config.Agents.Claude.LocalConfigDir
	}
	claudeAgentSpecific := cfg.Config.Agents.Claude.AgentSpecific
	choices.ClaudeDisableIDEReading = readClaudeEnvFalse(claudeAgentSpecific, claudeIDEReadingEnvKey)
	choices.ClaudeDisableConnectors = readClaudeEnvFalse(claudeAgentSpecific, claudeConnectorsEnvKey)
	choices.ClaudeDisableMemory = readClaudeAutoMemoryDisabled(claudeAgentSpecific)
	if cfg.Config.Agents.Claude.DisableQuestionTool != nil {
		choices.ClaudeDisableQuestionTool = *cfg.Config.Agents.Claude.DisableQuestionTool
	} else {
		// Repos predating the typed flag may block the tool via a legacy/manual
		// agent_specific deny or PreToolUse hook (e.g. the pre-0.11 install seed).
		// Detect that so the prompt and summary reflect the effective state; if the
		// user keeps it, the typed flag is written and sync dedups against the
		// lingering legacy entry.
		choices.ClaudeDisableQuestionTool = readClaudeQuestionToolDisabledLegacy(claudeAgentSpecific)
	}
	if cfg.Config.Agents.Codex.LocalConfigDir != nil {
		choices.CodexLocalConfigDir = *cfg.Config.Agents.Codex.LocalConfigDir
	}
	if cfg.Config.Agents.Grok.LocalConfigDir != nil {
		choices.GrokLocalConfigDir = *cfg.Config.Agents.Grok.LocalConfigDir
	}
	if cfg.Config.Agents.Muse.LocalConfigDir != nil {
		choices.MuseLocalConfigDir = *cfg.Config.Agents.Muse.LocalConfigDir
	}
	choices.CodexApps = readCodexFeatureValueOr(cfg.Config.Agents.Codex.AgentSpecific, config.CodexFeatureAppsKey, codexFeatureDefaultApps)
	choices.CodexPlugins = readCodexFeatureValueOr(cfg.Config.Agents.Codex.AgentSpecific, config.PluginsKey, codexFeatureDefaultPlugins)
	choices.CodexDisableBrowser = readCodexBrowserDisabled(cfg.Config.Agents.Codex.AgentSpecific)
	choices.Statusline = cfg.Config.StatuslineEnabled(nil)
	if cfg.Config.Agents.Grok.DisableMemory != nil {
		choices.GrokDisableMemory = *cfg.Config.Agents.Grok.DisableMemory
	}

	for _, srv := range cfg.Config.MCP.Servers {
		if config.IsAgentEnabled(srv.Enabled) {
			choices.EnabledMCPServers[srv.ID] = true
		}
	}

	for _, srv := range customMCPServers(choices.DefaultMCPServers, cfg.Config.MCP.Servers) {
		choices.CustomMCPServers = append(choices.CustomMCPServers, srv.ID)
		choices.CustomMCPServersEnabled[srv.ID] = config.IsAgentEnabled(srv.Enabled)
	}

	choices.WarningsEnabled = cfg.Config.Warnings.InstructionTokenThreshold != nil ||
		cfg.Config.Warnings.MCPServerThreshold != nil ||
		cfg.Config.Warnings.MCPToolsTotalThreshold != nil ||
		cfg.Config.Warnings.MCPServerToolsThreshold != nil ||
		cfg.Config.Warnings.MCPSchemaTokensTotalThreshold != nil ||
		cfg.Config.Warnings.MCPSchemaTokensServerThreshold != nil
	if cfg.Config.Warnings.InstructionTokenThreshold != nil {
		choices.InstructionTokenThreshold = *cfg.Config.Warnings.InstructionTokenThreshold
	}
	if cfg.Config.Warnings.MCPServerThreshold != nil {
		choices.MCPServerThreshold = *cfg.Config.Warnings.MCPServerThreshold
	}
	if cfg.Config.Warnings.MCPToolsTotalThreshold != nil {
		choices.MCPToolsTotalThreshold = *cfg.Config.Warnings.MCPToolsTotalThreshold
	}
	if cfg.Config.Warnings.MCPServerToolsThreshold != nil {
		choices.MCPServerToolsThreshold = *cfg.Config.Warnings.MCPServerToolsThreshold
	}
	if cfg.Config.Warnings.MCPSchemaTokensTotalThreshold != nil {
		choices.MCPSchemaTokensTotalThreshold = *cfg.Config.Warnings.MCPSchemaTokensTotalThreshold
	}
	if cfg.Config.Warnings.MCPSchemaTokensServerThreshold != nil {
		choices.MCPSchemaTokensServerThreshold = *cfg.Config.Warnings.MCPSchemaTokensServerThreshold
	}

	return choices, nil
}

// readCodexFeatureValueOr returns agents.codex.agent_specific.features.<key>,
// or def when it is absent or not a bool. For apps the default is false: the
// wizard disables the upstream Codex apps surface, and absence in config is
// treated as opting in to that default.
func readCodexFeatureValueOr(agentSpecific map[string]any, key string, def bool) bool {
	if value, ok := readCodexFeatureValue(agentSpecific, key); ok {
		return value
	}
	return def
}

func readCodexFeatureValue(agentSpecific map[string]any, key string) (bool, bool) {
	features, ok := agentSpecific["features"].(map[string]any)
	if !ok {
		return false, false
	}
	value, ok := features[key].(bool)
	if !ok {
		return false, false
	}
	return value, true
}

// Agent-specific keys the wizard's Claude disable toggles read and write. They
// live under .claude/settings.json once synced; the wizard stores them as
// agent_specific passthrough in config.toml.
const (
	claudeIDEReadingEnvKey = "CLAUDE_CODE_AUTO_CONNECT_IDE"
	claudeConnectorsEnvKey = "ENABLE_CLAUDEAI_MCP_SERVERS"
)

// readCodexBrowserDisabled reports whether the Codex browser/computer-use
// features are pinned off (features.browser_use == false). Absence is treated
// as "not disabled" so the client keeps its native default.
func readCodexBrowserDisabled(agentSpecific map[string]any) bool {
	enabled, ok := readCodexFeatureValue(agentSpecific, "browser_use")
	return ok && !enabled
}

// readClaudeEnvFalse reports whether agent_specific.env[key] is the string
// "false" (settings.json env values are JSON strings, not booleans).
func readClaudeEnvFalse(agentSpecific map[string]any, key string) bool {
	env, ok := agentSpecific[envKey].(map[string]any)
	if !ok {
		return false
	}
	value, ok := env[key].(string)
	return ok && value == falseValue
}

// readClaudeAutoMemoryDisabled reports whether agent_specific.autoMemoryEnabled
// is the boolean false.
func readClaudeAutoMemoryDisabled(agentSpecific map[string]any) bool {
	enabled, ok := agentSpecific[autoMemoryEnabledKey].(bool)
	return ok && !enabled
}

// readClaudeQuestionToolDisabledLegacy detects the pre-typed-flag form of the
// AskUserQuestion block — a permissions.deny entry or the managed blocking
// handler in agent_specific — so the wizard defaults to disabled for repos
// that blocked the tool before disable_question_tool existed. Only used when the typed
// flag is unset. agent_specific arrays decode as []any (go-toml/v2).
func readClaudeQuestionToolDisabledLegacy(agentSpecific map[string]any) bool {
	const askUserQuestionTool = "AskUserQuestion"
	const blockingCommand = "echo 'BLOCKED: The AskUserQuestion tool is banned.' >&2; exit 2"
	if permissions, ok := agentSpecific["permissions"].(map[string]any); ok {
		if deny, ok := permissions["deny"].([]any); ok {
			for _, v := range deny {
				if s, ok := v.(string); ok && s == askUserQuestionTool {
					return true
				}
			}
		}
	}
	if hooks, ok := agentSpecific["hooks"].(map[string]any); ok {
		if entries, ok := hooks["PreToolUse"].([]any); ok {
			for _, entry := range entries {
				m, ok := entry.(map[string]any)
				if !ok || m["matcher"] != askUserQuestionTool {
					continue
				}
				handlers, _ := m["hooks"].([]any)
				for _, value := range handlers {
					// Match the supported managed handler exactly, as sync does.
					// Extra metadata (e.g. async) can change blocking behavior.
					if handler, ok := value.(map[string]any); ok && len(handler) == 2 &&
						handler["type"] == "command" && handler["command"] == blockingCommand {
						return true
					}
				}
			}
		}
	}
	return false
}

type wizardFlowStep int

const (
	wizardFlowStepApproval wizardFlowStep = iota
	wizardFlowStepAgents
	wizardFlowStepModels
	wizardFlowStepStatusline
	wizardFlowStepUserConfig
	wizardFlowStepCLISkills
	wizardFlowStepMCPDefaults
	wizardFlowStepCustomMCP
	wizardFlowStepSecrets
	wizardFlowStepWarnings
)

// runPrompts drives the step-by-step prompt loop.
func (r *runner) runPrompts(ctx context.Context, project *config.ProjectConfig, ui UI, choices *Choices, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	// Claude returns its catalog or times out before its credential-safe
	// shutdown, which is joined here, before sync or exit.
	var cleanup agentoptions.DiscoveryCleanup
	defer func() {
		cancel()
		for _, lookup := range choices.modelLookups {
			<-lookup.done
		}
		closed := make(chan error, 1)
		go func() { closed <- cleanup.Close() }()
		var err error
		select {
		case err = <-closed:
		case <-time.After(time.Second):
			_, _ = fmt.Fprint(out, messages.WizardClaudeShutdownWait)
			err = <-closed
		}
		if err != nil {
			_, _ = fmt.Fprintf(out, messages.WizardWarningFmt, err)
		}
	}()

	// The custom-MCP step has nothing to ask when config.toml has no non-catalog
	// servers. CustomMCPServers is set before the flow and never mutated by it, so
	// skip the step in both directions to avoid trapping back-navigation on a
	// no-op screen (the same pattern as the skippable secrets step).
	skipCustomMCPStep := len(choices.CustomMCPServers) == 0
	step := wizardFlowStepApproval
	for {
		snapshot := choices.snapshotAnswers()
		var err error

		switch step {
		case wizardFlowStepApproval:
			err = promptApprovalMode(ui, choices)
		case wizardFlowStepAgents:
			err = promptEnabledAgents(ui, choices)
		case wizardFlowStepModels:
			if ui.Script() == nil && !alenv.NoNetwork() && strings.TrimSpace(project.Env[alenv.EnvNoNetwork]) == "" {
				r.prefetchModels(ctx, project, choices, &cleanup, out)
			}
			err = promptModels(ui, choices)
		case wizardFlowStepStatusline:
			err = ui.Confirm(messages.WizardStatuslinePrompt, &choices.Statusline)
			choices.StatuslineTouched = err == nil
		case wizardFlowStepUserConfig:
			if ui.Script() == nil {
				err = ui.Confirm(messages.WizardUserConfigPrompt, &choices.UserConfigEnabled)
				choices.UserConfigChanged = choices.UserConfigEnabled != config.UserConfigEnabled(project.Config)
			}
		case wizardFlowStepCLISkills:
			err = promptCLISkills(ctx, project, ui, choices)
		case wizardFlowStepMCPDefaults:
			err = promptDefaultMCPServers(ui, choices)
		case wizardFlowStepCustomMCP:
			err = promptCustomMCPServers(ui, choices)
		case wizardFlowStepSecrets:
			err = promptSecrets(project.Root, ui, choices)
		case wizardFlowStepWarnings:
			err = promptWarnings(ui, choices)
		default:
			return nil
		}

		if err == nil {
			if step == wizardFlowStepWarnings {
				return nil
			}
			step++
			if skipCustomMCPStep && step == wizardFlowStepCustomMCP {
				step++
			}
			if step == wizardFlowStepSecrets && !secretsStepHasPrompts(choices) {
				step++
			}
			continue
		}

		if !errors.Is(err, errWizardBack) {
			return err
		}

		choices.wizardAnswers = snapshot

		if step == wizardFlowStepApproval {
			exit, confirmErr := confirmWizardExitOnFirstStepEscape(ui)
			if confirmErr != nil {
				return confirmErr
			}
			if exit {
				return errWizardCancelled
			}
			continue
		}

		step--
		if step == wizardFlowStepSecrets && !secretsStepHasPrompts(choices) {
			step--
		}
		if skipCustomMCPStep && step == wizardFlowStepCustomMCP {
			step--
		}
	}
}

// Skip an empty secrets step in both directions so Esc reaches the previous prompt.
func secretsStepHasPrompts(choices *Choices) bool {
	for _, server := range choices.DefaultMCPServers {
		if choices.EnabledMCPServers[server.ID] && slices.ContainsFunc(server.RequiredEnv, choices.needsSecret) {
			return true
		}
	}
	return false
}

const cliSkillsStatusHeading = "\n\nCurrent status:"

// promptCLISkills presents the skills catalog multiselect. Each row label
// is the catalog entry's user-facing Name, while EnabledCLISkills keys use the
// catalog id. The mapping between names and ids is rebuilt from the catalog so
// renaming a label in the TOML does not corrupt the selection.
func promptCLISkills(ctx context.Context, project *config.ProjectConfig, ui UI, choices *Choices) error {
	userSkills, err := effectiveUserSkills(ctx, project, choices.UserConfigEnabled)
	if err != nil && ui.Script() == nil && ctx.Err() == nil {
		// Show why, then revisit the User Config answer. Scripts and cancellation fail at once.
		if err = ui.Note(messages.WizardUserConfigLoadFailedTitle, err.Error()); err == nil {
			err = errWizardBack
		}
	}
	if err != nil {
		return err
	}
	var status string
	catalog := choices.CLISkillsCatalog
	labels := make([]string, 0, len(catalog))
	labelToID := make(map[string]string, len(catalog))
	enabledLabels := make([]string, 0, len(catalog))
	for _, entry := range catalog {
		if userSkills[skilltree.NormalizeName(entry.ID)] && !catalogSkillIsManagedOnDisk(project.Root, entry) {
			status += fmt.Sprintf("\n  %s: provided by User Config", entry.Name)
		}
		labels = append(labels, entry.Name)
		labelToID[entry.Name] = entry.ID
		if choices.EnabledCLISkills[entry.ID] {
			enabledLabels = append(enabledLabels, entry.Name)
		}
	}
	title := messages.WizardEnableCLISkillsTitle
	if status != "" {
		title += cliSkillsStatusHeading + status
	}
	if err := ui.MultiSelect(title, labels, &enabledLabels); err != nil {
		return err
	}
	for _, entry := range catalog {
		choices.EnabledCLISkills[entry.ID] = false
	}
	for _, label := range enabledLabels {
		choices.EnabledCLISkills[labelToID[label]] = true
	}
	return nil
}

func promptApprovalMode(ui UI, choices *Choices) error {
	approvalModeLabel, ok := approvalModeLabelForValue(choices.ApprovalMode)
	if !ok {
		return fmt.Errorf(messages.WizardUnknownApprovalModeFmt, choices.ApprovalMode)
	}
	if err := ui.Select(messages.WizardApprovalModeTitle, approvalModeLabels(), &approvalModeLabel); err != nil {
		return err
	}
	approvalModeValue, ok := approvalModeValueForLabel(approvalModeLabel)
	if !ok {
		return fmt.Errorf(messages.WizardUnknownApprovalModeSelectionFmt, approvalModeLabel)
	}
	choices.ApprovalMode = approvalModeValue
	choices.ApprovalModeTouched = true
	return nil
}

func promptEnabledAgents(ui UI, choices *Choices) error {
	enabledAgents := enabledAgentIDs(choices.EnabledAgents)
	if err := ui.MultiSelect(messages.WizardEnableAgentsTitle, SupportedAgents(), &enabledAgents); err != nil {
		return err
	}
	choices.EnabledAgents = agentIDSet(enabledAgents)
	choices.EnabledAgentsTouched = true
	if !choices.EnabledAgents[AgentAntigravity] {
		delete(choices.AgentModels, AgentAntigravity)
	}
	if !choices.EnabledAgents[AgentCodex] && !choices.EnabledAgents[AgentVSCode] {
		// local_config_dir drives CODEX_HOME for both the Codex CLI (agents.codex)
		// and the Codex VS Code extension (agents.vscode), so only clear it when
		// neither is enabled.
		choices.CodexLocalConfigDir = false
		choices.CodexLocalConfigDirTouched = false
		choices.CodexApps = false
		choices.CodexAppsTouched = false
		choices.CodexPlugins = false
		choices.CodexPluginsTouched = false
		choices.CodexDisableBrowser = false
		choices.CodexDisableBrowserTouched = false
	}
	if !choices.EnabledAgents[AgentClaude] && !choices.EnabledAgents[AgentClaudeVSCode] {
		choices.ClaudeDisableIDEReading = false
		choices.ClaudeDisableIDEReadingTouched = false
		choices.ClaudeDisableMemory = false
		choices.ClaudeDisableMemoryTouched = false
		choices.ClaudeDisableConnectors = false
		choices.ClaudeDisableConnectorsTouched = false
		choices.ClaudeDisableQuestionTool = false
		choices.ClaudeDisableQuestionToolTouched = false
	}
	if !choices.EnabledAgents[AgentGrok] {
		choices.GrokLocalConfigDir = false
		choices.GrokLocalConfigDirTouched = false
		choices.GrokDisableMemory = false
		choices.GrokDisableMemoryTouched = false
	}
	if !choices.EnabledAgents[AgentMuse] {
		choices.MuseLocalConfigDir = false
		choices.MuseLocalConfigDirTouched = false
	}
	return nil
}

func promptWarnings(ui UI, choices *Choices) error {
	warningsEnabled := choices.WarningsEnabled
	if err := ui.Confirm(messages.WizardEnableWarningsPrompt, &warningsEnabled); err != nil {
		return err
	}
	choices.WarningsEnabled = warningsEnabled
	choices.WarningsEnabledTouched = true
	return nil
}

func confirmWizardExitOnFirstStepEscape(ui UI) (bool, error) {
	exit := true
	if err := ui.Confirm(messages.WizardFirstStepEscapeExitPrompt, &exit); err != nil {
		if errors.Is(err, errWizardBack) {
			return false, nil
		}
		return false, err
	}
	return exit, nil
}

// agentModelPromptTitles holds the model and reasoning-effort prompt titles for
// agents with a model option. An empty reasoning title means no reasoning prompt.
var agentModelPromptTitles = map[string]struct{ model, reasoning string }{
	AgentAntigravity: {model: messages.WizardAntigravityModelTitle},
	AgentClaude:      {model: messages.WizardClaudeModelTitle, reasoning: messages.WizardClaudeReasoningEffortTitle},
	AgentCodex:       {model: messages.WizardCodexModelTitle, reasoning: messages.WizardCodexReasoningEffortTitle},
	AgentCopilotCLI:  {model: messages.WizardCopilotCLIModelTitle},
	AgentGrok:        {model: messages.WizardGrokModelTitle, reasoning: messages.WizardGrokReasoningEffortTitle},
	AgentMuse:        {model: messages.WizardMuseModelTitle, reasoning: messages.WizardMuseReasoningEffortTitle},
}

// promptAgentModel prompts for agent's model and, when the agent has a reasoning
// title, its reasoning effort, storing each answer as soon as it succeeds.
func promptAgentModel(ui UI, choices *Choices, agent string) error {
	titles := agentModelPromptTitles[agent]
	choice := choices.AgentModels[agent]
	if err := selectModel(ui, choices.modelLookups[agent], titles.model, &choice.Model); err != nil {
		return err
	}
	choice.ModelTouched = true
	choices.AgentModels[agent] = choice
	if titles.reasoning != "" {
		// Reasoning effort is offered regardless of model. The client is the
		// authority on which model/effort combinations apply, so the wizard does
		// not gate or clear the choice based on the selected model.
		if err := selectOptionalValue(ui, titles.reasoning, reasoningEffortOptions(agent), &choice.Reasoning); err != nil {
			return err
		}
		choice.ReasoningTouched = true
		choices.AgentModels[agent] = choice
	}
	return nil
}

func promptModels(ui UI, choices *Choices) error {
	if choices.EnabledAgents[AgentAntigravity] {
		if err := promptAgentModel(ui, choices, AgentAntigravity); err != nil {
			return err
		}
	}
	if choices.EnabledAgents[AgentClaude] {
		if err := promptAgentModel(ui, choices, AgentClaude); err != nil {
			return err
		}
	}
	if choices.EnabledAgents[AgentClaude] || choices.EnabledAgents[AgentClaudeVSCode] {
		claudeLocalConfigDir := choices.ClaudeLocalConfigDir
		if err := ui.Confirm(messages.WizardClaudeLocalConfigDirPrompt, &claudeLocalConfigDir); err != nil {
			return err
		}
		choices.ClaudeLocalConfigDir = claudeLocalConfigDir
		choices.ClaudeLocalConfigDirTouched = true

		// Per-feature toggles as one multi-select. Checked = keep the feature
		// enabled (Claude Code's native default); unchecking sets the disable-sense
		// field. Both Claude and Claude (VS Code) write .claude/settings.json, so
		// these are offered whenever either is enabled.
		if err := promptFeatureToggles(ui, messages.WizardClaudeFeaturesTitle, []featureToggle{
			{label: messages.WizardClaudeFeatureIDEReadingLabel, field: &choices.ClaudeDisableIDEReading, touched: &choices.ClaudeDisableIDEReadingTouched},
			{label: messages.WizardClaudeFeatureMemoryLabel, field: &choices.ClaudeDisableMemory, touched: &choices.ClaudeDisableMemoryTouched},
			{label: messages.WizardClaudeFeatureConnectorsLabel, field: &choices.ClaudeDisableConnectors, touched: &choices.ClaudeDisableConnectorsTouched},
			{label: messages.WizardClaudeFeatureQuestionToolLabel, field: &choices.ClaudeDisableQuestionTool, touched: &choices.ClaudeDisableQuestionToolTouched},
		}); err != nil {
			return err
		}
	}
	if choices.EnabledAgents[AgentCodex] {
		if err := promptAgentModel(ui, choices, AgentCodex); err != nil {
			return err
		}
	}
	if choices.EnabledAgents[AgentCodex] || choices.EnabledAgents[AgentVSCode] {
		// local_config_dir sets CODEX_HOME to a repo-local .codex directory. It is
		// consumed by both the Codex CLI (agents.codex) and the Codex VS Code
		// extension (agents.vscode via `al vscode`), so offer it whenever either is
		// enabled.
		codexLocalConfigDir := choices.CodexLocalConfigDir
		if err := ui.Confirm(messages.WizardCodexLocalConfigDirPrompt, &codexLocalConfigDir); err != nil {
			return err
		}
		choices.CodexLocalConfigDir = codexLocalConfigDir
		choices.CodexLocalConfigDirTouched = true
	}
	if choices.EnabledAgents[AgentCodex] {
		// Codex per-feature toggles as one multi-select. Built-in apps store
		// enabled-sense (true = apps on); browser/computer-use stores disable-sense
		// like the Claude fields. Both are inverted at the prompt boundary so the
		// checkbox always means "keep enabled".
		if err := promptFeatureToggles(ui, messages.WizardCodexFeaturesTitle, []featureToggle{
			{label: messages.WizardCodexFeatureAppsLabel, field: &choices.CodexApps, touched: &choices.CodexAppsTouched, enabledSense: true},
			{label: messages.WizardCodexFeaturePluginsLabel, field: &choices.CodexPlugins, touched: &choices.CodexPluginsTouched, enabledSense: true},
			{label: messages.WizardCodexFeatureBrowserLabel, field: &choices.CodexDisableBrowser, touched: &choices.CodexDisableBrowserTouched},
		}); err != nil {
			return err
		}
	} else if choices.EnabledAgents[AgentVSCode] {
		// The VS Code extension reads the same .codex/config.toml runtime
		// features as the CLI.
		if err := promptFeatureToggles(ui, messages.WizardCodexRuntimeFeaturesTitle, []featureToggle{
			{label: messages.WizardCodexFeatureAppsLabel, field: &choices.CodexApps, touched: &choices.CodexAppsTouched, enabledSense: true},
			{label: messages.WizardCodexFeaturePluginsLabel, field: &choices.CodexPlugins, touched: &choices.CodexPluginsTouched, enabledSense: true},
			{label: messages.WizardCodexFeatureBrowserLabel, field: &choices.CodexDisableBrowser, touched: &choices.CodexDisableBrowserTouched},
		}); err != nil {
			return err
		}
	}
	if choices.EnabledAgents[AgentCopilotCLI] {
		if err := promptAgentModel(ui, choices, AgentCopilotCLI); err != nil {
			return err
		}
	}
	if choices.EnabledAgents[AgentGrok] {
		if err := promptAgentModel(ui, choices, AgentGrok); err != nil {
			return err
		}
		grokLocalConfigDir := choices.GrokLocalConfigDir
		if err := ui.Confirm(messages.WizardGrokLocalConfigDirPrompt, &grokLocalConfigDir); err != nil {
			return err
		}
		choices.GrokLocalConfigDir = grokLocalConfigDir
		choices.GrokLocalConfigDirTouched = true
		if err := promptFeatureToggles(ui, messages.WizardGrokFeaturesTitle, []featureToggle{
			{label: messages.WizardGrokFeatureMemoryLabel, field: &choices.GrokDisableMemory, touched: &choices.GrokDisableMemoryTouched},
		}); err != nil {
			return err
		}
	}
	if choices.EnabledAgents[AgentMuse] {
		if err := promptAgentModel(ui, choices, AgentMuse); err != nil {
			return err
		}
		museLocalConfigDir := choices.MuseLocalConfigDir
		if err := ui.Confirm(messages.WizardMuseLocalConfigDirPrompt, &museLocalConfigDir); err != nil {
			return err
		}
		choices.MuseLocalConfigDir = museLocalConfigDir
		choices.MuseLocalConfigDirTouched = true
	}

	return nil
}

func promptDefaultMCPServers(ui UI, choices *Choices) error {
	defaultServerIDs := make([]string, 0, len(choices.DefaultMCPServers))
	enabledDefaultServers := make([]string, 0, len(choices.DefaultMCPServers))
	for _, server := range choices.DefaultMCPServers {
		defaultServerIDs = append(defaultServerIDs, server.ID)
		if choices.EnabledMCPServers[server.ID] {
			enabledDefaultServers = append(enabledDefaultServers, server.ID)
		}
	}
	if err := ui.MultiSelect(messages.WizardEnableDefaultMCPServersTitle, defaultServerIDs, &enabledDefaultServers); err != nil {
		return err
	}

	for _, server := range choices.DefaultMCPServers {
		choices.EnabledMCPServers[server.ID] = false
	}
	for _, id := range enabledDefaultServers {
		choices.EnabledMCPServers[id] = true
		// Re-enabling a server clears any stale "disabled (missing secrets)"
		// flag set earlier by promptSecrets; otherwise the same server would be
		// listed under both the enabled and disabled sections of the summary
		// after back-navigation (re-select in the MCP step after a blank-secret
		// disable in the secrets step).
		delete(choices.DisabledMCPServers, id)
	}
	choices.EnabledMCPServersTouched = true
	return nil
}

// promptCustomMCPServers asks whether to keep or disable the MCP servers in
// config.toml that are not catalog defaults. Selected servers stay enabled;
// unselected servers are set to enabled = false with their definition preserved
// (a custom server has no catalog template to restore from, so it is never
// deleted). The caller (promptWizardFlow) skips this step when there are no
// custom servers, so CustomMCPServers is non-empty here.
func promptCustomMCPServers(ui UI, choices *Choices) error {
	keptServers := make([]string, 0, len(choices.CustomMCPServers))
	for _, id := range choices.CustomMCPServers {
		if choices.CustomMCPServersEnabled[id] {
			keptServers = append(keptServers, id)
		}
	}
	if err := ui.MultiSelect(messages.WizardKeepCustomMCPServersTitle, choices.CustomMCPServers, &keptServers); err != nil {
		return err
	}
	for _, id := range choices.CustomMCPServers {
		choices.CustomMCPServersEnabled[id] = false
	}
	for _, id := range keptServers {
		choices.CustomMCPServersEnabled[id] = true
	}
	choices.CustomMCPServersTouched = true
	return nil
}

// appendPreviewSection appends section to the rewrite preview, replacing the
// preview when it is empty or only reports that no config rewrites are needed.
func appendPreviewSection(preview, section string) string {
	if preview == "" || strings.HasPrefix(preview, "No rewrites needed") {
		return section
	}
	return preview + "\n\n" + section
}

func (r *runner) confirmAndApply(ctx context.Context, root, configPath, envPath string, ui UI, choices *Choices, runSync SyncFunc, out io.Writer, freshInstall bool, pinVersion string) error {
	confirmApply := true
	script := ui.Script()
	if script != nil {
		// Validate every scripted answer before installing or writing files.
		if err := ui.Confirm(messages.WizardApplyChangesPrompt, &confirmApply); err != nil {
			return err
		}
		if err := script.AssertComplete(); err != nil {
			return err
		}
		if freshInstall {
			if err := r.installWizardConfig(ctx, root, pinVersion, out); err != nil {
				return err
			}
		}
		if !confirmApply {
			if !freshInstall {
				_, _ = fmt.Fprintln(out, messages.WizardExitWithoutChanges)
			}
			return nil
		}
	}
	proposed, err := proposedConfig(configPath, choices)
	if err != nil {
		return err
	}
	summary := buildSummary(choices) + buildStatuslineSummary(proposed)
	if err := ui.Note(messages.WizardSummaryTitle, summary); err != nil {
		return err
	}
	rewritePreview, err := buildRewritePreview(configPath, envPath, choices)
	if err != nil {
		return err
	}
	skillsChangeSet, err := r.computeSkillsChangeSet(root, choices)
	if err != nil {
		return err
	}
	if skillsPreview := buildSkillsPreview(skillsChangeSet); skillsPreview != "" {
		rewritePreview = appendPreviewSection(rewritePreview, skillsPreview)
	}
	statuslineSourceChangeSet, err := r.computeStatuslineSourceChangeSet(root, proposed)
	if err != nil {
		return err
	}
	if statuslinePreview := buildStatuslineSourcePreview(statuslineSourceChangeSet); statuslinePreview != "" {
		rewritePreview = appendPreviewSection(rewritePreview, statuslinePreview)
	}
	if err := ui.Note(messages.WizardRewritePreviewTitle, rewritePreview); err != nil {
		return err
	}
	if script == nil {
		if err := ui.Confirm(messages.WizardApplyChangesPrompt, &confirmApply); err != nil {
			return err
		}
	}
	if !confirmApply {
		if !freshInstall {
			_, _ = fmt.Fprintln(out, messages.WizardExitWithoutChanges)
		}
		return nil
	}

	if err := r.applyChanges(ctx, root, configPath, envPath, choices, runSync, out); err != nil {
		return err
	}

	_, _ = color.New(color.FgGreen).Fprintln(out, messages.WizardCompleted)
	return nil
}

func promptSecrets(root string, ui UI, choices *Choices) error {
	envPath := filepath.Join(root, ".agent-layer", ".env")
	envValues := make(map[string]string)
	if b, err := os.ReadFile(envPath); err == nil { // #nosec G304 -- envPath is the caller-resolved .agent-layer/.env path used by wizard prompts.
		parsed, parseErr := envfile.Parse(string(b))
		if parseErr != nil {
			return fmt.Errorf(messages.WizardInvalidEnvFileFmt, envPath, parseErr)
		}
		envValues = parsed
	} else if !os.IsNotExist(err) {
		return err
	}

	for _, server := range choices.DefaultMCPServers {
		if !choices.EnabledMCPServers[server.ID] || len(server.RequiredEnv) == 0 {
			continue
		}
		disableServer := false
		for _, key := range server.RequiredEnv {
			if !choices.needsSecret(key) {
				continue
			}
			if envValues[key] != "" {
				override := false
				if err := ui.Confirm(fmt.Sprintf(messages.WizardSecretAlreadySetPromptFmt, key), &override); err != nil {
					return err
				}
				if !override {
					choices.keptSecrets[key] = true
					continue
				}
			} else if value := os.Getenv(key); value != "" {
				useEnv := false
				if err := ui.Confirm(fmt.Sprintf(messages.WizardEnvSecretFoundPromptFmt, key), &useEnv); err != nil {
					return err
				}
				if useEnv {
					choices.Secrets[key] = value
					continue
				}
			}

			for {
				var value string
				if err := ui.SecretInput(fmt.Sprintf(messages.WizardSecretInputPromptFmt, key), &value); err != nil {
					return err
				}
				normalized := strings.TrimSpace(value)
				switch strings.ToLower(normalized) {
				case "cancel":
					return errWizardCancelled
				case skipChoice:
					choices.EnabledMCPServers[server.ID] = false
					choices.DisabledMCPServers[server.ID] = true
					disableServer = true
				}
				if disableServer {
					break
				}
				if normalized != "" {
					choices.Secrets[key] = normalized
					break
				}

				disable := true
				if err := ui.Confirm(fmt.Sprintf(messages.WizardSecretMissingDisablePromptFmt, key, server.ID), &disable); err != nil {
					return err
				}
				if disable {
					choices.EnabledMCPServers[server.ID] = false
					choices.DisabledMCPServers[server.ID] = true
					disableServer = true
					break
				}
				if ui.Script() != nil {
					return fmt.Errorf("wizard answers leave %s blank but decline disabling MCP server %s; provide a secret or confirm disabling the server", key, server.ID)
				}
			}
			if disableServer {
				break
			}
		}
	}

	return nil
}

func buildRewritePreview(configPath, envPath string, choices *Choices) (string, error) {
	currentConfigBytes, err := os.ReadFile(configPath) // #nosec G304 -- configPath is the caller-resolved .agent-layer/config.toml path used for the rewrite preview.
	if err != nil {
		return "", err
	}
	nextConfig, err := PatchConfig(string(currentConfigBytes), choices)
	if err != nil {
		return "", fmt.Errorf(messages.WizardPatchConfigFailedFmt, err)
	}

	currentEnvBytes, err := os.ReadFile(envPath) // #nosec G304 -- envPath is the caller-resolved .agent-layer/.env path used for the rewrite preview.
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	nextEnv := envfile.Patch(string(currentEnvBytes), choices.Secrets)
	redactedCurrentEnv, redactedNextEnv, err := redactEnvPreviewContent(string(currentEnvBytes), nextEnv)
	if err != nil {
		return "", err
	}

	parts := make([]string, 0, 2)
	configDiff := strings.TrimSpace(udiff.Unified(
		".agent-layer/config.toml (current)",
		".agent-layer/config.toml (proposed)",
		string(currentConfigBytes),
		nextConfig,
	))
	if configDiff != "" {
		parts = append(parts, configDiff)
	}

	envDiff := strings.TrimSpace(udiff.Unified(
		".agent-layer/.env (current)",
		".agent-layer/.env (proposed)",
		redactedCurrentEnv,
		redactedNextEnv,
	))
	if envDiff != "" {
		parts = append(parts, "Secret values are redacted in the .env preview.\n"+envDiff)
	}

	if len(parts) == 0 {
		return "No rewrites needed. Current files already match the selected changes.", nil
	}
	return strings.Join(parts, "\n\n"), nil
}

// proposedConfig parses the config the wizard would write for choices.
func proposedConfig(configPath string, choices *Choices) (*config.Config, error) {
	current, err := os.ReadFile(configPath) // #nosec G304 -- configPath is the caller-resolved .agent-layer/config.toml path.
	if err != nil {
		return nil, err
	}
	next, err := PatchConfig(string(current), choices)
	if err != nil {
		return nil, fmt.Errorf(messages.WizardPatchConfigFailedFmt, err)
	}
	return config.ParseConfigLenient([]byte(next), configPath)
}

func redactEnvPreviewContent(currentContent string, nextContent string) (string, string, error) {
	currentValues, err := envfile.Parse(currentContent)
	if err != nil {
		return "", "", fmt.Errorf(messages.WizardInvalidEnvFileFmt, ".agent-layer/.env", err)
	}
	nextValues, err := envfile.Parse(nextContent)
	if err != nil {
		return "", "", fmt.Errorf(messages.WizardInvalidEnvFileFmt, ".agent-layer/.env", err)
	}
	return redactEnvPreviewSide(currentContent, currentValues, nextValues, true),
		redactEnvPreviewSide(nextContent, nextValues, currentValues, false),
		nil
}

func redactEnvPreviewSide(content string, thisValues map[string]string, otherValues map[string]string, currentSide bool) string {
	if content == "" {
		return content
	}
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		// redactEnvPreviewContent already ran envfile.Parse on content, so err is always nil.
		assignment, ok, err := envfile.ParseLine(line)
		if err != nil || !ok {
			continue
		}
		prefix := ""
		if assignment.Export {
			prefix = "export "
		}
		thisValue, thisOK := thisValues[assignment.Key]
		otherValue, otherOK := otherValues[assignment.Key]
		lines[i] = fmt.Sprintf("%s%s=%q%s", prefix, assignment.Key, redactedEnvPreviewValue(thisValue, thisOK, otherValue, otherOK, currentSide), assignment.Comment)
	}
	return strings.Join(lines, "\n")
}

func redactedEnvPreviewValue(thisValue string, thisOK bool, otherValue string, otherOK bool, currentSide bool) string {
	if !thisOK || thisValue == "" {
		return ""
	}
	if otherOK && thisValue == otherValue {
		return "<redacted>"
	}
	if currentSide {
		return "<redacted current>"
	}
	return "<redacted proposed>"
}

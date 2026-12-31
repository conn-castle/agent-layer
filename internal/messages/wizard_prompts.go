package messages

// Wizard prompt and UI text.
const (
	// WizardInstallPrompt prompts to install Agent Layer.
	WizardInstallPrompt              = "Agent Layer isn't installed in this repository. Run `al init` now? (recommended)"
	WizardExitWithoutChanges         = "No wizard settings applied."
	WizardFirstStepEscapeExitPrompt  = "Escape pressed on the first wizard step. Exit without saving changes?"
	WizardInstallComplete            = "Installation complete. Continuing the wizard..."
	WizardApprovalModeTitle          = "Approval Mode"
	WizardEnableAgentsTitle          = "Enable Agents"
	WizardUserConfigPrompt           = "Allow each contributor’s User Config (personal instructions and skills) in this project?"
	WizardUserConfigLoadFailedTitle  = "Could not load User Config. Returning to its question."
	WizardClaudeShutdownWait         = "Waiting for Claude to finish shutting down…\n"
	WizardDiscoveringModelsFmt       = "Discovering %s options…\n"
	WizardDiscoveryFailureFmt        = "Could not load %s options"
	WizardDiscoveryFallbackFmt       = "%s\nKeep your current setting, use the client default or enter a custom model."
	WizardAntigravityModelTitle      = "Antigravity Model"
	WizardClaudeModelTitle           = "Claude Model"
	WizardClaudeReasoningEffortTitle = "Claude Reasoning Effort"
	WizardClaudeLocalConfigDirPrompt = "Isolate Claude settings and caches per repo? (auth remains shared globally — upstream limitation)"
	WizardCodexModelTitle            = "Codex Model"
	WizardCodexReasoningEffortTitle  = "Codex Reasoning Effort"
	WizardCodexLocalConfigDirPrompt  = "Use repo-local Codex home for auth, sessions, logs, and runtime state?"
	WizardCopilotCLIModelTitle       = "Copilot CLI Model"
	WizardGrokModelTitle             = "Grok Model"
	WizardGrokReasoningEffortTitle   = "Grok Reasoning Effort"
	WizardGrokLocalConfigDirPrompt   = "Use repo-local Grok home (.grok-config/) for auth, sessions, trust seeding, and status line?"
	WizardMuseModelTitle             = "Muse Model"
	WizardMuseReasoningEffortTitle   = "Muse Reasoning Effort"
	WizardMuseLocalConfigDirPrompt   = "Store Muse sessions in this repo? (login and settings stay shared)"
	WizardGrokFeatureMemoryLabel     = "Experimental memory"
	WizardGrokFeaturesTitle          = "Grok features (checked = keep enabled; uncheck to disable)" +
		"\n  Experimental memory: Grok memory is off by default; uncheck to force --no-memory even if enabled elsewhere."
	WizardSecretAlreadySetPromptFmt           = "Secret %s is already set. Overwrite?"
	WizardEnvSecretFoundPromptFmt             = "Found %s in your environment. Write it to .agent-layer/.env?"
	WizardSecretInputPromptFmt                = "Enter %s (leave blank to skip)"
	WizardSecretMissingDisablePromptFmt       = "No value provided for %s. Disable MCP server %s?"
	WizardEnableWarningsPrompt                = "Enable warnings for performance and usage issues?"
	WizardSummaryTitle                        = "Summary of Changes"
	WizardRewritePreviewTitle                 = "Rewrite Preview"
	WizardApplyChangesPrompt                  = "Apply these config, secret, skill, and statusline changes?"
	WizardCompleted                           = "Wizard completed."
	WizardRunningSync                         = "Running sync..."
	WizardWarningFmt                          = "Warning: %s\n"
	WizardProfilePreviewHeader                = "Profile rewrite preview (.agent-layer/config.toml):"
	WizardProfilePreviewOnly                  = "Profile preview only. Re-run with --yes to apply."
	WizardProfileInstallPreviewNote           = "No .agent-layer/config.toml found; --yes will install Agent Layer templates before writing the profile."
	WizardProfileNoConfigChanges              = "Profile matches current config; no config changes are required."
	WizardProfileExistingConfigInvalidWarnFmt = "Warning: existing .agent-layer/config.toml is invalid TOML and will be replaced by the profile: %v"
	WizardLeaveBlankOption                    = "Leave blank (use client default)"
	WizardCustomOption                        = "Custom..."
	WizardCustomPromptFmt                     = "Custom %s"

	// WizardEnableCLISkillsTitle labels the catalog multiselect screen.
	WizardEnableCLISkillsTitle = "Enable skills" +
		"\n  Check to install an embedded skill in this project. Unchecking an installed skill removes its project directory."
	// WizardEnableDefaultMCPServersTitle labels the MCP server multiselect screen.
	WizardEnableDefaultMCPServersTitle = "Enable Default MCP Servers" +
		"\n  Select servers to add or enable. Unchecking a configured server disables it and keeps its settings." +
		"\n  Enable only the tools you need to limit startup time and context use."
	// WizardKeepCustomMCPServersTitle labels the multiselect for MCP servers found
	// in config.toml that are not part of Agent Layer's default catalog. Selected
	// servers stay enabled; unselected servers are set to enabled = false. The
	// entry is preserved in config.toml either way — disabling never deletes it.
	WizardKeepCustomMCPServersTitle = "Keep custom MCP servers (not part of Agent Layer's defaults)" +
		"\n  Selected = keep enabled. Unselected = set enabled = false (the entry stays in config.toml; it is not deleted)."

	// Per-feature checkbox labels for the model-step multi-selects. Each label is
	// the load-bearing option identity: MultiSelect uses the option string as both
	// label and returned value, and the wizard matches the returned selection on
	// these exact strings to invert checkbox state back into the disable-sense
	// Choices fields. Define each label ONCE here and reuse it on both the
	// option-list and contains-check sides so the identity cannot drift.
	WizardClaudeFeatureIDEReadingLabel    = "IDE open-file reading"
	WizardClaudeFeatureMemoryLabel        = "Auto-memory"
	WizardClaudeFeatureConnectorsLabel    = "claude.ai connectors"
	WizardClaudeFeatureQuestionToolLabel  = "AskUserQuestion tool"
	WizardClaudeFeatureSyncedPluginsLabel = "claude.ai plugins and skills"
	WizardCodexFeatureAppsLabel           = "Built-in apps (GitHub, Gmail, etc.)"
	WizardCodexFeaturePluginsLabel        = "Plugins and plugin skills"
	WizardCodexFeatureBrowserLabel        = "Browser / computer-use"

	WizardStatuslinePrompt = "Enable custom status bars by default? Per-agent settings take precedence."

	// WizardClaudeFeaturesTitle labels the Claude feature multi-select. Checked =
	// keep the feature enabled (Claude Code's native default); unchecking disables
	// it. The per-feature explanations live in the title because MultiSelect has no
	// per-option description field (same multi-line convention as the MCP/CLI-skills
	// titles above).
	WizardClaudeFeaturesTitle = "Claude features (checked = keep enabled; uncheck to disable)" +
		"\n  IDE open-file reading: Claude Code otherwise auto-connects to your IDE and reads files open in the editor." +
		"\n  Auto-memory: Claude Code's auto-memory persists notes across sessions. (This does not affect CLAUDE.md.)" +
		"\n  claude.ai connectors: claude.ai app connectors load only under Claude.ai-subscription auth." +
		"\n  AskUserQuestion tool: Claude Code's structured clarification-question tool; disabling blocks it via permissions.deny and a PreToolUse hook (the hook also enforces it under YOLO)." +
		"\n  claude.ai plugins and skills: plugins and skills synced from your claude.ai account. Plugins you installed in Claude Code are not affected."
	// WizardCodexFeaturesTitle labels the Codex feature multi-select. Checked =
	// keep the feature enabled; unchecking disables it. Built-in apps default to
	// unchecked (Agent Layer disables Codex's app surface by default and always
	// writes an explicit features.apps). Plugins default checked, matching
	// Codex's native default when features.plugins is absent.
	WizardCodexFeaturesTitle = "Codex features (checked = keep enabled; uncheck to disable)" +
		"\n  Built-in apps (GitHub, Gmail, etc.): Codex's built-in app integrations add extra tools to every session." +
		"\n  Plugins and plugin skills: Codex plugins can add skills, app integrations, and MCP servers to sessions." +
		"\n  Browser / computer-use: these tools let Codex drive a browser and control the screen."
	// WizardCodexRuntimeFeaturesTitle labels the VS Code-only Codex feature
	// multi-select. These runtime settings share .codex/config.toml with the
	// Codex CLI; the terminal-only statusline is intentionally excluded.
	WizardCodexRuntimeFeaturesTitle = "Codex runtime features (checked = keep enabled; uncheck to disable)" +
		"\n  Built-in apps (GitHub, Gmail, etc.): Codex's built-in app integrations add extra tools to every session." +
		"\n  Plugins and plugin skills: Codex plugins can add skills, app integrations, and MCP servers to sessions." +
		"\n  Browser / computer-use: these tools let Codex drive a browser and control the screen."
)

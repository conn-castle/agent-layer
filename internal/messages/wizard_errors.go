package messages

// Wizard error messages and validation text.
const (
	WizardProfileAnswersConflict          = "--profile and --answers cannot be used together"
	WizardYesRequiresProfile              = "--yes can only be used with --profile"
	WizardInstallFailedFmt                = "install failed: %w"
	WizardPartialInstallUpgradeRequired   = "agent layer is partially initialized in this repository (missing .agent-layer/config.toml); run 'al upgrade' to repair templates before using 'al wizard'"
	WizardLoadConfigFailedFmt             = "failed to load config: %w"
	WizardConfigNeedsUpgradeFmt           = "The wizard cannot convert this config:\n  %v\n" + TransitionRecoveryGuidance
	WizardLoadDefaultMCPServersFailedFmt  = "failed to load default MCP servers: %w"
	WizardLoadWarningDefaultsFailedFmt    = "failed to load warning defaults: %w"
	WizardUnknownApprovalModeFmt          = "unknown approval mode: %q"
	WizardUnknownApprovalModeSelectionFmt = "unknown approval mode selection: %q"
	WizardInvalidEnvFileFmt               = "invalid env file %s: %w"
	WizardBackupConfigFailedFmt           = "failed to backup config: %w"
	WizardPatchConfigFailedFmt            = "failed to patch config: %w"
	WizardBackupEnvFailedFmt              = "failed to backup .env: %w"
	WizardWriteConfigFailedFmt            = "failed to write config: %w"
	WizardLinkedConfigFmt                 = "cannot write %s because it is a symbolic link; no wizard changes were written. Replace the link with a regular file and rerun 'al wizard', or make the previewed config changes in the link target and run 'al sync'"
	WizardDanglingConfigFmt               = "%s is a symbolic link whose target does not exist; no wizard changes were written. Restore the target or replace the link with a regular file, then rerun 'al wizard'"
	WizardWriteEnvFailedFmt               = "failed to write .env: %w"
	WizardWriteEnvRollbackConfigFailedFmt = "failed to write .env: %v (also failed to rollback config: %w)"
	WizardProfilePathRequired             = "profile mode requires --profile <path-to-config.toml>"
	WizardProfileReadFailedFmt            = "failed to read profile %s: %w"
	WizardProfileInvalidFmt               = "invalid profile config: %w"
	WizardCustomValueRequiredFmt          = "custom value required for %s"
	WizardParseConfigFailedFmt            = "parse config: %w"
	WizardCodexInlineFeaturesUnsupported  = "agents.codex.agent_specific.features uses inline table syntax; expand it to [agents.codex.agent_specific.features] before changing Codex features with al wizard"
	WizardDefaultMCPServersRequired       = "default MCP servers are required to patch config"
	WizardRenderConfigFailedFmt           = "render config: %w"
	WizardApplySkillsFailedFmt            = "failed to apply skill changes: %w"
	WizardSyncCanceledAfterWritesFmt      = "sync was canceled after wizard changes were written; run al sync to finish: %w"
)

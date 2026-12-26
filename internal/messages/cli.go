package messages

import "github.com/conn-castle/agent-layer/internal/projectpaths"

// CLI messages for user-facing commands and prompts.
const (
	// RootUse is the CLI command name.
	RootUse = "al"
	// RootShort is the short description for the root command.
	RootShort             = "Agent Layer CLI"
	RootVersionFlag       = "Print version and exit"
	RootQuietFlag         = "Suppress agent-layer informational output"
	RootMissingAgentLayer = "agent layer isn't initialized in this repository (missing .agent-layer); run 'al init' to initialize"

	// VersionCommitFmt formats the commit hash for version display.
	VersionCommitFmt  = "commit %s"
	VersionBuildFmt   = "built %s"
	VersionFullFmt    = "%s (%s)"
	VersionTemplate   = "{{.Version}}\n"
	VersionRequired   = "version is required"
	VersionInvalidFmt = "version %q must be in the form vX.Y.Z or X.Y.Z"
	// VersionPinMultipleLinesFmt reports a pin file with more than one version line.
	VersionPinMultipleLinesFmt = "multiple version lines (%d and %d)"
	// VersionPinInvalidLineFmt reports the pin file line holding an invalid version.
	VersionPinInvalidLineFmt = "line %d: %w"

	// InitUse is the init command name.
	InitUse   = "init"
	InitShort = "Initialize Agent Layer in this repository (run in the main checkout for linked Git worktrees)"
	// InitAlreadyInitialized is returned when init is invoked on an already-initialized repo.
	InitAlreadyInitialized = "agent layer is already initialized (or partially initialized) in this repository; run 'al upgrade' to upgrade or repair templates"
	// InitAlreadyInitializedAncestorFmt is returned when init walks up to an ancestor that is already initialized,
	// so the user knows they can scope the install to the current directory with --here.
	InitAlreadyInitializedAncestorFmt = "agent layer is already initialized in an ancestor directory (%s); run 'al upgrade' there to upgrade or repair templates, or re-run as `al init --here` to install a separate agent-layer in %s"
	InitRunWizardPrompt               = "Run the setup wizard now? (recommended)"

	InitFlagNoWizard = "Skip prompting to run the setup wizard after init"
	InitFlagVersion  = "Pin the repo to a specific Agent Layer version (vX.Y.Z or X.Y.Z) or latest"
	InitFlagHere     = "Install in the current directory without walking up to an ancestor .agent-layer/ or .git"

	UpgradeUse                            = "upgrade"
	UpgradeShort                          = "Apply template-managed updates and update the repo pin (run apply/rollback in the main checkout for linked Git worktrees)"
	UpgradePlanUse                        = "plan"
	UpgradePlanShort                      = "Show a dry-run upgrade plan without writing files"
	UpgradePrefetchUse                    = "prefetch"
	UpgradePrefetchShort                  = "Download and cache an Agent Layer release binary"
	UpgradePrefetchVersionFlag            = "Version to prefetch (vX.Y.Z, X.Y.Z, or latest)"
	UpgradePrefetchVersionRequired        = "prefetch requires a release version; pass --version X.Y.Z when running a dev build"
	UpgradePrefetchDoneFmt                = "Prefetched Agent Layer version %s into the local cache.\n"
	UpgradeRepairGitignoreUse             = "repair-gitignore-block"
	UpgradeRepairGitignoreShort           = "Restore `.agent-layer/gitignore.block`, keeping tracking choices, and reapply the root `.gitignore` managed block"
	UpgradeRepairGitignoreDone            = "Repaired `.agent-layer/gitignore.block` and updated root `.gitignore`.\n"
	UpgradeRollbackUse                    = "rollback <snapshot-id>"
	UpgradeRollbackShort                  = "Restore a managed-file upgrade snapshot"
	UpgradeRollbackRequiresSnapshotID     = "rollback requires a snapshot id: `al upgrade rollback <snapshot-id>`"
	UpgradeRollbackSuccessFmt             = "Restored snapshot %s.\n"
	UpgradeRollbackFlagList               = "List available upgrade snapshots"
	UpgradeRollbackListHeader             = "Available upgrade snapshots (newest first):"
	UpgradeRollbackNoSnapshots            = "No upgrade snapshots found."
	UpgradeRequiresTerminal               = "upgrade prompts require an interactive terminal; re-run `al upgrade` in a terminal, or run non-interactively with `--yes` and one or more apply flags"
	UpgradeNonInteractiveRequiresYesApply = "non-interactive upgrade requires `--yes` and one or more apply flags: `--apply-managed-updates`, `--apply-memory-updates`, `--apply-deletions`, `--apply-tmp-deletions`"
	UpgradeYesRequiresApply               = "`--yes` requires one or more apply flags: `--apply-managed-updates`, `--apply-memory-updates`, `--apply-deletions`, `--apply-tmp-deletions`"
	UpgradeFlagDiffLines                  = "Max number of diff lines shown per file in upgrade previews"
	UpgradeDiffLinesInvalidFmt            = "invalid value for --diff-lines: %d (must be > 0)"
	UpgradeFlagYes                        = "Run non-interactively when used with apply flags"
	UpgradeFlagApplyManagedUpdates        = "Apply managed template updates without prompts"
	UpgradeFlagApplyMemoryUpdates         = "Apply memory file updates without prompts"
	UpgradeFlagApplyDeletions             = "Apply unknown file deletions outside project-local storage and legacy .agent-layer/tmp/ (requires explicit confirmation unless combined with --yes)"
	UpgradeFlagApplyTmpDeletions          = "Apply destructive deletion of files under legacy .agent-layer/tmp/ (may contain working files and worktrees; requires explicit double confirmation unless combined with --yes)"
	UpgradeFlagVersion                    = "Target Agent Layer version for the upgrade (vX.Y.Z, X.Y.Z, or latest); a release CLI can target only its own version"
	UpgradeTargetRequiresNewerCLIFmt      = "the Agent Layer CLI v%s cannot upgrade to v%s because the target release templates are not embedded in this executable; run 'al update', verify 'al --version' reports v%s or newer, then retry without --version to target that CLI's version. 'al upgrade prefetch' only caches a binary and does not update the invoking CLI"
	UpgradeTargetOlderThanCLIFmt          = "the Agent Layer CLI v%s cannot upgrade to older v%s because only the v%s release templates are embedded in this executable; run 'al upgrade' with the v%s CLI instead, or restore an earlier upgrade snapshot with 'al upgrade rollback <snapshot-id>' (list IDs with 'al upgrade rollback --list')"

	UpgradeOverwritePromptFmt                       = "Overwrite %s with the template version?"
	UpgradeOverwriteAllPrompt                       = "Overwrite all existing managed files with template versions and update the pin if needed?"
	UpgradeOverwriteManagedHeader                   = "Existing managed files that differ from templates:"
	UpgradeOverwriteMemoryHeader                    = "Existing memory files in docs/agent-layer that differ from templates:"
	UpgradeOverwriteMemoryAllPrompt                 = "Overwrite all existing memory files in docs/agent-layer with template versions?"
	UpgradeViewDiffPrompt                           = "View the full diff?"
	UpgradeDeleteUnknownAllPrompt                   = "Delete all unknown files found during upgrade scan (excludes .agent-layer/tmp/, which is prompted separately)?"
	UpgradeAddToKeepListPrompt                      = "Would you like to add anything to the upgrade keep list?"
	UpgradeKeepListCandidatesFmt                    = "Found %d unknown %s eligible for the upgrade keep list:"
	UpgradeKeepListSelectTitle                      = "Select intentional local paths to keep during future upgrades"
	UpgradeDeleteUnknownPromptFmt                   = "Delete %s?"
	UpgradeDeleteUnknownTmpAllPromptFmt             = "Delete all %d file(s) under .agent-layer/tmp/?"
	UpgradeDeleteUnknownTmpHeader                   = "Files under .agent-layer/tmp/:"
	UpgradeDeleteUnknownTmpDestructiveConfirmPrompt = "DESTRUCTIVE: deleting legacy .agent-layer/tmp/ can permanently remove retained work, run records, and Git worktrees. Are you absolutely sure?"
	UpgradeDeleteUnknownTmpDestructiveWarningHeader = "WARNING: legacy .agent-layer/tmp/ may contain retained files, run records, and Git worktrees. Upgrade snapshots exclude these paths."
	UpgradeSkipManagedUpdatesInfo                   = "Info: skipping managed template updates (pass --apply-managed-updates to include them)."
	UpgradeSkipMemoryUpdatesInfo                    = "Info: skipping memory file updates (pass --apply-memory-updates to include them)."
	UpgradeSkipDeletionsInfo                        = "Info: skipping unknown file deletions outside .agent-layer/tmp/ (pass --apply-deletions to include them)."
	UpgradeSkipTmpDeletionsInfo                     = "Info: skipping deletions under .agent-layer/tmp/ (pass --apply-tmp-deletions to include them; this is destructive and may impact ongoing agent work)."
	UpgradeSkipStatuslineSourceUpdatesInfo          = "Info: skipping statusline source replacements; run interactive `al upgrade` to review user-owned statusline source diffs."
	UpgradeOverwriteStatuslineSourcePromptFmt       = "Replace user-owned statusline source %s with the template version?"
	UpgradeStartFmt                                 = "Upgrading this repository from %s to %s.\n"
	UpgradeSuccessful                               = "Upgrade successful."
	UpgradeReviewSettingsHint                       = "Run `al wizard` to review your settings.\nRunning MCP servers keep their code until reconnected; stale servers refuse new dispatch work."
	UpgradeRunningSync                              = "Running sync..."
	UpgradeSyncFailedFmt                            = "upgrade applied; sync failed: %w (run `al sync` to retry)"

	// Config-default acceptance prompts shown during interactive upgrade.
	UpgradeNewConfigKeyFmt          = "\nNew config key: %s\n  Rationale: %s\n"
	UpgradeAcceptValueFmt           = "Accept value %v for %s?"
	UpgradeDeclinedRequiredKeyFmt   = "user declined default value for required config key %s; run 'al wizard' to set it manually"
	UpgradeConfigChoiceValueFmt     = "  Value: %v\n"
	UpgradeManifestBoolValueErrFmt  = "migration manifest error: expected bool value, got %T (%v)"
	UpgradeManifestEnumValueErrFmt  = "migration manifest error: value %q is not a valid option for %s"
	UpgradeNumberedChoiceHeader     = "\nChoose a value:"
	UpgradeNumberedChoiceOptionFmt  = "  %d) %s\n"
	UpgradeNumberedChoiceEnterFmt   = "Enter choice [%d]: "
	UpgradeNumberedChoiceInvalidFmt = "invalid choice %q"
	UpgradeNumberedChoiceRetryFmt   = "Invalid choice. Enter a number between 1 and %d.\n"

	// Statusline-source review header (interactive upgrade).
	UpgradeStatuslineSourceDiffHeader = "User-owned statusline source that differs from the template:"

	// Upgrade plan-render section titles and labels (dry-run plan output).
	UpgradePlanDryRunNoFiles               = "Upgrade plan (dry-run): no files were written."
	UpgradePlanSectionFilesToAdd           = "Files to add"
	UpgradePlanSectionStatuslineFilesToAdd = "Statusline source files to add"
	UpgradePlanSectionFilesToUpdate        = "Files to update"
	UpgradePlanSectionStatuslineToReview   = "Statusline source files to review"
	UpgradePlanSectionFilesToRename        = "Files to rename"
	UpgradePlanSectionFilesToReviewRemoval = "Files to review for removal"
	UpgradePlanSectionConfigUpdates        = "Config updates"
	UpgradePlanSectionMigrations           = "Migrations"
	UpgradePlanSectionTitleFmt             = "\n%s:\n"
	UpgradePlanNone                        = "  - (none)"
	UpgradePlanItemFmt                     = "  - %s\n"
	UpgradePlanRenameItemFmt               = "  - %s -> %s\n"
	UpgradePlanConfigItemFmt               = "  - %s: %s -> %s\n"
	UpgradePlanMigrationTargetVersionFmt   = "  - target version: %s\n"
	UpgradePlanMigrationSourceVersionFmt   = "  - source version: %s (%s)\n"
	UpgradePlanMigrationSourceNoteFmt      = "  - source note: %s\n"
	UpgradePlanMigrationEntryFmt           = "  - [%s] %s (%s): %s\n"
	UpgradePlanMigrationReasonFmt          = "    reason: %s\n"
	UpgradePlanMigrationBreakingNoticeFmt  = "    BREAKING CHANGE: %s"
	UpgradePlanMigrationBreakingDetailFmt  = "    %s"
	UpgradePlanMigrationBreakingRunHint    = "    Run 'al upgrade' to confirm and apply the migration."
	UpgradePlanPinVersionHeader            = "\nPin version change:"
	UpgradePlanPinCurrentFmt               = "  - current: %q\n"
	UpgradePlanPinTargetFmt                = "  - target: %q\n"
	UpgradePlanPinActionFmt                = "  - action: %s\n"
	UpgradePlanDiffLabel                   = "    diff:"
	UpgradePlanDiffForFmt                  = "Diff for %s:\n"
	UpgradePlanReadinessHeader             = "\nReadiness checks:"
	UpgradePlanReadinessItemFmt            = "  - %s\n"
	UpgradePlanReadinessRecommendationFmt  = "    recommendation: %s\n"
	UpgradePlanReadinessNoteFmt            = "    note: %s\n"
	UpgradePlanReadinessNoteMoreFmt        = "    note: ... and %d more\n"
	UpgradePlanSummaryHeader               = "\nSummary:"
	UpgradePlanSummaryFilesToAddFmt        = "  - files to add: %d\n"
	UpgradePlanSummaryFilesToUpdateFmt     = "  - files to update: %d\n"
	UpgradePlanSummaryFilesToRenameFmt     = "  - files to rename: %d\n"
	UpgradePlanSummaryFilesToReviewFmt     = "files to review for removal: %d"
	UpgradePlanSummaryConfigUpdatesFmt     = "  - config updates: %d\n"
	UpgradePlanSummaryMigrationsFmt        = "  - migrations planned: %d\n"
	UpgradePlanSummaryReadinessWarnFmt     = "readiness warnings: %d"
	UpgradePlanSummaryNeedsReviewFmt       = "needs review before apply: %s"
	UpgradePlanSummaryLineFmt              = "  - %s\n"

	// Upgrade readiness-check summaries (keyed by check ID).
	UpgradeReadinessUnrecognizedKeys      = "Config needs review before upgrade."
	UpgradeReadinessUnresolvedPlaceholder = "Config has placeholders that do not resolve from env."
	UpgradeReadinessProcessEnvOverrides   = "Process environment overrides `.agent-layer/.env` values."
	UpgradeReadinessEmptyDotenv           = "Empty `.env` assignments are masking process environment values."
	UpgradeReadinessPathExpansion         = "Some path-like MCP values do not expand cleanly."
	UpgradeReadinessVSCodeStale           = "VS Code generated files may be stale."
	UpgradeReadinessFloatingDeps          = "Some enabled MCP dependencies use floating versions."
	UpgradeReadinessStaleDisabledAgents   = "Disabled-agent generated files are still present."
	UpgradeReadinessMissingRequiredFields = "Config is missing required fields added in a newer version."

	// Upgrade readiness-check recommended actions (keyed by check ID).
	UpgradeReadinessActionUnrecognizedKeys      = "Fix unknown or invalid keys in `.agent-layer/config.toml` (or run `al wizard`) before applying."
	UpgradeReadinessActionUnresolvedPlaceholder = "Set required env values in `.agent-layer/.env` (AL_* keys) or process env, then rerun `al upgrade plan`."
	UpgradeReadinessActionProcessEnvOverrides   = "Align conflicting env values so CI/local runs use the same secrets and URLs."
	UpgradeReadinessActionEmptyDotenv           = "Remove empty assignments or set explicit values in `.agent-layer/.env` to avoid hidden process-env fallback."
	UpgradeReadinessActionPathExpansion         = "Fix MCP command/arg paths that rely on `~` or `${AL_REPO_ROOT}` and currently resolve to invalid paths."
	UpgradeReadinessActionVSCodeStale           = "Run `al sync` before `al upgrade` so generated VS Code files match current config."
	UpgradeReadinessActionFloatingDeps          = "Consider pinning floating version tags (`@latest`, `@next`, `@canary`) in `.agent-layer/config.toml` for reproducible upgrades."
	UpgradeReadinessActionStaleDisabledAgents   = "Remove stale generated files for disabled agents, or re-enable those agents."
	UpgradeReadinessActionMissingRequiredFields = "Run `al wizard` to add missing required fields, or `al upgrade` will apply defaults during migration."

	InitWarnUpdateCheckFailedFmt = "Warning: failed to check for updates: %v\n"
	InitWarnDevBuildFmt          = "Warning: running dev build; latest release is %s\n"
	InitResolveLatestVersionFmt  = "resolve latest version: %w"
	InitLatestVersionMissing     = "latest release check returned an empty version"

	InitTargetRequiresNewerCLIFmt = "the Agent Layer CLI v%s cannot initialize a repository pinned to v%s because the target release templates are not embedded in this executable; run 'al update', verify 'al --version' reports v%s or newer, then retry 'al init' without --version to pin that CLI's version"
	InitTargetOlderThanCLIFmt     = "the Agent Layer CLI v%s cannot initialize a repository pinned to older v%s because only the v%s release templates are embedded in this executable; run 'al init' with the v%s CLI instead"

	InitCreateReleaseValidationRequestFmt = "create release validation request: %w"
	InitValidateReleaseVersionRequestFmt  = "validate requested release v%s: %w"
	InitValidateReleaseVersionStatusFmt   = "validate requested release v%s: unexpected status %s"
	InitReleaseVersionNotFoundFmt         = "requested release v%s not found; check available versions at %s"

	UpdateUse                         = "update"
	UpdateShort                       = "Update the global Agent Layer CLI"
	UpdateDevBuildUnsupported         = "al update is unavailable for development builds; install a release build first"
	UpdateDispatchedCLIUnsupported    = "al update was version-dispatched by an older global CLI; update that installation directly with `brew upgrade conn-castle/tap/agent-layer` for Homebrew, or rerun the official al-install.sh command for a script installation"
	UpdateResolveExecutableErrFmt     = "resolve running Agent Layer executable: %w"
	UpdateResolveExecutableLinkErrFmt = "resolve running Agent Layer executable symlink: %w"
	UpdateHomebrewPrefixErrFmt        = "the running Agent Layer executable appears Homebrew-managed, but Homebrew could not identify its formula: %w"
	UpdateHomebrewPrefixMalformedFmt  = "`brew --prefix conn-castle/tap/agent-layer` did not print an absolute formula prefix path; output: %q"
	UpdateHomebrewOwnershipMismatch   = "the running Agent Layer executable is in a Homebrew Cellar but is not owned by the active conn-castle/tap/agent-layer formula; refusing to overwrite a Homebrew-managed keg"
	UpdateScriptLayoutErrFmt          = "cannot derive an install prefix from executable %q; expected <prefix>/bin/al"
	UpdateHomebrewStart               = "Updating the Homebrew installation..."
	UpdateScriptStartFmt              = "Updating the script installation at %s...\n"
	UpdateHomebrewRunErrFmt           = "update Agent Layer with Homebrew: %w"
	UpdateScriptRunErrFmt             = "update Agent Layer with al-install.sh: %w"
	UpdateInstallerRequestErrFmt      = "create Agent Layer installer request: %w"
	UpdateInstallerDownloadErrFmt     = "download Agent Layer installer: %w"
	UpdateInstallerStatusErrFmt       = "download Agent Layer installer: unexpected status %s"
	UpdateInstallerTooLarge           = "download Agent Layer installer: response exceeds size limit"
	UpdateInstallerTempErrFmt         = "create temporary Agent Layer installer: %w"
	UpdateInstallerWriteErrFmt        = "write temporary Agent Layer installer: %w"
	UpdateInstallerCloseErrFmt        = "close temporary Agent Layer installer: %w"
	UpdateInstalledVersionEmpty       = "installed CLI reported an empty version"
	UpdateInstalledVersionInvalidFmt  = "installed CLI reported an invalid version %q: %w"
	UpdateInstalledVersionWarnFmt     = "Warning: could not determine installed CLI version: %v\n"
	UpdateCompleteFmt                 = "Agent Layer CLI update complete: %s -> %s. Repository pins are unchanged; run `al upgrade plan` in each initialized repository.\n"

	UpdateUpgradeBlock = "Upgrade:\n  1) Update the global CLI:\n     al update\n  2) Upgrade this repo:\n     al upgrade plan\n     al upgrade"
	UpdateSafetyBlock  = "Safety:\n  - Back up local changes before upgrading.\n  - `al upgrade` is the recommended default path.\n  - Non-interactive managed-only apply: `al upgrade --yes --apply-managed-updates`.\n  - Include memory updates/deletions only when explicitly selected with apply flags.\n  - Keep secrets only in `.agent-layer/.env` (AL_* keys) or process environment; do not commit generated files with resolved secrets."
	// UpdateSilenceBlock tells users how to permanently turn off the recurring update warning.
	// It is intentionally appended only to InitWarnUpdateAvailableFmt (the warning shown on
	// `al sync` and `al <client>` runs) and not to the shared blocks, because `al doctor`
	// always checks for updates regardless of version_update_on_sync.
	UpdateSilenceBlock         = "Silence:\n  - To stop this warning, set `version_update_on_sync = false` under `[warnings]` in `.agent-layer/config.toml`."
	InitWarnUpdateAvailableFmt = "Warning: agent-layer update available: %s (current %s)\n\n" + UpdateUpgradeBlock + "\n\n" + UpdateSafetyBlock + "\n\n" + UpdateSilenceBlock + "\n"

	// CompletionUse is the completion command usage.
	CompletionUse                 = "completion [bash|zsh|fish]"
	CompletionShort               = "Generate shell completion scripts"
	CompletionInstall             = "Install the completion script for the specified shell"
	CompletionUnsupportedShellFmt = "unsupported shell %q (supported: bash, zsh, fish)"

	CompletionCreateDirErrFmt   = "create completion dir: %w"
	CompletionWriteFileErrFmt   = "write completion file: %w"
	CompletionInstalledFmt      = "Installed %s completion to %s\n"
	CompletionBashNote          = "Bash completion requires bash-completion to be enabled in your shell."
	CompletionFishNote          = "Restart fish or open a new terminal to enable completions."
	CompletionZshNoteFmt        = "Add this to your .zshrc before compinit:\n  fpath=(%s $fpath)"
	CompletionResolveHomeErrFmt = "resolve home dir: %w"

	// PromptYesDefaultFmt formats yes/no prompts with yes as default.
	PromptYesDefaultFmt   = "%s [Y/n]: "
	PromptNoDefaultFmt    = "%s [y/N]: "
	PromptInvalidResponse = "invalid response %q"
	PromptRetryYesNo      = "Please enter y or n."

	// WizardUse is the wizard command name.
	WizardUse                    = "wizard"
	WizardShort                  = "Interactive setup wizard (run in the main checkout for linked Git worktrees)"
	WizardLong                   = "Run the interactive setup wizard for this repository."
	WizardRequiresTerminal       = "wizard requires an interactive terminal"
	WizardProfileFlagHelp        = "Run wizard in non-interactive profile mode using a profile config TOML file"
	WizardProfileYesFlagHelp     = "Apply profile-mode changes; without this flag profile mode prints a rewrite preview only"
	WizardAnswersFlagHelp        = "Run wizard with a deterministic JSON answer file"
	WizardCleanupBackupsFlagHelp = "Delete wizard backups from .agent-layer/state/wizard-backups/ and legacy .bak locations"
	WizardCleanupBackupsHeader   = "Removed wizard backup files:"
	WizardCleanupBackupsPathFmt  = "  - %s\n"
	WizardCleanupBackupsNone     = "No wizard backup files found."

	AntigravityUse                      = "agy"
	AntigravityShort                    = "Sync and launch Antigravity"
	AntigravityLong                     = "Sync project state for the Antigravity client (writes .agy/antigravity-cli/settings.json and mcp_config.json) and launch `agy --gemini_dir=<repo>/.agy`.\n\nThe launcher sets AGY_CLI_DISABLE_AUTO_UPDATE=1 so the pinned agy binary is not silently upgraded under Agent Layer. Requires `agy` (>= 1.0.0) on PATH. Run `al probe agy` to verify the install."
	ClientsAntigravityRelativeRootFmt   = "antigravity requires an absolute project root; got %s"
	ClientsAntigravityBinaryNotFoundFmt = "antigravity launcher requires `agy` on PATH: %w (install Antigravity from https://antigravity.google and ensure `agy` is on PATH)"

	ClaudeUse   = "claude"
	ClaudeShort = "Sync and launch Claude Code CLI"

	CodexUse   = "codex"
	CodexShort = "Sync and launch Codex CLI"

	VSCodeUse   = "vscode"
	VSCodeShort = "Sync and launch VS Code"

	NoSyncInvalidFmt = "invalid value for --no-sync: %q"
	QuietInvalidFmt  = "invalid value for --quiet: %q"

	InspectShort              = "Inspect effective instructions, skills, and User Config offline"
	InspectJSONFlag           = "Print the effective configuration as JSON"
	InspectRenderedFlag       = "Print the AGENTS.md content that sync would generate"
	InspectVersionMismatchFmt = "Warning: offline preview uses al %s, but al sync selects %s. Generated instructions may differ.\n"
	InspectDispatchHintFmt    = "%w. To inspect a dispatch conversation, use `al dispatch inspect <handle>`"

	ProbeUse                       = "probe"
	ProbeShort                     = "Run client capability probes"
	ProbeLong                      = "Run a client capability probe and emit JSON. Probes confirm what a client actually does at runtime (permissions, MCP, instruction/skill visibility) so Agent Layer can detect upstream behavior drift."
	ProbeAntigravityUse            = "agy"
	ProbeAntigravityShort          = "Probe Antigravity capabilities"
	ProbeAntigravityLong           = "Run `agy` against a sealed probe workspace under " + projectpaths.Working + "/probe-antigravity-<ts>-<suffix>/ and report observed capabilities as JSON.\n\nThe command requires `agy` on PATH and a 45s execution deadline plus bounded process cleanup (exit code 124 on timeout). On success the JSON is written to stdout; on agy exiting non-zero or returning an unreadable log the JSON is still written but the CLI exits non-zero so scripts can detect failure. Probe artifacts (workspace/, agycfg/, stdout.txt, stderr.txt) persist in the probe workspace for review."
	ProbeAntigravityNonZeroExitFmt = "antigravity probe failed (exit code %d): %s"
	ProbeGrokUse                   = "grok"
	ProbeGrokShort                 = "Probe Grok capabilities"
	ProbeGrokLong                  = "Run `grok` against a sealed probe workspace under " + projectpaths.Working + "/probe-grok-<ts>-<suffix>/ and report observed capabilities as JSON.\n\nThe command requires `grok` on PATH and a 45s execution deadline plus bounded process cleanup (exit code 124 on timeout). On success the JSON is written to stdout; on grok exiting non-zero the JSON is still written but the CLI exits non-zero so scripts can detect failure. Probe artifacts persist in the probe workspace for review."
	ProbeGrokNonZeroExitFmt        = "grok probe failed (exit code %d): %s"

	DispatchUse                          = "dispatch"
	DispatchShort                        = "Run asynchronous headless agent conversations"
	DispatchLong                         = "Discover targets, read subscription quota, or start, wait for, inspect, read output from, continue, and cancel asynchronous agent conversations. Every successful command emits one JSON object; completed results are durable Markdown files. In linked Git worktrees, conversations run in the worktree while durable dispatch records and shared provider homes live in the main checkout; wait, inspect, output, and cancel work from any checkout, while continue stays anchored to the original worktree."
	DispatchAgentFlag                    = "Exact target agent"
	DispatchModelFlag                    = "Exact provider model"
	DispatchReasoningEffortFlag          = "Exact provider reasoning effort"
	DispatchSkillFlag                    = "Portable Agent Layer skill name to invoke in the target"
	DispatchAllowSkillFlag               = "Repository skill name to allow in this session (repeatable; mutually exclusive with --no-skills)"
	DispatchNoSkillsFlag                 = "Disable all configured repository skills for this session (mutually exclusive with --allow-skill)"
	DispatchRoleFlag                     = "Caller-defined workflow role retained as dispatch evidence"
	DispatchMaxDepthFlag                 = "Maximum nested dispatch depth cap for this conversation (positive integer; tighten-only)"
	DispatchReservationFlag              = "Reservation handle from al dispatch reserve to launch at most once"
	DispatchContinueReservationFlag      = "Reservation invocation ID from al dispatch reserve --continue to launch at most once"
	DispatchReserveContinueFlag          = "Existing conversation handle to reserve the next continuation invocation for"
	DispatchMCPConfigFlag                = "Path to JSON file defining session-scoped stdio MCP servers (repeatable)"
	DispatchSandboxFlag                  = "Where the provider runs: host (default) or isolated (hardened local Docker container with no workspace access)"
	DispatchContinueSandboxFlag          = "Assert the conversation's sandbox (host or isolated); a continuation always keeps the sandbox it started with"
	DispatchForkSandboxFlag              = "Assert the source conversation's sandbox (host or isolated); a fork always inherits the source sandbox"
	DispatchReserveShort                 = "Reserve a named invocation for one later start or continuation"
	DispatchReserveLong                  = "Durably create an invocation in the \"reserved\" state without launching anything, and write its handle and invocation ID as one JSON object.\n\nWithout --continue, allocates a new conversation handle to launch with `al dispatch start --reservation <handle>`. With --continue <handle>, reserves the next continuation invocation of that existing conversation to launch with `al dispatch continue --reservation <invocation-id>`, returning any unexpired pending continuation reservation idempotently. A repeated launch errors without launching anything. Unstarted reservations expire after dispatch.reservation_expiry_days (default 7)."
	DispatchOptionsUse                   = "options"
	DispatchOptionsShort                 = "List available dispatch agents and override options"
	DispatchOptionsLong                  = "Write one JSON object describing each dispatch agent's availability, configured defaults, and supported model and reasoning-effort overrides, plus the sandboxes this host supports. Use al inspect --json to list effective instructions and skills."
	DispatchWaitShort                    = "Wait for a terminal state or bounded-wait expiry"
	DispatchWaitLong                     = "Block until the selected invocation reaches a terminal state (default) or confirmed termination, or until the bounded wait expires.\n\nExpiry reports the current observation and condition_met=false without changing the invocation. An invocation ID never follows a later continuation; a handle is resolved once.\n\nThe terminal states are \"completed\", \"failed\", and \"cancelled\". Cancelled is not proof of termination. Inspect and output retrieve evidence without waiting."
	DispatchPromptOrSkillRequired        = "`al dispatch` requires prompt text, --skill, or both"
	DispatchUnknownTargetFmt             = "unknown `al dispatch` target %q (supported: codex, claude, antigravity, grok, muse)"
	DispatchMissingSkillFmt              = "`al dispatch` skill %q was not found in .agent-layer/skills"
	DispatchMissingSkillProjectionFmt    = "`al dispatch` skill %q is not synced for %s (missing %s); run al sync"
	DispatchSkillProjectionNotRegularFmt = "`al dispatch` skill projection %s is not a regular file (mode %s); refusing to follow symlink or special file"
	DispatchRunSyncFailedFmt             = "`al dispatch` sync failed: %v"
	DispatchRunSyncCleanupFailedFmt      = "`al dispatch` generated sync outputs succeeded, but post-write lock cleanup failed: %v"

	CopilotUse   = "copilot"
	CopilotShort = "Sync and launch GitHub Copilot CLI"

	GrokUse   = "grok"
	GrokShort = "Sync and launch Grok Build CLI"

	McpPromptsUse        = "mcp-prompts"
	McpPromptsShort      = "Start the MCP prompt server (deprecated)"
	McpPromptsDeprecated = "al mcp-prompts is deprecated: skills are now synced natively. Run 'al sync' to update."

	ClientsExecLookupErrorFmt            = "%[1]s launcher requires `%[1]s` on PATH: %w"
	ClientsExecHandoffErrorFmt           = "%s exec handoff failed: %w"
	ClientsVSCodeExitErrorFmt            = "vscode exited with error: %w"
	ClientsVSCodeCodeNotFoundFmt         = "vscode preflight failed: 'code' command not found on PATH: %w"
	ClientsVSCodeManagedBlockConflictFmt = "vscode preflight failed: managed settings block conflict in %s (%s); run `al sync` to repair `.vscode/settings.json`"

	HerdRProviderHomeInvalid           = "provider home is not absolute or provider has no home override"
	ClientsCodexHomeWarningFmt         = "Warning: CODEX_HOME is set to %s; expected %s\n"
	ClientsCodexHomeEnsureFailedFmt    = "prepare repo-local CODEX_HOME %s: %w"
	ClientsCodexHomeNotDirectoryFmt    = "repo-local CODEX_HOME %s exists but is not a directory; move it aside or set agents.codex.local_config_dir = false"
	ClientsClaudeConfigDirWarningFmt   = "Warning: CLAUDE_CONFIG_DIR is set to %s; expected %s\n"
	ClientsGrokHomeWarningFmt          = "Warning: GROK_HOME is set to %s; expected %s\n"
	ClientsMuseSessionsDirWarningFmt   = "Warning: MUSE_SESSIONS_DIR is set to %s; expected %s\n"
	ClientsMuseDataDirEnsureFailedFmt  = "prepare repo-local Muse data directory %s: %w"
	ClientsWorktreeHomeRedirectWarning = "Warning: redirecting worktree %s=%s to main checkout %s\n"
	LinkedWorktreeNoticeFmt            = "Linked Git worktree: using .agent-layer/ config and shared state from main checkout %s"
	LinkedWorktreeNoticeWithConfigFmt  = "Linked Git worktree: using .agent-layer/ config and shared state from main checkout %s (inactive .agent-layer/config.toml in this worktree is ignored until merged)"
	LinkedWorktreeMutationRefusedFmt   = "`al %s` cannot modify .agent-layer/ configuration from a linked Git worktree; run it in the main checkout: %s"
)

// Skill import command messages.
const (
	// SkillsUse is the skills command name.
	SkillsUse   = "skills"
	SkillsShort = "Manage Git-backed Agent Skill imports"
	SkillsLong  = `Manage Agent Skills imported from Git repositories.

Imported skills live in .agent-layer/skills-imported/<skill-name>/ and are
projected through ordinary 'al sync' alongside .agent-layer/skills/. Recorded
upstream state lives in .agent-layer/skills.lock.json.

Add, pull, reset, push, and diff (when a requested side is remote) contact
remote repositories. Remove also contacts a remote when its block retains a
positive selector; removing the last positive selector stays local. Status,
resolve, 'al sync', and agent launch stay local.

In linked Git worktrees, read-only 'status' and 'diff' inspect the main
checkout's configuration; mutating subcommands must be run in the main checkout.`

	SkillsAddUse   = "add <repository> <selector>..."
	SkillsAddShort = "Import skills from a Git repository"
	SkillsAddLong  = `Import one or more skills from a Git repository.

Selectors are repository-relative skill directory paths. A selector may use a
path wildcard, and a selector prefixed with '!' excludes matches within the
same import block. Every selector added in one invocation shares the block
policy given by the flags, so adding a selector with a different policy creates
a separate block.

'al skills add' never searches, recommends, or previews skills. It prompts
before changing project configuration; pass --yes for non-interactive use.`

	SkillsRemoveUse   = "remove <repository> <selector>"
	SkillsRemoveShort = "Remove one configured import selector"
	SkillsRemoveLong  = `Remove one configured positive or exclusion selector and recompute the desired
set. Existing members retain their independent lock entries; newly revealed
members are imported from the source's current resolved target.

Skills still matched by another selector remain managed. A clean imported
directory that leaves the desired set is deleted; a modified one is preserved
and reported so you can adopt or delete it explicitly. The command prompts
before changing project configuration; pass --yes for non-interactive use.`

	SkillsStatusUse   = "status"
	SkillsStatusShort = "Report local imported-skill state"
	SkillsStatusLong  = `Report imported-skill state from local files only. This command performs no
network or Git fetch.

Use --all to expand the summary into one entry per resolved skill plus the
configured exclusion selectors. A skill with an active matching conflict
workspace is reported as conflicted; --all includes that workspace path.`

	SkillsDiffUse   = "diff <name>"
	SkillsDiffShort = "Show a Git diff between two live skill sides"
	SkillsDiffLong  = `Compare two live sides of one imported skill and print an ordinary Git unified
diff.

Supported sides are base (the locked source tree), local (the live imported
tree), upstream (the current configured source target), and destination (the
current configured push destination tree). Defaults are local to upstream.
Fetch runs only for sides that require it. Identical trees produce no output.
For a pinned import, upstream is the current ref tip even though ordinary pull
does not follow that tip until the configured ref changes.

The destination side requires a writable import whose configured branch exists.
An absent skill path on that branch is treated as an empty tree.`

	SkillsDiffFromFlag = "Source side: base, local, upstream, or destination"
	SkillsDiffToFlag   = "Destination side: base, local, upstream, or destination"

	SkillsPullUse   = "pull"
	SkillsPullShort = "Fetch and reconcile configured skill sources"
	SkillsPullLong  = `Fetch every configured source, reconcile it with local content, update recorded
state, and project the results.

Tracked imports advance to current source targets. Pinned imports stay at
their locked commits unless the configured ref itself changed. Local edits are
merged against the locked upstream tree and are never overwritten. A conflict
leaves a Git workspace under ` + projectpaths.Worktrees + `/skill-conflicts/<name>/ for
'al skills resolve'; it fails only that skill.

'al skills pull' never commits or pushes upstream.`

	SkillsResolveUse   = "resolve <name>"
	SkillsResolveShort = "Finish a conflicted skill pull or push"
	SkillsResolveLong  = `Apply the staged Git index of a conflict workspace left by a conflicted
'al skills pull' or 'al skills push'.

Resolve the merge with ordinary git commands in the workspace path printed by
the failed operation, git add the result, then run this command with the exact
skill name. Resolve uses the staged index only: unmerged or unstaged tracked
changes are refused, and untracked mergetool files are ignored. It validates
the tree and that recorded lock and configuration still match.

A pull resolution applies the staged tree and advances the recorded upstream
lock. A push resolution applies the staged tree locally and records the
destination head that was reconciled as the publication checkpoint without
moving the source lock; rerun 'al skills push' afterwards. Successful resolve
removes the workspace and projects the imported skill. It does not fetch,
prompt, commit, or push.`

	SkillsResetUse   = "reset <name>"
	SkillsResetShort = "Discard one imported skill's local edits"
	SkillsResetLong  = `Permanently discard one imported skill's local edits and replace its tree and
lock entry with the current configured upstream version.

Exactly one imported skill name is required. Reset does not reconcile wildcard
membership, retire other skills, inspect version-control status, or create a
commit, stash, copy, or backup. Preserve any edits you want to keep yourself
before running this command. A pinned branch is deliberately repinned to its
current resolved commit; ordinary pull leaves that new pin fixed. The command
prompts before discarding edits; pass --yes for non-interactive use.`

	SkillsPushUse   = "push"
	SkillsPushShort = "Contribute local skill changes to configured destinations"
	SkillsPushLong  = `Publish local imported-skill changes to each block's configured write
destination.

Blocks with write_policy = "none" (the default) are skipped. Changes for one
destination repository and branch are committed and pushed together. Agent
Layer never force-pushes, never generates a branch name, and never falls back
to another destination or mode. A destination merge conflict leaves the same
kind of Git workspace as pull; finish it with 'al skills resolve' and rerun
push. The command prompts before publishing; pass --yes for non-interactive
use.

'al skills push' never pulls first.`

	SkillsRefFlag            = "Source branch, tag, or commit (default: the repository's default branch)"
	SkillsTrackingFlag       = "Tracking mode: tracked or pinned (default: tracked for branches, pinned for tags and commits)"
	SkillsWriteFlag          = "Write policy: none, branch, or direct"
	SkillsPushRepositoryFlag = "Destination repository for upstream writes (default: the source repository)"
	SkillsPushBranchFlag     = "Destination branch, required when --write=branch"
	SkillsAllFlag            = "Expand the summary into one entry per resolved skill and exclusion"
	SkillsYesFlag            = "Confirm the mutation without prompting"
	SkillsUserConfigFlag     = "Manage machine-level User Config ($XDG_CONFIG_HOME/agent-layer/) instead of the current repository"
	SkillsAddConfirmFmt      = "Import selectors %s from %s and update project configuration?"
	SkillsRemoveConfirmFmt   = "Remove selector %s from %s and update project configuration?"
	SkillsResetConfirmFmt    = "Permanently discard local edits to imported skill %q?"
	SkillsPushConfirm        = "Publish local changes to every configured writable skill destination?"

	SkillsNonInteractiveRequiresYesFmt = "al skills %s requires --yes outside a terminal"
	SkillsConfirmationDeclinedFmt      = "al skills %s confirmation declined"

	// SkillsOperationFailedFmt reports a failed or partially failed operation.
	SkillsOperationFailedFmt = "al skills %s did not complete successfully"
)

// Instruction import command messages.
const (
	// InstructionsUse is the instructions command name.
	InstructionsUse   = "instructions"
	InstructionsShort = "Manage Git-backed instruction imports"
	InstructionsLong  = "Manage Git-backed regular Markdown instructions using the skills lifecycle. Each import selects one exact file and declares a globally unique numeric order. Local files remain in .agent-layer/instructions; imports live in .agent-layer/instructions-imported. Pass --user-config to manage machine-level User Config. Sync and status are offline."

	InstructionsAddUse    = "add <repository> <path.md>"
	InstructionsAddShort  = "Import an instruction from a Git repository"
	InstructionsAddLong   = "Import one exact regular Markdown file. --order is required and must be nonnegative and globally unique across imported and local instructions; zero and gaps are valid. Wildcards and exclusions are unsupported. Uses the skills ref, tracking, write and push defaults."
	InstructionsOrderFlag = "Required nonnegative instruction order; zero is valid"

	InstructionsRemoveUse   = "remove <repository> <path.md>"
	InstructionsRemoveShort = "Remove one configured instruction import"
	InstructionsRemoveLong  = "Remove one exact instruction import and its order block. Local modifications block removal; inspect diff and explicitly reset first when needed. Local-only instructions remain untouched."

	InstructionsStatusUse   = "status"
	InstructionsStatusShort = "Report local imported-instruction state"
	InstructionsStatusLong  = "Inspect instruction imports and conflicts offline, without fetching or changing files. --all includes clean imports."
	InstructionsAllFlag     = "Expand the summary into one entry per resolved instruction"

	InstructionsDiffUse   = "diff <name>"
	InstructionsDiffShort = "Show a Git diff between two live instruction sides"
	InstructionsDiffLong  = `Compare two live sides of one imported instruction and print an ordinary Git
unified diff.

Supported sides are base (the locked source tree), local (the live imported
tree), upstream (the current configured source target), and destination (the
current configured push destination tree). Defaults are local to upstream.
Fetch runs only for sides that require it. Identical trees produce no output.
For a pinned import, upstream is the current ref tip even though ordinary pull
does not follow that tip until the configured ref changes.

The destination side requires a writable import whose configured branch exists.
An absent instruction path on that branch is treated as an empty tree.`

	InstructionsPullUse   = "pull"
	InstructionsPullShort = "Fetch and reconcile configured instruction sources"
	InstructionsPullLong  = `Fetch every configured source, reconcile it with local content, update recorded
state, and project the results.

Tracked imports advance to current source targets. Pinned imports stay at
their locked commits unless the configured ref itself changed. Local edits are
merged against the locked upstream tree and are never overwritten. A conflict
leaves a Git workspace under ` + projectpaths.Worktrees + `/skill-conflicts/<name>/ for
'al instructions resolve'; it fails only that instruction.

'al instructions pull' never commits or pushes upstream.`

	InstructionsResolveUse   = "resolve <name>"
	InstructionsResolveShort = "Finish a conflicted instruction pull or push"
	InstructionsResolveLong  = `Apply the staged Git index of a conflict workspace left by a conflicted
'al instructions pull' or 'al instructions push'.

Resolve the merge with ordinary git commands in the workspace path printed by
the failed operation, git add the result, then run this command with the exact
instruction filename. Resolve uses the staged index only: unmerged or unstaged
tracked changes are refused, and untracked mergetool files are ignored. It
validates the file and that recorded lock and configuration still match.

A pull resolution applies the staged file and advances the recorded upstream
lock. A push resolution applies the staged file locally and records the
destination head that was reconciled as the publication checkpoint without
moving the source lock; rerun 'al instructions push' afterwards. Successful
resolve removes the workspace and projects the imported instruction. It does
not fetch, prompt, commit, or push.`

	InstructionsResetUse   = "reset <name>"
	InstructionsResetShort = "Discard one imported instruction's local edits"
	InstructionsResetLong  = `Permanently discard one imported instruction's local edits and replace its file
and lock entry with the current configured upstream version.

Exactly one imported instruction filename is required. Reset does not retire
other instructions, inspect version-control status, or create a commit, stash,
copy, or backup. Preserve any edits you want to keep yourself before running
this command. A pinned branch is deliberately repinned to its current resolved
commit; ordinary pull leaves that new pin fixed. The command prompts before
discarding edits; pass --yes for non-interactive use.`

	InstructionsPushUse   = "push"
	InstructionsPushShort = "Contribute local instruction changes to configured destinations"
	InstructionsPushLong  = `Publish local imported-instruction changes to each block's configured write
destination.

Blocks with write_policy = "none" (the default) are skipped. Changes for one
destination repository and branch are committed and pushed together. Agent
Layer never force-pushes, never generates a branch name, and never falls back
to another destination or mode. A destination merge conflict leaves the same
kind of Git workspace as pull; finish it with 'al instructions resolve' and
rerun push. The command prompts before publishing; pass --yes for
non-interactive use.

'al instructions push' never pulls first.`

	InstructionsAddConfirmFmt    = "Import instruction %s from %s and update project configuration?"
	InstructionsRemoveConfirmFmt = "Remove instruction %s from %s and update project configuration?"
	InstructionsResetConfirmFmt  = "Permanently discard local edits to imported instruction %q?"
	InstructionsPushConfirm      = "Publish local changes to every configured writable instruction destination?"

	InstructionsNonInteractiveRequiresYesFmt = "al instructions %s requires --yes outside a terminal"
	InstructionsConfirmationDeclinedFmt      = "al instructions %s confirmation declined"

	// InstructionsOperationFailedFmt reports a failed or partially failed operation.
	InstructionsOperationFailedFmt = "al instructions %s did not complete successfully"
)

package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitrepo"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/launchers"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/projection"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

// Result holds the outcome of a sync operation.
type Result struct {
	Warnings    []warnings.Warning
	AllWarnings []warnings.Warning
}

// Run regenerates all configured outputs for the repo.
//
// The combined skill-source snapshot is loaded inside the project lock so an
// `al skills` mutation running concurrently can never be observed half-applied.
// Returns any sync-time warnings and an error if sync failed.
func Run(root string) (*Result, error) {
	return RunContext(context.Background(), root)
}

// RunContext regenerates configured outputs unless ctx is canceled.
func RunContext(ctx context.Context, root string) (*Result, error) {
	return RunForWorkspaceContext(ctx, root, root)
}

// RunForWorkspaceContext regenerates configured outputs for workspaceRoot using
// configuration, secrets, and locks from configRoot unless ctx is canceled.
func RunForWorkspaceContext(ctx context.Context, configRoot, workspaceRoot string) (*Result, error) {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	return RunWithSystemFSForWorkspaceContext(ctx, RealSystem{}, os.DirFS(configRoot), configRoot, workspaceRoot)
}

// EnsureForWorkspaceContext loads sources under configRoot's project lock and
// syncs workspaceRoot on first use in a linked worktree, or on every call in
// the main checkout.
func EnsureForWorkspaceContext(ctx context.Context, configRoot, workspaceRoot string) (*Result, error) {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	sys := RealSystem{}
	return withProjectSyncLockContext(ctx, sys, configRoot, func() (*Result, error) {
		project, err := loadSourcesLockedForWorkspaceWithEnv(ctx, sys, os.DirFS(configRoot), configRoot, workspaceRoot, nil, nil)
		if err != nil {
			return nil, err
		}
		return ensureLockedProjectForWorkspaceContext(ctx, sys, configRoot, workspaceRoot, project)
	})
}

// RunWithSystemFS loads the combined source snapshot from fsys inside the
// project lock and runs sync with the provided System.
// sys provides OS operations for sync writers; fsys must be rooted at repo root.
func RunWithSystemFS(sys System, fsys fs.FS, root string) (*Result, error) {
	return RunWithSystemFSForWorkspaceContext(context.Background(), sys, fsys, root, root)
}

// RunWithSystemFSForWorkspaceContext acquires configRoot's project lock, loads
// sources from fsys (rooted at configRoot), and projects outputs for
// workspaceRoot.
func RunWithSystemFSForWorkspaceContext(ctx context.Context, sys System, fsys fs.FS, configRoot, workspaceRoot string) (*Result, error) {
	if sys == nil {
		return nil, fmt.Errorf(messages.SyncSystemRequired)
	}
	if fsys == nil {
		return nil, fmt.Errorf(messages.SyncConfigFSRequired)
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	return withProjectSyncLockContext(ctx, sys, configRoot, func() (*Result, error) {
		project, err := loadSourcesLockedForWorkspaceWithEnv(ctx, sys, fsys, configRoot, workspaceRoot, nil, nil)
		if err != nil {
			return nil, err
		}
		return runWithProjectLockedForWorkspaceContext(ctx, sys, configRoot, workspaceRoot, project, false)
	})
}

// RunLockedProject regenerates outputs from an already loaded project while
// the caller holds the project lock. It lets launch and dispatch pipelines use
// one canonical source snapshot for validation and every derived projection.
func RunLockedProject(sys System, root string, project *config.ProjectConfig) (*Result, error) {
	if project == nil {
		return nil, fmt.Errorf(messages.SyncProjectRequired)
	}
	return RunLockedProjectForWorkspace(sys, root, project.EffectiveWorkspaceRoot(), project)
}

// RunLockedProjectForWorkspace regenerates outputs for workspaceRoot using
// configRoot's already-loaded project while the caller holds configRoot's
// project lock.
func RunLockedProjectForWorkspace(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) (*Result, error) {
	ws, err := normalizeLockedProjectInputs(sys, configRoot, workspaceRoot, project)
	if err != nil {
		return nil, err
	}
	return runWithProjectLockedForWorkspaceContext(context.Background(), sys, configRoot, ws, project, false)
}

// EnsureLockedProjectForWorkspace ensures generated outputs exist for
// workspaceRoot while the caller holds configRoot's project lock.
//
// In the main checkout (configRoot == workspaceRoot), this always runs full
// workspace sync. In a linked Git worktree (configRoot != workspaceRoot), full
// sync runs automatically only when the worktree has not yet completed an
// initial sync, preserving .gitignore when Git already ignores its outputs.
// Once synced, subsequent launches and dispatches run read-only
// preflights and warning collection without rewriting tracked .gitignore or
// workspace-root projections. Explicit `al sync` uses RunForWorkspaceContext
// to refresh a linked worktree on demand.
func EnsureLockedProjectForWorkspace(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) (*Result, error) {
	return ensureLockedProjectForWorkspaceContext(context.Background(), sys, configRoot, workspaceRoot, project)
}

func ensureLockedProjectForWorkspaceContext(ctx context.Context, sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) (*Result, error) {
	ws, err := normalizeLockedProjectInputs(sys, configRoot, workspaceRoot, project)
	if err != nil {
		return nil, err
	}
	linked := isLinkedWorktreeRoots(configRoot, ws)
	if linked {
		synced, err := isLinkedWorktreeSynced(sys, configRoot, ws)
		if err != nil {
			return nil, err
		}
		if synced {
			if err := runReadOnlyPreflights(configRoot, ws, project); err != nil {
				return nil, err
			}
			var extra []warnings.Warning
			stampWriteFailed := false
			recorded, hasStamp, stampReadErr := readLinkedWorktreeSyncStamp(sys, configRoot, ws)
			currentUserFP := linkedWorktreeUserSyncFingerprint(project)
			// Reconcile managed instructions and skills whenever prior User Config
			// state is unknown (missing, unreadable, or malformed stamp) or changed,
			// so stale personal instructions/skills never survive a cleared stamp or
			// an isolated launch (e.g. AL_NO_USER_CONFIG=1).
			if stampReadErr != nil || !hasStamp || !recorded.userKnown || recorded.user != currentUserFP {
				if err := refreshLinkedWorktreeUserConfig(ctx, sys, configRoot, ws, project); err != nil {
					return nil, err
				}
				if stampReadErr == nil {
					updatedStamp := linkedWorktreeSyncStamp{
						project:   recorded.project,
						user:      currentUserFP,
						userKnown: true,
					}
					if !hasStamp {
						updatedStamp.project = ""
					}
					if err := writeLinkedWorktreeSyncStamp(sys, configRoot, ws, updatedStamp); err != nil {
						stampWriteFailed = true
						extra = append(extra, linkedWorktreeSyncStampWarning(configRoot, err))
					}
				}
			}
			if !stampWriteFailed {
				if w := checkLinkedWorktreeSyncStale(sys, configRoot, ws, project); w != nil {
					extra = append(extra, *w)
				}
			}
			return collectPostSyncResult(sys, configRoot, ws, project, true, extra)
		}
	}
	return runWithProjectLockedForWorkspaceContext(ctx, sys, configRoot, ws, project, linked)
}

// refreshLinkedWorktreeUserConfig updates only instruction shims and skill
// roots in workspaceRoot when machine-level User Config changed, leaving
// unrelated worktree files (.gitignore, MCP configs, client settings) untouched.
// Before writing, it verifies Git ignore coverage for every managed projection
// path so newly introduced personal skills cannot appear as untracked files.
func refreshLinkedWorktreeUserConfig(ctx context.Context, sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) error {
	agents := project.Config.Agents
	sharedSkills := config.SharedAgentSkillsEnabled(agents)
	claudeEnabled := config.IsAgentEnabled(agents.Claude.Enabled)
	claudeVSCodeEnabled := config.IsAgentEnabled(agents.ClaudeVSCode.Enabled)

	checkPaths := []string{agentInstructionsPath, ClaudeInstructionsPath, copilotInstructionsPath}
	if sharedSkills || claudeEnabled || claudeVSCodeEnabled {
		skills, err := validateProjectionSkills(project.Skills)
		if err != nil {
			return err
		}
		if sharedSkills {
			checkPaths = append(checkPaths, skillProjectionPaths(agentSkillsPath, skills, false)...)
		}
		if claudeEnabled || claudeVSCodeEnabled {
			checkPaths = append(checkPaths, skillProjectionPaths(claudeSkillsPath, skills, sharedSkills)...)
		}
	}
	if err := verifyUserConfigGitignoreCoverage(ctx, workspaceRoot, checkPaths, true); err != nil {
		return err
	}

	steps := []func() error{
		func() error {
			return writeInstructionShimsForWorkspace(sys, configRoot, workspaceRoot, project.Instructions)
		},
	}
	if sharedSkills && (claudeEnabled || claudeVSCodeEnabled) {
		steps = append(steps, func() error { return writeLinkedSkillRoots(sys, workspaceRoot, project.Skills) })
	} else {
		if sharedSkills {
			steps = append(steps, func() error { return WriteAgentSkills(sys, workspaceRoot, project.Skills) })
		}
		if claudeEnabled || claudeVSCodeEnabled {
			steps = append(steps, func() error { return WriteClaudeSkills(sys, workspaceRoot, project.Skills) })
		}
	}
	return runStepsContext(ctx, steps)
}

func normalizeLockedProjectInputs(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) (string, error) {
	if sys == nil {
		return "", fmt.Errorf(messages.SyncSystemRequired)
	}
	if project == nil {
		return "", fmt.Errorf(messages.SyncProjectRequired)
	}
	if workspaceRoot == "" {
		workspaceRoot = project.EffectiveWorkspaceRoot()
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	return workspaceRoot, nil
}

func runReadOnlyPreflights(configRoot, workspaceRoot string, project *config.ProjectConfig) error {
	if err := versiondispatch.ValidateDevelopmentExecutableForRoots(configRoot, workspaceRoot); err != nil {
		return err
	}
	if _, err := canonicalHerdRDevelopmentExecutable(configRoot, workspaceRoot); err != nil {
		return err
	}
	return preflightMuseApprovals(project)
}

func runWithProjectLocked(sys System, root string, project *config.ProjectConfig) (*Result, error) {
	workspaceRoot := root
	if project != nil && project.WorkspaceRoot != "" {
		workspaceRoot = project.WorkspaceRoot
	}
	return runWithProjectLockedForWorkspaceContext(context.Background(), sys, root, workspaceRoot, project, false)
}

func runWithProjectLockedForWorkspaceContext(ctx context.Context, sys System, configRoot, workspaceRoot string, project *config.ProjectConfig, automaticLinkedSync bool) (*Result, error) {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	linked := isLinkedWorktreeRoots(configRoot, workspaceRoot)

	if err := runReadOnlyPreflights(configRoot, workspaceRoot, project); err != nil {
		return nil, err
	}
	var syncFingerprint linkedWorktreeSyncStamp
	var syncFingerprintErr error
	var emptySharedDirs []string
	if linked {
		var err error
		emptySharedDirs, err = preflightLinkedWorktreeSharedStorage(sys, configRoot, workspaceRoot)
		if err != nil {
			return nil, err
		}
		syncFingerprint, syncFingerprintErr = linkedWorktreeSyncFingerprint(sys, configRoot, workspaceRoot, project)
	}

	var extraWarnings []warnings.Warning
	var outputs []string
	var gitignoreBlock string
	gitignoreUpdated := false
	ensureGitignore := func(paths ...string) error {
		if gitignoreUpdated {
			return nil
		}
		if automaticLinkedSync {
			ignored, _ := gitIgnoresWorkspacePaths(ctx, workspaceRoot, paths)
			if err := ctx.Err(); err != nil {
				return err
			}
			if ignored {
				return nil
			}
		}
		gitignoreUpdated = true
		return updateGitignoreForWorkspace(sys, workspaceRoot, gitignoreBlock)
	}

	agents := project.Config.Agents
	sharedSkills := config.SharedAgentSkillsEnabled(agents)
	claudeEnabled := config.IsAgentEnabled(agents.Claude.Enabled)
	claudeVSCodeEnabled := config.IsAgentEnabled(agents.ClaudeVSCode.Enabled)
	userPaths, err := userConfigOutputPaths(project, sharedSkills, claudeEnabled, claudeVSCodeEnabled)
	if err != nil {
		return nil, err
	}

	steps := []func() error{
		func() error {
			var err error
			gitignoreBlock, err = readGitignoreBlock(sys, configRoot)
			if err != nil {
				return err
			}
			if automaticLinkedSync {
				// Check future symlinks as files. Existing empty directories
				// could otherwise match directory-only rules.
				for _, path := range emptySharedDirs {
					if err := removeEmptySharedStorageDir(sys, path); err != nil {
						return err
					}
				}
			}
			if err := ensureGitignore(outputs...); err != nil {
				return err
			}
			return verifyUserConfigGitignoreCoverage(ctx, workspaceRoot, userPaths, false)
		},
	}
	// Declare output paths alongside the steps that select and write them.
	projectFiles := func(write func() error, paths ...string) {
		steps = append(steps, write)
		outputs = append(outputs, paths...)
	}
	projectFiles(func() error {
		return writeInstructionShimsForWorkspace(sys, configRoot, workspaceRoot, project.Instructions)
	}, agentInstructionsPath, ClaudeInstructionsPath, copilotInstructionsPath)
	steps = append(steps,
		func() error { return cleanCodexInstructions(sys, workspaceRoot) },
		func() error { return cleanClaudeRootInstructions(sys, workspaceRoot) },
		func() error { return cleanLegacySkillOutputs(sys, workspaceRoot) },
	)

	var skillFiles []string
	if automaticLinkedSync && (sharedSkills || claudeEnabled || claudeVSCodeEnabled) {
		skills, err := validateProjectionSkills(project.Skills)
		if err != nil {
			return nil, err
		}
		if sharedSkills {
			skillFiles = skillProjectionPaths(agentSkillsPath, skills, false)
		}
		if claudeEnabled || claudeVSCodeEnabled {
			skillFiles = append(skillFiles, skillProjectionPaths(claudeSkillsPath, skills, sharedSkills)...)
		}
		outputs = append(outputs, skillFiles...)
	}
	if sharedSkills && (claudeEnabled || claudeVSCodeEnabled) {
		steps = append(steps, func() error { return writeLinkedSkillRoots(sys, workspaceRoot, project.Skills) })
	} else {
		if sharedSkills {
			steps = append(steps, func() error { return WriteAgentSkills(sys, workspaceRoot, project.Skills) })
		}
		if claudeEnabled || claudeVSCodeEnabled {
			steps = append(steps, func() error { return WriteClaudeSkills(sys, workspaceRoot, project.Skills) })
		} else {
			steps = append(steps, func() error { return cleanClaudeSkills(sys, workspaceRoot) })
		}
	}

	// Replace Claude links with standalone copies (or remove them) before
	// deleting their shared targets. On failure, leave those targets available.
	if !sharedSkills {
		steps = append(steps, func() error { return cleanSharedAgentSkills(sys, workspaceRoot) })
	}
	if len(skillFiles) > 0 {
		// Recheck skill coverage before the client writers run. Publishing a
		// skill tree can replace the .gitignore files inside that tree.
		steps = append(steps, func() error { return ensureGitignore(skillFiles...) })
	}

	// VS Code block — granular split:
	// writeVSCodeSettings fires for vscode OR claude_vscode.
	// writeVSCodeMCPConfig and WriteVSCodeLaunchers fire for vscode only
	// (desktop launchers are skipped in linked worktrees).
	vscodeEnabled := config.IsAgentEnabled(agents.VSCode.Enabled)

	if vscodeEnabled || claudeVSCodeEnabled {
		projectFiles(func() error { return writeVSCodeSettings(sys, workspaceRoot, project) }, vscodeSettingsPath)
	}
	if vscodeEnabled {
		projectFiles(func() error { return writeVSCodeMCPConfig(sys, workspaceRoot, project) }, vscodeMCPPath)
		if !linked {
			steps = append(steps, func() error { return launchers.WriteVSCodeLaunchers(sys, configRoot) })
		}
	}

	if config.IsAgentEnabled(agents.CopilotCLI.Enabled) {
		projectFiles(func() error { return writeCopilotMCPConfig(sys, workspaceRoot, project) }, copilotMCPPath)
	} else {
		steps = append(steps, func() error { return cleanCopilotOutputs(sys, workspaceRoot) })
	}

	if config.IsAgentEnabled(agents.Antigravity.Enabled) {
		if automaticLinkedSync && config.NotificationsChimeEnabled(project.Config) {
			for _, file := range antigravityChimePluginFiles() {
				outputs = append(outputs, filepath.Join(antigravityChimePluginDir(""), file.name))
			}
		}
		steps = append(steps,
			func() error { return writeAntigravitySettings(sys, configRoot, project) },
			func() error { return writeAntigravityMCPConfig(sys, configRoot, project) },
			func() error { return writeAntigravityChimePlugin(sys, workspaceRoot, project) },
			func() error { return writeAgyHerdRHook(sys, configRoot) },
		)
	} else {
		steps = append(steps,
			// Clean the roots the writers above target: settings, MCP config, and
			// the HerdR hook live in main's shared .agy home; the chime plugin is
			// workspace-local.
			func() error { return cleanAntigravityOutputs(sys, configRoot) },
			func() error { return cleanAntigravityChimePlugin(sys, workspaceRoot) },
			func() error { return cleanAgyHerdRHook(sys, configRoot) },
		)
	}

	if config.IsAgentEnabled(agents.Grok.Enabled) {
		outputs = append(outputs, grokConfigPath, providerHerdRHookPath("", "grok"))
		if config.NotificationsChimeEnabled(project.Config) {
			outputs = append(outputs, grokChimeHookPath(""))
		}
		steps = append(steps,
			func() error { return writeGrokConfig(sys, workspaceRoot, project) },
			func() error { return writeGrokTrustedFoldersForWorkspace(sys, configRoot, workspaceRoot) },
			func() error { return writeGrokHomeClaudeCompat(sys, configRoot) },
			func() error {
				return writeGrokStatusline(sys, configRoot, project.Config.StatuslineEnabled(agents.Grok.Statusline))
			},
			func() error { return writeGrokChimeHook(sys, workspaceRoot, project) },
			func() error {
				command, err := herdrCommandForWorkspace("grok", configRoot, workspaceRoot)
				if err != nil {
					return err
				}
				return writeProviderHerdRHook(sys, workspaceRoot, "grok", "SessionStart", command)
			},
		)
	} else {
		steps = append(steps,
			func() error { return cleanGrokOutputs(sys, workspaceRoot) },
			func() error { return cleanProviderHerdRHook(sys, workspaceRoot, "grok") },
		)
	}

	// Claude settings fire when claude OR claude_vscode is enabled.
	if claudeEnabled || claudeVSCodeEnabled {
		outputs = append(outputs, claudeSettingsPath)
		if project.Config.StatuslineEnabled(agents.Claude.Statusline) {
			outputs = append(outputs, claudeStatuslinePath(""))
		}
		steps = append(steps,
			func() error { return writeClaudeStatuslineForWorkspace(sys, configRoot, workspaceRoot, project) },
			func() error { return writeClaudeSettingsForWorkspace(sys, configRoot, workspaceRoot, project) },
		)
	} else {
		steps = append(steps,
			func() error { return cleanClaudeChimeHook(sys, workspaceRoot) },
			func() error { return cleanClaudeHerdRHook(sys, workspaceRoot) },
		)
	}

	// The native project MCP file is shared by Claude and Muse. Remove only
	// tracked entries from the historical Muse settings, retaining user state.
	museEnabled := config.IsAgentEnabled(agents.Muse.Enabled)
	if claudeEnabled || claudeVSCodeEnabled || museEnabled {
		projectFiles(func() error { return writeMCPConfig(sys, workspaceRoot, project) }, projectMCPPath)
	} else {
		steps = append(steps, func() error { return cleanMCPConfig(sys, workspaceRoot) })
	}
	if museEnabled {
		// The atomic writer puts Muse's resolved credentials in a temporary sibling.
		outputs = append(outputs, museHooksPath, musePolicyReceiptPath, projectMCPPath+".tmp-1234567890")
	}
	steps = append(steps,
		func() error { return cleanMuseSettings(sys, workspaceRoot) },
		func() error { return writeMuseApprovalsForWorkspace(sys, configRoot, workspaceRoot, project) },
	)

	codexEnabled := config.IsAgentEnabled(agents.Codex.Enabled)
	if codexEnabled || vscodeEnabled {
		projectFiles(func() error {
			warning, err := writeCodexConfigForWorkspace(sys, configRoot, workspaceRoot, project, codexEnabled, vscodeEnabled)
			if err != nil {
				return err
			}
			if warning != nil {
				extraWarnings = append(extraWarnings, *warning)
			}
			return nil
		}, codexConfigPath)
	}
	if codexEnabled {
		projectFiles(func() error { return writeCodexRules(sys, workspaceRoot, project) }, codexRulesPath)
	} else {
		steps = append(steps, func() error { return cleanCodexRules(sys, workspaceRoot) })
		if linked {
			steps = append(steps, func() error { return cleanCodexRules(sys, configRoot) })
		}
		if !vscodeEnabled {
			steps = append(steps, func() error { return cleanCodexChimeHook(sys, workspaceRoot) })
			if linked && config.CodexLocalConfigDirEnabled(agents.Codex) {
				steps = append(steps, func() error { return cleanCodexChimeHook(sys, configRoot) })
			}
		}
	}

	if linked {
		outputs = append(outputs, linkedWorktreeSharedDirs...)
		// Commit shared working/cache symlinks last so a failed or interrupted
		// initial sync leaves isLinkedWorktreeSynced false and is retried on
		// the next launch or dispatch.
		steps = append(steps, func() error { return syncLinkedWorktreeSharedStorage(sys, configRoot, workspaceRoot) })
	}

	if err := runStepsContext(ctx, steps); err != nil {
		return nil, err
	}
	if linked {
		stampErr := syncFingerprintErr
		if stampErr == nil {
			stampErr = writeLinkedWorktreeSyncStamp(sys, configRoot, workspaceRoot, syncFingerprint)
		}
		if stampErr != nil {
			extraWarnings = append(extraWarnings, linkedWorktreeSyncStampWarning(configRoot, stampErr))
		}
	}

	return collectPostSyncResult(sys, configRoot, workspaceRoot, project, linked, extraWarnings)
}

func collectPostSyncResult(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig, linked bool, extraWarnings []warnings.Warning) (*Result, error) {
	agents := project.Config.Agents
	codexEnabled := config.IsAgentEnabled(agents.Codex.Enabled)
	vscodeEnabled := config.IsAgentEnabled(agents.VSCode.Enabled)
	// Collect warnings after successful sync (or on the linked-worktree skip
	// path) so all read-only warnings pass through noise control identically.
	if codexEnabled {
		warning, warningErr := codexHerdRTitleDisabledWarning(sys, workspaceRoot)
		if warningErr != nil {
			return nil, warningErr
		}
		if warning != nil {
			extraWarnings = append(extraWarnings, *warning)
		}
	}
	if linked && (codexEnabled || vscodeEnabled) {
		for _, prereq := range CheckLinkedWorktreeCodexTrustForAgents(configRoot, workspaceRoot, os.Environ(), project.Env, agents) {
			extraWarnings = append(extraWarnings, prereq.Warning())
		}
	}
	if linked {
		if w := checkLinkedWorktreeGitignoreOutdated(configRoot, workspaceRoot); w != nil {
			extraWarnings = append(extraWarnings, *w)
		}
	}
	extraWarnings = append(extraWarnings, AntigravityHTTPMCPWorktreeWarnings(project)...)
	rawWarnings, err := collectWarnings(project, extraWarnings)
	if err != nil {
		return nil, err
	}
	filteredWarnings := warnings.ApplyNoiseControl(rawWarnings, project.Config.Warnings.NoiseMode)

	return &Result{
		Warnings:    filteredWarnings,
		AllWarnings: rawWarnings,
	}, nil
}

// preflightMuseApprovals rejects Muse-specific grants that cannot be safely
// represented before any generated output or native policy state is written.
func preflightMuseApprovals(project *config.ProjectConfig) error {
	if !config.IsAgentEnabled(project.Config.Agents.Muse.Enabled) {
		return nil
	}
	approvals := projection.BuildApprovals(project.Config, project.CommandsAllow)
	if approvals.AllowCommands {
		if _, err := musepolicy.ParseCommandPrefixes(project.CommandsAllow); err != nil {
			return fmt.Errorf("validate Muse commands.allow: %w", err)
		}
	}
	if approvals.AllowMCP {
		if _, err := musepolicy.MCPPrefixes(project.Config); err != nil {
			return fmt.Errorf("validate Muse MCP namespaces: %w", err)
		}
	}
	return nil
}

// collectWarnings gathers all sync-time warnings based on the project config.
// extra warnings (e.g. from post-steps) are included before noise control is applied.
func collectWarnings(project *config.ProjectConfig, extra []warnings.Warning) ([]warnings.Warning, error) {
	// Instructions size checks run after sync generation.
	instructionWarnings, err := warnings.CheckInstructionsForWorkspace(project.Root, project.EffectiveWorkspaceRoot(), project.Config.Warnings.InstructionTokenThreshold)
	if err != nil {
		return nil, err
	}
	policyWarnings := warnings.CheckPolicy(project)
	collected := make([]warnings.Warning, 0, len(extra)+len(instructionWarnings)+len(policyWarnings))
	collected = append(collected, extra...)
	collected = append(collected, instructionWarnings...)
	collected = append(collected, policyWarnings...)

	return collected, nil
}

func runStepsContext(ctx context.Context, steps []func() error) error {
	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// EnsureEnabled is a helper for command handlers.
func EnsureEnabled(name string, enabled *bool) error {
	if enabled == nil {
		return fmt.Errorf(messages.SyncAgentEnabledFlagMissingFmt, name)
	}
	if !*enabled {
		return fmt.Errorf(messages.SyncAgentDisabledFmt, name)
	}
	return nil
}

// updateGitignore reads the gitignore block and ensures .gitignore is updated.
func updateGitignore(sys System, root string) error {
	block, err := readGitignoreBlock(sys, root)
	if err != nil {
		return err
	}
	return updateGitignoreForWorkspace(sys, root, block)
}

func readGitignoreBlock(sys System, configRoot string) (string, error) {
	blockPath := filepath.Join(configRoot, ".agent-layer", "gitignore.block")
	blockBytes, err := sys.ReadFile(blockPath)
	if err != nil {
		return "", fmt.Errorf(messages.SyncFailedReadGitignoreBlockFmt, blockPath, err)
	}
	return install.ValidateGitignoreBlock(string(blockBytes), blockPath)
}

func updateGitignoreForWorkspace(sys System, workspaceRoot, block string) error {
	gitignorePath := filepath.Join(workspaceRoot, ".gitignore")
	ensureGitignore := true
	if strings.TrimSpace(block) == "" {
		existing, readErr := sys.ReadFile(gitignorePath)
		switch {
		case errors.Is(readErr, os.ErrNotExist):
			ensureGitignore = false
		case readErr != nil:
			return fmt.Errorf(messages.InstallFailedReadFmt, gitignorePath, readErr)
		case !install.HasManagedGitignoreBlock(string(existing)):
			ensureGitignore = false
		}
	}
	if ensureGitignore {
		return install.EnsureGitignore(sys, gitignorePath, block)
	}
	return nil
}

func gitIgnoresWorkspacePaths(ctx context.Context, workspaceRoot string, paths []string) (bool, error) {
	runner, err := gitrepo.NewRunner(nil)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return runner.IgnoredWorktreePaths(ctx, workspaceRoot, paths)
}

// userConfigOutputPaths returns the relative workspace paths that will receive
// machine-level User Config instructions or skills during projection.
func userConfigOutputPaths(project *config.ProjectConfig, sharedSkills, claudeEnabled, claudeVSCodeEnabled bool) ([]string, error) {
	if project == nil {
		return nil, nil
	}
	var paths []string
	if slices.ContainsFunc(project.Instructions, func(instr config.InstructionFile) bool {
		return instr.EffectiveScope() == config.ScopeUser
	}) {
		paths = append(paths, agentInstructionsPath, ClaudeInstructionsPath, copilotInstructionsPath)
	}
	if sharedSkills || claudeEnabled || claudeVSCodeEnabled {
		var userSkills []config.Skill
		for _, skill := range project.Skills {
			if skill.EffectiveScope() == config.ScopeUser {
				userSkills = append(userSkills, skill)
			}
		}
		if len(userSkills) > 0 {
			validated, err := validateProjectionSkills(userSkills)
			if err != nil {
				return nil, err
			}
			if sharedSkills {
				paths = append(paths, skillProjectionPaths(agentSkillsPath, validated, false)...)
			}
			if claudeEnabled || claudeVSCodeEnabled {
				paths = append(paths, skillProjectionPaths(claudeSkillsPath, validated, sharedSkills)...)
			}
		}
	}
	return paths, nil
}

// verifyUserConfigGitignoreCoverage ensures that outputs receiving personal
// User Config content are untracked and Git-ignored before writing them.
// Non-Git workspaces are skipped when requireGit is false.
//
// Paths passing through an existing symlink are classified before invoking Git
// because `git check-ignore` exits 128 ("is beyond a symbolic link") on paths
// beneath symlinks:
//   - Managed skill-root symlinks (such as .claude/skills/<name> during a
//     shared-to-Claude-only transition) are replaced with real directories by
//     writeSkillRoot, so coverage verifies the enclosing ignored symlink path
//     and checks Git's index directly for tracked entries at both the link and
//     target destination paths.
//   - Followed directory symlinks (such as a user-relocated .claude directory)
//     check Git's index at the workspace path and, if the resolved target lies
//     inside this Git repository, verify coverage at the resolved destination.
func verifyUserConfigGitignoreCoverage(ctx context.Context, workspaceRoot string, paths []string, requireGit bool) error {
	if len(paths) == 0 {
		return nil
	}
	absWS, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return fmt.Errorf("resolve workspace path %s before writing User Config projections: %w", workspaceRoot, err)
	}
	gitRoot, inGit, err := projectroot.FindGitRoot(absWS)
	if err != nil {
		return fmt.Errorf("check Git repository status for %s before writing User Config projections: %w", workspaceRoot, err)
	}
	if !inGit {
		if !requireGit {
			return nil
		}
		return fmt.Errorf("verify Git ignore coverage before writing User Config projections in %s: workspace is not inside a Git repository", workspaceRoot)
	}
	canonicalGitRoot, err := filepath.EvalSymlinks(gitRoot)
	if err != nil {
		return fmt.Errorf("resolve Git repository root %s before writing User Config projections: %w", gitRoot, err)
	}

	var plan gitCoveragePlan
	for _, p := range paths {
		if err := classifyUserConfigCoveragePath(workspaceRoot, canonicalGitRoot, p, &plan); err != nil {
			return err
		}
	}

	runner, err := gitrepo.NewRunner(nil)
	if err != nil {
		return fmt.Errorf("verify Git ignore coverage before writing User Config projections in %s: %w; run `al sync` to update .gitignore", workspaceRoot, err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	for _, check := range []struct {
		dir   string
		paths []string
	}{
		{dir: workspaceRoot, paths: plan.wsIndex},
		{dir: canonicalGitRoot, paths: plan.gitRootIndex},
	} {
		if len(check.paths) == 0 {
			continue
		}
		tracked, trackErr := runner.HasTrackedWorktreePaths(runCtx, check.dir, check.paths)
		if err := ctx.Err(); err != nil {
			return err
		}
		if trackErr != nil {
			return fmt.Errorf("verify Git index coverage before writing User Config projections in %s: %w; run `al sync` to update .gitignore", workspaceRoot, trackErr)
		}
		if tracked {
			return fmt.Errorf("refusing to write User Config projections in %s because one or more managed output paths are tracked by Git or not Git-ignored; untrack them (for example `git rm --cached`) or update .agent-layer/gitignore.block and rerun `al sync`", workspaceRoot)
		}
	}

	for _, check := range []struct {
		dir   string
		paths []string
	}{
		{dir: workspaceRoot, paths: plan.wsIgnore},
		{dir: canonicalGitRoot, paths: plan.gitRootIgnore},
	} {
		if len(check.paths) == 0 {
			continue
		}
		ignored, checkErr := runner.IgnoredWorktreePaths(runCtx, check.dir, check.paths)
		if err := ctx.Err(); err != nil {
			return err
		}
		if checkErr != nil {
			return fmt.Errorf("verify Git ignore coverage before writing User Config projections in %s: %w; run `al sync` to update .gitignore", workspaceRoot, checkErr)
		}
		if !ignored {
			return fmt.Errorf("refusing to write User Config projections in %s because one or more managed output paths are tracked by Git or not Git-ignored; untrack them (for example `git rm --cached`) or update .agent-layer/gitignore.block and rerun `al sync`", workspaceRoot)
		}
	}
	return nil
}

type gitCoveragePlan struct {
	wsIgnore      []string
	wsIndex       []string
	gitRootIgnore []string
	gitRootIndex  []string
}

func appendUniquePath(dst []string, paths ...string) []string {
	for _, p := range paths {
		if !slices.Contains(dst, p) {
			dst = append(dst, p)
		}
	}
	return dst
}

func classifyUserConfigCoveragePath(workspaceRoot, canonicalGitRoot, relPath string, plan *gitCoveragePlan) error {
	cleanRel := filepath.ToSlash(filepath.Clean(relPath))
	isSkillOutput := cleanRel == agentSkillsPath || strings.HasPrefix(cleanRel, agentSkillsPath+"/") ||
		cleanRel == claudeSkillsPath || strings.HasPrefix(cleanRel, claudeSkillsPath+"/")

	curBase := workspaceRoot
	curRel := cleanRel
	inGitRootBase := false

	const maxSymlinkHops = 8
	for hop := 0; hop < maxSymlinkHops; hop++ {
		symRel, restRel, found, err := findShallowestSymlinkAncestor(curBase, curRel)
		if err != nil {
			return fmt.Errorf("inspect path %s before writing User Config projections: %w", relPath, err)
		}
		if !found {
			if inGitRootBase {
				plan.gitRootIgnore = appendUniquePath(plan.gitRootIgnore, curRel)
			} else {
				plan.wsIgnore = appendUniquePath(plan.wsIgnore, curRel)
			}
			return nil
		}

		if isReplacedSkillRootSymlink(symRel, isSkillOutput, inGitRootBase) {
			if inGitRootBase {
				plan.gitRootIgnore = appendUniquePath(plan.gitRootIgnore, symRel)
				plan.gitRootIndex = appendUniquePath(plan.gitRootIndex, symRel, curRel)
			} else {
				plan.wsIgnore = appendUniquePath(plan.wsIgnore, symRel)
				plan.wsIndex = appendUniquePath(plan.wsIndex, symRel, curRel)
			}
			return nil
		}

		// Followed directory symlink (for example a user-relocated .claude).
		if inGitRootBase {
			plan.gitRootIndex = appendUniquePath(plan.gitRootIndex, curRel)
		} else {
			plan.wsIndex = appendUniquePath(plan.wsIndex, curRel)
		}
		resolvedSym, err := filepath.EvalSymlinks(filepath.Join(curBase, filepath.FromSlash(symRel)))
		if err != nil {
			return fmt.Errorf("resolve symlink %s before writing User Config projections: %w", symRel, err)
		}
		resolvedDest := filepath.Join(resolvedSym, filepath.FromSlash(restRel))
		relToGit, relErr := filepath.Rel(canonicalGitRoot, resolvedDest)
		if relErr != nil || relToGit == ".." || strings.HasPrefix(relToGit, ".."+string(filepath.Separator)) || filepath.IsAbs(relToGit) {
			// Target resolves outside this Git repository's working tree.
			return nil //nolint:nilerr // Unrelated path roots lie outside this repository.
		}
		curBase = canonicalGitRoot
		curRel = filepath.ToSlash(relToGit)
		inGitRootBase = true
	}
	return fmt.Errorf("too many symlink hops while verifying Git ignore coverage for %s", relPath)
}

func findShallowestSymlinkAncestor(baseDir, relPath string) (string, string, bool, error) {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(relPath)), "/")
	for i := 0; i < len(parts)-1; i++ {
		prefix := strings.Join(parts[:i+1], "/")
		info, err := os.Lstat(filepath.Join(baseDir, filepath.FromSlash(prefix)))
		if os.IsNotExist(err) {
			return "", "", false, nil
		}
		if err != nil {
			return "", "", false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return prefix, strings.Join(parts[i+1:], "/"), true, nil
		}
	}
	return "", "", false, nil
}

func isReplacedSkillRootSymlink(symRel string, isSkillOutput bool, inGitRootBase bool) bool {
	if !isSkillOutput {
		return false
	}
	s := filepath.ToSlash(filepath.Clean(symRel))
	if !inGitRootBase {
		return s == agentSkillsPath || strings.HasPrefix(s, agentSkillsPath+"/") ||
			s == claudeSkillsPath || strings.HasPrefix(s, claudeSkillsPath+"/")
	}
	return s == "skills" || strings.HasPrefix(s, "skills/") || strings.HasSuffix(s, "/skills") || strings.Contains(s, "/skills/")
}

package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitrepo"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/launchers"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/projection"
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
	policy := PolicyForEnv(nil)
	return withProjectSyncLockContext(ctx, sys, configRoot, func() (*Result, error) {
		project, err := policy.loadSourcesLocked(ctx, sys, os.DirFS(configRoot), configRoot, workspaceRoot, nil)
		if err != nil {
			return nil, err
		}
		return policy.EnsureLockedProjectForWorkspace(ctx, sys, configRoot, workspaceRoot, project)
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
	policy := PolicyForEnv(nil)
	return withProjectSyncLockContext(ctx, sys, configRoot, func() (*Result, error) {
		project, err := policy.loadSourcesLocked(ctx, sys, fsys, configRoot, workspaceRoot, nil)
		if err != nil {
			return nil, err
		}
		return policy.runLocked(ctx, sys, configRoot, workspaceRoot, project, false)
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
	return PolicyForEnv(nil).RunLockedProjectForWorkspace(sys, configRoot, workspaceRoot, project)
}

// RunLockedProjectForWorkspace projects the locked snapshot using p.
func (p Policy) RunLockedProjectForWorkspace(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) (*Result, error) {
	ws, err := normalizeLockedProjectInputs(sys, configRoot, workspaceRoot, project)
	if err != nil {
		return nil, err
	}
	return p.runLocked(context.Background(), sys, configRoot, ws, project, false)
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
	return PolicyForEnv(nil).EnsureLockedProjectForWorkspace(context.Background(), sys, configRoot, workspaceRoot, project)
}

// EnsureLockedProjectForWorkspace applies the same initial-only sync rules using p.
func (p Policy) EnsureLockedProjectForWorkspace(ctx context.Context, sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) (*Result, error) {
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
			return collectPostSyncResult(ctx, sys, configRoot, ws, project, true, extra)
		}
	}
	return p.runLocked(ctx, sys, configRoot, ws, project, linked)
}

// refreshLinkedWorktreeUserConfig updates only instruction shims and skill
// roots in workspaceRoot when machine-level User Config changed, leaving
// unrelated worktree files (.gitignore, MCP configs, client settings) untouched.
func refreshLinkedWorktreeUserConfig(ctx context.Context, sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) error {
	if err := preflightInstructionAndSkillParents(sys, workspaceRoot); err != nil {
		return err
	}
	agents := project.Config.Agents
	sharedSkills := config.SharedAgentSkillsEnabled(agents)
	claudeSkills := config.IsAgentEnabled(agents.Claude.Enabled) || config.IsAgentEnabled(agents.ClaudeVSCode.Enabled)

	steps := []func() error{
		func() error {
			return invalidateLinkedWorktreeSyncStamp(sys, configRoot, workspaceRoot)
		},
		func() error {
			return writeInstructionShimsForWorkspace(sys, configRoot, workspaceRoot, project.Instructions)
		},
	}
	steps = appendSkillRootSteps(steps, sys, workspaceRoot, project.Skills, sharedSkills, claudeSkills)
	return runStepsContext(ctx, steps)
}

// appendSkillRootSteps schedules skill-root writes for enabled client tiers and
// cleanup for disabled tiers. Claude links are replaced or removed before
// shared targets are deleted so failures never strand broken links.
func appendSkillRootSteps(steps []func() error, sys System, workspaceRoot string, skills []config.Skill, sharedSkills, claudeSkills bool) []func() error {
	if sharedSkills && claudeSkills {
		steps = append(steps, func() error { return writeLinkedSkillRoots(sys, workspaceRoot, skills) })
	} else {
		if sharedSkills {
			steps = append(steps, func() error { return WriteAgentSkills(sys, workspaceRoot, skills) })
		}
		if claudeSkills {
			steps = append(steps, func() error { return WriteClaudeSkills(sys, workspaceRoot, skills) })
		} else {
			steps = append(steps, func() error { return cleanClaudeSkills(sys, workspaceRoot) })
		}
	}
	if !sharedSkills {
		steps = append(steps, func() error { return cleanSharedAgentSkills(sys, workspaceRoot) })
	}
	return steps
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

// Both full sync and User Config refresh touch shared skills even when all
// consumers are disabled, because they remove the previous projection.
func preflightInstructionAndSkillParents(sys System, workspaceRoot string) error {
	if err := preflightOutputParent(sys, workspaceRoot, copilotInstructionsPath); err != nil {
		return err
	}
	return preflightOutputParent(sys, workspaceRoot, projection.SharedSkillsDir)
}

// Check selected output directories before running any steps. Writers still
// create missing directories and recheck them immediately before use.
func preflightOutputParent(sys System, workspaceRoot, output string) error {
	dir := filepath.Dir(filepath.Join(workspaceRoot, output))
	if _, _, err := inspectRealDirectory(sys, dir); err != nil {
		return fmt.Errorf("prepare %s: %w", output, err)
	}
	return nil
}

func (p Policy) runLocked(ctx context.Context, sys System, configRoot, workspaceRoot string, project *config.ProjectConfig, automaticLinkedSync bool) (*Result, error) {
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
			return ensureGitignore(outputs...)
		},
	}
	// Declare output paths alongside the steps that select and write them.
	projectFiles := func(write func() error, paths ...string) {
		steps = append(steps, write)
		outputs = append(outputs, paths...)
	}
	if err := preflightInstructionAndSkillParents(sys, workspaceRoot); err != nil {
		return nil, err
	}
	projectFiles(func() error {
		return writeInstructionShimsForWorkspace(sys, configRoot, workspaceRoot, project.Instructions)
	}, agentInstructionsPath, ClaudeInstructionsPath, copilotInstructionsPath)
	steps = append(steps,
		func() error { return cleanCodexInstructions(sys, workspaceRoot) },
		func() error { return cleanClaudeRootInstructions(sys, workspaceRoot) },
		func() error {
			skipped, err := cleanLegacySkillOutputs(workspaceRoot)
			extraWarnings = append(extraWarnings, skipped...)
			return err
		},
	)

	sharedSkills := config.SharedAgentSkillsEnabled(agents)
	claudeEnabled := projection.ClaudeEnabled(agents)
	var skillFiles []string
	if automaticLinkedSync && (sharedSkills || claudeEnabled) {
		skills, err := validateProjectionSkills(project.Skills)
		if err != nil {
			return nil, err
		}
		if sharedSkills {
			skillFiles = skillProjectionPaths(projection.SharedSkillsDir, skills, false)
		}
		if claudeEnabled {
			skillFiles = append(skillFiles, skillProjectionPaths(projection.ClaudeSkillsDir, skills, sharedSkills)...)
		}
		outputs = append(outputs, skillFiles...)
	}
	steps = appendSkillRootSteps(steps, sys, workspaceRoot, project.Skills, sharedSkills, claudeEnabled)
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

	if projection.VSCodeSettingsEnabled(agents) {
		if err := preflightOutputParent(sys, workspaceRoot, projection.VSCodeSettingsPath); err != nil {
			return nil, err
		}
		projectFiles(func() error { return writeVSCodeSettings(sys, workspaceRoot, project) }, projection.VSCodeSettingsPath)
	}
	if vscodeEnabled {
		projectFiles(func() error { return p.writeVSCodeMCPConfig(sys, workspaceRoot, project) }, projection.VSCodeMCPConfigPath)
		if !linked {
			steps = append(steps, func() error { return launchers.WriteVSCodeLaunchers(sys, configRoot) })
		}
	}

	if config.IsAgentEnabled(agents.CopilotCLI.Enabled) {
		projectFiles(func() error { return p.writeCopilotMCPConfig(sys, workspaceRoot, project) }, projection.CopilotMCPConfigPath)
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
			func() error { return p.writeAntigravityMCPConfig(sys, configRoot, project) },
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
		outputs = append(outputs, projection.GrokConfigPath, providerHerdRHookPath("", "grok"))
		if config.NotificationsChimeEnabled(project.Config) {
			outputs = append(outputs, grokChimeHookPath(""))
		}
		steps = append(steps,
			func() error { return p.writeGrokConfig(sys, workspaceRoot, project) },
			func() error { return writeGrokChimeHook(sys, workspaceRoot, project) },
			func() error {
				command, err := herdrCommandForWorkspace("grok", configRoot, workspaceRoot)
				if err != nil {
					return err
				}
				return writeProviderHerdRHook(sys, workspaceRoot, "grok", "SessionStart", command)
			},
		)
		if config.GrokLocalConfigDirEnabled(agents.Grok) {
			steps = append(steps,
				func() error { return writeGrokTrustedFoldersForWorkspace(sys, configRoot, workspaceRoot) },
				func() error { return writeGrokHomeClaudeCompat(sys, configRoot) },
				func() error {
					return writeGrokStatusline(sys, configRoot, project.Config.StatuslineEnabled(agents.Grok.Statusline))
				},
			)
		}
	} else {
		steps = append(steps,
			func() error { return cleanGrokOutputs(sys, workspaceRoot) },
			func() error { return cleanProviderHerdRHook(sys, workspaceRoot, "grok") },
		)
	}

	// Claude settings fire when claude OR claude_vscode is enabled.
	if claudeEnabled {
		outputs = append(outputs, projection.ClaudeSettingsPath)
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
	if projection.ProjectMCPEnabled(agents) {
		projectFiles(func() error { return p.writeMCPConfig(sys, workspaceRoot, project) }, projection.ProjectMCPPath)
	} else {
		steps = append(steps, func() error { return cleanMCPConfig(sys, workspaceRoot) })
	}
	if museEnabled {
		// The atomic writer puts Muse's resolved credentials in a temporary sibling.
		outputs = append(outputs, projection.MuseHooksPath, projection.MusePolicyReceiptPath, projection.ProjectMCPPath+".tmp-1234567890")
	}
	steps = append(steps,
		func() error { return cleanMuseSettings(sys, workspaceRoot) },
		func() error { return writeMuseApprovalsForWorkspace(sys, configRoot, workspaceRoot, project) },
	)

	codexEnabled := config.IsAgentEnabled(agents.Codex.Enabled)
	if codexEnabled || vscodeEnabled {
		if err := preflightCodexOutputs(sys, workspaceRoot, codexEnabled); err != nil {
			return nil, err
		}
		writeMain := shouldWriteMainCodexHome(sys, configRoot, workspaceRoot, project, vscodeEnabled)
		if writeMain {
			if err := preflightCodexOutputs(sys, configRoot, codexEnabled); err != nil {
				return nil, err
			}
		}
		projectFiles(func() error {
			warning, err := p.writeCodexConfigForWorkspace(sys, configRoot, workspaceRoot, project, codexEnabled, writeMain)
			if err != nil {
				return err
			}
			if warning != nil {
				extraWarnings = append(extraWarnings, *warning)
			}
			return nil
		}, projection.CodexConfigPath)
	}
	if codexEnabled {
		projectFiles(func() error { return writeCodexRules(sys, workspaceRoot, project) }, projection.CodexRulesPath)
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
		steps = append([]func() error{
			func() error { return invalidateLinkedWorktreeSyncStamp(sys, configRoot, workspaceRoot) },
		}, steps...)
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

	return collectPostSyncResult(ctx, sys, configRoot, workspaceRoot, project, linked, extraWarnings)
}

func collectPostSyncResult(ctx context.Context, sys System, configRoot, workspaceRoot string, project *config.ProjectConfig, linked bool, extraWarnings []warnings.Warning) (*Result, error) {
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
	if config.IsAgentEnabled(agents.Grok.Enabled) {
		if prereq := CheckGrokTrust(configRoot, workspaceRoot, os.Environ(), project.Env, agents.Grok); prereq != nil {
			extraWarnings = append(extraWarnings, prereq.Warning())
		}
	}
	if linked {
		if w := checkLinkedWorktreeGitignoreOutdated(configRoot, workspaceRoot); w != nil {
			extraWarnings = append(extraWarnings, *w)
		}
	}
	extraWarnings = append(extraWarnings, AntigravityHTTPMCPWorktreeWarnings(project)...)
	rawWarnings, err := collectWarnings(ctx, project, extraWarnings)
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
func collectWarnings(ctx context.Context, project *config.ProjectConfig, extra []warnings.Warning) ([]warnings.Warning, error) {
	// Instructions size checks run after sync generation; reuse project.Instructions
	// when AGENTS.md is absent so sync never re-reads process-env User Config.
	var instructionWarnings []warnings.Warning
	if threshold := project.Config.Warnings.InstructionTokenThreshold; threshold != nil {
		var err error
		instructionWarnings, _, err = warnings.CheckInstructionsContext(
			ctx,
			project.Root,
			project.EffectiveWorkspaceRoot(),
			threshold,
			&warnings.InstructionFallback{Instructions: project.Instructions},
		)
		if err != nil {
			return nil, err
		}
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

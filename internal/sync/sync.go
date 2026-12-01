package sync

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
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
		project, err := LoadSourcesLockedForWorkspace(sys, fsys, configRoot, workspaceRoot, nil)
		if err != nil {
			return nil, err
		}
		return runWithProjectLockedForWorkspaceContext(ctx, sys, configRoot, workspaceRoot, project)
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
	if sys == nil {
		return nil, fmt.Errorf(messages.SyncSystemRequired)
	}
	if project == nil {
		return nil, fmt.Errorf(messages.SyncProjectRequired)
	}
	if workspaceRoot == "" {
		workspaceRoot = project.EffectiveWorkspaceRoot()
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	return runWithProjectLockedForWorkspaceContext(context.Background(), sys, configRoot, workspaceRoot, project)
}

func runWithProjectLocked(sys System, root string, project *config.ProjectConfig) (*Result, error) {
	workspaceRoot := root
	if project != nil && project.WorkspaceRoot != "" {
		workspaceRoot = project.WorkspaceRoot
	}
	return runWithProjectLockedForWorkspaceContext(context.Background(), sys, root, workspaceRoot, project)
}

func runWithProjectLockedForWorkspaceContext(ctx context.Context, sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) (*Result, error) {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	linked := filepath.Clean(configRoot) != filepath.Clean(workspaceRoot)
	guardWorkspace := func(target string, allowLeafSymlink bool) error {
		if !linked {
			return nil
		}
		return ensureWorkspacePathContained(sys, workspaceRoot, target, allowLeafSymlink)
	}

	if err := versiondispatch.ValidateDevelopmentExecutableForRoots(configRoot, workspaceRoot); err != nil {
		return nil, err
	}
	if _, err := canonicalHerdRDevelopmentExecutable(configRoot, workspaceRoot); err != nil {
		return nil, err
	}
	if err := preflightMuseApprovals(project); err != nil {
		return nil, err
	}

	var extraWarnings []warnings.Warning
	agents := project.Config.Agents
	steps := []func() error{
		func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".gitignore"), false); err != nil {
				return err
			}
			warning, err := updateGitignoreForWorkspace(sys, configRoot, workspaceRoot)
			if err != nil {
				return err
			}
			if warning != nil {
				extraWarnings = append(extraWarnings, *warning)
			}
			return nil
		},
	}
	if linked {
		steps = append(steps, func() error {
			return syncLinkedWorktreeSharedStorage(sys, configRoot, workspaceRoot)
		})
	}
	steps = append(steps,
		func() error {
			return writeInstructionShimsForWorkspace(sys, configRoot, workspaceRoot, project.Instructions)
		},
		func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".codex", "AGENTS.md"), false); err != nil {
				return err
			}
			return cleanCodexInstructions(sys, workspaceRoot)
		},
		func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, "CLAUDE.md"), false); err != nil {
				return err
			}
			return cleanClaudeRootInstructions(sys, workspaceRoot)
		},
		func() error {
			if linked {
				for _, legacy := range config.LegacySkillProjections {
					parts := append([]string{workspaceRoot}, legacy.Dir...)
					if err := guardWorkspace(filepath.Join(parts...), false); err != nil {
						return err
					}
				}
			}
			return cleanLegacySkillOutputs(sys, workspaceRoot)
		},
	)

	sharedSkills := config.SharedAgentSkillsEnabled(agents)
	claudeEnabled := config.IsAgentEnabled(agents.Claude.Enabled)
	claudeVSCodeEnabled := config.IsAgentEnabled(agents.ClaudeVSCode.Enabled)
	if sharedSkills && (claudeEnabled || claudeVSCodeEnabled) {
		steps = append(steps, func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".agents", "skills"), false); err != nil {
				return err
			}
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".claude", "skills"), false); err != nil {
				return err
			}
			return writeLinkedSkillRoots(sys, workspaceRoot, project.Skills)
		})
	} else {
		if sharedSkills {
			steps = append(steps, func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, ".agents", "skills"), false); err != nil {
					return err
				}
				return WriteAgentSkills(sys, workspaceRoot, project.Skills)
			})
		}
		if claudeEnabled || claudeVSCodeEnabled {
			steps = append(steps, func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, ".claude", "skills"), false); err != nil {
					return err
				}
				return WriteClaudeSkills(sys, workspaceRoot, project.Skills)
			})
		} else {
			steps = append(steps, func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, ".claude", "skills"), false); err != nil {
					return err
				}
				return cleanClaudeSkills(sys, workspaceRoot)
			})
		}
	}

	// Replace Claude links with standalone copies (or remove them) before
	// deleting their shared targets. On failure, leave those targets available.
	if !sharedSkills {
		steps = append(steps, func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".agents", "skills"), false); err != nil {
				return err
			}
			return cleanSharedAgentSkills(sys, workspaceRoot)
		})
	}

	// VS Code block — granular split:
	// writeVSCodeSettings fires for vscode OR claude_vscode.
	// writeVSCodeMCPConfig and WriteVSCodeLaunchers fire for vscode only
	// (desktop launchers are skipped in linked worktrees).
	vscodeEnabled := config.IsAgentEnabled(agents.VSCode.Enabled)

	if vscodeEnabled || claudeVSCodeEnabled {
		steps = append(steps,
			func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, ".vscode", "settings.json"), false); err != nil {
					return err
				}
				return writeVSCodeSettings(sys, workspaceRoot, project)
			},
		)
	}
	if vscodeEnabled {
		steps = append(steps,
			func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, ".vscode", "mcp.json"), false); err != nil {
					return err
				}
				return writeVSCodeMCPConfig(sys, workspaceRoot, project)
			},
		)
		if !linked {
			steps = append(steps, func() error { return launchers.WriteVSCodeLaunchers(sys, configRoot) })
		}
	}

	if config.IsAgentEnabled(agents.CopilotCLI.Enabled) {
		steps = append(steps,
			func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, ".copilot", "mcp-config.json"), false); err != nil {
					return err
				}
				return writeCopilotMCPConfig(sys, workspaceRoot, project)
			},
		)
	} else {
		steps = append(steps, func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".copilot", "mcp-config.json"), false); err != nil {
				return err
			}
			return cleanCopilotOutputs(sys, workspaceRoot)
		})
	}

	if config.IsAgentEnabled(agents.Antigravity.Enabled) {
		steps = append(steps,
			func() error { return writeAntigravitySettings(sys, configRoot, project) },
			func() error { return writeAntigravityMCPConfig(sys, configRoot, project) },
			func() error {
				if err := guardWorkspace(antigravityChimePluginDir(workspaceRoot), false); err != nil {
					return err
				}
				return writeAntigravityChimePlugin(sys, workspaceRoot, project)
			},
			func() error { return writeAgyHerdRHook(sys, configRoot) },
		)
	} else {
		steps = append(steps,
			func() error { return cleanAntigravityOutputs(sys, workspaceRoot) },
			func() error {
				if err := guardWorkspace(antigravityChimePluginDir(workspaceRoot), false); err != nil {
					return err
				}
				return cleanAntigravityChimePlugin(sys, workspaceRoot)
			},
			func() error { return cleanAgyHerdRHook(sys, workspaceRoot) },
		)
	}

	if config.IsAgentEnabled(agents.Grok.Enabled) {
		steps = append(steps,
			func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, ".grok", "config.toml"), false); err != nil {
					return err
				}
				return writeGrokConfig(sys, workspaceRoot, project)
			},
			func() error { return writeGrokTrustedFoldersForWorkspace(sys, configRoot, workspaceRoot) },
			func() error { return writeGrokHomeClaudeCompat(sys, configRoot) },
			func() error {
				if err := guardWorkspace(grokChimeHookPath(workspaceRoot), false); err != nil {
					return err
				}
				return writeGrokChimeHook(sys, workspaceRoot, project)
			},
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
			func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, ".grok", "config.toml"), false); err != nil {
					return err
				}
				if err := guardWorkspace(grokChimeHookPath(workspaceRoot), false); err != nil {
					return err
				}
				return cleanGrokOutputs(sys, workspaceRoot)
			},
			func() error { return cleanProviderHerdRHook(sys, workspaceRoot, "grok") },
		)
	}

	// Claude settings fire when claude OR claude_vscode is enabled.
	if claudeEnabled || claudeVSCodeEnabled {
		steps = append(steps,
			func() error {
				if err := guardWorkspace(claudeStatuslinePath(workspaceRoot), false); err != nil {
					return err
				}
				return writeClaudeStatuslineForWorkspace(sys, configRoot, workspaceRoot, project)
			},
			func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, claudeDirectory, "settings.json"), false); err != nil {
					return err
				}
				return writeClaudeSettingsForWorkspace(sys, configRoot, workspaceRoot, project)
			},
		)
	} else {
		steps = append(steps,
			func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, claudeDirectory, "settings.json"), false); err != nil {
					return err
				}
				return cleanClaudeChimeHook(sys, workspaceRoot)
			},
			func() error {
				if err := guardWorkspace(filepath.Join(workspaceRoot, claudeDirectory, "settings.json"), false); err != nil {
					return err
				}
				return cleanClaudeHerdRHook(sys, workspaceRoot)
			},
		)
	}

	// The native project MCP file is shared by Claude and Muse. Remove only
	// tracked entries from the historical Muse settings, retaining user state.
	if claudeEnabled || claudeVSCodeEnabled || config.IsAgentEnabled(agents.Muse.Enabled) {
		steps = append(steps, func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".mcp.json"), false); err != nil {
				return err
			}
			return writeMCPConfig(sys, workspaceRoot, project)
		})
	} else {
		steps = append(steps, func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".mcp.json"), false); err != nil {
				return err
			}
			return cleanMCPConfig(sys, workspaceRoot)
		})
	}
	steps = append(steps,
		func() error { return cleanMuseSettings(sys, workspaceRoot) },
		func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".muse", "hooks.json"), false); err != nil {
				return err
			}
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".muse", "agent-layer-policy.json"), false); err != nil {
				return err
			}
			return writeMuseApprovalsForWorkspace(sys, configRoot, workspaceRoot, project)
		},
	)

	codexEnabled := config.IsAgentEnabled(agents.Codex.Enabled)
	if codexEnabled || vscodeEnabled {
		steps = append(steps,
			func() error {
				return writeCodexConfigForWorkspace(sys, configRoot, workspaceRoot, project, codexEnabled, vscodeEnabled)
			},
		)
	}
	if codexEnabled {
		steps = append(steps, func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".codex", "rules", "default.rules"), false); err != nil {
				return err
			}
			return writeCodexRules(sys, workspaceRoot, project)
		})
	} else if !vscodeEnabled {
		steps = append(steps, func() error {
			if err := guardWorkspace(filepath.Join(workspaceRoot, ".codex", "config.toml"), false); err != nil {
				return err
			}
			return cleanCodexChimeHook(sys, workspaceRoot)
		})
	}

	if err := runStepsContext(ctx, steps); err != nil {
		return nil, err
	}

	// Collect warnings after successful sync, including post-step warnings
	// so that all warnings pass through noise control.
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
	_, err := updateGitignoreForWorkspace(sys, root, root)
	return err
}

func updateGitignoreForWorkspace(sys System, configRoot, workspaceRoot string) (*warnings.Warning, error) {
	blockPath := filepath.Join(configRoot, ".agent-layer", "gitignore.block")
	blockBytes, err := sys.ReadFile(blockPath)
	if err != nil {
		return nil, fmt.Errorf(messages.SyncFailedReadGitignoreBlockFmt, blockPath, err)
	}
	block, err := install.ValidateGitignoreBlock(string(blockBytes), blockPath)
	if err != nil {
		return nil, err
	}
	if err := install.EnsureGitignore(sys, filepath.Join(workspaceRoot, ".gitignore"), block); err != nil {
		return nil, err
	}
	if filepath.Clean(configRoot) != filepath.Clean(workspaceRoot) {
		innerBytes, _ := sys.ReadFile(filepath.Join(workspaceRoot, ".agent-layer", ".gitignore"))
		if !LinkedWorktreeGitignoreCoversSharedStorage(block, innerBytes) {
			w := linkedWorktreeGitignoreOutdatedWarning(configRoot)
			return &w, nil
		}
	}
	return nil, nil
}

// Package runner orchestrates configuration loading, sync projection, warning
// output, run directory creation, and interactive client launch.
package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/updatewarn"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

// LaunchFunc launches a client after sync and run setup.
type LaunchFunc func(project *config.ProjectConfig, runInfo *run.Info, env []string, args []string) error

// EnabledSelector returns the enabled flag for a client.
type EnabledSelector func(cfg *config.Config) *bool

// RunNoSyncWithStderr loads config and launches a client without syncing.
// Warnings are printed to the supplied stderr writer.
func RunNoSyncWithStderr(root string, name string, enabled EnabledSelector, launch LaunchFunc, quiet bool, args []string, stderr io.Writer) error {
	return RunNoSyncForWorkspaceWithStderr(projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, name, enabled, launch, quiet, args, stderr)
}

// RunNoSyncForWorkspaceWithStderr loads config from roots.ConfigRoot anchored
// to roots.WorkspaceRoot and launches a client without syncing.
func RunNoSyncForWorkspaceWithStderr(roots projectroot.ProjectRoots, name string, enabled EnabledSelector, launch LaunchFunc, quiet bool, args []string, stderr io.Writer) error {
	workspaceRoot := roots.WorkspaceRoot
	if workspaceRoot == "" {
		workspaceRoot = roots.ConfigRoot
	}
	project, err := loadProjectForWorkspace(roots.ConfigRoot, workspaceRoot, name, enabled)
	if err != nil {
		return err
	}

	effectiveQuiet := resolveQuiet(quiet, project)
	if effectiveQuiet {
		stderr = io.Discard
	}

	if roots.LinkedWorktree && stderr != nil {
		_, _ = fmt.Fprintln(stderr, projectroot.FormatLinkedWorktreeNotice(roots))
	}

	if project.Config.Approvals.Mode == config.ApprovalModeYOLO && stderr != nil {
		_, _ = fmt.Fprintln(stderr, messages.WarningsPolicyYOLOAck)
	}

	return launchWithRunInfo(roots.ConfigRoot, project, launch, args)
}

// RunWithStderr loads config, syncs, creates a run directory, and launches a client.
// Warnings from sync are printed to the supplied stderr writer before launching.
func RunWithStderr(ctx context.Context, root string, name string, enabled EnabledSelector, launch LaunchFunc, quiet bool, args []string, currentVersion string, stderr io.Writer) error {
	return RunForWorkspaceWithStderr(ctx, projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, name, enabled, launch, quiet, args, currentVersion, stderr)
}

// RunForWorkspaceWithStderr loads config from roots.ConfigRoot, ensures
// roots.WorkspaceRoot is synced (always in main checkouts; initial sync only in
// linked Git worktrees), creates a run directory in roots.ConfigRoot, and
// launches a client.
func RunForWorkspaceWithStderr(ctx context.Context, roots projectroot.ProjectRoots, name string, enabled EnabledSelector, launch LaunchFunc, quiet bool, args []string, currentVersion string, stderr io.Writer) error {
	configRoot := roots.ConfigRoot
	workspaceRoot := roots.WorkspaceRoot
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	// Validate the small base config before opening the lock so missing,
	// invalid, or disabled projects fail without creating the lock or running
	// import recovery/pruning. Skill trees are loaded only once, inside the
	// locked combined snapshot below.
	baseConfig, err := config.LoadConfigFS(os.DirFS(configRoot), configRoot, config.DefaultPaths(configRoot).ConfigPath)
	if err != nil {
		return err
	}
	if err := ensureEnabled(name, enabled(baseConfig)); err != nil {
		return err
	}
	var project *config.ProjectConfig
	var result *sync.Result
	policy := sync.PolicyForEnv(nil)
	err = policy.WithLockedProjectForWorkspace(ctx, sync.RealSystem{}, configRoot, workspaceRoot, func(loaded *config.ProjectConfig) error {
		if err := ensureEnabled(name, enabled(&loaded.Config)); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		project = loaded
		// Sync writes in steps without rollback. Once it starts, let it finish
		// updating generated files and the linked worktree stamp under the lock.
		var runErr error
		result, runErr = policy.EnsureLockedProjectForWorkspace(context.WithoutCancel(ctx), sync.RealSystem{}, configRoot, workspaceRoot, loaded)
		if runErr != nil {
			return runErr
		}
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	effectiveQuiet := resolveQuiet(quiet, project)
	if effectiveQuiet {
		stderr = io.Discard
	}
	if roots.LinkedWorktree && stderr != nil {
		_, _ = fmt.Fprintln(stderr, projectroot.FormatLinkedWorktreeNotice(roots))
	}
	if project.Config.Warnings.VersionUpdateOnSync != nil && *project.Config.Warnings.VersionUpdateOnSync {
		updatewarn.WarnCachedIfOutdated(ctx, currentVersion, stderr)
	}
	// Print warnings to stderr before launching
	if stderr != nil {
		for _, w := range result.Warnings {
			_, _ = fmt.Fprintln(stderr, w.String())
		}
	}

	if project.Config.Approvals.Mode == config.ApprovalModeYOLO && stderr != nil {
		_, _ = fmt.Fprintln(stderr, messages.WarningsPolicyYOLOAck)
	}

	return launchWithRunInfo(configRoot, project, launch, args)
}

func loadProjectForWorkspace(configRoot, workspaceRoot, name string, enabled EnabledSelector) (*config.ProjectConfig, error) {
	project, err := config.LoadProjectConfigForWorkspace(configRoot, workspaceRoot)
	if err != nil {
		return nil, err
	}
	if err := ensureEnabled(name, enabled(&project.Config)); err != nil {
		return nil, err
	}
	return project, nil
}

func ensureEnabled(name string, enabled *bool) error {
	if enabled == nil {
		return fmt.Errorf(messages.SyncAgentEnabledFlagMissingFmt, name)
	}
	if !*enabled {
		return fmt.Errorf(messages.SyncAgentDisabledFmt, name)
	}
	return nil
}

// launchWithRunInfo prepares the run info and environment before launching.
func launchWithRunInfo(root string, project *config.ProjectConfig, launch LaunchFunc, args []string) error {
	runInfo, err := run.Create(root)
	if err != nil {
		return err
	}

	env := clients.BuildEnv(os.Environ(), project.Env, runInfo)

	return launch(project, runInfo, env, args)
}

func resolveQuiet(quiet bool, project *config.ProjectConfig) bool {
	if quiet {
		return true
	}
	if project == nil {
		return false
	}
	mode := strings.TrimSpace(project.Config.Warnings.NoiseMode)
	return strings.EqualFold(mode, warnings.NoiseModeQuiet)
}

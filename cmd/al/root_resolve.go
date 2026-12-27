package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/root"
)

var (
	findProjectRoots     = root.FindProjectRoots
	detectLinkedWorktree = root.DetectLinkedWorktree
	findRepoRoot         = root.FindRepoRoot
)

// resolveProjectRoots resolves both the Agent Layer configuration root and the
// active workspace root (which differ in linked Git worktrees).
func resolveProjectRoots() (root.ProjectRoots, error) {
	roots, _, err := resolveProjectRootsAndWorkingDir()
	return roots, err
}

// resolveProjectRootsAndWorkingDir returns the resolved project roots and the
// caller's actual working directory.
func resolveProjectRootsAndWorkingDir() (root.ProjectRoots, string, error) {
	cwd, err := getwd()
	if err != nil {
		return root.ProjectRoots{}, "", err
	}
	roots, found, err := findProjectRoots(cwd)
	if err != nil {
		return root.ProjectRoots{}, "", err
	}
	if !found {
		return root.ProjectRoots{}, "", fmt.Errorf(messages.RootMissingAgentLayer)
	}
	return roots, cwd, nil
}

// loadProjectConfigAndEnv skips instructions, skills, and command approvals.
func loadProjectConfigAndEnv(configRoot, workspaceRoot string) (*config.ProjectConfig, error) {
	fsys := os.DirFS(configRoot)
	paths := config.DefaultPaths(configRoot)
	if err := fsutil.RequireRealDirectory(paths.BaseDir); err != nil {
		return nil, err
	}
	cfg, err := config.LoadConfigFS(fsys, configRoot, paths.ConfigPath)
	if err != nil {
		return nil, err
	}
	env, err := config.LoadEnvFS(fsys, configRoot, paths.EnvPath)
	if err != nil {
		return nil, err
	}
	return &config.ProjectConfig{
		Config:        *cfg,
		Env:           config.WithBuiltInEnv(env, workspaceRoot),
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
	}, nil
}

// refuseLinkedWorktreeMutation returns an actionable refusal when a mutating
// setup command is invoked inside a linked Git worktree.
func refuseLinkedWorktreeMutation(command string, roots root.ProjectRoots) error {
	if !roots.LinkedWorktree {
		return nil
	}
	return fmt.Errorf(messages.LinkedWorktreeMutationRefusedFmt, command, roots.ConfigRoot)
}

// resolveInitRoot finds the candidate root for initialization and returns it alongside the absolute cwd.
// When here is true the absolute cwd is returned verbatim so users can install in a subfolder of an
// existing agent-layer or git repo; otherwise the closest ancestor with .agent-layer/ (preferred) or
// .git is returned, falling back to cwd.
func resolveInitRoot(here bool) (root string, cwd string, err error) {
	wd, err := getwd()
	if err != nil {
		return "", "", err
	}
	absCwd, err := filepath.Abs(wd)
	if err != nil {
		return "", "", fmt.Errorf(messages.RootResolvePathFmt, wd, err)
	}
	if here {
		return absCwd, absCwd, nil
	}
	root, err = findRepoRoot(wd)
	if err != nil {
		return "", "", err
	}
	return root, absCwd, nil
}

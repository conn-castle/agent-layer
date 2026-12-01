package agentdispatch

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/sync"
)

func effectiveWorkspaceRoot(configRoot, workspaceRoot string) string {
	if strings.TrimSpace(workspaceRoot) != "" {
		return workspaceRoot
	}
	return configRoot
}

func isLinkedWorkspace(configRoot, workspaceRoot string) bool {
	if configRoot == "" || workspaceRoot == "" {
		return false
	}
	return !clients.SamePath(configRoot, workspaceRoot)
}

// validateWorkspaceWorkDir verifies that workDir (defaulting to workspaceRoot)
// exists as a directory whose physical resolved path stays contained within
// canonical workspaceRoot, failing closed with ExitUnavailable if missing,
// non-directory, or escaping via symlink.
func validateWorkspaceWorkDir(workspaceRoot, workDir string) (string, error) {
	canonicalWorkspace, err := canonicalExistingDir(workspaceRoot)
	if err != nil {
		return "", wrapExitError(ExitUnavailable, fmt.Sprintf("dispatch workspace %s is unavailable", workspaceRoot), err)
	}
	if strings.TrimSpace(workDir) == "" {
		return canonicalWorkspace, nil
	}
	canonicalWorkDir, err := canonicalExistingDir(workDir)
	if err != nil {
		return "", wrapExitError(ExitUnavailable, fmt.Sprintf("dispatch working directory %s is unavailable", workDir), err)
	}
	if !canonicalPathWithinDir(canonicalWorkspace, canonicalWorkDir) {
		return "", exitError(ExitUnavailable, fmt.Sprintf("dispatch working directory %s resolves outside linked worktree %s", workDir, canonicalWorkspace))
	}
	// If workDir is lexically under workspaceRoot or canonicalWorkspace, ensure no
	// intermediate symlink bounces outside canonicalWorkspace.
	for _, base := range []string{workspaceRoot, canonicalWorkspace} {
		rel, relErr := filepath.Rel(base, workDir)
		if relErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		current := canonicalWorkspace
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			current = filepath.Join(current, part)
			resolvedStep, stepErr := filepath.EvalSymlinks(current)
			if stepErr != nil {
				return "", wrapExitError(ExitUnavailable, fmt.Sprintf("dispatch working directory %s is unavailable", workDir), stepErr)
			}
			absStep, absErr := filepath.Abs(resolvedStep)
			if absErr != nil || !canonicalPathWithinDir(canonicalWorkspace, filepath.Clean(absStep)) {
				return "", exitError(ExitUnavailable, fmt.Sprintf("dispatch working directory %s resolves outside linked worktree %s", workDir, canonicalWorkspace))
			}
		}
		break
	}
	return canonicalWorkDir, nil
}

func canonicalExistingDir(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func canonicalPathWithinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// validateStartWorkspace validates the target workspace and workDir for Start
// or startReservation. For a linked worktree, it verifies live linked-worktree
// ownership against configRoot, validates physical workDir containment, and
// returns the captured WorktreeIdentity to persist on the session. When
// expectedIdentity is non-nil (for example from a connected MCP server), the
// live worktree instance must match it.
func validateStartWorkspace(configRoot, workspaceRoot, workDir string, expectedIdentity *projectroot.WorktreeIdentity) (resolvedWorkspace, resolvedWorkDir string, identity *projectroot.WorktreeIdentity, err error) {
	ws := effectiveWorkspaceRoot(configRoot, workspaceRoot)
	// When expectedIdentity is set (for example from a connected linked-worktree
	// MCP server), NEVER short-circuit via SamePath/isLinkedWorkspace: if the
	// removed worktree path was replaced by a symlink pointing to main, SamePath
	// would report equal and let the start run in main instead of failing closed.
	if expectedIdentity == nil && !isLinkedWorkspace(configRoot, ws) {
		return configRoot, workDir, nil, nil
	}
	roots, err := verifyLiveLinkedWorktree(configRoot, ws)
	if err != nil {
		return "", "", nil, err
	}
	if expectedIdentity != nil && !roots.WorktreeIdentity.SameInstance(*expectedIdentity) {
		return "", "", nil, exitError(ExitUnavailable, fmt.Sprintf("linked worktree at %s was removed or recreated since this dispatch server connected; reconnect the agent-layer MCP server to start new work", ws))
	}
	canonicalWorkDir, err := validateWorkspaceWorkDir(roots.WorkspaceRoot, workDir)
	if err != nil {
		return "", "", nil, err
	}
	id := roots.WorktreeIdentity
	return roots.WorkspaceRoot, canonicalWorkDir, &id, nil
}

// checkCodexLinkedWorktreeTrust fails closed before launching headless Codex in
// a linked Git worktree when an external (user-level or explicit foreign)
// CODEX_HOME does not trust the worktree, since native Codex would silently
// drop the worktree's approvals, rules, and project MCP layer.
func checkCodexLinkedWorktreeTrust(project *config.ProjectConfig, agent string, env []string) error {
	if project == nil || !project.IsLinkedWorktree() || agent != AgentCodex {
		return nil
	}
	if env == nil {
		env = os.Environ()
	}
	if prereq := sync.CheckLinkedWorktreeCodexTrust(project.Root, project.EffectiveWorkspaceRoot(), env, project.Env, project.Config.Agents.Codex); prereq != nil {
		return exitError(ExitConfig, prereq.Error())
	}
	return nil
}

// validateContinuationOrigin enforces that a conversation started in a linked
// Git worktree always continues inside that exact live worktree instance (same
// WorktreeIdentity) with a physically contained working directory.
func validateContinuationOrigin(configRoot string, opts ContinueOptions, session Session) (workspaceRoot, workDir string, identity *projectroot.WorktreeIdentity, err error) {
	if session.OriginWorkspaceRoot == "" {
		ws := effectiveWorkspaceRoot(configRoot, opts.WorkspaceRoot)
		if opts.expectedWorktreeIdentity != nil || isLinkedWorkspace(configRoot, ws) {
			return validateStartWorkspace(configRoot, ws, opts.WorkDir, opts.expectedWorktreeIdentity)
		}
		return configRoot, opts.WorkDir, nil, nil
	}
	roots, err := verifyLiveLinkedWorktree(configRoot, session.OriginWorkspaceRoot)
	if err != nil {
		return "", "", nil, exitError(ExitUnavailable, fmt.Sprintf("cannot continue dispatch conversation %q: original linked worktree %s is no longer available (%v)", session.Name, session.OriginWorkspaceRoot, err))
	}
	if session.OriginWorktreeIdentity == nil || !roots.WorktreeIdentity.SameInstance(*session.OriginWorktreeIdentity) {
		return "", "", nil, exitError(ExitUnavailable, fmt.Sprintf("cannot continue dispatch conversation %q: linked worktree at %s was removed or recreated and no longer matches the original worktree", session.Name, session.OriginWorkspaceRoot))
	}
	candidateWorkDir := session.OriginWorkDir
	if opts.WorkspaceRoot != "" && clients.SamePath(opts.WorkspaceRoot, session.OriginWorkspaceRoot) && opts.WorkDir != "" {
		candidateWorkDir = opts.WorkDir
	}
	if candidateWorkDir == "" {
		candidateWorkDir = roots.WorkspaceRoot
	}
	canonicalWorkDir, err := validateWorkspaceWorkDir(roots.WorkspaceRoot, candidateWorkDir)
	if err != nil {
		return "", "", nil, exitError(ExitUnavailable, fmt.Sprintf("cannot continue dispatch conversation %q: %v", session.Name, err))
	}
	id := roots.WorktreeIdentity
	return roots.WorkspaceRoot, canonicalWorkDir, &id, nil
}

// validateWorkerWorktreeOrigin re-checks linked-worktree identity and physical
// working-directory containment at the worker boundary before starting any
// provider process.
func validateWorkerWorktreeOrigin(configRoot, workspaceRoot, workDir string, session Session, expectedIdentity *projectroot.WorktreeIdentity) (string, string, error) {
	ws := effectiveWorkspaceRoot(configRoot, workspaceRoot)
	if session.OriginWorkspaceRoot == "" && expectedIdentity == nil && !isLinkedWorkspace(configRoot, ws) {
		return configRoot, workDir, nil
	}
	targetWorkspace := ws
	if session.OriginWorkspaceRoot != "" {
		if !clients.SamePath(targetWorkspace, session.OriginWorkspaceRoot) {
			return "", "", exitError(ExitUnavailable, fmt.Sprintf("dispatch worker workspace %s does not match conversation origin worktree %s", targetWorkspace, session.OriginWorkspaceRoot))
		}
		targetWorkspace = session.OriginWorkspaceRoot
	}
	roots, err := verifyLiveLinkedWorktree(configRoot, targetWorkspace)
	if err != nil {
		return "", "", exitError(ExitUnavailable, fmt.Sprintf("dispatch worker linked worktree %s is unavailable: %v", targetWorkspace, err))
	}
	identity := expectedIdentity
	if identity == nil {
		identity = session.OriginWorktreeIdentity
	}
	if identity == nil || !roots.WorktreeIdentity.SameInstance(*identity) {
		return "", "", exitError(ExitUnavailable, fmt.Sprintf("dispatch worker linked worktree at %s no longer matches its original worktree identity", targetWorkspace))
	}
	canonicalWorkDir, err := validateWorkspaceWorkDir(roots.WorkspaceRoot, workDir)
	if err != nil {
		return "", "", err
	}
	return roots.WorkspaceRoot, canonicalWorkDir, nil
}

func verifyLiveLinkedWorktree(configRoot, workspaceRoot string) (projectroot.ProjectRoots, error) {
	info, err := os.Lstat(workspaceRoot) // #nosec G703 -- workspaceRoot is a resolved project workspace path.
	if err != nil {
		return projectroot.ProjectRoots{}, wrapExitError(ExitUnavailable, fmt.Sprintf("linked worktree %s is inaccessible", workspaceRoot), err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return projectroot.ProjectRoots{}, exitError(ExitUnavailable, fmt.Sprintf("linked worktree %s must be a real directory", workspaceRoot))
	}
	roots, found, err := projectroot.FindProjectRoots(workspaceRoot)
	if err != nil {
		return projectroot.ProjectRoots{}, wrapExitError(ExitUnavailable, fmt.Sprintf("inspect linked worktree %s", workspaceRoot), err)
	}
	if !found || !roots.LinkedWorktree {
		return projectroot.ProjectRoots{}, exitError(ExitUnavailable, fmt.Sprintf("%s is not a live linked Git worktree for %s", workspaceRoot, configRoot))
	}
	if !clients.SamePath(roots.ConfigRoot, configRoot) || !clients.SamePath(roots.WorkspaceRoot, workspaceRoot) {
		return projectroot.ProjectRoots{}, exitError(ExitUnavailable, fmt.Sprintf("linked worktree %s does not belong to main checkout %s", workspaceRoot, configRoot))
	}
	return roots, nil
}

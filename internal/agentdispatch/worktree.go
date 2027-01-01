package agentdispatch

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/providertrust"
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
	return configRoot != "" && workspaceRoot != "" && !providerhome.SamePath(configRoot, workspaceRoot)
}

func validateWorkspaceWorkDir(workspaceRoot, workDir string) (string, error) {
	ws, err := canonicalExistingDir(workspaceRoot)
	if err != nil {
		return "", wrapExitError(ExitUnavailable, fmt.Sprintf("dispatch workspace %s is unavailable", workspaceRoot), err)
	}
	if strings.TrimSpace(workDir) == "" {
		return ws, nil
	}
	wd, err := canonicalExistingDir(workDir)
	if err != nil {
		return "", wrapExitError(ExitUnavailable, fmt.Sprintf("dispatch working directory %s is unavailable", workDir), err)
	}
	rel, err := filepath.Rel(ws, wd)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", exitError(ExitUnavailable, fmt.Sprintf("dispatch working directory %s resolves outside linked worktree %s", workDir, ws))
	}
	return wd, nil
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

func validateStartWorkspace(configRoot, workspaceRoot, workDir string) (string, string, error) {
	ws := effectiveWorkspaceRoot(configRoot, workspaceRoot)
	if !isLinkedWorkspace(configRoot, ws) {
		return configRoot, workDir, nil
	}
	roots, err := verifyLiveLinkedWorktree(configRoot, ws)
	if err != nil {
		return "", "", err
	}
	canonicalWorkDir, err := validateWorkspaceWorkDir(roots.WorkspaceRoot, workDir)
	if err != nil {
		return "", "", err
	}
	return roots.WorkspaceRoot, canonicalWorkDir, nil
}

func validateContinuationOrigin(configRoot string, opts ContinueOptions, session Session) (string, string, error) {
	if session.OriginWorkspaceRoot == "" || providerhome.SamePath(session.OriginWorkspaceRoot, configRoot) {
		callerInMain := !isLinkedWorkspace(configRoot, effectiveWorkspaceRoot(configRoot, opts.WorkspaceRoot))
		if callerInMain && opts.WorkDir != "" {
			return configRoot, opts.WorkDir, nil
		}
		if session.OriginWorkDir != "" {
			return configRoot, session.OriginWorkDir, nil
		}
		if callerInMain {
			return configRoot, opts.WorkDir, nil
		}
		return configRoot, configRoot, nil
	}
	roots, err := verifyLiveLinkedWorktree(configRoot, session.OriginWorkspaceRoot)
	if err != nil {
		return "", "", exitError(ExitUnavailable, fmt.Sprintf("cannot continue dispatch conversation %q: original linked worktree %s is no longer available (%v)", session.Name, session.OriginWorkspaceRoot, err))
	}
	candidateWorkDir := session.OriginWorkDir
	if opts.WorkspaceRoot != "" && providerhome.SamePath(opts.WorkspaceRoot, session.OriginWorkspaceRoot) && opts.WorkDir != "" {
		candidateWorkDir = opts.WorkDir
	}
	canonicalWorkDir, err := validateWorkspaceWorkDir(roots.WorkspaceRoot, candidateWorkDir)
	if err != nil {
		return "", "", exitError(ExitUnavailable, fmt.Sprintf("cannot continue dispatch conversation %q: %v", session.Name, err))
	}
	return roots.WorkspaceRoot, canonicalWorkDir, nil
}

func validateWorkerWorktreeOrigin(configRoot, workspaceRoot, workDir string, session Session) (string, string, error) {
	targetWorkspace := effectiveWorkspaceRoot(configRoot, workspaceRoot)
	if session.OriginWorkspaceRoot != "" {
		if !providerhome.SamePath(targetWorkspace, session.OriginWorkspaceRoot) {
			return "", "", exitError(ExitUnavailable, fmt.Sprintf("dispatch worker workspace %s does not match conversation origin %s", targetWorkspace, session.OriginWorkspaceRoot))
		}
		if providerhome.SamePath(session.OriginWorkspaceRoot, configRoot) {
			return configRoot, workDir, nil
		}
		targetWorkspace = session.OriginWorkspaceRoot
	} else if !isLinkedWorkspace(configRoot, targetWorkspace) {
		return configRoot, workDir, nil
	}
	roots, err := verifyLiveLinkedWorktree(configRoot, targetWorkspace)
	if err != nil {
		return "", "", exitError(ExitUnavailable, fmt.Sprintf("dispatch worker linked worktree %s is unavailable: %v", targetWorkspace, err))
	}
	canonicalWorkDir, err := validateWorkspaceWorkDir(roots.WorkspaceRoot, workDir)
	if err != nil {
		return "", "", err
	}
	return roots.WorkspaceRoot, canonicalWorkDir, nil
}

func verifyLiveLinkedWorktree(configRoot, workspaceRoot string) (projectroot.ProjectRoots, error) {
	roots, found, err := projectroot.FindProjectRoots(workspaceRoot)
	if err != nil {
		return projectroot.ProjectRoots{}, wrapExitError(ExitUnavailable, fmt.Sprintf("inspect linked worktree %s", workspaceRoot), err)
	}
	if !found || !roots.LinkedWorktree {
		return projectroot.ProjectRoots{}, exitError(ExitUnavailable, fmt.Sprintf("%s is not a live linked Git worktree for %s", workspaceRoot, configRoot))
	}
	if !providerhome.SamePath(roots.ConfigRoot, configRoot) || !providerhome.SamePath(roots.WorkspaceRoot, workspaceRoot) {
		return projectroot.ProjectRoots{}, exitError(ExitUnavailable, fmt.Sprintf("linked worktree %s does not belong to main checkout %s", workspaceRoot, configRoot))
	}
	return roots, nil
}

// LoadServerProject validates the workspace, configuration and benchmark policy
// before the server accepts any requests.
func LoadServerProject(root, workspaceRoot string, env []string) (*config.ProjectConfig, error) {
	if root == "" {
		return nil, exitError(ExitConfig, "repository root is required")
	}
	workspaceRoot = effectiveWorkspaceRoot(root, workspaceRoot)
	if isLinkedWorkspace(root, workspaceRoot) {
		roots, err := verifyLiveLinkedWorktree(root, workspaceRoot)
		if err != nil {
			return nil, err
		}
		workspaceRoot = roots.WorkspaceRoot
	}
	project, err := config.LoadProjectConfigForWorkspace(root, workspaceRoot)
	if err != nil {
		return nil, exitError(ExitConfig, err.Error())
	}
	if _, err := loadBenchmarkPolicy(env); err != nil {
		return nil, err
	}
	return project, nil
}

func checkProviderTrust(project *config.ProjectConfig, agent, workDir string, env []string) error {
	if project == nil {
		return nil
	}
	if env == nil {
		env = os.Environ()
	}
	switch agent {
	case AgentCodex:
		// App-server leaves out the Git check that `codex exec` makes, which
		// ignores folder trust and YOLO.
		workDir = providerhome.Canonical(cmp.Or(workDir, project.EffectiveWorkspaceRoot()))
		if _, found, err := projectroot.FindGitRoot(workDir); err != nil {
			return wrapExitError(ExitConfig, "find the Git repository for Codex dispatch", err)
		} else if !found {
			return exitError(ExitConfig, fmt.Sprintf("Codex dispatch must run inside a Git repository, and %s is not in one; run `git init` there or dispatch another agent", workDir))
		}
		if !project.IsLinkedWorktree() {
			return nil
		}
		if prereq := providertrust.CheckLinkedWorktreeCodexTrust(project, env, sync.IsLinkedWorktreeSynced); prereq != nil {
			return exitError(ExitConfig, prereq.Error())
		}
	case AgentGrok:
		// Merge project.Env before stripping parent overlay vars to match dispatchEnvironment.
		checkEnv := withoutInjectedGrokSessionEnv(clients.BuildEnv(env, project.Env, nil))
		if prereq := providertrust.CheckGrokTrust(project.Root, project.EffectiveWorkspaceRoot(), checkEnv, nil, project.Config.Agents.Grok); prereq != nil {
			return exitError(ExitConfig, prereq.Error())
		}
	}
	return nil
}

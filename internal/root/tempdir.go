package root

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// ContainingWorkspace returns the physical outermost workspace containing path,
// so a worktree nested under .agent-layer resolves to the project that owns it.
// Without a Git root or .agent-layer ancestor, it returns path itself. When Git
// discovery fails, the error accompanies the workspace found without Git, so a
// caller may still exclude that directory.
func ContainingWorkspace(path string) (string, error) {
	workspace := providerhome.ResolvePath(path)
	gitRoot, found, err := FindGitRoot(workspace)
	if found {
		workspace = gitRoot
	}
	for dir := workspace; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if filepath.Base(dir) == agentLayerDir {
			workspace = filepath.Dir(dir)
		}
	}
	return workspace, err
}

// MkdirTempOutside creates a private temporary directory outside every
// workspace, each a path from ContainingWorkspace. It falls back to the system
// temporary directories when TMPDIR is unusable or resolves inside a workspace.
func MkdirTempOutside(pattern string, workspaces ...string) (string, error) {
	inside := func(path string) bool {
		return slices.ContainsFunc(workspaces, func(workspace string) bool { return projectpaths.Contains(workspace, path) })
	}
	var lastErr error
	for _, parent := range []string{os.TempDir(), "/tmp", "/var/tmp"} {
		parent = providerhome.ResolvePath(parent)
		if inside(parent) {
			continue
		}
		dir, err := os.MkdirTemp(parent, pattern)
		if err != nil {
			lastErr = err
			continue
		}
		// Recheck in case the parent was replaced after it was resolved.
		if !inside(providerhome.ResolvePath(dir)) {
			return dir, nil
		}
		_ = os.RemoveAll(dir)
	}
	if lastErr == nil {
		lastErr = errors.New("no temporary directory available outside the repository")
	}
	return "", lastErr
}

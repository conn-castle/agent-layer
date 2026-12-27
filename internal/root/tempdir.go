package root

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// ContainingWorkspace includes worktrees nested under .agent-layer in the
// outermost workspace. On Git lookup failure it returns the boundary found
// without Git alongside the error.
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

// CreateTempOutside tries temporary directories outside the given workspaces,
// which must be physical paths, as ContainingWorkspace returns.
// It discards the result and retries if the created path resolves inside one.
func CreateTempOutside(workspaces []string, create func(parent string) (path string, discard func(), err error)) (string, error) {
	inside := func(path string) bool {
		return slices.ContainsFunc(workspaces, func(root string) bool { return projectpaths.Contains(root, path) })
	}
	lastErr := errors.New("no temporary directory available outside the repository")
	for _, parent := range []string{os.TempDir(), "/tmp", "/var/tmp"} {
		parent = providerhome.ResolvePath(parent)
		if inside(parent) {
			continue
		}
		path, discard, err := create(parent)
		if err != nil {
			lastErr = err
			continue
		}
		if !inside(providerhome.ResolvePath(path)) {
			return path, nil
		}
		discard()
	}
	return "", lastErr
}

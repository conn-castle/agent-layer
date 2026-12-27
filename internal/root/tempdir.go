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
	var dir string
	err := createOutside(workspaces, func(parent string) (path string, discard func(), err error) {
		dir, err = os.MkdirTemp(parent, pattern)
		return dir, func() { _ = os.RemoveAll(dir) }, err
	})
	if err != nil {
		return "", err
	}
	return dir, nil
}

// CreateTempOutside is MkdirTempOutside for a private file. The file is created
// exclusively and returned open, so data written to it reaches the checked file
// even if its path is replaced afterward.
func CreateTempOutside(pattern string, workspaces ...string) (*os.File, error) {
	var file *os.File
	err := createOutside(workspaces, func(parent string) (path string, discard func(), err error) {
		file, err = os.CreateTemp(parent, pattern)
		if err != nil {
			return "", nil, err
		}
		return file.Name(), func() { _ = file.Close(); _ = os.Remove(file.Name()) }, nil
	})
	if err != nil {
		return nil, err
	}
	return file, nil
}

// createOutside calls create with each temporary directory outside workspaces
// until the created path is also outside them, discarding any that is not.
func createOutside(workspaces []string, create func(parent string) (path string, discard func(), err error)) error {
	inside := func(path string) bool {
		path = providerhome.ResolvePath(path)
		return slices.ContainsFunc(workspaces, func(workspace string) bool { return projectpaths.Contains(workspace, path) })
	}
	var lastErr error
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
		// Recheck in case the parent was replaced after it was resolved.
		if !inside(path) {
			return nil
		}
		discard()
	}
	if lastErr == nil {
		lastErr = errors.New("no temporary directory available outside the repository")
	}
	return lastErr
}

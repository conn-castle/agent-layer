package sync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// LoadSources reads the one combined skill-source snapshot every projection is
// built from: configuration, environment, instructions, the user-managed skill
// tier, and the imported skill tier.
//
// It enforces the ownership invariants that only apply once both tiers exist:
// an imported directory with no lock entry is an actionable error, and one
// normalized skill name may not exist in both tiers.
//
// Locked production loaders prune empty immediate children of
// `.agent-layer/skills/` before calling LoadSources so sync, launch, dispatch,
// and skill-import share that cleanup. Direct LoadSources callers still reject
// empty skill directories.
//
// Callers must already hold the project lock; use WithLockedProject unless the
// lock is held for a larger operation.
func LoadSources(fsys fs.FS, root string) (*config.ProjectConfig, error) {
	return LoadSourcesForWorkspace(fsys, root, root)
}

// LoadSourcesForWorkspace loads project sources from configRoot (via fsys)
// while anchoring WorkspaceRoot and AL_REPO_ROOT to workspaceRoot.
func LoadSourcesForWorkspace(fsys fs.FS, configRoot, workspaceRoot string) (*config.ProjectConfig, error) {
	return loadSourcesForWorkspace(fsys, configRoot, workspaceRoot, nil)
}

func loadSourcesForWorkspace(fsys fs.FS, configRoot, workspaceRoot string, proposed *config.Config) (*config.ProjectConfig, error) {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	var project *config.ProjectConfig
	var err error
	if proposed == nil {
		project, err = config.LoadProjectConfigForWorkspaceFS(fsys, configRoot, workspaceRoot)
	} else {
		project, err = config.LoadProjectConfigWithConfigForWorkspaceFS(fsys, configRoot, workspaceRoot, proposed)
	}
	if err != nil {
		return nil, err
	}
	combined, err := config.CombineImportedSkillsFS(fsys, configRoot, project.Skills)
	if err != nil {
		return nil, err
	}
	project.Skills = combined
	return project, nil
}

// LoadSourcesLocked prunes empty user-managed skill directories and loads the
// combined source snapshot using proposed, or the on-disk config when it is nil.
// Callers must already hold the project lock and recover interrupted imports.
// A proposed config is validated by its caller before source loading, so pending
// config writes use the same pruning and ownership checks as ordinary sync.
func LoadSourcesLocked(sys System, fsys fs.FS, root string, proposed *config.Config) (*config.ProjectConfig, error) {
	return LoadSourcesLockedForWorkspace(sys, fsys, root, root, proposed)
}

// LoadSourcesLockedForWorkspace is LoadSourcesLocked with explicit configRoot
// (main checkout) and workspaceRoot (active worktree).
func LoadSourcesLockedForWorkspace(sys System, fsys fs.FS, configRoot, workspaceRoot string, proposed *config.Config) (*config.ProjectConfig, error) {
	if sys == nil {
		return nil, fmt.Errorf(messages.SyncSystemRequired)
	}
	if err := removeEmptyDeployedSkillDirs(sys, configRoot); err != nil {
		return nil, err
	}
	return loadSourcesForWorkspace(fsys, configRoot, workspaceRoot, proposed)
}

// removeEmptyDeployedSkillDirs removes empty immediate children from the
// user-managed skill source directory before source loading validates them.
// Nonempty directories and every other entry type remain subject to the normal
// strict skill validation path.
func removeEmptyDeployedSkillDirs(sys System, root string) error {
	skillsRoot := filepath.Join(root, ".agent-layer", "skills")
	entries, err := sys.ReadDir(skillsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf(messages.SyncReadFailedFmt, skillsRoot, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillDir := filepath.Join(skillsRoot, entry.Name())
		children, err := sys.ReadDir(skillDir)
		if err != nil {
			return fmt.Errorf(messages.SyncReadFailedFmt, skillDir, err)
		}
		if len(children) != 0 {
			continue
		}
		if err := sys.Remove(skillDir); err != nil {
			return fmt.Errorf(messages.SyncRemoveFailedFmt, skillDir, err)
		}
	}
	return nil
}

// LoadLockedSources acquires the project lock and returns the combined source
// snapshot. It is the entry point for callers that need the validated snapshot
// but do not perform their own writes under the lock.
func LoadLockedSources(sys System, root string) (*config.ProjectConfig, error) {
	return LoadLockedSourcesForWorkspace(sys, root, root)
}

// LoadLockedSourcesForWorkspace acquires configRoot's project lock and returns
// the combined source snapshot anchored to workspaceRoot.
func LoadLockedSourcesForWorkspace(sys System, configRoot, workspaceRoot string) (*config.ProjectConfig, error) {
	var project *config.ProjectConfig
	err := WithLockedProjectForWorkspace(sys, configRoot, workspaceRoot, func(loaded *config.ProjectConfig) error {
		project = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return project, nil
}

// WithLockedProject acquires the project lock, loads the combined source
// snapshot inside the critical section, and runs fn with it.
func WithLockedProject(sys System, root string, fn func(*config.ProjectConfig) error) error {
	return WithLockedProjectForWorkspace(sys, root, root, fn)
}

// WithLockedProjectForWorkspace acquires configRoot's project lock, loads the
// combined source snapshot anchored to workspaceRoot inside the critical
// section, and runs fn with it.
func WithLockedProjectForWorkspace(sys System, configRoot, workspaceRoot string, fn func(*config.ProjectConfig) error) error {
	if sys == nil {
		return fmt.Errorf(messages.SyncSystemRequired)
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	_, err := withProjectSyncLock(sys, configRoot, func() (*Result, error) {
		project, loadErr := LoadSourcesLockedForWorkspace(sys, os.DirFS(configRoot), configRoot, workspaceRoot, nil)
		if loadErr != nil {
			return nil, loadErr
		}
		return &Result{}, fn(project)
	})
	return err
}

// ProjectLocked regenerates every output from the combined source snapshot.
//
// Callers must already hold the project lock; skill import operations use it to
// project committed source state without releasing and reacquiring the lock,
// which would let another writer interleave.
func ProjectLocked(sys System, root string) (*Result, error) {
	if sys == nil {
		return nil, fmt.Errorf(messages.SyncSystemRequired)
	}
	project, err := LoadSourcesLocked(sys, os.DirFS(root), root, nil)
	if err != nil {
		return nil, err
	}
	return runWithProjectLocked(sys, root, project)
}

package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
)

// loadSourcesForWorkspace combines local and imported project skills, validating
// ownership across both tiers. The caller protects the read and handles empty
// skill directories according to whether the operation can modify sources.
func loadSourcesForWorkspace(fsys fs.FS, configRoot, workspaceRoot string, proposed *config.Config) (*config.ProjectConfig, error) {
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

// ValidateConfigLocked checks a proposed configuration against project sources
// and User Config before writing it. The caller must hold the project lock and
// have recovered interrupted imports. Like sync, it prunes empty skill directories.
func ValidateConfigLocked(ctx context.Context, root string, proposed *config.Config) error {
	_, err := PolicyForEnv(nil).loadSourcesLocked(ctx, realSystem{}, root, root, proposed)
	return err
}

// loadSourcesLocked requires a recovered project under its exclusive lock.
// Acquire the User Config lock only after the project lock.
func (p Policy) loadSourcesLocked(ctx context.Context, sys system, configRoot, workspaceRoot string, proposed *config.Config) (*config.ProjectConfig, error) {
	if err := removeEmptyDeployedSkillDirs(sys, configRoot); err != nil {
		return nil, err
	}
	project, err := loadSourcesForWorkspace(os.DirFS(configRoot), configRoot, workspaceRoot, proposed)
	if err != nil {
		return nil, err
	}
	if err := p.composeUserConfig(ctx, project, false); err != nil {
		return nil, err
	}
	return project, nil
}

func (p Policy) composeUserConfig(ctx context.Context, project *config.ProjectConfig, readOnly bool) error {
	return config.LoadAndComposeUserConfig(ctx, project, config.UserConfigLoadOptions{
		ReadOnly:      readOnly,
		Env:           p.env,
		DisabledByEnv: p.DisableUserConfig,
	})
}

// removeEmptyDeployedSkillDirs removes empty immediate children from the
// user-managed skill source directory before source loading validates them.
// Nonempty directories and every other entry type remain subject to the normal
// strict skill validation path.
func removeEmptyDeployedSkillDirs(sys system, root string) error {
	skillsRoot := config.DefaultPaths(root).SkillsDir
	entries, err := sys.ReadDir(skillsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf(messages.SyncReadFailedFmt, skillsRoot, err)
	}
	_, err = filterEmptySkills(entries, skillsRoot, sys.ReadDir, sys.Remove)
	return err
}

// filterEmptySkills omits exactly the directories sync prunes. A nil remove
// function leaves the directories untouched for the preview.
func filterEmptySkills(entries []fs.DirEntry, root string, readDir func(string) ([]fs.DirEntry, error), remove func(string) error) ([]fs.DirEntry, error) {
	kept := entries[:0]
	for _, entry := range entries {
		if !entry.IsDir() {
			kept = append(kept, entry)
			continue
		}
		dir := filepath.Join(root, entry.Name())
		children, err := readDir(dir)
		if err != nil {
			return nil, fmt.Errorf(messages.SyncReadFailedFmt, dir, err)
		}
		if len(children) != 0 {
			kept = append(kept, entry)
			continue
		}
		if remove != nil {
			if err := remove(dir); err != nil {
				return nil, fmt.Errorf(messages.SyncRemoveFailedFmt, dir, err)
			}
		}
	}
	return kept, nil
}

// LoadSourcesForInspect takes read-only locks in project then User Config order
// when the lock files exist. It neither recovers imports nor changes sources.
func LoadSourcesForInspect(ctx context.Context, configRoot, workspaceRoot string) (*config.ProjectConfig, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var project *config.ProjectConfig
	err := projectlock.WithReadOnlyDir(ctx, projectlock.RealSystem{}, config.DefaultPaths(configRoot).BaseDir, func() error {
		var loadErr error
		project, loadErr = loadSourcesReadOnlyForWorkspace(ctx, configRoot, workspaceRoot)
		return loadErr
	})
	if err != nil {
		return nil, err
	}
	return project, nil
}

// previewFS hides only the empty project skill directories sync would prune.
type previewFS struct {
	fs.FS
	skills []fs.DirEntry
}

// Stat keeps the wrapped filesystem's non-opening Stat; without it fs.Stat falls
// back to Open, which blocks on a FIFO.
func (p *previewFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(p.FS, name) }

func (p *previewFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name != filepath.ToSlash(config.DefaultPaths("").SkillsDir) {
		return fs.ReadDir(p.FS, name)
	}
	if p.skills != nil {
		return p.skills, nil
	}
	entries, err := fs.ReadDir(p.FS, name)
	if err != nil {
		return nil, err
	}
	p.skills, err = filterEmptySkills(entries, name, func(dir string) ([]fs.DirEntry, error) { return fs.ReadDir(p.FS, dir) }, nil)
	return p.skills, err
}

func loadSourcesReadOnlyForWorkspace(ctx context.Context, configRoot, workspaceRoot string) (*config.ProjectConfig, error) {
	pending, err := skilljournal.HasPendingStagingInDir(config.DefaultPaths(configRoot).BaseDir)
	if err != nil {
		return nil, err
	}
	if pending != "" {
		return nil, fmt.Errorf("unfinished project import transaction at %s; run 'al sync' or an 'al skills'/'al instructions' command to recover", pending)
	}
	project, err := loadSourcesForWorkspace(&previewFS{FS: os.DirFS(configRoot)}, configRoot, workspaceRoot, nil)
	if err != nil {
		return nil, err
	}
	if err := PolicyForEnv(nil).composeUserConfig(ctx, project, true); err != nil {
		return nil, err
	}
	return project, nil
}

// LoadProjectForWorkspace acquires configRoot's project lock, recovers imports,
// prunes empty skill directories and releases the lock before returning the
// snapshot. Use LoadSourcesForInspect for read-only inspection.
func (p Policy) LoadProjectForWorkspace(ctx context.Context, configRoot, workspaceRoot string) (*config.ProjectConfig, error) {
	var project *config.ProjectConfig
	err := p.WithLockedProjectForWorkspace(ctx, configRoot, workspaceRoot, func(loaded *config.ProjectConfig) error {
		project = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return project, nil
}

// WithLockedProjectForWorkspace acquires configRoot's project lock, recovers
// interrupted imports, and loads the snapshot anchored to workspaceRoot.
// It holds the project lock through fn. The callback must not reacquire it.
func (p Policy) WithLockedProjectForWorkspace(ctx context.Context, configRoot, workspaceRoot string, fn func(*config.ProjectConfig) error) error {
	return p.withLockedProjectForWorkspace(ctx, realSystem{}, configRoot, workspaceRoot, fn)
}

func (p Policy) withLockedProjectForWorkspace(ctx context.Context, sys system, configRoot, workspaceRoot string, fn func(*config.ProjectConfig) error) error {
	return withProjectSyncLock(ctx, configRoot, func() error {
		project, err := p.loadSourcesLocked(ctx, sys, configRoot, workspaceRoot, nil)
		if err != nil {
			return err
		}
		return fn(project)
	})
}

// ProjectLocked reloads committed sources and regenerates all outputs after an
// import. The caller must hold the project lock and have recovered interrupted
// imports. Reacquiring the lock would let another writer interleave.
func ProjectLocked(root string) (*Result, error) {
	ctx := context.Background()
	policy := PolicyForEnv(nil)
	project, err := policy.loadSourcesLocked(ctx, realSystem{}, root, root, nil)
	if err != nil {
		return nil, err
	}
	return policy.RunLockedProjectForWorkspace(ctx, root, root, project)
}

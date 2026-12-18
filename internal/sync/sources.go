package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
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

// LoadSourcesLocked prunes empty user-managed skill directories, loads the
// combined project source snapshot, and composes machine-level User Config
// under the user-scope lock (preserving ProjectLock -> UserLock ordering).
// Callers must already hold the project lock and recover interrupted imports.
func LoadSourcesLocked(sys System, fsys fs.FS, root string, proposed *config.Config) (*config.ProjectConfig, error) {
	return LoadSourcesLockedForWorkspace(sys, fsys, root, root, proposed)
}

// LoadSourcesLockedForWorkspace is LoadSourcesLocked with explicit configRoot
// (main checkout) and workspaceRoot (active worktree).
func LoadSourcesLockedForWorkspace(sys System, fsys fs.FS, configRoot, workspaceRoot string, proposed *config.Config) (*config.ProjectConfig, error) {
	return loadSourcesLockedForWorkspaceWithEnv(context.Background(), sys, fsys, configRoot, workspaceRoot, proposed, nil)
}

func loadSourcesLockedForWorkspaceWithEnv(ctx context.Context, sys System, fsys fs.FS, configRoot, workspaceRoot string, proposed *config.Config, env []string) (*config.ProjectConfig, error) {
	if sys == nil {
		return nil, fmt.Errorf(messages.SyncSystemRequired)
	}
	if err := removeEmptyDeployedSkillDirs(sys, configRoot); err != nil {
		return nil, err
	}
	project, err := loadSourcesForWorkspace(fsys, configRoot, workspaceRoot, proposed)
	if err != nil {
		return nil, err
	}
	if err := ComposeUserConfig(ctx, sys, project, env); err != nil {
		return nil, err
	}
	return project, nil
}

// ComposeUserConfig composes machine-level User Config into project under the
// user-scope lock, resolving User Config settings from env when non-nil.
// Callers holding the project lock keep the ProjectLock -> UserLock ordering.
func ComposeUserConfig(ctx context.Context, sys System, project *config.ProjectConfig, env []string) error {
	return composeUserConfig(ctx, sys, project, env, projectlock.WithDirContext)
}

type dirLock func(context.Context, projectlock.System, string, func() error) error

func composeUserConfig(ctx context.Context, sys System, project *config.ProjectConfig, env []string, lockUser dirLock) error {
	// When neither an absolute XDG_CONFIG_HOME nor a home directory is
	// available (e.g. `env -i`), User Config is absent so ordinary project
	// sync/launch/dispatch preserve zero-breaking-change behavior.
	userDir, dirErr := resolveUserConfigDir(env)
	disabled := userConfigDisabled(sys, env)
	if disabled || dirErr != nil || !config.UserConfigEnabled(project.Config) {
		config.ComposeUserConfig(project, nil, userDir, disabled)
		return nil //nolint:nilerr // Unresolvable HOME/XDG means no User Config is configured.
	}
	resolvedDir, dirExists, err := config.ResolveUserConfigDir(userDir)
	if err != nil {
		return err
	}
	var loadedUser *config.LoadedUserConfig
	if dirExists {
		exists, existsErr := config.UserConfigExists(resolvedDir)
		if existsErr != nil {
			return existsErr
		}
		if exists {
			load := func() error {
				pending, stagingErr := skilljournal.HasPendingStagingInDir(resolvedDir)
				if stagingErr != nil {
					return stagingErr
				}
				if pending != "" {
					return fmt.Errorf("unfinished User Config import transaction at %s; run an 'al skills' or 'al instructions' command with '--user-config' to recover", pending)
				}
				stillExists, stillErr := config.UserConfigExists(resolvedDir)
				if stillErr != nil || !stillExists {
					return stillErr
				}
				var loadErr error
				loadedUser, loadErr = config.LoadUserConfig(resolvedDir)
				return loadErr
			}
			err = lockUser(ctx, sys, resolvedDir, load)
			if err != nil {
				return err
			}
		}
	}
	config.ComposeUserConfig(project, loadedUser, userDir, false)
	return nil
}

func userConfigDisabled(sys System, env []string) bool {
	if env != nil {
		if hasBenchmarkEnvMarker(env) {
			return true
		}
		if disabled, set := config.UserConfigDisabledInEnviron(env); set {
			return disabled
		}
	}
	return sys.DisableUserConfig()
}

func hasBenchmarkEnvMarker(env []string) bool {
	for _, entry := range env {
		for _, key := range []string{config.EnvBenchmarkWorkspace, config.EnvBenchmarkDispatchTargets} {
			if val, ok := strings.CutPrefix(entry, key+"="); ok && strings.TrimSpace(val) != "" {
				return true
			}
		}
	}
	return false
}

func resolveUserConfigDir(env []string) (string, error) {
	if env != nil {
		return config.UserConfigDirFromEnviron(env)
	}
	return config.UserConfigDir()
}

// removeEmptyDeployedSkillDirs removes empty immediate children from the
// user-managed skill source directory before source loading validates them.
// Nonempty directories and every other entry type remain subject to the normal
// strict skill validation path.
func removeEmptyDeployedSkillDirs(sys System, root string) error {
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

// LoadSourcesReadOnlyForWorkspace loads the combined project and User Config
// snapshot without acquiring the project lock, recovering interrupted project
// imports, or pruning empty skill directories. Pending project import staging
// fails loudly so read-only queries never mutate project state.
func LoadSourcesReadOnlyForWorkspace(ctx context.Context, sys System, configRoot, workspaceRoot string, env []string) (*config.ProjectConfig, error) {
	return loadSourcesReadOnlyForWorkspace(ctx, sys, os.DirFS(configRoot), configRoot, workspaceRoot, env, projectlock.WithDirContext)
}

// LoadSourcesForShow reads both scopes without creating either lock file.
func LoadSourcesForShow(ctx context.Context, sys System, configRoot, workspaceRoot string) (*config.ProjectConfig, error) {
	if sys == nil {
		return nil, fmt.Errorf(messages.SyncSystemRequired)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var project *config.ProjectConfig
	err := projectlock.WithReadOnlyDir(ctx, sys, config.DefaultPaths(configRoot).BaseDir, func() error {
		var loadErr error
		project, loadErr = loadSourcesReadOnlyForWorkspace(ctx, sys, &previewFS{FS: os.DirFS(configRoot)}, configRoot, workspaceRoot, nil, projectlock.WithReadOnlyDir)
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

func loadSourcesReadOnlyForWorkspace(ctx context.Context, sys System, fsys fs.FS, configRoot, workspaceRoot string, env []string, lockUser dirLock) (*config.ProjectConfig, error) {
	if sys == nil {
		return nil, fmt.Errorf(messages.SyncSystemRequired)
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pending, err := skilljournal.HasPendingStagingInDir(config.DefaultPaths(configRoot).BaseDir)
	if err != nil {
		return nil, err
	}
	if pending != "" {
		return nil, fmt.Errorf("unfinished project import transaction at %s; run 'al sync' or an 'al skills'/'al instructions' command to recover", pending)
	}
	project, err := LoadSourcesForWorkspace(fsys, configRoot, workspaceRoot)
	if err != nil {
		return nil, err
	}
	if err := composeUserConfig(ctx, sys, project, env, lockUser); err != nil {
		return nil, err
	}
	return project, nil
}

// LoadLockedSources acquires the project lock and returns the combined source
// snapshot. It is the entry point for callers that need the validated snapshot
// but do not perform their own writes under the lock.
func LoadLockedSources(sys System, root string) (*config.ProjectConfig, error) {
	return LoadLockedSourcesForWorkspace(context.Background(), sys, root, root, nil)
}

// LoadLockedSourcesForWorkspace acquires configRoot's project lock and returns
// the combined source snapshot anchored to workspaceRoot, resolving User
// Config settings from env when non-nil.
func LoadLockedSourcesForWorkspace(ctx context.Context, sys System, configRoot, workspaceRoot string, env []string) (*config.ProjectConfig, error) {
	var project *config.ProjectConfig
	err := WithLockedProjectForWorkspaceWithEnv(ctx, sys, configRoot, workspaceRoot, env, func(loaded *config.ProjectConfig) error {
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
	return WithLockedProjectForWorkspaceWithEnv(context.Background(), sys, configRoot, workspaceRoot, nil, fn)
}

// WithLockedProjectForWorkspaceWithEnv acquires configRoot's project lock,
// loads the combined source snapshot (resolving User Config from env when
// non-nil), and runs fn with it.
func WithLockedProjectForWorkspaceWithEnv(ctx context.Context, sys System, configRoot, workspaceRoot string, env []string, fn func(*config.ProjectConfig) error) error {
	if sys == nil {
		return fmt.Errorf(messages.SyncSystemRequired)
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	_, err := withProjectSyncLockContext(ctx, sys, configRoot, func() (*Result, error) {
		project, loadErr := loadSourcesLockedForWorkspaceWithEnv(ctx, sys, os.DirFS(configRoot), configRoot, workspaceRoot, nil, env)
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

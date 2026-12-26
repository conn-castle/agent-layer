package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
	"github.com/conn-castle/agent-layer/internal/skilltree"
	"github.com/conn-castle/agent-layer/internal/templates"
)

const (
	// EnvNoUserConfig disables machine-level User Config loading for the current
	// process when set to any non-empty value.
	EnvNoUserConfig = "AL_NO_USER_CONFIG"

	// EnvXDGConfigHome specifies the base directory for XDG user configuration.
	EnvXDGConfigHome = "XDG_CONFIG_HOME"

	userConfigAppDirName = "agent-layer"
)

// UserConfig is the machine-level configuration loaded from
// $XDG_CONFIG_HOME/agent-layer/config.toml. It supports instructions and skills only.
type UserConfig struct {
	Instructions InstructionsConfig `toml:"instructions"`
	Skills       SkillsConfig       `toml:"skills"`
}

// LoadedUserConfig holds the validated machine-level User Config sources.
type LoadedUserConfig struct {
	Instructions []InstructionFile
	Skills       []Skill
}

// UserConfigLoadOptions configures locked machine-level User Config loading
// and composition.
type UserConfigLoadOptions struct {
	// ReadOnly acquires a shared, non-creating read lock instead of an exclusive
	// writer lock. Read-only callers never create sync.lock in User Config.
	ReadOnly bool
	// LockSystem overrides the lock system implementation (defaults to projectlock.RealSystem{}).
	LockSystem projectlock.System
	// Env overrides process environment lookups for XDG_CONFIG_HOME, HOME,
	// AL_NO_USER_CONFIG, and benchmark isolation markers when non-nil.
	Env []string
	// Disabled forces User Config disabled when Env does not explicitly set
	// AL_NO_USER_CONFIG (for example benchmark isolation).
	Disabled bool
	// FailOnDirError returns a *UserConfigPathError instead of treating an
	// unresolvable HOME/XDG_CONFIG_HOME directory as not configured.
	FailOnDirError bool
}

// UserConfigPendingStagingError reports an unfinished User Config import
// transaction that blocks reading User Config until recovered.
type UserConfigPendingStagingError struct {
	StagingDir string
}

// Error returns the recovery guidance for the pending User Config transaction.
func (e *UserConfigPendingStagingError) Error() string {
	return fmt.Sprintf("unfinished User Config import transaction at %s; run an 'al skills' or 'al instructions' command with '--user-config' to recover", e.StagingDir)
}

// UserConfigPathError reports a failure resolving or validating the User Config
// directory or config.toml path before acquiring its lock.
type UserConfigPathError struct {
	// UnresolvedDir is true when neither HOME nor an absolute XDG_CONFIG_HOME
	// could be resolved.
	UnresolvedDir bool
	Err           error
}

// Error returns the underlying path error message.
func (e *UserConfigPathError) Error() string { return e.Err.Error() }

// Unwrap returns the underlying path error.
func (e *UserConfigPathError) Unwrap() error { return e.Err }

// LoadAndComposeUserConfig resolves, locks, loads, and composes machine-level
// User Config into project while honoring ctx cancellation and opts.
// Callers already holding a project lock preserve ProjectLock -> UserLock
// ordering. Read-only callers (opts.ReadOnly = true) never create sync.lock.
func LoadAndComposeUserConfig(ctx context.Context, project *ProjectConfig, opts UserConfigLoadOptions) error {
	if project == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	userDir, dirErr := resolveUserConfigDirFromOptions(opts.Env)
	disabledByEnv := resolveUserConfigDisabled(opts)
	if disabledByEnv || !UserConfigEnabled(project.Config) {
		ComposeUserConfig(project, nil, userDir, disabledByEnv)
		return nil
	}
	if dirErr != nil {
		ComposeUserConfig(project, nil, "", false)
		if opts.FailOnDirError {
			return &UserConfigPathError{UnresolvedDir: true, Err: dirErr}
		}
		return nil
	}

	project.UserConfig = UserConfigReport{Path: userDir}
	resolvedDir, dirExists, err := ResolveUserConfigDir(userDir)
	if err != nil {
		return &UserConfigPathError{Err: err}
	}
	if !dirExists {
		ComposeUserConfig(project, nil, userDir, false)
		return nil
	}
	exists, err := UserConfigExists(resolvedDir)
	if err != nil {
		return &UserConfigPathError{Err: err}
	}
	if !exists {
		ComposeUserConfig(project, nil, userDir, false)
		return nil
	}

	lockSys := opts.LockSystem
	if lockSys == nil {
		lockSys = projectlock.RealSystem{}
	}
	lockUser := projectlock.WithDirContext
	if opts.ReadOnly {
		lockUser = projectlock.WithReadOnlyDir
	}

	var loadedUser *LoadedUserConfig
	if err := lockUser(ctx, lockSys, resolvedDir, func() error {
		pending, stagingErr := skilljournal.HasPendingStagingInDir(resolvedDir)
		if stagingErr != nil {
			return stagingErr
		}
		if pending != "" {
			return &UserConfigPendingStagingError{StagingDir: pending}
		}
		stillExists, stillErr := UserConfigExists(resolvedDir)
		if stillErr != nil || !stillExists {
			return stillErr
		}
		var loadErr error
		loadedUser, loadErr = LoadUserConfig(resolvedDir)
		return loadErr
	}); err != nil {
		return err
	}

	ComposeUserConfig(project, loadedUser, userDir, false)
	return nil
}

func resolveUserConfigDirFromOptions(env []string) (string, error) {
	if env != nil {
		return UserConfigDirFromEnviron(env)
	}
	return UserConfigDir()
}

func resolveUserConfigDisabled(opts UserConfigLoadOptions) bool {
	if opts.Env != nil {
		if userConfigDisabledByBenchmarkInEnviron(opts.Env) {
			return true
		}
		if disabled, set := UserConfigDisabledInEnviron(opts.Env); set {
			return disabled
		}
	}
	return opts.Disabled || UserConfigDisabledByEnv()
}

func userConfigDisabledByBenchmarkInEnviron(env []string) bool {
	for _, key := range []string{EnvBenchmarkWorkspace, EnvBenchmarkDispatchTargets} {
		if val, ok := lookupEnviron(env, key); ok && strings.TrimSpace(val) != "" {
			return true
		}
	}
	return false
}

// UserConfigDisabledByEnv reports whether machine-level User Config is disabled
// in the current process environment via AL_NO_USER_CONFIG or benchmark isolation markers.
func UserConfigDisabledByEnv() bool {
	return strings.TrimSpace(os.Getenv(EnvNoUserConfig)) != "" || UserConfigDisabledByBenchmarkEnv()
}

// UserConfigDisabledByBenchmarkEnv reports whether benchmark isolation markers
// disable machine-level User Config in the current process environment.
func UserConfigDisabledByBenchmarkEnv() bool {
	return strings.TrimSpace(os.Getenv(EnvBenchmarkWorkspace)) != "" ||
		strings.TrimSpace(os.Getenv(EnvBenchmarkDispatchTargets)) != ""
}

// UserConfigDisabledInEnviron reports whether machine-level User Config is
// explicitly configured via AL_NO_USER_CONFIG in the provided KEY=VALUE
// environment slice. The second return value is true when the key was present.
func UserConfigDisabledInEnviron(env []string) (disabled bool, set bool) {
	val, ok := lookupEnviron(env, EnvNoUserConfig)
	return strings.TrimSpace(val) != "", ok
}

// UserConfigDir resolves the machine-level User Config directory using
// $XDG_CONFIG_HOME/agent-layer/ when XDG_CONFIG_HOME is set to an absolute path,
// falling back to ~/.config/agent-layer/ on both macOS and Linux.
func UserConfigDir() (string, error) {
	return UserConfigDirFromEnv(os.Getenv, os.UserHomeDir)
}

// UserConfigDirFromEnv resolves the machine-level User Config directory using
// custom environment and home-directory lookups. Relative XDG_CONFIG_HOME
// values are ignored per XDG Base Directory Specification.
func UserConfigDirFromEnv(getenv func(string) string, userHomeDir func() (string, error)) (string, error) {
	if xdg := strings.TrimSpace(getenv(EnvXDGConfigHome)); filepath.IsAbs(xdg) {
		return filepath.Join(xdg, userConfigAppDirName), nil
	}
	home, err := userHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory for User Config: %w", err)
	}
	return filepath.Join(home, ".config", userConfigAppDirName), nil
}

// UserConfigDirFromEnviron resolves the machine-level User Config directory
// from a KEY=VALUE environment slice, honoring XDG_CONFIG_HOME and HOME from
// that slice before falling back to os.UserHomeDir.
func UserConfigDirFromEnviron(env []string) (string, error) {
	return UserConfigDirFromEnv(
		func(key string) string {
			val, _ := lookupEnviron(env, key)
			return val
		},
		func() (string, error) {
			home, ok := lookupEnviron(env, "HOME")
			if !ok {
				return os.UserHomeDir()
			}
			if strings.TrimSpace(home) == "" {
				return "", fmt.Errorf("$HOME is not defined")
			}
			return home, nil
		},
	)
}

// lookupEnviron returns the last value of key in a KEY=VALUE environment slice.
func lookupEnviron(env []string, key string) (string, bool) {
	value, found := "", false
	for _, entry := range env {
		if rest, ok := strings.CutPrefix(entry, key+"="); ok {
			value, found = rest, true
		}
	}
	return value, found
}

// ResolveUserConfigDir cleans dir and resolves symlinks on the User Config root
// directory when it exists so lock acquisition and journal operations work with
// dotfile-manager symlinks (for example ~/.config/agent-layer -> ~/dotfiles/agent-layer).
// Returns (cleaned, false, nil) when dir does not exist; fails loudly on broken
// symlinks or non-directory targets.
func ResolveUserConfigDir(dir string) (string, bool, error) {
	if strings.TrimSpace(dir) == "" {
		return "", false, fmt.Errorf("user config directory is required")
	}
	cleaned := filepath.Clean(dir)
	info, err := os.Lstat(cleaned)
	if errors.Is(err, os.ErrNotExist) {
		return cleaned, false, nil
	}
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		info, err = os.Stat(cleaned)
		if errors.Is(err, os.ErrNotExist) {
			return "", false, fmt.Errorf("user config directory %s is a broken symlink", cleaned)
		}
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect User Config directory %s: %w", cleaned, err)
	}
	if !info.IsDir() {
		return "", false, fmt.Errorf("user config path %s must be a directory", cleaned)
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", false, fmt.Errorf("resolve User Config directory %s: %w", cleaned, err)
	}
	return resolved, true, nil
}

// UserConfigExists reports whether dir and dir/config.toml exist as a valid
// directory and regular file (following symlinks to valid targets). Missing
// directories or config.toml return (false, nil). Broken symlinks, non-directory
// dir, or non-regular config.toml fail loudly.
func UserConfigExists(dir string) (bool, error) {
	resolved, exists, err := ResolveUserConfigDir(dir)
	if err != nil || !exists {
		return false, err
	}
	configPath := UserPaths(resolved).ConfigPath
	cfgInfo, err := os.Lstat(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err == nil && cfgInfo.Mode()&os.ModeSymlink != 0 {
		cfgInfo, err = os.Stat(configPath)
		if errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("user config file %s is a broken symlink", configPath)
		}
	}
	if err != nil {
		return false, fmt.Errorf("inspect User Config file %s: %w", configPath, err)
	}
	if err := fsutil.RequireRegularFile(cfgInfo, configPath); err != nil {
		return false, err
	}
	return true, nil
}

// ParseUserConfig parses and strictly validates a machine-level User Config
// TOML document. Any section other than [instructions] and [skills] fails
// loudly with an actionable validation error.
func ParseUserConfig(data []byte, source string) (*UserConfig, error) {
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf(messages.ConfigInvalidConfigFmt, source, err)
	}
	var disallowed []string
	for key := range raw {
		if key != "instructions" && key != "skills" {
			disallowed = append(disallowed, "["+key+"]")
		}
	}
	if len(disallowed) > 0 {
		sort.Strings(disallowed)
		return nil, fmt.Errorf(
			"%w: %s: disallowed section(s) %s in User Config; User Config supports only [instructions] and [skills] — move project settings to .agent-layer/config.toml",
			ErrConfigValidation,
			source,
			strings.Join(disallowed, ", "),
		)
	}

	var cfg UserConfig
	decoder := toml.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%w: %s: unrecognized keys in User Config: %w", ErrConfigValidation, source, err)
	}
	if err := validateInstructionsWithDir(source, cfg.Instructions, "instructions"); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConfigValidation, err)
	}
	if err := validateSkills(source, cfg.Skills); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConfigValidation, err)
	}
	return &cfg, nil
}

// LoadUserConfig reads and validates machine-level User Config from disk at dir.
func LoadUserConfig(dir string) (*LoadedUserConfig, error) {
	resolved, exists, err := ResolveUserConfigDir(dir)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("missing User Config file %s: %w", UserPaths(dir).ConfigPath, os.ErrNotExist)
	}
	paths := UserPaths(resolved)
	if cfgExists, err := UserConfigExists(resolved); err != nil {
		return nil, err
	} else if !cfgExists {
		return nil, fmt.Errorf("missing User Config file %s: %w", paths.ConfigPath, os.ErrNotExist)
	}
	fsys := os.DirFS(resolved)
	data, err := readFileFS(fsys, resolved, paths.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf(messages.ConfigMissingFileFmt, paths.ConfigPath, err)
	}
	cfg, err := ParseUserConfig(data, paths.ConfigPath)
	if err != nil {
		return nil, err
	}
	instructions, err := loadOrderedInstructions(fsys, resolved, paths, cfg.Instructions, ScopeUser)
	if err != nil {
		return nil, err
	}
	if err := validateUserSkillDirsFS(fsys, resolved, paths); err != nil {
		return nil, err
	}
	localSkills, err := loadOptionalSkillsFS(fsys, resolved, paths.SkillsDir)
	if err != nil {
		return nil, err
	}
	skills, err := combineImportedSkills(fsys, resolved, paths, localSkills)
	if err != nil {
		return nil, err
	}
	for i := range skills {
		skills[i].Scope = ScopeUser
	}
	return &LoadedUserConfig{Instructions: instructions, Skills: skills}, nil
}

func validateUserSkillDirsFS(fsys fs.FS, root string, paths Paths) error {
	tree := skillTreeFS{fsys: fsys, root: root}
	for _, full := range []string{paths.SkillsDir, paths.ImportedSkillsDir} {
		rel, err := fsPathFromRoot(root, full)
		if err != nil {
			return err
		}
		info, err := tree.Lstat(rel)
		if isNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s must be a real unlinked directory", full)
		}
	}
	return nil
}

func loadOptionalSkillsFS(fsys fs.FS, root string, dir string) ([]Skill, error) {
	if _, err := readDirFS(fsys, root, dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf(messages.ConfigMissingSkillsDirFmt, dir, err)
	}
	return LoadSkillsFS(fsys, root, dir)
}

// InitUserConfig initializes a machine-level User Config directory at dir with
// config.toml, instructions/, and skills/. It acquires the user-scope lock and
// rechecks config.toml before publishing so concurrent initializers cannot
// overwrite an already-initialized config or concurrently added imports.
func InitUserConfig(dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("user config directory %q must be an absolute path", dir)
	}
	cleaned := filepath.Clean(dir)
	resolved, exists, err := ResolveUserConfigDir(cleaned)
	if err != nil {
		return err
	}
	if !exists {
		if err := os.MkdirAll(cleaned, 0o700); err != nil {
			return fmt.Errorf("create User Config directory %s: %w", cleaned, err)
		}
		resolved, _, err = ResolveUserConfigDir(cleaned)
		if err != nil {
			return err
		}
	}

	templateBytes, err := templates.Read("user-config.toml")
	if err != nil {
		return fmt.Errorf("read embedded user-config.toml template: %w", err)
	}
	displayConfigPath := UserPaths(cleaned).ConfigPath
	return projectlock.WithDirContext(context.Background(), projectlock.RealSystem{}, resolved, func() error {
		paths := UserPaths(resolved)
		if _, err := os.Lstat(paths.ConfigPath); err == nil {
			return fmt.Errorf("user config is already initialized at %s", displayConfigPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect User Config file %s: %w", paths.ConfigPath, err)
		}
		for _, sub := range []string{paths.InstructionsDir, paths.SkillsDir} {
			if err := os.MkdirAll(sub, 0o700); err != nil {
				return fmt.Errorf("create User Config directory %s: %w", sub, err)
			}
		}
		if err := fsutil.WriteFileAtomic(paths.ConfigPath, templateBytes, 0o600); err != nil {
			return fmt.Errorf("write User Config file %s: %w", paths.ConfigPath, err)
		}
		return nil
	})
}

// ComposeUserConfig merges loaded machine-level User Config instructions and
// skills into project according to project.Config.UserConfig settings.
//
// Ordering & precedence:
//   - Exclusions in [user_config] omit matching user items before composition.
//   - On same-name collisions (case-insensitive normalized instruction filename
//     or normalized skill name), Project Config wins and the shadowed user item
//     is recorded in project.UserConfig.
//   - Effective user instructions are placed before project instructions, each
//     group preserving its own numeric order.
//   - Effective skills are sorted deterministically by name.
func ComposeUserConfig(project *ProjectConfig, user *LoadedUserConfig, userDir string, disabledByEnv bool) {
	project.UserConfig = UserConfigReport{Path: userDir, DisabledByEnv: disabledByEnv}
	report := &project.UserConfig
	settings := project.Config.UserConfig
	if disabledByEnv {
		return
	}
	if !UserConfigEnabled(project.Config) {
		report.DisabledByProject = true
		return
	}
	if user == nil {
		return
	}
	report.Active = true

	// Exclude maps record whether each normalized exclude matched a user item.
	instrExcludes := map[string]bool{}
	for _, name := range settings.ExcludeInstructions {
		instrExcludes[normalizeInstructionNameKey(name)] = false
	}
	skillExcludes := map[string]bool{}
	for _, name := range settings.ExcludeSkills {
		skillExcludes[skilltree.NormalizeName(name)] = false
	}
	projectInstructions := make(map[string]string, len(project.Instructions))
	for _, inst := range project.Instructions {
		projectInstructions[normalizeInstructionNameKey(inst.Name)] = inst.SourcePath
	}
	projectSkills := make(map[string]string, len(project.Skills))
	for _, skill := range project.Skills {
		projectSkills[skilltree.NormalizeName(skill.Name)] = skill.SourceDir
	}

	var userInstructions []InstructionFile
	for _, inst := range user.Instructions {
		key := normalizeInstructionNameKey(inst.Name)
		if _, excluded := instrExcludes[key]; excluded {
			instrExcludes[key] = true
			report.ExcludedInstructions = append(report.ExcludedInstructions, ExcludedItem{Name: inst.Name, Imported: inst.Imported})
		} else if source, shadowed := projectInstructions[key]; shadowed {
			report.ShadowedInstructions = append(report.ShadowedInstructions, ShadowedItem{Name: inst.Name, Imported: inst.Imported, ProjectSource: source})
		} else {
			userInstructions = append(userInstructions, inst)
			report.ComposedInstructions = append(report.ComposedInstructions, inst.Name)
		}
	}
	if len(userInstructions) > 0 {
		project.Instructions = append(userInstructions, project.Instructions...)
	}

	composedSkills := false
	for _, skill := range user.Skills {
		key := skilltree.NormalizeName(skill.Name)
		if _, excluded := skillExcludes[key]; excluded {
			skillExcludes[key] = true
			report.ExcludedSkills = append(report.ExcludedSkills, ExcludedItem{Name: skill.Name, Imported: skill.Imported})
		} else if source, shadowed := projectSkills[key]; shadowed {
			report.ShadowedSkills = append(report.ShadowedSkills, ShadowedItem{Name: skill.Name, Imported: skill.Imported, ProjectSource: source})
		} else {
			composedSkills = true
			project.Skills = append(project.Skills, skill)
			report.ComposedSkills = append(report.ComposedSkills, skill.Name)
		}
	}
	if composedSkills {
		sort.Slice(project.Skills, func(i, j int) bool {
			return project.Skills[i].Name < project.Skills[j].Name
		})
	}

	report.UnmatchedExcludeInstructions = unmatchedExcludes(settings.ExcludeInstructions, normalizeInstructionNameKey, instrExcludes)
	report.UnmatchedExcludeSkills = unmatchedExcludes(settings.ExcludeSkills, skilltree.NormalizeName, skillExcludes)
}

// unmatchedExcludes returns each distinct configured exclude that matched no user item.
func unmatchedExcludes(names []string, normalize func(string) string, matched map[string]bool) []string {
	var unmatched []string
	for _, name := range names {
		if key := normalize(name); !matched[key] {
			matched[key] = true
			unmatched = append(unmatched, name)
		}
	}
	return unmatched
}

func normalizeInstructionNameKey(name string) string {
	return strings.ToLower(skilltree.NormalizeName(name))
}

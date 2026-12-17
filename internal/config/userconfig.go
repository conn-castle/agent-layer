package config

import (
	"bytes"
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
	Dir          string
	Config       UserConfig
	Env          map[string]string
	Instructions []InstructionFile
	Skills       []Skill
}

// UserConfigDisabledByEnv reports whether machine-level User Config is disabled
// in the current process environment.
func UserConfigDisabledByEnv() bool {
	return strings.TrimSpace(os.Getenv(EnvNoUserConfig)) != ""
}

// UserConfigDisabledInEnviron reports whether machine-level User Config is
// explicitly configured via AL_NO_USER_CONFIG in the provided KEY=VALUE
// environment slice. The second return value is true when the key was present.
func UserConfigDisabledInEnviron(env []string) (disabled bool, set bool) {
	val, ok := lookupEnvSlicePresence(env, EnvNoUserConfig)
	if !ok {
		return false, false
	}
	return strings.TrimSpace(val) != "", true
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
	if getenv != nil {
		if xdg := strings.TrimSpace(getenv(EnvXDGConfigHome)); xdg != "" && filepath.IsAbs(xdg) {
			return filepath.Join(filepath.Clean(xdg), userConfigAppDirName), nil
		}
	}
	if userHomeDir == nil {
		userHomeDir = os.UserHomeDir
	}
	home, err := userHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory for User Config: %w", err)
	}
	home = strings.TrimSpace(home)
	if home == "" {
		return "", fmt.Errorf("resolve user home directory for User Config: home directory is empty")
	}
	return filepath.Join(filepath.Clean(home), ".config", userConfigAppDirName), nil
}

// UserConfigDirFromEnviron resolves the machine-level User Config directory
// from a KEY=VALUE environment slice, honoring XDG_CONFIG_HOME and HOME from
// that slice before falling back to os.UserHomeDir.
func UserConfigDirFromEnviron(env []string) (string, error) {
	return UserConfigDirFromEnv(
		func(key string) string { return lookupEnvSlice(env, key) },
		func() (string, error) {
			if home, ok := lookupEnvSlicePresence(env, "HOME"); ok {
				if strings.TrimSpace(home) == "" {
					return "", fmt.Errorf("$HOME is not defined")
				}
				return home, nil
			}
			return os.UserHomeDir()
		},
	)
}

func lookupEnvSlice(env []string, key string) string {
	val, _ := lookupEnvSlicePresence(env, key)
	return val
}

func lookupEnvSlicePresence(env []string, key string) (string, bool) {
	prefix := key + "="
	value := ""
	found := false
	for _, entry := range env {
		if rest, ok := strings.CutPrefix(entry, prefix); ok {
			value = rest
			found = true
		}
	}
	return value, found
}

// UserConfigExists reports whether dir and dir/config.toml exist as a valid
// real directory and regular file. Missing directories or config.toml return
// (false, nil). Non-directory dir or non-regular config.toml fail loudly.
func UserConfigExists(dir string) (bool, error) {
	if strings.TrimSpace(dir) == "" {
		return false, fmt.Errorf("user config directory is required")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("inspect User Config directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("user config path %s must be a real unlinked directory", dir)
	}
	configPath := UserPaths(dir).ConfigPath
	cfgInfo, err := os.Lstat(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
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
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("user config directory is required")
	}
	if exists, err := UserConfigExists(dir); err != nil {
		return nil, err
	} else if !exists {
		return nil, fmt.Errorf("missing User Config file %s: %w", UserPaths(dir).ConfigPath, os.ErrNotExist)
	}
	return LoadUserConfigFS(os.DirFS(dir), dir)
}

// LoadUserConfigFS reads and validates machine-level User Config from an fs.FS
// rooted at dir.
func LoadUserConfigFS(fsys fs.FS, dir string) (*LoadedUserConfig, error) {
	if fsys == nil {
		return nil, fmt.Errorf(messages.ConfigFSRequired)
	}
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("user config directory is required")
	}
	paths := UserPaths(dir)
	data, err := readFileFS(fsys, dir, paths.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf(messages.ConfigMissingFileFmt, paths.ConfigPath, err)
	}
	cfg, err := ParseUserConfig(data, paths.ConfigPath)
	if err != nil {
		return nil, err
	}
	env, err := LoadEnvFS(fsys, dir, paths.EnvPath)
	if err != nil {
		return nil, err
	}
	instructions, err := LoadOrderedInstructionsWithPathsFS(fsys, dir, paths, cfg.Instructions, ScopeUser)
	if err != nil {
		return nil, err
	}
	if err := validateUserSkillDirsFS(fsys, dir, paths); err != nil {
		return nil, err
	}
	localSkills, err := loadOptionalSkillsFS(fsys, dir, paths.SkillsDir)
	if err != nil {
		return nil, err
	}
	skills, err := CombineImportedSkillsWithPathsFS(fsys, dir, paths, localSkills)
	if err != nil {
		return nil, err
	}
	for i := range skills {
		skills[i].Scope = ScopeUser
	}
	return &LoadedUserConfig{
		Dir:          paths.BaseDir,
		Config:       *cfg,
		Env:          env,
		Instructions: instructions,
		Skills:       skills,
	}, nil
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
// config.toml, instructions/, and skills/. It fails loudly if config.toml
// already exists or if dir is not a real directory.
func InitUserConfig(dir string) error {
	if strings.TrimSpace(dir) == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("user config directory %q must be an absolute path", dir)
	}
	paths := UserPaths(dir)
	if info, err := os.Lstat(paths.BaseDir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("user config path %s must be a real unlinked directory", paths.BaseDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect User Config directory %s: %w", paths.BaseDir, err)
	}
	if _, err := os.Lstat(paths.ConfigPath); err == nil {
		return fmt.Errorf("user config is already initialized at %s", paths.ConfigPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect User Config file %s: %w", paths.ConfigPath, err)
	}

	templateBytes, err := templates.Read("user-config.toml")
	if err != nil {
		return fmt.Errorf("read embedded user-config.toml template: %w", err)
	}
	for _, sub := range []string{paths.BaseDir, paths.InstructionsDir, paths.SkillsDir} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return fmt.Errorf("create User Config directory %s: %w", sub, err)
		}
	}
	if err := fsutil.WriteFileAtomic(paths.ConfigPath, templateBytes, 0o600); err != nil {
		return fmt.Errorf("write User Config file %s: %w", paths.ConfigPath, err)
	}
	return nil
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
	if project == nil {
		return
	}
	report := UserConfigReport{
		Path:          userDir,
		DisabledByEnv: disabledByEnv,
	}
	if disabledByEnv {
		project.UserConfig = report
		return
	}
	if !UserConfigEnabled(project.Config) {
		report.DisabledByProject = true
		project.UserConfig = report
		return
	}
	if user == nil {
		project.UserConfig = report
		return
	}

	report.Present = true
	report.Active = true

	instrExcludes := make(map[string]bool, len(project.Config.UserConfig.ExcludeInstructions))
	for _, name := range project.Config.UserConfig.ExcludeInstructions {
		instrExcludes[normalizeInstructionNameKey(name)] = true
	}
	skillExcludes := make(map[string]bool, len(project.Config.UserConfig.ExcludeSkills))
	for _, name := range project.Config.UserConfig.ExcludeSkills {
		skillExcludes[skilltree.NormalizeName(name)] = true
	}

	matchedInstrExcludes := make(map[string]bool, len(instrExcludes))
	matchedSkillExcludes := make(map[string]bool, len(skillExcludes))

	projectInstructions := make(map[string]InstructionFile, len(project.Instructions))
	for _, inst := range project.Instructions {
		projectInstructions[normalizeInstructionNameKey(inst.Name)] = inst
	}
	projectSkills := make(map[string]Skill, len(project.Skills))
	for _, skill := range project.Skills {
		projectSkills[skilltree.NormalizeName(skill.Name)] = skill
	}

	composedUserInstructions := make([]InstructionFile, 0, len(user.Instructions))
	for _, inst := range user.Instructions {
		key := normalizeInstructionNameKey(inst.Name)
		if instrExcludes[key] {
			matchedInstrExcludes[key] = true
			report.ExcludedInstructions = append(report.ExcludedInstructions, inst.Name)
			continue
		}
		if projInst, shadowed := projectInstructions[key]; shadowed {
			report.ShadowedInstructions = append(report.ShadowedInstructions, ShadowedItem{
				Name:          inst.Name,
				UserSource:    inst.SourcePath,
				ProjectSource: projInst.SourcePath,
			})
			continue
		}
		inst.Scope = ScopeUser
		composedUserInstructions = append(composedUserInstructions, inst)
		report.ComposedInstructions = append(report.ComposedInstructions, inst.Name)
	}
	if len(composedUserInstructions) > 0 {
		project.Instructions = append(composedUserInstructions, project.Instructions...)
	}

	composedUserSkills := make([]Skill, 0, len(user.Skills))
	for _, skill := range user.Skills {
		key := skilltree.NormalizeName(skill.Name)
		if skillExcludes[key] {
			matchedSkillExcludes[key] = true
			report.ExcludedSkills = append(report.ExcludedSkills, skill.Name)
			continue
		}
		if projSkill, shadowed := projectSkills[key]; shadowed {
			report.ShadowedSkills = append(report.ShadowedSkills, ShadowedItem{
				Name:          skill.Name,
				UserSource:    skill.SourceDir,
				ProjectSource: projSkill.SourceDir,
			})
			continue
		}
		skill.Scope = ScopeUser
		composedUserSkills = append(composedUserSkills, skill)
		report.ComposedSkills = append(report.ComposedSkills, skill.Name)
	}
	if len(composedUserSkills) > 0 {
		project.Skills = append(project.Skills, composedUserSkills...)
		sort.Slice(project.Skills, func(i, j int) bool {
			return project.Skills[i].Name < project.Skills[j].Name
		})
	}

	seenUnmatchedInstr := make(map[string]bool)
	for _, name := range project.Config.UserConfig.ExcludeInstructions {
		key := normalizeInstructionNameKey(name)
		if !matchedInstrExcludes[key] && !seenUnmatchedInstr[key] {
			seenUnmatchedInstr[key] = true
			report.UnmatchedExcludeInstructions = append(report.UnmatchedExcludeInstructions, name)
		}
	}
	seenUnmatchedSkill := make(map[string]bool)
	for _, name := range project.Config.UserConfig.ExcludeSkills {
		key := skilltree.NormalizeName(name)
		if !matchedSkillExcludes[key] && !seenUnmatchedSkill[key] {
			seenUnmatchedSkill[key] = true
			report.UnmatchedExcludeSkills = append(report.UnmatchedExcludeSkills, name)
		}
	}

	project.UserConfig = report
}

func normalizeInstructionNameKey(name string) string {
	return strings.ToLower(skilltree.NormalizeName(name))
}

package config

import "path/filepath"

const (
	// ImportedSkillsDirName is the fully managed editable source tier for
	// Git-backed skill imports, relative to .agent-layer/.
	ImportedSkillsDirName = "skills-imported"
	// SkillsLockFileName is the machine-managed skill import lock, relative to
	// .agent-layer/.
	SkillsLockFileName = "skills.lock.json"
)

// Paths holds resolved paths for config files and directories.
type Paths struct {
	Root                    string
	BaseDir                 string
	ConfigPath              string
	EnvPath                 string
	InstructionsDir         string
	SkillsDir               string
	ImportedSkillsDir       string
	SkillsLockPath          string
	ImportedInstructionsDir string
	InstructionsLockPath    string
	CommandsAllow           string
}

// DefaultPaths returns the default config paths for a repo root.
func DefaultPaths(root string) Paths {
	base := filepath.Join(root, ".agent-layer")
	return Paths{
		Root:                    root,
		BaseDir:                 base,
		ConfigPath:              filepath.Join(base, "config.toml"),
		EnvPath:                 filepath.Join(base, ".env"),
		InstructionsDir:         filepath.Join(base, "instructions"),
		SkillsDir:               filepath.Join(base, "skills"),
		ImportedSkillsDir:       filepath.Join(base, ImportedSkillsDirName),
		SkillsLockPath:          filepath.Join(base, SkillsLockFileName),
		ImportedInstructionsDir: filepath.Join(base, "instructions-imported"),
		InstructionsLockPath:    filepath.Join(base, "instructions.lock.json"),
		CommandsAllow:           filepath.Join(base, "commands.allow"),
	}
}

// UserPaths returns the resolved config paths for a machine-level User Config directory.
func UserPaths(dir string) Paths {
	clean := filepath.Clean(dir)
	return Paths{
		Root:                    clean,
		BaseDir:                 clean,
		ConfigPath:              filepath.Join(clean, "config.toml"),
		EnvPath:                 filepath.Join(clean, ".env"),
		InstructionsDir:         filepath.Join(clean, "instructions"),
		SkillsDir:               filepath.Join(clean, "skills"),
		ImportedSkillsDir:       filepath.Join(clean, ImportedSkillsDirName),
		SkillsLockPath:          filepath.Join(clean, SkillsLockFileName),
		ImportedInstructionsDir: filepath.Join(clean, "instructions-imported"),
		InstructionsLockPath:    filepath.Join(clean, "instructions.lock.json"),
	}
}

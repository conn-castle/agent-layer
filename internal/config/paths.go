package config

import (
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
)

const (
	// ImportedSkillsDirName is the fully managed editable source tier for
	// Git-backed skill imports, relative to .agent-layer/.
	ImportedSkillsDirName = projectpaths.ImportedSkillsDirName
	// SkillsLockFileName is the machine-managed skill import lock, relative to
	// .agent-layer/.
	SkillsLockFileName = projectpaths.SkillsLockFileName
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
	return pathsUnder(root, filepath.Join(root, projectpaths.AgentLayerDir))
}

// UserPaths returns the resolved config paths for a machine-level User Config directory.
func UserPaths(dir string) Paths {
	dir = filepath.Clean(dir)
	return pathsUnder(dir, dir)
}

func pathsUnder(root, base string) Paths {
	return Paths{
		Root:                    root,
		BaseDir:                 base,
		ConfigPath:              filepath.Join(base, projectpaths.ConfigFileName),
		EnvPath:                 filepath.Join(base, ".env"),
		InstructionsDir:         filepath.Join(base, projectpaths.InstructionsDirName),
		SkillsDir:               filepath.Join(base, projectpaths.SkillsDirName),
		ImportedSkillsDir:       filepath.Join(base, ImportedSkillsDirName),
		SkillsLockPath:          filepath.Join(base, SkillsLockFileName),
		ImportedInstructionsDir: filepath.Join(base, projectpaths.ImportedInstructionsDirName),
		InstructionsLockPath:    filepath.Join(base, projectpaths.InstructionsLockFileName),
		CommandsAllow:           filepath.Join(base, "commands.allow"),
	}
}

// ImportTargets returns the live paths that skill and instruction import
// transactions publish to and recover.
func (p Paths) ImportTargets() (skills, instructions skilljournal.Targets) {
	skills = skilljournal.Targets{
		ImportedSkillsDir: p.ImportedSkillsDir,
		LocalSkillsDir:    p.SkillsDir,
		ConfigPath:        p.ConfigPath,
		SkillsLockPath:    p.SkillsLockPath,
	}
	instructions = skilljournal.Targets{
		ImportedSkillsDir: p.ImportedInstructionsDir,
		LocalSkillsDir:    p.InstructionsDir,
		ConfigPath:        p.ConfigPath,
		SkillsLockPath:    p.InstructionsLockPath,
		ExactFiles:        true,
	}
	return skills, instructions
}

// PendingImportStaging returns the staging directory of an unfinished skill or
// instruction import, or "" when there is none, without mutating disk state.
func (p Paths) PendingImportStaging() (string, error) {
	skills, instructions := p.ImportTargets()
	return skilljournal.PendingStaging(p.BaseDir, skills, instructions)
}

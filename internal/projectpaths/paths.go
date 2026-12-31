// Package projectpaths defines the local storage layout for Agent Layer projects.
package projectpaths

//go:generate go run -tags tools ../tools/projectlayout -root ../..

import (
	"path/filepath"
	"strings"
)

// Canonical directory and file names under .agent-layer/ (and machine-level User Config).
const (
	AgentLayerDir               = ".agent-layer"
	ConfigFileName              = "config.toml"
	EnvFileName                 = ".env"
	CommandsAllowFileName       = "commands.allow"
	InstructionsDirName         = "instructions"
	ImportedInstructionsDirName = "instructions-imported"
	InstructionsLockFileName    = "instructions.lock.json"
	SkillsDirName               = "skills"
	ImportedSkillsDirName       = "skills-imported"
	SkillsLockFileName          = "skills.lock.json"
)

// Project-relative storage directories.
const (
	Working    = AgentLayerDir + "/working"
	Cache      = AgentLayerDir + "/cache"
	Worktrees  = AgentLayerDir + "/worktrees"
	Runs       = AgentLayerDir + "/state/runs"
	LegacyTmp  = AgentLayerDir + "/tmp"
	LegacyRuns = LegacyTmp + "/runs"
)

// Contains reports whether a path equals or descends from the specified directory.
func Contains(dir, path string) bool {
	dir = filepath.Clean(dir)
	path = filepath.Clean(path)
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

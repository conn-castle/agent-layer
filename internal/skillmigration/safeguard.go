// Package skillmigration recovers interrupted project imports and retains
// capability and ownership guards for CLI handoffs and incompatible snapshot
// recovery. It contains coordinates, never content.
package skillmigration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/skilllock"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/version"
)

// MinimumCLI is the first CLI that completed the skill and instruction transition
// and the minimum supported installed-project source for this CLI.
const MinimumCLI = "1.0.0"

// LegacyInstruction is the fixed trusted adoption rename map, never journal data.
func LegacyInstruction(name string) string {
	switch name {
	case "rules.md":
		return "00_rules.md"
	case "memory.md":
		return "01_memory.md"
	}
	return ""
}

// ActiveNames returns occupied imported slots with the migration's genuine
// repository/path lock identity. Bad evidence blocks mutation rather than guessing.
func ActiveNames(root string) (map[string]bool, error) {
	paths := config.DefaultPaths(root)
	active := map[string]bool{}
	instructions, err := skilllock.LoadInstructions(paths.InstructionsLockPath)
	if err != nil && !errors.Is(err, skilllock.ErrMissing) {
		return nil, err
	}
	if err == nil {
		for _, entry := range instructions.Skills {
			if LegacyInstruction(entry.Name) != "" && entry.Repository == templates.GeneralSkillsRepository && entry.SelectedPath == "instructions/"+entry.Name {
				if _, err := os.Lstat(filepath.Join(paths.ImportedInstructionsDir, entry.Name)); err == nil {
					active[entry.Name] = true
				} else if !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
			}
		}
	}
	lock, err := skilllock.Load(paths.SkillsLockPath)
	if errors.Is(err, skilllock.ErrMissing) {
		return active, nil
	}
	if err != nil {
		return nil, err
	}
	allowed := templates.LegacySkillSelectors()
	for _, entry := range lock.Skills {
		selected, ok := allowed[entry.Name]
		if !ok || selected != entry.SelectedPath || config.NormalizeSkillRepository(entry.Repository) != templates.GeneralSkillsRepository {
			continue
		}
		if _, err := os.Lstat(filepath.Join(paths.ImportedSkillsDir, entry.Name)); err == nil {
			active[entry.Name] = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return active, nil
}

func isCapableTarget(target string) (bool, error) {
	if target == "" || version.IsDev(target) {
		return true, nil
	}
	cmp, err := version.Compare(target, MinimumCLI)
	if err != nil {
		return false, err
	}
	return cmp >= 0, nil
}

// CheckVersionLocked refuses a CLI that can recreate converted local templates.
// Callers hold the project lock and have recovered imports before invoking it.
func CheckVersionLocked(root, target string) error {
	if capable, err := isCapableTarget(target); err != nil || capable {
		return err
	}
	cfg, err := config.LoadConfigLenient(config.DefaultPaths(root).ConfigPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if cfg != nil && len(cfg.Instructions.Imports)+len(cfg.Instructions.Local) > 0 {
		return fmt.Errorf("cannot select pre-migration CLI %s with explicitly ordered instructions; use CLI %s or newer. Instruction configuration and source files are preserved", target, MinimumCLI)
	}
	names, err := ActiveNames(root)
	if err != nil {
		return err
	}
	if len(names) > 0 {
		return fmt.Errorf("cannot select pre-migration CLI %s with active moved imports: it can recreate legacy local sources alongside imported copies; use CLI %s or newer. Imported modifications and recovery evidence are preserved", target, MinimumCLI)
	}
	return nil
}

// CheckVersion checks capability before locking and recovering unsafe handoffs.
func CheckVersion(ctx context.Context, root, target string) error {
	// A capable target must receive its own recovery evidence, including schemas
	// this reader does not yet understand. Install/rollback still use WithRecoveredContext.
	if capable, err := isCapableTarget(target); err != nil || capable {
		return err
	}
	return WithRecoveredContext(ctx, root, func() error { return CheckVersionLocked(root, target) })
}

// LocalSlot is the trusted path a converted import must not recreate.
func LocalSlot(name string) string {
	if legacy := LegacyInstruction(name); legacy != "" {
		return path.Join(projectpaths.AgentLayerDir, projectpaths.InstructionsDirName, legacy)
	}
	return path.Join(projectpaths.AgentLayerDir, projectpaths.SkillsDirName, name)
}

// CheckConfig preserves import ownership when a rollback restores configuration.
func CheckConfig(raw []byte, active map[string]bool) error {
	cfg, err := config.ParseConfigLenient(raw, "rollback config")
	if err != nil {
		return err
	}
	allowed := templates.LegacySkillSelectors()
	for name := range active {
		covered := false
		if LegacyInstruction(name) != "" {
			for _, imp := range cfg.Instructions.Imports {
				if imp.Order != nil && *imp.Order >= 0 && len(imp.Selectors) == 1 && imp.Selectors[0] == "instructions/"+name && config.NormalizeSkillRepository(imp.Repository) == templates.GeneralSkillsRepository {
					covered = true
				}
			}
		} else {
			for _, imp := range cfg.Skills.Imports {
				if _, selected := imp.SelectingPositiveSelector(allowed[name]); selected && config.NormalizeSkillRepository(imp.Repository) == templates.GeneralSkillsRepository {
					covered = true
				}
			}
		}
		if !covered {
			return fmt.Errorf("rollback configuration would discard ownership of converted import %s; preserve the snapshot and imported modifications", name)
		}
	}
	return nil
}

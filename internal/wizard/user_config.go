package wizard

import (
	"context"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

// effectiveUserConfigState returns the normalized names of instructions and
// skills currently contributed by machine-level User Config for projectCfg
// (respecting AL_NO_USER_CONFIG, [user_config].enabled, and project exclusions).
// Missing or unreadable User Config returns empty maps so the wizard can still
// inspect and repair project configuration.
func effectiveUserConfigState(ctx context.Context, projectCfg *config.Config) (map[string]bool, map[string]bool) {
	if config.UserConfigDisabledByEnv() {
		return nil, nil
	}
	var cfg config.Config
	if projectCfg != nil {
		cfg = *projectCfg
	}
	if !config.UserConfigEnabled(cfg) {
		return nil, nil
	}
	userDir, err := config.UserConfigDir()
	if err != nil {
		return nil, nil
	}
	exists, err := config.UserConfigExists(userDir)
	if err != nil || !exists {
		return nil, nil
	}
	var loadedUser *config.LoadedUserConfig
	if ctx == nil {
		ctx = context.Background()
	}
	err = projectlock.WithDirContext(ctx, projectlock.RealSystem{}, userDir, func() error {
		var loadErr error
		loadedUser, loadErr = config.LoadUserConfig(userDir)
		return loadErr
	})
	if err != nil || loadedUser == nil {
		return nil, nil
	}
	composed := &config.ProjectConfig{Config: cfg}
	config.ComposeUserConfig(composed, loadedUser, userDir, false)

	instructions := make(map[string]bool, len(composed.Instructions))
	for _, inst := range composed.Instructions {
		if inst.EffectiveScope() == config.ScopeUser {
			instructions[strings.ToLower(skilltree.NormalizeName(inst.Name))] = true
		}
	}
	skills := make(map[string]bool, len(composed.Skills))
	for _, skill := range composed.Skills {
		if skill.EffectiveScope() == config.ScopeUser {
			skills[skilltree.NormalizeName(skill.Name)] = true
		}
	}
	return instructions, skills
}

// effectiveUserStandardInstructions returns the standard instruction filenames
// (rules.md, memory.md) that are already effectively provided by User Config.
func effectiveUserStandardInstructions(userInstructions map[string]bool) []string {
	var provided []string
	for _, name := range []string{rulesInstructionName, memoryInstructionName} {
		if userInstructions[strings.ToLower(skilltree.NormalizeName(name))] {
			provided = append(provided, name)
		}
	}
	return provided
}

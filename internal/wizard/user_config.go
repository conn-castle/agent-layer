package wizard

import (
	"context"
	"fmt"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

// effectiveUserConfigState returns the normalized names of instructions and
// skills currently contributed by machine-level User Config for projectCfg
// (respecting AL_NO_USER_CONFIG, [user_config].enabled, and project exclusions).
// Missing, disabled, or unresolvable User Config returns empty maps with nil
// error; load, validation, staging, or lock errors are propagated so the wizard
// fails before planning or applying project changes.
func effectiveUserConfigState(ctx context.Context, projectCfg *config.Config) (map[string]bool, map[string]bool, error) {
	if config.UserConfigDisabledByEnv() {
		return nil, nil, nil
	}
	var cfg config.Config
	if projectCfg != nil {
		cfg = *projectCfg
	}
	if !config.UserConfigEnabled(cfg) {
		return nil, nil, nil
	}
	userDir, err := config.UserConfigDir()
	if err != nil {
		return nil, nil, nil //nolint:nilerr // Unresolvable HOME/XDG means no User Config is configured.
	}
	exists, err := config.UserConfigExists(userDir)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		return nil, nil, nil
	}
	var loadedUser *config.LoadedUserConfig
	if ctx == nil {
		ctx = context.Background()
	}
	err = projectlock.WithDirContext(ctx, projectlock.RealSystem{}, userDir, func() error {
		pending, stagingErr := skilljournal.HasPendingStagingInDir(userDir)
		if stagingErr != nil {
			return stagingErr
		}
		if pending != "" {
			return fmt.Errorf("unfinished User Config import transaction at %s; run an 'al skills' or 'al instructions' command with '--user-config' to recover", pending)
		}
		stillExists, existsErr := config.UserConfigExists(userDir)
		if existsErr != nil || !stillExists {
			return existsErr
		}
		var loadErr error
		loadedUser, loadErr = config.LoadUserConfig(userDir)
		return loadErr
	})
	if err != nil {
		return nil, nil, err
	}
	if loadedUser == nil {
		return nil, nil, nil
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
	return instructions, skills, nil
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

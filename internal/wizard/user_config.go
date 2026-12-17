package wizard

import (
	"context"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/skilltree"
	"github.com/conn-castle/agent-layer/internal/sync"
)

// effectiveUserConfigState returns the normalized names of instructions and
// skills currently contributed by machine-level User Config for projectCfg
// (respecting AL_NO_USER_CONFIG, [user_config].enabled, and project exclusions).
// Missing, disabled, or unresolvable User Config returns empty maps with nil
// error; load, validation, staging, or lock errors are propagated so the wizard
// fails before planning or applying project changes.
func effectiveUserConfigState(ctx context.Context, projectCfg *config.Config) (map[string]bool, map[string]bool, error) {
	composed := &config.ProjectConfig{Config: *projectCfg}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := sync.ComposeUserConfig(ctx, sync.RealSystem{}, composed, nil); err != nil {
		return nil, nil, err
	}
	instructions := make(map[string]bool, len(composed.Instructions))
	for _, inst := range composed.Instructions {
		instructions[strings.ToLower(skilltree.NormalizeName(inst.Name))] = true
	}
	skills := make(map[string]bool, len(composed.Skills))
	for _, skill := range composed.Skills {
		skills[skilltree.NormalizeName(skill.Name)] = true
	}
	return instructions, skills, nil
}

// effectiveUserStandardInstructions returns the standard instruction filenames
// (rules.md, memory.md) that are already effectively provided by User Config.
func effectiveUserStandardInstructions(userInstructions map[string]bool) []string {
	var provided []string
	for _, name := range []string{rulesInstructionName, memoryInstructionName} {
		if userInstructions[name] {
			provided = append(provided, name)
		}
	}
	return provided
}

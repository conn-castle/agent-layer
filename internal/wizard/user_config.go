package wizard

import (
	"context"
	"os"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/skilltree"
	"github.com/conn-castle/agent-layer/internal/sync"
)

// effectiveUserConfigState returns the normalized names of instructions and
// skills effectively contributed by machine-level User Config for project
// (respecting AL_NO_USER_CONFIG, [user_config].enabled, project exclusions,
// and Project-wins shadowing). Missing, disabled, or unresolvable User Config
// returns empty maps with nil error; load, validation, staging, or lock errors
// are propagated so the wizard fails before planning or applying project changes.
func effectiveUserConfigState(ctx context.Context, project *config.ProjectConfig) (map[string]bool, map[string]bool, error) {
	composed := &config.ProjectConfig{
		Root:         project.Root,
		Config:       project.Config,
		Instructions: slices.Clone(project.Instructions),
		Skills:       slices.Clone(project.Skills),
	}
	if composed.Root != "" {
		if combined, err := config.CombineImportedSkillsFS(os.DirFS(composed.Root), composed.Root, composed.Skills); err == nil {
			composed.Skills = combined
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := sync.ComposeUserConfig(ctx, sync.RealSystem{}, composed, nil); err != nil {
		return nil, nil, err
	}
	instructions := make(map[string]bool, len(composed.UserConfig.ComposedInstructions))
	for _, name := range composed.UserConfig.ComposedInstructions {
		instructions[strings.ToLower(skilltree.NormalizeName(name))] = true
	}
	skills := make(map[string]bool, len(composed.UserConfig.ComposedSkills))
	for _, name := range composed.UserConfig.ComposedSkills {
		skills[skilltree.NormalizeName(name)] = true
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

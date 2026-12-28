package wizard

import (
	"context"
	"os"
	"slices"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

// effectiveUserSkills returns the normalized names of
// skills effectively contributed by machine-level User Config for project
// (respecting AL_NO_USER_CONFIG, [user_config].enabled, project exclusions,
// and Project-wins shadowing). Missing, disabled, or unresolvable User Config
// returns an empty map with nil error; load, validation, staging, or lock errors
// are propagated so the wizard fails before planning or applying project changes.
func effectiveUserSkills(ctx context.Context, project *config.ProjectConfig, enabled bool) (map[string]bool, error) {
	composed := &config.ProjectConfig{
		Root:         project.Root,
		Config:       project.Config,
		Instructions: slices.Clone(project.Instructions),
		Skills:       slices.Clone(project.Skills),
	}
	composed.Config.UserConfig.Enabled = &enabled
	if composed.Root != "" {
		if combined, err := config.CombineImportedSkillsFS(os.DirFS(composed.Root), composed.Root, composed.Skills); err == nil {
			composed.Skills = combined
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := config.LoadAndComposeUserConfig(ctx, composed, config.UserConfigLoadOptions{
		DisabledByEnv: config.UserConfigDisabledByEnv(),
	}); err != nil {
		return nil, err
	}
	skills := make(map[string]bool, len(composed.UserConfig.ComposedSkills))
	for _, name := range composed.UserConfig.ComposedSkills {
		skills[skilltree.NormalizeName(name)] = true
	}
	return skills, nil
}

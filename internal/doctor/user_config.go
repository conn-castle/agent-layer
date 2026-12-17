package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
)

// CheckUserConfig inspects machine-level User Config without mutating it,
// composes effective User Config instructions and skills into cfg, and returns
// diagnostic results covering active path, composed items, shadowed items,
// unmatched project exclusions, and opt-out/env disablement.
func CheckUserConfig(cfg *config.ProjectConfig) []Result {
	if cfg == nil {
		return nil
	}
	if config.UserConfigDisabledByEnv() {
		dir, _ := config.UserConfigDir()
		config.ComposeUserConfig(cfg, nil, dir, true)
		msg := fmt.Sprintf("Disabled by %s", config.EnvNoUserConfig)
		if dir != "" {
			msg = fmt.Sprintf("%s (path: %s)", msg, dir)
		}
		return []Result{{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameUserConfig,
			Message:   msg,
		}}
	}
	if !config.UserConfigEnabled(cfg.Config) {
		dir, _ := config.UserConfigDir()
		config.ComposeUserConfig(cfg, nil, dir, false)
		msg := "Disabled by project [user_config].enabled = false"
		if dir != "" {
			msg = fmt.Sprintf("%s (path: %s)", msg, dir)
		}
		return []Result{{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameUserConfig,
			Message:   msg,
		}}
	}

	userDir, err := config.UserConfigDir()
	if err != nil {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameUserConfig,
			Message:        fmt.Sprintf("Failed to resolve User Config path: %v", err),
			Recommendation: "Set HOME or an absolute XDG_CONFIG_HOME, or disable User Config with AL_NO_USER_CONFIG=1.",
		}}
	}
	exists, err := config.UserConfigExists(userDir)
	if err != nil {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameUserConfig,
			Message:        fmt.Sprintf("Invalid User Config at %s: %v", userDir, err),
			Recommendation: "Ensure the User Config directory is a real directory and config.toml is a regular file.",
		}}
	}
	if !exists {
		config.ComposeUserConfig(cfg, nil, userDir, false)
		return []Result{{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameUserConfig,
			Message:   fmt.Sprintf("Not configured at %s", userDir),
		}}
	}

	var (
		loadedUser     *config.LoadedUserConfig
		pendingStaging string
	)
	lockErr := projectlock.WithDirContext(context.Background(), projectlock.RealSystem{}, userDir, func() error {
		var stagingErr error
		pendingStaging, stagingErr = skilljournal.HasPendingStagingInDir(userDir)
		if stagingErr != nil {
			return stagingErr
		}
		if pendingStaging != "" {
			return nil
		}
		var loadErr error
		loadedUser, loadErr = config.LoadUserConfig(userDir)
		return loadErr
	})
	if pendingStaging != "" {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameUserConfig,
			Message:        fmt.Sprintf("Unfinished User Config import transaction at %s", pendingStaging),
			Recommendation: "Run `al sync` or an `al skills`/`al instructions` command with `--user-config` to recover the interrupted import, then rerun `al doctor`.",
		}}
	}
	if lockErr != nil {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameUserConfig,
			Message:        fmt.Sprintf("Failed to load User Config at %s: %v", userDir, lockErr),
			Recommendation: fmt.Sprintf("Fix %s or its instructions/skills (User Config supports only [instructions] and [skills]).", config.UserPaths(userDir).ConfigPath),
		}}
	}

	config.ComposeUserConfig(cfg, loadedUser, userDir, false)
	return buildUserConfigResults(cfg)
}

func buildUserConfigResults(cfg *config.ProjectConfig) []Result {
	report := cfg.UserConfig
	results := []Result{{
		Status:    StatusOK,
		CheckName: messages.DoctorCheckNameUserConfig,
		Message: fmt.Sprintf(
			"Active at %s (instructions: %s; skills: %s)",
			report.Path,
			formatDoctorItemList(report.ComposedInstructions),
			formatDoctorItemList(report.ComposedSkills),
		),
	}}
	if len(report.ExcludedInstructions) > 0 {
		results = append(results, Result{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameUserConfig,
			Message:   fmt.Sprintf("Excluded user instructions: %s", strings.Join(report.ExcludedInstructions, ", ")),
		})
	}
	if len(report.ExcludedSkills) > 0 {
		results = append(results, Result{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameUserConfig,
			Message:   fmt.Sprintf("Excluded user skills: %s", strings.Join(report.ExcludedSkills, ", ")),
		})
	}
	for _, item := range report.ShadowedInstructions {
		results = append(results, Result{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameUserConfig,
			Message:   fmt.Sprintf("User instruction %q is shadowed by Project Config (active source: %s)", item.Name, relPathForDoctor(cfg.Root, item.ProjectSource)),
		})
	}
	for _, item := range report.ShadowedSkills {
		results = append(results, Result{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameUserConfig,
			Message:   fmt.Sprintf("User skill %q is shadowed by Project Config (active source: %s)", item.Name, relPathForDoctor(cfg.Root, item.ProjectSource)),
		})
	}
	if len(report.UnmatchedExcludeInstructions) > 0 {
		results = append(results, Result{
			Status:         StatusWarn,
			CheckName:      messages.DoctorCheckNameUserConfig,
			Message:        fmt.Sprintf("Unmatched [user_config].exclude_instructions: %s", strings.Join(report.UnmatchedExcludeInstructions, ", ")),
			Recommendation: "Verify spelling in .agent-layer/config.toml [user_config].exclude_instructions (unmatched entries are ignored during sync).",
		})
	}
	if len(report.UnmatchedExcludeSkills) > 0 {
		results = append(results, Result{
			Status:         StatusWarn,
			CheckName:      messages.DoctorCheckNameUserConfig,
			Message:        fmt.Sprintf("Unmatched [user_config].exclude_skills: %s", strings.Join(report.UnmatchedExcludeSkills, ", ")),
			Recommendation: "Verify spelling in .agent-layer/config.toml [user_config].exclude_skills (unmatched entries are ignored during sync).",
		})
	}
	return results
}

func formatDoctorItemList(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

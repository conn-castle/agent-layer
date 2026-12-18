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
	result := func(status Status, message, recommendation string) Result {
		return Result{Status: status, CheckName: messages.DoctorCheckNameUserConfig, Message: message, Recommendation: recommendation}
	}

	userDir, dirErr := config.UserConfigDir()
	disabledByEnv := config.UserConfigDisabledByEnv()
	if disabledByEnv || !config.UserConfigEnabled(cfg.Config) {
		config.ComposeUserConfig(cfg, nil, userDir, disabledByEnv)
		msg := "Disabled by project [user_config].enabled = false"
		if disabledByEnv {
			if config.UserConfigDisabledByBenchmarkEnv() {
				msg = "Disabled by benchmark isolation"
			} else {
				msg = "Disabled by " + config.EnvNoUserConfig
			}
		}
		if userDir != "" {
			msg = fmt.Sprintf("%s (path: %s)", msg, userDir)
		}
		return []Result{result(StatusOK, msg, "")}
	}
	if dirErr != nil {
		return []Result{result(StatusFail,
			fmt.Sprintf("Failed to resolve User Config path: %v", dirErr),
			"Set HOME or an absolute XDG_CONFIG_HOME, or disable User Config with AL_NO_USER_CONFIG=1.")}
	}
	resolvedDir, dirExists, err := config.ResolveUserConfigDir(userDir)
	if err != nil {
		return []Result{result(StatusFail,
			fmt.Sprintf("Invalid User Config at %s: %v", userDir, err),
			"Ensure the User Config directory exists (or links to a valid directory) and config.toml is a regular file.")}
	}
	if !dirExists {
		config.ComposeUserConfig(cfg, nil, userDir, false)
		return []Result{result(StatusOK, fmt.Sprintf("Not configured at %s", userDir), "")}
	}
	exists, err := config.UserConfigExists(resolvedDir)
	if err != nil {
		return []Result{result(StatusFail,
			fmt.Sprintf("Invalid User Config at %s: %v", userDir, err),
			"Ensure the User Config directory exists (or links to a valid directory) and config.toml is a regular file.")}
	}
	if !exists {
		config.ComposeUserConfig(cfg, nil, userDir, false)
		return []Result{result(StatusOK, fmt.Sprintf("Not configured at %s", userDir), "")}
	}

	var (
		loadedUser     *config.LoadedUserConfig
		pendingStaging string
	)
	lockErr := projectlock.WithDirContext(context.Background(), projectlock.RealSystem{}, resolvedDir, func() error {
		var stagingErr error
		pendingStaging, stagingErr = skilljournal.HasPendingStagingInDir(resolvedDir)
		if stagingErr != nil || pendingStaging != "" {
			return stagingErr
		}
		stillExists, stillErr := config.UserConfigExists(resolvedDir)
		if stillErr != nil || !stillExists {
			return stillErr
		}
		var loadErr error
		loadedUser, loadErr = config.LoadUserConfig(resolvedDir)
		return loadErr
	})
	if pendingStaging != "" {
		return []Result{result(StatusFail,
			fmt.Sprintf("Unfinished User Config import transaction at %s", pendingStaging),
			"Run an `al skills` or `al instructions` command with `--user-config` to recover the interrupted import, then rerun `al doctor`.")}
	}
	if lockErr != nil {
		return []Result{result(StatusFail,
			fmt.Sprintf("Failed to load User Config at %s: %v", userDir, lockErr),
			fmt.Sprintf("Fix %s or its instructions/skills (User Config supports only [instructions] and [skills]).", config.UserPaths(userDir).ConfigPath))}
	}
	if loadedUser == nil {
		config.ComposeUserConfig(cfg, nil, userDir, false)
		return []Result{result(StatusOK, fmt.Sprintf("Not configured at %s", userDir), "")}
	}

	config.ComposeUserConfig(cfg, loadedUser, userDir, false)
	report := cfg.UserConfig
	results := []Result{result(StatusOK, fmt.Sprintf(
		"Active at %s (instructions: %s; skills: %s)",
		report.Path,
		formatDoctorItemList(report.ComposedInstructions),
		formatDoctorItemList(report.ComposedSkills),
	), "")}
	for _, item := range report.ShadowedInstructions {
		results = append(results, result(StatusOK,
			fmt.Sprintf("User instruction %q is shadowed by Project Config (active source: %s)", item.Name, relPathForDoctor(cfg.Root, item.ProjectSource)), ""))
	}
	for _, item := range report.ShadowedSkills {
		results = append(results, result(StatusOK,
			fmt.Sprintf("User skill %q is shadowed by Project Config (active source: %s)", item.Name, relPathForDoctor(cfg.Root, item.ProjectSource)), ""))
	}
	if len(report.UnmatchedExcludeInstructions) > 0 {
		results = append(results, result(StatusWarn,
			fmt.Sprintf("Unmatched [user_config].exclude_instructions: %s", strings.Join(report.UnmatchedExcludeInstructions, ", ")),
			"Verify spelling in .agent-layer/config.toml [user_config].exclude_instructions (unmatched entries are ignored during sync)."))
	}
	if len(report.UnmatchedExcludeSkills) > 0 {
		results = append(results, result(StatusWarn,
			fmt.Sprintf("Unmatched [user_config].exclude_skills: %s", strings.Join(report.UnmatchedExcludeSkills, ", ")),
			"Verify spelling in .agent-layer/config.toml [user_config].exclude_skills (unmatched entries are ignored during sync)."))
	}
	return results
}

func formatDoctorItemList(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

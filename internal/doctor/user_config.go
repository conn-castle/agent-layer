package doctor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// CheckUserConfig inspects machine-level User Config without mutating it,
// composes effective User Config instructions and skills into cfg, and returns
// diagnostic results covering active path, composed items, shadowed items,
// unmatched project exclusions, and opt-out/env disablement. The returned error
// is nil when User Config composition completed cleanly (active, disabled, or
// not configured), or the underlying load/lock/context error so callers do not
// repeat failed User Config reads or lock waits. Canceling ctx stops any
// bounded read-lock wait and drops partial results.
func CheckUserConfig(ctx context.Context, cfg *config.ProjectConfig) ([]Result, error) {
	if cfg == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := func(status Status, message, recommendation string) Result {
		return Result{Status: status, CheckName: messages.DoctorCheckNameUserConfig, Message: message, Recommendation: recommendation}
	}

	err := config.LoadAndComposeUserConfig(ctx, cfg, config.UserConfigLoadOptions{
		ReadOnly:       true,
		FailOnDirError: true,
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr // Interrupted doctor checks drop partial results.
	}
	report := cfg.UserConfig
	if err != nil {
		var pendingErr *config.UserConfigPendingStagingError
		if errors.As(err, &pendingErr) {
			return []Result{result(StatusFail,
				fmt.Sprintf("Unfinished User Config import transaction at %s", pendingErr.StagingDir),
				"Run an `al skills` or `al instructions` command with `--user-config` to recover the interrupted import, then rerun `al doctor`.")}, err
		}
		var pathErr *config.UserConfigPathError
		if errors.As(err, &pathErr) {
			if pathErr.UnresolvedDir {
				return []Result{result(StatusFail,
					fmt.Sprintf("Failed to resolve User Config path: %v", pathErr.Err),
					"Set HOME or an absolute XDG_CONFIG_HOME, or disable User Config with AL_NO_USER_CONFIG=1.")}, err
			}
			return []Result{result(StatusFail,
				fmt.Sprintf("Invalid User Config at %s: %v", report.Path, pathErr.Err),
				"Ensure the User Config directory exists (or links to a valid directory) and config.toml is a regular file.")}, err
		}
		return []Result{result(StatusFail,
			fmt.Sprintf("Failed to load User Config at %s: %v", report.Path, err),
			fmt.Sprintf("Fix %s or its instructions/skills (User Config supports only [instructions] and [skills]).", config.UserPaths(report.Path).ConfigPath))}, err
	}
	if report.DisabledByEnv || report.DisabledByProject {
		msg := "Disabled by project [user_config].enabled = false"
		if report.DisabledByEnv {
			if config.UserConfigDisabledByBenchmarkEnv() {
				msg = "Disabled by benchmark isolation"
			} else {
				msg = "Disabled by " + config.EnvNoUserConfig
			}
		}
		if report.Path != "" {
			msg = fmt.Sprintf("%s (path: %s)", msg, report.Path)
		}
		return []Result{result(StatusOK, msg, "")}, nil
	}
	if !report.Active {
		return []Result{result(StatusOK, fmt.Sprintf("Not configured at %s", report.Path), "")}, nil
	}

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
	return results, nil
}

func formatDoctorItemList(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

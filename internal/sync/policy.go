package sync

import (
	"os"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projection"
)

// Policy configures per-run sync policy independently of OS operations.
//
// Each field carries the effective policy decision for the entire sync run, so
// locked source loading and every client projection observe one consistent
// snapshot of policy. Use DefaultPolicy or PolicyForEnv for ordinary
// environment-derived behavior.
type Policy struct {
	// OmitInstalledExecutable reports whether generated Agent Dispatch launchers
	// omit the host's installed al entry: true for portable staging such as
	// benchmark bundles; false for ordinary sync.
	OmitInstalledExecutable bool
	// DisableCodexWebSearch forces Codex web_search = "disabled" regardless of
	// approvals mode or passthrough settings.
	DisableCodexWebSearch bool
	// DisableUserConfig disables machine-level User Config loading for the run.
	DisableUserConfig bool
}

// DefaultPolicy returns the ordinary per-run sync policy derived from the
// current process environment.
func DefaultPolicy() Policy {
	return PolicyForEnv(nil)
}

// PolicyForEnv derives per-run sync policy from env when non-nil, preserving
// the environment precedence between caller-supplied env and the process
// environment.
func PolicyForEnv(env []string) Policy {
	return Policy{
		DisableCodexWebSearch: codexWebSearchDisabledByEnv(env),
		DisableUserConfig:     userConfigDisabledByEnv(env),
	}
}

func (p Policy) dispatchLauncherOptions() projection.DispatchLauncherOptions {
	return projection.DispatchLauncherOptions{OmitInstalledExecutable: p.OmitInstalledExecutable}
}

// codexWebSearchDisabledByEnv preserves raw nonempty marker checks (without
// trimming whitespace) to match provider-command benchmark detection.
func codexWebSearchDisabledByEnv(env []string) bool {
	if env == nil {
		return os.Getenv(config.EnvBenchmarkWorkspace) != "" || os.Getenv(config.EnvBenchmarkDispatchTargets) != ""
	}
	for _, key := range []string{config.EnvBenchmarkWorkspace, config.EnvBenchmarkDispatchTargets} {
		seen := false
		for _, entry := range env {
			if val, ok := strings.CutPrefix(entry, key+"="); ok {
				seen = true
				if val != "" {
					return true
				}
			}
		}
		if !seen && os.Getenv(key) != "" {
			return true
		}
	}
	return false
}

func userConfigDisabledByEnv(env []string) bool {
	if env != nil {
		if hasBenchmarkEnvMarker(env) {
			return true
		}
		if disabled, set := config.UserConfigDisabledInEnviron(env); set {
			return disabled
		}
	}
	return config.UserConfigDisabledByEnv()
}

func hasBenchmarkEnvMarker(env []string) bool {
	for _, entry := range env {
		for _, key := range []string{config.EnvBenchmarkWorkspace, config.EnvBenchmarkDispatchTargets} {
			if val, ok := strings.CutPrefix(entry, key+"="); ok && strings.TrimSpace(val) != "" {
				return true
			}
		}
	}
	return false
}

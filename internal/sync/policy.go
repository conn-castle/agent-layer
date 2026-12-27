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
// snapshot of policy. Use DefaultPolicy for ordinary environment-derived
// behavior.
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
	return policyForEnv(nil)
}

// policyForEnv derives per-run policy from env when non-nil, preserving the
// environment precedence between caller-supplied env and the process environment.
func policyForEnv(env []string) Policy {
	return Policy{
		DisableCodexWebSearch: codexWebSearchDisabledByEnv(env),
		DisableUserConfig:     userConfigDisabledByEnv(env),
	}
}

func (p Policy) dispatchLauncherOptions() projection.DispatchLauncherOptions {
	return projection.DispatchLauncherOptions{OmitInstalledExecutable: p.OmitInstalledExecutable}
}

func codexWebSearchDisabledByEnv(env []string) bool {
	if env == nil {
		return config.UserConfigDisabledByBenchmarkEnv()
	}
	return strings.TrimSpace(envOrProcess(env, config.EnvBenchmarkWorkspace)) != "" ||
		strings.TrimSpace(envOrProcess(env, config.EnvBenchmarkDispatchTargets)) != ""
}

func envOrProcess(env []string, key string) string {
	if val, ok := lookupEnv(env, key); ok {
		return val
	}
	return os.Getenv(key)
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
	for _, key := range []string{config.EnvBenchmarkWorkspace, config.EnvBenchmarkDispatchTargets} {
		if val, ok := lookupEnv(env, key); ok && strings.TrimSpace(val) != "" {
			return true
		}
	}
	return false
}

func lookupEnv(env []string, key string) (string, bool) {
	value, found := "", false
	for _, entry := range env {
		if rest, ok := strings.CutPrefix(entry, key+"="); ok {
			value, found = rest, true
		}
	}
	return value, found
}

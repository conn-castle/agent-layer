package sync

import (
	"os"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projection"
)

// Policy holds the effective settings for one locked load and projection.
type Policy struct {
	OmitInstalledExecutable bool // Keep host al paths out of portable launchers.
	DisableCodexWebSearch   bool // Override approvals and passthrough settings.
	DisableUserConfig       bool
	// TrustDecisionTime is recorded for newly trusted Grok folders. Zero uses
	// the current time; benchmarks pin it to keep projections byte-stable.
	TrustDecisionTime time.Time
	env               []string // Caller environment. Nil means the process environment.
}

// PolicyForEnv resolves caller overrides once. A nil env uses the process environment.
func PolicyForEnv(env []string) Policy {
	disabled, set := config.UserConfigDisabledInEnviron(env)
	if !set {
		disabled = config.UserConfigDisabledByEnv()
	}
	p := Policy{DisableUserConfig: disabled, env: env}
	// Any nonblank caller marker forces isolation, even with duplicate keys
	// or an explicit AL_NO_USER_CONFIG=. Codex counts whitespace too and
	// falls back to the process only for markers the caller omitted.
	for _, key := range []string{config.EnvBenchmarkWorkspace, config.EnvBenchmarkDispatchTargets} {
		seen := false
		for _, entry := range env {
			if value, ok := strings.CutPrefix(entry, key+"="); ok {
				seen = true
				p.DisableUserConfig = p.DisableUserConfig || strings.TrimSpace(value) != ""
				p.DisableCodexWebSearch = p.DisableCodexWebSearch || value != ""
			}
		}
		if !seen && os.Getenv(key) != "" {
			p.DisableCodexWebSearch = true
		}
	}
	return p
}

func (p Policy) environ() []string {
	if p.env == nil {
		return os.Environ()
	}
	return p.env
}

func (p Policy) dispatchLauncherOptions() projection.DispatchLauncherOptions {
	return projection.DispatchLauncherOptions{OmitInstalledExecutable: p.OmitInstalledExecutable}
}

package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mitchellh/go-homedir"

	"github.com/conn-castle/agent-layer/internal/envref"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// envVarPattern is the shared placeholder syntax. It is defined in
// internal/envref so the validation paths that must recognize a placeholder
// without resolving it cannot drift from this substitution path.
var envVarPattern = envref.Pattern

// EnvVarReplacer returns a replacement string for a resolved env var.
type EnvVarReplacer func(name string, value string) string

// ExtractEnvVarNames returns env var names referenced by ${VAR} placeholders.
// input is a string that may contain placeholders; returns names in scan order.
func ExtractEnvVarNames(input string) []string {
	return envref.Names(input)
}

// SubstituteEnvVars replaces ${VAR} placeholders using env values.
func SubstituteEnvVars(input string, env map[string]string) (string, error) {
	return SubstituteEnvVarsWith(input, env, nil)
}

// SubstituteEnvVarsWith replaces ${VAR} placeholders using env values and a replacer.
func SubstituteEnvVarsWith(input string, env map[string]string, replacer EnvVarReplacer) (string, error) {
	if replacer == nil {
		replacer = func(_ string, value string) string {
			return value
		}
	}
	missing := make(map[string]struct{})
	result := envVarPattern.ReplaceAllStringFunc(input, func(match string) string {
		varName := strings.TrimSuffix(strings.TrimPrefix(match, "${"), "}")
		value, ok := env[varName]
		if !ok || value == "" {
			missing[varName] = struct{}{}
			return match
		}
		return replacer(varName, value)
	})

	if len(missing) > 0 {
		names := slices.Sorted(maps.Keys(missing))
		return "", fmt.Errorf(messages.ConfigMissingEnvVarsFmt, strings.Join(names, ", "))
	}

	return result, nil
}

// BuiltinRepoRootEnvVar is the built-in placeholder for the repo root path.
const BuiltinRepoRootEnvVar = "AL_REPO_ROOT"

// EnvWorkspaceRoot carries the resolved active workspace root to child
// processes and shared-home MCP launchers. It is an internal runtime marker,
// not a config placeholder (see IsBuiltInEnvVar).
const EnvWorkspaceRoot = "AL_WORKSPACE_ROOT"

// EnvBenchmarkWorkspace marks treatment processes even when dispatch targets are unrestricted.
const EnvBenchmarkWorkspace = "AL_BENCHMARK_WORKSPACE"

// EnvBenchmarkDispatchTargets carries the target policy exported by the benchmark dispatch gate.
const EnvBenchmarkDispatchTargets = "AL_BENCHMARK_DISPATCH_TARGETS"

// WithBuiltInEnv returns a copy of env with built-in values added.
// env is the parsed .env map; repoRoot should be the absolute repo root path.
func WithBuiltInEnv(env map[string]string, repoRoot string) map[string]string {
	merged := make(map[string]string, len(env)+1)
	for key, value := range env {
		merged[key] = value
	}
	if repoRoot != "" {
		merged[BuiltinRepoRootEnvVar] = repoRoot
	}
	return merged
}

// PlaceholderEnv returns the values ${VAR} placeholders resolve against: a
// non-empty process environment value takes precedence over
// .agent-layer/.env, and built-in values always win. A non-nil
// PlaceholderEnvOverride replaces both sources. Use it only for
// placeholder lookup; child process environments must keep using Env.
func (p *ProjectConfig) PlaceholderEnv() map[string]string {
	if p.PlaceholderEnvOverride != nil {
		return WithBuiltInEnv(p.PlaceholderEnvOverride, p.EffectiveWorkspaceRoot())
	}
	merged := make(map[string]string, len(p.Env))
	for key, value := range p.Env {
		merged[key] = value
	}
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" || value == "" || IsBuiltInEnvVar(key) {
			continue
		}
		merged[key] = value
	}
	return merged
}

// IsBuiltInEnvVar reports whether name is reserved for built-in placeholders.
func IsBuiltInEnvVar(name string) bool {
	return name == BuiltinRepoRootEnvVar
}

// ResolvePlaceholderValue resolves one ${VAR} placeholder using the canonical
// precedence: built-in placeholders (AL_REPO_ROOT) win, then non-empty values
// from lookupEnv (process environment), then non-empty values from env
// (.agent-layer/.env).
func ResolvePlaceholderValue(name string, env map[string]string, repoRoot string, lookupEnv func(string) (string, bool)) (string, bool) {
	if IsBuiltInEnvVar(name) {
		if repoRoot == "" {
			return "", false
		}
		return repoRoot, true
	}
	if lookupEnv != nil {
		if value, ok := lookupEnv(name); ok && value != "" {
			return value, true
		}
	}
	if value, ok := env[name]; ok && value != "" {
		return value, true
	}
	return "", false
}

// ResolvePlaceholderEnv returns resolved placeholder values for names using
// ResolvePlaceholderValue. Unresolved names are omitted.
func ResolvePlaceholderEnv(names []string, env map[string]string, repoRoot string, lookupEnv func(string) (string, bool)) map[string]string {
	out := make(map[string]string, len(names))
	for _, name := range names {
		if value, ok := ResolvePlaceholderValue(name, env, repoRoot, lookupEnv); ok {
			out[name] = value
		}
	}
	return out
}

// ShouldExpandPath reports whether value requests path expansion.
// Path expansion is enabled when the value starts with "~" or "${AL_REPO_ROOT}".
func ShouldExpandPath(value string) bool {
	trimmed := strings.TrimSpace(value)
	return strings.HasPrefix(trimmed, "~") || strings.HasPrefix(trimmed, "${"+BuiltinRepoRootEnvVar+"}")
}

// ExpandPath expands "~" and resolves relative paths against repoRoot.
// value is the resolved string (placeholders already substituted).
func ExpandPath(value string, repoRoot string) (string, error) {
	expanded, err := homedir.Expand(value)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(expanded) {
		return filepath.Clean(expanded), nil
	}
	if repoRoot == "" {
		return "", fmt.Errorf(messages.ConfigRepoRootRequiredPath)
	}
	return filepath.Clean(filepath.Join(repoRoot, expanded)), nil
}

// ExpandPathIfNeeded expands value when the raw input signals a path placeholder.
func ExpandPathIfNeeded(raw string, value string, repoRoot string) (string, error) {
	if !ShouldExpandPath(raw) {
		return value, nil
	}
	return ExpandPath(value, repoRoot)
}

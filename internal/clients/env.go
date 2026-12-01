package clients

import (
	"fmt"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const (
	// EnvDispatchActive tracks the current Agent Dispatch nesting depth inside dispatched children.
	EnvDispatchActive = "AL_DISPATCH_ACTIVE"
	// EnvDispatchMaxDepth forwards the effective per-conversation maximum dispatch depth cap to dispatched children.
	EnvDispatchMaxDepth = "AL_DISPATCH_MAX_DEPTH"
)

// BuildEnv merges base env with project env and run metadata.
// A non-empty base value wins; a non-empty project value fills a key that is
// missing or empty in base, matching config.PlaceholderEnv.
// It strips AL_SHIM_ACTIVE because child processes are new execution
// contexts that should be free to dispatch independently; the dispatch
// guard is only meaningful for the exec replacement chain. It strips
// AL_INSTALLED_EXECUTABLE for the same reason: a child may run another al
// installation for another project, which must record its own entry. It also
// strips AL_DISPATCH_ACTIVE and AL_DISPATCH_MAX_DEPTH so leaked markers from
// the parent shell do not poison normal (non-dispatch) launches; the dispatch
// flow re-sets both markers explicitly on the dispatched child.
func BuildEnv(base []string, projectEnv map[string]string, runInfo *run.Info) []string {
	env := gitenv.FilterDiscovery(base)
	env = UnsetEnv(env, versiondispatch.EnvShimActive)
	env = UnsetEnv(env, versiondispatch.EnvInstalledExecutable)
	env = mergeEnvFillMissing(env, projectEnv)
	if repoRoot := projectEnv[config.BuiltinRepoRootEnvVar]; repoRoot != "" {
		env = SetUniqueEnv(env, config.BuiltinRepoRootEnvVar, repoRoot)
		env = SetUniqueEnv(env, config.EnvWorkspaceRoot, repoRoot)
	}
	env = UnsetEnv(env, EnvDispatchActive)
	env = UnsetEnv(env, EnvDispatchMaxDepth)
	env = UnsetEnv(env, projection.EnvMCPSharedHome)
	env = UnsetEnv(env, "AL_MCP_WORKING_DIR")
	if runInfo != nil {
		env = mergeEnv(env, map[string]string{
			"AL_RUN_DIR": runInfo.Dir,
			"AL_RUN_ID":  runInfo.ID,
		})
	}
	return env
}

// GetEnv returns the value for the key from an env slice.
func GetEnv(env []string, key string) (string, bool) {
	for _, entry := range env {
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) == 2 && parts[0] == key {
			return parts[1], true
		}
	}
	return "", false
}

// SetEnv sets or appends a key=value entry in an env slice.
func SetEnv(env []string, key string, value string) []string {
	entry := fmt.Sprintf("%s=%s", key, value)
	for i, existing := range env {
		if strings.HasPrefix(existing, key+"=") {
			env[i] = entry
			return env
		}
	}
	return append(env, entry)
}

// SetUniqueEnv replaces all entries for key with one key=value entry. Provider
// homes use it so launch capture and children agree despite duplicate inputs.
func SetUniqueEnv(env []string, key, value string) []string {
	return SetEnv(UnsetEnv(env, key), key, value)
}

// UnsetEnv removes all entries for the given key from an env slice.
// If key is empty, it returns env unchanged.
func UnsetEnv(env []string, key string) []string {
	if key == "" {
		return env
	}
	prefix := key + "="
	result := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return result
}

func mergeEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	for key, value := range overrides {
		base = SetEnv(base, key, value)
	}
	return base
}

func mergeEnvFillMissing(base []string, additions map[string]string) []string {
	if len(additions) == 0 {
		return base
	}
	for key, value := range additions {
		if value == "" {
			continue
		}
		if existing, ok := GetEnv(base, key); ok && existing != "" {
			continue
		}
		base = SetEnv(base, key, value)
	}
	return base
}

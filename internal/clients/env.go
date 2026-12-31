package clients

import (
	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/run"
)

// Launch-side names for the dispatch context defined by internal/alenv.
const (
	EnvDispatchActive   = alenv.EnvDispatchActive
	EnvDispatchMaxDepth = alenv.EnvDispatchMaxDepth
	EnvRunID            = alenv.EnvRunID
	EnvRunDir           = alenv.EnvRunDir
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
	env = UnsetEnv(env, alenv.EnvShimActive)
	env = UnsetEnv(env, alenv.EnvInstalledExecutable)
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
			EnvRunDir: runInfo.Dir,
			EnvRunID:  runInfo.ID,
		})
	}
	return env
}

// GetEnv is alenv.GetEnv for launch-side callers.
func GetEnv(env []string, key string) (string, bool) { return alenv.GetEnv(env, key) }

// SetEnv is alenv.SetEnv for launch-side callers.
func SetEnv(env []string, key, value string) []string { return alenv.SetEnv(env, key, value) }

// SetUniqueEnv is alenv.SetUniqueEnv for launch-side callers.
func SetUniqueEnv(env []string, key, value string) []string {
	return alenv.SetUniqueEnv(env, key, value)
}

// UnsetEnv is alenv.UnsetEnv for launch-side callers.
func UnsetEnv(env []string, key string) []string { return alenv.UnsetEnv(env, key) }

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

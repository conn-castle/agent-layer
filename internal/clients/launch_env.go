package clients

import (
	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/providerenv"
	"github.com/conn-castle/agent-layer/internal/run"
)

// Launch-side names for the dispatch context defined by internal/alenv.
const (
	EnvDispatchActive   = alenv.EnvDispatchActive
	EnvDispatchMaxDepth = alenv.EnvDispatchMaxDepth
	EnvRunID            = alenv.EnvRunID
	EnvRunDir           = alenv.EnvRunDir
)

// BuildEnv adds launch metadata to the provider environment.
func BuildEnv(base []string, projectEnv map[string]string, runInfo *run.Info) []string {
	env := providerenv.BuildEnv(base, projectEnv)
	if runInfo != nil {
		env = SetEnv(env, EnvRunDir, runInfo.Dir)
		env = SetEnv(env, EnvRunID, runInfo.ID)
	}
	return env
}

// GetEnv is providerenv.GetEnv for launch-side callers.
func GetEnv(env []string, key string) (string, bool) { return providerenv.GetEnv(env, key) }

// SetEnv is providerenv.SetEnv for launch-side callers.
func SetEnv(env []string, key, value string) []string { return providerenv.SetEnv(env, key, value) }

// SetUniqueEnv is providerenv.SetUniqueEnv for launch-side callers.
func SetUniqueEnv(env []string, key, value string) []string {
	return providerenv.SetUniqueEnv(env, key, value)
}

// UnsetEnv is providerenv.UnsetEnv for launch-side callers.
func UnsetEnv(env []string, key string) []string { return providerenv.UnsetEnv(env, key) }

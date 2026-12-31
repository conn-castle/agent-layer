// Package alenv defines shared Agent Layer environment variable names,
// cache-directory resolution, and path-containment helpers.
package alenv

import (
	"os"
	"path/filepath"
	"strings"
)

// Shared Agent Layer environment variable names.
const (
	// EnvCacheDir overrides the Agent Layer user cache root directory.
	EnvCacheDir = "AL_CACHE_DIR"
	// EnvNoNetwork disables network access when set to a non-empty value.
	EnvNoNetwork = "AL_NO_NETWORK"
	// EnvVersionOverride overrides the pinned or running Agent Layer CLI version.
	EnvVersionOverride = "AL_VERSION"
	// EnvShimActive marks a process started through version-dispatch re-exec.
	EnvShimActive = "AL_SHIM_ACTIVE"
	// EnvDevelopmentBypassVersionDispatch bypasses version-dispatch pin resolution in development runs.
	EnvDevelopmentBypassVersionDispatch = "AL_DEV_BYPASS_VERSION_DISPATCH" // #nosec G101 -- environment switch, not a credential.
	// EnvDevelopmentExecutable carries the invoking development binary through native MCP clients and hooks.
	EnvDevelopmentExecutable = "AL_DEV_EXECUTABLE"
	// EnvDevelopmentSourceRoot scopes persistent source selection to one configuration root.
	EnvDevelopmentSourceRoot = "AL_DEV_SOURCE_ROOT"
	// EnvInstalledExecutable carries the installed al entry a generated release
	// MCP launcher executed, or the entry a pinned re-exec was invoked through,
	// so regeneration in that process records it again.
	EnvInstalledExecutable = "AL_INSTALLED_EXECUTABLE"
	// EnvDispatchActive tracks the current Agent Dispatch nesting depth inside dispatched children.
	EnvDispatchActive = "AL_DISPATCH_ACTIVE"
	// EnvDispatchMaxDepth forwards the effective per-conversation maximum dispatch depth cap to dispatched children.
	EnvDispatchMaxDepth = "AL_DISPATCH_MAX_DEPTH"
	// EnvMCPSharedHome marks MCP servers launched from a shared main-home configuration.
	EnvMCPSharedHome = "AL_MCP_SHARED_HOME"
	// EnvRunID identifies the current Agent Layer run.
	EnvRunID = "AL_RUN_ID"
	// EnvRunDir is the current Agent Layer run's directory.
	EnvRunDir = "AL_RUN_DIR"
)

// NoNetwork reports whether network access is disabled via AL_NO_NETWORK.
func NoNetwork() bool {
	return strings.TrimSpace(os.Getenv(EnvNoNetwork)) != ""
}

// CacheDir returns the Agent Layer cache root, honoring AL_CACHE_DIR when set.
func CacheDir() (string, error) {
	return CacheDirWith(os.Getenv, os.UserCacheDir)
}

// CacheDirWith resolves the Agent Layer cache root using custom environment
// and user-cache-dir lookups.
func CacheDirWith(getenv func(string) string, userCacheDir func() (string, error)) (string, error) {
	if override := strings.TrimSpace(getenv(EnvCacheDir)); override != "" {
		return override, nil
	}
	base, err := userCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "agent-layer"), nil
}

// PathWithin reports whether path equals dir or lies beneath it. Empty inputs
// return false.
func PathWithin(dir, path string) bool {
	if dir == "" || path == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

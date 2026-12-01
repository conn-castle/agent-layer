package clients

import (
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// SamePath compares existing filesystem objects by identity. For missing leaves,
// it also recognizes identical leaf names under physically equivalent parents.
// Case-only aliases require an existing object; names are never case-folded.
func SamePath(a, b string) bool { return providerhome.SamePath(a, b) }

// ResolvePath makes a path absolute without cleaning away symlink/.. pairs.
// Resolve existing components physically, including parents of missing leaves.
// If resolution fails, retain the unresolved suffix for the kernel to interpret.
func ResolvePath(path string) string { return providerhome.ResolvePath(path) }

// ResolveHome resolves relative provider homes from the caller's working
// directory. Absolute user overrides retain their spelling.
func ResolveHome(current string) string { return providerhome.ResolveHome(current) }

// ResolveRelativeHome preserves the project-home shorthand from subfolders:
// the home name with only dot or empty path components selects the project
// home when the caller-relative entry is absent. Other relative values retain
// physical symlink-before-.. semantics; they are never lexically cleaned.
func ResolveRelativeHome(root, current, name string) string {
	return providerhome.ResolveRelativeHome(root, current, name)
}

// ResolveRelativeHomeForWorkspace is ResolveRelativeHome for dual-root linked
// worktrees: bare shorthand (e.g. ".codex") at the worktree root resolves to
// configRoot/<name> even when a disposable <workspaceRoot>/<name> directory
// exists, while preserving caller-local subdirectory homes and explicit
// non-shorthand relative overrides.
func ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, name string) string {
	return providerhome.ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, name)
}

// IsHomeShorthand reports whether current is a bare home-directory shorthand
// spelling for name (such as ".codex", "./.codex", or ".codex/").
func IsHomeShorthand(current, name string) bool { return providerhome.IsHomeShorthand(current, name) }

// ClearStaleHome clears this project's managed home and normalizes any other
// relative override before a child changes its working directory.
func ClearStaleHome(root string, env []string, key, name string) []string {
	return ClearStaleHomeForWorkspace(root, root, env, key, name)
}

// ClearStaleHomeForWorkspace clears an inherited home matching either
// configRoot/<name> or workspaceRoot/<name>, while preserving and normalizing
// unrelated overrides.
func ClearStaleHomeForWorkspace(configRoot, workspaceRoot string, env []string, key, name string) []string {
	current, ok := GetEnv(env, key)
	if !ok {
		return env
	}
	selected := ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, name)
	if current != "" && (SamePath(selected, filepath.Join(configRoot, name)) || (workspaceRoot != "" && SamePath(selected, filepath.Join(workspaceRoot, name)))) {
		return UnsetEnv(env, key)
	}
	return SetUniqueEnv(env, key, selected)
}

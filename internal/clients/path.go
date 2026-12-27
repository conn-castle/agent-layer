package clients

import "github.com/conn-castle/agent-layer/internal/providerhome"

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
	selection := providerhome.Select(configRoot, workspaceRoot, current, name, true, false)
	if !selection.Export {
		return UnsetEnv(env, key)
	}
	return SetUniqueEnv(env, key, selection.Home)
}

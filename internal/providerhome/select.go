package providerhome

import "path/filepath"

const (
	// CodexDirName is the repo-local CODEX_HOME directory under the project root.
	CodexDirName = ".codex"
	// ClaudeDirName is the repo-local CLAUDE_CONFIG_DIR directory under the project root.
	ClaudeDirName = ".claude-config"
	// GrokDirName is the repo-local GROK_HOME directory under the project root.
	GrokDirName = ".grok-config"
	// MuseDataDirName is the private repo-local data directory holding Muse sessions.
	MuseDataDirName = ".muse-data"
	// MuseSessionsDirName is the repo-local MUSE_SESSIONS_DIR path under the
	// project root, matching the layout Muse uses under XDG_DATA_HOME without
	// relocating login or settings.
	MuseSessionsDirName = MuseDataDirName + "/muse/sessions"
)

// Selection is the provider home Agent Layer hands to a native client for one
// launch. Launchers apply it to the child environment; read-only checks use it
// to inspect the same home the launcher will select.
type Selection struct {
	// Home is the home value to export. It is empty when Export is false, and
	// when the caller exported an empty value with local config disabled.
	Home string
	// Export reports whether the home variable is set for the child. When false
	// the variable is removed and the native client uses its default user home.
	Export bool
	// WorktreeRedirect reports that the caller selected the linked worktree's
	// disposable home directory via a non-shorthand override and was redirected
	// to main's managed home.
	WorktreeRedirect bool
	// Foreign reports that local config is enabled but the caller selected a
	// home other than main's managed home.
	Foreign bool
}

// Select resolves the provider home directory for one launch given the managed
// relative path dirName under the project root.
//
// With localConfigDir enabled, main's managed home (configRoot/dirName) is the
// default when the override is unset or empty; a linked-worktree home is
// redirected to main's managed home (setting WorktreeRedirect for non-shorthand
// overrides); any other home is preserved with Foreign set. With localConfigDir
// disabled, an override naming either managed home is cleared (Export false)
// and any other override, including an explicit empty value, is preserved.
func Select(configRoot, workspaceRoot, current, dirName string, set, localConfigDir bool) Selection {
	if !localConfigDir && !set {
		return Selection{}
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	nativeDirName := filepath.FromSlash(dirName)
	expected := filepath.Join(configRoot, nativeDirName)
	worktreeHome := filepath.Join(workspaceRoot, nativeDirName)
	if !localConfigDir {
		selected := resolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, dirName)
		if current != "" && (SamePath(selected, expected) || SamePath(selected, worktreeHome)) {
			return Selection{}
		}
		return Selection{Home: selected, Export: true}
	}
	if !set || current == "" {
		return Selection{Home: expected, Export: true}
	}
	selected := resolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, dirName)
	if !SamePath(configRoot, workspaceRoot) && SamePath(selected, worktreeHome) {
		return Selection{Home: expected, Export: true, WorktreeRedirect: !isHomeShorthand(current, dirName)}
	}
	return Selection{Home: selected, Export: true, Foreign: !SamePath(selected, expected)}
}

// SelectCodex resolves the CODEX_HOME native Codex receives.
func SelectCodex(configRoot, workspaceRoot, current string, set, localConfigDir bool) Selection {
	return Select(configRoot, workspaceRoot, current, CodexDirName, set, localConfigDir)
}

// SelectClaude resolves the CLAUDE_CONFIG_DIR native Claude receives.
func SelectClaude(configRoot, workspaceRoot, current string, set, localConfigDir bool) Selection {
	return Select(configRoot, workspaceRoot, current, ClaudeDirName, set, localConfigDir)
}

// SelectGrok resolves the GROK_HOME native Grok receives.
func SelectGrok(configRoot, workspaceRoot, current string, set, localConfigDir bool) Selection {
	return Select(configRoot, workspaceRoot, current, GrokDirName, set, localConfigDir)
}

// SelectMuse resolves the MUSE_SESSIONS_DIR native Muse receives.
func SelectMuse(configRoot, workspaceRoot, current string, set, localConfigDir bool) Selection {
	return Select(configRoot, workspaceRoot, current, MuseSessionsDirName, set, localConfigDir)
}

// Canonical returns the physical, lexically clean form of path for identity
// comparisons. Existing components are resolved through symlinks, including the
// parents of a missing leaf, so a home that does not exist yet still compares
// equal to its physical spelling.
func Canonical(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Clean(ResolvePath(path))
}

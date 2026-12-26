package providerhome

import "path/filepath"

// CodexDirName is the repo-local CODEX_HOME directory under the project root.
const CodexDirName = ".codex"

// GrokDirName is the repo-local GROK_HOME directory under the project root.
const GrokDirName = ".grok-config"

// CodexSelection is the provider home Agent Layer hands to a native client for
// one launch. Launchers apply it to the child environment; read-only checks use
// it to inspect the same home the launcher will select.
type CodexSelection struct {
	// Home is the home value to export. It is empty when Export is false, and
	// when the caller exported an empty value with local config disabled.
	Home string
	// Export reports whether the home variable is set for the child. When false
	// the variable is removed and the native client uses its default user home.
	Export bool
	// WorktreeRedirect reports that the caller selected the linked worktree's
	// disposable home directory and was redirected to main's managed home.
	WorktreeRedirect bool
	// Foreign reports that local config is enabled but the caller selected a
	// home other than main's managed home.
	Foreign bool
}

// SelectCodex resolves the CODEX_HOME native Codex receives.
func SelectCodex(configRoot, workspaceRoot, current string, set, localConfigDir bool) CodexSelection {
	return selectHome(configRoot, workspaceRoot, current, CodexDirName, set, localConfigDir)
}

// SelectGrok resolves the GROK_HOME native Grok receives.
func SelectGrok(configRoot, workspaceRoot, current string, set, localConfigDir bool) CodexSelection {
	return selectHome(configRoot, workspaceRoot, current, GrokDirName, set, localConfigDir)
}

func selectHome(configRoot, workspaceRoot, current, dirName string, set, localConfigDir bool) CodexSelection {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	expected := filepath.Join(configRoot, dirName)
	worktreeHome := filepath.Join(workspaceRoot, dirName)
	if !localConfigDir {
		if !set {
			return CodexSelection{}
		}
		selected := ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, dirName)
		if current != "" && (SamePath(selected, expected) || SamePath(selected, worktreeHome)) {
			return CodexSelection{}
		}
		return CodexSelection{Home: selected, Export: true}
	}
	if !set || current == "" {
		return CodexSelection{Home: expected, Export: true}
	}
	selected := ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, dirName)
	if !SamePath(configRoot, workspaceRoot) && SamePath(selected, worktreeHome) {
		return CodexSelection{Home: expected, Export: true, WorktreeRedirect: true}
	}
	return CodexSelection{Home: selected, Export: true, Foreign: !SamePath(selected, expected)}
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

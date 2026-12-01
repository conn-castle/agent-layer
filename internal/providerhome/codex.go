package providerhome

import "path/filepath"

// CodexDirName is the repo-local CODEX_HOME directory under the project root.
const CodexDirName = ".codex"

// CodexSelection is the CODEX_HOME Agent Layer hands to native Codex for one
// launch. The launcher applies it to the child environment; read-only checks
// use it to inspect the same home the launcher will select.
type CodexSelection struct {
	// Home is the CODEX_HOME value to export. It is empty when Export is false,
	// and when the caller exported an empty value with local config disabled.
	Home string
	// Export reports whether CODEX_HOME is set for the child. When false the
	// variable is removed and native Codex uses its default user-level home.
	Export bool
	// WorktreeRedirect reports that the caller selected the linked worktree's
	// disposable .codex directory and was redirected to main's managed home.
	WorktreeRedirect bool
	// Foreign reports that local config is enabled but the caller selected a
	// home other than main's managed home.
	Foreign bool
}

// SelectCodex resolves the CODEX_HOME native Codex receives. current and set
// describe the inherited CODEX_HOME. Relative values resolve from the process
// working directory, so callers that must agree with a launcher have to run
// from the same directory it would.
//
// With local config enabled, main's managed home (configRoot/.codex) is the
// default, the linked worktree's disposable .codex is redirected to it, and any
// other home is preserved. With local config disabled, a home naming either
// managed directory is cleared and any other home is preserved.
func SelectCodex(configRoot, workspaceRoot, current string, set, localConfigDir bool) CodexSelection {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	expected := filepath.Join(configRoot, CodexDirName)
	worktreeHome := filepath.Join(workspaceRoot, CodexDirName)
	if !localConfigDir {
		if !set {
			return CodexSelection{}
		}
		selected := ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, CodexDirName)
		if current != "" && (SamePath(selected, expected) || SamePath(selected, worktreeHome)) {
			return CodexSelection{}
		}
		return CodexSelection{Home: selected, Export: true}
	}
	if !set || current == "" {
		return CodexSelection{Home: expected, Export: true}
	}
	selected := ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, CodexDirName)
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

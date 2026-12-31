package providerhome

import "path/filepath"

// Repo-local home directories and the path overrides used by native clients.
const (
	AntigravityDirName = ".agy" // Passed via --gemini_dir.
	ClaudeDirName      = ".claude-config"
	CodexDirName       = ".codex"
	GrokDirName        = ".grok-config"
	MuseDataDirName    = ".muse-data"

	ClaudeEnv       = "CLAUDE_CONFIG_DIR"
	CodexEnv        = "CODEX_HOME"
	GrokEnv         = "GROK_HOME"
	MuseSessionsEnv = "MUSE_SESSIONS_DIR" // Selects muse/sessions under the data root.
)

// Environment switches and login overrides shared by the client launchers and
// credential checks.
const (
	AntigravityNoUpdateEnv = "AGY_CLI_DISABLE_AUTO_UPDATE"

	GrokAuthEnv       = "GROK_AUTH"
	GrokAuthPathEnv   = "GROK_AUTH_PATH"
	GrokAPIKeyEnv     = "XAI_API_KEY"           // #nosec G101 -- environment variable name, not a credential.
	GrokCodeAPIKeyEnv = "GROK_CODE_XAI_API_KEY" // #nosec G101 -- environment variable name, not a credential.
	// GrokClaudeAgentsEnv disables Grok discovery of Claude-named instruction
	// files under ~/.claude/ and <dir>/.claude/CLAUDE*.md.
	GrokClaudeAgentsEnv = "GROK_CLAUDE_AGENTS_ENABLED"
	// GrokMemoryEnv is Grok's experimental memory switch.
	GrokMemoryEnv = "GROK_MEMORY"
)

// Selection is the provider home Agent Layer hands to a native client for
// one launch. Launchers apply it to the child environment; read-only checks use
// it to inspect the same home the launcher will select.
type Selection struct {
	// Home is the home value to export. It is empty when Export is false, and
	// when the caller exported an empty value with local config disabled.
	Home string
	// Export reports whether the home variable is set for the child. When false
	// the variable is removed and the native client uses its default user home.
	Export bool
	// WorktreeRedirect reports that the caller selected the linked worktree's
	// disposable home explicitly. Bare shorthand selects main silently.
	WorktreeRedirect bool
	// Foreign reports that local config is enabled but the caller selected a
	// home other than main's managed home.
	Foreign bool
}

// SelectCodex resolves the CODEX_HOME native Codex receives.
func SelectCodex(configRoot, workspaceRoot, current string, set, localConfigDir bool) Selection {
	return Select(configRoot, workspaceRoot, current, CodexDirName, set, localConfigDir)
}

// SelectGrok resolves the GROK_HOME native Grok receives.
func SelectGrok(configRoot, workspaceRoot, current string, set, localConfigDir bool) Selection {
	return Select(configRoot, workspaceRoot, current, GrokDirName, set, localConfigDir)
}

// Select resolves an override for the managed directory dirName under configRoot.
// With local config disabled, it clears only homes belonging to either checkout.
func Select(configRoot, workspaceRoot, current, dirName string, set, localConfigDir bool) Selection {
	expected := filepath.Join(configRoot, dirName)
	if !set || current == "" {
		if !localConfigDir {
			return Selection{Export: set}
		}
		return Selection{Home: expected, Export: true}
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	selected := ResolveHome(current)
	atWorkspace := SamePath(selected, filepath.Join(workspaceRoot, dirName))
	shorthand := projectShorthand(current, dirName, atWorkspace)
	atMain := shorthand || SamePath(selected, expected)
	if !localConfigDir {
		if atMain || atWorkspace {
			return Selection{}
		}
		return Selection{Home: selected, Export: true}
	}
	if atWorkspace && !shorthand && !SamePath(configRoot, workspaceRoot) {
		return Selection{Home: expected, Export: true, WorktreeRedirect: true}
	}
	// Relative homes use the configured root spelling. Keep absolute aliases intact.
	if atMain && !filepath.IsAbs(current) {
		selected = expected
	}
	return Selection{Home: selected, Export: true, Foreign: !atMain}
}

// IsSharedHomeDir reports whether dir is a managed provider home or one of its descendants.
func IsSharedHomeDir(configRoot, dir string) bool {
	dir = ResolvePath(dir)
	for _, name := range []string{AntigravityDirName, CodexDirName, GrokDirName, ClaudeDirName, MuseDataDirName} {
		rel, err := filepath.Rel(ResolvePath(filepath.Join(configRoot, name)), dir)
		if err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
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

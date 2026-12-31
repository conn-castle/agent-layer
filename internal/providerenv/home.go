package providerenv

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// ConfigureHomeForWorkspace applies repo-local provider home selection for
// configRoot/<name> to env[key], writing a worktree-redirect or foreign-home
// (foreignWarnFmt) warning when warning is set. It returns the selection so
// callers can finish setting up a managed home.
func ConfigureHomeForWorkspace(configRoot, workspaceRoot string, env []string, key, name string, localConfigDir bool, foreignWarnFmt string, warning io.Writer) ([]string, providerhome.Selection) {
	current, ok := GetEnv(env, key)
	if !ok && !localConfigDir {
		return env, providerhome.Selection{}
	}
	selection := providerhome.Select(configRoot, workspaceRoot, current, name, ok, localConfigDir)
	if !selection.Export {
		return UnsetEnv(env, key), selection
	}
	if warning != nil {
		expected := filepath.Join(configRoot, name)
		switch {
		case selection.WorktreeRedirect:
			_, _ = fmt.Fprintf(warning, messages.ClientsWorktreeHomeRedirectWarning, key, current, expected)
		case selection.Foreign:
			_, _ = fmt.Fprintf(warning, foreignWarnFmt, current, expected)
		}
	}
	return SetUniqueEnv(env, key, selection.Home), selection
}

// ClearStaleHomeForWorkspace clears an inherited home matching either
// configRoot/<name> or workspaceRoot/<name>, while preserving and normalizing
// unrelated overrides.
func ClearStaleHomeForWorkspace(configRoot, workspaceRoot string, env []string, key, name string) []string {
	env, _ = ConfigureHomeForWorkspace(configRoot, workspaceRoot, env, key, name, false, "", nil)
	return env
}

// ConfigureAntigravity disables auto-updates for agy.
func ConfigureAntigravity(env []string) []string {
	return SetEnv(env, "AGY_CLI_DISABLE_AUTO_UPDATE", "1")
}

// ConfigureClaude selects Claude's configuration directory.
func ConfigureClaude(root, workspace string, env []string, cfg config.ClaudeConfig, warning io.Writer) []string {
	local := cfg.LocalConfigDir != nil && *cfg.LocalConfigDir
	env, _ = ConfigureHomeForWorkspace(root, workspace, env, providerhome.ClaudeEnv, providerhome.ClaudeDirName, local, messages.ClientsClaudeConfigDirWarningFmt, warning)
	return env
}

// ConfigureCodex selects Codex's home directory.
func ConfigureCodex(root, workspace string, env []string, cfg config.CodexConfig, warning io.Writer) []string {
	env, _ = ConfigureHomeForWorkspace(root, workspace, env, providerhome.CodexEnv, providerhome.CodexDirName, config.CodexLocalConfigDirEnabled(cfg), messages.ClientsCodexHomeWarningFmt, warning)
	return env
}

package providerhome

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// ConfigureHomeForWorkspace applies repo-local provider home selection for
// configRoot/<name> to env[key], writing a worktree-redirect or foreign-home
// (foreignWarnFmt) warning when warning is set. It returns the selection so
// callers can finish setting up a managed home.
func ConfigureHomeForWorkspace(configRoot, workspaceRoot string, env []string, key, name string, localConfigDir bool, foreignWarnFmt string, warning io.Writer) ([]string, Selection) {
	current, ok := alenv.GetEnv(env, key)
	if !ok && !localConfigDir {
		return env, Selection{}
	}
	selection := Select(configRoot, workspaceRoot, current, name, ok, localConfigDir)
	if !selection.Export {
		return alenv.UnsetEnv(env, key), selection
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
	return alenv.SetUniqueEnv(env, key, selection.Home), selection
}

// ClearStaleHomeForWorkspace clears an inherited home matching either
// configRoot/<name> or workspaceRoot/<name>, while preserving and normalizing
// unrelated overrides.
func ClearStaleHomeForWorkspace(configRoot, workspaceRoot string, env []string, key, name string) []string {
	env, _ = ConfigureHomeForWorkspace(configRoot, workspaceRoot, env, key, name, false, "", nil)
	return env
}

// ConfigureGrokForWorkspace applies Grok home selection and the switches Agent
// Layer sets for every Grok process.
func ConfigureGrokForWorkspace(configRoot, workspaceRoot string, env []string, localConfigDir, disableMemory bool, warning io.Writer) []string {
	env, _ = ConfigureHomeForWorkspace(configRoot, workspaceRoot, env, GrokEnv, GrokDirName, localConfigDir, messages.ClientsGrokHomeWarningFmt, warning)
	env = alenv.SetEnv(env, GrokClaudeAgentsEnv, "false")
	if disableMemory {
		env = alenv.SetEnv(env, GrokMemoryEnv, "0")
	}
	return env
}

// EffectiveGrokHome returns the active Grok home for a process started in workDir
// with env: an explicit GROK_HOME when set, otherwise .grok under HOME or the
// current user's home. An empty workDir means the current directory. Symlink/..
// pairs are resolved rather than cleaned. A .. that cannot be resolved is kept:
// append file names to the result, because filepath.Join would clean it away.
func EffectiveGrokHome(env []string, workDir string) string {
	home, _ := alenv.GetEnv(env, GrokEnv)
	if strings.TrimSpace(home) == "" {
		userHome, _ := alenv.GetEnv(env, "HOME")
		if strings.TrimSpace(userHome) == "" {
			userHome, _ = os.UserHomeDir()
		}
		if strings.TrimSpace(userHome) == "" {
			return ""
		}
		home = userHome + string(os.PathSeparator) + ".grok"
	}
	if filepath.IsAbs(home) && filepath.Clean(home) == home {
		return home
	}
	if workDir != "" && !filepath.IsAbs(home) {
		home = workDir + string(os.PathSeparator) + home
	}
	return ResolvePath(home)
}

package codex

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/run"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
)

// execFunc is overridable for tests; on success it never returns.
var execFunc = clients.ExecHandoff

// HomeDirName is the repo-local CODEX_HOME directory under the project root.
const HomeDirName = ".codex"

// Launch starts the Codex CLI with the configured options.
func Launch(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	args := append([]string{}, passArgs...)

	path, err := exec.LookPath("codex")
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, "codex", err)
	}

	env = ConfigureEnvironmentForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), env, cfg.Config.Agents.Codex, os.Stderr)
	if err := EnsureSelectedHome(cfg.Root, env, cfg.Config.Agents.Codex); err != nil {
		return err
	}
	if cfg.IsLinkedWorktree() {
		if prereq := alsync.CheckLinkedWorktreeCodexTrust(cfg.Root, cfg.EffectiveWorkspaceRoot(), env, cfg.Config.Agents.Codex); prereq != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Warning: %s %s\n", prereq.Message(), prereq.Fix())
		}
	}

	if runInfo != nil {
		if err := herdr.CaptureLaunchForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), runInfo.Dir, env, "codex"); err != nil {
			return fmt.Errorf("prepare Codex HerdR recovery: %w", err)
		}
	}
	argv := append([]string{"codex"}, args...)
	if err := execFunc(path, argv, env); err != nil {
		return fmt.Errorf(messages.ClientsExecHandoffErrorFmt, "codex", err)
	}
	return nil
}

// ConfigureEnvironment applies the Codex environment rules shared by the
// interactive launcher, headless Agent Dispatch, and model discovery.
func ConfigureEnvironment(root string, env []string, cfg config.CodexConfig, warning io.Writer) []string {
	return ConfigureEnvironmentForWorkspace(root, root, env, cfg, warning)
}

// ConfigureEnvironmentForWorkspace applies Codex environment rules with
// repo-local CODEX_HOME anchored to configRoot (main checkout) while resolving
// bare shorthand and redirecting worktree CODEX_HOME overrides away from
// workspaceRoot/.codex.
func ConfigureEnvironmentForWorkspace(configRoot, workspaceRoot string, env []string, cfg config.CodexConfig, warning io.Writer) []string {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	if !config.CodexLocalConfigDirEnabled(cfg) {
		return clients.ClearStaleHomeForWorkspace(configRoot, workspaceRoot, env, "CODEX_HOME", HomeDirName)
	}

	expected := filepath.Join(configRoot, HomeDirName)
	current, ok := clients.GetEnv(env, "CODEX_HOME")
	if !ok || current == "" {
		return clients.SetUniqueEnv(env, "CODEX_HOME", expected)
	}
	selected := clients.ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, HomeDirName)
	worktreeHome := filepath.Join(workspaceRoot, HomeDirName)
	if workspaceRoot != "" && !clients.SamePath(configRoot, workspaceRoot) && clients.SamePath(selected, worktreeHome) {
		if warning != nil && !clients.IsHomeShorthand(current, HomeDirName) {
			_, _ = fmt.Fprintf(warning, messages.ClientsWorktreeHomeRedirectWarning, "CODEX_HOME", current, expected)
		}
		return clients.SetUniqueEnv(env, "CODEX_HOME", expected)
	}
	env = clients.SetUniqueEnv(env, "CODEX_HOME", selected)
	if !clients.SamePath(selected, expected) && warning != nil {
		_, _ = fmt.Fprintf(warning, messages.ClientsCodexHomeWarningFmt, current, expected)
	}
	return env
}

// EnsureSelectedHome creates the repo-local CODEX_HOME when local config is
// enabled and env selects it, because native Codex refuses to start with a
// missing home. Existing homes, including symlinked directories, are left
// unchanged; inherited homes elsewhere are never created. Callers pass the
// environment ConfigureEnvironment returned.
func EnsureSelectedHome(root string, env []string, cfg config.CodexConfig) error {
	home := filepath.Join(root, HomeDirName)
	current, ok := clients.GetEnv(env, "CODEX_HOME")
	if !config.CodexLocalConfigDirEnabled(cfg) || !ok || !clients.SamePath(current, home) {
		return nil
	}
	err := os.Mkdir(home, 0o700)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf(messages.ClientsCodexHomeEnsureFailedFmt, home, err)
	}
	info, err := os.Stat(home)
	if err == nil && info.IsDir() {
		return nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf(messages.ClientsCodexHomeEnsureFailedFmt, home, err)
	}
	// A non-directory or a dangling symlink occupies the home path.
	return fmt.Errorf(messages.ClientsCodexHomeNotDirectoryFmt, home)
}

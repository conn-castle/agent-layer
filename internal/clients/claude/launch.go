package claude

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/run"
)

// execFunc is overridable for tests; on success it never returns.
var execFunc = clients.ExecHandoff

const (
	flagModel  = "--model"
	flagEffort = "--effort"

	// EnvAPIKey is Claude Code's native API-key environment variable.
	EnvAPIKey = "ANTHROPIC_API_KEY" // #nosec G101 -- environment variable name, not a credential.

	// interactiveAPIKeyHelper outputs the resolved AL_CLAUDE_API_KEY via POSIX sh
	// so interactive Claude Code uses API billing directly without showing its
	// custom-API-key confirmation prompt or falling back to a stored OAuth login.
	interactiveAPIKeyHelper = `printf '%s\n' "$` + config.EnvClaudeAPIKey + `"`
)

var conflictingAuthEnvVars = []string{
	"ANTHROPIC_AUTH_TOKEN",
	"CLAUDE_CODE_OAUTH_TOKEN",
	"CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR",
	"CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR",
}

// ApplyAPIKeyEnv configures env for headless Claude Code API-key launches and
// clears conflicting subscription or token environment variables.
func ApplyAPIKeyEnv(env []string, key string) []string {
	for _, name := range conflictingAuthEnvVars {
		env = clients.UnsetEnv(env, name)
	}
	return clients.SetUniqueEnv(env, EnvAPIKey, key)
}

// Launch starts the Claude Code CLI with the configured options.
func Launch(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	var apiKey string
	useAPIKey := config.UsesAPIKeyAuth(cfg.Config, "claude")
	if useAPIKey {
		var err error
		apiKey, err = config.ResolveAgentAPIKey("claude", env, cfg.Env)
		if err != nil {
			return err
		}
	}

	args := []string{}
	model := cfg.Config.Agents.Claude.Model
	if model != "" {
		args = append(args, flagModel, model)
	}
	// Pass --effort only when there is no agent_specific effortLevel override.
	// agent_specific.effortLevel is written to settings.json and CLI args take
	// precedence over settings, so emitting --effort would shadow the override.
	// Trim so " max " is forwarded as "max".
	effort := strings.TrimSpace(cfg.Config.Agents.Claude.ReasoningEffort)
	if effort != "" && !config.HasProviderPassthroughKey(cfg.Config.Agents.Claude.AgentSpecific, "effortLevel") {
		args = append(args, flagEffort, effort)
	}
	if cfg.Config.Approvals.Mode == config.ApprovalModeYOLO {
		args = append(args, "--dangerously-skip-permissions")
	}
	args = clients.MergeArgs(args, passArgs, nil, []string{flagModel, flagEffort})

	env = ConfigureEnvironmentForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), env, cfg.Config.Agents.Claude, os.Stderr)
	if useAPIKey {
		var err error
		args, err = clients.MergeJSONSettingsArg(args, map[string]any{
			"forceLoginMethod": "console",
			"apiKeyHelper":     interactiveAPIKeyHelper,
		})
		if err != nil {
			return err
		}
		env = clients.UnsetEnv(env, EnvAPIKey)
		for _, name := range conflictingAuthEnvVars {
			env = clients.UnsetEnv(env, name)
		}
		env = clients.SetUniqueEnv(env, config.EnvClaudeAPIKey, apiKey)
	}

	if runInfo != nil {
		if err := herdr.CaptureLaunchForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), runInfo.Dir, env, "claude"); err != nil {
			return fmt.Errorf("prepare Claude HerdR recovery: %w", err)
		}
	}
	path, err := exec.LookPath(executableName)
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, executableName, err)
	}

	argv := append([]string{executableName}, args...)
	if err := execFunc(path, argv, env); err != nil {
		return fmt.Errorf(messages.ClientsExecHandoffErrorFmt, executableName, err)
	}
	return nil
}

// ConfigureEnvironment applies the Claude environment rules shared by
// interactive launching and headless Agent Dispatch. warning receives a
// conflict message when a caller supplied a non-repository config directory.
func ConfigureEnvironment(root string, env []string, cfg config.ClaudeConfig, warning io.Writer) []string {
	return ConfigureEnvironmentForWorkspace(root, root, env, cfg, warning)
}

// ConfigureEnvironmentForWorkspace applies Claude environment rules with
// repo-local homes anchored to configRoot (main checkout) while resolving
// relative shorthand and stale home guards against workspaceRoot.
func ConfigureEnvironmentForWorkspace(configRoot, workspaceRoot string, env []string, cfg config.ClaudeConfig, warning io.Writer) []string {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	if cfg.LocalConfigDir != nil && *cfg.LocalConfigDir {
		return ensureClaudeConfigDirWithWarningForWorkspace(configRoot, workspaceRoot, env, warning)
	}
	return ClearStaleConfigDirForWorkspace(configRoot, workspaceRoot, env)
}

// ClearStaleConfigDirForWorkspace removes inherited CLAUDE_CONFIG_DIR matching
// either configRoot or workspaceRoot.
func ClearStaleConfigDirForWorkspace(configRoot, workspaceRoot string, env []string) []string {
	return clients.ClearStaleHomeForWorkspace(configRoot, workspaceRoot, env, "CLAUDE_CONFIG_DIR", configDirName)
}

func ensureClaudeConfigDirWithWarningForWorkspace(configRoot, workspaceRoot string, env []string, warning io.Writer) []string {
	expected := filepath.Join(configRoot, configDirName)
	current, ok := clients.GetEnv(env, "CLAUDE_CONFIG_DIR")
	if !ok || current == "" {
		return clients.SetUniqueEnv(env, "CLAUDE_CONFIG_DIR", expected)
	}

	selected := clients.ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, configDirName)
	worktreeHome := filepath.Join(workspaceRoot, configDirName)
	if workspaceRoot != "" && !clients.SamePath(configRoot, workspaceRoot) && clients.SamePath(selected, worktreeHome) {
		if warning != nil && !clients.IsHomeShorthand(current, configDirName) {
			_, _ = fmt.Fprintf(warning, messages.ClientsWorktreeHomeRedirectWarning, "CLAUDE_CONFIG_DIR", current, expected)
		}
		return clients.SetUniqueEnv(env, "CLAUDE_CONFIG_DIR", expected)
	}
	env = clients.SetUniqueEnv(env, "CLAUDE_CONFIG_DIR", selected)
	if !clients.SamePath(selected, expected) {
		// Best-effort warning; a stderr write failure does not change the returned
		// env (the user's CLAUDE_CONFIG_DIR is kept, made absolute if relative).
		if warning != nil {
			_, _ = fmt.Fprintf(warning, messages.ClientsClaudeConfigDirWarningFmt, current, expected)
		}
	}

	return env
}

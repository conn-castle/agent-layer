package claude

import (
	"errors"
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
)

func clearAuthEnv(env []string) []string {
	for _, name := range []string{
		EnvAPIKey,
		"ANTHROPIC_AUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR",
		"CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR",
		"CLAUDE_CODE_USE_BEDROCK",
		"CLAUDE_CODE_USE_VERTEX",
		"CLAUDE_CODE_USE_FOUNDRY",
		"CLAUDE_CODE_CUSTOM_OAUTH_URL",
		"ANTHROPIC_PROFILE",
		"ANTHROPIC_FEDERATION_RULE_ID",
	} {
		env = clients.UnsetEnv(env, name)
	}
	return env
}

// ApplyAPIKeyEnv configures env for headless Claude Code API-key launches and
// clears conflicting subscription or token environment variables.
func ApplyAPIKeyEnv(env []string, key string) []string {
	return clients.SetEnv(clearAuthEnv(env), EnvAPIKey, key)
}

// Launch starts the Claude Code CLI with the configured options.
func Launch(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	apiKey, err := cfg.APIKey("claude", env)
	if err != nil {
		return err
	}
	path, err := exec.LookPath(executableName)
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, executableName, err)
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
	var cleanupSettings func()
	if apiKey != "" {
		// The CLI prompts before accepting a custom ANTHROPIC_API_KEY.
		// A helper reads the approved project variable without exposing it in argv.
		name := config.AgentAPIKeyEnvVar("claude")
		args, cleanupSettings, err = clients.MergeJSONSettingsArg(args, map[string]any{
			"forceLoginMethod": "console",
			"apiKeyHelper":     `printf '%s\n' "$` + name + `"`,
		}, cfg.Root, cfg.EffectiveWorkspaceRoot())
		if err != nil {
			return err
		}
		if cleanupSettings != nil {
			defer cleanupSettings()
		}
		env = clients.SetUniqueEnv(clearAuthEnv(env), name, apiKey)
	}

	if runInfo != nil {
		if err := herdr.CaptureLaunchForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), runInfo.Dir, env, "claude"); err != nil {
			return fmt.Errorf("prepare Claude HerdR recovery: %w", err)
		}
	}

	argv := append([]string{executableName}, args...)
	if cleanupSettings != nil {
		if err := clients.RunHandoff(path, argv, env); err != nil {
			var exitCode *clients.ExitCodeError
			if errors.As(err, &exitCode) {
				return err
			}
			return fmt.Errorf(messages.ClientsExecHandoffErrorFmt, executableName, err)
		}
		return nil
	}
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

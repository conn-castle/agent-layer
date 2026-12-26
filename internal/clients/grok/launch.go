package grok

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/run"
)

const (
	flagModel           = "--model"
	flagEffort          = "--effort"
	flagReasoningEffort = "--reasoning-effort"
	flagPermissionMode  = "--permission-mode"
)

const (
	executableName = "grok"
	// HomeDirName is the repo-local GROK_HOME directory under the project root.
	HomeDirName = providerhome.GrokDirName
	// SupportedVersion is the Grok CLI version Agent Layer tests against.
	SupportedVersion = "1.0.25"
	// EnvHome is the Grok home directory override.
	EnvHome = "GROK_HOME"
	// EnvAuth supplies an inline Grok session.
	EnvAuth = "GROK_AUTH"
	// EnvAuthPath selects Grok's stored login file path.
	EnvAuthPath = "GROK_AUTH_PATH"
	// EnvAPIKey selects Grok's API-key mode, including when empty.
	EnvAPIKey = "XAI_API_KEY" // #nosec G101 -- environment variable name, not a credential.
	// EnvCodeAPIKey is Grok's alternative API-key environment variable.
	EnvCodeAPIKey = "GROK_CODE_XAI_API_KEY" // #nosec G101 -- environment variable name, not a credential.
	// EnvClaudeAgents disables Grok discovery of Claude-named instruction files
	// under ~/.claude/ and <dir>/.claude/CLAUDE*.md.
	EnvClaudeAgents = "GROK_CLAUDE_AGENTS_ENABLED"
	// EnvMemory is Grok's experimental memory switch.
	EnvMemory = "GROK_MEMORY"
	// SandboxWorkspace allows writes in the project directory.
	SandboxWorkspace = "workspace"
	// SandboxReadOnly allows reads everywhere and writes only to Grok home/temp.
	SandboxReadOnly = "read-only"
	// SuccessfulStopReason is the current terminal reason for a completed turn.
	SuccessfulStopReason = "end_turn"
)

// IsSuccessfulStopReason reports whether Grok completed the turn.
// Other terminal reasons must fail dispatch/probe.
func IsSuccessfulStopReason(reason string) bool {
	return reason == SuccessfulStopReason
}

// execFunc is overridable for tests; on success it never returns.
var execFunc = clients.ExecHandoff

// HomeDir is the repo-local GROK_HOME Agent Layer uses when local_config_dir is enabled.
func HomeDir(root string) string {
	return filepath.Join(root, HomeDirName)
}

// EnsureHome creates or tightens the repo-local GROK_HOME to owner-only
// permissions so the Grok CLI cannot mkdir it with group/other access.
func EnsureHome(root string) error {
	home := HomeDir(root)
	if err := fsutil.EnsurePrivateDir(home); err != nil {
		return fmt.Errorf(messages.SyncGrokHomeEnsureFailedFmt, err)
	}
	return nil
}

// EnsureSelectedHome creates or tightens the repo-local GROK_HOME only when
// local_config_dir is enabled and env selects that directory. Foreign homes and
// shared user homes are never created or modified.
func EnsureSelectedHome(root string, env []string, cfg config.GrokConfig) error {
	current, ok := clients.GetEnv(env, EnvHome)
	if !config.GrokLocalConfigDirEnabled(cfg) || !ok || !clients.SamePath(current, HomeDir(root)) {
		return nil
	}
	return EnsureHome(root)
}

// SandboxArgs maps approvals.mode onto Grok --sandbox flags. YOLO leaves
// sandbox off (Grok's default). Command-approved modes use workspace so
// implementation work can write; otherwise the sandbox is read-only.
func SandboxArgs(cfg config.Config, commandsAllow []string) []string {
	if cfg.Approvals.Mode == config.ApprovalModeYOLO {
		return nil
	}
	if projection.BuildApprovals(cfg, commandsAllow).AllowCommands {
		return []string{"--sandbox", SandboxWorkspace}
	}
	return []string{"--sandbox", SandboxReadOnly}
}

// EffectiveHomeDir returns the active Grok home directory for env: an explicit
// GROK_HOME when set, otherwise $HOME/.grok (or os.UserHomeDir()/.grok).
func EffectiveHomeDir(env []string) string {
	if home, ok := clients.GetEnv(env, EnvHome); ok && strings.TrimSpace(home) != "" {
		return clients.ResolveHome(home)
	}
	if homeDir, ok := clients.GetEnv(env, "HOME"); ok && strings.TrimSpace(homeDir) != "" {
		return filepath.Join(clients.ResolveHome(homeDir), ".grok")
	}
	if homeDir, err := os.UserHomeDir(); err == nil && strings.TrimSpace(homeDir) != "" {
		return filepath.Join(homeDir, ".grok")
	}
	return ""
}

// ApplyAPIKeyEnv configures env for Grok API-key launches, clears inline and
// alternate-variable session credentials, and isolates GROK_AUTH_PATH from any
// stored subscription auth.json under home.
func ApplyAPIKeyEnv(env []string, home string, key string) []string {
	env = clients.UnsetEnv(env, EnvAuth)
	env = clients.UnsetEnv(env, EnvCodeAPIKey)
	if strings.TrimSpace(home) != "" {
		env = clients.SetUniqueEnv(env, EnvAuthPath, filepath.Join(home, ".api-key-auth-disabled.json"))
	} else {
		env = clients.UnsetEnv(env, EnvAuthPath)
	}
	return clients.SetUniqueEnv(env, EnvAPIKey, key)
}

// Launch starts the Grok Build CLI with the configured options.
func Launch(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	apiKey, err := cfg.APIKey("grok", env)
	if err != nil {
		return err
	}

	args := []string{"--no-auto-update"}
	model := strings.TrimSpace(cfg.Config.Agents.Grok.Model)
	if model != "" {
		args = append(args, flagModel, model)
	}

	effort := strings.TrimSpace(cfg.Config.Agents.Grok.ReasoningEffort)
	if effort != "" {
		args = append(args, flagReasoningEffort, effort)
	}

	if config.GrokDisableMemory(cfg.Config.Agents.Grok) {
		args = append(args, "--no-memory")
	}
	if cfg.Config.Approvals.Mode == config.ApprovalModeYOLO {
		args = append(args, flagPermissionMode, "bypassPermissions", "--always-approve")
	}
	args = clients.MergeArgs(args, passArgs, map[string]string{
		"-m": flagModel, flagEffort: flagReasoningEffort,
		// Grok's valueless short options may precede -m in a cluster.
		"-c": "", "-h": "", "-v": "",
	}, []string{flagModel, flagReasoningEffort, flagPermissionMode})

	path, err := exec.LookPath(executableName)
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, executableName, err)
	}
	env = ConfigureEnvironmentForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), env, cfg.Config.Agents.Grok, os.Stderr)
	if err := EnsureSelectedHome(cfg.Root, env, cfg.Config.Agents.Grok); err != nil {
		return err
	}
	if apiKey != "" {
		env = ApplyAPIKeyEnv(env, EffectiveHomeDir(env), apiKey)
	}
	if runInfo != nil {
		if err := herdr.CaptureLaunchForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), runInfo.Dir, env, "grok"); err != nil {
			return fmt.Errorf("prepare Grok HerdR recovery: %w", err)
		}
	}
	argv := append([]string{executableName}, args...)
	if err := execFunc(path, argv, env); err != nil {
		return fmt.Errorf(messages.ClientsExecHandoffErrorFmt, executableName, err)
	}
	return nil
}

// ConfigureEnvironment applies the Grok environment rules shared by
// interactive launching, headless Agent Dispatch, and al vscode.
// Callers should follow with EnsureSelectedHome so .grok-config is created or
// tightened to 0700 only when selected.
func ConfigureEnvironment(root string, env []string, cfg config.GrokConfig, warning io.Writer) []string {
	return ConfigureEnvironmentForWorkspace(root, root, env, cfg, warning)
}

// ConfigureEnvironmentForWorkspace applies Grok environment rules with
// repo-local GROK_HOME anchored to configRoot (main checkout) when
// local_config_dir is true, while redirecting worktree overrides and clearing
// stale repo-local homes when local_config_dir is false.
func ConfigureEnvironmentForWorkspace(configRoot, workspaceRoot string, env []string, cfg config.GrokConfig, warning io.Writer) []string {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	current, ok := clients.GetEnv(env, EnvHome)
	localConfigDir := config.GrokLocalConfigDirEnabled(cfg)
	if ok || localConfigDir {
		selection := providerhome.SelectGrok(configRoot, workspaceRoot, current, ok, localConfigDir)
		if !selection.Export {
			env = clients.UnsetEnv(env, EnvHome)
		} else {
			if warning != nil {
				expected := HomeDir(configRoot)
				switch {
				case selection.WorktreeRedirect && !clients.IsHomeShorthand(current, HomeDirName):
					_, _ = fmt.Fprintf(warning, messages.ClientsWorktreeHomeRedirectWarning, EnvHome, current, expected)
				case selection.Foreign:
					_, _ = fmt.Fprintf(warning, messages.ClientsGrokHomeWarningFmt, current, expected)
				}
			}
			env = clients.SetUniqueEnv(env, EnvHome, selection.Home)
		}
	}
	env = clients.SetEnv(env, EnvClaudeAgents, "false")
	if config.GrokDisableMemory(cfg) {
		env = clients.SetEnv(env, EnvMemory, "0")
	}
	return env
}

// ClearStaleHome removes this project's inherited GROK_HOME and makes other
// relative overrides absolute. Bare-name spellings fall back to .grok-config
// under the project root only when the caller-relative entry is absent.
func ClearStaleHome(root string, env []string) []string {
	return ClearStaleHomeForWorkspace(root, root, env)
}

// ClearStaleHomeForWorkspace removes inherited GROK_HOME matching either
// configRoot or workspaceRoot.
func ClearStaleHomeForWorkspace(configRoot, workspaceRoot string, env []string) []string {
	return clients.ClearStaleHomeForWorkspace(configRoot, workspaceRoot, env, EnvHome, HomeDirName)
}

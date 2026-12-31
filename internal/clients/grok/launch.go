package grok

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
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
	EnvHome = providerhome.GrokEnv
	// EnvAuth supplies an inline Grok session.
	EnvAuth = providerhome.GrokAuthEnv
	// EnvAuthPath selects Grok's stored login file path.
	EnvAuthPath = providerhome.GrokAuthPathEnv
	// EnvAPIKey selects Grok's API-key mode, including when empty.
	EnvAPIKey = providerhome.GrokAPIKeyEnv
	// EnvCodeAPIKey is Grok's alternative API-key environment variable.
	EnvCodeAPIKey = providerhome.GrokCodeAPIKeyEnv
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
	if !config.GrokLocalConfigDirEnabled(cfg) || !ok || !providerhome.SamePath(current, HomeDir(root)) {
		return nil
	}
	return EnsureHome(root)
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
	return launchWithDeps(cfg, runInfo, env, passArgs, clients.HandoffDeps{})
}

func launchWithDeps(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string, deps clients.HandoffDeps) error {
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

	path, err := deps.LookupExecutable(executableName)
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, executableName, err)
	}
	env = ConfigureEnvironmentForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), env, cfg.Config.Agents.Grok, os.Stderr)
	if err := EnsureSelectedHome(cfg.Root, env, cfg.Config.Agents.Grok); err != nil {
		return err
	}
	if apiKey != "" {
		env = ApplyAPIKeyEnv(env, providerhome.EffectiveGrokHome(env, ""), apiKey)
	}
	if runInfo != nil {
		if err := herdr.CaptureLaunchForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), runInfo.Dir, env, "grok"); err != nil {
			return fmt.Errorf("prepare Grok HerdR recovery: %w", err)
		}
	}
	argv := append([]string{executableName}, args...)
	return deps.Handoff(executableName, path, argv, env, false)
}

// ConfigureEnvironmentForWorkspace applies Grok environment rules with
// repo-local GROK_HOME anchored to configRoot (main checkout) when
// local_config_dir is true, while redirecting worktree overrides and clearing
// stale repo-local homes when local_config_dir is false.
// Callers should follow with EnsureSelectedHome so .grok-config is created or
// tightened to 0700 only when selected.
func ConfigureEnvironmentForWorkspace(configRoot, workspaceRoot string, env []string, cfg config.GrokConfig, warning io.Writer) []string {
	return providerhome.ConfigureGrokForWorkspace(configRoot, workspaceRoot, env, config.GrokLocalConfigDirEnabled(cfg), config.GrokDisableMemory(cfg), warning)
}

// ClearStaleHomeForWorkspace removes inherited GROK_HOME matching either
// configRoot or workspaceRoot and makes other relative overrides absolute.
func ClearStaleHomeForWorkspace(configRoot, workspaceRoot string, env []string) []string {
	return providerhome.ClearStaleHomeForWorkspace(configRoot, workspaceRoot, env, EnvHome, HomeDirName)
}

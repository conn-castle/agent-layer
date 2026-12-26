package muse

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
	"github.com/conn-castle/agent-layer/internal/run"
)

const (
	flagTrustWorkspace  = "--trust-workspace"
	flagWorkspace       = "--workspace"
	flagModel           = "--model"
	flagReasoningEffort = "--reasoning-effort"
	flagApprovalMode    = "--approval-mode"
	flagApprovalJudge   = "--approval-judge"
	flagConfig          = "-c"
)

const (
	// ExecutableName is the Muse Code CLI binary.
	ExecutableName = "muse"
	// SupportedVersion is the Muse Code version covered by integration evidence.
	SupportedVersion = "1.3.0"
	// EnvAPIKey is Muse Code's native API-key environment variable.
	EnvAPIKey = "META_API_KEY" // #nosec G101 -- environment variable name, not a credential.
	// EnvSessionsDir selects the directory holding Muse's sessions; Muse keeps
	// its session index beside that directory.
	EnvSessionsDir = "MUSE_SESSIONS_DIR"

	dataDirName = ".muse-data"
	// sessionsDirName matches the layout Muse uses under XDG_DATA_HOME.
	sessionsDirName = dataDirName + "/muse/sessions"
)

var execFunc = clients.ExecHandoff

// ConfigureEnvironment stores Muse sessions in the main checkout when
// agents.muse.local_config_dir is true. Login and settings stay in user storage
// because only XDG_CONFIG_HOME moves them, and Muse's child processes would
// inherit it. A caller's own MUSE_SESSIONS_DIR outside the repository is
// preserved with a warning; linked-worktree paths redirect to the main checkout.
func ConfigureEnvironment(project *config.ProjectConfig, env []string, warning io.Writer) ([]string, error) {
	configRoot := project.Root
	workspaceRoot := project.EffectiveWorkspaceRoot()
	enabled := project.Config.Agents.Muse.LocalConfigDir
	if enabled == nil || !*enabled {
		return clients.ClearStaleHomeForWorkspace(configRoot, workspaceRoot, env, EnvSessionsDir, sessionsDirName), nil
	}
	expected := filepath.Join(configRoot, sessionsDirName)
	if current, ok := clients.GetEnv(env, EnvSessionsDir); ok && current != "" {
		selected := clients.ResolveRelativeHomeForWorkspace(configRoot, workspaceRoot, current, sessionsDirName)
		worktreeSessions := filepath.Join(workspaceRoot, sessionsDirName)
		if workspaceRoot != "" && !clients.SamePath(configRoot, workspaceRoot) && clients.SamePath(selected, worktreeSessions) {
			if warning != nil && !clients.IsHomeShorthand(current, sessionsDirName) {
				_, _ = fmt.Fprintf(warning, messages.ClientsWorktreeHomeRedirectWarning, EnvSessionsDir, current, expected)
			}
		} else if !clients.SamePath(selected, expected) {
			if warning != nil {
				_, _ = fmt.Fprintf(warning, messages.ClientsMuseSessionsDirWarningFmt, current, expected)
			}
			return clients.SetUniqueEnv(env, EnvSessionsDir, selected), nil
		}
	}
	dataDir := filepath.Join(configRoot, dataDirName)
	if err := fsutil.EnsurePrivateDir(dataDir); err != nil {
		return nil, fmt.Errorf(messages.ClientsMuseDataDirEnsureFailedFmt, dataDir, err)
	}
	return clients.SetUniqueEnv(env, EnvSessionsDir, expected), nil
}

// BaseArgs returns common interactive Muse flags for trust and approvals.
func BaseArgs(root string, cfg config.Config) []string {
	args := []string{flagWorkspace, root, flagTrustWorkspace}
	if model := strings.TrimSpace(cfg.Agents.Muse.Model); model != "" {
		args = append(args, flagModel, model)
	}
	if effort := strings.TrimSpace(cfg.Agents.Muse.ReasoningEffort); effort != "" {
		args = append(args, flagReasoningEffort, effort)
	}
	if cfg.Approvals.Mode == config.ApprovalModeYOLO {
		args = append(args, "--yolo")
	} else {
		args = append(args, flagApprovalMode, "untrusted", flagApprovalJudge, "off")
	}
	return args
}

// Launch replaces the current process with Muse Code for the project.
func Launch(project *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	apiKey, err := project.APIKey("muse", env)
	if err != nil {
		return err
	}

	path, err := exec.LookPath(ExecutableName)
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, ExecutableName, err)
	}
	env, err = ConfigureEnvironment(project, env, os.Stderr)
	if err != nil {
		return err
	}
	args := BaseArgs(project.EffectiveWorkspaceRoot(), project.Config)
	if project.Config.StatuslineEnabled(project.Config.Agents.Muse.Statusline) {
		args = append(args, hudArgs(path, env, passArgs)...)
	}
	if apiKey != "" {
		env = clients.SetUniqueEnv(env, EnvAPIKey, apiKey)
	}
	// -c is repeatable, so the caller's own settings add to the HUD setting.
	args = clients.MergeArgs(args, passArgs, nil,
		[]string{flagWorkspace, flagModel, flagReasoningEffort, flagApprovalMode, flagApprovalJudge, flagConfig}, flagConfig)
	if runInfo != nil {
		// The sanitised native hooks need the pane and source identity. Recovery
		// reruns canonical project configuration; it never replays launch flags.
		if err := herdr.CaptureLaunchForWorkspace(project.Root, project.EffectiveWorkspaceRoot(), runInfo.Dir, env, "muse"); err != nil {
			return fmt.Errorf("prepare Muse HerdR recovery: %w", err)
		}
	}
	if err := execFunc(path, append([]string{ExecutableName}, args...), env); err != nil {
		return fmt.Errorf(messages.ClientsExecHandoffErrorFmt, ExecutableName, err)
	}
	return nil
}

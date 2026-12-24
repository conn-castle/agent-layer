package muse

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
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
)

// ApplyAPIKeyEnv configures env for Muse API-key launches. META_API_KEY takes
// strict priority over stored subscription logins in Muse.
func ApplyAPIKeyEnv(env []string, key string) []string {
	return clients.SetUniqueEnv(env, EnvAPIKey, key)
}

var execFunc = clients.ExecHandoff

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
	var apiKey string
	useAPIKey := config.UsesAPIKeyAuth(project.Config, "muse")
	if useAPIKey {
		var err error
		apiKey, err = config.ResolveAgentAPIKey("muse", env, project.Env)
		if err != nil {
			return err
		}
	}

	path, err := exec.LookPath(ExecutableName)
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, ExecutableName, err)
	}
	if useAPIKey {
		env = ApplyAPIKeyEnv(env, apiKey)
	}
	args := BaseArgs(project.EffectiveWorkspaceRoot(), project.Config)
	if project.Config.StatuslineEnabled(project.Config.Agents.Muse.Statusline) {
		args = append(args, hudArgs(path, env, passArgs)...)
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

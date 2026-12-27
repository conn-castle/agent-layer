package antigravity

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/run"
)

const (
	disableAutoUpdateEnv = "AGY_CLI_DISABLE_AUTO_UPDATE"
	// EnvAPIKey is Antigravity's native Gemini Developer API key variable.
	EnvAPIKey = "GEMINI_API_KEY" // #nosec G101 -- environment variable name, not a credential.
)

// APIKeySettingsOverride returns the Antigravity settings overlay required for
// GEMINI_API_KEY to take effect without falling back to a stored OAuth login.
func APIKeySettingsOverride() map[string]any {
	return map[string]any{"modelProvider": "gemini"}
}

// lookPathFunc is overridable for tests that need to simulate `agy` missing
// from PATH without manipulating the test process's actual PATH.
var lookPathFunc = exec.LookPath

// execFunc is overridable for tests; on success it never returns.
var execFunc = clients.ExecHandoff

// Launch starts Antigravity through agy with a repo-local --gemini_dir.
func Launch(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	if !filepath.IsAbs(cfg.Root) {
		return fmt.Errorf(messages.ClientsAntigravityRelativeRootFmt, cfg.Root)
	}
	apiKey, err := cfg.APIKey("antigravity", env)
	if err != nil {
		return err
	}
	// Preflight `agy` discovery BEFORE creating `.agy/` so a missing-binary
	// failure does not pollute the user's repo with a stray directory
	// (Round 2 F-B2-5).
	agyPath, err := lookPathFunc(executableName)
	if err != nil {
		return fmt.Errorf(messages.ClientsAntigravityBinaryNotFoundFmt, err)
	}
	args, err := BaseArgs(cfg.Root, cfg.Config)
	if err != nil {
		return err
	}
	args = clients.MergeArgs(args, passArgs, nil, nil)
	var cleanupSettings func()
	if apiKey != "" {
		args, cleanupSettings, err = clients.MergeJSONSettingsArg(args, APIKeySettingsOverride(), cfg.Root, cfg.EffectiveWorkspaceRoot())
		if err != nil {
			return err
		}
		if cleanupSettings != nil {
			defer cleanupSettings()
		}
	}
	if runInfo != nil {
		if err := herdr.CaptureLaunchForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), runInfo.Dir, env, "agy"); err != nil {
			return fmt.Errorf("prepare Antigravity HerdR recovery: %w", err)
		}
	}
	env = ConfigureEnvironment(env)
	if apiKey != "" {
		env = clients.SetUniqueEnv(env, EnvAPIKey, apiKey)
	}

	argv := append([]string{executableName}, args...)
	if cleanupSettings != nil {
		if err := clients.RunHandoff(agyPath, argv, env); err != nil {
			var exitCode *clients.ExitCodeError
			if errors.As(err, &exitCode) {
				return err
			}
			return fmt.Errorf(messages.ClientsExecHandoffErrorFmt, "antigravity", err)
		}
		return nil
	}
	if err := execFunc(agyPath, argv, env); err != nil {
		return fmt.Errorf(messages.ClientsExecHandoffErrorFmt, "antigravity", err)
	}
	return nil
}

// BaseArgs prepares the documented Antigravity configuration arguments shared
// by interactive launch and headless dispatch. It creates only the provider's
// repository-local configuration directory, or tightens an existing one, as
// owner-only because agy stores auth and conversation state there.
func BaseArgs(root string, cfg config.Config) ([]string, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf(messages.ClientsAntigravityRelativeRootFmt, root)
	}
	geminiDir := filepath.Join(root, providerhome.AntigravityDirName)
	if err := fsutil.EnsurePrivateDir(geminiDir); err != nil {
		return nil, fmt.Errorf(messages.SyncAntigravityHomeEnsureFailedFmt, err)
	}
	args := []string{"--gemini_dir=" + geminiDir}
	if cfg.Approvals.Mode == config.ApprovalModeYOLO {
		args = append(args, "--dangerously-skip-permissions")
	}
	return args, nil
}

// ConfigureEnvironment applies Antigravity's documented auto-update guard.
func ConfigureEnvironment(env []string) []string {
	return clients.SetEnv(env, disableAutoUpdateEnv, "1")
}

package vscode

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/vscodesettings"
)

// Launch starts VS Code, optionally setting CODEX_HOME, GROK_HOME, and/or
// CLAUDE_CONFIG_DIR based on the enabled agent extensions.
func Launch(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	return launchWithDeps(cfg, runInfo, env, passArgs, clients.HandoffDeps{})
}

func launchWithDeps(cfg *config.ProjectConfig, _ *run.Info, env []string, passArgs []string, deps clients.HandoffDeps) error {
	workspaceRoot := cfg.EffectiveWorkspaceRoot()
	if err := runPreflight(workspaceRoot, deps); err != nil {
		return err
	}

	codexLocal := config.CodexLocalConfigDirEnabled(cfg.Config.Agents.Codex)
	if config.IsAgentEnabled(cfg.Config.Agents.VSCode.Enabled) && codexLocal {
		env = clients.SetUniqueEnv(env, codex.EnvHome, filepath.Join(cfg.Root, codex.HomeDirName))
	} else if current, ok := clients.GetEnv(env, codex.EnvHome); !codexLocal || current != "" {
		env = codex.ConfigureEnvironmentForWorkspace(cfg.Root, workspaceRoot, env, cfg.Config.Agents.Codex, nil)
	} else if ok {
		// Disabled VS Code preserves an explicit empty override without opting into a home.
		env = clients.SetUniqueEnv(env, codex.EnvHome, "")
	}
	if err := codex.EnsureSelectedHome(cfg.Root, env, cfg.Config.Agents.Codex); err != nil {
		return err
	}

	if config.IsAgentEnabled(cfg.Config.Agents.Grok.Enabled) {
		if config.GrokLocalConfigDirEnabled(cfg.Config.Agents.Grok) {
			env = clients.SetUniqueEnv(env, grok.EnvHome, grok.HomeDir(cfg.Root))
		}
		env = grok.ConfigureEnvironmentForWorkspace(cfg.Root, workspaceRoot, env, cfg.Config.Agents.Grok, os.Stderr)
		if err := grok.EnsureSelectedHome(cfg.Root, env, cfg.Config.Agents.Grok); err != nil {
			return err
		}
	} else {
		env = grok.ClearStaleHomeForWorkspace(cfg.Root, workspaceRoot, env)
	}

	localConfigDir := cfg.Config.Agents.Claude.LocalConfigDir != nil && *cfg.Config.Agents.Claude.LocalConfigDir
	if config.IsAgentEnabled(cfg.Config.Agents.ClaudeVSCode.Enabled) && localConfigDir {
		claudeConfigDir := filepath.Join(cfg.Root, claude.HomeDirName)
		env = clients.SetUniqueEnv(env, claude.EnvConfigDir, claudeConfigDir)
	} else {
		env = claude.ClearStaleConfigDirForWorkspace(cfg.Root, workspaceRoot, env)
	}

	args := append([]string{}, passArgs...)
	if !hasPositionalArg(passArgs) {
		args = append(args, ".")
	}
	cmd := exec.Command("code", args...)
	cmd.Dir = workspaceRoot
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = env

	if err := cmd.Run(); err != nil {
		return fmt.Errorf(messages.ClientsVSCodeExitErrorFmt, err)
	}

	return nil
}

// hasPositionalArg reports whether passArgs already names a target: a file or
// folder path, stdin ("-"), or an operand after a bare "--". Separate values of
// the documented profile and storage options are not targets. Values of other
// options remain conservative and count as possible paths.
func hasPositionalArg(args []string) bool {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--":
			// Everything after bare "--" is positional.
			return i+1 < len(args)
		case "-":
			return true
		case "--user-data-dir", "--extensions-dir", "--profile", "--locale":
			// Like VS Code's parser, consume the next argument unless it looks like an option.
			if i+1 < len(args) && (args[i+1] == "-" || !strings.HasPrefix(args[i+1], "-")) {
				i++
			}
		default:
			if !strings.HasPrefix(a, "-") {
				return true
			}
		}
	}
	return false
}

func runPreflight(root string, deps clients.HandoffDeps) error {
	if _, err := deps.LookupExecutable("code"); err != nil {
		return fmt.Errorf(messages.ClientsVSCodeCodeNotFoundFmt, err)
	}
	if err := checkManagedSettingsConflict(root); err != nil {
		return err
	}
	return nil
}

func checkManagedSettingsConflict(root string) error {
	settingsPath := filepath.Join(root, projection.VSCodeSettingsPath)
	content, err := os.ReadFile(settingsPath) // #nosec G304 -- settingsPath is workspaceRoot/.vscode/settings.json.
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := vscodesettings.ValidateManagedMarkers(string(content)); err != nil {
		return fmt.Errorf(messages.ClientsVSCodeManagedBlockConflictFmt, settingsPath, err.Error())
	}
	return nil
}

package codex

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/run"
)

// execFunc is overridable for tests; on success it never returns.
var execFunc = clients.ExecHandoff

// HomeDirName is the repo-local CODEX_HOME directory under the project root.
const HomeDirName = providerhome.CodexDirName

const (
	// EnvHome is Codex's home directory environment variable.
	EnvHome = providerhome.CodexEnv
	// EnvAPIKey is Codex's non-interactive API-key environment variable (codex exec).
	EnvAPIKey = "CODEX_API_KEY" // #nosec G101 -- environment variable name, not a credential.
	// EnvOpenAIAPIKey is the OpenAI API-key variable consumed by the interactive
	// OpenAI API-key provider profile.
	EnvOpenAIAPIKey = "OPENAI_API_KEY" // #nosec G101 -- environment variable name, not a credential.
)

// APIKeyArgs keeps both exec and app-server independent of saved logins.
// The interactive CLI also needs an explicit provider using OPENAI_API_KEY.
func APIKeyArgs() []string {
	return []string{"-c", `cli_auth_credentials_store="ephemeral"`, "-c", `forced_login_method="api"`}
}

// ClearAuthEnv removes competing credentials. App-server receives the key
// through account/login/start on stdin, while exec and the TUI use env.
func ClearAuthEnv(env []string) []string {
	for _, name := range []string{EnvAPIKey, EnvOpenAIAPIKey, "CODEX_ACCESS_TOKEN", "CODEX_AUTH_TOKEN", "OPENAI_FEDERATION_RULE_ID", "OPENAI_IDENTITY_TOKEN_FILE"} {
		env = clients.UnsetEnv(env, name)
	}
	return env
}

// Launch starts the Codex CLI with the configured options.
func Launch(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	apiKey, err := cfg.APIKey("codex", env)
	if err != nil {
		return err
	}
	args := passArgs
	if apiKey != "" {
		if err := validateInteractiveAPIKeyPassArgs(passArgs); err != nil {
			return err
		}
		args = append(APIKeyArgs(),
			"-c", `model_provider="al_openai"`,
			"-c", `model_providers.al_openai.name="OpenAI"`,
			"-c", `model_providers.al_openai.base_url="https://api.openai.com/v1"`,
			"-c", `model_providers.al_openai.env_key="`+EnvOpenAIAPIKey+`"`,
			"-c", `model_providers.al_openai.wire_api="responses"`,
			"-c", "model_providers.al_openai.supports_websockets=true",
		)
		args = append(args, passArgs...)
		env = clients.SetEnv(ClearAuthEnv(env), EnvOpenAIAPIKey, apiKey)
	}

	path, err := exec.LookPath("codex")
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, "codex", err)
	}

	env = ConfigureEnvironmentForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), env, cfg.Config.Agents.Codex, os.Stderr)
	if err := EnsureSelectedHome(cfg.Root, env, cfg.Config.Agents.Codex); err != nil {
		return err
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
	current, ok := clients.GetEnv(env, EnvHome)
	localConfigDir := config.CodexLocalConfigDirEnabled(cfg)
	if !ok && !localConfigDir {
		return env
	}
	// providerhome.SelectCodex is shared with the linked-worktree trust check so
	// both always agree on the home native Codex loads.
	selection := providerhome.SelectCodex(configRoot, workspaceRoot, current, ok, localConfigDir)
	if !selection.Export {
		return clients.UnsetEnv(env, EnvHome)
	}
	if warning != nil {
		expected := filepath.Join(configRoot, HomeDirName)
		switch {
		case selection.WorktreeRedirect:
			_, _ = fmt.Fprintf(warning, messages.ClientsWorktreeHomeRedirectWarning, EnvHome, current, expected)
		case selection.Foreign:
			_, _ = fmt.Fprintf(warning, messages.ClientsCodexHomeWarningFmt, current, expected)
		}
	}
	return clients.SetUniqueEnv(env, EnvHome, selection.Home)
}

// EnsureSelectedHome creates the repo-local CODEX_HOME when local config is
// enabled and env selects it, because native Codex refuses to start with a
// missing home. Existing homes, including symlinked directories, are left
// unchanged; inherited homes elsewhere are never created. Callers pass the
// environment ConfigureEnvironment returned.
func EnsureSelectedHome(root string, env []string, cfg config.CodexConfig) error {
	home := filepath.Join(root, HomeDirName)
	current, ok := clients.GetEnv(env, EnvHome)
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

func validateInteractiveAPIKeyPassArgs(args []string) error {
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		arg := args[i]
		var override string
		switch {
		case arg == "-c" || arg == "--config":
			i++
			if i == len(args) {
				return fmt.Errorf("codex %s requires a value when agents.codex.auth_method = %q", arg, config.AuthMethodAPIKey)
			}
			override = args[i]
		case strings.HasPrefix(arg, "--config="):
			override = strings.TrimPrefix(arg, "--config=")
		case strings.HasPrefix(arg, "-c"):
			override = strings.TrimPrefix(arg[2:], "=")
		case strings.HasPrefix(arg, "-p"), arg == "--profile", strings.HasPrefix(arg, "--profile="),
			arg == "--oss", arg == "--local-provider", strings.HasPrefix(arg, "--local-provider="):
			return fmt.Errorf("codex profile and local provider flags conflict with agents.codex.auth_method = %q", config.AuthMethodAPIKey)
		default:
			continue
		}
		key, _, _ := strings.Cut(override, "=")
		parts := strings.FieldsFunc(key, func(r rune) bool { return r == '.' || r == '"' || r == '\'' || unicode.IsSpace(r) })
		if len(parts) == 0 {
			continue
		}
		switch parts[0] {
		case "model_providers":
			if len(parts) > 1 && parts[1] != "al_openai" {
				continue
			}
		case "model_provider", "forced_login_method", "cli_auth_credentials_store", "profile", "profiles":
		default:
			continue
		}
		return fmt.Errorf("codex config override %q conflicts with agents.codex.auth_method = %q", parts[0], config.AuthMethodAPIKey)
	}
	return nil
}

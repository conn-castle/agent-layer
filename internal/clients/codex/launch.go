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
	// EnvAPIKey is Codex's non-interactive API-key environment variable (codex exec).
	EnvAPIKey = "CODEX_API_KEY" // #nosec G101 -- environment variable name, not a credential.
	// EnvOpenAIAPIKey is the OpenAI API-key variable consumed by the interactive
	// OpenAI API-key provider profile.
	EnvOpenAIAPIKey = "OPENAI_API_KEY" // #nosec G101 -- environment variable name, not a credential.
)

var conflictingAuthEnvVars = []string{
	"CODEX_ACCESS_TOKEN",
	"CODEX_AUTH_TOKEN",
	"OPENAI_FEDERATION_RULE_ID",
	"OPENAI_IDENTITY_TOKEN_FILE",
}

// InteractiveAPIKeyArgs returns the Codex CLI flags that route interactive
// launches directly to OpenAI using OPENAI_API_KEY without reading or modifying
// stored subscription credentials in auth.json.
func InteractiveAPIKeyArgs() []string {
	return []string{
		"-c", `cli_auth_credentials_store="ephemeral"`,
		"-c", `forced_login_method="api"`,
		"-c", `model_provider="al_openai"`,
		"-c", `model_providers.al_openai.name="OpenAI"`,
		"-c", `model_providers.al_openai.base_url="https://api.openai.com/v1"`,
		"-c", `model_providers.al_openai.env_key="` + EnvOpenAIAPIKey + `"`,
		"-c", `model_providers.al_openai.wire_api="responses"`,
		"-c", "model_providers.al_openai.supports_websockets=true",
	}
}

// DispatchAPIKeyArgs returns the Codex CLI flags that force API-key billing on
// host non-interactive dispatch without reading stored credentials.
func DispatchAPIKeyArgs() []string {
	return []string{
		"-c", `cli_auth_credentials_store="ephemeral"`,
		"-c", `forced_login_method="api"`,
	}
}

// AppServerAPIKeyArgs returns the Codex CLI flags that keep codex app-server
// isolated from stored credentials so authentication comes solely from the
// in-memory account/login/start RPC.
func AppServerAPIKeyArgs() []string {
	return DispatchAPIKeyArgs()
}

// ApplyInteractiveAPIKeyEnv sets OPENAI_API_KEY and clears conflicting Codex
// credential variables for interactive API-key launches.
func ApplyInteractiveAPIKeyEnv(env []string, key string) []string {
	env = clients.UnsetEnv(env, EnvAPIKey)
	for _, name := range conflictingAuthEnvVars {
		env = clients.UnsetEnv(env, name)
	}
	return clients.SetUniqueEnv(env, EnvOpenAIAPIKey, key)
}

// ApplyDispatchAPIKeyEnv sets CODEX_API_KEY and clears conflicting Codex
// credential variables for non-interactive host dispatch.
func ApplyDispatchAPIKeyEnv(env []string, key string) []string {
	env = clients.UnsetEnv(env, EnvOpenAIAPIKey)
	for _, name := range conflictingAuthEnvVars {
		env = clients.UnsetEnv(env, name)
	}
	return clients.SetUniqueEnv(env, EnvAPIKey, key)
}

// ApplyAppServerAPIKeyEnv clears API-key and conflicting Codex credential
// variables before launching codex app-server, which receives the key over
// stdin via account/login/start instead of environment variables.
func ApplyAppServerAPIKeyEnv(env []string) []string {
	env = clients.UnsetEnv(env, EnvAPIKey)
	env = clients.UnsetEnv(env, EnvOpenAIAPIKey)
	for _, name := range conflictingAuthEnvVars {
		env = clients.UnsetEnv(env, name)
	}
	return env
}

// Launch starts the Codex CLI with the configured options.
func Launch(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	var apiKey string
	useAPIKey := config.UsesAPIKeyAuth(cfg.Config, "codex")
	if useAPIKey {
		var err error
		apiKey, err = config.ResolveAgentAPIKey("codex", env, cfg.Env)
		if err != nil {
			return err
		}
		if err := validateInteractiveAPIKeyPassArgs(passArgs); err != nil {
			return err
		}
	}

	args := make([]string, 0, len(passArgs)+16)
	if useAPIKey {
		args = append(args, InteractiveAPIKeyArgs()...)
	}
	args = append(args, passArgs...)

	path, err := exec.LookPath("codex")
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, "codex", err)
	}

	env = ConfigureEnvironmentForWorkspace(cfg.Root, cfg.EffectiveWorkspaceRoot(), env, cfg.Config.Agents.Codex, os.Stderr)
	if err := EnsureSelectedHome(cfg.Root, env, cfg.Config.Agents.Codex); err != nil {
		return err
	}
	if useAPIKey {
		env = ApplyInteractiveAPIKeyEnv(env, apiKey)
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
	current, ok := clients.GetEnv(env, "CODEX_HOME")
	localConfigDir := config.CodexLocalConfigDirEnabled(cfg)
	if !ok && !localConfigDir {
		return env
	}
	// providerhome.SelectCodex is shared with the linked-worktree trust check so
	// both always agree on the home native Codex loads.
	selection := providerhome.SelectCodex(configRoot, workspaceRoot, current, ok, localConfigDir)
	if !selection.Export {
		return clients.UnsetEnv(env, "CODEX_HOME")
	}
	if warning != nil {
		expected := filepath.Join(configRoot, HomeDirName)
		switch {
		case selection.WorktreeRedirect && !clients.IsHomeShorthand(current, HomeDirName):
			_, _ = fmt.Fprintf(warning, messages.ClientsWorktreeHomeRedirectWarning, "CODEX_HOME", current, expected)
		case selection.Foreign:
			_, _ = fmt.Fprintf(warning, messages.ClientsCodexHomeWarningFmt, current, expected)
		}
	}
	return clients.SetUniqueEnv(env, "CODEX_HOME", selection.Home)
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

func validateInteractiveAPIKeyPassArgs(passArgs []string) error {
	for i := 0; i < len(passArgs); i++ {
		arg := passArgs[i]
		if arg == "--" {
			return nil
		}
		switch {
		case arg == "-c" || arg == "--config":
			if i+1 >= len(passArgs) {
				return fmt.Errorf("codex %s requires a value when agents.codex.auth_method = %q", arg, config.AuthMethodAPIKey)
			}
			i++
			if err := validateInteractiveAPIKeyConfigOverride(passArgs[i]); err != nil {
				return err
			}
		case strings.HasPrefix(arg, "--config="):
			if err := validateInteractiveAPIKeyConfigOverride(strings.TrimPrefix(arg, "--config=")); err != nil {
				return err
			}
		case strings.HasPrefix(arg, "-c") && len(arg) > 2:
			val := strings.TrimPrefix(arg, "-c")
			val = strings.TrimPrefix(val, "=")
			if err := validateInteractiveAPIKeyConfigOverride(val); err != nil {
				return err
			}
		case arg == "-p" || arg == "--profile" || strings.HasPrefix(arg, "--profile=") || (strings.HasPrefix(arg, "-p") && len(arg) > 2):
			return fmt.Errorf("codex profile flag %q cannot be used when agents.codex.auth_method = %q", arg, config.AuthMethodAPIKey)
		case arg == "--oss" || arg == "--local-provider" || strings.HasPrefix(arg, "--local-provider="):
			return fmt.Errorf("codex local provider flag %q cannot be used when agents.codex.auth_method = %q", arg, config.AuthMethodAPIKey)
		}
	}
	return nil
}

func validateInteractiveAPIKeyConfigOverride(raw string) error {
	keyPart, _, _ := strings.Cut(raw, "=")
	segments := strings.Split(strings.TrimSpace(keyPart), ".")
	cleaned := make([]string, 0, len(segments))
	for _, seg := range segments {
		seg = strings.Trim(strings.TrimSpace(seg), `"'`)
		if seg != "" {
			cleaned = append(cleaned, seg)
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	root := cleaned[0]
	if root == "model_provider" || root == "forced_login_method" || root == "cli_auth_credentials_store" || root == "profile" || root == "profiles" {
		return fmt.Errorf("codex config override %q cannot be used when agents.codex.auth_method = %q", strings.Join(cleaned, "."), config.AuthMethodAPIKey)
	}
	if root == "model_providers" && (len(cleaned) == 1 || cleaned[1] == "al_openai") {
		return fmt.Errorf("codex config override %q cannot be used when agents.codex.auth_method = %q", strings.Join(cleaned, "."), config.AuthMethodAPIKey)
	}
	return nil
}

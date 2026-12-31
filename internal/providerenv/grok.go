package providerenv

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// Grok login overrides shared by launchers and credential checks.
const (
	GrokAuthEnv       = "GROK_AUTH"
	GrokAuthPathEnv   = "GROK_AUTH_PATH"
	GrokAPIKeyEnv     = "XAI_API_KEY"           // #nosec G101 -- environment variable name, not a credential.
	GrokCodeAPIKeyEnv = "GROK_CODE_XAI_API_KEY" // #nosec G101 -- environment variable name, not a credential.
)

// ConfigureGrok selects the Grok home and disables Claude instruction discovery.
func ConfigureGrok(root, workspace string, env []string, cfg config.GrokConfig, warning io.Writer) []string {
	env, _ = ConfigureHomeForWorkspace(root, workspace, env, providerhome.GrokEnv, providerhome.GrokDirName, config.GrokLocalConfigDirEnabled(cfg), messages.ClientsGrokHomeWarningFmt, warning)
	env = SetEnv(env, "GROK_CLAUDE_AGENTS_ENABLED", "false")
	if config.GrokDisableMemory(cfg) {
		env = SetEnv(env, "GROK_MEMORY", "0")
	}
	return env
}

// EnsureGrokHome makes the selected repo-local home private before Grok runs.
func EnsureGrokHome(root string) error {
	if err := fsutil.EnsurePrivateDir(filepath.Join(root, providerhome.GrokDirName)); err != nil {
		return fmt.Errorf(messages.SyncGrokHomeEnsureFailedFmt, err)
	}
	return nil
}

// EffectiveGrokHome resolves GROK_HOME or the default ~/.grok from workDir.
// Append file names without filepath.Join to preserve unresolved symlink/.. pairs.
func EffectiveGrokHome(env []string, workDir string) string {
	home, _ := GetEnv(env, providerhome.GrokEnv)
	if strings.TrimSpace(home) == "" {
		userHome, _ := GetEnv(env, "HOME")
		if strings.TrimSpace(userHome) == "" {
			userHome, _ = os.UserHomeDir()
		}
		if strings.TrimSpace(userHome) == "" {
			return ""
		}
		home = userHome + string(os.PathSeparator) + ".grok"
	}
	if filepath.IsAbs(home) && filepath.Clean(home) == home {
		return home
	}
	if workDir != "" && !filepath.IsAbs(home) {
		home = workDir + string(os.PathSeparator) + home
	}
	return providerhome.ResolvePath(home)
}

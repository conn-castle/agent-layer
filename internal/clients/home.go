package clients

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// ConfigureHomeOptions configures repo-local provider home selection and warnings.
type ConfigureHomeOptions struct {
	ConfigRoot       string
	WorkspaceRoot    string
	EnvKey           string
	DirName          string
	LocalConfigDir   bool
	ForeignWarnFmt   string
	Warning          io.Writer
	PinManagedToMain bool
}

// ConfigureHomeForWorkspace applies repo-local provider home selection to env,
// emitting worktree-redirect or foreign-home warnings when configured. It also
// returns the resolved providerhome.Selection so callers can perform
// post-selection setup (such as creating a private directory for managed homes).
func ConfigureHomeForWorkspace(env []string, opts ConfigureHomeOptions) ([]string, providerhome.Selection) {
	current, ok := GetEnv(env, opts.EnvKey)
	if !ok && !opts.LocalConfigDir {
		return env, providerhome.Selection{}
	}
	selection := providerhome.Select(opts.ConfigRoot, opts.WorkspaceRoot, current, opts.DirName, ok, opts.LocalConfigDir)
	if !selection.Export {
		return UnsetEnv(env, opts.EnvKey), selection
	}
	expected := filepath.Join(opts.ConfigRoot, opts.DirName)
	if opts.Warning != nil {
		switch {
		case selection.WorktreeRedirect:
			_, _ = fmt.Fprintf(opts.Warning, messages.ClientsWorktreeHomeRedirectWarning, opts.EnvKey, current, expected)
		case selection.Foreign && opts.ForeignWarnFmt != "":
			_, _ = fmt.Fprintf(opts.Warning, opts.ForeignWarnFmt, current, expected)
		}
	}
	home := selection.Home
	if opts.LocalConfigDir && opts.PinManagedToMain && !selection.Foreign {
		home = expected
	}
	return SetUniqueEnv(env, opts.EnvKey, home), selection
}

// ClearStaleHomeForWorkspace clears an inherited home matching either
// configRoot/<name> or workspaceRoot/<name>, while preserving and normalizing
// unrelated overrides.
func ClearStaleHomeForWorkspace(configRoot, workspaceRoot string, env []string, key, name string) []string {
	env, _ = ConfigureHomeForWorkspace(env, ConfigureHomeOptions{
		ConfigRoot:    configRoot,
		WorkspaceRoot: workspaceRoot,
		EnvKey:        key,
		DirName:       name,
	})
	return env
}

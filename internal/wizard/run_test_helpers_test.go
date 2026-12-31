package wizard

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/install"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// writeHookSystem intercepts writes before they reach the real filesystem.
type writeHookSystem struct {
	install.RealSystem
	beforeWrite func(path string, data []byte) error
}

func (s writeHookSystem) WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := s.beforeWrite(path, data); err != nil {
		return err
	}
	return s.RealSystem.WriteFileAtomic(path, data, perm)
}

func runnerWithWriteHook(beforeWrite func(path string, data []byte) error) *runner {
	r := newRunner()
	r.sys = writeHookSystem{beforeWrite: beforeWrite}
	return r
}

func failWriteAt(target string) *runner {
	return runnerWithWriteHook(func(path string, _ []byte) error {
		if path == target {
			return os.ErrPermission
		}
		return nil
	})
}

func setupRepo(t *testing.T, root string) {
	configDir := filepath.Join(root, ".agent-layer")
	require.NoError(t, os.MkdirAll(configDir, 0700))
	require.NoError(t, os.Mkdir(filepath.Join(configDir, "instructions"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "instructions", "01_base.md"), []byte(""), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(configDir, "skills"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "commands.allow"), []byte(""), 0600))
	gitignoreBlock, err := templates.Read("gitignore.block")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "gitignore.block"), gitignoreBlock, 0600))
}

// basicAgentConfig returns a minimal valid config for tests.
func basicAgentConfig() string {
	return `[approvals]
mode = "none"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
}

// setupRunRepo creates a wizard-ready repo with the given config.toml and .env.
func setupRunRepo(t *testing.T, configTOML string, env string) (root string) {
	t.Helper()
	root = t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(configTOML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(env), 0o600))
	return root
}

// readRepoFile returns the content of a file in the repo's .agent-layer directory.
func readRepoFile(t *testing.T, root string, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, ".agent-layer", name)) // #nosec G304 -- test-owned path.
	require.NoError(t, err)
	return string(data)
}

func syncOK(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }

// acceptAll answers yes to every confirm.
func acceptAll(_ string, value *bool) error {
	*value = true
	return nil
}

// acceptOnly answers yes to the named confirms and keeps the default for others.
func acceptOnly(titles ...string) func(string, *bool) error {
	return func(title string, value *bool) error {
		if slices.Contains(titles, title) {
			*value = true
		}
		return nil
	}
}

// selectByTitle answers the named multi-selects, ignoring any status summary
// appended to the title, and keeps the default selection for others.
func selectByTitle(selections map[string][]string) func(string, []string, *[]string) error {
	return func(title string, _ []string, selected *[]string) error {
		title, _, _ = strings.Cut(title, cliSkillsStatusHeading)
		if selection, ok := selections[title]; ok {
			*selected = slices.Clone(selection)
		}
		return nil
	}
}

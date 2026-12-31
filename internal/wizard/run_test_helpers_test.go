package wizard

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/install"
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

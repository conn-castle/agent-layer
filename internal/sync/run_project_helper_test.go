package sync

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

// RunWithProject locks the project for tests with a prebuilt snapshot.
func RunWithProject(sys system, root string, project *config.ProjectConfig) (*Result, error) {
	ctx := context.Background()
	var result *Result
	err := withProjectSyncLock(ctx, root, func() error {
		var runErr error
		result, runErr = PolicyForEnv(nil).projectLocked(ctx, sys, root, "", project, false)
		return runErr
	})
	return result, err
}

// Single-root forms of the workspace writers, for tests without a linked worktree.

func buildClaudeSettings(root string, project *config.ProjectConfig) (map[string]any, error) {
	return buildClaudeSettingsForWorkspace(RealSystem{}, root, root, project)
}

func writeClaudeStatusline(sys system, root string, project *config.ProjectConfig) error {
	return writeClaudeStatuslineForWorkspace(sys, root, root, project)
}

func writeInstructionShims(sys system, root string, instructions []config.InstructionFile) error {
	return writeInstructionShimsForWorkspace(sys, root, root, instructions)
}

func buildInstructionShim(instructions []config.InstructionFile) string {
	return buildInstructionShimWithHeader(instructionHeader, instructions)
}

func writeMuseApprovals(sys system, root string, project *config.ProjectConfig) error {
	return writeMuseApprovalsForWorkspace(sys, root, root, project)
}

func updateGitignore(sys system, root string) error {
	block, err := readGitignoreBlock(sys, root)
	if err != nil {
		return err
	}
	return updateGitignoreForWorkspace(sys, root, block)
}

func writeGrokTrustedFolders(sys system, root string) error {
	return Policy{}.writeGrokTrustedFoldersForWorkspace(sys, root, root)
}

// Focused writer tests use ordinary launchers without any policy overrides.
var (
	writeAntigravityMCPConfig    = Policy{}.writeAntigravityMCPConfig
	writeCodexConfigForWorkspace = Policy{}.writeCodexConfigForWorkspace
	writeCopilotMCPConfig        = Policy{}.writeCopilotMCPConfig
	writeGrokConfig              = Policy{}.writeGrokConfig
	writeMCPConfig               = Policy{}.writeMCPConfig
	writeVSCodeMCPConfig         = Policy{}.writeVSCodeMCPConfig
)

// mcpProject returns a project whose servers are all enabled.
func mcpProject(env map[string]string, servers ...config.MCPServer) *config.ProjectConfig {
	for i := range servers {
		servers[i].Enabled = new(true)
	}
	return &config.ProjectConfig{Config: config.Config{MCP: config.MCPConfig{Servers: servers}}, Env: env}
}

func seedSettings(t *testing.T, root, dir, content string) string {
	t.Helper()
	path := filepath.Join(root, dir, "settings.json")
	writeTestFile(t, path, content)
	return path
}

// writeTestFile writes content to path, creating missing parent directories.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned fixture path.
	require.NoError(t, err)
	return string(data)
}

// requireNoEntry fails if anything, including a dangling link, exists at path.
func requireNoEntry(t *testing.T, path string) {
	t.Helper()
	_, err := os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist, path)
}

func hasWarning(list []warnings.Warning, code string) bool {
	return slices.ContainsFunc(list, func(w warnings.Warning) bool { return w.Code == code })
}

func chimeProject(enabled bool) *config.ProjectConfig {
	return &config.ProjectConfig{Config: config.Config{Notifications: config.NotificationsConfig{Chime: &enabled}}}
}

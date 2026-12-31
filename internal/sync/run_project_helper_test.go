package sync

import (
	"context"

	"github.com/conn-castle/agent-layer/internal/config"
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

func writeClaudeSettings(sys system, root string, project *config.ProjectConfig) error {
	return writeClaudeSettingsForWorkspace(sys, root, root, project)
}

func buildClaudeSettings(root string, project *config.ProjectConfig) (map[string]any, error) {
	return buildClaudeSettingsForWorkspace(root, root, project)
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

func writeMuseApprovals(root string, project *config.ProjectConfig) error {
	return writeMuseApprovalsForWorkspace(RealSystem{}, root, root, project)
}

func updateGitignore(root string) error {
	block, err := readGitignoreBlock(RealSystem{}, root)
	if err != nil {
		return err
	}
	return updateGitignoreForWorkspace(RealSystem{}, root, block)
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

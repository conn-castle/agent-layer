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
		result, runErr = PolicyForEnv(nil).runLockedProjectForWorkspace(ctx, sys, root, "", project)
		return runErr
	})
	return result, err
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

package sync

import (
	"context"

	"github.com/conn-castle/agent-layer/internal/config"
)

// RunWithProject locks the project for tests with a prebuilt snapshot.
func RunWithProject(sys System, root string, project *config.ProjectConfig) (*Result, error) {
	ctx := context.Background()
	var result *Result
	err := withProjectSyncLock(ctx, sys, root, func() error {
		var runErr error
		result, runErr = PolicyForEnv(nil).RunLockedProjectForWorkspace(ctx, sys, root, "", project)
		return runErr
	})
	return result, err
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

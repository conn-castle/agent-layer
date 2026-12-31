package agentdispatch

import (
	"context"
	"io"

	"github.com/conn-castle/agent-layer/internal/config"
)

func loadWorkerProject(root string) (*config.ProjectConfig, error) {
	return loadWorkerProjectForWorkspace(context.Background(), root, root, nil)
}

// loadDispatchProject loads the combined skill-source snapshot inside the
// project lock so `--skill` validation sees imported skills exactly as ordinary
// projection does.
func loadDispatchProject(root string, stderr io.Writer, env []string) (*config.ProjectConfig, io.Writer, []string, int, error) {
	project, err := loadWorkerProject(root)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	stderr, env, depthState, err := dispatchRuntimeInputs(stderr, env)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	return project, stderr, env, depthState.Depth, nil
}

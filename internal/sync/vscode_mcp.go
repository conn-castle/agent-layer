package sync

import (
	"fmt"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
)

// writeVSCodeMCPConfig generates .vscode/mcp.json.
func (p Policy) writeVSCodeMCPConfig(sys system, root string, project *config.ProjectConfig) error {
	servers, err := p.buildMCPServers(project, projection.ClientVSCode, "${env:%s}", nil)
	if err != nil {
		return err
	}

	data, err := marshalJSONFile(map[string]any{"servers": servers})
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalVSCodeMCPConfigFailedFmt, err)
	}
	path := filepath.Join(root, projection.VSCodeMCPConfigPath)
	if _, err := ensureRealDirectory(sys, filepath.Dir(path)); err != nil {
		return fmt.Errorf("prepare VS Code MCP directory: %w", err)
	}
	return writeGeneratedJSON(sys, path, data, 0o644)
}

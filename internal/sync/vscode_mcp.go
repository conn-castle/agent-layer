package sync

import (
	"fmt"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
)

type vscodeMCPConfig struct {
	Servers map[string]vscodeMCPServer `json:"servers"`
}

type vscodeMCPServer struct {
	Type    string            `json:"type,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// writeVSCodeMCPConfig generates .vscode/mcp.json.
func (p Policy) writeVSCodeMCPConfig(sys system, root string, project *config.ProjectConfig) error {
	cfg, err := buildVSCodeMCPConfig(project, p.dispatchLauncherOptions())
	if err != nil {
		return err
	}

	path := filepath.Join(root, projection.VSCodeMCPConfigPath)
	if _, err := ensureRealDirectory(sys, filepath.Dir(path)); err != nil {
		return fmt.Errorf("prepare VS Code MCP directory: %w", err)
	}
	return writeGeneratedJSON(sys, path, cfg, 0o644, messages.SyncMarshalVSCodeMCPConfigFailedFmt)
}

func buildVSCodeMCPConfig(project *config.ProjectConfig, options projection.DispatchLauncherOptions) (*vscodeMCPConfig, error) {
	// VS Code resolves ${env:VAR} at runtime.
	servers, err := buildMCPServers(project, projection.ClientVSCode, "${env:%s}", options, func(server projection.ResolvedMCPServer) vscodeMCPServer {
		entry := vscodeMCPServer{
			Type:    server.Transport,
			URL:     server.URL,
			Headers: server.Headers,
			Env:     server.Env,
		}
		if server.Transport == config.TransportStdio {
			entry.Command = server.Command
			entry.Args = server.Args
		}
		return entry
	})
	if err != nil {
		return nil, err
	}
	return &vscodeMCPConfig{Servers: servers}, nil
}

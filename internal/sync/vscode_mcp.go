package sync

import (
	"encoding/json"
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

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalVSCodeMCPConfigFailedFmt, err)
	}
	data = append(data, '\n')

	path := filepath.Join(root, projection.VSCodeMCPConfigPath)
	if _, err := ensureRealDirectory(sys, filepath.Dir(path)); err != nil {
		return fmt.Errorf("prepare VS Code MCP directory: %w", err)
	}
	if err := sys.WriteFileAtomic(path, data, 0o644); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}

	return nil
}

func buildVSCodeMCPConfig(project *config.ProjectConfig, options projection.DispatchLauncherOptions) (*vscodeMCPConfig, error) {
	cfg := &vscodeMCPConfig{
		Servers: make(map[string]vscodeMCPServer),
	}

	// Transform to VS Code env syntax - VS Code resolves ${env:VAR} at runtime.
	resolved, err := projection.EffectiveMCPServersForRoots(
		project.Config,
		project.PlaceholderEnv(),
		projection.ClientVSCode,
		project.Root,
		projection.ClientPlaceholderResolver("${env:%s}"),
		options,
	)
	if err != nil {
		return nil, err
	}

	for _, server := range resolved {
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

		cfg.Servers[server.ID] = entry
	}

	return cfg, nil
}

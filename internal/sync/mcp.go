package sync

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
)

const ghConfigDirEnv = "GH_CONFIG_DIR"
const xdgConfigHomeEnv = "XDG_CONFIG_HOME"
const xdgDataHomeEnv = "XDG_DATA_HOME"

type mcpConfig struct {
	GeneratedBy string               `json:"_generatedBy"`
	Servers     map[string]mcpServer `json:"mcpServers"`
}

type mcpServer struct {
	Type               string            `json:"type"`
	Command            string            `json:"command,omitempty"`
	Args               []string          `json:"args,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	URL                string            `json:"url,omitempty"`
	Headers            map[string]string `json:"headers,omitempty"`
	Tools              []string          `json:"tools,omitempty"`
	Enabled            *bool             `json:"enabled,omitempty"`
	ToolTimeoutSeconds int               `json:"tool_timeout_sec,omitempty"`
}

// writeMCPConfig generates the native project file shared by Claude and Muse.
func (p Policy) writeMCPConfig(sys system, root string, project *config.ProjectConfig) error {
	cfg, err := buildMCPConfig(project, p.dispatchLauncherOptions())
	if err != nil {
		return err
	}

	data, err := marshalJSONFile(cfg)
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalMCPConfigFailedFmt, err)
	}

	path := filepath.Join(root, projection.ProjectMCPPath)
	mode := os.FileMode(0o644)
	if config.IsAgentEnabled(project.Config.Agents.Muse.Enabled) {
		// Muse does not expand HTTP header placeholders. Its entries contain
		// resolved values, just as the historical private settings file did.
		mode = 0o600
		if err := protectMuseMCPOutput(root); err != nil {
			return err
		}
	}
	return writeGeneratedJSON(sys, path, data, mode)
}

// Copilot and VS Code both resolve environment placeholders at launch.
func (p Policy) buildMCPServers(project *config.ProjectConfig, client string) (map[string]mcpServer, error) {
	syntax := "${%s}"
	if client == projection.ClientVSCode {
		syntax = "${env:%s}"
	}
	resolved, err := projection.EffectiveMCPServersForRoots(
		project.Config, project.PlaceholderEnv(), client, project.Root,
		projection.ClientPlaceholderResolver(syntax), p.dispatchLauncherOptions(),
	)
	if err != nil {
		return nil, err
	}
	servers := make(map[string]mcpServer, len(resolved))
	for _, server := range resolved {
		entry := newMCPServer(server)
		if client == projection.ClientCopilot {
			entry.Tools = []string{"*"}
		}
		servers[server.ID] = entry
	}
	return servers, nil
}

// Resolution populates command and args only for stdio servers.
func newMCPServer(server projection.ResolvedMCPServer) mcpServer {
	return mcpServer{
		Type:    server.Transport,
		Command: server.Command,
		Args:    server.Args,
		Env:     server.Env,
		URL:     server.URL,
		Headers: server.Headers,
	}
}

func buildMCPConfig(project *config.ProjectConfig, options projection.DispatchLauncherOptions) (*mcpConfig, error) {
	cfg := &mcpConfig{
		GeneratedBy: projection.ProjectMCPGeneratedBy,
		Servers:     make(map[string]mcpServer),
	}

	// Claude Code documents no per-server execution timeout, only the
	// client-wide MCP_TOOL_TIMEOUT. Agent Layer deliberately leaves that global
	// value alone — changing it would alter every unrelated MCP server — so the
	// built-in server's own 40-minute guard is Claude's recovery bound.
	var resolved []projection.ResolvedMCPServer
	if config.IsAgentEnabled(project.Config.Agents.Claude.Enabled) || config.IsAgentEnabled(project.Config.Agents.ClaudeVSCode.Enabled) {
		var err error
		resolved, err = projection.EffectiveMCPServersForRoots(project.Config, project.PlaceholderEnv(), projection.ClientClaude, project.Root, projection.ClientPlaceholderResolver("${%s}"), options)
		if err != nil {
			return nil, err
		}
	}
	museEnabled := config.IsAgentEnabled(project.Config.Agents.Muse.Enabled)
	museIDs := make(map[string]bool)
	if museEnabled {
		// Muse expands stdio env at launch. Its HTTP fields cannot defer a key.
		resolve := func(name, value string) string {
			if config.IsAgentAPIKeyEnvVar(name) {
				return "${" + name + "}"
			}
			return value
		}
		museServers, err := projection.EffectiveMCPServersForRoots(project.Config, project.PlaceholderEnv(), projection.ClientMuse, project.Root, resolve, options)
		if err != nil {
			return nil, err
		}
		for _, server := range museServers {
			if server.Transport == config.TransportHTTP && server.HTTPTransport != config.HTTPTransportStreamable {
				return nil, fmt.Errorf("MCP server %q uses %s HTTP transport, which Muse does not support; set http_transport = %q or exclude muse in clients", server.ID, server.HTTPTransport, config.HTTPTransportStreamable)
			}
			if server.Transport == config.TransportHTTP {
				values := append(slices.Collect(maps.Values(server.Headers)), server.URL)
				if keys := config.ReferencedAPIKeyEnvVars(values...); len(keys) > 0 {
					return nil, fmt.Errorf("MCP server %q: Muse cannot resolve %s at runtime in HTTP URLs or headers", server.ID, strings.Join(keys, ", "))
				}
			}
			museIDs[server.ID] = true
		}
		// A single definition serves both clients for shared IDs.
		resolved = append(resolved, museServers...)
	}

	for _, server := range resolved {
		entry := newMCPServer(server)
		if museEnabled {
			enabled := museIDs[server.ID]
			entry.Enabled = &enabled
			if entry.Type == config.TransportHTTP {
				// Both native clients accept this spelling; Muse rejects "http"
				// even for disabled entries, disabling the entire MCP runtime.
				entry.Type = "streamable-http"
			}
			if enabled {
				entry.ToolTimeoutSeconds = server.ToolTimeoutSeconds
			}
		}
		if museEnabled && museIDs[server.ID] && server.Transport == config.TransportStdio {
			// Keep the projection's environment intact when adding Muse keys.
			entry.Env = maps.Clone(server.Env)
			// Muse filters these selectors from MCP subprocess inheritance. Native
			// runtime expansion preserves launch-time values, including unset fallback.
			if entry.Env == nil {
				entry.Env = make(map[string]string)
			}
			for _, key := range []string{xdgConfigHomeEnv, xdgDataHomeEnv, ghConfigDirEnv} {
				if _, explicit := entry.Env[key]; !explicit {
					entry.Env[key] = "${" + key + ":-}"
				}
			}
			if server.ID == projection.BuiltInDispatchServerID {
				dispatchEnv := append(projection.BuiltInDispatchEnvVars(), config.RequiredAPIKeyEnvVars(project.Config)...)
				for _, key := range dispatchEnv {
					fallback := ""
					if key == alenv.EnvDispatchActive {
						// Empty depth is invalid; an ordinary session starts at zero.
						fallback = "0"
					}
					entry.Env[key] = "${" + key + ":-" + fallback + "}"
				}
			}
		}
		cfg.Servers[server.ID] = entry
	}

	return cfg, nil
}

// cleanMCPConfig removes only Agent Layer's generated file once no client uses it.
func cleanMCPConfig(sys system, root string) error {
	path := filepath.Join(root, projection.ProjectMCPPath)
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil // No ownership proof; preserve user paths, including symlinks.
	}
	data, err := sys.ReadFile(path)
	if err != nil {
		return err
	}
	if !projection.IsGeneratedProjectMCP(data) {
		return nil
	}
	if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove generated project MCP configuration %s: %w", path, err)
	}
	return nil
}

// Non-Git projects need no Git executable. A marker (including a gitfile)
// requires authoritative index/ignore checks before writing resolved values.
func protectMuseMCPOutput(root string) error {
	physical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("locate Muse MCP output: %w", err)
	}
	_, found, err := projectroot.FindGitRoot(physical)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ignored, err := projectroot.IgnoredWorktreePath(ctx, root, projection.ProjectMCPPath)
	if err != nil {
		return fmt.Errorf("verify private Muse MCP output: %w", err)
	}
	if !ignored {
		return fmt.Errorf("refusing to write resolved Muse credentials to %s: the file must be untracked and gitignored in a valid worktree; remove it from Git tracking and add /.mcp.json to the project's ignore rules before syncing", filepath.Join(root, projection.ProjectMCPPath))
	}
	return nil
}

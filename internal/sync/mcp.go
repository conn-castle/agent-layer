package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envref"
	"github.com/conn-castle/agent-layer/internal/gitrepo"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
)

const projectMCPPath = ".mcp.json"

const mcpGeneratedBy = "agent-layer"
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
	Enabled            *bool             `json:"enabled,omitempty"`
	ToolTimeoutSeconds int               `json:"tool_timeout_sec,omitempty"`
}

// writeMCPConfig generates the native project file shared by Claude and Muse.
func writeMCPConfig(sys System, root string, project *config.ProjectConfig) error {
	cfg, err := buildMCPConfig(project, dispatchLauncherOptions(sys))
	if err != nil {
		return err
	}

	data, err := sys.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalMCPConfigFailedFmt, err)
	}
	data = append(data, '\n')

	path := filepath.Join(root, projectMCPPath)
	mode := os.FileMode(0o644)
	if config.IsAgentEnabled(project.Config.Agents.Muse.Enabled) {
		// Muse does not expand HTTP header placeholders. Its entries contain
		// resolved values, just as the historical private settings file did.
		mode = 0o600
		if err := protectMuseMCPOutput(root, project.Env); err != nil {
			return err
		}
	}
	if err := sys.WriteFileAtomic(path, data, mode); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}

	return nil
}

func buildMCPConfig(project *config.ProjectConfig, options projection.DispatchLauncherOptions) (*mcpConfig, error) {
	cfg := &mcpConfig{
		GeneratedBy: mcpGeneratedBy,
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
		placeholderEnv := project.PlaceholderEnv()
		musePlaceholders, err := projection.EffectiveMCPServersForRoots(project.Config, placeholderEnv, projection.ClientMuse, project.Root, projection.ClientPlaceholderResolver("${%s}"), options)
		if err != nil {
			return nil, err
		}
		museServers := make([]projection.ResolvedMCPServer, 0, len(musePlaceholders))
		for _, server := range musePlaceholders {
			if server.Transport == config.TransportHTTP && server.HTTPTransport != config.HTTPTransportStreamable {
				return nil, fmt.Errorf("MCP server %q uses %s HTTP transport, which Muse does not support; set http_transport = %q or exclude muse in clients", server.ID, server.HTTPTransport, config.HTTPTransportStreamable)
			}
			resolvedServer, resolveErr := resolveMuseServerWithoutAPIKeys(server, placeholderEnv, project.Root, options)
			if resolveErr != nil {
				return nil, resolveErr
			}
			museIDs[resolvedServer.ID] = true
			museServers = append(museServers, resolvedServer)
		}
		// Muse entries follow Claude entries, replacing shared IDs with Muse's
		// projection while keeping agent API key values out of .mcp.json.
		resolved = append(resolved, museServers...)
	}

	for _, server := range resolved {
		entry := mcpServer{
			Type:    server.Transport,
			Command: server.Command,
			Args:    server.Args,
			// Muse keys below are added to Env; keep the projection's map intact.
			Env:     maps.Clone(server.Env),
			URL:     server.URL,
			Headers: server.Headers,
		}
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
					if key == "AL_DISPATCH_ACTIVE" {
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

// resolveMuseServerWithoutAPIKeys resolves non-API-key placeholders for Muse's
// .mcp.json entry while keeping AL_*_API_KEY values off disk: stdio env keeps
// native ${AL_*_API_KEY} placeholders, stdio command/args wrap via al __mcp-exec,
// and HTTP URL/header references fail closed because Muse cannot expand them at runtime.
func resolveMuseServerWithoutAPIKeys(
	server projection.ResolvedMCPServer,
	env map[string]string,
	configRoot string,
	options projection.DispatchLauncherOptions,
) (projection.ResolvedMCPServer, error) {
	if server.ID == projection.BuiltInDispatchServerID {
		return server, nil
	}
	switch server.Transport {
	case config.TransportHTTP:
		if keys := referencedAPIKeyEnvVars(server.URL); len(keys) > 0 {
			return projection.ResolvedMCPServer{}, fmt.Errorf("mcp server %s: url references %s, which Muse cannot resolve at runtime; refuse to write agent API keys to %s", server.ID, strings.Join(keys, ", "), projectMCPPath)
		}
		url, err := config.SubstituteEnvVars(server.URL, env)
		if err != nil {
			return projection.ResolvedMCPServer{}, fmt.Errorf(messages.MCPServerURLFmt, server.ID, err)
		}
		server.URL = url
		if len(server.Headers) > 0 {
			headers := make(map[string]string, len(server.Headers))
			for _, key := range slices.Sorted(maps.Keys(server.Headers)) {
				value := server.Headers[key]
				if keys := referencedAPIKeyEnvVars(value); len(keys) > 0 {
					return projection.ResolvedMCPServer{}, fmt.Errorf("mcp server %s: header %s references %s, which Muse cannot resolve at runtime; refuse to write agent API keys to %s", server.ID, key, strings.Join(keys, ", "), projectMCPPath)
				}
				resolvedValue, err := config.SubstituteEnvVars(value, env)
				if err != nil {
					return projection.ResolvedMCPServer{}, fmt.Errorf("mcp server %s: header %s: %w", server.ID, key, err)
				}
				headers[key] = resolvedValue
			}
			server.Headers = headers
		}
		return server, nil
	case config.TransportStdio:
		if len(referencedAPIKeyEnvVars(server.Command)) > 0 || len(referencedAPIKeyEnvVars(server.Args...)) > 0 {
			wrapped, err := projection.RootedMCPExecServer(projection.ClientMuse, server.ID, configRoot, configRoot, options)
			if err != nil {
				return projection.ResolvedMCPServer{}, fmt.Errorf(messages.SyncMCPServerErrorFmt, server.ID, err)
			}
			wrapped.ToolTimeoutSeconds = server.ToolTimeoutSeconds
			forwardVars := append(projection.BuiltInDispatchEnvVars(), serverNonBuiltInPlaceholderEnvVars(server)...)
			wrapped.Env = make(map[string]string, len(forwardVars))
			for _, key := range dedupePreservingOrder(forwardVars) {
				fallback := ""
				if key == "AL_DISPATCH_ACTIVE" {
					fallback = "0"
				}
				wrapped.Env[key] = "${" + key + ":-" + fallback + "}"
			}
			return wrapped, nil
		}
		command, err := config.SubstituteEnvVars(server.Command, env)
		if err != nil {
			return projection.ResolvedMCPServer{}, fmt.Errorf(messages.MCPServerCommandFmt, server.ID, err)
		}
		server.Command = command
		if len(server.Args) > 0 {
			args := make([]string, 0, len(server.Args))
			for _, arg := range server.Args {
				resolvedArg, err := config.SubstituteEnvVars(arg, env)
				if err != nil {
					return projection.ResolvedMCPServer{}, fmt.Errorf(messages.SyncMCPServerArgFailedFmt, server.ID, err)
				}
				args = append(args, resolvedArg)
			}
			server.Args = args
		}
		if len(server.Env) > 0 {
			keepAPIKeys := func(name, value string) string {
				if config.IsAgentAPIKeyEnvVar(name) {
					return "${" + name + "}"
				}
				return value
			}
			resolvedEnv := make(map[string]string, len(server.Env))
			for _, key := range slices.Sorted(maps.Keys(server.Env)) {
				resolvedValue, err := config.SubstituteEnvVarsWith(server.Env[key], env, keepAPIKeys)
				if err != nil {
					return projection.ResolvedMCPServer{}, fmt.Errorf(messages.MCPServerEnvFmt, server.ID, key, err)
				}
				resolvedEnv[key] = resolvedValue
			}
			server.Env = resolvedEnv
		}
		return server, nil
	default:
		return server, nil
	}
}

func referencedAPIKeyEnvVars(values ...string) []string {
	var found []string
	for _, value := range values {
		for _, name := range envref.Names(value) {
			if config.IsAgentAPIKeyEnvVar(name) && !slices.Contains(found, name) {
				found = append(found, name)
			}
		}
	}
	slices.Sort(found)
	return found
}

func serverNonBuiltInPlaceholderEnvVars(server projection.ResolvedMCPServer) []string {
	var found []string
	collect := func(value string) {
		for _, name := range envref.Names(value) {
			if !config.IsBuiltInEnvVar(name) && !slices.Contains(found, name) {
				found = append(found, name)
			}
		}
	}
	collect(server.Command)
	for _, arg := range server.Args {
		collect(arg)
	}
	for _, key := range slices.Sorted(maps.Keys(server.Env)) {
		collect(server.Env[key])
	}
	collect(server.URL)
	for _, key := range slices.Sorted(maps.Keys(server.Headers)) {
		collect(server.Headers[key])
	}
	slices.Sort(found)
	return found
}

// cleanMCPConfig removes only Agent Layer's generated file once no client uses it.
func cleanMCPConfig(sys System, root string) error {
	path := filepath.Join(root, projectMCPPath)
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
	var document struct {
		GeneratedBy string `json:"_generatedBy"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil //nolint:nilerr // Unparseable content is not ownership proof; preserve user data.
	}
	if document.GeneratedBy != mcpGeneratedBy {
		return nil
	}
	if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove generated project MCP configuration %s: %w", path, err)
	}
	return nil
}

// Non-Git projects need no Git executable. A marker (including a gitfile)
// requires authoritative index/ignore checks before writing resolved values.
func protectMuseMCPOutput(root string, env map[string]string) error {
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
	runner, err := gitrepo.NewRunner(env)
	if err != nil {
		return fmt.Errorf("verify private Muse MCP output: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ignored, err := runner.IgnoredWorktreePath(ctx, root, projectMCPPath)
	if err != nil {
		return fmt.Errorf("verify private Muse MCP output: %w", err)
	}
	if !ignored {
		return fmt.Errorf("refusing to write resolved Muse credentials to %s: the file must be untracked and gitignored in a valid worktree; remove it from Git tracking and add /.mcp.json to the project's ignore rules before syncing", filepath.Join(root, projectMCPPath))
	}
	return nil
}

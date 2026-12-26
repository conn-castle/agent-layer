package sync

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
)

const (
	grokMCPServersKey       = "mcp_servers"
	grokGeneratedMarker     = "# " + projection.GeneratedFileMarker + "\n"
	grokLegacyGeneratedLine = "# " + projection.GeneratedFileMarker + " — MAY CONTAIN SECRETS\n"
	grokHeader              = grokGeneratedMarker + `# MAY CONTAIN SECRETS. This file is gitignored; do not commit or share it.
# Source: .agent-layer/config.toml
# Regenerate: al sync

`
)

// writeGrokConfig generates .grok/config.toml for Grok Build CLI.
func writeGrokConfig(sys System, root string, project *config.ProjectConfig) error {
	content, err := buildGrokConfig(project, dispatchLauncherOptions(sys))
	if err != nil {
		return err
	}

	grokDir := filepath.Join(root, ".grok")
	if err := ensureGrokConfigTarget(sys, grokDir, filepath.Join(root, filepath.FromSlash(projection.GrokConfigPath))); err != nil {
		return err
	}
	if err := sys.MkdirAll(grokDir, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, grokDir, err)
	}

	path := filepath.Join(root, filepath.FromSlash(projection.GrokConfigPath))
	if err := sys.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}

	return nil
}

func ensureGrokConfigTarget(sys System, grokDir, path string) error {
	if _, err := validateGrokConfigDirectory(sys, grokDir); err != nil {
		return err
	}

	exists, err := validateGrokConfigFile(sys, path)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	existing, err := sys.ReadFile(path)
	if err != nil {
		return fmt.Errorf(messages.SyncReadFailedFmt, path, err)
	}
	if !grokConfigIsManaged(existing) {
		return fmt.Errorf(messages.SyncGrokConfigOwnershipConflictFmt, path)
	}
	return nil
}

func validateGrokConfigDirectory(sys System, path string) (bool, error) {
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, fmt.Errorf(messages.SyncGrokConfigDirConflictFmt, path)
	}
	return true, nil
}

func validateGrokConfigFile(sys System, path string) (bool, error) {
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, fmt.Errorf(messages.SyncGrokConfigTargetConflictFmt, path)
	}
	return true, nil
}

func grokConfigIsManaged(data []byte) bool {
	return bytes.HasPrefix(data, []byte(grokGeneratedMarker)) ||
		bytes.HasPrefix(data, []byte(grokLegacyGeneratedLine))
}

func buildGrokConfig(project *config.ProjectConfig, options projection.DispatchLauncherOptions) (string, error) {
	var builder strings.Builder
	builder.WriteString(grokHeader)

	// Grok project passthrough is validated as plugin-only before sync.
	agentSpecific := project.Config.Agents.Grok.AgentSpecific
	if len(agentSpecific) > 0 {
		var buf bytes.Buffer
		encoder := toml.NewEncoder(&buf)
		if err := encoder.Encode(agentSpecific); err != nil {
			return "", fmt.Errorf("failed to encode agents.grok.agent_specific: %w", err)
		}
		encoded := strings.TrimSpace(buf.String())
		if encoded != "" {
			builder.WriteString(encoded)
			builder.WriteString("\n\n")
		}
	}

	writeGrokPermission(&builder, project)

	resolved, err := projection.EffectiveMCPServersForRoots(
		project.Config,
		project.PlaceholderEnv(),
		projection.ClientGrok,
		project.Root,
		projection.ClientPlaceholderResolver("${%s}"),
		options,
	)
	if err != nil {
		return "", err
	}

	for i, server := range resolved {
		if i > 0 {
			builder.WriteString("\n")
		}
		fmt.Fprintf(&builder, "[%s.%q]\n", grokMCPServersKey, server.ID)
		switch server.Transport {
		case config.TransportHTTP:
			writeGrokHTTPServer(&builder, server)
		case config.TransportStdio:
			writeGrokStdioServer(&builder, server)
		default:
			return "", fmt.Errorf(messages.MCPServerUnsupportedTransportFmt, server.ID, server.Transport)
		}
	}

	// Grok also imports root .mcp.json. A full native definition is required
	// for enabled=false to override that fallback; a bare flag is ignored.
	excluded := projection.RootMCPExclusions(project.Config, projection.ClientGrok)
	if len(excluded) > 0 {
		// Masks need valid native definitions, not Muse's resolved credentials.
		// Keep the same placeholder projection used by selected Grok servers.
		shared := make(map[string]projection.ResolvedMCPServer)
		var clients []string
		if config.IsAgentEnabled(project.Config.Agents.Muse.Enabled) {
			clients = append(clients, projection.ClientMuse)
		}
		if config.IsAgentEnabled(project.Config.Agents.Claude.Enabled) || config.IsAgentEnabled(project.Config.Agents.ClaudeVSCode.Enabled) {
			clients = append(clients, projection.ClientClaude)
		}
		for _, client := range clients {
			servers, err := projection.EffectiveMCPServersForRoots(project.Config, project.PlaceholderEnv(), client, project.Root, projection.ClientPlaceholderResolver("${%s}"), options)
			if err != nil {
				return "", err
			}
			for _, server := range servers {
				shared[server.ID] = server
			}
		}
		for _, id := range excluded {
			server := shared[id]
			fmt.Fprintf(&builder, "\n[%s.%q]\nenabled = false\n", grokMCPServersKey, id)
			if server.Transport == config.TransportHTTP {
				writeGrokHTTPServer(&builder, server)
			} else {
				writeGrokStdioServer(&builder, server)
			}
		}
	}
	return builder.String(), nil
}

func writeGrokHTTPServer(builder *strings.Builder, server projection.ResolvedMCPServer) {
	fmt.Fprintf(builder, "url = %q\n", server.URL)
	if server.HTTPTransport == "sse" {
		builder.WriteString("type = \"sse\"\n")
	}
	if len(server.Headers) > 0 {
		fmt.Fprintf(builder, "headers = %s\n", tomlInlineTable(server.Headers))
	}
}

func writeGrokStdioServer(builder *strings.Builder, server projection.ResolvedMCPServer) {
	fmt.Fprintf(builder, "command = %q\n", server.Command)
	if len(server.Args) > 0 {
		fmt.Fprintf(builder, "args = %s\n", tomlStringArray(server.Args))
	}
	if len(server.Env) > 0 {
		fmt.Fprintf(builder, "env = %s\n", tomlInlineTable(server.Env))
	}
	if server.ToolTimeoutSeconds > 0 {
		fmt.Fprintf(builder, "tool_timeout_sec = %d\n", server.ToolTimeoutSeconds)
	}
}

func writeGrokPermission(builder *strings.Builder, project *config.ProjectConfig) {
	rules := projection.GrokAllowRules(
		project.Config,
		project.CommandsAllow,
		projection.EffectiveServerIDs(project.Config, projection.ClientGrok),
	)
	if len(rules) == 0 {
		return
	}
	builder.WriteString("[permission]\n")
	fmt.Fprintf(builder, "allow = %s\n\n", tomlStringArray(rules))
}

// cleanGrokOutputs removes Grok artifacts generated by previous syncs.
// Call this when agents.grok is disabled so stale config does not persist.
func cleanGrokOutputs(sys System, root string) error {
	grokDir := filepath.Join(root, ".grok")
	exists, err := validateGrokConfigDirectory(sys, grokDir)
	if err != nil {
		return err
	}
	if !exists {
		return cleanGrokChimeHook(sys, root)
	}

	path := filepath.Join(root, filepath.FromSlash(projection.GrokConfigPath))
	exists, err = validateGrokConfigFile(sys, path)
	if err != nil {
		return err
	}
	if exists {
		data, readErr := sys.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf(messages.SyncReadFailedFmt, path, readErr)
		}
		if grokConfigIsManaged(data) {
			if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf(messages.SyncRemoveFailedFmt, path, err)
			}
		}
	}
	return cleanGrokChimeHook(sys, root)
}

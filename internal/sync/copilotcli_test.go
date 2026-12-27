package sync

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projection"
)

func TestBuildCopilotMCPConfigStdio(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "ripgrep",
						Enabled:   &enabled,
						Clients:   []string{"copilot"},
						Transport: "stdio",
						Command:   "npx",
						Args:      []string{"-y", "mcp-ripgrep@0.4.0"},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	cfg, err := buildCopilotMCPConfig(project, projection.DispatchLauncherOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	entry, ok := cfg.Servers["ripgrep"]
	if !ok {
		t.Fatalf("expected ripgrep server entry")
	}
	if entry.Type != "stdio" {
		t.Fatalf("expected type stdio, got %q", entry.Type)
	}
	if entry.Command != "npx" {
		t.Fatalf("expected command npx, got %q", entry.Command)
	}
	if len(entry.Args) != 2 || entry.Args[0] != "-y" {
		t.Fatalf("unexpected args: %v", entry.Args)
	}
	if len(entry.Tools) != 1 || entry.Tools[0] != "*" {
		t.Fatalf("expected tools [\"*\"], got %v", entry.Tools)
	}
}

func TestBuildCopilotMCPConfigHTTP(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "example",
						Enabled:   &enabled,
						Clients:   []string{"copilot"},
						Transport: "http",
						URL:       "https://example.com/mcp",
						Headers:   map[string]string{"Authorization": "Bearer ${AL_TOKEN}"},
					},
				},
			},
		},
		Env: map[string]string{"AL_TOKEN": "secret"},
	}

	cfg, err := buildCopilotMCPConfig(project, projection.DispatchLauncherOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	entry, ok := cfg.Servers["example"]
	if !ok {
		t.Fatalf("expected example server entry")
	}
	if entry.Type != "http" {
		t.Fatalf("expected type http, got %q", entry.Type)
	}
	if entry.URL != "https://example.com/mcp" {
		t.Fatalf("expected URL, got %q", entry.URL)
	}
	if entry.Headers["Authorization"] != "Bearer ${AL_TOKEN}" {
		t.Fatalf("expected raw placeholder in headers, got %q", entry.Headers["Authorization"])
	}
}

func TestBuildCopilotMCPConfigExcludesOtherClients(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "claude-only",
						Enabled:   &enabled,
						Clients:   []string{"claude"},
						Transport: "stdio",
						Command:   "tool",
					},
				},
			},
		},
		Env: map[string]string{},
	}

	cfg, err := buildCopilotMCPConfig(project, projection.DispatchLauncherOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(cfg.Servers) != 0 {
		t.Fatalf("expected no servers for copilot, got %d", len(cfg.Servers))
	}
}

func TestWriteCopilotMCPConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "test",
						Enabled:   &enabled,
						Transport: "stdio",
						Command:   "test-tool",
					},
				},
			},
		},
		Env: map[string]string{},
	}

	sys := &RealSystem{}
	if err := writeCopilotMCPConfig(sys, root, project); err != nil {
		t.Fatalf("writeCopilotMCPConfig error: %v", err)
	}

	path := filepath.Join(root, ".copilot", "mcp-config.json")
	data, err := os.ReadFile(path) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("failed to read generated file: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	servers, ok := result["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("expected mcpServers object, got %T", result["mcpServers"])
	}
	if _, ok := servers["test"]; !ok {
		t.Fatalf("expected test server in mcpServers")
	}
}

func TestWriteCopilotMCPConfigEmptyServersKeepsTopLevelKey(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := &config.ProjectConfig{
		Config: config.Config{
			MCP: config.MCPConfig{},
		},
		Env: map[string]string{},
	}

	if err := writeCopilotMCPConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCopilotMCPConfig error: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(root, ".copilot", "mcp-config.json")) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("failed to read generated file: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	servers, ok := result["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("expected mcpServers object, got %T", result["mcpServers"])
	}
	if len(servers) != 0 {
		t.Fatalf("expected no servers, got %d", len(servers))
	}
}

func TestCopilotMCPSymlinkedDirectory(t *testing.T) {
	t.Parallel()
	root, project := loadSyncFixtureProject(t)
	outside := t.TempDir()
	path := filepath.Join(outside, "mcp-config.json")
	require.NoError(t, os.Symlink(outside, filepath.Join(root, ".copilot")))

	project.Config.Agents.CopilotCLI.Enabled = new(false)
	_, err := RunWithProject(RealSystem{}, root, project)
	require.NoError(t, err)
	require.NoFileExists(t, path)

	const original = `{"mcpServers":{"personal":{}}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	_, err = RunWithProject(RealSystem{}, root, project)
	require.NoError(t, err)
	require.Equal(t, original, readTestFile(t, path))

	project.Config.Agents.CopilotCLI.Enabled = new(true)
	_, err = RunWithProject(RealSystem{}, root, project)
	require.ErrorContains(t, err, ".copilot")
	require.Equal(t, original, readTestFile(t, path))
}

func TestCleanCopilotOutputs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sys := RealSystem{}
	copilotDir := filepath.Join(root, ".copilot")
	path := filepath.Join(copilotDir, "mcp-config.json")

	require.NoError(t, cleanCopilotOutputs(sys, root))
	require.NoDirExists(t, copilotDir)

	require.NoError(t, os.Mkdir(copilotDir, 0o700))
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
	require.NoError(t, cleanCopilotOutputs(sys, root))
	require.NoFileExists(t, path)
	require.NoError(t, cleanCopilotOutputs(sys, root))
}

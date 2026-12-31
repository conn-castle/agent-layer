package sync

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
)

// VS Code resolves ${env:VAR} at runtime, so secrets stay out of the file.
func TestWriteVSCodeMCPConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := mcpProject(map[string]string{"TOKEN": "abc", "KEY": "123"},
		config.MCPServer{ID: "http", Transport: "http", URL: "https://example.com?token=${TOKEN}", Headers: map[string]string{"X-Token": "${TOKEN}"}},
		config.MCPServer{
			ID: "stdio", Transport: "stdio", Command: "tool-${TOKEN}", Args: []string{"--flag", "${KEY}"},
			Env: map[string]string{"API_KEY": "${KEY}"},
		},
	)
	require.NoError(t, writeVSCodeMCPConfig(RealSystem{}, root, project))
	require.JSONEq(t, `{"servers":{
		"http":{"type":"http","url":"https://example.com?token=${env:TOKEN}","headers":{"X-Token":"${env:TOKEN}"}},
		"stdio":{"type":"stdio","command":"tool-${env:TOKEN}","args":["--flag","${env:KEY}"],"env":{"API_KEY":"${env:KEY}"}}
	}}`, readTestFile(t, filepath.Join(root, ".vscode", "mcp.json")))
}

func TestWriteVSCodeMCPConfigMissingEnv(t *testing.T) {
	t.Parallel()
	project := mcpProject(nil, config.MCPServer{ID: "example", Transport: "http", URL: "https://example.com?token=${AL_SYNC_TEST_TOKEN}"})
	require.ErrorContains(t, writeVSCodeMCPConfig(RealSystem{}, t.TempDir(), project), "AL_SYNC_TEST_TOKEN")
}

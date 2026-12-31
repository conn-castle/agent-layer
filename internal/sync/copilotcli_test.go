package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
)

func TestWriteCopilotMCPConfig(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		project *config.ProjectConfig
		want    string
	}{
		"stdio": {
			project: mcpProject(nil, config.MCPServer{ID: "ripgrep", Clients: []string{"copilot"}, Transport: "stdio", Command: "npx", Args: []string{"-y", "mcp-ripgrep@0.4.0"}}),
			want:    `{"mcpServers":{"ripgrep":{"type":"stdio","command":"npx","args":["-y","mcp-ripgrep@0.4.0"],"tools":["*"]}}}`,
		},
		"http keeps header placeholders": {
			project: mcpProject(map[string]string{"AL_TOKEN": "secret"}, config.MCPServer{
				ID: "example", Clients: []string{"copilot"}, Transport: "http", URL: "https://example.com/mcp",
				Headers: map[string]string{"Authorization": "Bearer ${AL_TOKEN}"},
			}),
			want: `{"mcpServers":{"example":{"type":"http","url":"https://example.com/mcp","headers":{"Authorization":"Bearer ${AL_TOKEN}"},"tools":["*"]}}}`,
		},
		"server for every client": {
			project: mcpProject(nil, config.MCPServer{ID: "test", Transport: "stdio", Command: "test-tool"}),
			want:    `{"mcpServers":{"test":{"type":"stdio","command":"test-tool","tools":["*"]}}}`,
		},
		"other clients excluded": {
			project: mcpProject(nil, config.MCPServer{ID: "claude-only", Clients: []string{"claude"}, Transport: "stdio", Command: "tool"}),
			want:    `{"mcpServers":{}}`,
		},
		"no servers keeps top-level key": {project: mcpProject(nil), want: `{"mcpServers":{}}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			require.NoError(t, writeCopilotMCPConfig(RealSystem{}, root, tc.project))
			require.JSONEq(t, tc.want, readTestFile(t, filepath.Join(root, ".copilot", "mcp-config.json")))
		})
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

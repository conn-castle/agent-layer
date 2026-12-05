package wizard

import (
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestLoadDefaultMCPServers(t *testing.T) {
	defaults, err := loadDefaultMCPServers()
	require.NoError(t, err)
	assert.NotEmpty(t, defaults)

	// Check for expected defaults
	ids := make(map[string]bool)
	for _, s := range defaults {
		ids[s.ID] = true
	}
	assert.True(t, ids["context7"])
	assert.True(t, ids["tavily"])
	assert.True(t, ids["fetch"])
	assert.True(t, ids["playwright"])
	assert.True(t, ids["parallel-web"])
	// ripgrep and filesystem were removed from the catalog: ordinary CLI-backed
	// tools belong in CLI command-based skills, not MCP servers.
	assert.False(t, ids["ripgrep"])
	assert.False(t, ids["filesystem"])
}

func TestAvailableMCPDefaultsParallelDefinition(t *testing.T) {
	isParallel := func(entry DefaultMCPServer) bool { return entry.ID == "parallel-web" }
	defaults, err := loadDefaultMCPServers()
	require.NoError(t, err)
	index := slices.IndexFunc(defaults, isParallel)
	require.NotEqual(t, -1, index)
	require.NotNil(t, defaults[index].exactPreset)
	preset := *defaults[index].exactPreset

	for _, tc := range []struct {
		name      string
		clients   []string
		command   string
		args      []string
		env       map[string]string
		available bool
	}{
		{name: "omitted clients", available: true},
		{name: "empty clients", clients: []string{}, available: true},
		{name: "explicit client restriction", clients: []string{"codex"}},
		{name: "stdio fields from lenient HTTP load", command: "ignored", args: []string{"ignored"}, env: map[string]string{"DUMMY": "ignored"}, available: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configured := preset
			configured.Clients = tc.clients
			configured.Command = tc.command
			configured.Args = tc.args
			configured.Env = tc.env
			available := availableMCPDefaults(defaults, []config.MCPServer{configured})
			assert.Equal(t, tc.available, slices.ContainsFunc(available, isParallel))
		})
	}
}

func TestLoadDefaultMCPServersReadError(t *testing.T) {
	original := templates.ReadFunc
	templates.ReadFunc = func(path string) ([]byte, error) {
		return nil, errors.New("mock read error")
	}
	t.Cleanup(func() { templates.ReadFunc = original })

	_, err := loadDefaultMCPServers()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "mcp-catalog.toml")
}

func TestLoadDefaultMCPServersNoServers(t *testing.T) {
	original := templates.ReadFunc
	templates.ReadFunc = func(path string) ([]byte, error) {
		if path == "mcp-catalog.toml" {
			// Return a syntactically valid catalog file with no [[mcp.servers]] entries.
			return []byte("# empty catalog\n[mcp]\n"), nil
		}
		return original(path)
	}
	t.Cleanup(func() { templates.ReadFunc = original })

	_, err := loadDefaultMCPServers()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "mcp-catalog.toml contains no MCP servers")
}

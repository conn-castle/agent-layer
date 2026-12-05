package wizard

import (
	"os"
	"path/filepath"
	"testing"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
)

// TestParallelCatalogWorkflow exercises installation, interactive catalog selection,
// native client projection, and disabling through the same wizard path.
func TestParallelCatalogWorkflow(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	require.NoError(t, install.Run(root, install.Options{System: install.RealSystem{}}))
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	readConfig := func() config.Config {
		data, err := os.ReadFile(configPath)
		require.NoError(t, err)
		parsed, err := config.ParseConfig(data, configPath)
		require.NoError(t, err)
		return *parsed
	}
	require.Empty(t, readConfig().MCP.Servers, "fresh installs must not add servers")
	defaults := catalogTestDefaults(t)
	found := false
	for _, server := range defaults {
		if server.ID == "parallel" {
			found = true
			require.Empty(t, server.RequiredEnv, "keyless entry must not prompt for credentials")
		}
	}
	require.True(t, found)
	selected := []string{}
	ui := &MockUI{
		NoteFunc:   func(string, string) error { return nil },
		SelectFunc: func(string, []string, *string) error { return nil },
		ConfirmFunc: func(title string, value *bool) error {
			*value = title == messages.WizardApplyChangesPrompt
			return nil
		},
		MultiSelectFunc: func(title string, options []string, value *[]string) error {
			switch title {
			case messages.WizardEnableAgentsTitle:
				*value = []string{"claude", "codex", "vscode"}
			case messages.WizardEnableDefaultMCPServersTitle:
				require.Contains(t, options, "parallel")
				*value = selected
			}
			return nil
		},
		SecretInputFunc: func(string, *string) error {
			t.Fatal("keyless catalog selection requested a secret")
			return nil
		},
	}
	require.NoError(t, Run(root, ui, alsync.RunContext, ""))
	require.Empty(t, readConfig().MCP.Servers, "leaving the option unchecked must preserve defaults")
	selected = []string{"parallel"}
	require.NoError(t, Run(root, ui, alsync.RunContext, ""))
	servers := readConfig().MCP.Servers
	require.Len(t, servers, 1)
	assert.Equal(t, "parallel", servers[0].ID)
	require.NotNil(t, servers[0].Enabled)
	assert.True(t, *servers[0].Enabled)
	for _, path := range []string{".mcp.json", ".vscode/mcp.json", ".codex/config.toml"} {
		data, err := os.ReadFile(filepath.Join(root, path))
		require.NoError(t, err)
		assert.Contains(t, string(data), "https://mcp.parallel.ai/mcp?tools=web_search,web_fetch")
		assert.Contains(t, string(data), "User-Agent")
		assert.Contains(t, string(data), "agent-layer")
		assert.NotContains(t, string(data), "Authorization")
	}
	// Parse the generated Codex configuration, not just the catalog input.
	data, err := os.ReadFile(filepath.Join(root, ".codex/config.toml"))
	require.NoError(t, err)
	var output struct {
		Servers map[string]struct {
			URL     string            `toml:"url"`
			Headers map[string]string `toml:"http_headers"`
		} `toml:"mcp_servers"`
	}
	require.NoError(t, toml.Unmarshal(data, &output))
	assert.Equal(t, "https://mcp.parallel.ai/mcp?tools=web_search,web_fetch", output.Servers["parallel"].URL)
	assert.Equal(t, map[string]string{"User-Agent": "agent-layer"}, output.Servers["parallel"].Headers)
	selected = nil
	require.NoError(t, Run(root, ui, alsync.RunContext, ""))
	servers = readConfig().MCP.Servers
	require.Len(t, servers, 1)
	assert.False(t, *servers[0].Enabled, "disabling must preserve the entry")
	for _, path := range []string{".mcp.json", ".vscode/mcp.json", ".codex/config.toml"} {
		data, err := os.ReadFile(filepath.Join(root, path))
		require.NoError(t, err)
		assert.NotContains(t, string(data), "mcp.parallel.ai")
	}
}

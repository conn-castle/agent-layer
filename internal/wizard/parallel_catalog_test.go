package wizard

import (
	"encoding/json"
	"fmt"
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
	const catalogID = "parallel-web"
	const endpoint = "https://mcp.parallel.ai/mcp?tools=web_search,web_fetch"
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
		if server.ID == catalogID {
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
				require.Contains(t, options, catalogID)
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
	selected = []string{catalogID}
	require.NoError(t, Run(root, ui, alsync.RunContext, ""))
	servers := readConfig().MCP.Servers
	require.Len(t, servers, 1)
	assert.Equal(t, catalogID, servers[0].ID)
	require.NotNil(t, servers[0].Enabled)
	assert.True(t, *servers[0].Enabled)
	readOutput := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, path))
		require.NoError(t, err)
		return data
	}
	type httpServer struct {
		Type    string            `json:"type"`
		URL     string            `json:"url" toml:"url"`
		Headers map[string]string `json:"headers" toml:"http_headers"`
	}
	readJSONServers := func(path, key string) map[string]httpServer {
		t.Helper()
		var doc map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(readOutput(path), &doc))
		var entries map[string]httpServer
		require.NoError(t, json.Unmarshal(doc[key], &entries))
		return entries
	}
	readCodexServers := func() map[string]httpServer {
		t.Helper()
		var doc struct {
			Servers map[string]httpServer `toml:"mcp_servers"`
		}
		require.NoError(t, toml.Unmarshal(readOutput(".codex/config.toml"), &doc))
		return doc.Servers
	}
	headers := map[string]string{"User-Agent": "agent-layer"}
	assert.Equal(t, httpServer{Type: "http", URL: endpoint, Headers: headers}, readJSONServers(".mcp.json", "mcpServers")[catalogID])
	assert.Equal(t, httpServer{Type: "http", URL: endpoint, Headers: headers}, readJSONServers(".vscode/mcp.json", "servers")[catalogID])
	assert.Equal(t, httpServer{URL: endpoint, Headers: headers}, readCodexServers()[catalogID])
	selected = nil
	require.NoError(t, Run(root, ui, alsync.RunContext, ""))
	servers = readConfig().MCP.Servers
	require.Len(t, servers, 1)
	require.NotNil(t, servers[0].Enabled)
	assert.False(t, *servers[0].Enabled, "disabling must preserve the entry")
	assert.NotContains(t, readJSONServers(".mcp.json", "mcpServers"), catalogID)
	assert.NotContains(t, readJSONServers(".vscode/mcp.json", "servers"), catalogID)
	assert.NotContains(t, readCodexServers(), catalogID)
}

// TestParallelCustomServerSavedAnswers keeps existing custom definitions on
// the same prompt, even if their ID is shared by the hosted preset.
func TestParallelCustomServerSavedAnswers(t *testing.T) {
	const custom = `
[[mcp.servers]]
id = %q
enabled = true
transport = "http"
http_transport = "streamable"
url = "https://custom.example.invalid/parallel"
headers = { "X-User-Header" = "dummy" }
`
	const sibling = `
[[mcp.servers]]
id = "custom-local"
enabled = false
transport = "stdio"
command = "dummy-server"
args = ["--custom"]
`
	const customHeaders = `
[[mcp.servers]]
id = "parallel-web"
enabled = false
transport = "http"
http_transport = "streamable"
url = "https://mcp.parallel.ai/mcp?tools=web_search,web_fetch"
headers = { "User-Agent" = "custom-client" }
`
	for _, tc := range []struct{ name, id, definition string }{
		{name: "parallel alone", id: "parallel", definition: fmt.Sprintf(custom, "parallel")},
		{name: "parallel with another custom server", id: "parallel", definition: fmt.Sprintf(custom, "parallel") + sibling},
		{name: "parallel-web alone", id: "parallel-web", definition: fmt.Sprintf(custom, "parallel-web")},
		{name: "parallel-web with another custom server", id: "parallel-web", definition: fmt.Sprintf(custom, "parallel-web") + sibling},
		{name: "same endpoint with custom headers", id: "parallel-web", definition: customHeaders},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			require.NoError(t, install.Run(root, install.Options{System: install.RealSystem{}}))
			configPath := filepath.Join(root, ".agent-layer", "config.toml")
			before := []byte(basicAgentConfig() + tc.definition)
			require.NoError(t, os.WriteFile(configPath, before, 0o600))
			want, err := config.ParseConfig(before, configPath)
			require.NoError(t, err)
			var kept []string
			for _, server := range want.MCP.Servers {
				if config.IsAgentEnabled(server.Enabled) {
					kept = append(kept, server.ID)
				}
			}
			approval, ok := approvalModeLabelForValue(config.ApprovalModeNone)
			require.True(t, ok)
			answers := scriptedAnswers{
				Select: map[string]string{
					messages.WizardApprovalModeTitle:   approval,
					messages.WizardInstructionSetTitle: messages.WizardInstructionSetNone,
				},
				MultiSelect: map[string][]string{
					messages.WizardEnableAgentsTitle:            {},
					messages.WizardGitTrackingTitle:             {},
					messages.WizardEnableCLISkillsTitle:         {},
					messages.WizardEnableDefaultMCPServersTitle: {},
					messages.WizardKeepCustomMCPServersTitle:    kept,
				},
				Confirm: map[string]bool{
					messages.WizardEnableWarningsPrompt: false,
					messages.WizardApplyChangesPrompt:   true,
				},
			}
			data, err := json.Marshal(answers)
			require.NoError(t, err)
			path := filepath.Join(root, "answers.json")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			ui, err := NewScriptedUIFromFile(path)
			require.NoError(t, err)
			require.NoError(t, Run(root, ui, alsync.RunContext, ""))
			data, err = os.ReadFile(configPath)
			require.NoError(t, err)
			got, err := config.ParseConfig(data, configPath)
			require.NoError(t, err)
			assert.Equal(t, want.MCP.Servers, got.MCP.Servers)
			if tc.id == "parallel-web" {
				answers.MultiSelect[messages.WizardEnableDefaultMCPServersTitle] = []string{tc.id}
				ui = &ScriptedUI{answers: answers, used: map[string]struct{}{}}
				require.ErrorContains(t, Run(root, ui, alsync.RunContext, ""), "is not one of")
				after, err := os.ReadFile(configPath)
				require.NoError(t, err)
				assert.Equal(t, data, after, "an occupied preset cannot change the custom entry")
			}
		})
	}
}

package wizard

import (
	"fmt"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// catalogTestDefaults returns a stable set of default catalog ids parsed from the embedded catalog.
func catalogTestDefaults(t *testing.T) []DefaultMCPServer {
	t.Helper()
	defaults, err := loadDefaultMCPServers()
	require.NoError(t, err)
	require.NotEmpty(t, defaults)
	return defaults
}

// TestPatchConfig_Catalog covers toggling a default-catalog server. Disabling keeps
// an existing block, customizations included, with enabled = false.
func TestPatchConfig_Catalog(t *testing.T) {
	defaults := catalogTestDefaults(t)
	const stdioServer = "enabled = true\ntransport = \"stdio\"\ncommand = \"npx\"\n"
	const customized = `enabled = true
transport = "stdio"
command = "/opt/custom/context7"
args = ["--my-flag", "--enterprise"]
env = { CONTEXT7_API_KEY = "${AL_CONTEXT7_API_KEY}" }
`
	const disabledWithEnv = "enabled = false\ntransport = \"stdio\"\ncommand = \"npx\"\n[mcp.servers.env]\nTOKEN = \"keep\"\n"
	// Lenient legacy state: two blocks share one default id and must collapse.
	duplicates := []string{
		"enabled = false\ntransport = \"stdio\"\ncommand = \"npx\"\n",
		"enabled = true\ntransport = \"stdio\"\ncommand = \"/usr/local/bin/context7-alt\"\n",
	}

	for _, tc := range []struct {
		name      string
		id        string
		blocks    []string // current server bodies for id
		untouched bool     // the MCP step never ran, as for programmatic callers
		crlf      bool
		enable    bool
		want      []string
	}{
		{name: "enable inserts block from catalog", id: defaults[0].ID, enable: true, want: []string{"enabled = true"}},
		{name: "disable in place", id: defaults[0].ID, blocks: []string{stdioServer}},
		{name: "disable keeps customized default", id: "context7", blocks: []string{customized}, want: []string{"/opt/custom/context7", "--enterprise"}},
		{name: "disable without transport", id: "context7", blocks: []string{"enabled = true\ncommand = \"npx\"\n"}},
		{name: "untouched preserves block", id: defaults[0].ID, blocks: []string{disabledWithEnv}, untouched: true, crlf: true},
		{name: "disable collapses duplicates", id: "context7", blocks: duplicates},
		{name: "enable collapses duplicates", id: "context7", blocks: duplicates, enable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idLine := fmt.Sprintf("id = %q", tc.id)
			content := "[mcp]\n"
			for _, block := range tc.blocks {
				content += "\n[[mcp.servers]]\n" + idLine + "\n" + block
			}
			if tc.crlf {
				content = strings.ReplaceAll(content, "\n", "\r\n")
			}
			choices := NewChoices()
			choices.DefaultMCPServers = defaults
			choices.EnabledMCPServersTouched = !tc.untouched
			choices.EnabledMCPServers = map[string]bool{tc.id: tc.enable}

			out, err := PatchConfig(content, choices)
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(out, idLine), "exactly one block must remain")
			assert.Equal(t, tc.enable, mcpServerEnabled(t, out, tc.id))
			for _, want := range tc.want {
				assert.Contains(t, out, want)
			}
		})
	}
}

// TestPatchConfig_Catalog_PreservesCustomServerThroughEnableDisable confirms
// that user-defined non-catalog server blocks survive enable and disable
// wizard passes (their id is outside the catalog, so prune does not apply).
func TestPatchConfig_Catalog_PreservesCustomServerThroughEnableDisable(t *testing.T) {
	defaults := catalogTestDefaults(t)
	const catalog = `[["mcp".'servers']]
id = """
context\u0037"""`
	const custom = `[[mcp . servers]] # local
id = """
my\u002dcustom-server"""`
	const unrelated = `[["mcp.servers"]]
id = "my-custom-server"
enabled = true`
	const content = catalog + `
transport = "stdio"
command = "npx"
[mcp.servers.env]
TOKEN = "keep"

` + custom + `
enabled = true
transport = "stdio"
command = "my-custom-cli"
env = {
  enabled = "keep"
}

` + unrelated

	for _, tc := range []struct{ enableDefault, disableCustom bool }{
		{enableDefault: true, disableCustom: true},
		{enableDefault: false, disableCustom: false},
	} {
		choices := NewChoices()
		choices.DefaultMCPServers = defaults
		choices.EnabledMCPServersTouched = true
		choices.EnabledMCPServers["context7"] = tc.enableDefault
		choices.CustomMCPServersTouched = tc.disableCustom
		choices.CustomMCPServersEnabled["my-custom-server"] = false

		out, err := PatchConfig(content, choices)
		require.NoError(t, err)
		var cfg config.Config
		require.NoError(t, toml.Unmarshal([]byte(out), &cfg))
		require.Len(t, cfg.MCP.Servers, 2)
		first, second := cfg.MCP.Servers[0], cfg.MCP.Servers[1]
		assert.Equal(t, "context7", first.ID)
		assert.Equal(t, "my-custom-server", second.ID)
		assert.Equal(t, &tc.enableDefault, first.Enabled)
		keepCustom := !tc.disableCustom
		assert.Equal(t, &keepCustom, second.Enabled)
		assert.Equal(t, "keep", first.Env["TOKEN"])
		assert.Equal(t, "keep", second.Env["enabled"])
		for _, original := range []string{catalog, custom, unrelated, `command = "my-custom-cli"`} {
			assert.Contains(t, out, original)
		}
		again, err := PatchConfig(out, choices)
		require.NoError(t, err)
		assert.Equal(t, out, again)
	}
}

// TestLoadDefaultMCPServers_UnparseableCatalogErrors covers the "catalog file
// unparseable" case: invalid TOML should bubble up as an error.
func TestLoadDefaultMCPServers_UnparseableCatalogErrors(t *testing.T) {
	original := templates.ReadFunc
	templates.ReadFunc = func(path string) ([]byte, error) {
		if path == "mcp-catalog.toml" {
			return []byte("not = valid = toml = ====="), nil
		}
		return original(path)
	}
	t.Cleanup(func() { templates.ReadFunc = original })

	_, err := loadDefaultMCPServers()
	require.Error(t, err)
}

// TestRun_Catalog_DisablesDefaultEndToEnd is the interactive-flow regression
// test: drive the full Run flow with a MockUI that toggles one default-catalog
// server off, then assert the rendered config keeps the [[mcp.servers]] entry
// with enabled = false. This is the only path that exercises disable-in-place
// end-to-end (profile-mode bypasses the MCP step).
func TestRun_Catalog_DisablesDefaultEndToEnd(t *testing.T) {
	// Start from a config with context7 enabled — the wizard's MultiSelect mock
	// will then leave it unchecked, which disables it in place.
	root := setupRunRepo(t, basicAgentConfig()+`[mcp]

[[mcp.servers]]
id = "context7"
enabled = true
transport = "stdio"
command = "npx"
args = ["-y", "@upstash/context7-mcp@2.1.1"]
env = { CONTEXT7_API_KEY = "${AL_CONTEXT7_API_KEY}" }
`, "AL_CONTEXT7_API_KEY=set\n")

	ui := &MockUI{
		ConfirmFunc: acceptAll,
		// Leave nothing selected — context7 was on, user toggles it off.
		MultiSelectFunc: selectByTitle(map[string][]string{messages.WizardEnableDefaultMCPServersTitle: {}}),
	}
	require.NoError(t, Run(root, ui, syncOK, ""))

	assert.False(t, mcpServerEnabled(t, readRepoFile(t, root, "config.toml"), "context7"),
		"disabled default-catalog server should be kept with enabled = false")
}

package wizard

import (
	"fmt"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

func TestPatchConfig_Errors(t *testing.T) {
	missing := []DefaultMCPServer{{ID: "does-not-exist"}}
	runPatchCases(t, []patchCase{
		{name: "invalid TOML", content: "[broken", wantErr: "parse config"},
		{name: "no default servers for mcp toggle", content: "[mcp]", choose: func(c *Choices) { c.EnabledMCPServersTouched = true }, wantErr: "default MCP servers are required"},
		{name: "missing default server selected without template block", choose: chooseMCP(missing, "does-not-exist", true), wantErr: "missing default MCP server template"},
	})
}

func TestPatchConfig_Order(t *testing.T) {
	defaults, err := loadDefaultMCPServers()
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(defaults), 2)
	firstID, secondID := fmt.Sprintf("id = %q", defaults[0].ID), fmt.Sprintf("id = %q", defaults[1].ID)

	runPatchCases(t, []patchCase{
		{
			name: "canonical sections",
			content: `
[agents.codex]
enabled = true

[warnings]
instruction_token_threshold = 123

[approvals]
mode = "mcp"

[[mcp.servers]]
id = "custom"
enabled = true

[agents.antigravity]
enabled = false
`,
			order: []string{"[approvals]", "[agents.antigravity]", "[mcp]", "[warnings]"},
		},
		{
			name: "catalog MCP servers before custom ones",
			content: "\n[mcp]\n[[mcp.servers]]\n" + secondID + "\nenabled = false\ncommand = \"custom\"\n" +
				"\n[[mcp.servers]]\nid = \"custom\"\nenabled = true\n" +
				"\n[[mcp.servers]]\n" + firstID + "\nenabled = true\n",
			choose: func(c *Choices) { c.DefaultMCPServers = defaults },
			want:   []string{`command = "custom"`},
			order:  []string{firstID, secondID, `id = "custom"`},
		},
		{
			name:    "extra sections alphabetically",
			content: "\n[approvals]\nmode = \"mcp\"\n\n[zebra_section]\nz = 1\n\n[alpha_section]\na = 2\n",
			order:   []string{"[alpha_section]", "[zebra_section]"},
		},
	})
}

func TestPatchConfig_UpdatesMuseSection(t *testing.T) {
	choices := NewChoices()
	chooseAgent(AgentMuse, true)(choices)
	choices.AgentModels[AgentMuse] = AgentModelChoice{ModelTouched: true, Model: "muse-spark", ReasoningTouched: true, Reasoning: "high"}
	choices.MuseLocalConfigDir, choices.MuseLocalConfigDirTouched = true, true
	out, err := PatchConfig("[agents.muse]\nenabled = false\n# model = \"\"\n# reasoning_effort = \"\"\n", choices)
	require.NoError(t, err)
	assertPatchText(t, out, []string{"[agents.muse]", "\nlocal_config_dir = true", "enabled = true", `model = "muse-spark"`, `reasoning_effort = "high"`}, nil)

	choices.MuseLocalConfigDir = false
	out, err = PatchConfig(out, choices)
	require.NoError(t, err)
	assertPatchText(t, out, []string{"# local_config_dir"}, []string{"\nlocal_config_dir = true"})
}

func TestOrderedWizardSections_UsesPreferredOrderWithTemplateFallback(t *testing.T) {
	got := orderedWizardSections([]string{"warnings", "mcp", "agents.antigravity", "approvals", "custom.section", "agents.codex"})
	require.Equal(t, []string{"approvals", "agents.antigravity", "agents.codex", "mcp", "warnings", "custom.section"}, got)
}

func TestPreferredWizardSectionOrder_CoversAllSupportedAgents(t *testing.T) {
	for _, agent := range SupportedAgents() {
		assert.Contains(t, preferredWizardSectionOrder, "agents."+agent)
	}
}

// patchCase is one PatchConfig scenario. A successful output must be valid TOML,
// contain every want string, omit every reject string, decode to values (dotted
// path to value; nil means absent), contain the order strings in sequence, and
// satisfy check if set.
type patchCase struct {
	name    string
	content string
	choose  func(*Choices)
	want    []string
	reject  []string
	values  map[string]any
	order   []string
	wantErr string
	check   func(t *testing.T, out string)
}

func runPatchCases(t *testing.T, cases []patchCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			choices := NewChoices()
			if tc.choose != nil {
				tc.choose(choices)
			}
			out, err := PatchConfig(tc.content, choices)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			var decoded map[string]any
			require.NoError(t, toml.Unmarshal([]byte(out), &decoded), "patched output must be valid TOML")
			assertPatchText(t, out, tc.want, tc.reject)
			for path, want := range tc.values {
				got, _ := tomlpatch.ValueAtPath(decoded, strings.Split(path, "."))
				assert.Equal(t, want, got, path)
			}
			last := -1
			for _, text := range tc.order {
				index := strings.Index(out, text)
				require.NotEqual(t, -1, index, text)
				assert.Greater(t, index, last, "%q is out of order", text)
				last = index
			}
			if tc.check != nil {
				tc.check(t, out)
			}
		})
	}
}

func chooseApproveAll(c *Choices) { c.ApprovalModeTouched, c.ApprovalMode = true, "all" }

func chooseAgent(agent string, enabled bool) func(*Choices) {
	return func(c *Choices) { c.EnabledAgentsTouched, c.EnabledAgents[agent] = true, enabled }
}

func chooseModel(agent string, choice AgentModelChoice) func(*Choices) {
	return func(c *Choices) { c.AgentModels[agent] = choice }
}

func chooseMCP(defaults []DefaultMCPServer, id string, enabled bool) func(*Choices) {
	return func(c *Choices) {
		c.DefaultMCPServers = defaults
		c.EnabledMCPServersTouched, c.EnabledMCPServers[id] = true, enabled
	}
}

func chooseWarningsOff(c *Choices) { c.WarningsEnabledTouched, c.WarningsEnabled = true, false }

func chooseWarningsOn(c *Choices) {
	c.WarningsEnabledTouched, c.WarningsEnabled = true, true
	c.InstructionTokenThreshold = 10000
	c.MCPServerThreshold = 15
	c.MCPToolsTotalThreshold = 60
	c.MCPServerToolsThreshold = 25
	c.MCPSchemaTokensTotalThreshold = 30000
	c.MCPSchemaTokensServerThreshold = 20000
}

func assertPatchText(t *testing.T, out string, want, reject []string) {
	t.Helper()
	for _, text := range want {
		assert.Contains(t, out, text)
	}
	for _, text := range reject {
		assert.NotContains(t, out, text)
	}
}

func TestPatchConfig_AntigravityModel(t *testing.T) {
	const enabled = "\n[agents.antigravity]\nenabled = true\n"
	setModel := func(model string) func(*Choices) {
		return chooseModel(AgentAntigravity, AgentModelChoice{ModelTouched: true, Model: model})
	}
	setFlash := setModel("Gemini 3.5 Flash (High)")
	runPatchCases(t, []patchCase{
		{
			name:    "untouched does not write default",
			content: enabled,
			reject:  []string{"\nmodel =", "[agents.antigravity.agent_specific]"},
		},
		{
			name: "writes model", choose: setFlash,
			content: enabled,
			want:    []string{`model = "Gemini 3.5 Flash (High)"`},
			reject:  []string{"agent_specific.model"},
		},
		{
			name: "preserves unrelated agent_specific", choose: setModel("Gemini 3.1 Pro (High)"),
			content: enabled + "\n[agents.antigravity.agent_specific]\nother = true\n",
			want:    []string{"[agents.antigravity.agent_specific]", `model = "Gemini 3.1 Pro (High)"`, "other = true"},
		},
		{
			name: "blank comments existing model", choose: setModel(""),
			content: enabled + "model = \"Gemini 3.1 Pro (High)\"\n",
			check: func(t *testing.T, out string) {
				modelLine, ok := tomlpatch.FindKeyLine(sectionLines(t, out, "agents.antigravity"), "model")
				require.True(t, ok)
				assert.True(t, modelLine.Commented, "blank selection should comment the typed model line")
			},
		},
		{
			name:    "skipped when antigravity disabled",
			content: enabled,
			choose: func(c *Choices) {
				c.EnabledAgentsTouched, c.EnabledAgents[AgentAntigravity] = true, false
				setFlash(c)
			},
			want:   []string{"enabled = false"},
			reject: []string{"agent_specific.model", `model = "Gemini 3.5 Flash (High)"`},
		},
	})
}

func sectionLines(t *testing.T, content, name string) []string {
	t.Helper()
	editor := tomlpatch.NewEditor(content)
	section, ok := editor.FindTable(strings.Split(name, "."))
	require.True(t, ok, name)
	return editor.TableLines(section)
}

func TestPatchConfig_Warnings(t *testing.T) {
	const thresholds = `instruction_token_threshold = 10000
mcp_server_threshold = 15
mcp_tools_total_threshold = 60
mcp_server_tools_threshold = 25
mcp_schema_tokens_total_threshold = 30000
mcp_schema_tokens_server_threshold = 20000
`
	runPatchCases(t, []patchCase{
		{
			name: "enabled writes thresholds", choose: chooseWarningsOn,
			want: append(strings.Split(strings.TrimSpace(thresholds), "\n"), "[warnings]"),
		},
		{
			name: "disabled removes section", choose: chooseWarningsOff,
			content: "\n[warnings]\ninstruction_token_threshold = 100\n",
			reject:  []string{"[warnings]"},
		},
		{
			name: "disabled keeps non-threshold keys", choose: chooseWarningsOff,
			content: "\n[warnings]\nversion_update_on_sync = true\nnoise_mode = \"quiet\"\n" + thresholds,
			values:  map[string]any{"warnings": map[string]any{"version_update_on_sync": true, "noise_mode": "quiet"}},
		},
		{
			name: "disabled keeps comments and quoted keys", choose: chooseWarningsOff,
			content: "\n[warnings]\n# keep note\n\"custom=key\" = true\ninstruction_token_threshold = 100\n",
			want:    []string{"# keep note", `"custom=key" = true`},
		},
		{
			name: "disabled without section adds none", choose: chooseWarningsOff,
			content: "[approvals]\nmode = \"all\"\n",
			reject:  []string{"[warnings]", "version_update_on_sync"},
		},
	})
}

func TestPatchConfig_UpdatesTemplateKeys(t *testing.T) {
	defaults, err := loadDefaultMCPServers()
	require.NoError(t, err)
	cases := []patchCase{
		{
			name: "approval mode", choose: chooseApproveAll,
			content: "\n[approvals]\n# This comment should be preserved\nmode = \"none\"\n",
			want:    []string{"# This comment should be preserved", `mode = "all"`},
			reject:  []string{`mode = "none"`},
		},
		{
			name: "enable agent", choose: chooseAgent(AgentClaude, true),
			content: "\n[agents.claude]\nenabled = false\n",
			values:  map[string]any{"agents.claude.enabled": true},
		},
		{
			// The template line may replace the user's inline comment, but the value must change.
			name: "disable agent with inline comment", choose: chooseAgent(AgentAntigravity, false),
			content: "\n[agents.antigravity]\nenabled = true # user comment\n",
			values:  map[string]any{"agents.antigravity.enabled": false},
		},
		{
			name: "set model", choose: chooseModel(AgentCodex, AgentModelChoice{ModelTouched: true, Model: "gpt-5"}),
			content: "\n[agents.codex]\nenabled = true\n",
			want:    []string{`model = "gpt-5"`},
		},
		{
			name: "clear optional model", choose: chooseModel(AgentClaude, AgentModelChoice{ModelTouched: true}),
			content: "\n[agents.claude]\nenabled = true\nmodel = \"custom\"\n",
			want:    []string{"# model ="},
			reject:  []string{`model = "custom"`},
		},
		{
			name: "MCP server without ID is preserved", choose: chooseMCP(defaults, "has-id", true),
			content: "\n[mcp]\n\n[[mcp.servers]]\nenabled = true\ncommand = \"no-id-server\"\n\n[[mcp.servers]]\nid = \"has-id\"\nenabled = false\n",
			want:    []string{`command = "no-id-server"`, `id = "has-id"`},
		},
	}
	for _, agent := range []string{AgentClaude, AgentCodex} {
		for _, modelLine := range []string{`model = "existing"`, `# model = "existing"`} {
			cases = append(cases, patchCase{
				name:    "reasoning effort after model/" + agent + "/" + modelLine,
				content: fmt.Sprintf("[agents.%s]\nenabled = true\n%s\n", agent, modelLine),
				choose:  chooseModel(agent, AgentModelChoice{ReasoningTouched: true, Reasoning: "high"}),
				want:    []string{modelLine + "\nreasoning_effort = \"high\""},
			})
		}
	}
	runPatchCases(t, cases)
}

func TestPatchConfig_PreservesUserContent(t *testing.T) {
	const spacedServer = `[[mcp.servers]]
id = "alpha"
transport = "http"
url = "https://a.example"

# auth for alpha
[mcp.servers.headers]
Authorization = "Bearer ${AL_ALPHA}"
X-Team = "alpha"`
	runPatchCases(t, []patchCase{
		{
			name:    "inline comment on custom key",
			content: "\n[custom_section]\ncustom_key = \"old_value\" # important note\n",
			want:    []string{`custom_key = "old_value"`, "# important note"},
		},
		{
			name:    "extra sections",
			content: "\n[approvals]\nmode = \"mcp\"\n\n[custom_section]\ncustom_key = \"custom_value\"\n\n[another_custom]\nfoo = \"bar\"\n",
			want:    []string{"[custom_section]", `custom_key = "custom_value"`, "[another_custom]", `foo = "bar"`},
		},
		{
			name: "sections after string ending in quotes",
			content: `
[custom_section]
quote = """"This," she said, "is just a pointless statement.""""
notes = """
[fake_section]
"""

[approvals]
mode = "none"
`,
			values: map[string]any{
				"custom_section.quote": `"This," she said, "is just a pointless statement."`,
				"custom_section.notes": "[fake_section]\n",
				"approvals.mode":       "none",
				"fake_section":         nil,
			},
		},
		{
			name: "codex agent_specific features",
			content: `
[approvals]
mode = "none"

[agents.codex]
enabled = false
model = "gpt-5"
reasoning_effort = "medium"

[agents.codex.agent_specific]
note = "keep this"

[agents.codex.agent_specific.features]
multi_agent = true
prevent_idle_sleep = true
`,
			choose: func(c *Choices) {
				chooseApproveAll(c)
				chooseAgent(AgentCodex, true)(c)
				c.AgentModels[AgentCodex] = AgentModelChoice{ModelTouched: true, Model: "gpt-5.3-codex", ReasoningTouched: true, Reasoning: "xhigh"}
			},
			want: []string{
				"[agents.codex.agent_specific]", `note = "keep this"`,
				"[agents.codex.agent_specific.features]", "multi_agent = true", "prevent_idle_sleep = true",
			},
		},
		{
			name: "custom arrays of tables",
			content: `
[approvals]
mode = "mcp"

[[custom.items]]
name = "first"
value = 1

[[custom.items]]
name = "second"
value = 2

[[another.array]]
id = "item1"
`,
			want: []string{"[[custom.items]]", `name = "first"`, `name = "second"`, "[[another.array]]", `id = "item1"`},
			check: func(t *testing.T, out string) {
				assert.Equal(t, 2, strings.Count(out, "[[custom.items]]"), "both custom.items blocks should be preserved")
			},
		},
		{
			name:    "mcp key after servers",
			content: spacedServer + "\n\n[mcp]\nuser_key = \"keep\"\n",
			values: map[string]any{
				"mcp.user_key": "keep",
				"mcp.servers": []any{map[string]any{
					"id": "alpha", "transport": "http", "url": "https://a.example",
					"headers": map[string]any{"Authorization": "Bearer ${AL_ALPHA}", "X-Team": "alpha"},
				}},
			},
			check: func(t *testing.T, out string) { assert.Equal(t, 1, strings.Count(out, `user_key = "keep"`)) },
		},
		{
			name:    "array sub-table spacing",
			content: spacedServer + "\n",
			want:    []string{spacedServer},
		},
		{
			name: "next server comment after dropped sub-table",
			content: `[[mcp.servers]]
id = "alpha"
transport = "stdio"
command = "alpha"
[mcp.servers.headers]
X = "leftover"

# beta: internal tools
[[mcp.servers]]
id = "beta"
transport = "stdio"
command = "beta"
`,
			want:   []string{"command = \"alpha\"\n\n# beta: internal tools\n"},
			reject: []string{"leftover"},
		},
	})
}

// TestPatchConfig_Idempotent asserts that PatchConfig is idempotent across
// representative choice sets: re-applying the same Choices to its own output
// must produce byte-equal output. A regression in any code path that mutates
// based on the *current* document shape (rather than the touched-flag intent)
// will cause the second pass to diverge from the first.
func TestPatchConfig_Idempotent(t *testing.T) {
	defaults, err := loadDefaultMCPServers()
	require.NoError(t, err)
	require.NotEmpty(t, defaults)

	for _, tc := range []struct {
		name    string
		content string
		choose  func(*Choices)
	}{
		{"approval mode change", "[approvals]\nmode = \"none\"\n", chooseApproveAll},
		{"enable agent", "[agents.claude]\nenabled = false\n", chooseAgent(AgentClaude, true)},
		{
			"set codex model and reasoning", "[agents.codex]\nenabled = true\n",
			chooseModel(AgentCodex, AgentModelChoice{ModelTouched: true, Model: "gpt-5", ReasoningTouched: true, Reasoning: "high"}),
		},
		{"codex apps toggle on", "[agents.codex]\nenabled = true\n", func(c *Choices) {
			chooseAgent(AgentCodex, true)(c)
			c.CodexAppsTouched, c.CodexApps = true, true
		}},
		{"claude disable toggles on", "[agents.claude]\nenabled = true\n", func(c *Choices) {
			c.ClaudeDisableIDEReadingTouched, c.ClaudeDisableIDEReading = true, true
			c.ClaudeDisableMemoryTouched, c.ClaudeDisableMemory = true, true
			c.ClaudeDisableQuestionToolTouched, c.ClaudeDisableQuestionTool = true, true
		}},
		{"warnings enabled with thresholds", "", chooseWarningsOn},
		{"warnings disabled removes section", "[warnings]\ninstruction_token_threshold = 5000\n", chooseWarningsOff},
		{"mcp server toggle", "[mcp]\n", chooseMCP(defaults, defaults[0].ID, true)},
		{
			// A default the user disabled keeps its block with enabled = false;
			// re-applying must not drift (no prune, no re-enable).
			"mcp server disable-in-place",
			fmt.Sprintf("[mcp]\n\n[[mcp.servers]]\nid = %q\nenabled = true\ntransport = \"stdio\"\ncommand = \"npx\"\n", defaults[0].ID),
			chooseMCP(defaults, defaults[0].ID, false),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			choices := NewChoices()
			tc.choose(choices)
			first, err := PatchConfig(tc.content, choices)
			require.NoError(t, err, "first pass must succeed")
			second, err := PatchConfig(first, choices)
			require.NoError(t, err, "second pass must succeed")
			assert.Equal(t, first, second)
		})
	}
}

func TestPatchConfig_NestedArrayIsNotATable(t *testing.T) {
	const array = `["agents".claude.agent_specific]
example = [ # ]
  ["user_config"]
]`
	const settings = `[user_config]
exclude_instructions = ["local.md"]`
	choices := NewChoices()
	first, err := PatchConfig(array+"\n\n"+settings, choices)
	require.NoError(t, err)
	assert.Contains(t, first, array)
	assert.Contains(t, first, settings)
	second, err := PatchConfig(first, choices)
	require.NoError(t, err)
	assert.Equal(t, first, second)
}

func TestPatchConfig_HeaderWithInlineComment(t *testing.T) {
	choices := NewChoices()
	choices.ApprovalModeTouched, choices.ApprovalMode = true, "all"
	choices.EnabledAgentsTouched, choices.EnabledAgents[AgentCodex] = true, true
	choices.CodexAppsTouched, choices.CodexApps = true, true

	for _, tc := range []struct{ header, before, after string }{
		{`["approvals"]`, `mode = "mcp"`, `mode = "all"`},
		{`[agents . "codex"]`, "enabled = false", "enabled = true"},
		{`['agents' . "co\u0064ex".agent_specific.'features']`, "apps = false", "apps = true"},
	} {
		t.Run(tc.header, func(t *testing.T) {
			header := tc.header + " # original\n# keep\n"
			const literal = "[\"agents.codex\"]\nenabled = false"
			out, err := PatchConfig(header+tc.before+"\n"+literal, choices)
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(out, header+tc.after))
			assert.Equal(t, 1, strings.Count(out, literal))
			again, err := PatchConfig(out, choices)
			require.NoError(t, err)
			assert.Equal(t, out, again)
		})
	}
}

func TestPatchConfig_ExtraBlocksSortedAfterTemplateSections(t *testing.T) {
	out, err := PatchConfig("[[custom.items]]\na = 1\n[zeta]\n[[custom.items]]\nb = 2\n[custom.items.sub]\n[[another]]\nx = 1\n[alpha]\n", NewChoices())
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(out, "\n\n[alpha]\n\n[zeta]\n\n[[another]]\nx = 1\n\n[[custom.items]]\na = 1\n\n[[custom.items]]\nb = 2\n[custom.items.sub]"), out)
}

func TestDefaultServerIDs_SkipsEmptyIDs(t *testing.T) {
	choices := NewChoices()
	choices.DefaultMCPServers = []DefaultMCPServer{{ID: ""}, {ID: "github"}}

	ids := defaultServerIDs(choices, nil)
	assert.Equal(t, []string{"github"}, ids)
}

func TestPatchConfig_SanitizesMCPServers(t *testing.T) {
	const server = "\n[mcp]\n\n[[mcp.servers]]\n"
	const stdioServer = server + `id = "context7"
enabled = true
transport = "stdio"
command = "npx"
args = ["-y", "@upstash/context7-mcp@2.1.1"]
`
	const httpServer = server + `id = "myhttp"
enabled = true
transport = "http"
url = "https://api.example.com"
`
	enableDefault := func(id string) func(*Choices) { return chooseMCP([]DefaultMCPServer{{ID: id}}, id, true) }
	runPatchCases(t, []patchCase{
		{
			// Every continuation line must go, not just the key line.
			name: "http multiline args", choose: enableDefault("myhttp"),
			content: httpServer + "args = [\n    \"--one\",\n    \"--two\",\n]\n",
			want:    []string{`url = "https://api.example.com"`},
			reject:  []string{"args", "--one", "--two"},
		},
		{
			name: "stdio headers", choose: enableDefault("context7"),
			content: stdioServer + "headers = { Authorization = \"Bearer ${TOKEN}\" }\n",
			want:    []string{`transport = "stdio"`, `command = "npx"`},
			reject:  []string{"headers"},
		},
		{
			// Regression: dotted keys (headers.Foo = "bar") were invisible to sanitizing.
			name: "stdio dotted headers", choose: enableDefault("context7"),
			content: stdioServer + "headers.Authorization = \"Bearer ${TOKEN}\"\nheaders.\"X-Tools\" = \"action_list\"\n",
			want:    []string{`transport = "stdio"`, `command = "npx"`},
			reject:  []string{"headers", "Authorization", "X-Tools"},
		},
		{
			// Regression: dotted keys (env.TOKEN = "val") were invisible to sanitizing.
			name: "http dotted env", choose: enableDefault("myhttp"),
			content: httpServer + "env.TOKEN = \"secret\"\nenv.PATH = \"/usr/bin\"\n",
			want:    []string{`transport = "http"`, `url = "https://api.example.com"`},
			reject:  []string{"env.TOKEN", "env.PATH", `"secret"`},
		},
	})
}

func TestPatchConfig_ArraySubTablesStayWithOwningElement(t *testing.T) {
	httpServer := func(id, url, token string) string {
		return fmt.Sprintf("\n[[mcp.servers]]\nid = %q\nenabled = true\ntransport = \"http\"\nurl = %q\n[mcp.servers.headers]\nAuthorization = \"Bearer ${%s}\"\n", id, url, token)
	}
	stdioServer := func(id string) string {
		return fmt.Sprintf("\n[[mcp.servers]]\nid = %q\ntransport = \"stdio\"\ncommand = %q\n", id, id)
	}
	const alphaEnv = "[mcp.servers.env]\nALPHA_TOKEN = \"${AL_ALPHA}\"\n"
	alpha, beta := stdioServer("alpha"), stdioServer("beta")
	alphaHTTP, betaHTTP := httpServer("alpha", "https://a.example", "AL_ALPHA"), httpServer("beta", "https://b.example", "AL_BETA")
	tavily := httpServer("tavily", "https://mcp.tavily.com/mcp/", "AL_TAVILY_API_KEY")
	multilineHeaders := func(quote string, extraQuotes int) string {
		triple := strings.Repeat(quote, 3)
		headers := "Authorization = " + triple + "Bearer ${AL_ALPHA}" + strings.Repeat(quote, extraQuotes) + triple + "\n" +
			"Notes = " + triple + "\n[[mcp.servers]]\n[mcp.servers.headers]\n" + triple
		return strings.Replace(alphaHTTP, `Authorization = "Bearer ${AL_ALPHA}"`, headers, 1) + betaHTTP
	}
	firstServer := func(decoded map[string]any) map[string]any {
		return decoded["mcp"].(map[string]any)["servers"].([]any)[0].(map[string]any)
	}
	disableFirst := func(decoded map[string]any) { firstServer(decoded)["enabled"] = false }

	tests := []struct {
		name    string
		content string
		choose  func(*Choices)
		// expect adjusts the decoded input into the expected decoded output.
		expect          func(decoded map[string]any)
		wantServerOrder []string
	}{
		{name: "http headers", content: alphaHTTP + betaHTTP},
		{name: "basic header string closes with four quotes", content: multilineHeaders(`"`, 1)},
		{name: "basic header string closes with five quotes", content: multilineHeaders(`"`, 2)},
		{name: "literal header string closes with four quotes", content: multilineHeaders(`'`, 1)},
		{name: "literal header string closes with five quotes", content: multilineHeaders(`'`, 2)},
		{name: "stdio env followed by another server", content: alpha + alphaEnv + beta},
		{
			name:    "sub-table after an unrelated table",
			content: alpha + "\n[warnings]\ninstruction_token_threshold = 50000\n\n" + alphaEnv + beta,
		},
		{
			name:    "warnings disabled keeps other settings and intervening server sub-table",
			content: alpha + "\n[warnings]\ninstruction_token_threshold = 50000\nnoise_mode = \"quiet\"\nversion_update_on_sync = true\n\n" + alphaEnv + beta,
			choose:  chooseWarningsOff,
			expect: func(decoded map[string]any) {
				delete(decoded["warnings"].(map[string]any), "instruction_token_threshold")
			},
		},
		{name: "custom server reordered after catalog default", content: betaHTTP + tavily, wantServerOrder: []string{"tavily", "beta"}},
		{
			name:    "catalog default disabled",
			content: tavily + betaHTTP,
			choose:  chooseMCP([]DefaultMCPServer{{ID: "tavily"}}, "tavily", false),
			expect:  disableFirst,
		},
		{
			name:    "stdio drops incompatible headers sub-table",
			content: alpha + "[mcp.servers.headers]\nAuthorization = \"Bearer ${AL_ALPHA}\"\n" + alphaEnv,
			expect:  func(decoded map[string]any) { delete(firstServer(decoded), "headers") },
		},
		{
			name: "non-MCP array",
			content: `
[[extra."\xE9"]]
name = "one"
[extra."\xE9".meta]
owner = "one"

[[extra."é"]]
name = "two"
[extra."é".meta]
owner = "two"
`,
		},
		{
			name:    "custom server disabled",
			content: alphaHTTP + betaHTTP,
			choose: func(c *Choices) {
				c.CustomMCPServersTouched, c.CustomMCPServersEnabled["alpha"] = true, false
			},
			expect: disableFirst,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			choices := NewChoices()
			if tt.choose != nil {
				tt.choose(choices)
			}
			out, err := PatchConfig(tt.content, choices)
			require.NoError(t, err)

			var want, got map[string]any
			require.NoError(t, toml.Unmarshal([]byte(tt.content), &want))
			require.NoError(t, toml.Unmarshal([]byte(out), &got))
			if tt.expect != nil {
				tt.expect(want)
			}
			if mcp, ok := want["mcp"].(map[string]any); ok {
				gotServers := got["mcp"].(map[string]any)["servers"].([]any)
				assert.ElementsMatch(t, mcp["servers"], gotServers)
				if tt.wantServerOrder != nil {
					var ids []string
					for _, server := range gotServers {
						ids = append(ids, server.(map[string]any)["id"].(string))
					}
					assert.Equal(t, tt.wantServerOrder, ids)
				}
			}
			if warnings, ok := want["warnings"]; ok {
				assert.Equal(t, warnings, got["warnings"])
			}
			assert.Equal(t, want["extra"], got["extra"])
		})
	}
}

func TestSanitizeMCPServerBlock(t *testing.T) {
	const stdio = `id = "myserver"
enabled = true
transport = "stdio"
command = "npx"
`
	for _, tt := range []struct {
		name    string
		content string
		want    []string
		reject  []string
		// wantSubTables lists the sub-tables that must survive, in order.
		wantSubTables []string
	}{
		{
			name: "stdio drops headers",
			content: stdio + `args = ["-y", "some-package"]
headers = { Authorization = "Bearer ${TOKEN}" }
`,
			want:   []string{`transport = "stdio"`, `command = "npx"`, `id = "myserver"`},
			reject: []string{"headers"},
		},
		{
			name: "stdio drops url and http_transport",
			content: `id = "broken"
enabled = true
transport = "stdio"
command = "run"
url = "https://leftover.example.com"
http_transport = "streamable"
`,
			want:   []string{`command = "run"`},
			reject: []string{"url =", "http_transport"},
		},
		{
			name: "http drops command args and env",
			content: `id = "httpserver"
enabled = true
transport = "http"
url = "https://api.example.com"
command = "leftover"
args = ["--stale"]
env = { KEY = "value" }
`,
			want:   []string{`url = "https://api.example.com"`},
			reject: []string{"command =", "args =", "env ="},
		},
		{
			name: "preserves commented lines",
			content: `id = "myserver"
transport = "stdio"
command = "npx"
# headers = { old = "commented" }
headers = { Authorization = "Bearer ${TOKEN}" }
`,
			want:   []string{`# headers = { old = "commented" }`},
			reject: []string{"Authorization"},
		},
		{
			name: "no transport does nothing",
			content: `id = "notransport"
enabled = true
headers = { X = "kept" }
`,
			want: []string{`headers = { X = "kept" }`},
		},
		{
			name: "stdio drops dotted headers",
			content: stdio + `headers.Authorization = "Bearer ${TOKEN}"
headers."X-Custom" = "value"
`,
			want:   []string{`transport = "stdio"`, `command = "npx"`, `id = "myserver"`},
			reject: []string{"headers", "Authorization", "X-Custom"},
		},
		{
			name: "http drops dotted env",
			content: `id = "myhttp"
enabled = true
transport = "http"
url = "https://api.example.com"
env.TOKEN = "secret"
env.PATH = "/usr/bin"
`,
			want:   []string{`transport = "http"`, `url = "https://api.example.com"`},
			reject: []string{"env", "TOKEN", "PATH"},
		},
		{
			name: "stdio drops headers sub-tables and keeps env",
			content: `id = "local"
transport = "stdio"
command = "tool"
url = "https://leftover.example"
[mcp.servers.headers]
Authorization = "leftover"
[mcp.servers.env]
TOKEN = "keep"
[mcp.servers.headers.extra]
X = "leftover"
`,
			wantSubTables: []string{"mcp.servers.env"},
			reject:        []string{"url ="},
		},
		{
			name: "http drops env sub-table and keeps headers",
			content: `id = "remote"
transport = "http"
url = "https://api.example.com"
command = "leftover"
[mcp.servers.env]
KEY = "leftover"
[mcp.servers.headers]
Authorization = "keep"
`,
			wantSubTables: []string{"mcp.servers.headers"},
			reject:        []string{"command ="},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			block := tomlpatch.NewEditor("[[mcp.servers]]\n" + tt.content)

			sanitizeMCPServerBlock(block)

			var subTables []string
			for _, table := range block.Tables()[1:] {
				subTables = append(subTables, tomlpatch.FormatDottedKeyPath(table.Path))
			}
			assert.Equal(t, tt.wantSubTables, subTables)
			assertPatchText(t, block.String(), tt.want, tt.reject)
		})
	}
}

func TestPatchConfig_LocalConfigDir(t *testing.T) {
	for _, tc := range []struct {
		agent string
		set   func(c *Choices, enabled bool)
	}{
		{AgentClaude, func(c *Choices, enabled bool) {
			c.ClaudeLocalConfigDirTouched, c.ClaudeLocalConfigDir = true, enabled
		}},
		{AgentCodex, func(c *Choices, enabled bool) {
			c.CodexLocalConfigDirTouched, c.CodexLocalConfigDir = true, enabled
		}},
		{AgentGrok, func(c *Choices, enabled bool) {
			c.GrokLocalConfigDirTouched, c.GrokLocalConfigDir = true, enabled
		}},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			section := "agents." + tc.agent
			choices := NewChoices()
			patch := func(content string, enabled bool) string {
				t.Helper()
				tc.set(choices, enabled)
				out, err := PatchConfig(content, choices)
				require.NoError(t, err)
				want, reject := "local_config_dir = true", "# local_config_dir"
				if !enabled {
					want, reject = reject, want
				}
				lines := strings.Join(sectionLines(t, out, section), "\n")
				assert.Contains(t, lines, want)
				assert.NotContains(t, lines, reject)
				return out
			}
			header := "\n[" + section + "]\nenabled = true\n"
			enabledOut := patch(header+"# local_config_dir = false\n", true)
			patch(enabledOut, false)
			patch(header+"local_config_dir = true\n", false)
		})
	}
}

func TestPatchConfig_StatuslinePreservesProviderOverrides(t *testing.T) {
	content := `
[agents.claude]
enabled = true
statusline = true # preserve

[agents.codex]
enabled = true
statusline = false # preserve

[agents.grok]
enabled = true
`
	choices := NewChoices()
	choices.StatuslineTouched = true
	for _, enabled := range []bool{true, false} {
		choices.Statusline = enabled
		out, err := PatchConfig(content, choices)
		require.NoError(t, err)
		assert.Contains(t, out, "statusline = true # preserve")
		assert.Contains(t, out, "statusline = false # preserve")
		cfg, err := config.ParseConfigLenient([]byte(out), "wizard preview")
		require.NoError(t, err)
		assert.True(t, cfg.StatuslineEnabled(cfg.Agents.Claude.Statusline))
		assert.False(t, cfg.StatuslineEnabled(cfg.Agents.Codex.Statusline))
		assert.Equal(t, enabled, cfg.StatuslineEnabled(cfg.Agents.Grok.Statusline))
	}
}

func TestPatchConfig_CodexFeatures(t *testing.T) {
	const (
		enabled        = "\n[agents.codex]\nenabled = true\n"
		specificHeader = "[agents.codex.agent_specific]"
		featuresHeader = "[agents.codex.agent_specific.features]"
		specific       = enabled + "\n" + specificHeader + "\n"
		features       = enabled + "\n" + featuresHeader + "\n"
		appsOn         = features + "apps = true\nmulti_agent = true\n"
		dottedOther    = "features.multi_agent = true"
		inline         = "features = { multi_agent = true }"
		inlineAppsOff  = "features = { apps = false, multi_agent = true }"
		inlineAppsOn   = "features = { apps = true, multi_agent = true }"
	)
	apps := func(on bool) func(*Choices) {
		return func(c *Choices) { c.CodexAppsTouched, c.CodexApps = true, on }
	}
	plugins := func(on bool) func(*Choices) {
		return func(c *Choices) { c.CodexPluginsTouched, c.CodexPlugins = true, on }
	}
	disableBrowser := func(disable bool) func(*Choices) {
		return func(c *Choices) { c.CodexDisableBrowserTouched, c.CodexDisableBrowser = true, disable }
	}
	all := func(chooses ...func(*Choices)) func(*Choices) {
		return func(c *Choices) {
			for _, choose := range chooses {
				choose(c)
			}
		}
	}
	codexOff := chooseAgent(AgentCodex, false)

	cases := []patchCase{
		{
			name: "apps disabled on fresh config", content: enabled, choose: apps(false),
			want: []string{featuresHeader, "apps = false"},
			// The new section must stay with the Codex config, before the next agent.
			order: []string{"[agents.codex]\n", featuresHeader + "\n", "[agents.vscode]\n"},
		},
		{
			name: "apps enabled is written explicitly", content: enabled, choose: apps(true),
			want: []string{featuresHeader, "apps = true"},
		},
		{
			name: "apps adds to existing features", content: features + "multi_agent = true\nprevent_idle_sleep = true\n", choose: apps(false),
			want: []string{featuresHeader, "apps = false", "multi_agent = true", "prevent_idle_sleep = true"},
		},
		{
			name: "apps updates existing value", content: appsOn, choose: apps(false),
			want: []string{"apps = false", "multi_agent = true"}, reject: []string{"apps = true"},
		},
		{
			name: "apps untouched preserves existing value", content: appsOn,
			want: []string{"apps = true", "multi_agent = true"}, reject: []string{"apps = false"},
		},
		{
			name: "apps updates existing dotted value", content: specific + "features.apps = true\n" + dottedOther + "\n", choose: apps(false),
			want:   []string{specificHeader, "features.apps = false", dottedOther},
			reject: []string{"features.apps = true", featuresHeader},
		},
		{
			name: "apps uses dotted value beside other dotted features", content: specific + dottedOther + "\n", choose: apps(false),
			want: []string{specificHeader, "features.apps = false", dottedOther}, reject: []string{featuresHeader},
		},
		{
			name: "apps same value in inline features preserved", content: specific + inlineAppsOff + "\n", choose: apps(false),
			want: []string{inlineAppsOff}, reject: []string{featuresHeader},
		},
		{
			name: "apps default false absent from inline features preserved", content: specific + inline + "\n", choose: apps(false),
			want: []string{inline}, reject: []string{"apps = false", featuresHeader},
		},
		{
			name: "apps ignores commented inline features", content: specific + "# " + inlineAppsOn + "\n", choose: apps(false),
			want: []string{"# " + inlineAppsOn, featuresHeader, "apps = false"},
		},
		{
			name: "apps skipped when codex disabled", content: enabled, choose: all(codexOff, apps(false)),
			want: []string{"[agents.codex]", "enabled = false"}, reject: []string{featuresHeader, "apps = false"},
		},
		{
			name: "plugins disabled on fresh config", content: enabled, choose: plugins(false),
			want: []string{featuresHeader, "plugins = false"},
		},
		{
			name: "plugins updates existing dotted value", content: specific + "features.plugins = true\n" + dottedOther + "\n", choose: plugins(false),
			want:   []string{specificHeader, "features.plugins = false", dottedOther},
			reject: []string{"features.plugins = true", featuresHeader},
		},
		{
			// Keeping plugins enabled already matches the native default.
			name: "plugins keep enabled absent from inline features preserved", content: specific + inline + "\n", choose: plugins(true),
			want: []string{inline}, reject: []string{"features.plugins = true", featuresHeader},
		},
		{
			name: "browser disabled on fresh config", content: enabled, choose: disableBrowser(true),
			want: []string{featuresHeader, "browser_use = false", "in_app_browser = false", "computer_use = false"},
		},
		{
			name: "browser disabled alongside existing apps", content: features + "apps = false\n", choose: disableBrowser(true),
			want: []string{"apps = false", "browser_use = false", "in_app_browser = false", "computer_use = false"},
		},
		{
			name: "browser and apps both disabled on fresh config", content: enabled, choose: all(apps(false), disableBrowser(true)),
			want: []string{featuresHeader, "apps = false", "browser_use = false"},
		},
		{
			name: "browser writes dotted features into parent section", content: specific + dottedOther + "\n", choose: disableBrowser(true),
			want: []string{"features.browser_use = false", dottedOther}, reject: []string{featuresHeader},
		},
		{
			name: "browser clear absent from inline features preserved", content: specific + inline + "\n", choose: disableBrowser(false),
			want: []string{inline}, reject: []string{"browser_use"},
		},
		{
			name: "browser not disabled adds no features section", content: enabled, choose: disableBrowser(false),
			reject: []string{featuresHeader, "browser_use"},
		},
		{
			name: "browser skipped when codex disabled", content: enabled, choose: all(codexOff, disableBrowser(true)),
			reject: []string{"browser_use"},
		},
		{
			name:    "all toggles apply under VS Code only",
			content: "\n[agents.codex]\nenabled = false\n\n[agents.vscode]\nenabled = true\n",
			choose:  all(chooseAgent(AgentVSCode, true), apps(true), plugins(false), disableBrowser(true)),
			want:    []string{"apps = true", "plugins = false", "browser_use = false"},
		},
	}
	// Changes that need an inline-table edit surface the limitation instead of
	// silently leaving the old value in place.
	for _, tc := range []struct {
		name, inline string
		choose       func(*Choices)
	}{
		{"apps change", inlineAppsOn, apps(false)},
		{"plugins change", "features = { plugins = true, multi_agent = true }", plugins(false)},
		// Plugins default to enabled, so omitting them leaves them on.
		{"plugins disable absent", inline, plugins(false)},
		{"browser disable", inline, disableBrowser(true)},
		{"browser clear pinned", "features = { browser_use = false, multi_agent = true }", disableBrowser(false)},
	} {
		cases = append(cases, patchCase{
			name: tc.name + " in inline features errors", content: specific + tc.inline + "\n", choose: tc.choose, wantErr: "inline table syntax",
		})
	}
	runPatchCases(t, cases)
}

func TestReadCodexFeatureValueOr(t *testing.T) {
	tests := []struct {
		name          string
		agentSpecific map[string]any
		key           string
		def           bool
		want          bool
	}{
		{"missing agent_specific returns apps default", nil, config.CodexFeatureAppsKey, codexFeatureDefaultApps, false},
		{"missing agent_specific returns plugins default", nil, config.PluginsKey, codexFeatureDefaultPlugins, true},
		{"missing features returns default", map[string]any{"other": true}, config.CodexFeatureAppsKey, codexFeatureDefaultApps, false},
		{"features wrong type returns default", map[string]any{"features": "not-a-map"}, config.CodexFeatureAppsKey, codexFeatureDefaultApps, false},
		{"value wrong type returns default", map[string]any{"features": map[string]any{"apps": "yes"}}, config.CodexFeatureAppsKey, codexFeatureDefaultApps, false},
		{"other key absent returns default", map[string]any{"features": map[string]any{"plugins": true}}, config.CodexFeatureAppsKey, codexFeatureDefaultApps, false},
		{"apps true", map[string]any{"features": map[string]any{"apps": true}}, config.CodexFeatureAppsKey, codexFeatureDefaultApps, true},
		{"apps false", map[string]any{"features": map[string]any{"apps": false}}, config.CodexFeatureAppsKey, codexFeatureDefaultApps, false},
		{"plugins true", map[string]any{"features": map[string]any{"plugins": true}}, config.PluginsKey, codexFeatureDefaultPlugins, true},
		{"plugins false overrides default", map[string]any{"features": map[string]any{"plugins": false}}, config.PluginsKey, codexFeatureDefaultPlugins, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, readCodexFeatureValueOr(tt.agentSpecific, tt.key, tt.def))
		})
	}
}

func TestPatchConfig_ClaudeDisableToggles(t *testing.T) {
	const claude = "\n[agents.claude]\nenabled = true\n"
	// User arrays co-listed with the question-tool flag must survive verbatim and
	// uncommented in either toggle state; clobbering them was a past bug.
	const deny = `agent_specific.permissions.deny = ["Bash(rm:*)"]`
	const hook = `agent_specific.hooks.PreToolUse = [{ matcher = "Write" }]`
	const questionToolWithUserArrays = claude + "disable_question_tool = true\n" + deny + "\n" + hook + "\n"
	disableIDE := func(c *Choices) { c.ClaudeDisableIDEReadingTouched, c.ClaudeDisableIDEReading = true, true }
	disableMemory := func(c *Choices) { c.ClaudeDisableMemoryTouched, c.ClaudeDisableMemory = true, true }
	disableQuestionTool := func(disable bool) func(*Choices) {
		return func(c *Choices) { c.ClaudeDisableQuestionToolTouched, c.ClaudeDisableQuestionTool = true, disable }
	}

	runPatchCases(t, []patchCase{
		{
			name: "IDE reading", choose: disableIDE,
			content: claude,
			want:    []string{`agent_specific.env.CLAUDE_CODE_AUTO_CONNECT_IDE = "false"`},
		},
		{
			name:    "connectors",
			content: claude,
			choose:  func(c *Choices) { c.ClaudeDisableConnectorsTouched, c.ClaudeDisableConnectors = true, true },
			want:    []string{`agent_specific.env.ENABLE_CLAUDEAI_MCP_SERVERS = "false"`},
		},
		{
			name: "memory", choose: disableMemory,
			content: claude,
			want:    []string{"agent_specific.autoMemoryEnabled = false"},
		},
		{
			// Sync injects the deny rule and hook, so the wizard never edits those arrays.
			name: "question tool writes typed flag", choose: disableQuestionTool(true),
			content: claude,
			want:    []string{"disable_question_tool = true"},
			reject:  []string{"agent_specific.permissions.deny", "agent_specific.hooks.PreToolUse"},
		},
		{
			name: "question tool disabled preserves user deny and hooks", choose: disableQuestionTool(true),
			content: questionToolWithUserArrays,
			want:    []string{deny, hook, "disable_question_tool = true"},
			reject:  []string{"# agent_specific.permissions.deny", "# agent_specific.hooks.PreToolUse"},
		},
		{
			name: "question tool enabled preserves user deny and hooks", choose: disableQuestionTool(false),
			content: questionToolWithUserArrays,
			want:    []string{deny, hook, "# disable_question_tool"},
			reject:  []string{"# agent_specific.permissions.deny", "# agent_specific.hooks.PreToolUse"},
		},
		{
			// A dotted key in [agents.claude] would redefine the env table.
			name: "IDE reading writes into expanded env section", choose: disableIDE,
			content: claude + "\n[agents.claude.agent_specific.env]\nSOME_OTHER = \"value\"\n",
			want:    []string{"[agents.claude.agent_specific.env]", `SOME_OTHER = "value"`, `CLAUDE_CODE_AUTO_CONNECT_IDE = "false"`},
			reject:  []string{"agent_specific.env.CLAUDE_CODE_AUTO_CONNECT_IDE"},
		},
		{
			name: "IDE reading writes dotted env into parent section", choose: disableIDE,
			content: claude + "\n[agents.claude.agent_specific]\nfoo = \"bar\"\n",
			want:    []string{"[agents.claude.agent_specific]", `env.CLAUDE_CODE_AUTO_CONNECT_IDE = "false"`},
			reject:  []string{"agent_specific.env.CLAUDE_CODE_AUTO_CONNECT_IDE"},
		},
		{
			name: "memory writes into expanded parent section", choose: disableMemory,
			content: claude + "\n[agents.claude.agent_specific]\nautoMemoryEnabled = true\n",
			want:    []string{"[agents.claude.agent_specific]", "autoMemoryEnabled = false"},
			reject:  []string{"autoMemoryEnabled = true"},
		},
		{
			name:    "skipped when claude disabled",
			content: claude,
			choose: func(c *Choices) {
				c.EnabledAgentsTouched = true
				c.EnabledAgents[AgentClaude], c.EnabledAgents[AgentClaudeVSCode] = false, false
				disableMemory(c)
			},
			reject: []string{"autoMemoryEnabled"},
		},
		{
			name:    "applies under Claude VS Code only",
			content: "\n[agents.claude]\nenabled = false\n\n[agents.claude_vscode]\nenabled = true\n",
			choose: func(c *Choices) {
				c.EnabledAgentsTouched, c.EnabledAgents[AgentClaudeVSCode] = true, true
				disableMemory(c)
			},
			want: []string{"agent_specific.autoMemoryEnabled = false"},
		},
		{
			name: "creates claude section when absent", choose: disableMemory,
			content: "\n[agents.codex]\nenabled = true\n",
			want:    []string{"[agents.claude]", "agent_specific.autoMemoryEnabled = false"},
		},
	})
}

func TestPatchConfig_GrokDisableMemory(t *testing.T) {
	content := "\n[agents.grok]\nenabled = true\nmodel = \"grok-4.6\"\n"
	disable := func(disabled bool) func(*Choices) {
		return func(c *Choices) { c.GrokDisableMemoryTouched, c.GrokDisableMemory = true, disabled }
	}
	runPatchCases(t, []patchCase{
		{
			name: "disabled", content: content, choose: disable(true),
			order: []string{`model = "grok-4.6"`, "disable_memory = true"},
			check: func(t *testing.T, out string) {
				runPatchCases(t, []patchCase{{
					name: "then enabled", content: out, choose: disable(false),
					want: []string{"# disable_memory = true"}, reject: []string{"\ndisable_memory = true"},
				}})
			},
		},
	})
}

// Assembly must leave source documents intact when mutating selected sections,
// catalog defaults, custom servers, and the nested tables of those servers.
func TestAssembleCanonicalConfig_DoesNotMutateSourceDocuments(t *testing.T) {
	currentContent := `[approvals]
mode = "mcp"
[warnings]
instruction_token_threshold = 1
noise_mode = "keep"
[mcp]
[[mcp.servers]]
id = "default"
enabled = true
transport = "stdio"
headers = { old = "remove" }
[mcp.servers.env]
KEEP = "value"
[mcp.servers.headers]
Old = "remove"
# keep default comment
[[mcp.servers]]
id = "custom"
enabled = true
transport = "stdio"
command = "run"
[mcp.servers.headers]
Old = "remove"
# keep custom comment
`
	templateContent := `[approvals]
mode = "all"
[agents.claude]
enabled = false
model = "template"
[warnings]
instruction_token_threshold = 10
[mcp]
`
	catalogContent := `[[mcp.servers]]
id = "default"
enabled = true
[[mcp.servers]]
id = "missing"
enabled = false
transport = "stdio"
headers = { old = "remove" }
[mcp.servers.env]
KEEP = "value"
[mcp.servers.headers]
Old = "remove"
# keep catalog comment
`
	current := tomlpatch.NewEditor(currentContent)
	template := tomlpatch.NewEditor(templateContent)
	catalog := tomlpatch.NewEditor(catalogContent)
	choices := NewChoices()
	choices.ApprovalModeTouched, choices.ApprovalMode = true, "all"
	choices.EnabledAgentsTouched = true
	choices.EnabledAgents[AgentClaude] = true
	choices.AgentModels[AgentClaude] = AgentModelChoice{ModelTouched: true, Model: "updated"}
	choices.WarningsEnabledTouched, choices.WarningsEnabled = true, false
	choices.DefaultMCPServers = []DefaultMCPServer{{ID: "default"}, {ID: "missing"}}
	choices.EnabledMCPServersTouched = true
	choices.EnabledMCPServers = map[string]bool{"default": false, "missing": true}
	choices.CustomMCPServersTouched = true
	choices.CustomMCPServersEnabled = map[string]bool{"custom": false}

	output, err := assembleCanonicalConfig(current, template, catalog, choices)
	require.NoError(t, err)
	assert.Contains(t, strings.Join(output, "\n"), `model = "updated"`)
	assert.Equal(t, tomlpatch.NewEditor(currentContent), current)
	assert.Equal(t, tomlpatch.NewEditor(templateContent), template)
	assert.Equal(t, tomlpatch.NewEditor(catalogContent), catalog)
}

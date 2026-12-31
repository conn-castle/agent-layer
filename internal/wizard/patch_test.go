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
	t.Run("invalid TOML", func(t *testing.T) {
		_, err := PatchConfig("[broken", &Choices{})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "parse config")
	})

	t.Run("no default servers for mcp toggle", func(t *testing.T) {
		choices := NewChoices()
		choices.EnabledMCPServersTouched = true
		_, err := PatchConfig("[mcp]", choices)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "default MCP servers are required")
	})

	t.Run("missing default server selected without template block", func(t *testing.T) {
		choices := NewChoices()
		choices.EnabledMCPServersTouched = true
		choices.EnabledMCPServers = map[string]bool{"does-not-exist": true}
		choices.DefaultMCPServers = []DefaultMCPServer{{ID: "does-not-exist"}}

		_, err := PatchConfig("", choices)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing default MCP server template")
	})
}

func TestPatchConfig_CanonicalOrder(t *testing.T) {
	content := `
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
`
	out, err := PatchConfig(content, NewChoices())
	require.NoError(t, err)

	idxApprovals := strings.Index(out, "[approvals]")
	idxAntigravity := strings.Index(out, "[agents.antigravity]")
	idxMCP := strings.Index(out, "[mcp]")
	idxWarnings := strings.Index(out, "[warnings]")

	require.NotEqual(t, -1, idxApprovals)
	require.NotEqual(t, -1, idxAntigravity)
	require.NotEqual(t, -1, idxMCP)
	require.NotEqual(t, -1, idxWarnings)

	assert.Less(t, idxApprovals, idxAntigravity)
	assert.Less(t, idxMCP, idxWarnings)
}

func TestPatchConfig_UpdatesMuseSection(t *testing.T) {
	content := "[agents.muse]\nenabled = false\n# model = \"\"\n# reasoning_effort = \"\"\n"
	choices := NewChoices()
	choices.EnabledAgentsTouched = true
	choices.EnabledAgents[AgentMuse] = true
	choices.AgentModels[AgentMuse] = AgentModelChoice{ModelTouched: true, Model: "muse-spark", ReasoningTouched: true, Reasoning: "high"}
	choices.MuseLocalConfigDir, choices.MuseLocalConfigDirTouched = true, true
	out, err := PatchConfig(content, choices)
	require.NoError(t, err)
	assert.Contains(t, out, "[agents.muse]")
	assert.Contains(t, out, "\nlocal_config_dir = true")
	assert.Contains(t, out, "enabled = true")
	assert.Contains(t, out, `model = "muse-spark"`)
	assert.Contains(t, out, `reasoning_effort = "high"`)

	choices.MuseLocalConfigDir = false
	out, err = PatchConfig(out, choices)
	require.NoError(t, err)
	assert.Contains(t, out, "# local_config_dir")
	assert.NotContains(t, out, "\nlocal_config_dir = true")
}

func TestOrderedWizardSections_UsesPreferredOrderWithTemplateFallback(t *testing.T) {
	templateOrder := []string{
		"warnings",
		"mcp",
		"agents.antigravity",
		"approvals",
		"custom.section",
		"agents.codex",
	}
	got := orderedWizardSections(templateOrder)
	want := []string{
		"approvals",
		"agents.antigravity",
		"agents.codex",
		"mcp",
		"warnings",
		"custom.section",
	}
	require.Equal(t, want, got)
}

func TestPreferredWizardSectionOrder_CoversAllSupportedAgents(t *testing.T) {
	agents := SupportedAgents()
	sectionSet := make(map[string]struct{}, len(preferredWizardSectionOrder))
	for _, name := range preferredWizardSectionOrder {
		sectionSet[name] = struct{}{}
	}
	for _, agent := range agents {
		key := "agents." + agent
		if _, ok := sectionSet[key]; !ok {
			t.Errorf("SupportedAgents() includes %q but preferredWizardSectionOrder is missing %q", agent, key)
		}
	}
}

func TestPatchConfig_MCPServerOrdering(t *testing.T) {
	defaults, err := loadDefaultMCPServers()
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(defaults), 2)

	firstID := defaults[0].ID
	secondID := defaults[1].ID

	content := fmt.Sprintf(`
[mcp]
[[mcp.servers]]
id = "%s"
enabled = false
command = "custom"

[[mcp.servers]]
id = "custom"
enabled = true

[[mcp.servers]]
id = "%s"
enabled = true
`, secondID, firstID)

	choices := NewChoices()
	choices.DefaultMCPServers = defaults

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	idxFirst := strings.Index(out, fmt.Sprintf("id = \"%s\"", firstID))
	idxSecond := strings.Index(out, fmt.Sprintf("id = \"%s\"", secondID))
	idxCustom := strings.Index(out, "id = \"custom\"")

	require.NotEqual(t, -1, idxFirst)
	require.NotEqual(t, -1, idxSecond)
	require.NotEqual(t, -1, idxCustom)

	assert.Less(t, idxFirst, idxSecond)
	assert.Less(t, idxSecond, idxCustom)
	assert.Contains(t, out, "command = \"custom\"")
}

func TestPatchConfig_OptionalModelCleared(t *testing.T) {
	content := `
[agents.claude]
enabled = true
model = "custom"
`
	choices := NewChoices()
	choices.AgentModels[AgentClaude] = AgentModelChoice{ModelTouched: true, Model: ""}

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	assert.NotContains(t, out, "model = \"custom\"")
	assert.Contains(t, out, "# model =")
}

// patchCase is one PatchConfig scenario. A successful output must be valid TOML,
// contain every want string, omit every reject string, and satisfy check if set.
type patchCase struct {
	name    string
	content string
	choose  func(*Choices)
	want    []string
	reject  []string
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
			require.NoError(t, toml.Unmarshal([]byte(out), &map[string]any{}), "patched output must be valid TOML")
			for _, want := range tc.want {
				assert.Contains(t, out, want)
			}
			for _, reject := range tc.reject {
				assert.NotContains(t, out, reject)
			}
			if tc.check != nil {
				tc.check(t, out)
			}
		})
	}
}

func TestPatchConfig_AntigravityModel(t *testing.T) {
	const enabled = "\n[agents.antigravity]\nenabled = true\n"
	setModel := func(model string) func(*Choices) {
		return func(c *Choices) {
			c.AgentModels[AgentAntigravity] = AgentModelChoice{ModelTouched: true, Model: model}
		}
	}
	runPatchCases(t, []patchCase{
		{
			name:    "untouched does not write default",
			content: enabled,
			reject:  []string{"\nmodel =", "[agents.antigravity.agent_specific]"},
		},
		{
			name:    "writes model",
			content: enabled,
			choose:  setModel("Gemini 3.5 Flash (High)"),
			want:    []string{`model = "Gemini 3.5 Flash (High)"`},
			reject:  []string{"agent_specific.model"},
		},
		{
			name:    "preserves unrelated agent_specific",
			content: enabled + "\n[agents.antigravity.agent_specific]\nother = true\n",
			choose:  setModel("Gemini 3.1 Pro (High)"),
			want:    []string{"[agents.antigravity.agent_specific]", `model = "Gemini 3.1 Pro (High)"`, "other = true"},
		},
		{
			name:    "blank comments existing model",
			content: enabled + "model = \"Gemini 3.1 Pro (High)\"\n",
			choose:  setModel(""),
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
				setModel("Gemini 3.5 Flash (High)")(c)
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

func TestPatchConfig_WarningsDisabledRemovesSection(t *testing.T) {
	content := `
[warnings]
instruction_token_threshold = 100
`
	choices := NewChoices()
	choices.WarningsEnabledTouched = true
	choices.WarningsEnabled = false

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	assert.NotContains(t, out, "[warnings]")
}

func TestPatchConfig_WarningsDisabledKeepsNonThresholdKeys(t *testing.T) {
	content := `
[warnings]
version_update_on_sync = true
noise_mode = "quiet"
instruction_token_threshold = 100
mcp_server_threshold = 15
mcp_tools_total_threshold = 60
mcp_server_tools_threshold = 25
mcp_schema_tokens_total_threshold = 30000
mcp_schema_tokens_server_threshold = 20000
`
	choices := NewChoices()
	choices.WarningsEnabledTouched = true
	choices.WarningsEnabled = false

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	var parsed struct {
		Warnings map[string]any `toml:"warnings"`
	}
	require.NoError(t, toml.Unmarshal([]byte(out), &parsed))
	assert.Equal(t, map[string]any{"version_update_on_sync": true, "noise_mode": "quiet"}, parsed.Warnings)

	quotedOut, err := PatchConfig("\n[warnings]\n# keep note\n\"custom=key\" = true\ninstruction_token_threshold = 100\n", choices)
	require.NoError(t, err)
	assert.Contains(t, quotedOut, "# keep note")
	assert.Contains(t, quotedOut, `"custom=key" = true`)
}

func TestPatchConfig_WarningsDisabledWithoutSectionAddsNone(t *testing.T) {
	choices := NewChoices()
	choices.WarningsEnabledTouched = true
	choices.WarningsEnabled = false

	out, err := PatchConfig("[approvals]\nmode = \"all\"\n", choices)
	require.NoError(t, err)

	assert.NotContains(t, out, "[warnings]")
	assert.NotContains(t, out, "version_update_on_sync")
}

func TestPatchConfig_PreservesLeadingComments(t *testing.T) {
	content := `
[approvals]
# This comment should be preserved
mode = "mcp"
`
	choices := NewChoices()
	choices.ApprovalModeTouched = true
	choices.ApprovalMode = "all"

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	assert.Contains(t, out, "# This comment should be preserved")
	assert.Contains(t, out, `mode = "all"`)
}

func TestPatchConfig_InlineCommentsOnTemplateKeys(t *testing.T) {
	// Per README: "Inline comments on modified lines may be moved to leading comments or removed"
	// When a key exists in the template, the template formatting takes precedence.
	// This test verifies the value is updated correctly regardless of inline comment handling.
	content := `
[agents.antigravity]
enabled = true # user comment
`
	choices := NewChoices()
	choices.EnabledAgentsTouched = true
	choices.EnabledAgents = map[string]bool{"antigravity": false}

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	// Value should be updated
	lines := strings.Split(out, "\n")
	foundAntigravity := false
	for i, line := range lines {
		if strings.Contains(line, "[agents.antigravity]") {
			foundAntigravity = true
			for j := i + 1; j < len(lines) && j < i+5; j++ {
				if strings.Contains(lines[j], "enabled") && !strings.HasPrefix(strings.TrimSpace(lines[j]), "#") {
					assert.Contains(t, lines[j], "enabled = false", "enabled should be false")
					break
				}
			}
			break
		}
	}
	assert.True(t, foundAntigravity, "should find antigravity section")
}

func TestPatchConfig_InlineCommentsOnCustomKeys(t *testing.T) {
	// For keys that don't exist in the template, the user's inline comment should be preserved
	content := `
[custom_section]
custom_key = "old_value" # important note
`
	choices := NewChoices()

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	// Custom section preserved with inline comment
	assert.Contains(t, out, `custom_key = "old_value"`)
	assert.Contains(t, out, "# important note")
}

func TestPatchConfig_PreservesExtraSections(t *testing.T) {
	content := `
[approvals]
mode = "mcp"

[custom_section]
custom_key = "custom_value"

[another_custom]
foo = "bar"
`
	choices := NewChoices()

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	assert.Contains(t, out, "[custom_section]")
	assert.Contains(t, out, `custom_key = "custom_value"`)
	assert.Contains(t, out, "[another_custom]")
	assert.Contains(t, out, `foo = "bar"`)
}

func TestPatchConfig_PreservesSectionsAfterStringEndingInQuotes(t *testing.T) {
	content := `
[custom_section]
quote = """"This," she said, "is just a pointless statement.""""
notes = """
[fake_section]
"""

[approvals]
mode = "none"
`
	choices := NewChoices()

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, toml.Unmarshal([]byte(out), &parsed))
	custom := parsed["custom_section"].(map[string]any)
	assert.Equal(t, `"This," she said, "is just a pointless statement."`, custom["quote"])
	assert.Equal(t, "[fake_section]\n", custom["notes"])
	assert.Equal(t, "none", parsed["approvals"].(map[string]any)["mode"])
	assert.NotContains(t, parsed, "fake_section")
}

func TestPatchConfig_PreservesCodexAgentSpecificFeatures(t *testing.T) {
	content := `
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
`
	choices := NewChoices()
	choices.ApprovalModeTouched = true
	choices.ApprovalMode = "all"
	choices.EnabledAgentsTouched = true
	choices.EnabledAgents = map[string]bool{AgentCodex: true}
	choices.AgentModels[AgentCodex] = AgentModelChoice{ModelTouched: true, Model: "gpt-5.3-codex", ReasoningTouched: true, Reasoning: "xhigh"}

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	assert.Contains(t, out, `[agents.codex.agent_specific]`)
	assert.Contains(t, out, `note = "keep this"`)
	assert.Contains(t, out, `[agents.codex.agent_specific.features]`)
	assert.Contains(t, out, `multi_agent = true`)
	assert.Contains(t, out, `prevent_idle_sleep = true`)
}

func TestPatchConfig_ExtraSectionsSortedAlphabetically(t *testing.T) {
	content := `
[approvals]
mode = "mcp"

[zebra_section]
z = 1

[alpha_section]
a = 2
`
	choices := NewChoices()

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	idxAlpha := strings.Index(out, "[alpha_section]")
	idxZebra := strings.Index(out, "[zebra_section]")

	require.NotEqual(t, -1, idxAlpha)
	require.NotEqual(t, -1, idxZebra)
	assert.Less(t, idxAlpha, idxZebra, "extra sections should be sorted alphabetically")
}

func TestPatchConfig_MCPServerWithoutID(t *testing.T) {
	content := `
[mcp]

[[mcp.servers]]
enabled = true
command = "no-id-server"

[[mcp.servers]]
id = "has-id"
enabled = false
`
	defaults, err := loadDefaultMCPServers()
	require.NoError(t, err)

	choices := NewChoices()
	choices.DefaultMCPServers = defaults
	choices.EnabledMCPServersTouched = true
	choices.EnabledMCPServers = map[string]bool{"has-id": true}

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	// Server without ID should be preserved as-is
	assert.Contains(t, out, `command = "no-id-server"`)
	// Server with ID should be updated
	assert.Contains(t, out, `id = "has-id"`)
}

func TestPatchConfig_ApprovalModeChange(t *testing.T) {
	content := `
[approvals]
mode = "none"
`
	choices := NewChoices()
	choices.ApprovalModeTouched = true
	choices.ApprovalMode = "all"

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	assert.Contains(t, out, `mode = "all"`)
	assert.NotContains(t, out, `mode = "none"`)
}

func TestPatchConfig_EnableAgent(t *testing.T) {
	content := `
[agents.claude]
enabled = false
`
	choices := NewChoices()
	choices.EnabledAgentsTouched = true
	choices.EnabledAgents = map[string]bool{"claude": true}

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	// Find the claude section and verify enabled is true
	lines := strings.Split(out, "\n")
	foundClaude := false
	for i, line := range lines {
		if strings.Contains(line, "[agents.claude]") {
			foundClaude = true
			// Check the next few lines for enabled
			for j := i + 1; j < len(lines) && j < i+5; j++ {
				if strings.Contains(lines[j], "enabled") {
					assert.Contains(t, lines[j], "enabled = true", "claude should be enabled")
					break
				}
			}
			break
		}
	}
	assert.True(t, foundClaude, "should find claude section")
}

func TestPatchConfig_SetModel(t *testing.T) {
	content := `
[agents.codex]
enabled = true
`
	choices := NewChoices()
	choices.AgentModels[AgentCodex] = AgentModelChoice{ModelTouched: true, Model: "gpt-5"}

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	assert.Contains(t, out, `model = "gpt-5"`)
}

func TestPatchConfig_SetReasoningEffortAfterModel(t *testing.T) {
	for _, agent := range []string{AgentClaude, AgentCodex} {
		for _, modelLine := range []string{`model = "existing"`, `# model = "existing"`} {
			t.Run(agent+"/"+modelLine, func(t *testing.T) {
				content := fmt.Sprintf("[agents.%s]\nenabled = true\n%s\n", agent, modelLine)
				choices := NewChoices()
				choices.AgentModels[agent] = AgentModelChoice{ReasoningTouched: true, Reasoning: "high"}

				out, err := PatchConfig(content, choices)
				require.NoError(t, err)
				assert.Contains(t, out, modelLine+"\nreasoning_effort = \"high\"")
			})
		}
	}
}

func TestPatchConfig_EnableWarnings(t *testing.T) {
	content := ``

	choices := NewChoices()
	choices.WarningsEnabledTouched = true
	choices.WarningsEnabled = true
	choices.InstructionTokenThreshold = 10000
	choices.MCPServerThreshold = 15
	choices.MCPToolsTotalThreshold = 60
	choices.MCPServerToolsThreshold = 25
	choices.MCPSchemaTokensTotalThreshold = 30000
	choices.MCPSchemaTokensServerThreshold = 20000

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	assert.Contains(t, out, "[warnings]")
	assert.Contains(t, out, "instruction_token_threshold = 10000")
	assert.Contains(t, out, "mcp_server_threshold = 15")
	assert.Contains(t, out, "mcp_tools_total_threshold = 60")
	assert.Contains(t, out, "mcp_server_tools_threshold = 25")
	assert.Contains(t, out, "mcp_schema_tokens_total_threshold = 30000")
	assert.Contains(t, out, "mcp_schema_tokens_server_threshold = 20000")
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

	mcpToggle := NewChoices()
	mcpToggle.EnabledMCPServersTouched = true
	mcpToggle.EnabledMCPServers = map[string]bool{defaults[0].ID: true}
	mcpToggle.DefaultMCPServers = defaults

	// A default the user disabled keeps its block with enabled = false; re-applying
	// must not drift (no prune, no re-enable).
	mcpDisable := NewChoices()
	mcpDisable.EnabledMCPServersTouched = true
	mcpDisable.EnabledMCPServers = map[string]bool{defaults[0].ID: false}
	mcpDisable.DefaultMCPServers = defaults

	cases := []struct {
		name    string
		content string
		choices *Choices
	}{
		{
			name:    "approval mode change",
			content: "[approvals]\nmode = \"none\"\n",
			choices: func() *Choices {
				c := NewChoices()
				c.ApprovalModeTouched = true
				c.ApprovalMode = "all"
				return c
			}(),
		},
		{
			name:    "enable agent",
			content: "[agents.claude]\nenabled = false\n",
			choices: func() *Choices {
				c := NewChoices()
				c.EnabledAgentsTouched = true
				c.EnabledAgents = map[string]bool{AgentClaude: true}
				return c
			}(),
		},
		{
			name:    "set codex model and reasoning",
			content: "[agents.codex]\nenabled = true\n",
			choices: func() *Choices {
				c := NewChoices()
				c.AgentModels[AgentCodex] = AgentModelChoice{ModelTouched: true, Model: "gpt-5", ReasoningTouched: true, Reasoning: "high"}
				return c
			}(),
		},
		{
			name:    "codex apps toggle on",
			content: "[agents.codex]\nenabled = true\n",
			choices: func() *Choices {
				c := NewChoices()
				c.EnabledAgentsTouched = true
				c.EnabledAgents = map[string]bool{AgentCodex: true}
				c.CodexAppsTouched = true
				c.CodexApps = true
				return c
			}(),
		},
		{
			name:    "claude disable toggles on",
			content: "[agents.claude]\nenabled = true\n",
			choices: func() *Choices {
				c := NewChoices()
				c.ClaudeDisableIDEReadingTouched, c.ClaudeDisableIDEReading = true, true
				c.ClaudeDisableMemoryTouched, c.ClaudeDisableMemory = true, true
				c.ClaudeDisableQuestionToolTouched, c.ClaudeDisableQuestionTool = true, true
				return c
			}(),
		},
		{
			name:    "warnings enabled with thresholds",
			content: "",
			choices: func() *Choices {
				c := NewChoices()
				c.WarningsEnabledTouched = true
				c.WarningsEnabled = true
				c.InstructionTokenThreshold = 10000
				c.MCPServerThreshold = 15
				c.MCPToolsTotalThreshold = 60
				c.MCPServerToolsThreshold = 25
				c.MCPSchemaTokensTotalThreshold = 30000
				c.MCPSchemaTokensServerThreshold = 20000
				return c
			}(),
		},
		{
			name:    "warnings disabled removes section",
			content: "[warnings]\ninstruction_token_threshold = 5000\n",
			choices: func() *Choices {
				c := NewChoices()
				c.WarningsEnabledTouched = true
				c.WarningsEnabled = false
				return c
			}(),
		},
		{
			name:    "mcp server toggle",
			content: "[mcp]\n",
			choices: mcpToggle,
		},
		{
			name:    "mcp server disable-in-place",
			content: fmt.Sprintf("[mcp]\n\n[[mcp.servers]]\nid = %q\nenabled = true\ntransport = \"stdio\"\ncommand = \"npx\"\n", defaults[0].ID),
			choices: mcpDisable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first, err := PatchConfig(tc.content, tc.choices)
			require.NoError(t, err, "first pass must succeed")

			second, err := PatchConfig(first, tc.choices)
			require.NoError(t, err, "second pass must succeed")

			if first != second {
				t.Fatalf("PatchConfig is not idempotent for %q\n--- first pass ---\n%s\n--- second pass ---\n%s",
					tc.name, first, second)
			}
		})
	}
}

func TestPatchConfig_PreservesCustomArrayOfTables(t *testing.T) {
	content := `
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
`
	choices := NewChoices()

	out, err := PatchConfig(content, choices)
	require.NoError(t, err)

	// All custom array-of-table blocks should be preserved
	assert.Contains(t, out, "[[custom.items]]")
	assert.Contains(t, out, `name = "first"`)
	assert.Contains(t, out, `name = "second"`)
	assert.Contains(t, out, "[[another.array]]")
	assert.Contains(t, out, `id = "item1"`)

	// Count occurrences to ensure both custom.items blocks are present
	count := strings.Count(out, "[[custom.items]]")
	assert.Equal(t, 2, count, "both custom.items blocks should be preserved")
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
	const stdioServer = `
[mcp]

[[mcp.servers]]
id = "context7"
enabled = true
transport = "stdio"
command = "npx"
args = ["-y", "@upstash/context7-mcp@2.1.1"]
`
	const httpServer = `
[mcp]

[[mcp.servers]]
id = "myhttp"
enabled = true
transport = "http"
url = "https://api.example.com"
`
	enableDefault := func(id string) func(*Choices) {
		return func(c *Choices) {
			c.DefaultMCPServers = []DefaultMCPServer{{ID: id}}
			c.EnabledMCPServersTouched, c.EnabledMCPServers[id] = true, true
		}
	}
	runPatchCases(t, []patchCase{
		{
			// Every continuation line must go, not just the key line.
			name:    "http multiline args",
			content: httpServer + "args = [\n    \"--one\",\n    \"--two\",\n]\n",
			choose:  enableDefault("myhttp"),
			want:    []string{`url = "https://api.example.com"`},
			reject:  []string{"args", "--one", "--two"},
		},
		{
			// Regression: leftover headers failed validation after upgrading with
			// "headers are not allowed for stdio transport".
			name:    "stdio headers",
			content: stdioServer + "headers = { Authorization = \"Bearer ${TOKEN}\" }\n",
			choose:  enableDefault("context7"),
			want:    []string{`transport = "stdio"`, `command = "npx"`},
			reject:  []string{"headers"},
		},
		{
			// Regression: dotted keys (headers.Foo = "bar") were invisible to sanitizing.
			name:    "stdio dotted headers",
			content: stdioServer + "headers.Authorization = \"Bearer ${TOKEN}\"\nheaders.\"X-Tools\" = \"action_list\"\n",
			choose:  enableDefault("context7"),
			want:    []string{`transport = "stdio"`, `command = "npx"`},
			reject:  []string{"headers", "Authorization", "X-Tools"},
		},
		{
			// Regression: dotted keys (env.TOKEN = "val") were invisible to sanitizing.
			name:    "http dotted env",
			content: httpServer + "env.TOKEN = \"secret\"\nenv.PATH = \"/usr/bin\"\n",
			choose:  enableDefault("myhttp"),
			want:    []string{`transport = "http"`, `url = "https://api.example.com"`},
			reject:  []string{"env.TOKEN", "env.PATH", `"secret"`},
		},
	})
}

func TestPatchConfig_ArraySubTablesStayWithOwningElement(t *testing.T) {
	twoHTTPServers := `
[[mcp.servers]]
id = "alpha"
enabled = true
transport = "http"
url = "https://a.example"
[mcp.servers.headers]
Authorization = "Bearer ${AL_ALPHA}"

[[mcp.servers]]
id = "beta"
enabled = true
transport = "http"
url = "https://b.example"
[mcp.servers.headers]
Authorization = "Bearer ${AL_BETA}"
`
	multilineHeaders := func(quote string, extraQuotes int) string {
		triple := strings.Repeat(quote, 3)
		headers := "Authorization = " + triple + "Bearer ${AL_ALPHA}" + strings.Repeat(quote, extraQuotes) + triple + "\n" +
			"Notes = " + triple + "\n[[mcp.servers]]\n[mcp.servers.headers]\n" + triple
		return strings.Replace(twoHTTPServers, `Authorization = "Bearer ${AL_ALPHA}"`, headers, 1)
	}
	tests := []struct {
		name    string
		content string
		choices func() *Choices
		// expect adjusts the decoded input into the expected decoded output.
		expect          func(decoded map[string]any)
		wantServerOrder []string
	}{
		{name: "http headers", content: twoHTTPServers},
		{name: "basic header string closes with four quotes", content: multilineHeaders(`"`, 1)},
		{name: "basic header string closes with five quotes", content: multilineHeaders(`"`, 2)},
		{name: "literal header string closes with four quotes", content: multilineHeaders(`'`, 1)},
		{name: "literal header string closes with five quotes", content: multilineHeaders(`'`, 2)},
		{
			name: "stdio env followed by another server",
			content: `
[[mcp.servers]]
id = "alpha"
transport = "stdio"
command = "alpha"
[mcp.servers.env]
ALPHA_TOKEN = "${AL_ALPHA}"

[[mcp.servers]]
id = "beta"
transport = "stdio"
command = "beta"
`,
		},
		{
			name: "sub-table after an unrelated table",
			content: `
[[mcp.servers]]
id = "alpha"
transport = "stdio"
command = "alpha"

[warnings]
instruction_token_threshold = 50000

[mcp.servers.env]
ALPHA_TOKEN = "${AL_ALPHA}"

[[mcp.servers]]
id = "beta"
transport = "stdio"
command = "beta"
`,
		},
		{
			name: "warnings disabled keeps other settings and intervening server sub-table",
			content: `
[[mcp.servers]]
id = "alpha"
transport = "stdio"
command = "alpha"

[warnings]
instruction_token_threshold = 50000
noise_mode = "quiet"
version_update_on_sync = true

[mcp.servers.env]
ALPHA_TOKEN = "${AL_ALPHA}"

[[mcp.servers]]
id = "beta"
transport = "stdio"
command = "beta"
`,
			choices: func() *Choices {
				choices := NewChoices()
				choices.WarningsEnabledTouched = true
				choices.WarningsEnabled = false
				return choices
			},
			expect: func(decoded map[string]any) {
				delete(decoded["warnings"].(map[string]any), "instruction_token_threshold")
			},
		},
		{
			name: "custom server reordered after catalog default",
			content: `
[[mcp.servers]]
id = "beta"
enabled = true
transport = "http"
url = "https://b.example"
[mcp.servers.headers]
Authorization = "Bearer ${AL_BETA}"

[[mcp.servers]]
id = "tavily"
enabled = true
transport = "http"
url = "https://mcp.tavily.com/mcp/"
[mcp.servers.headers]
Authorization = "Bearer ${AL_TAVILY_API_KEY}"
`,
			wantServerOrder: []string{"tavily", "beta"},
		},
		{
			name: "catalog default disabled",
			content: `
[[mcp.servers]]
id = "tavily"
enabled = true
transport = "http"
url = "https://mcp.tavily.com/mcp/"
[mcp.servers.headers]
Authorization = "Bearer ${AL_TAVILY_API_KEY}"

[[mcp.servers]]
id = "beta"
enabled = true
transport = "http"
url = "https://b.example"
[mcp.servers.headers]
Authorization = "Bearer ${AL_BETA}"
`,
			choices: func() *Choices {
				choices := NewChoices()
				choices.DefaultMCPServers = []DefaultMCPServer{{ID: "tavily"}}
				choices.EnabledMCPServersTouched = true
				choices.EnabledMCPServers = map[string]bool{"tavily": false}
				return choices
			},
			expect: func(decoded map[string]any) {
				servers := decoded["mcp"].(map[string]any)["servers"].([]any)
				servers[0].(map[string]any)["enabled"] = false
			},
		},
		{
			name: "stdio drops incompatible headers sub-table",
			content: `
[[mcp.servers]]
id = "alpha"
transport = "stdio"
command = "alpha"
[mcp.servers.headers]
Authorization = "Bearer ${AL_ALPHA}"
[mcp.servers.env]
ALPHA_TOKEN = "${AL_ALPHA}"
`,
			expect: func(decoded map[string]any) {
				servers := decoded["mcp"].(map[string]any)["servers"].([]any)
				delete(servers[0].(map[string]any), "headers")
			},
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
			content: twoHTTPServers,
			choices: func() *Choices {
				choices := NewChoices()
				choices.CustomMCPServersTouched = true
				choices.CustomMCPServersEnabled = map[string]bool{"alpha": false}
				return choices
			},
			expect: func(decoded map[string]any) {
				servers := decoded["mcp"].(map[string]any)["servers"].([]any)
				servers[0].(map[string]any)["enabled"] = false
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			choices := NewChoices()
			if tt.choices != nil {
				choices = tt.choices()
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
				serversByID := func(servers any) map[string]any {
					byID := make(map[string]any)
					for _, server := range servers.([]any) {
						id := server.(map[string]any)["id"].(string)
						require.NotContains(t, byID, id)
						byID[id] = server
					}
					return byID
				}
				gotServers := got["mcp"].(map[string]any)["servers"]
				assert.Equal(t, serversByID(mcp["servers"]), serversByID(gotServers))
				if tt.wantServerOrder != nil {
					var ids []string
					for _, server := range gotServers.([]any) {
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

func TestPatchConfig_MCPTableAfterServersKeepsUserKey(t *testing.T) {
	content := `[[mcp.servers]]
id = "alpha"
transport = "http"
url = "https://a.example"
[mcp.servers.headers]
Authorization = "Bearer ${AL_ALPHA}"

[mcp]
user_key = "keep"
`
	out, err := PatchConfig(content, NewChoices())
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(out, `user_key = "keep"`))
	var decoded map[string]any
	require.NoError(t, toml.Unmarshal([]byte(out), &decoded))
	mcp := decoded["mcp"].(map[string]any)
	assert.Equal(t, "keep", mcp["user_key"])
	for _, server := range mcp["servers"].([]any) {
		assert.NotContains(t, server.(map[string]any), "user_key")
	}
}

func TestPatchConfig_ArraySubTablesKeepOriginalSpacing(t *testing.T) {
	server := `[[mcp.servers]]
id = "alpha"
transport = "http"
url = "https://a.example"

# auth for alpha
[mcp.servers.headers]
Authorization = "Bearer ${AL_ALPHA}"
X-Team = "alpha"`

	out, err := PatchConfig(server+"\n", NewChoices())
	require.NoError(t, err)
	assert.Contains(t, out, server)
}

func TestPatchConfig_DroppedSubTableKeepsNextServerComment(t *testing.T) {
	content := `[[mcp.servers]]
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
`
	out, err := PatchConfig(content, NewChoices())
	require.NoError(t, err)
	assert.NotContains(t, out, "leftover")
	assert.Contains(t, out, "command = \"alpha\"\n\n# beta: internal tools\n")
}

func TestSanitizeMCPServerBlock(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		wantKept []string
		wantGone []string
		// wantSubTables lists the sub-tables that must survive, in order.
		wantSubTables []string
	}{
		{
			name: "stdio drops headers",
			content: `
[[mcp.servers]]
id = "myserver"
enabled = true
transport = "stdio"
command = "npx"
args = ["-y", "some-package"]
headers = { Authorization = "Bearer ${TOKEN}" }
`,
			wantKept: []string{`transport = "stdio"`, `command = "npx"`, `id = "myserver"`},
			wantGone: []string{"headers"},
		},
		{
			name: "stdio drops url and http_transport",
			content: `
[[mcp.servers]]
id = "broken"
enabled = true
transport = "stdio"
command = "run"
url = "https://leftover.example.com"
http_transport = "streamable"
`,
			wantKept: []string{`command = "run"`},
			wantGone: []string{"url =", "http_transport"},
		},
		{
			name: "http drops command args and env",
			content: `
[[mcp.servers]]
id = "httpserver"
enabled = true
transport = "http"
url = "https://api.example.com"
command = "leftover"
args = ["--stale"]
env = { KEY = "value" }
`,
			wantKept: []string{`url = "https://api.example.com"`},
			wantGone: []string{"command =", "args =", "env ="},
		},
		{
			name: "preserves commented lines",
			content: `
[[mcp.servers]]
id = "myserver"
transport = "stdio"
command = "npx"
# headers = { old = "commented" }
headers = { Authorization = "Bearer ${TOKEN}" }
`,
			wantKept: []string{`# headers = { old = "commented" }`},
			wantGone: []string{"Authorization"},
		},
		{
			name: "no transport does nothing",
			content: `
[[mcp.servers]]
id = "notransport"
enabled = true
headers = { X = "kept" }
`,
			wantKept: []string{`headers = { X = "kept" }`},
		},
		{
			name: "stdio drops dotted headers",
			content: `
[[mcp.servers]]
id = "myserver"
enabled = true
transport = "stdio"
command = "npx"
headers.Authorization = "Bearer ${TOKEN}"
headers."X-Custom" = "value"
`,
			wantKept: []string{`transport = "stdio"`, `command = "npx"`, `id = "myserver"`},
			wantGone: []string{"headers", "Authorization", "X-Custom"},
		},
		{
			name: "http drops dotted env",
			content: `
[[mcp.servers]]
id = "myhttp"
enabled = true
transport = "http"
url = "https://api.example.com"
env.TOKEN = "secret"
env.PATH = "/usr/bin"
`,
			wantKept: []string{`transport = "http"`, `url = "https://api.example.com"`},
			wantGone: []string{"env", "TOKEN", "PATH"},
		},
		{
			name: "stdio drops headers sub-tables and keeps env",
			content: `
[[mcp.servers]]
id = "local"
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
			wantGone:      []string{"url ="},
		},
		{
			name: "http drops env sub-table and keeps headers",
			content: `
[[mcp.servers]]
id = "remote"
transport = "http"
url = "https://api.example.com"
command = "leftover"
[mcp.servers.env]
KEY = "leftover"
[mcp.servers.headers]
Authorization = "keep"
`,
			wantSubTables: []string{"mcp.servers.headers"},
			wantGone:      []string{"command ="},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := tomlpatch.NewEditor(tt.content)

			sanitizeMCPServerBlock(block)

			var subTables []string
			for _, table := range block.Tables()[1:] {
				subTables = append(subTables, tomlpatch.FormatDottedKeyPath(table.Path))
			}
			assert.Equal(t, tt.wantSubTables, subTables)
			joined := strings.Join(block.Lines, "\n")
			for _, kept := range tt.wantKept {
				assert.Contains(t, joined, kept)
			}
			for _, gone := range tt.wantGone {
				assert.NotContains(t, joined, gone)
			}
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
			patch := func(content string, enabled bool) string {
				choices := NewChoices()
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
		enabled  = "\n[agents.codex]\nenabled = true\n"
		specific = enabled + "\n[agents.codex.agent_specific]\n"
		features = enabled + "\n[agents.codex.agent_specific.features]\n"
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
	codexOff := func(c *Choices) { c.EnabledAgentsTouched, c.EnabledAgents[AgentCodex] = true, false }

	runPatchCases(t, []patchCase{
		{
			name:    "apps disabled on fresh config",
			content: enabled,
			choose:  apps(false),
			want:    []string{"[agents.codex.agent_specific.features]", "apps = false"},
			check: func(t *testing.T, out string) {
				// The new section must stay with the Codex config, before the next agent.
				codexIndex := strings.Index(out, "[agents.codex]\n")
				featuresIndex := strings.Index(out, "[agents.codex.agent_specific.features]\n")
				vscodeIndex := strings.Index(out, "[agents.vscode]\n")
				require.NotEqual(t, -1, codexIndex)
				assert.Less(t, codexIndex, featuresIndex)
				assert.Less(t, featuresIndex, vscodeIndex)
			},
		},
		{
			name:    "apps enabled is written explicitly",
			content: enabled,
			choose:  apps(true),
			want:    []string{"[agents.codex.agent_specific.features]", "apps = true"},
		},
		{
			name:    "apps adds to existing features",
			content: features + "multi_agent = true\nprevent_idle_sleep = true\n",
			choose:  apps(false),
			want:    []string{"[agents.codex.agent_specific.features]", "apps = false", "multi_agent = true", "prevent_idle_sleep = true"},
		},
		{
			name:    "apps updates existing value",
			content: features + "apps = true\nmulti_agent = true\n",
			choose:  apps(false),
			want:    []string{"apps = false", "multi_agent = true"},
			reject:  []string{"apps = true"},
		},
		{
			name:    "apps untouched preserves existing value",
			content: features + "apps = true\nmulti_agent = true\n",
			want:    []string{"apps = true", "multi_agent = true"},
			reject:  []string{"apps = false"},
		},
		{
			name:    "apps updates existing dotted value",
			content: specific + "features.apps = true\nfeatures.multi_agent = true\n",
			choose:  apps(false),
			want:    []string{"[agents.codex.agent_specific]", "features.apps = false", "features.multi_agent = true"},
			reject:  []string{"features.apps = true", "[agents.codex.agent_specific.features]"},
		},
		{
			name:    "apps uses dotted value beside other dotted features",
			content: specific + "features.multi_agent = true\n",
			choose:  apps(false),
			want:    []string{"[agents.codex.agent_specific]", "features.apps = false", "features.multi_agent = true"},
			reject:  []string{"[agents.codex.agent_specific.features]"},
		},
		{
			name:    "apps change in inline features errors",
			content: specific + "features = { apps = true, multi_agent = true }\n",
			choose:  apps(false),
			wantErr: "inline table syntax",
		},
		{
			name:    "apps same value in inline features preserved",
			content: specific + "features = { apps = false, multi_agent = true }\n",
			choose:  apps(false),
			want:    []string{"features = { apps = false, multi_agent = true }"},
			reject:  []string{"[agents.codex.agent_specific.features]"},
		},
		{
			name:    "apps default false absent from inline features preserved",
			content: specific + "features = { multi_agent = true }\n",
			choose:  apps(false),
			want:    []string{"features = { multi_agent = true }"},
			reject:  []string{"apps = false", "[agents.codex.agent_specific.features]"},
		},
		{
			name:    "apps ignores commented inline features",
			content: specific + "# features = { apps = true, multi_agent = true }\n",
			choose:  apps(false),
			want:    []string{"# features = { apps = true, multi_agent = true }", "[agents.codex.agent_specific.features]", "apps = false"},
		},
		{
			name:    "apps skipped when codex disabled",
			content: enabled,
			choose: func(c *Choices) {
				codexOff(c)
				apps(false)(c)
			},
			want:   []string{"[agents.codex]", "enabled = false"},
			reject: []string{"[agents.codex.agent_specific.features]", "apps = false"},
		},
		{
			name:    "plugins disabled on fresh config",
			content: enabled,
			choose:  plugins(false),
			want:    []string{"[agents.codex.agent_specific.features]", "plugins = false"},
		},
		{
			name:    "plugins updates existing dotted value",
			content: specific + "features.plugins = true\nfeatures.multi_agent = true\n",
			choose:  plugins(false),
			want:    []string{"[agents.codex.agent_specific]", "features.plugins = false", "features.multi_agent = true"},
			reject:  []string{"features.plugins = true", "[agents.codex.agent_specific.features]"},
		},
		{
			name:    "plugins change in inline features errors",
			content: specific + "features = { plugins = true, multi_agent = true }\n",
			choose:  plugins(false),
			wantErr: "inline table syntax",
		},
		{
			// Plugins default to enabled, so omitting them leaves them on: a requested
			// disable needs an inline-table edit and must not be silently dropped.
			name:    "plugins disable absent from inline features errors",
			content: specific + "features = { multi_agent = true }\n",
			choose:  plugins(false),
			wantErr: "inline table syntax",
		},
		{
			// Keeping plugins enabled already matches the native default.
			name:    "plugins keep enabled absent from inline features preserved",
			content: specific + "features = { multi_agent = true }\n",
			choose:  plugins(true),
			want:    []string{"features = { multi_agent = true }"},
			reject:  []string{"features.plugins = true", "[agents.codex.agent_specific.features]"},
		},
		{
			name:    "browser disabled on fresh config",
			content: enabled,
			choose:  disableBrowser(true),
			want:    []string{"[agents.codex.agent_specific.features]", "browser_use = false", "in_app_browser = false", "computer_use = false"},
		},
		{
			name:    "browser disabled alongside existing apps",
			content: features + "apps = false\n",
			choose:  disableBrowser(true),
			want:    []string{"apps = false", "browser_use = false", "in_app_browser = false", "computer_use = false"},
		},
		{
			name:    "browser and apps both disabled on fresh config",
			content: enabled,
			choose: func(c *Choices) {
				apps(false)(c)
				disableBrowser(true)(c)
			},
			want: []string{"[agents.codex.agent_specific.features]", "apps = false", "browser_use = false"},
		},
		{
			name:    "browser writes dotted features into parent section",
			content: specific + "features.multi_agent = true\n",
			choose:  disableBrowser(true),
			want:    []string{"features.browser_use = false", "features.multi_agent = true"},
			reject:  []string{"[agents.codex.agent_specific.features]"},
		},
		{
			name:    "browser disable in inline features errors",
			content: specific + "features = { multi_agent = true }\n",
			choose:  disableBrowser(true),
			wantErr: "inline table syntax",
		},
		{
			// Clearing the pinned key needs an inline-table edit, so surface the
			// limitation instead of silently leaving the pin in place.
			name:    "browser clear pinned in inline features errors",
			content: specific + "features = { browser_use = false, multi_agent = true }\n",
			choose:  disableBrowser(false),
			wantErr: "inline table syntax",
		},
		{
			name:    "browser clear absent from inline features preserved",
			content: specific + "features = { multi_agent = true }\n",
			choose:  disableBrowser(false),
			want:    []string{"features = { multi_agent = true }"},
			reject:  []string{"browser_use"},
		},
		{
			name:    "browser not disabled adds no features section",
			content: enabled,
			choose:  disableBrowser(false),
			reject:  []string{"[agents.codex.agent_specific.features]", "browser_use"},
		},
		{
			name:    "browser skipped when codex disabled",
			content: enabled,
			choose: func(c *Choices) {
				codexOff(c)
				disableBrowser(true)(c)
			},
			reject: []string{"browser_use"},
		},
		{
			name:    "all toggles apply under VS Code only",
			content: "\n[agents.codex]\nenabled = false\n\n[agents.vscode]\nenabled = true\n",
			choose: func(c *Choices) {
				c.EnabledAgentsTouched, c.EnabledAgents[AgentVSCode] = true, true
				apps(true)(c)
				plugins(false)(c)
				disableBrowser(true)(c)
			},
			want: []string{"apps = true", "plugins = false", "browser_use = false"},
		},
	})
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

func TestPatchConfig_ClaudeAndGrokDisableToggles(t *testing.T) {
	const claude = "\n[agents.claude]\nenabled = true\n"
	// User arrays co-listed with the question-tool flag must survive verbatim and
	// uncommented in either toggle state; clobbering them was a past bug.
	const questionToolWithUserArrays = claude + `disable_question_tool = true
agent_specific.permissions.deny = ["Bash(rm:*)"]
agent_specific.hooks.PreToolUse = [{ matcher = "Write" }]
`
	disableIDE := func(c *Choices) { c.ClaudeDisableIDEReadingTouched, c.ClaudeDisableIDEReading = true, true }
	disableMemory := func(c *Choices) { c.ClaudeDisableMemoryTouched, c.ClaudeDisableMemory = true, true }
	disableQuestionTool := func(disable bool) func(*Choices) {
		return func(c *Choices) { c.ClaudeDisableQuestionToolTouched, c.ClaudeDisableQuestionTool = true, disable }
	}
	disableGrokMemory := func(disable bool) func(*Choices) {
		return func(c *Choices) { c.GrokDisableMemoryTouched, c.GrokDisableMemory = true, disable }
	}

	runPatchCases(t, []patchCase{
		{
			name:    "IDE reading",
			content: claude,
			choose:  disableIDE,
			want:    []string{`agent_specific.env.CLAUDE_CODE_AUTO_CONNECT_IDE = "false"`},
		},
		{
			name:    "connectors",
			content: claude,
			choose:  func(c *Choices) { c.ClaudeDisableConnectorsTouched, c.ClaudeDisableConnectors = true, true },
			want:    []string{`agent_specific.env.ENABLE_CLAUDEAI_MCP_SERVERS = "false"`},
		},
		{
			name:    "memory",
			content: claude,
			choose:  disableMemory,
			want:    []string{"agent_specific.autoMemoryEnabled = false"},
		},
		{
			// Sync injects the deny rule and hook, so the wizard never edits those arrays.
			name:    "question tool writes typed flag",
			content: claude,
			choose:  disableQuestionTool(true),
			want:    []string{"disable_question_tool = true"},
			reject:  []string{"agent_specific.permissions.deny", "agent_specific.hooks.PreToolUse"},
		},
		{
			name:    "question tool disabled preserves user deny and hooks",
			content: questionToolWithUserArrays,
			choose:  disableQuestionTool(true),
			want:    []string{`agent_specific.permissions.deny = ["Bash(rm:*)"]`, `agent_specific.hooks.PreToolUse = [{ matcher = "Write" }]`, "disable_question_tool = true"},
			reject:  []string{"# agent_specific.permissions.deny", "# agent_specific.hooks.PreToolUse"},
		},
		{
			name:    "question tool enabled preserves user deny and hooks",
			content: questionToolWithUserArrays,
			choose:  disableQuestionTool(false),
			want:    []string{`agent_specific.permissions.deny = ["Bash(rm:*)"]`, `agent_specific.hooks.PreToolUse = [{ matcher = "Write" }]`, "# disable_question_tool"},
			reject:  []string{"# agent_specific.permissions.deny", "# agent_specific.hooks.PreToolUse"},
		},
		{
			// A dotted key in [agents.claude] would redefine the env table.
			name:    "IDE reading writes into expanded env section",
			content: claude + "\n[agents.claude.agent_specific.env]\nSOME_OTHER = \"value\"\n",
			choose:  disableIDE,
			want:    []string{"[agents.claude.agent_specific.env]", `SOME_OTHER = "value"`, `CLAUDE_CODE_AUTO_CONNECT_IDE = "false"`},
			reject:  []string{"agent_specific.env.CLAUDE_CODE_AUTO_CONNECT_IDE"},
		},
		{
			name:    "IDE reading writes dotted env into parent section",
			content: claude + "\n[agents.claude.agent_specific]\nfoo = \"bar\"\n",
			choose:  disableIDE,
			want:    []string{"[agents.claude.agent_specific]", `env.CLAUDE_CODE_AUTO_CONNECT_IDE = "false"`},
			reject:  []string{"agent_specific.env.CLAUDE_CODE_AUTO_CONNECT_IDE"},
		},
		{
			name:    "memory writes into expanded parent section",
			content: claude + "\n[agents.claude.agent_specific]\nautoMemoryEnabled = true\n",
			choose:  disableMemory,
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
			name:    "creates claude section when absent",
			content: "\n[agents.codex]\nenabled = true\n",
			choose:  disableMemory,
			want:    []string{"[agents.claude]", "agent_specific.autoMemoryEnabled = false"},
		},
		{
			name:    "grok memory",
			content: "\n[agents.grok]\nenabled = true\nmodel = \"grok-4.6\"\n",
			choose:  disableGrokMemory(true),
			want:    []string{"disable_memory = true"},
			check: func(t *testing.T, out string) {
				assert.Less(t, strings.Index(out, `model = "grok-4.6"`), strings.Index(out, "disable_memory = true"))

				choices := NewChoices()
				disableGrokMemory(false)(choices)
				out, err := PatchConfig(out, choices)
				require.NoError(t, err)
				assert.NotContains(t, out, "\ndisable_memory = true")
				assert.Contains(t, out, "# disable_memory = true")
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

package codexmerge

import (
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
)

func TestMergeRejectsInvalidGeneratedConfig(t *testing.T) {
	t.Parallel()
	_, _, err := Merge("config.toml", "", Managed{Content: "[broken\n"})
	require.ErrorContains(t, err, "generated Codex config is invalid TOML")
}

func TestMergePreservesInlineFloatAndMultilineBlankLines(t *testing.T) {
	t.Parallel()
	const existing = `developer_instructions = """
Para 1


Para 2
"""

[features]
code_mode = { ratio = 1.0, enabled = true }
`
	merged, _, err := Merge("config.toml", existing, Managed{Content: `[features.code_mode]
direct_only_tool_namespaces = ["mcp__agent_layer"]
`})
	require.NoError(t, err)
	var parsed map[string]any
	require.NoError(t, toml.Unmarshal([]byte(merged), &parsed))
	require.Equal(t, "Para 1\n\n\nPara 2\n", parsed["developer_instructions"])
	mode := parsed["features"].(map[string]any)["code_mode"].(map[string]any)
	require.Equal(t, 1.0, mode["ratio"])
	require.Equal(t, []any{"mcp__agent_layer"}, mode["direct_only_tool_namespaces"])
}

func TestCodexPathHandledElsewhere(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		config.CodexModelKey:                     true,
		"projects./repo":                         true,
		"features." + config.CodexFeatureAppsKey: true,
		"features.custom":                        false,
		"tui.status_line":                        true,
		"tui.notifications":                      false,
		"custom.leaf":                            false,
	} {
		require.Equal(t, want, codexPathHandledElsewhere(strings.Split(path, ".")), path)
	}
}

func TestHerdRHookReplacementAndCleanup(t *testing.T) {
	t.Parallel()
	const command = "exec al hook herdr codex # agent-layer-herdr"
	const notes = "notes = \"\"\"\n" + codexHerdRBeginMarker + "\nuser text\n" + codexHerdREndMarker + "\n\"\"\"\n"
	const trust = "[hooks.state]\ntrusted_hash = \"sha256:keep\""
	const previous = codexHerdRBeginMarker + `
[[hooks.SessionStart]]
[[hooks.SessionStart.hooks]]
type = "command"
command = "exec al hook herdr codex # agent-layer-herdr"
timeout = 5
` + trust + "\n" + codexHerdREndMarker + "\n"

	managed := Managed{Content: strings.Join(HerdRBlock(command), "\n"), HerdRCommand: command}
	for _, old := range []string{"", previous} {
		existing := notes + old
		merged, _, err := Merge("config.toml", existing, managed)
		require.NoError(t, err)
		require.NoError(t, toml.Unmarshal([]byte(merged), &map[string]any{}))
		require.Contains(t, merged, notes)
		require.Equal(t, 2, strings.Count(merged, codexHerdRBeginMarker))
		require.Contains(t, merged, "[[hooks.SessionStart]]")
		require.Contains(t, merged, "[[hooks.UserPromptSubmit]]")
		require.NotContains(t, merged, "[[hooks.Stop]]")
		require.NotContains(t, merged, "PermissionRequest")
		if old != "" {
			require.Contains(t, merged, trust)
		}
		for _, input := range []string{existing, merged} {
			clean, changed, err := RemoveManagedHooks("config.toml", input)
			require.NoError(t, err)
			require.Equal(t, input != notes, changed)
			var parsed map[string]any
			require.NoError(t, toml.Unmarshal([]byte(clean), &parsed))
			require.Contains(t, clean, notes)
			require.Equal(t, 1, strings.Count(clean, codexHerdRBeginMarker))
			require.NotContains(t, clean, "[[hooks.")
			if old != "" {
				require.Contains(t, clean, trust)
			} else {
				require.NotContains(t, parsed, "hooks")
			}
		}
	}
}

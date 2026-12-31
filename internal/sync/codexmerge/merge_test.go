package codexmerge

import (
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

const herdRTestCommand = "exec al hook herdr codex # agent-layer-herdr"

func TestMerge_FailsOnInvalidManagedFragment(t *testing.T) {
	t.Parallel()
	_, _, err := Merge("config.toml", "", Managed{
		Content:     "[broken\n",
		TrustedRoot: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "generated Codex config is invalid TOML") {
		t.Fatalf("expected invalid managed fragment error, got %v", err)
	}
}

func TestMerge_PreservesNestedInlineFloatAndMultilineBlankLines(t *testing.T) {
	t.Parallel()
	existing := Header + "\ndeveloper_instructions = \"\"\"\nPara 1\n\n\nPara 2\n\"\"\"\n\n[features]\ncode_mode = { ratio = 1.0, enabled = true }\n"
	managed := Managed{
		Content:     Header + "\n[features.code_mode]\ndirect_only_tool_namespaces = [\"mcp__agent_layer\"]\n",
		TrustedRoot: t.TempDir(),
	}
	merged, _, err := Merge("config.toml", existing, managed)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(merged), &parsed); err != nil {
		t.Fatalf("invalid TOML: %v\n%s", err, merged)
	}
	if got := parsed["developer_instructions"]; got != "Para 1\n\n\nPara 2\n" {
		t.Fatalf("developer_instructions = %q, want preserved triple newline", got)
	}
	if ratio, ok := tomlpatch.ValueAtPath(parsed, []string{"features", "code_mode", "ratio"}); !ok || ratio != float64(1.0) {
		t.Fatalf("features.code_mode.ratio = %#v (%T), want float64(1.0)", ratio, ratio)
	}
}

func TestCodexPathHandledElsewhere_ClassifiesManagedAndPassthroughPaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path []string
		want bool
	}{
		{path: []string{config.CodexModelKey}, want: true},
		{path: []string{config.CodexProjectsKey, "/repo"}, want: true},
		{path: []string{"features", config.CodexFeatureAppsKey}, want: true},
		{path: []string{"features", "custom"}, want: false},
		{path: []string{"tui", "status_line"}, want: true},
		{path: []string{"tui", "notifications"}, want: false},
		{path: []string{"custom", "leaf"}, want: false},
	}
	for _, tt := range tests {
		if got := codexPathHandledElsewhere(tt.path); got != tt.want {
			t.Fatalf("codexPathHandledElsewhere(%#v) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestCodexHerdRReplacementPreservesNativeTrustStateInsideOldMarker(t *testing.T) {
	editor := tomlpatch.NewEditor(strings.Join([]string{
		HerdRBeginMarker,
		"[[hooks.SessionStart]]",
		"[[hooks.SessionStart.hooks]]",
		`type = "command"`,
		`command = "exec al hook herdr codex # agent-layer-herdr"`,
		"timeout = 5",
		"[hooks.state]",
		`trusted_hash = "sha256:keep"`,
		HerdREndMarker,
	}, "\n"))
	if _, err := applyCodexHerdRHook(editor, "config.toml", herdRTestCommand); err != nil {
		t.Fatal(err)
	}
	output := editor.Render()
	if !strings.Contains(output, "[hooks.state]\ntrusted_hash = \"sha256:keep\"") || strings.Count(output, HerdRBeginMarker) != 1 {
		t.Fatalf("native trust state was not preserved during replacement:\n%s", output)
	}
	if !strings.Contains(output, "[[hooks.SessionStart]]") || !strings.Contains(output, "[[hooks.UserPromptSubmit]]") || strings.Contains(output, "[[hooks.Stop]]") {
		t.Fatalf("Codex HerdR must install only session-start and first-prompt hooks:\n%s", output)
	}
	if strings.Contains(output, "PermissionRequest") {
		t.Fatalf("Codex HerdR must not infer blocked from permission requests:\n%s", output)
	}
	if _, err := applyCodexHerdRHook(editor, "config.toml", ""); err != nil {
		t.Fatal(err)
	}
	output = editor.Render()
	if strings.Contains(output, HerdRBeginMarker) || !strings.Contains(output, "trusted_hash = \"sha256:keep\"") {
		t.Fatalf("native trust state was not preserved during cleanup:\n%s", output)
	}
}

func TestCodexHerdRIgnoresMarkersInsideMultilineStrings(t *testing.T) {
	notes := strings.Join([]string{
		`notes = """`,
		HerdRBeginMarker,
		"user text",
		HerdREndMarker,
		`"""`,
	}, "\n")
	managedEditor := tomlpatch.NewEditor("")
	if _, err := applyCodexHerdRHook(managedEditor, "config.toml", herdRTestCommand); err != nil {
		t.Fatal(err)
	}
	managed := managedEditor.Render()
	for name, content := range map[string]string{
		"string only":        notes,
		"string and managed": notes + "\n\n" + managed,
	} {
		t.Run(name, func(t *testing.T) {
			for _, command := range []string{herdRTestCommand, ""} {
				enabled := command != ""
				editor := tomlpatch.NewEditor(content)
				if _, err := applyCodexHerdRHook(editor, "config.toml", command); err != nil {
					t.Fatalf("enabled=%t: %v", enabled, err)
				}
				output := editor.Render()
				if !strings.HasPrefix(output, notes+"\n") {
					t.Fatalf("enabled=%t: multiline string content changed:\n%s", enabled, output)
				}
				var parsed map[string]any
				if err := toml.Unmarshal([]byte(output), &parsed); err != nil {
					t.Fatalf("enabled=%t: invalid TOML: %v\n%s", enabled, err, output)
				}
				_, hasHooks := parsed[nativehook.HooksKey]
				if hasHooks != enabled {
					t.Fatalf("enabled=%t: managed hook presence = %t:\n%s", enabled, hasHooks, output)
				}
			}
		})
	}
}

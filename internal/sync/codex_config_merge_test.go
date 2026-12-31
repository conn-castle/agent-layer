package sync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/sync/codexmerge"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

const codexUserStopForTest = `
[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "echo user"
timeout = 2
`

func TestWriteCodexConfig_MergesExistingConfig(t *testing.T) {
	t.Parallel()
	chimeMarkers := []string{codexChimeBeginMarker, agentLayerChimeMarker}
	unmanaged := codexProject(config.ApprovalModeNone, config.CodexConfig{})
	legacyChime := fmt.Sprintf("[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = %q\ntimeout = 5\n", chime.LegacyCodexHookCommand)
	multilineNotes := codexChimeBeginMarker + "\n[[hooks.Stop]]\n" + codexChimeEndMarker + "\n"

	for name, tc := range map[string]struct {
		existing string // <root> stands for the canonical root as a TOML key.
		project  *config.ProjectConfig
		want     []string
		unwanted []string
		counts   map[string]int
		values   map[string]any // Keyed by dotted path.
	}{
		"shared state": {
			existing: `# user note
# GENERATED FILE — MAY CONTAIN SECRETS
# This file is gitignored. Do not commit or share it.
# Source: .agent-layer/config.toml
# Regenerate: al sync


model = "old-model"
features = { apps = false, plugins = false, browser_use = false, custom = true }
tui.status_line = ["old-status"]

[projects.<root>]
trust_level = "untrusted"

[hooks.state]
last_seen = "keep"

[notices]
read = true

[mcp_servers."old"]
command = "old-tool"
`,
			project: codexProject(config.ApprovalModeYOLO,
				config.CodexConfig{Enabled: new(true), Model: "gpt-5.3-codex", ReasoningEffort: "high"},
				config.MCPServer{ID: "new", Transport: config.TransportStdio, Command: "new-tool"}),
			want: []string{
				"# user note\n" + codexPartialHeader,
				`model = "gpt-5.3-codex"`, `model_reasoning_effort = "high"`,
				`approval_policy = "never"`, `sandbox_mode = "danger-full-access"`, `web_search = "live"`,
				`custom = true`, `trust_level = "untrusted"`,
				`[hooks.state]`, `last_seen = "keep"`, `[notices]`,
				`[mcp_servers."new"]`, `command = "new-tool"`,
			},
			unwanted: []string{"old-model", "old-status", `[mcp_servers."old"]`, "apps = false", "plugins = false", "browser_use = false"},
		},
		"table named like an unmanaged scalar": {
			existing: codexPartialHeader + "[model]\nname = \"custom\"\n",
			project:  unmanaged,
			values:   map[string]any{"model": map[string]any{"name": "custom"}},
		},
		"stale feature and statusline forms": {
			existing: codexPartialHeader + `
features.apps = false
features.plugins = false
features.browser_use = false
features.in_app_browser = false
features.computer_use = false
features.custom = true
tui = { status_line = ["old"], notifications = true }
`,
			project:  unmanaged,
			want:     []string{"custom = true", "notifications = true"},
			unwanted: []string{"apps = false", "plugins = false", "browser_use = false", "in_app_browser = false", "computer_use = false", "status_line"},
		},
		"chime appended after user hook": {
			existing: codexPartialHeader + codexUserStopForTest,
			project:  chimeProject(true),
			want:     append([]string{`command = "echo user"`}, chimeMarkers...),
			counts:   map[string]int{codexChimeBeginMarker: 1},
		},
		"chime converts inline Stop assignment": {
			existing: codexPartialHeader + `
[hooks]
state = { last_seen = "keep" }
Stop = [
  { hooks = [{ type = "command", command = "echo user", timeout = 2 }] },
  { name = "no hooks yet", hooks = [] },
]

[notices]
read = true
`,
			project:  chimeProject(true),
			want:     append([]string{`[hooks]`, `state = { last_seen = "keep" }`, `[notices]`, `command = "echo user"`}, chimeMarkers...),
			unwanted: []string{"Stop = ["},
			values: map[string]any{"hooks.Stop": []any{
				codexStopGroup("echo user", int64(2)),
				map[string]any{"name": "no hooks yet", "hooks": []any{}},
				codexChimeGroup(),
			}},
		},
		"chime added to agent-specific hook": {
			project: codexStopProject("echo user", true),
			want:    append([]string{`command = 'echo user'`}, chimeMarkers...),
		},
		"empty agent-specific Stop replaces chime": {
			existing: codexChimeBlockForTest(),
			project:  codexProject("", config.CodexConfig{AgentSpecific: map[string]any{"hooks": map[string]any{"Stop": []any{}}}}),
			unwanted: chimeMarkers,
			values:   map[string]any{"hooks.Stop": []any{}},
		},
		"disabled chime removes only managed block": {
			existing: codexPartialHeader + codexUserStopForTest + "\n" + codexChimeBlockForTest(),
			project:  unmanaged,
			want:     []string{`command = "echo user"`},
			unwanted: chimeMarkers,
		},
		"chime replaces exact unmarked group": {
			existing: codexPartialHeader + `
[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "/usr/bin/afplay /System/Library/Sounds/Blow.aiff >/dev/null 2>&1 & printf '{\"continue\":true}\\n'"
timeout = 5
`,
			project: chimeProject(true),
			want:    chimeMarkers,
			counts:  map[string]int{"[[hooks.Stop]]": 1},
		},
		"chime migrates unmarked legacy sound": {
			existing: codexPartialHeader + "\n" + legacyChime,
			project:  chimeProject(true),
			want:     []string{"al hook chime codex"},
			unwanted: []string{"/usr/bin/afplay"},
			counts:   map[string]int{codexChimeBeginMarker: 1},
		},
		"chime migrates marked legacy sound": {
			existing: codexPartialHeader + "\n" + codexChimeBeginMarker + "\n" + legacyChime + codexChimeEndMarker + "\n",
			project:  chimeProject(true),
			want:     []string{"al hook chime codex"},
			unwanted: []string{"/usr/bin/afplay"},
			counts:   map[string]int{codexChimeBeginMarker: 1},
		},
		"chime ignores markers in multiline strings": {
			existing: codexPartialHeader + "notes = \"\"\"\n" + multilineNotes + "\"\"\"\n",
			project:  chimeProject(true),
			counts:   map[string]int{codexChimeBeginMarker: 2}, // One in notes, one managed.
			values:   map[string]any{"notes": multilineNotes},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			existing := strings.ReplaceAll(tc.existing, "<root>", tomlpatch.FormatKey(testutil.PhysicalPath(t, root)))
			merged := runCodexMerge(t, root, existing, tc.project)
			for _, want := range tc.want {
				require.Contains(t, merged, want)
			}
			for _, unwanted := range tc.unwanted {
				require.NotContains(t, merged, unwanted)
			}
			for text, count := range tc.counts {
				require.Equal(t, count, strings.Count(merged, text), "count of %q in:\n%s", text, merged)
			}
			assertCodexValues(t, merged, tc.values)
		})
	}
}

func TestWriteCodexConfig_IdempotentWhenSeedingTrustFromPreAgentLayerConfig(t *testing.T) {
	t.Parallel()
	// Existing config predates Agent Layer: it has NO [projects."<root>"] entry, so
	// the first sync seeds trust. The seeded projects block must land before the
	// re-appended mcp_servers block so a second sync produces byte-identical output.
	merged := runCodexMerge(t, t.TempDir(), `# hand-written codex config
model = "old-model"

[mcp_servers."old"]
command = "old-tool"
`, codexProject("", config.CodexConfig{Enabled: new(true), Model: "gpt-5.3-codex"},
		config.MCPServer{ID: "new", Transport: config.TransportStdio, Command: "new-tool"}))
	projects := strings.Index(merged, "[projects.")
	require.NotEqual(t, -1, projects, merged)
	require.Less(t, projects, strings.Index(merged, "[mcp_servers."), merged)
}

func TestWriteCodexConfig_PreservesExistingProjectTrust(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		dir, existing string
		wantHeaders   int
	}{
		"inline table": {"repo", "projects = { %s = { trust_level = \"on-request\" } }\n", 0},
		"quoted path":  {`repo"quote]#\slash`, "\n[projects.%s]\ntrust_level = \"on-request\"\n", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(t.TempDir(), tc.dir)
			require.NoError(t, os.Mkdir(root, 0o700))
			absRoot := testutil.PhysicalPath(t, root)
			merged := runCodexMerge(t, root, codexPartialHeader+fmt.Sprintf(tc.existing, tomlpatch.FormatKey(absRoot)), &config.ProjectConfig{})
			require.Equal(t, tc.wantHeaders, strings.Count(merged, "[projects."), merged)
			assertCodexValues(t, merged, map[string]any{"projects": map[string]any{absRoot: map[string]any{"trust_level": "on-request"}}})
		})
	}
}

func TestWriteCodexConfig_StatuslineUsesInjectedFragmentAndPreservesTUISiblings(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeStatuslineFile(t, root, "codex-statusline.toml", "[tui]\nstatus_line = [\"new\"]\n")
	merged := runCodexMerge(t, root, codexPartialHeader+`
[tui]
status_line = ["old"]
notifications = true
`, codexProject(config.ApprovalModeNone, config.CodexConfig{Statusline: new(true)}))
	assertCodexValues(t, merged, map[string]any{"tui.status_line": []any{"new"}, "tui.notifications": true})
}

func TestWriteCodexConfig_UpdatesInlineTablesAndUnknownPassthroughLeaves(t *testing.T) {
	t.Parallel()
	merged := runCodexMerge(t, t.TempDir(), `# user-owned comment
features = { custom = false }
tui = { notifications = false }

[unrelated]
keep = true
`, codexProject("", config.CodexConfig{AgentSpecific: map[string]any{
		"features":     map[string]any{"apps": true, "plugins": true, "custom": true},
		"tui":          map[string]any{"notifications": true},
		"experimental": map[string]any{"nested": int64(7)},
	}}))
	require.True(t, strings.HasPrefix(merged, codexPartialHeader+"# user-owned comment"), merged)
	assertCodexValues(t, merged, map[string]any{
		"features.apps":       true,
		"features.plugins":    true,
		"features.custom":     true,
		"tui.notifications":   true,
		"experimental.nested": int64(7),
		"unrelated.keep":      true,
	})
}

func TestWriteCodexConfig_FailsWithoutOverwrite(t *testing.T) {
	t.Parallel()
	agentSpecific := func(values map[string]any) *config.ProjectConfig {
		return codexProject("", config.CodexConfig{AgentSpecific: values})
	}
	for name, tc := range map[string]struct {
		existing string
		project  *config.ProjectConfig
		wantErr  string
	}{
		// Seeding a [projects."<root>"] header would break the inline table, so the
		// error must name the path rather than surface go-toml's render error.
		"inline projects lack root": {
			existing: codexPartialHeader + "projects = { \"/other/repo\" = { trust_level = \"on-request\" } }\n",
			project:  &config.ProjectConfig{},
			wantErr:  "incompatible shape at projects",
		},
		// The managed root scalar `model = ...` collides with the [model] header.
		"managed scalar is a table": {
			existing: codexPartialHeader + "[model]\nname = \"custom\"\n",
			project:  codexProject("", config.CodexConfig{Enabled: new(true), Model: "gpt-5.3-codex"}),
			wantErr:  "incompatible shape at model",
		},
		"tui is a scalar": {
			existing: "tui = \"not-a-table\"\n",
			project:  &config.ProjectConfig{},
			wantErr:  "incompatible shape at tui",
		},
		"chime with root inline hooks": {
			existing: codexPartialHeader + "hooks = { state = { last_seen = \"keep\" } }\n",
			project:  chimeProject(true),
			wantErr:  "incompatible shape at hooks",
		},
		"chime block with trailing assignment": {
			existing: codexPartialHeader + codexChimeBlockForTest() + "user_key = \"would-move\"\n\n[notices]\nread = true\n",
			project:  codexProject(config.ApprovalModeNone, config.CodexConfig{}),
			wantErr:  "markers are incomplete or ambiguous",
		},
		"augmented hook with chime off": {
			existing: codexAugmentedChimeForTest(),
			project:  chimeProject(false),
			wantErr:  "augmented or ambiguous",
		},
		"augmented hook with chime on": {
			existing: codexAugmentedChimeForTest(),
			project:  chimeProject(true),
			wantErr:  "augmented or ambiguous",
		},
		"invalid existing TOML": {
			existing: "[tui\nstatus_line = []\n",
			project:  &config.ProjectConfig{},
			wantErr:  "invalid existing Codex config TOML",
		},
		"agent-specific table for managed scalar": {
			existing: codexPartialHeader + "\n[unrelated]\nkeep = true\n",
			project:  agentSpecific(map[string]any{config.CodexModelKey: map[string]any{"name": "bad"}}),
			wantErr:  "cannot render TOML table as scalar literal",
		},
		"agent-specific chime hook": {
			project: codexHookProject(true, map[string]any{"Stop": []any{map[string]any{"hooks": []any{chimeHandler(chime.CodexHookCommand)}}}}),
			wantErr: "agents.codex.agent_specific.hooks",
		},
		"agent-specific projects scalar": {
			project: agentSpecific(map[string]any{"projects": "bad"}),
			wantErr: "agents.codex.agent_specific.projects",
		},
		"agent-specific project entry scalar": {
			project: agentSpecific(map[string]any{"projects": map[string]any{"/tmp/repo": "bad"}}),
			wantErr: "agents.codex.agent_specific.projects",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if tc.existing != "" {
				writeExistingCodexConfig(t, root, tc.existing)
			}
			require.ErrorContains(t, writeCodexConfig(RealSystem{}, root, tc.project), tc.wantErr)
			if tc.existing == "" {
				require.NoFileExists(t, filepath.Join(root, ".codex", "config.toml"))
				return
			}
			require.Equal(t, tc.existing, readCodexConfig(t, root))
		})
	}
}

func TestWriteCodexConfig_AgentSpecificStopResync(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, existing string
		startOff       bool
		syncs          int
	}{
		{name: "off then on", startOff: true, syncs: 3},
		{name: "unrelated existing file", existing: "[notice]\nhide = true\n", syncs: 3},
		{name: "fresh file", syncs: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if tc.existing != "" {
				writeExistingCodexConfig(t, root, tc.existing)
			}
			if tc.startOff {
				syncCodexConfig(t, root, codexStopProject("echo user", false), 1, func(content string) {
					assertCodexStopEntries(t, content, "echo user", false)
				})
			}
			syncCodexConfig(t, root, codexStopProject("echo user", true), tc.syncs, func(content string) {
				assertCodexStopEntries(t, content, "echo user", true)
				if tc.existing != "" {
					assertCodexValues(t, content, map[string]any{"notice.hide": true})
				}
			})
		})
	}
}

func TestWriteCodexConfig_AgentSpecificStopEdit(t *testing.T) {
	t.Parallel()
	for _, chime := range []bool{false, true} {
		t.Run(fmt.Sprintf("chime %t", chime), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			syncCodexConfig(t, root, codexStopProject("echo one", chime), 1, func(content string) {
				assertCodexStopEntries(t, content, "echo one", chime)
			})
			syncCodexConfig(t, root, codexStopProject("echo two", chime), 2, func(content string) {
				assertCodexStopEntries(t, content, "echo two", chime)
				require.NotContains(t, content, "echo one")
			})
		})
	}
}

func TestWriteCodexConfig_AgentSpecificStopRepairsDuplicatedHooks(t *testing.T) {
	t.Parallel()
	userGroup := "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ncommand = \"echo user\"\ntimeout = 2\ntype = \"command\"\n"
	unmarkedChime := fmt.Sprintf("[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ncommand = %q\ntimeout = 5\ntype = \"command\"\n", chime.CodexHookCommand)
	// Shape left by earlier releases: duplicated user groups split by another table,
	// an unmarked chime copy, and the marked chime block.
	merged := runCodexMerge(t, t.TempDir(), codexPartialHeader+"\n[hooks]\n"+userGroup+"\n[notice]\nhide = true\n\n"+
		userGroup+"\n"+userGroup+unmarkedChime+"\n"+codexChimeBlockForTest(), codexStopProject("echo user", true))
	assertCodexStopEntries(t, merged, "echo user", true)
	assertCodexValues(t, merged, map[string]any{"notice.hide": true})
}

func TestWriteCodexConfig_AgentSpecificArrayTablesReplaceDottedSibling(t *testing.T) {
	t.Parallel()
	values := map[string]any{
		"array tables": []any{map[string]any{"name": "c"}},
		"empty array":  []any{},
		"scalar array": []any{"c", "d"},
		"scalar":       "c",
	}
	for _, context := range []struct {
		name     string
		preamble string
		parent   []string
	}{
		{name: "root", preamble: "custom.note = \"keep\"\n", parent: []string{"custom"}},
		{name: "unrelated table", preamble: "custom.note = \"keep\"\n[before]\nk = 2\n", parent: []string{"custom"}},
		{name: "ancestor table", preamble: "[outer]\ncustom.note = \"keep\"\n[before]\nk = 2\n", parent: []string{"outer", "custom"}},
		{name: "deepest ancestor table", preamble: "[outer]\nk = 3\n[outer.inner]\ncustom.note = \"keep\"\n[before]\nk = 2\n", parent: []string{"outer", "inner", "custom"}},
	} {
		for name, desired := range values {
			t.Run(context.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				parent := tomlpatch.FormatDottedKeyPath(context.parent)
				header := "[[" + parent + ".items]]\n"
				writeExistingCodexConfig(t, root, context.preamble+header+"name = \"a\"\n# between elements\n"+
					header+"name = \"b\"\n# about other\n[other]\nk = 1\n")
				agentSpecific := map[string]any{"items": desired}
				for _, key := range slices.Backward(context.parent) {
					agentSpecific = map[string]any{key: agentSpecific}
				}
				check := func(content string) {
					assertCodexValues(t, content, map[string]any{parent + ".items": desired, parent + ".note": "keep"})
					require.NotContains(t, content, "# between elements")
					require.NotContains(t, content, "\n["+parent+"]\n", "a parent header was added")
					require.Contains(t, content, "# about other\n[other]\nk = 1")
					if strings.Contains(context.preamble, "[before]") {
						require.Contains(t, content, "[before]\nk = 2")
					}
				}
				synced := syncCodexConfig(t, root, codexProject("", config.CodexConfig{AgentSpecific: agentSpecific}), 2, check)
				// Removing the passthrough config leaves the file unchanged.
				require.Equal(t, synced, syncCodexConfig(t, root, codexProject("", config.CodexConfig{}), 1, check))
			})
		}
	}
}

// A table defined only by dotted keys cannot take a [table] header, so a new
// managed key must extend the dotted keys in their own context.
func TestWriteCodexConfig_InsertsBesideDottedKeysThatDefineTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		existing      string
		agentSpecific map[string]any
		path          []string
		keepPath      []string
		wantLine      string
	}{
		{
			name:          "managed feature beside root dotted feature",
			existing:      "features.multi_agent = true\n",
			agentSpecific: map[string]any{"features": map[string]any{"apps": false}},
			path:          []string{"features", "apps"},
			keepPath:      []string{"features", "multi_agent"},
			wantLine:      "features.multi_agent = true\nfeatures.apps = false\n",
		},
		{
			name:          "passthrough beside root dotted provider",
			existing:      "model_providers.foo.name = \"Foo\"\n[other]\nk = 1\n",
			agentSpecific: map[string]any{"model_providers": map[string]any{"foo": map[string]any{"base_url": "https://foo.example"}}},
			path:          []string{"model_providers", "foo", "base_url"},
			keepPath:      []string{"model_providers", "foo", "name"},
			wantLine:      "model_providers.foo.name = \"Foo\"\nmodel_providers.foo.base_url = \"https://foo.example\"\n",
		},
		{
			name:          "indented dotted key under ancestor table",
			existing:      "[outer]\n  inner.note = \"keep\"\n[other]\nk = 1\n",
			agentSpecific: map[string]any{"outer": map[string]any{"inner": map[string]any{"items": "c"}}},
			path:          []string{"outer", "inner", "items"},
			keepPath:      []string{"outer", "inner", "note"},
			wantLine:      "[outer]\n  inner.note = \"keep\"\n  inner.items = \"c\"\n",
		},
		{
			name:          "dotted key defines only an ancestor",
			existing:      "a.b.note = \"keep\"\n",
			agentSpecific: map[string]any{"a": map[string]any{"b": map[string]any{"c": map[string]any{"key": "v"}}}},
			path:          []string{"a", "b", "c", "key"},
			keepPath:      []string{"a", "b", "note"},
			wantLine:      "a.b.note = \"keep\"\na.b.c.key = \"v\"\n",
		},
		{
			name:          "existing table header wins over dotted ancestor",
			existing:      "a.b.note = \"keep\"\n[a.b.c]\nother = 1\n",
			agentSpecific: map[string]any{"a": map[string]any{"b": map[string]any{"c": map[string]any{"key": "v"}}}},
			path:          []string{"a", "b", "c", "key"},
			keepPath:      []string{"a", "b", "note"},
			wantLine:      "[a.b.c]\nkey = \"v\"\nother = 1\n",
		},
		{
			name:          "dotted key beside managed feature under table",
			existing:      "[features]\ncode_mode.enabled = true\n",
			agentSpecific: map[string]any{"features": map[string]any{"code_mode": map[string]any{"custom": "x"}}},
			path:          []string{"features", "code_mode", "custom"},
			keepPath:      []string{"features", "code_mode", "enabled"},
			wantLine:      "code_mode.enabled = true\ncode_mode.custom = \"x\"\n",
		},
		{
			name:          "deeper ancestor header wins over shallower dotted key",
			existing:      "model_providers.bar.name = \"Bar\"\n\n[model_providers.foo]\nname = \"Foo\"\n",
			agentSpecific: map[string]any{"model_providers": map[string]any{"foo": map[string]any{"http_headers": map[string]any{"X": "y"}}}},
			path:          []string{"model_providers", "foo", "http_headers", "X"},
			keepPath:      []string{"model_providers", "bar", "name"},
			wantLine:      "[model_providers.foo.http_headers]\nX = \"y\"\n",
		},
		{
			name:          "dotted key under unparsed header is not mistaken for root",
			existing:      "[\"\"]\nfeatures.multi_agent = true\n",
			agentSpecific: map[string]any{"features": map[string]any{"apps": false}},
			path:          []string{"features", "apps"},
			keepPath:      []string{"", "features", "multi_agent"},
			wantLine:      "[features]\napps = false\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeExistingCodexConfig(t, root, tc.existing)
			want, _ := tomlpatch.ValueAtPath(tc.agentSpecific, tc.path)
			project := codexProject("", config.CodexConfig{AgentSpecific: tc.agentSpecific})
			syncCodexConfig(t, root, project, 2, func(content string) {
				parsed := parseCodexConfig(t, content)
				got, _ := tomlpatch.ValueAtPath(parsed, tc.path)
				require.Equal(t, want, got, content)
				_, kept := tomlpatch.ValueAtPath(parsed, tc.keepPath)
				require.True(t, kept, "user value %v lost:\n%s", tc.keepPath, content)
				require.Contains(t, content, tc.wantLine)
			})
		})
	}
}

func TestWriteCodexConfig_ChimePreservesHookTrustStateInsideManagedMarkers(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	trustHeader := "[hooks.state." + tomlpatch.FormatKey(filepath.Join(root, ".codex", "config.toml")+":stop:0:0") + "]"
	trustState := "\n" + trustHeader + "\ntrusted_hash = \"sha256:keep\"\n"
	chimeBlock := strings.Replace(codexChimeBlockForTest(), "\n"+codexChimeEndMarker+"\n", trustState+codexChimeEndMarker+"\n", 1)
	require.Contains(t, chimeBlock, trustState, "fixture must hold trust state inside the managed block")
	merged := runCodexMerge(t, root, codexPartialHeader+"\n"+chimeBlock, chimeProject(true))
	require.Contains(t, merged, trustHeader)
	require.Contains(t, merged, agentLayerChimeMarker)
	require.Equal(t, 1, strings.Count(merged, `trusted_hash = "sha256:keep"`), merged)
	require.Equal(t, 1, strings.Count(merged, codexChimeBeginMarker), merged)
}

func TestWriteCodexConfig_ReadErrorDoesNotWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, "")
	path := filepath.Join(root, ".codex", "config.toml")
	readErr := errors.New("read denied")
	wrote := false
	sys := &MockSystem{
		ReadFileFunc: func(name string) ([]byte, error) {
			if name == path {
				return nil, readErr
			}
			return RealSystem{}.ReadFile(name)
		},
		WriteFileAtomicFunc: func(filename string, data []byte, perm os.FileMode) error {
			wrote = true
			return RealSystem{}.WriteFileAtomic(filename, data, perm)
		},
	}

	project := &config.ProjectConfig{Env: map[string]string{}}
	require.ErrorIs(t, writeCodexConfig(sys, root, project), readErr)
	require.False(t, wrote)

	// The writer must reject the link before reaching the blocked read.
	outside := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.Rename(path, outside))
	require.NoError(t, os.Symlink(outside, path))
	require.ErrorContains(t, writeCodexConfig(sys, root, project), "outside checkout")
	require.False(t, wrote)
}

func TestCleanCodexChimeHookRemovesManagedBlockWhenCodexDisabled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexPartialHeader+codexUserStopForTest+"\n"+codexChimeBlockForTest())
	configPath := filepath.Join(root, ".codex", "config.toml")
	require.NoError(t, os.Chmod(configPath, 0o400))

	require.NoError(t, cleanCodexChimeHook(RealSystem{}, root))
	merged := readCodexConfig(t, root)
	assertValidTOML(t, merged)
	require.NotContains(t, merged, codexChimeBeginMarker)
	require.NotContains(t, merged, agentLayerChimeMarker)
	require.Contains(t, merged, `command = "echo user"`)
	info, err := os.Stat(configPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o400), info.Mode().Perm())
}

func TestCleanCodexChimeHookLeavesConfigUntouched(t *testing.T) {
	t.Parallel()
	const userConfig = "model = \"gpt\"\n\n[mcp_servers.docs]\ncommand = \"docs\"\n"
	chimeConfig := codexPartialHeader + codexChimeBlockForTest()
	for name, tc := range map[string]struct {
		config  string
		link    string // Path under the root that links outside it.
		wantErr string
	}{
		"malformed without chime":        {config: `model = [`},
		"malformed with commented chime": {config: "# command = \"al hook chime codex\"\nmodel = ["},
		"malformed with string chime":    {config: "note = \"al hook chime codex\"\nmodel = ["},
		"augmented hook":                 {config: codexAugmentedChimeForTest(), wantErr: "augmented or ambiguous"},
		"linked home without config":     {link: ".codex"},
		"linked home without chime":      {link: ".codex", config: userConfig},
		"linked config without chime":    {link: ".codex/config.toml", config: userConfig},
		"linked home with chime":         {link: ".codex", config: chimeConfig, wantErr: "must be a real file"},
		"linked config with chime":       {link: ".codex/config.toml", config: chimeConfig, wantErr: "must be a real file"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			home := filepath.Join(root, ".codex")
			if tc.link != "" {
				home = t.TempDir()
			}
			configPath := filepath.Join(home, "config.toml")
			if tc.config != "" {
				writeTestFile(t, configPath, tc.config)
			}
			switch tc.link {
			case ".codex":
				require.NoError(t, os.Symlink(home, filepath.Join(root, tc.link)))
			case ".codex/config.toml":
				require.NoError(t, os.Mkdir(filepath.Join(root, ".codex"), 0o700))
				require.NoError(t, os.Symlink(configPath, filepath.Join(root, tc.link)))
			}

			err := cleanCodexChimeHook(RealSystem{}, root)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			if tc.config == "" {
				requireNoEntry(t, configPath)
				return
			}
			require.Equal(t, tc.config, readTestFile(t, configPath))
		})
	}
}

func writeExistingCodexConfig(t *testing.T, root string, content string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, ".codex", "config.toml"), content)
}

func readCodexConfig(t *testing.T, root string) string {
	t.Helper()
	return readTestFile(t, filepath.Join(root, ".codex", "config.toml"))
}

// runCodexMerge syncs project over an existing config, if any, and requires a
// second sync to leave the valid result byte-identical.
func runCodexMerge(t *testing.T, root, existing string, project *config.ProjectConfig) string {
	t.Helper()
	if existing != "" {
		writeExistingCodexConfig(t, root, existing)
	}
	return syncCodexConfig(t, root, project, 2, nil)
}

// syncCodexConfig syncs count times, runs any check on each result, and requires
// every result to be valid TOML and byte-identical to the first.
func syncCodexConfig(t *testing.T, root string, project *config.ProjectConfig, count int, check func(content string)) string {
	t.Helper()
	var first string
	for i := range count {
		require.NoError(t, writeCodexConfig(RealSystem{}, root, project), "sync %d", i)
		content := readCodexConfig(t, root)
		assertValidTOML(t, content)
		if check != nil {
			check(content)
		}
		if i == 0 {
			first = content
		}
		require.Equal(t, first, content, "sync %d changed converged content", i)
	}
	return first
}

func parseCodexConfig(t *testing.T, content string) map[string]any {
	t.Helper()
	var parsed map[string]any
	require.NoError(t, toml.Unmarshal([]byte(content), &parsed), content)
	return parsed
}

func assertValidTOML(t *testing.T, content string) {
	t.Helper()
	_ = parseCodexConfig(t, content)
}

// assertCodexValues compares parsed values keyed by dotted path.
func assertCodexValues(t *testing.T, content string, want map[string]any) {
	t.Helper()
	parsed := parseCodexConfig(t, content)
	for path, value := range want {
		got, _ := tomlpatch.ValueAtPath(parsed, strings.Split(path, "."))
		require.Equal(t, value, got, "%s in:\n%s", path, content)
	}
}

func codexStopGroup(command string, timeout any) map[string]any {
	return map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": timeout}}}
}

func codexChimeGroup() map[string]any {
	return codexStopGroup(chime.CodexHookCommand, int64(chime.HookTimeoutSeconds))
}

// codexStopProject configures command as the only agent-specific Stop hook.
func codexStopProject(command string, chimeEnabled bool) *config.ProjectConfig {
	project := chimeProject(chimeEnabled)
	project.Config.Agents.Codex.AgentSpecific = map[string]any{"hooks": map[string]any{"Stop": []any{codexStopGroup(command, 2)}}}
	return project
}

func assertCodexStopEntries(t *testing.T, content string, command string, chimeEnabled bool) {
	t.Helper()
	want, wantMarkers := []any{codexStopGroup(command, int64(2))}, 0
	if chimeEnabled {
		want, wantMarkers = append(want, codexChimeGroup()), 1
	}
	stop, _ := tomlpatch.ValueAtPath(parseCodexConfig(t, content), []string{"hooks", "Stop"})
	require.ElementsMatch(t, want, stop, content)
	for _, marker := range []string{codexChimeBeginMarker, codexChimeEndMarker} {
		require.Equal(t, wantMarkers, strings.Count(content, marker), "count of %q in:\n%s", marker, content)
	}
}

func codexChimeBlockForTest() string {
	return strings.Join(codexmerge.ChimeBlock(), "\n") + "\n"
}

// codexAugmentedChimeForTest returns the chime hook with a user-added field.
func codexAugmentedChimeForTest() string {
	return codexPartialHeader + fmt.Sprintf(`
[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = %q
timeout = 5
description = "user-owned"
`, chime.CodexHookCommand)
}

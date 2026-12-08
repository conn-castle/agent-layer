package sync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

func TestWriteCodexConfig_MergesSharedStateAndIsIdempotent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	absRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("canonical root: %v", err)
	}
	writeExistingCodexConfig(t, root, "# user note\n"+codexHeader+`
model = "old-model"
features = { apps = false, plugins = false, browser_use = false, custom = true }
tui.status_line = ["old-status"]

[projects.`+tomlpatch.FormatKey(absRoot)+`]
trust_level = "untrusted"

[hooks.state]
last_seen = "keep"

[notices]
read = true

[mcp_servers."old"]
command = "old-tool"
`)

	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Enabled:         &enabled,
					Model:           "gpt-5.3-codex",
					ReasoningEffort: "high",
				},
			},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{{
					ID:        "new",
					Enabled:   &enabled,
					Clients:   []string{"codex"},
					Transport: config.TransportStdio,
					Command:   "new-tool",
				}},
			},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	first := readCodexConfig(t, root)
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("second writeCodexConfig: %v", err)
	}
	second := readCodexConfig(t, root)
	if first != second {
		t.Fatalf("expected idempotent second sync\nfirst:\n%s\nsecond:\n%s", first, second)
	}

	if !strings.Contains(first, "# user note\n"+codexPartialHeader) {
		t.Fatalf("expected user comment and partial header, got:\n%s", first)
	}
	for _, unexpected := range []string{"old-model", "old-status", `[mcp_servers."old"]`, "apps = false", "plugins = false", "browser_use = false"} {
		if strings.Contains(first, unexpected) {
			t.Fatalf("expected %q to be removed/updated, got:\n%s", unexpected, first)
		}
	}
	for _, expected := range []string{
		`model = "gpt-5.3-codex"`,
		`model_reasoning_effort = "high"`,
		`approval_policy = "never"`,
		`sandbox_mode = "danger-full-access"`,
		`web_search = "live"`,
		`custom = true`,
		`trust_level = "untrusted"`,
		`[hooks.state]`,
		`last_seen = "keep"`,
		`[notices]`,
		`[mcp_servers."new"]`,
		`command = "new-tool"`,
	} {
		if !strings.Contains(first, expected) {
			t.Fatalf("expected %q in merged config:\n%s", expected, first)
		}
	}
	assertValidTOML(t, first)
}

func TestCodexTitleWithThreadIDPreservesActivityAndOrder(t *testing.T) {
	got, err := codexTitleWithThreadID([]any{"activity", "project-name", "thread-name"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"activity", "thread-id", "project-name", "thread-name"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("title = %#v, want %#v", got, want)
	}
	already, err := codexTitleWithThreadID([]any{"spinner", "thread-id", "project-name"})
	if err != nil || !reflect.DeepEqual(already, []string{"spinner", "thread-id", "project-name"}) {
		t.Fatalf("existing thread title = %#v, %v", already, err)
	}
	late, err := codexTitleWithThreadID([]any{"activity", "project-name", "thread-name", "session-id"})
	if err != nil || !reflect.DeepEqual(late, []string{"activity", "session-id", "project-name", "thread-name"}) {
		t.Fatalf("late identity title = %#v, %v", late, err)
	}
}

func TestCodexTitleWithThreadIDRejectsMalformedList(t *testing.T) {
	empty, err := codexTitleWithThreadID([]any{})
	if err != nil || !reflect.DeepEqual(empty, []string{}) {
		t.Fatalf("empty native title opt-out = %#v, %v", empty, err)
	}
	for _, value := range []any{"thread-id", []any{""}, []any{"project-name", 3}} {
		if _, err := codexTitleWithThreadID(value); err == nil {
			t.Fatalf("malformed title %#v was accepted", value)
		}
	}
}

func TestWriteCodexConfig_IdempotentWhenSeedingTrustFromPreAgentLayerConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Existing config predates Agent Layer: it has NO [projects."<root>"] entry, so
	// the first sync seeds trust. The seeded projects block must land before the
	// re-appended mcp_servers block so a second sync produces byte-identical output.
	writeExistingCodexConfig(t, root, `# hand-written codex config
model = "old-model"

[mcp_servers."old"]
command = "old-tool"
`)
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{Enabled: &enabled, Model: "gpt-5.3-codex"},
			},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{{
					ID:        "new",
					Enabled:   &enabled,
					Clients:   []string{"codex"},
					Transport: config.TransportStdio,
					Command:   "new-tool",
				}},
			},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("first writeCodexConfig: %v", err)
	}
	first := readCodexConfig(t, root)
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("second writeCodexConfig: %v", err)
	}
	second := readCodexConfig(t, root)
	if first != second {
		t.Fatalf("expected idempotent second sync when seeding trust\nfirst:\n%s\nsecond:\n%s", first, second)
	}
	projectsIdx := strings.Index(first, "[projects.")
	mcpIdx := strings.Index(first, "[mcp_servers.")
	if projectsIdx < 0 || mcpIdx < 0 {
		t.Fatalf("expected both projects and mcp_servers blocks, got:\n%s", first)
	}
	if projectsIdx > mcpIdx {
		t.Fatalf("expected seeded projects block before mcp_servers block, got:\n%s", first)
	}
	assertValidTOML(t, first)
}

func TestWriteCodexConfig_InlineTableProjectsSeedConflictFailsWithActionableError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// projects defined as a root inline table lacking the trusted root: seeding a
	// [projects."<root>"] header would break, so fail with the actionable message
	// naming the offending path rather than the opaque go-toml render error.
	existing := codexPartialHeader + "projects = { \"/other/repo\" = { trust_level = \"on-request\" } }\n"
	writeExistingCodexConfig(t, root, existing)

	err := writeCodexConfig(RealSystem{}, root, &config.ProjectConfig{Env: map[string]string{}})
	if err == nil || !strings.Contains(err.Error(), "incompatible shape at projects") {
		t.Fatalf("expected projects shape conflict, got %v", err)
	}
	if got := readCodexConfig(t, root); got != existing {
		t.Fatalf("expected conflicting file left untouched, got:\n%s", got)
	}
}

func TestWriteCodexConfig_InlineTableProjectsWithTrustedRootSucceeds(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	absRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("canonical root: %v", err)
	}
	// The trusted root is already present in the inline table, so no header is
	// appended and the config is left valid (no false shape conflict).
	existing := codexPartialHeader + "projects = { " + tomlpatch.FormatKey(absRoot) + " = { trust_level = \"on-request\" } }\n"
	writeExistingCodexConfig(t, root, existing)

	if err := writeCodexConfig(RealSystem{}, root, &config.ProjectConfig{Env: map[string]string{}}); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	merged := readCodexConfig(t, root)
	parsed := parseCodexConfig(t, merged)
	projects := parsed["projects"].(map[string]any)
	entry := projects[absRoot].(map[string]any)
	if got := entry["trust_level"]; got != "on-request" {
		t.Fatalf("expected existing inline trust preserved, got %#v", got)
	}
	assertValidTOML(t, merged)
}

func TestWriteCodexConfig_ManagedScalarAsTableHeaderFailsWithActionableError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	existing := codexPartialHeader + "[model]\nname = \"custom\"\n"
	writeExistingCodexConfig(t, root, existing)
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{Enabled: &enabled, Model: "gpt-5.3-codex"},
			},
		},
		Env: map[string]string{},
	}
	// Managed sync writes a root scalar `model = ...`, which collides with the
	// existing [model] table header; fail loud naming `model`.
	err := writeCodexConfig(RealSystem{}, root, project)
	if err == nil || !strings.Contains(err.Error(), "incompatible shape at model") {
		t.Fatalf("expected model shape conflict, got %v", err)
	}
	if got := readCodexConfig(t, root); got != existing {
		t.Fatalf("expected conflicting file left untouched, got:\n%s", got)
	}
}

func TestWriteCodexConfig_ManagedScalarTableHeaderPreservedWhenNotManaged(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	existing := codexPartialHeader + "[model]\nname = \"custom\"\n"
	writeExistingCodexConfig(t, root, existing)
	// No model set and approvals None: no managed root scalar is written, so the
	// existing [model] table is not a conflict and is preserved untouched.
	project := &config.ProjectConfig{
		Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone}},
		Env:    map[string]string{},
	}
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	merged := readCodexConfig(t, root)
	parsed := parseCodexConfig(t, merged)
	modelTable, ok := parsed["model"].(map[string]any)
	if !ok || modelTable["name"] != "custom" {
		t.Fatalf("expected [model] table preserved, got %#v", parsed["model"])
	}
	assertValidTOML(t, merged)
}

func TestCodexTomlEditor_SetPathPreservesInlineComment(t *testing.T) {
	t.Parallel()
	editor := newCodexTomlEditor(`model = "old" # keep me
[tui]
status_line = ["old"] # and me
`)

	editor.setPathValue([]string{config.CodexModelKey}, `"gpt-5"`, nil)
	editor.setPathValue([]string{"tui", "status_line"}, `["new"]`, nil)

	out := editor.render()
	if !strings.Contains(out, `model = "gpt-5" # keep me`) {
		t.Fatalf("expected root scalar inline comment preserved, got:\n%s", out)
	}
	if !strings.Contains(out, `status_line = ["new"] # and me`) {
		t.Fatalf("expected nested inline comment preserved, got:\n%s", out)
	}
	assertValidTOML(t, out)
}

func TestCodexTomlEditor_SetPathReplacesInPlaceDroppingDuplicates(t *testing.T) {
	t.Parallel()
	// Duplicate root keys are not valid TOML input to a real sync, but the editor
	// primitive must still collapse them to a single updated line in place.
	editor := newCodexTomlEditor("model = \"a\"\nmodel = \"b\"\n[hooks]\nx = 1\n")

	editor.setPathValue([]string{config.CodexModelKey}, `"gpt-5"`, nil)

	out := editor.render()
	if strings.Count(out, "model = ") != 1 {
		t.Fatalf("expected a single model line after in-place replace, got:\n%s", out)
	}
	if !strings.Contains(out, `model = "gpt-5"`) {
		t.Fatalf("expected model updated in place, got:\n%s", out)
	}
	if !strings.Contains(out, "[hooks]") {
		t.Fatalf("expected unrelated table preserved, got:\n%s", out)
	}
	assertValidTOML(t, out)
}

// A multiline string may contain a line that looks like a table header. The
// namespace scan (run on every sync to refresh mcp_servers) must treat that as
// string content, not a real header, so unrelated user config is preserved.
func TestCodexTomlEditor_RemoveNamespaceIgnoresMultilineStringHeaders(t *testing.T) {
	t.Parallel()
	editor := newCodexTomlEditor(`notes = """
Example server config you can copy:
[mcp_servers.example]
command = "demo"
"""

[mcp_servers.real]
command = "real-tool"

[hooks]
x = 1
`)

	editor.removeNamespace([]string{config.CodexMCPServersKey})
	out := editor.render()

	if strings.Contains(out, "real-tool") {
		t.Fatalf("expected real mcp_servers table removed, got:\n%s", out)
	}
	parsed := parseCodexConfig(t, out)
	notes, _ := parsed["notes"].(string)
	if !strings.Contains(notes, "[mcp_servers.example]") || !strings.Contains(notes, `command = "demo"`) {
		t.Fatalf("expected multiline string body preserved, got notes=%q\n%s", notes, out)
	}
	if _, ok := parsed["hooks"].(map[string]any); !ok {
		t.Fatalf("expected unrelated [hooks] table preserved, got %#v\n%s", parsed["hooks"], out)
	}
}

// A multiline string may end with one or two quotes before its delimiter. The
// namespace scan must still see the later string's body as content and remove
// the stale mcp_servers table.
func TestCodexTomlEditor_RemoveNamespaceAfterStringEndingInQuotes(t *testing.T) {
	t.Parallel()
	editor := newCodexTomlEditor(`developer_instructions = """Always end with "Done.""""

[profiles.review]
model_instructions = """
[mcp_servers.example]
"""

[mcp_servers.old]
command = "old-tool"
`)

	editor.removeNamespace([]string{config.CodexMCPServersKey})
	out := editor.render()

	if strings.Contains(out, "old-tool") {
		t.Fatalf("expected stale mcp_servers table removed, got:\n%s", out)
	}
	parsed := parseCodexConfig(t, out)
	if got := parsed["developer_instructions"]; got != `Always end with "Done."` {
		t.Fatalf("developer_instructions = %q, want trailing quote preserved\n%s", got, out)
	}
	profiles, _ := parsed["profiles"].(map[string]any)
	review, _ := profiles["review"].(map[string]any)
	if got, _ := review["model_instructions"].(string); !strings.Contains(got, "[mcp_servers.example]") {
		t.Fatalf("expected later multiline string body preserved, got %#v\n%s", review, out)
	}
}

// firstTableIndex picks where root scalars are inserted; it must skip header-
// looking lines inside a leading multiline string so the value lands at root.
func TestCodexTomlEditor_RootInsertSkipsMultilineStringHeaders(t *testing.T) {
	t.Parallel()
	editor := newCodexTomlEditor(`notes = """
[mcp_servers.example]
command = "demo"
"""

[hooks]
x = 1
`)

	editor.setPathValue([]string{config.CodexModelKey}, `"gpt-5"`, nil)
	out := editor.render()

	parsed := parseCodexConfig(t, out)
	if parsed["model"] != "gpt-5" {
		t.Fatalf("expected model set as a real root key, got %#v\n%s", parsed["model"], out)
	}
	notes, _ := parsed["notes"].(string)
	if !strings.Contains(notes, "[mcp_servers.example]") || !strings.Contains(notes, `command = "demo"`) {
		t.Fatalf("expected multiline string body preserved intact, got notes=%q\n%s", notes, out)
	}
}

func TestCodexTomlEditor_RootInsertPreservesFirstTableLeadingComments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "attached comment block",
			input: "# hooks settings\n# kept with the table\n[hooks]\nx = 1\n",
			want:  "model = \"gpt-5\"\n# hooks settings\n# kept with the table\n[hooks]\nx = 1\n",
		},
		{
			name:  "blank-separated preamble",
			input: "# file preamble\n\n# hooks settings\n# kept with the table\n[hooks]\nx = 1\n",
			want:  "# file preamble\n\nmodel = \"gpt-5\"\n# hooks settings\n# kept with the table\n[hooks]\nx = 1\n",
		},
		{
			name:  "no table terminal comment",
			input: "# terminal comment",
			want:  "# terminal comment\n\nmodel = \"gpt-5\"\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			editor := newCodexTomlEditor(tt.input)

			editor.setPathValue([]string{config.CodexModelKey}, `"gpt-5"`, nil)
			out := editor.render()

			if out != tt.want {
				t.Fatalf("unexpected root insertion:\nwant:\n%s\ngot:\n%s", tt.want, out)
			}
			parsed := parseCodexConfig(t, out)
			if parsed[config.CodexModelKey] != "gpt-5" {
				t.Fatalf("expected model set as a real root key, got %#v\n%s", parsed[config.CodexModelKey], out)
			}
		})
	}
}

// tableHeaderIndex locates a managed table; it must not match a header-looking
// line inside a multiline string when adding a nested key.
func TestCodexTomlEditor_TableHeaderSkipsMultilineStringHeaders(t *testing.T) {
	t.Parallel()
	editor := newCodexTomlEditor(`notes = """
[tui]
status_line = ["from-string"]
"""
`)

	editor.setPathValue([]string{"tui", "status_line"}, `["real"]`, nil)
	out := editor.render()

	parsed := parseCodexConfig(t, out)
	tui, ok := parsed["tui"].(map[string]any)
	if !ok {
		t.Fatalf("expected a real [tui] table, got %#v\n%s", parsed["tui"], out)
	}
	assertStringList(t, tui["status_line"], []string{"real"})
	notes, _ := parsed["notes"].(string)
	if !strings.Contains(notes, "[tui]") || !strings.Contains(notes, "from-string") {
		t.Fatalf("expected multiline string body preserved, got notes=%q\n%s", notes, out)
	}
}

// Rewriting a root inline table must keep its leading indentation and any
// single-line trailing comment, matching the PR's preserve-user-formatting goal.
func TestCodexTomlEditor_MutateRootInlineTablePreservesIndentAndComment(t *testing.T) {
	t.Parallel()
	editor := newCodexTomlEditor("  features = { apps = true, custom = true } # keep me\n")

	editor.setPathValue([]string{"features", "apps"}, "false", nil)
	out := editor.render()

	firstLine := strings.SplitN(out, "\n", 2)[0]
	if !strings.HasPrefix(firstLine, "  features = {") {
		t.Fatalf("expected leading indentation preserved, got:\n%s", out)
	}
	if !strings.HasSuffix(strings.TrimRight(firstLine, " "), "# keep me") {
		t.Fatalf("expected inline comment preserved, got:\n%s", out)
	}
	parsed := parseCodexConfig(t, out)
	features, ok := parsed["features"].(map[string]any)
	if !ok {
		t.Fatalf("expected features table, got %#v\n%s", parsed["features"], out)
	}
	if features["apps"] != false || features["custom"] != true {
		t.Fatalf("expected apps=false and custom=true, got %#v\n%s", features, out)
	}
}

func TestWriteCodexConfig_StatuslineUsesInjectedFragmentAndPreservesTUISiblings(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexPartialHeader+`
[tui]
status_line = ["old"]
notifications = true
`)
	writeCodexStatuslineSource(t, root, "[tui]\nstatus_line = [\"new\"]\n")
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Statusline: &enabled}},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}

	parsed := parseCodexConfig(t, readCodexConfig(t, root))
	tui, ok := parsed["tui"].(map[string]any)
	if !ok {
		t.Fatalf("expected tui table, got %#v", parsed["tui"])
	}
	assertStringList(t, tui["status_line"], []string{"new"})
	if got := tui["notifications"]; got != true {
		t.Fatalf("expected tui.notifications preserved, got %#v", got)
	}
}

func TestWriteCodexConfig_ChimeAppendsManagedBlockAndPreservesUserStopHooks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexPartialHeader+`
[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "echo user"
timeout = 2
`)
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Notifications: config.NotificationsConfig{Chime: &enabled},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	first := readCodexConfig(t, root)
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("second writeCodexConfig: %v", err)
	}
	second := readCodexConfig(t, root)
	if first != second {
		t.Fatalf("expected idempotent chime merge\nfirst:\n%s\nsecond:\n%s", first, second)
	}
	for _, want := range []string{codexChimeBeginMarker, agentLayerChimeMarker, `command = "echo user"`} {
		if !strings.Contains(first, want) {
			t.Fatalf("expected %q in Codex config:\n%s", want, first)
		}
	}
	if got := strings.Count(first, codexChimeBeginMarker); got != 1 {
		t.Fatalf("expected one managed chime block, got %d:\n%s", got, first)
	}
	assertValidTOML(t, first)
}

func TestWriteCodexConfig_ChimeConvertsInlineStopAssignmentAndPreservesUserHooks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexPartialHeader+`
[hooks]
state = { last_seen = "keep" }
Stop = [
  { hooks = [{ type = "command", command = "echo user", timeout = 2 }] },
  { name = "no hooks yet", hooks = [] },
]

[notices]
read = true
`)
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Notifications: config.NotificationsConfig{Chime: &enabled},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	first := readCodexConfig(t, root)
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("second writeCodexConfig: %v", err)
	}
	second := readCodexConfig(t, root)
	if first != second {
		t.Fatalf("expected idempotent chime merge\nfirst:\n%s\nsecond:\n%s", first, second)
	}
	if strings.Contains(first, "Stop = [") {
		t.Fatalf("expected inline Stop assignment converted before appending chime, got:\n%s", first)
	}
	for _, want := range []string{
		`[hooks]`,
		`state = { last_seen = "keep" }`,
		`[notices]`,
		`command = "echo user"`,
		codexChimeBeginMarker,
		agentLayerChimeMarker,
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("expected %q in Codex config:\n%s", want, first)
		}
	}
	parsed := parseCodexConfig(t, first)
	hooks, ok := parsed["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("expected hooks table, got %#v\n%s", parsed["hooks"], first)
	}
	stop, ok := hooks["Stop"].([]any)
	if !ok || len(stop) != 3 {
		t.Fatalf("expected user Stop hook and managed chime hook, got %#v\n%s", hooks["Stop"], first)
	}
	userStop, ok := stop[0].(map[string]any)
	if !ok {
		t.Fatalf("expected first Stop entry to be a table, got %#v\n%s", stop[0], first)
	}
	userStopHooks, ok := userStop["hooks"].([]any)
	if !ok || len(userStopHooks) != 1 {
		t.Fatalf("expected first user Stop hooks preserved, got %#v\n%s", userStop["hooks"], first)
	}
	userHook, ok := userStopHooks[0].(map[string]any)
	if !ok {
		t.Fatalf("expected first user hook to be a table, got %#v\n%s", userStopHooks[0], first)
	}
	if userHook["type"] != "command" || userHook["command"] != "echo user" || userHook["timeout"] != int64(2) {
		t.Fatalf("expected user hook fields preserved, got %#v\n%s", userHook, first)
	}
	emptyStop, ok := stop[1].(map[string]any)
	if !ok {
		t.Fatalf("expected second Stop entry to be a table, got %#v\n%s", stop[1], first)
	}
	emptyHooks, ok := emptyStop["hooks"].([]any)
	if !ok || len(emptyHooks) != 0 || emptyStop["name"] != "no hooks yet" {
		t.Fatalf("expected empty user hook list preserved, got %#v\n%s", emptyStop, first)
	}
}

func TestWriteCodexConfig_ChimePreservesAgentSpecificStopHooks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Notifications: config.NotificationsConfig{Chime: &enabled},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{AgentSpecific: map[string]any{
					"hooks": map[string]any{
						"Stop": []any{
							map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "echo user", "timeout": int64(2)}}},
						},
					},
				}},
			},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	merged := readCodexConfig(t, root)
	for _, want := range []string{codexChimeBeginMarker, agentLayerChimeMarker, `command = 'echo user'`} {
		if !strings.Contains(merged, want) {
			t.Fatalf("expected %q in Codex config:\n%s", want, merged)
		}
	}
	assertValidTOML(t, merged)
}

func TestWriteCodexConfig_AgentSpecificStopResync(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		existing string
		chime    []bool
	}{
		{name: "off then on", chime: []bool{false, true, true, true}},
		{name: "unrelated existing file", existing: "[notice]\nhide = true\n", chime: []bool{true, true, true}},
		{name: "fresh file", chime: []bool{true, true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if tt.existing != "" {
				writeExistingCodexConfig(t, root, tt.existing)
			}
			project := &config.ProjectConfig{
				Config: config.Config{Agents: config.AgentsConfig{
					Codex: config.CodexConfig{AgentSpecific: codexAgentSpecificStopForTest("echo user")},
				}},
				Env: map[string]string{},
			}
			var previous string
			for i, chime := range tt.chime {
				project.Config.Notifications.Chime = &chime
				if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
					t.Fatalf("sync %d: %v", i, err)
				}
				content := readCodexConfig(t, root)
				assertCodexStopEntries(t, content, "echo user", chime)
				if i > 0 && chime == tt.chime[i-1] && content != previous {
					t.Fatalf("sync %d changed converged content\nprevious:\n%s\ncurrent:\n%s", i, previous, content)
				}
				if tt.existing != "" {
					notice := parseCodexConfig(t, content)["notice"].(map[string]any)
					if notice["hide"] != true {
						t.Fatalf("expected notice preserved, got %#v", notice)
					}
				}
				previous = content
			}
		})
	}
}

func TestWriteCodexConfig_AgentSpecificStopEdit(t *testing.T) {
	t.Parallel()
	for _, chime := range []bool{false, true} {
		t.Run(fmt.Sprintf("chime %t", chime), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			project := &config.ProjectConfig{
				Config: config.Config{
					Notifications: config.NotificationsConfig{Chime: &chime},
					Agents: config.AgentsConfig{
						Codex: config.CodexConfig{AgentSpecific: codexAgentSpecificStopForTest("echo one")},
					},
				},
				Env: map[string]string{},
			}
			if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
				t.Fatalf("initial sync: %v", err)
			}
			assertCodexStopEntries(t, readCodexConfig(t, root), "echo one", chime)
			project.Config.Agents.Codex.AgentSpecific = codexAgentSpecificStopForTest("echo two")
			if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
				t.Fatalf("sync after edit: %v", err)
			}
			first := readCodexConfig(t, root)
			assertCodexStopEntries(t, first, "echo two", chime)
			if strings.Contains(first, "echo one") {
				t.Fatalf("expected old hook removed, got:\n%s", first)
			}
			if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
				t.Fatalf("sync after replacement: %v", err)
			}
			second := readCodexConfig(t, root)
			assertCodexStopEntries(t, second, "echo two", chime)
			if first != second {
				t.Fatalf("expected byte-identical sync after edit\nfirst:\n%s\nsecond:\n%s", first, second)
			}
		})
	}
}

func TestWriteCodexConfig_AgentSpecificEmptyStopOverChimeOnly(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexChimeBlockForTest())
	project := &config.ProjectConfig{
		Config: config.Config{Agents: config.AgentsConfig{
			Codex: config.CodexConfig{AgentSpecific: map[string]any{
				"hooks": map[string]any{"Stop": []any{}},
			}},
		}},
		Env: map[string]string{},
	}
	var previous string
	for i := 0; i < 2; i++ {
		if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
			t.Fatalf("sync %d: %v", i, err)
		}
		content := readCodexConfig(t, root)
		stop, ok := valueAtPath(parseCodexConfig(t, content), []string{"hooks", "Stop"})
		if !ok || !reflect.DeepEqual(stop, []any{}) {
			t.Fatalf("expected explicit empty Stop array, got %#v", stop)
		}
		if strings.Contains(content, codexChimeBeginMarker) || strings.Contains(content, agentLayerChimeMarker) {
			t.Fatalf("expected chime removed, got:\n%s", content)
		}
		if i > 0 && content != previous {
			t.Fatalf("expected byte-identical empty Stop sync\nfirst:\n%s\nsecond:\n%s", previous, content)
		}
		previous = content
	}
}

func TestWriteCodexConfig_AgentSpecificArrayTablesReplaceDottedSibling(t *testing.T) {
	t.Parallel()
	values := []struct {
		name  string
		value any
	}{
		{name: "array tables", value: []any{map[string]any{"name": "c"}}},
		{name: "empty array", value: []any{}},
		{name: "scalar array", value: []any{"c", "d"}},
		{name: "scalar", value: "c"},
	}
	contexts := []struct {
		name     string
		preamble string
		path     []string
	}{
		{name: "root", preamble: "custom.note = \"keep\"\n", path: []string{"custom", "items"}},
		{name: "unrelated table", preamble: "custom.note = \"keep\"\n[before]\nk = 2\n", path: []string{"custom", "items"}},
		{name: "ancestor table", preamble: "[outer]\ncustom.note = \"keep\"\n[before]\nk = 2\n", path: []string{"outer", "custom", "items"}},
		{name: "deepest ancestor table", preamble: "[outer]\nk = 3\n[outer.inner]\ncustom.note = \"keep\"\n[before]\nk = 2\n", path: []string{"outer", "inner", "custom", "items"}},
	}
	for _, context := range contexts {
		for _, desired := range values {
			t.Run(context.name+"/"+desired.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				header := "[[" + tomlpatch.FormatDottedKeyPath(context.path) + "]]\n"
				writeExistingCodexConfig(t, root, context.preamble+header+`name = "a"
# between elements
`+header+`name = "b"
# about other
[other]
k = 1
`)
				agentSpecific := map[string]any{"items": desired.value}
				for i := len(context.path) - 2; i >= 0; i-- {
					agentSpecific = map[string]any{context.path[i]: agentSpecific}
				}
				project := &config.ProjectConfig{
					Config: config.Config{Agents: config.AgentsConfig{
						Codex: config.CodexConfig{AgentSpecific: agentSpecific},
					}},
					Env: map[string]string{},
				}
				var previous string
				for i := 0; i < 3; i++ {
					if i == 2 {
						project.Config.Agents.Codex.AgentSpecific = nil
					}
					if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
						t.Fatalf("sync %d: %v", i, err)
					}
					content := readCodexConfig(t, root)
					parsed := parseCodexConfig(t, content)
					value, _ := valueAtPath(parsed, context.path)
					notePath := append(slices.Clone(context.path[:len(context.path)-1]), "note")
					note, _ := valueAtPath(parsed, notePath)
					if !reflect.DeepEqual(value, desired.value) || note != "keep" {
						t.Fatalf("expected replaced items %#v and preserved dotted sibling, got %#v, %#v", desired.value, value, note)
					}
					parentHeader := "[" + tomlpatch.FormatDottedKeyPath(context.path[:len(context.path)-1]) + "]"
					if strings.Contains(content, "# between elements") || strings.Contains(content, "\n"+parentHeader+"\n") {
						t.Fatalf("expected inter-element comment removed without adding a parent header, got:\n%s", content)
					}
					if !strings.Contains(content, "# about other\n[other]\nk = 1") {
						t.Fatalf("expected following table and comment preserved, got:\n%s", content)
					}
					if strings.Contains(context.preamble, "[before]") && !strings.Contains(content, "[before]\nk = 2") {
						t.Fatalf("expected preceding unrelated table preserved, got:\n%s", content)
					}
					if i > 0 && content != previous {
						t.Fatalf("expected byte-identical sync, including after removing passthrough config\nfirst:\n%s\nsecond:\n%s", previous, content)
					}
					previous = content
				}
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
			project := &config.ProjectConfig{
				Config: config.Config{Agents: config.AgentsConfig{
					Codex: config.CodexConfig{AgentSpecific: tc.agentSpecific},
				}},
				Env: map[string]string{},
			}
			var previous string
			for i := 0; i < 2; i++ {
				if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
					t.Fatalf("sync %d: %v", i, err)
				}
				content := readCodexConfig(t, root)
				parsed := parseCodexConfig(t, content)
				want, _ := valueAtPath(tc.agentSpecific, tc.path)
				if got, _ := valueAtPath(parsed, tc.path); !reflect.DeepEqual(got, want) {
					t.Fatalf("expected managed value %#v, got %#v\n%s", want, got, content)
				}
				if _, ok := valueAtPath(parsed, tc.keepPath); !ok {
					t.Fatalf("expected user value %v preserved, got:\n%s", tc.keepPath, content)
				}
				if !strings.Contains(content, tc.wantLine) {
					t.Fatalf("expected %q in:\n%s", tc.wantLine, content)
				}
				if i > 0 && content != previous {
					t.Fatalf("expected byte-identical sync\nfirst:\n%s\nsecond:\n%s", previous, content)
				}
				previous = content
			}
		})
	}
}

func TestWriteCodexConfig_AgentSpecificStopRepairsDuplicatedHooks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	userGroup := "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ncommand = \"echo user\"\ntimeout = 2\ntype = \"command\"\n"
	unmarkedChime := fmt.Sprintf("[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ncommand = %q\ntimeout = 5\ntype = \"command\"\n", agentLayerCodexChimeCommand)
	// Shape left by earlier releases: duplicated user groups split by another table,
	// an unmarked chime copy, and the marked chime block.
	writeExistingCodexConfig(t, root, codexPartialHeader+"\n[hooks]\n"+userGroup+"\n[notice]\nhide = true\n\n"+
		userGroup+"\n"+userGroup+unmarkedChime+"\n"+codexChimeBlockForTest())
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Notifications: config.NotificationsConfig{Chime: &enabled},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{AgentSpecific: codexAgentSpecificStopForTest("echo user")},
			},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("repair sync: %v", err)
	}
	first := readCodexConfig(t, root)
	assertCodexStopEntries(t, first, "echo user", true)
	if notice, _ := parseCodexConfig(t, first)["notice"].(map[string]any); notice["hide"] != true {
		t.Fatalf("expected notice preserved, got:\n%s", first)
	}
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if second := readCodexConfig(t, root); second != first {
		t.Fatalf("expected byte-identical sync after repair\nfirst:\n%s\nsecond:\n%s", first, second)
	}
}

func TestCodexTomlEditor_ArrayTableReplacementRemovesWholeMultilineValue(t *testing.T) {
	t.Parallel()
	const existing = `[[x.y]]
name = "a"
script = '''
echo hi
# done'''
[other]
k = 1
`
	editor := newCodexTomlEditor(existing)
	value := []any{map[string]any{"name": "c"}}
	if err := setManagedCodexPath(editor, parseCodexConfig(t, existing), []string{"x", "y"}, value); err != nil {
		t.Fatalf("replace array tables: %v", err)
	}
	content := editor.render()
	if strings.Contains(content, "done") || strings.Contains(content, "echo hi") {
		t.Fatalf("expected the whole multiline value replaced, got:\n%s", content)
	}
	if got, _ := valueAtPath(parseCodexConfig(t, content), []string{"x", "y"}); !reflect.DeepEqual(got, value) {
		t.Fatalf("expected replacement %#v, got %#v", value, got)
	}
}

func TestCodexTomlEditor_SetManagedPathReplacesArrayTablesAndDescendants(t *testing.T) {
	t.Parallel()
	const existing = `[[x.y]]
name = "a"
[[x.y.z]]
old = true
[[x.y]]
name = "b"
[other]
k = 1
notes = """
[[x.y.fake]]
"""
[x.y.extra]
old = true
# trailing note
`
	parsed := parseCodexConfig(t, existing)
	tests := []struct {
		name  string
		value any
	}{
		{name: "array tables", value: []any{
			map[string]any{"name": "c", "quoted key": map[string]any{"enabled": true}, "z": []any{map[string]any{"new": true}}},
			map[string]any{"name": "d"},
		}},
		{name: "empty array", value: []any{}},
		{name: "scalar array", value: []any{"c", "d"}},
		{name: "scalar", value: "c"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			editor := newCodexTomlEditor(existing)
			if err := setManagedCodexPath(editor, parsed, []string{"x", "y"}, tt.value); err != nil {
				t.Fatalf("replace array tables: %v", err)
			}
			content := editor.render()
			result := parseCodexConfig(t, content)
			value, ok := valueAtPath(result, []string{"x", "y"})
			if !ok || !reflect.DeepEqual(value, tt.value) {
				t.Fatalf("expected replacement %#v, got %#v", tt.value, value)
			}
			if !reflect.DeepEqual(result["other"], parsed["other"]) || !strings.Contains(content, "# trailing note") {
				t.Fatalf("expected unrelated table and trailing comment preserved, got:\n%s", content)
			}
			if !strings.Contains(content, "[other]\nk = 1\nnotes = \"\"\"\n[[x.y.fake]]\n\"\"\"") {
				t.Fatalf("expected unrelated table text untouched, got:\n%s", content)
			}
			arrayHeaders := 0
			for _, header := range editor.headerLines() {
				if !header.parsed || !pathHasPrefix(header.path, []string{"x", "y"}) {
					continue
				}
				if !header.isArray || !slices.Equal(header.path, []string{"x", "y"}) {
					t.Fatalf("unexpected descendant header remaining: %#v", header)
				}
				arrayHeaders++
			}
			wantHeaders := 0
			if tt.name == "array tables" {
				wantHeaders = 2
				if strings.Contains(content, "\n[x]\n") || !strings.HasPrefix(content, "[[x.y]]\n") {
					t.Fatalf("expected array tables replaced in place without parent header, got:\n%s", content)
				}
			}
			if arrayHeaders != wantHeaders {
				t.Fatalf("expected %d replacement headers, got %d", wantHeaders, arrayHeaders)
			}
		})
	}
}

func TestWriteCodexConfig_ChimeDisabledRemovesOnlyManagedBlock(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexPartialHeader+`
[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "echo user"
timeout = 2

`+codexChimeBlockForTest())
	project := &config.ProjectConfig{
		Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone}},
		Env:    map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	merged := readCodexConfig(t, root)
	if strings.Contains(merged, codexChimeBeginMarker) || strings.Contains(merged, agentLayerChimeMarker) {
		t.Fatalf("expected managed chime block removed, got:\n%s", merged)
	}
	if !strings.Contains(merged, `command = "echo user"`) {
		t.Fatalf("expected user Stop hook preserved, got:\n%s", merged)
	}
	assertValidTOML(t, merged)
}

func TestWriteCodexConfig_ChimeRejectsManagedBlockWithTrailingAssignment(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	existing := codexPartialHeader + codexChimeBlockForTest() + `user_key = "would-move"

[notices]
read = true
`
	writeExistingCodexConfig(t, root, existing)
	project := &config.ProjectConfig{
		Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone}},
		Env:    map[string]string{},
	}

	err := writeCodexConfig(RealSystem{}, root, project)
	if err == nil || !strings.Contains(err.Error(), "markers are incomplete or ambiguous") {
		t.Fatalf("expected ambiguous chime marker error, got %v", err)
	}
	if got := readCodexConfig(t, root); got != existing {
		t.Fatalf("expected ambiguous file left untouched, got:\n%s", got)
	}
}

func TestCleanCodexChimeHookRemovesManagedBlockWhenCodexDisabled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexPartialHeader+`
[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "echo user"
timeout = 2

`+codexChimeBlockForTest())
	configPath := filepath.Join(root, ".codex", "config.toml")
	if err := os.Chmod(configPath, 0o400); err != nil {
		t.Fatalf("chmod existing config: %v", err)
	}

	if err := cleanCodexChimeHook(RealSystem{}, root); err != nil {
		t.Fatalf("cleanCodexChimeHook: %v", err)
	}
	merged := readCodexConfig(t, root)
	if strings.Contains(merged, codexChimeBeginMarker) || strings.Contains(merged, agentLayerChimeMarker) {
		t.Fatalf("expected managed chime block removed, got:\n%s", merged)
	}
	if !strings.Contains(merged, `command = "echo user"`) {
		t.Fatalf("expected user Stop hook preserved, got:\n%s", merged)
	}
	assertValidTOML(t, merged)
	info, err := os.Stat(configPath)
	if err != nil {
		t.Fatalf("stat cleaned config: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o400 {
		t.Fatalf("cleaned config mode = %04o, want preserved 0400", got)
	}
}

func TestCodexChimeRejectsAugmentedMatchingHookWithoutMutation(t *testing.T) {
	t.Parallel()
	augmented := codexPartialHeader + fmt.Sprintf(`
[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = %q
timeout = 5
description = "user-owned"
`, agentLayerCodexChimeCommand)

	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("write enabled=%t", enabled), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeExistingCodexConfig(t, root, augmented)
			project := &config.ProjectConfig{
				Config: config.Config{Notifications: config.NotificationsConfig{Chime: &enabled}},
				Env:    map[string]string{},
			}
			err := writeCodexConfig(RealSystem{}, root, project)
			if err == nil || !strings.Contains(err.Error(), "augmented or ambiguous") {
				t.Fatalf("writeCodexConfig error = %v, want ownership ambiguity", err)
			}
			if got := readCodexConfig(t, root); got != augmented {
				t.Fatalf("ambiguous config must remain unchanged, got:\n%s", got)
			}
		})
	}

	t.Run("disabled-provider cleanup", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeExistingCodexConfig(t, root, augmented)
		err := cleanCodexChimeHook(RealSystem{}, root)
		if err == nil || !strings.Contains(err.Error(), "augmented or ambiguous") {
			t.Fatalf("cleanCodexChimeHook error = %v, want ownership ambiguity", err)
		}
		if got := readCodexConfig(t, root); got != augmented {
			t.Fatalf("ambiguous config must remain unchanged, got:\n%s", got)
		}
	})
}

func TestCleanCodexChimeHookRejectsSymlinkConfigDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	outsideConfig := filepath.Join(outside, "config.toml")
	if err := os.WriteFile(outsideConfig, []byte(codexPartialHeader+codexChimeBlockForTest()), 0o600); err != nil {
		t.Fatalf("write outside config: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, ".codex")); err != nil {
		t.Fatalf("seed .codex symlink: %v", err)
	}

	err := cleanCodexChimeHook(RealSystem{}, root)
	if err == nil || !strings.Contains(err.Error(), "must be a real file") {
		t.Fatalf("expected symlink cleanup error, got %v", err)
	}
	if got := readFileForTest(t, outsideConfig); !strings.Contains(got, agentLayerChimeMarker) {
		t.Fatalf("outside config must not be rewritten, got:\n%s", got)
	}
}

func TestCleanCodexChimeHookIgnoresSymlinkedConfigWithoutChime(t *testing.T) {
	t.Parallel()
	const userConfig = "model = \"gpt\"\n\n[mcp_servers.docs]\ncommand = \"docs\"\n"
	for _, tc := range []struct {
		name       string
		config     string
		linkedFile bool
	}{
		{name: "missing config"},
		{name: "config without chime", config: userConfig},
		{name: "linked config file without chime", config: userConfig, linkedFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			outside := t.TempDir()
			outsideConfig := filepath.Join(outside, "config.toml")
			if tc.config != "" {
				if err := os.WriteFile(outsideConfig, []byte(tc.config), 0o600); err != nil {
					t.Fatalf("write outside config: %v", err)
				}
			}
			if tc.linkedFile {
				if err := os.MkdirAll(filepath.Join(root, ".codex"), 0o700); err != nil {
					t.Fatalf("mkdir .codex: %v", err)
				}
				if err := os.Symlink(outsideConfig, filepath.Join(root, ".codex", "config.toml")); err != nil {
					t.Fatalf("seed config symlink: %v", err)
				}
			} else if err := os.Symlink(outside, filepath.Join(root, ".codex")); err != nil {
				t.Fatalf("seed .codex symlink: %v", err)
			}

			if err := cleanCodexChimeHook(RealSystem{}, root); err != nil {
				t.Fatalf("cleanCodexChimeHook: %v", err)
			}
			if tc.config == "" {
				if _, err := os.Stat(outsideConfig); !os.IsNotExist(err) {
					t.Fatalf("outside config created: %v", err)
				}
			} else if got := readFileForTest(t, outsideConfig); got != tc.config {
				t.Fatalf("outside config changed: %q", got)
			}
		})
	}
}

func TestCleanCodexChimeHookRejectsSymlinkConfigFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatalf("mkdir .codex: %v", err)
	}
	outsideConfig := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(outsideConfig, []byte(codexPartialHeader+codexChimeBlockForTest()), 0o600); err != nil {
		t.Fatalf("write outside config: %v", err)
	}
	if err := os.Symlink(outsideConfig, filepath.Join(codexDir, "config.toml")); err != nil {
		t.Fatalf("seed config symlink: %v", err)
	}

	err := cleanCodexChimeHook(RealSystem{}, root)
	if err == nil || !strings.Contains(err.Error(), "must be a real file") {
		t.Fatalf("expected symlink cleanup error, got %v", err)
	}
	if got := readFileForTest(t, outsideConfig); !strings.Contains(got, agentLayerChimeMarker) {
		t.Fatalf("outside config must not be rewritten, got:\n%s", got)
	}
}

func TestCleanCodexChimeHookIgnoresMalformedConfigWithoutActiveChime(t *testing.T) {
	t.Parallel()
	testCases := map[string]string{
		"no chime":        `model = [`,
		"commented chime": "# command = \"al hook chime codex\"\nmodel = [",
		"string chime":    "note = \"al hook chime codex\"\nmodel = [",
	}
	for name, content := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			configPath := filepath.Join(root, ".codex", "config.toml")
			if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
				t.Fatalf("mkdir .codex: %v", err)
			}
			if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			if err := cleanCodexChimeHook(RealSystem{}, root); err != nil {
				t.Fatalf("cleanCodexChimeHook should ignore malformed config without an active chime hook: %v", err)
			}
			if got := readFileForTest(t, configPath); got != content {
				t.Fatalf("expected malformed config untouched, got:\n%s", got)
			}
		})
	}
}

func TestWriteCodexConfig_ChimeMigratesExactUnmarkedStopGroup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexPartialHeader+`
[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "/usr/bin/afplay /System/Library/Sounds/Blow.aiff >/dev/null 2>&1 & printf '{\"continue\":true}\\n'"
timeout = 5
`)
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Notifications: config.NotificationsConfig{Chime: &enabled},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	merged := readCodexConfig(t, root)
	if got := strings.Count(merged, "[[hooks.Stop]]"); got != 1 {
		t.Fatalf("expected exact unmarked chime group replaced by one managed Stop group, got %d:\n%s", got, merged)
	}
	if !strings.Contains(merged, codexChimeBeginMarker) || !strings.Contains(merged, agentLayerChimeMarker) {
		t.Fatalf("expected managed marker after migration, got:\n%s", merged)
	}
	assertValidTOML(t, merged)
}

func TestWriteCodexConfig_ChimeMigratesLegacyDirectSoundGroups(t *testing.T) {
	t.Parallel()
	for _, marked := range []bool{false, true} {
		name := "unmarked"
		if marked {
			name = "marked"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			group := fmt.Sprintf("[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = %q\ntimeout = 5\n", legacyAgentLayerCodexChimeCommand)
			if marked {
				group = codexChimeBeginMarker + "\n" + group + codexChimeEndMarker + "\n"
			}
			writeExistingCodexConfig(t, root, codexPartialHeader+"\n"+group)
			enabled := true
			project := &config.ProjectConfig{Config: config.Config{Notifications: config.NotificationsConfig{Chime: &enabled}}, Env: map[string]string{}}
			if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
				t.Fatalf("writeCodexConfig: %v", err)
			}
			merged := readCodexConfig(t, root)
			if strings.Contains(merged, "/usr/bin/afplay") || !strings.Contains(merged, "al hook chime codex") {
				t.Fatalf("legacy command was not migrated:\n%s", merged)
			}
			if strings.Count(merged, codexChimeBeginMarker) != 1 {
				t.Fatalf("expected one managed region:\n%s", merged)
			}
		})
	}
}

func TestWriteCodexConfig_ChimePreservesHookTrustStateInsideManagedMarkers(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	trustKey := filepath.Join(root, ".codex", "config.toml") + ":stop:0:0"
	trustState := "\n[hooks.state." + tomlpatch.FormatKey(trustKey) + "]\ntrusted_hash = \"sha256:keep\"\n"
	chimeBlock := strings.Replace(codexChimeBlockForTest(), "\n"+codexChimeEndMarker+"\n", trustState+codexChimeEndMarker+"\n", 1)
	if !strings.Contains(chimeBlock, trustState) {
		t.Fatalf("test fixture did not insert trust state into managed chime block:\n%s", chimeBlock)
	}
	writeExistingCodexConfig(t, root, codexPartialHeader+"\n"+chimeBlock)
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Notifications: config.NotificationsConfig{Chime: &enabled},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	first := readCodexConfig(t, root)
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("second writeCodexConfig: %v", err)
	}
	second := readCodexConfig(t, root)
	if first != second {
		t.Fatalf("expected idempotent chime trust-state merge\nfirst:\n%s\nsecond:\n%s", first, second)
	}
	for _, want := range []string{
		"[hooks.state." + tomlpatch.FormatKey(trustKey) + "]",
		`trusted_hash = "sha256:keep"`,
		codexChimeBeginMarker,
		agentLayerChimeMarker,
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("expected %q in Codex config:\n%s", want, first)
		}
	}
	if got := strings.Count(first, `trusted_hash = "sha256:keep"`); got != 1 {
		t.Fatalf("expected one trusted hash entry, got %d:\n%s", got, first)
	}
	if got := strings.Count(first, codexChimeBeginMarker); got != 1 {
		t.Fatalf("expected one managed chime block, got %d:\n%s", got, first)
	}
	assertValidTOML(t, first)
}

func TestWriteCodexConfig_ChimeIgnoresMarkersInsideMultilineStrings(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexPartialHeader+`notes = """
`+codexChimeBeginMarker+`
[[hooks.Stop]]
`+codexChimeEndMarker+`
"""
`)
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Notifications: config.NotificationsConfig{Chime: &enabled},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	merged := readCodexConfig(t, root)
	parsed := parseCodexConfig(t, merged)
	notes, _ := parsed["notes"].(string)
	if !strings.Contains(notes, codexChimeBeginMarker) || !strings.Contains(notes, codexChimeEndMarker) {
		t.Fatalf("expected multiline marker text preserved in notes, got %q\n%s", notes, merged)
	}
	if got := strings.Count(merged, codexChimeBeginMarker); got != 2 {
		t.Fatalf("expected one marker in notes and one managed marker, got %d:\n%s", got, merged)
	}
	assertValidTOML(t, merged)
}

func TestWriteCodexConfig_ChimeRootInlineHooksConflictFails(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	existing := codexPartialHeader + `hooks = { state = { last_seen = "keep" } }
`
	writeExistingCodexConfig(t, root, existing)
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Notifications: config.NotificationsConfig{Chime: &enabled},
		},
		Env: map[string]string{},
	}

	err := writeCodexConfig(RealSystem{}, root, project)
	if err == nil || !strings.Contains(err.Error(), "incompatible shape at hooks") {
		t.Fatalf("expected root inline hooks conflict, got %v", err)
	}
	if got := readCodexConfig(t, root); got != existing {
		t.Fatalf("expected conflicting file left untouched, got:\n%s", got)
	}
}

func TestWriteCodexConfig_ChimeRejectsLegacyAgentSpecificHook(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Notifications: config.NotificationsConfig{Chime: &enabled},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{AgentSpecific: map[string]any{
					"hooks": map[string]any{
						"Stop": []any{map[string]any{"hooks": []any{chimeHandler(agentLayerCodexChimeCommand)}}},
					},
				}},
			},
		},
		Env: map[string]string{},
	}
	err := writeCodexConfig(RealSystem{}, t.TempDir(), project)
	if err == nil || !strings.Contains(err.Error(), "agents.codex.agent_specific.hooks") {
		t.Fatalf("expected legacy agent_specific chime error, got %v", err)
	}
}

func TestWriteCodexConfig_CleansKnownFeatureAndStatuslineForms(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, codexPartialHeader+`
features.apps = false
features.plugins = false
features.browser_use = false
features.in_app_browser = false
features.computer_use = false
features.custom = true
tui = { status_line = ["old"], notifications = true }
`)

	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
		},
		Env: map[string]string{},
	}
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	merged := readCodexConfig(t, root)
	for _, unexpected := range []string{"apps = false", "plugins = false", "browser_use = false", "in_app_browser = false", "computer_use = false", "status_line"} {
		if strings.Contains(merged, unexpected) {
			t.Fatalf("expected stale managed path %q removed, got:\n%s", unexpected, merged)
		}
	}
	for _, expected := range []string{"custom = true", "notifications = true"} {
		if !strings.Contains(merged, expected) {
			t.Fatalf("expected %q preserved, got:\n%s", expected, merged)
		}
	}
	assertValidTOML(t, merged)
}

func TestWriteCodexConfig_FailsOnInvalidExistingTOMLWithoutOverwrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const invalid = "[tui\nstatus_line = []\n"
	writeExistingCodexConfig(t, root, invalid)

	err := writeCodexConfig(RealSystem{}, root, &config.ProjectConfig{Env: map[string]string{}})
	if err == nil || !strings.Contains(err.Error(), "invalid existing Codex config TOML") {
		t.Fatalf("expected invalid existing TOML error, got %v", err)
	}
	if got := readCodexConfig(t, root); got != invalid {
		t.Fatalf("expected invalid file left untouched, got:\n%s", got)
	}
}

func TestWriteCodexConfig_ReadErrorDoesNotWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, "")
	readErr := errors.New("read denied")
	wrote := false
	sys := &MockSystem{
		Fallback: RealSystem{},
		ReadFileFunc: func(name string) ([]byte, error) {
			if name == filepath.Join(root, ".codex", "config.toml") {
				return nil, readErr
			}
			return RealSystem{}.ReadFile(name)
		},
		WriteFileAtomicFunc: func(filename string, data []byte, perm os.FileMode) error {
			wrote = true
			return RealSystem{}.WriteFileAtomic(filename, data, perm)
		},
	}

	err := writeCodexConfig(sys, root, &config.ProjectConfig{Env: map[string]string{}})
	if err == nil || !strings.Contains(err.Error(), "read denied") {
		t.Fatalf("expected read error, got %v", err)
	}
	if wrote {
		t.Fatal("expected read error to abort before write")
	}
}

func TestWriteCodexConfig_MalformedAgentSpecificProjectsFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		agentSpecific map[string]any
	}{
		{name: "projects scalar", agentSpecific: map[string]any{"projects": "bad"}},
		{name: "project entry scalar", agentSpecific: map[string]any{"projects": map[string]any{"/tmp/repo": "bad"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			project := &config.ProjectConfig{
				Config: config.Config{
					Agents: config.AgentsConfig{
						Codex: config.CodexConfig{AgentSpecific: tt.agentSpecific},
					},
				},
				Env: map[string]string{},
			}
			err := writeCodexConfig(RealSystem{}, t.TempDir(), project)
			if err == nil || !strings.Contains(err.Error(), "agents.codex.agent_specific.projects") {
				t.Fatalf("expected malformed projects error, got %v", err)
			}
		})
	}
}

func TestWriteCodexConfig_PreservesExistingQuotedProjectTrust(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), `repo"quote]#\slash`)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	absRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("canonical root: %v", err)
	}
	writeExistingCodexConfig(t, root, codexPartialHeader+`
[projects.`+tomlpatch.FormatKey(absRoot)+`]
trust_level = "on-request"
`)

	if err := writeCodexConfig(RealSystem{}, root, &config.ProjectConfig{Env: map[string]string{}}); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}

	merged := readCodexConfig(t, root)
	if strings.Count(merged, "[projects.") != 1 {
		t.Fatalf("expected one project table, got:\n%s", merged)
	}
	parsed := parseCodexConfig(t, merged)
	projects := parsed["projects"].(map[string]any)
	projectEntry := projects[absRoot].(map[string]any)
	if got := projectEntry["trust_level"]; got != "on-request" {
		t.Fatalf("expected existing trust preserved, got %#v", got)
	}
}

func TestWriteCodexConfig_ExistingShapeConflictFailsWithoutOverwrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const conflict = "tui = \"not-a-table\"\n"
	writeExistingCodexConfig(t, root, conflict)

	err := writeCodexConfig(RealSystem{}, root, &config.ProjectConfig{Env: map[string]string{}})
	if err == nil || !strings.Contains(err.Error(), "incompatible shape at tui") {
		t.Fatalf("expected shape conflict, got %v", err)
	}
	if got := readCodexConfig(t, root); got != conflict {
		t.Fatalf("expected conflicting file left untouched, got:\n%s", got)
	}
}

func TestWriteCodexConfig_UpdatesInlineTablesAndUnknownPassthroughLeaves(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeExistingCodexConfig(t, root, `# user-owned comment
features = { custom = false }
tui = { notifications = false }

[unrelated]
keep = true
`)
	project := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					AgentSpecific: map[string]any{
						"features": map[string]any{
							"apps":    true,
							"plugins": true,
							"custom":  true,
						},
						"tui": map[string]any{
							"notifications": true,
						},
						"experimental": map[string]any{
							"nested": int64(7),
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}

	merged := readCodexConfig(t, root)
	if !strings.HasPrefix(merged, codexPartialHeader+"# user-owned comment") {
		t.Fatalf("expected inserted header with user comment preserved after it, got:\n%s", merged)
	}
	parsed := parseCodexConfig(t, merged)
	features := parsed["features"].(map[string]any)
	if got := features["apps"]; got != true {
		t.Fatalf("expected managed feature apps updated in inline table, got %#v", got)
	}
	if got := features["plugins"]; got != true {
		t.Fatalf("expected managed feature plugins updated in inline table, got %#v", got)
	}
	if got := features["custom"]; got != true {
		t.Fatalf("expected unknown feature passthrough updated in inline table, got %#v", got)
	}
	tui := parsed["tui"].(map[string]any)
	if got := tui["notifications"]; got != true {
		t.Fatalf("expected unknown tui passthrough updated in inline table, got %#v", got)
	}
	experimental := parsed["experimental"].(map[string]any)
	if got := experimental["nested"]; got != int64(7) {
		t.Fatalf("expected experimental passthrough table, got %#v", got)
	}
	unrelated := parsed["unrelated"].(map[string]any)
	if got := unrelated["keep"]; got != true {
		t.Fatalf("expected unrelated table preserved, got %#v", got)
	}
}

func TestWriteCodexConfig_AgentSpecificManagedScalarTableFails(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const existing = codexPartialHeader + "\n[unrelated]\nkeep = true\n"
	writeExistingCodexConfig(t, root, existing)
	project := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					AgentSpecific: map[string]any{
						config.CodexModelKey: map[string]any{"name": "bad"},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	err := writeCodexConfig(RealSystem{}, root, project)
	if err == nil || !strings.Contains(err.Error(), "cannot render TOML table as scalar literal") {
		t.Fatalf("expected scalar table conflict, got %v", err)
	}
	if got := readCodexConfig(t, root); got != existing {
		t.Fatalf("expected existing config left untouched, got:\n%s", got)
	}
}

func TestCodexTomlEditor_RemovesManagedNamespaceAcrossEquivalentForms(t *testing.T) {
	t.Parallel()
	editor := newCodexTomlEditor(`
mcp_servers = { inline = { command = "old" } }
mcp_servers.dotted.command = "old"

[mcp_servers.table]
command = "old"

[unrelated]
mcp_servers = "not-root"
`)

	editor.removeNamespace([]string{config.CodexMCPServersKey})
	out := editor.render()
	if strings.Contains(out, "inline") || strings.Contains(out, "dotted") || strings.Contains(out, "[mcp_servers.table]") {
		t.Fatalf("expected root mcp_servers namespace removed, got:\n%s", out)
	}
	if !strings.Contains(out, `[unrelated]`) || !strings.Contains(out, `mcp_servers = "not-root"`) {
		t.Fatalf("expected unrelated table entry preserved, got:\n%s", out)
	}
	assertValidTOML(t, out)
}

func TestCodexTomlEditor_SetPathPlacesRootBeforeTablesAndCreatesTables(t *testing.T) {
	t.Parallel()
	editor := newCodexTomlEditor(`[hooks.state]
last_seen = "keep"
`)

	editor.setPathValue([]string{config.CodexModelKey}, `"gpt-5"`, nil)
	editor.setPathValue([]string{"tui", "status_line"}, `["weekly-limit"]`, nil)

	out := editor.render()
	if !strings.HasPrefix(out, `model = "gpt-5"`+"\n[hooks.state]") {
		t.Fatalf("expected root scalar before first table, got:\n%s", out)
	}
	if !strings.Contains(out, "\n[tui]\nstatus_line = [\"weekly-limit\"]") {
		t.Fatalf("expected tui table created, got:\n%s", out)
	}
	assertValidTOML(t, out)
}

func TestCodexTomlEditor_RemovesEmptyInlineTableAfterDeletingNestedValue(t *testing.T) {
	t.Parallel()
	editor := newCodexTomlEditor(`features = { apps = false }
[hooks.state]
keep = true
`)

	editor.removePath([]string{"features", "apps"})
	out := editor.render()
	if strings.Contains(out, "features") {
		t.Fatalf("expected empty inline features table removed, got:\n%s", out)
	}
	if !strings.Contains(out, "[hooks.state]") {
		t.Fatalf("expected unrelated table preserved, got:\n%s", out)
	}
}

func TestFormatInlineValue_RendersCompositeLiteralsForCodexPassthrough(t *testing.T) {
	t.Parallel()
	got := formatInlineValue(map[string]any{
		"enabled": true,
		"limit":   int64(3),
		"names":   []any{"one", "two"},
		"ratio":   1.5,
	})
	for _, expected := range []string{
		`enabled = true`,
		`limit = 3`,
		`names = ["one", "two"]`,
		`ratio = 1.5`,
	} {
		if !strings.Contains(got, expected) {
			t.Fatalf("expected %q in inline literal %q", expected, got)
		}
	}
	if literal, err := tomlLiteral("value"); err != nil || literal != `"value"` {
		t.Fatalf("unexpected scalar literal %q err=%v", literal, err)
	}
}

func TestMergeCodexConfig_FailsOnInvalidManagedFragment(t *testing.T) {
	t.Parallel()
	_, _, err := mergeCodexConfig("config.toml", "", codexManagedConfig{
		Content:     "[broken\n",
		TrustedRoot: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "generated Codex config is invalid TOML") {
		t.Fatalf("expected invalid managed fragment error, got %v", err)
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

func writeExistingCodexConfig(t *testing.T, root string, content string) {
	t.Helper()
	path := filepath.Join(root, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir .codex: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write existing codex config: %v", err)
	}
}

func readCodexConfig(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, ".codex", "config.toml")) // #nosec G304 -- test-controlled path.
	if err != nil {
		t.Fatalf("read codex config: %v", err)
	}
	return string(data)
}

func parseCodexConfig(t *testing.T, content string) map[string]any {
	t.Helper()
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(content), &parsed); err != nil {
		t.Fatalf("parse codex config: %v\n%s", err, content)
	}
	return parsed
}

func assertValidTOML(t *testing.T, content string) {
	t.Helper()
	_ = parseCodexConfig(t, content)
}

func codexAgentSpecificStopForTest(command string) map[string]any {
	return map[string]any{"hooks": map[string]any{"Stop": []any{
		map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 2}}},
	}}}
}

func assertCodexStopEntries(t *testing.T, content string, command string, chime bool) {
	t.Helper()
	value, ok := valueAtPath(parseCodexConfig(t, content), []string{"hooks", "Stop"})
	entries, array := value.([]any)
	wantChime := 0
	if chime {
		wantChime = 1
	}
	if !ok || !array || len(entries) != 1+wantChime {
		t.Fatalf("expected %d Stop entries, got %#v", 1+wantChime, value)
	}
	userCount, chimeCount := 0, 0
	for _, entry := range entries {
		group, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("expected Stop table, got %#v", entry)
		}
		hooks, ok := group["hooks"].([]any)
		if !ok || len(hooks) != 1 {
			t.Fatalf("expected one handler per Stop entry, got %#v", group)
		}
		handler, ok := hooks[0].(map[string]any)
		if !ok {
			t.Fatalf("expected hook table, got %#v", hooks[0])
		}
		if reflect.DeepEqual(handler, map[string]any{"type": "command", "command": command, "timeout": int64(2)}) {
			userCount++
		}
		if chimeHandlerMatchesAny(handler, managedChimeCommandVariants(agentLayerCodexChimeCommand)) {
			chimeCount++
		}
	}
	if userCount != 1 || chimeCount != wantChime {
		t.Fatalf("expected one user handler and %d chime handlers, got %d and %d", wantChime, userCount, chimeCount)
	}
	for _, marker := range []string{codexChimeBeginMarker, codexChimeEndMarker} {
		if count := strings.Count(content, marker); count != wantChime {
			t.Fatalf("expected %d %q markers, got %d", wantChime, marker, count)
		}
	}
}

func codexChimeBlockForTest() string {
	var builder strings.Builder
	appendCodexChimeBlock(&builder)
	return builder.String()
}

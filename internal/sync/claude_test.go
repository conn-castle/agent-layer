package sync

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// claudeProject returns a project with one allowed command and one Claude MCP
// server, both of which render only when mode approves them.
func claudeProject(mode string, claude config.ClaudeConfig) *config.ProjectConfig {
	return &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: mode},
			Agents:    config.AgentsConfig{Claude: claude},
			MCP: config.MCPConfig{Servers: []config.MCPServer{
				{ID: "example", Enabled: new(true), Transport: "http", URL: "https://example.com", Clients: []string{"claude"}},
			}},
		},
		CommandsAllow: []string{"git status"},
	}
}

func claudeChimeProject(agentSpecific map[string]any) *config.ProjectConfig {
	project := claudeProject("", config.ClaudeConfig{AgentSpecific: agentSpecific})
	project.Config.Notifications.Chime = new(true)
	return project
}

// hookGroup returns one native hook group holding handlers.
func hookGroup(handlers ...any) map[string]any {
	return map[string]any{"hooks": handlers}
}

func commandHook(command string) map[string]any {
	return map[string]any{"type": "command", "command": command}
}

func questionToolHookGroup(handlers ...any) map[string]any {
	return map[string]any{"matcher": "AskUserQuestion", "hooks": handlers}
}

func requireJSONValue(t *testing.T, want, got any) {
	t.Helper()
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(got)
	require.NoError(t, err)
	require.JSONEq(t, string(wantJSON), string(gotJSON))
}

func TestBuildClaudeSettings(t *testing.T) {
	t.Parallel()
	const none, all, yolo = config.ApprovalModeNone, config.ApprovalModeAll, config.ApprovalModeYOLO
	// Commands render first in Claude Bash form, then sorted MCP servers.
	managedAllow := []string{"Bash(git status:*)", "mcp__example__*"}
	features := map[string]any{"example_feature": true}
	managedQuestionHook := questionToolHookGroup(commandHook(askUserQuestionHookCommand))
	managedChimeGroup := hookGroup(chimeHandler(agentLayerClaudeChimeCommand))
	questionTool := func(agentSpecific map[string]any) config.ClaudeConfig {
		return config.ClaudeConfig{DisableQuestionTool: new(true), AgentSpecific: agentSpecific}
	}
	blockedQuestionTool := map[string]any{
		"permissions": map[string]any{"deny": []string{"AskUserQuestion"}},
		"hooks":       map[string]any{"PreToolUse": []any{managedQuestionHook}},
	}
	// An async handler cannot block, so it must not suppress the managed one.
	userQuestionHook := questionToolHookGroup(
		commandHook("true"),
		map[string]any{"type": "command", "command": askUserQuestionHookCommand, "async": true},
	)
	userStop := hookGroup(map[string]any{"type": "command", "command": "echo user", "timeout": int64(3)})
	disableToggles := map[string]any{
		"env": map[string]any{
			"CLAUDE_CODE_AUTO_CONNECT_IDE": "false",
			"ENABLE_CLAUDEAI_MCP_SERVERS":  "false",
		},
		"autoMemoryEnabled": false,
		"permissions":       map[string]any{"deny": []any{"AskUserQuestion"}},
		"hooks":             map[string]any{"PreToolUse": []any{map[string]any{"matcher": "AskUserQuestion"}}},
	}
	for _, tc := range []struct {
		name    string
		project *config.ProjectConfig
		want    map[string]any
	}{
		{"approvals all", claudeProject(all, config.ClaudeConfig{}), map[string]any{"permissions": map[string]any{"allow": managedAllow}}},
		{"approvals none", claudeProject(none, config.ClaudeConfig{}), map[string]any{}},
		{"approvals yolo", claudeProject(yolo, config.ClaudeConfig{}), map[string]any{"permissions": map[string]any{"allow": managedAllow}}},
		{
			"agent_specific",
			claudeProject(none, config.ClaudeConfig{AgentSpecific: map[string]any{"features": features}}),
			map[string]any{"features": features},
		},
		{
			"agent_specific with approvals",
			claudeProject(all, config.ClaudeConfig{AgentSpecific: map[string]any{"features": features}}),
			map[string]any{"features": features, "permissions": map[string]any{"allow": managedAllow}},
		},
		{
			"agent_specific deny preserves managed allow",
			claudeProject(all, config.ClaudeConfig{AgentSpecific: map[string]any{"permissions": map[string]any{"deny": []string{"AskUserQuestion"}}}}),
			map[string]any{"permissions": map[string]any{"allow": managedAllow, "deny": []string{"AskUserQuestion"}}},
		},
		{
			"agent_specific allow replaces managed allow",
			claudeProject(all, config.ClaudeConfig{AgentSpecific: map[string]any{"permissions": map[string]any{"allow": []string{"Bash(custom:*)"}}}}),
			map[string]any{"permissions": map[string]any{"allow": []string{"Bash(custom:*)"}}},
		},
		{"agent_specific disable toggles", claudeProject(none, config.ClaudeConfig{AgentSpecific: disableToggles}), disableToggles},
		{"effort", claudeProject(none, config.ClaudeConfig{ReasoningEffort: "high"}), map[string]any{"effortLevel": "high"}},
		// "max" is session-only (--effort flag), including when padded.
		{"effort max is not persisted", claudeProject(none, config.ClaudeConfig{ReasoningEffort: "max"}), map[string]any{}},
		{"effort padded max is not persisted", claudeProject(none, config.ClaudeConfig{ReasoningEffort: " max "}), map[string]any{}},
		{
			"agent_specific effort overrides max",
			claudeProject(none, config.ClaudeConfig{ReasoningEffort: "max", AgentSpecific: map[string]any{"effortLevel": "low"}}),
			map[string]any{"effortLevel": "low"},
		},
		{
			"agent_specific effort overrides high",
			claudeProject(none, config.ClaudeConfig{ReasoningEffort: "high", AgentSpecific: map[string]any{"effortLevel": "low"}}),
			map[string]any{"effortLevel": "low"},
		},
		{"question tool blocked", claudeProject(none, questionTool(nil)), blockedQuestionTool},
		{"question tool flag false", claudeProject(none, config.ClaudeConfig{DisableQuestionTool: new(false)}), map[string]any{}},
		{
			"question tool block unions with user entries",
			claudeProject(none, questionTool(map[string]any{
				"permissions": map[string]any{"deny": []any{"Bash(rm:*)"}},
				"hooks":       map[string]any{"PreToolUse": []any{userQuestionHook}},
			})),
			map[string]any{
				"permissions": map[string]any{"deny": []string{"Bash(rm:*)", "AskUserQuestion"}},
				"hooks":       map[string]any{"PreToolUse": []any{userQuestionHook, managedQuestionHook}},
			},
		},
		{
			"question tool block unions with string slice deny",
			claudeProject(none, questionTool(map[string]any{"permissions": map[string]any{"deny": []string{"Bash(rm:*)"}}})),
			map[string]any{
				"permissions": map[string]any{"deny": []string{"Bash(rm:*)", "AskUserQuestion"}},
				"hooks":       blockedQuestionTool["hooks"],
			},
		},
		{
			"question tool block is idempotent",
			claudeProject(none, questionTool(map[string]any{
				"permissions": map[string]any{"deny": []any{"AskUserQuestion"}},
				"hooks":       map[string]any{"PreToolUse": []any{managedQuestionHook}},
			})),
			blockedQuestionTool,
		},
		{
			// Bypass mode ignores permissions.deny, so the hook must be present.
			"question tool block under yolo keeps hook and managed allow",
			claudeProject(yolo, questionTool(nil)),
			map[string]any{
				"permissions": map[string]any{"allow": managedAllow, "deny": []string{"AskUserQuestion"}},
				"hooks":       blockedQuestionTool["hooks"],
			},
		},
		{
			"question tool block preserves managed allow",
			claudeProject(all, questionTool(nil)),
			map[string]any{
				"permissions": map[string]any{"allow": managedAllow, "deny": []string{"AskUserQuestion"}},
				"hooks":       blockedQuestionTool["hooks"],
			},
		},
		{"chime", claudeChimeProject(nil), map[string]any{"hooks": map[string]any{"Stop": []any{managedChimeGroup}}}},
		{
			"chime preserves user Stop hooks",
			claudeChimeProject(map[string]any{"hooks": map[string]any{"Stop": []any{userStop}}}),
			map[string]any{"hooks": map[string]any{"Stop": []any{userStop, managedChimeGroup}}},
		},
		{
			"chime appends after malformed Stop entries",
			claudeChimeProject(map[string]any{"hooks": map[string]any{"Stop": []any{"keep scalar entry", map[string]any{"hooks": "keep malformed hooks value"}}}}),
			map[string]any{"hooks": map[string]any{"Stop": []any{"keep scalar entry", map[string]any{"hooks": "keep malformed hooks value"}, managedChimeGroup}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			settings, err := buildClaudeSettings("/repo", tc.project)
			require.NoError(t, err)
			requireJSONValue(t, tc.want, settings)
		})
	}
}

// Malformed overrides must fail instead of silently dropping a user setting.
func TestBuildClaudeSettingsErrors(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		chime         bool
		agentSpecific map[string]any
		wantErr       string
	}{
		"question tool permissions scalar": {agentSpecific: map[string]any{"permissions": "not-a-table"}, wantErr: "permissions"},
		"question tool hooks scalar":       {agentSpecific: map[string]any{"hooks": "not-a-table"}, wantErr: "hooks"},
		"question tool deny scalar":        {agentSpecific: map[string]any{"permissions": map[string]any{"deny": "Bash(rm:*)"}}, wantErr: "permissions.deny"},
		"question tool PreToolUse scalar":  {agentSpecific: map[string]any{"hooks": map[string]any{"PreToolUse": "not-a-list"}}, wantErr: "hooks.PreToolUse"},
		"chime hooks scalar":               {chime: true, agentSpecific: map[string]any{"hooks": "not-a-table"}, wantErr: "notifications.chime"},
		"chime Stop scalar":                {chime: true, agentSpecific: map[string]any{"hooks": map[string]any{"Stop": "not-a-list"}}, wantErr: "notifications.chime"},
		"chime legacy agent_specific hook": {
			chime:         true,
			agentSpecific: map[string]any{"hooks": map[string]any{"Stop": []any{hookGroup(chimeHandler(agentLayerClaudeChimeCommand))}}},
			wantErr:       "agents.claude.agent_specific.hooks",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			project := claudeProject(config.ApprovalModeNone, config.ClaudeConfig{DisableQuestionTool: new(true), AgentSpecific: tc.agentSpecific})
			if tc.chime {
				project = claudeChimeProject(tc.agentSpecific)
			}
			_, err := buildClaudeSettings("/repo", project)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestBuildClaudeSettingsAgentSpecificMergeDoesNotMutateConfig(t *testing.T) {
	t.Parallel()
	newAgentSpecific := func() map[string]any {
		return map[string]any{"permissions": map[string]any{
			"deny":   []string{"AskUserQuestion"},
			"nested": map[string]any{"custom": true},
		}}
	}
	agentSpecific := newAgentSpecific()
	settings, err := buildClaudeSettings("/repo", claudeProject(config.ApprovalModeAll, config.ClaudeConfig{AgentSpecific: agentSpecific}))
	require.NoError(t, err)
	merged := settings["permissions"].(map[string]any)
	require.Contains(t, merged, "allow")

	// Mutating the merged maps and slices must not reach the source config.
	merged["injected"] = "from-test"
	merged["nested"].(map[string]any)["injected"] = true
	merged["deny"].([]string)[0] = "Mutated"
	require.Equal(t, newAgentSpecific(), agentSpecific)
}

func TestInjectClaudeChimeHookDedupesManagedHandlers(t *testing.T) {
	t.Parallel()
	current := hookGroup(chimeHandler(agentLayerClaudeChimeCommand))
	user := hookGroup(map[string]any{"type": "command", "command": "echo user", "timeout": 3})
	for name, tc := range map[string]struct{ existing, want []any }{
		"exact handler":      {[]any{current}, []any{current}},
		"legacy and current": {[]any{current, hookGroup(chimeHandler(legacyAgentLayerClaudeChimeCommand)), user}, []any{user, current}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			settings := map[string]any{"hooks": map[string]any{"Stop": tc.existing}}
			require.NoError(t, injectClaudeChimeHook(settings))
			requireJSONValue(t, map[string]any{"hooks": map[string]any{"Stop": tc.want}}, settings)
		})
	}
}

func TestWriteClaudeSettings(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, writeClaudeSettings(RealSystem{}, root, claudeProject(config.ApprovalModeAll, config.ClaudeConfig{})))
	require.JSONEq(t, `{"permissions":{"allow":["Bash(git status:*)","mcp__example__*"]}}`,
		readFileForTest(t, filepath.Join(root, ".claude", "settings.json")))
}

func seedClaudeSettings(t *testing.T, root, content string) string {
	t.Helper()
	path := filepath.Join(root, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestCleanClaudeChimeHookRemovesOnlyManagedHandler(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	settingsPath := seedClaudeSettings(t, root, `{
  "id": 9007199254740993,
  "hooks": {
    "SessionStart": [{"hooks":[{"type":"command","command":"al hook # agent-layer-herdr"}]}],
    "Stop": [
      {"hooks": [{
        "type": "command",
        "command": "/usr/bin/afplay /System/Library/Sounds/Blow.aiff >/dev/null 2>&1 & # agent-layer-chime",
        "timeout": 5.0
      }]},
      {"hooks": [{"type": "command", "command": "echo user", "timeout": 5}]}
    ]
  },
  "theme": "keep"
}
`)
	require.NoError(t, cleanClaudeChimeHook(RealSystem{}, root))
	updated := readFileForTest(t, settingsPath)
	require.NotContains(t, updated, "agent-layer-chime")
	require.NotContains(t, updated, "/usr/bin/afplay")
	for _, want := range []string{`"command": "echo user"`, `"theme": "keep"`, `"id": 9007199254740993`, agentLayerHerdRMarker} {
		require.Contains(t, updated, want)
	}

	require.NoError(t, cleanClaudeHerdRHook(RealSystem{}, root))
	cleaned := readFileForTest(t, settingsPath)
	require.NotContains(t, cleaned, agentLayerHerdRMarker)
	require.Contains(t, cleaned, `"id": 9007199254740993`)
	info, err := os.Stat(settingsPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestCleanClaudeChimeHookRemovesHookWrittenBySync(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	user := hookGroup(map[string]any{"type": "command", "command": "echo user", "timeout": int64(3)})
	require.NoError(t, writeClaudeSettings(RealSystem{}, root, claudeChimeProject(map[string]any{"hooks": map[string]any{"Stop": []any{user}}})))
	settingsPath := filepath.Join(root, ".claude", "settings.json")
	require.Contains(t, readFileForTest(t, settingsPath), agentLayerChimeMarker)

	require.NoError(t, cleanClaudeChimeHook(RealSystem{}, root))
	require.JSONEq(t, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo user","timeout":3}]}]}}`, readFileForTest(t, settingsPath))
}

func TestCleanClaudeChimeHookRemovesEscapedHandlers(t *testing.T) {
	t.Parallel()
	unmarked := func(command string) string { return strings.TrimSuffix(command, " # "+agentLayerChimeMarker) }
	// JSON permits any mix of raw and escaped characters, in either hex case.
	escape := func(command string, oldnew ...string) string { return strings.NewReplacer(oldnew...).Replace(command) }
	for name, command := range map[string]string{
		"current":          escape(agentLayerClaudeChimeCommand, ">", `\u003e`),
		"unmarked current": escape(unmarked(agentLayerClaudeChimeCommand), ">", `\u003e`),
		"legacy":           escape(legacyAgentLayerClaudeChimeCommand, ">", `\u003e`),
		"unmarked legacy":  escape(unmarked(legacyAgentLayerClaudeChimeCommand), ">", `\u003e`),
		"unicode prefix":   escape(agentLayerClaudeChimeCommand, "a", `\u0061`, ">", `\u003E`),
		"Go encoding":      escape(unmarked(legacyAgentLayerClaudeChimeCommand), ">", `\u003e`, "&", `\u0026`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			settingsPath := seedClaudeSettings(t, root, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"`+command+
				`","timeout":5},{"type":"command","command":"echo user","timeout":3}]}]},"theme":"keep"}`)
			require.NoError(t, cleanClaudeChimeHook(RealSystem{}, root))
			require.JSONEq(t, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo user","timeout":3}]}]},"theme":"keep"}`,
				readFileForTest(t, settingsPath))
		})
	}
}

func TestCleanClaudeChimeHookPreservesAugmentedMatchingHandler(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	managed := `{"type":"command","command":"` + legacyAgentLayerClaudeChimeCommand + `","timeout":5}`
	augmented := strings.Replace(managed, "}", `,"description":"user-owned"}`, 1)
	settingsPath := seedClaudeSettings(t, root, `{"hooks":{"Stop":[{"hooks":[`+augmented+`,`+managed+`]}]}}`)
	require.NoError(t, cleanClaudeChimeHook(RealSystem{}, root))
	require.JSONEq(t, `{"hooks":{"Stop":[{"hooks":[`+augmented+`]}]}}`, readFileForTest(t, settingsPath))
}

func TestCleanClaudeChimeHookLeavesSettingsUntouched(t *testing.T) {
	t.Parallel()
	const note = `"note":"` + agentLayerClaudeChimeCommand + `"`
	escapedNote := func(oldnew ...string) string { return strings.NewReplacer(oldnew...).Replace(note) }
	for name, tc := range map[string]struct {
		content  string
		writeErr error
		wantErr  string
	}{
		"malformed without chime":      {content: `{"hooks":`},
		"malformed with chime":         {content: `{` + note + `,"hooks":`, wantErr: "invalid Claude settings"},
		"malformed hooks":              {content: `{"hooks":"bad",` + note + `}`, wantErr: "hooks must be a table"},
		"malformed Stop":               {content: `{"hooks":{"Stop":"bad"},` + note + `}`, wantErr: "hooks.Stop must be a list"},
		"malformed handler list":       {content: `{"hooks":{"Stop":[{"hooks":"bad"}]},` + note + `}`, wantErr: "hooks.Stop.hooks must be a list"},
		"note with no hooks":           {content: `{` + note + `,"theme":"keep"}`},
		"note with no Stop":            {content: `{"hooks":{},` + note + `}`},
		"note with scalar Stop entry":  {content: `{"hooks":{"Stop":["keep scalar entry"]},` + note + `}`},
		"note with group without hook": {content: `{"hooks":{"Stop":[{"matcher":"keep group"}]},` + note + `}`},
		"escaped note":                 {content: `{"hooks":{},` + escapedNote(">", `\u003e`, "&", `\u0026`) + `}`},
		"note with mixed escaping":     {content: `{"hooks":{},` + escapedNote(">", `\u003e`) + `}`},
		"write error": {
			content:  `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + agentLayerClaudeChimeCommand + `","timeout":5}]}]}}`,
			writeErr: errors.New("write denied"),
			wantErr:  "write denied",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			settingsPath := seedClaudeSettings(t, root, tc.content)
			sys := &MockSystem{WriteFileAtomicFunc: func(filename string, data []byte, perm os.FileMode) error {
				if tc.writeErr != nil {
					return tc.writeErr
				}
				return RealSystem{}.WriteFileAtomic(filename, data, perm)
			}}
			err := cleanClaudeChimeHook(sys, root)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.Equal(t, tc.content, readFileForTest(t, settingsPath))
		})
	}
}

// Symlinked settings are left alone, and fail only when they hold the chime.
func TestCleanClaudeChimeHookSymlinkedSettings(t *testing.T) {
	t.Parallel()
	const userSettings = `{"model":"opus","hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`
	const chimeSettings = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + agentLayerClaudeChimeCommand + `","timeout":5}]}]}}`
	for _, tc := range []struct {
		name, link, target, settings, wantErr string
	}{
		{name: "missing settings", link: ".claude"},
		{name: "dangling directory", link: ".claude", target: "missing"},
		{name: "linked directory", link: ".claude", settings: userSettings},
		{name: "linked file", link: ".claude/settings.json", target: "settings.json", settings: userSettings},
		{name: "linked directory with chime", link: ".claude", settings: chimeSettings, wantErr: "must be a real file"},
		{name: "linked file with chime", link: ".claude/settings.json", target: "settings.json", settings: chimeSettings, wantErr: "must be a real file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, outside := t.TempDir(), t.TempDir()
			if tc.settings != "" {
				require.NoError(t, os.WriteFile(filepath.Join(outside, "settings.json"), []byte(tc.settings), 0o600))
			}
			link := filepath.Join(root, tc.link)
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o700))
			require.NoError(t, os.Symlink(filepath.Join(outside, tc.target), link))
			before := testutil.SnapshotEvidence(t, root, outside)

			err := cleanClaudeChimeHook(RealSystem{}, root)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.Equal(t, before, testutil.SnapshotEvidence(t, root, outside))
		})
	}
}

func TestRemoveClaudeChimeHookFiltersEarlierGroupsBeforeMalformedHandlerList(t *testing.T) {
	t.Parallel()
	userHandler := map[string]any{"type": "command", "command": "user stop"}
	earlier := map[string]any{hooksKey: []any{chimeHandler(agentLayerClaudeChimeCommand), userHandler}}
	malformed := map[string]any{hooksKey: "bad"}
	laterHandlers := []any{chimeHandler(agentLayerClaudeChimeCommand)}
	later := map[string]any{hooksKey: laterHandlers}
	stop := []any{earlier, malformed, later}
	hooks := map[string]any{stopHookKey: stop}
	settings := map[string]any{hooksKey: hooks}

	changed, err := removeClaudeChimeHook(settings)
	wantErr := ".claude/settings.json hooks.Stop.hooks must be a list to merge the managed notifications chime hook; " +
		"remove or fix that override, or set notifications.chime = false"
	if changed || err == nil || err.Error() != wantErr {
		t.Fatalf("expected unchanged malformed handler-list error %q, got changed=%v err=%v", wantErr, changed, err)
	}
	gotStop, ok := hooks[stopHookKey].([]any)
	if !ok || len(gotStop) != 3 || &gotStop[0] != &stop[0] {
		t.Fatalf("expected original Stop list left in place, got %#v", hooks[stopHookKey])
	}
	for i, want := range []map[string]any{earlier, malformed, later} {
		if got, ok := gotStop[i].(map[string]any); !ok || reflect.ValueOf(got).Pointer() != reflect.ValueOf(want).Pointer() {
			t.Fatalf("expected Stop group %d to keep its identity, got %#v", i, gotStop[i])
		}
	}
	if !reflect.DeepEqual(earlier[hooksKey], []any{userHandler}) {
		t.Fatalf("expected earlier group filtered before the error, got %#v", earlier[hooksKey])
	}
	if malformed[hooksKey] != "bad" || len(malformed) != 1 {
		t.Fatalf("expected malformed group unchanged, got %#v", malformed)
	}
	gotLater, ok := later[hooksKey].([]any)
	if !ok || len(gotLater) != 1 || &gotLater[0] != &laterHandlers[0] {
		t.Fatalf("expected later group untouched, got %#v", later[hooksKey])
	}
}

func TestChimeHandlerMatchesAnyRequiresExactManagedHandler(t *testing.T) {
	t.Parallel()
	const managed = agentLayerClaudeChimeCommand
	for name, tc := range map[string]struct {
		handler any
		want    bool
	}{
		"non-map":         {handler: "not a hook"},
		"extra key":       {handler: map[string]any{"type": "command", "command": managed, "timeout": agentLayerChimeTimeout, "description": "user-owned"}},
		"missing command": {handler: map[string]any{"type": "command", "timeout": agentLayerChimeTimeout, "note": "not generated"}},
		"wrong type":      {handler: map[string]any{"type": "prompt", "command": managed, "timeout": agentLayerChimeTimeout}},
		"wrong command":   {handler: map[string]any{"type": "command", "command": "echo user", "timeout": agentLayerChimeTimeout}},
		"string timeout":  {handler: map[string]any{"type": "command", "command": managed, "timeout": "5"}},
		"int timeout":     {handler: map[string]any{"type": "command", "command": managed, "timeout": 5}, want: true},
		"int64 timeout":   {handler: map[string]any{"type": "command", "command": managed, "timeout": int64(5)}, want: true},
		"float64 timeout": {handler: map[string]any{"type": "command", "command": managed, "timeout": float64(5)}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, chimeHandlerMatchesAny(tc.handler, map[string]struct{}{managed: {}}))
		})
	}
}

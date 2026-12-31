package sync

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// claudeProject returns a project with one allowed command and one Claude MCP
// server, both of which render only when mode approves them.
func claudeProject(mode string, claude config.ClaudeConfig) *config.ProjectConfig {
	project := mcpProject(nil, config.MCPServer{ID: "example", Transport: "http", URL: "https://example.com", Clients: []string{"claude"}})
	project.Config.Approvals.Mode = mode
	project.Config.Agents.Claude = claude
	project.CommandsAllow = []string{"git status"}
	return project
}

func claudeQuestionProject(mode string, overrides map[string]any) *config.ProjectConfig {
	return claudeProject(mode, config.ClaudeConfig{DisableQuestionTool: new(true), AgentSpecific: overrides})
}

func claudeChimeProject(agentSpecific map[string]any) *config.ProjectConfig {
	project := chimeProject(true)
	project.Config.Agents.Claude.AgentSpecific = agentSpecific
	return project
}

func hookGroup(handlers ...any) map[string]any {
	return map[string]any{"hooks": handlers}
}

func stopHooks(groups ...any) map[string]any {
	return map[string]any{"hooks": map[string]any{"Stop": groups}}
}

func TestBuildClaudeSettings(t *testing.T) {
	t.Parallel()
	const none, all, yolo = config.ApprovalModeNone, config.ApprovalModeAll, config.ApprovalModeYOLO
	// Commands render first in Claude Bash form, then sorted MCP servers.
	managedAllow := []string{"Bash(git status:*)", "mcp__example__*"}
	features := map[string]any{"example_feature": true}
	customAllow := []string{"Bash(custom:*)"}
	customDeny := []string{"AskUserQuestion"}
	overrides := func(mode string, settings map[string]any) *config.ProjectConfig {
		return claudeProject(mode, config.ClaudeConfig{AgentSpecific: settings})
	}
	allow := map[string]any{"permissions": map[string]any{"allow": managedAllow}}
	managedQuestionHook := map[string]any{"matcher": "AskUserQuestion", "hooks": []any{
		map[string]any{"type": "command", "command": askUserQuestionHookCommand},
	}}
	block := map[string]any{"PreToolUse": []any{managedQuestionHook}}
	deny := []any{"AskUserQuestion"}
	blocked := map[string]any{"permissions": map[string]any{"deny": deny}, "hooks": block}
	blockedWithAllow := map[string]any{"permissions": map[string]any{"allow": managedAllow, "deny": deny}, "hooks": block}
	// An async handler cannot block, so it must not suppress the managed one.
	userQuestionHook := map[string]any{"matcher": "AskUserQuestion", "hooks": []any{
		map[string]any{"type": "command", "command": "true"},
		map[string]any{"type": "command", "command": askUserQuestionHookCommand, "async": true},
	}}
	managedStop := hookGroup(map[string]any{"type": "command", "command": chime.ClaudeHookCommand, "timeout": 5})
	userStop := hookGroup(map[string]any{"type": "command", "command": "echo user", "timeout": int64(3)})
	malformed := map[string]any{"hooks": "keep malformed hooks value"}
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
		{"approvals all", claudeProject(all, config.ClaudeConfig{}), allow},
		{"approvals none", claudeProject(none, config.ClaudeConfig{}), map[string]any{}},
		{"approvals yolo", claudeProject(yolo, config.ClaudeConfig{}), allow},
		{"agent_specific", overrides(none, map[string]any{"features": features}), map[string]any{"features": features}},
		{
			"agent_specific with approvals",
			overrides(all, map[string]any{"features": features}),
			map[string]any{"features": features, "permissions": allow["permissions"]},
		},
		{
			"agent_specific deny preserves managed allow",
			overrides(all, map[string]any{"permissions": map[string]any{"deny": customDeny}}),
			map[string]any{"permissions": map[string]any{"allow": managedAllow, "deny": customDeny}},
		},
		{
			"agent_specific allow replaces managed allow",
			overrides(all, map[string]any{"permissions": map[string]any{"allow": customAllow}}),
			map[string]any{"permissions": map[string]any{"allow": customAllow}},
		},
		{"agent_specific disable toggles", overrides(none, disableToggles), disableToggles},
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
		{"question tool flag false", claudeProject(none, config.ClaudeConfig{DisableQuestionTool: new(false)}), map[string]any{}},
		{"question tool blocked", claudeQuestionProject(none, nil), blocked},
		{
			"question tool block is idempotent",
			claudeQuestionProject(none, map[string]any{"permissions": map[string]any{"deny": []any{"AskUserQuestion"}}, "hooks": block}),
			blocked,
		},
		// Bypass mode ignores permissions.deny, so the hook must be present.
		{"question tool block under yolo", claudeQuestionProject(yolo, nil), blockedWithAllow},
		{"question tool block preserves managed allow", claudeQuestionProject(all, nil), blockedWithAllow},
		{
			"question tool block unions with user entries",
			claudeQuestionProject(none, map[string]any{
				"permissions": map[string]any{"deny": []any{"Bash(rm:*)"}},
				"hooks":       map[string]any{"PreToolUse": []any{userQuestionHook}},
			}),
			map[string]any{
				"permissions": map[string]any{"deny": []any{"Bash(rm:*)", "AskUserQuestion"}},
				"hooks":       map[string]any{"PreToolUse": []any{userQuestionHook, managedQuestionHook}},
			},
		},
		{
			"question tool block unions with string slice deny",
			claudeQuestionProject(none, map[string]any{"permissions": map[string]any{"deny": []string{"Bash(rm:*)"}}}),
			map[string]any{"permissions": map[string]any{"deny": []any{"Bash(rm:*)", "AskUserQuestion"}}, "hooks": block},
		},
		{"chime", claudeChimeProject(nil), stopHooks(managedStop)},
		{"chime preserves user Stop hooks", claudeChimeProject(stopHooks(userStop)), stopHooks(userStop, managedStop)},
		{
			"chime appends after malformed Stop entries",
			claudeChimeProject(stopHooks("keep scalar entry", malformed)),
			stopHooks("keep scalar entry", malformed, managedStop),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			settings, err := buildClaudeSettings("/repo", tc.project)
			require.NoError(t, err)
			require.Equal(t, tc.want, settings)
		})
	}
}

// Malformed overrides must fail instead of silently dropping a user setting.
func TestBuildClaudeSettingsErrors(t *testing.T) {
	t.Parallel()
	const none = config.ApprovalModeNone
	legacy := stopHooks(hookGroup(chimeHandler(chime.ClaudeHookCommand)))
	for _, tc := range []struct {
		name    string
		project *config.ProjectConfig
		wantErr string
	}{
		{"permissions scalar", claudeQuestionProject(none, map[string]any{"permissions": "not-a-table"}), "permissions"},
		{"hooks scalar", claudeQuestionProject(none, map[string]any{"hooks": "not-a-table"}), "hooks"},
		{"deny scalar", claudeQuestionProject(none, map[string]any{"permissions": map[string]any{"deny": "Bash(rm:*)"}}), "permissions.deny"},
		{"PreToolUse scalar", claudeQuestionProject(none, map[string]any{"hooks": map[string]any{"PreToolUse": "not-a-list"}}), "hooks.PreToolUse"},
		{"chime hooks scalar", claudeChimeProject(map[string]any{"hooks": "not-a-table"}), "notifications.chime"},
		{"chime Stop scalar", claudeChimeProject(map[string]any{"hooks": map[string]any{"Stop": "not-a-list"}}), "notifications.chime"},
		{"chime legacy agent_specific hook", claudeChimeProject(legacy), "agents.claude.agent_specific.hooks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := buildClaudeSettings("/repo", tc.project)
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
	// Injection edits groups in place, so inputs and expectations never share one.
	current := func() map[string]any { return hookGroup(chimeHandler(chime.ClaudeHookCommand)) }
	user := func() map[string]any {
		return hookGroup(map[string]any{"type": "command", "command": "echo user", "timeout": 3})
	}
	for name, tc := range map[string]struct{ existing, want []any }{
		"exact handler":      {[]any{current()}, []any{current()}},
		"legacy and current": {[]any{current(), hookGroup(chimeHandler(chime.LegacyClaudeHookCommand)), user()}, []any{user(), current()}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			settings := stopHooks(tc.existing...)
			require.NoError(t, injectClaudeChimeHook(settings))
			require.Equal(t, stopHooks(tc.want...), settings)
		})
	}
}

func TestWriteClaudeSettings(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, writeClaudeSettingsForWorkspace(RealSystem{}, root, root, claudeProject(config.ApprovalModeAll, config.ClaudeConfig{})))
	require.JSONEq(t, `{"permissions":{"allow":["Bash(git status:*)","mcp__example__*"]}}`,
		readFileForTest(t, filepath.Join(root, ".claude", "settings.json")))
}

// Each case syncs with the option on, applies an optional user edit, then syncs
// with it off. An empty string means the file does not exist.
func TestSyncClaudeSyncedPlugins(t *testing.T) {
	t.Parallel()
	const off = `"syncClaudeAiPlugins":false,"syncClaudeAiSkills":false`
	const owned = off + `,"agentLayerManagedSettings":["syncClaudeAiPlugins","syncClaudeAiSkills"]`
	const user = `"theme":"dark","permissions":{"allow":["Bash(ls:*)"]}`
	for name, tc := range map[string]struct {
		before, disabled, edited, restored string
		agentsOff                          bool
	}{
		"creates and removes file":     {disabled: `{` + owned + `}`},
		"Claude agents disabled":       {disabled: `{` + owned + `}`, agentsOff: true},
		"preserves user keys":          {before: `{` + user + `}`, disabled: `{` + user + `,` + owned + `}`, restored: `{` + user + `}`},
		"user already disabled both":   {before: `{` + off + `}`, disabled: `{` + off + `}`, restored: `{` + off + `}`},
		"user already disabled one":    {before: `{"syncClaudeAiSkills":false}`, disabled: `{` + off + `,"agentLayerManagedSettings":["syncClaudeAiPlugins"]}`, restored: `{"syncClaudeAiSkills":false}`},
		"later user edit is respected": {disabled: `{` + owned + `}`, edited: strings.Replace(`{`+owned+`}`, "false", "true", 1), restored: `{"syncClaudeAiPlugins":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, project := loadSyncFixtureProject(t)
			path := filepath.Join(root, ".claude", "settings.local.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			write := func(content string) {
				if content != "" {
					require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
				}
			}
			requireSynced := func(want string) {
				_, err := RunWithProject(RealSystem{}, root, project)
				require.NoError(t, err)
				if want == "" {
					require.NoFileExists(t, path)
					return
				}
				require.JSONEq(t, want, readTestFile(t, path))
			}

			write(tc.before)
			requireSynced(tc.before) // Unset leaves the file alone.
			project.Config.Agents.Claude.DisableSyncedPlugins = new(true)
			requireSynced(tc.disabled)
			requireSynced(tc.disabled)
			write(tc.edited)
			if tc.agentsOff {
				project.Config.Agents.Claude.Enabled, project.Config.Agents.ClaudeVSCode.Enabled = new(false), new(false)
			} else {
				project.Config.Agents.Claude.DisableSyncedPlugins = new(false)
			}
			requireSynced(tc.restored)
		})
	}
}

// Neither direction may touch settings outside the repository, even when they
// carry the ownership marker.
func TestClaudeSyncedPluginsUnownedDirectory(t *testing.T) {
	t.Parallel()
	root, outside := t.TempDir(), t.TempDir()
	const owned = `{"syncClaudeAiPlugins":false,"agentLayerManagedSettings":["syncClaudeAiPlugins"]}`
	require.NoError(t, os.WriteFile(filepath.Join(outside, "settings.local.json"), []byte(owned), 0o600))
	dir := filepath.Join(root, ".claude")
	require.NoError(t, os.Symlink(outside, dir))
	before := testutil.SnapshotEvidence(t, root, outside)
	require.ErrorContains(t, disableClaudeSyncedPlugins(RealSystem{}, root), dir)
	require.NoError(t, enableClaudeSyncedPlugins(RealSystem{}, root))
	require.Equal(t, before, testutil.SnapshotEvidence(t, root, outside))

	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.WriteFile(dir, nil, 0o600))
	require.ErrorContains(t, disableClaudeSyncedPlugins(RealSystem{}, root), dir)
	require.NoError(t, enableClaudeSyncedPlugins(RealSystem{}, root))
}

func TestSyncClaudeSyncedPluginsMalformedLocalSettings(t *testing.T) {
	t.Parallel()
	const malformed = `{"permissions":`
	root, project := loadSyncFixtureProject(t)
	path := filepath.Join(root, ".claude", "settings.local.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(malformed), 0o600))

	_, err := RunWithProject(RealSystem{}, root, project)
	require.NoError(t, err, "an unset option must not depend on the user's file")
	project.Config.Agents.Claude.DisableSyncedPlugins = new(true)
	_, err = RunWithProject(RealSystem{}, root, project)
	require.ErrorContains(t, err, "settings.local.json")
	require.Equal(t, malformed, readTestFile(t, path))
}

func TestCleanClaudeChimeHookRemovesOnlyManagedHandler(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	settingsPath := seedSettings(t, root, ".claude", `{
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
	require.NoError(t, writeClaudeSettingsForWorkspace(RealSystem{}, root, root, claudeChimeProject(stopHooks(user))))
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
		"current":          escape(chime.ClaudeHookCommand, ">", `\u003e`),
		"unmarked current": escape(unmarked(chime.ClaudeHookCommand), ">", `\u003e`),
		"legacy":           escape(chime.LegacyClaudeHookCommand, ">", `\u003e`),
		"unmarked legacy":  escape(unmarked(chime.LegacyClaudeHookCommand), ">", `\u003e`),
		"unicode prefix":   escape(chime.ClaudeHookCommand, "a", `\u0061`, ">", `\u003E`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			settingsPath := seedSettings(t, root, ".claude", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"`+command+
				`","timeout":5},{"type":"command","command":"echo user","timeout":3}]}]},"theme":"keep"}`)
			require.NoError(t, cleanClaudeChimeHook(RealSystem{}, root))
			require.JSONEq(t, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo user","timeout":3}]}]},"theme":"keep"}`,
				readFileForTest(t, settingsPath))
		})
	}

	// A lone, unmarked legacy handler in Go-encoded JSON leaves no hooks.
	root := t.TempDir()
	legacy := unmarked(chime.LegacyClaudeHookCommand)
	content, err := json.Marshal(stopHooks(hookGroup(chimeHandler(legacy))))
	require.NoError(t, err)
	require.NotContains(t, string(content), legacy)
	path := seedSettings(t, root, ".claude", string(content))
	require.NoError(t, cleanClaudeChimeHook(RealSystem{}, root))
	require.JSONEq(t, `{}`, readFileForTest(t, path))
}

func TestCleanClaudeChimeHookPreservesAugmentedMatchingHandler(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	managed := `{"type":"command","command":"` + chime.LegacyClaudeHookCommand + `","timeout":5}`
	augmented := strings.Replace(managed, "}", `,"description":"user-owned"}`, 1)
	settingsPath := seedSettings(t, root, ".claude", `{"hooks":{"Stop":[{"hooks":[`+augmented+`,`+managed+`]}]}}`)
	require.NoError(t, cleanClaudeChimeHook(RealSystem{}, root))
	require.JSONEq(t, `{"hooks":{"Stop":[{"hooks":[`+augmented+`]}]}}`, readFileForTest(t, settingsPath))
}

const chimeSettings = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + chime.ClaudeHookCommand + `","timeout":5}]}]}}`

func TestCleanClaudeChimeHookLeavesSettingsUntouched(t *testing.T) {
	t.Parallel()
	const note = `"note":"` + chime.ClaudeHookCommand + `"`
	escapedNote := func(oldnew ...string) string { return strings.NewReplacer(oldnew...).Replace(note) }
	for name, tc := range map[string]struct {
		content string
		wantErr string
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
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			settingsPath := seedSettings(t, root, ".claude", tc.content)
			err := cleanClaudeChimeHook(RealSystem{}, root)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.Equal(t, tc.content, readFileForTest(t, settingsPath))
		})
	}

	root := t.TempDir()
	path := seedSettings(t, root, ".claude", chimeSettings)
	err := cleanClaudeChimeHook(failWriteSystem{suffix: ".claude/settings.json"}, root)
	require.ErrorContains(t, err, "injected write failure")
	require.Equal(t, chimeSettings, readFileForTest(t, path))
}

// Symlinked settings are left alone, and fail only when they hold the chime.
func TestCleanClaudeChimeHookSymlinkedSettings(t *testing.T) {
	t.Parallel()
	const userSettings = `{"model":"opus","hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`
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
	earlier := map[string]any{hooksKey: []any{chimeHandler(chime.ClaudeHookCommand), userHandler}}
	malformed := map[string]any{hooksKey: "bad"}
	laterHandlers := []any{chimeHandler(chime.ClaudeHookCommand)}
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
	const managed = chime.ClaudeHookCommand
	for name, tc := range map[string]struct {
		handler any
		want    bool
	}{
		"non-map":         {handler: "not a hook"},
		"extra key":       {handler: map[string]any{"type": "command", "command": managed, "timeout": chime.HookTimeoutSeconds, "description": "user-owned"}},
		"missing command": {handler: map[string]any{"type": "command", "timeout": chime.HookTimeoutSeconds, "note": "not generated"}},
		"wrong type":      {handler: map[string]any{"type": "prompt", "command": managed, "timeout": chime.HookTimeoutSeconds}},
		"wrong command":   {handler: map[string]any{"type": "command", "command": "echo user", "timeout": chime.HookTimeoutSeconds}},
		"string timeout":  {handler: map[string]any{"type": "command", "command": managed, "timeout": "5"}},
		"int timeout":     {handler: map[string]any{"type": "command", "command": managed, "timeout": 5}, want: true},
		"int64 timeout":   {handler: map[string]any{"type": "command", "command": managed, "timeout": int64(5)}, want: true},
		"float64 timeout": {handler: map[string]any{"type": "command", "command": managed, "timeout": float64(5)}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, chime.MatchesAny(tc.handler, map[string]struct{}{managed: {}}))
		})
	}
}

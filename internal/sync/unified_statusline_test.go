package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestSyncClaudeStatuslineNativeCommand(t *testing.T) {
	root, project := loadSyncFixtureProject(t)
	cfg := &project.Config
	cfg.Statusline.Enabled = testutil.BoolPtr(true)
	cfg.Agents.Claude.Statusline = nil
	cfg.Agents.Antigravity.Enabled = testutil.BoolPtr(false)
	cfg.Agents.Grok.Enabled = testutil.BoolPtr(false)
	statusline := map[string]any{"command": "bash /custom/statusline.sh", "padding": 2}
	cfg.Agents.Claude.AgentSpecific = map[string]any{"statusLine": statusline}
	source := claudeStatuslineSourcePath(root)
	require.NoError(t, os.Remove(source))
	require.NoFileExists(t, legacyClaudeStatuslineSourcePath(root))

	syncClaude := func() map[string]any {
		t.Helper()
		_, err := RunWithProject(RealSystem{}, root, project)
		require.NoError(t, err)
		data := readFileForTest(t, filepath.Join(root, ".claude", "settings.json"))
		var settings map[string]any
		require.NoError(t, json.Unmarshal([]byte(data), &settings))
		block, ok := settings["statusLine"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "command", block["type"])
		assert.Equal(t, float64(2), block["padding"])
		return block
	}

	assert.Equal(t, statusline["command"], syncClaude()["command"])
	assert.NoFileExists(t, claudeStatuslinePath(root))
	assert.NoFileExists(t, source)

	statusline["command"] = "cd /opt/statuslines && bash .claude/claude-statusline.sh"
	assert.Equal(t, statusline["command"], syncClaude()["command"])
	assert.NoFileExists(t, claudeStatuslinePath(root))

	delete(statusline, "command")
	const script = "#!/bin/sh\nprintf 'managed statusline\\n'\n"
	require.NoError(t, os.WriteFile(source, []byte(script), 0o600))
	assert.Contains(t, syncClaude()["command"], claudeStatuslinePath(root))
	assert.Equal(t, script, readFileForTest(t, claudeStatuslinePath(root)))

	statusline["command"] = "bash /custom/statusline.sh"
	require.NoError(t, os.Remove(source))
	assert.Equal(t, statusline["command"], syncClaude()["command"])
	assert.Equal(t, script, readFileForTest(t, claudeStatuslinePath(root)))

	cfg.Agents.Antigravity.Enabled = testutil.BoolPtr(true)
	_, err := RunWithProject(RealSystem{}, root, project)
	require.ErrorContains(t, err, "Antigravity statusline")
	require.ErrorContains(t, err, "al wizard")

	legacy := legacyClaudeStatuslineSourcePath(root)
	require.NoError(t, os.WriteFile(legacy, []byte(script), 0o600))
	cfg.Agents.Grok.Enabled = testutil.BoolPtr(true)
	assert.Equal(t, statusline["command"], syncClaude()["command"])
	agy, err := readAntigravitySettings(RealSystem{}, antigravitySettingsPath(root))
	require.NoError(t, err)
	agyStatusline, ok := agy["statusLine"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, agyStatusline["command"], source)
	assert.Contains(t, readFileForTest(t, filepath.Join(root, ".grok-config", "config.toml")), source)
	assert.Equal(t, script, readFileForTest(t, source))
	assert.Equal(t, script, readFileForTest(t, legacy))
}

func TestSyncClaudeStatuslineOverrideUsesProjectedScript(t *testing.T) {
	root, project := loadSyncFixtureProject(t)
	project.Config.Agents.Antigravity.Enabled = testutil.BoolPtr(false)
	project.Config.Agents.Grok.Enabled = testutil.BoolPtr(false)
	statusline := map[string]any{"command": "bash \"$CLAUDE_PROJECT_DIR\"/.claude/claude-statusline.sh|cat"}
	project.Config.Agents.Claude.AgentSpecific = map[string]any{"statusLine": statusline}

	const updated = "#!/bin/sh\nprintf 'updated\\n'\n"
	for _, script := range []string{"#!/bin/sh\nprintf 'first\\n'\n", updated} {
		require.NoError(t, os.WriteFile(claudeStatuslineSourcePath(root), []byte(script), 0o600))
		_, err := RunWithProject(RealSystem{}, root, project)
		require.NoError(t, err)
		assert.Equal(t, script, readFileForTest(t, claudeStatuslinePath(root)))
		data := readFileForTest(t, filepath.Join(root, ".claude", "settings.json"))
		var settings struct {
			StatusLine struct {
				Command string `json:"command"`
			} `json:"statusLine"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &settings))
		assert.Equal(t, statusline["command"], settings.StatusLine.Command)
	}

	linked := filepath.Join(t.TempDir(), "linked workspace")
	statusline["command"] = "bash " + shellSingleQuote(claudeStatuslinePath(linked))
	require.NoError(t, writeClaudeStatuslineForWorkspace(RealSystem{}, root, linked, project))
	assert.Equal(t, updated, readFileForTest(t, claudeStatuslinePath(linked)))

	require.NoError(t, os.Remove(claudeStatuslineSourcePath(root)))
	require.NoError(t, writeClaudeStatuslineForWorkspace(RealSystem{}, root, linked, project))
	assert.Equal(t, updated, readFileForTest(t, claudeStatuslinePath(linked)))

	const legacy = "#!/bin/sh\nprintf 'legacy\\n'\n"
	require.NoError(t, os.WriteFile(legacyClaudeStatuslineSourcePath(root), []byte(legacy), 0o600))
	require.NoError(t, writeClaudeStatuslineForWorkspace(RealSystem{}, root, linked, project))
	assert.Equal(t, legacy, readFileForTest(t, claudeStatuslinePath(linked)))
	assert.NoFileExists(t, claudeStatuslineSourcePath(root))
}

func TestUnifiedStatuslineSync(t *testing.T) {
	root, project := loadSyncFixtureProject(t)
	cfg := &project.Config
	cfg.Statusline.Enabled = testutil.BoolPtr(true)
	cfg.Agents.Claude.Statusline = testutil.BoolPtr(false)
	cfg.Agents.Codex.Statusline = nil
	cfg.Agents.Antigravity.Enabled = testutil.BoolPtr(true)
	cfg.Agents.Grok.Enabled = testutil.BoolPtr(true)

	src := filepath.Join(root, ".agent-layer", "claude-statusline.sh")
	authored := []byte("#!/usr/bin/env bash\nprintf 'authored statusline\\n'\n")
	require.NoError(t, os.WriteFile(src, authored, 0o600))
	grokHome := filepath.Join(root, ".grok-config", "config.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(grokHome), 0o700))
	const nativeGrok = "# keep the native comment\nui = { screen_mode = 'minimal' }\n[compat.claude]\nagents = false\n"
	require.NoError(t, os.WriteFile(grokHome, []byte(nativeGrok), 0o600))

	sync := func() {
		t.Helper()
		_, err := RunWithProject(RealSystem{}, root, project)
		require.NoError(t, err)
	}
	readAsMap := func(path string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(path) // #nosec G304 -- path is inside a disposable test repository.
		require.NoError(t, err)
		var result map[string]any
		require.NoError(t, toml.Unmarshal(data, &result))
		return result
	}
	readAgy := func() map[string]any {
		t.Helper()
		settings, err := readAntigravitySettings(RealSystem{}, antigravitySettingsPath(root))
		require.NoError(t, err)
		return settings
	}

	sync()
	assert.NoFileExists(t, filepath.Join(root, ".claude", "claude-statusline.sh"))
	agy := readAgy()
	agyStatusline, ok := agy["statusLine"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, agyStatusline["command"], src)
	grok := readAsMap(grokHome)
	grokUI := grok["ui"].(map[string]any)
	assert.Equal(t, "minimal", grokUI["screen_mode"])
	assert.Equal(t, agyStatusline, grokUI["status_line"])
	assert.NotContains(t, readAsMap(filepath.Join(root, ".grok", "config.toml")), "ui")

	codex := readAsMap(filepath.Join(root, ".codex", "config.toml"))
	assert.NotEmpty(t, codex["tui"].(map[string]any)["status_line"])

	cfg.Agents.Antigravity.Statusline = testutil.BoolPtr(false)
	sync()
	assert.NotContains(t, readAgy(), "statusLine")

	// A user's native Antigravity command survives subsequent sync and disable.
	cfg.Agents.Antigravity.Statusline = nil
	customLine := map[string]any{
		"type":    "command",
		"command": "bash '/somewhere/.agent-layer/statusline.sh' --custom # Agent Layer statusline",
	}
	agy["statusLine"] = customLine
	require.NoError(t, writeAntigravitySettingsFile(RealSystem{}, antigravitySettingsPath(root), agy))
	sync()
	assert.Equal(t, customLine, readAgy()["statusLine"])

	cfg.Statusline.Enabled = testutil.BoolPtr(false)
	cfg.Agents.Claude.Statusline = testutil.BoolPtr(true)
	sync()
	assert.Equal(t, customLine, readAgy()["statusLine"])
	assert.NotContains(t, readAsMap(grokHome)["ui"], "status_line")
	assert.Empty(t, readAsMap(filepath.Join(root, ".codex", "config.toml"))["tui"].(map[string]any)["status_line"])

	data, err := os.ReadFile(src) // #nosec G304 -- path is inside a disposable test repository.
	require.NoError(t, err)
	assert.Equal(t, authored, data)
	projected, err := os.ReadFile(filepath.Join(root, ".claude", "claude-statusline.sh")) // #nosec G304 -- test fixture path.
	require.NoError(t, err)
	assert.Equal(t, authored, projected)
}

func TestGrokStatuslinePreservesNativeOverride(t *testing.T) {
	root, project := loadSyncFixtureProject(t)
	project.Config.Agents.Grok.Enabled = testutil.BoolPtr(true)
	project.Config.Agents.Grok.Statusline = testutil.BoolPtr(true)
	dir := filepath.Join(root, ".grok-config")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "config.toml")
	const native = "[compat.claude]\nagents = false\n\n[ui.status_line]\ntype = 'builtin'\nitems = ['cwd']\n"
	require.NoError(t, os.WriteFile(path, []byte(native), 0o600))
	for _, enabled := range []bool{true, false} {
		project.Config.Agents.Grok.Enabled = testutil.BoolPtr(enabled)
		_, err := RunWithProject(RealSystem{}, root, project)
		require.NoError(t, err)
		data, err := os.ReadFile(path) // #nosec G304 -- path is inside a disposable test repository.
		require.NoError(t, err)
		assert.Equal(t, native, string(data))
	}
}

func TestSharedStatuslinesAfterCheckoutMove(t *testing.T) {
	const command = `bash '/old checkout/.agent-layer/statusline.sh' # Agent Layer statusline`
	for _, form := range []struct{ name, userConfig string }{
		{"table", fmt.Sprintf("[ui]\nscreen_mode = \"minimal\"\n[ui.status_line]\ntype = \"command\"\ncommand = %q\n", command)},
		{"section dotted", fmt.Sprintf("[ui]\nscreen_mode = \"minimal\"\nstatus_line.type = \"command\"\nstatus_line.command = %q\n", command)},
		{"root dotted", fmt.Sprintf("ui.screen_mode = \"minimal\"\nui.status_line.type = \"command\"\nui.status_line.command = %q\n", command)},
	} {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/enabled=%t", form.name, enabled), func(t *testing.T) {
				root, project := loadSyncFixtureProject(t)
				project.Config.Statusline.Enabled = testutil.BoolPtr(enabled)
				project.Config.Agents.Antigravity.Enabled = testutil.BoolPtr(true)
				project.Config.Agents.Grok.Enabled = testutil.BoolPtr(true)

				// The persisted paths point to an old checkout that no longer exists.
				sys := RealSystem{}
				agyPath := antigravitySettingsPath(root)
				const oldAgyCommand = `bash '/old/check'\''out/.agent-layer/claude-statusline.sh' # Agent Layer statusline`
				require.NoError(t, writeAntigravitySettingsFile(sys, agyPath, map[string]any{
					"statusLine": map[string]any{"type": "command", "command": oldAgyCommand},
					"theme":      "native",
				}))
				grokPath := filepath.Join(root, ".grok-config", "config.toml")
				require.NoError(t, os.MkdirAll(filepath.Dir(grokPath), 0o700))
				require.NoError(t, os.WriteFile(grokPath, []byte(form.userConfig), 0o600))
				_, err := RunWithProject(sys, root, project)
				require.NoError(t, err)

				agy, err := readAntigravitySettings(sys, agyPath)
				require.NoError(t, err)
				var grok struct {
					UI struct {
						ScreenMode string         `toml:"screen_mode"`
						StatusLine map[string]any `toml:"status_line"`
					} `toml:"ui"`
				}
				data, err := os.ReadFile(grokPath) // #nosec G304 -- disposable test repository.
				require.NoError(t, err)
				require.NoError(t, toml.Unmarshal(data, &grok))
				assert.Equal(t, "native", agy["theme"])
				assert.Equal(t, "minimal", grok.UI.ScreenMode)
				if enabled {
					want := "bash '" + filepath.Join(root, ".agent-layer", "claude-statusline.sh") + "' # Agent Layer statusline"
					require.IsType(t, map[string]any{}, agy["statusLine"])
					assert.Equal(t, want, agy["statusLine"].(map[string]any)["command"])
					assert.Equal(t, want, grok.UI.StatusLine["command"])
				} else {
					assert.NotContains(t, agy, "statusLine")
					assert.Nil(t, grok.UI.StatusLine)
				}
			})
		}
	}
}

func TestSyncMigratesSharedStatuslineBeforeWiringWithRelativeRoot(t *testing.T) {
	root, project := loadSyncFixtureProject(t)
	project.Config.Statusline.Enabled = testutil.BoolPtr(true)

	src := claudeStatuslineSourcePath(root)
	require.NoError(t, os.Remove(src))
	const authored = "#!/bin/sh\nprintf 'legacy authored statusline\\n'\n"
	require.NoError(t, os.WriteFile(legacyClaudeStatuslineSourcePath(root), []byte(authored), 0o600))

	cwd, err := os.Getwd()
	require.NoError(t, err)
	relative, err := filepath.Rel(cwd, root)
	require.NoError(t, err)
	project.WorkspaceRoot = relative
	_, err = RunWithProject(RealSystem{}, relative, project)
	require.NoError(t, err)

	agy, err := readAntigravitySettings(RealSystem{}, antigravitySettingsPath(root))
	require.NoError(t, err)
	grokPath := filepath.Join(root, ".grok-config", "config.toml")
	grok, err := os.ReadFile(grokPath) // #nosec G304 -- disposable fixture repository.
	require.NoError(t, err)
	assert.Contains(t, agy["statusLine"].(map[string]any)["command"], src)
	assert.Contains(t, string(grok), src)
	claude, err := os.ReadFile(filepath.Join(root, ".claude", "settings.json")) // #nosec G304 -- disposable fixture repository.
	require.NoError(t, err)
	assert.Contains(t, string(claude), claudeStatuslinePath(root))
	for _, path := range []string{src, claudeStatuslinePath(root)} {
		copied, err := os.ReadFile(path) // #nosec G304 -- disposable fixture repository.
		require.NoError(t, err)
		assert.Equal(t, authored, string(copied))
	}

	project.Config.Statusline.Enabled = testutil.BoolPtr(false)
	_, err = RunWithProject(RealSystem{}, relative, project)
	require.NoError(t, err)
	agy, err = readAntigravitySettings(RealSystem{}, antigravitySettingsPath(root))
	require.NoError(t, err)
	assert.NotContains(t, agy, "statusLine")
	grok, err = os.ReadFile(grokPath) // #nosec G304 -- disposable fixture repository.
	require.NoError(t, err)
	assert.NotContains(t, string(grok), "status_line")
}

type rejectSymlinkedAgyLookup struct {
	RealSystem
	symlink string
}

func (sys rejectSymlinkedAgyLookup) Lstat(path string) (os.FileInfo, error) {
	if strings.HasPrefix(filepath.Clean(path), sys.symlink+string(os.PathSeparator)) {
		return nil, fmt.Errorf("followed disabled Antigravity symlink while inspecting %s", path)
	}
	return sys.RealSystem.Lstat(path)
}

func TestSyncDisabledAntigravityLeavesSymlinkedHomeAlone(t *testing.T) {
	for _, providerDir := range []string{".agy", filepath.Join(".agy", "antigravity-cli")} {
		t.Run(providerDir, func(t *testing.T) {
			root, project := loadSyncFixtureProject(t)
			project.Config.Agents.Antigravity.Enabled = testutil.BoolPtr(false)
			link := filepath.Join(root, providerDir)
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o700))
			outside := t.TempDir()
			require.NoError(t, os.Symlink(outside, link))
			settingsDir := outside
			if providerDir == ".agy" {
				settingsDir = filepath.Join(outside, "antigravity-cli")
				require.NoError(t, os.Mkdir(settingsDir, 0o700))
			}
			settingsPath := filepath.Join(settingsDir, "settings.json")
			const settings = `{"statusLine":{"type":"command","command":"bash '/previous/.agent-layer/statusline.sh' # Agent Layer statusline"}}`
			require.NoError(t, os.WriteFile(settingsPath, []byte(settings), 0o600))
			configPath := filepath.Join(settingsDir, "mcp_config.json")
			require.NoError(t, os.WriteFile(configPath, []byte("{}"), 0o600))

			_, err := RunWithProject(rejectSymlinkedAgyLookup{symlink: link}, root, project)
			require.NoError(t, err)
			target, err := os.Readlink(link)
			require.NoError(t, err)
			assert.Equal(t, outside, target)
			data, err := os.ReadFile(settingsPath) // #nosec G304 -- disposable fixture repository.
			require.NoError(t, err)
			assert.Equal(t, settings, string(data))
			assert.FileExists(t, configPath)
		})
	}
}

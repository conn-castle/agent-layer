package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// statuslineSyncHarness syncs a fixture project with Antigravity and Grok
// enabled and reads back the native files that carry their status lines.
type statuslineSyncHarness struct {
	t                 *testing.T
	root              string
	agyPath, grokPath string
	project           *config.ProjectConfig
}

func newStatuslineSyncHarness(t *testing.T, defaultOn bool) (*statuslineSyncHarness, *config.Config) {
	t.Helper()
	root, project := loadSyncFixtureProject(t)
	cfg := &project.Config
	cfg.Statusline.Enabled = testutil.BoolPtr(defaultOn)
	cfg.Agents.Claude.Statusline = nil
	cfg.Agents.Codex.Statusline = nil
	cfg.Agents.Antigravity.Enabled = testutil.BoolPtr(true)
	cfg.Agents.Grok.Enabled = testutil.BoolPtr(true)
	cfg.Agents.Grok.LocalConfigDir = testutil.BoolPtr(true)
	h := &statuslineSyncHarness{
		t:        t,
		root:     root,
		agyPath:  filepath.Join(root, ".agy", "antigravity-cli", "settings.json"),
		grokPath: filepath.Join(root, ".grok-config", "config.toml"),
		project:  project,
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(h.agyPath), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Dir(h.grokPath), 0o700))
	return h, cfg
}

func (h *statuslineSyncHarness) sync() error {
	_, err := RunWithProject(realSystem{}, h.root, h.project)
	return err
}

func (h *statuslineSyncHarness) agy() map[string]any {
	h.t.Helper()
	var settings map[string]any
	require.NoError(h.t, json.Unmarshal([]byte(readFileForTest(h.t, h.agyPath)), &settings))
	return settings
}

func (h *statuslineSyncHarness) grokUI() map[string]any {
	h.t.Helper()
	var settings map[string]any
	require.NoError(h.t, toml.Unmarshal([]byte(readFileForTest(h.t, h.grokPath)), &settings))
	ui, _ := settings["ui"].(map[string]any)
	return ui
}

func TestSyncStatuslineDefaultAndAgentOverrides(t *testing.T) {
	h, cfg := newStatuslineSyncHarness(t, true)
	cfg.Agents.Claude.Statusline = testutil.BoolPtr(false)
	source := filepath.Join(h.root, ".agent-layer", "claude-statusline.sh")
	want := map[string]any{"type": "command", "command": "bash '" + source + "'"}
	require.NoError(t, os.WriteFile(h.agyPath, []byte(`{"theme":"native"}`), 0o600))
	require.NoError(t, os.WriteFile(h.grokPath, []byte("# mine\nui = { screen_mode = 'minimal' }\n"), 0o600))

	require.NoError(t, h.sync())
	assert.Equal(t, want, h.agy()["statusLine"])
	assert.Equal(t, "native", h.agy()["theme"])
	assert.Equal(t, want, h.grokUI()["status_line"])
	assert.Equal(t, "minimal", h.grokUI()["screen_mode"])
	assert.Contains(t, readFileForTest(t, h.grokPath), "# mine\n")
	assert.Contains(t, readFileForTest(t, filepath.Join(h.root, ".codex", "config.toml")), "status_line")
	assert.NotContains(t, readFileForTest(t, filepath.Join(h.root, ".claude", "settings.json")), "statusLine")

	// A second sync leaves the user's Grok config byte-identical.
	grok := readFileForTest(t, h.grokPath)
	require.NoError(t, h.sync())
	assert.Equal(t, grok, readFileForTest(t, h.grokPath))

	// Agent values win in both directions; turning one off removes only our entry.
	cfg.Statusline.Enabled = testutil.BoolPtr(false)
	cfg.Agents.Claude.Statusline = testutil.BoolPtr(true)
	cfg.Agents.Grok.Statusline = testutil.BoolPtr(true)
	require.NoError(t, h.sync())
	assert.NotContains(t, h.agy(), "statusLine")
	assert.Equal(t, "native", h.agy()["theme"])
	assert.Equal(t, want, h.grokUI()["status_line"])
	assert.NotContains(t, readFileForTest(t, filepath.Join(h.root, ".codex", "config.toml")), "status_line")
	assert.Contains(t, readFileForTest(t, filepath.Join(h.root, ".claude", "settings.json")), "statusLine")

	cfg.Agents.Grok.Statusline = nil
	require.NoError(t, h.sync())
	assert.NotContains(t, h.grokUI(), "status_line")
	assert.Equal(t, "minimal", h.grokUI()["screen_mode"])
}

func TestSyncStatuslinePreservesNativeStatusLines(t *testing.T) {
	// Added settings make even an entry that runs the shared script the user's.
	const agy = `{"statusLine":{"type":"command","command":"bash '/repo/.agent-layer/claude-statusline.sh'","padding":1}}`
	const grok = "[compat.claude]\nagents = false\n\n[ui.status_line]\ntype = 'builtin'\nitems = ['cwd']\n"
	for _, defaultOn := range []bool{true, false} {
		h, _ := newStatuslineSyncHarness(t, defaultOn)
		require.NoError(t, os.WriteFile(h.agyPath, []byte(agy), 0o600))
		require.NoError(t, os.WriteFile(h.grokPath, []byte(grok), 0o600))
		require.NoError(t, h.sync())
		assert.Equal(t, float64(1), h.agy()["statusLine"].(map[string]any)["padding"])
		assert.Contains(t, h.agy()["statusLine"].(map[string]any)["command"], "/repo/.agent-layer/")
		assert.Equal(t, grok, readFileForTest(t, h.grokPath))
	}
}

func TestStatuslineRelativeRoot(t *testing.T) {
	h, cfg := newStatuslineSyncHarness(t, true)
	t.Chdir(h.root)
	require.NoError(t, os.WriteFile(h.grokPath, nil, 0o600))
	for _, enabled := range []bool{true, false} {
		cfg.Statusline.Enabled = testutil.BoolPtr(enabled)
		require.NoError(t, writeAntigravitySettings(realSystem{}, ".", h.project))
		require.NoError(t, writeGrokStatusline(realSystem{}, ".", enabled))
		var want any
		if enabled {
			want = map[string]any{"type": "command", "command": "bash '" + filepath.Join(h.root, ".agent-layer", "claude-statusline.sh") + "'"}
		}
		assert.Equal(t, want, h.agy()["statusLine"])
		assert.Equal(t, want, h.grokUI()["status_line"])
	}
}

func TestSyncStatuslineCommandOwnership(t *testing.T) {
	for _, tc := range []struct {
		command string
		managed bool
	}{
		{"bash '/my/wrapper' '/repo/.agent-layer/claude-statusline.sh'", false},
		{"bash '/repo/custom.agent-layer/claude-statusline.sh'", false},
		{"bash 'relative/.agent-layer/claude-statusline.sh'", false},
		{"bash '/old checkout/.agent-layer/claude-statusline.sh'", true},
		{"bash '/Sam'\\''s checkout/.agent-layer/claude-statusline.sh'", true},
	} {
		for _, enabled := range []bool{true, false} {
			h, _ := newStatuslineSyncHarness(t, enabled)
			agy := fmt.Sprintf(`{"statusLine":{"type":"command","command":%q}}`, tc.command)
			grok := fmt.Sprintf("[ui.status_line]\ntype = 'command'\ncommand = %q\n", tc.command)
			require.NoError(t, os.WriteFile(h.agyPath, []byte(agy), 0o600))
			require.NoError(t, os.WriteFile(h.grokPath, []byte(grok), 0o600))
			require.NoError(t, h.sync())
			if tc.managed && !enabled {
				assert.NotContains(t, h.agy(), "statusLine", tc.command)
				assert.NotContains(t, h.grokUI(), "status_line", tc.command)
				continue
			}
			command := tc.command
			if tc.managed {
				command = "bash '" + filepath.Join(h.root, ".agent-layer", "claude-statusline.sh") + "'"
			}
			want := map[string]any{"type": "command", "command": command}
			assert.Equal(t, want, h.agy()["statusLine"], "%s enabled=%t", tc.command, enabled)
			assert.Equal(t, want, h.grokUI()["status_line"], "%s enabled=%t", tc.command, enabled)
		}
	}
}

func TestSyncStatuslineMissingSharedScriptFails(t *testing.T) {
	h, cfg := newStatuslineSyncHarness(t, true)
	cfg.Agents.Claude.Enabled = testutil.BoolPtr(false)
	cfg.Agents.ClaudeVSCode.Enabled = testutil.BoolPtr(false)
	require.NoError(t, os.Remove(filepath.Join(h.root, ".agent-layer", "claude-statusline.sh")))
	err := h.sync()
	require.ErrorContains(t, err, "claude-statusline.sh is missing")
	require.ErrorContains(t, err, "al wizard")
}

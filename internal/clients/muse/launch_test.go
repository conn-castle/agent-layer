package muse

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestBaseArgsOnlyYoloDisablesSafety(t *testing.T) {
	for _, mode := range []string{config.ApprovalModeAll, config.ApprovalModeCommands, config.ApprovalModeMCP, config.ApprovalModeNone} {
		args := BaseArgs(t.TempDir(), config.Config{Approvals: config.ApprovalsConfig{Mode: mode}})
		if slices.Contains(args, "--yolo") || slices.Contains(args, "--disable-approval") {
			t.Fatalf("mode %s broadened safety: %v", mode, args)
		}
		if !slices.Contains(args, "untrusted") || !slices.Contains(args, "off") || !slices.Contains(args, "--approval-mode") || !slices.Contains(args, "--approval-judge") || !slices.Contains(args, "--trust-workspace") {
			t.Fatalf("mode %s missing policy/trust args: %v", mode, args)
		}
	}
	args := BaseArgs(t.TempDir(), config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO}})
	if !slices.Contains(args, "--yolo") {
		t.Fatalf("yolo args = %v", args)
	}
}

func TestLaunchPreservesNativeEnvironment(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "muse")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- executable stub in a test-owned directory.
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	old := execFunc
	t.Cleanup(func() { execFunc = old })
	for _, env := range [][]string{{"HOME=/native/home"}, {"HOME=/native/home", "XDG_CONFIG_HOME=/native/config", "XDG_DATA_HOME=/native/data"}} {
		called := false
		execFunc = func(_ string, _ []string, got []string) error {
			called = true
			if !slices.Equal(got, env) {
				t.Fatalf("environment changed: %v", got)
			}
			return nil
		}
		if err := Launch(&config.ProjectConfig{Root: root}, nil, env, nil); err != nil {
			t.Fatal(err)
		}
		if !called {
			t.Fatal("Muse not launched")
		}
	}
	for _, name := range []string{".muse-config", ".muse-data"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected isolated root %s: %v", name, err)
		}
	}
}

func TestConfigureEnvironmentSelectsSessionsDir(t *testing.T) {
	root, wt, foreign := t.TempDir(), t.TempDir(), t.TempDir()
	rootAlias := filepath.Join(t.TempDir(), "root-alias")
	require.NoError(t, os.Symlink(root, rootAlias))
	local, wtLocal := filepath.Join(root, ".muse-data", "muse", "sessions"), filepath.Join(wt, ".muse-data", "muse", "sessions")
	aliasLocal := filepath.Join(rootAlias, ".muse-data", "muse", "sessions")
	on, off := true, false
	for _, tc := range []struct {
		setting          *bool
		set              bool
		inherit, wantDir string
		wantSet          bool
		wantWarn         string
	}{
		{nil, false, "", "", false, ""},
		{&off, true, "", "", true, ""},
		{nil, true, local, "", false, ""},
		{nil, true, wtLocal, "", false, ""},
		{&off, true, aliasLocal, "", false, ""},
		{&off, true, foreign, foreign, true, ""},
		{&on, true, foreign, foreign, true, "MUSE_SESSIONS_DIR is set to"},
		{&on, true, wtLocal, local, true, "redirecting worktree"},
		{&on, true, aliasLocal, local, true, ""},
		{&on, false, "", local, true, ""},
		{&on, true, "", local, true, ""},
	} {
		project := &config.ProjectConfig{Root: root, WorkspaceRoot: wt, Config: config.Config{Agents: config.AgentsConfig{Muse: config.MuseConfig{LocalConfigDir: tc.setting}}}}
		env := []string{"HOME=/native/home", "XDG_CONFIG_HOME=/native/config", "XDG_DATA_HOME=/native/data"}
		if tc.set {
			env = append(env, "MUSE_SESSIONS_DIR="+tc.inherit)
		}
		var warn bytes.Buffer
		got, err := ConfigureEnvironment(project, env, &warn)
		require.NoError(t, err)
		want := []string{"HOME=/native/home", "XDG_CONFIG_HOME=/native/config", "XDG_DATA_HOME=/native/data"}
		if tc.wantSet {
			want = append(want, "MUSE_SESSIONS_DIR="+tc.wantDir)
		}
		require.ElementsMatch(t, want, got)
		if tc.wantWarn == "" {
			require.Empty(t, warn.String())
		} else {
			require.Contains(t, warn.String(), tc.wantWarn)
		}
	}
	info, err := os.Stat(filepath.Join(root, ".muse-data"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	require.NoDirExists(t, filepath.Join(root, ".muse-config"))

	// A direct symlink to the managed sessions leaf must still export the
	// canonical managed path (so the adjacent index stays under .muse-data)
	// when enabled, and be cleared as stale when disabled.
	require.NoError(t, os.MkdirAll(local, 0o700))
	leafAlias := filepath.Join(t.TempDir(), "sessions")
	require.NoError(t, os.Symlink(local, leafAlias))
	var leafWarn bytes.Buffer
	gotLeafOn, err := ConfigureEnvironment(&config.ProjectConfig{Root: root, WorkspaceRoot: wt, Config: config.Config{Agents: config.AgentsConfig{Muse: config.MuseConfig{LocalConfigDir: &on}}}}, []string{"MUSE_SESSIONS_DIR=" + leafAlias}, &leafWarn)
	require.NoError(t, err)
	require.Equal(t, []string{"MUSE_SESSIONS_DIR=" + local}, gotLeafOn)
	require.Empty(t, leafWarn.String())
	gotLeafOff, err := ConfigureEnvironment(&config.ProjectConfig{Root: root, WorkspaceRoot: wt, Config: config.Config{Agents: config.AgentsConfig{Muse: config.MuseConfig{LocalConfigDir: &off}}}}, []string{"MUSE_SESSIONS_DIR=" + leafAlias}, &leafWarn)
	require.NoError(t, err)
	require.Empty(t, gotLeafOff)
	require.Empty(t, leafWarn.String())

	// Foreign override with local_config_dir enabled does not create .muse-data.
	freshRoot := t.TempDir()
	var foreignWarn bytes.Buffer
	_, err = ConfigureEnvironment(&config.ProjectConfig{Root: freshRoot, Config: config.Config{Agents: config.AgentsConfig{Muse: config.MuseConfig{LocalConfigDir: &on}}}}, []string{"MUSE_SESSIONS_DIR=" + foreign}, &foreignWarn)
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(freshRoot, ".muse-data"))

	// Multi-segment shorthand and explicit relative override from subfolder and linked worktree.
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o700))
	t.Chdir(sub)
	realRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	for _, tc := range []struct {
		setting          *bool
		inherit, wantDir string
		wantWarn         string
	}{
		{&on, ".muse-data/muse/sessions", local, ""},
		{nil, ".muse-data/muse/sessions", "", ""},
		{&on, "../other-sessions", filepath.Join(realRoot, "other-sessions"), "MUSE_SESSIONS_DIR is set to"},
	} {
		var warn bytes.Buffer
		got, err := ConfigureEnvironment(&config.ProjectConfig{Root: root, WorkspaceRoot: root, Config: config.Config{Agents: config.AgentsConfig{Muse: config.MuseConfig{LocalConfigDir: tc.setting}}}}, []string{"MUSE_SESSIONS_DIR=" + tc.inherit}, &warn)
		require.NoError(t, err)
		var want []string
		if tc.wantDir != "" {
			want = []string{"MUSE_SESSIONS_DIR=" + tc.wantDir}
		}
		require.ElementsMatch(t, want, got)
		require.Contains(t, warn.String(), tc.wantWarn)
	}
	t.Chdir(wt)
	var warn bytes.Buffer
	got, err := ConfigureEnvironment(&config.ProjectConfig{Root: root, WorkspaceRoot: wt, Config: config.Config{Agents: config.AgentsConfig{Muse: config.MuseConfig{LocalConfigDir: &on}}}}, []string{"MUSE_SESSIONS_DIR=.muse-data/muse/sessions"}, &warn)
	require.NoError(t, err)
	require.Equal(t, []string{"MUSE_SESSIONS_DIR=" + local}, got)
	require.Empty(t, warn.String())
}

func TestLaunchExplicitOptionsReplaceDefaults(t *testing.T) {
	root := t.TempDir()
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "muse")
	t.Setenv("PATH", binDir)
	call := testutil.CaptureExec(t, &execFunc, nil)
	cfg := &config.ProjectConfig{Root: root, Config: config.Config{
		Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
		Agents:    config.AgentsConfig{Muse: config.MuseConfig{Model: "default-model", ReasoningEffort: "high"}},
	}}
	if err := Launch(cfg, nil, nil, []string{"--workspace", "custom", "--trust-workspace", "--model", "chosen", "--reasoning-effort", "low", "--yolo"}); err != nil {
		t.Fatal(err)
	}
	call.AssertCalled(t, filepath.Join(binDir, "muse"), []string{"muse", "--workspace", "custom", "--trust-workspace", "--model", "chosen", "--reasoning-effort", "low", "--yolo"})
}

func TestLaunchRecordsMuseSourceIdentityWithoutFlags(t *testing.T) {
	oldExec := execFunc
	t.Cleanup(func() { execFunc = oldExec })
	execFunc = func(_ string, _ []string, _ []string) error { return nil }

	root := t.TempDir()
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "muse")
	t.Setenv("PATH", binDir)
	runInfo, err := run.Create(root)
	if err != nil {
		t.Fatal(err)
	}
	project := &config.ProjectConfig{Root: root, Config: config.Config{Agents: config.AgentsConfig{Muse: config.MuseConfig{Model: "repository-model"}}}}
	if err = Launch(project, runInfo, []string{"HERDR_ENV=1", "HERDR_SOCKET_PATH=/herdr.sock", "HERDR_PANE_ID=w1:p1"}, []string{"--prompt", "never-store-this"}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(runInfo.Dir)
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "herdr-launch-") {
		t.Fatalf("launch context entries=%v err=%v", entries, err)
	}
	data, err := os.ReadFile(filepath.Join(runInfo.Dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "never-store-this") || strings.Contains(string(data), "repository-model") || strings.Contains(string(data), "options") {
		t.Fatalf("launch context retained launch flags or configuration: %s", data)
	}
}

func TestLaunchAddsHUDWhereSupported(t *testing.T) {
	bin := t.TempDir()
	path := filepath.Join(bin, ExecutableName)
	const stub = "#!/bin/sh\nprintf 'Muse Code %s\\n' \"$TEST_MUSE_VERSION\"\n"
	if err := os.WriteFile(path, []byte(stub), 0o700); err != nil { // #nosec G306 -- executable fixture.
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	on, off := true, false
	for _, tc := range []struct {
		name     string
		version  string
		def      *bool
		override *bool
		settings string
		args     []string
		wantHUD  bool
	}{
		{name: "project default", version: "1.4.28 (1.4.28-R10562.1)", def: &on, wantHUD: true},
		{name: "agent value wins over default off", version: "1.4.0", def: &off, override: &on, wantHUD: true},
		{name: "agent value wins over default on", version: "1.4.28", def: &on, override: &off},
		{name: "unset is off", version: "1.4.28"},
		{name: "older Muse rejects the setting", version: "1.3.0", def: &on},
		{name: "unknown version", version: "unknown", def: &on},
		{name: "saved HUD", version: "1.4.28", def: &on, settings: `{"tui":{"hud":{"context":false}}}`},
		{name: "other saved settings", version: "1.4.28", def: &on, settings: `{"tui":{"terminal_background":"dark"}}`, wantHUD: true},
		{name: "caller sets the HUD", version: "1.4.28", def: &on, args: []string{"--config=tui.hud.context=false"}},
		{name: "caller sets another setting", version: "1.4.28", def: &on, args: []string{"-c", `tui.terminal_background="dark"`}, wantHUD: true},
		{name: "resume", version: "1.4.28", def: &on, args: []string{"resume", "--last"}, wantHUD: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, xdg := t.TempDir(), t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", xdg)
			t.Setenv("TEST_MUSE_VERSION", tc.version)
			if tc.settings != "" {
				if err := os.Mkdir(filepath.Join(xdg, "muse"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(xdg, "muse", "settings.json"), []byte(tc.settings), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			project := &config.ProjectConfig{Root: root, Config: config.Config{
				Statusline: config.StatuslineConfig{Enabled: tc.def},
				Agents:     config.AgentsConfig{Muse: config.MuseConfig{Statusline: tc.override}},
			}}
			call := testutil.CaptureExec(t, &execFunc, nil)
			if err := Launch(project, nil, nil, tc.args); err != nil {
				t.Fatal(err)
			}
			want := []string{"muse", "--workspace", root, "--trust-workspace", "--approval-mode", "untrusted", "--approval-judge", "off"}
			if tc.wantHUD {
				want = append(want, "-c", `tui.hud={"branch":true,"context":true}`)
			}
			call.AssertCalled(t, path, append(want, tc.args...))
		})
	}
}

func TestLaunchMuseAPIKeyAuth(t *testing.T) {
	bin := t.TempDir()
	seenFile := filepath.Join(t.TempDir(), "version.env")
	stub := "#!/bin/sh\nprintf '%s,%s,%s' \"$META_API_KEY\" \"$AL_MUSE_API_KEY\" \"$OPENAI_API_KEY\" > " + seenFile + "\necho 'Muse Code 1.4.28'\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, ExecutableName), []byte(stub), 0o700)) // #nosec G306 -- executable test fixture.
	t.Setenv("PATH", bin)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := &config.ProjectConfig{Root: t.TempDir()}
	cfg.Config.Statusline.Enabled = new(true)
	cfg.Config.Agents.Muse.AuthMethod = new("api_key")
	testutil.ForbidExec(t, &execFunc)
	require.ErrorContains(t, Launch(cfg, nil, nil, nil), "AL_MUSE_API_KEY")
	call := testutil.CaptureExec(t, &execFunc, nil)
	require.NoError(t, Launch(cfg, nil, []string{"AL_MUSE_API_KEY=key-meta", "OPENAI_API_KEY=other-key"}, nil))
	require.NotContains(t, strings.Join(call.Argv, " "), "key-meta")
	require.Contains(t, call.Argv, hudSetting)
	require.Contains(t, call.Env, "META_API_KEY=key-meta")
	seen, err := os.ReadFile(seenFile) // #nosec G304 -- test-owned fixture output.
	require.NoError(t, err)
	require.Equal(t, ",,", string(seen))
}

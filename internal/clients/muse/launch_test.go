package muse

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

func TestLaunchProjectHUD(t *testing.T) {
	bin := t.TempDir()
	path := filepath.Join(bin, ExecutableName)
	const stub = "#!/bin/sh\n[ \"$1\" = --version ] && [ \"$MUSE_NO_AUTO_UPDATE\" = 1 ] || exit 1\nprintf 'Muse Code %s\\n' \"$TEST_MUSE_VERSION\"\n"
	if err := os.WriteFile(path, []byte(stub), 0o700); err != nil { // #nosec G306 -- executable fixture.
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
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
		{name: "inherits project opt-in", version: "1.4.28 (1.4.28-R10562.1)", def: &on, wantHUD: true},
		{name: "explicit opt-in", version: "1.4.0", def: &off, override: &on, wantHUD: true},
		{name: "minimum release with build metadata", version: "1.4.0+build.1", def: &on, wantHUD: true},
		{name: "newer prerelease", version: "1.5.0-rc.1+build.1", def: &on, wantHUD: true},
		{name: "prerelease below minimum", version: "1.4.0-rc.1", def: &on},
		{name: "malformed suffix", version: "1.4.0garbage", def: &on},
		{name: "explicit opt-out", version: "1.4.28", def: &on, override: &off},
		{name: "unset defaults off", version: "1.4.28"},
		{name: "older Muse", version: "1.3.0", def: &on},
		{name: "unparseable release", version: "unknown", def: &on},
		{name: "saved HUD", version: "1.4.28", def: &on, settings: `{"schema_version":1,"tui":{"hud":{"context":false}}}`},
		{name: "unrelated native settings", version: "1.4.28", def: &on, settings: `{"schema_version":1,"tui":{"terminal_background":"dark"}}`, wantHUD: true},
		{name: "caller short config", version: "1.4.28", def: &on, args: []string{"-c", `tui.hud.context=false`}},
		{name: "caller attached short config", version: "1.4.28", def: &on, args: []string{`-ctui.hud.context=false`}},
		{name: "caller long config", version: "1.4.28", def: &on, args: []string{`--config=tui.hud.context=false`}},
		{name: "native headless subcommand", version: "1.4.28", def: &on, args: []string{"--model", "test", "exec", "work"}},
		{name: "native command after an unrecognized option", version: "1.4.28", def: &on, args: []string{"-m", "test", "exec", "work"}},
		{name: "model named like a subcommand", version: "1.4.28", def: &on, args: []string{"--model", "sandbox", "Work on this"}, wantHUD: true},
		{name: "worktree base named like a subcommand", version: "1.4.28", def: &on, args: []string{"--worktree-base", "help"}, wantHUD: true},
		{name: "native config after prompt", version: "1.4.28", def: &on, args: []string{"Work on this", "--config", "tui.hud.context=false"}},
		{name: "native subcommand after worktree mode", version: "1.4.28", def: &on, args: []string{"--worktree", "off", "exec", "work"}},
		{name: "native resume subcommand", version: "1.4.28", def: &on, args: []string{"resume", "--last"}},
		{name: "native prompt after separator", version: "1.4.28", def: &on, args: []string{"--", "exec"}, wantHUD: true},
		{name: "assignment prompt", version: "1.4.28", def: &on, args: []string{"exec=note"}, wantHUD: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, xdg := t.TempDir(), t.TempDir()
			settingsPath := filepath.Join(xdg, "muse", "settings.json")
			if tc.settings != "" {
				if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(settingsPath, []byte(tc.settings), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			env := []string{"HOME=" + root, "XDG_CONFIG_HOME=" + xdg, "TEST_MUSE_VERSION=" + tc.version}
			project := &config.ProjectConfig{Root: root, Config: config.Config{
				Statusline: config.StatuslineConfig{Enabled: tc.def},
				Agents:     config.AgentsConfig{Muse: config.MuseConfig{Statusline: tc.override}},
			}}
			call := testutil.CaptureExec(t, &execFunc, nil)
			if err := Launch(project, nil, env, tc.args); err != nil {
				t.Fatal(err)
			}
			want := []string{"muse", "--workspace", root, "--trust-workspace", "--approval-mode", "untrusted", "--approval-judge", "off"}
			if tc.wantHUD {
				want = append(want, "-c", `tui.hud={"branch":true,"context":true}`)
			}
			call.AssertCalled(t, path, append(want, tc.args...))
			if !slices.Equal(call.Env, env) {
				t.Fatalf("environment changed: %v", call.Env)
			}
			if tc.settings == "" {
				if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
					t.Fatalf("unexpected native settings file: %v", err)
				}
			} else {
				data, err := os.ReadFile(settingsPath) // #nosec G304 -- test-owned settings fixture.
				if err != nil || string(data) != tc.settings {
					t.Fatalf("native settings content changed: %q, %v", data, err)
				}
			}
		})
	}
}

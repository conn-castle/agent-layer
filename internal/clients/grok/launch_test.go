package grok

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func writeResolvableGrok(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "grok")
	t.Setenv("PATH", binDir)
	return filepath.Join(binDir, "grok")
}

func TestLaunchGrokExecHandoff(t *testing.T) {
	root := t.TempDir()
	grokPath := writeResolvableGrok(t)
	call := testutil.CaptureExec(t, &execFunc, nil)
	env := []string{"PATH=" + filepath.Dir(grokPath), "CUSTOM=1"}

	local := true
	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Grok: config.GrokConfig{Model: "grok-4.6", ReasoningEffort: "high", LocalConfigDir: &local},
			},
		},
		Root: root,
	}

	if err := Launch(cfg, &run.Info{ID: "id", Dir: root}, env, []string{"-p", "hello"}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	wantArgs := []string{"grok", "--no-auto-update", "--model", "grok-4.6", "--reasoning-effort", "high", "-p", "hello"}
	call.AssertCalled(t, grokPath, wantArgs)
	val, ok := clients.GetEnv(call.Env, EnvHome)
	if !ok || val != HomeDir(root) {
		t.Fatalf("expected GROK_HOME=%s, got %s (ok=%v)", HomeDir(root), val, ok)
	}
	if val, ok := clients.GetEnv(call.Env, EnvClaudeAgents); !ok || val != "false" {
		t.Fatalf("expected %s=false, got %s (ok=%v)", EnvClaudeAgents, val, ok)
	}
	homeInfo, err := os.Lstat(HomeDir(root))
	if err != nil {
		t.Fatalf("grok home: %v", err)
	}
	if gotMode := homeInfo.Mode().Perm(); gotMode != 0o700 {
		t.Fatalf("grok home mode = %04o, want 0700", gotMode)
	}
}

func TestLaunchGrokOverridesFlagShapedModel(t *testing.T) {
	root := t.TempDir()
	grokPath := writeResolvableGrok(t)
	call := testutil.CaptureExec(t, &execFunc, nil)
	cfg := &config.ProjectConfig{
		Config: config.Config{Agents: config.AgentsConfig{
			Grok: config.GrokConfig{Model: "-custom", ReasoningEffort: "-deep"},
		}},
		Root: root,
	}

	if err := Launch(cfg, &run.Info{ID: "id", Dir: root}, nil, []string{"--model", "chosen"}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	call.AssertCalled(t, grokPath, []string{"grok", "--no-auto-update", "--reasoning-effort", "-deep", "--model", "chosen"})
}

func TestLaunchGrokYOLO(t *testing.T) {
	root := t.TempDir()
	grokPath := writeResolvableGrok(t)
	call := testutil.CaptureExec(t, &execFunc, nil)
	env := []string{"PATH=" + filepath.Dir(grokPath)}

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
			Agents: config.AgentsConfig{
				Grok: config.GrokConfig{},
			},
		},
		Root: root,
	}

	if err := Launch(cfg, &run.Info{ID: "id", Dir: root}, env, nil); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	call.AssertCalled(t, grokPath, []string{"grok", "--no-auto-update", "--permission-mode", "bypassPermissions", "--always-approve"})
}

func TestLaunchGrokSandboxAndMemory(t *testing.T) {
	root := t.TempDir()
	grokPath := writeResolvableGrok(t)
	call := testutil.CaptureExec(t, &execFunc, nil)
	disable := true

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeCommands},
			Agents: config.AgentsConfig{
				Grok: config.GrokConfig{DisableMemory: &disable},
			},
		},
		Root: root,
	}

	if err := Launch(cfg, &run.Info{ID: "id", Dir: root}, []string{"PATH=" + filepath.Dir(grokPath)}, nil); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	call.AssertCalled(t, grokPath, []string{"grok", "--no-auto-update", "--no-memory"})
	if val, ok := clients.GetEnv(call.Env, EnvMemory); !ok || val != "0" {
		t.Fatalf("expected GROK_MEMORY=0, got %s (ok=%v)", val, ok)
	}
}

func TestLaunchGrokExecError(t *testing.T) {
	root := t.TempDir()
	writeResolvableGrok(t)
	wantErr := errors.New("exec failed")
	testutil.CaptureExec(t, &execFunc, wantErr)

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Grok: config.GrokConfig{},
			},
		},
		Root: root,
	}

	err := Launch(cfg, &run.Info{ID: "id", Dir: root}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), wantErr.Error()) {
		t.Fatalf("expected error containing %v, got %v", wantErr, err)
	}
}

func TestLaunchGrokLookupError(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // Empty directory with no grok binary
	root := t.TempDir()
	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Grok: config.GrokConfig{},
			},
		},
		Root: root,
	}

	err := Launch(cfg, &run.Info{ID: "id", Dir: root}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "grok launcher requires `grok` on PATH") {
		t.Fatalf("expected lookup error, got: %v", err)
	}
	if _, statErr := os.Lstat(HomeDir(root)); !os.IsNotExist(statErr) {
		t.Fatalf("lookup failure created grok home: %v", statErr)
	}
}

func TestEnsureHomeTightensBroadPermissions(t *testing.T) {
	root := t.TempDir()
	home := HomeDir(root)
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o755); err != nil { // #nosec G302 -- fixture starts too open so production can tighten it.
		t.Fatal(err)
	}
	if err := EnsureHome(root); err != nil {
		t.Fatalf("EnsureHome: %v", err)
	}
	info, err := os.Lstat(home)
	if err != nil {
		t.Fatal(err)
	}
	if gotMode := info.Mode().Perm(); gotMode != 0o700 {
		t.Fatalf("grok home mode = %04o, want 0700", gotMode)
	}
}

func TestEnsureHomeRejectsSymlinkWithoutDuplicatingPath(t *testing.T) {
	root := t.TempDir()
	home := HomeDir(root)
	if err := os.Symlink(t.TempDir(), home); err != nil {
		t.Fatal(err)
	}
	err := EnsureHome(root)
	if err == nil {
		t.Fatal("expected symlink home to fail")
	}
	if !strings.Contains(err.Error(), "grok home directory") {
		t.Fatalf("expected grok home prefix, got: %v", err)
	}
	if !strings.Contains(err.Error(), "must be a real directory") {
		t.Fatalf("expected inner directory error, got: %v", err)
	}
	if got, want := strings.Count(err.Error(), home), 1; got != want {
		t.Fatalf("path %q count = %d, want %d in %q", home, got, want, err)
	}
}

func TestConfigureEnvironmentRespectsLocalConfigDir(t *testing.T) {
	root := t.TempDir()
	expected := HomeDir(root)
	on := true

	t.Run("default off omits GROK_HOME and clears stale repo home", func(t *testing.T) {
		env := ConfigureEnvironment(root, []string{"A=1", EnvHome + "=" + expected}, config.GrokConfig{}, nil)
		if _, ok := clients.GetEnv(env, EnvHome); ok {
			t.Fatal("expected stale repo-local GROK_HOME to be cleared when local_config_dir is false")
		}
		if val, ok := clients.GetEnv(env, EnvClaudeAgents); !ok || val != "false" {
			t.Fatalf("expected %s=false, got %s (ok=%v)", EnvClaudeAgents, val, ok)
		}
		if _, err := os.Lstat(expected); !os.IsNotExist(err) {
			t.Fatalf("shared default unexpectedly created %s", expected)
		}
	})

	t.Run("sets GROK_HOME when local_config_dir is true and unset", func(t *testing.T) {
		env := ConfigureEnvironment(root, []string{"A=1"}, config.GrokConfig{LocalConfigDir: &on}, nil)
		val, ok := clients.GetEnv(env, EnvHome)
		if !ok || val != expected {
			t.Fatalf("expected GROK_HOME=%s, got %s (ok=%v)", expected, val, ok)
		}
	})

	t.Run("warns and preserves foreign inherited home when local_config_dir is true", func(t *testing.T) {
		var warn bytes.Buffer
		other := filepath.Join(t.TempDir(), "other-grok")
		env := ConfigureEnvironment(root, []string{EnvHome + "=" + other}, config.GrokConfig{LocalConfigDir: &on}, &warn)
		val, ok := clients.GetEnv(env, EnvHome)
		if !ok || val != other {
			t.Fatalf("expected foreign GROK_HOME %s to be preserved, got %s", other, val)
		}
		if !strings.Contains(warn.String(), "Warning: GROK_HOME is set to ") {
			t.Fatalf("expected warning message, got: %s", warn.String())
		}
		if err := EnsureSelectedHome(root, env, config.GrokConfig{LocalConfigDir: &on}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(expected); !os.IsNotExist(err) {
			t.Fatalf("foreign home created repo home: %v", err)
		}
	})

	t.Run("clears stale repo-local GROK_HOME when grok is unused", func(t *testing.T) {
		env := ClearStaleHome(root, []string{EnvHome + "=" + expected})
		if _, ok := clients.GetEnv(env, EnvHome); ok {
			t.Fatal("expected stale repo-local GROK_HOME to be cleared")
		}
	})

	t.Run("preserves external GROK_HOME when clearing stale home", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "user-grok")
		env := ClearStaleHome(root, []string{EnvHome + "=" + other})
		val, ok := clients.GetEnv(env, EnvHome)
		if !ok || val != other {
			t.Fatalf("expected external GROK_HOME to remain %s, got %s", other, val)
		}
	})
}

func TestGrokContractHelpers(t *testing.T) {
	if !IsSuccessfulStopReason("end_turn") {
		t.Fatal("documented successful stop reason rejected")
	}
	for _, reason := range []string{"EndTurn", "refusal"} {
		if IsSuccessfulStopReason(reason) {
			t.Fatalf("unsupported stop reason %q accepted", reason)
		}
	}

	commands := config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeCommands}}
	if got := SandboxArgs(commands, []string{"go test"}); len(got) != 2 || got[1] != SandboxWorkspace {
		t.Fatalf("command-approved sandbox args = %v", got)
	}
	if got := SandboxArgs(config.Config{}, nil); len(got) != 2 || got[1] != SandboxReadOnly {
		t.Fatalf("read-only sandbox args = %v", got)
	}
	yolo := config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO}}
	if got := SandboxArgs(yolo, nil); got != nil {
		t.Fatalf("YOLO sandbox args = %v, want nil", got)
	}
}

func TestLaunchExplicitOptionsReplaceDefaults(t *testing.T) {
	root := t.TempDir()
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "grok")
	t.Setenv("PATH", binDir)
	cfg := &config.ProjectConfig{Root: root, Config: config.Config{
		Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
		Agents:    config.AgentsConfig{Grok: config.GrokConfig{Model: "default-model", ReasoningEffort: "high"}},
	}}
	for _, passed := range [][]string{
		{"--model", "chosen", "--reasoning-effort=low"},
		{"-m", "chosen", "--effort", "low"},
		{"-mchosen", "--effort=low"},
		{"-cm", "chosen", "--effort", "low"},
		{"-cmchosen", "--effort", "low"},
	} {
		passed = append(passed, "--permission-mode", "plan", "--always-approve")
		call := testutil.CaptureExec(t, &execFunc, nil)
		if err := Launch(cfg, nil, nil, passed); err != nil {
			t.Fatal(err)
		}
		call.AssertCalled(t, filepath.Join(binDir, "grok"), append([]string{"grok", "--no-auto-update"}, passed...))
	}
}

func TestLaunchCapturesSelectedHomeInsteadOfInheritedRelativeHome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(root)
	writeResolvableGrok(t)
	call := testutil.CaptureExec(t, &execFunc, nil)
	runDir := filepath.Join(root, ".agent-layer", "tmp", "runs", "capture")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{EnvHome + "=relative-home", EnvHome + "=" + filepath.Join(t.TempDir(), "second-home"), herdr.EnvEnabled + "=1", herdr.EnvSocketPath + "=/fixture/socket", herdr.EnvPaneID + "=w1:p1"}
	on := true
	if err := Launch(&config.ProjectConfig{Root: root, Config: config.Config{Agents: config.AgentsConfig{Grok: config.GrokConfig{LocalConfigDir: &on}}}}, &run.Info{Dir: runDir}, env, nil); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(runDir, "herdr-launch-*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("records=%v err=%v", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Home string `json:"provider_home"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range call.Env {
		if strings.HasPrefix(entry, EnvHome+"=") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("exec received %d home entries: %v", count, call.Env)
	}
	childHome, _ := clients.GetEnv(call.Env, EnvHome)
	wantAbs := filepath.Join(testutil.PhysicalPath(t, root), "relative-home")
	if record.Home != wantAbs || record.Home != childHome {
		t.Fatalf("captured=%q child=%q want=%q", record.Home, childHome, wantAbs)
	}
}

func TestConfigureEnvironmentSubfolderHomeShorthandWarning(t *testing.T) {
	for _, entry := range []string{"missing", "directory", "dangling"} {
		t.Run(entry, func(t *testing.T) {
			root := t.TempDir()
			caller := filepath.Join(root, "caller")
			if err := os.Mkdir(caller, 0o700); err != nil {
				t.Fatal(err)
			}
			name := filepath.Base(HomeDir(root))
			switch entry {
			case "directory":
				if err := os.Mkdir(filepath.Join(caller, name), 0o700); err != nil {
					t.Fatal(err)
				}
			case "dangling":
				if err := os.Symlink(filepath.Join(root, "missing"), filepath.Join(caller, name)); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(caller)
			on := true
			for _, value := range []string{name, "./" + name, name + "/", ".//" + name, name + "/."} {
				var warning bytes.Buffer
				env := ConfigureEnvironment(root, []string{EnvHome + "=" + value}, config.GrokConfig{LocalConfigDir: &on}, &warning)
				got, _ := clients.GetEnv(env, EnvHome)
				if entry == "missing" {
					if got != HomeDir(root) {
						t.Fatalf("selected home=%q, want %q", got, HomeDir(root))
					}
				} else if !strings.HasPrefix(got, testutil.PhysicalPath(t, caller)) {
					t.Fatalf("entry=%s value=%q selected home=%q, want caller-relative", entry, value, got)
				}
				if (warning.Len() > 0) != (entry != "missing") {
					t.Fatalf("entry=%s value=%q warning=%q", entry, value, warning.String())
				}
			}
		})
	}
}

func TestLaunchGrokAPIKeyAuth(t *testing.T) {
	writeResolvableGrok(t)
	cfg := &config.ProjectConfig{Root: t.TempDir()}
	cfg.Config.Agents.Grok.AuthMethod = new("api_key")
	testutil.ForbidExec(t, &execFunc)
	require.ErrorContains(t, Launch(cfg, nil, nil, nil), "AL_GROK_API_KEY")
	require.NoDirExists(t, HomeDir(cfg.Root))
	call := testutil.CaptureExec(t, &execFunc, nil)
	require.NoError(t, Launch(cfg, nil, []string{"AL_GROK_API_KEY=key-xai", EnvAuth + "=sub", EnvCodeAPIKey + "=other"}, nil))
	require.NotContains(t, strings.Join(call.Argv, " "), "key-xai")
	require.Contains(t, call.Env, "XAI_API_KEY=key-xai")
	path, ok := clients.GetEnv(call.Env, EnvAuthPath)
	require.True(t, ok)
	require.NotEqual(t, filepath.Join(HomeDir(cfg.Root), "auth.json"), path)
	for _, name := range []string{EnvAuth, EnvCodeAPIKey} {
		_, ok := clients.GetEnv(call.Env, name)
		require.False(t, ok, name)
	}
}

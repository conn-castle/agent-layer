package grok

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestLaunchGrokExecHandoff(t *testing.T) {
	root := t.TempDir()
	grokPath := testutil.InstallStub(t, "grok")
	call, execFn := testutil.ExecRecorder(t, nil)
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

	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, env, []string{"-p", "hello"}, clients.HandoffDeps{Exec: execFn}); err != nil {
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
	grokPath := testutil.InstallStub(t, "grok")
	call, execFn := testutil.ExecRecorder(t, nil)
	cfg := &config.ProjectConfig{
		Config: config.Config{Agents: config.AgentsConfig{
			Grok: config.GrokConfig{Model: "-custom", ReasoningEffort: "-deep"},
		}},
		Root: root,
	}

	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, nil, []string{"--model", "chosen"}, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	call.AssertCalled(t, grokPath, []string{"grok", "--no-auto-update", "--reasoning-effort", "-deep", "--model", "chosen"})
}

func TestLaunchGrokYOLO(t *testing.T) {
	root := t.TempDir()
	grokPath := testutil.InstallStub(t, "grok")
	call, execFn := testutil.ExecRecorder(t, nil)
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

	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, env, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	call.AssertCalled(t, grokPath, []string{"grok", "--no-auto-update", "--permission-mode", "bypassPermissions", "--always-approve"})
}

func TestLaunchGrokSandboxAndMemory(t *testing.T) {
	root := t.TempDir()
	grokPath := testutil.InstallStub(t, "grok")
	call, execFn := testutil.ExecRecorder(t, nil)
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

	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, []string{"PATH=" + filepath.Dir(grokPath)}, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	call.AssertCalled(t, grokPath, []string{"grok", "--no-auto-update", "--no-memory"})
	if val, ok := clients.GetEnv(call.Env, EnvMemory); !ok || val != "0" {
		t.Fatalf("expected GROK_MEMORY=0, got %s (ok=%v)", val, ok)
	}
}

func TestLaunchGrokExecError(t *testing.T) {
	testutil.AssertLaunchWrapsExecError(t, "grok", "grok", func(exec testutil.ExecFunc) error {
		return launchWithDeps(&config.ProjectConfig{Root: t.TempDir()}, nil, nil, nil, clients.HandoffDeps{Exec: exec})
	})
}

func TestLaunchGrokMissingBinary(t *testing.T) {
	root := t.TempDir()
	testutil.AssertLaunchRequiresBinary(t, func(testutil.ExecFunc) error {
		return Launch(&config.ProjectConfig{Root: root}, nil, nil, nil)
	}, "grok launcher requires `grok` on PATH")
	require.NoDirExists(t, HomeDir(root))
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
		env := ConfigureEnvironmentForWorkspace(root, root, []string{"A=1", EnvHome + "=" + expected}, config.GrokConfig{}, nil)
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
		env := ConfigureEnvironmentForWorkspace(root, root, []string{"A=1"}, config.GrokConfig{LocalConfigDir: &on}, nil)
		val, ok := clients.GetEnv(env, EnvHome)
		if !ok || val != expected {
			t.Fatalf("expected GROK_HOME=%s, got %s (ok=%v)", expected, val, ok)
		}
	})

	t.Run("warns and preserves foreign inherited home when local_config_dir is true", func(t *testing.T) {
		var warn bytes.Buffer
		other := filepath.Join(t.TempDir(), "other-grok")
		env := ConfigureEnvironmentForWorkspace(root, root, []string{EnvHome + "=" + other}, config.GrokConfig{LocalConfigDir: &on}, &warn)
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
		env := ClearStaleHomeForWorkspace(root, root, []string{EnvHome + "=" + expected})
		if _, ok := clients.GetEnv(env, EnvHome); ok {
			t.Fatal("expected stale repo-local GROK_HOME to be cleared")
		}
	})

	t.Run("preserves external GROK_HOME when clearing stale home", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "user-grok")
		env := ClearStaleHomeForWorkspace(root, root, []string{EnvHome + "=" + other})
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
}

func TestLaunchExplicitOptionsReplaceDefaults(t *testing.T) {
	root := t.TempDir()
	binary := testutil.InstallStub(t, "grok")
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
		call, execFn := testutil.ExecRecorder(t, nil)
		if err := launchWithDeps(cfg, nil, nil, passed, clients.HandoffDeps{Exec: execFn}); err != nil {
			t.Fatal(err)
		}
		call.AssertCalled(t, binary, append([]string{"grok", "--no-auto-update"}, passed...))
	}
}

func TestLaunchCapturesAbsoluteEffectiveHome(t *testing.T) {
	testutil.AssertLaunchCapturesHome(t, "grok", EnvHome, func(root, runDir string, env []string, exec testutil.ExecFunc) error {
		cfg := &config.ProjectConfig{Root: root}
		cfg.Config.Agents.Grok.LocalConfigDir = new(true)
		return launchWithDeps(cfg, &run.Info{Dir: runDir}, env, nil, clients.HandoffDeps{Exec: exec})
	})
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
				env := ConfigureEnvironmentForWorkspace(root, root, []string{EnvHome + "=" + value}, config.GrokConfig{LocalConfigDir: &on}, &warning)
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
	testutil.InstallStub(t, "grok")
	cfg := &config.ProjectConfig{Root: t.TempDir()}
	cfg.Config.Agents.Grok.AuthMethod = new("api_key")
	require.ErrorContains(t, launchWithDeps(cfg, nil, nil, nil, clients.HandoffDeps{Exec: testutil.ForbiddenExec(t)}), "AL_GROK_API_KEY")
	require.NoDirExists(t, HomeDir(cfg.Root))
	call, execFn := testutil.ExecRecorder(t, nil)
	require.NoError(t, launchWithDeps(cfg, nil, []string{"AL_GROK_API_KEY=key-xai", EnvAuth + "=sub", EnvCodeAPIKey + "=other"}, nil, clients.HandoffDeps{Exec: execFn}))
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

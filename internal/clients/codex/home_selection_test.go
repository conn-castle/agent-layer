package codex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestLaunchCapturesAbsoluteEffectiveHome(t *testing.T) {
	testutil.AssertLaunchCapturesHome(t, "codex", EnvHome, func(root, runDir string, env []string, exec testutil.ExecFunc) error {
		cfg := &config.ProjectConfig{Root: root}
		cfg.Config.Agents.Codex.LocalConfigDir = new(true)
		return launchWithDeps(cfg, &run.Info{Dir: runDir}, env, nil, clients.HandoffDeps{Exec: exec})
	})
}

func TestWarningAndEnsureAgreeForAliasesAndDifferentHomes(t *testing.T) {
	for _, local := range []bool{true, false} {
		root := t.TempDir()
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(root, alias); err != nil {
			t.Fatal(err)
		}
		selected := filepath.Join(alias, ".codex")
		if !local {
			selected = filepath.Join(t.TempDir(), ".codex")
		}
		enabled := true
		cfg := config.CodexConfig{LocalConfigDir: &enabled}
		var warning strings.Builder
		env := ConfigureEnvironmentForWorkspace(root, root, []string{"CODEX_HOME=" + selected}, cfg, &warning)
		if (warning.Len() == 0) != local {
			t.Fatalf("local=%t warning=%q", local, warning.String())
		}
		if err := EnsureSelectedHome(root, env, cfg); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(selected)
		if local {
			if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("home=%v err=%v", info, err)
			}
		} else if !os.IsNotExist(err) {
			t.Fatalf("foreign home was created: %v", err)
		}
	}
}

func TestCaseAliasSelectionUsesFilesystemIdentity(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	alias := filepath.Join(root, ".Codex")
	if err := os.Mkdir(alias, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(home)
	same := err == nil
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	enabled := true
	cfg := config.CodexConfig{LocalConfigDir: &enabled}
	var warning strings.Builder
	env := ConfigureEnvironmentForWorkspace(root, root, []string{"CODEX_HOME=" + alias}, cfg, &warning)
	if (warning.Len() == 0) != same {
		t.Fatalf("same=%t warning=%q", same, warning.String())
	}
	if err := EnsureSelectedHome(root, env, cfg); err != nil {
		t.Fatal(err)
	}
	disabled := ConfigureEnvironmentForWorkspace(root, root, env, config.CodexConfig{}, nil)
	if _, present := clients.GetEnv(disabled, "CODEX_HOME"); present == same {
		t.Fatalf("case alias cleanup same=%t env=%v", same, disabled)
	}
	if !same {
		if _, err := os.Stat(home); !os.IsNotExist(err) {
			t.Fatalf("case-sensitive alias created project home: %v", err)
		}
	}
}

func TestLaunchCreatesPrivateSelectedProjectHome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	testutil.InstallStub(t, "codex")
	_, execFn := testutil.ExecRecorder(t, nil)
	enabled := true
	cfg := &config.ProjectConfig{Root: root}
	cfg.Config.Agents.Codex.LocalConfigDir = &enabled
	if err := launchWithDeps(cfg, nil, []string{}, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, ".codex"))
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("home=%v err=%v", info, err)
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

func TestInitAndSyncCommands(t *testing.T) {
	root := t.TempDir()
	testutil.WithWorkingDir(t, root, func() {
		deps := defaultCLIDeps()
		cmd := newInitCmd(deps)
		cmd.SetArgs([]string{"--no-wizard"})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(bytes.NewBufferString(""))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("init error: %v", err)
		}
		binDir := t.TempDir()
		testutil.WriteStub(t, binDir, "al")
		t.Setenv("PATH", binDir)
		t.Setenv(versiondispatch.EnvNoNetwork, "1")

		syncCmd := newSyncCmd(deps)
		err := syncCmd.RunE(syncCmd, nil)
		// Sync might fail with warnings if templates are large, which is expected behavior now.
		if err != nil && !errors.Is(err, ErrSyncCompletedWithWarnings) {
			t.Fatalf("sync error: %v", err)
		}

		if _, err := os.Stat(filepath.Join(root, ".agent-layer", "config.toml")); err != nil {
			t.Fatalf("expected config.toml to exist: %v", err)
		}
	})
}

func TestClientCommandsMissingConfig(t *testing.T) {
	t.Setenv(config.BuiltinRepoRootEnvVar, "")

	root := t.TempDir()
	testutil.WithWorkingDir(t, root, func() {
		for _, cmd := range newLaunchCmds(defaultCLIDeps()) {
			cmd.SetContext(context.Background())
			err := cmd.RunE(cmd, nil)
			if err == nil {
				t.Fatalf("expected error for %s", cmd.Use)
			}
		}
	})
}

func TestClientCommandsSuccess(t *testing.T) {
	t.Setenv(config.BuiltinRepoRootEnvVar, "")

	for _, tc := range []struct{ command, executable string }{
		{command: "agy", executable: "agy"},
		{command: "claude", executable: "claude"},
		{command: "codex", executable: "codex"},
		{command: "muse", executable: "muse"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			launchClientInSubprocess(t, tc.executable, tc.command)
		})
	}

	// VS Code starts `code` as a child process instead of an exec handoff.
	t.Run("vscode", func(t *testing.T) {
		root := t.TempDir()
		writeTestRepo(t, root)
		binDir := t.TempDir()
		testutil.WriteStub(t, binDir, "code")
		testutil.WriteStub(t, binDir, "al")
		t.Setenv("PATH", binDir)

		testutil.WithWorkingDir(t, root, func() {
			cmd := launchCmdNamed(t, "vscode")
			if err := cmd.RunE(cmd, nil); err != nil {
				t.Fatalf("command %s failed: %v", cmd.Use, err)
			}
		})
	})
}

func TestSyncCommand_WithWarnings(t *testing.T) {
	root := t.TempDir()
	writeTestRepo(t, root, exceedTokenThreshold)
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "al")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	testutil.WithWorkingDir(t, root, func() {
		cmd := newSyncCmd(defaultCLIDeps())
		err := cmd.RunE(cmd, nil)
		// Sync should fail when warnings exist
		if err == nil {
			t.Fatal("expected sync to fail when warnings exist")
		}
		if !errors.Is(err, ErrSyncCompletedWithWarnings) {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestSyncCommand_QuietSuppressesWarnings(t *testing.T) {
	root := t.TempDir()
	writeTestRepo(t, root, exceedTokenThreshold)
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "al")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	testutil.WithWorkingDir(t, root, func() {
		cmd := newSyncCmd(defaultCLIDeps())
		cmd.Flags().Bool("quiet", false, "")
		if err := cmd.Flags().Set("quiet", "true"); err != nil {
			t.Fatalf("set quiet flag: %v", err)
		}
		var stderr bytes.Buffer
		cmd.SetErr(&stderr)
		err := cmd.RunE(cmd, nil)
		if err == nil {
			t.Fatal("expected sync to fail with warnings in quiet mode")
		}
		var silent *SilentExitError
		if !errors.As(err, &silent) {
			t.Fatalf("expected SilentExitError{Code:1}, got %T: %v", err, err)
		}
		if silent.Code != 1 {
			t.Fatalf("expected SilentExitError{Code:1}, got Code:%d", silent.Code)
		}
		if stderr.String() != "" {
			t.Fatalf("expected no stderr output, got %q", stderr.String())
		}
	})
}

func TestWizardCommand(t *testing.T) {
	deps := defaultCLIDeps()
	deps.isTerminal = func() bool { return false }

	root := t.TempDir()
	testutil.WithWorkingDir(t, root, func() {
		// Force the non-interactive path to keep tests deterministic.
		cmd := newWizardCmd(deps)
		err := cmd.RunE(cmd, nil)
		// Should fail because not interactive
		if err == nil {
			t.Fatal("expected wizard to fail in non-interactive test")
		}
		if !strings.Contains(err.Error(), "interactive terminal") {
			t.Fatalf("non-interactive wizard error = %v", err)
		}
	})
}

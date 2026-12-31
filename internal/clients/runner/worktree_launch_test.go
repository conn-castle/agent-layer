package runner_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/antigravity"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/copilotcli"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/clients/muse"
	"github.com/conn-castle/agent-layer/internal/clients/runner"
	"github.com/conn-castle/agent-layer/internal/clients/vscode"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/install"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestBuildEnvAndHomeSelectionInLinkedWorktree(t *testing.T) {
	base := []string{"PATH=/usr/bin", "GIT_DIR=/poison", "GIT_WORK_TREE=/poison", "AL_REPO_ROOT=/stale"}
	env := clients.BuildEnv(base, map[string]string{config.BuiltinRepoRootEnvVar: "/wt", "AL_SECRET": "val"}, nil)
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE"} {
		if _, ok := clients.GetEnv(env, k); ok {
			t.Fatalf("expected %s stripped", k)
		}
	}
	if got, _ := clients.GetEnv(env, config.BuiltinRepoRootEnvVar); got != "/wt" {
		t.Fatalf("AL_REPO_ROOT = %q", got)
	}
	if got, _ := clients.GetEnv(env, config.EnvWorkspaceRoot); got != "/wt" {
		t.Fatalf("AL_WORKSPACE_ROOT = %q", got)
	}

	tmp := t.TempDir()
	mainDir, wtDir := filepath.Join(tmp, "main"), filepath.Join(tmp, "wt")
	for _, d := range []string{mainDir, filepath.Join(wtDir, ".codex")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	mainDir, wtDir = testutil.PhysicalPath(t, mainDir), testutil.PhysicalPath(t, wtDir)
	t.Chdir(wtDir)

	for _, raw := range []string{".codex", filepath.Join(wtDir, ".codex")} {
		env := codex.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CODEX_HOME=" + raw}, config.CodexConfig{LocalConfigDir: testutil.BoolPtr(true)}, &bytes.Buffer{})
		if got, _ := clients.GetEnv(env, "CODEX_HOME"); got != filepath.Join(mainDir, ".codex") {
			t.Fatalf("CODEX_HOME(%q) = %q, want main", raw, got)
		}
	}
	for _, stale := range []string{filepath.Join(mainDir, ".codex"), filepath.Join(wtDir, ".codex")} {
		if got, ok := clients.GetEnv(codex.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CODEX_HOME=" + stale}, config.CodexConfig{LocalConfigDir: testutil.BoolPtr(false)}, nil), "CODEX_HOME"); ok {
			t.Fatalf("stale CODEX_HOME not cleared: %q", got)
		}
	}
	mainClaude, wtClaude := filepath.Join(mainDir, ".claude-config"), filepath.Join(wtDir, ".claude-config")
	for _, tc := range []struct{ raw, warning string }{
		{"", ""}, {".claude-config", ""},
		{wtClaude, "Warning: redirecting worktree CLAUDE_CONFIG_DIR=" + wtClaude + " to main checkout " + mainClaude + "\n"},
	} {
		var warning bytes.Buffer
		env := claude.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CLAUDE_CONFIG_DIR=" + tc.raw}, config.ClaudeConfig{LocalConfigDir: testutil.BoolPtr(true)}, &warning)
		got, _ := clients.GetEnv(env, "CLAUDE_CONFIG_DIR")
		if got != mainClaude || warning.String() != tc.warning {
			t.Fatalf("CLAUDE_CONFIG_DIR(%q) = %q, warning %q", tc.raw, got, warning.String())
		}
	}
	if _, ok := clients.GetEnv(claude.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CLAUDE_CONFIG_DIR=" + filepath.Join(wtDir, ".claude-config")}, config.ClaudeConfig{LocalConfigDir: testutil.BoolPtr(false)}, nil), "CLAUDE_CONFIG_DIR"); ok {
		t.Fatal("stale CLAUDE_CONFIG_DIR not cleared")
	}
	if _, ok := clients.GetEnv(grok.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"GROK_HOME=" + filepath.Join(wtDir, ".grok-config")}, config.GrokConfig{LocalConfigDir: testutil.BoolPtr(false)}, nil), "GROK_HOME"); ok {
		t.Fatal("stale GROK_HOME not cleared")
	}
	for _, raw := range []string{".grok-config", filepath.Join(wtDir, ".grok-config")} {
		env := grok.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"GROK_HOME=" + raw}, config.GrokConfig{LocalConfigDir: testutil.BoolPtr(true)}, &bytes.Buffer{})
		if got, _ := clients.GetEnv(env, "GROK_HOME"); got != filepath.Join(mainDir, ".grok-config") {
			t.Fatalf("GROK_HOME(%q) = %q, want main", raw, got)
		}
	}
}

func TestWorktreeLaunchHelper(t *testing.T) {
	target := os.Getenv("AL_TEST_LAUNCH_TARGET")
	if target == "" {
		return
	}
	roots := projectroot.ProjectRoots{ConfigRoot: os.Getenv("AL_TEST_MAIN"), WorkspaceRoot: os.Getenv("AL_TEST_WT"), LinkedWorktree: true}
	dispatch := map[string]struct {
		enabled func(*config.Config) *bool
		launch  runner.LaunchFunc
	}{
		"claude":      {func(c *config.Config) *bool { return c.Agents.Claude.Enabled }, claude.Launch},
		"codex":       {func(c *config.Config) *bool { return c.Agents.Codex.Enabled }, codex.Launch},
		"antigravity": {func(c *config.Config) *bool { return c.Agents.Antigravity.Enabled }, antigravity.Launch},
		"grok":        {func(c *config.Config) *bool { return c.Agents.Grok.Enabled }, grok.Launch},
		"muse":        {func(c *config.Config) *bool { return c.Agents.Muse.Enabled }, muse.Launch},
		"copilot":     {func(c *config.Config) *bool { return c.Agents.CopilotCLI.Enabled }, copilotcli.Launch},
	}[target]
	if err := runner.RunForWorkspaceWithStderr(context.Background(), roots, target, dispatch.enabled, dispatch.launch, true, nil, "1.6.0", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}

func TestAllSevenLaunchersInLinkedWorktree(t *testing.T) {
	home, xdg := t.TempDir(), filepath.Join(t.TempDir(), "xdg")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	for _, k := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "GROK_HOME"} {
		t.Setenv(k, "")
	}
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatal(err)
	}
	cfg := "[approvals]\nmode = \"all\"\n[agents.claude]\nenabled = true\nlocal_config_dir = true\n[agents.claude_vscode]\nenabled = true\n[agents.codex]\nenabled = true\nlocal_config_dir = true\n[agents.antigravity]\nenabled = true\n[agents.grok]\nenabled = true\nlocal_config_dir = true\n[agents.muse]\nenabled = true\n[agents.vscode]\nenabled = true\n[agents.copilot_cli]\nenabled = true\n"
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", ".env"), []byte("AL_SECRET_TOKEN=from-main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtDir := testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "feat-launch")

	stubBin := t.TempDir()
	stub := "#!/bin/sh\nprintf 'PWD=%s\nARGS=%s\nCODEX_HOME=%s\nCLAUDE_CONFIG_DIR=%s\nGROK_HOME=%s\nAL_REPO_ROOT=%s\nAL_WORKSPACE_ROOT=%s\nSECRET=%s\n' \"$PWD\" \"$*\" \"$CODEX_HOME\" \"$CLAUDE_CONFIG_DIR\" \"$GROK_HOME\" \"$AL_REPO_ROOT\" \"$AL_WORKSPACE_ROOT\" \"$AL_SECRET_TOKEN\" > \"$AL_CAP\"\n"
	for _, bin := range []string{"claude", "codex", "agy", "grok", "muse", "copilot", "code"} {
		if err := os.WriteFile(filepath.Join(stubBin, bin), []byte(stub), 0o700); err != nil { // #nosec G306 -- test stub executable.
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", stubBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Test vscode in-process to also verify linked-worktree notice and -q suppression.
	capFile := filepath.Join(t.TempDir(), "vscode.cap")
	t.Setenv("AL_CAP", capFile)
	roots := projectroot.ProjectRoots{ConfigRoot: mainDir, WorkspaceRoot: wtDir, LinkedWorktree: true}
	var stderr bytes.Buffer
	if err := runner.RunForWorkspaceWithStderr(context.Background(), roots, "vscode", func(c *config.Config) *bool { return c.Agents.VSCode.Enabled }, vscode.Launch, false, nil, "1.6.0", &stderr); err != nil {
		t.Fatalf("vscode launch: %v", err)
	}
	if !strings.Contains(stderr.String(), "Linked Git worktree:") || !strings.Contains(stderr.String(), mainDir) {
		t.Fatalf("missing notice: %q", stderr.String())
	}
	t.Setenv("CODEX_HOME", filepath.Join(wtDir, ".codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(wtDir, ".claude-config"))
	t.Setenv("GROK_HOME", filepath.Join(wtDir, ".grok-config"))
	stderr.Reset()
	if err := runner.RunNoSyncForWorkspaceWithStderr(roots, "vscode", func(c *config.Config) *bool { return c.Agents.VSCode.Enabled }, vscode.Launch, true, nil, &stderr); err != nil || strings.Contains(stderr.String(), "Linked Git worktree:") {
		t.Fatalf("quiet vscode launch: err=%v stderr=%q", err, stderr.String())
	}

	assertCap := func(t *testing.T, path string, extras ...string) {
		t.Helper()
		b, err := os.ReadFile(path) // #nosec G304 -- test-owned capture file.
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		for _, want := range append([]string{"PWD=" + wtDir, "AL_REPO_ROOT=" + wtDir, "AL_WORKSPACE_ROOT=" + wtDir, "SECRET=from-main"}, extras...) {
			if !strings.Contains(got, want) {
				t.Fatalf("capture missing %q:\n%s", want, got)
			}
		}
	}
	assertCap(t, capFile, "CODEX_HOME="+filepath.Join(mainDir, ".codex"), "CLAUDE_CONFIG_DIR="+filepath.Join(mainDir, ".claude-config"), "GROK_HOME="+filepath.Join(mainDir, ".grok-config"))

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, want string }{
		{"claude", "CLAUDE_CONFIG_DIR=" + filepath.Join(mainDir, ".claude-config")},
		{"codex", "CODEX_HOME=" + filepath.Join(mainDir, ".codex")},
		{"antigravity", "--gemini_dir=" + filepath.Join(mainDir, ".agy")},
		{"grok", "GROK_HOME=" + filepath.Join(mainDir, ".grok-config")},
		{"muse", "--workspace " + wtDir},
		{"copilot", filepath.Join(wtDir, ".copilot", "mcp-config.json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capPath := filepath.Join(t.TempDir(), tc.name+".cap")
			cmd := exec.CommandContext(context.Background(), exe, "-test.run=^TestWorktreeLaunchHelper$") // #nosec G204 -- re-execs current test binary.
			cmd.Dir = wtDir
			cmd.Env = append(os.Environ(), "AL_TEST_LAUNCH_TARGET="+tc.name, "AL_TEST_MAIN="+mainDir, "AL_TEST_WT="+wtDir, "AL_CAP="+capPath)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s launch helper failed: %v\n%s", tc.name, err, out)
			}
			assertCap(t, capPath, tc.want)
		})
	}
	for _, forbidden := range []string{".claude-config", ".grok-config", ".agy", ".agent-layer/.env", ".agent-layer/state"} {
		if _, err := os.Lstat(filepath.Join(wtDir, filepath.FromSlash(forbidden))); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s created in worktree", forbidden)
		}
	}
}

func TestLinkedWorktreeLaunchInitialSyncOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	t.Setenv("CODEX_HOME", "")

	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, mainDir, "add", ".gitignore")
	testutil.RunGit(t, mainDir, "commit", "--quiet", "-m", "init al")
	wtDir := testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "feat-launch-sync")
	roots := projectroot.ProjectRoots{ConfigRoot: mainDir, WorkspaceRoot: wtDir, LinkedWorktree: true}
	noop := func(*config.ProjectConfig, *run.Info, []string, []string) error { return nil }

	if err := runner.RunForWorkspaceWithStderr(context.Background(), roots, "claude", func(c *config.Config) *bool { return c.Agents.Claude.Enabled }, noop, true, nil, "1.6.0", &bytes.Buffer{}); err != nil {
		t.Fatalf("first launch: %v", err)
	}
	blockPath := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
	if b, err := os.ReadFile(blockPath); err != nil { // #nosec G304 -- test-owned fixture path.
		t.Fatal(err)
	} else if err := os.WriteFile(blockPath, append(b, []byte("\n/mid-flight-launch-upgrade/\n")...), 0o600); err != nil { // #nosec G703 -- test-owned fixture path.
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", t.TempDir())
	var stderr bytes.Buffer
	if err := runner.RunForWorkspaceWithStderr(context.Background(), roots, "codex", func(c *config.Config) *bool { return c.Agents.Codex.Enabled }, noop, false, nil, "1.6.0", &stderr); err != nil {
		t.Fatalf("second launch: %v", err)
	}
	if status := testutil.RunGit(t, wtDir, "status", "--porcelain"); status != "" || !strings.Contains(stderr.String(), "trust") {
		t.Fatalf("status=%q stderr=%q", status, stderr.String())
	}
}

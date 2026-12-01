package clients_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/clients/vscode"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/install"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func runGitClients(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- fixed test helper.
	cmd.Env = append(gitenv.WithoutDiscovery(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
}

func setupLinkedWorktreeClientRepo(t *testing.T, cfgTOML string) (mainDir, wtDir string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	t.Setenv("HOME", t.TempDir())

	base := t.TempDir()
	mainDir = filepath.Join(base, "main")
	if err := os.MkdirAll(mainDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGitClients(t, mainDir, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatal(err)
	}
	instDir := filepath.Join(mainDir, ".agent-layer", "instructions")
	if entries, err := os.ReadDir(instDir); err == nil {
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(instDir, e.Name()))
		}
	}
	if err := os.WriteFile(filepath.Join(instDir, "00_rules.md"), []byte("rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "config.toml"), []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", ".env"), []byte("AL_SECRET_TOKEN=secret-from-main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitClients(t, mainDir, "add", "README.md", ".gitignore")
	runGitClients(t, mainDir, "commit", "--quiet", "-m", "init")

	wtDir = filepath.Join(base, "wt")
	runGitClients(t, mainDir, "worktree", "add", "--quiet", "-b", "feat", wtDir)
	return testutil.PhysicalPath(t, mainDir), testutil.PhysicalPath(t, wtDir)
}

func TestBuildEnv_StripsGitDiscoveryAndForcesWorkspaceRoots(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"GIT_DIR=/poison/git",
		"GIT_WORK_TREE=/poison/wt",
		"GIT_COMMON_DIR=/poison/common",
		"AL_REPO_ROOT=/stale/main",
		"AL_WORKSPACE_ROOT=/stale/main",
		"KEEP_ME=yes",
	}
	env := clients.BuildEnv(base, map[string]string{
		config.BuiltinRepoRootEnvVar: "/real/worktree",
		"AL_SECRET_TOKEN":            "secret-val",
	}, nil)

	for _, forbidden := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR"} {
		if _, ok := clients.GetEnv(env, forbidden); ok {
			t.Fatalf("expected %s to be stripped by BuildEnv", forbidden)
		}
	}
	if got, _ := clients.GetEnv(env, config.BuiltinRepoRootEnvVar); got != "/real/worktree" {
		t.Fatalf("AL_REPO_ROOT = %q, want /real/worktree", got)
	}
	if got, _ := clients.GetEnv(env, config.EnvWorkspaceRoot); got != "/real/worktree" {
		t.Fatalf("AL_WORKSPACE_ROOT = %q, want /real/worktree", got)
	}
	if got, _ := clients.GetEnv(env, "AL_SECRET_TOKEN"); got != "secret-val" {
		t.Fatalf("AL_SECRET_TOKEN = %q, want secret-val", got)
	}
	if got, _ := clients.GetEnv(env, "KEEP_ME"); got != "yes" {
		t.Fatalf("KEEP_ME = %q, want yes", got)
	}
}

func TestRelativeHomeResolutionInLinkedWorktrees(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	wtDir := filepath.Join(base, "wt")
	wtSub := filepath.Join(wtDir, "sub")
	for _, d := range []string{mainDir, wtSub, filepath.Join(wtDir, ".codex")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	mainDir = testutil.PhysicalPath(t, mainDir)
	wtDir = testutil.PhysicalPath(t, wtDir)
	wtSub = testutil.PhysicalPath(t, wtSub)

	t.Chdir(wtDir)

	t.Run("bare_shorthand_at_worktree_root_selects_main_even_when_wt_codex_exists", func(t *testing.T) {
		var warn bytes.Buffer
		env := codex.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CODEX_HOME=.codex"}, config.CodexConfig{LocalConfigDir: testutil.BoolPtr(true)}, &warn)
		got, _ := clients.GetEnv(env, "CODEX_HOME")
		want := filepath.Join(mainDir, ".codex")
		if got != want {
			t.Fatalf("CODEX_HOME = %q, want main %q", got, want)
		}
	})

	t.Run("explicit_worktree_home_redirects_to_main_with_warning", func(t *testing.T) {
		var warn bytes.Buffer
		env := codex.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CODEX_HOME=" + filepath.Join(wtDir, ".codex")}, config.CodexConfig{LocalConfigDir: testutil.BoolPtr(true)}, &warn)
		got, _ := clients.GetEnv(env, "CODEX_HOME")
		want := filepath.Join(mainDir, ".codex")
		if got != want {
			t.Fatalf("CODEX_HOME = %q, want main %q", got, want)
		}
		if !strings.Contains(warn.String(), "redirecting worktree") {
			t.Fatalf("expected redirect warning, got %q", warn.String())
		}
	})

	t.Run("non_shorthand_relative_override_resolves_against_caller_cwd", func(t *testing.T) {
		t.Chdir(wtSub)
		var warn bytes.Buffer
		env := codex.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CODEX_HOME=../custom-codex"}, config.CodexConfig{LocalConfigDir: testutil.BoolPtr(true)}, &warn)
		got, _ := clients.GetEnv(env, "CODEX_HOME")
		want := filepath.Join(wtDir, "custom-codex")
		if got != want {
			t.Fatalf("CODEX_HOME = %q, want %q", got, want)
		}
	})

	t.Run("absolute_foreign_home_preserved_without_creating_main_codex", func(t *testing.T) {
		foreign := filepath.Join(t.TempDir(), "my-codex-home")
		env := codex.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CODEX_HOME=" + foreign}, config.CodexConfig{LocalConfigDir: testutil.BoolPtr(true)}, nil)
		got, _ := clients.GetEnv(env, "CODEX_HOME")
		if got != foreign {
			t.Fatalf("CODEX_HOME = %q, want foreign %q", got, foreign)
		}
		if err := codex.EnsureSelectedHome(mainDir, env, config.CodexConfig{LocalConfigDir: testutil.BoolPtr(true)}); err != nil {
			t.Fatalf("EnsureSelectedHome: %v", err)
		}
		if _, err := os.Stat(filepath.Join(mainDir, ".codex")); !os.IsNotExist(err) {
			t.Fatal("EnsureSelectedHome must not create <main>/.codex when foreign CODEX_HOME is active")
		}
	})

	t.Run("stale_home_matching_either_root_cleared_when_disabled", func(t *testing.T) {
		for _, stale := range []string{filepath.Join(mainDir, ".codex"), filepath.Join(wtDir, ".codex")} {
			env := codex.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CODEX_HOME=" + stale}, config.CodexConfig{LocalConfigDir: testutil.BoolPtr(false)}, nil)
			if got, ok := clients.GetEnv(env, "CODEX_HOME"); ok {
				t.Fatalf("expected stale CODEX_HOME=%q to be cleared when local_config_dir=false, got %q", stale, got)
			}
		}
		for _, stale := range []string{filepath.Join(mainDir, ".claude-config"), filepath.Join(wtDir, ".claude-config")} {
			env := claude.ConfigureEnvironmentForWorkspace(mainDir, wtDir, []string{"CLAUDE_CONFIG_DIR=" + stale}, config.ClaudeConfig{LocalConfigDir: testutil.BoolPtr(false)}, nil)
			if got, ok := clients.GetEnv(env, "CLAUDE_CONFIG_DIR"); ok {
				t.Fatalf("expected stale CLAUDE_CONFIG_DIR=%q to be cleared, got %q", stale, got)
			}
		}
		for _, stale := range []string{filepath.Join(mainDir, ".grok-config"), filepath.Join(wtDir, ".grok-config")} {
			env := grok.ClearStaleHomeForWorkspace(mainDir, wtDir, []string{"GROK_HOME=" + stale})
			if got, ok := clients.GetEnv(env, "GROK_HOME"); ok {
				t.Fatalf("expected stale GROK_HOME=%q to be cleared, got %q", stale, got)
			}
		}
	})
}

func TestVSCodeLaunchInLinkedWorktree_WorkspaceHomesAndNoticeSuppression(t *testing.T) {
	cfgTOML := `[approvals]
mode = "all"

[[instructions.local]]
order = 0
selectors = ["00_rules.md"]

[agents.claude]
enabled = true
local_config_dir = true
[agents.claude_vscode]
enabled = true
[agents.codex]
enabled = true
local_config_dir = true
[agents.vscode]
enabled = true
[agents.antigravity]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = true
[agents.muse]
enabled = false

[[mcp.servers]]
id = "ws-tool"
enabled = true
transport = "stdio"
command = "${AL_REPO_ROOT}/tool"
args = ["--token=${AL_SECRET_TOKEN}"]
`
	mainDir, wtDir := setupLinkedWorktreeClientRepo(t, cfgTOML)

	// Write a stub `code` binary that dumps pwd, argv, env, and `git rev-parse --show-toplevel` to a capture file.
	stubBin := t.TempDir()
	captureFile := filepath.Join(t.TempDir(), "code-capture.json")
	stubScript := `#!/bin/sh
python3 - "$AL_TEST_CAPTURE" "$@" <<'PY'
import json, os, subprocess, sys
out = sys.argv[1]
argv = sys.argv[2:]
top = subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True).strip()
with open(out, "w") as f:
    json.dump({
        "cwd": os.getcwd(),
        "git_toplevel": top,
        "argv": argv,
        "env": dict(os.environ),
    }, f)
PY
`
	if err := os.WriteFile(filepath.Join(stubBin, "code"), []byte(stubScript), 0o755); err != nil { // #nosec G306 -- test stub executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", stubBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AL_TEST_CAPTURE", captureFile)
	t.Setenv("GIT_DIR", "/poison/git")
	t.Setenv("GIT_WORK_TREE", "/poison/wt")
	t.Setenv("AL_REPO_ROOT", "/poison/root")

	roots := projectroot.ProjectRoots{
		ConfigRoot:        mainDir,
		WorkspaceRoot:     wtDir,
		LinkedWorktree:    true,
		HasWorktreeConfig: false,
	}

	var stderr bytes.Buffer
	err := clients.RunForWorkspaceWithStderr(context.Background(), roots, "vscode", func(cfg *config.Config) *bool { return cfg.Agents.VSCode.Enabled }, vscode.Launch, false, []string{"--reuse-window"}, "1.6.0", &stderr)
	if err != nil {
		t.Fatalf("vscode launch in linked worktree failed: %v", err)
	}
	if !strings.Contains(stderr.String(), "Linked Git worktree:") || !strings.Contains(stderr.String(), mainDir) {
		t.Fatalf("expected linked-worktree notice on stderr, got %q", stderr.String())
	}

	raw, err := os.ReadFile(captureFile) // #nosec G304 -- test-owned capture path.
	if err != nil {
		t.Fatal(err)
	}
	var cap struct {
		CWD         string            `json:"cwd"`
		GitTopLevel string            `json:"git_toplevel"`
		Argv        []string          `json:"argv"`
		Env         map[string]string `json:"env"`
	}
	if err := json.Unmarshal(raw, &cap); err != nil {
		t.Fatal(err)
	}
	if testutil.PhysicalPath(t, cap.CWD) != wtDir {
		t.Fatalf("vscode cwd = %q, want worktree %q", cap.CWD, wtDir)
	}
	if testutil.PhysicalPath(t, cap.GitTopLevel) != wtDir {
		t.Fatalf("stub git rev-parse --show-toplevel = %q, want worktree %q", cap.GitTopLevel, wtDir)
	}
	if cap.Env["CODEX_HOME"] != filepath.Join(mainDir, ".codex") {
		t.Fatalf("vscode CODEX_HOME = %q, want %q", cap.Env["CODEX_HOME"], filepath.Join(mainDir, ".codex"))
	}
	if cap.Env["CLAUDE_CONFIG_DIR"] != filepath.Join(mainDir, ".claude-config") {
		t.Fatalf("vscode CLAUDE_CONFIG_DIR = %q, want %q", cap.Env["CLAUDE_CONFIG_DIR"], filepath.Join(mainDir, ".claude-config"))
	}
	if cap.Env["GROK_HOME"] != filepath.Join(mainDir, ".grok-config") {
		t.Fatalf("vscode GROK_HOME = %q, want %q", cap.Env["GROK_HOME"], filepath.Join(mainDir, ".grok-config"))
	}
	if cap.Env["AL_REPO_ROOT"] != wtDir || cap.Env["AL_WORKSPACE_ROOT"] != wtDir {
		t.Fatalf("vscode AL_REPO_ROOT/AL_WORKSPACE_ROOT = %q / %q, want %q", cap.Env["AL_REPO_ROOT"], cap.Env["AL_WORKSPACE_ROOT"], wtDir)
	}
	if cap.Env["AL_SECRET_TOKEN"] != "secret-from-main" {
		t.Fatalf("vscode AL_SECRET_TOKEN = %q, want secret-from-main", cap.Env["AL_SECRET_TOKEN"])
	}
	if _, ok := cap.Env["GIT_DIR"]; ok {
		t.Fatal("GIT_DIR leaked into vscode child env")
	}

	// Run records live in main, NOT worktree.
	if runs, err := os.ReadDir(filepath.Join(mainDir, ".agent-layer", "state", "runs")); err != nil || len(runs) == 0 {
		t.Fatalf("expected run dir in main .agent-layer/state/runs, got %v (%v)", runs, err)
	}
	if _, err := os.Stat(filepath.Join(wtDir, ".agent-layer", "state")); !os.IsNotExist(err) {
		t.Fatal("worktree must not contain .agent-layer/state")
	}

	// Verify quiet flag suppresses the linked-worktree notice.
	stderr.Reset()
	if err := clients.RunNoSyncForWorkspaceWithStderr(roots, "vscode", func(cfg *config.Config) *bool { return cfg.Agents.VSCode.Enabled }, vscode.Launch, true, nil, &stderr); err != nil {
		t.Fatalf("quiet vscode launch failed: %v", err)
	}
	if strings.Contains(stderr.String(), "Linked Git worktree:") {
		t.Fatalf("quiet launch must suppress linked-worktree notice, got %q", stderr.String())
	}
	// Verify inactive worktree config note appears when HasWorktreeConfig is true.
	rootsWithCfg := roots
	rootsWithCfg.HasWorktreeConfig = true
	notice := clients.FormatLinkedWorktreeNotice(rootsWithCfg)
	if !strings.Contains(notice, "inactive .agent-layer/config.toml") {
		t.Fatalf("expected inactive worktree config note in notice, got %q", notice)
	}
	// Verify launch_runner with custom LaunchFunc preserves run info in main.
	var capturedRunDir string
	err = clients.RunNoSyncForWorkspaceWithStderr(roots, "vscode", func(cfg *config.Config) *bool { return cfg.Agents.VSCode.Enabled }, func(project *config.ProjectConfig, runInfo *run.Info, _ []string, _ []string) error {
		capturedRunDir = runInfo.Dir
		return nil
	}, true, nil, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(capturedRunDir, filepath.Join(mainDir, ".agent-layer", "state", "runs")) {
		t.Fatalf("runInfo.Dir = %q, want under main %q", capturedRunDir, mainDir)
	}
}

func TestVSCodeLaunchInLinkedWorktree_ForeignCodexHomeSeedsMainCodex(t *testing.T) {
	cfgTOML := `[approvals]
mode = "all"

[[instructions.local]]
order = 0
selectors = ["00_rules.md"]

[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
local_config_dir = true
[agents.vscode]
enabled = true
[agents.antigravity]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
[agents.muse]
enabled = false

[[mcp.servers]]
id = "ws-tool"
enabled = true
transport = "stdio"
command = "${AL_REPO_ROOT}/tool"
`
	mainDir, wtDir := setupLinkedWorktreeClientRepo(t, cfgTOML)
	// Ensure <main>/.codex does NOT exist yet before first `al vscode` launch.
	_ = os.RemoveAll(filepath.Join(mainDir, ".codex"))

	foreignCodexHome := filepath.Join(t.TempDir(), "foreign-codex-home")
	if err := os.MkdirAll(foreignCodexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", foreignCodexHome)

	stubBin := t.TempDir()
	captureFile := filepath.Join(t.TempDir(), "code-capture.json")
	stubScript := `#!/bin/sh
python3 - "$AL_TEST_CAPTURE" <<'PY'
import json, os, sys
with open(sys.argv[1], "w") as f:
    json.dump({"codex_home": os.environ.get("CODEX_HOME", "")}, f)
PY
`
	if err := os.WriteFile(filepath.Join(stubBin, "code"), []byte(stubScript), 0o755); err != nil { // #nosec G306 -- test stub executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", stubBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AL_TEST_CAPTURE", captureFile)

	roots := projectroot.ProjectRoots{
		ConfigRoot:     mainDir,
		WorkspaceRoot:  wtDir,
		LinkedWorktree: true,
	}
	var stderr bytes.Buffer
	if err := clients.RunForWorkspaceWithStderr(context.Background(), roots, "vscode", func(cfg *config.Config) *bool { return cfg.Agents.VSCode.Enabled }, vscode.Launch, false, nil, "1.6.0", &stderr); err != nil {
		t.Fatalf("first vscode launch in linked worktree with inherited foreign CODEX_HOME failed: %v", err)
	}
	// Because codex CLI is disabled and vscode uses <main>/.codex (which sync just seeded),
	// there must be no spurious trust warning for the unused foreign home.
	if strings.Contains(stderr.String(), foreignCodexHome) {
		t.Fatalf("unexpected trust warning for unused foreign CODEX_HOME on vscode-only launch:\n%s", stderr.String())
	}

	raw, err := os.ReadFile(captureFile) // #nosec G304 -- test-owned capture file.
	if err != nil {
		t.Fatal(err)
	}
	var cap struct {
		CodexHome string `json:"codex_home"`
	}
	if err := json.Unmarshal(raw, &cap); err != nil {
		t.Fatal(err)
	}
	wantMainCodex := filepath.Join(mainDir, ".codex")
	if cap.CodexHome != wantMainCodex {
		t.Fatalf("vscode CODEX_HOME = %q, want %q", cap.CodexHome, wantMainCodex)
	}
	mainCodexCfg, err := os.ReadFile(filepath.Join(wantMainCodex, "config.toml")) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatalf("expected sync to seed %s/config.toml for vscode launch: %v", wantMainCodex, err)
	}
	if !strings.Contains(string(mainCodexCfg), wtDir) || !strings.Contains(string(mainCodexCfg), `trust_level = "trusted"`) {
		t.Fatalf("seeded %s/config.toml missing trusted entry for %s:\n%s", wantMainCodex, wtDir, string(mainCodexCfg))
	}
}

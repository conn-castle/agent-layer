package providertrust

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func init() { testutil.IsolateGit() }

func TestTrustHomeEnvironmentPrecedence(t *testing.T) {
	root := testutil.InitGitRepo(t, t.TempDir())
	process, project := filepath.Join(root, "process"), filepath.Join(root, "project")
	cfg := &config.ProjectConfig{Root: root, Env: map[string]string{"CODEX_HOME": project, "GROK_HOME": project}}
	check := func(wantCodex, wantGrok string, overrides ...string) {
		t.Helper()
		env := append([]string{"HOME=" + root}, overrides...)
		codex := CheckLinkedWorktreeCodexTrust(cfg, env, nil)
		grok := CheckGrokTrust(root, root, env, cfg.Env, config.GrokConfig{})
		require.NotNil(t, codex)
		require.NotNil(t, grok)
		require.Equal(t, wantCodex, codex.CodexHome)
		require.Equal(t, wantGrok, grok.GrokHome)
	}
	check(process, project, "CODEX_HOME="+process)
	check(project, process, "GROK_HOME="+process)
	check(project, project, "CODEX_HOME=", "GROK_HOME=")
	check(project, project, "CODEX_HOME=", "GROK_HOME=", "CODEX_HOME="+process, "GROK_HOME="+process)

	cfg.Env = nil
	codex, grok := filepath.Join(root, ".codex"), filepath.Join(root, ".grok")
	check(codex, grok, "CODEX_HOME=", "GROK_HOME=")
	check(codex, grok)
}

func TestCodexTrustInheritance(t *testing.T) {
	main := testutil.InitGitRepo(t, filepath.Join(t.TempDir(), "main"))
	linked := testutil.AddWorktree(t, main, filepath.Join(t.TempDir(), "linked"), "linked")
	home := testutil.PhysicalPath(t, t.TempDir())
	configPath := filepath.Join(home, "config.toml")
	entry := func(root, level string) string {
		return fmt.Sprintf("[projects.%q]\ntrust_level = %q\n", root, level)
	}
	for _, tc := range []struct {
		name, content, workspace string
		trusted, untrusted       bool
	}{
		{name: "main trusted", content: entry(main, "trusted"), workspace: main, trusted: true},
		{name: "main untrusted", content: entry(main, "untrusted"), workspace: main, untrusted: true},
		{name: "linked inherits main", content: entry(main, "trusted"), workspace: linked, trusted: true},
		{name: "linked overrides main", content: entry(main, "trusted") + entry(linked, "untrusted"), workspace: linked, untrusted: true},
		{name: "inherited distrust needs a new entry", content: entry(main, "untrusted"), workspace: linked},
		{name: "malformed config", content: "[", workspace: linked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(configPath, []byte(tc.content), 0o600))
			project := &config.ProjectConfig{Root: main, WorkspaceRoot: tc.workspace}
			got := CheckLinkedWorktreeCodexTrust(project, []string{"CODEX_HOME=" + home}, nil)
			if tc.trusted {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.untrusted, got.Untrusted)
			require.Equal(t, tc.workspace == main, got.MainCheckout)
			require.Contains(t, got.Fix(), fmt.Sprintf("[projects.%q]", tc.workspace))
			require.Contains(t, got.Fix(), configPath)
		})
	}
}

func TestCodexManagedHome(t *testing.T) {
	main := testutil.InitGitRepo(t, filepath.Join(t.TempDir(), "main"))
	linked := testutil.AddWorktree(t, main, filepath.Join(t.TempDir(), "linked"), "linked")
	enabled := true
	project := &config.ProjectConfig{Root: main, WorkspaceRoot: linked}
	project.Config.Agents.Codex.LocalConfigDir = &enabled
	for _, synced := range []bool{false, true} {
		got := CheckLinkedWorktreeCodexTrust(project, nil, func(string, string) (bool, error) { return synced, nil })
		// The first sync seeds trust, so only a synced worktree can be missing it.
		require.Equal(t, synced, got != nil)
	}

	// VS Code always uses the managed home, even when Codex is redirected.
	foreign := testutil.PhysicalPath(t, t.TempDir())
	agents := project.Config.Agents
	agents.Codex.Enabled, agents.VSCode.Enabled = &enabled, &enabled
	var homes []string
	for _, prereq := range CheckLinkedWorktreeCodexTrustForAgents(main, linked, []string{"CODEX_HOME=" + foreign}, nil, agents) {
		homes = append(homes, prereq.CodexHome)
	}
	require.Equal(t, []string{foreign, filepath.Join(main, ".codex")}, homes)
}

func TestGrokTrustInheritance(t *testing.T) {
	parent, home := testutil.PhysicalPath(t, t.TempDir()), testutil.PhysicalPath(t, t.TempDir())
	root := filepath.Join(parent, "repo")
	require.NoError(t, os.Mkdir(root, 0o700))
	entry := func(folder string, trusted bool) string {
		return fmt.Sprintf("[folders.%q]\ntrusted = %t\n", folder, trusted)
	}
	for _, tc := range []struct {
		name, content      string
		trusted, untrusted bool
	}{
		{name: "trusted", content: entry(root, true), trusted: true},
		{name: "ancestor overrides child", content: entry(parent, true) + entry(root, false), trusted: true},
		{name: "untrusted", content: entry(root, false), untrusted: true},
		{name: "untrusted ancestor", content: entry(parent, false)},
		{name: "malformed store", content: "["},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(home, "trusted_folders.toml"), []byte(tc.content), 0o600))
			got := CheckGrokTrust(root, root, []string{"GROK_HOME=" + home}, nil, config.GrokConfig{})
			require.Equal(t, tc.trusted, got == nil)
			if got != nil {
				require.Equal(t, tc.untrusted, got.Untrusted)
				require.Contains(t, got.Fix(), root)
			}
		})
	}
}

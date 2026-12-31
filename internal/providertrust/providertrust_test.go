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

func TestCodexTrust(t *testing.T) {
	main := testutil.InitGitRepo(t, t.TempDir())
	linked := testutil.AddWorktree(t, main, t.TempDir(), "linked")
	home := testutil.PhysicalPath(t, t.TempDir())
	path := filepath.Join(home, "config.toml")
	check := func(workspace, content, want string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		project := &config.ProjectConfig{Root: main, WorkspaceRoot: workspace}
		got := CheckLinkedWorktreeCodexTrust(project, []string{"CODEX_HOME=" + home}, nil)
		require.Equal(t, want == "trusted", got == nil)
		if got != nil {
			require.Equal(t, want == "untrusted", got.Untrusted)
			require.Equal(t, workspace == main, got.MainCheckout)
			require.Contains(t, got.Fix(), fmt.Sprintf("[projects.%q]", workspace))
			require.Contains(t, got.Fix(), path)
		}
	}
	trusted := fmt.Sprintf("projects.%q.trust_level = 'trusted'\n", main)
	untrusted := fmt.Sprintf("projects.%q.trust_level = 'untrusted'\n", main)
	check(main, trusted, "trusted")
	check(main, untrusted, "untrusted")
	check(linked, trusted, "trusted")
	check(linked, trusted+fmt.Sprintf("projects.%q.trust_level = 'untrusted'", linked), "untrusted")
	check(linked, untrusted, "missing") // Inherited distrust needs a new entry.
	check(linked, "[", "missing")

	// The first sync seeds trust in the managed home.
	project := &config.ProjectConfig{Root: main, WorkspaceRoot: linked}
	agents := &project.Config.Agents
	agents.Codex.LocalConfigDir = new(true)
	for _, synced := range []bool{false, true} {
		got := CheckLinkedWorktreeCodexTrust(project, nil, func(string, string) (bool, error) { return synced, nil })
		require.Equal(t, synced, got != nil)
	}

	// VS Code still uses the managed home when Codex is redirected.
	agents.Codex.Enabled, agents.VSCode.Enabled = new(true), new(true)
	foreign := testutil.PhysicalPath(t, t.TempDir())
	got := CheckLinkedWorktreeCodexTrustForAgents(main, linked, []string{"CODEX_HOME=" + foreign}, nil, *agents)
	require.Len(t, got, 2)
	require.Equal(t, foreign, got[0].CodexHome)
	require.Equal(t, filepath.Join(main, ".codex"), got[1].CodexHome)
}

func TestGrokTrustInheritance(t *testing.T) {
	home := testutil.PhysicalPath(t, t.TempDir())
	root := testutil.PhysicalPath(t, t.TempDir())
	check := func(content, want string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(home, "trusted_folders.toml"), []byte(content), 0o600))
		got := CheckGrokTrust(root, root, []string{"GROK_HOME=" + home}, nil, config.GrokConfig{})
		require.Equal(t, want == "trusted", got == nil)
		if got != nil {
			require.Equal(t, want == "untrusted", got.Untrusted)
			require.Contains(t, got.Fix(), root)
		}
	}
	parent := fmt.Sprintf("folders.%q.trusted = ", filepath.Dir(root))
	child := fmt.Sprintf("folders.%q.trusted = ", root)
	check(child+"true", "trusted")
	check(parent+"true\n"+child+"false", "trusted")
	check(child+"false", "untrusted")
	check(parent+"false", "missing")
	check("[", "missing")
}

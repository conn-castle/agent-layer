package providertrust

import (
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

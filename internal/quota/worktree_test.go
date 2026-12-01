package quota

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestCodexQuota_LinkedWorktreeLiveAgentSpecificOverlay(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	wtDir := testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "quota-wt")

	userHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(userHome, ".codex"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userHome, ".codex", "config.toml"), []byte("[projects.\""+wtDir+"\"]\ntrust_level = \"trusted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	project := &config.ProjectConfig{
		Root: mainDir, WorkspaceRoot: wtDir,
		Env: map[string]string{config.BuiltinRepoRootEnvVar: wtDir},
		Config: config.Config{Agents: config.AgentsConfig{Codex: config.CodexConfig{
			Enabled: testutil.BoolPtr(true), LocalConfigDir: testutil.BoolPtr(false),
			AgentSpecific: map[string]any{"forced_login_method": "api"},
		}}},
	}
	if _, fail := loadCredential(context.Background(), Request{Project: project, WorkDir: wtDir, Env: []string{"HOME=" + userHome}}, Source{Agent: agentCodex}); fail.status != statusNonSubscription || fail.reason != reasonAPIKey {
		t.Fatalf("before sync: got (%q, %q), want (non_subscription, api_key)", fail.status, fail.reason)
	}
}

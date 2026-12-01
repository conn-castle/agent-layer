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

	project := &config.ProjectConfig{
		Root: mainDir, WorkspaceRoot: wtDir,
		Env: map[string]string{config.BuiltinRepoRootEnvVar: wtDir},
		Config: config.Config{Agents: config.AgentsConfig{Codex: config.CodexConfig{
			Enabled: testutil.BoolPtr(true), LocalConfigDir: testutil.BoolPtr(false),
			AgentSpecific: map[string]any{"forced_login_method": "api"},
		}}},
	}
	trust := func(dir, level string) string {
		return "[projects.\"" + dir + "\"]\ntrust_level = \"" + level + "\"\n"
	}
	// The overlay applies exactly when the selected home trusts the worktree,
	// including through main's entry, which the linked-worktree trust check
	// accepts. A closer explicit untrusted entry still wins.
	for _, tc := range []struct {
		name, nativeConfig string
		wantOverlay        bool
	}{
		{"worktree trusted", trust(wtDir, "trusted"), true},
		{"only main trusted", trust(mainDir, "trusted"), true},
		{"main trusted but worktree untrusted", trust(mainDir, "trusted") + trust(wtDir, "untrusted"), false},
		{"nothing trusted", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userHome := t.TempDir()
			if err := os.MkdirAll(filepath.Join(userHome, ".codex"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(userHome, ".codex", "config.toml"), []byte(tc.nativeConfig), 0o600); err != nil {
				t.Fatal(err)
			}
			_, fail := loadCredential(context.Background(), Request{Project: project, WorkDir: wtDir, Env: []string{"HOME=" + userHome}}, Source{Agent: agentCodex})
			if got := fail.status == statusNonSubscription && fail.reason == reasonAPIKey; got != tc.wantOverlay {
				t.Fatalf("forced_login_method overlay applied = %t, want %t (status %q, reason %q)", got, tc.wantOverlay, fail.status, fail.reason)
			}
		})
	}
}

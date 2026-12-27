package providerauth

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestCodexLinkedWorktreeLiveAgentSpecificOverlay(t *testing.T) {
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
	nestedRepo := testutil.InitGitRepo(t, filepath.Join(wtDir, "nested-repo"))
	if err := os.MkdirAll(filepath.Join(nestedRepo, ".codex"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedRepo, ".codex", "config.toml"), []byte("forced_login_method = \"api\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nestedProject := &config.ProjectConfig{
		Root: mainDir, WorkspaceRoot: wtDir,
		Env:    map[string]string{config.BuiltinRepoRootEnvVar: wtDir},
		Config: config.Config{Agents: config.AgentsConfig{Codex: config.CodexConfig{Enabled: testutil.BoolPtr(true), LocalConfigDir: testutil.BoolPtr(false)}}},
	}
	mainAlias := filepath.Join(base, "main-alias")
	mainAliasB := filepath.Join(base, "main-alias-b")
	wtAlias := filepath.Join(base, "wt-alias")
	for link, target := range map[string]string{mainAlias: mainDir, mainAliasB: mainDir, wtAlias: wtDir} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	trust := func(dir, level string) string {
		return "[projects.\"" + dir + "\"]\ntrust_level = \"" + level + "\"\n"
	}
	// The overlay applies exactly when the selected home trusts the worktree,
	// including through main's entry (or a symlink alias to main), which the
	// linked-worktree trust check accepts. Closer explicit entries win, and an
	// independent Git repository nested inside the worktree does not inherit
	// outer main-checkout trust.
	for _, tc := range []struct {
		name, workDir, nativeConfig string
		proj                        *config.ProjectConfig
		wantOverlay                 bool
	}{
		{"worktree trusted", wtDir, trust(wtDir, "trusted"), project, true},
		{"only main trusted", wtDir, trust(mainDir, "trusted"), project, true},
		{"only main symlink alias trusted", wtDir, trust(mainAlias, "trusted"), project, true},
		{"main alias trusted but worktree untrusted", wtDir, trust(mainAlias, "trusted") + trust(wtDir, "untrusted"), project, false},
		{"main alias trusted but worktree alias untrusted", wtDir, trust(mainAlias, "trusted") + trust(wtAlias, "untrusted"), project, false},
		{"conflicting main aliases untrusted wins", wtDir, trust(mainAlias, "trusted") + trust(mainAliasB, "untrusted"), project, false},
		{"main trusted but worktree untrusted", wtDir, trust(mainDir, "trusted") + trust(wtDir, "untrusted"), project, false},
		{"nothing trusted", wtDir, "", project, false},
		{"nested repo with only main trusted", nestedRepo, trust(mainDir, "trusted"), nestedProject, false},
		{"nested repo explicitly trusted", nestedRepo, trust(mainDir, "trusted") + trust(nestedRepo, "trusted"), nestedProject, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userHome := t.TempDir()
			if err := os.MkdirAll(filepath.Join(userHome, ".codex"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(userHome, ".codex", "config.toml"), []byte(tc.nativeConfig), 0o600); err != nil {
				t.Fatal(err)
			}
			_, fail := testCredentialHost(t, nil).load(context.Background(), Request{Agent: agentCodex, Project: tc.proj, WorkDir: tc.workDir, Env: []string{"HOME=" + userHome}})
			if got := fail.Status == StatusNonSubscription && fail.Reason == ReasonAPIKey; got != tc.wantOverlay {
				t.Fatalf("forced_login_method applied = %t, want %t (status %q, reason %q)", got, tc.wantOverlay, fail.Status, fail.Reason)
			}
		})
	}
}

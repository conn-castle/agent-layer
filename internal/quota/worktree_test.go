package quota

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func runGitQuota(t *testing.T, dir string, args ...string) {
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

func TestCodexQuota_LinkedWorktreeLiveAgentSpecificOverlay(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	runGitQuota(t, mainDir, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitQuota(t, mainDir, "add", "README.md")
	runGitQuota(t, mainDir, "commit", "--quiet", "-m", "init")

	wtDir := filepath.Join(base, "wt")
	runGitQuota(t, mainDir, "worktree", "add", "--quiet", "-b", "quota-wt", wtDir)
	mainDir = testutil.PhysicalPath(t, mainDir)
	wtDir = testutil.PhysicalPath(t, wtDir)

	// User-level Codex home (local_config_dir = false) trusts wtDir.
	userHome := t.TempDir()
	codexUserHome := filepath.Join(userHome, ".codex")
	if err := os.MkdirAll(codexUserHome, 0o750); err != nil {
		t.Fatal(err)
	}
	userConfig := "[projects.\"" + wtDir + "\"]\ntrust_level = \"trusted\"\n"
	if err := os.WriteFile(filepath.Join(codexUserHome, "config.toml"), []byte(userConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	project := &config.ProjectConfig{
		Root:          mainDir,
		WorkspaceRoot: wtDir,
		Env:           map[string]string{config.BuiltinRepoRootEnvVar: wtDir},
		Config: config.Config{
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Enabled:        testutil.BoolPtr(true),
					LocalConfigDir: testutil.BoolPtr(false),
					AgentSpecific: map[string]any{
						"forced_login_method": "api",
					},
				},
			},
		},
	}

	// Case 1: BEFORE `al sync` (no <wt>/.codex/config.toml exists yet).
	// Live main agents.codex.agent_specific (forced_login_method = "api") must
	// overlay onto the trusted worktree project layer and report non-subscription API key mode!
	_, failBeforeSync := loadCredential(context.Background(), Request{
		Project: project,
		WorkDir: wtDir,
		Env:     []string{"HOME=" + userHome},
	}, Source{Agent: agentCodex})
	if failBeforeSync.status != statusNonSubscription || failBeforeSync.reason != reasonAPIKey {
		t.Fatalf("before sync: got status=%q reason=%q, want non_subscription / api_key", failBeforeSync.status, failBeforeSync.reason)
	}

	// Case 2: AGAINST a stale <wt>/.codex/config.toml that still says forced_login_method = "chatgpt".
	if err := os.MkdirAll(filepath.Join(wtDir, ".codex"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".codex", "config.toml"), []byte("forced_login_method = \"chatgpt\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, failStaleDisk := loadCredential(context.Background(), Request{
		Project: project,
		WorkDir: wtDir,
		Env:     []string{"HOME=" + userHome},
	}, Source{Agent: agentCodex})
	if failStaleDisk.status != statusNonSubscription || failStaleDisk.reason != reasonAPIKey {
		t.Fatalf("against stale <wt>/.codex/config.toml: got status=%q reason=%q, want non_subscription / api_key", failStaleDisk.status, failStaleDisk.reason)
	}
}

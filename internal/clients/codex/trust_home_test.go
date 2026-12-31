package codex

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/providertrust"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// The linked-worktree trust check must read the config.toml of the home the
// launcher hands to native Codex; any other home makes the check meaningless.
func TestLinkedWorktreeTrustCheckInspectsLauncherHome(t *testing.T) {
	base := testutil.PhysicalPath(t, t.TempDir())
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	wtDir := testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "trust-home")
	pkgDir := filepath.Join(wtDir, "pkg")
	pkgHome := filepath.Join(pkgDir, HomeDirName)
	if err := os.MkdirAll(pkgHome, 0o700); err != nil {
		t.Fatal(err)
	}
	userHome := filepath.Join(base, "user")
	realParent := filepath.Join(base, "real-parent")
	for _, dir := range []string{userHome, realParent} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	aliasParent := filepath.Join(base, "alias-parent")
	if err := os.Symlink(realParent, aliasParent); err != nil {
		t.Fatal(err)
	}
	mainHome := filepath.Join(mainDir, HomeDirName)
	defaultHome := filepath.Join(userHome, HomeDirName)

	check := func(env []string, cfg config.CodexConfig) *providertrust.CodexTrustPrerequisite {
		project := &config.ProjectConfig{Root: mainDir, WorkspaceRoot: wtDir}
		project.Config.Agents.Codex = cfg
		return providertrust.CheckLinkedWorktreeCodexTrust(project, env, sync.IsLinkedWorktreeSynced)
	}

	for _, tc := range []struct {
		name, cwd, codexHome string
		local                bool
		want                 string
	}{
		{"caller-local subdirectory home", pkgDir, ".codex", true, pkgHome},
		{"caller-local subdirectory home without local config", pkgDir, ".codex", false, pkgHome},
		{"worktree shorthand selects main", wtDir, ".codex", true, mainHome},
		{"worktree shorthand is cleared without local config", wtDir, ".codex", false, defaultHome},
		{"missing home below a symlinked parent", wtDir, filepath.Join(aliasParent, "codex-home"), true, filepath.Join(realParent, "codex-home")},
		{"unset selects main", wtDir, "", true, mainHome},
		{"unset selects the user home", wtDir, "", false, defaultHome},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.CodexConfig{Enabled: testutil.BoolPtr(true), LocalConfigDir: testutil.BoolPtr(tc.local)}
			env := []string{"HOME=" + userHome}
			if tc.codexHome != "" {
				env = append(env, "CODEX_HOME="+tc.codexHome)
			}
			testutil.WithWorkingDir(t, tc.cwd, func() {
				launched, ok := clients.GetEnv(ConfigureEnvironmentForWorkspace(mainDir, wtDir, append([]string{}, env...), cfg, nil), "CODEX_HOME")
				if !ok || launched == "" {
					launched = defaultHome
				}
				if !providerhome.SamePath(launched, tc.want) {
					t.Fatalf("launcher CODEX_HOME = %q, want %q", launched, tc.want)
				}
				// No home trusts the worktree yet, so the check names the home it read,
				// except main's managed home, which sync seeds before first launch.
				prereq := check(env, cfg)
				if tc.local && tc.want == mainHome {
					if prereq != nil {
						t.Fatalf("unsynced worktree with managed home reported %+v", prereq)
					}
				} else if prereq == nil || prereq.CodexHome != tc.want {
					t.Fatalf("trust check inspected %+v, want home %q", prereq, tc.want)
				}
			})
		})
	}

	// Trust recorded in main's home must not admit a launch that uses the
	// caller-local home, and trust in the caller-local home must be honored.
	trusted := []byte("[projects.\"" + wtDir + "\"]\ntrust_level = \"trusted\"\n")
	cfg := config.CodexConfig{Enabled: testutil.BoolPtr(true), LocalConfigDir: testutil.BoolPtr(true)}
	env := []string{"HOME=" + userHome, "CODEX_HOME=.codex"}
	if err := os.Mkdir(mainHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainHome, "config.toml"), trusted, 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.WithWorkingDir(t, pkgDir, func() {
		if prereq := check(env, cfg); prereq == nil || prereq.CodexHome != pkgHome {
			t.Fatalf("untrusted caller-local home was admitted through main's trust: %+v", prereq)
		}
		if err := os.WriteFile(filepath.Join(pkgHome, "config.toml"), trusted, 0o600); err != nil {
			t.Fatal(err)
		}
		if prereq := check(env, cfg); prereq != nil {
			t.Fatalf("trusted caller-local home was rejected: %+v", prereq)
		}
	})
}

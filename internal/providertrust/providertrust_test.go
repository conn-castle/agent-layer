package providertrust

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestCheckLinkedWorktreeCodexTrust(t *testing.T) {
	t.Parallel()
	base := testutil.PhysicalPath(t, t.TempDir())
	main := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	wt := testutil.AddWorktree(t, main, filepath.Join(base, "wt"), "trust")
	external := filepath.Join(base, "external")
	on := testutil.BoolPtr(true)
	agents := config.AgentsConfig{Codex: config.CodexConfig{Enabled: on, LocalConfigDir: on}, VSCode: config.EnableOnlyConfig{Enabled: on}}
	managedConfig := filepath.Join(main, ".codex", "config.toml")
	externalConfig := filepath.Join(external, "config.toml")

	// Each check must leave both checkouts and every Codex home unchanged.
	check := func(name, codexHome string, wantDispatch string, wantAgents ...string) {
		t.Helper()
		env := []string{"HOME=" + base, "CODEX_HOME=" + codexHome}
		before := testutil.SnapshotEvidence(t, base)
		prereq := CheckLinkedWorktreeCodexTrust(main, wt, env, nil, agents.Codex)
		var gotAgents []string
		for _, p := range CheckLinkedWorktreeCodexTrustForAgents(main, wt, env, nil, agents) {
			gotAgents = append(gotAgents, p.ConfigPath)
		}
		require.Equal(t, before, testutil.SnapshotEvidence(t, base), name)
		var gotDispatch string
		if prereq != nil {
			gotDispatch = prereq.ConfigPath
		}
		require.Equal(t, wantDispatch, gotDispatch, name)
		require.Equal(t, wantAgents, gotAgents, name)
	}

	check("first sync will seed the managed home", "", "", managedConfig)
	check("VS Code uses the managed home beside a foreign one", external, externalConfig, externalConfig, managedConfig)

	for _, dir := range []string{"working", "cache"} {
		shared := filepath.Join(main, ".agent-layer", dir)
		require.NoError(t, os.MkdirAll(shared, 0o700))
		require.NoError(t, os.MkdirAll(filepath.Join(wt, ".agent-layer"), 0o700))
		require.NoError(t, os.Symlink(shared, filepath.Join(wt, ".agent-layer", dir)))
	}
	require.NoError(t, os.WriteFile(filepath.Join(wt, "AGENTS.md"), nil, 0o600))
	check("a synced worktree must be trusted", "", managedConfig, managedConfig)

	require.NoError(t, os.Mkdir(filepath.Dir(managedConfig), 0o700))
	require.NoError(t, os.WriteFile(managedConfig, fmt.Appendf(nil, "[projects.%q]\ntrust_level = \"trusted\"\n", main), 0o600))
	check("trust is inherited from the main checkout", "", "")
}

func TestCheckGrokTrust(t *testing.T) {
	t.Parallel()
	trueVal := true
	// Every check must leave the workspace and its Grok home unchanged.
	check := func(t *testing.T, root string, env []string, cfg config.GrokConfig, dirs ...string) *GrokTrustPrerequisite {
		t.Helper()
		before := testutil.SnapshotEvidence(t, dirs...)
		got := CheckGrokTrust(root, root, env, nil, cfg)
		require.Equal(t, before, testutil.SnapshotEvidence(t, dirs...))
		return got
	}

	t.Run("shared home supports ancestor inheritance and explicit untrusted", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "repo")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		home := t.TempDir()
		env := []string{"HOME=" + home}
		if got := check(t, root, env, config.GrokConfig{}, parent, home); got == nil || got.Untrusted || got.ManagedMainHome {
			t.Fatalf("missing trust file: got %+v", got)
		}
		trustPath := filepath.Join(home, ".grok", "trusted_folders.toml")
		if err := os.MkdirAll(filepath.Dir(trustPath), 0o700); err != nil {
			t.Fatal(err)
		}
		// Ancestor trusted covers child folder.
		if err := os.WriteFile(trustPath, []byte(fmt.Sprintf("[folders.%q]\ntrusted = true\n", cleanTrustPath(parent))), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := check(t, root, env, config.GrokConfig{}, parent, home); got != nil {
			t.Fatalf("trusted ancestor: got %+v, want nil", got)
		}
		// Ancestor untrusted must not misattribute explicit untrusted to child.
		if err := os.WriteFile(trustPath, []byte(fmt.Sprintf("[folders.%q]\ntrusted = false\n", cleanTrustPath(parent))), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := check(t, root, env, config.GrokConfig{}, parent, home); got == nil || got.Untrusted || got.ManagedMainHome {
			t.Fatalf("untrusted ancestor: got %+v, want missing-trust prereq", got)
		}
		// Explicit child untrusted is reported as untrusted.
		if err := os.WriteFile(trustPath, []byte(fmt.Sprintf("[folders.%q]\ntrusted = false\n", cleanTrustPath(root))), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := check(t, root, env, config.GrokConfig{}, parent, home); got == nil || !got.Untrusted || got.ManagedMainHome {
			t.Fatalf("untrusted repo: got %+v", got)
		}
	})

	t.Run("managed local home reports missing seed and explicit untrusted", func(t *testing.T) {
		root := t.TempDir()
		cfg := config.GrokConfig{LocalConfigDir: &trueVal}
		if got := check(t, root, nil, cfg, root); got == nil || got.Untrusted || !got.ManagedMainHome || !strings.Contains(got.Fix(), "al sync") {
			t.Fatalf("managed missing trust: got %+v", got)
		}
		trustPath := filepath.Join(root, ".grok-config", "trusted_folders.toml")
		if err := os.MkdirAll(filepath.Dir(trustPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(trustPath, []byte(fmt.Sprintf("[folders.%q]\ntrusted = false\n", cleanTrustPath(root))), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := check(t, root, nil, cfg, root); got == nil || !got.Untrusted || !got.ManagedMainHome {
			t.Fatalf("managed untrusted repo: got %+v", got)
		}
	})
}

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

func writeTrust(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// The checked home must be the one a launch gets from the process and project
// environments.
func TestTrustHomeEnvironmentPrecedence(t *testing.T) {
	base := testutil.PhysicalPath(t, t.TempDir())
	repo := testutil.InitGitRepo(t, filepath.Join(base, "repo"))
	process, project := filepath.Join(base, "process"), filepath.Join(base, "project")
	off := testutil.BoolPtr(false)
	for _, tc := range []struct {
		name       string
		env        []string // %s is the provider's home variable.
		projectEnv string
		want       string // Empty means the provider's default user home.
	}{
		{"process wins", []string{"%s=" + process}, project, process},
		{"project fills unset", nil, project, project},
		{"project fills empty", []string{"%s="}, project, project},
		{"first duplicate decides", []string{"%s=", "%s=" + process}, project, project},
		{"empty means default", []string{"%s="}, "", ""},
		{"unset means default", nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := func(key string) ([]string, map[string]string) {
				env := []string{"HOME=" + base}
				for _, entry := range tc.env {
					env = append(env, fmt.Sprintf(entry, key))
				}
				return env, map[string]string{key: tc.projectEnv}
			}
			want := func(name string) string {
				if tc.want == "" {
					return filepath.Join(base, name)
				}
				return tc.want
			}
			env, projectEnv := inputs("CODEX_HOME")
			cfg := &config.ProjectConfig{Root: repo, Env: projectEnv}
			cfg.Config.Agents.Codex.LocalConfigDir = off
			codex := CheckLinkedWorktreeCodexTrust(cfg, env, nil)
			require.NotNil(t, codex)
			require.Equal(t, want(".codex"), codex.CodexHome)

			env, projectEnv = inputs("GROK_HOME")
			grok := CheckGrokTrust(repo, repo, env, projectEnv, config.GrokConfig{LocalConfigDir: off})
			require.NotNil(t, grok)
			require.Equal(t, want(".grok"), grok.GrokHome)
		})
	}
}

func TestCodexTrustInheritance(t *testing.T) {
	base := testutil.PhysicalPath(t, t.TempDir())
	main := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	wt := testutil.AddWorktree(t, main, filepath.Join(base, "wt"), "wt")
	home := filepath.Join(base, "home")
	entry := func(path, level string) string {
		return fmt.Sprintf("[projects.%q]\ntrust_level = %q\n", path, level)
	}
	agents := config.AgentsConfig{Codex: config.CodexConfig{Enabled: testutil.BoolPtr(true)}}
	for _, tc := range []struct {
		name, content      string
		trusted, untrusted bool
	}{
		{name: "no entry"},
		{name: "malformed config", content: "["},
		{name: "worktree trusted", content: entry(wt, "trusted"), trusted: true},
		{name: "inherited from main", content: entry(main, "trusted"), trusted: true},
		{name: "worktree entry overrides main", content: entry(main, "trusted") + entry(wt, "untrusted"), untrusted: true},
		{name: "inherited distrust needs a new entry", content: entry(main, "untrusted")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeTrust(t, filepath.Join(home, "config.toml"), tc.content)
			got := CheckLinkedWorktreeCodexTrustForAgents(main, wt, []string{"CODEX_HOME=" + home}, nil, agents)
			if tc.trusted {
				require.Empty(t, got)
				return
			}
			require.Len(t, got, 1)
			require.Equal(t, tc.untrusted, got[0].Untrusted)
			require.Contains(t, got[0].Fix(), wt)
		})
	}
}

func TestCheckGrokTrust(t *testing.T) {
	parent := testutil.PhysicalPath(t, t.TempDir())
	root, home := filepath.Join(parent, "repo"), filepath.Join(parent, "home")
	require.NoError(t, os.Mkdir(root, 0o700))
	entry := func(path string, trusted bool) string {
		return fmt.Sprintf("[folders.%q]\ntrusted = %t\n", path, trusted)
	}
	for _, managed := range []bool{false, true} {
		trustPath := filepath.Join(home, ".grok", "trusted_folders.toml")
		if managed {
			trustPath = filepath.Join(root, ".grok-config", "trusted_folders.toml")
		}
		for _, tc := range []struct {
			name, content      string
			trusted, untrusted bool
		}{
			{name: "missing file"},
			{name: "malformed file", content: "["},
			{name: "trusted ancestor wins", content: entry(parent, true) + entry(root, false), trusted: true},
			{name: "untrusted ancestor is not blamed on the folder", content: entry(parent, false)},
			{name: "untrusted folder", content: entry(root, false), untrusted: true},
		} {
			t.Run(fmt.Sprintf("%s/managed=%t", tc.name, managed), func(t *testing.T) {
				if tc.content != "" {
					writeTrust(t, trustPath, tc.content)
				}
				before := testutil.SnapshotEvidence(t, parent)
				got := CheckGrokTrust(root, root, []string{"HOME=" + home}, nil, config.GrokConfig{LocalConfigDir: &managed})
				require.Equal(t, before, testutil.SnapshotEvidence(t, parent), "the check must be read-only")
				if tc.trusted {
					require.Nil(t, got)
					return
				}
				require.NotNil(t, got)
				require.Equal(t, trustPath, got.TrustPath)
				require.Equal(t, managed, got.ManagedMainHome)
				require.Equal(t, tc.untrusted, got.Untrusted)
				require.Equal(t, managed, strings.Contains(got.Fix(), "al sync"))
			})
		}
	}
}

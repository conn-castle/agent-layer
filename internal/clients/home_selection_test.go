package clients_test

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/clients/muse"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

type homeProvider struct {
	key, name string
	configure func(string, []string, bool, io.Writer) []string
}

var claudeCodexHomes = []homeProvider{
	{"CODEX_HOME", ".codex", func(root string, env []string, enabled bool, warning io.Writer) []string {
		return codex.ConfigureEnvironmentForWorkspace(root, root, env, config.CodexConfig{LocalConfigDir: &enabled}, warning)
	}},
	{"CLAUDE_CONFIG_DIR", ".claude-config", func(root string, env []string, enabled bool, warning io.Writer) []string {
		return claude.ConfigureEnvironmentForWorkspace(root, root, env, config.ClaudeConfig{LocalConfigDir: &enabled}, warning)
	}},
}

func TestDanglingCallerHomeShorthand(t *testing.T) {
	providers := slices.Concat(claudeCodexHomes, []homeProvider{
		{"GROK_HOME", ".grok-config", func(root string, env []string, enabled bool, warning io.Writer) []string {
			return grok.ConfigureEnvironmentForWorkspace(root, root, env, config.GrokConfig{LocalConfigDir: &enabled}, warning)
		}},
		{muse.EnvSessionsDir, ".muse-data/muse/sessions", func(root string, env []string, enabled bool, warning io.Writer) []string {
			project := &config.ProjectConfig{Root: root}
			project.Config.Agents.Muse.LocalConfigDir = &enabled
			out, err := muse.ConfigureEnvironment(project, env, warning)
			if err != nil {
				t.Error(err)
			}
			return out
		}},
	})
	for _, provider := range providers {
		for _, enabled := range []bool{true, false} {
			for _, spelling := range []struct{ value, suffix string }{
				{"%s", "%s"},
				{"./%s", "%s"},
				{"%s/", "%s"},
				{".//%s", "%s"},
				{"%s/.", "%s/."},
				{"././/%s//././", "%s/./."},
			} {
				value := fmt.Sprintf(spelling.value, provider.name)
				t.Run(fmt.Sprintf("%s/enabled=%t/%s", provider.key, enabled, value), func(t *testing.T) {
					root := t.TempDir()
					caller := filepath.Join(root, "caller")
					if err := os.MkdirAll(filepath.Join(caller, filepath.Dir(provider.name)), 0o700); err != nil {
						t.Fatal(err)
					}
					target := filepath.Join(root, "missing-home")
					entry := filepath.Join(caller, provider.name)
					if err := os.Symlink(target, entry); err != nil {
						t.Fatal(err)
					}
					physicalCaller, err := filepath.EvalSymlinks(caller)
					if err != nil {
						t.Fatal(err)
					}
					t.Chdir(caller)
					var warning strings.Builder
					env := provider.configure(root, []string{provider.key + "=" + value}, enabled, &warning)
					got, present := clients.GetEnv(env, provider.key)
					// Keep unresolved dot components after the dangling link; they
					// must not cause selection of the repository home instead.
					want := physicalCaller + "/" + fmt.Sprintf(spelling.suffix, provider.name)
					if !present || got != want {
						t.Fatalf("home=%q (present=%t), want %q", got, present, want)
					}
					if (warning.Len() > 0) != enabled {
						t.Fatalf("warning=%q, enabled=%t", warning.String(), enabled)
					}
					if provider.key == "CODEX_HOME" {
						if err := codex.EnsureSelectedHome(root, env, config.CodexConfig{LocalConfigDir: &enabled}); err != nil {
							t.Fatal(err)
						}
					}
					if provider.key == "GROK_HOME" {
						if err := grok.EnsureSelectedHome(root, env, config.GrokConfig{LocalConfigDir: &enabled}); err != nil {
							t.Fatal(err)
						}
					}
					if link, err := os.Readlink(entry); err != nil || link != target {
						t.Fatalf("caller home symlink changed: target=%q err=%v", link, err)
					}
					topDir, _, _ := strings.Cut(provider.name, "/")
					for _, path := range []string{target, filepath.Join(root, topDir)} {
						if _, err := os.Lstat(path); !os.IsNotExist(err) {
							t.Fatalf("unselected home %q was created: %v", path, err)
						}
					}
				})
			}
		}
	}
}

func TestHomeSelectionPhysicalPathsAndDisabledCleanup(t *testing.T) {
	for _, provider := range claudeCodexHomes {
		t.Run(provider.key, func(t *testing.T) {
			name := provider.name
			prefix := provider.key + "="
			root := t.TempDir()
			outside := t.TempDir()
			if err := os.Mkdir(filepath.Join(outside, "child"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, "child"), filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(root, alias); err != nil {
				t.Fatal(err)
			}
			t.Chdir(root)
			for _, enabled := range []bool{true, false} {
				for _, tc := range []struct {
					value string
					local bool
				}{
					{filepath.Join(root, name), true},
					{name, true},
					{filepath.Join(alias, name), true},
					{"link/../" + name, false},
					{filepath.Join(outside, name), false},
				} {
					var warning strings.Builder
					env := provider.configure(root, []string{prefix + tc.value, prefix + filepath.Join(t.TempDir(), "second-home")}, enabled, &warning)
					got, present := clients.GetEnv(env, provider.key)
					count := 0
					for _, entry := range env {
						if strings.HasPrefix(entry, prefix) {
							count++
						}
					}
					wantCount := 1
					if !enabled && tc.local {
						wantCount = 0
					}
					if count != wantCount {
						t.Fatalf("provider home entries=%d, want %d: %v", count, wantCount, env)
					}
					if !enabled && tc.local {
						if present {
							t.Fatalf("disabled config retained project home %q", got)
						}
					} else {
						if !present || !filepath.IsAbs(got) {
							t.Fatalf("home %q was not absolute: %q", tc.value, got)
						}
						want := filepath.Join(root, name)
						if !tc.local {
							want = filepath.Join(outside, name)
						}
						if !providerhome.SamePath(got, want) {
							t.Fatalf("home %q became %q, want %q", tc.value, got, want)
						}
					}
					if (warning.Len() > 0) != (enabled && !tc.local) {
						t.Fatalf("home %q enabled=%t warning=%q", tc.value, enabled, warning.String())
					}
				}
			}
		})
	}
}

func TestSubfolderHomeFallbackAndPhysicalOverrides(t *testing.T) {
	for _, provider := range claudeCodexHomes {
		name := provider.name
		linkPath, subPath := "link/../"+name, "sub/../"+name
		for _, enabled := range []bool{true, false} {
			for _, callerHomeExists := range []bool{false, true} {
				for _, value := range []string{
					name, "./" + name, "././" + name, name + "/", "./" + name + "/",
					".//" + name, name + "/.", "././/" + name + "//././", linkPath, subPath,
				} {
					t.Run(fmt.Sprintf("%s/enabled=%t/existing=%t/%s", provider.key, enabled, callerHomeExists, value), func(t *testing.T) {
						root := t.TempDir()
						t.Setenv("HOME", t.TempDir())
						caller := filepath.Join(root, "sub")
						outside := t.TempDir()
						for _, dir := range []string{caller, filepath.Join(caller, "sub"), filepath.Join(outside, "child"), filepath.Join(outside, name)} {
							if err := os.Mkdir(dir, 0o700); err != nil {
								t.Fatal(err)
							}
						}
						if callerHomeExists {
							if err := os.Mkdir(filepath.Join(caller, name), 0o700); err != nil {
								t.Fatal(err)
							}
						}
						if err := os.Symlink(filepath.Join(outside, "child"), filepath.Join(caller, "link")); err != nil {
							t.Fatal(err)
						}
						t.Chdir(caller)

						var warning strings.Builder
						env := provider.configure(root, []string{provider.key + "=" + value}, enabled, &warning)
						projectHome := value != linkPath && value != subPath && !callerHomeExists
						want := filepath.Join(root, name)
						if !projectHome {
							want = filepath.Join(testutil.PhysicalPath(t, caller), name)
						}
						if value == linkPath {
							want = filepath.Join(testutil.PhysicalPath(t, outside), name)
						}
						got, present := clients.GetEnv(env, provider.key)
						if !enabled && projectHome {
							if present {
								t.Fatalf("disabled project home retained as %q", got)
							}
						} else if !present || got != want {
							t.Fatalf("home=%q, want %q (present=%t)", got, want, present)
						}
						if (warning.Len() > 0) != (enabled && !projectHome) {
							t.Fatalf("warning=%q", warning.String())
						}
						if !projectHome && (callerHomeExists || value == linkPath) {
							selected, err := os.Stat(got)
							if err != nil {
								t.Fatal(err)
							}
							original, err := os.Stat(value)
							if err != nil || !os.SameFile(selected, original) {
								t.Fatalf("home %q changed filesystem selection: %v", got, err)
							}
						}
						if provider.key == "CODEX_HOME" {
							if err := codex.EnsureSelectedHome(root, env, config.CodexConfig{LocalConfigDir: &enabled}); err != nil {
								t.Fatal(err)
							}
							info, err := os.Stat(filepath.Join(root, name))
							if enabled && projectHome {
								if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
									t.Fatalf("project home=%v err=%v", info, err)
								}
							} else if !os.IsNotExist(err) {
								t.Fatalf("unselected project home was created: %v", err)
							}
						}
					})
				}
			}
		}
	}
}

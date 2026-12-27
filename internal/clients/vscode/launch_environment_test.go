package vscode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestLaunchAppliesOnlyProviderOwnedEnvironmentChanges(t *testing.T) {
	for _, test := range []struct {
		name             string
		vscodeEnabled    bool
		codexLocal       bool
		claudeEnabled    bool
		claudeLocal      bool
		grokEnabled      bool
		grokLocal        bool
		inherited        func(string) map[string]string
		want             func(string) map[string]string
		absent           []string
		wantGrokHome0700 bool
		wantCodexHome    bool
		callerHomes      bool
		relativeHomes    bool
		rootAlias        bool
		linkedWorktree   bool
	}{
		{
			name:          "enabled providers receive repository homes",
			vscodeEnabled: true, codexLocal: true, claudeEnabled: true, claudeLocal: true, grokEnabled: true, grokLocal: true,
			inherited: func(string) map[string]string {
				return map[string]string{"CODEX_HOME": "/outside/codex", "CLAUDE_CONFIG_DIR": "/outside/claude", "GROK_HOME": "/outside/grok"}
			},
			want: func(root string) map[string]string {
				return map[string]string{
					"CODEX_HOME":        filepath.Join(root, ".codex"),
					"CLAUDE_CONFIG_DIR": filepath.Join(root, ".claude-config"),
					"GROK_HOME":         filepath.Join(root, ".grok-config"),
				}
			},
			wantGrokHome0700: true,
		},
		{
			name:          "disabled providers clear only stale repository homes",
			vscodeEnabled: true,
			inherited: func(root string) map[string]string {
				return map[string]string{
					"CODEX_HOME":        "/outside/codex",
					"CLAUDE_CONFIG_DIR": filepath.Join(root, ".claude-config"),
					"GROK_HOME":         filepath.Join(root, ".grok-config"),
				}
			},
			want:   func(string) map[string]string { return map[string]string{"CODEX_HOME": "/outside/codex"} },
			absent: []string{"CLAUDE_CONFIG_DIR", "GROK_HOME"},
		},
		{
			name:          "Claude VS Code without local config clears only its stale repository home",
			vscodeEnabled: true,
			claudeEnabled: true,
			inherited: func(root string) map[string]string {
				return map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(root, ".claude-config")}
			},
			want:   func(string) map[string]string { return nil },
			absent: []string{"CLAUDE_CONFIG_DIR"},
		},
		{
			name:          "disabled providers preserve user homes",
			vscodeEnabled: true,
			inherited: func(string) map[string]string {
				return map[string]string{"CODEX_HOME": "/outside/codex", "CLAUDE_CONFIG_DIR": "/outside/claude", "GROK_HOME": "/outside/grok"}
			},
			want: func(string) map[string]string {
				return map[string]string{"CODEX_HOME": "/outside/codex", "CLAUDE_CONFIG_DIR": "/outside/claude", "GROK_HOME": "/outside/grok"}
			},
		},

		{
			name:          "disabled local configs normalize caller-relative user homes",
			relativeHomes: true,
			vscodeEnabled: true, claudeEnabled: true,
			inherited: func(string) map[string]string {
				return map[string]string{"CODEX_HOME": "codex-user", "CLAUDE_CONFIG_DIR": "claude-user"}
			},
			want: func(root string) map[string]string {
				return map[string]string{"CODEX_HOME": filepath.Join(root, "caller", "codex-user"), "CLAUDE_CONFIG_DIR": filepath.Join(root, "caller", "claude-user")}
			},
		},

		{
			name:          "disabled local configs clear bare project-home fallback from subfolder",
			vscodeEnabled: true, claudeEnabled: true,
			inherited: func(string) map[string]string {
				return map[string]string{"CODEX_HOME": ".codex", "CLAUDE_CONFIG_DIR": "./.claude-config"}
			},
			want:   func(string) map[string]string { return nil },
			absent: []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR"},
		},

		{
			name:          "disabled local configs preserve existing bare caller homes",
			relativeHomes: true,
			vscodeEnabled: true, claudeEnabled: true, callerHomes: true,
			inherited: func(string) map[string]string {
				return map[string]string{"CODEX_HOME": "./.codex", "CLAUDE_CONFIG_DIR": ".claude-config"}
			},
			want: func(root string) map[string]string {
				return map[string]string{"CODEX_HOME": filepath.Join(root, "caller", ".codex"), "CLAUDE_CONFIG_DIR": filepath.Join(root, "caller", ".claude-config")}
			},
		},
		{
			name:          "disabled local configs clear caller-relative project homes",
			vscodeEnabled: true, claudeEnabled: true,
			inherited: func(string) map[string]string {
				return map[string]string{"CODEX_HOME": "../.codex", "CLAUDE_CONFIG_DIR": "../.claude-config"}
			},
			want:   func(string) map[string]string { return nil },
			absent: []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR"},
		},

		{
			name:          "disabled VS Code preserves the inherited absolute project home when local config is enabled",
			rootAlias:     true,
			codexLocal:    true,
			wantCodexHome: true,
			inherited: func(root string) map[string]string {
				return map[string]string{"CODEX_HOME": filepath.Join(root, ".codex")}
			},
			want: func(root string) map[string]string {
				return map[string]string{"CODEX_HOME": filepath.Join(root, ".codex")}
			},
		},
		{
			name:          "disabled VS Code creates the inherited shorthand project home from a subfolder",
			codexLocal:    true,
			wantCodexHome: true,
			inherited:     func(string) map[string]string { return map[string]string{"CODEX_HOME": ".codex/."} },
			want: func(root string) map[string]string {
				return map[string]string{"CODEX_HOME": filepath.Join(root, ".codex")}
			},
		},
		{
			name:          "disabled VS Code normalizes a relative override when local config is enabled",
			relativeHomes: true,
			codexLocal:    true,
			inherited:     func(string) map[string]string { return map[string]string{"CODEX_HOME": "user-home"} },
			want: func(root string) map[string]string {
				return map[string]string{"CODEX_HOME": filepath.Join(root, "caller", "user-home")}
			},
		},
		{
			name:       "disabled VS Code does not opt Codex into a repository home",
			codexLocal: true,
			inherited:  func(string) map[string]string { return nil },
			want:       func(string) map[string]string { return nil },
			absent:     []string{"CODEX_HOME"},
		},
		{
			name:       "disabled VS Code preserves empty CODEX_HOME without creating repo home",
			codexLocal: true,
			inherited:  func(string) map[string]string { return map[string]string{"CODEX_HOME": ""} },
			want:       func(string) map[string]string { return map[string]string{"CODEX_HOME": ""} },
		},
		{
			name:           "disabled VS Code redirects linked-worktree CODEX_HOME to main and clears stale worktree homes",
			linkedWorktree: true,
			codexLocal:     true,
			wantCodexHome:  true,
			inherited: func(wt string) map[string]string {
				return map[string]string{
					"CODEX_HOME":        filepath.Join(wt, ".codex"),
					"CLAUDE_CONFIG_DIR": filepath.Join(wt, ".claude-config"),
					"GROK_HOME":         filepath.Join(wt, ".grok-config"),
				}
			},
			want: func(main string) map[string]string {
				return map[string]string{"CODEX_HOME": filepath.Join(main, ".codex")}
			},
			absent: []string{"CLAUDE_CONFIG_DIR", "GROK_HOME"},
		},
		{
			name:           "enabled VS Code extensions force main homes over linked-worktree overrides",
			linkedWorktree: true,
			vscodeEnabled:  true, codexLocal: true, claudeEnabled: true, claudeLocal: true, grokEnabled: true, grokLocal: true,
			inherited: func(wt string) map[string]string {
				return map[string]string{
					"CODEX_HOME":        filepath.Join(wt, ".codex"),
					"CLAUDE_CONFIG_DIR": filepath.Join(wt, ".claude-config"),
					"GROK_HOME":         filepath.Join(wt, ".grok-config"),
				}
			},
			want: func(main string) map[string]string {
				return map[string]string{
					"CODEX_HOME":        filepath.Join(main, ".codex"),
					"CLAUDE_CONFIG_DIR": filepath.Join(main, ".claude-config"),
					"GROK_HOME":         filepath.Join(main, ".grok-config"),
				}
			},
			wantGrokHome0700: true,
		},
		{
			name:        "enabled Grok with local_config_dir false clears stale repo home",
			grokEnabled: true,
			inherited: func(root string) map[string]string {
				return map[string]string{"GROK_HOME": filepath.Join(root, ".grok-config")}
			},
			want:   func(string) map[string]string { return map[string]string{"GROK_CLAUDE_AGENTS_ENABLED": "false"} },
			absent: []string{"GROK_HOME"},
		},
		{
			name:        "enabled Grok with local_config_dir false preserves foreign GROK_HOME",
			grokEnabled: true,
			inherited:   func(string) map[string]string { return map[string]string{"GROK_HOME": "/external/grok"} },
			want: func(string) map[string]string {
				return map[string]string{"GROK_HOME": "/external/grok", "GROK_CLAUDE_AGENTS_ENABLED": "false"}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if test.rootAlias {
				alias := filepath.Join(t.TempDir(), "alias")
				if err := os.Symlink(root, alias); err != nil {
					t.Fatal(err)
				}
				root = alias
			}
			workspace := root
			if test.linkedWorktree {
				workspace = t.TempDir()
			}
			t.Setenv("HOME", t.TempDir())
			caller := filepath.Join(workspace, "caller")
			if err := os.Mkdir(caller, 0o700); err != nil {
				t.Fatal(err)
			}
			if test.callerHomes {
				for _, name := range []string{".codex", ".claude-config"} {
					if err := os.Mkdir(filepath.Join(caller, name), 0o700); err != nil {
						t.Fatal(err)
					}
				}
			}
			t.Chdir(caller)
			binDir := t.TempDir()
			envPath := filepath.Join(t.TempDir(), "environment")
			codePath := filepath.Join(binDir, "code")
			if err := os.WriteFile(codePath, []byte("#!/bin/sh\nenv > \"$AL_TEST_ENV_FILE\"\n"), 0o755); err != nil { // #nosec G306 -- test-owned executable.
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			cfg := &config.ProjectConfig{Root: root, WorkspaceRoot: workspace}
			cfg.Config.Agents.VSCode.Enabled = &test.vscodeEnabled
			cfg.Config.Agents.Codex.LocalConfigDir = &test.codexLocal
			cfg.Config.Agents.ClaudeVSCode.Enabled = &test.claudeEnabled
			cfg.Config.Agents.Claude.LocalConfigDir = &test.claudeLocal
			cfg.Config.Agents.Grok.Enabled = &test.grokEnabled
			cfg.Config.Agents.Grok.LocalConfigDir = &test.grokLocal

			env := []string{"PATH=" + os.Getenv("PATH"), "AL_TEST_ENV_FILE=" + envPath}
			for key, value := range test.inherited(workspace) {
				env = clients.SetEnv(env, key, value)
			}
			if err := Launch(cfg, &run.Info{ID: "test", Dir: root}, env, nil); err != nil {
				t.Fatalf("launch: %v", err)
			}
			data, err := os.ReadFile(envPath) // #nosec G304 -- test-owned path.
			if err != nil {
				t.Fatal(err)
			}
			launched := splitEnvironment(string(data))
			wantRoot := root
			if test.relativeHomes {
				wantRoot = testutil.PhysicalPath(t, root)
			}
			for key, value := range test.want(wantRoot) {
				if got, ok := launched[key]; !ok || got != value {
					t.Fatalf("%s = (%q, %t), want (%q, true)", key, got, ok, value)
				}
			}
			if test.linkedWorktree {
				for _, name := range []string{".codex", ".claude-config", ".grok-config"} {
					if _, err := os.Lstat(filepath.Join(workspace, name)); !os.IsNotExist(err) {
						t.Fatalf("worktree home %s unexpectedly created: %v", name, err)
					}
				}
			}
			for _, key := range test.absent {
				if _, present := launched[key]; present {
					t.Fatalf("%s unexpectedly present as %q", key, launched[key])
				}
			}
			if test.codexLocal && (test.vscodeEnabled || test.wantCodexHome) {
				info, err := os.Stat(filepath.Join(root, ".codex"))
				if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
					t.Fatalf("Codex home=%v err=%v, want owner-only directory", info, err)
				}
			}
			if test.codexLocal && !test.vscodeEnabled && !test.wantCodexHome {
				for _, home := range []string{filepath.Join(root, ".codex"), launched["CODEX_HOME"]} {
					if home == "" {
						continue
					}
					if _, err := os.Lstat(home); !os.IsNotExist(err) {
						t.Fatalf("unselected or foreign home %q was created: %v", home, err)
					}
				}
			}
			if test.wantGrokHome0700 {
				info, err := os.Lstat(filepath.Join(root, ".grok-config"))
				if err != nil || info.Mode().Perm() != 0o700 {
					t.Fatalf("Grok home mode = %v, %v; want 0700", info, err)
				}
			}
		})
	}
}

func splitEnvironment(raw string) map[string]string {
	result := make(map[string]string)
	for _, entry := range strings.Split(raw, "\n") {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			result[key] = value
		}
	}
	return result
}

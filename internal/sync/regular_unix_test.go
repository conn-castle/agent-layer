//go:build unix

package sync

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestNativeConfigReadersRefuseFIFO(t *testing.T) {
	for _, relative := range []string{".codex/config.toml", ".grok-config/trusted_folders.toml", ".vscode/settings.json",
		".agent-layer/claude-statusline.sh", ".agent-layer/statusline.sh", ".agent-layer/codex-statusline.toml"} {
		for _, linked := range []bool{false, true} {
			name := relative + "/direct"
			if linked {
				name = relative + "/linked"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, relative)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				fifo := testutil.MakeFIFO(t, path, linked)
				err := testutil.BoundedFIFO(t, fifo, func() error {
					switch relative {
					case ".agent-layer/claude-statusline.sh", ".agent-layer/statusline.sh":
						return writeClaudeStatusline(RealSystem{}, root, enabledStatuslineProject())
					case ".agent-layer/codex-statusline.toml":
						_, err := readCodexStatuslineSource(RealSystem{}, root)
						return err
					case ".codex/config.toml":
						return writeCodexConfig(RealSystem{}, root, &config.ProjectConfig{})
					case ".grok-config/trusted_folders.toml":
						return writeGrokTrustedFolders(RealSystem{}, root)
					default:
						return writeVSCodeSettings(RealSystem{}, root, &config.ProjectConfig{})
					}
				})
				if !errors.Is(err, fsutil.ErrNotRegularFile) || !strings.Contains(err.Error(), path) {
					t.Fatalf("error = %v, want non-regular path %s", err, path)
				}
				if _, err := sharedStatusline(RealSystem{}, root); relative == ".agent-layer/claude-statusline.sh" && !errors.Is(err, fsutil.ErrNotRegularFile) {
					t.Fatalf("shared command error = %v", err)
				}
				info, err := os.Stat(path)
				if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
					t.Fatalf("FIFO replaced: %v, %v", info, err)
				}
				if linked {
					info, err := os.Lstat(path)
					if err != nil || info.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("link replaced: %v, %v", info, err)
					}
				}
			})
		}
	}
}

func TestCodexTrustChecksReportForeignFIFO(t *testing.T) {
	enabled := true
	agents := config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled, LocalConfigDir: &enabled}}
	for _, linked := range []bool{false, true} {
		home, root := testutil.PhysicalPath(t, t.TempDir()), testutil.PhysicalPath(t, t.TempDir())
		workspace, path := filepath.Join(root, "wt"), filepath.Join(home, "config.toml")
		env := []string{"CODEX_HOME=" + home}
		fifo := testutil.MakeFIFO(t, path, linked)
		var got []*CodexTrustPrerequisite
		_ = testutil.BoundedFIFO(t, fifo, func() error {
			got = append(CheckLinkedWorktreeCodexTrustForAgents(root, workspace, env, nil, agents),
				CheckLinkedWorktreeCodexTrust(root, workspace, env, nil, agents.Codex))
			return nil
		})
		if len(got) != 2 {
			t.Fatalf("linked=%v: prerequisites = %+v, want one from each check", linked, got)
		}
		for _, prereq := range got {
			if prereq == nil || prereq.ConfigPath != path || prereq.Untrusted || prereq.ManagedMainHome {
				t.Fatalf("linked=%v: prerequisite = %+v, want missing trust in %s", linked, prereq, path)
			}
		}
		if !linked {
			continue
		}
		// A link to a regular file still supplies trust inherited from the main root.
		if err := errors.Join(os.Remove(fifo), os.WriteFile(fifo, []byte("[projects.\""+root+"\"]\ntrust_level = \"trusted\"\n"), 0o600)); err != nil {
			t.Fatal(err)
		}
		if prereq := CheckLinkedWorktreeCodexTrust(root, workspace, env, nil, agents.Codex); prereq != nil {
			t.Fatalf("inherited trust through a linked config was rejected: %+v", prereq)
		}
	}
}

func TestLoadSourcesForInspectRefusesSkillLockFIFO(t *testing.T) {
	for _, linked := range []bool{false, true} {
		root := newSourcesTestRoot(t)
		writeSkillDir(t, filepath.Join(root, ".agent-layer", "skills-imported", "remote"), "remote", "Body")
		path := config.DefaultPaths(root).SkillsLockPath
		fifo := testutil.MakeFIFO(t, path, linked)
		err := testutil.BoundedFIFO(t, fifo, func() error {
			_, err := LoadSourcesForInspect(t.Context(), RealSystem{}, root, root)
			return err
		})
		if !errors.Is(err, fsutil.ErrNotRegularFile) || !strings.Contains(err.Error(), path) {
			t.Fatalf("linked=%v: error = %v, want non-regular path %s", linked, err, path)
		}
	}
}

func TestNativeConfigReadersMergeRegularSymlinks(t *testing.T) {
	for _, relative := range []string{".codex/config.toml", ".grok-config/trusted_folders.toml", ".vscode/settings.json"} {
		t.Run(relative, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, relative)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			content := "# user setting\nuser_setting = true\n"
			if relative == ".vscode/settings.json" {
				content = "{\"user_setting\": true}\n"
			}
			if err := os.WriteFile(path+".target", []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".target", path); err != nil {
				t.Fatal(err)
			}
			var err error
			switch relative {
			case ".codex/config.toml":
				err = writeCodexConfig(RealSystem{}, root, &config.ProjectConfig{})
			case ".grok-config/trusted_folders.toml":
				err = writeGrokTrustedFolders(RealSystem{}, root)
			default:
				err = writeVSCodeSettings(RealSystem{}, root, &config.ProjectConfig{})
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path) // #nosec G304 -- path is a test-controlled native settings fixture.
			if err != nil || !strings.Contains(string(data), "user_setting") {
				t.Fatalf("user setting lost: %s, %v", data, err)
			}
		})
	}
}

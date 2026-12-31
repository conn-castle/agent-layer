package wizard

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilllock"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func TestRunProfile_PreviewOnly(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(basicAgentConfig()), 0o600))

	profilePath := filepath.Join(root, "profile.toml")
	profile := strings.ReplaceAll(basicAgentConfig(), `mode = "none"`, `mode = "all"`)
	require.NoError(t, os.WriteFile(profilePath, []byte(profile), 0o600))

	syncCalled := false
	var out bytes.Buffer
	err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}, "", profilePath, false, &out)
	require.NoError(t, err)
	require.False(t, syncCalled)

	updated, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Contains(t, string(updated), `mode = "none"`)
	require.Contains(t, out.String(), messages.WizardProfilePreviewOnly)
}

func TestRunProfile_Apply(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(basicAgentConfig()), 0o600))

	profilePath := filepath.Join(root, "profile.toml")
	profile := strings.ReplaceAll(basicAgentConfig(), `mode = "none"`, `mode = "all"`)
	require.NoError(t, os.WriteFile(profilePath, []byte(profile), 0o600))

	emptyDir := filepath.Join(root, ".agent-layer", "skills", "empty")
	require.NoError(t, os.MkdirAll(emptyDir, 0700))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	syncCalled := false
	var out bytes.Buffer
	err := RunProfile(ctx, root, func(gotCtx context.Context, _ string) (*alsync.Result, error) {
		require.Same(t, ctx, gotCtx)
		require.NoDirExists(t, emptyDir)
		syncCalled = true
		return &alsync.Result{}, projectlock.WithContext(gotCtx, projectlock.RealSystem{}, root, func() error { return nil })
	}, "", profilePath, true, &out)
	require.NoError(t, err)
	require.True(t, syncCalled)

	updated, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Contains(t, string(updated), `mode = "all"`)
	if _, err := os.Stat(backupPath(root, "config.toml.bak")); err != nil {
		t.Fatalf("expected profile apply backup: %v", err)
	}
}

func TestWizardLinkedConfig(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-layer")
	require.NoError(t, os.Mkdir(dir, 0o700))
	link := filepath.Join(dir, "config.toml")
	require.NoError(t, os.Symlink("real.toml", link))
	profile := filepath.Join(root, "profile.toml")
	require.NoError(t, os.WriteFile(profile, []byte(basicAgentConfig()+"# changed\n"), 0o600))

	var out bytes.Buffer
	var notes strings.Builder
	ui := &MockUI{NoteFunc: func(_, body string) error { notes.WriteString(body); return nil }}
	check := func(want string) {
		t.Helper()
		require.ErrorContains(t, RunProfile(t.Context(), root, syncOK, "", profile, true, &out), want)
		require.ErrorContains(t, RunWithWriter(t.Context(), root, ui, syncOK, "", &out), want)
		dest, err := os.Readlink(link)
		require.NoError(t, err)
		require.Equal(t, "real.toml", dest)
	}
	check("target does not exist")
	require.ErrorContains(t, RunProfile(t.Context(), root, syncOK, "", profile, false, &out), "target does not exist")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)

	setupRepo(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "real.toml"), []byte(basicAgentConfig()), 0o600))
	_, err = newRunner().writeBackup(root, configBackupName, []byte("previous"), 0o600)
	require.NoError(t, err)
	emptySkill := filepath.Join(dir, "skills", "empty")
	require.NoError(t, os.Mkdir(emptySkill, 0o700))
	require.NoError(t, RunProfile(t.Context(), root, syncOK, "", profile, false, &out))
	require.ErrorContains(t, RunProfile(t.Context(), root, syncOK, "", profile, true, &out), "symbolic link")
	require.NoError(t, os.Remove(emptySkill), "a refused profile must not prune skills")
	check("symbolic link")
	require.Contains(t, notes.String(), "[[instructions.local]]", "preview must show every config edit")
	require.Equal(t, basicAgentConfig(), readRepoFile(t, root, "real.toml"))
	require.Equal(t, "previous", readRepoFile(t, root, "state/wizard-backups/config.toml.bak"))
}

func TestRunProfile_ApplyWarnsWhenExistingConfigIsInvalidTOML(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("[approvals"), 0o600))

	profilePath := filepath.Join(root, "profile.toml")
	profile := strings.ReplaceAll(basicAgentConfig(), `mode = "none"`, `mode = "all"`)
	require.NoError(t, os.WriteFile(profilePath, []byte(profile), 0o600))

	syncCalled := false
	var out bytes.Buffer
	err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}, "", profilePath, true, &out)
	require.NoError(t, err)
	require.True(t, syncCalled)
	require.Contains(t, out.String(), "existing .agent-layer/config.toml is invalid TOML")

	updated, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Contains(t, string(updated), `mode = "all"`)
}

func TestCleanupBackups(t *testing.T) {
	root := t.TempDir()
	configBackup := filepath.Join(root, ".agent-layer", "config.toml.bak")
	envBackup := filepath.Join(root, ".agent-layer", ".env.bak")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
	require.NoError(t, os.WriteFile(configBackup, []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(envBackup, []byte("y"), 0o600))

	removed, err := CleanupBackups(root)
	require.NoError(t, err)
	require.Equal(t, []string{".agent-layer/.env.bak", ".agent-layer/config.toml.bak"}, removed)

	if _, err := os.Stat(configBackup); !os.IsNotExist(err) {
		t.Fatalf("expected config backup removed, err=%v", err)
	}
	if _, err := os.Stat(envBackup); !os.IsNotExist(err) {
		t.Fatalf("expected env backup removed, err=%v", err)
	}
}

func TestRunProfile_PathRequired(t *testing.T) {
	err := RunProfile(context.Background(), t.TempDir(), nil, "", "   ", false, nil)
	require.ErrorContains(t, err, messages.WizardProfilePathRequired)
}

func TestRunProfile_InstallFailureWhenConfigMissing(t *testing.T) {
	root := t.TempDir()
	profilePath := filepath.Join(root, "profile.toml")
	require.NoError(t, os.WriteFile(profilePath, []byte(basicAgentConfig()), 0o600))

	err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
		t.Fatal("failed install must not run sync")
		return nil, nil
	}, "not-a-version", profilePath, true, nil)
	require.ErrorContains(t, err, "install failed")
	require.NoDirExists(t, filepath.Join(root, ".agent-layer"))
	require.NoFileExists(t, filepath.Join(root, ".gitignore"))
}

func TestRunProfile_PreviewWithoutInstallWritesNothing(t *testing.T) {
	root := t.TempDir()
	profilePath := filepath.Join(t.TempDir(), "profile.toml")
	require.NoError(t, os.WriteFile(profilePath, []byte(basicAgentConfig()), 0o600))

	var out bytes.Buffer
	err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
		t.Fatal("preview must not run sync")
		return nil, nil
	}, "1.1.0", profilePath, false, &out)
	require.NoError(t, err)

	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.Contains(t, out.String(), messages.WizardProfileInstallPreviewNote)
	require.Contains(t, out.String(), "+mode = \"none\"")
	require.Contains(t, out.String(), messages.WizardProfilePreviewOnly)
}

func TestRunProfile_ApplyInstallsWhenConfigMissing(t *testing.T) {
	root := t.TempDir()
	profilePath := filepath.Join(t.TempDir(), "profile.toml")
	require.NoError(t, os.WriteFile(profilePath, []byte(basicAgentConfig()), 0o600))

	syncCalled := false
	err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
		syncCalled = true
		require.FileExists(t, filepath.Join(root, ".agent-layer", ".env"))
		require.FileExists(t, filepath.Join(root, ".gitignore"))
		backup, err := os.ReadFile(backupPath(root, configBackupName))
		require.NoError(t, err)
		require.NotEmpty(t, backup)
		written, err := os.ReadFile(filepath.Join(root, ".agent-layer", "config.toml"))
		require.NoError(t, err)
		require.Equal(t, basicAgentConfig(), string(written))
		return &alsync.Result{}, nil
	}, "1.1.0", profilePath, true, nil)
	require.NoError(t, err)
	require.True(t, syncCalled)

	written, err := os.ReadFile(filepath.Join(root, ".agent-layer", "config.toml"))
	require.NoError(t, err)
	require.Equal(t, basicAgentConfig(), string(written))
}

func TestRunProfile_UnreadableOrInvalidProfileDoesNotInstall(t *testing.T) {
	profileDir := t.TempDir()
	invalidPath := filepath.Join(profileDir, "invalid.toml")
	require.NoError(t, os.WriteFile(invalidPath, []byte("[approvals"), 0o600))
	invalidModePath := filepath.Join(profileDir, "invalid-mode.toml")
	invalidMode := strings.ReplaceAll(basicAgentConfig(), `mode = "none"`, `mode = "invalid"`)
	require.NoError(t, os.WriteFile(invalidModePath, []byte(invalidMode), 0o600))

	for _, tc := range []struct {
		name        string
		profilePath string
		wantErr     string
	}{
		{name: "missing", profilePath: filepath.Join(profileDir, "missing.toml"), wantErr: "failed to read profile"},
		{name: "directory", profilePath: profileDir, wantErr: "failed to read profile"},
		{name: "invalid", profilePath: invalidPath, wantErr: "invalid profile"},
		{name: "invalid mode", profilePath: invalidModePath, wantErr: "invalid profile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []struct {
				name  string
				apply bool
			}{
				{name: "preview"},
				{name: "apply", apply: true},
			} {
				t.Run(mode.name, func(t *testing.T) {
					root := t.TempDir()
					err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
						t.Fatal("bad profile must not run sync")
						return nil, nil
					}, "1.1.0", tc.profilePath, mode.apply, nil)
					require.ErrorContains(t, err, tc.wantErr)

					entries, err := os.ReadDir(root)
					require.NoError(t, err)
					require.Empty(t, entries)
				})
			}
		})
	}
}

func TestRunProfile_ConfigStatError(t *testing.T) {
	root := t.TempDir()
	profilePath := filepath.Join(root, "profile.toml")
	require.NoError(t, os.WriteFile(profilePath, []byte(basicAgentConfig()), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer"), []byte("not-a-dir"), 0o600))

	err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "", profilePath, false, nil)
	require.Error(t, err)
}

func TestRunProfile_CurrentConfigReadError(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(basicAgentConfig()), 0o600))
	require.NoError(t, os.Remove(configPath))
	require.NoError(t, os.Mkdir(configPath, 0o700))

	profilePath := filepath.Join(root, "profile.toml")
	require.NoError(t, os.WriteFile(profilePath, []byte(basicAgentConfig()), 0o600))

	err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "", profilePath, false, nil)
	require.Error(t, err)
}

func TestRunProfile_NoConfigChangesPreviewOnly(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(basicAgentConfig()+"\n[[instructions.local]]\nselectors = [\"01_base.md\"]\norder = 0\n"), 0o600))

	profilePath := filepath.Join(root, "profile.toml")
	require.NoError(t, os.WriteFile(profilePath, []byte(basicAgentConfig()+"\n[[instructions.local]]\nselectors = [\"01_base.md\"]\norder = 0\n"), 0o600))

	syncCalled := false
	var out bytes.Buffer
	err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}, "", profilePath, false, &out)
	require.NoError(t, err)
	require.False(t, syncCalled)
	require.Contains(t, out.String(), messages.WizardProfileNoConfigChanges)
	require.NotContains(t, out.String(), messages.WizardProfilePreviewOnly)
}

func TestRunProfile_NoConfigChangesApplyWithWarningAndSyncError(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(basicAgentConfig()+"\n[[instructions.local]]\nselectors = [\"01_base.md\"]\norder = 0\n"), 0o600))

	profilePath := filepath.Join(root, "profile.toml")
	require.NoError(t, os.WriteFile(profilePath, []byte(basicAgentConfig()+"\n[[instructions.local]]\nselectors = [\"01_base.md\"]\norder = 0\n"), 0o600))

	t.Run("warning output", func(t *testing.T) {
		var out bytes.Buffer
		err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
			return &alsync.Result{Warnings: []warnings.Warning{{Message: "be careful"}}}, nil
		}, "", profilePath, true, &out)
		require.NoError(t, err)
		require.Contains(t, out.String(), messages.WizardProfileNoConfigChanges)
		require.Contains(t, out.String(), messages.WizardRunningSync)
		require.Contains(t, out.String(), "be careful")
		require.Contains(t, out.String(), messages.WizardCompleted)
	})

	t.Run("sync error", func(t *testing.T) {
		err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
			return nil, errors.New("sync failed")
		}, "", profilePath, true, nil)
		require.ErrorContains(t, err, "sync failed")
	})

	t.Run("sync canceled", func(t *testing.T) {
		err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
			return nil, context.Canceled
		}, "", profilePath, true, nil)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "run al sync to finish")
	})
}

func TestRunProfile_NoConfigChangesApplyKeepsConfigAndBackup(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	config := basicAgentConfig() + "\n[[instructions.local]]\nselectors = [\"01_base.md\"]\norder = 0\n"
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	profilePath := filepath.Join(root, "profile.toml")
	require.NoError(t, os.WriteFile(profilePath, []byte(config), 0o600))
	_, err := newRunner().writeBackup(root, configBackupName, []byte("previous"), 0o600)
	require.NoError(t, err)
	before, err := os.Stat(configPath)
	require.NoError(t, err)

	syncCalled := false
	err = RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}, "", profilePath, true, nil)
	require.NoError(t, err)
	require.True(t, syncCalled)

	after, err := os.Stat(configPath)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	backup, err := os.ReadFile(backupPath(root, configBackupName))
	require.NoError(t, err)
	require.Equal(t, "previous", string(backup))
}

func TestRunProfile_BackupAndWriteErrors(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(basicAgentConfig()), 0o600))

	profilePath := filepath.Join(root, "profile.toml")
	profile := strings.ReplaceAll(basicAgentConfig(), `mode = "none"`, `mode = "all"`)
	require.NoError(t, os.WriteFile(profilePath, []byte(profile), 0o600))

	t.Run("backup write failure", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(backupPath(root, "config.toml.bak"), 0o700))
		err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "", profilePath, true, nil)
		require.ErrorContains(t, err, "failed to backup config")
	})

	t.Run("write config failure restores previous backup", func(t *testing.T) {
		require.NoError(t, os.RemoveAll(backupPath(root, "config.toml.bak")))
		_, err := newRunner().writeBackup(root, configBackupName, []byte("previous"), 0o600)
		require.NoError(t, err)
		r := failWriteAt(configPath)

		err = r.runProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "", profilePath, true, nil)
		require.ErrorContains(t, err, "failed to write config")
		backup, err := os.ReadFile(backupPath(root, configBackupName))
		require.NoError(t, err)
		require.Equal(t, "previous", string(backup))
	})
}

func TestCleanupBackups_MissingAndRemoveError(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))

	removed, err := CleanupBackups(root)
	require.NoError(t, err)
	require.Empty(t, removed)

	badPath := filepath.Join(root, ".agent-layer", "config.toml.bak")
	require.NoError(t, os.Mkdir(badPath, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(badPath, "child"), []byte("x"), 0o600))

	_, err = CleanupBackups(root)
	require.Error(t, err)
}

func TestRunProfile_RefusesStaleSourceOwnership(t *testing.T) {
	for _, source := range []string{"imported instruction", "instruction lock only", "unowned skill"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			setupRepo(t, root)
			configPath := filepath.Join(root, ".agent-layer", "config.toml")
			profilePath := filepath.Join(root, "profile.toml")
			raw := basicAgentConfig()
			envPath := filepath.Join(root, ".agent-layer", ".env")
			require.NoError(t, os.WriteFile(envPath, []byte("AL_SECRET=preserved\n"), 0600))
			require.NoError(t, os.WriteFile(configPath, []byte(raw), 0600))
			require.NoError(t, os.WriteFile(profilePath, []byte(raw), 0600))
			if source == "unowned skill" {
				dir := filepath.Join(root, ".agent-layer", "skills-imported", "alpha")
				require.NoError(t, os.MkdirAll(dir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: alpha\ndescription: imported\n---\n"), 0600))
			} else {
				lock := skilllock.NewInstructions()
				lock.Skills = []skilllock.Entry{{Name: "alpha.md", Repository: "local-repo", Selector: "instructions/alpha.md", SelectedPath: "instructions/alpha.md", ResolvedRef: "main", RefKind: "branch", Tracking: "tracked", Commit: strings.Repeat("a", 40), TreeHash: "sha256:" + strings.Repeat("b", 64)}}
				testutil.WriteLock(t, filepath.Join(root, ".agent-layer", "instructions.lock.json"), lock)
				if source == "imported instruction" {
					dir := filepath.Join(root, ".agent-layer", "instructions-imported")
					require.NoError(t, os.Mkdir(dir, 0700))
					require.NoError(t, os.WriteFile(filepath.Join(dir, "alpha.md"), []byte("imported"), 0600))
				}
			}
			err := RunProfile(context.Background(), root, func(context.Context, string) (*alsync.Result, error) {
				t.Fatal("refused profile must not sync")
				return nil, nil
			}, "", profilePath, true, &bytes.Buffer{})
			require.ErrorContains(t, err, "inconsistent with project sources; config was not written")
			written, err := os.ReadFile(configPath)
			require.NoError(t, err)
			require.Equal(t, raw, string(written))
			require.NoFileExists(t, backupPath(root, configBackupName))
			require.NoFileExists(t, backupPath(root, envBackupName))
			env, err := os.ReadFile(envPath)
			require.NoError(t, err)
			require.Equal(t, "AL_SECRET=preserved\n", string(env))
		})
	}
}

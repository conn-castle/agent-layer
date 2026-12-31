package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func TestUpgradeCmd_ApplyFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interactive bool
		args        []string
		want        string
	}{
		{"no terminal", false, nil, messages.UpgradeRequiresTerminal},
		{"yes without apply", true, []string{"--yes"}, messages.UpgradeYesRequiresApply},
		{"apply without yes", false, []string{"--apply-managed-updates"}, messages.UpgradeNonInteractiveRequiresYesApply},
		{"invalid diff lines", false, []string{"--yes", "--apply-managed-updates", "--diff-lines=0"}, fmt.Sprintf(messages.UpgradeDiffLinesInvalidFmt, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, root := upgradeTestDeps(t, tc.interactive)
			deps.installRun = func(string, install.Options) error {
				t.Fatal("invalid flags reached install")
				return nil
			}
			_, _, err := runCLICmdWithDeps(t, deps, root, append([]string{"upgrade"}, tc.args...)...)
			require.EqualError(t, err, tc.want)
		})
	}
}

func TestUpgradeCmd_MissingAgentLayerErrors(t *testing.T) {
	deps := defaultCLIDeps()
	deps.isTerminal = func() bool { return true }
	_, _, err := runCLICmdWithDeps(t, deps, t.TempDir(), "upgrade", "--yes", "--apply-managed-updates")
	require.EqualError(t, err, messages.RootMissingAgentLayer)
}

func TestUpgradeCmd_InstallOptions(t *testing.T) {
	skipNotes := []string{messages.UpgradeSkipMemoryUpdatesInfo, messages.UpgradeSkipDeletionsInfo}
	for _, tc := range []struct {
		name        string
		interactive bool
		args        []string
		wantPolicy  install.ApplyPolicy
		wantNotes   []string
	}{
		{
			name: "non-interactive apply managed", args: []string{"--yes", "--apply-managed-updates"},
			wantPolicy: install.ApplyPolicy{NonInteractive: true, ApplyManagedUpdates: true}, wantNotes: skipNotes,
		},
		{name: "interactive", interactive: true},
		{
			name: "interactive apply managed", interactive: true, args: []string{"--apply-managed-updates"},
			wantPolicy: install.ApplyPolicy{ApplyManagedUpdates: true}, wantNotes: skipNotes,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, root := upgradeTestDeps(t, tc.interactive)
			var captured install.Options
			deps.installRun = func(gotRoot string, opts install.Options) error {
				require.Equal(t, canonicalPath(root), canonicalPath(gotRoot))
				captured = opts
				return nil
			}
			stdout, stderr, err := runCLICmdWithDeps(t, deps, root, append([]string{"upgrade"}, tc.args...)...)
			require.NoError(t, err)
			require.Contains(t, stdout, messages.UpgradeSuccessful)
			requireOutput(t, stderr, tc.wantNotes, nil)
			require.True(t, captured.Overwrite)
			require.Equal(t, tc.wantPolicy, captured.ApplyPolicy)
			if !tc.interactive {
				require.Nil(t, captured.Prompter)
				return
			}
			require.NotNil(t, captured.Prompter)
			require.NotNil(t, captured.Prompter.OverwriteAllUnifiedPreviewFunc)
			require.NotNil(t, captured.Prompter.OverwritePreviewFunc)
			require.NotNil(t, captured.Prompter.DeleteUnknownAllFunc)
			require.NotNil(t, captured.Prompter.DeleteUnknownFunc)
			require.NotNil(t, captured.Prompter.DeleteUnknownTmpAllFunc)
		})
	}
}

func TestUpgradeCmd_PrintsFromAndToVersionsAtStart(t *testing.T) {
	for _, tc := range []struct{ pin, version, want string }{
		{"1.0.0\n", "1.2.3", "v1.0.0 to v1.2.3"},
		{"# release pin\n\n1.2.3\n", "2.0.0", "v1.2.3 to v2.0.0"},
		{"", "dev", "unknown to dev"},
	} {
		deps, root := upgradeTestDeps(t, true)
		deps.version = tc.version
		if tc.pin != "" {
			require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "al.version"), []byte(tc.pin), 0o600))
		}
		out, _, err := runCLICmdWithDeps(t, deps, root, "upgrade")
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(strings.TrimSpace(out), "Upgrading this repository from "+tc.want+"."), out)
	}
}

func TestUpgradeCmd_SuccessMigratesBackups(t *testing.T) {
	deps, root := upgradeTestDeps(t, true)
	agentLayer := filepath.Join(root, ".agent-layer")
	backups := []string{"config.toml.bak", ".env.bak"}
	for _, name := range backups {
		require.NoError(t, os.WriteFile(filepath.Join(agentLayer, name), []byte("previous"), 0o600))
	}

	stdout, _, err := runCLICmdWithDeps(t, deps, root, "upgrade")
	require.NoError(t, err)
	for _, name := range backups {
		// #nosec G304 -- fixed backup names inside the test temporary repository.
		data, err := os.ReadFile(filepath.Join(agentLayer, "state", "wizard-backups", name))
		require.NoError(t, err)
		require.Equal(t, "previous", string(data), name)
		_, err = os.Stat(filepath.Join(agentLayer, name))
		require.ErrorIs(t, err, os.ErrNotExist, name)
	}
	requireOutput(t, stdout, []string{messages.UpgradeSuccessful, messages.UpgradeReviewSettingsHint}, nil)
}

func TestUpgradeCmd_RunsSyncAfterSuccessfulInstall(t *testing.T) {
	deps, root := upgradeTestDeps(t, false)
	var syncRoots []string
	deps.syncRun = func(_ context.Context, gotRoot string) (*alsync.Result, error) {
		syncRoots = append(syncRoots, canonicalPath(gotRoot))
		return &alsync.Result{Warnings: []warnings.Warning{{Message: "trusted folders not set"}}}, nil
	}

	stdout, stderr, err := runCLICmdWithDeps(t, deps, root, "upgrade", "--yes", "--apply-managed-updates")
	require.NoError(t, err)
	require.Equal(t, []string{canonicalPath(root)}, syncRoots)
	requireOutput(t, stdout, []string{messages.UpgradeRunningSync, messages.UpgradeSuccessful}, nil)
	require.Contains(t, stderr, "trusted folders not set")
}

func TestUpgradeCmd_FailurePreservesLegacyBackup(t *testing.T) {
	installErr, syncErr := errors.New("install boom"), errors.New("config invalid")
	for _, tc := range []struct {
		name                string
		installErr, syncErr error
		blockBackups        bool
		wantSyncCalls       int
		wantErr             []string
	}{
		{name: "install", installErr: installErr, wantErr: []string{"install boom"}},
		{name: "sync", syncErr: syncErr, wantSyncCalls: 1, wantErr: []string{"upgrade applied", "al sync"}},
		{name: "backup migration", blockBackups: true, wantSyncCalls: 1, wantErr: []string{"must be a real directory"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, root := upgradeTestDeps(t, false)
			agentLayer := filepath.Join(root, ".agent-layer")
			legacy := filepath.Join(agentLayer, ".env.bak")
			require.NoError(t, os.WriteFile(legacy, []byte("recovery"), 0o600))
			if tc.blockBackups {
				require.NoError(t, os.WriteFile(filepath.Join(agentLayer, "state"), []byte("blocked"), 0o600))
			}
			deps.installRun = func(string, install.Options) error { return tc.installErr }
			syncCalls := 0
			deps.syncRun = func(context.Context, string) (*alsync.Result, error) {
				syncCalls++
				return &alsync.Result{}, tc.syncErr
			}

			stdout, _, err := runCLICmdWithDeps(t, deps, root, "upgrade", "--yes", "--apply-managed-updates")
			require.Error(t, err)
			requireOutput(t, err.Error(), tc.wantErr, nil)
			if tc.syncErr != nil {
				require.ErrorIs(t, err, tc.syncErr)
			}
			require.Equal(t, tc.wantSyncCalls, syncCalls)
			require.NotContains(t, stdout, messages.UpgradeSuccessful)
			data, err := os.ReadFile(legacy) // #nosec G304 -- fixed legacy backup path inside the test temporary repository.
			require.NoError(t, err)
			require.Equal(t, "recovery", string(data))
			if !tc.blockBackups {
				_, err = os.Stat(filepath.Join(agentLayer, "state", "wizard-backups", ".env.bak"))
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestUpgradeCmd_VersionFlagValidatesExplicitPin(t *testing.T) {
	for _, tc := range []struct{ cli, target, want string }{
		{"dev", "1.2.3", "1.2.3"},
		{"dev", "v999.0.0", "999.0.0"},
		{"v0.23.1", "0.23.1", "0.23.1"},
		{"v0.23.1", "v0.23.1", "0.23.1"},
	} {
		deps, root := upgradeTestDeps(t, false)
		deps.version = tc.cli
		require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "al.version"), []byte("0.9.0\n"), 0o600))
		var validated, installed string
		deps.validatePinnedRelease = func(_ context.Context, version string) error {
			validated = version
			return nil
		}
		deps.installRun = func(_ string, opts install.Options) error {
			installed = opts.PinVersion
			return nil
		}
		out, _, err := runCLICmdWithDeps(t, deps, root, "upgrade", "--yes", "--apply-managed-updates", "--version", tc.target)
		require.NoError(t, err)
		require.Equal(t, tc.want, validated)
		require.Equal(t, tc.want, installed)
		require.Contains(t, out, "Upgrading this repository from v0.9.0 to v"+tc.want+".")
	}
}

func TestUpgradeCmd_VersionFlagValidationError(t *testing.T) {
	deps, root := upgradeTestDeps(t, false)
	deps.installRun = func(string, install.Options) error {
		t.Fatal("rejected target reached install")
		return nil
	}
	sentinel := errors.New("invalid pin")
	deps.validatePinnedRelease = func(context.Context, string) error { return sentinel }
	_, _, err := runCLICmdWithDeps(t, deps, root, "upgrade", "--yes", "--apply-managed-updates", "--version", "1.2.3")
	require.ErrorIs(t, err, sentinel)

	deps.validatePinnedRelease = func(context.Context, string) error {
		t.Fatal("incompatible target reached remote release validation")
		return nil
	}
	deps.version = "v0.23.1"
	_, _, err = runCLICmdWithDeps(t, deps, root, "upgrade", "--yes", "--apply-managed-updates", "--version", "0.21.0")
	require.ErrorContains(t, err, "CLI v0.23.1 cannot upgrade to older v0.21.0")
	require.ErrorContains(t, err, "al upgrade rollback")

	deps.version = "v0.18.3"
	_, _, err = runCLICmdWithDeps(t, deps, root, "upgrade", "--yes", "--apply-managed-updates", "--version", "v0.18.4")
	require.ErrorContains(t, err, "CLI v0.18.3 cannot upgrade to v0.18.4")
	require.NotContains(t, err.Error(), "vv0.18.4")
	require.ErrorContains(t, err, "al --version")
	require.ErrorContains(t, err, "al update")
	require.ErrorContains(t, err, "prefetch")
}

func TestWriteMigrationReportSection(t *testing.T) {
	const skillsNotice = "Slash-commands are being renamed to skills and converted to directory format."
	for _, tc := range []struct {
		name          string
		source        string
		origin        install.UpgradeMigrationSourceOrigin
		entry         install.UpgradeMigrationEntry
		want, notWant []string
	}{
		{
			name: "skipped for unknown source", source: "unknown", origin: install.UpgradeMigrationSourceUnknown,
			entry: install.UpgradeMigrationEntry{
				ID: "rename_find_issues", Kind: "rename_file", Rationale: "Move legacy skill path",
				Status: install.UpgradeMigrationStatusSkippedUnknownSource, SkipReason: "source version is unknown",
			},
			want: []string{
				"Migrations:", "source version: unknown",
				"[skipped_unknown_source] rename_find_issues", "reason: source version is unknown",
			},
		},
		{
			name: "breaking", source: "0.8.8", origin: install.UpgradeMigrationSourcePin,
			entry: install.UpgradeMigrationEntry{
				ID: "d-migrate-all-skills-to-directory-format", Kind: "migrate_skills_format", Rationale: "Migrate flat-format skills",
				Status: install.UpgradeMigrationStatusPlanned, Breaking: true, BreakingNotice: skillsNotice,
				BreakingDetails: []string{".agent-layer/slash-commands/<name>.md  →  .agent-layer/skills/<name>/SKILL.md"},
			},
			want: []string{
				"BREAKING CHANGE: Slash-commands are being renamed", ".agent-layer/slash-commands/<name>.md",
				"Run 'al upgrade' to confirm and apply the migration",
			},
		},
		{
			name: "non-breaking", source: "0.6.0", origin: install.UpgradeMigrationSourcePin,
			entry: install.UpgradeMigrationEntry{
				ID: "d-some-rename", Kind: "rename_file", Rationale: "Rename old file", Status: install.UpgradeMigrationStatusPlanned,
			},
			notWant: []string{"BREAKING"},
		},
		{
			name: "breaking skipped for unknown source", source: "unknown", origin: install.UpgradeMigrationSourceUnknown,
			entry: install.UpgradeMigrationEntry{
				ID: "d-migrate-all-skills-to-directory-format", Kind: "migrate_skills_format", Rationale: "Migrate flat-format skills",
				Status: install.UpgradeMigrationStatusSkippedUnknownSource, SkipReason: "source version is unknown",
				Breaking: true, BreakingNotice: skillsNotice,
			},
			want: []string{"reason:"}, notWant: []string{"BREAKING"},
		},
		{
			name: "breaking skipped for old source", source: "0.5.0", origin: install.UpgradeMigrationSourcePin,
			entry: install.UpgradeMigrationEntry{
				ID: "d-migrate-all-skills-to-directory-format", Kind: "migrate_skills_format", Rationale: "Migrate flat-format skills",
				Status:     install.UpgradeMigrationStatusSkippedSourceTooOld,
				SkipReason: "source version 0.5.0 is older than min prior version 0.8.0",
				Breaking:   true, BreakingNotice: skillsNotice,
			},
			want: []string{"reason:"}, notWant: []string{"BREAKING"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			ew := &errWriter{w: &buf}
			writeMigrationReportSection(ew, install.UpgradeMigrationReport{
				TargetVersion: "0.9.0", SourceVersion: tc.source, SourceVersionOrigin: tc.origin,
				Entries: []install.UpgradeMigrationEntry{tc.entry},
			})
			require.NoError(t, ew.err)
			requireOutput(t, buf.String(), tc.want, tc.notWant)
		})
	}
}

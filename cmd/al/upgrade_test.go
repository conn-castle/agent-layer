package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func TestUpgradeCmd_ApplyFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		interactive bool
		args        []string
		want        string
	}{
		{false, []string{"upgrade"}, messages.UpgradeRequiresTerminal},
		{true, []string{"upgrade", "--yes"}, messages.UpgradeYesRequiresApply},
		{false, []string{"upgrade", "--apply-managed-updates"}, messages.UpgradeNonInteractiveRequiresYesApply},
	} {
		deps, root := upgradeTestDeps(t, tc.interactive)
		deps.installRun = func(string, install.Options) error {
			t.Fatal("invalid flags reached install")
			return nil
		}
		_, _, err := runCLICmdWithDeps(t, deps, root, tc.args...)
		require.EqualError(t, err, tc.want)
	}
}

func TestUpgradeCmd_NonInteractiveYesApplyManagedRunsInstallWithoutPrompter(t *testing.T) {
	deps, root := upgradeTestDeps(t, false)

	var captured install.Options
	deps.installRun = func(gotRoot string, opts install.Options) error {
		if canonicalPath(gotRoot) != canonicalPath(root) {
			t.Fatalf("installRun root = %q, want %q", gotRoot, root)
		}
		captured = opts
		return nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		cmd.SetArgs([]string{"--yes", "--apply-managed-updates"})
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetIn(bytes.NewBufferString(""))

		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute upgrade: %v", err)
		}
		outText := stdout.String()
		if !strings.Contains(outText, messages.UpgradeSuccessful) {
			t.Fatalf("expected success message in stdout, got %q", outText)
		}
		errText := stderr.String()
		if !strings.Contains(errText, messages.UpgradeSkipMemoryUpdatesInfo) {
			t.Fatalf("expected skip-memory note, got %q", errText)
		}
		if !strings.Contains(errText, messages.UpgradeSkipDeletionsInfo) {
			t.Fatalf("expected skip-deletions note, got %q", errText)
		}
	})

	if !captured.Overwrite {
		t.Fatalf("captured opts.Overwrite = false, want true")
	}
	wantPolicy := install.ApplyPolicy{NonInteractive: true, ApplyManagedUpdates: true}
	if captured.ApplyPolicy != wantPolicy {
		t.Fatalf("captured opts.ApplyPolicy = %+v, want %+v", captured.ApplyPolicy, wantPolicy)
	}
	if captured.Prompter != nil {
		t.Fatalf("captured opts.Prompter = %+v, want nil in non-interactive mode", captured.Prompter)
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

func TestUpgradeCmd_SuccessMessageOnCompletion(t *testing.T) {
	deps, root := upgradeTestDeps(t, true)

	for _, name := range []string{"config.toml.bak", ".env.bak"} {
		if err := os.WriteFile(filepath.Join(root, ".agent-layer", name), []byte("previous"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		var stdout bytes.Buffer
		cmd.SetArgs([]string{})
		cmd.SetOut(&stdout)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(bytes.NewBufferString(""))

		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute upgrade: %v", err)
		}
		for _, name := range []string{"config.toml.bak", ".env.bak"} {
			// #nosec G304 -- fixed backup names inside the test temporary repository.
			data, err := os.ReadFile(filepath.Join(root, ".agent-layer", "state", "wizard-backups", name))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != "previous" {
				t.Fatalf("backup changed: %s", name)
			}
			if _, err := os.Stat(filepath.Join(root, ".agent-layer", name)); !os.IsNotExist(err) {
				t.Fatalf("legacy backup remains: %v", err)
			}
		}
		if !strings.Contains(stdout.String(), messages.UpgradeSuccessful) {
			t.Fatalf("expected %q in stdout, got %q", messages.UpgradeSuccessful, stdout.String())
		}
		if !strings.Contains(stdout.String(), messages.UpgradeReviewSettingsHint) {
			t.Fatalf("expected %q in stdout, got %q", messages.UpgradeReviewSettingsHint, stdout.String())
		}
	})
}

func TestUpgradeCmd_NoSuccessMessageOnError(t *testing.T) {
	deps, root := upgradeTestDeps(t, false)

	legacy := filepath.Join(root, ".agent-layer", ".env.bak")
	if err := os.WriteFile(legacy, []byte("recovery"), 0600); err != nil {
		t.Fatal(err)
	}

	deps.installRun = func(string, install.Options) error { return errors.New("boom") }

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		var stdout bytes.Buffer
		cmd.SetArgs([]string{"--yes", "--apply-managed-updates"})
		cmd.SetOut(&stdout)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(bytes.NewBufferString(""))

		err := cmd.Execute()
		// #nosec G304 -- fixed legacy backup path inside the test temporary repository.
		data, readErr := os.ReadFile(legacy)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(data) != "recovery" {
			t.Fatal("legacy backup changed during failed upgrade")
		}
		if _, statErr := os.Stat(filepath.Join(root, ".agent-layer", "state", "wizard-backups", ".env.bak")); !os.IsNotExist(statErr) {
			t.Fatalf("backup migrated during failed upgrade: %v", statErr)
		}

		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(stdout.String(), messages.UpgradeSuccessful) {
			t.Fatal("success message should not appear when upgrade fails")
		}
	})
}

func TestUpgradeCmd_RunsSyncAfterSuccessfulInstall(t *testing.T) {
	deps, root := upgradeTestDeps(t, false)

	var syncCalls int
	var syncRoot string
	deps.syncRun = func(_ context.Context, gotRoot string) (*alsync.Result, error) {
		syncCalls++
		syncRoot = gotRoot
		return &alsync.Result{}, nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		var stdout bytes.Buffer
		cmd.SetArgs([]string{"--yes", "--apply-managed-updates"})
		cmd.SetOut(&stdout)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(bytes.NewBufferString(""))

		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute upgrade: %v", err)
		}
		if syncCalls != 1 {
			t.Fatalf("syncRun called %d times, want 1", syncCalls)
		}
		if canonicalPath(syncRoot) != canonicalPath(root) {
			t.Fatalf("syncRun root = %q, want %q", syncRoot, root)
		}
		out := stdout.String()
		if !strings.Contains(out, messages.UpgradeRunningSync) {
			t.Fatalf("expected %q in stdout, got %q", messages.UpgradeRunningSync, out)
		}
		if !strings.Contains(out, messages.UpgradeSuccessful) {
			t.Fatalf("expected %q in stdout, got %q", messages.UpgradeSuccessful, out)
		}
	})
}

func TestUpgradeCmd_SyncWarningsPrintedToStderr(t *testing.T) {
	deps, root := upgradeTestDeps(t, false)

	deps.syncRun = func(context.Context, string) (*alsync.Result, error) {
		return &alsync.Result{
			Warnings: []warnings.Warning{{Message: "trusted folders not set"}},
		}, nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		var stdout, stderr bytes.Buffer
		cmd.SetArgs([]string{"--yes", "--apply-managed-updates"})
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetIn(bytes.NewBufferString(""))

		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute upgrade: %v", err)
		}
		if !strings.Contains(stderr.String(), "trusted folders not set") {
			t.Fatalf("expected sync warning in stderr, got %q", stderr.String())
		}
		if !strings.Contains(stdout.String(), messages.UpgradeSuccessful) {
			t.Fatalf("expected %q in stdout, got %q", messages.UpgradeSuccessful, stdout.String())
		}
	})
}

func TestUpgradeCmd_SyncFailureWrappedNonFatalLoud(t *testing.T) {
	deps, root := upgradeTestDeps(t, false)

	legacy := filepath.Join(root, ".agent-layer", ".env.bak")
	if err := os.WriteFile(legacy, []byte("recovery"), 0600); err != nil {
		t.Fatal(err)
	}

	syncErr := errors.New("config invalid")
	deps.syncRun = func(context.Context, string) (*alsync.Result, error) {
		return nil, syncErr
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		var stdout bytes.Buffer
		cmd.SetArgs([]string{"--yes", "--apply-managed-updates"})
		cmd.SetOut(&stdout)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(bytes.NewBufferString(""))

		err := cmd.Execute()
		// #nosec G304 -- fixed legacy backup path inside the test temporary repository.
		data, readErr := os.ReadFile(legacy)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(data) != "recovery" {
			t.Fatal("legacy backup changed during failed upgrade")
		}
		if _, statErr := os.Stat(filepath.Join(root, ".agent-layer", "state", "wizard-backups", ".env.bak")); !os.IsNotExist(statErr) {
			t.Fatalf("backup migrated during failed upgrade: %v", statErr)
		}

		if err == nil {
			t.Fatal("expected error from upgrade when sync fails")
		}
		if !errors.Is(err, syncErr) {
			t.Fatalf("expected wrapped sync error, got %v", err)
		}
		if !strings.Contains(err.Error(), "upgrade applied") {
			t.Fatalf("expected error to indicate upgrade succeeded, got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "al sync") {
			t.Fatalf("expected error to suggest `al sync`, got %q", err.Error())
		}
		if strings.Contains(stdout.String(), messages.UpgradeSuccessful) {
			t.Fatalf("upgrade-successful banner should not appear when sync fails, got %q", stdout.String())
		}
	})
}

func TestUpgradeCmd_SyncNotRunWhenInstallFails(t *testing.T) {
	deps, root := upgradeTestDeps(t, false)

	deps.installRun = func(string, install.Options) error { return errors.New("install boom") }

	syncCalled := false
	deps.syncRun = func(context.Context, string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		cmd.SetArgs([]string{"--yes", "--apply-managed-updates"})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(bytes.NewBufferString(""))

		if err := cmd.Execute(); err == nil {
			t.Fatal("expected install error")
		}
	})
	if syncCalled {
		t.Fatal("syncRun must not be called when install fails")
	}
}

func TestUpgradeCmd_InteractiveWiresPrompter(t *testing.T) {
	deps, root := upgradeTestDeps(t, true)

	var captured install.Options
	deps.installRun = func(gotRoot string, opts install.Options) error {
		if canonicalPath(gotRoot) != canonicalPath(root) {
			t.Fatalf("installRun root = %q, want %q", gotRoot, root)
		}
		captured = opts
		return nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		cmd.SetArgs([]string{})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(bytes.NewBufferString(""))

		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute upgrade: %v", err)
		}
	})

	if !captured.Overwrite {
		t.Fatalf("captured opts.Overwrite = false, want true")
	}
	if captured.Prompter == nil {
		t.Fatal("captured opts.Prompter = nil, want non-nil")
	}
	promptFuncs := captured.Prompter
	if promptFuncs.OverwriteAllUnifiedPreviewFunc == nil ||
		promptFuncs.OverwritePreviewFunc == nil ||
		promptFuncs.DeleteUnknownAllFunc == nil ||
		promptFuncs.DeleteUnknownFunc == nil ||
		promptFuncs.DeleteUnknownTmpAllFunc == nil {
		t.Fatalf("expected all prompt callbacks to be wired: %+v", promptFuncs)
	}
}

func TestUpgradeCmd_InteractiveApplyManagedAutoApprovesOnlyManaged(t *testing.T) {
	deps, root := upgradeTestDeps(t, true)

	var captured install.Options
	deps.installRun = func(gotRoot string, opts install.Options) error {
		if canonicalPath(gotRoot) != canonicalPath(root) {
			t.Fatalf("installRun root = %q, want %q", gotRoot, root)
		}
		captured = opts
		return nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		cmd.SetArgs([]string{"--apply-managed-updates"})
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetIn(bytes.NewBufferString(""))

		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute upgrade: %v", err)
		}
		errText := stderr.String()
		if !strings.Contains(errText, messages.UpgradeSkipMemoryUpdatesInfo) {
			t.Fatalf("expected skip-memory note, got %q", errText)
		}
		if !strings.Contains(errText, messages.UpgradeSkipDeletionsInfo) {
			t.Fatalf("expected skip-deletions note, got %q", errText)
		}
	})

	wantPolicy := install.ApplyPolicy{ApplyManagedUpdates: true}
	if captured.ApplyPolicy != wantPolicy {
		t.Fatalf("captured opts.ApplyPolicy = %+v, want %+v", captured.ApplyPolicy, wantPolicy)
	}
	if captured.Prompter == nil {
		t.Fatal("captured opts.Prompter = nil, want interactive prompter")
	}
}

func TestUpgradeCmd_MissingAgentLayerErrors(t *testing.T) {
	root := t.TempDir()

	deps := defaultCLIDeps()
	deps.isTerminal = func() bool { return true }

	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		cmd.SetArgs([]string{"--yes", "--apply-managed-updates"})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(bytes.NewBufferString(""))

		err := cmd.Execute()
		if err == nil {
			t.Fatal("expected error")
		}
		if err.Error() != messages.RootMissingAgentLayer {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestUpgradeCmd_InvalidDiffLines(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(defaultCLIDeps())
		cmd.SetArgs([]string{"--yes", "--apply-managed-updates", "--diff-lines=0"})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(bytes.NewBufferString(""))

		err := cmd.Execute()
		if err == nil {
			t.Fatal("expected error for invalid --diff-lines")
		}
		if !strings.Contains(err.Error(), "invalid value for --diff-lines") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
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

func TestWriteMigrationReportSection_BreakingAnnotation(t *testing.T) {
	report := install.UpgradeMigrationReport{
		TargetVersion:       "0.9.0",
		SourceVersion:       "0.8.8",
		SourceVersionOrigin: install.UpgradeMigrationSourcePin,
		Entries: []install.UpgradeMigrationEntry{
			{
				ID:              "d-migrate-all-skills-to-directory-format",
				Kind:            "migrate_skills_format",
				Status:          install.UpgradeMigrationStatusPlanned,
				Rationale:       "Migrate flat-format skills",
				Breaking:        true,
				BreakingNotice:  "Slash-commands are being renamed to skills and converted to directory format.",
				BreakingDetails: []string{".agent-layer/slash-commands/<name>.md  →  .agent-layer/skills/<name>/SKILL.md"},
			},
		},
	}

	var buf bytes.Buffer
	ew := &errWriter{w: &buf}
	writeMigrationReportSection(ew, report)
	if ew.err != nil {
		t.Fatalf("writeMigrationReportSection: %v", ew.err)
	}

	out := buf.String()
	if !strings.Contains(out, "BREAKING CHANGE: Slash-commands are being renamed") {
		t.Errorf("expected BREAKING CHANGE annotation from manifest, got:\n%s", out)
	}
	if !strings.Contains(out, ".agent-layer/slash-commands/<name>.md") {
		t.Errorf("expected breaking detail from manifest, got:\n%s", out)
	}
	if !strings.Contains(out, "Run 'al upgrade' to confirm and apply the migration") {
		t.Errorf("expected guidance to run 'al upgrade', got:\n%s", out)
	}
}

func TestWriteMigrationReportSection_NonBreakingNoAnnotation(t *testing.T) {
	report := install.UpgradeMigrationReport{
		TargetVersion:       "0.7.0",
		SourceVersion:       "0.6.0",
		SourceVersionOrigin: install.UpgradeMigrationSourcePin,
		Entries: []install.UpgradeMigrationEntry{
			{
				ID:        "d-some-rename",
				Kind:      "rename_file",
				Status:    install.UpgradeMigrationStatusPlanned,
				Rationale: "Rename old file",
			},
		},
	}

	var buf bytes.Buffer
	ew := &errWriter{w: &buf}
	writeMigrationReportSection(ew, report)
	if ew.err != nil {
		t.Fatalf("writeMigrationReportSection: %v", ew.err)
	}

	out := buf.String()
	if strings.Contains(out, "BREAKING") {
		t.Errorf("non-breaking entry should NOT have BREAKING annotation, got:\n%s", out)
	}
}

func TestWriteMigrationReportSection_SkippedBreakingNoAnnotation(t *testing.T) {
	report := install.UpgradeMigrationReport{
		TargetVersion:       "0.9.0",
		SourceVersion:       "unknown",
		SourceVersionOrigin: install.UpgradeMigrationSourceUnknown,
		Entries: []install.UpgradeMigrationEntry{
			{
				ID:             "d-migrate-all-skills-to-directory-format",
				Kind:           "migrate_skills_format",
				Status:         install.UpgradeMigrationStatusSkippedUnknownSource,
				Rationale:      "Migrate flat-format skills",
				SkipReason:     "source version is unknown",
				Breaking:       true,
				BreakingNotice: "Slash-commands are being renamed to skills.",
			},
		},
	}

	var buf bytes.Buffer
	ew := &errWriter{w: &buf}
	writeMigrationReportSection(ew, report)
	if ew.err != nil {
		t.Fatalf("writeMigrationReportSection: %v", ew.err)
	}

	out := buf.String()
	if strings.Contains(out, "BREAKING") {
		t.Errorf("skipped breaking entry should NOT have BREAKING annotation, got:\n%s", out)
	}
	if !strings.Contains(out, "reason:") {
		t.Errorf("expected skip reason in output, got:\n%s", out)
	}
}

func TestWriteMigrationReportSection_SkippedSourceTooOldBreakingNoAnnotation(t *testing.T) {
	report := install.UpgradeMigrationReport{
		TargetVersion:       "0.9.0",
		SourceVersion:       "0.5.0",
		SourceVersionOrigin: install.UpgradeMigrationSourcePin,
		Entries: []install.UpgradeMigrationEntry{
			{
				ID:             "d-migrate-all-skills-to-directory-format",
				Kind:           "migrate_skills_format",
				Status:         install.UpgradeMigrationStatusSkippedSourceTooOld,
				Rationale:      "Migrate flat-format skills",
				SkipReason:     "source version 0.5.0 is older than min prior version 0.8.0",
				Breaking:       true,
				BreakingNotice: "Slash-commands are being renamed to skills.",
			},
		},
	}

	var buf bytes.Buffer
	ew := &errWriter{w: &buf}
	writeMigrationReportSection(ew, report)
	if ew.err != nil {
		t.Fatalf("writeMigrationReportSection: %v", ew.err)
	}

	out := buf.String()
	if strings.Contains(out, "BREAKING") {
		t.Errorf("skipped breaking entry should NOT have BREAKING annotation, got:\n%s", out)
	}
	if !strings.Contains(out, "reason:") {
		t.Errorf("expected skip reason in output, got:\n%s", out)
	}
}

func TestUpgradeCmd_BackupMigrationFailure(t *testing.T) {
	deps, root := upgradeTestDeps(t, false)
	legacy := filepath.Join(root, ".agent-layer", ".env.bak")
	if err := os.WriteFile(legacy, []byte("recovery"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "state"), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	testutil.WithWorkingDir(t, root, func() {
		cmd := newUpgradeCmd(deps)
		var stdout bytes.Buffer
		cmd.SetArgs([]string{"--yes", "--apply-managed-updates"})
		cmd.SetOut(&stdout)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(bytes.NewBufferString(""))
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "must be a real directory") {
			t.Fatalf("expected backup migration failure, got %v", err)
		}
		if strings.Contains(stdout.String(), messages.UpgradeSuccessful) {
			t.Fatal("success message printed on migration failure")
		}
		// #nosec G304 -- fixed legacy backup path inside the test temporary repository.
		data, readErr := os.ReadFile(legacy)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(data) != "recovery" {
			t.Fatal("legacy backup lost on migration failure")
		}
	})
}

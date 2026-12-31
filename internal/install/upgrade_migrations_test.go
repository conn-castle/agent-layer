package install

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/version"
)

func TestLoadUpgradeMigrationManifestByVersion(t *testing.T) {
	manifest, manifestPath, err := loadUpgradeMigrationManifestByVersion("0.7.0")
	if err != nil {
		t.Fatalf("load migration manifest: %v", err)
	}
	if manifestPath != "migrations/0.7.0.json" {
		t.Fatalf("manifest path = %q, want %q", manifestPath, "migrations/0.7.0.json")
	}
	if manifest.TargetVersion != "0.7.0" {
		t.Fatalf("target_version = %q, want %q", manifest.TargetVersion, "0.7.0")
	}
	if manifest.MinPriorVersion == "" {
		t.Fatal("expected min_prior_version")
	}
}

func TestLoadUpgradeMigrationManifestByVersion_Missing(t *testing.T) {
	_, _, err := loadUpgradeMigrationManifestByVersion("9.9.9")
	if err == nil {
		t.Fatal("expected missing manifest error")
	}
	if got := err.Error(); !containsAll(got, "missing migration manifest", "9.9.9", "migrations/9.9.9.json") {
		t.Fatalf("unexpected missing manifest error: %v", err)
	}
}

func TestPlanUpgradeMigrations_SourceTooOldSkipsSourceDependent(t *testing.T) {
	root := t.TempDir()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin dir: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte("0.5.0\n"), 0o600); err != nil {
		t.Fatalf("write pin: %v", err)
	}

	withMigrationManifestOverride(t, "0.7.0", `{
  "schema_version": 1,
  "target_version": "0.7.0",
  "min_prior_version": "0.6.0",
  "operations": [
    {
      "id": "dep_delete",
      "kind": "delete_file",
      "rationale": "Delete removed managed file",
      "path": "docs/agent-layer/LEGACY.md"
    }
  ]
}`)

	inst := &installer{root: root, pinVersion: "0.7.0", sys: RealSystem{}}
	plan, err := inst.planUpgradeMigrations()
	if err != nil {
		t.Fatalf("planUpgradeMigrations: %v", err)
	}
	if plan.report.SourceVersion != "0.5.0" {
		t.Fatalf("source version = %q, want %q", plan.report.SourceVersion, "0.5.0")
	}
	if plan.report.SourceVersionOrigin != UpgradeMigrationSourcePin {
		t.Fatalf("source origin = %q, want %q", plan.report.SourceVersionOrigin, UpgradeMigrationSourcePin)
	}
	if len(plan.report.Entries) != 1 {
		t.Fatalf("expected 1 report entry, got %d", len(plan.report.Entries))
	}
	if plan.report.Entries[0].Status != UpgradeMigrationStatusSkippedSourceTooOld {
		t.Fatalf("status = %q, want %q", plan.report.Entries[0].Status, UpgradeMigrationStatusSkippedSourceTooOld)
	}
	if len(plan.executable) != 0 {
		t.Fatalf("expected no executable migrations, got %#v", plan.executable)
	}
}

func TestPlanUpgradeMigrationsRecoversSourceVersionWithoutPin(t *testing.T) {
	for _, test := range []struct {
		name       string
		version    string
		wantOrigin UpgradeMigrationSourceOrigin
		seed       func(*testing.T, string, *installer)
	}{
		{
			name:       "managed baseline",
			version:    "0.6.0",
			wantOrigin: UpgradeMigrationSourceBaseline,
			seed: func(t *testing.T, root string, _ *installer) {
				t.Helper()
				now := time.Now().UTC().Format(time.RFC3339)
				state := managedBaselineState{
					SchemaVersion: baselineStateSchemaVersion, BaselineVersion: "0.6.0",
					Source: baselineStateSourceWrittenByUpgrade, CreatedAt: now, UpdatedAt: now,
					Files: []manifestFileEntry{{Path: filepath.ToSlash(filepath.Join("docs", "agent-layer", "CONTEXT.md")), FullHashNormalized: "hash"}},
				}
				if err := writeManagedBaselineState(root, RealSystem{}, state); err != nil {
					t.Fatalf("write managed baseline: %v", err)
				}
			},
		},
		{
			name:       "latest upgrade snapshot",
			version:    "0.6.1",
			wantOrigin: UpgradeMigrationSourceSnapshot,
			seed: func(t *testing.T, _ string, inst *installer) {
				t.Helper()
				dir := inst.upgradeSnapshotDirPath()
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatalf("mkdir snapshot dir: %v", err)
				}
				snapshot := upgradeSnapshot{
					SchemaVersion: upgradeSnapshotSchemaVersion, SnapshotID: "source",
					CreatedAtUTC: time.Now().UTC().Format(time.RFC3339), Status: upgradeSnapshotStatusApplied,
					Entries: []upgradeSnapshotEntry{{
						Path: pinVersionRelPath, Kind: upgradeSnapshotEntryKindFile,
						ContentBase64: base64.StdEncoding.EncodeToString([]byte("0.6.1\n")),
					}},
				}
				if err := writeUpgradeSnapshotFile(filepath.Join(dir, "source.json"), snapshot, RealSystem{}); err != nil {
					t.Fatalf("write upgrade snapshot: %v", err)
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			withMigrationManifestOverride(t, "0.7.0", `{
  "schema_version": 1,
  "target_version": "0.7.0",
  "min_prior_version": "0.6.0",
  "operations": [{
    "id": "source_dependent",
    "kind": "delete_file",
    "rationale": "exercise source-gated migration",
    "path": "legacy.txt"
  }]
}`)
			inst := &installer{root: root, pinVersion: "0.7.0", sys: RealSystem{}}
			test.seed(t, root, inst)

			plan, err := inst.planUpgradeMigrations()
			if err != nil {
				t.Fatalf("plan migrations: %v", err)
			}
			if plan.report.SourceVersion != test.version || plan.report.SourceVersionOrigin != test.wantOrigin {
				t.Fatalf("source = %q (%q), want %q (%q)", plan.report.SourceVersion, plan.report.SourceVersionOrigin, test.version, test.wantOrigin)
			}
			if len(plan.executable) != 1 || plan.executable[0].ID != "source_dependent" {
				t.Fatalf("source-dependent migration was not planned: %#v", plan.executable)
			}
		})
	}
}

func TestPlanUpgradeMigrations_RollbackTargetsIncludeRenameDestination(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, pinVersionRelPath), []byte("0.6.0\n"), 0o600))
	legacyPath := filepath.Join(root, ".agent-layer", "legacy.md")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatalf("mkdir legacy dir: %v", err)
	}
	if err := os.WriteFile(legacyPath, []byte("legacy\n"), 0o600); err != nil {
		t.Fatalf("write legacy file: %v", err)
	}

	withMigrationManifestOverride(t, "0.7.0", `{
  "schema_version": 1,
  "target_version": "0.7.0",
  "min_prior_version": "0.6.0",
  "operations": [
    {
      "id": "rename_managed",
      "kind": "rename_file",
      "rationale": "Move managed file",
      "source_agnostic": true,
      "from": ".agent-layer/legacy.md",
      "to": ".agent-layer/new.md"
    }
  ]
}`)

	inst := &installer{root: root, pinVersion: "0.7.0", sys: RealSystem{}}
	plan, err := inst.planUpgradeMigrations()
	if err != nil {
		t.Fatalf("planUpgradeMigrations: %v", err)
	}
	legacyAbs := filepath.Clean(filepath.Join(root, ".agent-layer", "legacy.md"))
	newAbs := filepath.Clean(filepath.Join(root, ".agent-layer", "new.md"))
	if !slices.Contains(plan.rollbackTargets, legacyAbs) {
		t.Fatalf("rollback targets missing legacy path %q: %#v", legacyAbs, plan.rollbackTargets)
	}
	if !slices.Contains(plan.rollbackTargets, newAbs) {
		t.Fatalf("rollback targets missing rename destination %q: %#v", newAbs, plan.rollbackTargets)
	}
}

func TestRunMigrations_AppliesAndReportsStatus(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, pinVersionRelPath), []byte("0.6.0\n"), 0o600))
	legacyPath := filepath.Join(root, ".agent-layer", "legacy.md")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatalf("mkdir legacy dir: %v", err)
	}
	if err := os.WriteFile(legacyPath, []byte("legacy\n"), 0o600); err != nil {
		t.Fatalf("write legacy file: %v", err)
	}

	withMigrationManifestOverride(t, "0.7.0", `{
  "schema_version": 1,
  "target_version": "0.7.0",
  "min_prior_version": "0.6.0",
  "operations": [
    {
      "id": "rename_managed",
      "kind": "rename_file",
      "rationale": "Move managed file",
      "source_agnostic": true,
      "from": ".agent-layer/legacy.md",
      "to": ".agent-layer/new.md"
    }
  ]
}`)

	var warn bytes.Buffer
	inst := &installer{root: root, pinVersion: "0.7.0", sys: RealSystem{}, warnWriter: &warn}
	if err := inst.prepareUpgradeMigrations(); err != nil {
		t.Fatalf("prepareUpgradeMigrations: %v", err)
	}
	if err := inst.runMigrations(); err != nil {
		t.Fatalf("runMigrations: %v", err)
	}

	if _, err := os.Stat(filepath.Join(root, ".agent-layer", "new.md")); err != nil {
		t.Fatalf("expected renamed destination to exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agent-layer", "legacy.md")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy source to be removed, stat err = %v", err)
	}
	require.Len(t, inst.migrations.report.Entries, 1)
	require.Equal(t, UpgradeMigrationStatusApplied, inst.migrations.report.Entries[0].Status)
	if !containsAll(warn.String(), "Migration report:", "rename_managed") {
		t.Fatalf("expected migration report output in warnings, got %q", warn.String())
	}
}

func TestBuildUpgradePlan_ManifestCoverageSkipsHashRenameInference(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	seedWorkflowBundleForTest(t, root)
	implementPath := filepath.Join(root, ".agent-layer", "skills", "dispatch-agent", "SKILL.md")
	if err := os.Remove(implementPath); err != nil {
		t.Fatalf("remove implement: %v", err)
	}
	implementTemplate, err := templates.Read("skills-catalog/dispatch-agent/SKILL.md")
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	legacyPath := filepath.Join(root, ".agent-layer", "skills", "implement-legacy.md")
	if err := os.WriteFile(legacyPath, implementTemplate, 0o600); err != nil {
		t.Fatalf("write legacy path: %v", err)
	}

	withMigrationManifestOverride(t, "1.1.0", `{
  "schema_version": 1,
  "target_version": "1.1.0",
  "min_prior_version": "1.0.0",
  "operations": [
    {
      "id": "rename_implement",
      "kind": "rename_file",
      "rationale": "Move legacy skill path",
      "from": ".agent-layer/skills/implement-legacy.md",
      "to": ".agent-layer/skills/dispatch-agent/SKILL.md"
    }
  ]
}`)

	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{TargetPinVersion: "1.1.0", System: RealSystem{}})
	if err != nil {
		t.Fatalf("build upgrade plan: %v", err)
	}
	if len(plan.TemplateRenames) != 0 {
		t.Fatalf("expected hash-rename inference to be filtered by manifest coverage, got %#v", plan.TemplateRenames)
	}
	if findUpgradeChange(plan.TemplateAdditions, ".agent-layer/skills/dispatch-agent/SKILL.md") != nil {
		t.Fatal("expected manifest-covered addition to be filtered")
	}
	if findUpgradeChange(plan.TemplateRemovalsOrOrphans, ".agent-layer/skills/implement-legacy.md") != nil {
		t.Fatal("expected manifest-covered orphan to be filtered")
	}
	if len(plan.MigrationReport.Entries) != 1 {
		t.Fatalf("expected one migration report entry, got %d", len(plan.MigrationReport.Entries))
	}
	if plan.MigrationReport.Entries[0].Status != UpgradeMigrationStatusPlanned {
		t.Fatalf("migration status = %q, want %q", plan.MigrationReport.Entries[0].Status, UpgradeMigrationStatusPlanned)
	}
}

func TestBuildUpgradePlan_ManifestCoverageFiltersTemplateUpdates(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}

	blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	if err := os.WriteFile(blockPath, []byte("# custom block\n"), 0o600); err != nil {
		t.Fatalf("write custom gitignore.block: %v", err)
	}

	withMigrationManifestOverride(t, "1.1.0", `{
  "schema_version": 1,
  "target_version": "1.1.0",
  "min_prior_version": "1.0.0",
  "operations": [
    {
      "id": "cover_update_path",
      "kind": "delete_generated_artifact",
      "rationale": "Cover path to suppress template update diff",
      "source_agnostic": true,
      "path": ".agent-layer/gitignore.block"
    }
  ]
}`)

	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{TargetPinVersion: "1.1.0", System: RealSystem{}})
	if err != nil {
		t.Fatalf("build upgrade plan: %v", err)
	}
	if findUpgradeChange(plan.TemplateUpdates, ".agent-layer/gitignore.block") != nil {
		t.Fatalf("expected manifest-covered update to be filtered from template updates: %#v", plan.TemplateUpdates)
	}
}

func TestBuildUpgradePlan_NoopMigrationDoesNotHideTemplateChange(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	seedWorkflowBundleForTest(t, root)

	// Remove implement/SKILL.md so the template system would add it back.
	implementPath := filepath.Join(root, ".agent-layer", "skills", "dispatch-agent", "SKILL.md")
	if err := os.Remove(implementPath); err != nil {
		t.Fatalf("remove implement: %v", err)
	}
	// Do NOT create the legacy source file — the rename will no-op because
	// the source is absent. The plan must still show implement/SKILL.md as an
	// addition so the user knows the template writer will create it.
	withMigrationManifestOverride(t, "1.1.0", `{
  "schema_version": 1,
  "target_version": "1.1.0",
  "min_prior_version": "1.0.0",
  "operations": [
    {
      "id": "rename_implement",
      "kind": "rename_file",
      "rationale": "Move legacy skill path",
      "source_agnostic": true,
      "from": ".agent-layer/skills/implement-legacy.md",
      "to": ".agent-layer/skills/dispatch-agent/SKILL.md"
    }
  ]
}`)

	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{TargetPinVersion: "1.1.0", System: RealSystem{}})
	if err != nil {
		t.Fatalf("build upgrade plan: %v", err)
	}
	// The rename source doesn't exist, so the migration will no-op. The
	// destination path must NOT be filtered from additions.
	if findUpgradeChange(plan.TemplateAdditions, ".agent-layer/skills/dispatch-agent/SKILL.md") == nil {
		t.Fatal("expected no-op migration destination to appear as template addition in plan")
	}
}

func TestRun_UpgradeRoundTripWithMigrationManifest(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	seedWorkflowBundleForTest(t, root)

	implementPath := filepath.Join(root, ".agent-layer", "skills", "dispatch-agent", "SKILL.md")
	if err := os.Remove(implementPath); err != nil {
		t.Fatalf("remove implement: %v", err)
	}
	implementTemplate, err := templates.Read("skills-catalog/dispatch-agent/SKILL.md")
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	legacyPath := filepath.Join(root, ".agent-layer", "skills", "implement-legacy.md")
	if err := os.WriteFile(legacyPath, implementTemplate, 0o600); err != nil {
		t.Fatalf("write legacy path: %v", err)
	}

	withMigrationManifestOverride(t, "1.1.0", `{
  "schema_version": 1,
  "target_version": "1.1.0",
  "min_prior_version": "1.0.0",
  "operations": [
    {
      "id": "rename_implement",
      "kind": "rename_file",
      "rationale": "Move legacy skill path",
      "from": ".agent-layer/skills/implement-legacy.md",
      "to": ".agent-layer/skills/dispatch-agent/SKILL.md"
    }
  ]
}`)

	if err := Run(root, Options{System: RealSystem{}, Overwrite: true, Prompter: autoApprovePrompter(), PinVersion: "1.1.0"}); err != nil {
		t.Fatalf("upgrade run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agent-layer", "skills", "dispatch-agent", "SKILL.md")); err != nil {
		t.Fatalf("expected implement after migration+upgrade: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agent-layer", "skills", "implement-legacy.md")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy file to be removed, stat err = %v", err)
	}
}

func TestExecuteConfigSetDefaultMigration_CallsPrompt(t *testing.T) {
	root := t.TempDir()

	// Write a config file missing the key.
	configDir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte("[agents]\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var promptedKey string
	var promptedValue any
	var promptedRationale string
	prompter := &PromptFuncs{
		OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) { return true, true, nil },
		OverwritePreviewFunc:           func(DiffPreview) (bool, error) { return true, nil },
		DeleteUnknownAllFunc:           func([]string) (bool, error) { return true, nil },
		DeleteUnknownFunc:              func(string) (bool, error) { return true, nil },
		ConfigSetDefaultFunc: func(key string, manifestValue any, rationale string, field *config.FieldDef) (any, error) {
			promptedKey = key
			promptedValue = manifestValue
			promptedRationale = rationale
			return true, nil // User chooses true instead of false
		},
	}

	inst := &installer{root: root, prompter: prompter, sys: RealSystem{}}
	op := upgradeMigrationOperation{
		ID:        "add-test-key",
		Kind:      upgradeMigrationKindConfigSetDefault,
		Key:       "agents.test-agent.enabled",
		Value:     []byte(`false`),
		Rationale: "New agent added for testing.",
	}
	changed, err := inst.executeConfigSetDefaultMigration(op)
	if err != nil {
		t.Fatalf("executeConfigSetDefaultMigration: %v", err)
	}
	if !changed {
		t.Fatal("expected migration to report changed")
	}

	// Verify prompt was called with correct arguments.
	if promptedKey != "agents.test-agent.enabled" {
		t.Fatalf("prompted key = %q, want %q", promptedKey, "agents.test-agent.enabled")
	}
	if promptedValue != false {
		t.Fatalf("prompted manifest value = %v, want false", promptedValue)
	}
	if promptedRationale != "New agent added for testing." {
		t.Fatalf("prompted rationale = %q, want %q", promptedRationale, "New agent added for testing.")
	}

	// Verify the user's chosen value (true) was written, not the manifest default (false).
	data, err := os.ReadFile(filepath.Join(configDir, "config.toml")) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(data), "enabled = true") {
		t.Fatalf("expected user-chosen value 'enabled = true' in config, got:\n%s", string(data))
	}
}

func TestExecuteConfigSetDefaultMigration_NoPromptUsesDefault(t *testing.T) {
	root := t.TempDir()

	// Write a config file missing the key.
	configDir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte("[agents]\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// No ConfigSetDefaultFunc — should use the manifest's default value.
	prompter := autoApprovePrompter()
	inst := &installer{root: root, prompter: prompter, sys: RealSystem{}}
	op := upgradeMigrationOperation{
		ID:        "add-test-key",
		Kind:      upgradeMigrationKindConfigSetDefault,
		Key:       "agents.test-agent.enabled",
		Value:     []byte(`false`),
		Rationale: "New agent added for testing.",
	}
	changed, err := inst.executeConfigSetDefaultMigration(op)
	if err != nil {
		t.Fatalf("executeConfigSetDefaultMigration: %v", err)
	}
	if !changed {
		t.Fatal("expected migration to report changed")
	}

	// Verify the manifest default (false) was written.
	data, err := os.ReadFile(filepath.Join(configDir, "config.toml")) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(data), "enabled = false") {
		t.Fatalf("expected manifest default 'enabled = false' in config, got:\n%s", string(data))
	}
}

func TestExecuteConfigDeleteKeyMigration_DeletesLeaf(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeMigrationConfigForTest(t, root, strings.Join([]string{
		"[agents.gemini]",
		"enabled = true",
		`model = "custom"`,
	}, "\n"))

	inst := &installer{root: root, sys: RealSystem{}}
	changed, err := inst.executeConfigDeleteKeyMigration("agents.gemini.model")
	if err != nil {
		t.Fatalf("executeConfigDeleteKeyMigration: %v", err)
	}
	if !changed {
		t.Fatal("expected migration to report changed")
	}

	data, err := os.ReadFile(cfgPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	got := string(data)
	if strings.Contains(got, "model") {
		t.Fatalf("expected model key deleted, got:\n%s", got)
	}
	if !strings.Contains(got, "enabled = true") {
		t.Fatalf("expected enabled key preserved, got:\n%s", got)
	}
}

func TestExecuteConfigDeleteKeyMigration_DeletesTableAndPrunesParents(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeMigrationConfigForTest(t, root, strings.Join([]string{
		"[agents.gemini]",
		"enabled = true",
		`model = "custom"`,
		"",
		"[warnings]",
		"instruction_token_threshold = 10000",
	}, "\n"))

	inst := &installer{root: root, sys: RealSystem{}}
	changed, err := inst.executeConfigDeleteKeyMigration("agents.gemini")
	if err != nil {
		t.Fatalf("executeConfigDeleteKeyMigration: %v", err)
	}
	if !changed {
		t.Fatal("expected migration to report changed")
	}

	data, err := os.ReadFile(cfgPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	got := string(data)
	if strings.Contains(got, "gemini") || strings.Contains(got, "[agents]") {
		t.Fatalf("expected gemini table and empty agents parent pruned, got:\n%s", got)
	}
	if !strings.Contains(got, "[warnings]") {
		t.Fatalf("expected unrelated table preserved, got:\n%s", got)
	}
}

func TestExecuteConfigDeleteKeyMigration_IdempotentWhenMissing(t *testing.T) {
	root := t.TempDir()
	writeMigrationConfigForTest(t, root, "[agents]\n")

	inst := &installer{root: root, sys: RealSystem{}}
	changed, err := inst.executeConfigDeleteKeyMigration("agents.gemini")
	if err != nil {
		t.Fatalf("executeConfigDeleteKeyMigration: %v", err)
	}
	if changed {
		t.Fatal("expected missing key deletion to be a no-op")
	}
}

func TestValidateUpgradeMigrationOperation_ConfigDeleteKeyRequiresValidKey(t *testing.T) {
	err := validateUpgradeMigrationOperation(upgradeMigrationOperation{
		ID:        "delete-bad-key",
		Kind:      upgradeMigrationKindConfigDeleteKey,
		Key:       "agents..gemini",
		Rationale: "Delete invalid key for test.",
	})
	if err == nil {
		t.Fatal("expected invalid config_delete_key operation to fail validation")
	}
	if !strings.Contains(err.Error(), "invalid key") {
		t.Fatalf("expected invalid-key validation error, got %v", err)
	}
}

func TestConfigRenameMigrationRejectsConflictingDestinationWithoutMutation(t *testing.T) {
	root := t.TempDir()
	content := "[from]\nkey = \"source\"\n[to]\nkey = \"destination\"\n"
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	op := upgradeMigrationOperation{
		ID:        "rename-conflict",
		Kind:      upgradeMigrationKindConfigRenameKey,
		Rationale: "move a configuration key",
		From:      "from.key",
		To:        "to.key",
	}
	changed, err := (&installer{root: root, sys: RealSystem{}}).executeUpgradeMigrationOperation(op)
	if err == nil || !strings.Contains(err.Error(), "config key rename conflict") || changed {
		t.Fatalf("conflicting rename = changed %v, error %v", changed, err)
	}
	data, readErr := os.ReadFile(configPath) // #nosec G304 -- test-owned path.
	if readErr != nil || string(data) != content {
		t.Fatalf("conflicting rename mutated config: %q, %v", data, readErr)
	}
}

func TestConfigRenameMigrationDropsSourceWhenDestinationMatches(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeMigrationConfigForTest(t, root, "[from]\nkey = \"same\"\n[to]\nkey = \"same\"\n")
	changed, err := (&installer{root: root, sys: RealSystem{}}).executeConfigRenameKeyMigration("from.key", "to.key")
	if err != nil || !changed {
		t.Fatalf("matching rename = changed %v, error %v", changed, err)
	}
	data, err := os.ReadFile(cfgPath) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if got := string(data); strings.Contains(got, "from") || !strings.Contains(got, "[to]") {
		t.Fatalf("expected source removed and destination kept, got:\n%s", got)
	}
}

func TestConfigKeyMigrationsPreserveComments(t *testing.T) {
	const unchanged = "text = \"\"\"\r\na\r\nb\"\"\"\r\nlimits = [nan, { max = nan }]\r\n"
	const before = "# top\r\n[from] # header\r\n# note\r\nkey = 'x' # tail\r\n\r\n# docs\r\n[to]\r\nold = 1 # gone\r\nkeep = 0x10\r\n" + unchanged
	const after = "# top\r\n# header\r\n\r\n# docs\r\n[to]\r\n# note\r\nkey = 'x' # tail\r\nkeep = 0x10\r\n" + unchanged
	root := t.TempDir()
	cfgPath := writeMigrationConfigForTest(t, root, before)
	inst := &installer{root: root, sys: RealSystem{}}
	for _, op := range []upgradeMigrationOperation{
		{Kind: upgradeMigrationKindConfigRenameKey, From: "from.key", To: "to.key"},
		{Kind: upgradeMigrationKindConfigDeleteKey, Key: "to.old"},
	} {
		if changed, err := inst.executeUpgradeMigrationOperation(op); err != nil || !changed {
			t.Fatalf("%s = changed %v, error %v", op.Kind, changed, err)
		}
	}
	if data, err := os.ReadFile(cfgPath); err != nil || string(data) != after { // #nosec G304 -- test-owned path.
		t.Fatalf("config = %q, %v; want %q", data, err, after)
	}

	// A table cannot move into an inline table without rewriting its values.
	const inline = "to = { a = 1 }\n[from]\nkey = 1\n"
	cfgPath = writeMigrationConfigForTest(t, root, inline)
	if _, err := inst.executeConfigRenameKeyMigration("from", "to.from"); err == nil || !strings.Contains(err.Error(), "edit it manually") {
		t.Fatalf("unrepresentable rename error = %v", err)
	}
	if data, err := os.ReadFile(cfgPath); err != nil || string(data) != inline { // #nosec G304 -- test-owned path.
		t.Fatalf("failed rename changed config: %q, %v", data, err)
	}
}

func TestConfigMigrationsSkipMissingConfig(t *testing.T) {
	ops := []upgradeMigrationOperation{
		// Invalid key paths pin that the missing-file check precedes key parsing.
		{Kind: upgradeMigrationKindConfigRenameKey, From: "a..b", To: "c"},
		{Kind: upgradeMigrationKindConfigDeleteKey, Key: "a..b"},
		{Kind: upgradeMigrationKindConfigSetDefault, Key: "a..b", Value: []byte(`false`)},
	}
	for _, op := range ops {
		t.Run(string(op.Kind), func(t *testing.T) {
			root := t.TempDir()
			prompter := autoApprovePrompter()
			prompter.ConfigSetDefaultFunc = func(string, any, string, *config.FieldDef) (any, error) {
				t.Fatal("unexpected config default prompt")
				return nil, nil
			}
			changed, err := (&installer{root: root, prompter: prompter, sys: RealSystem{}}).executeUpgradeMigrationOperation(op)
			if err != nil || changed {
				t.Fatalf("missing config = changed %v, error %v", changed, err)
			}
			if _, statErr := os.Stat(filepath.Join(root, ".agent-layer")); !os.IsNotExist(statErr) {
				t.Fatalf("expected no config directory to be created, stat err = %v", statErr)
			}
		})
	}
}

func TestValidateUpgradeMigrationOperation_ConfigReplaceString(t *testing.T) {
	validOp := upgradeMigrationOperation{
		ID:        "replace-client",
		Kind:      upgradeMigrationKindConfigReplaceString,
		Key:       "mcp.servers[].clients[]",
		From:      "gemini",
		To:        "antigravity",
		Rationale: "Replace legacy client ID.",
	}
	if err := validateUpgradeMigrationOperation(validOp); err != nil {
		t.Fatalf("expected valid config_replace_string operation, got %v", err)
	}

	invalidPath := validOp
	invalidPath.Key = "mcp..clients[]"
	if err := validateUpgradeMigrationOperation(invalidPath); err == nil || !strings.Contains(err.Error(), "invalid key") {
		t.Fatalf("expected invalid path error, got %v", err)
	}

	missingValue := validOp
	missingValue.From = ""
	if err := validateUpgradeMigrationOperation(missingValue); err == nil || !strings.Contains(err.Error(), "requires from and to") {
		t.Fatalf("expected missing from/to error, got %v", err)
	}
}

func TestLoadUpgradeMigrationManifest_0_8_1_IsEmpty(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.8.1")
	if err != nil {
		t.Fatalf("load 0.8.1 manifest: %v", err)
	}
	if len(manifest.Operations) != 0 {
		t.Fatalf("expected 0 operations in 0.8.1 (shipped empty), got %d", len(manifest.Operations))
	}
}

func TestLoadUpgradeMigrationManifest_0_8_2_HasConfigSetDefault(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.8.2")
	if err != nil {
		t.Fatalf("load 0.8.2 manifest: %v", err)
	}
	if len(manifest.Operations) != 1 {
		t.Fatalf("expected 1 operation, got %d", len(manifest.Operations))
	}
	op := manifest.Operations[0]
	if op.ID != "add-claude-vscode-enabled" {
		t.Fatalf("op ID = %q, want %q", op.ID, "add-claude-vscode-enabled")
	}
	if op.Kind != upgradeMigrationKindConfigSetDefault {
		t.Fatalf("op kind = %q, want %q", op.Kind, upgradeMigrationKindConfigSetDefault)
	}
	if op.Key != "agents.claude-vscode.enabled" {
		t.Fatalf("op key = %q, want %q", op.Key, "agents.claude-vscode.enabled")
	}
	if !op.SourceAgnostic {
		t.Fatal("expected source_agnostic = true")
	}
	if manifest.MinPriorVersion != "0.8.0" {
		t.Fatalf("min_prior_version = %q, want %q", manifest.MinPriorVersion, "0.8.0")
	}
}

func TestLoadUpgradeMigrationManifest_0_8_8_RenamesAndBackfillsClaudeVSCodeKey(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.8.8")
	if err != nil {
		t.Fatalf("load 0.8.8 manifest: %v", err)
	}
	if len(manifest.Operations) != 2 {
		t.Fatalf("expected 2 operations, got %d", len(manifest.Operations))
	}

	byID := make(map[string]upgradeMigrationOperation, len(manifest.Operations))
	for _, op := range manifest.Operations {
		byID[op.ID] = op
	}

	renameOp, ok := byID["a-rename-claude-vscode-enabled-key"]
	if !ok {
		t.Fatalf("missing rename operation, got IDs: %v", slices.Sorted(maps.Keys(byID)))
	}
	if renameOp.Kind != upgradeMigrationKindConfigRenameKey {
		t.Fatalf("rename op kind = %q, want %q", renameOp.Kind, upgradeMigrationKindConfigRenameKey)
	}
	if renameOp.From != "agents.claude-vscode.enabled" {
		t.Fatalf("rename op from = %q, want %q", renameOp.From, "agents.claude-vscode.enabled")
	}
	if renameOp.To != "agents.claude_vscode.enabled" {
		t.Fatalf("rename op to = %q, want %q", renameOp.To, "agents.claude_vscode.enabled")
	}
	if !renameOp.SourceAgnostic {
		t.Fatal("expected rename op source_agnostic = true")
	}

	defaultOp, ok := byID["b-set-default-claude_vscode-enabled"]
	if !ok {
		t.Fatalf("missing set-default operation, got IDs: %v", slices.Sorted(maps.Keys(byID)))
	}
	if defaultOp.Kind != upgradeMigrationKindConfigSetDefault {
		t.Fatalf("set-default op kind = %q, want %q", defaultOp.Kind, upgradeMigrationKindConfigSetDefault)
	}
	if defaultOp.Key != "agents.claude_vscode.enabled" {
		t.Fatalf("set-default op key = %q, want %q", defaultOp.Key, "agents.claude_vscode.enabled")
	}
	if !defaultOp.SourceAgnostic {
		t.Fatal("expected set-default op source_agnostic = true")
	}
	if string(defaultOp.Value) != "false" {
		t.Fatalf("set-default op value = %q, want %q", string(defaultOp.Value), "false")
	}

	if manifest.MinPriorVersion != "0.8.0" {
		t.Fatalf("min_prior_version = %q, want %q", manifest.MinPriorVersion, "0.8.0")
	}
}

func TestLoadUpgradeMigrationManifest_0_17_0_AddsGrokEnabled(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.17.0")
	if err != nil {
		t.Fatalf("load 0.17.0 manifest: %v", err)
	}
	if len(manifest.Operations) != 1 {
		t.Fatalf("expected 1 operation, got %d", len(manifest.Operations))
	}
	op := manifest.Operations[0]
	if op.ID != "add-grok-enabled" {
		t.Fatalf("op ID = %q, want %q", op.ID, "add-grok-enabled")
	}
	if op.Kind != upgradeMigrationKindConfigSetDefault {
		t.Fatalf("op kind = %q, want %q", op.Kind, upgradeMigrationKindConfigSetDefault)
	}
	if op.Key != "agents.grok.enabled" {
		t.Fatalf("op key = %q, want %q", op.Key, "agents.grok.enabled")
	}
	if string(op.Value) != "false" {
		t.Fatalf("op value = %q, want %q", string(op.Value), "false")
	}
	if !op.SourceAgnostic {
		t.Fatal("expected source_agnostic = true")
	}
	if manifest.MinPriorVersion != "0.10.2" {
		t.Fatalf("min_prior_version = %q, want %q", manifest.MinPriorVersion, "0.10.2")
	}
}

func TestLoadUpgradeMigrationManifest_0_9_0_IncludesMigrateSkillsFormat(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.9.0")
	if err != nil {
		t.Fatalf("load 0.9.0 manifest: %v", err)
	}
	if len(manifest.Operations) != 4 {
		t.Fatalf("expected 4 operations, got %d", len(manifest.Operations))
	}

	byID := make(map[string]upgradeMigrationOperation, len(manifest.Operations))
	for _, op := range manifest.Operations {
		byID[op.ID] = op
	}

	renameDirOp, ok := byID["c-rename-slash-commands-dir-to-skills"]
	if !ok {
		t.Fatalf("missing slash-commands rename operation, got IDs: %v", slices.Sorted(maps.Keys(byID)))
	}
	if renameDirOp.Kind != upgradeMigrationKindRenameFile {
		t.Fatalf("rename-dir op kind = %q, want %q", renameDirOp.Kind, upgradeMigrationKindRenameFile)
	}
	if renameDirOp.From != ".agent-layer/slash-commands" {
		t.Fatalf("rename-dir op from = %q, want %q", renameDirOp.From, ".agent-layer/slash-commands")
	}
	if renameDirOp.To != ".agent-layer/skills" {
		t.Fatalf("rename-dir op to = %q, want %q", renameDirOp.To, ".agent-layer/skills")
	}
	if !renameDirOp.SourceAgnostic {
		t.Fatal("expected rename-dir op source_agnostic = true")
	}

	migrateOp, ok := byID["d-migrate-all-skills-to-directory-format"]
	if !ok {
		t.Fatalf("missing migrate_skills_format operation, got IDs: %v", slices.Sorted(maps.Keys(byID)))
	}
	if migrateOp.Kind != upgradeMigrationKindMigrateSkillsFormat {
		t.Fatalf("migrate op kind = %q, want %q", migrateOp.Kind, upgradeMigrationKindMigrateSkillsFormat)
	}
	if migrateOp.Path != ".agent-layer/skills" {
		t.Fatalf("migrate op path = %q, want %q", migrateOp.Path, ".agent-layer/skills")
	}
	if !migrateOp.SourceAgnostic {
		t.Fatal("expected migrate op source_agnostic = true")
	}
	if !migrateOp.Breaking {
		t.Fatal("expected migrate op breaking = true")
	}
	if migrateOp.BreakingNotice == "" {
		t.Fatal("expected migrate op breaking_notice to be set")
	}
	if len(migrateOp.BreakingDetails) == 0 {
		t.Fatal("expected migrate op breaking_details to be non-empty")
	}
}

func TestLoadUpgradeMigrationManifest_0_10_2_MigratesGeminiToAntigravity(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.10.2")
	if err != nil {
		t.Fatalf("load 0.10.2 manifest: %v", err)
	}
	byID := make(map[string]upgradeMigrationOperation, len(manifest.Operations))
	for _, op := range manifest.Operations {
		byID[op.ID] = op
	}
	// Required ops for the v0.10.2 contract. Adding a patch op to the
	// manifest later does NOT need to update this list — only assert the
	// known ones exist, then reject any unknown IDs to catch silent slip-ins.
	requiredIDs := []string{
		"a-delete-old-agents-antigravity",
		"b-rename-agents-gemini-enabled",
		"c-delete-agents-gemini",
		"d-set-default-agents-antigravity-enabled",
		"e-replace-gemini-mcp-client",
		"f-delete-orphan-gemini-md",
	}
	for _, id := range requiredIDs {
		if _, ok := byID[id]; !ok {
			t.Fatalf("missing required op %s in 0.10.2 manifest", id)
		}
	}
	requiredSet := make(map[string]struct{}, len(requiredIDs))
	for _, id := range requiredIDs {
		requiredSet[id] = struct{}{}
	}
	for id := range byID {
		if _, ok := requiredSet[id]; !ok {
			t.Fatalf("unknown op %s in 0.10.2 manifest; update requiredIDs and document the new op", id)
		}
	}

	oldDeleteOp := byID["a-delete-old-agents-antigravity"]
	if oldDeleteOp.Kind != upgradeMigrationKindConfigDeleteKey {
		t.Fatalf("old antigravity delete op kind = %q, want %q", oldDeleteOp.Kind, upgradeMigrationKindConfigDeleteKey)
	}
	if oldDeleteOp.Key != "agents.antigravity" {
		t.Fatalf("old antigravity delete key = %q, want agents.antigravity", oldDeleteOp.Key)
	}

	renameOp := byID["b-rename-agents-gemini-enabled"]
	if renameOp.Kind != upgradeMigrationKindConfigRenameKey {
		t.Fatalf("rename op kind = %q, want %q", renameOp.Kind, upgradeMigrationKindConfigRenameKey)
	}
	if renameOp.From != "agents.gemini.enabled" || renameOp.To != "agents.antigravity.enabled" {
		t.Fatalf("rename op from/to = %q/%q", renameOp.From, renameOp.To)
	}

	deleteOp := byID["c-delete-agents-gemini"]
	if deleteOp.Kind != upgradeMigrationKindConfigDeleteKey {
		t.Fatalf("delete op kind = %q, want %q", deleteOp.Kind, upgradeMigrationKindConfigDeleteKey)
	}
	if deleteOp.Key != "agents.gemini" {
		t.Fatalf("delete op key = %q, want agents.gemini", deleteOp.Key)
	}

	defaultOp := byID["d-set-default-agents-antigravity-enabled"]
	if defaultOp.Kind != upgradeMigrationKindConfigSetDefault {
		t.Fatalf("default op kind = %q, want %q", defaultOp.Kind, upgradeMigrationKindConfigSetDefault)
	}
	if defaultOp.Key != "agents.antigravity.enabled" || string(defaultOp.Value) != "false" {
		t.Fatalf("default op key/value = %q/%q", defaultOp.Key, string(defaultOp.Value))
	}

	replaceOp := byID["e-replace-gemini-mcp-client"]
	if replaceOp.Kind != upgradeMigrationKindConfigReplaceString {
		t.Fatalf("replace op kind = %q, want %q", replaceOp.Kind, upgradeMigrationKindConfigReplaceString)
	}
	if replaceOp.Key != "mcp.servers[].clients[]" || replaceOp.From != "gemini" || replaceOp.To != "antigravity" {
		t.Fatalf("replace op key/from/to = %q/%q/%q", replaceOp.Key, replaceOp.From, replaceOp.To)
	}

	orphanOp := byID["f-delete-orphan-gemini-md"]
	if orphanOp.Kind != upgradeMigrationKindDeleteGeneratedArtifact {
		t.Fatalf("orphan delete kind = %q, want %q", orphanOp.Kind, upgradeMigrationKindDeleteGeneratedArtifact)
	}
	if orphanOp.Path != "GEMINI.md" {
		t.Fatalf("orphan delete path = %q, want GEMINI.md", orphanOp.Path)
	}

	// All 0.10.2 ops are source-agnostic so users without a resolvable
	// source version (no pin / baseline / snapshot / manifest match) still
	// get the full migration. Re-run safety is provided by al upgrade
	// bumping the pin to 0.10.2 on success; subsequent runs resolve source
	// as 0.10.2 and skip the 0.10.2 manifest entirely (Round 3 F-3-1).
	for _, op := range byID {
		if !op.SourceAgnostic {
			t.Fatalf("op %s expected source_agnostic, got false", op.ID)
		}
	}
	if manifest.MinPriorVersion != "0.10.1" {
		t.Fatalf("min_prior_version = %q, want 0.10.1", manifest.MinPriorVersion)
	}
}

func TestLoadUpgradeMigrationManifest_0_12_0_ConsolidatesUnreleasedContracts(t *testing.T) {
	// Locks the semantic contract of the shipped 0.12.0 migration: it
	// collapses unreleased patch-line work into one release, preserves the
	// 0.10.2 supported floor for unpinned legacy upgrades, migrates the
	// Antigravity model key, and defaults new opt-in settings off for
	// non-interactive runs.
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.12.0")
	if err != nil {
		t.Fatalf("load 0.12.0 manifest: %v", err)
	}
	if manifest.MinPriorVersion != "0.10.2" {
		t.Fatalf("min_prior_version = %q, want %q", manifest.MinPriorVersion, "0.10.2")
	}
	if len(manifest.Operations) != 3 {
		t.Fatalf("expected 3 operations, got %d", len(manifest.Operations))
	}

	byID := make(map[string]upgradeMigrationOperation, len(manifest.Operations))
	for _, op := range manifest.Operations {
		byID[op.ID] = op
		if !op.SourceAgnostic {
			t.Fatalf("op %s expected source_agnostic = true", op.ID)
		}
	}

	modelOp := byID["i-rename-antigravity-agent-specific-model"]
	if modelOp.Kind != upgradeMigrationKindConfigRenameKey {
		t.Fatalf("model op kind = %q, want %q", modelOp.Kind, upgradeMigrationKindConfigRenameKey)
	}
	if modelOp.From != "agents.antigravity.agent_specific.model" || modelOp.To != "agents.antigravity.model" {
		t.Fatalf("model op from/to = %q/%q", modelOp.From, modelOp.To)
	}

	codexOp := byID["j-set-default-agents-codex-local-config-dir"]
	if codexOp.Kind != upgradeMigrationKindConfigSetDefault {
		t.Fatalf("codex op kind = %q, want %q", codexOp.Kind, upgradeMigrationKindConfigSetDefault)
	}
	if codexOp.Key != "agents.codex.local_config_dir" || string(codexOp.Value) != "false" {
		t.Fatalf("codex op key/value = %q/%q", codexOp.Key, string(codexOp.Value))
	}

	chimeOp := byID["k-set-default-notifications-chime"]
	if chimeOp.Kind != upgradeMigrationKindConfigSetDefault {
		t.Fatalf("chime op kind = %q, want %q", chimeOp.Kind, upgradeMigrationKindConfigSetDefault)
	}
	if chimeOp.Key != "notifications.chime" || string(chimeOp.Value) != "false" {
		t.Fatalf("chime op key/value = %q/%q", chimeOp.Key, string(chimeOp.Value))
	}
}

func TestLoadUpgradeMigrationManifest_0_15_0_RenamesPlaywrightCatalogSkill(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.15.0")
	if err != nil {
		t.Fatalf("load 0.15.0 manifest: %v", err)
	}
	if manifest.MinPriorVersion != "0.10.2" {
		t.Fatalf("min_prior_version = %q, want 0.10.2", manifest.MinPriorVersion)
	}
	if len(manifest.Operations) != 1 {
		t.Fatalf("operations = %d, want 1", len(manifest.Operations))
	}

	op := manifest.Operations[0]
	if op.Kind != upgradeMigrationKindRenameFile ||
		op.From != ".agent-layer/skills/playwright-cli" ||
		op.To != ".agent-layer/skills/playwright" || !op.SourceAgnostic {
		t.Fatalf("operation = %#v, want playwright catalog directory rename", op)
	}
}

func TestLoadUpgradeMigrationManifest_0_16_0_ClaimsClientSkillRootsAndRenamesReleasedPaths(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.16.0")
	if err != nil {
		t.Fatalf("load 0.16.0 manifest: %v", err)
	}
	if manifest.MinPriorVersion != "0.10.2" || len(manifest.Operations) != 3 {
		t.Fatalf("manifest = %#v, want three migrations supporting prior releases", manifest)
	}
	byID := make(map[string]upgradeMigrationOperation, len(manifest.Operations))
	for _, op := range manifest.Operations {
		byID[op.ID] = op
	}
	claim := byID["a-claim-client-skill-roots"]
	if claim.Kind != upgradeMigrationKindClaimSkillRoots || !claim.SourceAgnostic {
		t.Fatalf("operation = %#v, want source-agnostic client-root ownership transition", claim)
	}
	memoryRename := byID["b-rename-memory-to-01"]
	if memoryRename.Kind != upgradeMigrationKindRenameFile || !memoryRename.SourceAgnostic ||
		memoryRename.From != ".agent-layer/instructions/02_memory.md" || memoryRename.To != ".agent-layer/instructions/01_memory.md" {
		t.Fatalf("operation = %#v, want source-agnostic instruction memory rename", memoryRename)
	}
	// Without this rename an upgraded repo keeps the old catalog directory: the
	// wizard installs and removes the skill under the new id only, so the stale
	// copy would stay on disk and keep answering `/agent-dispatch` while the
	// workflow skills instruct `/dispatch-agent`.
	dispatchRename := byID["c-rename-dispatch-agent-catalog-skill"]
	if dispatchRename.Kind != upgradeMigrationKindRenameFile || !dispatchRename.SourceAgnostic ||
		dispatchRename.From != ".agent-layer/skills/agent-dispatch" || dispatchRename.To != ".agent-layer/skills/dispatch-agent" {
		t.Fatalf("operation = %#v, want source-agnostic dispatch-agent catalog directory rename", dispatchRename)
	}
}

func TestLoadUpgradeMigrationManifest_0_16_1_IsEmpty(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.16.1")
	if err != nil {
		t.Fatal(err)
	}
	if manifest.MinPriorVersion != "0.10.2" || len(manifest.Operations) != 0 {
		t.Fatalf("manifest = %#v, want empty patch-release manifest supporting v0.10.2+", manifest)
	}
}

func TestMigration_0_16_0_RenamesCatalogSkillDirectorySafely(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.16.0")
	if err != nil {
		t.Fatalf("load 0.16.0 manifest: %v", err)
	}
	var rename upgradeMigrationOperation
	for _, op := range manifest.Operations {
		if op.ID == "c-rename-dispatch-agent-catalog-skill" {
			rename = op
			break
		}
	}
	if rename.ID == "" {
		t.Fatal("0.16.0 manifest is missing the dispatch-agent catalog directory rename")
	}

	t.Run("moves populated legacy directory intact", func(t *testing.T) {
		root := t.TempDir()
		legacyFile := filepath.Join(root, ".agent-layer", "skills", "agent-dispatch", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(legacyFile), 0o700); err != nil {
			t.Fatalf("mkdir legacy catalog skill: %v", err)
		}
		if err := os.WriteFile(legacyFile, []byte("skill bytes\n"), 0o600); err != nil {
			t.Fatalf("write legacy catalog skill: %v", err)
		}

		changed, err := (&installer{root: root, sys: RealSystem{}}).executeUpgradeMigrationOperation(rename)
		if err != nil {
			t.Fatalf("execute catalog skill rename: %v", err)
		}
		if !changed {
			t.Fatal("populated legacy directory rename must report a change")
		}
		if _, err := os.Stat(filepath.Join(root, ".agent-layer", "skills", "agent-dispatch")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy directory must be absent after rename, stat error: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(root, ".agent-layer", "skills", "dispatch-agent", "SKILL.md")) // #nosec G304 -- path is built from t.TempDir and test-controlled constants.
		if err != nil {
			t.Fatalf("read migrated catalog skill: %v", err)
		}
		if string(got) != "skill bytes\n" {
			t.Fatalf("migrated content = %q, want exact original bytes", got)
		}
	})

	t.Run("refuses populated destination without mutation", func(t *testing.T) {
		root := t.TempDir()
		legacyFile := filepath.Join(root, ".agent-layer", "skills", "agent-dispatch", "SKILL.md")
		destinationFile := filepath.Join(root, ".agent-layer", "skills", "dispatch-agent", "references", "existing.md")
		for path, content := range map[string]string{legacyFile: "legacy\n", destinationFile: "destination\n"} {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", path, err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
		}

		changed, err := (&installer{root: root, sys: RealSystem{}}).executeUpgradeMigrationOperation(rename)
		if err == nil || !strings.Contains(err.Error(), "reconcile .agent-layer/skills/agent-dispatch and .agent-layer/skills/dispatch-agent manually") ||
			!strings.Contains(err.Error(), "rerun 'al upgrade'") {
			t.Fatalf("expected actionable populated-destination error, got changed=%v err=%v", changed, err)
		}
		if changed {
			t.Fatal("refused rename must not report a change")
		}
		for path, want := range map[string]string{legacyFile: "legacy\n", destinationFile: "destination\n"} {
			got, readErr := os.ReadFile(path) // #nosec G304 -- path is built from t.TempDir and test-controlled constants.
			if readErr != nil || string(got) != want {
				t.Fatalf("refused rename mutated %s: content=%q err=%v", path, got, readErr)
			}
		}
	})

	t.Run("already migrated is a no-op", func(t *testing.T) {
		root := t.TempDir()
		destination := filepath.Join(root, ".agent-layer", "skills", "dispatch-agent")
		if err := os.MkdirAll(destination, 0o700); err != nil {
			t.Fatalf("mkdir migrated catalog skill: %v", err)
		}

		changed, err := (&installer{root: root, sys: RealSystem{}}).executeUpgradeMigrationOperation(rename)
		if err != nil || changed {
			t.Fatalf("already-migrated rename = changed %v, err %v; want clean no-op", changed, err)
		}
	})
}

// TestLoadUpgradeMigrationManifest_0_16_0_RenamesMemoryWithoutDeletingInstructions
// pins the upgrade path for the 0.16.0 instruction-template consolidation.
// 02_memory.md is renumbered so its content (including any local edits) carries
// forward into 01_memory.md and stays on the managed overwrite-prompt path.
//
// The files 00_rules.md superseded are deliberately NOT deleted. Instruction
// fragments are documented as user-editable, and a delete_file migration runs
// unconditionally ahead of the overwrite prompts, so it would silently discard
// project-specific rules a user added to them. They are reported as orphans
// instead — see TestBuildUpgradePlan_SupersededInstructionFilesAreReportedAsOrphans.
func TestLoadUpgradeMigrationManifest_0_16_0_RenamesMemoryWithoutDeletingInstructions(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.16.0")
	if err != nil {
		t.Fatalf("load 0.16.0 manifest: %v", err)
	}

	renamed := false
	for _, op := range manifest.Operations {
		if op.Kind == upgradeMigrationKindRenameFile &&
			op.From == ".agent-layer/instructions/02_memory.md" &&
			op.To == ".agent-layer/instructions/01_memory.md" &&
			op.SourceAgnostic {
			renamed = true
		}
		if op.Kind == upgradeMigrationKindDeleteFile &&
			strings.HasPrefix(op.Path, ".agent-layer/instructions/") {
			t.Fatalf("operation %s deletes user-editable %s; superseded instruction files must be reported as orphans", op.ID, op.Path)
		}
	}

	if !renamed {
		t.Fatalf("manifest = %#v, want 02_memory.md renamed to 01_memory.md", manifest.Operations)
	}
}

func TestLoadUpgradeMigrationManifest_0_12_1_RemovesCodexAgentsShim(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.12.1")
	if err != nil {
		t.Fatalf("load 0.12.1 manifest: %v", err)
	}
	if manifest.MinPriorVersion != "0.10.2" {
		t.Fatalf("min_prior_version = %q, want %q", manifest.MinPriorVersion, "0.10.2")
	}
	if len(manifest.Operations) != 1 {
		t.Fatalf("expected 1 operation, got %d", len(manifest.Operations))
	}

	op := manifest.Operations[0]
	if op.ID != "l-delete-codex-agents-home-shim" {
		t.Fatalf("operation id = %q, want l-delete-codex-agents-home-shim", op.ID)
	}
	if op.Kind != upgradeMigrationKindDeleteGeneratedArtifact {
		t.Fatalf("operation kind = %q, want %q", op.Kind, upgradeMigrationKindDeleteGeneratedArtifact)
	}
	if op.Path != ".codex/AGENTS.md" {
		t.Fatalf("operation path = %q, want .codex/AGENTS.md", op.Path)
	}
	if !op.SourceAgnostic {
		t.Fatal("expected source_agnostic = true")
	}
}

func TestUpgradeMigrationTargetVersion_UnpinnedKnownSourceWithoutManifests(t *testing.T) {
	withMigrationManifestChainOverride(t, map[string]string{})
	inst := &installer{root: t.TempDir(), sys: RealSystem{}}

	got, err := inst.upgradeMigrationTargetVersion()
	if err != nil {
		t.Fatalf("upgradeMigrationTargetVersion: %v", err)
	}
	if got != "" {
		t.Fatalf("target version = %q, want empty when no manifests exist", got)
	}
}

func TestUpgradeMigrationTargetVersion_ExplicitPinBypassesTriggerRead(t *testing.T) {
	root := t.TempDir()
	configPath := writeMigrationConfigForTest(t, root, "[agents]\n")
	fault := newFaultSystem(RealSystem{})
	fault.readErrs[normalizePath(configPath)] = errors.New("config read boom")
	inst := &installer{root: root, pinVersion: "0.7.0", sys: fault}

	got, err := inst.upgradeMigrationTargetVersion()
	if err != nil {
		t.Fatalf("upgradeMigrationTargetVersion: %v", err)
	}
	if got != "0.7.0" {
		t.Fatalf("target version = %q, want 0.7.0", got)
	}
}

// TestDeleteGeneratedArtifact_PreservesHandAuthoredFile pins F-B2-2: the
// `delete_generated_artifact` migration must only delete files Agent Layer
// itself produced (carrying the `GENERATED FILE` watermark). A user's
// hand-authored file at the same path must survive `al upgrade`.
func TestDeleteGeneratedArtifact_PreservesHandAuthoredFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	handAuthored := filepath.Join(root, "GEMINI.md")
	if err := os.WriteFile(handAuthored, []byte("# my Gemini notes\nNot generated, do not delete.\n"), 0o600); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	inst := &installer{root: root, pinVersion: "0.10.2", sys: RealSystem{}}
	changed, err := inst.executeDeleteMigration("GEMINI.md", true)
	if err != nil {
		t.Fatalf("execute delete: %v", err)
	}
	if changed {
		t.Fatal("expected no deletion for hand-authored file lacking the GENERATED FILE marker")
	}
	if _, err := os.Stat(handAuthored); err != nil {
		t.Fatalf("hand-authored file must survive: %v", err)
	}
}

// TestDeleteGeneratedArtifact_PreservesDirectory pins that watermarked artifact
// deletion never recursively removes a directory without explicit generated
// ownership proof.
func TestDeleteGeneratedArtifact_PreservesDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dirPath := filepath.Join(root, "GEMINI.md")
	if err := os.MkdirAll(dirPath, 0o700); err != nil {
		t.Fatalf("seed dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirPath, "notes.md"), []byte("user notes\n"), 0o600); err != nil {
		t.Fatalf("seed nested file: %v", err)
	}
	var warn bytes.Buffer
	inst := &installer{root: root, pinVersion: "0.10.2", sys: RealSystem{}, warnWriter: &warn}
	changed, err := inst.executeDeleteMigration("GEMINI.md", true)
	if err != nil {
		t.Fatalf("execute delete: %v", err)
	}
	if changed {
		t.Fatal("expected no deletion for directory lacking explicit generated ownership proof")
	}
	if _, err := os.Stat(filepath.Join(dirPath, "notes.md")); err != nil {
		t.Fatalf("directory contents must survive: %v", err)
	}
	if !strings.Contains(warn.String(), "refuses to remove directories") {
		t.Fatalf("expected directory-preservation warning, got %q", warn.String())
	}
}

// TestDeleteGeneratedArtifact_DeletesWatermarkedFile is the positive case:
// when the watermark is present, the file is deleted (this is the normal
// orphan-cleanup path).
func TestDeleteGeneratedArtifact_DeletesWatermarkedFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	generated := filepath.Join(root, "GEMINI.md")
	if err := os.WriteFile(generated, []byte("<!--\n  GENERATED FILE\n  Source: .agent-layer/instructions/*.md\n-->\n\nbody\n"), 0o600); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	inst := &installer{root: root, pinVersion: "0.10.2", sys: RealSystem{}}
	changed, err := inst.executeDeleteMigration("GEMINI.md", true)
	if err != nil {
		t.Fatalf("execute delete: %v", err)
	}
	if !changed {
		t.Fatal("expected watermarked file to be deleted")
	}
	if _, err := os.Stat(generated); !os.IsNotExist(err) {
		t.Fatalf("expected file removed, stat err = %v", err)
	}
}

// TestDeleteGeneratedArtifact_ReRunIsIdempotentNoOp pins that re-running the
// watermarked delete after the file is already gone is a clean no-op (Stat
// returns ErrNotExist, no symlink present) rather than an error.
func TestDeleteGeneratedArtifact_ReRunIsIdempotentNoOp(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	generated := filepath.Join(root, "GEMINI.md")
	if err := os.WriteFile(generated, []byte("<!--\n  GENERATED FILE\n-->\nbody\n"), 0o600); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	inst := &installer{root: root, pinVersion: "0.10.2", sys: RealSystem{}}
	if changed, err := inst.executeDeleteMigration("GEMINI.md", true); err != nil || !changed {
		t.Fatalf("first delete: changed=%v err=%v", changed, err)
	}
	// Second run with the watermark gate still set: the file is gone, so the
	// op must report no change and no error (idempotent).
	changed, err := inst.executeDeleteMigration("GEMINI.md", true)
	if err != nil {
		t.Fatalf("idempotent re-run errored: %v", err)
	}
	if changed {
		t.Fatal("expected no change on re-run after the file was already deleted")
	}
}

// TestDeleteGeneratedArtifact_DanglingSymlinkWatermarkRefuses pins that under
// the watermark gate a dangling symlink (whose target's content cannot be
// verified) is preserved with a warning rather than removed.
func TestDeleteGeneratedArtifact_DanglingSymlinkWatermarkRefuses(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	link := filepath.Join(root, "GEMINI.md")
	if err := os.Symlink(filepath.Join(root, "missing-target"), link); err != nil {
		t.Skipf("symlinks unsupported on this platform: %v", err)
	}
	var warn bytes.Buffer
	inst := &installer{root: root, pinVersion: "0.10.2", sys: RealSystem{}, warnWriter: &warn}
	changed, err := inst.executeDeleteMigration("GEMINI.md", true)
	if err != nil {
		t.Fatalf("execute delete: %v", err)
	}
	if changed {
		t.Fatal("watermarked delete must not remove a dangling symlink")
	}
	if _, lerr := os.Lstat(link); lerr != nil {
		t.Fatalf("dangling symlink must survive watermarked delete: %v", lerr)
	}
	if !strings.Contains(warn.String(), "dangling symlink") {
		t.Fatalf("expected dangling-symlink warning, got %q", warn.String())
	}
}

// TestDeleteGeneratedArtifact_DanglingSymlinkNonWatermarkRemoves pins that a
// non-watermark delete (delete_file) removes the dangling link entity itself.
func TestDeleteGeneratedArtifact_DanglingSymlinkNonWatermarkRemoves(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	link := filepath.Join(root, ".agent-layer", "stale-link")
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "missing-target"), link); err != nil {
		t.Skipf("symlinks unsupported on this platform: %v", err)
	}
	inst := &installer{root: root, pinVersion: "0.10.2", sys: RealSystem{}}
	changed, err := inst.executeDeleteMigration(".agent-layer/stale-link", false)
	if err != nil {
		t.Fatalf("execute delete: %v", err)
	}
	if !changed {
		t.Fatal("non-watermark delete must remove the dangling link entity")
	}
	if _, lerr := os.Lstat(link); !os.IsNotExist(lerr) {
		t.Fatalf("expected dangling link removed, lstat err = %v", lerr)
	}
}

// TestConfigMigrationFromOperation_SurfacesAllConfigKinds locks in F-A-1:
// every config-kind migration operation must produce a ConfigKeyMigration so
// the upgrade preview tells the user what the migration will change. Before
// this test, config_delete_key was silently omitted from the preview even
// though deletes are the most destructive config mutation.
func TestConfigMigrationFromOperation_SurfacesAllConfigKinds(t *testing.T) {
	cases := []struct {
		name    string
		op      upgradeMigrationOperation
		wantKey string
		wantTo  string
	}{
		{
			name:    "delete_key surfaces with (existing)→(removed)",
			op:      upgradeMigrationOperation{Kind: upgradeMigrationKindConfigDeleteKey, Key: "agents.gemini"},
			wantKey: "agents.gemini",
			wantTo:  "(removed)",
		},
		{
			name:    "rename_key surfaces from→to",
			op:      upgradeMigrationOperation{Kind: upgradeMigrationKindConfigRenameKey, From: "agents.gemini.enabled", To: "agents.antigravity.enabled"},
			wantKey: "agents.gemini.enabled",
			wantTo:  "agents.antigravity.enabled",
		},
		{
			name:    "set_default surfaces (unset)→value",
			op:      upgradeMigrationOperation{Kind: upgradeMigrationKindConfigSetDefault, Key: "agents.antigravity.enabled", Value: json.RawMessage(`false`)},
			wantKey: "agents.antigravity.enabled",
			wantTo:  "false",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := configMigrationFromOperation(tc.op)
			if !ok {
				t.Fatalf("expected configMigrationFromOperation to surface %s", tc.op.Kind)
			}
			if got.Key != tc.wantKey {
				t.Fatalf("key = %q, want %q", got.Key, tc.wantKey)
			}
			if got.To != tc.wantTo {
				t.Fatalf("to = %q, want %q", got.To, tc.wantTo)
			}
		})
	}
}

// antigravityMigrationConfigWithClients builds a complete 0.10.2-compatible
// config fixture with a pluggable `[agents.gemini]` block and `clients` array
// so the table-driven migration tests can vary just those two surfaces.

func TestLoadUpgradeMigrationManifest_0_17_1_RemovesRootClaudeShim(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.17.1")
	if err != nil {
		t.Fatalf("load 0.17.1 manifest: %v", err)
	}
	if manifest.MinPriorVersion != "0.10.2" {
		t.Fatalf("min_prior_version = %q, want %q", manifest.MinPriorVersion, "0.10.2")
	}
	if len(manifest.Operations) != 1 {
		t.Fatalf("expected 1 operation, got %d", len(manifest.Operations))
	}

	op := manifest.Operations[0]
	if op.ID != "l-delete-root-claude-md-shim" {
		t.Fatalf("operation id = %q, want l-delete-root-claude-md-shim", op.ID)
	}
	if op.Kind != upgradeMigrationKindDeleteGeneratedArtifact {
		t.Fatalf("operation kind = %q, want %q", op.Kind, upgradeMigrationKindDeleteGeneratedArtifact)
	}
	if op.Path != "CLAUDE.md" {
		t.Fatalf("operation path = %q, want CLAUDE.md", op.Path)
	}
	if !op.SourceAgnostic {
		t.Fatal("expected source_agnostic = true")
	}
}

func TestMigration_0_17_1_DeletesGeneratedRootClaudeShim(t *testing.T) {
	root := t.TempDir()
	claudePath := filepath.Join(root, "CLAUDE.md")
	if err := os.WriteFile(claudePath, []byte("<!--\n  GENERATED FILE\n-->\n"), 0o600); err != nil {
		t.Fatalf("write claude shim: %v", err)
	}
	writePinForTest(t, root, "0.17.0")

	var warn bytes.Buffer
	inst := &installer{root: root, pinVersion: "0.17.1", sys: RealSystem{}, warnWriter: &warn}
	if err := inst.prepareUpgradeMigrations(); err != nil {
		t.Fatalf("prepareUpgradeMigrations: %v", err)
	}
	if err := inst.runMigrations(); err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	if _, err := os.Stat(claudePath); !os.IsNotExist(err) {
		t.Fatalf("expected generated CLAUDE.md to be removed, got %v", err)
	}
	if entry, ok := migrationReportEntryByID(inst.migrations.report.Entries, "l-delete-root-claude-md-shim"); !ok || entry.Status != UpgradeMigrationStatusApplied {
		t.Fatalf("expected applied Claude shim deletion entry, got %#v ok=%v", entry, ok)
	}
}

func TestMigration_0_17_1_PreservesHandAuthoredRootClaude(t *testing.T) {
	root := t.TempDir()
	claudePath := filepath.Join(root, "CLAUDE.md")
	content := []byte("# Personal Claude notes\n")
	if err := os.WriteFile(claudePath, content, 0o600); err != nil {
		t.Fatalf("write hand-authored claude: %v", err)
	}
	writePinForTest(t, root, "0.17.0")

	var warn bytes.Buffer
	inst := &installer{root: root, pinVersion: "0.17.1", sys: RealSystem{}, warnWriter: &warn}
	if err := inst.prepareUpgradeMigrations(); err != nil {
		t.Fatalf("prepareUpgradeMigrations: %v", err)
	}
	if err := inst.runMigrations(); err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	got, err := os.ReadFile(claudePath) // #nosec G304 -- test-controlled path.
	if err != nil {
		t.Fatalf("hand-authored CLAUDE.md must survive: %v", err)
	}
	if string(got) != string(content) {
		t.Fatalf("hand-authored content changed: %q", got)
	}
	if entry, ok := migrationReportEntryByID(inst.migrations.report.Entries, "l-delete-root-claude-md-shim"); !ok || entry.Status != UpgradeMigrationStatusNoop {
		t.Fatalf("expected no-op Claude shim deletion entry, got %#v ok=%v", entry, ok)
	}
}

func TestMigration_0_17_0_AddsGrokEnabledDefault(t *testing.T) {
	preGrokConfig := strings.Join([]string{
		"[approvals]",
		`mode = "all"`,
		"",
		"[agents.antigravity]",
		"enabled = false",
		"",
		"[agents.claude]",
		"enabled = false",
		"",
		"[agents.claude_vscode]",
		"enabled = false",
		"",
		"[agents.codex]",
		"enabled = false",
		"",
		"[agents.vscode]",
		"enabled = false",
		"",
		"[agents.copilot_cli]",
		"enabled = false",
	}, "\n")

	root := t.TempDir()
	cfgPath := writeMigrationConfigForTest(t, root, preGrokConfig)
	writePinForTest(t, root, "0.16.3")

	var warn bytes.Buffer
	inst := &installer{root: root, pinVersion: "0.17.0", sys: RealSystem{}, warnWriter: &warn}
	if err := inst.prepareUpgradeMigrations(); err != nil {
		t.Fatalf("prepareUpgradeMigrations: %v", err)
	}
	if err := inst.runMigrations(); err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	if entry, ok := migrationReportEntryByID(inst.migrations.report.Entries, "add-grok-enabled"); !ok || entry.Status != UpgradeMigrationStatusApplied {
		t.Fatalf("expected applied add-grok-enabled entry, got %#v ok=%v", entry, ok)
	}

	data, err := os.ReadFile(cfgPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read migrated config: %v", err)
	}
	cfg, err := config.ParseConfig(data, cfgPath)
	if err != nil {
		t.Fatalf("strict config parse failed after v0.17.0 migration: %v\n%s", err, string(data))
	}
	if cfg.Agents.Grok.Enabled == nil || *cfg.Agents.Grok.Enabled {
		t.Fatalf("expected agents.grok.enabled = false after v0.17.0 migration, got %v", cfg.Agents.Grok.Enabled)
	}
}

func writeMigrationConfigForTest(t *testing.T, root string, content string) string {
	t.Helper()
	configDir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	cfgPath := filepath.Join(configDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return cfgPath
}

func writePinForTest(t *testing.T, root string, version string) {
	t.Helper()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin dir: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte(version+"\n"), 0o600); err != nil {
		t.Fatalf("write pin: %v", err)
	}
}

func migrationReportEntryByID(entries []UpgradeMigrationEntry, id string) (UpgradeMigrationEntry, bool) {
	for _, entry := range entries {
		if entry.ID == id {
			return entry, true
		}
	}
	return UpgradeMigrationEntry{}, false
}

func TestListMigrationManifestVersions(t *testing.T) {
	versions, err := listMigrationManifestVersions()
	if err != nil {
		t.Fatalf("listMigrationManifestVersions: %v", err)
	}
	if len(versions) == 0 {
		t.Fatal("expected at least one migration manifest version")
	}
	// Verify sorted ascending.
	for i := 1; i < len(versions); i++ {
		cmp, cmpErr := version.Compare(versions[i-1], versions[i])
		if cmpErr != nil {
			t.Fatalf("version.Compare(%q, %q): %v", versions[i-1], versions[i], cmpErr)
		}
		if cmp >= 0 {
			t.Fatalf("versions not sorted ascending: %q >= %q", versions[i-1], versions[i])
		}
	}
	// Verify known versions exist.
	if !slices.Contains(versions, "0.7.0") {
		t.Fatalf("expected 0.7.0 in versions, got %v", versions)
	}
	if !slices.Contains(versions, "0.8.2") {
		t.Fatalf("expected 0.8.2 in versions, got %v", versions)
	}
	if !slices.Contains(versions, "0.8.8") {
		t.Fatalf("expected 0.8.8 in versions, got %v", versions)
	}
	if !slices.Contains(versions, "0.9.0") {
		t.Fatalf("expected 0.9.0 in versions, got %v", versions)
	}
}

func TestV013SkillMigrationsRenameWholeDirectoriesWithoutUnsafeDeletion(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.13.0")
	if err != nil {
		t.Fatalf("load 0.13.0 migration manifest: %v", err)
	}

	wantRenames := map[string]string{
		".agent-layer/skills/audit-and-fix-uncommitted-changes": ".agent-layer/skills/clean-and-fix-code",
		".agent-layer/skills/debug-issue":                       ".agent-layer/skills/debug-and-fix-issue",
		".agent-layer/skills/review-scope":                      ".agent-layer/skills/review-uncommitted-code",
		".agent-layer/skills/verify-against-plan":               ".agent-layer/skills/verify-work",
	}
	for _, op := range manifest.Operations {
		switch op.Kind {
		case upgradeMigrationKindRenameFile:
			wantTo, ok := wantRenames[op.From]
			if !ok {
				continue
			}
			if op.To != wantTo {
				t.Fatalf("rename %q target = %q, want %q", op.From, op.To, wantTo)
			}
			delete(wantRenames, op.From)
		case upgradeMigrationKindDeleteFile, upgradeMigrationKindDeleteGeneratedArtifact:
			if strings.HasPrefix(op.Path, ".agent-layer/skills/") {
				t.Errorf("unsafe automatic skill deletion in 0.13 migration: %#v", op)
			}
		}
	}

	if len(wantRenames) != 0 {
		t.Fatalf("missing whole-directory skill renames: %v", wantRenames)
	}
}

func TestMigration_0_13_0_PreservesCustomizedInstructionResources(t *testing.T) {
	root := t.TempDir()
	resources := []struct {
		seedPath     string
		obsoletePath string
		finalPath    string
		operationID  string
		content      string
	}{
		{
			seedPath:     ".agent-layer/skills/audit-and-fix-uncommitted-changes/assets/prune-uncommitted-tests.md",
			obsoletePath: ".agent-layer/skills/clean-and-fix-code/assets/prune-uncommitted-tests.md",
			finalPath:    ".agent-layer/skills/clean-and-fix-code/references/prune-uncommitted-tests.md",
			operationID:  "a1-move-prune-uncommitted-tests-to-references",
			content:      "custom prune instructions\n",
		},
		{
			seedPath:     ".agent-layer/skills/audit-and-fix-uncommitted-changes/assets/simplify-uncommitted-code.md",
			obsoletePath: ".agent-layer/skills/clean-and-fix-code/assets/simplify-uncommitted-code.md",
			finalPath:    ".agent-layer/skills/clean-and-fix-code/references/simplify-uncommitted-code.md",
			operationID:  "a2-move-simplify-uncommitted-code-to-references",
			content:      "custom simplify instructions\n",
		},
		{
			seedPath:     ".agent-layer/skills/review-scope/assets/finding-verdict-classification.md",
			obsoletePath: ".agent-layer/skills/review-uncommitted-code/assets/finding-verdict-classification.md",
			finalPath:    ".agent-layer/skills/review-uncommitted-code/references/finding-verdict-classification.md",
			operationID:  "c1-move-finding-verdict-classification-to-references",
			content:      "custom finding verdict instructions\n",
		},
		{
			seedPath:     ".agent-layer/skills/verify-against-plan/contract-verification-rubric.md",
			obsoletePath: ".agent-layer/skills/verify-work/contract-verification-rubric.md",
			finalPath:    ".agent-layer/skills/verify-work/references/contract-verification-rubric.md",
			operationID:  "e-move-verify-work-rubric-to-references",
			content:      "custom verification rubric\n",
		},
	}

	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin directory: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte("0.12.3\n"), 0o600); err != nil {
		t.Fatalf("write source pin: %v", err)
	}
	for _, resource := range resources {
		seedPath := filepath.Join(root, filepath.FromSlash(resource.seedPath))
		if err := os.MkdirAll(filepath.Dir(seedPath), 0o700); err != nil {
			t.Fatalf("mkdir resource directory for %s: %v", resource.seedPath, err)
		}
		if err := os.WriteFile(seedPath, []byte(resource.content), 0o600); err != nil {
			t.Fatalf("write customized resource %s: %v", resource.seedPath, err)
		}
	}

	var warn bytes.Buffer
	inst := &installer{root: root, pinVersion: "0.13.0", sys: RealSystem{}, warnWriter: &warn}
	if err := inst.prepareUpgradeMigrations(); err != nil {
		t.Fatalf("prepare 0.13.0 migrations: %v", err)
	}
	if err := inst.runMigrations(); err != nil {
		t.Fatalf("run 0.13.0 migrations: %v", err)
	}

	for _, resource := range resources {
		finalPath := filepath.Join(root, filepath.FromSlash(resource.finalPath))
		got, err := os.ReadFile(finalPath) // #nosec G304 -- all paths are test-owned fixtures.
		if err != nil {
			t.Fatalf("read migrated resource %s: %v", resource.finalPath, err)
		}
		if string(got) != resource.content {
			t.Fatalf("migrated resource %s content = %q, want %q", resource.finalPath, got, resource.content)
		}
		for _, obsolete := range []string{resource.seedPath, resource.obsoletePath} {
			obsoletePath := filepath.Join(root, filepath.FromSlash(obsolete))
			if _, err := os.Stat(obsoletePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("obsolete resource %s still exists, stat err = %v", obsolete, err)
			}
		}
		entry, ok := migrationReportEntryByID(inst.migrations.report.Entries, resource.operationID)
		if !ok || entry.Status != UpgradeMigrationStatusApplied {
			t.Fatalf("migration %s entry = %#v, present = %v; want applied", resource.operationID, entry, ok)
		}
	}
}

// TestMigration_0_14_0_RemovesRetiredDispatchDefaults ensures users can
// upgrade a valid pre-async configuration instead of being left with strict
// TOML decode failures after the retired dispatch tables are removed.
func TestMigration_0_14_0_RemovesRetiredDispatchDefaults(t *testing.T) {
	root := t.TempDir()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin directory: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte("0.13.0\n"), 0o600); err != nil {
		t.Fatalf("write source pin: %v", err)
	}
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	configData := []byte(`
[agents.antigravity]
enabled = true
[agents.antigravity.dispatch]
default_agent = "codex"
[agents.claude]
enabled = true
[agents.claude.dispatch]
default_agent = "codex"
[agents.codex]
enabled = true
[agents.codex.dispatch]
default_agent = "claude"
`)
	if err := os.WriteFile(configPath, configData, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	inst := &installer{root: root, pinVersion: "0.14.0", sys: RealSystem{}}
	if err := inst.prepareUpgradeMigrations(); err != nil {
		t.Fatalf("prepare 0.14.0 migrations: %v", err)
	}
	if err := inst.runMigrations(); err != nil {
		t.Fatalf("run 0.14.0 migrations: %v", err)
	}
	data, err := os.ReadFile(configPath) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatalf("read migrated config: %v", err)
	}
	if _, err := config.DecodeConfig(data, true); err != nil {
		t.Fatalf("migrated config must decode strictly without retired dispatch tables: %v\n%s", err, data)
	}
	for _, id := range []string{
		"a-delete-retired-antigravity-dispatch-default",
		"b-delete-retired-claude-dispatch-default",
		"c-delete-retired-codex-dispatch-default",
	} {
		entry, ok := migrationReportEntryByID(inst.migrations.report.Entries, id)
		if !ok || entry.Status != UpgradeMigrationStatusApplied {
			t.Fatalf("migration %s entry = %#v, present = %v; want applied", id, entry, ok)
		}
	}
}

func TestCollectMigrationChain(t *testing.T) {
	withMigrationManifestChainOverride(t, map[string]string{
		"0.6.0": `{"schema_version":1,"target_version":"0.6.0","min_prior_version":"0.5.0","operations":[]}`,
		"0.6.1": `{"schema_version":1,"target_version":"0.6.1","min_prior_version":"0.6.0","operations":[
			{"id":"op-a","kind":"delete_file","rationale":"clean up","path":"old.txt","source_agnostic":true}
		]}`,
		"0.7.0": `{"schema_version":1,"target_version":"0.7.0","min_prior_version":"0.6.0","operations":[
			{"id":"op-b","kind":"delete_file","rationale":"more cleanup","path":"old2.txt","source_agnostic":true}
		]}`,
	})

	t.Run("source_exclusive_target_inclusive", func(t *testing.T) {
		chain, err := collectMigrationChain("0.6.0", "0.7.0")
		if err != nil {
			t.Fatalf("collectMigrationChain: %v", err)
		}
		if len(chain) != 2 {
			t.Fatalf("expected 2 manifests in chain, got %d", len(chain))
		}
		if chain[0].manifest.TargetVersion != "0.6.1" {
			t.Fatalf("first chain entry = %q, want 0.6.1", chain[0].manifest.TargetVersion)
		}
		if chain[1].manifest.TargetVersion != "0.7.0" {
			t.Fatalf("second chain entry = %q, want 0.7.0", chain[1].manifest.TargetVersion)
		}
	})

	t.Run("same_source_and_target_returns_empty", func(t *testing.T) {
		chain, err := collectMigrationChain("0.7.0", "0.7.0")
		if err != nil {
			t.Fatalf("collectMigrationChain: %v", err)
		}
		if len(chain) != 0 {
			t.Fatalf("expected empty chain, got %d", len(chain))
		}
	})

	t.Run("no_intermediate_manifests", func(t *testing.T) {
		chain, err := collectMigrationChain("0.6.1", "0.7.0")
		if err != nil {
			t.Fatalf("collectMigrationChain: %v", err)
		}
		if len(chain) != 1 {
			t.Fatalf("expected 1 manifest, got %d", len(chain))
		}
		if chain[0].manifest.TargetVersion != "0.7.0" {
			t.Fatalf("chain entry = %q, want 0.7.0", chain[0].manifest.TargetVersion)
		}
	})

	t.Run("lower_bound_compare_error_names_bound", func(t *testing.T) {
		_, cmpErr := version.Compare("0.6.0", "bad")
		if cmpErr == nil {
			t.Fatal("expected compare error for invalid version")
		}
		_, err := collectMigrationChain("bad", "0.7.0")
		if want := "compare migration version 0.6.0 with source bad: " + cmpErr.Error(); err == nil || err.Error() != want {
			t.Fatalf("collectMigrationChain error = %v, want %q", err, want)
		}
	})
}

func TestPlanUpgradeMigrations_ChainsIntermediateManifests(t *testing.T) {
	root := t.TempDir()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin dir: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte("0.6.0\n"), 0o600); err != nil {
		t.Fatalf("write pin: %v", err)
	}

	withMigrationManifestChainOverride(t, map[string]string{
		"0.6.0": `{"schema_version":1,"target_version":"0.6.0","min_prior_version":"0.5.0","operations":[]}`,
		"0.6.1": `{"schema_version":1,"target_version":"0.6.1","min_prior_version":"0.6.0","operations":[
			{"id":"intermediate-op","kind":"delete_file","rationale":"cleanup intermediate","path":"stale.txt","source_agnostic":true}
		]}`,
		"0.7.0": `{"schema_version":1,"target_version":"0.7.0","min_prior_version":"0.6.0","operations":[
			{"id":"target-op","kind":"delete_file","rationale":"cleanup target","path":"old.txt","source_agnostic":true}
		]}`,
	})

	inst := &installer{root: root, pinVersion: "0.7.0", sys: RealSystem{}}
	plan, err := inst.planUpgradeMigrations()
	if err != nil {
		t.Fatalf("planUpgradeMigrations: %v", err)
	}
	if plan.report.TargetVersion != "0.7.0" {
		t.Fatalf("target version = %q, want 0.7.0", plan.report.TargetVersion)
	}
	if plan.report.MinPriorVersion != "0.6.0" {
		t.Fatalf("min prior version = %q, want 0.6.0", plan.report.MinPriorVersion)
	}

	// Verify both operations appear in order.
	if len(plan.report.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(plan.report.Entries))
	}
	ids := make([]string, 0, len(plan.report.Entries))
	for _, e := range plan.report.Entries {
		ids = append(ids, e.ID)
	}
	if !slices.Contains(ids, "intermediate-op") {
		t.Fatalf("missing intermediate-op in entries: %v", ids)
	}
	if !slices.Contains(ids, "target-op") {
		t.Fatalf("missing target-op in entries: %v", ids)
	}

	// Verify manifest path contains both paths.
	if !containsAll(plan.report.ManifestPath, "0.6.1.json", "0.7.0.json") {
		t.Fatalf("manifest path should contain both manifests, got %q", plan.report.ManifestPath)
	}
}

func TestPlanUpgradeMigrations_ChainDeduplicatesOperationIDs(t *testing.T) {
	root := t.TempDir()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin dir: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte("0.6.0\n"), 0o600); err != nil {
		t.Fatalf("write pin: %v", err)
	}

	withMigrationManifestChainOverride(t, map[string]string{
		"0.6.0": `{"schema_version":1,"target_version":"0.6.0","min_prior_version":"0.5.0","operations":[]}`,
		"0.6.1": `{"schema_version":1,"target_version":"0.6.1","min_prior_version":"0.6.0","operations":[
			{"id":"shared-op","kind":"delete_file","rationale":"from 0.6.1","path":"stale.txt","source_agnostic":true}
		]}`,
		"0.7.0": `{"schema_version":1,"target_version":"0.7.0","min_prior_version":"0.6.0","operations":[
			{"id":"shared-op","kind":"delete_file","rationale":"from 0.7.0","path":"stale.txt","source_agnostic":true}
		]}`,
	})

	inst := &installer{root: root, pinVersion: "0.7.0", sys: RealSystem{}}
	plan, err := inst.planUpgradeMigrations()
	if err != nil {
		t.Fatalf("planUpgradeMigrations: %v", err)
	}

	// Only one entry for the shared ID (from the first manifest in the chain).
	count := 0
	for _, e := range plan.report.Entries {
		if e.ID == "shared-op" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected shared-op to appear once (deduplicated), got %d", count)
	}
	// Verify the rationale is from the first manifest (0.6.1).
	for _, e := range plan.report.Entries {
		if e.ID == "shared-op" && e.Rationale != "from 0.6.1" {
			t.Fatalf("expected shared-op rationale from first manifest, got %q", e.Rationale)
		}
	}
}

func TestPlanUpgradeMigrations_ChainSourceTooOldPerManifest(t *testing.T) {
	root := t.TempDir()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin dir: %v", err)
	}
	// Source is 0.5.0 — older than 0.6.1's min_prior_version (0.6.0) but
	// the agnostic op should still execute. The non-agnostic op in 0.6.1
	// should be skipped as source-too-old.
	if err := os.WriteFile(pinPath, []byte("0.5.0\n"), 0o600); err != nil {
		t.Fatalf("write pin: %v", err)
	}

	withMigrationManifestChainOverride(t, map[string]string{
		"0.5.0": `{"schema_version":1,"target_version":"0.5.0","min_prior_version":"0.4.0","operations":[]}`,
		"0.6.0": `{"schema_version":1,"target_version":"0.6.0","min_prior_version":"0.5.0","operations":[
			{"id":"safe-op","kind":"delete_file","rationale":"agnostic cleanup","path":"safe.txt","source_agnostic":true}
		]}`,
		"0.6.1": `{"schema_version":1,"target_version":"0.6.1","min_prior_version":"0.6.0","operations":[
			{"id":"gated-op","kind":"delete_file","rationale":"needs 0.6.0+","path":"gated.txt"},
			{"id":"agnostic-later","kind":"delete_file","rationale":"agnostic in later manifest","path":"agnostic.txt","source_agnostic":true}
		]}`,
	})

	inst := &installer{root: root, pinVersion: "0.6.1", sys: RealSystem{}}
	plan, err := inst.planUpgradeMigrations()
	if err != nil {
		t.Fatalf("planUpgradeMigrations: %v", err)
	}

	statuses := map[string]UpgradeMigrationStatus{}
	for _, e := range plan.report.Entries {
		statuses[e.ID] = e.Status
	}

	// safe-op is in 0.6.0 which has min_prior 0.5.0 — source 0.5.0 >= 0.5.0 → planned.
	// But safe-op is source_agnostic, so it would be planned regardless.
	if statuses["safe-op"] != UpgradeMigrationStatusPlanned {
		t.Fatalf("safe-op status = %q, want planned", statuses["safe-op"])
	}

	// gated-op is in 0.6.1 which has min_prior 0.6.0 — source 0.5.0 < 0.6.0 → skipped.
	if statuses["gated-op"] != UpgradeMigrationStatusSkippedSourceTooOld {
		t.Fatalf("gated-op status = %q, want skipped_source_too_old", statuses["gated-op"])
	}

	// agnostic-later is source_agnostic so it should still be planned.
	if statuses["agnostic-later"] != UpgradeMigrationStatusPlanned {
		t.Fatalf("agnostic-later status = %q, want planned", statuses["agnostic-later"])
	}

	// Only the agnostic ops should be executable.
	execIDs := make([]string, 0, len(plan.executable))
	for _, op := range plan.executable {
		execIDs = append(execIDs, op.ID)
	}
	if !slices.Contains(execIDs, "safe-op") {
		t.Fatalf("expected safe-op in executable, got %v", execIDs)
	}
	if slices.Contains(execIDs, "gated-op") {
		t.Fatalf("did not expect gated-op in executable, got %v", execIDs)
	}
	if !slices.Contains(execIDs, "agnostic-later") {
		t.Fatalf("expected agnostic-later in executable, got %v", execIDs)
	}
}

func TestPlanUpgradeMigrations_KnownSourceMissingTargetManifestFails(t *testing.T) {
	root := t.TempDir()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin dir: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte("0.6.0\n"), 0o600); err != nil {
		t.Fatalf("write pin: %v", err)
	}

	// Override walk to return only 0.6.0 and 0.6.1 — no 0.7.0 manifest.
	withMigrationManifestChainOverride(t, map[string]string{
		"0.6.0": `{"schema_version":1,"target_version":"0.6.0","min_prior_version":"0.5.0","operations":[]}`,
		"0.6.1": `{"schema_version":1,"target_version":"0.6.1","min_prior_version":"0.6.0","operations":[]}`,
	})

	inst := &installer{root: root, pinVersion: "0.7.0", sys: RealSystem{}}
	_, err := inst.planUpgradeMigrations()
	if err == nil {
		t.Fatal("expected error for missing target manifest, got nil")
	}
	if !strings.Contains(err.Error(), "missing migration manifest") {
		t.Fatalf("expected 'missing migration manifest' error, got: %v", err)
	}
}

func TestValidateUpgradeMigrationOperation_AppendToFile(t *testing.T) {
	// Valid append_to_file operation should pass validation.
	validOp := upgradeMigrationOperation{
		ID:        "append_test",
		Kind:      upgradeMigrationKindAppendToFile,
		Rationale: "Test append",
		Path:      ".agent-layer/instructions/00_rules.md",
		Value:     []byte(`"appended content"`),
	}
	if err := validateUpgradeMigrationOperation(validOp); err != nil {
		t.Fatalf("expected valid operation to pass, got: %v", err)
	}

	// Missing path.
	missingPath := validOp
	missingPath.Path = ""
	if err := validateUpgradeMigrationOperation(missingPath); err == nil {
		t.Fatal("expected error for missing path")
	}

	// Missing value.
	missingValue := validOp
	missingValue.Value = nil
	if err := validateUpgradeMigrationOperation(missingValue); err == nil {
		t.Fatal("expected error for missing value")
	}

	// Non-string value.
	nonStringValue := validOp
	nonStringValue.Value = []byte(`42`)
	if err := validateUpgradeMigrationOperation(nonStringValue); err == nil {
		t.Fatal("expected error for non-string value")
	}
}

func containsAll(text string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(text, part) {
			return false
		}
	}
	return true
}

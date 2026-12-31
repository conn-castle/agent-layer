package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/version"
)

// planMigrationsForTest pins root at source and plans its migrations to target.
func planMigrationsForTest(t *testing.T, root, source, target string) migrationPlan {
	t.Helper()
	writePinForTest(t, root, source)
	plan, err := (&installer{root: root, pinVersion: target, sys: RealSystem{}}).planUpgradeMigrations()
	require.NoError(t, err)
	return plan
}

// runMigrationsForTest pins root at source, runs its migrations to target, and
// returns the reported entries and warnings.
func runMigrationsForTest(t *testing.T, root, source, target string) ([]UpgradeMigrationEntry, string) {
	t.Helper()
	writePinForTest(t, root, source)
	var warn bytes.Buffer
	inst := &installer{root: root, pinVersion: target, sys: RealSystem{}, warnWriter: &warn}
	require.NoError(t, inst.prepareUpgradeMigrations())
	require.NoError(t, inst.runMigrations())
	return inst.migrations.report.Entries, warn.String()
}

// overrideMigrationForTest replaces the target manifest with one operation.
func overrideMigrationForTest(t *testing.T, target, minPrior, operation string) {
	t.Helper()
	withMigrationManifestOverride(t, target, fmt.Sprintf(`{"schema_version":1,"target_version":%q,"min_prior_version":%q,"operations":[%s]}`, target, minPrior, operation))
}

func TestLoadUpgradeMigrationManifestByVersion(t *testing.T) {
	manifest, manifestPath, err := loadUpgradeMigrationManifestByVersion("0.7.0")
	require.NoError(t, err)
	require.Equal(t, "migrations/0.7.0.json", manifestPath)
	require.Equal(t, "0.7.0", manifest.TargetVersion)
	require.NotEmpty(t, manifest.MinPriorVersion)
}

func TestLoadUpgradeMigrationManifestByVersion_Missing(t *testing.T) {
	_, _, err := loadUpgradeMigrationManifestByVersion("9.9.9")
	require.ErrorContains(t, err, "missing migration manifest")
	require.ErrorContains(t, err, "migrations/9.9.9.json")
}

func TestPlanUpgradeMigrations_SourceTooOldSkipsSourceDependent(t *testing.T) {
	overrideMigrationForTest(t, "0.7.0", "0.6.0", `{"id":"dep_delete","kind":"delete_file","rationale":"Delete removed managed file","path":"docs/agent-layer/LEGACY.md"}`)

	plan := planMigrationsForTest(t, t.TempDir(), "0.5.0", "0.7.0")
	require.Equal(t, "0.5.0", plan.report.SourceVersion)
	require.Equal(t, UpgradeMigrationSourcePin, plan.report.SourceVersionOrigin)
	require.Len(t, plan.report.Entries, 1)
	require.Equal(t, UpgradeMigrationStatusSkippedSourceTooOld, plan.report.Entries[0].Status)
	require.Empty(t, plan.executable)
}

func TestPlanUpgradeMigrationsRecoversSourceVersionWithoutPin(t *testing.T) {
	for _, test := range []struct {
		name       string
		version    string
		wantOrigin UpgradeMigrationSourceOrigin
		seed       func(*testing.T, string)
	}{
		{
			name:       "managed baseline",
			version:    "0.6.0",
			wantOrigin: UpgradeMigrationSourceBaseline,
			seed: func(t *testing.T, root string) {
				t.Helper()
				now := time.Now().UTC().Format(time.RFC3339)
				state := managedBaselineState{
					SchemaVersion: baselineStateSchemaVersion, BaselineVersion: "0.6.0",
					Source: baselineStateSourceWrittenByUpgrade, CreatedAt: now, UpdatedAt: now,
					Files: []manifestFileEntry{{Path: "docs/agent-layer/CONTEXT.md", FullHashNormalized: "hash"}},
				}
				require.NoError(t, writeManagedBaselineState(root, RealSystem{}, state))
			},
		},
		{
			name:       "latest upgrade snapshot",
			version:    "0.6.1",
			wantOrigin: UpgradeMigrationSourceSnapshot,
			seed: func(t *testing.T, root string) {
				t.Helper()
				writeTestSnapshot(t, root, newTestSnapshot("source", fileEntry(pinVersionRelPath, "0.6.1\n", 0o644)))
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			overrideMigrationForTest(t, "0.7.0", "0.6.0", `{"id":"source_dependent","kind":"delete_file","rationale":"exercise source-gated migration","path":"legacy.txt"}`)
			inst := &installer{root: root, pinVersion: "0.7.0", sys: RealSystem{}}
			test.seed(t, root)

			plan, err := inst.planUpgradeMigrations()
			require.NoError(t, err)
			require.Equal(t, test.version, plan.report.SourceVersion)
			require.Equal(t, test.wantOrigin, plan.report.SourceVersionOrigin)
			require.Len(t, plan.executable, 1)
			require.Equal(t, "source_dependent", plan.executable[0].ID)
		})
	}
}

func seedRenameMigration(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeTransitionFile(t, root, ".agent-layer/legacy.md", []byte("legacy\n"))
	overrideMigrationForTest(t, "0.7.0", "0.6.0", `{"id":"rename_managed","kind":"rename_file","rationale":"Move managed file","source_agnostic":true,"from":".agent-layer/legacy.md","to":".agent-layer/new.md"}`)
	return root
}

func TestPlanUpgradeMigrations_RollbackTargetsIncludeRenameDestination(t *testing.T) {
	root := seedRenameMigration(t)

	plan := planMigrationsForTest(t, root, "0.6.0", "0.7.0")
	require.Contains(t, plan.rollbackTargets, filepath.Join(root, ".agent-layer", "legacy.md"))
	require.Contains(t, plan.rollbackTargets, filepath.Join(root, ".agent-layer", "new.md"))
}

func TestRunMigrations_AppliesAndReportsStatus(t *testing.T) {
	root := seedRenameMigration(t)

	entries, warnings := runMigrationsForTest(t, root, "0.6.0", "0.7.0")
	require.FileExists(t, filepath.Join(root, ".agent-layer", "new.md"))
	requireAbsent(t, filepath.Join(root, ".agent-layer", "legacy.md"))
	require.Len(t, entries, 1)
	require.Equal(t, UpgradeMigrationStatusApplied, entries[0].Status)
	require.Contains(t, warnings, "Migration report:")
	require.Contains(t, warnings, "rename_managed")
}

const (
	legacySkillPath  = ".agent-layer/skills/implement-legacy.md"
	renamedSkillPath = ".agent-layer/skills/dispatch-agent/SKILL.md"
)

// seedSkillRenameMigration returns an installed repo missing the renamed skill,
// with a 1.1.0 manifest that renames it from its legacy path.
func seedSkillRenameMigration(t *testing.T) string {
	t.Helper()
	root := seedRepoForTest(t, "1.0.0")
	seedWorkflowBundleForTest(t, root)
	require.NoError(t, os.Remove(filepath.Join(root, renamedSkillPath)))
	overrideMigrationForTest(t, "1.1.0", "1.0.0", fmt.Sprintf(`{"id":"rename_implement","kind":"rename_file","rationale":"Move legacy skill path","from":%q,"to":%q}`, legacySkillPath, renamedSkillPath))
	return root
}

func writeLegacySkill(t *testing.T, root string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, legacySkillPath), readTestTemplate(t, "skills-catalog/dispatch-agent/SKILL.md"))
}

func TestBuildUpgradePlan_ManifestCoverageSkipsHashRenameInference(t *testing.T) {
	root := seedSkillRenameMigration(t)
	writeLegacySkill(t, root)

	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{TargetPinVersion: "1.1.0", System: RealSystem{}})
	require.NoError(t, err)
	require.Empty(t, plan.TemplateRenames)
	require.Nil(t, findUpgradeChange(plan.TemplateAdditions, renamedSkillPath))
	require.Nil(t, findUpgradeChange(plan.TemplateRemovalsOrOrphans, legacySkillPath))
	require.Len(t, plan.MigrationReport.Entries, 1)
	require.Equal(t, UpgradeMigrationStatusPlanned, plan.MigrationReport.Entries[0].Status)
}

func TestBuildUpgradePlan_ManifestCoverageFiltersTemplateUpdates(t *testing.T) {
	root := seedRepoForTest(t, "1.0.0")
	writeTestFile(t, filepath.Join(root, ".agent-layer", "gitignore.block"), "# custom block\n")
	overrideMigrationForTest(t, "1.1.0", "1.0.0", `{"id":"cover_update_path","kind":"delete_generated_artifact","rationale":"Cover path to suppress template update diff","source_agnostic":true,"path":".agent-layer/gitignore.block"}`)

	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{TargetPinVersion: "1.1.0", System: RealSystem{}})
	require.NoError(t, err)
	require.Nil(t, findUpgradeChange(plan.TemplateUpdates, ".agent-layer/gitignore.block"))
}

func TestBuildUpgradePlan_NoopMigrationDoesNotHideTemplateChange(t *testing.T) {
	// The legacy source file is absent, so the rename will no-op. The plan must
	// still show the skill as an addition so the user knows the template writer
	// will create it.
	root := seedSkillRenameMigration(t)

	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{TargetPinVersion: "1.1.0", System: RealSystem{}})
	require.NoError(t, err)
	require.NotNil(t, findUpgradeChange(plan.TemplateAdditions, renamedSkillPath))
}

func TestRun_UpgradeRoundTripWithMigrationManifest(t *testing.T) {
	root := seedSkillRenameMigration(t)
	writeLegacySkill(t, root)

	require.NoError(t, upgradeForTest(root, RealSystem{}))
	require.FileExists(t, filepath.Join(root, renamedSkillPath))
	requireAbsent(t, filepath.Join(root, legacySkillPath))
}

func TestExecuteConfigSetDefaultMigration(t *testing.T) {
	const key, rationale = "agents.test-agent.enabled", "New agent added for testing."
	op := upgradeMigrationOperation{ID: "add-test-key", Kind: upgradeMigrationKindConfigSetDefault, Key: key, Value: []byte(`false`), Rationale: rationale}

	t.Run("prompt choice overrides the manifest default", func(t *testing.T) {
		root := t.TempDir()
		configPath := writeMigrationConfigForTest(t, root, "[agents]\n")
		var prompted []any
		prompter := autoApprovePrompter()
		prompter.ConfigSetDefaultFunc = func(key string, manifestValue any, rationale string, _ *config.FieldDef) (any, error) {
			prompted = append(prompted, key, manifestValue, rationale)
			return true, nil
		}
		changed, err := (&installer{root: root, prompter: prompter, sys: RealSystem{}}).executeConfigSetDefaultMigration(op)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, []any{key, false, rationale}, prompted)
		require.Contains(t, readTestFile(t, configPath), "enabled = true")
	})

	t.Run("no prompt uses the manifest default", func(t *testing.T) {
		root := t.TempDir()
		configPath := writeMigrationConfigForTest(t, root, "[agents]\n")
		changed, err := (&installer{root: root, prompter: autoApprovePrompter(), sys: RealSystem{}}).executeConfigSetDefaultMigration(op)
		require.NoError(t, err)
		require.True(t, changed)
		require.Contains(t, readTestFile(t, configPath), "enabled = false")
	})
}

func TestExecuteConfigDeleteKeyMigration(t *testing.T) {
	const gemini = "[agents.gemini]\nenabled = true\nmodel = \"custom\"\n"
	for _, tc := range []struct {
		name, config, key string
		noop              bool
		want, gone        []string
	}{
		{name: "deletes leaf", config: gemini, key: "agents.gemini.model", want: []string{"enabled = true"}, gone: []string{"model"}},
		{
			name: "deletes table and prunes parents", key: "agents.gemini",
			config: gemini + "\n[warnings]\ninstruction_token_threshold = 10000",
			want:   []string{"[warnings]"}, gone: []string{"gemini", "[agents]"},
		},
		{name: "missing key is a no-op", config: "[agents]\n", key: "agents.gemini", noop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			configPath := writeMigrationConfigForTest(t, root, tc.config)
			changed, err := (&installer{root: root, sys: RealSystem{}}).executeConfigDeleteKeyMigration(tc.key)
			require.NoError(t, err)
			require.Equal(t, !tc.noop, changed)
			got := readTestFile(t, configPath)
			for _, want := range tc.want {
				require.Contains(t, got, want)
			}
			for _, gone := range tc.gone {
				require.NotContains(t, got, gone)
			}
		})
	}
}

func TestValidateUpgradeMigrationOperation_KindFields(t *testing.T) {
	replace := func(key, from string) upgradeMigrationOperation {
		return upgradeMigrationOperation{Kind: upgradeMigrationKindConfigReplaceString, Key: key, From: from, To: "antigravity"}
	}
	appendTo := func(path, value string) upgradeMigrationOperation {
		return upgradeMigrationOperation{Kind: upgradeMigrationKindAppendToFile, Path: path, Value: json.RawMessage(value)}
	}
	const rules = ".agent-layer/instructions/00_rules.md"
	for _, tc := range []struct {
		name    string
		op      upgradeMigrationOperation
		wantErr string
	}{
		{name: "delete key with invalid key", op: upgradeMigrationOperation{Kind: upgradeMigrationKindConfigDeleteKey, Key: "agents..gemini"}, wantErr: "invalid key"},
		{name: "replace string", op: replace("mcp.servers[].clients[]", "gemini")},
		{name: "replace string with invalid key", op: replace("mcp..clients[]", "gemini"), wantErr: "invalid key"},
		{name: "replace string without from", op: replace("mcp.servers[].clients[]", ""), wantErr: "requires from and to"},
		{name: "append", op: appendTo(rules, `"appended content"`)},
		{name: "append without path", op: appendTo("", `"appended content"`), wantErr: "requires path"},
		{name: "append without value", op: appendTo(rules, ""), wantErr: "requires value"},
		{name: "append non-string value", op: appendTo(rules, `42`), wantErr: "must be a JSON string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.op.ID, tc.op.Rationale = "test-op", "Exercise validation."
			err := validateUpgradeMigrationOperation(tc.op)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestConfigRenameMigrationRejectsConflictingDestinationWithoutMutation(t *testing.T) {
	root := t.TempDir()
	const content = "[from]\nkey = \"source\"\n[to]\nkey = \"destination\"\n"
	configPath := writeMigrationConfigForTest(t, root, content)
	op := upgradeMigrationOperation{ID: "rename-conflict", Kind: upgradeMigrationKindConfigRenameKey, Rationale: "move a configuration key", From: "from.key", To: "to.key"}
	changed, err := (&installer{root: root, sys: RealSystem{}}).executeUpgradeMigrationOperation(op)
	require.ErrorContains(t, err, "config key rename conflict")
	require.False(t, changed)
	assertFileContent(t, configPath, content)
}

func TestConfigRenameMigrationDropsSourceWhenDestinationMatches(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeMigrationConfigForTest(t, root, "[from]\nkey = \"same\"\n[to]\nkey = \"same\"\n")
	changed, err := (&installer{root: root, sys: RealSystem{}}).executeConfigRenameKeyMigration("from.key", "to.key")
	require.NoError(t, err)
	require.True(t, changed)
	got := readTestFile(t, cfgPath)
	require.NotContains(t, got, "from")
	require.Contains(t, got, "[to]")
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
		changed, err := inst.executeUpgradeMigrationOperation(op)
		require.NoError(t, err, op.Kind)
		require.True(t, changed, op.Kind)
	}
	assertFileContent(t, cfgPath, after)

	// A table cannot move into an inline table without rewriting its values.
	const inline = "to = { a = 1 }\n[from]\nkey = 1\n"
	cfgPath = writeMigrationConfigForTest(t, root, inline)
	_, err := inst.executeConfigRenameKeyMigration("from", "to.from")
	require.ErrorContains(t, err, "edit it manually")
	assertFileContent(t, cfgPath, inline)
}

func TestUpgradeRefusesToMigrateLinkedConfig(t *testing.T) {
	root := seedRepoForTest(t, "1.13.1")
	link := filepath.Join(root, ".agent-layer", "config.toml")
	target := filepath.Join(root, "real.toml")
	template := readTestFile(t, link)
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink("../real.toml", link))
	overrideMigrationForTest(t, "1.14.0", "1.0.0", `{"id":"a","kind":"config_set_default","rationale":"r","key":"agents.grok.local_config_dir","value":true},
		{"id":"b","kind":"config_rename_key","rationale":"r","from":"old.name","to":"new.name"},
		{"id":"c","kind":"config_delete_key","rationale":"r","key":"old.gone"}`)
	opts := Options{System: RealSystem{}, Overwrite: true, Prompter: autoApprovePrompter(), PinVersion: "1.14.0"}
	refuse := func(wants ...string) {
		t.Helper()
		_, planErr := BuildUpgradePlan(root, UpgradePlanOptions{System: RealSystem{}, TargetPinVersion: "1.14.0"})
		for _, err := range []error{planErr, Run(root, opts)} {
			for _, want := range wants {
				require.ErrorContains(t, err, want)
			}
		}
		requireAbsent(t, filepath.Join(root, upgradeSnapshotDirRelPath))
	}
	refuse("target does not exist")
	before := template + "\n[old]\nname = 1\ngone = 2\n"
	writeTestFile(t, target, before)
	refuse("symbolic link", "set agents.grok.local_config_dir (default: true)", "rename old.name to new.name", "remove old.gone")
	assertFileContent(t, target, before)

	// Following the printed step lets the upgrade finish with the link intact.
	edited := strings.Replace(template, "[agents.grok]\n", "[agents.grok]\nlocal_config_dir = true\n", 1)
	writeTestFile(t, target, edited)
	require.NoError(t, Run(root, opts))
	assertFileContent(t, target, edited)
	dest, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, "../real.toml", dest)
}

func TestConfigMigrationsSkipMissingConfig(t *testing.T) {
	for _, op := range []upgradeMigrationOperation{
		// Invalid key paths pin that the missing-file check precedes key parsing.
		{Kind: upgradeMigrationKindConfigRenameKey, From: "a..b", To: "c"},
		{Kind: upgradeMigrationKindConfigDeleteKey, Key: "a..b"},
		{Kind: upgradeMigrationKindConfigSetDefault, Key: "a..b", Value: []byte(`false`)},
	} {
		t.Run(string(op.Kind), func(t *testing.T) {
			root := t.TempDir()
			prompter := autoApprovePrompter()
			prompter.ConfigSetDefaultFunc = func(string, any, string, *config.FieldDef) (any, error) {
				t.Fatal("unexpected config default prompt")
				return nil, nil
			}
			changed, err := (&installer{root: root, prompter: prompter, sys: RealSystem{}}).executeUpgradeMigrationOperation(op)
			require.NoError(t, err)
			require.False(t, changed)
			requireAbsent(t, filepath.Join(root, ".agent-layer"))
		})
	}
}

// Check the supported source floor and exact operations for each release.
// Users without a known source version must still get every listed operation.
func TestLoadUpgradeMigrationManifest_ShippedContracts(t *testing.T) {
	disabled := json.RawMessage(`false`)
	renameClaudeVSCode := upgradeMigrationOperation{ID: "a-rename-claude-vscode-enabled-key", Kind: upgradeMigrationKindConfigRenameKey, From: "agents.claude-vscode.enabled", To: "agents.claude_vscode.enabled"}
	defaultClaudeVSCode := upgradeMigrationOperation{ID: "b-set-default-claude_vscode-enabled", Kind: upgradeMigrationKindConfigSetDefault, Key: "agents.claude_vscode.enabled", Value: disabled}
	for _, tc := range []struct {
		version  string
		minPrior string
		ops      []upgradeMigrationOperation
	}{
		{version: "0.8.1", minPrior: "0.8.0"},
		{version: "0.8.2", minPrior: "0.8.0", ops: []upgradeMigrationOperation{
			{ID: "add-claude-vscode-enabled", Kind: upgradeMigrationKindConfigSetDefault, Key: "agents.claude-vscode.enabled", Value: disabled},
		}},
		{version: "0.8.8", minPrior: "0.8.0", ops: []upgradeMigrationOperation{renameClaudeVSCode, defaultClaudeVSCode}},
		{version: "0.9.0", minPrior: "0.8.0", ops: []upgradeMigrationOperation{
			renameClaudeVSCode,
			defaultClaudeVSCode,
			{ID: "c-rename-slash-commands-dir-to-skills", Kind: upgradeMigrationKindRenameFile, From: ".agent-layer/slash-commands", To: ".agent-layer/skills"},
			{ID: "d-migrate-all-skills-to-directory-format", Kind: upgradeMigrationKindMigrateSkillsFormat, Path: ".agent-layer/skills", Breaking: true},
		}},
		// Re-run safety comes from al upgrade bumping the pin on success, so
		// later runs skip this manifest entirely.
		{version: "0.10.2", minPrior: "0.10.1", ops: []upgradeMigrationOperation{
			{ID: "a-delete-old-agents-antigravity", Kind: upgradeMigrationKindConfigDeleteKey, Key: "agents.antigravity"},
			{ID: "b-rename-agents-gemini-enabled", Kind: upgradeMigrationKindConfigRenameKey, From: "agents.gemini.enabled", To: "agents.antigravity.enabled"},
			{ID: "c-delete-agents-gemini", Kind: upgradeMigrationKindConfigDeleteKey, Key: "agents.gemini"},
			{ID: "d-set-default-agents-antigravity-enabled", Kind: upgradeMigrationKindConfigSetDefault, Key: "agents.antigravity.enabled", Value: disabled},
			{ID: "e-replace-gemini-mcp-client", Kind: upgradeMigrationKindConfigReplaceString, Key: "mcp.servers[].clients[]", From: "gemini", To: "antigravity"},
			{ID: "f-delete-orphan-gemini-md", Kind: upgradeMigrationKindDeleteGeneratedArtifact, Path: "GEMINI.md"},
		}},
		// Collapses unreleased patch-line work into one release, preserves the
		// 0.10.2 floor for unpinned legacy upgrades, and defaults new opt-in
		// settings off for non-interactive runs.
		{version: "0.12.0", minPrior: "0.10.2", ops: []upgradeMigrationOperation{
			{ID: "i-rename-antigravity-agent-specific-model", Kind: upgradeMigrationKindConfigRenameKey, From: "agents.antigravity.agent_specific.model", To: "agents.antigravity.model"},
			{ID: "j-set-default-agents-codex-local-config-dir", Kind: upgradeMigrationKindConfigSetDefault, Key: "agents.codex.local_config_dir", Value: disabled},
			{ID: "k-set-default-notifications-chime", Kind: upgradeMigrationKindConfigSetDefault, Key: "notifications.chime", Value: disabled},
		}},
		{version: "0.12.1", minPrior: "0.10.2", ops: []upgradeMigrationOperation{
			{ID: "l-delete-codex-agents-home-shim", Kind: upgradeMigrationKindDeleteGeneratedArtifact, Path: ".codex/AGENTS.md"},
		}},
		{version: "0.15.0", minPrior: "0.10.2", ops: []upgradeMigrationOperation{
			{ID: "a-rename-playwright-catalog-skill", Kind: upgradeMigrationKindRenameFile, From: ".agent-layer/skills/playwright-cli", To: ".agent-layer/skills/playwright"},
		}},
		{version: "0.16.0", minPrior: "0.10.2", ops: []upgradeMigrationOperation{
			{ID: "a-claim-client-skill-roots", Kind: upgradeMigrationKindClaimSkillRoots},
			{ID: "b-rename-memory-to-01", Kind: upgradeMigrationKindRenameFile, From: ".agent-layer/instructions/02_memory.md", To: ".agent-layer/instructions/01_memory.md"},
			// Without this rename an upgraded repo keeps the old catalog directory: the
			// wizard installs and removes the skill under the new id only, so the stale
			// copy would stay on disk and keep answering `/agent-dispatch` while the
			// workflow skills instruct `/dispatch-agent`.
			{ID: "c-rename-dispatch-agent-catalog-skill", Kind: upgradeMigrationKindRenameFile, From: ".agent-layer/skills/agent-dispatch", To: ".agent-layer/skills/dispatch-agent"},
		}},
		{version: "0.16.1", minPrior: "0.10.2"},
		{version: "0.17.0", minPrior: "0.10.2", ops: []upgradeMigrationOperation{
			{ID: "add-grok-enabled", Kind: upgradeMigrationKindConfigSetDefault, Key: "agents.grok.enabled", Value: disabled},
		}},
		{version: "0.17.1", minPrior: "0.10.2", ops: []upgradeMigrationOperation{
			{ID: "l-delete-root-claude-md-shim", Kind: upgradeMigrationKindDeleteGeneratedArtifact, Path: "CLAUDE.md"},
		}},
	} {
		t.Run(tc.version, func(t *testing.T) {
			manifest, _, err := loadUpgradeMigrationManifestByVersion(tc.version)
			require.NoError(t, err)
			require.Equal(t, tc.minPrior, manifest.MinPriorVersion)
			requireShippedOperations(t, tc.ops, manifest.Operations)
		})
	}
}

func requireShippedOperations(t *testing.T, want, got []upgradeMigrationOperation) {
	t.Helper()
	// Compare operations independently of their order and explanatory text.
	got = slices.Clone(got)
	for i := range got {
		op := &got[i]
		require.True(t, op.SourceAgnostic, "op %s must be source_agnostic", op.ID)
		if op.Breaking {
			require.NotEmpty(t, op.BreakingNotice)
			require.NotEmpty(t, op.BreakingDetails)
		}
		op.SourceAgnostic, op.Rationale, op.BreakingNotice, op.BreakingDetails = false, "", "", nil
	}
	require.ElementsMatch(t, want, got)
}

func TestMigration_0_16_0_RenamesCatalogSkillDirectorySafely(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.16.0")
	require.NoError(t, err)
	i := slices.IndexFunc(manifest.Operations, func(op upgradeMigrationOperation) bool {
		return op.ID == "c-rename-dispatch-agent-catalog-skill"
	})
	require.GreaterOrEqual(t, i, 0)
	rename := manifest.Operations[i]

	t.Run("moves populated legacy directory intact", func(t *testing.T) {
		root := t.TempDir()
		legacyFile := filepath.Join(root, ".agent-layer", "skills", "agent-dispatch", "SKILL.md")
		writeTestFile(t, legacyFile, "skill bytes\n")

		changed, err := (&installer{root: root, sys: RealSystem{}}).executeUpgradeMigrationOperation(rename)
		require.NoError(t, err)
		require.True(t, changed, "populated legacy directory rename must report a change")
		requireAbsent(t, filepath.Join(root, ".agent-layer", "skills", "agent-dispatch"))
		assertFileContent(t, filepath.Join(root, ".agent-layer", "skills", "dispatch-agent", "SKILL.md"), "skill bytes\n")
	})

	t.Run("refuses populated destination without mutation", func(t *testing.T) {
		root := t.TempDir()
		legacyFile := filepath.Join(root, ".agent-layer", "skills", "agent-dispatch", "SKILL.md")
		destinationFile := filepath.Join(root, ".agent-layer", "skills", "dispatch-agent", "references", "existing.md")
		writeTestFile(t, legacyFile, "legacy\n")
		writeTestFile(t, destinationFile, "destination\n")

		changed, err := (&installer{root: root, sys: RealSystem{}}).executeUpgradeMigrationOperation(rename)
		require.ErrorContains(t, err, "reconcile .agent-layer/skills/agent-dispatch and .agent-layer/skills/dispatch-agent manually")
		require.ErrorContains(t, err, "rerun 'al upgrade'")
		require.False(t, changed, "refused rename must not report a change")
		assertFileContent(t, legacyFile, "legacy\n")
		assertFileContent(t, destinationFile, "destination\n")
	})

	t.Run("already migrated is a no-op", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "dispatch-agent"), 0o700))

		changed, err := (&installer{root: root, sys: RealSystem{}}).executeUpgradeMigrationOperation(rename)
		require.NoError(t, err)
		require.False(t, changed, "already-migrated rename must be a clean no-op")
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
	require.NoError(t, err)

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

	require.True(t, renamed, "manifest = %#v, want 02_memory.md renamed to 01_memory.md", manifest.Operations)
}

func TestUpgradeMigrationTargetVersion_UnpinnedKnownSourceWithoutManifests(t *testing.T) {
	withMigrationManifestChainOverride(t, map[string]string{})
	inst := &installer{root: t.TempDir(), sys: RealSystem{}}

	got, err := inst.upgradeMigrationTargetVersion()
	require.NoError(t, err)
	require.Equal(t, "", got)
}

func TestUpgradeMigrationTargetVersion_ExplicitPinBypassesTriggerRead(t *testing.T) {
	root := t.TempDir()
	configPath := writeMigrationConfigForTest(t, root, "[agents]\n")
	fault := newFaultSystem(RealSystem{})
	fault.readErrs[normalizePath(configPath)] = errors.New("config read boom")
	inst := &installer{root: root, pinVersion: "0.7.0", sys: fault}

	got, err := inst.upgradeMigrationTargetVersion()
	require.NoError(t, err)
	require.Equal(t, "0.7.0", got)
}

// TestDeleteGeneratedArtifact pins F-B2-2: `delete_generated_artifact` must only
// delete files Agent Layer itself produced (carrying the `GENERATED FILE`
// watermark). Anything else a user has at the same path must survive
// `al upgrade`.
func TestDeleteGeneratedArtifact(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		file        string
		content     string
		wantDeleted bool
		wantWarning string
	}{
		{name: "hand-authored file is preserved", file: "GEMINI.md", content: "# my Gemini notes\nNot generated, do not delete.\n"},
		// Watermarked deletion never recursively removes a directory without
		// explicit generated ownership proof.
		{name: "directory is preserved", file: "GEMINI.md/notes.md", content: "user notes\n", wantWarning: "refuses to remove directories"},
		{name: "watermark without source", file: "GEMINI.md", content: "<!--\n  GENERATED FILE\n-->\nbody\n", wantDeleted: true},
		{name: "watermarked file is deleted", file: "GEMINI.md", content: "<!--\n  GENERATED FILE\n  Source: .agent-layer/instructions/*.md\n-->\n\nbody\n", wantDeleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, tc.file)
			writeTestFile(t, path, tc.content)
			var warn bytes.Buffer
			inst := &installer{root: root, pinVersion: "0.10.2", sys: RealSystem{}, warnWriter: &warn}
			changed, err := inst.executeDeleteMigration("GEMINI.md", true)
			require.NoError(t, err)
			require.Equal(t, tc.wantDeleted, changed)
			if tc.wantWarning != "" {
				require.Contains(t, warn.String(), tc.wantWarning)
			}
			if !tc.wantDeleted {
				assertFileContent(t, path, tc.content)
				return
			}
			requireAbsent(t, path)

			// Re-running after the file is gone is a clean no-op, not an error.
			changed, err = inst.executeDeleteMigration("GEMINI.md", true)
			require.NoError(t, err)
			require.False(t, changed)
		})
	}
}

// TestDeleteMigration_DanglingSymlink pins that the watermark gate preserves a
// dangling symlink with a warning, because its target's content cannot be
// verified, while a plain delete_file removes the link entity itself.
func TestDeleteMigration_DanglingSymlink(t *testing.T) {
	t.Parallel()
	for relPath, watermarked := range map[string]bool{"GEMINI.md": true, ".agent-layer/stale-link": false} {
		t.Run(relPath, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			link := filepath.Join(root, relPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o750))
			if err := os.Symlink(filepath.Join(root, "missing-target"), link); err != nil {
				t.Skipf("symlinks unsupported on this platform: %v", err)
			}
			var warn bytes.Buffer
			inst := &installer{root: root, pinVersion: "0.10.2", sys: RealSystem{}, warnWriter: &warn}
			changed, err := inst.executeDeleteMigration(relPath, watermarked)
			require.NoError(t, err)
			require.Equal(t, !watermarked, changed)
			if !watermarked {
				requireAbsent(t, link)
				return
			}
			_, err = os.Lstat(link)
			require.NoError(t, err)
			require.Contains(t, warn.String(), "dangling symlink")
		})
	}
}

// TestConfigMigrationFromOperation_SurfacesAllConfigKinds locks in F-A-1:
// every config-kind migration operation must produce a ConfigKeyMigration so
// the upgrade preview tells the user what the migration will change. Before
// this test, config_delete_key was silently omitted from the preview even
// though deletes are the most destructive config mutation.
func TestConfigMigrationFromOperation_SurfacesAllConfigKinds(t *testing.T) {
	for _, tc := range []struct {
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := configMigrationFromOperation(tc.op)
			require.True(t, ok, "expected configMigrationFromOperation to surface %s", tc.op.Kind)
			require.Equal(t, tc.wantKey, got.Key)
			require.Equal(t, tc.wantTo, got.To)
		})
	}
}

func TestMigration_0_17_1_DeletesGeneratedRootClaudeShim(t *testing.T) {
	root := t.TempDir()
	writeTransitionFile(t, root, "CLAUDE.md", []byte("<!--\n  GENERATED FILE\n-->\n"))

	entries, _ := runMigrationsForTest(t, root, "0.17.0", "0.17.1")
	_, err := os.Stat(filepath.Join(root, "CLAUDE.md"))
	require.ErrorIs(t, err, os.ErrNotExist)
	requireMigrationStatus(t, entries, "l-delete-root-claude-md-shim", UpgradeMigrationStatusApplied)
}

func TestMigration_0_17_1_PreservesHandAuthoredRootClaude(t *testing.T) {
	root := t.TempDir()
	const content = "# Personal Claude notes\n"
	writeTransitionFile(t, root, "CLAUDE.md", []byte(content))

	entries, _ := runMigrationsForTest(t, root, "0.17.0", "0.17.1")
	assertFileContent(t, filepath.Join(root, "CLAUDE.md"), content)
	requireMigrationStatus(t, entries, "l-delete-root-claude-md-shim", UpgradeMigrationStatusNoop)
}

func TestMigration_0_17_0_AddsGrokEnabledDefault(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeMigrationConfigForTest(t, root, `[approvals]
mode = "all"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
`)

	entries, _ := runMigrationsForTest(t, root, "0.16.3", "0.17.0")
	requireMigrationStatus(t, entries, "add-grok-enabled", UpgradeMigrationStatusApplied)

	data := readTestFile(t, cfgPath)
	cfg, err := config.ParseConfig([]byte(data), cfgPath)
	require.NoError(t, err, "strict config parse failed after v0.17.0 migration:\n%s", data)
	require.NotNil(t, cfg.Agents.Grok.Enabled)
	require.False(t, *cfg.Agents.Grok.Enabled)
}

func writeMigrationConfigForTest(t *testing.T, root string, content string) string {
	t.Helper()
	cfgPath := filepath.Join(root, ".agent-layer", "config.toml")
	writeTestFile(t, cfgPath, content)
	return cfgPath
}

func writePinForTest(t *testing.T, root string, version string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, ".agent-layer", "al.version"), version+"\n")
}

func requireMigrationStatus(t *testing.T, entries []UpgradeMigrationEntry, id string, want UpgradeMigrationStatus) {
	t.Helper()
	for _, entry := range entries {
		if entry.ID == id {
			require.Equal(t, want, entry.Status, id)
			return
		}
	}
	t.Fatalf("missing migration report entry %s", id)
}

func TestListMigrationManifestVersions(t *testing.T) {
	versions, err := listMigrationManifestVersions()
	require.NoError(t, err)
	require.NotEmpty(t, versions)
	// Verify sorted ascending.
	for i := 1; i < len(versions); i++ {
		cmp, cmpErr := version.Compare(versions[i-1], versions[i])
		require.NoError(t, cmpErr, i)
		require.Negative(t, cmp, "versions not sorted ascending: %q >= %q", versions[i-1], versions[i])
	}
	require.Subset(t, versions, []string{"0.7.0", "0.8.2", "0.8.8", "0.9.0"})
}

func TestV013SkillMigrationsRenameWholeDirectoriesWithoutUnsafeDeletion(t *testing.T) {
	manifest, _, err := loadUpgradeMigrationManifestByVersion("0.13.0")
	require.NoError(t, err)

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
			require.Equal(t, wantTo, op.To, op.From)
			delete(wantRenames, op.From)
		case upgradeMigrationKindDeleteFile, upgradeMigrationKindDeleteGeneratedArtifact:
			if strings.HasPrefix(op.Path, ".agent-layer/skills/") {
				t.Errorf("unsafe automatic skill deletion in 0.13 migration: %#v", op)
			}
		}
	}

	require.Empty(t, wantRenames)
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
	for _, resource := range resources {
		writeTransitionFile(t, root, resource.seedPath, []byte(resource.content))
	}

	entries, _ := runMigrationsForTest(t, root, "0.12.3", "0.13.0")

	for _, resource := range resources {
		assertFileContent(t, filepath.Join(root, filepath.FromSlash(resource.finalPath)), resource.content)
		for _, obsolete := range []string{resource.seedPath, resource.obsoletePath} {
			_, err := os.Stat(filepath.Join(root, filepath.FromSlash(obsolete)))
			require.ErrorIs(t, err, os.ErrNotExist, obsolete)
		}
		requireMigrationStatus(t, entries, resource.operationID, UpgradeMigrationStatusApplied)
	}
}

// TestMigration_0_14_0_RemovesRetiredDispatchDefaults ensures users can
// upgrade a valid pre-async configuration instead of being left with strict
// TOML decode failures after the retired dispatch tables are removed.
func TestMigration_0_14_0_RemovesRetiredDispatchDefaults(t *testing.T) {
	root := t.TempDir()
	configPath := writeMigrationConfigForTest(t, root, `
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

	entries, _ := runMigrationsForTest(t, root, "0.13.0", "0.14.0")
	data := readTestFile(t, configPath)
	_, err := config.DecodeConfig([]byte(data), true)
	require.NoError(t, err, "migrated config must decode strictly without retired dispatch tables:\n%s", data)
	for _, id := range []string{
		"a-delete-retired-antigravity-dispatch-default",
		"b-delete-retired-claude-dispatch-default",
		"c-delete-retired-codex-dispatch-default",
	} {
		requireMigrationStatus(t, entries, id, UpgradeMigrationStatusApplied)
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
		require.NoError(t, err)
		require.Len(t, chain, 2)
		require.Equal(t, "0.6.1", chain[0].manifest.TargetVersion)
		require.Equal(t, "0.7.0", chain[1].manifest.TargetVersion)
	})

	t.Run("same_source_and_target_returns_empty", func(t *testing.T) {
		chain, err := collectMigrationChain("0.7.0", "0.7.0")
		require.NoError(t, err)
		require.Empty(t, chain)
	})

	t.Run("no_intermediate_manifests", func(t *testing.T) {
		chain, err := collectMigrationChain("0.6.1", "0.7.0")
		require.NoError(t, err)
		require.Len(t, chain, 1)
		require.Equal(t, "0.7.0", chain[0].manifest.TargetVersion)
	})

	t.Run("lower_bound_compare_error_names_bound", func(t *testing.T) {
		_, cmpErr := version.Compare("0.6.0", "bad")
		require.Error(t, cmpErr)
		_, err := collectMigrationChain("bad", "0.7.0")
		require.EqualError(t, err, "compare migration version 0.6.0 with source bad: "+cmpErr.Error())
	})
}

func TestPlanUpgradeMigrations_ChainsIntermediateManifests(t *testing.T) {
	withMigrationManifestChainOverride(t, map[string]string{
		"0.6.0": `{"schema_version":1,"target_version":"0.6.0","min_prior_version":"0.5.0","operations":[]}`,
		"0.6.1": `{"schema_version":1,"target_version":"0.6.1","min_prior_version":"0.6.0","operations":[
			{"id":"intermediate-op","kind":"delete_file","rationale":"cleanup intermediate","path":"stale.txt","source_agnostic":true}
		]}`,
		"0.7.0": `{"schema_version":1,"target_version":"0.7.0","min_prior_version":"0.6.0","operations":[
			{"id":"target-op","kind":"delete_file","rationale":"cleanup target","path":"old.txt","source_agnostic":true}
		]}`,
	})

	plan := planMigrationsForTest(t, t.TempDir(), "0.6.0", "0.7.0")
	require.Equal(t, "0.7.0", plan.report.TargetVersion)
	require.Equal(t, "0.6.0", plan.report.MinPriorVersion)
	ids := make([]string, 0, len(plan.report.Entries))
	for _, e := range plan.report.Entries {
		ids = append(ids, e.ID)
	}
	require.Equal(t, []string{"intermediate-op", "target-op"}, ids)
	require.Contains(t, plan.report.ManifestPath, "0.6.1.json")
	require.Contains(t, plan.report.ManifestPath, "0.7.0.json")
}

func TestPlanUpgradeMigrations_ChainDeduplicatesOperationIDs(t *testing.T) {
	withMigrationManifestChainOverride(t, map[string]string{
		"0.6.0": `{"schema_version":1,"target_version":"0.6.0","min_prior_version":"0.5.0","operations":[]}`,
		"0.6.1": `{"schema_version":1,"target_version":"0.6.1","min_prior_version":"0.6.0","operations":[
			{"id":"shared-op","kind":"delete_file","rationale":"from 0.6.1","path":"stale.txt","source_agnostic":true}
		]}`,
		"0.7.0": `{"schema_version":1,"target_version":"0.7.0","min_prior_version":"0.6.0","operations":[
			{"id":"shared-op","kind":"delete_file","rationale":"from 0.7.0","path":"stale.txt","source_agnostic":true}
		]}`,
	})

	// Only the first manifest in the chain contributes the shared ID.
	plan := planMigrationsForTest(t, t.TempDir(), "0.6.0", "0.7.0")
	require.Len(t, plan.report.Entries, 1)
	require.Equal(t, "shared-op", plan.report.Entries[0].ID)
	require.Equal(t, "from 0.6.1", plan.report.Entries[0].Rationale)
}

func TestPlanUpgradeMigrations_ChainSourceTooOldPerManifest(t *testing.T) {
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

	// Source 0.5.0 predates 0.6.1's min_prior_version, so that manifest's gated
	// op is skipped while its source-agnostic op still executes.
	plan := planMigrationsForTest(t, t.TempDir(), "0.5.0", "0.6.1")
	statuses := map[string]UpgradeMigrationStatus{}
	for _, e := range plan.report.Entries {
		statuses[e.ID] = e.Status
	}
	require.Equal(t, map[string]UpgradeMigrationStatus{
		"safe-op":        UpgradeMigrationStatusPlanned,
		"gated-op":       UpgradeMigrationStatusSkippedSourceTooOld,
		"agnostic-later": UpgradeMigrationStatusPlanned,
	}, statuses)

	execIDs := make([]string, 0, len(plan.executable))
	for _, op := range plan.executable {
		execIDs = append(execIDs, op.ID)
	}
	require.ElementsMatch(t, []string{"safe-op", "agnostic-later"}, execIDs)
}

func TestPlanUpgradeMigrations_KnownSourceMissingTargetManifestFails(t *testing.T) {
	root := t.TempDir()
	writePinForTest(t, root, "0.6.0")
	// Only 0.6.0 and 0.6.1 exist — no 0.7.0 manifest.
	withMigrationManifestChainOverride(t, map[string]string{
		"0.6.0": `{"schema_version":1,"target_version":"0.6.0","min_prior_version":"0.5.0","operations":[]}`,
		"0.6.1": `{"schema_version":1,"target_version":"0.6.1","min_prior_version":"0.6.0","operations":[]}`,
	})

	_, err := (&installer{root: root, pinVersion: "0.7.0", sys: RealSystem{}}).planUpgradeMigrations()
	require.ErrorContains(t, err, "missing migration manifest")
}

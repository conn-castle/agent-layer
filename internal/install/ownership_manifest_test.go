package install

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/version"
)

func TestLoadTemplateManifestByVersion_BackfillTags(t *testing.T) {
	versions := []string{"0.6.0", "0.6.1", "0.7.0"}
	excludedPaths := []string{".agent-layer/.env", ".agent-layer/.gitignore", ".agent-layer/config.toml"}
	for _, ver := range versions {
		manifest, err := loadTemplateManifestByVersion(ver)
		if err != nil {
			t.Fatalf("load manifest %s: %v", ver, err)
		}
		if manifest.Version != ver {
			t.Fatalf("manifest version = %q, want %q", manifest.Version, ver)
		}
		if len(manifest.Files) == 0 {
			t.Fatalf("manifest %s has no files", ver)
		}
		entries := manifestFileMap(manifest.Files)
		for _, excluded := range excludedPaths {
			if _, ok := entries[excluded]; ok {
				t.Fatalf("manifest %s unexpectedly includes excluded path %s", ver, excluded)
			}
		}
		allowEntry, ok := entries[commandsAllowRelPath]
		if !ok {
			t.Fatalf("manifest %s missing commands.allow entry", ver)
		}
		if allowEntry.PolicyID != "allowlist_lines_v1" {
			t.Fatalf("manifest %s commands.allow policy_id = %q", ver, allowEntry.PolicyID)
		}
	}
}

func TestLoadTemplateManifestByVersion_MissingVersion(t *testing.T) {
	_, err := loadTemplateManifestByVersion("9.9.9")
	if err == nil {
		t.Fatal("expected missing manifest error")
	}
}

func TestLoadAllTemplateManifests_ContainsBackfill(t *testing.T) {
	manifests, err := loadAllTemplateManifests()
	if err != nil {
		t.Fatalf("load all manifests: %v", err)
	}
	for _, version := range []string{"0.6.0", "0.6.1", "0.7.0"} {
		if _, ok := manifests[version]; !ok {
			t.Fatalf("missing manifest version %s", version)
		}
	}
}

func TestTemplateManifests_BackfillAndSizeBudget(t *testing.T) {
	const maxEmbeddedManifestBytes = 256 * 1024
	requiredVersions := []string{"0.6.0", "0.6.1", "0.7.0"}

	totalBytes := 0
	for _, versionValue := range requiredVersions {
		path := filepath.ToSlash(filepath.Join(templateManifestDir, versionValue+".json"))
		data, err := templates.Read(path)
		if err != nil {
			t.Fatalf("read required manifest %s: %v", versionValue, err)
		}
		totalBytes += len(data)
	}
	if totalBytes > maxEmbeddedManifestBytes {
		t.Fatalf("embedded manifest bytes %d exceed budget %d", totalBytes, maxEmbeddedManifestBytes)
	}
}

func TestWriteReadManagedBaselineState_RoundTrip(t *testing.T) {
	root := t.TempDir()
	sys := RealSystem{}
	state := managedBaselineState{
		SchemaVersion:   baselineStateSchemaVersion,
		BaselineVersion: "0.7.0",
		Source:          BaselineStateSourceWrittenByInit,
		CreatedAt:       "2026-02-09T00:00:00Z",
		UpdatedAt:       "2026-02-09T00:00:00Z",
		Files: []manifestFileEntry{
			{
				Path:               commandsAllowRelPath,
				FullHashNormalized: "abc123",
			},
		},
		Metadata: map[string]any{"note": "test"},
	}
	if err := writeManagedBaselineState(root, sys, state); err != nil {
		t.Fatalf("write managed baseline state: %v", err)
	}
	readBack, err := readManagedBaselineState(root, sys)
	if err != nil {
		t.Fatalf("read managed baseline state: %v", err)
	}
	if readBack.BaselineVersion != state.BaselineVersion {
		t.Fatalf("baseline_version = %q, want %q", readBack.BaselineVersion, state.BaselineVersion)
	}
	if readBack.Source != state.Source {
		t.Fatalf("source = %q, want %q", readBack.Source, state.Source)
	}
	if len(readBack.Files) != 1 || readBack.Files[0].Path != commandsAllowRelPath {
		t.Fatalf("unexpected files: %#v", readBack.Files)
	}
}

func TestRun_WritesManagedBaselineState(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("run install: %v", err)
	}
	statePath := filepath.Join(root, filepath.FromSlash(baselineStateRelPath))
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("expected baseline state file at %s: %v", statePath, err)
	}
	state, err := readManagedBaselineState(root, RealSystem{})
	if err != nil {
		t.Fatalf("read baseline state: %v", err)
	}
	if state.Source != BaselineStateSourceWrittenByInit {
		t.Fatalf("baseline source = %q, want %q", state.Source, BaselineStateSourceWrittenByInit)
	}
	if len(state.Files) == 0 {
		t.Fatal("expected baseline files")
	}
}

func TestRun_DoesNotWriteBaselineWhenManagedDiffsRemain(t *testing.T) {
	root := t.TempDir()
	blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	if err := os.MkdirAll(filepath.Dir(blockPath), 0o700); err != nil {
		t.Fatalf("mkdir block dir: %v", err)
	}
	if err := os.WriteFile(blockPath, []byte("custom block\n"), 0o600); err != nil {
		t.Fatalf("write custom block: %v", err)
	}
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("run install with preexisting diff: %v", err)
	}
	statePath := filepath.Join(root, filepath.FromSlash(baselineStateRelPath))
	_, err := os.Stat(statePath)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no baseline state file when diffs remain, got err=%v", err)
	}
}

func TestValidateTemplateManifest_ErrorPaths(t *testing.T) {
	base := templateManifest{
		SchemaVersion: templateManifestSchemaVersion,
		Version:       "0.7.0",
		GeneratedAt:   "2026-02-09T00:00:00Z",
		Files: []manifestFileEntry{{
			Path:               commandsAllowRelPath,
			FullHashNormalized: "abc",
		}},
	}
	if err := validateTemplateManifest(base); err != nil {
		t.Fatalf("expected base manifest to validate, got %v", err)
	}

	badSchema := base
	badSchema.SchemaVersion = 2
	if err := validateTemplateManifest(badSchema); err == nil {
		t.Fatal("expected schema validation error")
	}

	badVersion := base
	badVersion.Version = "not-semver"
	if err := validateTemplateManifest(badVersion); err == nil {
		t.Fatal("expected version validation error")
	}

	badTime := base
	badTime.GeneratedAt = "invalid-time"
	if err := validateTemplateManifest(badTime); err == nil {
		t.Fatal("expected generated_at_utc validation error")
	}

	dupPath := base
	dupPath.Files = append(dupPath.Files, dupPath.Files[0])
	if err := validateTemplateManifest(dupPath); err == nil {
		t.Fatal("expected duplicate path validation error")
	}
}

func TestValidateManifestVersionFields_ExactErrors(t *testing.T) {
	_, invalidErr := version.Normalize("not-semver")
	if invalidErr == nil {
		t.Fatal("expected normalize error for not-semver")
	}
	validate := map[string]func(string) error{
		"version": func(raw string) error {
			return validateTemplateManifest(templateManifest{
				SchemaVersion: templateManifestSchemaVersion,
				Version:       raw,
				GeneratedAt:   "2026-02-09T00:00:00Z",
			})
		},
		"target_version": func(raw string) error {
			return validateUpgradeMigrationManifest(upgradeMigrationManifest{
				SchemaVersion:   upgradeMigrationManifestSchemaVersion,
				TargetVersion:   raw,
				MinPriorVersion: "0.6.0",
			})
		},
		"min_prior_version": func(raw string) error {
			return validateUpgradeMigrationManifest(upgradeMigrationManifest{
				SchemaVersion:   upgradeMigrationManifestSchemaVersion,
				TargetVersion:   "0.7.0",
				MinPriorVersion: raw,
			})
		},
	}
	for field, fn := range validate {
		for raw, want := range map[string]string{
			"":           field + " is required",
			"  ":         field + " is required",
			"not-semver": `invalid ` + field + ` "not-semver": ` + invalidErr.Error(),
			"v0.7.0":     field + ` "v0.7.0" must be normalized to X.Y.Z`,
			" 0.7.0":     field + ` " 0.7.0" must be normalized to X.Y.Z`,
		} {
			if err := fn(raw); err == nil || err.Error() != want {
				t.Fatalf("%s=%q error = %v, want %q", field, raw, err, want)
			}
		}
	}
}

func TestValidateManagedBaselineState_ErrorPaths(t *testing.T) {
	base := managedBaselineState{
		SchemaVersion:   baselineStateSchemaVersion,
		BaselineVersion: "0.7.0",
		Source:          BaselineStateSourceWrittenByInit,
		CreatedAt:       "2026-02-09T00:00:00Z",
		UpdatedAt:       "2026-02-09T00:00:00Z",
		Files: []manifestFileEntry{{
			Path:               commandsAllowRelPath,
			FullHashNormalized: "abc",
		}},
	}
	if err := validateManagedBaselineState(base); err != nil {
		t.Fatalf("expected base state to validate, got %v", err)
	}

	badSchema := base
	badSchema.SchemaVersion = 99
	if err := validateManagedBaselineState(badSchema); err == nil {
		t.Fatal("expected schema validation error")
	}

	badTimes := base
	badTimes.CreatedAt = "bad"
	if err := validateManagedBaselineState(badTimes); err == nil {
		t.Fatal("expected created_at validation error")
	}

	missingSource := base
	missingSource.Source = ""
	if err := validateManagedBaselineState(missingSource); err == nil {
		t.Fatal("expected source validation error")
	}
}

func TestReadManagedBaselineState_DecodeError(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(root, filepath.FromSlash(baselineStateRelPath))
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	if err := os.WriteFile(statePath, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write invalid state: %v", err)
	}
	_, err := readManagedBaselineState(root, RealSystem{})
	if err == nil {
		t.Fatal("expected decode error")
	}
}

func TestWriteManagedBaselineState_ErrorPaths(t *testing.T) {
	root := t.TempDir()
	state := managedBaselineState{
		SchemaVersion:   baselineStateSchemaVersion,
		BaselineVersion: "0.7.0",
		Source:          BaselineStateSourceWrittenByInit,
		CreatedAt:       "2026-02-09T00:00:00Z",
		UpdatedAt:       "2026-02-09T00:00:00Z",
		Files: []manifestFileEntry{{
			Path:               commandsAllowRelPath,
			FullHashNormalized: "abc",
		}},
	}
	if err := writeManagedBaselineState(root, nil, state); err == nil {
		t.Fatal("expected nil system error")
	}

	invalid := state
	invalid.Source = ""
	if err := writeManagedBaselineState(root, RealSystem{}, invalid); err == nil {
		t.Fatal("expected validation error for invalid state")
	}
}

func TestUpgradePreservesUserOwnedCommandsAllow(t *testing.T) {
	sys := RealSystem{}
	manifest, err := loadTemplateManifestByVersion("1.9.0")
	require.NoError(t, err)
	legacyEntry, ok := manifestFileMap(manifest.Files)[commandsAllowRelPath]
	require.True(t, ok, "historical manifest must contain the legacy allowlist policy")

	for _, tc := range []struct {
		name     string
		contents string
	}{
		{name: "narrowed", contents: "git status\n"},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, Run(root, Options{System: sys, PinVersion: "1.9.0"}))
			state, err := readManagedBaselineState(root, sys)
			require.NoError(t, err)
			require.NotContains(t, manifestFileMap(state.Files), commandsAllowRelPath)
			state.Files = append(state.Files, legacyEntry)
			require.NoError(t, writeManagedBaselineState(root, sys, state))

			allowPath := filepath.Join(root, filepath.FromSlash(commandsAllowRelPath))
			require.NoError(t, os.WriteFile(allowPath, []byte(tc.contents), 0o600))

			plan, err := BuildUpgradePlan(root, UpgradePlanOptions{System: sys, TargetPinVersion: "1.9.1"})
			require.NoError(t, err)
			require.Nil(t, findUpgradeChange(plan.TemplateUpdates, commandsAllowRelPath))
			require.Nil(t, findUpgradeChange(plan.TemplateRemovalsOrOrphans, commandsAllowRelPath))

			prompter := autoApprovePrompter()
			prompter.OverwriteAllUnifiedPreviewFunc = func(managed, _ []DiffPreview) (bool, bool, error) {
				for _, preview := range managed {
					require.NotEqual(t, commandsAllowRelPath, preview.Path)
				}
				return true, true, nil
			}
			require.NoError(t, Run(root, Options{System: sys, PinVersion: "1.9.1", Overwrite: true, Prompter: prompter}))
			assertFileContent(t, allowPath, tc.contents)

			state, err = readManagedBaselineState(root, sys)
			require.NoError(t, err)
			require.Equal(t, BaselineStateSourceWrittenByUpgrade, state.Source)
			require.Equal(t, "1.9.1", state.BaselineVersion)
			require.NotContains(t, manifestFileMap(state.Files), commandsAllowRelPath)
		})
	}
}

func TestValidateManifestFileEntry_ErrorPaths(t *testing.T) {
	if err := validateManifestFileEntry(manifestFileEntry{
		FullHashNormalized: "abc",
	}); err == nil {
		t.Fatal("expected missing path error")
	}

	if err := validateManifestFileEntry(manifestFileEntry{
		Path: commandsAllowRelPath,
	}); err == nil {
		t.Fatal("expected missing full hash error")
	}

	rawPayload := json.RawMessage(`{"foo":"bar"}`)
	if err := validateManifestFileEntry(manifestFileEntry{
		Path:               commandsAllowRelPath,
		FullHashNormalized: "abc",
		PolicyPayload:      rawPayload,
	}); err == nil {
		t.Fatal("expected payload requires policy_id error")
	}
}

func TestValidateManagedBaselineState_MoreErrorPaths(t *testing.T) {
	base := managedBaselineState{
		SchemaVersion:   baselineStateSchemaVersion,
		BaselineVersion: "0.7.0",
		Source:          BaselineStateSourceWrittenByInit,
		CreatedAt:       "2026-02-09T00:00:00Z",
		UpdatedAt:       "2026-02-09T00:00:00Z",
		Files: []manifestFileEntry{{
			Path:               commandsAllowRelPath,
			FullHashNormalized: "abc",
		}},
	}

	noVersion := base
	noVersion.BaselineVersion = ""
	if err := validateManagedBaselineState(noVersion); err == nil {
		t.Fatal("expected missing baseline_version error")
	}

	badUpdated := base
	badUpdated.UpdatedAt = "bad"
	if err := validateManagedBaselineState(badUpdated); err == nil {
		t.Fatal("expected updated_at validation error")
	}

	noFiles := base
	noFiles.Files = nil
	if err := validateManagedBaselineState(noFiles); err == nil {
		t.Fatal("expected files required error")
	}

	dupPath := base
	dupPath.Files = append(dupPath.Files, dupPath.Files[0])
	if err := validateManagedBaselineState(dupPath); err == nil {
		t.Fatal("expected duplicate baseline file path error")
	}
}

func TestReadManagedBaselineState_NilSystem(t *testing.T) {
	_, err := readManagedBaselineState(t.TempDir(), nil)
	if err == nil {
		t.Fatal("expected nil system error")
	}
}

func TestReadManagedBaselineState_ValidationError(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(root, filepath.FromSlash(baselineStateRelPath))
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	invalid := `{"schema_version":9,"baseline_version":"0.7.0","source":"written_by_init","created_at_utc":"2026-02-09T00:00:00Z","updated_at_utc":"2026-02-09T00:00:00Z","files":[{"path":"` + commandsAllowRelPath + `","full_hash_normalized":"abc"}]}`
	if err := os.WriteFile(statePath, []byte(invalid), 0o600); err != nil {
		t.Fatalf("write invalid state: %v", err)
	}
	if _, err := readManagedBaselineState(root, RealSystem{}); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestWriteManagedBaselineState_MkdirAndWriteErrors(t *testing.T) {
	root := t.TempDir()
	state := managedBaselineState{
		SchemaVersion:   baselineStateSchemaVersion,
		BaselineVersion: "0.7.0",
		Source:          BaselineStateSourceWrittenByInit,
		CreatedAt:       "2026-02-09T00:00:00Z",
		UpdatedAt:       "2026-02-09T00:00:00Z",
		Files: []manifestFileEntry{{
			Path:               commandsAllowRelPath,
			FullHashNormalized: "abc",
		}},
	}

	mkdirFault := newFaultSystem(RealSystem{})
	statePath := filepath.Join(root, filepath.FromSlash(baselineStateRelPath))
	mkdirFault.mkdirErrs[normalizePath(filepath.Dir(statePath))] = errors.New("mkdir boom")
	if err := writeManagedBaselineState(root, mkdirFault, state); err == nil {
		t.Fatal("expected mkdir error")
	}

	writeFault := newFaultSystem(RealSystem{})
	writeFault.writeErrs[normalizePath(statePath)] = errors.New("write boom")
	if err := writeManagedBaselineState(root, writeFault, state); err == nil {
		t.Fatal("expected write error")
	}
}

func TestResolveBaselineVersion_Cases(t *testing.T) {
	if got, err := resolveBaselineVersion(nil); err != nil || got != baselineVersionUnknown {
		t.Fatalf("resolveBaselineVersion(nil) = %q, %v; want unknown, nil", got, err)
	}

	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}, pinVersion: "1.2.3"}
	if got, err := resolveBaselineVersion(inst); err != nil || got != "1.2.3" {
		t.Fatalf("resolveBaselineVersion(pin) = %q, %v; want 1.2.3, nil", got, err)
	}

	inst.pinVersion = "dev"
	if _, err := resolveBaselineVersion(inst); err == nil || !strings.Contains(err.Error(), "invalid pin version") {
		t.Fatalf("resolveBaselineVersion(invalid explicit pin) error = %v, want invalid pin version", err)
	}
	inst.pinVersion = ""

	// No pin file at all keeps the documented unknown label.
	if got, err := resolveBaselineVersion(inst); err != nil || got != baselineVersionUnknown {
		t.Fatalf("resolveBaselineVersion(no file) = %q, %v; want unknown, nil", got, err)
	}

	versionPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(versionPath), 0o700); err != nil {
		t.Fatalf("mkdir version dir: %v", err)
	}

	// An empty pin file is a valid no-version state, not an error.
	if err := os.WriteFile(versionPath, []byte("  \n"), 0o600); err != nil {
		t.Fatalf("write empty version: %v", err)
	}
	if got, err := resolveBaselineVersion(inst); err != nil || got != baselineVersionUnknown {
		t.Fatalf("resolveBaselineVersion(empty file) = %q, %v; want unknown, nil", got, err)
	}

	if err := os.WriteFile(versionPath, []byte("v0.7.0\n"), 0o600); err != nil {
		t.Fatalf("write version: %v", err)
	}
	if got, err := resolveBaselineVersion(inst); err != nil || got != "0.7.0" {
		t.Fatalf("resolveBaselineVersion(file) = %q, %v; want 0.7.0, nil", got, err)
	}

	// A non-empty malformed pin must fail loudly instead of collapsing to
	// the unknown label.
	if err := os.WriteFile(versionPath, []byte("dev\n"), 0o600); err != nil {
		t.Fatalf("write invalid version: %v", err)
	}
	if _, err := resolveBaselineVersion(inst); err == nil || !strings.Contains(err.Error(), "invalid pin version") {
		t.Fatalf("resolveBaselineVersion(invalid) error = %v, want invalid pin version", err)
	}
}

func TestBuildCurrentTemplateManifest_MalformedPinFails(t *testing.T) {
	root := t.TempDir()
	versionPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(versionPath), 0o700); err != nil {
		t.Fatalf("mkdir version dir: %v", err)
	}
	if err := os.WriteFile(versionPath, []byte("not-a-version\n"), 0o600); err != nil {
		t.Fatalf("write invalid version: %v", err)
	}
	inst := &installer{root: root, sys: RealSystem{}}
	if _, err := buildCurrentTemplateManifest(inst, time.Unix(0, 0)); err == nil || !strings.Contains(err.Error(), "invalid pin version") {
		t.Fatalf("buildCurrentTemplateManifest error = %v, want invalid pin version", err)
	}
}

func TestReadCurrentPinVersion_IgnoresCommentsAndBlankLines(t *testing.T) {
	root := t.TempDir()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin dir: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte("# team pin\n\nv0.21.0\n"), 0o600); err != nil {
		t.Fatalf("write pin: %v", err)
	}
	if got, err := readCurrentPinVersion(root, RealSystem{}); err != nil || got != "0.21.0" {
		t.Fatalf("readCurrentPinVersion(commented pin) = %q, %v; want 0.21.0, nil", got, err)
	}

	// Upgrades on a fresh clone (no managed baseline) must still start from the commented pin.
	inst := &installer{root: root, sys: RealSystem{}}
	resolution := inst.resolveUpgradeMigrationSourceVersion()
	if resolution.origin != UpgradeMigrationSourcePin || resolution.version != "0.21.0" {
		t.Fatalf("source resolution = %q from %q; want 0.21.0 from %q", resolution.version, resolution.origin, UpgradeMigrationSourcePin)
	}

	if err := os.WriteFile(pinPath, []byte("0.20.0\n0.21.0\n"), 0o600); err != nil {
		t.Fatalf("write multi-line pin: %v", err)
	}
	if _, err := readCurrentPinVersion(root, RealSystem{}); err == nil || !strings.Contains(err.Error(), "invalid pin version") {
		t.Fatalf("readCurrentPinVersion(multiple version lines) error = %v, want invalid pin version", err)
	}
}

func TestReadCurrentPinVersion_ErrorPaths(t *testing.T) {
	if _, err := readCurrentPinVersion(t.TempDir(), nil); err == nil {
		t.Fatal("expected nil system error")
	}

	root := t.TempDir()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir pin dir: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte("0.7.0\n"), 0o600); err != nil {
		t.Fatalf("write pin: %v", err)
	}

	readFault := newFaultSystem(RealSystem{})
	readFault.readErrs[normalizePath(pinPath)] = errors.New("read boom")
	if _, err := readCurrentPinVersion(root, readFault); err == nil {
		t.Fatal("expected read error")
	}
}

func TestWriteManagedBaselineIfConsistent_EarlyReturnAndBaselineReadError(t *testing.T) {
	var nilInst *installer
	if err := nilInst.writeManagedBaselineIfConsistent(BaselineStateSourceWrittenByInit); err != nil {
		t.Fatalf("nil installer should return nil, got %v", err)
	}

	instNoSystem := &installer{root: t.TempDir()}
	if err := instNoSystem.writeManagedBaselineIfConsistent(BaselineStateSourceWrittenByInit); err != nil {
		t.Fatalf("installer with nil system should return nil, got %v", err)
	}

	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	statePath := filepath.Join(root, filepath.FromSlash(baselineStateRelPath))
	if err := os.WriteFile(statePath, []byte("{bad-json"), 0o600); err != nil {
		t.Fatalf("corrupt baseline: %v", err)
	}
	inst := &installer{root: root, sys: RealSystem{}}
	if err := inst.writeManagedBaselineIfConsistent(BaselineStateSourceWrittenByInit); err == nil {
		t.Fatal("expected baseline decode error")
	}
}

func TestEncodeReleaseTemplateManifest(t *testing.T) {
	generatedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600))
	data, err := EncodeReleaseTemplateManifest("v1.2.3", generatedAt, map[string][]byte{
		issuesPath: []byte("# Issues\n" + ownershipMarkerEntriesStart + "\n- local\n"),
		".agent-layer/skills/custom-cli/SKILL.md":     []byte("skill"),
		".agent-layer/skills/agent-dispatch/SKILL.md": []byte("core skill under a runtime-only legacy prefix"),
		".agent-layer/instructions/00_base.md":        []byte("base"),
	}, []string{".agent-layer/skills/custom-cli/"})
	if err != nil {
		t.Fatalf("EncodeReleaseTemplateManifest: %v", err)
	}
	wantPrefix := "{\n  \"schema_version\": 1,\n  \"version\": \"1.2.3\",\n  \"generated_at_utc\": \"2026-01-02T02:04:05Z\",\n  \"files\": [\n"
	if !strings.HasPrefix(string(data), wantPrefix) || !strings.HasSuffix(string(data), "\n}\n") {
		t.Fatalf("manifest layout changed:\n%s", data)
	}
	var manifest templateManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if manifest.Version != "1.2.3" || manifest.GeneratedAt != "2026-01-02T02:04:05Z" {
		t.Fatalf("version/generated_at = %q/%q", manifest.Version, manifest.GeneratedAt)
	}
	if manifest.Metadata["source_version"] != "1.2.3" || len(manifest.Metadata) != 1 {
		t.Fatalf("metadata = %#v", manifest.Metadata)
	}
	wantPolicies := []struct{ path, policy string }{
		{".agent-layer/instructions/00_base.md", ""},
		{".agent-layer/skills/agent-dispatch/SKILL.md", ""},
		{".agent-layer/skills/custom-cli/SKILL.md", ownershipPolicyCatalogSkills},
		{issuesPath, ownershipPolicyMemoryEntries},
	}
	if len(manifest.Files) != len(wantPolicies) {
		t.Fatalf("files = %#v", manifest.Files)
	}
	for i, want := range wantPolicies {
		if manifest.Files[i].Path != want.path || manifest.Files[i].PolicyID != want.policy {
			t.Fatalf("files[%d] = %s/%s, want %s/%s", i, manifest.Files[i].Path, manifest.Files[i].PolicyID, want.path, want.policy)
		}
	}

}

func TestEncodeReleaseTemplateManifest_Errors(t *testing.T) {
	cases := []struct {
		name    string
		version string
		files   map[string][]byte
		want    string
	}{
		{"invalid version", "not-a-version", map[string][]byte{"a": []byte("a")}, "normalize version"},
		{"missing marker", "1.0.0", map[string][]byte{issuesPath: []byte("# Issues\n")}, "build ownership comparable for " + issuesPath},
		{"no files", "1.0.0", nil, "files is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := EncodeReleaseTemplateManifest(tc.version, time.Unix(0, 0), tc.files, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

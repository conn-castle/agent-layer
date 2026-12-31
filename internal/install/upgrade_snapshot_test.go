package install

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/launchers"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// seedRepoForTest installs a 1.0.0 repository to upgrade from.
func seedRepoForTest(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}))
	return root
}

func upgradeForTest(root string, sys System) error {
	return Run(root, Options{System: sys, Overwrite: true, Prompter: autoApprovePrompter(), PinVersion: "1.1.0"})
}

// failUpgradeForTest upgrades root with a one-shot write failure at failPath,
// requires an automatic rollback attributed to wantStep, and returns its snapshot.
func failUpgradeForTest(t *testing.T, root string, sys System, failPath, wantStep string) upgradeSnapshot {
	t.Helper()
	writeErr := errors.New("injected write failure")
	err := upgradeForTest(root, &writeFailOnceSystem{System: sys, failPath: failPath, err: writeErr})
	require.ErrorIs(t, err, writeErr)
	require.ErrorContains(t, err, wantStep)
	require.NotContains(t, err.Error(), "rollback failed")
	snapshot := latestSnapshot(t, root)
	require.Equal(t, upgradeSnapshotStatusAutoRolledBack, snapshot.Status)
	require.Equal(t, wantStep, snapshot.FailureStep)
	return snapshot
}

// newTestSnapshot returns an applied snapshot of entries.
func newTestSnapshot(id string, entries ...upgradeSnapshotEntry) upgradeSnapshot {
	return upgradeSnapshot{
		SchemaVersion: upgradeSnapshotSchemaVersion, SnapshotID: id, CreatedAtUTC: "2026-01-02T03:04:05Z",
		Status: upgradeSnapshotStatusApplied, Entries: entries,
	}
}

func fileEntry(path, content string, perm uint32) upgradeSnapshotEntry {
	return upgradeSnapshotEntry{Path: path, Kind: upgradeSnapshotEntryKindFile, Perm: &perm, ContentBase64: base64.StdEncoding.EncodeToString([]byte(content))}
}

func dirEntry(path string, perm uint32) upgradeSnapshotEntry {
	return upgradeSnapshotEntry{Path: path, Kind: upgradeSnapshotEntryKindDir, Perm: &perm}
}

func symlinkEntry(path, target string) upgradeSnapshotEntry {
	return upgradeSnapshotEntry{Path: path, Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: target}
}

func absentEntry(path string) upgradeSnapshotEntry {
	return upgradeSnapshotEntry{Path: path, Kind: upgradeSnapshotEntryKindAbsent}
}

func testSnapshotPath(root, id string) string {
	return filepath.Join(root, filepath.FromSlash(upgradeSnapshotDirRelPath), id+".json")
}

func writeTestSnapshot(t *testing.T, root string, snapshot upgradeSnapshot) {
	t.Helper()
	require.NoError(t, (&installer{root: root, sys: RealSystem{}}).writeUpgradeSnapshot(snapshot, false))
}

func readTestSnapshot(t *testing.T, path string) upgradeSnapshot {
	t.Helper()
	snapshot, err := readUpgradeSnapshot(path, RealSystem{})
	require.NoError(t, err)
	return snapshot
}

func rollbackForTest(root, id string, sys System) error {
	return RollbackUpgradeSnapshot(root, id, RollbackUpgradeSnapshotOptions{System: sys})
}

// writeTestSnapshots writes one empty snapshot per ID, each a minute newer than the last.
func writeTestSnapshots(t *testing.T, root string, ids ...string) {
	t.Helper()
	for idx, id := range ids {
		snapshot := newTestSnapshot(id)
		snapshot.CreatedAtUTC = time.Date(2026, time.January, 1, 0, idx, 0, 0, time.UTC).Format(time.RFC3339)
		writeTestSnapshot(t, root, snapshot)
	}
}

func requireSnapshotIDs(t *testing.T, inst *installer, want ...string) {
	t.Helper()
	files, err := inst.listUpgradeSnapshotFiles()
	require.NoError(t, err)
	ids := make([]string, 0, len(files))
	for _, file := range files {
		ids = append(ids, file.metadata.ID)
	}
	require.Equal(t, want, ids)
}

// captureForTest captures targets and returns the entries keyed by path.
func captureForTest(t *testing.T, root string, targets ...string) map[string]upgradeSnapshotEntry {
	t.Helper()
	inst := &installer{root: root, sys: RealSystem{}}
	entries := make(map[string]upgradeSnapshotEntry)
	for _, target := range targets {
		require.NoError(t, inst.captureUpgradeSnapshotTarget(target, entries), target)
	}
	return entries
}

func requirePerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, want, info.Mode().Perm(), path)
}

func TestRunWithOverwrite_WritesAppliedUpgradeSnapshot(t *testing.T) {
	root := seedRepoForTest(t)
	require.NoError(t, upgradeForTest(root, RealSystem{}))

	snapshot := latestSnapshot(t, root)
	require.Equal(t, upgradeSnapshotStatusApplied, snapshot.Status)
	require.NotEmpty(t, snapshot.Entries)
	versionEntry, ok := findSnapshotEntry(snapshot, ".agent-layer/al.version")
	require.True(t, ok, "snapshot missing .agent-layer/al.version entry")
	require.Equal(t, upgradeSnapshotEntryKindFile, versionEntry.Kind)
	versionBytes, err := base64.StdEncoding.DecodeString(versionEntry.ContentBase64)
	require.NoError(t, err)
	require.Equal(t, "1.0.0\n", string(versionBytes))
}

func TestRunWithOverwrite_RollbackRestoresGitignoreOnFailure(t *testing.T) {
	root := seedRepoForTest(t)
	const original = "node_modules/\n# user line\n"
	writeTransitionFile(t, root, ".gitignore", []byte(original))

	failUpgradeForTest(t, root, RealSystem{}, launchers.VSCodePaths(root).Command, "writeVSCodeLaunchers")
	assertFileContent(t, filepath.Join(root, ".gitignore"), original)
}

func TestRunWithOverwrite_RollbackCommandsAllowSeedOnFailure(t *testing.T) {
	for _, name := range []string{"missing", "existing"} {
		t.Run(name, func(t *testing.T) {
			root := seedRepoForTest(t)
			const relPath = ".agent-layer/commands.allow"
			const existing = "# project-owned approvals\ngit status\n"
			path := filepath.Join(root, filepath.FromSlash(relPath))
			if name == "missing" {
				require.NoError(t, os.Remove(path))
			} else {
				writeTransitionFile(t, root, relPath, []byte(existing))
			}

			snapshot := failUpgradeForTest(t, root, RealSystem{}, launchers.VSCodePaths(root).Command, "writeVSCodeLaunchers")
			entry, captured := findSnapshotEntry(snapshot, relPath)
			if name == "missing" {
				_, err := os.Lstat(path)
				require.ErrorIs(t, err, os.ErrNotExist)
				require.True(t, captured)
				require.Equal(t, upgradeSnapshotEntryKindAbsent, entry.Kind)
			} else {
				assertFileContent(t, path, existing)
				require.False(t, captured)
			}
		})
	}
}

func TestRunWithOverwrite_RollbackRestoresStatuslineSourceOnFailure(t *testing.T) {
	root := seedRepoForTest(t)
	// A pre-existing, user-customized statusline source must survive an automatic
	// rollback. writeStatuslineSources registers this path as a rollback target
	// (writeStatuslineSourcesTargetPaths), so unless the path is also captured by
	// upgradeSnapshotTargetPaths, rollback RemoveAll's it with no snapshot entry
	// to restore — silently destroying a file the user never asked to delete.
	// Statusline is disabled here, so the write step never touches the file: the
	// only thing that can delete it is the rollback bug this guards against.
	const custom = "#!/usr/bin/env bash\n# user-customized statusline\nprintf 'hello\\n'\n"
	writeTransitionFile(t, root, ".agent-layer/claude-statusline.sh", []byte(custom))

	failUpgradeForTest(t, root, RealSystem{}, launchers.VSCodePaths(root).Command, "writeVSCodeLaunchers")
	assertFileContent(t, filepath.Join(root, ".agent-layer", "claude-statusline.sh"), custom)
}

func TestRunWithOverwrite_RollbackRestoresDeletedUnknownPath(t *testing.T) {
	root := seedRepoForTest(t)
	require.NoError(t, os.Mkdir(filepath.Join(root, upgradeSnapshotDirRelPath), 0o755)) // #nosec G301 -- legacy storage.
	unknownA := filepath.Join(root, ".agent-layer", "a-unknown.txt")
	unknownB := filepath.Join(root, ".agent-layer", "b-unknown.txt")
	writeTestFile(t, unknownA, "a")
	writeTestFile(t, unknownB, "b")
	before := testutil.SnapshotEvidence(t, unknownA, unknownB)

	deletePromptCount := 0
	err := Run(root, Options{
		System:    RealSystem{},
		Overwrite: true,
		Prompter: &PromptFuncs{
			OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) { return true, true, nil },
			OverwritePreviewFunc:           func(DiffPreview) (bool, error) { return true, nil },
			DeleteUnknownAllFunc:           func([]string) (bool, error) { return false, nil },
			DeleteUnknownFunc: func(path string) (bool, error) {
				deletePromptCount++
				if strings.HasSuffix(path, "a-unknown.txt") {
					require.Equal(t, upgradeSnapshotStatusCreated, latestSnapshot(t, root).Status)
					return true, nil
				}
				require.NoFileExists(t, unknownA)
				return false, fmt.Errorf("prompt failed for %s", path)
			},
		},
		PinVersion: "1.1.0",
	})
	require.ErrorContains(t, err, "handleUnknowns")
	require.GreaterOrEqual(t, deletePromptCount, 2)
	require.Equal(t, before, testutil.SnapshotEvidence(t, unknownA, unknownB))

	snapshot := latestSnapshot(t, root)
	require.Equal(t, upgradeSnapshotStatusAutoRolledBack, snapshot.Status)
	require.Equal(t, "handleUnknowns", snapshot.FailureStep)
}

func TestRunWithOverwrite_SnapshotMarksRollbackFailed(t *testing.T) {
	root := seedRepoForTest(t)
	seedWorkflowBundleForTest(t, root)

	faults := newFaultSystem(RealSystem{})
	managedFile := normalizePath(filepath.Join(root, ".gitignore"))
	faults.writeErrs[managedFile] = errors.New("write failure")
	faults.removeErrs[managedFile] = errors.New("rollback remove failure")
	require.ErrorContains(t, upgradeForTest(root, faults), "rollback failed")

	snapshot := latestSnapshot(t, root)
	require.Equal(t, upgradeSnapshotStatusRollbackFailed, snapshot.Status)
	require.Contains(t, snapshot.FailureError, "write failure")
	require.Contains(t, snapshot.FailureError, "rollback remove failure")
	require.NotContains(t, snapshot.RollbackTargets, ".agent-layer/open-vscode.command", "scope must exclude later steps")

	const unrelatedContent = "post-failure user edit\n"
	unrelatedPath := launchers.VSCodePaths(root).Command
	require.NoError(t, os.MkdirAll(filepath.Dir(unrelatedPath), 0o700))
	writeTestFile(t, unrelatedPath, unrelatedContent)
	require.NoError(t, rollbackForTest(root, snapshot.SnapshotID, RealSystem{}))
	restored := latestSnapshot(t, root)
	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, restored.Status)
	require.Equal(t, snapshot.FailureStep, restored.FailureStep)
	require.Equal(t, snapshot.FailureError, restored.FailureError)
	assertFileContent(t, unrelatedPath, unrelatedContent)
}

func TestRunWithOverwrite_RollbackScopesToExecutedStepTargets(t *testing.T) {
	root := seedRepoForTest(t)
	seedWorkflowBundleForTest(t, root)

	// Rollback must not touch docs, which only later steps write.
	faults := newFaultSystem(RealSystem{})
	faults.removeErrs[normalizePath(filepath.Join(root, "docs", "agent-layer"))] = errors.New("unexpected remove of unrelated path")
	failUpgradeForTest(t, root, faults, filepath.Join(root, ".agent-layer", "al.version"), "writeVersionFile")

	_, err := os.Stat(filepath.Join(root, "docs", "agent-layer", "BACKLOG.md"))
	require.NoError(t, err)
}

func TestRunWithOverwrite_RollbackRestoresPartiallyAppliedMigrations(t *testing.T) {
	root := t.TempDir()
	writePinForTest(t, root, "1.0.0")
	writeTransitionFile(t, root, "first", []byte("one"))
	writeTransitionFile(t, root, "second", []byte("two"))
	// Only the first rename can create the conflict, and only migrations snapshot these paths.
	withMigrationManifestOverride(t, "1.1.0", `{"schema_version":1,"target_version":"1.1.0","min_prior_version":"1.0.0","operations":[
		{"id":"a","kind":"rename_file","rationale":"Move","from":"first","to":"shared"},
		{"id":"b","kind":"rename_file","rationale":"Conflict","from":"second","to":"shared"}
	]}`)

	err := upgradeForTest(root, RealSystem{})
	require.ErrorContains(t, err, "rename migration target already exists: shared")
	snapshot := latestSnapshot(t, root)
	require.Equal(t, upgradeSnapshotStatusAutoRolledBack, snapshot.Status)
	require.Equal(t, "runMigrations", snapshot.FailureStep)
	assertFileContent(t, filepath.Join(root, "first"), "one")
	assertFileContent(t, filepath.Join(root, "second"), "two")
	require.NoFileExists(t, filepath.Join(root, "shared"))
}

func TestRollbackUpgradeSnapshot_RestoresAppliedSnapshot(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "tmp"), 0o700))
	writeTestFile(t, filepath.Join(root, ".agent-layer", "al.version"), "1.1.0\n")
	writeTestFile(t, filepath.Join(root, "docs", "agent-layer", "BACKLOG.md"), "new backlog\n")
	extraPath := filepath.Join(root, ".agent-layer", "extra.txt")
	writeTestFile(t, extraPath, "remove me")
	working := filepath.Join(root, projectpaths.Working)
	require.NoError(t, os.Mkdir(working, 0o700))
	notes := filepath.Join(working, "notes.md")
	writeTestFile(t, notes, "keep me")
	legacyNotes := filepath.Join(root, projectpaths.LegacyTmp, "notes.md")
	writeTestFile(t, legacyNotes, "keep legacy work")

	snapshot := newTestSnapshot("manual-restore-1",
		fileEntry(".agent-layer/al.version", "1.0.0\n", 0o644),
		absentEntry(".agent-layer/extra.txt"),
		absentEntry(projectpaths.LegacyTmp+"/notes.md"),
		absentEntry(projectpaths.Working),
		dirEntry("docs/agent-layer", 0o755),
		fileEntry("docs/agent-layer/BACKLOG.md", "old backlog\n", 0o644),
	)
	inst := &installer{root: root, sys: RealSystem{}}
	require.NoError(t, inst.writeUpgradeSnapshot(snapshot, false))

	// Simulate storage created by an older release.
	dir := inst.upgradeSnapshotDirPath()
	require.NoError(t, os.Chmod(dir, 0o755))                                             // #nosec G302 -- legacy snapshot directory fixture.
	require.NoError(t, os.Chmod(filepath.Join(dir, snapshot.SnapshotID+".json"), 0o644)) // #nosec G302 -- legacy snapshot fixture.
	require.NoError(t, rollbackForTest(root, "manual-restore-1", RealSystem{}))

	assertFileContent(t, filepath.Join(root, ".agent-layer", "al.version"), "1.0.0\n")
	assertFileContent(t, filepath.Join(root, "docs", "agent-layer", "BACKLOG.md"), "old backlog\n")
	requireAbsent(t, extraPath)
	assertFileContent(t, notes, "keep me")
	assertFileContent(t, legacyNotes, "keep legacy work")

	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, latestSnapshot(t, root).Status)
}

func TestRollbackUpgradeSnapshot_RestoresCreatedSnapshot(t *testing.T) {
	root := t.TempDir()
	// Simulate a partially-applied upgrade (Ctrl-C after snapshot creation
	// but before the transaction marked the snapshot as applied).
	writeTestFile(t, filepath.Join(root, ".agent-layer", "al.version"), "0.9.0\n")

	snapshot := newTestSnapshot("interrupted-upgrade-1", fileEntry(".agent-layer/al.version", "1.0.0\n", 0o644))
	snapshot.Status = upgradeSnapshotStatusCreated
	writeTestSnapshot(t, root, snapshot)

	require.NoError(t, rollbackForTest(root, "interrupted-upgrade-1", RealSystem{}))

	assertFileContent(t, filepath.Join(root, ".agent-layer", "al.version"), "1.0.0\n")

	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, latestSnapshot(t, root).Status)
}

func TestRollbackUpgradeSnapshot_RestoresManagedBaseline(t *testing.T) {
	for _, tc := range []struct {
		name           string
		removeBaseline bool
	}{
		{name: "existing baseline restored"},
		{name: "absent baseline removed", removeBaseline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := seedRepoForTest(t)
			baselinePath := filepath.Join(root, filepath.FromSlash(baselineStateRelPath))
			before := readTestFile(t, baselinePath)
			if tc.removeBaseline {
				require.NoError(t, os.Remove(baselinePath))
			}

			require.NoError(t, upgradeForTest(root, RealSystem{}))
			upgraded, err := readManagedBaselineState(root, RealSystem{})
			require.NoError(t, err)
			require.Equal(t, "1.1.0", upgraded.BaselineVersion)

			require.NoError(t, rollbackForTest(root, latestSnapshot(t, root).SnapshotID, RealSystem{}))
			if tc.removeBaseline {
				_, err := os.ReadFile(baselinePath) // #nosec G304 -- path is constructed from test-controlled inputs.
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			assertFileContent(t, baselinePath, before)
		})
	}
}

func TestRollbackUpgradeSnapshot_RejectsNonRollbackableStatuses(t *testing.T) {
	root := t.TempDir()
	for _, status := range []upgradeSnapshotStatus{upgradeSnapshotStatusAutoRolledBack, upgradeSnapshotStatusManuallyRolledBack} {
		snapshot := newTestSnapshot("non-rollbackable-" + string(status))
		snapshot.Status = status
		writeTestSnapshot(t, root, snapshot)
		require.ErrorContains(t, rollbackForTest(root, snapshot.SnapshotID, RealSystem{}), "not rollbackable", status)
	}
}

func TestRollbackUpgradeSnapshot_RejectsUnusableSnapshotIDs(t *testing.T) {
	for id, want := range map[string]string{
		" ":                messages.InstallUpgradeRollbackSnapshotIDRequired,
		"missing-id":       "not found",
		"../evil":          "must not contain path separators",
		"../../etc/passwd": "must not contain path separators",
		"sub/dir":          "must not contain path separators",
		"a/../b":           "must not contain path separators",
	} {
		require.ErrorContains(t, rollbackForTest(t.TempDir(), id, RealSystem{}), want, id)
	}
}

func TestSnapshotEntryAbsPath_RejectsInvalidPaths(t *testing.T) {
	for path, want := range map[string]string{"../../outside": "outside repo root", ".": "is invalid"} {
		_, err := snapshotEntryAbsPath(t.TempDir(), path)
		require.ErrorContains(t, err, want, path)
	}
}

func TestRollbackTargetsFromSnapshotEntries_DedupesPaths(t *testing.T) {
	root := t.TempDir()
	entries := []upgradeSnapshotEntry{
		{Path: ".agent-layer/al.version", Kind: upgradeSnapshotEntryKindFile},
		{Path: ".agent-layer/./al.version", Kind: upgradeSnapshotEntryKindFile},
		{Path: "docs/agent-layer/BACKLOG.md", Kind: upgradeSnapshotEntryKindFile},
	}

	targets, err := rollbackTargetsFromSnapshotEntries(root, entries)
	require.NoError(t, err)
	require.Len(t, targets, 2)
}

func TestRollbackUpgradeSnapshot_RestoresNonCanonicalEntryPath(t *testing.T) {
	root := t.TempDir()
	versionPath := filepath.Join(root, ".agent-layer", "al.version")
	writeTestFile(t, versionPath, "new\n")
	snapshot := newTestSnapshot("non-canonical-entry", fileEntry(".agent-layer/./al.version", "old\n", 0o644))
	writeTestSnapshot(t, root, snapshot)

	require.NoError(t, rollbackForTest(root, snapshot.SnapshotID, RealSystem{}))
	assertFileContent(t, versionPath, "old\n")
}

func TestRollbackUpgradeSnapshotState_AlwaysRestoresVersionEntry(t *testing.T) {
	root := t.TempDir()
	versionPath := filepath.Join(root, ".agent-layer", "al.version")
	backlogPath := filepath.Join(root, "docs", "agent-layer", "BACKLOG.md")
	writeTestFile(t, versionPath, "1.1.0\n")
	writeTestFile(t, backlogPath, "new backlog\n")

	snapshot := newTestSnapshot("always-restore-version",
		fileEntry(".agent-layer/al.version", "1.0.0\n", 0o644),
		fileEntry("docs/agent-layer/BACKLOG.md", "old backlog\n", 0o644),
	)

	// Simulate a target list that omits .agent-layer/al.version.
	require.NoError(t, rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, []string{backlogPath}))

	assertFileContent(t, versionPath, "1.0.0\n")
	assertFileContent(t, backlogPath, "old backlog\n")
}

func TestRollbackUpgradeSnapshotState_RemoveErrorReportsRelativePath(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target.txt")
	snapshot := newTestSnapshot("remove-error-fallback")

	faults := newFaultSystem(RealSystem{})
	faults.removeErrs[normalizePath(target)] = errors.New("remove boom")

	err := rollbackUpgradeSnapshotState(root, faults, snapshot, []string{target})
	require.ErrorContains(t, err, "reset path target.txt")
}

func TestRollbackUpgradeSnapshotState_RejectsOutsideTargetBeforeMutation(t *testing.T) {
	root := t.TempDir()
	outsideTarget := filepath.Join(t.TempDir(), "outside.txt")
	writeTestFile(t, outsideTarget, "preserve\n")
	snapshot := newTestSnapshot("outside-target")

	err := rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, []string{outsideTarget})
	require.ErrorContains(t, err, "outside repo root")
	assertFileContent(t, outsideTarget, "preserve\n")
}

func TestRollbackUpgradeSnapshotState_RejectsTargetThroughExternalSymlinkAncestor(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	outsidePath := filepath.Join(outside, "preserve.txt")
	writeTestFile(t, outsidePath, "preserve\n")
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))
	snapshot := newTestSnapshot("external-symlink-ancestor", absentEntry("link/preserve.txt"))

	err := rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, []string{filepath.Join(root, "link", "preserve.txt")})
	require.ErrorContains(t, err, "ancestor that resolves outside repo root")
	assertFileContent(t, outsidePath, "preserve\n")
}

func TestRollbackUpgradeSnapshotState_AllowsTargetThroughInternalSymlinkAncestor(t *testing.T) {
	root := t.TempDir()
	actualDir := filepath.Join(root, "actual")
	require.NoError(t, os.MkdirAll(actualDir, 0o700))
	require.NoError(t, os.Symlink("actual", filepath.Join(root, "link")))
	actualPath := filepath.Join(actualDir, "state.txt")
	writeTestFile(t, actualPath, "current\n")
	snapshot := newTestSnapshot("internal-symlink-ancestor", fileEntry("link/state.txt", "captured\n", 0o600))

	require.NoError(t, rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, []string{filepath.Join(root, "link", "state.txt")}))
	assertFileContent(t, actualPath, "captured\n")
}

func TestRollbackUpgradeSnapshotState_RestoresEntriesUnderSymlinkedDirectory(t *testing.T) {
	root := t.TempDir()
	sharedDir := filepath.Join(root, "shared-skills")
	originalSkill := filepath.Join(sharedDir, "debug-issue", "SKILL.md")
	writeTestFile(t, originalSkill, "user skill\n")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
	skillsLink := filepath.Join(root, ".agent-layer", "skills")
	require.NoError(t, os.Symlink("../shared-skills", skillsLink))
	targets := []string{
		skillsLink,
		filepath.Join(skillsLink, "debug-issue"),
		filepath.Join(skillsLink, "debug-and-fix-issue"),
	}
	snapshot := newTestSnapshot("symlinked-skills-dir", slices.Collect(maps.Values(captureForTest(t, root, targets...)))...)

	// Simulate a migration that renamed the skill through the symlink.
	renamedSkill := filepath.Join(sharedDir, "debug-and-fix-issue", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(renamedSkill), 0o700))
	require.NoError(t, os.Rename(originalSkill, renamedSkill))
	require.NoError(t, os.Remove(filepath.Dir(originalSkill)))

	// The second run proves a retry converges on the same captured state.
	for attempt := 1; attempt <= 2; attempt++ {
		require.NoError(t, rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, targets), attempt)
		linkTarget, err := os.Readlink(skillsLink)
		require.NoError(t, err, attempt)
		require.Equal(t, "../shared-skills", linkTarget, attempt)
		assertFileContent(t, originalSkill, "user skill\n")
		requireAbsent(t, filepath.Dir(renamedSkill))
	}
}

func TestRollbackUpgradeSnapshotState_RestoresNestedSymlinkWithCapturedLinkTargetDirectory(t *testing.T) {
	for _, targetRel := range []string{"actual-skills", "z-actual-skills", "storage/nested/actual-skills"} {
		t.Run(targetRel, func(t *testing.T) {
			root := t.TempDir()
			actualDir := filepath.Join(root, ".agent-layer", filepath.FromSlash(targetRel))
			originalSkill := filepath.Join(actualDir, "debug-issue", "SKILL.md")
			writeTestFile(t, originalSkill, "user skill\n")
			require.NoError(t, os.Symlink("SKILL.md", filepath.Join(filepath.Dir(originalSkill), "reference")))
			skillsLink := filepath.Join(root, ".agent-layer", "skills")
			require.NoError(t, os.Symlink(filepath.FromSlash(targetRel), skillsLink))
			targets := []string{
				skillsLink,
				filepath.Join(skillsLink, "debug-issue"),
				filepath.Join(skillsLink, "debug-and-fix-issue"),
				// Unknown directories can be captured and reset separately from
				// the managed link, leaving that link temporarily dangling.
				actualDir,
			}
			snapshot := newTestSnapshot("captured-link-target-dir", slices.Collect(maps.Values(captureForTest(t, root, targets...)))...)
			require.NoError(t, os.Rename(filepath.Join(skillsLink, "debug-issue"), filepath.Join(skillsLink, "debug-and-fix-issue")))

			for attempt := 1; attempt <= 2; attempt++ {
				require.NoError(t, rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, targets), attempt)
				for path, want := range map[string]string{
					skillsLink: filepath.FromSlash(targetRel),
					filepath.Join(skillsLink, "debug-issue", "reference"): "SKILL.md",
				} {
					got, err := os.Readlink(path)
					require.NoError(t, err, path)
					require.Equal(t, want, got, path)
				}
				for _, path := range []string{originalSkill, filepath.Join(skillsLink, "debug-issue", "reference")} {
					assertFileContent(t, path, "user skill\n")
				}
				requireAbsent(t, filepath.Join(actualDir, "debug-and-fix-issue"))
			}
		})
	}
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RejectsWritesThroughRestoredExternalSymlink(t *testing.T) {
	// These links dangle until the directory pass creates "x", so a check made
	// before directories exist would accept them.
	const lateTarget = "x/../../outside"
	for _, tt := range []struct {
		name       string
		linkTarget string // empty links directly to the absolute outside directory
		entries    []upgradeSnapshotEntry
	}{
		{"absolute link target", "", []upgradeSnapshotEntry{fileEntry("link/escaped", "escaped\n", 0o600)}},
		{"link resolving only after directory restore", lateTarget, []upgradeSnapshotEntry{dirEntry("x", 0o700), fileEntry("link/escaped", "escaped\n", 0o600)}},
		{"nested symlink", "", []upgradeSnapshotEntry{symlinkEntry("link/escaped", "anywhere")}},
		{"nested symlink resolving only after directory restore", lateTarget, []upgradeSnapshotEntry{dirEntry("x", 0o700), symlinkEntry("link/escaped", "anywhere")}},
		{"dangling ancestor beneath external link", "", []upgradeSnapshotEntry{symlinkEntry("link/dangling/escaped", "anywhere")}},
		{"directory resolving only after prerequisite restore", lateTarget, []upgradeSnapshotEntry{dirEntry("x", 0o700), dirEntry("link/escaped", 0o700)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "repo")
			outside := filepath.Join(base, "outside")
			require.NoError(t, os.Mkdir(root, 0o700))
			require.NoError(t, os.Mkdir(outside, 0o700))
			require.NoError(t, os.Symlink("missing", filepath.Join(outside, "dangling")))
			linkTarget := tt.linkTarget
			if linkTarget == "" {
				linkTarget = outside
			}
			err := restoreUpgradeSnapshotEntriesAtRoot(root, RealSystem{}, append([]upgradeSnapshotEntry{symlinkEntry("link", linkTarget)}, tt.entries...))
			require.ErrorContains(t, err, "ancestor that resolves outside repo root")
			requireAbsent(t, filepath.Join(outside, "escaped"))
		})
	}
}

func TestRollbackUpgradeSnapshotState_PreparesUpgradeCreatedDirectoriesBeforeReset(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "captured")
	createdDir := filepath.Join(target, "created", "nested")
	require.NoError(t, os.MkdirAll(createdDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(createdDir, "extra.txt"), []byte("remove\n"), 0o400))
	require.NoError(t, os.Chmod(filepath.Dir(createdDir), 0o500)) // #nosec G302 -- restrictive current mode exercises reset preparation.
	require.NoError(t, os.Chmod(createdDir, 0o500))               // #nosec G302 -- restrictive current mode exercises reset preparation.
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Dir(createdDir), 0o700) // #nosec G302 -- test restores owner access if rollback fails.
		_ = os.Chmod(createdDir, 0o700)               // #nosec G302 -- test restores owner access if rollback fails.
	})
	snapshot := newTestSnapshot("prepare-current-directories", dirEntry("captured", 0o700))
	sys := &requireWritableDirectoriesBeforeRemoveSystem{
		System: RealSystem{},
		dirs:   []string{filepath.Dir(createdDir), createdDir},
	}

	require.NoError(t, rollbackUpgradeSnapshotState(root, sys, snapshot, []string{target}))
	requireAbsent(t, filepath.Join(createdDir, "extra.txt"))
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RestoresSymlinkEntries(t *testing.T) {
	root := t.TempDir()
	entries := []upgradeSnapshotEntry{symlinkEntry(".agent-layer/al.version", ".agent-layer/target.txt")}
	require.NoError(t, restoreUpgradeSnapshotEntriesAtRoot(root, RealSystem{}, entries))

	// Readlink fails unless the restored path is itself a symlink.
	target, err := os.Readlink(filepath.Join(root, ".agent-layer", "al.version"))
	require.NoError(t, err)
	require.Equal(t, ".agent-layer/target.txt", target)
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RestoresDescendantsBeforeDirectoryModes(t *testing.T) {
	root := t.TempDir()
	parentPath := filepath.Join(root, "captured")
	childPath := filepath.Join(parentPath, "nested")
	t.Cleanup(func() {
		_ = os.Chmod(parentPath, 0o700) // #nosec G302 -- test restores owner traversal/write access for TempDir cleanup.
		_ = os.Chmod(childPath, 0o700)  // #nosec G302 -- test restores owner traversal/write access for TempDir cleanup.
	})

	entries := []upgradeSnapshotEntry{
		// The non-canonical parent path must be sorted by its resolved depth;
		// counting separators in the raw value would apply its final mode first.
		dirEntry("captured/./.", 0o600),
		dirEntry("captured/nested", 0o500),
		fileEntry("captured/nested/original.txt", "original\n", 0o400),
	}

	require.NoError(t, restoreUpgradeSnapshotEntriesAtRoot(root, RealSystem{}, entries))
	requirePerm(t, parentPath, 0o600)

	// The parent intentionally has no execute bit after restore. Reopen it only
	// after verifying its final mode so the descendant content and modes can be
	// inspected and the temporary restore mode cannot hide a missed final chmod.
	require.NoError(t, os.Chmod(parentPath, 0o700)) // #nosec G302 -- test restores owner traversal for descendant assertions.
	requirePerm(t, childPath, 0o500)
	assertFileContent(t, filepath.Join(childPath, "original.txt"), "original\n")
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RejectsSymlinkBeforeTemporaryDirectoryMode(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	t.Cleanup(func() {
		_ = os.Chmod(outside, 0o700) // #nosec G302 -- test restores owner access for TempDir cleanup.
	})
	require.NoError(t, os.Chmod(outside, 0o500)) // #nosec G302 -- restrictive mode proves restore never chmods through the symlink.
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "captured")))

	err := restoreUpgradeSnapshotEntriesAtRoot(root, RealSystem{}, []upgradeSnapshotEntry{dirEntry("captured", 0o700)})
	require.ErrorContains(t, err, "not a real directory")
	requirePerm(t, outside, 0o500)
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RevalidatesDirectoryBeforeFinalMode(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	t.Cleanup(func() {
		_ = os.Chmod(outside, 0o700) // #nosec G302 -- test restores owner access for TempDir cleanup.
	})
	require.NoError(t, os.Chmod(outside, 0o500)) // #nosec G302 -- restrictive mode proves final restore never chmods through the symlink.
	capturedPath := filepath.Join(root, "captured")
	sys := &swapDirectoryForSymlinkAfterChmodSystem{
		System: RealSystem{},
		path:   capturedPath,
		target: outside,
	}
	err := restoreUpgradeSnapshotEntriesAtRoot(root, sys, []upgradeSnapshotEntry{dirEntry("captured", 0o700)})
	require.ErrorContains(t, err, "not a real directory")
	requirePerm(t, outside, 0o500)
}

func TestRollbackUpgradeSnapshot_MalformedSnapshotFailsLoudly(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, testSnapshotPath(root, "bad"), "{")
	require.ErrorContains(t, rollbackForTest(root, "bad", RealSystem{}), "decode upgrade snapshot")
}

func TestRollbackUpgradeSnapshot_FailureMarksSnapshotRollbackFailed(t *testing.T) {
	root := t.TempDir()
	versionPath := filepath.Join(root, ".agent-layer", "al.version")
	writeTestFile(t, versionPath, "1.1.0\n")
	writeTestSnapshot(t, root, newTestSnapshot("manual-rollback-fails", fileEntry(".agent-layer/al.version", "1.0.0\n", 0o644)))

	faults := &writeFailOnceSystem{System: RealSystem{}, failPath: versionPath, err: errors.New("restore write failed")}
	require.ErrorContains(t, rollbackForTest(root, "manual-rollback-fails", faults), "rollback snapshot manual-rollback-fails failed")

	updated := readTestSnapshot(t, testSnapshotPath(root, "manual-rollback-fails"))
	require.Equal(t, upgradeSnapshotStatusRollbackFailed, updated.Status)
	require.Equal(t, manualRollbackFailureStep, updated.FailureStep)
	require.Contains(t, updated.FailureError, "restore write failed")
}

func TestRollbackUpgradeSnapshot_RetriesPartialRestoreFailure(t *testing.T) {
	root := t.TempDir()
	docsDir := filepath.Join(root, "docs", "agent-layer")
	firstPath := filepath.Join(docsDir, "A.md")
	secondPath := filepath.Join(docsDir, "B.md")
	writeTestFile(t, firstPath, "new first\n")
	writeTestFile(t, secondPath, "new second\n")

	snapshot := newTestSnapshot("retry-partial-restore",
		fileEntry("docs/agent-layer/A.md", "old first\n", 0o644),
		fileEntry("docs/agent-layer/B.md", "old second\n", 0o644),
	)
	writeTestSnapshot(t, root, snapshot)

	faults := &writeFailOnceSystem{System: RealSystem{}, failPath: secondPath, err: errors.New("restore second file failed")}
	require.Error(t, rollbackForTest(root, snapshot.SnapshotID, faults))
	assertFileContent(t, firstPath, "old first\n")
	requireAbsent(t, secondPath)

	snapshotPath := testSnapshotPath(root, snapshot.SnapshotID)
	failedSnapshot := readTestSnapshot(t, snapshotPath)
	require.Equal(t, upgradeSnapshotStatusRollbackFailed, failedSnapshot.Status)
	writeTestFile(t, firstPath, "corrupted after failure\n")

	// A retry already has targets, but must still secure storage before resetting them.
	denied := newFaultSystem(RealSystem{})
	denied.privateErr = os.ErrPermission
	before := testutil.SnapshotEvidence(t, root)
	require.ErrorIs(t, rollbackForTest(root, snapshot.SnapshotID, denied), os.ErrPermission)
	require.Equal(t, before, testutil.SnapshotEvidence(t, root))

	retryFaults := &writeFailOnceSystem{System: RealSystem{}, failPath: secondPath, err: errors.New("retry restore failed")}
	require.Error(t, rollbackForTest(root, snapshot.SnapshotID, retryFaults))
	retriedFailure := readTestSnapshot(t, snapshotPath)
	require.Equal(t, failedSnapshot.FailureStep, retriedFailure.FailureStep)
	require.Contains(t, retriedFailure.FailureError, failedSnapshot.FailureError)
	require.Contains(t, retriedFailure.FailureError, "retry restore failed")
	assertFileContent(t, firstPath, "old first\n")

	require.NoError(t, rollbackForTest(root, snapshot.SnapshotID, RealSystem{}))
	assertFileContent(t, firstPath, "old first\n")
	assertFileContent(t, secondPath, "old second\n")

	restoredSnapshot := readTestSnapshot(t, snapshotPath)
	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, restoredSnapshot.Status)
	require.Equal(t, retriedFailure.FailureStep, restoredSnapshot.FailureStep)
	require.Equal(t, retriedFailure.FailureError, restoredSnapshot.FailureError)
}

func TestRollbackUpgradeSnapshot_RetriesDirectoryModeFailure(t *testing.T) {
	root := t.TempDir()
	dirPath := filepath.Join(root, "captured")
	childPath := filepath.Join(dirPath, "nested")
	filePath := filepath.Join(childPath, "original.txt")
	writeTestFile(t, filePath, "current\n")

	snapshot := newTestSnapshot("retry-directory-mode",
		dirEntry("captured", 0o500),
		dirEntry("captured/nested", 0o500),
		fileEntry("captured/nested/original.txt", "original\n", 0o400),
	)
	writeTestSnapshot(t, root, snapshot)

	modeFailure := errors.New("apply captured directory mode failed")
	faults := &chmodFailOnceSystem{System: RealSystem{}, failPath: dirPath, failMode: 0o500, err: modeFailure}
	require.ErrorContains(t, rollbackForTest(root, snapshot.SnapshotID, faults), modeFailure.Error())

	snapshotPath := testSnapshotPath(root, snapshot.SnapshotID)
	failedSnapshot := readTestSnapshot(t, snapshotPath)
	require.Equal(t, upgradeSnapshotStatusRollbackFailed, failedSnapshot.Status)
	require.Equal(t, manualRollbackFailureStep, failedSnapshot.FailureStep)
	require.Contains(t, failedSnapshot.FailureError, modeFailure.Error())

	require.NoError(t, rollbackForTest(root, snapshot.SnapshotID, RealSystem{}))
	restoredSnapshot := readTestSnapshot(t, snapshotPath)
	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, restoredSnapshot.Status)
	require.Equal(t, failedSnapshot.FailureStep, restoredSnapshot.FailureStep)
	require.Equal(t, failedSnapshot.FailureError, restoredSnapshot.FailureError)
	requirePerm(t, dirPath, 0o500)
	requirePerm(t, childPath, 0o500)
	assertFileContent(t, filePath, "original\n")
	require.NoError(t, os.Chmod(dirPath, 0o700))   // #nosec G302 -- test restores owner write access for TempDir cleanup.
	require.NoError(t, os.Chmod(childPath, 0o700)) // #nosec G302 -- test restores owner write access for TempDir cleanup.
}

func TestRollbackUpgradeSnapshot_FailureAndStatusWriteFailure(t *testing.T) {
	root := t.TempDir()
	versionPath := filepath.Join(root, ".agent-layer", "al.version")
	writeTestFile(t, versionPath, "1.1.0\n")

	snapshot := newTestSnapshot("manual-rollback-write-fail", fileEntry(".agent-layer/al.version", "1.0.0\n", 0o644))
	writeTestSnapshot(t, root, snapshot)

	snapshotPath := testSnapshotPath(root, snapshot.SnapshotID)
	faults := newFaultSystem(RealSystem{})
	faults.writeErrs[normalizePath(snapshotPath)] = errors.New("snapshot write failed")

	err := rollbackForTest(root, snapshot.SnapshotID, faults)
	require.ErrorContains(t, err, "persist rollback targets before rollback")
	assertFileContent(t, versionPath, "1.1.0\n")
}

func TestRollbackUpgradeSnapshot_RejectsRollbackFailedSnapshotWithoutPersistedTargets(t *testing.T) {
	root := t.TempDir()
	targetPath := filepath.Join(root, "state.txt")
	writeTestFile(t, targetPath, "current\n")
	snapshot := newTestSnapshot("missing-retry-scope", fileEntry("state.txt", "captured\n", 0o600))
	snapshot.Status = upgradeSnapshotStatusRollbackFailed
	snapshot.FailureStep, snapshot.FailureError = manualRollbackFailureStep, "prior rollback failed"
	writeTestSnapshot(t, root, snapshot)

	err := rollbackForTest(root, snapshot.SnapshotID, RealSystem{})
	require.ErrorContains(t, err, "missing persisted rollback targets")
	assertFileContent(t, targetPath, "current\n")
}

func TestRollbackUpgradeSnapshot_PersistsAutomaticTargetsBeforeMutation(t *testing.T) {
	root := t.TempDir()
	targetPath := filepath.Join(root, "state.txt")
	writeTestFile(t, targetPath, "current\n")
	snapshot := newTestSnapshot("automatic-scope-write-fails", fileEntry("state.txt", "captured\n", 0o600))
	snapshot.Status = upgradeSnapshotStatusRollbackFailed
	snapshot.FailureStep, snapshot.FailureError = "write-state", "upgrade failed"
	snapshotPath := testSnapshotPath(root, snapshot.SnapshotID)
	faults := newFaultSystem(RealSystem{})
	faults.writeErrs[normalizePath(snapshotPath)] = errors.New("persist scope failed")
	inst := &installer{root: root, sys: faults}

	err := inst.rollbackUpgradeSnapshot(&snapshot, []string{targetPath})
	require.ErrorContains(t, err, "persist rollback targets before rollback")
	require.Len(t, snapshot.RollbackTargets, 1)
	require.Equal(t, "state.txt", snapshot.RollbackTargets[0])
	assertFileContent(t, targetPath, "current\n")
}

func TestRollbackUpgradeSnapshot_RestoresSpecialPathEntries(t *testing.T) {
	root := t.TempDir()
	deepDir := filepath.Join(root, "docs", "agent-layer", "Deep Space")
	targetPath := filepath.Join(deepDir, "notes v1.md")
	writeTestFile(t, targetPath, "new notes\n")
	extraPath := filepath.Join(deepDir, "extra.tmp")
	writeTestFile(t, extraPath, "remove")

	snapshot := newTestSnapshot("manual-restore-special",
		fileEntry("docs/agent-layer/Deep Space/notes v1.md", "old notes\n", 0o644),
		absentEntry("docs/agent-layer/Deep Space/extra.tmp"),
	)
	writeTestSnapshot(t, root, snapshot)

	require.NoError(t, rollbackForTest(root, snapshot.SnapshotID, RealSystem{}))

	assertFileContent(t, targetPath, "old notes\n")
	requireAbsent(t, extraPath)

	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, latestSnapshot(t, root).Status)
}

func TestPruneUpgradeSnapshots_KeepsNewest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retain int
		want   []string
	}{
		{"removes oldest", 2, []string{"s-3", "s-4"}},
		{"retain count is a no-op", 5, []string{"s-0", "s-1", "s-2", "s-3", "s-4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &installer{root: t.TempDir(), sys: RealSystem{}}
			writeTestSnapshots(t, inst.root, "s-0", "s-1", "s-2", "s-3", "s-4")
			require.NoError(t, inst.pruneUpgradeSnapshots(tc.retain))
			requireSnapshotIDs(t, inst, tc.want...)
		})
	}
}

func TestPruneUpgradeSnapshots_RetainZero(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	writeTestSnapshots(t, root, "zero-0", "zero-1", "zero-2")

	var warnings bytes.Buffer
	denied := newFaultSystem(RealSystem{})
	private := filepath.Join(inst.upgradeSnapshotDirPath(), "zero-2.json")
	denied.readErrs[private] = os.ErrPermission
	inst.sys, inst.warnWriter = denied, &warnings
	require.NoError(t, inst.pruneUpgradeSnapshots(0))
	require.Contains(t, warnings.String(), private)
	remaining, err := ListUpgradeSnapshots(root, RealSystem{})
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, "zero-2", remaining[0].ID)
}

func TestListUpgradeSnapshotFiles_SortsByIDWhenCreatedAtEqual(t *testing.T) {
	inst := &installer{root: t.TempDir(), sys: RealSystem{}}
	writeTestSnapshot(t, inst.root, newTestSnapshot("zzz"))
	writeTestSnapshot(t, inst.root, newTestSnapshot("aaa"))
	requireSnapshotIDs(t, inst, "aaa", "zzz")
}

func TestCreateUpgradeSnapshot_SuccessAndCaptureError(t *testing.T) {
	root := seedRepoForTest(t)

	var warn bytes.Buffer
	inst := &installer{root: root, sys: RealSystem{}, warnWriter: &warn}
	snapshot, err := inst.createUpgradeSnapshot()
	require.NoError(t, err)
	require.Equal(t, upgradeSnapshotStatusCreated, snapshot.Status)
	require.Contains(t, warn.String(), "Created upgrade snapshot:")

	faults := newFaultSystem(RealSystem{})
	versionPath := filepath.Join(root, ".agent-layer", "al.version")
	faults.lstatErrs[normalizePath(versionPath)] = errors.New("lstat failed")
	inst = &installer{root: root, sys: faults}
	_, err = inst.createUpgradeSnapshot()
	require.Error(t, err)
}

func TestPruneUpgradeSnapshots_SkipsUnusableSnapshots(t *testing.T) {
	for name, content := range map[string]string{
		"malformed": "{",
		"invalid":   `{"schema_version": 1, "snapshot_id": "invalid", "created_at_utc": "2026-01-01T00:00:00Z", "status": "bad-status", "entries": []}`,
	} {
		t.Run(name, func(t *testing.T) {
			inst := &installer{root: t.TempDir(), sys: RealSystem{}}
			writeTestFile(t, testSnapshotPath(inst.root, name), content)
			require.NoError(t, inst.pruneUpgradeSnapshots(1))
		})
	}
}

func TestCaptureUpgradeSnapshotTarget_AbsentThenFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".agent-layer", "al.version")
	entries := captureForTest(t, root, path)
	require.Contains(t, entries, ".agent-layer/al.version")
	require.Equal(t, upgradeSnapshotEntryKindAbsent, entries[".agent-layer/al.version"].Kind)

	// Recapturing into the same map must replace the earlier entry.
	writeTestFile(t, path, "1.0.0\n")
	require.NoError(t, (&installer{root: root, sys: RealSystem{}}).captureUpgradeSnapshotTarget(path, entries))
	require.Equal(t, upgradeSnapshotEntryKindFile, entries[".agent-layer/al.version"].Kind)
}

func TestCaptureUpgradeSnapshot_CapturesSymlinksWithoutFollowing(t *testing.T) {
	target := func(t *testing.T, root, link string) map[string]upgradeSnapshotEntry {
		t.Helper()
		return captureForTest(t, root, link)
	}
	directory := func(t *testing.T, root, link string) map[string]upgradeSnapshotEntry {
		t.Helper()
		entries := make(map[string]upgradeSnapshotEntry)
		require.NoError(t, (&installer{root: root, sys: RealSystem{}}).captureUpgradeSnapshotDirectory(filepath.Dir(link), entries))
		return entries
	}
	for _, tc := range []struct {
		name, link, target string
		content            string // empty makes the target a directory
		external           bool
		capture            func(t *testing.T, root, link string) map[string]upgradeSnapshotEntry
	}{
		{name: "target", link: ".agent-layer/al.version", target: ".agent-layer/target.txt", content: "payload", capture: target},
		{name: "directory entry", link: ".agent-layer/state/links/icon.link", target: ".agent-layer/target.bin", content: "\x89PNG\r\n\x1a\n\x00\x01\x02", capture: directory},
		{name: "external target", link: ".agent-layer/state/links/outside.link", target: "outside.txt", content: "outside", external: true, capture: directory},
		{name: "directory target", link: ".agent-layer/state/links/dir-link", target: ".agent-layer/target-dir", capture: directory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			targetPath := filepath.Join(root, tc.target)
			if tc.external {
				targetPath = filepath.Join(t.TempDir(), tc.target)
			}
			if tc.content == "" {
				require.NoError(t, os.MkdirAll(targetPath, 0o700))
			} else {
				writeTestFile(t, targetPath, tc.content)
			}
			link := filepath.Join(root, tc.link)
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o700))
			require.NoError(t, os.Symlink(targetPath, link))

			// The whole entry must match, so no target content or mode is captured.
			require.Equal(t, symlinkEntry(tc.link, targetPath), tc.capture(t, root, link)[tc.link])
		})
	}
}

func TestRepoRelativePath_OutsideRoot(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	_, err := inst.repoRelativePath(filepath.Join(root, "..", "outside.txt"))
	require.ErrorContains(t, err, "outside repo root")
}

func TestPermFromSnapshot_FallbackAndMask(t *testing.T) {
	require.Equal(t, fs.FileMode(0o640), permFromSnapshot(nil, 0o640))
	perm := uint32(0o120777)
	require.Equal(t, fs.FileMode(0o777), permFromSnapshot(&perm, 0o600))
}

func TestValidateUpgradeSnapshot_RejectsInvalidSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*upgradeSnapshot)
		want   string
	}{
		{"schema version", func(s *upgradeSnapshot) { s.SchemaVersion = 99 }, "unsupported schema_version"},
		{"missing snapshot id", func(s *upgradeSnapshot) { s.SnapshotID = " " }, "snapshot_id is required"},
		{"invalid created_at_utc", func(s *upgradeSnapshot) { s.CreatedAtUTC = "not-a-time" }, "invalid created_at_utc"},
		{"missing created_at_utc", func(s *upgradeSnapshot) { s.CreatedAtUTC = " " }, "created_at_utc is required"},
		{"invalid status", func(s *upgradeSnapshot) { s.Status = "bogus" }, "invalid status"},
		{"duplicate entries", func(s *upgradeSnapshot) { s.Entries = append(s.Entries, s.Entries[0]) }, "duplicate snapshot entry path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := newTestSnapshot("snapshot-1", fileEntry(".agent-layer/al.version", "1.0.0\n", 0o644))
			require.NoError(t, validateUpgradeSnapshot(snapshot))
			tc.mutate(&snapshot)
			require.ErrorContains(t, validateUpgradeSnapshot(snapshot), tc.want)
		})
	}
}

func TestValidateUpgradeSnapshotEntry(t *testing.T) {
	const (
		version = ".agent-layer/al.version"
		extra   = "docs/agent-layer/extra.md"
		target  = ".agent-layer/target.txt"
		content = "eA==" // base64 "x"
	)
	perm := uint32(0o644)
	for _, tc := range []struct {
		name  string
		entry upgradeSnapshotEntry
		want  string // empty means valid
	}{
		{"empty file", fileEntry(".agent-layer/tmp/empty.txt", "", perm), ""},
		{"symlink", symlinkEntry(version, target), ""},
		{"missing path", upgradeSnapshotEntry{Kind: upgradeSnapshotEntryKindFile, ContentBase64: content}, "snapshot entry path is required"},
		{"file invalid base64", upgradeSnapshotEntry{Path: version, Kind: upgradeSnapshotEntryKindFile, Perm: &perm, ContentBase64: "!!!"}, "invalid content_base64"},
		{"dir has content", upgradeSnapshotEntry{Path: "docs/agent-layer", Kind: upgradeSnapshotEntryKindDir, ContentBase64: content}, "must not set content_base64"},
		{"absent has perm", upgradeSnapshotEntry{Path: extra, Kind: upgradeSnapshotEntryKindAbsent, Perm: &perm}, "must not set perm"},
		{"absent has content", upgradeSnapshotEntry{Path: extra, Kind: upgradeSnapshotEntryKindAbsent, ContentBase64: content}, "must not set content_base64"},
		{"file has link target", upgradeSnapshotEntry{Path: version, Kind: upgradeSnapshotEntryKindFile, ContentBase64: content, LinkTarget: target}, "must not set link_target"},
		{"symlink missing target", symlinkEntry(version, ""), "requires link_target"},
		{"symlink has content", upgradeSnapshotEntry{Path: version, Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: target, ContentBase64: content}, "must not set content_base64"},
		{"symlink has perm", upgradeSnapshotEntry{Path: version, Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: target, Perm: &perm}, "must not set perm"},
		{"invalid kind", upgradeSnapshotEntry{Path: version, Kind: "bogus"}, "invalid snapshot entry kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateUpgradeSnapshotEntry(tc.entry)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func latestSnapshot(t *testing.T, root string) upgradeSnapshot {
	t.Helper()
	inst := &installer{root: root, sys: RealSystem{}}
	files, err := inst.listUpgradeSnapshotFiles()
	require.NoError(t, err)
	require.NotEmpty(t, files)
	path := files[len(files)-1].path
	for name, perm := range map[string]os.FileMode{filepath.Dir(path): 0o700, path: 0o600} {
		info, err := os.Lstat(name)
		require.NoError(t, err)
		require.Equal(t, perm, info.Mode().Perm(), name)
	}
	snapshot, err := readUpgradeSnapshot(path, inst.sys)
	require.NoError(t, err)
	return snapshot
}

func findSnapshotEntry(snapshot upgradeSnapshot, path string) (upgradeSnapshotEntry, bool) {
	for _, entry := range snapshot.Entries {
		if entry.Path == path {
			return entry, true
		}
	}
	return upgradeSnapshotEntry{}, false
}

// writeFailOnceSystem injects a one-shot write failure for a path.
// Unlike faultSystem.writeErrs, it fails only the first matching write so tests
// can validate rollback paths where a follow-up write must succeed.
type writeFailOnceSystem struct {
	System
	failPath string
	err      error
	fired    bool
}

type chmodFailOnceSystem struct {
	System
	failPath string
	failMode os.FileMode
	err      error
	fired    bool
}

type swapDirectoryForSymlinkAfterChmodSystem struct {
	System
	path    string
	target  string
	swapped bool
}

type requireWritableDirectoriesBeforeRemoveSystem struct {
	System
	dirs []string
}

func (s *chmodFailOnceSystem) Chmod(name string, mode os.FileMode) error {
	if !s.fired && normalizePath(name) == normalizePath(s.failPath) && mode.Perm() == s.failMode.Perm() {
		s.fired = true
		return s.err
	}
	return s.System.Chmod(name, mode)
}

func (s *swapDirectoryForSymlinkAfterChmodSystem) Chmod(name string, mode os.FileMode) error {
	if err := s.System.Chmod(name, mode); err != nil {
		return err
	}
	if s.swapped || normalizePath(name) != normalizePath(s.path) {
		return nil
	}
	if err := s.RemoveAll(name); err != nil {
		return err
	}
	if err := s.Symlink(s.target, name); err != nil {
		return err
	}
	s.swapped = true
	return nil
}

func (s *requireWritableDirectoriesBeforeRemoveSystem) RemoveAll(path string) error {
	for _, dir := range s.dirs {
		info, err := s.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o700 != 0o700 {
			return fmt.Errorf("directory %s was not prepared before reset", dir)
		}
	}
	return s.System.RemoveAll(path)
}

func (s *writeFailOnceSystem) WriteFileAtomic(filename string, data []byte, perm os.FileMode) error {
	if !s.fired && normalizePath(filename) == normalizePath(s.failPath) {
		s.fired = true
		return s.err
	}
	return s.System.WriteFileAtomic(filename, data, perm)
}

func TestListUpgradeSnapshots(t *testing.T) {
	root := t.TempDir()

	// No snapshots yet.
	snapshots, err := ListUpgradeSnapshots(root, RealSystem{})
	require.NoError(t, err)
	require.Empty(t, snapshots)

	writeTestSnapshots(t, root, "snapshot-0", "snapshot-1", "snapshot-2")
	snapshots, err = ListUpgradeSnapshots(root, RealSystem{})
	require.NoError(t, err)
	require.Len(t, snapshots, 3)

	// Order should be newest first.
	require.Equal(t, "snapshot-2", snapshots[0].ID)
	require.Equal(t, "snapshot-1", snapshots[1].ID)
	require.Equal(t, "snapshot-0", snapshots[2].ID)

	// Unreadable snapshot should be skipped.
	writeTestFile(t, testSnapshotPath(root, "unreadable"), "{")
	snapshots, err = ListUpgradeSnapshots(root, RealSystem{})
	require.NoError(t, err)
	require.Len(t, snapshots, 3)
}

func TestWriteUpgradeSnapshot_SizeWarning(t *testing.T) {
	var warn bytes.Buffer
	inst := &installer{root: t.TempDir(), sys: RealSystem{}, warnWriter: &warn}
	originalThreshold := upgradeSnapshotSizeWarningBytes
	upgradeSnapshotSizeWarningBytes = 1024
	t.Cleanup(func() { upgradeSnapshotSizeWarningBytes = originalThreshold })

	snapshot := newTestSnapshot("large-snapshot", fileEntry("large-file.bin", strings.Repeat("\x00", 2048), 0o644))
	require.NoError(t, inst.writeUpgradeSnapshot(snapshot, false))
	require.Contains(t, warn.String(), "is large")
}

func TestUpgradeSnapshotTargetPaths_ExcludesAgentLayerTmp(t *testing.T) {
	// `.agent-layer/tmp/` accumulates ephemeral agent run artifacts that may
	// total hundreds of MB. Snapshot capture must skip them so snapshots stay
	// small and `al upgrade rollback` does not attempt to restore stale
	// in-progress agent work.
	root := t.TempDir()
	tmpDir := filepath.Join(root, ".agent-layer", "tmp")
	tmpFile := filepath.Join(tmpDir, "report.md")
	writeTestFile(t, tmpFile, "hi")
	otherUnknown := filepath.Join(root, ".agent-layer", "stray.txt")
	writeTestFile(t, otherUnknown, "x")

	inst := &installer{root: root, sys: RealSystem{}, unknowns: []string{tmpDir, tmpFile, otherUnknown}}
	paths := inst.upgradeSnapshotTargetPaths(nil)
	require.NotContains(t, paths, tmpDir)
	require.NotContains(t, paths, tmpFile)
	require.Contains(t, paths, otherUnknown)
}

func TestUpgradeScansSkipLocalStorage(t *testing.T) {
	root := t.TempDir()
	protected := []string{projectpaths.Working, projectpaths.Cache, projectpaths.Worktrees, projectpaths.Runs}
	for _, directory := range append(append([]string(nil), protected...), ".agent-layer/tmp/runs") {
		writeTestFile(t, filepath.Join(root, directory, "payload"), "payload")
	}
	writeTestFile(t, filepath.Join(root, ".agent-layer", "templates", "keep.txt"), "keep")

	inst := &installer{root: root, sys: RealSystem{}}
	unknowns, err := inst.scanCurrentUnknowns()
	require.NoError(t, err)
	for _, path := range unknowns {
		require.False(t, isLocalStoragePath(inst.relativePath(path)), "upgrade would offer to delete local storage %q", path)
	}
	effects, err := inst.planMigrationPathEffects(nil)
	require.NoError(t, err)
	for path := range effects.tree {
		require.False(t, snapshotExcludesPath(path), "upgrade plan scanned local storage %q", path)
	}
	entries := make(map[string]upgradeSnapshotEntry)
	require.NoError(t, inst.captureUpgradeSnapshotDirectory(filepath.Join(root, ".agent-layer"), entries))
	for path := range entries {
		require.False(t, snapshotExcludesPath(path), "snapshot contains local storage %q", path)
	}
	require.Contains(t, entries, ".agent-layer/templates/keep.txt")
}

func TestHandleUnknownsTargetPaths_ExcludesAgentLayerTmp(t *testing.T) {
	// Rollback safety invariant: tmp paths are excluded from snapshots, so
	// they must also be excluded from rollback targets. Otherwise an
	// automatic rollback (e.g., a failure during handleUnknowns) would
	// `RemoveAll` tmp paths during the reset phase with no snapshot entry to
	// restore, silently wiping tmp content the user never confirmed.
	root := t.TempDir()
	tmpFile := filepath.Join(root, ".agent-layer", "tmp", "report.md")
	otherUnknown := filepath.Join(root, ".agent-layer", "stray.txt")
	inst := &installer{root: root, unknowns: []string{tmpFile, otherUnknown}}
	targets := inst.handleUnknownsTargetPaths()
	require.NotContains(t, targets, tmpFile)
	require.Contains(t, targets, otherUnknown)
}

func TestSnapshotExclusionBoundaries(t *testing.T) {
	root := filepath.Join(string(os.PathSeparator), "repo")
	inst := &installer{root: root}
	tmp := filepath.Join(root, ".agent-layer", "tmp")
	tests := []struct {
		path string
		want bool
	}{
		{tmp, true},
		{filepath.Join(tmp, "file.md"), true},
		{filepath.Join(tmp, "runs", "deep", "report.md"), true},
		{filepath.Join(root, ".agent-layer", "tmp-other"), false},
		{filepath.Join(root, projectpaths.Working, "report.md"), true},
		{filepath.Join(root, projectpaths.Working+"-other", "report.md"), false},
		{filepath.Join(root, projectpaths.Runs, "run.json"), true},
		{filepath.Join(root, projectpaths.Runs+"-other", "run.json"), false},
		{filepath.Join(root, ".agent-layer", "templates"), false},
		{filepath.Join(root, "tmp"), false},
		{root, false},
	}
	for _, tc := range tests {
		if got := inst.isSnapshotExcluded(tc.path); got != tc.want {
			t.Errorf("isSnapshotExcluded(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

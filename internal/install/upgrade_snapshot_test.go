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

// newSnapshotForTest builds a valid snapshot with a fixed creation time.
func newSnapshotForTest(id string, status upgradeSnapshotStatus, entries ...upgradeSnapshotEntry) upgradeSnapshot {
	return upgradeSnapshot{
		SchemaVersion: upgradeSnapshotSchemaVersion,
		SnapshotID:    id,
		CreatedAtUTC:  "2026-01-02T03:04:05Z",
		Status:        status,
		Entries:       entries,
	}
}

func fileEntryForTest(path, content string, perm uint32) upgradeSnapshotEntry {
	return upgradeSnapshotEntry{
		Path: path, Kind: upgradeSnapshotEntryKindFile, Perm: &perm,
		ContentBase64: base64.StdEncoding.EncodeToString([]byte(content)),
	}
}

func dirEntryForTest(path string, perm uint32) upgradeSnapshotEntry {
	return upgradeSnapshotEntry{Path: path, Kind: upgradeSnapshotEntryKindDir, Perm: &perm}
}

// writeSnapshotForTest persists snapshot under root and returns its path.
func writeSnapshotForTest(t *testing.T, root string, snapshot upgradeSnapshot) string {
	t.Helper()
	inst := &installer{root: root, sys: RealSystem{}}
	require.NoError(t, inst.writeUpgradeSnapshot(snapshot, false))
	return filepath.Join(inst.upgradeSnapshotDirPath(), snapshot.SnapshotID+".json")
}

// writeSnapshotSeriesForTest persists count snapshots named prefix-N, one minute apart.
func writeSnapshotSeriesForTest(t *testing.T, root, prefix string, count int) {
	t.Helper()
	for idx := range count {
		snapshot := newSnapshotForTest(fmt.Sprintf("%s-%d", prefix, idx), upgradeSnapshotStatusApplied)
		snapshot.CreatedAtUTC = time.Date(2026, time.January, 1, 0, idx, 0, 0, time.UTC).Format(time.RFC3339)
		writeSnapshotForTest(t, root, snapshot)
	}
}

// captureSnapshotForTest captures targets into an unpersisted applied snapshot.
func captureSnapshotForTest(t *testing.T, root, id string, targets []string) upgradeSnapshot {
	t.Helper()
	inst := &installer{root: root, sys: RealSystem{}}
	entries := make(map[string]upgradeSnapshotEntry)
	for _, target := range targets {
		require.NoError(t, inst.captureUpgradeSnapshotTarget(target, entries), target)
	}
	return newSnapshotForTest(id, upgradeSnapshotStatusApplied, slices.Collect(maps.Values(entries))...)
}

func readSnapshotForTest(t *testing.T, path string) upgradeSnapshot {
	t.Helper()
	snapshot, err := readUpgradeSnapshot(path, RealSystem{})
	require.NoError(t, err)
	return snapshot
}

func rollbackSnapshotForTest(root, id string, sys System) error {
	return RollbackUpgradeSnapshot(root, id, RollbackUpgradeSnapshotOptions{System: sys})
}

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

func requireSnapshotFileIDs(t *testing.T, inst *installer, want ...string) {
	t.Helper()
	files, err := inst.listUpgradeSnapshotFiles()
	require.NoError(t, err)
	ids := make([]string, 0, len(files))
	for _, file := range files {
		ids = append(ids, file.metadata.ID)
	}
	require.Equal(t, want, ids)
}

func TestRunWithOverwrite_WritesAppliedUpgradeSnapshot(t *testing.T) {
	root := seedRepoForTest(t)
	require.NoError(t, upgradeForTest(root, RealSystem{}))

	snapshot := latestSnapshot(t, root)
	require.Equal(t, upgradeSnapshotStatusApplied, snapshot.Status)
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
	require.NoError(t, os.WriteFile(unknownA, []byte("a"), 0o600))
	require.NoError(t, os.WriteFile(unknownB, []byte("b"), 0o600))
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
	writeTransitionFile(t, root, mustRel(t, root, unrelatedPath), []byte(unrelatedContent))
	require.NoError(t, rollbackSnapshotForTest(root, snapshot.SnapshotID, RealSystem{}))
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
	notes := projectpaths.Working + "/notes.md"
	legacyNotes := projectpaths.LegacyTmp + "/notes.md"
	for rel, content := range map[string]string{
		".agent-layer/al.version":     "1.1.0\n",
		".agent-layer/extra.txt":      "remove me",
		"docs/agent-layer/BACKLOG.md": "new backlog\n",
		notes:                         "keep me",
		legacyNotes:                   "keep legacy work",
	} {
		writeTransitionFile(t, root, rel, []byte(content))
	}
	path := writeSnapshotForTest(t, root, newSnapshotForTest("manual-restore-1", upgradeSnapshotStatusApplied,
		fileEntryForTest(".agent-layer/al.version", "1.0.0\n", 0o644),
		upgradeSnapshotEntry{Path: ".agent-layer/extra.txt", Kind: upgradeSnapshotEntryKindAbsent},
		upgradeSnapshotEntry{Path: legacyNotes, Kind: upgradeSnapshotEntryKindAbsent},
		upgradeSnapshotEntry{Path: projectpaths.Working, Kind: upgradeSnapshotEntryKindAbsent},
		dirEntryForTest("docs/agent-layer", 0o755),
		fileEntryForTest("docs/agent-layer/BACKLOG.md", "old backlog\n", 0o644),
	))

	// Simulate storage created by an older release.
	require.NoError(t, os.Chmod(filepath.Dir(path), 0o755)) // #nosec G302 -- legacy snapshot directory fixture.
	require.NoError(t, os.Chmod(path, 0o644))               // #nosec G302 -- legacy snapshot fixture.
	require.NoError(t, rollbackSnapshotForTest(root, "manual-restore-1", RealSystem{}))

	assertFileContent(t, filepath.Join(root, ".agent-layer", "al.version"), "1.0.0\n")
	assertFileContent(t, filepath.Join(root, "docs", "agent-layer", "BACKLOG.md"), "old backlog\n")
	_, err := os.Stat(filepath.Join(root, ".agent-layer", "extra.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)
	assertFileContent(t, filepath.Join(root, filepath.FromSlash(notes)), "keep me")
	assertFileContent(t, filepath.Join(root, filepath.FromSlash(legacyNotes)), "keep legacy work")
	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, latestSnapshot(t, root).Status)
}

func TestRollbackUpgradeSnapshot_RestoresCreatedSnapshot(t *testing.T) {
	root := t.TempDir()
	// Simulate a partially-applied upgrade (Ctrl-C after snapshot creation
	// but before the transaction marked the snapshot as applied).
	writePinForTest(t, root, "0.9.0")
	writeSnapshotForTest(t, root, newSnapshotForTest("interrupted-upgrade-1", upgradeSnapshotStatusCreated,
		fileEntryForTest(".agent-layer/al.version", "1.0.0\n", 0o644)))

	require.NoError(t, rollbackSnapshotForTest(root, "interrupted-upgrade-1", RealSystem{}))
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
			before, err := os.ReadFile(baselinePath) // #nosec G304 -- path is constructed from test-controlled inputs.
			require.NoError(t, err)
			if tc.removeBaseline {
				require.NoError(t, os.Remove(baselinePath))
			}

			require.NoError(t, upgradeForTest(root, RealSystem{}))
			upgraded, err := readManagedBaselineState(root, RealSystem{})
			require.NoError(t, err)
			require.Equal(t, "1.1.0", upgraded.BaselineVersion)

			require.NoError(t, rollbackSnapshotForTest(root, latestSnapshot(t, root).SnapshotID, RealSystem{}))
			if tc.removeBaseline {
				_, err := os.ReadFile(baselinePath) // #nosec G304 -- path is constructed from test-controlled inputs.
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			assertFileContent(t, baselinePath, string(before))
		})
	}
}

func TestRollbackUpgradeSnapshot_RejectsNonRollbackableStatuses(t *testing.T) {
	root := t.TempDir()
	for _, status := range []upgradeSnapshotStatus{upgradeSnapshotStatusAutoRolledBack, upgradeSnapshotStatusManuallyRolledBack} {
		id := "non-rollbackable-" + string(status)
		writeSnapshotForTest(t, root, newSnapshotForTest(id, status))
		require.ErrorContains(t, rollbackSnapshotForTest(root, id, RealSystem{}), "not rollbackable", status)
	}
}

func TestRollbackUpgradeSnapshot_RequiresSnapshotID(t *testing.T) {
	require.ErrorContains(t, rollbackSnapshotForTest(t.TempDir(), " ", RealSystem{}), messages.InstallUpgradeRollbackSnapshotIDRequired)
}

func TestRollbackUpgradeSnapshot_RejectsPathTraversal(t *testing.T) {
	root := t.TempDir()
	for _, id := range []string{"../evil", "../../etc/passwd", "sub/dir", "a/../b"} {
		require.ErrorContains(t, rollbackSnapshotForTest(root, id, RealSystem{}), "must not contain path separators", id)
	}
}

func TestRollbackUpgradeSnapshot_NotFound(t *testing.T) {
	require.ErrorContains(t, rollbackSnapshotForTest(t.TempDir(), "missing-id", RealSystem{}), "not found")
}

func TestSnapshotEntryAbsPath_RejectsOutsideRoot(t *testing.T) {
	root := t.TempDir()
	_, err := snapshotEntryAbsPath(root, "../../outside")
	if err == nil {
		t.Fatal("expected outside-root error")
	}
	if !strings.Contains(err.Error(), "outside repo root") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSnapshotEntryAbsPath_RejectsDot(t *testing.T) {
	root := t.TempDir()
	_, err := snapshotEntryAbsPath(root, ".")
	if err == nil || !strings.Contains(err.Error(), "is invalid") {
		t.Fatalf("expected invalid path error, got %v", err)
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
	if err != nil {
		t.Fatalf("rollbackTargetsFromSnapshotEntries: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("target count = %d, want 2 (%v)", len(targets), targets)
	}
}

func TestRollbackUpgradeSnapshot_RestoresNonCanonicalEntryPath(t *testing.T) {
	root := t.TempDir()
	writePinForTest(t, root, "new")
	writeSnapshotForTest(t, root, newSnapshotForTest("non-canonical-entry", upgradeSnapshotStatusApplied,
		fileEntryForTest(".agent-layer/./al.version", "old\n", 0o644)))

	require.NoError(t, rollbackSnapshotForTest(root, "non-canonical-entry", RealSystem{}))
	assertFileContent(t, filepath.Join(root, ".agent-layer", "al.version"), "old\n")
}

func TestRollbackUpgradeSnapshotState_AlwaysRestoresVersionEntry(t *testing.T) {
	root := t.TempDir()
	writePinForTest(t, root, "1.1.0")
	writeTransitionFile(t, root, "docs/agent-layer/BACKLOG.md", []byte("new backlog\n"))
	backlogPath := filepath.Join(root, "docs", "agent-layer", "BACKLOG.md")
	snapshot := newSnapshotForTest("always-restore-version", upgradeSnapshotStatusApplied,
		fileEntryForTest(".agent-layer/al.version", "1.0.0\n", 0o644),
		fileEntryForTest("docs/agent-layer/BACKLOG.md", "old backlog\n", 0o644))

	// Simulate a target list that omits .agent-layer/al.version.
	require.NoError(t, rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, []string{backlogPath}))
	assertFileContent(t, filepath.Join(root, ".agent-layer", "al.version"), "1.0.0\n")
	assertFileContent(t, backlogPath, "old backlog\n")
}

func TestRollbackUpgradeSnapshotState_RemoveErrorReportsRelativePath(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target.txt")
	faults := newFaultSystem(RealSystem{})
	faults.removeErrs[normalizePath(target)] = errors.New("remove boom")

	err := rollbackUpgradeSnapshotState(root, faults, newSnapshotForTest("remove-error-fallback", upgradeSnapshotStatusApplied), []string{target})
	require.ErrorContains(t, err, "reset path target.txt")
}

func TestRollbackUpgradeSnapshotState_RejectsOutsideTargetBeforeMutation(t *testing.T) {
	outside := t.TempDir()
	writeTransitionFile(t, outside, "outside.txt", []byte("preserve\n"))
	outsideTarget := filepath.Join(outside, "outside.txt")

	err := rollbackUpgradeSnapshotState(t.TempDir(), RealSystem{}, newSnapshotForTest("outside-target", upgradeSnapshotStatusApplied), []string{outsideTarget})
	require.ErrorContains(t, err, "outside repo root")
	assertFileContent(t, outsideTarget, "preserve\n")
}

func TestRollbackUpgradeSnapshotState_RejectsTargetThroughExternalSymlinkAncestor(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeTransitionFile(t, outside, "preserve.txt", []byte("preserve\n"))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))
	snapshot := newSnapshotForTest("external-symlink-ancestor", upgradeSnapshotStatusApplied,
		upgradeSnapshotEntry{Path: "link/preserve.txt", Kind: upgradeSnapshotEntryKindAbsent})

	err := rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, []string{filepath.Join(root, "link", "preserve.txt")})
	require.ErrorContains(t, err, "ancestor that resolves outside repo root")
	assertFileContent(t, filepath.Join(outside, "preserve.txt"), "preserve\n")
}

func TestRollbackUpgradeSnapshotState_AllowsTargetThroughInternalSymlinkAncestor(t *testing.T) {
	root := t.TempDir()
	writeTransitionFile(t, root, "actual/state.txt", []byte("current\n"))
	require.NoError(t, os.Symlink("actual", filepath.Join(root, "link")))
	snapshot := newSnapshotForTest("internal-symlink-ancestor", upgradeSnapshotStatusApplied,
		fileEntryForTest("link/state.txt", "captured\n", 0o600))

	require.NoError(t, rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, []string{filepath.Join(root, "link", "state.txt")}))
	assertFileContent(t, filepath.Join(root, "actual", "state.txt"), "captured\n")
}

func TestRollbackUpgradeSnapshotState_RestoresEntriesUnderSymlinkedDirectory(t *testing.T) {
	root := t.TempDir()
	writeTransitionFile(t, root, "shared-skills/debug-issue/SKILL.md", []byte("user skill\n"))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
	skillsLink := filepath.Join(root, ".agent-layer", "skills")
	require.NoError(t, os.Symlink("../shared-skills", skillsLink))
	targets := []string{
		skillsLink,
		filepath.Join(skillsLink, "debug-issue"),
		filepath.Join(skillsLink, "debug-and-fix-issue"),
	}
	snapshot := captureSnapshotForTest(t, root, "symlinked-skills-dir", targets)

	// Simulate a migration that renamed the skill through the symlink.
	originalDir := filepath.Join(root, "shared-skills", "debug-issue")
	renamedDir := filepath.Join(root, "shared-skills", "debug-and-fix-issue")
	require.NoError(t, os.Rename(originalDir, renamedDir))

	// The second run proves a retry converges on the same captured state.
	for attempt := 1; attempt <= 2; attempt++ {
		require.NoError(t, rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, targets), "attempt %d", attempt)
		linkTarget, err := os.Readlink(skillsLink)
		require.NoError(t, err)
		require.Equal(t, "../shared-skills", linkTarget)
		assertFileContent(t, filepath.Join(originalDir, "SKILL.md"), "user skill\n")
		_, err = os.Lstat(renamedDir)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestRollbackUpgradeSnapshotState_RestoresNestedSymlinkWithCapturedLinkTargetDirectory(t *testing.T) {
	for _, targetRel := range []string{"actual-skills", "z-actual-skills", "storage/nested/actual-skills"} {
		t.Run(targetRel, func(t *testing.T) {
			root := t.TempDir()
			actualDir := filepath.Join(root, ".agent-layer", filepath.FromSlash(targetRel))
			writeTransitionFile(t, actualDir, "debug-issue/SKILL.md", []byte("user skill\n"))
			require.NoError(t, os.Symlink("SKILL.md", filepath.Join(actualDir, "debug-issue", "reference")))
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
			snapshot := captureSnapshotForTest(t, root, "captured-link-target-dir", targets)
			require.NoError(t, os.Rename(filepath.Join(skillsLink, "debug-issue"), filepath.Join(skillsLink, "debug-and-fix-issue")))

			reference := filepath.Join(skillsLink, "debug-issue", "reference")
			for attempt := 1; attempt <= 2; attempt++ {
				require.NoError(t, rollbackUpgradeSnapshotState(root, RealSystem{}, snapshot, targets), "attempt %d", attempt)
				for path, want := range map[string]string{skillsLink: filepath.FromSlash(targetRel), reference: "SKILL.md"} {
					got, err := os.Readlink(path)
					require.NoError(t, err)
					require.Equal(t, want, got)
				}
				assertFileContent(t, filepath.Join(actualDir, "debug-issue", "SKILL.md"), "user skill\n")
				assertFileContent(t, reference, "user skill\n")
				_, err := os.Lstat(filepath.Join(actualDir, "debug-and-fix-issue"))
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RejectsWritesThroughRestoredExternalSymlink(t *testing.T) {
	escaped := base64.StdEncoding.EncodeToString([]byte("escaped\n"))
	tests := []struct {
		name    string
		entries func(outside string) []upgradeSnapshotEntry
		setup   func(outside string) error
	}{
		{
			name: "absolute link target",
			entries: func(outside string) []upgradeSnapshotEntry {
				return []upgradeSnapshotEntry{
					{Path: "link", Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: outside},
					{Path: "link/escaped", Kind: upgradeSnapshotEntryKindFile, ContentBase64: escaped},
				}
			},
		},
		{
			// The link dangles until the directory pass creates "x", so a check
			// made before directories exist would accept it.
			name: "link resolving only after directory restore",
			entries: func(string) []upgradeSnapshotEntry {
				return []upgradeSnapshotEntry{
					{Path: "link", Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: "x/../../outside"},
					{Path: "x", Kind: upgradeSnapshotEntryKindDir},
					{Path: "link/escaped", Kind: upgradeSnapshotEntryKindFile, ContentBase64: escaped},
				}
			},
		},
		{
			name: "nested symlink",
			entries: func(outside string) []upgradeSnapshotEntry {
				return []upgradeSnapshotEntry{
					{Path: "link", Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: outside},
					{Path: "link/escaped", Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: "anywhere"},
				}
			},
		},
		{
			name: "nested symlink resolving only after directory restore",
			entries: func(string) []upgradeSnapshotEntry {
				return []upgradeSnapshotEntry{
					{Path: "link", Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: "x/../../outside"},
					{Path: "x", Kind: upgradeSnapshotEntryKindDir},
					{Path: "link/escaped", Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: "anywhere"},
				}
			},
		},
		{
			name: "dangling ancestor beneath external link",
			setup: func(outside string) error {
				return os.Symlink("missing", filepath.Join(outside, "dangling"))
			},
			entries: func(outside string) []upgradeSnapshotEntry {
				return []upgradeSnapshotEntry{
					{Path: "link", Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: outside},
					{Path: "link/dangling/escaped", Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: "anywhere"},
				}
			},
		},
		{
			name: "directory resolving only after prerequisite restore",
			entries: func(string) []upgradeSnapshotEntry {
				return []upgradeSnapshotEntry{
					{Path: "link", Kind: upgradeSnapshotEntryKindSymlink, LinkTarget: "x/../../outside"},
					{Path: "x", Kind: upgradeSnapshotEntryKindDir},
					{Path: "link/escaped", Kind: upgradeSnapshotEntryKindDir},
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "repo")
			outside := filepath.Join(base, "outside")
			for _, dir := range []string{root, outside} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatalf("mkdir %s: %v", dir, err)
				}
			}
			if tt.setup != nil {
				if err := tt.setup(outside); err != nil {
					t.Fatalf("prepare external directory: %v", err)
				}
			}
			err := restoreUpgradeSnapshotEntriesAtRoot(root, RealSystem{}, tt.entries(outside))
			if err == nil || !strings.Contains(err.Error(), "ancestor that resolves outside repo root") {
				t.Fatalf("restore through external symlink error = %v, want containment rejection", err)
			}
			if _, err := os.Lstat(filepath.Join(outside, "escaped")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("path written outside repo root, lstat error = %v", err)
			}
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
	snapshot := newSnapshotForTest("prepare-current-directories", upgradeSnapshotStatusApplied, dirEntryForTest("captured", 0o700))
	sys := &requireWritableDirectoriesBeforeRemoveSystem{
		System: RealSystem{},
		dirs:   []string{filepath.Dir(createdDir), createdDir},
	}

	require.NoError(t, rollbackUpgradeSnapshotState(root, sys, snapshot, []string{target}))
	_, err := os.Stat(filepath.Join(createdDir, "extra.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RestoresSymlinkEntries(t *testing.T) {
	root := t.TempDir()
	entries := []upgradeSnapshotEntry{
		{
			Path:       ".agent-layer/al.version",
			Kind:       upgradeSnapshotEntryKindSymlink,
			LinkTarget: ".agent-layer/target.txt",
		},
	}
	if err := restoreUpgradeSnapshotEntriesAtRoot(root, RealSystem{}, entries); err != nil {
		t.Fatalf("restoreUpgradeSnapshotEntriesAtRoot: %v", err)
	}

	linkPath := filepath.Join(root, ".agent-layer", "al.version")
	info, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatalf("lstat restored symlink: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("restored path mode = %v, want symlink", info.Mode())
	}
	target, err := os.Readlink(linkPath)
	if err != nil {
		t.Fatalf("readlink restored symlink: %v", err)
	}
	if target != ".agent-layer/target.txt" {
		t.Fatalf("restored symlink target = %q, want %q", target, ".agent-layer/target.txt")
	}
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RestoresDescendantsBeforeDirectoryModes(t *testing.T) {
	root := t.TempDir()
	parentPath := filepath.Join(root, "captured")
	childPath := filepath.Join(parentPath, "nested")
	t.Cleanup(func() {
		_ = os.Chmod(parentPath, 0o700) // #nosec G302 -- test restores owner traversal/write access for TempDir cleanup.
		_ = os.Chmod(childPath, 0o700)  // #nosec G302 -- test restores owner traversal/write access for TempDir cleanup.
	})

	parentPerm := uint32(0o600)
	childPerm := uint32(0o500)
	filePerm := uint32(0o400)
	entries := []upgradeSnapshotEntry{
		// The non-canonical parent path must be sorted by its resolved depth;
		// counting separators in the raw value would apply its final mode first.
		{Path: "captured/./.", Kind: upgradeSnapshotEntryKindDir, Perm: &parentPerm},
		{Path: "captured/nested", Kind: upgradeSnapshotEntryKindDir, Perm: &childPerm},
		{
			Path:          "captured/nested/original.txt",
			Kind:          upgradeSnapshotEntryKindFile,
			Perm:          &filePerm,
			ContentBase64: base64.StdEncoding.EncodeToString([]byte("original\n")),
		},
	}

	if err := restoreUpgradeSnapshotEntriesAtRoot(root, RealSystem{}, entries); err != nil {
		t.Fatalf("restore entries with restrictive directory modes: %v", err)
	}
	parentInfo, err := os.Stat(parentPath)
	if err != nil {
		t.Fatalf("stat restored parent: %v", err)
	}
	if got := parentInfo.Mode().Perm(); got != os.FileMode(parentPerm) {
		t.Fatalf("parent mode = %o, want %o", got, parentPerm)
	}

	// The parent intentionally has no execute bit after restore. Reopen it only
	// after verifying its final mode so the descendant content and modes can be
	// inspected and the temporary restore mode cannot hide a missed final chmod.
	if err := os.Chmod(parentPath, 0o700); err != nil { // #nosec G302 -- test restores owner traversal for descendant assertions.
		t.Fatalf("make restored parent traversable for assertions: %v", err)
	}
	childInfo, err := os.Stat(childPath)
	if err != nil {
		t.Fatalf("stat restored child: %v", err)
	}
	if got := childInfo.Mode().Perm(); got != os.FileMode(childPerm) {
		t.Fatalf("child mode = %o, want %o", got, childPerm)
	}
	content, err := os.ReadFile(filepath.Join(childPath, "original.txt")) // #nosec G304 -- path is test-controlled.
	if err != nil {
		t.Fatalf("read restored descendant: %v", err)
	}
	if string(content) != "original\n" {
		t.Fatalf("restored descendant = %q, want original content", content)
	}
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RejectsSymlinkBeforeTemporaryDirectoryMode(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	t.Cleanup(func() {
		_ = os.Chmod(outside, 0o700) // #nosec G302 -- test restores owner access for TempDir cleanup.
	})
	if err := os.Chmod(outside, 0o500); err != nil { // #nosec G302 -- restrictive mode proves restore never chmods through the symlink.
		t.Fatalf("set outside mode: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "captured")); err != nil {
		t.Fatalf("create captured directory symlink: %v", err)
	}

	perm := uint32(0o700)
	err := restoreUpgradeSnapshotEntriesAtRoot(root, RealSystem{}, []upgradeSnapshotEntry{{
		Path: "captured",
		Kind: upgradeSnapshotEntryKindDir,
		Perm: &perm,
	}})
	if err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("restore symlink directory error = %v, want real-directory rejection", err)
	}
	outsideInfo, statErr := os.Stat(outside)
	if statErr != nil {
		t.Fatalf("stat outside directory: %v", statErr)
	}
	if got := outsideInfo.Mode().Perm(); got != 0o500 {
		t.Fatalf("outside directory mode = %o, want 500", got)
	}
}

func TestRestoreUpgradeSnapshotEntriesAtRoot_RevalidatesDirectoryBeforeFinalMode(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	t.Cleanup(func() {
		_ = os.Chmod(outside, 0o700) // #nosec G302 -- test restores owner access for TempDir cleanup.
	})
	if err := os.Chmod(outside, 0o500); err != nil { // #nosec G302 -- restrictive mode proves final restore never chmods through the symlink.
		t.Fatalf("set outside mode: %v", err)
	}
	capturedPath := filepath.Join(root, "captured")
	sys := &swapDirectoryForSymlinkAfterChmodSystem{
		System: RealSystem{},
		path:   capturedPath,
		target: outside,
	}
	perm := uint32(0o700)
	err := restoreUpgradeSnapshotEntriesAtRoot(root, sys, []upgradeSnapshotEntry{{
		Path: "captured",
		Kind: upgradeSnapshotEntryKindDir,
		Perm: &perm,
	}})
	if err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("restore swapped directory error = %v, want real-directory rejection", err)
	}
	outsideInfo, statErr := os.Stat(outside)
	if statErr != nil {
		t.Fatalf("stat outside directory: %v", statErr)
	}
	if got := outsideInfo.Mode().Perm(); got != 0o500 {
		t.Fatalf("outside directory mode = %o, want 500", got)
	}
}

func TestRollbackUpgradeSnapshot_MalformedSnapshotFailsLoudly(t *testing.T) {
	root := t.TempDir()
	writeTransitionFile(t, root, upgradeSnapshotDirRelPath+"/bad.json", []byte("{"))
	require.ErrorContains(t, rollbackSnapshotForTest(root, "bad", RealSystem{}), "decode upgrade snapshot")
}

func TestRollbackUpgradeSnapshot_FailureMarksSnapshotRollbackFailed(t *testing.T) {
	root := t.TempDir()
	writePinForTest(t, root, "1.1.0")
	path := writeSnapshotForTest(t, root, newSnapshotForTest("manual-rollback-fails", upgradeSnapshotStatusApplied,
		fileEntryForTest(".agent-layer/al.version", "1.0.0\n", 0o644)))

	faults := &writeFailOnceSystem{
		System:   RealSystem{},
		failPath: filepath.Join(root, ".agent-layer", "al.version"),
		err:      errors.New("restore write failed"),
	}
	require.ErrorContains(t, rollbackSnapshotForTest(root, "manual-rollback-fails", faults), "rollback snapshot manual-rollback-fails failed")

	updated := readSnapshotForTest(t, path)
	require.Equal(t, upgradeSnapshotStatusRollbackFailed, updated.Status)
	require.Equal(t, manualRollbackFailureStep, updated.FailureStep)
	require.Contains(t, updated.FailureError, "restore write failed")
}

func TestRollbackUpgradeSnapshot_RetriesPartialRestoreFailure(t *testing.T) {
	root := t.TempDir()
	writeTransitionFile(t, root, "docs/agent-layer/A.md", []byte("new first\n"))
	writeTransitionFile(t, root, "docs/agent-layer/B.md", []byte("new second\n"))
	firstPath := filepath.Join(root, "docs", "agent-layer", "A.md")
	secondPath := filepath.Join(root, "docs", "agent-layer", "B.md")
	const id = "retry-partial-restore"
	snapshotPath := writeSnapshotForTest(t, root, newSnapshotForTest(id, upgradeSnapshotStatusApplied,
		fileEntryForTest("docs/agent-layer/A.md", "old first\n", 0o644),
		fileEntryForTest("docs/agent-layer/B.md", "old second\n", 0o644)))

	faults := &writeFailOnceSystem{System: RealSystem{}, failPath: secondPath, err: errors.New("restore second file failed")}
	require.Error(t, rollbackSnapshotForTest(root, id, faults))
	assertFileContent(t, firstPath, "old first\n")
	_, err := os.Stat(secondPath)
	require.ErrorIs(t, err, os.ErrNotExist)
	failed := readSnapshotForTest(t, snapshotPath)
	require.Equal(t, upgradeSnapshotStatusRollbackFailed, failed.Status)
	require.NoError(t, os.WriteFile(firstPath, []byte("corrupted after failure\n"), 0o600))

	// A retry already has targets, but must still secure storage before resetting them.
	denied := newFaultSystem(RealSystem{})
	denied.privateErr = os.ErrPermission
	before := testutil.SnapshotEvidence(t, root)
	require.ErrorIs(t, rollbackSnapshotForTest(root, id, denied), os.ErrPermission)
	require.Equal(t, before, testutil.SnapshotEvidence(t, root))

	// A failed retry resets partially restored files and accumulates evidence.
	retryFaults := &writeFailOnceSystem{System: RealSystem{}, failPath: secondPath, err: errors.New("retry restore failed")}
	require.Error(t, rollbackSnapshotForTest(root, id, retryFaults))
	retried := readSnapshotForTest(t, snapshotPath)
	require.Equal(t, failed.FailureStep, retried.FailureStep)
	require.Contains(t, retried.FailureError, failed.FailureError)
	require.Contains(t, retried.FailureError, "retry restore failed")
	assertFileContent(t, firstPath, "old first\n")

	require.NoError(t, rollbackSnapshotForTest(root, id, RealSystem{}))
	assertFileContent(t, firstPath, "old first\n")
	assertFileContent(t, secondPath, "old second\n")
	restored := readSnapshotForTest(t, snapshotPath)
	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, restored.Status)
	require.Equal(t, retried.FailureStep, restored.FailureStep)
	require.Equal(t, retried.FailureError, restored.FailureError)
}

func TestRollbackUpgradeSnapshot_RetriesDirectoryModeFailure(t *testing.T) {
	root := t.TempDir()
	dirPath := filepath.Join(root, "captured")
	childPath := filepath.Join(dirPath, "nested")
	writeTransitionFile(t, root, "captured/nested/original.txt", []byte("current\n"))
	t.Cleanup(func() {
		_ = os.Chmod(dirPath, 0o700)   // #nosec G302 -- test restores owner write access for TempDir cleanup.
		_ = os.Chmod(childPath, 0o700) // #nosec G302 -- test restores owner write access for TempDir cleanup.
	})
	const id = "retry-directory-mode"
	const dirPerm = 0o500
	snapshotPath := writeSnapshotForTest(t, root, newSnapshotForTest(id, upgradeSnapshotStatusApplied,
		dirEntryForTest("captured", dirPerm),
		dirEntryForTest("captured/nested", dirPerm),
		fileEntryForTest("captured/nested/original.txt", "original\n", 0o400)))

	modeFailure := errors.New("apply captured directory mode failed")
	faults := &chmodFailOnceSystem{System: RealSystem{}, failPath: dirPath, failMode: dirPerm, err: modeFailure}
	require.ErrorContains(t, rollbackSnapshotForTest(root, id, faults), modeFailure.Error())
	failed := readSnapshotForTest(t, snapshotPath)
	require.Equal(t, upgradeSnapshotStatusRollbackFailed, failed.Status)
	require.Equal(t, manualRollbackFailureStep, failed.FailureStep)
	require.Contains(t, failed.FailureError, modeFailure.Error())

	require.NoError(t, rollbackSnapshotForTest(root, id, RealSystem{}))
	restored := readSnapshotForTest(t, snapshotPath)
	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, restored.Status)
	require.Equal(t, failed.FailureStep, restored.FailureStep)
	require.Equal(t, failed.FailureError, restored.FailureError)
	for _, path := range []string{dirPath, childPath} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(dirPerm), info.Mode().Perm(), path)
	}
	assertFileContent(t, filepath.Join(childPath, "original.txt"), "original\n")
}

func TestRollbackUpgradeSnapshot_FailureAndStatusWriteFailure(t *testing.T) {
	root := t.TempDir()
	writePinForTest(t, root, "1.1.0")
	const id = "manual-rollback-write-fail"
	snapshotPath := writeSnapshotForTest(t, root, newSnapshotForTest(id, upgradeSnapshotStatusApplied,
		fileEntryForTest(".agent-layer/al.version", "1.0.0\n", 0o644)))
	faults := newFaultSystem(RealSystem{})
	faults.writeErrs[normalizePath(snapshotPath)] = errors.New("snapshot write failed")

	require.ErrorContains(t, rollbackSnapshotForTest(root, id, faults), "persist rollback targets before rollback")
	assertFileContent(t, filepath.Join(root, ".agent-layer", "al.version"), "1.1.0\n")
}

func TestRollbackUpgradeSnapshot_RejectsRollbackFailedSnapshotWithoutPersistedTargets(t *testing.T) {
	root := t.TempDir()
	writeTransitionFile(t, root, "state.txt", []byte("current\n"))
	snapshot := newSnapshotForTest("missing-retry-scope", upgradeSnapshotStatusRollbackFailed, fileEntryForTest("state.txt", "captured\n", 0o600))
	snapshot.FailureStep, snapshot.FailureError = manualRollbackFailureStep, "prior rollback failed"
	writeSnapshotForTest(t, root, snapshot)

	require.ErrorContains(t, rollbackSnapshotForTest(root, snapshot.SnapshotID, RealSystem{}), "missing persisted rollback targets")
	assertFileContent(t, filepath.Join(root, "state.txt"), "current\n")
}

func TestRollbackUpgradeSnapshot_PersistsAutomaticTargetsBeforeMutation(t *testing.T) {
	root := t.TempDir()
	writeTransitionFile(t, root, "state.txt", []byte("current\n"))
	targetPath := filepath.Join(root, "state.txt")
	snapshot := newSnapshotForTest("automatic-scope-write-fails", upgradeSnapshotStatusRollbackFailed, fileEntryForTest("state.txt", "captured\n", 0o600))
	snapshot.FailureStep, snapshot.FailureError = "write-state", "upgrade failed"
	faults := newFaultSystem(RealSystem{})
	inst := &installer{root: root, sys: faults}
	faults.writeErrs[normalizePath(filepath.Join(inst.upgradeSnapshotDirPath(), snapshot.SnapshotID+".json"))] = errors.New("persist scope failed")

	require.ErrorContains(t, inst.rollbackUpgradeSnapshot(&snapshot, []string{targetPath}), "persist rollback targets before rollback")
	require.Equal(t, []string{"state.txt"}, snapshot.RollbackTargets)
	assertFileContent(t, targetPath, "current\n")
}

func TestRollbackUpgradeSnapshot_RestoresSpecialPathEntries(t *testing.T) {
	root := t.TempDir()
	const notes, extra = "docs/agent-layer/Deep Space/notes v1.md", "docs/agent-layer/Deep Space/extra.tmp"
	writeTransitionFile(t, root, notes, []byte("new notes\n"))
	writeTransitionFile(t, root, extra, []byte("remove"))
	writeSnapshotForTest(t, root, newSnapshotForTest("manual-restore-special", upgradeSnapshotStatusApplied,
		fileEntryForTest(notes, "old notes\n", 0o644),
		upgradeSnapshotEntry{Path: extra, Kind: upgradeSnapshotEntryKindAbsent}))

	require.NoError(t, rollbackSnapshotForTest(root, "manual-restore-special", RealSystem{}))
	assertFileContent(t, filepath.Join(root, filepath.FromSlash(notes)), "old notes\n")
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(extra)))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Equal(t, upgradeSnapshotStatusManuallyRolledBack, latestSnapshot(t, root).Status)
}

func TestPruneUpgradeSnapshots_KeepNewest(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	writeSnapshotSeriesForTest(t, root, "s", 5)

	require.NoError(t, inst.pruneUpgradeSnapshots(2))
	requireSnapshotFileIDs(t, inst, "s-3", "s-4")
}

func TestPruneUpgradeSnapshots_RetainZero(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	writeSnapshotSeriesForTest(t, root, "zero", 3)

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

func TestPruneUpgradeSnapshots_RetainCountNoOp(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	writeSnapshotSeriesForTest(t, root, "retain", 3)

	require.NoError(t, inst.pruneUpgradeSnapshots(3))
	requireSnapshotFileIDs(t, inst, "retain-0", "retain-1", "retain-2")
}

func TestListUpgradeSnapshotFiles_SortsByIDWhenCreatedAtEqual(t *testing.T) {
	root := t.TempDir()
	writeSnapshotForTest(t, root, newSnapshotForTest("zzz", upgradeSnapshotStatusApplied))
	writeSnapshotForTest(t, root, newSnapshotForTest("aaa", upgradeSnapshotStatusApplied))
	requireSnapshotFileIDs(t, &installer{root: root, sys: RealSystem{}}, "aaa", "zzz")
}

func TestCreateUpgradeSnapshot_SuccessAndCaptureError(t *testing.T) {
	root := seedRepoForTest(t)

	var warn bytes.Buffer
	inst := &installer{root: root, sys: RealSystem{}, warnWriter: &warn}
	snapshot, err := inst.createUpgradeSnapshot()
	if err != nil {
		t.Fatalf("createUpgradeSnapshot: %v", err)
	}
	if snapshot.Status != upgradeSnapshotStatusCreated {
		t.Fatalf("snapshot status = %q, want %q", snapshot.Status, upgradeSnapshotStatusCreated)
	}
	if !strings.Contains(warn.String(), "Created upgrade snapshot:") {
		t.Fatalf("expected snapshot creation warning output, got %q", warn.String())
	}

	faults := newFaultSystem(RealSystem{})
	versionPath := filepath.Join(root, ".agent-layer", "al.version")
	faults.lstatErrs[normalizePath(versionPath)] = errors.New("lstat failed")
	inst = &installer{root: root, sys: faults}
	if _, err := inst.createUpgradeSnapshot(); err == nil {
		t.Fatal("expected createUpgradeSnapshot error")
	}
}

func TestPruneUpgradeSnapshots_SkipsMalformedSnapshot(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	snapshotDir := filepath.Join(root, filepath.FromSlash(upgradeSnapshotDirRelPath))
	if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
		t.Fatalf("mkdir snapshot dir: %v", err)
	}
	malformedPath := filepath.Join(snapshotDir, "bad.json")
	if err := os.WriteFile(malformedPath, []byte("{"), 0o600); err != nil {
		t.Fatalf("write malformed snapshot: %v", err)
	}
	err := inst.pruneUpgradeSnapshots(1)
	if err != nil {
		t.Fatalf("expected prune to skip malformed snapshot, got: %v", err)
	}
}

func TestPruneUpgradeSnapshots_SkipsInvalidSnapshot(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	snapshotDir := filepath.Join(root, filepath.FromSlash(upgradeSnapshotDirRelPath))
	if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
		t.Fatalf("mkdir snapshot dir: %v", err)
	}
	invalidPath := filepath.Join(snapshotDir, "invalid.json")
	invalid := `{
  "schema_version": 1,
  "snapshot_id": "invalid",
  "created_at_utc": "2026-01-01T00:00:00Z",
  "status": "bad-status",
  "entries": []
}`
	if err := os.WriteFile(invalidPath, []byte(invalid), 0o600); err != nil {
		t.Fatalf("write invalid snapshot: %v", err)
	}
	err := inst.pruneUpgradeSnapshots(1)
	if err != nil {
		t.Fatalf("expected prune to skip invalid snapshot, got: %v", err)
	}
}

func TestCaptureUpgradeSnapshotTarget_AbsentThenFile(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	entries := make(map[string]upgradeSnapshotEntry)
	path := filepath.Join(root, ".agent-layer", "al.version")

	if err := inst.captureUpgradeSnapshotTarget(path, entries); err != nil {
		t.Fatalf("capture absent target: %v", err)
	}
	entry, ok := entries[".agent-layer/al.version"]
	if !ok || entry.Kind != upgradeSnapshotEntryKindAbsent {
		t.Fatalf("expected absent entry, got %+v", entry)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("1.0.0\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := inst.captureUpgradeSnapshotTarget(path, entries); err != nil {
		t.Fatalf("capture file target: %v", err)
	}
	entry = entries[".agent-layer/al.version"]
	if entry.Kind != upgradeSnapshotEntryKindFile {
		t.Fatalf("expected file entry after upsert, got %+v", entry)
	}
}

func TestCaptureUpgradeSnapshotTarget_CapturesSymlink(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir dir: %v", err)
	}
	target := filepath.Join(root, ".agent-layer", "target.txt")
	if err := os.WriteFile(target, []byte("payload"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	entries := make(map[string]upgradeSnapshotEntry)
	if err := inst.captureUpgradeSnapshotTarget(link, entries); err != nil {
		t.Fatalf("capture symlink target: %v", err)
	}

	entry, ok := entries[".agent-layer/al.version"]
	if !ok {
		t.Fatalf("expected symlink entry, got keys: %v", entries)
	}
	if entry.Kind != upgradeSnapshotEntryKindSymlink {
		t.Fatalf("entry kind = %q, want %q", entry.Kind, upgradeSnapshotEntryKindSymlink)
	}
	if entry.LinkTarget != target {
		t.Fatalf("link target = %q, want %q", entry.LinkTarget, target)
	}
	if entry.ContentBase64 != "" {
		t.Fatalf("expected empty content for symlink entry, got %q", entry.ContentBase64)
	}
}

func TestCaptureUpgradeSnapshotDirectory_CapturesSymlinkEntryWithoutFollowingTarget(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-layer", "state", "links")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir dir: %v", err)
	}
	target := filepath.Join(root, ".agent-layer", "target.bin")
	targetBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01, 0x02}
	if err := os.WriteFile(target, targetBytes, 0o600); err != nil {
		t.Fatalf("write target file: %v", err)
	}
	link := filepath.Join(dir, "icon.link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	entries := make(map[string]upgradeSnapshotEntry)
	if err := inst.captureUpgradeSnapshotDirectory(dir, entries); err != nil {
		t.Fatalf("captureUpgradeSnapshotDirectory: %v", err)
	}
	entry, ok := entries[".agent-layer/state/links/icon.link"]
	if !ok {
		t.Fatalf("expected symlink snapshot entry, got keys: %v", entries)
	}
	if entry.Kind != upgradeSnapshotEntryKindSymlink {
		t.Fatalf("entry kind = %q, want %q", entry.Kind, upgradeSnapshotEntryKindSymlink)
	}
	if entry.ContentBase64 != "" {
		t.Fatalf("expected no captured file content for symlink, got %q", entry.ContentBase64)
	}
	if entry.LinkTarget != target {
		t.Fatalf("link target = %q, want %q", entry.LinkTarget, target)
	}
}

func TestCaptureUpgradeSnapshotDirectory_CapturesExternalSymlinkWithoutReadingTarget(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	dir := filepath.Join(root, ".agent-layer", "state", "links")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir dir: %v", err)
	}
	target := filepath.Join(external, "outside.txt")
	if err := os.WriteFile(target, []byte("outside"), 0o600); err != nil {
		t.Fatalf("write external target file: %v", err)
	}
	link := filepath.Join(dir, "outside.link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	entries := make(map[string]upgradeSnapshotEntry)
	if err := inst.captureUpgradeSnapshotDirectory(dir, entries); err != nil {
		t.Fatalf("captureUpgradeSnapshotDirectory: %v", err)
	}
	entry, ok := entries[".agent-layer/state/links/outside.link"]
	if !ok {
		t.Fatalf("expected external symlink snapshot entry, got keys: %v", entries)
	}
	if entry.Kind != upgradeSnapshotEntryKindSymlink {
		t.Fatalf("entry kind = %q, want %q", entry.Kind, upgradeSnapshotEntryKindSymlink)
	}
	if entry.ContentBase64 != "" {
		t.Fatalf("expected no content for symlink entry, got %q", entry.ContentBase64)
	}
	if entry.LinkTarget != target {
		t.Fatalf("link target = %q, want %q", entry.LinkTarget, target)
	}
}

func TestCaptureUpgradeSnapshotDirectory_CapturesSymlinkToDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-layer", "state", "links")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir dir: %v", err)
	}
	targetDir := filepath.Join(root, ".agent-layer", "target-dir")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatalf("mkdir target dir: %v", err)
	}
	link := filepath.Join(dir, "dir-link")
	if err := os.Symlink(targetDir, link); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	entries := map[string]upgradeSnapshotEntry{}
	if err := inst.captureUpgradeSnapshotDirectory(dir, entries); err != nil {
		t.Fatalf("captureUpgradeSnapshotDirectory: %v", err)
	}
	entry, ok := entries[".agent-layer/state/links/dir-link"]
	if !ok {
		t.Fatalf("expected symlink snapshot entry, got keys: %v", entries)
	}
	if entry.Kind != upgradeSnapshotEntryKindSymlink {
		t.Fatalf("entry kind = %q, want %q", entry.Kind, upgradeSnapshotEntryKindSymlink)
	}
	if entry.LinkTarget != targetDir {
		t.Fatalf("link target = %q, want %q", entry.LinkTarget, targetDir)
	}
}

func TestRepoRelativePath_OutsideRoot(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	_, err := inst.repoRelativePath(filepath.Join(root, "..", "outside.txt"))
	if err == nil || !strings.Contains(err.Error(), "outside repo root") {
		t.Fatalf("expected outside root error, got %v", err)
	}
}

func TestPermFromSnapshot_FallbackAndMask(t *testing.T) {
	if got := permFromSnapshot(nil, 0o640); got != 0o640 {
		t.Fatalf("permFromSnapshot(nil) = %v, want %v", got, fs.FileMode(0o640))
	}
	perm := uint32(0o120777)
	if got := permFromSnapshot(&perm, 0o600); got != 0o777 {
		t.Fatalf("permFromSnapshot(masked) = %v, want %v", got, fs.FileMode(0o777))
	}
}

func TestValidateUpgradeSnapshot_RejectsInvalidSnapshot(t *testing.T) {
	makeValidSnapshot := func() upgradeSnapshot {
		perm := uint32(0o644)
		return upgradeSnapshot{
			SchemaVersion: upgradeSnapshotSchemaVersion,
			SnapshotID:    "snapshot-1",
			CreatedAtUTC:  "2026-01-01T00:00:00Z",
			Status:        upgradeSnapshotStatusCreated,
			Entries: []upgradeSnapshotEntry{
				{
					Path:          ".agent-layer/al.version",
					Kind:          upgradeSnapshotEntryKindFile,
					Perm:          &perm,
					ContentBase64: base64.StdEncoding.EncodeToString([]byte("1.0.0\n")),
				},
			},
		}
	}

	tests := []struct {
		name   string
		mutate func(snapshot *upgradeSnapshot)
		want   string
	}{
		{
			name: "schema version",
			mutate: func(snapshot *upgradeSnapshot) {
				snapshot.SchemaVersion = 99
			},
			want: "unsupported schema_version",
		},
		{
			name: "missing snapshot id",
			mutate: func(snapshot *upgradeSnapshot) {
				snapshot.SnapshotID = " "
			},
			want: "snapshot_id is required",
		},
		{
			name: "invalid created_at_utc",
			mutate: func(snapshot *upgradeSnapshot) {
				snapshot.CreatedAtUTC = "not-a-time"
			},
			want: "invalid created_at_utc",
		},
		{
			name: "missing created_at_utc",
			mutate: func(snapshot *upgradeSnapshot) {
				snapshot.CreatedAtUTC = " "
			},
			want: "created_at_utc is required",
		},
		{
			name: "invalid status",
			mutate: func(snapshot *upgradeSnapshot) {
				snapshot.Status = "bogus"
			},
			want: "invalid status",
		},
		{
			name: "duplicate entries",
			mutate: func(snapshot *upgradeSnapshot) {
				snapshot.Entries = append(snapshot.Entries, snapshot.Entries[0])
			},
			want: "duplicate snapshot entry path",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := makeValidSnapshot()
			tc.mutate(&snapshot)
			err := validateUpgradeSnapshot(snapshot)
			if err == nil {
				t.Fatalf("expected validation error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validation error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestValidateUpgradeSnapshotEntry_RejectsInvalidEntry(t *testing.T) {
	perm := uint32(0o644)
	tests := []struct {
		name  string
		entry upgradeSnapshotEntry
		want  string
	}{
		{
			name: "missing path",
			entry: upgradeSnapshotEntry{
				Kind:          upgradeSnapshotEntryKindFile,
				ContentBase64: base64.StdEncoding.EncodeToString([]byte("x")),
			},
			want: "snapshot entry path is required",
		},
		{
			name: "file invalid base64",
			entry: upgradeSnapshotEntry{
				Path:          ".agent-layer/al.version",
				Kind:          upgradeSnapshotEntryKindFile,
				Perm:          &perm,
				ContentBase64: "!!!",
			},
			want: "invalid content_base64",
		},
		{
			name: "dir has content",
			entry: upgradeSnapshotEntry{
				Path:          "docs/agent-layer",
				Kind:          upgradeSnapshotEntryKindDir,
				ContentBase64: base64.StdEncoding.EncodeToString([]byte("x")),
			},
			want: "must not set content_base64",
		},
		{
			name: "absent has perm",
			entry: upgradeSnapshotEntry{
				Path: "docs/agent-layer/extra.md",
				Kind: upgradeSnapshotEntryKindAbsent,
				Perm: &perm,
			},
			want: "must not set perm",
		},
		{
			name: "absent has content",
			entry: upgradeSnapshotEntry{
				Path:          "docs/agent-layer/extra.md",
				Kind:          upgradeSnapshotEntryKindAbsent,
				ContentBase64: base64.StdEncoding.EncodeToString([]byte("x")),
			},
			want: "must not set content_base64",
		},
		{
			name: "file has link target",
			entry: upgradeSnapshotEntry{
				Path:          ".agent-layer/al.version",
				Kind:          upgradeSnapshotEntryKindFile,
				ContentBase64: base64.StdEncoding.EncodeToString([]byte("x")),
				LinkTarget:    ".agent-layer/target.txt",
			},
			want: "must not set link_target",
		},
		{
			name: "symlink missing target",
			entry: upgradeSnapshotEntry{
				Path: ".agent-layer/al.version",
				Kind: upgradeSnapshotEntryKindSymlink,
			},
			want: "requires link_target",
		},
		{
			name: "symlink has content",
			entry: upgradeSnapshotEntry{
				Path:          ".agent-layer/al.version",
				Kind:          upgradeSnapshotEntryKindSymlink,
				LinkTarget:    ".agent-layer/target.txt",
				ContentBase64: base64.StdEncoding.EncodeToString([]byte("x")),
			},
			want: "must not set content_base64",
		},
		{
			name: "symlink has perm",
			entry: upgradeSnapshotEntry{
				Path:       ".agent-layer/al.version",
				Kind:       upgradeSnapshotEntryKindSymlink,
				LinkTarget: ".agent-layer/target.txt",
				Perm:       &perm,
			},
			want: "must not set perm",
		},
		{
			name: "invalid kind",
			entry: upgradeSnapshotEntry{
				Path: ".agent-layer/al.version",
				Kind: "bogus",
			},
			want: "invalid snapshot entry kind",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateUpgradeSnapshotEntry(tc.entry)
			if err == nil {
				t.Fatalf("expected validation error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validation error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func latestSnapshot(t *testing.T, root string) upgradeSnapshot {
	t.Helper()
	inst := &installer{root: root, sys: RealSystem{}}
	files, err := inst.listUpgradeSnapshotFiles()
	if err != nil {
		t.Fatalf("list snapshots: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("expected at least one snapshot")
	}
	path := files[len(files)-1].path
	for name, perm := range map[string]os.FileMode{filepath.Dir(path): 0o700, path: 0o600} {
		info, err := os.Lstat(name)
		require.NoError(t, err)
		require.Equal(t, perm, info.Mode().Perm(), name)
	}
	snapshot, err := readUpgradeSnapshot(path, inst.sys)
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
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

func TestValidateUpgradeSnapshotEntry_EmptyFile(t *testing.T) {
	perm := uint32(0o644)
	entry := upgradeSnapshotEntry{
		Path:          ".agent-layer/tmp/empty.txt",
		Kind:          upgradeSnapshotEntryKindFile,
		Perm:          &perm,
		ContentBase64: "",
	}
	err := validateUpgradeSnapshotEntry(entry)
	if err != nil {
		t.Fatalf("expected nil error for empty file snapshot entry, got: %v", err)
	}
}

func TestValidateUpgradeSnapshotEntry_Symlink(t *testing.T) {
	entry := upgradeSnapshotEntry{
		Path:       ".agent-layer/al.version",
		Kind:       upgradeSnapshotEntryKindSymlink,
		LinkTarget: ".agent-layer/target.txt",
	}
	if err := validateUpgradeSnapshotEntry(entry); err != nil {
		t.Fatalf("expected nil error for symlink snapshot entry, got: %v", err)
	}
}

func TestListUpgradeSnapshots(t *testing.T) {
	root := t.TempDir()

	// No snapshots yet.
	snapshots, err := ListUpgradeSnapshots(root, RealSystem{})
	if err != nil {
		t.Fatalf("ListUpgradeSnapshots: %v", err)
	}
	if len(snapshots) != 0 {
		t.Fatalf("expected 0 snapshots, got %d", len(snapshots))
	}

	// Create some snapshots.
	writeSnapshotSeriesForTest(t, root, "snapshot", 3)

	snapshots, err = ListUpgradeSnapshots(root, RealSystem{})
	if err != nil {
		t.Fatalf("ListUpgradeSnapshots: %v", err)
	}
	if len(snapshots) != 3 {
		t.Fatalf("expected 3 snapshots, got %d", len(snapshots))
	}

	// Order should be newest first.
	if snapshots[0].ID != "snapshot-2" || snapshots[1].ID != "snapshot-1" || snapshots[2].ID != "snapshot-0" {
		t.Fatalf("unexpected order: %v, %v, %v", snapshots[0].ID, snapshots[1].ID, snapshots[2].ID)
	}

	// Unreadable snapshot should be skipped.
	snapshotDir := filepath.Join(root, filepath.FromSlash(upgradeSnapshotDirRelPath))
	if err := os.WriteFile(filepath.Join(snapshotDir, "unreadable.json"), []byte("{"), 0o600); err != nil {
		t.Fatalf("write unreadable snapshot: %v", err)
	}
	snapshots, err = ListUpgradeSnapshots(root, RealSystem{})
	if err != nil {
		t.Fatalf("ListUpgradeSnapshots: %v", err)
	}
	if len(snapshots) != 3 {
		t.Fatalf("expected 3 snapshots (unreadable skipped), got %d", len(snapshots))
	}
}

func TestWriteUpgradeSnapshot_SizeWarning(t *testing.T) {
	root := t.TempDir()
	var warn bytes.Buffer
	inst := &installer{
		root:       root,
		sys:        RealSystem{},
		warnWriter: &warn,
	}

	originalThreshold := upgradeSnapshotSizeWarningBytes
	upgradeSnapshotSizeWarningBytes = 1024
	t.Cleanup(func() {
		upgradeSnapshotSizeWarningBytes = originalThreshold
	})

	largeContent := make([]byte, 2048)
	snapshot := upgradeSnapshot{
		SchemaVersion: upgradeSnapshotSchemaVersion,
		SnapshotID:    "large-snapshot",
		CreatedAtUTC:  time.Now().UTC().Format(time.RFC3339),
		Status:        upgradeSnapshotStatusCreated,
		Entries: []upgradeSnapshotEntry{
			{
				Path:          "large-file.bin",
				Kind:          upgradeSnapshotEntryKindFile,
				ContentBase64: base64.StdEncoding.EncodeToString(largeContent),
			},
		},
	}

	if err := inst.writeUpgradeSnapshot(snapshot, false); err != nil {
		t.Fatalf("writeUpgradeSnapshot: %v", err)
	}

	if !strings.Contains(warn.String(), "is large") {
		t.Fatalf("expected size warning, got %q", warn.String())
	}
}

func TestUpgradeSnapshotTargetPaths_ExcludesAgentLayerTmp(t *testing.T) {
	// `.agent-layer/tmp/` accumulates ephemeral agent run artifacts that may
	// total hundreds of MB. Snapshot capture must skip them so snapshots stay
	// small and `al upgrade rollback` does not attempt to restore stale
	// in-progress agent work.
	root := t.TempDir()
	tmpDir := filepath.Join(root, ".agent-layer", "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatalf("mkdir tmp: %v", err)
	}
	tmpFile := filepath.Join(tmpDir, "report.md")
	if err := os.WriteFile(tmpFile, []byte("hi"), 0o600); err != nil {
		t.Fatalf("write tmp file: %v", err)
	}
	otherUnknown := filepath.Join(root, ".agent-layer", "stray.txt")
	if err := os.WriteFile(otherUnknown, []byte("x"), 0o600); err != nil {
		t.Fatalf("write stray: %v", err)
	}

	inst := &installer{
		root:     root,
		sys:      RealSystem{},
		unknowns: []string{tmpDir, tmpFile, otherUnknown},
	}
	paths := inst.upgradeSnapshotTargetPaths(nil)
	for _, p := range paths {
		if p == tmpDir || p == tmpFile {
			t.Fatalf("upgradeSnapshotTargetPaths must not include tmp paths, got %q in %v", p, paths)
		}
	}
	foundOther := false
	for _, p := range paths {
		if p == filepath.Clean(otherUnknown) {
			foundOther = true
			break
		}
	}
	if !foundOther {
		t.Fatalf("upgradeSnapshotTargetPaths must still include non-tmp unknowns, got %v", paths)
	}
}

func TestUpgradeScansSkipLocalStorage(t *testing.T) {
	root := t.TempDir()
	protected := []string{projectpaths.Working, projectpaths.Cache, projectpaths.Worktrees, projectpaths.Runs}
	for _, directory := range append(append([]string(nil), protected...), ".agent-layer/tmp/runs") {
		dir := filepath.Join(root, directory)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "payload"), []byte("payload"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keepFile := filepath.Join(root, ".agent-layer", "templates", "keep.txt")
	if err := os.MkdirAll(filepath.Dir(keepFile), 0o700); err != nil {
		t.Fatalf("mkdir templates: %v", err)
	}
	if err := os.WriteFile(keepFile, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write keep: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	unknowns, err := inst.scanCurrentUnknowns()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range unknowns {
		if isLocalStoragePath(inst.relativePath(path)) {
			t.Fatalf("upgrade would offer to delete local storage %q", path)
		}
	}
	effects, err := inst.planMigrationPathEffects(nil)
	if err != nil {
		t.Fatal(err)
	}
	for path := range effects.tree {
		if snapshotExcludesPath(path) {
			t.Fatalf("upgrade plan scanned local storage %q", path)
		}
	}
	entries := make(map[string]upgradeSnapshotEntry)
	if err := inst.captureUpgradeSnapshotDirectory(filepath.Join(root, ".agent-layer"), entries); err != nil {
		t.Fatalf("captureUpgradeSnapshotDirectory: %v", err)
	}
	for path := range entries {
		if snapshotExcludesPath(path) {
			t.Fatalf("snapshot contains local storage %q", path)
		}
	}
	if _, ok := entries[".agent-layer/templates/keep.txt"]; !ok {
		t.Fatalf("expected non-tmp file to be captured, got entries %v", entries)
	}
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
	inst := &installer{
		root:     root,
		unknowns: []string{tmpFile, otherUnknown},
	}
	targets := inst.handleUnknownsTargetPaths()
	for _, p := range targets {
		if p == tmpFile {
			t.Fatalf("handleUnknownsTargetPaths must not include tmp paths, got %q in %v", p, targets)
		}
	}
	foundOther := false
	for _, p := range targets {
		if p == filepath.Clean(otherUnknown) {
			foundOther = true
			break
		}
	}
	if !foundOther {
		t.Fatalf("handleUnknownsTargetPaths must still include non-tmp unknowns, got %v", targets)
	}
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

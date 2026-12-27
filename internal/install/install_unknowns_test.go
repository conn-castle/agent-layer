package install

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestScanUnknownRoot_StatError(t *testing.T) {
	// A non-ErrNotExist Stat failure on a scan root must abort scanUnknowns with
	// the wrapped "failed to stat" error rather than silently treating the root
	// as empty. Inject the failure deterministically via faultSystem so the
	// assertion exercises the real error branch without OS-dependent chmod tricks.
	root := t.TempDir()
	sys := newFaultSystem(RealSystem{})
	statBoom := errors.New("stat boom")
	firstRoot := filepath.Join(root, ".agent-layer")
	sys.statErrs[normalizePath(firstRoot)] = statBoom

	inst := newInstaller(root, sys)
	err := inst.scanUnknowns()
	if err == nil {
		t.Fatalf("expected error when a scan root fails to stat")
	}
	if !errors.Is(err, statBoom) {
		t.Fatalf("expected wrapped stat error, got %v", err)
	}
	if !strings.Contains(err.Error(), "failed to stat") || !strings.Contains(err.Error(), firstRoot) {
		t.Fatalf("expected error to name the failing root, got %v", err)
	}
}

func TestScanUnknowns_LegacyStatuslineSourceIsKnown(t *testing.T) {
	root := t.TempDir()
	legacyPath := filepath.Join(root, ".agent-layer", "statusline.sh")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	if err := os.WriteFile(legacyPath, []byte("# legacy statusline\n"), 0o600); err != nil {
		t.Fatalf("write legacy statusline source: %v", err)
	}

	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	if rel := inst.relativePathList(inst.unknowns); len(rel) != 0 {
		t.Fatalf("legacy statusline source should be known, got unknowns %v", rel)
	}
}

func TestScanUnknowns_SyncLockIsKnown(t *testing.T) {
	// The per-project sync lock (.agent-layer/sync.lock) is a persistent file the
	// sync package creates. If the installer treated it as unknown, `al upgrade`
	// would offer to delete it; deleting it while a sync holds the lock lets a
	// concurrent sync acquire a fresh flock and defeats serialization. Assert the
	// installer recognizes the real lock path as known.
	root := t.TempDir()
	lockPath := filepath.Join(root, ".agent-layer", projectlock.FileName)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatalf("write sync lock: %v", err)
	}

	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	if rel := inst.relativePathList(inst.unknowns); len(rel) != 0 {
		t.Fatalf("sync lock %q should be known to the installer, got unknowns %v", projectlock.FileName, rel)
	}
}

// setupUnknownFile creates a .agent-layer/ directory with a single unknown file
// and returns the installer and the path to the unknown file. The returned
// installer has root, overwrite, and sys set — caller must set prompter.
func setupUnknownFile(t *testing.T) (*installer, string) {
	t.Helper()
	root := t.TempDir()
	alDir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(alDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	unknownPath := filepath.Join(alDir, "unknown.txt")
	if err := os.WriteFile(unknownPath, []byte("data"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
	}
	return inst, unknownPath
}

func TestHandleUnknowns_PromptDeleteAllError(t *testing.T) {
	inst, _ := setupUnknownFile(t)
	inst.prompter = &PromptFuncs{
		DeleteUnknownAllFunc: func([]string) (bool, error) {
			return false, errors.New("boom")
		},
	}
	if err := inst.handleUnknowns(); err == nil {
		t.Fatalf("expected error")
	}
}

func TestHandleUnknowns_PromptDeleteError(t *testing.T) {
	inst, _ := setupUnknownFile(t)
	inst.prompter = &PromptFuncs{
		DeleteUnknownAllFunc: func([]string) (bool, error) {
			return false, nil
		},
		DeleteUnknownFunc: func(string) (bool, error) {
			return false, errors.New("boom")
		},
	}
	if err := inst.handleUnknowns(); err == nil {
		t.Fatalf("expected error")
	}
}

func TestHandleUnknowns_DeleteError(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("skipping permissions test on windows")
	}
	root := t.TempDir()
	alDir := filepath.Join(root, ".agent-layer")
	protectedDir := filepath.Join(alDir, "protected")
	if err := os.MkdirAll(protectedDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	file := filepath.Join(protectedDir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Make dir read-only to prevent deletion.
	if err := os.Chmod(protectedDir, 0o500); err != nil { // #nosec G302 -- test toggles dir/file mode bits to drive a production error path; the executable/traversal bit is intentional.
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(protectedDir, 0o755) }) // #nosec G302 -- test toggles dir/file mode bits to drive a production error path; the executable/traversal bit is intentional.
	testutil.SkipIfWritable(t, protectedDir)

	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			DeleteUnknownAllFunc: func([]string) (bool, error) { return true, nil },
			DeleteUnknownFunc:    func(string) (bool, error) { return true, nil },
		},
	}
	if err := inst.handleUnknowns(); err == nil {
		t.Fatalf("expected error for delete failure")
	}
}

func TestWarnUnknowns_WithUnknowns(t *testing.T) {
	root := t.TempDir()
	var buf bytes.Buffer
	inst := &installer{
		root:       root,
		overwrite:  false,
		unknowns:   []string{filepath.Join(root, "unknown1"), filepath.Join(root, "unknown2")},
		sys:        RealSystem{},
		warnWriter: &buf,
	}
	inst.warnUnknowns()
	out := buf.String()
	// Assert the header AND each unknown path appears, not merely that "something"
	// was written — a single space or a wrong-path message would pass buf.Len()>0.
	if !strings.Contains(out, messages.InstallUnknownHeader) {
		t.Fatalf("expected unknown header in output, got:\n%s", out)
	}
	for _, want := range []string{"unknown1", "unknown2"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected warning output to name %q, got:\n%s", want, out)
		}
	}
}

func TestWarnDifferences_WithDiffs(t *testing.T) {
	root := t.TempDir()
	var buf bytes.Buffer
	inst := &installer{
		root:       root,
		overwrite:  false,
		diffs:      []string{filepath.Join(root, "diff1"), filepath.Join(root, "diff2")},
		sys:        RealSystem{},
		warnWriter: &buf,
	}
	inst.warnDifferences()
	out := buf.String()
	if !strings.Contains(out, messages.InstallDiffHeader) {
		t.Fatalf("expected diff header in output, got:\n%s", out)
	}
	for _, want := range []string{"diff1", "diff2"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected warning output to name %q, got:\n%s", want, out)
		}
	}
}

func TestScanUnknowns_SortsByRelativePath(t *testing.T) {
	// Keeping a nested path makes the walk descend into "a" before visiting
	// "a.txt", so walk order differs from relative-path order.
	root := t.TempDir()
	alDir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(filepath.Join(alDir, "a"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, name := range []string{"a.txt", filepath.Join("a", "keep.txt"), filepath.Join("a", "x.txt")} {
		if err := os.WriteFile(filepath.Join(alDir, name), []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	inst := newInstaller(root, RealSystem{})
	if err := os.WriteFile(inst.upgradeKeepListPath(), []byte(".agent-layer/a/keep.txt\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	var got []string
	for _, path := range inst.unknowns {
		got = append(got, inst.relativePath(path))
	}
	want := []string{filepath.Join(".agent-layer", "a.txt"), filepath.Join(".agent-layer", "a", "x.txt")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unknowns = %v, want %v", got, want)
	}
}

func TestRelativePathList_WithPaths(t *testing.T) {
	root := t.TempDir()
	inst := &installer{
		root:     root,
		unknowns: []string{filepath.Join(root, "b"), filepath.Join(root, "a")},
		sys:      RealSystem{},
	}
	rel := inst.relativePathList(inst.unknowns)
	if len(rel) != 2 {
		t.Fatalf("expected 2 relative paths, got %d", len(rel))
	}
	// Should be sorted
	if rel[0] != "a" || rel[1] != "b" {
		t.Fatalf("unexpected order: %v", rel)
	}
}

func TestHandleUnknowns_IndividualDelete(t *testing.T) {
	inst, unknownFile := setupUnknownFile(t)
	deleteCalled := false
	inst.prompter = &PromptFuncs{
		DeleteUnknownAllFunc: func([]string) (bool, error) {
			return false, nil
		},
		DeleteUnknownFunc: func(string) (bool, error) {
			deleteCalled = true
			return true, nil
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleteCalled {
		t.Fatalf("expected delete prompt to be called")
	}
	if _, err := os.Stat(unknownFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected file to be deleted")
	}
}

func TestHandleUnknowns_MissingIndividualPrompt(t *testing.T) {
	inst, _ := setupUnknownFile(t)
	inst.prompter = &PromptFuncs{
		DeleteUnknownAllFunc: func([]string) (bool, error) { return false, nil },
		// Missing DeleteUnknownFunc
	}
	if err := inst.handleUnknowns(); err == nil {
		t.Fatalf("expected error")
	}
}

func TestHandleUnknowns_IndividualDeleteError(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("skipping permissions test on windows")
	}
	root := t.TempDir()
	alDir := filepath.Join(root, ".agent-layer")
	protectedDir := filepath.Join(alDir, "protected")
	if err := os.MkdirAll(protectedDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	file := filepath.Join(protectedDir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Make dir read-only to prevent deletion.
	if err := os.Chmod(protectedDir, 0o500); err != nil { // #nosec G302 -- test toggles dir/file mode bits to drive a production error path; the executable/traversal bit is intentional.
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(protectedDir, 0o755) }) // #nosec G302 -- test toggles dir/file mode bits to drive a production error path; the executable/traversal bit is intentional.
	testutil.SkipIfWritable(t, protectedDir)

	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			DeleteUnknownAllFunc: func([]string) (bool, error) {
				return false, nil // Don't delete all
			},
			DeleteUnknownFunc: func(string) (bool, error) {
				return true, nil // Try to delete this one
			},
		},
	}
	err := inst.handleUnknowns()
	if err == nil {
		t.Fatalf("expected error for delete failure")
	}
}

func TestUpgradeScansSkipPrivateSnapshots(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}))
	snapshotDir := filepath.Join(root, filepath.FromSlash(upgradeSnapshotDirRelPath))
	require.NoError(t, os.Mkdir(snapshotDir, 0))

	_, err := BuildUpgradePlan(root, UpgradePlanOptions{System: RealSystem{}, TargetPinVersion: "1.1.0"})
	require.NoError(t, err)
	inst := newInstaller(root, RealSystem{})
	unknowns, err := inst.scanCurrentUnknowns()
	require.NoError(t, err)
	require.Empty(t, unknowns)
}

func TestBuildKnownPaths_PreservesDispatchRuntimeState(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	mapping := filepath.Join(root, ".agent-layer", "state", "dispatch", "tiny-round-capacitor.json")
	if err := os.MkdirAll(filepath.Dir(mapping), 0o700); err != nil {
		t.Fatalf("mkdir dispatch state: %v", err)
	}
	if err := os.WriteFile(mapping, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write dispatch state: %v", err)
	}

	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	if rel := inst.relativePathList(inst.unknowns); len(rel) != 0 {
		t.Fatalf("Agent Layer runtime state was classified as unknown: %v", rel)
	}
}

func TestScanUnknowns_NoUnknownsAfterFreshRun(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}

	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	if rel := inst.relativePathList(inst.unknowns); len(rel) != 0 {
		t.Fatalf("expected no unknown paths after fresh run, got %v", rel)
	}
}

func TestHandleUnknowns_DocsAgentLayerOrphan_DetectedAndDeleted(t *testing.T) {
	root := t.TempDir()
	// Seed the repo so all template files are present.
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	seedWorkflowBundleForTest(t, root)
	// Create an orphan file in docs/agent-layer/ that has no template.
	orphanPath := filepath.Join(root, "docs", "agent-layer", "CUSTOM.md")
	if err := os.WriteFile(orphanPath, []byte("custom"), 0o600); err != nil {
		t.Fatalf("write orphan: %v", err)
	}

	var promptedPaths []string
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			DeleteUnknownAllFunc: func(paths []string) (bool, error) {
				promptedPaths = paths
				return true, nil
			},
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if len(promptedPaths) != 1 {
		t.Fatalf("expected 1 prompted path, got %v", promptedPaths)
	}
	if promptedPaths[0] != filepath.ToSlash(filepath.Join("docs", "agent-layer", "CUSTOM.md")) {
		t.Fatalf("unexpected prompted path: %s", promptedPaths[0])
	}
	if _, err := os.Stat(orphanPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected orphan to be deleted, got %v", err)
	}
}

func TestScanUnknowns_DocsAgentLayerOrphan_Detected(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	seedWorkflowBundleForTest(t, root)
	orphanPath := filepath.Join(root, "docs", "agent-layer", "ORPHAN.md")
	if err := os.WriteFile(orphanPath, []byte("orphan"), 0o600); err != nil {
		t.Fatalf("write orphan: %v", err)
	}

	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	rel := inst.relativePathList(inst.unknowns)
	if len(rel) != 1 {
		t.Fatalf("expected 1 unknown, got %v", rel)
	}
	expected := filepath.ToSlash(filepath.Join("docs", "agent-layer", "ORPHAN.md"))
	if rel[0] != expected {
		t.Fatalf("expected %s, got %s", expected, rel[0])
	}
}

func TestBuildKnownPaths_IncludesDocsAgentLayerTemplateFiles(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	seedWorkflowBundleForTest(t, root)
	inst := newInstaller(root, RealSystem{})
	known, err := inst.buildKnownPaths()
	if err != nil {
		t.Fatalf("buildKnownPaths: %v", err)
	}
	// The docs/agent-layer/ directory itself should be known.
	docsDir := filepath.Clean(filepath.Join(root, "docs", "agent-layer"))
	if _, ok := known[docsDir]; !ok {
		t.Fatalf("expected docs/agent-layer directory to be known")
	}
	// At least one template file should exist as a known path under docs/agent-layer/.
	found := false
	for path := range known {
		if len(path) > len(docsDir) && path[:len(docsDir)] == docsDir {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected at least one known path under docs/agent-layer/")
	}
}

// setupTmpAndOtherUnknowns creates two unknown files: one inside
// .agent-layer/tmp/ and one elsewhere under .agent-layer/. Returns the
// installer (with root, overwrite, and sys set) along with the absolute paths
// of each unknown.
func setupTmpAndOtherUnknowns(t *testing.T) (inst *installer, tmpFile, otherFile string) {
	t.Helper()
	root := t.TempDir()
	tmpDir := filepath.Join(root, ".agent-layer", "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatalf("mkdir tmp: %v", err)
	}
	tmpFile = filepath.Join(tmpDir, "scratch.log")
	if err := os.WriteFile(tmpFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write tmp file: %v", err)
	}
	otherFile = filepath.Join(root, ".agent-layer", "stray.txt")
	if err := os.WriteFile(otherFile, []byte("y"), 0o600); err != nil {
		t.Fatalf("write other file: %v", err)
	}
	inst = &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
	}
	return inst, tmpFile, otherFile
}

func TestHandleUnknowns_DeleteAll_DoesNotBypassTmpGuard(t *testing.T) {
	// "Delete all" must not delete tmp content. Tmp deletion is destructive
	// and irreversible (snapshots do not capture tmp); routing tmp through
	// the bulk path would let a single confirmation wipe in-progress agent
	// work. The grouped tmp prompt must always fire so tmp deletion gets its
	// own destructive confirmation regardless of what the user picked at the
	// top level.
	inst, tmpFile, otherFile := setupTmpAndOtherUnknowns(t)
	tmpPromptCalls := 0
	inst.prompter = &PromptFuncs{
		DeleteUnknownAllFunc: func([]string) (bool, error) { return true, nil },
		DeleteUnknownTmpAllFunc: func([]string) (bool, error) {
			tmpPromptCalls++
			return false, nil
		},
		DeleteUnknownFunc: func(string) (bool, error) {
			t.Fatal("per-file prompt should not fire after user chose delete-all")
			return false, nil
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if tmpPromptCalls != 1 {
		t.Fatalf("tmp grouped prompt should fire exactly once after delete-all, got %d", tmpPromptCalls)
	}
	if _, err := os.Stat(tmpFile); err != nil {
		t.Fatalf("tmp file must survive delete-all when grouped prompt declines, got %v", err)
	}
	if _, err := os.Stat(otherFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("non-tmp file should be deleted by delete-all, stat err=%v", err)
	}
}

func TestHandleUnknowns_TmpGroupedPrompt_DeletesAllTmp(t *testing.T) {
	inst, tmpFile, otherFile := setupTmpAndOtherUnknowns(t)

	tmpPromptCalls := 0
	perFileCalls := 0
	var perFilePaths []string
	inst.prompter = &PromptFuncs{
		DeleteUnknownAllFunc: func([]string) (bool, error) { return false, nil },
		DeleteUnknownTmpAllFunc: func(paths []string) (bool, error) {
			tmpPromptCalls++
			if len(paths) != 1 {
				t.Fatalf("expected 1 tmp path, got %v", paths)
			}
			return true, nil
		},
		DeleteUnknownFunc: func(path string) (bool, error) {
			perFileCalls++
			perFilePaths = append(perFilePaths, path)
			return false, nil
		},
	}

	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if tmpPromptCalls != 1 {
		t.Fatalf("tmp grouped prompt called %d times, want 1", tmpPromptCalls)
	}
	if perFileCalls != 1 || len(perFilePaths) != 1 {
		t.Fatalf("per-file prompt should fire once for the non-tmp unknown, got %d calls (paths=%v)", perFileCalls, perFilePaths)
	}
	if _, err := os.Stat(tmpFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tmp file to be deleted, stat err=%v", err)
	}
	// Non-tmp file is preserved because per-file callback returned false.
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatalf("expected non-tmp unknown to survive, got %v", err)
	}
}

func TestHandleUnknowns_TmpGroupedPrompt_DeclinedKeepsTmp(t *testing.T) {
	inst, tmpFile, _ := setupTmpAndOtherUnknowns(t)

	inst.prompter = &PromptFuncs{
		DeleteUnknownAllFunc:    func([]string) (bool, error) { return false, nil },
		DeleteUnknownTmpAllFunc: func([]string) (bool, error) { return false, nil },
		DeleteUnknownFunc:       func(string) (bool, error) { return false, nil },
	}

	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if _, err := os.Stat(tmpFile); err != nil {
		t.Fatalf("expected tmp file to be preserved when group prompt declined, got %v", err)
	}
}

func TestHandleUnknowns_NoTmpFiles_TmpPromptNotCalled(t *testing.T) {
	inst, _ := setupUnknownFile(t)
	tmpCalled := false
	inst.prompter = &PromptFuncs{
		DeleteUnknownAllFunc: func([]string) (bool, error) { return false, nil },
		DeleteUnknownTmpAllFunc: func([]string) (bool, error) {
			tmpCalled = true
			return false, nil
		},
		DeleteUnknownFunc: func(string) (bool, error) { return false, nil },
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if tmpCalled {
		t.Fatalf("tmp grouped prompt should be skipped when no tmp unknowns are present")
	}
}

func TestHandleUnknowns_OnlyTmpFiles_NoPerFileLoop(t *testing.T) {
	root := t.TempDir()
	tmpDir := filepath.Join(root, ".agent-layer", "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, name := range []string{"a.log", "b.log", "c.log"} {
		if err := os.WriteFile(filepath.Join(tmpDir, name), []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	perFileCalls := 0
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			DeleteUnknownAllFunc:    func([]string) (bool, error) { return false, nil },
			DeleteUnknownTmpAllFunc: func([]string) (bool, error) { return true, nil },
			DeleteUnknownFunc: func(string) (bool, error) {
				perFileCalls++
				return false, nil
			},
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if perFileCalls != 0 {
		t.Fatalf("per-file prompt should not fire when only tmp unknowns are present, got %d calls", perFileCalls)
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("readdir tmp: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected tmp dir to be empty after grouped delete, found %d entries", len(entries))
	}
}

func TestHandleUnknowns_TopLevelSummaryCollapsesTmp(t *testing.T) {
	root := t.TempDir()
	tmpDir := filepath.Join(root, ".agent-layer", "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatalf("mkdir tmp: %v", err)
	}
	for _, name := range []string{"one.log", "two.log"} {
		if err := os.WriteFile(filepath.Join(tmpDir, name), []byte("x"), 0o600); err != nil {
			t.Fatalf("write tmp file: %v", err)
		}
	}
	otherFile := filepath.Join(root, ".agent-layer", "stray.txt")
	if err := os.WriteFile(otherFile, []byte("y"), 0o600); err != nil {
		t.Fatalf("write other: %v", err)
	}

	var captured []string
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			DeleteUnknownAllFunc: func(paths []string) (bool, error) {
				captured = paths
				return true, nil
			},
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}

	wantSummary := filepath.Join(".agent-layer", "tmp") + string(os.PathSeparator) + " (2 files)"
	wantOther := filepath.Join(".agent-layer", "stray.txt")
	if len(captured) != 2 {
		t.Fatalf("expected 2 summary entries (1 collapsed tmp + 1 stray), got %v", captured)
	}
	foundSummary, foundOther := false, false
	for _, entry := range captured {
		if entry == wantSummary {
			foundSummary = true
		}
		if entry == wantOther {
			foundOther = true
		}
	}
	if !foundSummary {
		t.Fatalf("expected collapsed tmp summary %q in %v", wantSummary, captured)
	}
	if !foundOther {
		t.Fatalf("expected non-tmp entry %q in %v", wantOther, captured)
	}
}

func TestHandleUnknowns_TmpFallback_PromptFuncsWithoutTmpAllFuncPreservesTmp(t *testing.T) {
	// A caller may construct PromptFuncs without wiring DeleteUnknownTmpAllFunc.
	// In that case handleTmpUnknowns must preserve
	// tmp content rather than surfacing the "prompt required" error or
	// silently routing tmp through the per-file path: the destructive
	// double-confirm exists only in the grouped path, and routing tmp
	// elsewhere would bypass it.
	inst, tmpFile, otherFile := setupTmpAndOtherUnknowns(t)
	var perFilePaths []string
	inst.prompter = &PromptFuncs{
		DeleteUnknownAllFunc: func([]string) (bool, error) { return false, nil },
		DeleteUnknownFunc: func(path string) (bool, error) {
			perFilePaths = append(perFilePaths, path)
			return true, nil
		},
		// DeleteUnknownTmpAllFunc intentionally left nil.
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if len(perFilePaths) != 1 {
		t.Fatalf("expected per-file prompt only for non-tmp unknown when tmp grouped callback is unwired, got %v", perFilePaths)
	}
	if _, err := os.Stat(tmpFile); err != nil {
		t.Fatalf("tmp file must be preserved when grouped tmp callback is unwired, stat err=%v", err)
	}
	if _, err := os.Stat(otherFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected non-tmp file to be deleted, stat err=%v", err)
	}
}

// TestBuildKnownPaths_PreservesImportedSkillState proves upgrade never
// classifies Git-backed skill import state as deletable unknown content. The
// lockfile, the tier root, and every nested imported resource must be known,
// including hidden files that arrive with an upstream skill.
func TestBuildKnownPaths_PreservesImportedSkillState(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	lockPath := filepath.Join(root, ".agent-layer", "skills.lock.json")
	if err := os.WriteFile(lockPath, []byte(`{"version":1,"skills":[]}`), 0o600); err != nil {
		t.Fatalf("write skills lock: %v", err)
	}
	nested := filepath.Join(root, ".agent-layer", "skills-imported", "alpha", "scripts")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("mkdir imported skill: %v", err)
	}
	resources := []string{
		filepath.Join(root, ".agent-layer", "skills-imported", "alpha", "SKILL.md"),
		filepath.Join(root, ".agent-layer", "skills-imported", "alpha", ".hidden"),
		filepath.Join(nested, "run.sh"),
	}
	for _, path := range resources {
		if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	inst := newInstaller(root, RealSystem{})
	known, err := inst.buildKnownPaths()
	if err != nil {
		t.Fatalf("buildKnownPaths: %v", err)
	}
	for _, path := range append(resources, lockPath, filepath.Join(root, ".agent-layer", "skills-imported")) {
		if _, ok := known[filepath.Clean(path)]; !ok {
			t.Fatalf("expected %s to be a known Agent Layer path", path)
		}
	}

	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	if rel := inst.relativePathList(inst.unknowns); len(rel) != 0 {
		t.Fatalf("imported skill state was classified as unknown: %v", rel)
	}
}

func TestScanUnknowns_WizardBackupsArePreserved(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"config.toml.bak", ".env.bak", "state/wizard-backups/config.toml.bak", "state/wizard-backups/.env.bak.legacy-1"} {
		path := filepath.Join(root, ".agent-layer", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("recovery"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatal(err)
	}
	if paths := inst.relativePathList(inst.unknowns); len(paths) != 0 {
		t.Fatalf("backups offered for deletion: %v", paths)
	}
}

type midScanKeepListSystem struct {
	System
	scanRoot  string
	keepPath  string
	content   []byte
	written   bool
	keepReads int
}

func (s *midScanKeepListSystem) ReadFile(name string) ([]byte, error) {
	if filepath.Clean(name) == filepath.Clean(s.keepPath) {
		s.keepReads++
	}
	return s.System.ReadFile(name)
}

func (s *midScanKeepListSystem) WalkDir(root string, fn fs.WalkDirFunc) error {
	if !s.written && filepath.Clean(root) == filepath.Clean(s.scanRoot) {
		s.written = true
		if err := os.WriteFile(s.keepPath, s.content, 0o600); err != nil {
			return err
		}
	}
	return s.System.WalkDir(root, fn)
}

func TestHandleUnknowns_MidScanKeepListProtectsUnknowns(t *testing.T) {
	for _, tc := range []struct {
		name           string
		policy         ApplyPolicy
		deleteUnkept   bool
		interactiveTmp bool
	}{
		{
			name:   "non-interactive tmp deletions",
			policy: ApplyPolicy{NonInteractive: true, ApplyTmpDeletions: true},
		},
		{
			name:         "non-interactive all deletions",
			policy:       ApplyPolicy{NonInteractive: true, ApplyDeletions: true, ApplyTmpDeletions: true},
			deleteUnkept: true,
		},
		{
			name:           "interactive tmp-only prompt",
			policy:         ApplyPolicy{ApplyTmpDeletions: true},
			interactiveTmp: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, tmpFile, otherFile := setupTmpAndOtherUnknowns(t)
			unkeptFile := filepath.Join(inst.root, ".agent-layer", "unkept.txt")
			if err := os.WriteFile(unkeptFile, []byte("delete me\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			inst.policy = tc.policy
			midSys := &midScanKeepListSystem{
				System:   RealSystem{},
				scanRoot: filepath.Join(inst.root, ".agent-layer"),
				keepPath: inst.upgradeKeepListPath(),
				content:  []byte(".agent-layer/tmp\n" + filepath.ToSlash(inst.relativePath(otherFile)) + "\n"),
			}
			inst.sys = midSys
			if tc.interactiveTmp {
				inst.prompter = &PromptFuncs{
					DeleteUnknownTmpAllFunc: func(paths []string) (bool, error) {
						t.Fatalf("kept tmp paths must not be prompted: %v", paths)
						return true, nil
					},
				}
			}
			if err := inst.handleUnknowns(); err != nil {
				t.Fatalf("handleUnknowns: %v", err)
			}
			if !midSys.written || midSys.keepReads < 2 {
				t.Fatalf("expected mid-scan write and post-scan keep-list reload, got written=%v reads=%d", midSys.written, midSys.keepReads)
			}
			for _, keptPath := range []string{tmpFile, otherFile} {
				if _, err := os.Stat(keptPath); err != nil {
					t.Fatalf("mid-scan kept path %s was removed: %v", keptPath, err)
				}
			}
			_, err := os.Stat(unkeptFile)
			if tc.deleteUnkept && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected unkept file %s to be deleted, stat err=%v", unkeptFile, err)
			}
			if !tc.deleteUnkept && err != nil {
				t.Fatalf("expected unkept file %s to remain, stat err=%v", unkeptFile, err)
			}
		})
	}
}

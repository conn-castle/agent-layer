package install

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestScanUnknowns_UpgradeKeepListSuppressesFilesAndDirectories(t *testing.T) {
	root := t.TempDir()
	paths := []string{
		filepath.Join(root, ".agent-layer", "local", "nested.txt"),
		filepath.Join(root, "docs", "agent-layer", "NOTES.md"),
		filepath.Join(root, ".agent-layer", "unknown.txt"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("local\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	keepPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.WriteFile(keepPath, []byte("# intentional local content\n.agent-layer/local/\ndocs/agent-layer/NOTES.md\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	if got, want := inst.relativePathList(inst.unknowns), []string{".agent-layer/unknown.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unknowns = %v, want %v", got, want)
	}
}

func TestUpgradePathIsKept_ExactAndSubtreeNotAncestors(t *testing.T) {
	kept := upgradeKeepList{".agent-layer/local/keep.txt": {}}
	if !upgradePathIsKept(".agent-layer/local/keep.txt", kept) {
		t.Fatal("exact keep path should be kept")
	}
	if upgradePathIsKept(".agent-layer/local", kept) {
		t.Fatal("ancestor of a kept file must not be treated as kept")
	}
	if upgradePathIsKept(".agent-layer/local/delete.txt", kept) {
		t.Fatal("sibling of a kept file must not be treated as kept")
	}
	if !upgradePathHasKeptDescendant(".agent-layer/local", kept) {
		t.Fatal("parent of a kept file should be treated as a keep ancestor")
	}
	if upgradePathHasKeptDescendant(".agent-layer/other", kept) {
		t.Fatal("unrelated directory should not be a keep ancestor")
	}
	dirKept := upgradeKeepList{".agent-layer/local": {}}
	if !upgradePathIsKept(".agent-layer/local/delete.txt", dirKept) {
		t.Fatal("path under a kept directory should be kept")
	}
}

func TestScanUnknowns_NestedKeptFileProtectsUnknownParentDirectory(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, ".agent-layer", "local", "nested.txt")
	if err := os.MkdirAll(filepath.Dir(nested), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(nested, []byte("local\n"), 0o600); err != nil {
		t.Fatalf("write nested file: %v", err)
	}
	keepPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.WriteFile(keepPath, []byte(".agent-layer/local/nested.txt\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	if got := inst.relativePathList(inst.unknowns); len(got) != 0 {
		t.Fatalf("unknowns = %v, want parent directory protected by nested keep entry", got)
	}
}

func TestScanUnknowns_NestedKeptFileDoesNotSuppressSiblingUnknowns(t *testing.T) {
	root := t.TempDir()
	keepFile := filepath.Join(root, ".agent-layer", "local", "keep.txt")
	deleteFile := filepath.Join(root, ".agent-layer", "local", "delete.txt")
	siblingDirFile := filepath.Join(root, ".agent-layer", "local", "other", "nested.txt")
	for _, path := range []string{keepFile, deleteFile, siblingDirFile} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("local\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	keepPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.WriteFile(keepPath, []byte(".agent-layer/local/keep.txt\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	if got, want := inst.relativePathList(inst.unknowns), []string{".agent-layer/local/delete.txt", ".agent-layer/local/other"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unknowns = %v, want %v", got, want)
	}
}

func TestHandleUnknowns_NestedKeptFileCannotBeDeletedWithParent(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, ".agent-layer", "local", "nested.txt")
	if err := os.MkdirAll(filepath.Dir(nested), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(nested, []byte("local\n"), 0o600); err != nil {
		t.Fatalf("write nested file: %v", err)
	}
	keepPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.WriteFile(keepPath, []byte(".agent-layer/local/nested.txt\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			SelectUnknownsToKeepFunc: func([]string) ([]string, error) {
				t.Fatal("protected parent should not be offered for keeping")
				return nil, nil
			},
			DeleteUnknownAllFunc: func([]string) (bool, error) {
				t.Fatal("protected parent should not be offered for deletion")
				return true, nil
			},
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if _, err := os.Stat(nested); err != nil {
		t.Fatalf("nested kept file was removed with its parent: %v", err)
	}
}

func TestHandleUnknowns_DeletesSiblingOfNestedKeptFile(t *testing.T) {
	root := t.TempDir()
	keepFile := filepath.Join(root, ".agent-layer", "local", "keep.txt")
	deleteFile := filepath.Join(root, ".agent-layer", "local", "delete.txt")
	for _, path := range []string{keepFile, deleteFile} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("local\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	keepPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.WriteFile(keepPath, []byte(".agent-layer/local/keep.txt\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	var deletionPaths []string
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			SelectUnknownsToKeepFunc: func(paths []string) ([]string, error) {
				if want := []string{".agent-layer/local/delete.txt", ".agent-layer/tmp"}; !reflect.DeepEqual(paths, want) {
					t.Fatalf("keep options = %v, want %v", paths, want)
				}
				return nil, nil
			},
			DeleteUnknownAllFunc: func(paths []string) (bool, error) {
				deletionPaths = append([]string(nil), paths...)
				return true, nil
			},
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if want := []string{".agent-layer/local/delete.txt"}; !reflect.DeepEqual(deletionPaths, want) {
		t.Fatalf("deletion paths = %v, want %v", deletionPaths, want)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("kept file was removed: %v", err)
	}
	if _, err := os.Stat(deleteFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sibling unknown should have been deleted, stat error = %v", err)
	}
}

func TestHandleUnknowns_SelectsKeepPathsThenUsesExistingDeletionFlow(t *testing.T) {
	root := t.TempDir()
	keptPath := filepath.Join(root, ".agent-layer", "keep-me.txt")
	remainingPath := filepath.Join(root, "docs", "agent-layer", "review-me.md")
	for _, path := range []string{keptPath, remainingPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("local\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	keepListPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.WriteFile(keepListPath, []byte("# keep local upgrade intent\n.agent-layer/temporarily-missing\n"), 0o600); err != nil {
		t.Fatalf("seed keep list: %v", err)
	}

	var offered, deletionPaths []string
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			SelectUnknownsToKeepFunc: func(paths []string) ([]string, error) {
				offered = append([]string(nil), paths...)
				return []string{".agent-layer/keep-me.txt"}, nil
			},
			DeleteUnknownAllFunc: func(paths []string) (bool, error) {
				deletionPaths = append([]string(nil), paths...)
				return false, nil
			},
			DeleteUnknownFunc: func(string) (bool, error) { return false, nil },
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if want := []string{".agent-layer/keep-me.txt", "docs/agent-layer/review-me.md", ".agent-layer/tmp"}; !reflect.DeepEqual(offered, want) {
		t.Fatalf("keep options = %v, want %v", offered, want)
	}
	if want := []string{"docs/agent-layer/review-me.md"}; !reflect.DeepEqual(deletionPaths, want) {
		t.Fatalf("deletion paths = %v, want %v", deletionPaths, want)
	}
	data, err := os.ReadFile(keepListPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read keep list: %v", err)
	}
	if got, want := string(data), "# keep local upgrade intent\n.agent-layer/temporarily-missing\n.agent-layer/keep-me.txt\n"; got != want {
		t.Fatalf("keep list = %q, want %q", got, want)
	}
}

func TestHandleUnknowns_RereadsKeepListEditedDuringPrompt(t *testing.T) {
	root := t.TempDir()
	editedPath := filepath.Join(root, ".agent-layer", "edited.txt")
	selectedPath := filepath.Join(root, ".agent-layer", "selected.txt")
	remainingPath := filepath.Join(root, "docs", "agent-layer", "review-me.md")
	for _, path := range []string{editedPath, selectedPath, remainingPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("local\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	keepListPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)

	var deletionPaths []string
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			SelectUnknownsToKeepFunc: func([]string) ([]string, error) {
				// Simulate a hand edit while the prompt is open, including the path
				// the user then selects.
				if err := os.WriteFile(keepListPath, []byte(".agent-layer/edited.txt\n.agent-layer/selected.txt\n"), 0o600); err != nil {
					return nil, err
				}
				return []string{".agent-layer/selected.txt"}, nil
			},
			DeleteUnknownAllFunc: func(paths []string) (bool, error) {
				deletionPaths = append([]string(nil), paths...)
				return false, nil
			},
			DeleteUnknownFunc: func(string) (bool, error) { return false, nil },
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if want := []string{"docs/agent-layer/review-me.md"}; !reflect.DeepEqual(deletionPaths, want) {
		t.Fatalf("deletion paths = %v, want %v", deletionPaths, want)
	}
	data, err := os.ReadFile(keepListPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read keep list: %v", err)
	}
	if got, want := string(data), ".agent-layer/edited.txt\n.agent-layer/selected.txt\n"; got != want {
		t.Fatalf("keep list = %q, want %q", got, want)
	}
}

func TestHandleUnknowns_RereadsKeepListEditedDuringPromptWithoutSelection(t *testing.T) {
	root := t.TempDir()
	editedPath := filepath.Join(root, ".agent-layer", "edited.txt")
	remainingPath := filepath.Join(root, "docs", "agent-layer", "review-me.md")
	for _, path := range []string{editedPath, remainingPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("local\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	keepListPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)

	var deletionPaths []string
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			SelectUnknownsToKeepFunc: func([]string) ([]string, error) {
				if err := os.WriteFile(keepListPath, []byte(".agent-layer/edited.txt\n"), 0o600); err != nil {
					return nil, err
				}
				return nil, nil
			},
			DeleteUnknownAllFunc: func(paths []string) (bool, error) {
				deletionPaths = append([]string(nil), paths...)
				return false, nil
			},
			DeleteUnknownFunc: func(string) (bool, error) { return false, nil },
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if want := []string{"docs/agent-layer/review-me.md"}; !reflect.DeepEqual(deletionPaths, want) {
		t.Fatalf("deletion paths = %v, want %v", deletionPaths, want)
	}
}

func TestHandleUnknowns_NoSelectionDoesNotCreateKeepList(t *testing.T) {
	inst, _ := setupUnknownFile(t)
	inst.prompter = &PromptFuncs{
		SelectUnknownsToKeepFunc: func([]string) ([]string, error) { return nil, nil },
		DeleteUnknownAllFunc:     func([]string) (bool, error) { return false, nil },
		DeleteUnknownFunc:        func(string) (bool, error) { return false, nil },
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if _, err := os.Stat(filepath.Join(inst.root, ".agent-layer", upgradeKeepListFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("keep list should not exist, stat error = %v", err)
	}
}

func TestHandleUnknowns_AllPathsAlreadyKeptDoesNotPrompt(t *testing.T) {
	root := t.TempDir()
	unknownPath := filepath.Join(root, "docs", "agent-layer", "NOTES.md")
	if err := os.MkdirAll(filepath.Dir(unknownPath), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(unknownPath, []byte("local\n"), 0o600); err != nil {
		t.Fatalf("write unknown: %v", err)
	}
	keepPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.MkdirAll(filepath.Dir(keepPath), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	if err := os.WriteFile(keepPath, []byte("docs/agent-layer/NOTES.md\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			SelectUnknownsToKeepFunc: func([]string) ([]string, error) {
				t.Fatal("keep selection should not be prompted")
				return nil, nil
			},
			DeleteUnknownAllFunc: func([]string) (bool, error) {
				t.Fatal("bulk deletion should not be prompted")
				return false, nil
			},
			DeleteUnknownFunc: func(string) (bool, error) {
				t.Fatal("per-path deletion should not be prompted")
				return false, nil
			},
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
}

func TestLoadUpgradeKeepList_RejectsInvalidPaths(t *testing.T) {
	tests := []string{"../outside\n", "README.md\n", ".agent-layer/tmp/run.log\n", ".agent-layer/upgrade-keep-list\n"}
	for _, content := range tests {
		t.Run(strings.TrimSpace(content), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatalf("write keep list: %v", err)
			}
			inst := &installer{root: root, sys: RealSystem{}}
			if _, err := inst.loadUpgradeKeepList(); err == nil || !strings.Contains(err.Error(), "line 1") {
				t.Fatalf("loadUpgradeKeepList error = %v", err)
			}
		})
	}
}

func TestLoadUpgradeKeepList_AcceptsTmpDirectory(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(".agent-layer/tmp/\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}
	inst := &installer{root: root, sys: RealSystem{}}
	kept, err := inst.loadUpgradeKeepList()
	if err != nil {
		t.Fatalf("loadUpgradeKeepList: %v", err)
	}
	if !upgradePathIsKept(".agent-layer/tmp/run.log", kept) {
		t.Fatal("kept .agent-layer/tmp should retain files under tmp")
	}
}

func TestScanUnknowns_KeptTmpDirectorySuppressesTmpUnknowns(t *testing.T) {
	root := t.TempDir()
	tmpFile := filepath.Join(root, ".agent-layer", "tmp", "scratch.log")
	otherFile := filepath.Join(root, ".agent-layer", "unknown.txt")
	for _, path := range []string{tmpFile, otherFile} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("local\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	keepPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.WriteFile(keepPath, []byte(".agent-layer/tmp\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	inst := newInstaller(root, RealSystem{})
	if err := inst.scanUnknowns(); err != nil {
		t.Fatalf("scanUnknowns: %v", err)
	}
	if got, want := inst.relativePathList(inst.unknowns), []string{".agent-layer/unknown.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unknowns = %v, want %v", got, want)
	}
}

func TestHandleUnknowns_KeptTmpDirectoryAndNoOtherUnknownsDoesNotPrompt(t *testing.T) {
	root := t.TempDir()
	tmpFile := filepath.Join(root, ".agent-layer", "tmp", "scratch.log")
	if err := os.MkdirAll(filepath.Dir(tmpFile), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(tmpFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write tmp file: %v", err)
	}
	keepPath := filepath.Join(root, ".agent-layer", upgradeKeepListFileName)
	if err := os.WriteFile(keepPath, []byte(".agent-layer/tmp\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			SelectUnknownsToKeepFunc: func([]string) ([]string, error) {
				t.Fatal("keep selection should not be prompted when tmp is already kept")
				return nil, nil
			},
			DeleteUnknownAllFunc: func([]string) (bool, error) {
				t.Fatal("bulk deletion should not be prompted when tmp is already kept")
				return false, nil
			},
			DeleteUnknownTmpAllFunc: func([]string) (bool, error) {
				t.Fatal("tmp deletion should not be prompted when tmp is already kept")
				return true, nil
			},
			DeleteUnknownFunc: func(string) (bool, error) {
				t.Fatal("per-path deletion should not be prompted when tmp is already kept")
				return false, nil
			},
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if _, err := os.Stat(tmpFile); err != nil {
		t.Fatalf("kept tmp file was removed: %v", err)
	}
}

func TestHandleUnknowns_KeptTmpDirectorySkipsTmpPrompt(t *testing.T) {
	inst, tmpFile, otherFile := setupTmpAndOtherUnknowns(t)
	keepPath := filepath.Join(inst.root, ".agent-layer", upgradeKeepListFileName)
	if err := os.WriteFile(keepPath, []byte(".agent-layer/tmp\n"), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	var keepOptions []string
	inst.prompter = &PromptFuncs{
		SelectUnknownsToKeepFunc: func(paths []string) ([]string, error) {
			keepOptions = append([]string(nil), paths...)
			return nil, nil
		},
		DeleteUnknownAllFunc: func([]string) (bool, error) { return false, nil },
		DeleteUnknownTmpAllFunc: func([]string) (bool, error) {
			t.Fatal("kept tmp directory should not prompt for tmp deletion")
			return true, nil
		},
		DeleteUnknownFunc: func(string) (bool, error) { return false, nil },
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if want := []string{".agent-layer/stray.txt"}; !reflect.DeepEqual(keepOptions, want) {
		t.Fatalf("keep options = %v, want %v", keepOptions, want)
	}
	if _, err := os.Stat(tmpFile); err != nil {
		t.Fatalf("kept tmp file was removed: %v", err)
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatalf("non-tmp unknown should remain when deletion is declined: %v", err)
	}
}

func TestHandleUnknowns_KeepListOffersTmpLastEvenWhenAlphabeticallyEarlier(t *testing.T) {
	root := t.TempDir()
	zzz := filepath.Join(root, ".agent-layer", "zzz.txt")
	if err := os.MkdirAll(filepath.Dir(zzz), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(zzz, []byte("local\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	var keepOptions []string
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			SelectUnknownsToKeepFunc: func(paths []string) ([]string, error) {
				keepOptions = append([]string(nil), paths...)
				return nil, nil
			},
			DeleteUnknownAllFunc: func([]string) (bool, error) { return false, nil },
			DeleteUnknownFunc:    func(string) (bool, error) { return false, nil },
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if want := []string{".agent-layer/zzz.txt", ".agent-layer/tmp"}; !reflect.DeepEqual(keepOptions, want) {
		t.Fatalf("keep options = %v, want tmp last, even though it sorts before zzz.txt", keepOptions)
	}
}

func TestHandleUnknowns_SelectingTmpKeepPathSkipsTmpPrompt(t *testing.T) {
	inst, tmpFile, otherFile := setupTmpAndOtherUnknowns(t)

	var keepOptions []string
	inst.prompter = &PromptFuncs{
		SelectUnknownsToKeepFunc: func(paths []string) ([]string, error) {
			keepOptions = append([]string(nil), paths...)
			return []string{".agent-layer/tmp"}, nil
		},
		DeleteUnknownAllFunc: func([]string) (bool, error) { return false, nil },
		DeleteUnknownTmpAllFunc: func([]string) (bool, error) {
			t.Fatal("selecting .agent-layer/tmp should skip the tmp deletion prompt")
			return true, nil
		},
		DeleteUnknownFunc: func(string) (bool, error) { return false, nil },
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if want := []string{".agent-layer/stray.txt", ".agent-layer/tmp"}; !reflect.DeepEqual(keepOptions, want) {
		t.Fatalf("keep options = %v, want %v", keepOptions, want)
	}
	if _, err := os.Stat(tmpFile); err != nil {
		t.Fatalf("tmp file was removed after keeping .agent-layer/tmp: %v", err)
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatalf("non-tmp unknown should remain when deletion is declined: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(inst.root, ".agent-layer", upgradeKeepListFileName)) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read keep list: %v", err)
	}
	if got, want := string(data), ".agent-layer/tmp\n"; got != want {
		t.Fatalf("keep list = %q, want %q", got, want)
	}
}

func TestHandleUnknowns_OnlyTmpFiles_OffersTmpDirectoryForKeepList(t *testing.T) {
	root := t.TempDir()
	tmpFile := filepath.Join(root, ".agent-layer", "tmp", "scratch.log")
	if err := os.MkdirAll(filepath.Dir(tmpFile), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(tmpFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write tmp file: %v", err)
	}

	var keepOptions []string
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		discovery: newTemplateDiscovery(root, RealSystem{}),
		prompter: &PromptFuncs{
			SelectUnknownsToKeepFunc: func(paths []string) ([]string, error) {
				keepOptions = append([]string(nil), paths...)
				return []string{".agent-layer/tmp"}, nil
			},
			DeleteUnknownAllFunc: func([]string) (bool, error) {
				t.Fatal("non-tmp deletion should not run when only tmp is present and kept")
				return false, nil
			},
			DeleteUnknownTmpAllFunc: func([]string) (bool, error) {
				t.Fatal("keeping .agent-layer/tmp should skip the tmp deletion prompt")
				return true, nil
			},
			DeleteUnknownFunc: func(string) (bool, error) {
				t.Fatal("per-file deletion should not run when only tmp is present and kept")
				return false, nil
			},
		},
	}
	if err := inst.handleUnknowns(); err != nil {
		t.Fatalf("handleUnknowns: %v", err)
	}
	if want := []string{".agent-layer/tmp"}; !reflect.DeepEqual(keepOptions, want) {
		t.Fatalf("keep options = %v, want %v", keepOptions, want)
	}
	if _, err := os.Stat(tmpFile); err != nil {
		t.Fatalf("tmp file was removed: %v", err)
	}
}

func TestFilterKeptUpgradeChanges_DoesNotDropSiblingsOfKeptFiles(t *testing.T) {
	kept := upgradeKeepList{".agent-layer/skills/local-skill/SKILL.md": {}}
	changes := []upgradeChangeWithTemplate{
		{path: ".agent-layer/skills/local-skill/SKILL.md"},
		{path: ".agent-layer/skills/other-skill/SKILL.md"},
	}
	got := filterKeptUpgradeChanges(changes, kept)
	if len(got) != 1 || got[0].path != ".agent-layer/skills/other-skill/SKILL.md" {
		t.Fatalf("filtered changes = %+v, want sibling orphan retained", got)
	}
}

func TestBuildUpgradePlan_SuppressesKeptOrphans(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	seedWorkflowBundleForTest(t, root)
	keptFiles := []string{
		filepath.Join(root, ".agent-layer", "skills", "local-skill", "SKILL.md"),
		filepath.Join(root, "docs", "agent-layer", "NOTES.md"),
	}
	for _, path := range keptFiles {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("local\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	keepData := ".agent-layer/skills/local-skill\ndocs/agent-layer/NOTES.md\n"
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", upgradeKeepListFileName), []byte(keepData), 0o600); err != nil {
		t.Fatalf("write keep list: %v", err)
	}

	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{System: RealSystem{}})
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}
	for _, change := range plan.TemplateRemovalsOrOrphans {
		if change.Path == ".agent-layer/skills/local-skill" || change.Path == ".agent-layer/skills/local-skill/SKILL.md" || change.Path == "docs/agent-layer/NOTES.md" {
			t.Fatalf("kept path still appeared in plan: %s", change.Path)
		}
	}
}

package install

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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

	inst := &installer{root: root, sys: sys}
	err := inst.scanUnknowns()
	require.ErrorIs(t, err, statBoom)
	require.ErrorContains(t, err, "failed to stat")
	require.ErrorContains(t, err, firstRoot)
}

func TestScanUnknowns(t *testing.T) {
	for _, tc := range []struct {
		name            string
		install, bundle bool // seed a fresh install, optionally with the workflow bundle
		files           []string
		keepList        string
		want            []string // in scan order
	}{
		{name: "legacy statusline source is known", files: []string{".agent-layer/statusline.sh"}},
		// Deleting a held sync lock lets a concurrent sync acquire a fresh flock.
		{name: "sync lock is known", files: []string{".agent-layer/" + projectlock.FileName}},
		{name: "wizard backups are preserved", files: []string{
			".agent-layer/config.toml.bak", ".agent-layer/.env.bak",
			".agent-layer/state/wizard-backups/config.toml.bak", ".agent-layer/state/wizard-backups/.env.bak.legacy-1",
		}},
		{name: "fresh run has no unknowns", install: true},
		{name: "dispatch runtime state is known", install: true, files: []string{".agent-layer/state/dispatch/tiny-round-capacitor.json"}},
		{name: "docs orphan detected", install: true, bundle: true, files: []string{"docs/agent-layer/ORPHAN.md"}, want: []string{"docs/agent-layer/ORPHAN.md"}},
		{
			// Keeping a nested path makes the walk descend into "a" before visiting
			// "a.txt", so walk order differs from relative-path order.
			name:     "sorted by relative path",
			files:    []string{".agent-layer/a.txt", ".agent-layer/a/keep.txt", ".agent-layer/a/x.txt"},
			keepList: ".agent-layer/a/keep.txt\n",
			want:     []string{".agent-layer/a.txt", ".agent-layer/a/x.txt"},
		},
		{
			name:     "keep list suppresses files and directories",
			files:    []string{".agent-layer/local/nested.txt", "docs/agent-layer/NOTES.md", ".agent-layer/unknown.txt"},
			keepList: "# intentional local content\n.agent-layer/local/\ndocs/agent-layer/NOTES.md\n",
			want:     []string{".agent-layer/unknown.txt"},
		},
		{
			name:     "nested kept file protects unknown parent directory",
			files:    []string{".agent-layer/local/nested.txt"},
			keepList: ".agent-layer/local/nested.txt\n",
		},
		{
			name:     "nested kept file does not suppress sibling unknowns",
			files:    []string{".agent-layer/local/keep.txt", ".agent-layer/local/delete.txt", ".agent-layer/local/other/nested.txt"},
			keepList: ".agent-layer/local/keep.txt\n",
			want:     []string{".agent-layer/local/delete.txt", ".agent-layer/local/other"},
		},
		{
			name:     "kept tmp directory suppresses tmp unknowns",
			files:    []string{".agent-layer/tmp/scratch.log", ".agent-layer/unknown.txt"},
			keepList: ".agent-layer/tmp\n",
			want:     []string{".agent-layer/unknown.txt"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.install {
				require.NoError(t, Run(root, Options{System: RealSystem{}}))
			}
			if tc.bundle {
				seedWorkflowBundleForTest(t, root)
			}
			inst := setupUnknowns(t, root, tc.keepList, tc.files...)
			require.NoError(t, inst.scanUnknowns())
			var got []string
			for _, path := range inst.unknowns {
				got = append(got, filepath.ToSlash(inst.relativePath(path)))
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// setupUnknowns seeds the supplied paths and optional keep list.
func setupUnknowns(t *testing.T, root, keepList string, files ...string) *installer {
	t.Helper()
	inst := &installer{root: root, overwrite: true, sys: RealSystem{}}
	for _, rel := range files {
		writeTestFile(t, filepath.Join(inst.root, filepath.FromSlash(rel)), "local\n")
	}
	if keepList != "" {
		writeTestFile(t, inst.upgradeKeepListPath(), keepList)
	}
	return inst
}

func TestHandleUnknowns_PromptDecisions(t *testing.T) {
	const (
		tmpDir   = ".agent-layer/tmp"
		scratch  = tmpDir + "/scratch.log"
		stray    = ".agent-layer/stray.txt"
		nested   = ".agent-layer/local/nested.txt"
		kept     = ".agent-layer/local/keep.txt"
		sibling  = ".agent-layer/local/delete.txt"
		reviewMe = "docs/agent-layer/review-me.md"
		edited   = ".agent-layer/edited.txt"
		selected = ".agent-layer/selected.txt"
	)
	// A nil slice means the prompt never fired.
	type offers struct{ keep, all, tmp, one []string }
	tmpSummary := filepath.FromSlash(tmpDir + "/")
	mixed := []string{scratch, stray}
	mixedOffers := offers{
		keep: []string{stray, tmpDir}, all: []string{stray, tmpSummary + " (1 file)"},
		tmp: []string{scratch}, one: []string{stray},
	}
	logs := []string{tmpDir + "/a.log", tmpDir + "/b.log", tmpDir + "/c.log"}
	for _, tc := range []struct {
		name         string
		files        []string
		keepList     string
		keep         []string // answer to the keep prompt
		edit         string   // hand edit written to the keep list while the keep prompt is open
		all          bool     // answers to the deletion prompts
		tmp          bool
		one          bool
		noTmpPrompt  bool
		want         offers
		wantDeleted  []string // every other file must survive
		wantKeepList string   // empty means no keep list exists
	}{
		{
			name: "individual delete", files: []string{stray}, one: true,
			want:        offers{keep: []string{stray, tmpDir}, all: []string{stray}, one: []string{stray}},
			wantDeleted: []string{stray},
		},
		{
			// Tmp content has no snapshot, so even bulk deletion needs separate consent.
			name: "delete all does not bypass tmp guard", files: mixed, all: true,
			want:        offers{keep: mixedOffers.keep, all: mixedOffers.all, tmp: mixedOffers.tmp},
			wantDeleted: []string{stray},
		},
		{
			name: "tmp grouped prompt deletes all tmp", files: mixed, tmp: true,
			want: mixedOffers, wantDeleted: []string{scratch},
		},
		{
			name: "declined tmp grouped prompt keeps tmp", files: mixed, want: mixedOffers,
		},
		{
			name: "only tmp files skips other deletion prompts", files: logs, tmp: true,
			want: offers{keep: []string{tmpDir}, tmp: logs}, wantDeleted: logs,
		},
		{
			name: "bulk summary collapses tmp", files: []string{tmpDir + "/one.log", tmpDir + "/two.log", stray},
			all: true, noTmpPrompt: true, wantDeleted: []string{stray},
			want: offers{keep: mixedOffers.keep, all: []string{stray, tmpSummary + " (2 files)"}},
		},
		{
			name: "unwired tmp prompt preserves tmp", files: mixed, one: true, noTmpPrompt: true,
			want:        offers{keep: mixedOffers.keep, all: mixedOffers.all, one: []string{stray}},
			wantDeleted: []string{stray},
		},
		{
			name: "nested kept file cannot be deleted with parent", files: []string{nested}, all: true,
			keepList: nested + "\n", wantKeepList: nested + "\n",
		},
		{
			name: "sibling of nested kept file is deleted", files: []string{kept, sibling}, all: true,
			keepList: kept + "\n", wantKeepList: kept + "\n",
			want:        offers{keep: []string{sibling, tmpDir}, all: []string{sibling}},
			wantDeleted: []string{sibling},
		},
		{
			name: "selected keep paths leave the deletion flow", files: []string{".agent-layer/keep-me.txt", reviewMe}, keep: []string{".agent-layer/keep-me.txt"},
			keepList:     "# keep local upgrade intent\n.agent-layer/temporarily-missing\n",
			want:         offers{keep: []string{".agent-layer/keep-me.txt", reviewMe, tmpDir}, all: []string{reviewMe}, one: []string{reviewMe}},
			wantKeepList: "# keep local upgrade intent\n.agent-layer/temporarily-missing\n.agent-layer/keep-me.txt\n",
		},
		{
			// The hand edit includes the path the user then selects.
			name: "keep list edited during prompt", files: []string{edited, selected, reviewMe}, keep: []string{selected},
			edit:         ".agent-layer/edited.txt\n.agent-layer/selected.txt\n",
			want:         offers{keep: []string{edited, selected, reviewMe, tmpDir}, all: []string{reviewMe}, one: []string{reviewMe}},
			wantKeepList: ".agent-layer/edited.txt\n.agent-layer/selected.txt\n",
		},
		{
			name: "keep list edited during prompt without selection", files: []string{edited, reviewMe},
			edit:         edited + "\n",
			want:         offers{keep: []string{edited, reviewMe, tmpDir}, all: []string{reviewMe}, one: []string{reviewMe}},
			wantKeepList: edited + "\n",
		},
		{
			name: "all paths already kept does not prompt", files: []string{"docs/agent-layer/NOTES.md"},
			keepList: "docs/agent-layer/NOTES.md\n", wantKeepList: "docs/agent-layer/NOTES.md\n",
		},
		{
			name: "kept tmp without other unknowns does not prompt", files: []string{scratch}, tmp: true,
			keepList: tmpDir + "\n", wantKeepList: tmpDir + "\n",
		},
		{
			name: "kept tmp skips tmp prompt", files: mixed, tmp: true,
			keepList: tmpDir + "\n", wantKeepList: tmpDir + "\n",
			want: offers{keep: []string{stray}, all: []string{stray}, one: []string{stray}},
		},
		{
			// tmp is offered last even though it sorts before zzz.txt. Declining
			// everything must not create a keep list.
			name: "keep prompt offers tmp last", files: []string{".agent-layer/zzz.txt"},
			want: offers{keep: []string{".agent-layer/zzz.txt", tmpDir}, all: []string{".agent-layer/zzz.txt"}, one: []string{".agent-layer/zzz.txt"}},
		},
		{
			name: "selecting tmp skips tmp prompt", files: mixed, keep: []string{tmpDir}, tmp: true,
			want:         offers{keep: []string{stray, tmpDir}, all: []string{stray}, one: []string{stray}},
			wantKeepList: tmpDir + "\n",
		},
		{
			name: "only tmp files offers and keeps tmp directory", files: []string{scratch}, keep: []string{tmpDir}, tmp: true,
			want: offers{keep: []string{tmpDir}}, wantKeepList: tmpDir + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := setupUnknowns(t, t.TempDir(), tc.keepList, tc.files...)
			var got offers
			prompter := &PromptFuncs{
				SelectUnknownsToKeepFunc: func(paths []string) ([]string, error) {
					got.keep = append([]string{}, paths...)
					if tc.edit != "" {
						writeTestFile(t, inst.upgradeKeepListPath(), tc.edit)
					}
					return tc.keep, nil
				},
				DeleteUnknownAllFunc: func(paths []string) (bool, error) {
					got.all = append([]string{}, paths...)
					return tc.all, nil
				},
				DeleteUnknownTmpAllFunc: func(paths []string) (bool, error) {
					require.Nil(t, got.tmp, "tmp prompt must fire at most once")
					got.tmp = append([]string{}, paths...)
					return tc.tmp, nil
				},
				DeleteUnknownFunc: func(path string) (bool, error) {
					got.one = append(got.one, path)
					return tc.one, nil
				},
			}
			if tc.noTmpPrompt {
				prompter.DeleteUnknownTmpAllFunc = nil
			}
			inst.prompter = prompter

			require.NoError(t, inst.handleUnknowns())
			require.Equal(t, tc.want, got)
			if tc.tmp && len(tc.want.tmp) > 0 {
				entries, err := os.ReadDir(filepath.Join(inst.root, tmpDir))
				require.NoError(t, err)
				require.Empty(t, entries)
			}
			for _, rel := range tc.files {
				if path := filepath.Join(inst.root, rel); slices.Contains(tc.wantDeleted, rel) {
					requireAbsent(t, path)
				} else {
					require.FileExists(t, path)
				}
			}
			if tc.wantKeepList == "" {
				requireAbsent(t, inst.upgradeKeepListPath())
			} else {
				assertFileContent(t, inst.upgradeKeepListPath(), tc.wantKeepList)
			}
		})
	}
}

func TestHandleUnknowns_PromptErrors(t *testing.T) {
	declineAll := func([]string) (bool, error) { return false, nil }
	for _, tc := range []struct {
		name     string
		prompter *PromptFuncs
		want     string
	}{
		{"delete all", &PromptFuncs{DeleteUnknownAllFunc: func([]string) (bool, error) { return false, errors.New("boom") }}, "boom"},
		{"delete individual", &PromptFuncs{DeleteUnknownAllFunc: declineAll, DeleteUnknownFunc: func(string) (bool, error) { return false, errors.New("boom") }}, "boom"},
		{"missing individual prompt", &PromptFuncs{DeleteUnknownAllFunc: declineAll}, messages.InstallDeleteUnknownPromptRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := setupUnknowns(t, t.TempDir(), "", ".agent-layer/unknown.txt")
			inst.prompter = tc.prompter
			require.ErrorContains(t, inst.handleUnknowns(), tc.want)
		})
	}
}

func TestHandleUnknowns_DeleteError(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("skipping permissions test on windows")
	}
	for _, deleteAll := range []bool{true, false} {
		t.Run(fmt.Sprintf("deleteAll=%v", deleteAll), func(t *testing.T) {
			inst := setupUnknowns(t, t.TempDir(), "", ".agent-layer/protected/file")
			// Make dir read-only to prevent deletion.
			protectedDir := filepath.Join(inst.root, ".agent-layer", "protected")
			require.NoError(t, os.Chmod(protectedDir, 0o500))       // #nosec G302 -- test toggles dir/file mode bits to drive a production error path; the executable/traversal bit is intentional.
			t.Cleanup(func() { _ = os.Chmod(protectedDir, 0o755) }) // #nosec G302 -- test toggles dir/file mode bits to drive a production error path; the executable/traversal bit is intentional.
			testutil.SkipIfWritable(t, protectedDir)

			inst.prompter = &PromptFuncs{
				DeleteUnknownAllFunc: func([]string) (bool, error) { return deleteAll, nil },
				DeleteUnknownFunc:    func(string) (bool, error) { return true, nil },
			}
			require.ErrorIs(t, inst.handleUnknowns(), os.ErrPermission)
		})
	}
}

func TestWarnings_NameHeaderAndEachPath(t *testing.T) {
	root := t.TempDir()
	paths := []string{filepath.Join(root, "path1"), filepath.Join(root, "path2")}
	for name, tc := range map[string]struct {
		inst   installer
		warn   func(*installer)
		header string
	}{
		"unknowns":    {installer{unknowns: paths}, (*installer).warnUnknowns, messages.InstallUnknownHeader},
		"differences": {installer{diffs: paths}, (*installer).warnDifferences, messages.InstallDiffHeader},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			inst := tc.inst
			inst.root, inst.sys, inst.warnWriter = root, RealSystem{}, &buf
			tc.warn(&inst)
			for _, want := range []string{tc.header, "path1", "path2"} {
				require.Contains(t, buf.String(), want)
			}
		})
	}
}

func TestRelativePathList_SortsPaths(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	require.Equal(t, []string{"a", "b"}, inst.relativePathList([]string{filepath.Join(root, "b"), filepath.Join(root, "a")}))
}

func TestUpgradeScansSkipPrivateSnapshots(t *testing.T) {
	root := seedRepoForTest(t, "1.0.0")
	snapshotDir := filepath.Join(root, filepath.FromSlash(upgradeSnapshotDirRelPath))
	require.NoError(t, os.Mkdir(snapshotDir, 0))

	_, err := BuildUpgradePlan(root, UpgradePlanOptions{System: RealSystem{}, TargetPinVersion: "1.1.0"})
	require.NoError(t, err)
	inst := &installer{root: root, sys: RealSystem{}}
	unknowns, err := inst.scanCurrentUnknowns()
	require.NoError(t, err)
	require.Empty(t, unknowns)
}

func TestHandleUnknowns_DocsAgentLayerOrphan_DetectedAndDeleted(t *testing.T) {
	root := seedRepoForTest(t, "")
	seedWorkflowBundleForTest(t, root)
	// Create an orphan file in docs/agent-layer/ that has no template.
	orphanPath := filepath.Join(root, "docs", "agent-layer", "CUSTOM.md")
	writeTestFile(t, orphanPath, "custom")

	var promptedPaths []string
	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		prompter: &PromptFuncs{
			DeleteUnknownAllFunc: func(paths []string) (bool, error) {
				promptedPaths = paths
				return true, nil
			},
		},
	}
	require.NoError(t, inst.handleUnknowns())
	require.Equal(t, []string{"docs/agent-layer/CUSTOM.md"}, promptedPaths)
	requireAbsent(t, orphanPath)
}

func TestBuildKnownPaths_IncludesDocsAgentLayerTemplateFiles(t *testing.T) {
	root := seedRepoForTest(t, "")
	seedWorkflowBundleForTest(t, root)
	known, err := (&installer{root: root, sys: RealSystem{}}).buildKnownPaths()
	require.NoError(t, err)
	docsDir := filepath.Join(root, "docs", "agent-layer")
	require.Contains(t, known, docsDir)
	hasTemplateFile := false
	for path := range known {
		hasTemplateFile = hasTemplateFile || (path != docsDir && strings.HasPrefix(path, docsDir))
	}
	require.True(t, hasTemplateFile, "expected at least one known path under docs/agent-layer/")
}

func setupTmpAndOtherUnknowns(t *testing.T) (inst *installer, tmpFile, otherFile string) {
	t.Helper()
	const tmp, other = ".agent-layer/tmp/scratch.log", ".agent-layer/stray.txt"
	inst = setupUnknowns(t, t.TempDir(), "", tmp, other)
	return inst, filepath.Join(inst.root, tmp), filepath.Join(inst.root, other)
}

// TestBuildKnownPaths_PreservesImportedSkillState proves upgrade never
// classifies Git-backed skill import state as deletable unknown content. The
// lockfile, the tier root, and every nested imported resource must be known,
// including hidden files that arrive with an upstream skill.
func TestBuildKnownPaths_PreservesImportedSkillState(t *testing.T) {
	root := seedRepoForTest(t, "")
	lockPath := filepath.Join(root, ".agent-layer", "skills.lock.json")
	writeTestFile(t, lockPath, `{"version":1,"skills":[]}`)
	nested := filepath.Join(root, ".agent-layer", "skills-imported", "alpha", "scripts")
	resources := []string{
		filepath.Join(root, ".agent-layer", "skills-imported", "alpha", "SKILL.md"),
		filepath.Join(root, ".agent-layer", "skills-imported", "alpha", ".hidden"),
		filepath.Join(nested, "run.sh"),
	}
	for _, path := range resources {
		writeTestFile(t, path, "content")
	}

	inst := &installer{root: root, sys: RealSystem{}}
	known, err := inst.buildKnownPaths()
	require.NoError(t, err)
	for _, path := range append(resources, lockPath, filepath.Join(root, ".agent-layer", "skills-imported")) {
		require.Contains(t, known, path)
	}

	require.NoError(t, inst.scanUnknowns())
	require.Empty(t, inst.relativePathList(inst.unknowns))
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
			writeTestFile(t, unkeptFile, "delete me\n")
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
			require.NoError(t, inst.handleUnknowns())
			require.True(t, midSys.written)
			require.GreaterOrEqual(t, midSys.keepReads, 2, "keep list must be reloaded after the scan")
			require.FileExists(t, tmpFile)
			require.FileExists(t, otherFile)
			if tc.deleteUnkept {
				requireAbsent(t, unkeptFile)
			} else {
				require.FileExists(t, unkeptFile)
			}
		})
	}
}

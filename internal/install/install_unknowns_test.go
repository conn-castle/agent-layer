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
		// The per-project sync lock is a persistent file the sync package creates.
		// If the installer treated it as unknown, `al upgrade` would offer to delete
		// it; deleting it while a sync holds the lock lets a concurrent sync acquire
		// a fresh flock and defeats serialization.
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
			inst := setupUnknowns(t, tc.keepList, tc.files...)
			if tc.install {
				require.NoError(t, Run(inst.root, Options{System: RealSystem{}}))
			}
			if tc.bundle {
				seedWorkflowBundleForTest(t, inst.root)
			}
			require.NoError(t, inst.scanUnknowns())
			var got []string
			for _, path := range inst.unknowns {
				got = append(got, filepath.ToSlash(inst.relativePath(path)))
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// setupUnknowns creates files at root-relative paths, plus the keep list when it
// is non-empty. The returned installer has root, overwrite, and sys set — caller
// must set prompter.
func setupUnknowns(t *testing.T, keepList string, files ...string) *installer {
	t.Helper()
	inst := &installer{root: t.TempDir(), overwrite: true, sys: RealSystem{}}
	for _, rel := range files {
		writeTestFile(t, filepath.Join(inst.root, filepath.FromSlash(rel)), "local\n")
	}
	if keepList != "" {
		writeTestFile(t, inst.upgradeKeepListPath(), keepList)
	}
	return inst
}

// unknownOffers records the paths each unknown-path prompt offered. A nil slice
// means the prompt never fired.
type unknownOffers struct {
	keep, all, tmp, one []string
}

func TestHandleUnknowns_PromptDecisions(t *testing.T) {
	const (
		scratch  = ".agent-layer/tmp/scratch.log"
		stray    = ".agent-layer/stray.txt"
		tmpDir   = ".agent-layer/tmp"
		reviewMe = "docs/agent-layer/review-me.md"
	)
	tmpSummary := filepath.FromSlash(".agent-layer/tmp/")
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
		want         unknownOffers
		wantDeleted  []string // every other file must survive
		wantKeepList string   // empty means no keep list exists
	}{
		{
			name: "individual delete", files: []string{stray}, one: true,
			want:        unknownOffers{keep: []string{stray, tmpDir}, all: []string{stray}, one: []string{stray}},
			wantDeleted: []string{stray},
		},
		{
			// "Delete all" must not delete tmp content. Tmp deletion is destructive
			// and irreversible (snapshots do not capture tmp); routing tmp through
			// the bulk path would let a single confirmation wipe in-progress agent
			// work. The grouped tmp prompt must always fire so tmp deletion gets its
			// own destructive confirmation regardless of what the user picked at the
			// top level.
			name: "delete all does not bypass tmp guard", files: []string{scratch, stray}, all: true,
			want:        unknownOffers{keep: []string{stray, tmpDir}, all: []string{stray, tmpSummary + " (1 file)"}, tmp: []string{scratch}},
			wantDeleted: []string{stray},
		},
		{
			name: "tmp grouped prompt deletes all tmp", files: []string{scratch, stray}, tmp: true,
			want:        unknownOffers{keep: []string{stray, tmpDir}, all: []string{stray, tmpSummary + " (1 file)"}, tmp: []string{scratch}, one: []string{stray}},
			wantDeleted: []string{scratch},
		},
		{
			name: "declined tmp grouped prompt keeps tmp", files: []string{scratch, stray},
			want: unknownOffers{keep: []string{stray, tmpDir}, all: []string{stray, tmpSummary + " (1 file)"}, tmp: []string{scratch}, one: []string{stray}},
		},
		{
			name: "only tmp files skips other deletion prompts", files: []string{".agent-layer/tmp/a.log", ".agent-layer/tmp/b.log", ".agent-layer/tmp/c.log"}, tmp: true,
			want:        unknownOffers{keep: []string{tmpDir}, tmp: []string{".agent-layer/tmp/a.log", ".agent-layer/tmp/b.log", ".agent-layer/tmp/c.log"}},
			wantDeleted: []string{".agent-layer/tmp/a.log", ".agent-layer/tmp/b.log", ".agent-layer/tmp/c.log"},
		},
		{
			// A caller may construct PromptFuncs without wiring DeleteUnknownTmpAllFunc.
			// In that case handleTmpUnknowns must preserve tmp content rather than
			// surfacing the "prompt required" error or silently routing tmp through the
			// per-file path: the destructive double-confirm exists only in the grouped
			// path, and routing tmp elsewhere would bypass it. The summary still
			// collapses tmp files into one entry.
			name: "unwired tmp prompt preserves tmp", files: []string{scratch, ".agent-layer/tmp/two.log", stray}, one: true, noTmpPrompt: true,
			want:        unknownOffers{keep: []string{stray, tmpDir}, all: []string{stray, tmpSummary + " (2 files)"}, one: []string{stray}},
			wantDeleted: []string{stray},
		},
		{
			name: "nested kept file cannot be deleted with parent", files: []string{".agent-layer/local/nested.txt"}, all: true,
			keepList: ".agent-layer/local/nested.txt\n", wantKeepList: ".agent-layer/local/nested.txt\n",
		},
		{
			name: "sibling of nested kept file is deleted", files: []string{".agent-layer/local/keep.txt", ".agent-layer/local/delete.txt"}, all: true,
			keepList: ".agent-layer/local/keep.txt\n", wantKeepList: ".agent-layer/local/keep.txt\n",
			want:        unknownOffers{keep: []string{".agent-layer/local/delete.txt", tmpDir}, all: []string{".agent-layer/local/delete.txt"}},
			wantDeleted: []string{".agent-layer/local/delete.txt"},
		},
		{
			name: "selected keep paths leave the deletion flow", files: []string{".agent-layer/keep-me.txt", reviewMe}, keep: []string{".agent-layer/keep-me.txt"},
			keepList:     "# keep local upgrade intent\n.agent-layer/temporarily-missing\n",
			want:         unknownOffers{keep: []string{".agent-layer/keep-me.txt", reviewMe, tmpDir}, all: []string{reviewMe}, one: []string{reviewMe}},
			wantKeepList: "# keep local upgrade intent\n.agent-layer/temporarily-missing\n.agent-layer/keep-me.txt\n",
		},
		{
			// The hand edit includes the path the user then selects.
			name: "keep list edited during prompt", files: []string{".agent-layer/edited.txt", ".agent-layer/selected.txt", reviewMe}, keep: []string{".agent-layer/selected.txt"},
			edit:         ".agent-layer/edited.txt\n.agent-layer/selected.txt\n",
			want:         unknownOffers{keep: []string{".agent-layer/edited.txt", ".agent-layer/selected.txt", reviewMe, tmpDir}, all: []string{reviewMe}, one: []string{reviewMe}},
			wantKeepList: ".agent-layer/edited.txt\n.agent-layer/selected.txt\n",
		},
		{
			name: "keep list edited during prompt without selection", files: []string{".agent-layer/edited.txt", reviewMe},
			edit:         ".agent-layer/edited.txt\n",
			want:         unknownOffers{keep: []string{".agent-layer/edited.txt", reviewMe, tmpDir}, all: []string{reviewMe}, one: []string{reviewMe}},
			wantKeepList: ".agent-layer/edited.txt\n",
		},
		{
			name: "all paths already kept does not prompt", files: []string{"docs/agent-layer/NOTES.md"},
			keepList: "docs/agent-layer/NOTES.md\n", wantKeepList: "docs/agent-layer/NOTES.md\n",
		},
		{
			name: "kept tmp without other unknowns does not prompt", files: []string{scratch}, tmp: true,
			keepList: ".agent-layer/tmp\n", wantKeepList: ".agent-layer/tmp\n",
		},
		{
			name: "kept tmp skips tmp prompt", files: []string{scratch, stray}, tmp: true,
			keepList: ".agent-layer/tmp\n", wantKeepList: ".agent-layer/tmp\n",
			want: unknownOffers{keep: []string{stray}, all: []string{stray}, one: []string{stray}},
		},
		{
			// tmp is offered last even though it sorts before zzz.txt. Declining
			// everything must not create a keep list.
			name: "keep prompt offers tmp last", files: []string{".agent-layer/zzz.txt"},
			want: unknownOffers{keep: []string{".agent-layer/zzz.txt", tmpDir}, all: []string{".agent-layer/zzz.txt"}, one: []string{".agent-layer/zzz.txt"}},
		},
		{
			name: "selecting tmp skips tmp prompt", files: []string{scratch, stray}, keep: []string{tmpDir}, tmp: true,
			want:         unknownOffers{keep: []string{stray, tmpDir}, all: []string{stray}, one: []string{stray}},
			wantKeepList: ".agent-layer/tmp\n",
		},
		{
			name: "only tmp files offers and keeps tmp directory", files: []string{scratch}, keep: []string{tmpDir}, tmp: true,
			want: unknownOffers{keep: []string{tmpDir}}, wantKeepList: ".agent-layer/tmp\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := setupUnknowns(t, tc.keepList, tc.files...)
			var got unknownOffers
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
			inst := setupUnknowns(t, "", ".agent-layer/unknown.txt")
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
			inst := setupUnknowns(t, "", ".agent-layer/protected/file")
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
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}))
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
	root := t.TempDir()
	// Seed the repo so all template files are present.
	require.NoError(t, Run(root, Options{System: RealSystem{}}))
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
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}}))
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

// setupTmpAndOtherUnknowns creates two unknown files: one inside
// .agent-layer/tmp/ and one elsewhere under .agent-layer/. Returns the
// installer (with root, overwrite, and sys set) along with the absolute paths
// of each unknown.
func setupTmpAndOtherUnknowns(t *testing.T) (inst *installer, tmpFile, otherFile string) {
	t.Helper()
	inst = setupUnknowns(t, "", ".agent-layer/tmp/scratch.log", ".agent-layer/stray.txt")
	return inst, filepath.Join(inst.root, ".agent-layer", "tmp", "scratch.log"), filepath.Join(inst.root, ".agent-layer", "stray.txt")
}

// TestBuildKnownPaths_PreservesImportedSkillState proves upgrade never
// classifies Git-backed skill import state as deletable unknown content. The
// lockfile, the tier root, and every nested imported resource must be known,
// including hidden files that arrive with an upstream skill.
func TestBuildKnownPaths_PreservesImportedSkillState(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}}))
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

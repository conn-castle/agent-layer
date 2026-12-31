package sync

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

var projectionScript = skilltree.File{Path: "scripts/run.sh", Data: []byte("#!/bin/sh\n"), Executable: true}

func projectionSkill(t *testing.T, name string, resources ...skilltree.File) config.Skill {
	t.Helper()
	files := append([]skilltree.File{{Path: "SKILL.md", Data: []byte(projectionManifest(name))}}, resources...)
	tree, err := skilltree.NewTree(files)
	require.NoError(t, err)
	return config.Skill{Name: name, SourceDir: filepath.Join(".agent-layer", "skills", name), Tree: tree}
}

func projectionManifest(name string) string {
	return "---\n# retained comment\nname: " + name + "\ndescription: Exact bytes.\nprovider-field: true\n---\nBody without final newline"
}

func agentSkillsRoot(root string) string  { return filepath.Join(root, ".agents", "skills") }
func claudeSkillsRoot(root string) string { return filepath.Join(root, ".claude", "skills") }

func requireProjectedManifest(t *testing.T, live, name string) {
	t.Helper()
	require.Equal(t, projectionManifest(name), readTestFile(t, filepath.Join(live, name, "SKILL.md")))
}

func statTestFile(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info
}

func requireSameFile(t *testing.T, first, second string) {
	t.Helper()
	require.True(t, os.SameFile(statTestFile(t, first), statTestFile(t, second)), "%s and %s differ", first, second)
}

// skillSyncProject returns a syncable project with only the named clients enabled.
func skillSyncProject(t *testing.T, root string, skill config.Skill, enabled ...string) *config.ProjectConfig {
	t.Helper()
	writeGitignoreBlockForSkillsDedupTest(t, root)
	return &config.ProjectConfig{Root: root, Config: config.Config{
		Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
		Agents:    agentsForSkillsTest(enabled...),
	}, Skills: []config.Skill{skill}}
}

func syncSkillProject(t *testing.T, project *config.ProjectConfig) {
	t.Helper()
	_, err := RunWithProject(RealSystem{}, project.Root, project)
	require.NoError(t, err)
}

func TestSkillRootsProjectTheSameCanonicalTreeByteForByte(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	skills := []config.Skill{projectionSkill(t, "alpha", skilltree.File{Path: ".hidden", Data: []byte{0, 1, 2}}, projectionScript)}
	require.NoError(t, WriteAgentSkills(root, skills))
	require.NoError(t, WriteClaudeSkills(root, skills))
	for _, live := range []string{agentSkillsRoot(root), claudeSkillsRoot(root)} {
		requireProjectedManifest(t, live, "alpha")
		require.Equal(t, "\x00\x01\x02", readTestFile(t, filepath.Join(live, "alpha", ".hidden")))
		script := filepath.Join(live, "alpha", "scripts", "run.sh")
		require.Equal(t, "#!/bin/sh\n", readTestFile(t, script))
		require.NotZero(t, statTestFile(t, script).Mode()&0o100, script)
	}
}

func TestBothClientProjectionsReuseTheLoadedTreeWithoutSourceReads(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	skills := []config.Skill{projectionSkill(t, "alpha")}
	sys := &MockSystem{ReadFileFunc: func(name string) ([]byte, error) {
		return nil, errors.New("unexpected projection read: " + name)
	}}
	require.NoError(t, writeAgentSkills(sys, root, skills))
	require.NoError(t, writeClaudeSkills(sys, root, skills))
	for _, live := range []string{agentSkillsRoot(root), claudeSkillsRoot(root)} {
		entries, err := os.ReadDir(live)
		require.NoError(t, err)
		require.Len(t, entries, 1, "non-skill projection state in %s", live)
		require.Equal(t, "alpha", entries[0].Name())
		for _, suffix := range []string{"/.agent-layer-skills.json", projectionStageSuffix, projectionDiscardSuffix, ".al-backup", ".journal"} {
			requireNoEntry(t, live+suffix)
		}
	}
}

func TestInvalidSkillsFailBeforeLiveRootIsTouched(t *testing.T) {
	t.Parallel()
	lowercase, err := skilltree.NewTree([]skilltree.File{{Path: "skill.md", Data: []byte(projectionManifest("alpha"))}})
	require.NoError(t, err)
	file := projectionSkill(t, "file")
	for name, tc := range map[string]struct {
		skills  []config.Skill
		wantErr []string
	}{
		"NFKC-equivalent names": {
			skills:  []config.Skill{file, {SourceDir: filepath.Join(".agent-layer", "skills", "ﬁle"), Tree: file.Tree}},
			wantErr: []string{"file", "ﬁle"},
		},
		"lowercase manifest": {
			skills:  []config.Skill{{Name: "alpha", SourceDir: "alpha", Tree: lowercase}},
			wantErr: []string{"rename"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sentinel := filepath.Join(agentSkillsRoot(root), "sentinel")
			writeTestFile(t, sentinel, "old")
			err := WriteAgentSkills(root, tc.skills)
			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
			require.Equal(t, "old", readTestFile(t, sentinel))
		})
	}
}

func TestSkillRootReplacementRemovesEveryExtraEntryAndRepairsEdits(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	live := agentSkillsRoot(root)
	writeTestFile(t, filepath.Join(live, "alpha", "SKILL.md"), "edited")
	writeTestFile(t, filepath.Join(live, "extra-file"), "extra")
	require.NoError(t, os.Mkdir(filepath.Join(live, "extra-dir"), 0o750))
	if err := os.Symlink("extra-file", filepath.Join(live, "extra-link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	require.NoError(t, WriteAgentSkills(root, []config.Skill{projectionSkill(t, "alpha")}))
	for _, extra := range []string{"extra-file", "extra-dir", "extra-link"} {
		requireNoEntry(t, filepath.Join(live, extra))
	}
	requireProjectedManifest(t, live, "alpha")
}

func TestSkillRootRetryRebuildsAfterInterruptedSwap(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	live := claudeSkillsRoot(root)
	version := func(data string) []config.Skill {
		return []config.Skill{projectionSkill(t, "alpha", skilltree.File{Path: "version", Data: []byte(data)})}
	}
	require.NoError(t, WriteClaudeSkills(root, version("one")))

	publishErr := errors.New("injected publish failure")
	sys := &MockSystem{RenameFunc: func(oldpath, newpath string) error {
		if oldpath == live+projectionStageSuffix && newpath == live {
			return publishErr
		}
		return os.Rename(oldpath, newpath)
	}}
	require.ErrorIs(t, writeClaudeSkills(sys, root, version("two")), publishErr)
	require.Equal(t, "one", readTestFile(t, filepath.Join(live, "alpha", "version")))
	require.NoError(t, WriteClaudeSkills(root, version("two")))
	require.Equal(t, "two", readTestFile(t, filepath.Join(live, "alpha", "version")))
	requireNoEntry(t, live+projectionStageSuffix)
	requireNoEntry(t, live+projectionDiscardSuffix)
}

func TestDisabledSkillProjectionRemovesOwnedRootAndScratch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	live := agentSkillsRoot(root)
	owned := []string{live, live + projectionStageSuffix, live + projectionDiscardSuffix}
	for _, path := range owned {
		require.NoError(t, os.MkdirAll(path, 0o750))
	}
	require.NoError(t, cleanSharedAgentSkills(RealSystem{}, root))
	for _, path := range owned {
		requireNoEntry(t, path)
	}
}

func TestSkillRootPublicationFailuresIdentifyTheFailedBoundary(t *testing.T) {
	t.Parallel()
	skills := []config.Skill{projectionSkill(t, "alpha")}
	failure := errors.New("injected boundary failure")
	failCleanup := func(suffix string) MockSystem {
		return MockSystem{RemoveAllFunc: func(path string) error {
			if strings.HasSuffix(path, suffix) {
				return failure
			}
			return os.RemoveAll(path)
		}}
	}
	for _, tc := range []struct {
		name, suffix string
		liveExists   bool
		sys          MockSystem
	}{
		{"staging cleanup", projectionStageSuffix, false, failCleanup(projectionStageSuffix)},
		{"initial discard cleanup", projectionDiscardSuffix, true, failCleanup(projectionDiscardSuffix)},
		{"staging creation", projectionStageSuffix, false, MockSystem{
			MkdirAllFunc: func(string, os.FileMode) error { return failure },
		}},
		{"skill file write", filepath.Join(projectionStageSuffix, "alpha", "SKILL.md"), false, MockSystem{
			WriteFileAtomicFunc: func(string, []byte, os.FileMode) error { return failure },
		}},
		{"live root inspection", "", false, MockSystem{
			LstatFunc: func(string) (os.FileInfo, error) { return nil, failure },
		}},
		{"live root move", "", true, MockSystem{
			RenameFunc: func(string, string) error { return failure },
		}},
		{"discard cleanup after publish", projectionDiscardSuffix, true, MockSystem{
			RemoveAllFunc: func(path string) error {
				// Fail only after the previous live tree has moved to discard.
				if strings.HasSuffix(path, projectionDiscardSuffix) {
					if _, err := os.Lstat(path); err == nil {
						return failure
					}
				}
				return os.RemoveAll(path)
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := agentSkillsRoot(t.TempDir())
			if tc.liveExists {
				require.NoError(t, os.MkdirAll(live, 0o750))
			}
			err := writeSkillRoot(&tc.sys, live, skills, "", false)
			require.ErrorIs(t, err, failure)
			require.ErrorContains(t, err, live+tc.suffix)
		})
	}
}

func TestClaudeSharedSkillTransitions(t *testing.T) {
	for _, client := range []string{"claude", "claude_vscode"} {
		t.Run(client, func(t *testing.T) {
			root := t.TempDir()
			project := skillSyncProject(t, root, projectionSkill(t, "alpha", projectionScript))
			claude, shared := filepath.Join(claudeSkillsRoot(root), "alpha"), filepath.Join(agentSkillsRoot(root), "alpha")
			for _, enabled := range [][]string{{client}, {client, "muse"}, {client, "muse"}, {client}, {client, "muse"}, {"muse"}, {client, "muse"}, {}} {
				project.Config.Agents = agentsForSkillsTest(enabled...)
				syncSkillProject(t, project)
				sharedEnabled := slices.Contains(enabled, "muse")
				if !sharedEnabled {
					requireNoEntry(t, shared)
				}
				if !slices.Contains(enabled, client) {
					requireNoEntry(t, claude)
					continue
				}
				info, err := os.Lstat(claude)
				require.NoError(t, err)
				require.Equal(t, sharedEnabled, info.Mode()&os.ModeSymlink != 0, "Claude layout for %v", enabled)
				requireProjectedManifest(t, claudeSkillsRoot(root), "alpha")
				require.NotZero(t, statTestFile(t, filepath.Join(claude, "scripts", "run.sh")).Mode()&0o100)
				if sharedEnabled {
					requireSameFile(t, filepath.Join(shared, "SKILL.md"), filepath.Join(claude, "SKILL.md"))
				}
			}
		})
	}
}

func TestClaudeLinksRemainReadableAfterSyncFailure(t *testing.T) {
	for _, change := range []struct {
		name   string
		skills []string
	}{
		{name: "rename", skills: []string{"beta"}},
		{name: "remove"},
	} {
		for _, failure := range []string{"shared publish", "Claude publish", "link creation", "disable shared"} {
			if change.name == "remove" && failure == "link creation" {
				continue
			}
			t.Run(change.name+"/"+failure, func(t *testing.T) {
				root := t.TempDir()
				project := skillSyncProject(t, root, projectionSkill(t, "alpha"), "claude", "muse")
				syncSkillProject(t, project)
				project.Skills = nil
				for _, name := range change.skills {
					project.Skills = append(project.Skills, projectionSkill(t, name))
				}
				injected := errors.New("injected projection failure")
				sys := &MockSystem{}
				if failure == "link creation" {
					sys.SymlinkFunc = func(target, path string) error {
						if strings.Contains(path, "skills.al-stage") {
							return injected
						}
						return os.Symlink(target, path)
					}
				} else {
					live := claudeSkillsRoot(root)
					if failure == "shared publish" {
						live = agentSkillsRoot(root)
					}
					sys.RenameFunc = func(oldpath, newpath string) error {
						if oldpath == live+projectionStageSuffix {
							return injected
						}
						return os.Rename(oldpath, newpath)
					}
				}
				if failure == "disable shared" {
					project.Config.Agents = agentsForSkillsTest("claude")
				}
				var err error
				if failure == "shared publish" {
					err = publishLinkedSkillRoots(sys, root, sys, agentSkillsRoot(root), project.Skills)
				} else {
					_, err = RunWithProject(sys, root, project)
				}
				require.ErrorIs(t, err, injected)
				requireProjectedManifest(t, claudeSkillsRoot(root), "alpha")
				requireProjectedManifest(t, agentSkillsRoot(root), "alpha")
				requireNoEntry(t, filepath.Join(agentSkillsRoot(root), "beta"))
				syncSkillProject(t, project)
				requireNoEntry(t, filepath.Join(claudeSkillsRoot(root), "alpha"))
				for _, name := range change.skills {
					requireProjectedManifest(t, claudeSkillsRoot(root), name)
				}
			})
		}
	}
}

func TestLateSyncFailureKeepsPublishedClaudeSkills(t *testing.T) {
	injected := errors.New("injected failure")
	for name, inject := range map[string]func(sys *MockSystem, root string){
		"discard cleanup": func(sys *MockSystem, root string) {
			live := claudeSkillsRoot(root)
			sys.RemoveAllFunc = func(path string) error {
				if _, err := os.Lstat(filepath.Join(live, "beta")); path == live+projectionDiscardSuffix && err == nil {
					return injected
				}
				return os.RemoveAll(path)
			}
		},
		"unrelated client": func(sys *MockSystem, root string) {
			sys.WriteFileAtomicFunc = func(path string, data []byte, mode os.FileMode) error {
				if path == filepath.Join(root, ".vscode", "settings.json") {
					return injected
				}
				return RealSystem{}.WriteFileAtomic(path, data, mode)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			project := skillSyncProject(t, root, projectionSkill(t, "alpha"), "claude", "muse", "vscode")
			syncSkillProject(t, project)
			project.Skills = []config.Skill{projectionSkill(t, "beta")}
			sys := &MockSystem{}
			inject(sys, root)
			_, err := RunWithProject(sys, root, project)
			require.ErrorIs(t, err, injected)
			requireProjectedManifest(t, claudeSkillsRoot(root), "beta")
			requireNoEntry(t, filepath.Join(claudeSkillsRoot(root), "alpha"))
			syncSkillProject(t, project)
		})
	}
}

func TestClaudeSkillLinksSupportRelocatedClaudeDirectory(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(root, ".claude")))
	skills := []config.Skill{projectionSkill(t, "alpha")}
	require.NoError(t, WriteAgentSkills(root, skills))
	require.NoError(t, writeClaudeSkillLinksWithDiscard(RealSystem{}, root, skills, false))
	requireSameFile(t, filepath.Join(agentSkillsRoot(root), "alpha", "SKILL.md"), filepath.Join(claudeSkillsRoot(root), "alpha", "SKILL.md"))
}

// rejectMutations makes sys fail the test on any projection write.
func rejectMutations(t *testing.T, sys *MockSystem) {
	reject := func(operation string) error {
		t.Errorf("unchanged projection: unexpected %s", operation)
		return errors.New("unexpected " + operation)
	}
	sys.WriteFileAtomicFunc = func(string, []byte, os.FileMode) error { return reject("write") }
	sys.RenameFunc = func(string, string) error { return reject("rename") }
	sys.SymlinkFunc = func(string, string) error { return reject("symlink") }
}

func TestUnchangedSkillProjectionsSkipPublication(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	skills := []config.Skill{projectionSkill(t, "alpha", projectionScript)}
	for _, write := range []func(system, string, []config.Skill) error{writeClaudeSkills, writeLinkedSkillRoots} {
		require.NoError(t, write(RealSystem{}, root, skills))
		manifest := filepath.Join(claudeSkillsRoot(root), "alpha", "SKILL.md")
		before, data := snapshotFile(t, manifest)
		sys := &MockSystem{}
		rejectMutations(t, sys)
		require.NoError(t, write(sys, root, skills))
		assertSameFileAndData(t, manifest, before, data)
	}
}

func TestSkillProjectionRepairsSnapshotDrift(t *testing.T) {
	t.Parallel()
	for _, drift := range []string{"bytes", "file mode", "directory mode", "missing", "extra directory", "resource symlink", "root symlink", "link target"} {
		t.Run(drift, func(t *testing.T) {
			root := t.TempDir()
			skills := []config.Skill{projectionSkill(t, "alpha", projectionScript)}
			require.NoError(t, writeLinkedSkillRoots(RealSystem{}, root, skills))
			live := agentSkillsRoot(root)
			script := filepath.Join(live, "alpha", "scripts", "run.sh")
			var err error
			switch drift {
			case "bytes":
				err = os.WriteFile(script, []byte("edited"), 0o755) // #nosec G306 -- executable projection fixture.
			case "file mode":
				err = os.Chmod(script, 0o644) // #nosec G302 -- deliberately change executable fixture mode.
			case "directory mode":
				err = os.Chmod(filepath.Dir(script), 0o700) // #nosec G302 -- deliberately change directory fixture mode.
			case "missing":
				err = os.Remove(script)
			case "extra directory":
				err = os.Mkdir(filepath.Join(live, "alpha", "extra"), 0o755) // #nosec G301 -- projection drift fixture.
			case "resource symlink":
				require.NoError(t, os.Remove(script))
				err = os.Symlink("../SKILL.md", script)
			case "root symlink":
				moved := filepath.Join(root, "moved")
				require.NoError(t, os.Rename(live, moved))
				err = os.Symlink(moved, live)
			case "link target":
				link := filepath.Join(claudeSkillsRoot(root), "alpha")
				require.NoError(t, os.Remove(link))
				err = os.Symlink("wrong-target", link)
			}
			require.NoError(t, err)
			require.NoError(t, writeLinkedSkillRoots(RealSystem{}, root, skills))
			matches, err := skillRootMatches(RealSystem{}, live, skills, "")
			require.NoError(t, err)
			require.True(t, matches, "drift not repaired")
			target, err := os.Readlink(filepath.Join(claudeSkillsRoot(root), "alpha"))
			require.NoError(t, err)
			require.Equal(t, filepath.Join("..", "..", ".agents", "skills", "alpha"), target)
		})
	}
}

func TestClaudeFailurePreservesUnchangedSharedSkills(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	skills := []config.Skill{projectionSkill(t, "alpha")}
	require.NoError(t, writeLinkedSkillRoots(RealSystem{}, root, skills))
	require.NoError(t, os.Remove(filepath.Join(claudeSkillsRoot(root), "alpha")))
	injected := errors.New("injected link failure")
	sys := &MockSystem{SymlinkFunc: func(string, string) error { return injected }}
	require.ErrorIs(t, writeLinkedSkillRoots(sys, root, skills), injected)
	requireProjectedManifest(t, agentSkillsRoot(root), "alpha")
}

func TestSkillProjectionConvergesWithRestrictiveDirectoryCreation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	script := projectionScript
	script.Path = "nested/scripts/run.sh"
	skills := []config.Skill{projectionSkill(t, "alpha", script)}
	sys := &MockSystem{MkdirAllFunc: func(path string, _ os.FileMode) error {
		// Model a restrictive umask without changing this test process's global umask.
		return os.MkdirAll(path, 0o700)
	}}
	require.NoError(t, writeLinkedSkillRoots(sys, root, skills))
	rejectMutations(t, sys)
	sys.MkdirAllFunc = func(string, os.FileMode) error {
		t.Error("unchanged skill root rebuilt")
		return errors.New("unexpected mkdir")
	}
	sys.ChmodFunc = func(string, os.FileMode) error {
		t.Error("unchanged skill modes rewritten")
		return errors.New("unexpected chmod")
	}
	require.NoError(t, writeLinkedSkillRoots(sys, root, skills))
}

func TestSkillDirectoryPermissionFailurePreservesLiveProjection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	skills := []config.Skill{projectionSkill(t, "alpha")}
	require.NoError(t, WriteAgentSkills(root, skills))
	manifest := filepath.Join(agentSkillsRoot(root), "alpha", "SKILL.md")
	before, data := snapshotFile(t, manifest)
	injected := errors.New("injected permission failure")
	sys := &MockSystem{ChmodFunc: func(string, os.FileMode) error { return injected }}
	require.ErrorIs(t, writeSkillRoot(sys, agentSkillsRoot(root), append(skills, projectionSkill(t, "beta")), "", false), injected)
	assertSameFileAndData(t, manifest, before, data)
}

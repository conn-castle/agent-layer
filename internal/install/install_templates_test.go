package install

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestWriteTemplateFile_NoPromptPreservesExisting(t *testing.T) {
	root := t.TempDir()
	inst := &installer{sys: RealSystem{}}
	path := filepath.Join(root, "config.toml")
	writeTestFile(t, path, "custom")

	require.NoError(t, inst.writeTemplateFile(path, "config.toml", 0o644, nil, nil))
	assertFileContent(t, path, "custom")
}

func TestWriteSectionAwareTemplateFile_CreatesMissingFile(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	const relPath = "docs/agent-layer/ISSUES.md"
	destPath := filepath.Join(root, filepath.FromSlash(relPath))
	require.NoError(t, inst.writeSectionAwareTemplateFile(destPath, relPath, 0o644, relPath, ownershipMarkerEntriesStart))
	require.Contains(t, readTestFile(t, destPath), ownershipMarkerEntriesStart)
}

func TestAppendTemplateFileDiffs_NormalizesRelativePath(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, `.agent-layer\commands.allow`)
	writeTestFile(t, path, "custom allowlist\n")
	inst := &installer{root: root, sys: RealSystem{}}
	diffs := make(map[string]struct{})
	require.NoError(t, inst.appendTemplateFileDiffs(diffs, []templateFile{{path: path, template: "commands.allow"}}))
	require.Equal(t, map[string]struct{}{commandsAllowRelPath: {}}, diffs)
}

func TestWriteTemplateFile_ParentIsFileStatError(t *testing.T) {
	inst := &installer{sys: RealSystem{}}
	file := filepath.Join(t.TempDir(), "file")
	writeTestFile(t, file, "x")

	path := filepath.Join(file, "config.toml")
	require.Error(t, inst.writeTemplateFile(path, "config.toml", 0o644, nil, nil))
}

func TestWriteTemplateFile_UsesCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, path, readTestTemplate(t, "config.toml"))

	inst := &installer{sys: RealSystem{}}
	info, err := os.Stat(path)
	require.NoError(t, err)
	_, err = inst.matchTemplate(path, "config.toml", info)
	require.NoError(t, err, "prime cache")

	original := templates.ReadFunc
	templates.ReadFunc = func(string) ([]byte, error) {
		return nil, errors.New("unexpected template read")
	}
	t.Cleanup(func() { templates.ReadFunc = original })

	require.NoError(t, inst.writeTemplateFile(path, "config.toml", 0o644, nil, nil))
}

func TestWriteTemplateFile_OverwriteWithSameMetadataWritesBaseline(t *testing.T) {
	for _, templatePath := range []string{commandsAllowName, templateGitignoreBlock, "docs/agent-layer/CONTEXT.md"} {
		t.Run(templatePath, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, ".agent-layer", filepath.FromSlash(templatePath))
			// Change a comment without changing the size or gitignore tracking choices.
			existing := []byte(readTestTemplate(t, templatePath))
			existing[1] = 'X'
			writeTestFile(t, path, string(existing))
			before, err := os.Stat(path)
			require.NoError(t, err)
			inst := &installer{root: root, sys: RealSystem{}}
			approve := func(string) (bool, error) { return true, nil }
			require.NoError(t, inst.writeTemplateFile(path, templatePath, 0o644, approve, nil))
			// Simulate replacement on a filesystem whose timestamp did not advance.
			require.NoError(t, os.Chtimes(path, before.ModTime(), before.ModTime()))
			after, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, before.Size(), after.Size())
			require.True(t, after.ModTime().Equal(before.ModTime()), "replacement must retain size and timestamp to exercise the cached mismatch")
			require.NoError(t, inst.writeManagedBaselineIfConsistent(baselineStateSourceWrittenByUpgrade))
			state, err := readManagedBaselineState(root, inst.sys)
			require.NoError(t, err)
			require.Equal(t, baselineStateSourceWrittenByUpgrade, state.Source)
		})
	}
}

func TestWriteTemplateFile_OverwritePromptError(t *testing.T) {
	inst := &installer{sys: RealSystem{}}
	path := filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, path, "different")

	prompt := func(string) (bool, error) { return false, errors.New("prompt error") }
	err := inst.writeTemplateFile(path, "config.toml", 0o644, prompt, nil)
	require.ErrorContains(t, err, "prompt error")
}

func TestWriteTemplateFile_ReadTemplateError(t *testing.T) {
	inst := &installer{sys: RealSystem{}}
	path := filepath.Join(t.TempDir(), "file.toml")
	err := inst.writeTemplateFile(path, "nonexistent-template", 0o644, nil, nil)
	require.ErrorContains(t, err, "failed to read template")
}

func TestWriteTemplateFile_ExactMatch(t *testing.T) {
	inst := &installer{sys: RealSystem{}}
	path := filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, path, readTestTemplate(t, "config.toml"))

	overwriteCalled := false
	prompt := func(string) (bool, error) {
		overwriteCalled = true
		return false, nil
	}
	require.NoError(t, inst.writeTemplateFile(path, "config.toml", 0o644, prompt, nil))
	require.False(t, overwriteCalled, "overwrite should not have been called when file matches")
}

func TestBuildKnownPaths_Success(t *testing.T) {
	root := t.TempDir()
	known, err := (&installer{root: root, sys: RealSystem{}}).buildKnownPaths()
	require.NoError(t, err)
	require.Contains(t, known, filepath.Join(root, ".agent-layer"))
	require.Contains(t, known, filepath.Join(root, ".agent-layer", "config.toml"))
	require.Contains(t, known, filepath.Join(root, ".agent-layer", "templates", "docs"))
}

func TestWriteTemplateDirCached_Success(t *testing.T) {
	root := t.TempDir()
	docsDir := filepath.Join(root, ".agent-layer", "templates", "docs")
	require.NoError(t, os.MkdirAll(docsDir, 0o700))

	inst := &installer{root: root, sys: RealSystem{}}
	require.NoError(t, inst.writeTemplateDirCached(templateDir{templateRoot: "docs/agent-layer", destRoot: docsDir}))

	entries, err := os.ReadDir(docsDir)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
}

func TestTemplateFileMatches_GitignoreBlock(t *testing.T) {
	template := readTestTemplate(t, "gitignore.block")
	for _, tc := range []struct {
		name, content string
		want          bool
	}{
		{name: "template", content: template, want: true},
		{name: "merged tracking settings", content: customizeGitignoreTracking(template), want: true},
		{name: "custom content", content: "# custom content\nsome-pattern\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
			writeTestFile(t, blockPath, tc.content)
			info, err := os.Stat(blockPath)
			require.NoError(t, err)
			matches, err := (&installer{root: root, sys: RealSystem{}}).matchTemplate(blockPath, "gitignore.block", info)
			require.NoError(t, err)
			require.Equal(t, tc.want, matches)
		})
	}
}

func TestAppendTemplateDirDiffs_SectionAwareErrorsAndDiffs(t *testing.T) {
	root := t.TempDir()
	memoryDir := filepath.Join(root, "docs", "agent-layer")
	require.NoError(t, os.MkdirAll(filepath.Join(memoryDir, "ISSUES.md"), 0o700))

	inst := &installer{root: root, sys: RealSystem{}}
	err := inst.appendTemplateDirDiffs(map[string]struct{}{}, templateDir{
		templateRoot: "docs/agent-layer",
		destRoot:     memoryDir,
	})
	require.Error(t, err)
}

func TestAppendTemplateDirDiffs_AddsNonSectionAwareMismatch(t *testing.T) {
	root := t.TempDir()
	instructionsDir := filepath.Join(root, ".agent-layer", "templates", "docs")
	writeTestFile(t, filepath.Join(instructionsDir, "CONTEXT.md"), "custom instructions\n")

	inst := &installer{root: root, sys: RealSystem{}}
	diffs := map[string]struct{}{}
	require.NoError(t, inst.appendTemplateDirDiffs(diffs, templateDir{
		templateRoot: "docs/agent-layer",
		destRoot:     instructionsDir,
	}))
	require.Contains(t, diffs, ".agent-layer/templates/docs/CONTEXT.md")
}

func TestWriteTemplateDirCached_SectionAwareError(t *testing.T) {
	root := t.TempDir()
	memoryDir := filepath.Join(root, "docs", "agent-layer")
	writeTestFile(t, filepath.Join(memoryDir, "ISSUES.md"), "# invalid\n")

	inst := &installer{root: root, sys: RealSystem{}}
	err := inst.writeTemplateDirCached(templateDir{
		templateRoot: "docs/agent-layer",
		destRoot:     memoryDir,
	})
	require.Error(t, err)
}

func TestWriteSectionAwareTemplateFile_OverwriteBranches(t *testing.T) {
	root := t.TempDir()
	const relPath = "docs/agent-layer/ISSUES.md"
	path := filepath.Join(root, filepath.FromSlash(relPath))
	writeTestFile(t, path, "# custom header\n"+ownershipMarkerEntriesStart+"\n- custom entry\n")

	for _, tc := range []struct {
		name          string
		noOverwrite   bool
		approve       bool
		promptErr     error
		fault         func(*faultSystem)
		wantErr       string
		wantDiffCount int
	}{
		{name: "overwrite prompt error", promptErr: errors.New("prompt boom"), wantErr: "prompt boom"},
		{name: "overwrite declined records diff", wantDiffCount: 1},
		{
			name: "overwrite accepted write error", approve: true, wantErr: "failed to write",
			fault: func(sys *faultSystem) { sys.writeErrs[normalizePath(path)] = errors.New("write boom") },
		},
		{
			name: "stat error", noOverwrite: true, wantErr: "failed to stat",
			fault: func(sys *faultSystem) { sys.statErrs[normalizePath(path)] = errors.New("stat boom") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := newFaultSystem(RealSystem{})
			if tc.fault != nil {
				tc.fault(sys)
			}
			inst := &installer{root: root, sys: sys, overwrite: !tc.noOverwrite, prompter: &PromptFuncs{
				OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) { return false, tc.approve, tc.promptErr },
				OverwritePreviewFunc:           func(DiffPreview) (bool, error) { return tc.approve, nil },
			}}
			err := inst.writeSectionAwareTemplateFile(path, relPath, 0o644, relPath, ownershipMarkerEntriesStart)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, inst.diffs, tc.wantDiffCount)
		})
	}
}

func TestWriteTemplateFile_OverwriteReadOrder(t *testing.T) {
	for _, templatePath := range []string{"config.toml", "gitignore.block"} {
		t.Run(templatePath, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), templatePath)
			writeTestFile(t, path, "custom")
			sys := &promptReadErrorSystem{System: RealSystem{}, path: path, failAt: 2, err: errors.New("second read failed")}
			inst := &installer{sys: sys}
			approve := func(string) (bool, error) { return true, nil }
			err := inst.writeTemplateFile(path, templatePath, 0o644, approve, nil)
			if templatePath == "gitignore.block" {
				require.ErrorContains(t, err, "failed to read "+path+": second read failed")
				return
			}
			require.NoError(t, err)
			assertFileContent(t, path, readTestTemplate(t, templatePath))
		})
	}
}

func TestWriteTemplateFile_MissingWritesRawTemplate(t *testing.T) {
	for _, tc := range []struct {
		template string
		perm     fs.FileMode
	}{{"env", 0o600}, {"gitignore.block", 0o644}} {
		t.Run(tc.template, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nested", tc.template)
			inst := &installer{sys: RealSystem{}}
			unexpected := func(string) (bool, error) {
				t.Fatal("missing file should not prompt")
				return false, nil
			}
			require.NoError(t, inst.writeTemplateFile(path, tc.template, tc.perm, unexpected, func(string) { t.Fatal("missing file should not record a diff") }))
			assertFileContent(t, path, readTestTemplate(t, tc.template))
			info, err := os.Stat(path)
			require.NoError(t, err)
			if os.PathSeparator != '\\' && info.Mode().Perm() != tc.perm {
				t.Fatalf("permissions = %o, want %o", info.Mode().Perm(), tc.perm)
			}
		})
	}
}

func TestWriteTemplateFiles_OverwritePolicyPerFileClass(t *testing.T) {
	for _, overwrite := range []bool{false, true} {
		t.Run(map[bool]string{false: "keep", true: "overwrite"}[overwrite], func(t *testing.T) {
			root := t.TempDir()
			inst := &installer{root: root, sys: RealSystem{}, overwrite: overwrite, overwriteAll: true, overwriteAllDecided: true}
			d := inst.templates()
			seed, agentOnly, managed := d.userOwnedSeedFiles(), d.agentOnlyFiles(), d.managedTemplateFiles()
			for _, files := range [][]templateFile{seed, agentOnly, managed} {
				for _, file := range files {
					writeTestFile(t, file.path, "custom\n")
				}
			}

			require.NoError(t, inst.writeTemplateFiles())

			matchesTemplate := func(file templateFile) bool {
				t.Helper()
				matches, err := fileMatchesTemplate(RealSystem{}, file.path, file.template)
				require.NoError(t, err)
				return matches
			}
			for _, file := range seed {
				require.False(t, matchesTemplate(file), "seed file %s was overwritten", file.path)
			}
			for _, file := range agentOnly {
				require.True(t, matchesTemplate(file), "agent-only file %s was not restored", file.path)
			}
			var wantDiffs []string
			for _, file := range managed {
				require.Equal(t, overwrite, matchesTemplate(file), file.path)
				if !overwrite {
					wantDiffs = append(wantDiffs, file.path)
				}
			}
			require.Equal(t, strings.Join(wantDiffs, "\n"), strings.Join(inst.diffs, "\n"))
		})
	}
}

func TestCheckDiffEvidence_UsesSlashNormalizedTemplateMapping(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".agent-layer", "commands.allow"), "custom allowlist\n")

	err := (&installer{root: root, sys: RealSystem{}}).checkDiffEvidence(
		[]string{".agent-layer\\commands.allow"},
		map[string]string{".agent-layer/commands.allow": "missing-template"},
	)
	require.ErrorContains(t, err, "missing-template")
}

package install

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestWriteTemplateFile_NoPromptPreservesExisting(t *testing.T) {
	root := t.TempDir()
	inst := &installer{sys: RealSystem{}}
	path := filepath.Join(root, "config.toml")
	if err := os.WriteFile(path, []byte("custom"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	if err := inst.templates().writeTemplateFile(path, "config.toml", 0o644, nil, nil); err != nil {
		t.Fatalf("writeTemplateFile error: %v", err)
	}
	data, err := os.ReadFile(path) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(data) != "custom" {
		t.Fatalf("expected existing file to remain")
	}
}

func TestWriteSectionAwareTemplateFile_CreatesMissingFile(t *testing.T) {
	root := t.TempDir()
	inst := &installer{
		root: root,
		sys:  RealSystem{},
	}
	relPath := filepath.ToSlash(filepath.Join("docs", "agent-layer", "ISSUES.md"))
	destPath := filepath.Join(root, filepath.FromSlash(relPath))
	if err := inst.templates().writeSectionAwareTemplateFile(destPath, "docs/agent-layer/ISSUES.md", 0o644, relPath, ownershipMarkerEntriesStart); err != nil {
		t.Fatalf("writeSectionAwareTemplateFile: %v", err)
	}

	content, err := os.ReadFile(destPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read written section-aware file: %v", err)
	}
	if !strings.Contains(string(content), ownershipMarkerEntriesStart) {
		t.Fatalf("expected marker %q in written file", ownershipMarkerEntriesStart)
	}
}

func TestAppendTemplateFileDiffs_NormalizesRelativePath(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, `.agent-layer\commands.allow`)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("custom allowlist\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inst := &installer{root: root, sys: RealSystem{}}
	diffs := make(map[string]struct{})
	if err := inst.templates().appendTemplateFileDiffs(diffs, []templateFile{{path: path, template: "commands.allow"}}); err != nil {
		t.Fatal(err)
	}
	paths := slices.Sorted(maps.Keys(diffs))
	if len(paths) != 1 || paths[0] != commandsAllowRelPath {
		t.Fatalf("expected slash-normalized commands.allow path, got %v", paths)
	}
}

func TestWriteTemplateFile_ParentIsFileStatError(t *testing.T) {
	root := t.TempDir()
	inst := &installer{sys: RealSystem{}}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	path := filepath.Join(file, "config.toml")
	if err := inst.templates().writeTemplateFile(path, "config.toml", 0o644, nil, nil); err == nil {
		t.Fatalf("expected error for stat failure")
	}
}

func TestWriteTemplateFile_UsesCache(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	templateBytes, err := templates.Read("config.toml")
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	if err := os.WriteFile(path, templateBytes, 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	inst := &installer{sys: RealSystem{}}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config.toml: %v", err)
	}
	if _, err := inst.templates().matchTemplate(path, "config.toml", info); err != nil {
		t.Fatalf("prime cache: %v", err)
	}

	original := templates.ReadFunc
	templates.ReadFunc = func(string) ([]byte, error) {
		return nil, errors.New("unexpected template read")
	}
	t.Cleanup(func() { templates.ReadFunc = original })

	if err := inst.templates().writeTemplateFile(path, "config.toml", 0o644, nil, nil); err != nil {
		t.Fatalf("expected cached match to skip template read: %v", err)
	}
}

func TestWriteTemplateFile_OverwriteWithSameMetadataWritesBaseline(t *testing.T) {
	for _, templatePath := range []string{commandsAllowName, templateGitignoreBlock, "docs/agent-layer/CONTEXT.md"} {
		t.Run(templatePath, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, ".agent-layer", filepath.FromSlash(templatePath))
			target, err := templates.Read(templatePath)
			if err != nil {
				t.Fatalf("read template: %v", err)
			}
			// Change a comment without changing the size or gitignore tracking choices.
			existing := append([]byte(nil), target...)
			existing[1] = 'X'
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(path, existing, 0o600); err != nil {
				t.Fatalf("write existing file: %v", err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat existing file: %v", err)
			}
			inst := &installer{root: root, sys: RealSystem{}}
			approve := func(string) (bool, error) { return true, nil }
			if err := inst.templates().writeTemplateFile(path, templatePath, 0o644, approve, nil); err != nil {
				t.Fatalf("overwrite: %v", err)
			}
			// Simulate replacement on a filesystem whose timestamp did not advance.
			if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
				t.Fatalf("restore timestamp: %v", err)
			}
			after, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat replacement: %v", err)
			}
			if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
				t.Fatal("replacement must retain size and timestamp to exercise the cached mismatch")
			}
			if err := inst.writeManagedBaselineIfConsistent(BaselineStateSourceWrittenByUpgrade); err != nil {
				t.Fatalf("write baseline: %v", err)
			}
			state, err := readManagedBaselineState(root, inst.sys)
			if err != nil {
				t.Fatalf("baseline must be written after overwrite: %v", err)
			}
			if state.Source != BaselineStateSourceWrittenByUpgrade {
				t.Fatalf("baseline source = %q, want %q", state.Source, BaselineStateSourceWrittenByUpgrade)
			}
		})
	}
}

func TestWriteTemplateFile_OverwritePromptError(t *testing.T) {
	root := t.TempDir()
	inst := &installer{sys: RealSystem{}}
	path := filepath.Join(root, "config.toml")
	if err := os.WriteFile(path, []byte("different"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	prompt := func(path string) (bool, error) {
		return false, errors.New("prompt error")
	}
	err := inst.templates().writeTemplateFile(path, "config.toml", 0o644, prompt, nil)
	if err == nil || !strings.Contains(err.Error(), "prompt error") {
		t.Fatalf("expected prompt error, got %v", err)
	}
}

func TestWriteTemplateFile_ReadTemplateError(t *testing.T) {
	root := t.TempDir()
	inst := &installer{sys: RealSystem{}}
	path := filepath.Join(root, "file.toml")
	err := inst.templates().writeTemplateFile(path, "nonexistent-template", 0o644, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "failed to read template") {
		t.Fatalf("expected template read error, got %v", err)
	}
}

func TestWriteTemplateFile_ExactMatch(t *testing.T) {
	root := t.TempDir()
	inst := &installer{sys: RealSystem{}}
	path := filepath.Join(root, "config.toml")

	// First write the template
	templateBytes, err := templates.Read("config.toml")
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	if err := os.WriteFile(path, templateBytes, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Now try to write again - should succeed without calling overwrite
	overwriteCalled := false
	prompt := func(p string) (bool, error) {
		overwriteCalled = true
		return false, nil
	}
	err = inst.templates().writeTemplateFile(path, "config.toml", 0o644, prompt, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if overwriteCalled {
		t.Fatalf("overwrite should not have been called when file matches")
	}
}

func TestBuildKnownPaths_Success(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	known, err := inst.buildKnownPaths()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(known) == 0 {
		t.Fatalf("expected known paths to be populated")
	}
	// Verify some expected paths are in the set
	expectedPaths := []string{
		filepath.Join(root, ".agent-layer"),
		filepath.Join(root, ".agent-layer", "config.toml"),
		filepath.Join(root, ".agent-layer", "templates", "docs"),
	}
	for _, p := range expectedPaths {
		clean := filepath.Clean(p)
		if _, ok := known[clean]; !ok {
			t.Errorf("expected %s to be in known paths", p)
		}
	}
}

func TestWriteTemplateDirCached_Success(t *testing.T) {
	root := t.TempDir()
	instrDir := filepath.Join(root, ".agent-layer", "templates", "docs")
	if err := os.MkdirAll(instrDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	dir := templateDir{
		templateRoot: "docs/agent-layer",
		destRoot:     instrDir,
	}

	err := inst.templates().writeTemplateDirCached(dir)
	if err != nil {
		t.Fatalf("writeTemplateDirCached error: %v", err)
	}

	// Verify files were written
	entries, _ := os.ReadDir(instrDir)
	if len(entries) == 0 {
		t.Fatalf("expected instruction files")
	}
}

func TestTemplateFileMatches_GitignoreBlockMatchesTemplate(t *testing.T) {
	root := t.TempDir()
	alDir := filepath.Join(root, ".agent-layer")
	if err := os.Mkdir(alDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	blockPath := filepath.Join(alDir, "gitignore.block")
	// Write content that matches the template exactly.
	templateBytes, err := templates.Read("gitignore.block")
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	if err := os.WriteFile(blockPath, templateBytes, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	info, _ := os.Stat(blockPath)
	inst := &installer{root: root, sys: RealSystem{}}
	matches, err := inst.templates().matchTemplate(blockPath, "gitignore.block", info)
	if err != nil {
		t.Fatalf("matchTemplate error: %v", err)
	}
	if !matches {
		t.Fatalf("expected gitignore.block to match")
	}
}

func TestTemplateFileMatches_GitignoreBlockMatchesMergedTrackingSettings(t *testing.T) {
	root := t.TempDir()
	alDir := filepath.Join(root, ".agent-layer")
	if err := os.Mkdir(alDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	templateBytes, err := templates.Read("gitignore.block")
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	blockPath := filepath.Join(alDir, "gitignore.block")
	if err := os.WriteFile(blockPath, []byte(customizeGitignoreTracking(string(templateBytes))), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	info, _ := os.Stat(blockPath)
	inst := &installer{root: root, sys: RealSystem{}}
	matches, err := inst.templates().matchTemplate(blockPath, "gitignore.block", info)
	if err != nil {
		t.Fatalf("matchTemplate error: %v", err)
	}
	if !matches {
		t.Fatalf("expected customized tracking settings to match the merged template")
	}
}

func TestTemplateFileMatches_GitignoreBlockNoMatch(t *testing.T) {
	root := t.TempDir()
	alDir := filepath.Join(root, ".agent-layer")
	if err := os.Mkdir(alDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	blockPath := filepath.Join(alDir, "gitignore.block")
	// Write different content that doesn't match
	if err := os.WriteFile(blockPath, []byte("# custom content\nsome-pattern\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	info, _ := os.Stat(blockPath)
	inst := &installer{root: root, sys: RealSystem{}}
	matches, err := inst.templates().matchTemplate(blockPath, "gitignore.block", info)
	if err != nil {
		t.Fatalf("matchTemplate error: %v", err)
	}
	if matches {
		t.Fatalf("expected gitignore.block NOT to match custom content")
	}
}

func TestAppendTemplateDirDiffs_SectionAwareErrorsAndDiffs(t *testing.T) {
	root := t.TempDir()
	memoryDir := filepath.Join(root, "docs", "agent-layer")
	if err := os.MkdirAll(memoryDir, 0o700); err != nil {
		t.Fatalf("mkdir memory dir: %v", err)
	}
	issuesPath := filepath.Join(memoryDir, "ISSUES.md")
	if err := os.Mkdir(issuesPath, 0o700); err != nil {
		t.Fatalf("mkdir issues dir: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	err := inst.templates().appendTemplateDirDiffs(map[string]struct{}{}, templateDir{
		templateRoot: "docs/agent-layer",
		destRoot:     memoryDir,
	})
	if err == nil {
		t.Fatalf("expected section-aware read error")
	}
}

func TestAppendTemplateDirDiffs_AddsNonSectionAwareMismatch(t *testing.T) {
	root := t.TempDir()
	instructionsDir := filepath.Join(root, ".agent-layer", "templates", "docs")
	if err := os.MkdirAll(instructionsDir, 0o700); err != nil {
		t.Fatalf("mkdir instructions: %v", err)
	}
	targetPath := filepath.Join(instructionsDir, "CONTEXT.md")
	if err := os.WriteFile(targetPath, []byte("custom instructions\n"), 0o600); err != nil {
		t.Fatalf("write instruction: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	diffs := map[string]struct{}{}
	if err := inst.templates().appendTemplateDirDiffs(diffs, templateDir{
		templateRoot: "docs/agent-layer",
		destRoot:     instructionsDir,
	}); err != nil {
		t.Fatalf("appendTemplateDirDiffs: %v", err)
	}

	if _, ok := diffs[".agent-layer/templates/docs/CONTEXT.md"]; !ok {
		t.Fatalf("expected non-section-aware mismatch to be recorded, got %v", diffs)
	}
}

func TestWriteTemplateDirCached_SectionAwareError(t *testing.T) {
	root := t.TempDir()
	memoryDir := filepath.Join(root, "docs", "agent-layer")
	if err := os.MkdirAll(memoryDir, 0o700); err != nil {
		t.Fatalf("mkdir memory dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(memoryDir, "ISSUES.md"), []byte("# invalid\n"), 0o600); err != nil {
		t.Fatalf("write invalid issues: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	err := inst.templates().writeTemplateDirCached(templateDir{
		templateRoot: "docs/agent-layer",
		destRoot:     memoryDir,
	})
	if err == nil {
		t.Fatalf("expected section-aware error")
	}
}

func TestWriteSectionAwareTemplateFile_OverwriteBranches(t *testing.T) {
	root := t.TempDir()
	memoryDir := filepath.Join(root, "docs", "agent-layer")
	if err := os.MkdirAll(memoryDir, 0o700); err != nil {
		t.Fatalf("mkdir memory dir: %v", err)
	}
	relPath := "docs/agent-layer/ISSUES.md"
	path := filepath.Join(memoryDir, "ISSUES.md")
	content := "# custom header\n" + ownershipMarkerEntriesStart + "\n- custom entry\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write issues: %v", err)
	}

	t.Run("overwrite prompt error", func(t *testing.T) {
		inst := &installer{
			root:      root,
			sys:       RealSystem{},
			overwrite: true,
			prompter: &PromptFuncs{
				OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) { return false, false, errors.New("prompt boom") },
			},
		}
		err := inst.templates().writeSectionAwareTemplateFile(path, "docs/agent-layer/ISSUES.md", 0o644, relPath, ownershipMarkerEntriesStart)
		if err == nil || !strings.Contains(err.Error(), "prompt boom") {
			t.Fatalf("expected overwrite prompt error, got %v", err)
		}
	})

	t.Run("overwrite declined records diff", func(t *testing.T) {
		inst := &installer{
			root:      root,
			sys:       RealSystem{},
			overwrite: true,
			prompter: &PromptFuncs{
				OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) { return false, false, nil },
				OverwritePreviewFunc:           func(DiffPreview) (bool, error) { return false, nil },
			},
		}
		err := inst.templates().writeSectionAwareTemplateFile(path, "docs/agent-layer/ISSUES.md", 0o644, relPath, ownershipMarkerEntriesStart)
		if err != nil {
			t.Fatalf("writeSectionAwareTemplateFile: %v", err)
		}
		if len(inst.diffs) == 0 {
			t.Fatalf("expected diff to be recorded when overwrite is declined")
		}
	})

	t.Run("overwrite accepted write error", func(t *testing.T) {
		sys := newFaultSystem(RealSystem{})
		sys.writeErrs[normalizePath(path)] = errors.New("write boom")
		inst := &installer{
			root:      root,
			sys:       sys,
			overwrite: true,
			prompter: &PromptFuncs{
				OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) { return false, true, nil },
				OverwritePreviewFunc:           func(DiffPreview) (bool, error) { return true, nil },
			},
		}
		err := inst.templates().writeSectionAwareTemplateFile(path, "docs/agent-layer/ISSUES.md", 0o644, relPath, ownershipMarkerEntriesStart)
		if err == nil || !strings.Contains(err.Error(), "failed to write") {
			t.Fatalf("expected write error, got %v", err)
		}
	})

	t.Run("stat error", func(t *testing.T) {
		sys := newFaultSystem(RealSystem{})
		sys.statErrs[normalizePath(path)] = errors.New("stat boom")
		inst := &installer{root: root, sys: sys}
		err := inst.templates().writeSectionAwareTemplateFile(path, "docs/agent-layer/ISSUES.md", 0o644, relPath, ownershipMarkerEntriesStart)
		if err == nil || !strings.Contains(err.Error(), "failed to stat") {
			t.Fatalf("expected stat error, got %v", err)
		}
	})
}

func TestWriteTemplateFile_OverwriteReadOrder(t *testing.T) {
	for _, templatePath := range []string{"config.toml", "gitignore.block"} {
		t.Run(templatePath, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), templatePath)
			if err := os.WriteFile(path, []byte("custom"), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			sys := &promptReadErrorSystem{System: RealSystem{}, path: path, failAt: 2, err: errors.New("second read failed")}
			inst := &installer{sys: sys}
			approve := func(string) (bool, error) { return true, nil }
			err := inst.templates().writeTemplateFile(path, templatePath, 0o644, approve, nil)
			if templatePath == "gitignore.block" {
				if err == nil || !strings.Contains(err.Error(), "failed to read "+path+": second read failed") {
					t.Fatalf("expected overwrite read error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("overwrite: %v", err)
			}
			got, err := os.ReadFile(path) // #nosec G304 -- path is constructed from test-controlled inputs.
			if err != nil {
				t.Fatalf("read updated file: %v", err)
			}
			want, err := templates.Read(templatePath)
			if err != nil {
				t.Fatalf("read template: %v", err)
			}
			if string(got) != string(want) {
				t.Fatalf("overwrite did not write raw template")
			}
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
			if err := inst.templates().writeTemplateFile(path, tc.template, tc.perm, unexpected, func(string) { t.Fatal("missing file should not record a diff") }); err != nil {
				t.Fatalf("write: %v", err)
			}
			got, err := os.ReadFile(path) // #nosec G304 -- path is constructed from test-controlled inputs.
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			want, err := templates.Read(tc.template)
			if err != nil {
				t.Fatalf("read template: %v", err)
			}
			if string(got) != string(want) {
				t.Fatal("missing file should receive raw template")
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat: %v", err)
			}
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
			tm := inst.templates()
			seed, agentOnly, managed := tm.userOwnedSeedFiles(), tm.agentOnlyFiles(), tm.managedTemplateFiles()
			for _, files := range [][]templateFile{seed, agentOnly, managed} {
				for _, file := range files {
					if err := os.MkdirAll(filepath.Dir(file.path), 0o700); err != nil {
						t.Fatalf("mkdir: %v", err)
					}
					if err := os.WriteFile(file.path, []byte("custom\n"), 0o600); err != nil {
						t.Fatalf("write %s: %v", file.path, err)
					}
				}
			}

			if err := tm.writeTemplateFiles(); err != nil {
				t.Fatalf("writeTemplateFiles: %v", err)
			}

			matchesTemplate := func(file templateFile) bool {
				t.Helper()
				matches, err := fileMatchesTemplate(RealSystem{}, file.path, file.template)
				if err != nil {
					t.Fatalf("match %s: %v", file.path, err)
				}
				return matches
			}
			for _, file := range seed {
				if matchesTemplate(file) {
					t.Fatalf("seed file %s was overwritten", file.path)
				}
			}
			for _, file := range agentOnly {
				if !matchesTemplate(file) {
					t.Fatalf("agent-only file %s was not restored", file.path)
				}
			}
			var wantDiffs []string
			for _, file := range managed {
				if matchesTemplate(file) != overwrite {
					t.Fatalf("managed file %s overwritten = %v, want %v", file.path, !overwrite, overwrite)
				}
				if !overwrite {
					wantDiffs = append(wantDiffs, file.path)
				}
			}
			if strings.Join(inst.diffs, "\n") != strings.Join(wantDiffs, "\n") {
				t.Fatalf("diffs = %v, want %v", inst.diffs, wantDiffs)
			}
		})
	}
}

func TestCheckDiffEvidence_UsesSlashNormalizedTemplateMapping(t *testing.T) {
	root := t.TempDir()
	allowPath := filepath.Join(root, ".agent-layer", "commands.allow")
	if err := os.MkdirAll(filepath.Dir(allowPath), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	if err := os.WriteFile(allowPath, []byte("custom allowlist\n"), 0o600); err != nil {
		t.Fatalf("write commands.allow: %v", err)
	}

	inst := &installer{
		root: root,
		sys:  RealSystem{},
	}
	err := inst.templates().checkDiffEvidence(
		[]string{".agent-layer\\commands.allow"},
		map[string]string{
			".agent-layer/commands.allow": "missing-template",
		},
	)
	if err == nil {
		t.Fatal("expected template-read error when slash-normalized mapping is used")
	}
	if !strings.Contains(err.Error(), "missing-template") {
		t.Fatalf("expected missing-template error, got %v", err)
	}
}

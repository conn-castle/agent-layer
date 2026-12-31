package install

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/launchers"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

func TestRunCreatesStructure(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}}))

	for _, path := range []string{
		filepath.Join(root, ".agent-layer", "config.toml"),
		filepath.Join(root, ".agent-layer", "commands.allow"),
		filepath.Join(root, ".agent-layer", ".env"),
		filepath.Join(root, ".agent-layer", ".gitignore"),
		filepath.Join(root, ".agent-layer", "gitignore.block"),
		filepath.Join(root, ".agent-layer", "instructions"),
		filepath.Join(root, ".agent-layer", "skills"),
		filepath.Join(root, projectpaths.Working),
		filepath.Join(root, projectpaths.Cache),
		filepath.Join(root, projectpaths.Worktrees),
	} {
		_, err := os.Stat(path)
		require.NoError(t, err)
	}
	requireAbsent(t,
		filepath.Join(root, ".agent-layer", "claude-statusline.sh"),
		filepath.Join(root, ".agent-layer", "codex-statusline.toml"),
		filepath.Join(root, "docs", "agent-layer", "BACKLOG.md"),
		filepath.Join(root, "docs", "agent-layer", "ISSUES.md"),
		filepath.Join(root, ".agent-layer", "instructions", "00_rules.md"),
		filepath.Join(root, ".agent-layer", "skills", "implement", "SKILL.md"),
	)
	require.Contains(t, readTestFile(t, filepath.Join(root, ".gitignore")), gitignoreStart)
}

func TestRunUpgradePreservesGitignoreTrackingSettings(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}}))

	blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	writeTestFile(t, blockPath, customizeGitignoreTracking(readTestFile(t, blockPath)))

	require.NoError(t, Run(root, Options{System: RealSystem{}, Overwrite: true, Prompter: autoApprovePrompter()}))

	settings, err := parseGitignoreTrackingSettings(readTestFile(t, blockPath))
	require.NoError(t, err)
	require.True(t, settings.TrackAgentLayerDir, "tracking settings changed during upgrade: %+v", settings)
	require.False(t, settings.TrackDocsAgentLayerDir, "tracking settings changed during upgrade: %+v", settings)

	lines := strings.Split(readTestFile(t, filepath.Join(root, ".gitignore")), "\n")
	require.NotContains(t, lines, agentLayerGitignorePattern)
	require.Contains(t, lines, docsAgentLayerGitignorePattern)
}

func TestRunDoesNotInspectDisposableClientSkillRoots(t *testing.T) {
	t.Run("init", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, ".claude", "skills", "manual", "SKILL.md"), "manual")
		require.NoError(t, Run(root, Options{System: RealSystem{}}))
	})

	t.Run("upgrade supported source", func(t *testing.T) {
		root := seedRepoForTest(t)
		writeTestFile(t, filepath.Join(root, ".agents", "skills", "manual", "SKILL.md"), "manual")

		require.NoError(t, Run(root, Options{System: RealSystem{}, Overwrite: true, Prompter: autoApprovePrompter(), PinVersion: "0.16.1"}))
		assertFileContent(t, filepath.Join(root, ".agent-layer", "al.version"), "0.16.1\n")
	})
}

func TestRunUpgradeWritesVSCodeLaunchersOnlyWhenVSCodeEnabled(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%v", enabled), func(t *testing.T) {
			root := seedRepoForTest(t)
			if !enabled {
				configPath := filepath.Join(root, ".agent-layer", "config.toml")
				data := readTestFile(t, configPath)
				updated := strings.Replace(data, "[agents.vscode]\nenabled = true", "[agents.vscode]\nenabled = false", 1)
				require.NotEqual(t, data, updated)
				writeTestFile(t, configPath, updated)
			}
			launcherPaths := launchers.VSCodePaths(root).All()
			for _, path := range launcherPaths {
				require.NoError(t, os.RemoveAll(path), path)
			}

			require.NoError(t, upgradeForTest(root, RealSystem{}))

			if !enabled {
				requireAbsent(t, launcherPaths...)
				return
			}
			for _, path := range launcherPaths {
				_, err := os.Stat(path)
				require.NoError(t, err)
			}
		})
	}
}

func TestWriteVSCodeLaunchers_ConfigBranches(t *testing.T) {
	t.Run("missing config is a no-op", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, (&installer{root: root, sys: RealSystem{}}).writeVSCodeLaunchers())
		requireAbsent(t, launchers.VSCodePaths(root).Command)
	})

	t.Run("invalid config fails", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, ".agent-layer", "config.toml"), "[agents.vscode\n")
		err := (&installer{root: root, sys: RealSystem{}}).writeVSCodeLaunchers()
		require.ErrorContains(t, err, "config")
	})
}

func TestRunWritesPinVersion(t *testing.T) {
	root := seedRepoForTest(t)
	assertFileContent(t, filepath.Join(root, ".agent-layer", "al.version"), "1.0.0\n")
}

func TestRunPinVersionDoesNotOverwriteWithoutFlag(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".agent-layer", "al.version")
	writeTestFile(t, path, "0.4.0\n")
	require.NoError(t, Run(root, Options{PinVersion: "1.0.0", System: RealSystem{}}))
	assertFileContent(t, path, "0.4.0\n")
}

func TestRunRejectsInvalidPinVersion(t *testing.T) {
	for _, pin := range []string{"dev", "invalid-version"} {
		require.Error(t, Run(t.TempDir(), Options{PinVersion: pin, System: RealSystem{}}), pin)
	}
}

func TestRunWithExistingDifferentFiles(t *testing.T) {
	root := t.TempDir()

	// First run to create structure.
	require.NoError(t, Run(root, Options{System: RealSystem{}}))

	// Modify a managed file to differ from template.
	allowPath := filepath.Join(root, ".agent-layer", "commands.allow")
	writeTestFile(t, allowPath, "# custom allow\n")

	// Second run without overwrite - should complete but record diff.
	require.NoError(t, Run(root, Options{Overwrite: false, System: RealSystem{}}))

	// Verify file was not overwritten.
	assertFileContent(t, allowPath, "# custom allow\n")
}

func TestRunWithOverwrite(t *testing.T) {
	root := t.TempDir()

	// First run to create structure.
	require.NoError(t, Run(root, Options{System: RealSystem{}}))

	// Modify user-owned files to differ from templates.
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	customConfig := "[notifications]\nchime = false\n\n[agents.antigravity]\nenabled = false\n\n[agents.claude]\nstatusline = false\n\n[agents.codex]\nstatusline = false\nlocal_config_dir = false\n\n[agents.grok]\nenabled = false\nlocal_config_dir = true\n\n[agents.muse]\nenabled = false\n"
	writeTestFile(t, configPath, customConfig)
	envPath := filepath.Join(root, ".agent-layer", ".env")
	writeTestFile(t, envPath, "AL_EXAMPLE=custom\n")
	claudeStatuslinePath := filepath.Join(root, ".agent-layer", "claude-statusline.sh")
	writeTestFile(t, claudeStatuslinePath, "# custom claude statusline\n")
	codexStatuslinePath := filepath.Join(root, ".agent-layer", "codex-statusline.toml")
	writeTestFile(t, codexStatuslinePath, "# custom codex statusline\n")

	// Narrow the repository-owned allowlist.
	allowPath := filepath.Join(root, ".agent-layer", "commands.allow")
	writeTestFile(t, allowPath, "git status\n")

	// Run with overwrite - managed files should be replaced, user-owned files preserved.
	require.NoError(t, Run(root, Options{Overwrite: true, Prompter: autoApprovePrompter(), System: RealSystem{}}))

	// Verify user-owned files were not overwritten.
	assertFileContent(t, configPath, customConfig)

	assertFileContent(t, envPath, "AL_EXAMPLE=custom\n")
	assertFileContent(t, claudeStatuslinePath, "# custom claude statusline\n")
	assertFileContent(t, codexStatuslinePath, "# custom codex statusline\n")

	assertFileContent(t, allowPath, "git status\n")
}

func TestRunWithOverwriteDeletesUnknownsWhenApproved(t *testing.T) {
	root := t.TempDir()

	require.NoError(t, Run(root, Options{System: RealSystem{}}))

	unknownPath := filepath.Join(root, ".agent-layer", "custom.txt")
	writeTestFile(t, unknownPath, "custom")

	require.NoError(t, Run(root, Options{Overwrite: true, Prompter: autoApprovePrompter(), System: RealSystem{}}))

	requireAbsent(t, unknownPath)
}

func TestRunWithOverwritePromptsUnknownDeletion(t *testing.T) {
	root := t.TempDir()

	require.NoError(t, Run(root, Options{System: RealSystem{}}))

	unknownPath := filepath.Join(root, ".agent-layer", "custom.txt")
	writeTestFile(t, unknownPath, "custom")

	var deleteAllPaths []string
	var deletePrompted []string
	prompter := autoApprovePrompter()
	prompter.DeleteUnknownAllFunc = func(paths []string) (bool, error) {
		deleteAllPaths = append([]string(nil), paths...)
		return false, nil
	}
	prompter.DeleteUnknownFunc = func(path string) (bool, error) {
		deletePrompted = append(deletePrompted, path)
		return true, nil
	}
	require.NoError(t, Run(root, Options{Overwrite: true, Prompter: prompter, System: RealSystem{}}))

	requireAbsent(t, unknownPath)
	want := []string{filepath.Join(".agent-layer", "custom.txt")}
	require.Equal(t, want, deleteAllPaths)
	require.Equal(t, want, deletePrompted)
}

func TestRunWithOverwriteMissingPrompt(t *testing.T) {
	require.Error(t, Run(t.TempDir(), Options{Overwrite: true, System: RealSystem{}}))
}

func TestRunWithOverwritePromptDecline(t *testing.T) {
	root := t.TempDir()

	// First run to create structure.
	require.NoError(t, Run(root, Options{System: RealSystem{}}))

	// Modify a file to differ from template.
	blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	writeTestFile(t, blockPath, "# custom block\n")

	var prompted []string
	prompter := autoApprovePrompter()
	prompter.OverwriteAllUnifiedPreviewFunc = func([]DiffPreview, []DiffPreview) (bool, bool, error) { return false, false, nil }
	prompter.OverwritePreviewFunc = func(preview DiffPreview) (bool, error) {
		prompted = append(prompted, preview.Path)
		return false, nil
	}
	require.NoError(t, Run(root, Options{Overwrite: true, Prompter: prompter, System: RealSystem{}}))

	assertFileContent(t, blockPath, "# custom block\n")
	require.Equal(t, []string{filepath.Join(".agent-layer", "gitignore.block")}, prompted)
}

func TestShouldOverwrite_UsesMemoryPrompt(t *testing.T) {
	for _, applyMemory := range []bool{false, true} {
		t.Run(fmt.Sprintf("memory=%v", applyMemory), func(t *testing.T) {
			root := t.TempDir()
			memoryPath := filepath.Join(root, "docs", "agent-layer", "ISSUES.md")
			writeTestFile(t, memoryPath, "# custom header\n<!-- ENTRIES START -->\n")
			called := false
			inst := &installer{
				root: root, overwrite: true, sys: RealSystem{},
				prompter: &PromptFuncs{
					OverwriteAllUnifiedPreviewFunc: func(managed, memory []DiffPreview) (bool, bool, error) {
						called = true
						require.NotEmpty(t, memory)
						return !applyMemory, applyMemory, nil
					},
					OverwritePreviewFunc: func(DiffPreview) (bool, error) { return false, nil },
				},
			}
			ok, err := inst.shouldOverwrite(memoryPath)
			require.NoError(t, err)
			require.Equal(t, applyMemory, ok)
			require.True(t, called, "memory decision = (%v, %v), callback called=%v, want %v", ok, err, called, applyMemory)
		})
	}
}

func TestListManagedDiffs_GitignoreBlock(t *testing.T) {
	template := readTestTemplate(t, "gitignore.block")
	blockPath := filepath.Join(".agent-layer", "gitignore.block")
	listDiffs := func(t *testing.T, block string) []string {
		t.Helper()
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, blockPath), block)
		diffs, err := (&installer{root: root, sys: RealSystem{}}).listManagedDiffs()
		require.NoError(t, err)
		return diffs
	}

	t.Run("rendered block with its hash is a diff", func(t *testing.T) {
		require.Equal(t, []string{blockPath}, listDiffs(t, renderGitignoreBlock(normalizeGitignoreBlock(template))))
	})
	t.Run("tracking settings are not diffs", func(t *testing.T) {
		require.NotContains(t, listDiffs(t, customizeGitignoreTracking(template)), blockPath)
	})
}

func TestWriteVersionFile_ExistingPin(t *testing.T) {
	for _, tc := range []struct {
		name, existing, want string
		overwrite            bool
	}{
		{name: "empty is repaired", existing: "", want: "1.0.0\n"},
		{name: "corrupt is repaired", existing: "not-a-version\n", want: "1.0.0\n"},
		{name: "commented matching pin is unchanged", existing: "# team pin\n\nv1.0.0\n", want: "# team pin\n\nv1.0.0\n", overwrite: true},
		{name: "valid pin requires overwrite", existing: "0.9.0\n", want: "0.9.0\n"},
		// Updating the pin is the point of running an upgrade, so it is written
		// without prompting; the installer has no prompter here.
		{name: "upgrade replaces the pin without prompting", existing: "0.9.0", want: "1.0.0\n", overwrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, ".agent-layer", "al.version")
			writeTestFile(t, path, tc.existing)

			var warnings bytes.Buffer
			inst := &installer{root: root, pinVersion: "1.0.0", overwrite: tc.overwrite, sys: RealSystem{}}
			if tc.existing == tc.want {
				inst.warnWriter = &warnings // Repairs warn on the default writer.
			}
			require.NoError(t, inst.writeVersionFile())

			assertFileContent(t, path, tc.want)
			if tc.existing == tc.want {
				require.Empty(t, warnings.String())
				// al.version changes are expected during upgrades and must not be
				// surfaced as diffs.
				require.Empty(t, inst.diffs)
			}
		})
	}
}

func TestRun_SectionAwareOverwritePreservesUserEntries(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}}))
	seedWorkflowBundleForTest(t, root)

	issuesPath := filepath.Join(root, "docs", "agent-layer", "ISSUES.md")
	updated := strings.Replace(readTestFile(t, issuesPath), "# Issues", "# Issues (local old header)", 1)
	updated += "\n- Issue 2099-01-01 localtest: keep me\n    Priority: Low. Area: tests.\n    Description: local entry.\n    Next step: keep.\n"
	writeTestFile(t, issuesPath, updated)

	require.NoError(t, Run(root, Options{Overwrite: true, Prompter: autoApprovePrompter(), System: RealSystem{}}))

	finalText := readTestFile(t, issuesPath)
	require.NotContains(t, finalText, "# Issues (local old header)")
	require.Contains(t, finalText, "localtest: keep me")
}

func TestRun_OverwriteAllDeclineFallsBackToPerFileDiffPreview(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}}))

	managedPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	updated := readTestFile(t, managedPath) + "\n# local customization\n"
	writeTestFile(t, managedPath, updated)

	batchPromptCalled := false
	perFilePromptCalled := false
	sawManagedInBatch := false

	opts := Options{
		Overwrite: true,
		Prompter: &PromptFuncs{
			OverwriteAllUnifiedPreviewFunc: func(previews, memory []DiffPreview) (bool, bool, error) {
				batchPromptCalled = true
				for _, preview := range previews {
					if preview.Path != ".agent-layer/gitignore.block" {
						continue
					}
					sawManagedInBatch = true
					require.NotEqual(t, "", strings.TrimSpace(preview.UnifiedDiff), preview.Path)
				}
				return false, false, nil
			},
			OverwritePreviewFunc: func(preview DiffPreview) (bool, error) {
				perFilePromptCalled = true
				require.Equal(t, ".agent-layer/gitignore.block", preview.Path)
				require.NotEqual(t, "", strings.TrimSpace(preview.UnifiedDiff))
				return false, nil
			},
			DeleteUnknownAllFunc: func([]string) (bool, error) { return false, nil },
			DeleteUnknownFunc:    func(string) (bool, error) { return false, nil },
		},
		System: RealSystem{},
	}

	require.NoError(t, Run(root, opts))
	require.True(t, batchPromptCalled, "expected overwrite-all batch prompt to be called")
	require.True(t, sawManagedInBatch, "expected overwrite-all batch prompt to include managed file preview")
	require.True(t, perFilePromptCalled, "expected per-file prompt after declining overwrite-all batch prompt")

	assertFileContent(t, managedPath, updated)
}

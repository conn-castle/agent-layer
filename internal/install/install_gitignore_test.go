package install

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/tools/gitignorecheck"
)

func TestRenderGitignoreBlock_UsesSyncGuidance(t *testing.T) {
	rendered := renderGitignoreBlock("foo\n")
	require.Contains(t, rendered, "re-run `al sync`")
	require.NotContains(t, rendered, "al init")
}

func TestEnsureGitignoreCreatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".gitignore")
	require.NoError(t, EnsureGitignore(RealSystem{}, path, "al\n"))
	got := readTestFile(t, path)
	// Assert hand-written structural invariants of a freshly created file so a
	// defect in the render/wrap helpers (dropped marker, missing header, absent
	// hash, lost block body) actually fails the test — re-deriving `expected`
	// from the same helpers would mutate both sides together and never fail.
	for _, line := range []string{
		"# >>> agent-layer",
		"# Managed by Agent Layer. To customize, edit .agent-layer/gitignore.block",
		"# and re-run `al sync` to apply changes.",
		"al",
		"# <<< agent-layer",
	} {
		require.Contains(t, got, line+"\n", line)
	}
	require.Contains(t, got, "# Template hash: ")
	// The managed block must start at the start marker and the body must follow
	// the header (start marker before hash before header before the block body).
	startIdx := strings.Index(got, "# >>> agent-layer")
	hashIdx := strings.Index(got, "# Template hash: ")
	bodyIdx := strings.Index(got, "\nal\n")
	endIdx := strings.Index(got, "# <<< agent-layer")
	if startIdx != 0 || startIdx >= hashIdx || hashIdx >= bodyIdx || bodyIdx >= endIdx {
		t.Fatalf("unexpected ordering of marker/hash/header/body/end markers: %q", got)
	}
	require.True(t, strings.HasSuffix(got, "# <<< agent-layer\n"), "expected exactly one trailing newline after end marker, got %q", got)
	require.False(t, strings.HasSuffix(got, "\n\n"), "expected exactly one trailing newline after end marker, got %q", got)
}

func TestEnsureGitignoreReplacesOrAppendsBlock(t *testing.T) {
	for name, original := range map[string]string{
		"replaces": "keep\n# >>> agent-layer\nold\n# <<< agent-layer\nend\n",
		"appends":  "keep\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".gitignore")
			writeTestFile(t, path, original)
			// No markers in the block - EnsureGitignore adds them.
			require.NoError(t, EnsureGitignore(RealSystem{}, path, "new\n"))
			data := readTestFile(t, path)
			require.Contains(t, data, "new")
			require.NotContains(t, data, "old")
		})
	}
}

func TestEnsureGitignoreRejectsCorruptManagedMarkersWithoutMutation(t *testing.T) {
	for _, test := range []struct {
		name    string
		content string
	}{
		{name: "orphaned start", content: "keep\n# >>> agent-layer\nuser-content\n"},
		{name: "orphaned end", content: "keep\n# <<< agent-layer\nuser-content\n"},
		{name: "inverted", content: "# <<< agent-layer\nuser-content\n# >>> agent-layer\n"},
		{name: "duplicate start", content: "# >>> agent-layer\nold\n# >>> agent-layer\nuser-content\n# <<< agent-layer\n"},
		{name: "duplicate end", content: "# >>> agent-layer\nold\n# <<< agent-layer\nuser-content\n# <<< agent-layer\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".gitignore")
			writeTestFile(t, path, test.content)
			err := EnsureGitignore(RealSystem{}, path, "new\n")
			require.ErrorContains(t, err, "# >>> agent-layer")
			require.ErrorContains(t, err, "# <<< agent-layer")
			assertFileContent(t, path, test.content)
		})
	}
}

func TestEnsureGitignoreSingleBlankLineAfterBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".gitignore")
	writeTestFile(t, path, "keep\n# >>> agent-layer\nold\n# <<< agent-layer\n\n\nnext\n")
	require.NoError(t, EnsureGitignore(RealSystem{}, path, "new\n"))
	firstRun := readTestFile(t, path)
	// The input had TWO blank lines between the old end marker and `next`; the
	// merge must collapse them to exactly one. Assert that hand-written
	// invariant directly instead of re-deriving the expected output from the
	// same production function (which could never catch a collapse defect).
	require.Contains(t, firstRun, "# <<< agent-layer\n\nnext\n")
	require.NotContains(t, firstRun, "# <<< agent-layer\n\n\n")
	require.True(t, strings.HasPrefix(firstRun, "keep\n"), "expected pre-block content to be preserved, got %q", firstRun)
	require.NotContains(t, firstRun, "old")

	// Re-running must be idempotent: a second apply produces byte-identical
	// content (no drift, no extra blank lines accumulating).
	require.NoError(t, EnsureGitignore(RealSystem{}, path, "new\n"))
	assertFileContent(t, path, firstRun)
}

func TestEnsureGitignoreReadError(t *testing.T) {
	// A directory at the path makes the read fail.
	require.Error(t, EnsureGitignore(RealSystem{}, t.TempDir(), "content\n"))
}

func TestUpdateGitignoreMissingBlock(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
	inst := &installer{root: root, sys: RealSystem{}}
	require.Error(t, inst.updateGitignore())
}

func TestUpdateGitignoreRejectsManagedMarkers(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".agent-layer", "gitignore.block"), "# >>> agent-layer\n# Template hash: abc\ncontent\n# <<< agent-layer\n")
	inst := &installer{root: root, sys: RealSystem{}}
	require.ErrorContains(t, inst.updateGitignore(), "gitignore block")
}

func TestWriteTemplateFile_GitignoreBlockWithoutOverwrite(t *testing.T) {
	template := readTestTemplate(t, "gitignore.block")
	for _, tc := range []struct {
		name, content string
		wantDiff      bool
	}{
		{name: "template is kept verbatim", content: normalizeGitignoreBlock(template)},
		{name: "tracking-only change is not a diff", content: customizeGitignoreTracking(template)},
		{name: "custom content is preserved and recorded", content: "# custom content\n/my-custom-path/\n", wantDiff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &installer{sys: RealSystem{}}
			path := filepath.Join(t.TempDir(), ".agent-layer", "gitignore.block")
			writeTestFile(t, path, tc.content)

			// Recording a diff is optional.
			require.NoError(t, inst.writeTemplateFile(path, "gitignore.block", 0o644, nil, nil))
			assertFileContent(t, path, tc.content)

			var recorded, want []string
			if tc.wantDiff {
				want = []string{path}
			}
			require.NoError(t, inst.writeTemplateFile(path, "gitignore.block", 0o644, nil, func(p string) {
				recorded = append(recorded, p)
			}))
			require.Equal(t, want, recorded)
			assertFileContent(t, path, tc.content)
		})
	}
}

func TestWriteTemplateFile_GitignoreBlockMergesTrackingSettingsIntoTemplateUpdate(t *testing.T) {
	inst := &installer{sys: RealSystem{}}
	path := filepath.Join(t.TempDir(), ".agent-layer", "gitignore.block")
	writeTestFile(t, path, customizeGitignoreTracking(readTestTemplate(t, "gitignore.block")))

	originalRead := templates.ReadFunc
	templates.ReadFunc = func(templatePath string) ([]byte, error) {
		data, readErr := originalRead(templatePath)
		if readErr != nil || templatePath != "gitignore.block" {
			return data, readErr
		}
		return append(data, []byte("\n/new-generated-output/\n")...), nil
	}
	t.Cleanup(func() { templates.ReadFunc = originalRead })

	approve := func(string) (bool, error) { return true, nil }
	require.NoError(t, inst.writeTemplateFile(path, "gitignore.block", 0o644, approve, nil))
	updated := readTestFile(t, path)
	settings, err := parseGitignoreTrackingSettings(updated)
	require.NoError(t, err)
	require.True(t, settings.TrackAgentLayerDir, "tracking settings changed: %+v", settings)
	require.False(t, settings.TrackDocsAgentLayerDir, "tracking settings changed: %+v", settings)
	require.Contains(t, updated, "/new-generated-output/")
}

func customizeGitignoreTracking(content string) string {
	customized := strings.Replace(content, agentLayerGitignorePattern, "# "+agentLayerGitignorePattern, 1)
	return customized + docsAgentLayerGitignorePattern + "\n"
}

func TestGitignoreTrackingSettings(t *testing.T) {
	t.Run("missing patterns are tracked", func(t *testing.T) {
		settings, err := parseGitignoreTrackingSettings("# unrelated\n")
		require.NoError(t, err)
		require.True(t, settings.TrackAgentLayerDir, "missing patterns should be tracked: %+v", settings)
		require.True(t, settings.TrackDocsAgentLayerDir, "missing patterns should be tracked: %+v", settings)
	})

	t.Run("unsupported inline comment is rejected", func(t *testing.T) {
		content := agentLayerGitignorePattern + " # local reason\n"
		_, err := parseGitignoreTrackingSettings(content)
		require.ErrorContains(t, err, "unsupported inline comment")
		require.ErrorContains(t, err, agentLayerGitignorePattern)
		_, err = applyGitignoreTrackingSettings(content, gitignoreTrackingSettings{})
		require.ErrorContains(t, err, "unsupported inline comment")
	})

	t.Run("full-line comments with extra text stay tracked", func(t *testing.T) {
		settings, err := parseGitignoreTrackingSettings("# " + agentLayerGitignorePattern + " # local reason\n")
		require.NoError(t, err)
		require.True(t, settings.TrackAgentLayerDir, "a commented pattern should remain tracked")
	})

	t.Run("duplicate source and template patterns fail", func(t *testing.T) {
		for _, pattern := range []string{agentLayerGitignorePattern, docsAgentLayerGitignorePattern} {
			content := pattern + "\n# " + pattern + "\n"
			_, err := parseGitignoreTrackingSettings(content)
			require.ErrorContains(t, err, "managed gitignore block", content)
			_, err = applyGitignoreTrackingSettings(content, gitignoreTrackingSettings{})
			require.ErrorContains(t, err, "managed gitignore block", content)
		}
	})

	t.Run("missing ignored patterns are appended", func(t *testing.T) {
		next, err := applyGitignoreTrackingSettings("# unrelated\n", gitignoreTrackingSettings{})
		require.NoError(t, err)
		require.Contains(t, next, "\n"+agentLayerGitignorePattern+"\n")
		require.Contains(t, next, "\n"+docsAgentLayerGitignorePattern+"\n")
	})
}

func TestSplitLines(t *testing.T) {
	require.Empty(t, splitLines(""))
	require.Equal(t, []string{"a", "b", "c"}, splitLines("a\r\nb\rc"))
}

func TestRepairGitignoreBlock(t *testing.T) {
	root := t.TempDir()
	blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	writeTestFile(t, blockPath, "# >>> agent-layer\nbad\n")
	writeTestFile(t, filepath.Join(root, ".gitignore"), "existing\n")

	require.NoError(t, RepairGitignoreBlock(root, RepairGitignoreBlockOptions{System: RealSystem{}}))

	assertFileContent(t, blockPath, readTestTemplate(t, "gitignore.block"))
	gitignore := readTestFile(t, filepath.Join(root, ".gitignore"))
	require.Contains(t, gitignore, "# >>> agent-layer")
	require.Contains(t, gitignore, "# <<< agent-layer")
}

// initGitRepo initializes root without the user's Git template. RunGit resolves
// the repository from root, never from an inherited GIT_DIR: git exports it to
// hooks, so under pre-commit a fixture would otherwise re-initialize the
// developer's own checkout.
func initGitRepo(t *testing.T, root string) {
	t.Helper()
	testutil.RunGit(t, root, "-c", "init.templateDir=", "init", "--quiet")
}

// gitIgnores reports whether the ignore files in root exclude path, failing t
// when Git cannot tell.
func gitIgnores(t *testing.T, root, path string) bool {
	t.Helper()
	cmd := exec.Command("git", "-c", "core.excludesFile=", "-C", root, "check-ignore", "--no-index", "--quiet", "--", path) // #nosec G204 -- fixed test command and test-controlled path.
	cmd.Env = gitenv.WithoutDiscovery()
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && (!errors.As(err, &exitErr) || exitErr.ExitCode() != 1) {
		t.Fatalf("check ignore status for %q: %v", path, err)
	}
	return err == nil
}

func TestRepairedGitignoreProtectsMuseGeneratedSecrets(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
	require.NoError(t, RepairGitignoreBlock(root, RepairGitignoreBlockOptions{System: RealSystem{}}))
	initGitRepo(t, root)
	for _, path := range []string{".mcp.json", ".mcp.json.tmp-123456", ".muse/agent-layer-policy.json"} {
		assert.True(t, gitIgnores(t, root, path), "generated private artifact %s is not ignored", path)
	}
}

func TestRepairedGitignoreKeepsHandAuthoredRootClaudeTracked(t *testing.T) {
	root := t.TempDir()
	// The Claude shim moved in v0.17.1. Blocks written before that release
	// still ignore root CLAUDE.md.
	writeTestFile(t, filepath.Join(root, ".agent-layer", "gitignore.block"), "/.agent-layer/\n/AGENTS.md\n/CLAUDE.md\n")
	require.NoError(t, RepairGitignoreBlock(root, RepairGitignoreBlockOptions{System: RealSystem{}}))
	initGitRepo(t, root)
	require.True(t, gitIgnores(t, root, "AGENTS.md"))
	require.False(t, gitIgnores(t, root, "CLAUDE.md"), "hand-authored root CLAUDE.md must not be ignored")
}

func TestGitDoesNotTreatHashAfterPatternAsComment(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".gitignore"), agentLayerGitignorePattern+" # local reason\n")
	writeTestFile(t, filepath.Join(root, ".agent-layer", "probe"), "x\n")
	initGitRepo(t, root)
	require.False(t, gitIgnores(t, root, ".agent-layer/probe"))
}

func TestAgentLayerGitignoreTemplateEntries(t *testing.T) {
	template := readTestTemplate(t, "agent-layer.gitignore")
	require.NoError(t, gitignorecheck.Check(template))
	lines := strings.Split(strings.TrimSpace(template), "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	for _, entry := range []string{
		".env",
		"config.toml.bak",
		".env.bak",
		"/templates/",
		"state/",
		"sync.lock",
		"tmp/",
		upgradeKeepListFileName,
		// The import transaction's scratch space is machine-local even though
		// the imported skills around it are committed.
		"skills-imported/.staging/",
		"open-vscode.app/",
		"open-vscode.command",
		"open-vscode.desktop",
		"open-vscode.sh",
	} {
		assert.Contains(t, lines, entry)
	}

	// Exercise Git's actual matching rules so equivalent patterns such as a
	// leading slash, omitted trailing slash, or wildcard suffix cannot bypass an
	// exact-line assertion.
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".gitignore"), template)
	initGitRepo(t, root)
	for _, path := range []string{"skills.lock.json", "skills-imported/example/SKILL.md"} {
		assert.False(t, gitIgnores(t, root, path), "template must not ignore %q", path)
	}
	for _, path := range []string{
		"skills-imported/.staging/transaction",
		upgradeKeepListFileName,
		strings.TrimPrefix(projectpaths.Worktrees, ".agent-layer/") + "/probe",
		strings.TrimPrefix(projectpaths.Runs, ".agent-layer/") + "/probe",
	} {
		assert.True(t, gitIgnores(t, root, path), "template must ignore %q", path)
	}

	// /working and /cache must ignore linked-worktree symlinks and files in the
	// real directories used by the main checkout. A later !/working/ leaves the
	// symlink ignored while exposing working/probe, so check both shapes.
	for _, name := range []string{"working", "cache"} {
		assert.Contains(t, lines, "/"+name, "template must list the path without a trailing slash")
		link := filepath.Join(root, name)
		require.NoError(t, os.Symlink(t.TempDir(), link))
		assert.True(t, gitIgnores(t, root, name), "template must ignore symlink %q", name)
		require.NoError(t, os.Remove(link))
		probe := name + "/probe"
		writeTestFile(t, filepath.Join(root, probe), "x\n")
		assert.True(t, gitIgnores(t, root, probe), "template must ignore %q", probe)
	}
}

func TestCheckRepoGitignore(t *testing.T) {
	valid := readTestTemplate(t, "agent-layer.gitignore")
	for _, tc := range []struct {
		name, content, want string
	}{
		{"generator marker", "# BEGIN GENERATED PATHS\n" + valid, "BEGIN GENERATED PATHS"},
		{"trailing slash on working", strings.Replace(valid, "\n/working\n", "\n/working/\n", 1), `missing "/working"`},
		{"redundant runs entry", valid + "\n/state/runs/\n", `"/state/runs/"`},
		{"missing runs coverage", strings.Replace(valid, "\nstate/\n", "\n", 1), "state/runs/probe"},
		{"negation exposes working directory", valid + "!/working/\n", "working/probe"},
		{"negation exposes state directory", valid + "!state/\n", "state/runs/probe"},
		// Git does not re-include a path inside an excluded directory, so this
		// negation does not expose run records.
		{"negation inside excluded state", valid + "!state/runs/\n", ""},
		{"anchored state without slash", strings.Replace(valid, "\nstate/\n", "\n/state\n", 1), ""},
		{"state without slash", strings.Replace(valid, "\nstate/\n", "\nstate\n", 1), ""},
	} {
		err := gitignorecheck.Check(tc.content)
		if tc.want == "" {
			assert.NoError(t, err, tc.name)
			continue
		}
		assert.ErrorContains(t, err, tc.want, tc.name)
	}
}

func TestRunUpgradeReplacesMarkedAgentLayerGitignore(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}}))
	const legacy = "# Agent Layer repo-local ignores (non-user configuration).\n" +
		".env\nstate/\n" +
		"# BEGIN GENERATED PATHS\n/working\n/cache\n/worktrees/\n/state/runs/\n# END GENERATED PATHS\n" +
		"tmp/\nupgrade-keep-list\n"
	gitignorePath := filepath.Join(root, ".agent-layer", ".gitignore")
	writeTestFile(t, gitignorePath, legacy)
	require.NoError(t, Run(root, Options{System: RealSystem{}, Overwrite: true, Prompter: autoApprovePrompter()}))
	assertFileContent(t, gitignorePath, readTestTemplate(t, "agent-layer.gitignore"))
}

func TestRepairGitignoreBlock_KeepsStatedTrackingChoices(t *testing.T) {
	template := readTestTemplate(t, "gitignore.block")
	withSettings := func(settings gitignoreTrackingSettings) string {
		block, err := applyGitignoreTrackingSettings(template, settings)
		require.NoError(t, err)
		return block
	}
	const agentLayer, docs = agentLayerGitignorePattern, docsAgentLayerGitignorePattern

	for _, tc := range []struct {
		name          string
		block         string // Empty leaves the block file missing.
		want          string
		ignoredConfig bool
		ignoredMemory bool
	}{
		{
			name:          "pasted managed block keeps both stated choices",
			block:         "# >>> agent-layer\r\n# Template hash: abc\r\n# " + agentLayer + "\r\n" + docs + "\r\n# <<< agent-layer\r\n",
			want:          withSettings(gitignoreTrackingSettings{TrackAgentLayerDir: true}),
			ignoredMemory: true,
		},
		{
			// A missing pattern is not evidence that .agent-layer/ should be
			// tracked; it holds .env, so the template default must win.
			name:          "missing patterns keep template defaults",
			block:         "# >>> agent-layer\nbad\n",
			want:          template,
			ignoredConfig: true,
		},
		{
			name:          "ambiguous pattern keeps its template default only",
			block:         agentLayer + "\n# " + agentLayer + "\n# " + docs + "\n",
			want:          template,
			ignoredConfig: true,
		},
		{
			name:          "unsupported inline comment keeps its template default only",
			block:         docs + "\n" + agentLayer + " # reason\n",
			want:          withSettings(gitignoreTrackingSettings{}),
			ignoredConfig: true,
			ignoredMemory: true,
		},
		{
			name:  "one stated choice is kept beside an ambiguous one",
			block: "# " + agentLayer + "\n" + docs + "\n# " + docs + "\n",
			want:  withSettings(gitignoreTrackingSettings{TrackAgentLayerDir: true, TrackDocsAgentLayerDir: true}),
		},
		{
			name:          "missing block uses template",
			want:          template,
			ignoredConfig: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
			require.NoError(t, os.MkdirAll(filepath.Dir(blockPath), 0o700))
			if tc.block != "" {
				writeTestFile(t, blockPath, tc.block)
			}
			require.NoError(t, RepairGitignoreBlock(root, RepairGitignoreBlockOptions{System: RealSystem{}}))
			assertFileContent(t, blockPath, tc.want)

			initGitRepo(t, root)
			assert.Equal(t, tc.ignoredConfig, gitIgnores(t, root, ".agent-layer/.env"))
			assert.Equal(t, tc.ignoredMemory, gitIgnores(t, root, "docs/agent-layer/ISSUES.md"))
		})
	}
}

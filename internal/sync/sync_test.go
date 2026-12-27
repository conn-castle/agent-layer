package sync

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func TestMain(m *testing.M) {
	// Tests supply their own benchmark policy and installed launcher.
	for _, key := range []string{config.EnvBenchmarkWorkspace, config.EnvBenchmarkDispatchTargets, versiondispatch.EnvInstalledExecutable} {
		if err := os.Unsetenv(key); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

const generatedMarkerFixture = "<!--\n  GENERATED FILE\n  Source: .agent-layer/skills/alpha/SKILL.md\n  Regenerate: al sync\n-->\n"

func TestRunGolden(t *testing.T) {
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "")
	t.Setenv("AL_DEV_EXECUTABLE", "")
	// The release launcher records the first al on PATH; pin it to a fixture.
	installedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(installedDir, "al"), []byte("#!/bin/sh\n"), 0o700); err != nil { // #nosec G306 -- test-owned executable fixture.
		t.Fatal(err)
	}
	t.Setenv("PATH", installedDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fixtureRoot := filepath.Join("testdata", "fixture-repo")
	root := t.TempDir()
	if err := copyFixtureRepo(fixtureRoot, root); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	envPath := filepath.Join(root, ".agent-layer", ".env")
	if err := os.WriteFile(envPath, []byte("AL_EXAMPLE_TOKEN=token123\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	writeTemplateToFixtureSource(t, root, "claude-statusline.sh", filepath.Join(".agent-layer", "claude-statusline.sh"), 0o755)
	writeTemplateToFixtureSource(t, root, "codex-statusline.toml", filepath.Join(".agent-layer", "codex-statusline.toml"), 0o644)
	staleCodexInstructions := filepath.Join(root, ".codex", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(staleCodexInstructions), 0o700); err != nil {
		t.Fatalf("mkdir stale codex instructions dir: %v", err)
	}
	if err := os.WriteFile(staleCodexInstructions, []byte(instructionHeader+"stale\n"), 0o600); err != nil {
		t.Fatalf("write stale codex instructions: %v", err)
	}
	staleClaudeInstructions := filepath.Join(root, "CLAUDE.md")
	if err := os.WriteFile(staleClaudeInstructions, []byte(instructionHeader+"stale\n"), 0o600); err != nil {
		t.Fatalf("write stale claude instructions: %v", err)
	}
	result, err := RunContext(t.Context(), root)
	if err != nil {
		t.Fatalf("sync run: %v", err)
	}
	// No warnings expected for the fixture (small content, few servers)
	if len(result.Warnings) > 0 {
		t.Logf("unexpected warnings: %v", result.Warnings)
	}

	expectedRoot := filepath.Join(fixtureRoot, "expected")
	files := []string{
		"AGENTS.md",
		".claude/CLAUDE.md",
		".github/copilot-instructions.md",
		".codex/config.toml",
		".grok/config.toml",
		".codex/rules/default.rules",
		".agents/skills/alpha/SKILL.md",
		".agents/skills/beta/SKILL.md",
		".claude/skills/alpha/SKILL.md",
		".claude/skills/beta/SKILL.md",
		".vscode/settings.json",
		".vscode/mcp.json",
		".copilot/mcp-config.json",
		".agy/antigravity-cli/settings.json",
		".agy/antigravity-cli/mcp_config.json",
		".claude/settings.json",
		".mcp.json",
	}
	for _, rel := range files {
		expected := filepath.Join(expectedRoot, rel)
		actual := filepath.Join(root, rel)
		assertFileEquals(t, expected, actual, root, installedDir)
	}
	assertFileMatchesTemplate(t, "claude-statusline.sh", filepath.Join(root, ".claude", "claude-statusline.sh"))

	absent := []string{
		"CLAUDE.md",
		".codex/AGENTS.md",
		".codex/skills",
		".agent/skills",
		".gemini/skills",
		".github/skills",
		".vscode/prompts",
	}
	grokHomeConfig, err := os.ReadFile(filepath.Join(root, ".grok-config", "config.toml")) // #nosec G304 -- test-controlled path.
	if err != nil {
		t.Fatalf("read grok home config: %v", err)
	}
	if !strings.Contains(string(grokHomeConfig), "agents = false") {
		t.Fatalf("expected grok home Claude agents compat off, got:\n%s", grokHomeConfig)
	}
	for _, rel := range absent {
		if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Fatalf("expected retired skill output %s to be absent", rel)
		}
	}
}

func TestSharedSkillsStayWithOriginalDirectoryDuringClaudePublication(t *testing.T) {
	for outcome, failure := range map[string]error{"publish": nil, "rollback": os.ErrPermission} {
		t.Run(outcome, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			parent := filepath.Join(root, ".agents")
			writeSkillDir(t, filepath.Join(parent, "skills", "old"), "old", "previous")
			for _, dir := range []string{"skills", "skills.al-discard"} {
				writeSkillDir(t, filepath.Join(outside, dir, "personal"), "personal", dir)
			}
			sys := &MockSystem{Fallback: RealSystem{}, SymlinkFunc: func(target, path string) error {
				require.NoError(t, os.Rename(parent, parent+".old"))
				require.NoError(t, os.Symlink(outside, parent))
				if failure != nil {
					return failure
				}
				return os.Symlink(target, path)
			}}
			err := writeLinkedSkillRoots(sys, root, []config.Skill{projectionSkill(t, "new", projectionManifest("new"))})
			if failure != nil {
				require.ErrorIs(t, err, failure)
				require.FileExists(t, filepath.Join(parent+".old", "skills", "old", "SKILL.md"))
			} else {
				require.ErrorContains(t, err, parent)
				require.FileExists(t, filepath.Join(parent+".old", "skills", "new", "SKILL.md"))
			}
			for _, dir := range []string{"skills", "skills.al-discard"} {
				require.Contains(t, readTestFile(t, filepath.Join(outside, dir, "personal", "SKILL.md")), "\n"+dir+"\n")
			}
			require.NoDirExists(t, filepath.Join(parent+".old", "skills.al-discard"))
		})
	}
}

func TestSyncRejectsExternalOutputDirectories(t *testing.T) {
	for _, rel := range []string{".vscode/settings.json", ".vscode/mcp.json", ".github/copilot-instructions.md", ".agents/skills.al-stage", ".agents/skills.al-discard"} {
		t.Run(rel, func(t *testing.T) {
			main, project := loadSyncFixtureProject(t)
			workspace, outside := t.TempDir(), t.TempDir()
			dir := filepath.Join(workspace, filepath.Dir(rel))
			path := filepath.Join(outside, filepath.Base(rel))
			const original = `{"editor.tabSize": 2}`
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			require.NoError(t, os.Symlink(outside, dir))

			var err error
			if rel == ".vscode/mcp.json" {
				// Full sync stops at settings before reaching the MCP writer.
				err = writeVSCodeMCPConfig(RealSystem{}, workspace, project)
			} else {
				outputs := []string{".gitignore", "AGENTS.md", ".claude/CLAUDE.md", ".agents/skills/alpha/SKILL.md"}
				const previous = instructionHeader + "previous output\n"
				for _, output := range outputs {
					file := filepath.Join(workspace, output)
					require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
					require.NoError(t, os.WriteFile(file, []byte(previous), 0o600))
				}
				if filepath.Dir(rel) == ".agents" {
					// An initialized worktree with no stamp refreshes User Config. Full
					// sync then removes stale shared skills with every client disabled.
					require.NoError(t, syncLinkedWorktreeSharedStorage(RealSystem{}, main, workspace))
					_, err = EnsureForWorkspaceContext(t.Context(), main, workspace)
					require.ErrorContains(t, err, dir)
					project.Config.Agents = agentsForSkillsTest()
					for _, write := range []func(System, string, []config.Skill) error{WriteAgentSkills, writeLinkedSkillRoots} {
						require.ErrorContains(t, write(RealSystem{}, workspace, project.Skills), dir)
					}
					require.ErrorContains(t, cleanSharedAgentSkills(RealSystem{}, workspace), dir)
				}
				project.WorkspaceRoot = workspace
				_, err = RunWithProject(RealSystem{}, main, project)
				for _, output := range outputs {
					require.Equal(t, previous, readTestFile(t, filepath.Join(workspace, output)), output)
				}
			}
			require.ErrorContains(t, err, dir)
			require.Equal(t, original, readTestFile(t, path))
		})
	}
}

// TestRunAppliesMCPServerOSFilter syncs one server unfiltered, limited to this
// host's OS, then limited to the other OS, and tracks every file naming it.
func TestRunAppliesMCPServerOSFilter(t *testing.T) {
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "")
	t.Setenv("AL_DEV_EXECUTABLE", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	writeAllAgentsDisabledProject(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	base, err := os.ReadFile(configPath) // #nosec G304 -- test-owned path.
	require.NoError(t, err)
	server := strings.ReplaceAll(string(base), "enabled = false", "enabled = true") +
		"[[mcp.servers]]\nid = \"os-filtered\"\nenabled = true\ntransport = \"stdio\"\ncommand = \"tool\"\n"
	filesNamingServer := func(osLine string) []string {
		t.Helper()
		require.NoError(t, os.WriteFile(configPath, []byte(server+osLine), 0o600)) // #nosec G703 -- test-owned path.
		_, err := RunContext(t.Context(), root)
		require.NoError(t, err)
		var files []string
		generated := os.DirFS(root)
		require.NoError(t, fs.WalkDir(generated, ".", func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || path == ".agent-layer/config.toml" {
				return err
			}
			data, err := fs.ReadFile(generated, path)
			if strings.Contains(string(data), "os-filtered") {
				files = append(files, path)
			}
			return err
		}))
		return files
	}
	otherOS := "darwin"
	if runtime.GOOS == otherOS {
		otherOS = "linux"
	}
	unfiltered := filesNamingServer("")
	require.NotEmpty(t, unfiltered)
	require.Equal(t, unfiltered, filesNamingServer(fmt.Sprintf("os = [%q]\n", runtime.GOOS)))
	require.Empty(t, filesNamingServer(fmt.Sprintf("os = [%q]\n", otherOS)))
}

func TestRunPreservesUnchangedClientConfigurationFiles(t *testing.T) {
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "")
	t.Setenv("AL_DEV_EXECUTABLE", "")
	fixtureRoot := filepath.Join("testdata", "fixture-repo")
	root := t.TempDir()
	if err := copyFixtureRepo(fixtureRoot, root); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", ".env"), []byte("AL_EXAMPLE_TOKEN=token123\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	writeTemplateToFixtureSource(t, root, "claude-statusline.sh", filepath.Join(".agent-layer", "claude-statusline.sh"), 0o755)
	writeTemplateToFixtureSource(t, root, "codex-statusline.toml", filepath.Join(".agent-layer", "codex-statusline.toml"), 0o644)

	if _, err := RunContext(t.Context(), root); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	paths := []string{
		filepath.Join(root, ".codex", "config.toml"),
		filepath.Join(root, ".grok", "config.toml"),
		filepath.Join(root, ".claude", "settings.json"),
		filepath.Join(root, ".agy", "antigravity-cli", "mcp_config.json"),
	}
	before := make([]os.FileInfo, len(paths))
	beforeData := make([][]byte, len(paths))
	for i, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat first sync output %s: %v", path, err)
		}
		before[i] = info
		beforeData[i], err = os.ReadFile(path) // #nosec G304 -- path is rooted in a test-owned temporary directory.
		if err != nil {
			t.Fatalf("read first sync output %s: %v", path, err)
		}
	}

	if _, err := RunContext(t.Context(), root); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	for i, path := range paths {
		after, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat second sync output %s: %v", path, err)
		}
		if !os.SameFile(before[i], after) {
			afterData, readErr := os.ReadFile(path) // #nosec G304 -- path is rooted in a test-owned temporary directory.
			if readErr != nil {
				t.Fatalf("read second sync output %s: %v", path, readErr)
			}
			t.Errorf("no-op sync replaced client configuration %s\nbefore:\n%s\nafter:\n%s", path, beforeData[i], afterData)
		}
	}
}

func TestRunWithAntigravityDisabledPreservesMalformedSettingsAndCleansMCP(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeAllAgentsDisabledProject(t, root)
	agyDir := filepath.Join(root, ".agy", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(agyDir, "settings.json")
	before := []byte(`{"malformed":`)
	if err := os.WriteFile(settingsPath, before, 0o600); err != nil {
		t.Fatal(err)
	}
	mcpPath := filepath.Join(agyDir, "mcp_config.json")
	if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunContext(t.Context(), root); err != nil {
		t.Fatalf("disabled sync parsed retained settings: %v", err)
	}
	after, err := os.ReadFile(settingsPath) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("settings changed: %q", after)
	}
	if _, err := os.Stat(mcpPath); !os.IsNotExist(err) {
		t.Fatalf("managed MCP config was not removed: %v", err)
	}
}

func TestRunWithoutCommandsAllowInYOLOMode(t *testing.T) {
	root := t.TempDir()
	writeAllAgentsDisabledProject(t, root)
	paths := config.DefaultPaths(root)
	configText := strings.Replace(readFileForTest(t, paths.ConfigPath), `mode = "all"`, `mode = "yolo"`, 1)
	require.NoError(t, os.WriteFile(paths.ConfigPath, []byte(configText), 0o600))
	require.NoError(t, os.Remove(paths.CommandsAllow))

	_, err := RunContext(t.Context(), root)
	require.NoError(t, err)
	_, err = os.Lstat(paths.CommandsAllow)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRunCodexFromCurrentDirectory(t *testing.T) {
	root, _ := loadSyncFixtureProject(t)
	t.Chdir(root)
	require.NoError(t, os.Mkdir(".codex", 0o700))
	require.NoError(t, os.WriteFile(".codex/AGENTS.md", []byte(instructionHeader+"obsolete"), 0o600))
	_, err := RunContext(t.Context(), ".")
	require.NoError(t, err)
	require.FileExists(t, ".codex/config.toml")
	require.FileExists(t, ".codex/rules/default.rules")
	require.NoFileExists(t, ".codex/AGENTS.md")
}

func TestCodexDirectoryUnderFilesystemRoot(t *testing.T) {
	require.NoError(t, checkCodexDir(RealSystem{}, "/", t.TempDir()))
}

func TestRunWithAgentsDisabledIgnoresChimeFreeSymlinkedConfigDirs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeAllAgentsDisabledProject(t, root)
	outsideClaude := t.TempDir()
	outsideCodex := t.TempDir()
	claudeSettings := filepath.Join(outsideClaude, "settings.json")
	codexConfig := filepath.Join(outsideCodex, "config.toml")
	legacy := filepath.Join(outsideCodex, "AGENTS.md")
	require.NoError(t, os.WriteFile(legacy, []byte(instructionHeader+"keep"), 0o600))
	if err := os.WriteFile(claudeSettings, []byte(`{"model":"opus"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexConfig, []byte("model = \"gpt\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideClaude, filepath.Join(root, ".claude")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideCodex, filepath.Join(root, ".codex")); err != nil {
		t.Fatal(err)
	}

	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(root, ".vscode")))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(root, ".gemini")))
	for _, parent := range []string{".codex", ".gemini", ".github"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, parent, "skills"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(root, parent, "skills", "keep"), []byte("manual"), 0o600))
	}

	result, err := RunContext(t.Context(), root)
	require.NoError(t, err)
	require.Equal(t, instructionHeader+"keep", readFileForTest(t, legacy))
	for _, parent := range []string{".codex", ".gemini"} {
		skills := filepath.Join(root, parent, "skills")
		require.Equal(t, "manual", readFileForTest(t, filepath.Join(skills, "keep")))
		require.True(t, slices.ContainsFunc(result.Warnings, func(w warnings.Warning) bool {
			return w.Code == warnings.CodeLegacySkillCleanupSkipped && w.Subject == skills
		}), "missing warning for %s: %v", skills, result.Warnings)
	}
	require.NoDirExists(t, filepath.Join(root, ".github", "skills"))
	if got := readFileForTest(t, claudeSettings); got != `{"model":"opus"}` {
		t.Fatalf("outside Claude settings changed: %q", got)
	}
	if got := readFileForTest(t, codexConfig); got != "model = \"gpt\"\n" {
		t.Fatalf("outside Codex config changed: %q", got)
	}
}

// writeAllAgentsDisabledProject seeds a minimal project in root with every
// agent disabled.
func writeAllAgentsDisabledProject(t *testing.T, root string) {
	t.Helper()
	agentLayer := filepath.Join(root, ".agent-layer")
	for _, dir := range []string{agentLayer, filepath.Join(agentLayer, "instructions"), filepath.Join(agentLayer, "skills")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	configToml := `[approvals]
mode = "all"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
	if err := os.WriteFile(filepath.Join(agentLayer, "config.toml"), []byte(configToml), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentLayer, ".env"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentLayer, "commands.allow"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentLayer, "gitignore.block"), []byte("# test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeTemplateToFixtureSource(t *testing.T, root string, templatePath string, relPath string, perm os.FileMode) {
	t.Helper()
	data, err := templates.Read(templatePath)
	if err != nil {
		t.Fatalf("read template %s: %v", templatePath, err)
	}
	path := filepath.Join(root, relPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatalf("write %s: %v", relPath, err)
	}
}

func assertFileMatchesTemplate(t *testing.T, templatePath string, actualPath string) {
	t.Helper()
	expected, err := templates.Read(templatePath)
	if err != nil {
		t.Fatalf("read template %s: %v", templatePath, err)
	}
	actual, err := os.ReadFile(actualPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read actual %s: %v", actualPath, err)
	}
	if string(expected) != string(actual) {
		t.Fatalf("mismatch for %s", actualPath)
	}
}

func TestRunCleansLegacySkillOutputs(t *testing.T) {
	fixtureRoot := filepath.Join("testdata", "fixture-repo")
	root := t.TempDir()
	if err := copyFixtureRepo(fixtureRoot, root); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	envPath := filepath.Join(root, ".agent-layer", ".env")
	if err := os.WriteFile(envPath, []byte("AL_EXAMPLE_TOKEN=token123\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	writeTemplateToFixtureSource(t, root, "claude-statusline.sh", filepath.Join(".agent-layer", "claude-statusline.sh"), 0o755)
	writeTemplateToFixtureSource(t, root, "codex-statusline.toml", filepath.Join(".agent-layer", "codex-statusline.toml"), 0o644)

	// Seed legacy projection paths with both generated and manual content. Per the
	// SKILL-CLIENT-SPEC ownership contract, Agent Layer claims these directories
	// exclusively and must remove all of it on every sync.
	legacyEntries := []struct {
		path    string
		content string
	}{
		{filepath.Join(".codex", "skills", "old", "SKILL.md"), generatedMarkerFixture},
		{filepath.Join(".agent", "skills", "old", "SKILL.md"), generatedMarkerFixture},
		{filepath.Join(".gemini", "skills", "old", "SKILL.md"), generatedMarkerFixture},
		{filepath.Join(".github", "skills", "manual", "SKILL.md"), "# manual\n"},
		{filepath.Join(".vscode", "prompts", "old.prompt.md"), generatedMarkerFixture},
	}
	for _, entry := range legacyEntries {
		full := filepath.Join(root, entry.path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(entry.content), 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	if _, err := RunContext(t.Context(), root); err != nil {
		t.Fatalf("sync run: %v", err)
	}

	codexCacheRoot := filepath.Join(root, ".codex", "skills")
	entries, err := os.ReadDir(codexCacheRoot)
	if err != nil || len(entries) != 0 {
		t.Fatalf("retired Codex entries were not cleared from shared native root: entries=%v err=%v", entries, err)
	}
	for _, rel := range []string{
		".agent/skills",
		".gemini/skills",
		".github/skills",
		".vscode/prompts",
	} {
		if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Fatalf("expected retired %s to be removed (Agent Layer claims exclusive ownership), got err=%v", rel, err)
		}
	}
}

func copyFixtureRepo(src string, dest string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if rel == "expected" || strings.HasPrefix(rel, "expected"+string(filepath.Separator)) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dest, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		data, err := os.ReadFile(path) // #nosec G304 G122 -- path comes from walking the test-owned source tree.
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode()) // #nosec G703 -- target is joined beneath the test-owned destination tree.
	})
}

func assertFileEquals(t *testing.T, expectedPath string, actualPath string, repoRoot string, installedDir string) {
	expected, err := os.ReadFile(expectedPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read expected %s: %v", expectedPath, err)
	}
	actual, err := os.ReadFile(actualPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read actual %s: %v", actualPath, err)
	}
	expectedContent := strings.ReplaceAll(string(expected), "__REPO_ROOT__", repoRoot)
	expectedContent = strings.ReplaceAll(expectedContent, "__INSTALLED_AL_DIR__", installedDir)
	canonicalRepoRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		t.Fatalf("canonicalize repo root: %v", err)
	}
	expectedContent = strings.ReplaceAll(expectedContent, "__CANONICAL_REPO_ROOT__", canonicalRepoRoot)
	if expectedContent != string(actual) {
		t.Fatalf("mismatch for %s", actualPath)
	}
}

func TestUpdateGitignoreSkipsEmptyBlockWithoutManagedMarkers(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "gitignore.block"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := updateGitignore(RealSystem{}, root); err != nil {
		t.Fatalf("absent .gitignore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("expected absent .gitignore to remain absent, err=%v", err)
	}
	const original = "*.log\n# >>> agent-layer example\n"
	gitignore := filepath.Join(root, ".gitignore")
	if err := os.WriteFile(gitignore, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := updateGitignore(RealSystem{}, root); err != nil {
		t.Fatalf("tracked .gitignore without markers: %v", err)
	}
	got, err := os.ReadFile(gitignore) // #nosec G304 -- test temp file.
	if err != nil || string(got) != original {
		t.Fatalf(".gitignore mutated: got=%q err=%v", string(got), err)
	}
}

func TestSyncComposesUserConfigAndRespectsPrecedenceAndOptOut(t *testing.T) {
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	writeFile := func(path, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	writeFile(filepath.Join(userDir, "config.toml"), "[[instructions.local]]\nselectors = [\"user-first.md\"]\norder = 0\n[[instructions.local]]\nselectors = [\"shared.md\"]\norder = 10\n[[instructions.local]]\nselectors = [\"drop-inst.md\"]\norder = 20\n")
	writeFile(filepath.Join(userDir, "instructions", "user-first.md"), "USER_FIRST_GUIDANCE\n")
	writeFile(filepath.Join(userDir, "instructions", "shared.md"), "USER_SHARED_SHOULD_LOSE\n")
	writeFile(filepath.Join(userDir, "instructions", "drop-inst.md"), "USER_DROPPED_GUIDANCE\n")
	for name, body := range map[string]string{
		"user-tool":  "USER_TOOL_BODY",
		"shared-sk":  "USER_SHARED_SKILL",
		"drop-skill": "DROPPED_SKILL",
	} {
		writeFile(filepath.Join(userDir, "skills", name, "SKILL.md"), "---\nname: "+name+"\ndescription: d.\n---\n"+body+"\n")
	}

	root := t.TempDir()
	tplCfg, err := templates.Read("config.toml")
	require.NoError(t, err)
	baseCfg := string(tplCfg) + "\n[[instructions.local]]\nselectors = [\"shared.md\"]\norder = 0\n[[instructions.local]]\nselectors = [\"project-last.md\"]\norder = 10\n"
	writeFile(filepath.Join(root, ".agent-layer", "gitignore.block"), "/AGENTS.md\n/.agents/skills/\n/.claude/skills/\n")
	writeFile(filepath.Join(root, ".agent-layer", "commands.allow"), "")
	writeFile(filepath.Join(root, ".agent-layer", "instructions", "shared.md"), "PROJECT_SHARED_WINS\n")
	writeFile(filepath.Join(root, ".agent-layer", "instructions", "project-last.md"), "PROJECT_LAST_GUIDANCE\n")
	writeFile(filepath.Join(root, ".agent-layer", "skills", "shared-sk", "SKILL.md"), "---\nname: shared-sk\ndescription: d.\n---\nPROJECT_SHARED_SKILL\n")
	writeFile(filepath.Join(root, ".agent-layer", "config.toml"), baseCfg+"\n[user_config]\nexclude_instructions = [\"drop-inst.md\", \"nonexistent-inst.md\"]\nexclude_skills = [\"drop-skill\", \"nonexistent-skill\"]\n")

	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")
	res, err := RunContext(t.Context(), root)
	require.NoError(t, err)
	require.Empty(t, res.AllWarnings, "al sync must stay quiet on shadowed/excluded items")

	agentsBytes, err := os.ReadFile(filepath.Join(root, "AGENTS.md")) // #nosec G304 -- test temp file.
	require.NoError(t, err)
	agents := string(agentsBytes)
	iUser, iShared, iLast := strings.Index(agents, "USER_FIRST_GUIDANCE"), strings.Index(agents, "PROJECT_SHARED_WINS"), strings.Index(agents, "PROJECT_LAST_GUIDANCE")
	require.True(t, iUser >= 0 && iUser < iShared && iShared < iLast, "unexpected AGENTS.md order:\n%s", agents)
	require.NotContains(t, agents, "USER_SHARED_SHOULD_LOSE")
	require.NotContains(t, agents, "USER_DROPPED_GUIDANCE")
	require.FileExists(t, filepath.Join(root, ".agents", "skills", "user-tool", "SKILL.md"))
	require.NoFileExists(t, filepath.Join(root, ".agents", "skills", "drop-skill", "SKILL.md"))
	sharedSkill, err := os.ReadFile(filepath.Join(root, ".agents", "skills", "shared-sk", "SKILL.md")) // #nosec G304 -- test temp file.
	require.NoError(t, err)
	require.Contains(t, string(sharedSkill), "PROJECT_SHARED_SKILL")

	for _, tc := range []struct{ name, extraCfg, noUser, home, xdg string }{
		{"project opt-out", "\n[user_config]\nenabled = false\n", "", t.TempDir(), xdgRoot},
		{"AL_NO_USER_CONFIG", "", "1", t.TempDir(), xdgRoot},
		{"HOME and XDG unset", "", "", "", ""},
		{"HOME unset and relative XDG", "", "", "", "relative/xdg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(filepath.Join(root, ".agent-layer", "config.toml"), baseCfg+tc.extraCfg)
			t.Setenv(config.EnvNoUserConfig, tc.noUser)
			t.Setenv("HOME", tc.home)
			t.Setenv(config.EnvXDGConfigHome, tc.xdg)
			_, err := RunContext(t.Context(), root)
			require.NoError(t, err)
			out, err := os.ReadFile(filepath.Join(root, "AGENTS.md")) // #nosec G304 -- test temp file.
			require.NoError(t, err)
			require.NotContains(t, string(out), "USER_FIRST_GUIDANCE")
			require.Contains(t, string(out), "PROJECT_LAST_GUIDANCE")
			require.NoFileExists(t, filepath.Join(root, ".agents", "skills", "user-tool", "SKILL.md"))
		})
	}
}

package sync

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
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
	result, err := Run(root)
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
		_, err := Run(root)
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

	if _, err := Run(root); err != nil {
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

	if _, err := Run(root); err != nil {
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
	if _, err := Run(root); err != nil {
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

	_, err := Run(root)
	require.NoError(t, err)
	_, err = os.Lstat(paths.CommandsAllow)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRunWithAgentsDisabledIgnoresChimeFreeSymlinkedConfigDirs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeAllAgentsDisabledProject(t, root)
	outsideClaude := t.TempDir()
	outsideCodex := t.TempDir()
	claudeSettings := filepath.Join(outsideClaude, "settings.json")
	codexConfig := filepath.Join(outsideCodex, "config.toml")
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

	if _, err := Run(root); err != nil {
		t.Fatalf("disabled sync rejected chime-free symlinked config dirs: %v", err)
	}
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

	if _, err := Run(root); err != nil {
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
	if err := config.InitUserConfig(userDir); err != nil {
		t.Fatalf("InitUserConfig: %v", err)
	}
	userConfigTOML := `
[[instructions.local]]
selectors = ["user-first.md"]
order = 0

[[instructions.local]]
selectors = ["shared.md"]
order = 10

[[instructions.local]]
selectors = ["drop-inst.md"]
order = 20
`
	if err := os.WriteFile(filepath.Join(userDir, "config.toml"), []byte(userConfigTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"user-first.md": "USER_FIRST_GUIDANCE\n",
		"shared.md":     "USER_SHARED_SHOULD_LOSE\n",
		"drop-inst.md":  "USER_DROPPED_GUIDANCE\n",
	} {
		if err := os.WriteFile(filepath.Join(userDir, "instructions", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"user-tool":  "---\nname: user-tool\ndescription: User tool.\n---\nUSER_TOOL_BODY\n",
		"shared-sk":  "---\nname: shared-sk\ndescription: User shared skill.\n---\nUSER_SHARED_SKILL\n",
		"drop-skill": "---\nname: drop-skill\ndescription: Dropped user skill.\n---\nDROPPED_SKILL\n",
	} {
		dir := filepath.Join(userDir, "skills", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	root := t.TempDir()
	baseProjectConfig := func(extra string) string {
		return `
[approvals]
mode = "all"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = true
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = true
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false

[[instructions.local]]
selectors = ["shared.md"]
order = 0

[[instructions.local]]
selectors = ["project-last.md"]
order = 10
` + extra
	}
	for _, sub := range []string{"instructions", "skills/shared-sk"} {
		if err := os.MkdirAll(filepath.Join(root, ".agent-layer", sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "gitignore.block"), []byte("/AGENTS.md\n/.agents/skills/\n/.claude/skills/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "commands.allow"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "instructions", "shared.md"), []byte("PROJECT_SHARED_WINS\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "instructions", "project-last.md"), []byte("PROJECT_LAST_GUIDANCE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "skills", "shared-sk", "SKILL.md"), []byte("---\nname: shared-sk\ndescription: Project shared skill.\n---\nPROJECT_SHARED_SKILL\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(baseProjectConfig(`
[user_config]
exclude_instructions = ["drop-inst.md", "nonexistent-inst.md"]
exclude_skills = ["drop-skill", "nonexistent-skill"]
`)), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")

	res, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.AllWarnings) != 0 {
		t.Fatalf("al sync must stay quiet on shadowed/excluded items, got warnings: %#v", res.AllWarnings)
	}
	agentsBytes, err := os.ReadFile(filepath.Join(root, "AGENTS.md")) // #nosec G304 -- test temp file.
	if err != nil {
		t.Fatal(err)
	}
	agents := string(agentsBytes)
	idxUser := strings.Index(agents, "USER_FIRST_GUIDANCE")
	idxProjShared := strings.Index(agents, "PROJECT_SHARED_WINS")
	idxProjLast := strings.Index(agents, "PROJECT_LAST_GUIDANCE")
	if idxUser < 0 || idxProjShared < 0 || idxProjLast < 0 || idxUser >= idxProjShared || idxProjShared >= idxProjLast {
		t.Fatalf("unexpected AGENTS.md order/content:\n%s", agents)
	}
	if strings.Contains(agents, "USER_SHARED_SHOULD_LOSE") || strings.Contains(agents, "USER_DROPPED_GUIDANCE") {
		t.Fatalf("shadowed or excluded user instruction leaked into AGENTS.md:\n%s", agents)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents", "skills", "user-tool", "SKILL.md")); err != nil {
		t.Fatalf("expected user-tool skill projected: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents", "skills", "drop-skill", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("excluded user skill should not be projected, err=%v", err)
	}
	sharedSkill, err := os.ReadFile(filepath.Join(root, ".agents", "skills", "shared-sk", "SKILL.md")) // #nosec G304 -- test temp file.
	if err != nil || !strings.Contains(string(sharedSkill), "PROJECT_SHARED_SKILL") {
		t.Fatalf("project skill should win collision, got %q err=%v", string(sharedSkill), err)
	}

	// Project opt-out disables User Config completely.
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(baseProjectConfig("\n[user_config]\nenabled = false\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(root); err != nil {
		t.Fatalf("Run with enabled=false: %v", err)
	}
	agentsBytes, err = os.ReadFile(filepath.Join(root, "AGENTS.md")) // #nosec G304 -- test temp file.
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(agentsBytes), "USER_FIRST_GUIDANCE") {
		t.Fatalf("enabled=false still projected user instruction")
	}
	if _, err := os.Stat(filepath.Join(root, ".agents", "skills", "user-tool", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("enabled=false still projected user skill")
	}

	// AL_NO_USER_CONFIG disables User Config even when project does not opt out.
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(baseProjectConfig("")), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvNoUserConfig, "1")
	if _, err := Run(root); err != nil {
		t.Fatalf("Run with AL_NO_USER_CONFIG: %v", err)
	}
	agentsBytes, err = os.ReadFile(filepath.Join(root, "AGENTS.md")) // #nosec G304 -- test temp file.
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(agentsBytes), "USER_FIRST_GUIDANCE") {
		t.Fatalf("AL_NO_USER_CONFIG still projected user instruction")
	}

	// Missing HOME and unset/relative XDG_CONFIG_HOME treat User Config as absent instead of failing sync.
	for _, xdg := range []string{"", "relative/xdg"} {
		t.Setenv(config.EnvNoUserConfig, "")
		t.Setenv("HOME", "")
		t.Setenv(config.EnvXDGConfigHome, xdg)
		if _, err := Run(root); err != nil {
			t.Fatalf("Run with HOME unset and XDG_CONFIG_HOME=%q: %v", xdg, err)
		}
		agentsBytes, err = os.ReadFile(filepath.Join(root, "AGENTS.md")) // #nosec G304 -- test temp file.
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(agentsBytes), "USER_FIRST_GUIDANCE") || !strings.Contains(string(agentsBytes), "PROJECT_LAST_GUIDANCE") {
			t.Fatalf("unexpected AGENTS.md with unresolved User Config dir (xdg=%q):\n%s", xdg, string(agentsBytes))
		}
	}
}

func TestSyncRefusesWritingUserConfigIntoTrackedOrUnignoredGitPaths(t *testing.T) {
	root := t.TempDir()
	testutil.InitGitRepo(t, root)

	// Initialize an ordinary repo that already tracks .github/copilot-instructions.md.
	for _, dir := range []string{
		filepath.Join(root, ".agent-layer", "instructions"),
		filepath.Join(root, ".agent-layer", "skills"),
		filepath.Join(root, ".github"),
	} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	blockBytes, err := templates.Read("gitignore.block")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "gitignore.block"), blockBytes, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "commands.allow"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "instructions", "project.md"), []byte("PROJECT_ONLY_RULE\n"), 0o600))
	tplCfg, err := templates.Read("config.toml")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), append(tplCfg, []byte("\n[[instructions.local]]\nselectors = [\"project.md\"]\norder = 0\n")...), 0o600))
	copilotPath := filepath.Join(root, ".github", "copilot-instructions.md")
	require.NoError(t, os.WriteFile(copilotPath, []byte("TRACKED_COPILOT_ORIGINAL\n"), 0o600))
	testutil.RunGit(t, root, "add", ".github/copilot-instructions.md")
	testutil.RunGit(t, root, "commit", "-m", "track copilot instructions")

	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte(`
[[instructions.local]]
selectors = ["personal.md"]
order = 0
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "instructions", "personal.md"), []byte("PERSONAL_SECRET_RULE\n"), 0o600))

	// With User Config enabled, full sync must refuse before writing personal text
	// into the tracked .github/copilot-instructions.md file.
	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")
	_, err = Run(root)
	require.Error(t, err)
	require.ErrorContains(t, err, "tracked by Git or not Git-ignored")
	copilotData, readErr := os.ReadFile(copilotPath) // #nosec G304 -- test temp path.
	require.NoError(t, readErr)
	require.Equal(t, "TRACKED_COPILOT_ORIGINAL\n", string(copilotData))
	require.Empty(t, testutil.RunGit(t, root, "diff", "--", ".github/copilot-instructions.md"))

	// Project-only sync preserves existing behavior even when the shim is tracked.
	t.Setenv(config.EnvNoUserConfig, "1")
	_, err = Run(root)
	require.NoError(t, err)
	copilotData, readErr = os.ReadFile(copilotPath) // #nosec G304 -- test temp path.
	require.NoError(t, readErr)
	require.Contains(t, string(copilotData), "PROJECT_ONLY_RULE")
	require.NotContains(t, string(copilotData), "PERSONAL_SECRET_RULE")

	// Untracking the shim allows full sync with User Config to succeed cleanly.
	testutil.RunGit(t, root, "rm", "--cached", ".github/copilot-instructions.md")
	t.Setenv(config.EnvNoUserConfig, "")
	_, err = Run(root)
	require.NoError(t, err)
	copilotData, readErr = os.ReadFile(copilotPath) // #nosec G304 -- test temp path.
	require.NoError(t, readErr)
	require.Contains(t, string(copilotData), "PERSONAL_SECRET_RULE")

	// Custom gitignore.block omitting /.agents/ must refuse before writing a personal user skill.
	filteredBlock := strings.ReplaceAll(string(blockBytes), "/.agents/\n", "")
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "gitignore.block"), []byte(filteredBlock), 0o600))
	userSkillDir := filepath.Join(userDir, "skills", "personal-skill")
	require.NoError(t, os.MkdirAll(userSkillDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(userSkillDir, "SKILL.md"), []byte("---\nname: personal-skill\ndescription: Personal skill.\n---\npersonal body\n"), 0o600))

	_, err = Run(root)
	require.Error(t, err)
	require.ErrorContains(t, err, "tracked by Git or not Git-ignored")
	require.NoFileExists(t, filepath.Join(root, ".agents", "skills", "personal-skill", "SKILL.md"))
}

func TestSyncUserConfigGitCoverageHandlesSymlinksAndSharedToClaudeOnlyTransition(t *testing.T) {
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte(`
[[instructions.local]]
selectors = ["personal.md"]
order = 0
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "instructions", "personal.md"), []byte("PERSONAL_SYMLINK_RULE\n"), 0o600))
	userSkillDir := filepath.Join(userDir, "skills", "personal-skill")
	require.NoError(t, os.MkdirAll(filepath.Join(userSkillDir, "references"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(userSkillDir, "SKILL.md"), []byte("---\nname: personal-skill\ndescription: Personal skill.\n---\npersonal body\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userSkillDir, "references", "guide.md"), []byte("guide body\n"), 0o600))

	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")

	blockBytes, err := templates.Read("gitignore.block")
	require.NoError(t, err)
	tplCfg, err := templates.Read("config.toml")
	require.NoError(t, err)

	seedRepo := func(t *testing.T, cfgText string) string {
		t.Helper()
		repo := t.TempDir()
		testutil.InitGitRepo(t, repo)
		for _, dir := range []string{
			filepath.Join(repo, ".agent-layer", "instructions"),
			filepath.Join(repo, ".agent-layer", "skills"),
		} {
			require.NoError(t, os.MkdirAll(dir, 0o700))
		}
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".agent-layer", "gitignore.block"), blockBytes, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".agent-layer", "commands.allow"), nil, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".agent-layer", "config.toml"), []byte(cfgText), 0o600))
		return repo
	}

	claudeOnlyCfg := `
[approvals]
mode = "all"

[agents.antigravity]
enabled = false

[agents.claude]
enabled = true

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

[agents.muse]
enabled = false
`

	t.Run("shared-to-claude-only transition replaces managed skill symlinks", func(t *testing.T) {
		repo := seedRepo(t, string(tplCfg))

		// Sync 1: shared-skill clients + Claude enabled -> .claude/skills/personal-skill is a symlink.
		_, err := Run(repo)
		require.NoError(t, err)
		linkPath := filepath.Join(repo, ".claude", "skills", "personal-skill")
		info, err := os.Lstat(linkPath)
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&os.ModeSymlink, "expected managed symlink after shared+claude sync")

		// Sync 2: disable all shared-skill clients, keeping only Claude -> standalone copy succeeds cleanly.
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".agent-layer", "config.toml"), []byte(claudeOnlyCfg), 0o600))
		_, err = Run(repo)
		require.NoError(t, err)
		info, err = os.Lstat(linkPath)
		require.NoError(t, err)
		require.Zero(t, info.Mode()&os.ModeSymlink, "expected standalone directory after claude-only sync")
		require.True(t, info.IsDir())
		manifest, err := os.ReadFile(filepath.Join(linkPath, "SKILL.md")) // #nosec G304 -- test path.
		require.NoError(t, err)
		require.Contains(t, string(manifest), "personal body")
		require.FileExists(t, filepath.Join(linkPath, "references", "guide.md"))
		require.NoDirExists(t, filepath.Join(repo, ".agents", "skills"))
		// Only .gitignore itself is untracked (fresh repo had no committed .gitignore).
		for _, line := range strings.Split(strings.TrimSpace(testutil.RunGit(t, repo, "status", "--porcelain")), "\n") {
			require.Equal(t, "?? .gitignore", line)
		}
	})

	t.Run("shared-to-claude-only transition still refuses tracked destination in Git index", func(t *testing.T) {
		repo := seedRepo(t, string(tplCfg))
		// Track .claude/skills/personal-skill/SKILL.md in Git's index before symlinking.
		trackedSkill := filepath.Join(repo, ".claude", "skills", "personal-skill", "SKILL.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(trackedSkill), 0o700))
		require.NoError(t, os.WriteFile(trackedSkill, []byte("tracked\n"), 0o600))
		testutil.RunGit(t, repo, "add", "-f", ".claude/skills/personal-skill/SKILL.md")
		testutil.RunGit(t, repo, "commit", "-m", "track claude skill")
		require.NoError(t, os.RemoveAll(filepath.Join(repo, ".claude", "skills", "personal-skill")))
		require.NoError(t, os.Symlink("../../.agents/skills/personal-skill", filepath.Join(repo, ".claude", "skills", "personal-skill")))

		require.NoError(t, os.WriteFile(filepath.Join(repo, ".agent-layer", "config.toml"), []byte(claudeOnlyCfg), 0o600))
		_, err := Run(repo)
		require.Error(t, err)
		require.ErrorContains(t, err, "tracked by Git or not Git-ignored")
	})

	t.Run("symlinked .claude directory succeeds for external and ignored internal targets, refuses unignored internal targets", func(t *testing.T) {
		// External symlink target outside the Git repo.
		repo := seedRepo(t, string(tplCfg))
		externalClaude := t.TempDir()
		require.NoError(t, os.Symlink(externalClaude, filepath.Join(repo, ".claude")))
		_, err := Run(repo)
		require.NoError(t, err)
		claudeMD, err := os.ReadFile(filepath.Join(externalClaude, "CLAUDE.md")) // #nosec G304 -- test path.
		require.NoError(t, err)
		require.Contains(t, string(claudeMD), "PERSONAL_SYMLINK_RULE")
		require.FileExists(t, filepath.Join(externalClaude, "skills", "personal-skill", "SKILL.md"))

		// Transition to Claude-only with symlinked external .claude also succeeds.
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".agent-layer", "config.toml"), []byte(claudeOnlyCfg), 0o600))
		_, err = Run(repo)
		require.NoError(t, err)
		info, err := os.Lstat(filepath.Join(externalClaude, "skills", "personal-skill"))
		require.NoError(t, err)
		require.Zero(t, info.Mode()&os.ModeSymlink)

		// Internal unignored target inside the same Git repo must be refused before writing.
		repoUnignored := seedRepo(t, claudeOnlyCfg)
		internalDir := filepath.Join(repoUnignored, "relocated-claude")
		require.NoError(t, os.MkdirAll(internalDir, 0o700))
		require.NoError(t, os.Symlink(internalDir, filepath.Join(repoUnignored, ".claude")))
		_, err = Run(repoUnignored)
		require.Error(t, err)
		require.ErrorContains(t, err, "tracked by Git or not Git-ignored")
		require.NoFileExists(t, filepath.Join(internalDir, "CLAUDE.md"))

		// Ignoring /relocated-claude/ allows the internal symlink target to sync cleanly.
		require.NoError(t, os.WriteFile(filepath.Join(repoUnignored, ".agent-layer", "gitignore.block"), append(blockBytes, []byte("\n/relocated-claude/\n")...), 0o600))
		_, err = Run(repoUnignored)
		require.NoError(t, err)
		claudeMD, err = os.ReadFile(filepath.Join(internalDir, "CLAUDE.md")) // #nosec G304 -- test path.
		require.NoError(t, err)
		require.Contains(t, string(claudeMD), "PERSONAL_SYMLINK_RULE")
	})
}

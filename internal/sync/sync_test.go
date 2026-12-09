package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/templates"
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

func TestRunProjectsMCPServersForHostOSAndRemovesStaleEntries(t *testing.T) {
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "")
	t.Setenv("AL_DEV_EXECUTABLE", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	writeAllAgentsDisabledProject(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	base, err := os.ReadFile(configPath) // #nosec G304 -- test-owned path.
	require.NoError(t, err)
	const server = `
[[mcp.servers]]
id = "os-test-%s"
enabled = true
transport = "stdio"
command = "%s"
`
	enabledClients := strings.ReplaceAll(string(base), "enabled = false", "enabled = true") + "\n[agents.muse]\nenabled = true\n"
	sharedServer := fmt.Sprintf(server, "all", "shared-tool")
	macServer := fmt.Sprintf(server, "darwin", "/Applications/Example.app/Contents/MacOS/tool")
	linuxServer := fmt.Sprintf(server, "linux", "/usr/bin/example-tool")
	syncConfig := func(configText string) {
		t.Helper()
		require.NoError(t, os.WriteFile(configPath, []byte(configText), 0o600)) // #nosec G703 -- test-owned path.
		_, err := Run(root)
		require.NoError(t, err)
	}
	syncConfig(enabledClients + sharedServer + macServer + linuxServer)
	outputs := []struct{ path, pattern string }{
		{".codex/config.toml", `mcp_servers."os-test-%s"`},
		{".vscode/mcp.json", `"os-test-%s"`},
		{".copilot/mcp-config.json", `"os-test-%s"`},
		{".grok/config.toml", `mcp_servers."os-test-%s"`},
		{".grok/config.toml", `mcp__os-test-%s__*`},
		{".claude/settings.json", `mcp__os-test-%s__*`},
		{".agy/antigravity-cli/settings.json", `mcp(os-test-%s/)`},
		{".agy/antigravity-cli/mcp_config.json", `"os-test-%s"`},
	}
	assertOutputs := func(filtered bool) {
		t.Helper()
		visibleOS := func(goos string) bool { return !filtered || goos == "all" || goos == runtime.GOOS }
		for _, output := range outputs {
			data, err := os.ReadFile(filepath.Join(root, output.path)) // #nosec G304 -- test-owned path.
			require.NoError(t, err)
			for _, goos := range []string{"all", "darwin", "linux"} {
				require.Equal(t, visibleOS(goos), strings.Contains(string(data), fmt.Sprintf(output.pattern, goos)), "%s, server %s", output.path, goos)
			}
		}
		data, err := os.ReadFile(filepath.Join(root, ".mcp.json")) // #nosec G304 -- test-owned path.
		require.NoError(t, err)
		var shared mcpConfig
		require.NoError(t, json.Unmarshal(data, &shared))
		for _, goos := range []string{"all", "darwin", "linux"} {
			entry, found := shared.Servers["os-test-"+goos]
			require.Equal(t, visibleOS(goos), found, ".mcp.json, server %s", goos)
			if found {
				require.NotNil(t, entry.Enabled, "Muse enablement for %s", goos)
				require.True(t, *entry.Enabled, "Muse enablement for %s", goos)
			}
		}
	}
	assertOutputs(false)
	syncConfig(enabledClients + sharedServer + "os = []\n" + macServer + "os = [\"darwin\"]\n" + linuxServer + "os = [\"linux\"]\n")
	assertOutputs(true)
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

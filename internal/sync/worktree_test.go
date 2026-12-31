package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/linkedworktree"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/providertrust"
	"github.com/conn-castle/agent-layer/internal/sync/codexmerge"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

const testWorktreeConfigTOML = `[approvals]
mode = "all"
[[instructions.local]]
selectors = ["00_rules.md"]
order = 10
[agents.claude]
enabled = true
local_config_dir = true
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = true
local_config_dir = true
[agents.antigravity]
enabled = true
[agents.grok]
enabled = true
[agents.muse]
enabled = true
[agents.vscode]
enabled = true
[agents.copilot_cli]
enabled = true
[[mcp.servers]]
id = "repo-fs"
enabled = true
transport = "stdio"
command = "echo"
args = ["${AL_REPO_ROOT}"]
env = { TOKEN = "${AL_SECRET_TOKEN}" }
[[mcp.servers]]
id = "repo-http"
enabled = true
clients = ["antigravity"]
transport = "http"
url = "https://example.test/${AL_REPO_ROOT}"
`

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- test-owned fixture path.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func setupLinkedWorktreeSyncRepo(t *testing.T, layout string) (mainDir, nestedWT, extWT string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")

	base := t.TempDir()
	mainDir = testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatalf("install.Run: %v", err)
	}
	for rel, body := range map[string]string{
		".agent-layer/config.toml":              testWorktreeConfigTOML,
		".agent-layer/.env":                     "AL_SECRET_TOKEN=secret-42\n",
		".agent-layer/instructions/00_rules.md": "# Rules\nFollow rules.\n",
	} {
		if err := os.WriteFile(filepath.Join(mainDir, filepath.FromSlash(rel)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	switch layout {
	case "tracked":
		blockPath := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
		updated := strings.Replace(readTestFile(t, blockPath), "\n/.agent-layer/\n", "\n# /.agent-layer/\n", 1)
		if err := os.WriteFile(blockPath, []byte(updated), 0o600); err != nil { // #nosec G703 -- test-owned fixture path.
			t.Fatal(err)
		}
		if err := install.EnsureGitignore(install.RealSystem{}, filepath.Join(mainDir, ".gitignore"), updated); err != nil {
			t.Fatal(err)
		}
		testutil.RunGit(t, mainDir, "add", ".gitignore", ".agent-layer")
	case "gitignored":
		testutil.RunGit(t, mainDir, "add", ".gitignore")
	case "partly-tracked":
		testutil.RunGit(t, mainDir, "add", ".gitignore")
		testutil.RunGit(t, mainDir, "add", "-f", ".agent-layer/instructions")
	default:
		t.Fatalf("unknown layout %q", layout)
	}
	testutil.RunGit(t, mainDir, "commit", "--quiet", "-m", layout)

	if _, err := RunContext(context.Background(), mainDir); err != nil {
		t.Fatalf("main sync: %v", err)
	}
	nestedWT = testutil.AddWorktree(t, mainDir, filepath.Join(mainDir, ".agent-layer", "worktrees", "wt-nested"), "feat-nested")
	extWT = testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt-ext"), "feat-ext")
	return mainDir, nestedWT, extWT
}

func TestSyncLinkedWorktreeLayoutsAndSharedStorage(t *testing.T) {
	for _, layout := range []string{"tracked", "gitignored", "partly-tracked"} {
		t.Run(layout, func(t *testing.T) {
			mainDir, nestedWT, extWT := setupLinkedWorktreeSyncRepo(t, layout)
			mainAgentsBefore := readTestFile(t, filepath.Join(mainDir, "AGENTS.md"))

			for _, wt := range []string{nestedWT, extWT} {
				if _, err := RunForWorkspaceContext(context.Background(), mainDir, wt); err != nil {
					t.Fatalf("sync worktree %s: %v", wt, err)
				}
				if !strings.Contains(readTestFile(t, filepath.Join(wt, "AGENTS.md")), "Main checkout: "+mainDir) {
					t.Fatalf("worktree AGENTS.md missing main checkout header")
				}
				if !strings.Contains(readTestFile(t, filepath.Join(wt, ".mcp.json")), wt) {
					t.Fatalf("worktree .mcp.json did not resolve AL_REPO_ROOT to %s", wt)
				}
				for _, forbidden := range []string{"open-vscode.command", "open-vscode.sh", ".claude-config", ".grok-config", ".agy", ".agent-layer/.env"} {
					if _, err := os.Lstat(filepath.Join(wt, filepath.FromSlash(forbidden))); !os.IsNotExist(err) {
						t.Fatalf("unexpected %s in worktree %s", forbidden, wt)
					}
				}
				if status := testutil.RunGit(t, wt, "status", "--porcelain"); status != "" {
					t.Fatalf("worktree %s git status dirty:\n%s", wt, status)
				}
			}

			if readTestFile(t, filepath.Join(mainDir, "AGENTS.md")) != mainAgentsBefore {
				t.Fatal("main AGENTS.md changed after worktree sync")
			}
			for rel, want := range map[string]string{".agent-layer/working/note.md": "keep", ".agent-layer/cache/item.bin": "cached"} {
				if err := os.WriteFile(filepath.Join(extWT, filepath.FromSlash(rel)), []byte(want), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			testutil.RunGit(t, mainDir, "worktree", "remove", "--force", extWT)
			for rel, want := range map[string]string{".agent-layer/working/note.md": "keep", ".agent-layer/cache/item.bin": "cached"} {
				if got := readTestFile(t, filepath.Join(mainDir, filepath.FromSlash(rel))); got != want {
					t.Fatalf("shared %s lost after remove: got %q", rel, got)
				}
			}
		})
	}
}

func TestSyncLinkedWorktreeSharedStorageConflictAndWarnings(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	require.Empty(t, linkedworktree.InspectWarnings(mainDir, mainDir+"/."))
	require.Empty(t, linkedworktree.InspectWarnings(mainDir, extWT))
	localWorking := filepath.Join(extWT, ".agent-layer", "working")
	if err := os.MkdirAll(localWorking, 0o750); err != nil {
		t.Fatal(err)
	}
	localFile := filepath.Join(localWorking, "local.txt")
	if err := os.WriteFile(localFile, []byte("preserve-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err == nil {
		t.Fatal("expected sync to fail on non-empty local working/ conflict")
	}
	if got := readTestFile(t, localFile); got != "preserve-me" {
		t.Fatalf("conflict must preserve local file: got %q", got)
	}
	var hasConflict, hasGitignore bool
	for _, w := range linkedworktree.InspectWarnings(mainDir, extWT) {
		require.Equal(t, warnings.SeverityWarning, w.Severity)
		hasConflict = hasConflict || w.Code == warnings.CodeLinkedWorktreeSharedStorageConflict
		hasGitignore = hasGitignore || w.Code == warnings.CodeLinkedWorktreeGitignoreOutdated
	}
	if !hasConflict || hasGitignore {
		t.Fatal("expected a storage conflict and no gitignore warning while Git ignores the paths")
	}
	require.NoError(t, os.Remove(filepath.Join(extWT, ".gitignore")))
	require.NotNil(t, linkedworktree.GitignoreWarning(mainDir, extWT))
}

func TestCheckLinkedWorktreeCodexTrust(t *testing.T) {
	main, _, wt := setupLinkedWorktreeSyncRepo(t, "gitignored")
	project, err := config.LoadProjectConfigForWorkspace(main, wt)
	require.NoError(t, err)
	managed := filepath.Join(main, ".codex", "config.toml")
	mainConfig := readTestFile(t, managed)
	foreign := testutil.PhysicalPath(t, t.TempDir())
	external := filepath.Join(foreign, "config.toml")

	check := func(home, wantDispatch string, wantAgents ...string) {
		t.Helper()
		env := []string{"CODEX_HOME=" + home}
		before := testutil.SnapshotEvidence(t, main, wt, foreign)
		prereq := providertrust.CheckLinkedWorktreeCodexTrust(project, env, IsLinkedWorktreeSynced)
		if wantDispatch == "" {
			require.Nil(t, prereq)
		} else {
			require.NotNil(t, prereq)
			require.Equal(t, wantDispatch, prereq.ConfigPath)
		}
		var got []string
		for _, p := range providertrust.CheckLinkedWorktreeCodexTrustForAgents(main, wt, env, project.Env, project.Config.Agents) {
			got = append(got, p.ConfigPath)
		}
		require.Equal(t, wantAgents, got)
		require.Equal(t, before, testutil.SnapshotEvidence(t, main, wt, foreign))
	}

	// Only dispatch can rely on initial sync seeding the managed home.
	require.NoError(t, os.Remove(managed))
	check("", "", managed)
	check(foreign, external, external, managed) // VS Code still uses main.
	_, err = RunForWorkspaceContext(t.Context(), main, wt)
	require.NoError(t, err)
	require.NoError(t, os.Remove(managed))
	check("", managed, managed)
	require.NoError(t, os.WriteFile(managed, []byte(mainConfig), 0o600))
	check("", "") // Trust inherited from the main checkout.

	const entry = "[projects.%q]\ntrust_level = %q\n"
	mainTrust := fmt.Sprintf(entry, main, "trusted")
	for _, content := range []string{mainTrust, fmt.Sprintf(entry, wt, "trusted")} {
		require.NoError(t, os.WriteFile(external, []byte(content), 0o600))
		check(foreign, "")
	}
	for content, untrusted := range map[string]bool{
		"":                                    false,
		"[":                                   false,
		fmt.Sprintf(entry, main, "untrusted"): false,
		mainTrust + fmt.Sprintf(entry, wt, "untrusted"): true,
	} {
		require.NoError(t, os.WriteFile(external, []byte(content), 0o600))
		got := providertrust.CheckLinkedWorktreeCodexTrustForAgents(main, wt, []string{"CODEX_HOME=" + foreign}, project.Env, project.Config.Agents)
		require.Len(t, got, 1)
		require.Equal(t, untrusted, got[0].Untrusted, content)
		require.Contains(t, got[0].Fix(), wt)
	}
}

func TestSyncLinkedWorktreeConcurrentCodexTrustAndAntigravityMCP(t *testing.T) {
	mainDir, nestedWT, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for _, ws := range []string{mainDir, nestedWT, extWT} {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			_, err := RunForWorkspaceContext(context.Background(), mainDir, target)
			errs <- err
		}(ws)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent sync failed: %v", err)
		}
	}

	mainCodexCfg := readTestFile(t, filepath.Join(mainDir, ".codex", "config.toml"))
	for _, expected := range []string{mainDir, nestedWT, extWT} {
		if !strings.Contains(mainCodexCfg, expected) {
			t.Fatalf("main .codex/config.toml missing trust entry for %s", expected)
		}
	}

	agyPath := filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json")
	checkAgyWrapped := func(wantWrapped bool) {
		t.Helper()
		var doc struct {
			MCPServers map[string]struct {
				Args []string `json:"args"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(readTestFile(t, agyPath)), &doc); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(doc.MCPServers["repo-fs"].Args, " "), "__mcp-exec"); got != wantWrapped {
			t.Fatalf("antigravity repo-fs wrapped=%t, want %t", got, wantWrapped)
		}
	}
	checkAgyWrapped(true)

	extCodexHome := filepath.Join(t.TempDir(), "ext-codex")
	if err := os.MkdirAll(extCodexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", extCodexHome)
	res, err := RunForWorkspaceContext(context.Background(), mainDir, extWT)
	if err != nil {
		t.Fatalf("sync with external CODEX_HOME: %v", err)
	}
	var hasTrustWarn, hasHTTPWarn bool
	for _, w := range res.AllWarnings {
		hasTrustWarn = hasTrustWarn || w.Code == warnings.CodeLinkedWorktreeCodexTrustRequired
		hasHTTPWarn = hasHTTPWarn || w.Code == warnings.CodeLinkedWorktreeAntigravityHTTPMCP
	}
	if !hasTrustWarn || !hasHTTPWarn {
		t.Fatalf("expected codex trust and agy HTTP warnings, got %+v", res.AllWarnings)
	}
	if err := os.WriteFile(filepath.Join(extCodexHome, "config.toml"), []byte("[projects.\""+extWT+"\"]\ntrust_level = \"trusted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = RunForWorkspaceContext(context.Background(), mainDir, extWT)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range res.AllWarnings {
		if w.Code == warnings.CodeLinkedWorktreeCodexTrustRequired {
			t.Fatalf("unexpected trust warning after trusting worktree: %+v", w)
		}
	}

	// A caller environment selects the home to check instead of the process one.
	policy := PolicyForEnv([]string{"CODEX_HOME=" + t.TempDir()})
	require.NoError(t, policy.WithLockedProjectForWorkspace(t.Context(), mainDir, extWT, func(project *config.ProjectConfig) error {
		res, err = policy.EnsureLockedProjectForWorkspace(t.Context(), mainDir, extWT, project)
		return err
	}))
	require.True(t, slices.ContainsFunc(res.AllWarnings, func(w warnings.Warning) bool {
		return w.Code == warnings.CodeLinkedWorktreeCodexTrustRequired
	}))

	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", nestedWT)
	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", extWT)
	if _, err := RunContext(context.Background(), mainDir); err != nil {
		t.Fatal(err)
	}
	checkAgyWrapped(false)
}

func TestSyncPrunesOnlyManagedCodexWorktreeTrust(t *testing.T) {
	mainDir, liveWT, removedWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	manualWT := testutil.AddWorktree(t, mainDir, filepath.Join(filepath.Dir(mainDir), "manual-wt"), "feat-manual")
	configPath := filepath.Join(mainDir, ".codex", "config.toml")
	manualGrant := fmt.Sprintf("\n[projects.%q]\ntrust_level = \"trusted\" # trusted by hand\n", manualWT)
	require.NoError(t, os.WriteFile(configPath, []byte(readTestFile(t, configPath)+manualGrant), 0o600))
	for _, wt := range []string{liveWT, removedWT, manualWT} {
		_, err := RunForWorkspaceContext(context.Background(), mainDir, wt)
		require.NoError(t, err)
	}
	projects := readCodexTestProjects(t, configPath)
	for _, wt := range []string{liveWT, removedWT, manualWT} {
		require.Equal(t, "trusted", projects[wt]["trust_level"], wt)
	}

	for _, wt := range []string{removedWT, manualWT} {
		testutil.RunGit(t, mainDir, "worktree", "remove", "--force", wt)
	}
	// A directory at the former worktree path must not inherit the trust grant.
	require.NoError(t, os.Mkdir(removedWT, 0o750))
	_, err := RunForWorkspaceContext(context.Background(), mainDir, liveWT)
	require.NoError(t, err)
	projects = readCodexTestProjects(t, configPath)
	require.NotContains(t, projects, removedWT)
	require.Equal(t, "trusted", projects[liveWT]["trust_level"])
	require.Equal(t, "trusted", projects[manualWT]["trust_level"])
	require.Contains(t, readTestFile(t, configPath), manualGrant)

	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", liveWT)
	_, err = RunContext(context.Background(), mainDir)
	require.NoError(t, err)
	projects = readCodexTestProjects(t, configPath)
	require.NotContains(t, projects, liveWT)
	require.Equal(t, "trusted", projects[mainDir]["trust_level"])
	require.Equal(t, "trusted", projects[manualWT]["trust_level"])
}

func TestSyncPrunesOnlyImplicitCodexTrustAfterWorktreeRemoval(t *testing.T) {
	mainDir, explicitTrust, otherSettings := setupLinkedWorktreeSyncRepo(t, "gitignored")
	explicitUntrusted := testutil.AddWorktree(t, mainDir, filepath.Join(filepath.Dir(mainDir), "untrusted"), "feat-untrusted")
	worktrees := []string{explicitTrust, otherSettings, explicitUntrusted}
	for _, wt := range worktrees {
		_, err := RunForWorkspaceContext(context.Background(), mainDir, wt)
		require.NoError(t, err)
	}

	codexPath := filepath.Join(mainDir, ".codex", "config.toml")
	content := readTestFile(t, codexPath)
	const marker = "# Agent Layer managed linked worktree trust"
	const userSetting = "custom_setting = true # keep this comment"
	for _, wt := range []string{explicitTrust, explicitUntrusted} {
		header := fmt.Sprintf("[projects.%q]\n", wt)
		require.Contains(t, content, header+"trust_level = \"trusted\" "+marker)
		content = strings.Replace(content, header, header+userSetting+"\n", 1)
	}
	require.NoError(t, os.WriteFile(codexPath, []byte(content), 0o600))

	projectPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	project := readTestFile(t, projectPath) + fmt.Sprintf(`
[agents.codex.agent_specific.projects.%q]
trust_level = "trusted"

[agents.codex.agent_specific.projects.%q]
custom_setting = true

[agents.codex.agent_specific.projects.%q]
trust_level = "untrusted"
`, explicitTrust, otherSettings, explicitUntrusted)
	require.NoError(t, os.WriteFile(projectPath, []byte(project), 0o600))
	for _, wt := range worktrees {
		testutil.RunGit(t, mainDir, "worktree", "remove", "--force", wt)
	}

	_, err := RunContext(context.Background(), mainDir)
	require.NoError(t, err)
	projects := readCodexTestProjects(t, codexPath)
	require.Equal(t, map[string]any{"trust_level": "trusted", "custom_setting": true}, projects[explicitTrust])
	require.Equal(t, map[string]any{"custom_setting": true}, projects[otherSettings])
	require.Equal(t, map[string]any{"trust_level": "untrusted", "custom_setting": true}, projects[explicitUntrusted])
	content = readTestFile(t, codexPath)
	require.Contains(t, content, userSetting)
	require.NotContains(t, content, marker)
}

func TestSyncPrunesCodexTrustForReoccupiedAndPrunableWorktrees(t *testing.T) {
	mainDir, live, offline := setupLinkedWorktreeSyncRepo(t, "gitignored")
	base := filepath.Dir(mainDir)
	reoccupied := testutil.AddWorktree(t, mainDir, filepath.Join(base, "reoccupied"), "feat-reoccupied")
	prunable := testutil.AddWorktree(t, mainDir, filepath.Join(base, "prunable"), "feat-prunable")
	edited := testutil.AddWorktree(t, mainDir, filepath.Join(base, "edited"), "feat-edited")
	for _, wt := range []string{live, offline, reoccupied, prunable, edited} {
		_, err := RunForWorkspaceContext(context.Background(), mainDir, wt)
		require.NoError(t, err)
	}
	configPath := filepath.Join(mainDir, ".codex", "config.toml")
	content := readTestFile(t, configPath)
	editedGrant := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"", edited)
	require.Contains(t, content, editedGrant)
	content = strings.Replace(content, editedGrant, strings.Replace(editedGrant, `"trusted"`, `"untrusted"`, 1), 1)
	content = strings.ReplaceAll(content, "# Agent Layer managed linked worktree trust", "#\tAgent Layer managed linked worktree trust")
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))

	for _, wt := range []string{offline, reoccupied} {
		testutil.RunGit(t, mainDir, "worktree", "lock", "--reason", "removable storage", wt)
	}
	for _, wt := range []string{offline, reoccupied, prunable, edited} {
		require.NoError(t, os.Rename(wt, wt+"-away"))
	}
	require.NoError(t, os.Mkdir(reoccupied, 0o750))
	// Another checkout's gitfile can resolve to the same repository, but
	// its registration still points back to that other checkout.
	require.NoError(t, os.WriteFile(filepath.Join(reoccupied, ".git"), []byte(readTestFile(t, filepath.Join(live, ".git"))), 0o600))
	require.Contains(t, testutil.RunGit(t, mainDir, "worktree", "list", "--porcelain"), "prunable gitdir")

	_, err := RunContext(context.Background(), mainDir)
	require.NoError(t, err)
	projects := readCodexTestProjects(t, configPath)
	require.Equal(t, "trusted", projects[live]["trust_level"])
	require.Equal(t, "trusted", projects[offline]["trust_level"])
	require.Equal(t, "untrusted", projects[edited]["trust_level"])
	require.NotContains(t, projects, reoccupied)
	require.NotContains(t, projects, prunable)

	if runtime.GOOS == "windows" {
		require.NoError(t, os.Mkdir(offline, 0o750))
	} else {
		require.NoError(t, os.Symlink(offline+"-missing", offline))
	}
	_, err = RunContext(context.Background(), mainDir)
	require.NoError(t, err)
	require.NotContains(t, readCodexTestProjects(t, configPath), offline)
}

func TestSyncCodexWorktreeTrustWithGitDiscoveryUnavailable(t *testing.T) {
	mainDir, _, worktree := setupLinkedWorktreeSyncRepo(t, "gitignored")
	_, err := RunForWorkspaceContext(context.Background(), mainDir, worktree)
	require.NoError(t, err)
	configPath := filepath.Join(mainDir, ".codex", "config.toml")
	require.Equal(t, "trusted", readCodexTestProjects(t, configPath)[worktree]["trust_level"])
	isPruningWarning := func(w warnings.Warning) bool {
		return w.Code == warnings.CodeCodexWorktreeTrustPruneFailed
	}

	assertPruningWarning := func(t *testing.T, result *Result) warnings.Warning {
		t.Helper()
		i := slices.IndexFunc(result.Warnings, isPruningWarning)
		require.GreaterOrEqual(t, i, 0, "worktree discovery failure must be visible in sync warnings")
		warning := result.Warnings[i]
		require.Equal(t, configPath, warning.Subject)
		require.Len(t, warning.Details, 1)
		require.Equal(t, "trusted", readCodexTestProjects(t, configPath)[worktree]["trust_level"])
		return warning
	}

	for name, command := range map[string]string{
		"worktree listing unavailable":    "worktree list",
		"worktree validation unavailable": "rev-parse --resolve-git-dir",
	} {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("Git stub requires a POSIX shell")
			}
			git, err := exec.LookPath("git")
			require.NoError(t, err)
			binDir := t.TempDir()
			script := `#!/bin/sh
if [ "$1" = "-C" ] && [ "$3 $4" = "$AL_TEST_FAIL_GIT_COMMAND" ]; then
  printf '%s\n' 'test Git command failed' >&2
  exit 1
fi
exec "$AL_TEST_REAL_GIT" "$@"
`
			require.NoError(t, os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o700)) // #nosec G306 -- executable stub in the test's private bin directory.
			t.Setenv("AL_TEST_REAL_GIT", git)
			t.Setenv("AL_TEST_FAIL_GIT_COMMAND", command)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			content := "model = \"stale-managed-model\"\n\n" + readTestFile(t, configPath)
			require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
			result, err := RunContext(context.Background(), mainDir)
			require.NoError(t, err)
			require.NotContains(t, readTestFile(t, configPath), "stale-managed-model")
			warning := assertPruningWarning(t, result)
			require.Contains(t, warning.Details[0], "test Git command failed")
		})
	}

	t.Run("Git metadata target unavailable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fixture requires symlink creation")
		}
		// Disable Muse here so its independent checks for storing resolved
		// credentials do not mask the Codex cleanup behavior under test.
		projectConfig := filepath.Join(mainDir, ".agent-layer", "config.toml")
		original := readTestFile(t, projectConfig)
		withoutMuse := strings.Replace(original, "[agents.muse]\nenabled = true", "[agents.muse]\nenabled = false", 1)
		require.NoError(t, os.WriteFile(projectConfig, []byte(withoutMuse), 0o600))
		t.Cleanup(func() {
			require.NoError(t, os.WriteFile(projectConfig, []byte(original), 0o600))
		})

		marker := filepath.Join(mainDir, ".git")
		saved := filepath.Join(filepath.Dir(mainDir), "saved-git")
		require.NoError(t, os.Rename(marker, saved))
		t.Cleanup(func() {
			require.NoError(t, os.Remove(marker))
			require.NoError(t, os.Rename(saved, marker))
		})
		require.NoError(t, os.Symlink(saved+"-unavailable", marker))
		result, err := RunContext(context.Background(), mainDir)
		require.NoError(t, err)
		assertPruningWarning(t, result)
	})

	t.Run("no repository metadata", func(t *testing.T) {
		require.NoError(t, os.Rename(filepath.Join(mainDir, ".git"), filepath.Join(filepath.Dir(mainDir), "old-git")))
		result, err := RunContext(context.Background(), mainDir)
		require.NoError(t, err)
		require.NotContains(t, readCodexTestProjects(t, configPath), worktree)
		require.False(t, slices.ContainsFunc(result.AllWarnings, isPruningWarning))
	})
}

func TestSyncPreservesCodexTrustForWorktreePathAlias(t *testing.T) {
	mainDir, _, worktree := setupLinkedWorktreeSyncRepo(t, "gitignored")
	alias := filepath.Join(filepath.Dir(worktree), strings.ToUpper(filepath.Base(worktree)))
	_, err := os.Stat(alias)
	if os.IsNotExist(err) && runtime.GOOS != "windows" {
		// On a case-sensitive filesystem, create a different spelling of the
		// same directory via a symlink to exercise the identity check.
		err = os.Symlink(worktree, alias)
	}
	require.NoError(t, err)
	_, err = RunForWorkspaceContext(context.Background(), mainDir, worktree)
	require.NoError(t, err)
	configPath := filepath.Join(mainDir, ".codex", "config.toml")
	content := readTestFile(t, configPath)
	require.Contains(t, content, fmt.Sprintf("[projects.%q]", worktree))
	content = strings.Replace(content, fmt.Sprintf("[projects.%q]", worktree), fmt.Sprintf("[projects.%q]", alias), 1)
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))

	_, err = RunContext(context.Background(), mainDir)
	require.NoError(t, err)
	require.Equal(t, "trusted", readCodexTestProjects(t, configPath)[alias]["trust_level"])
}

func TestWriteCodexConfigKeepsWorktreeTrustOutsideMainCheckout(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	worktree := testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "feat-wt")
	configPath := filepath.Join(worktree, ".codex", "config.toml")
	require.NoError(t, os.Mkdir(filepath.Dir(configPath), 0o750))
	storedPath := filepath.Join(base, "another-wt")
	content := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\" # Agent Layer managed linked worktree trust\n", storedPath)
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
	project := &config.ProjectConfig{Root: worktree, WorkspaceRoot: worktree}

	warning, err := writeCodexConfigForWorkspace(RealSystem{}, worktree, worktree, project, true, false)
	require.NoError(t, err)
	require.Nil(t, warning)
	require.Equal(t, "trusted", readCodexTestProjects(t, configPath)[storedPath]["trust_level"])
}

func TestWriteCodexConfigPrunesMonorepoTrustButKeepsUserProjectSettings(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	worktree := testutil.AddWorktree(t, mainDir, filepath.Join(base, "monorepo-wt"), "feat-monorepo")
	configRoot := filepath.Join(mainDir, "service")
	workspaceRoot := filepath.Join(worktree, "service")
	for _, dir := range []string{configRoot, workspaceRoot} {
		require.NoError(t, os.Mkdir(dir, 0o750))
	}
	t.Setenv("CODEX_HOME", "")
	project := &config.ProjectConfig{Root: configRoot, WorkspaceRoot: workspaceRoot}
	project.Config.Agents.Codex.LocalConfigDir = testutil.BoolPtr(true)
	warning, err := writeCodexConfigForWorkspace(RealSystem{}, configRoot, workspaceRoot, project, true, true)
	require.NoError(t, err)
	require.Nil(t, warning)
	configPath := filepath.Join(configRoot, ".codex", "config.toml")
	// A main sync must recognize the subproject of a live linked worktree.
	project.WorkspaceRoot = configRoot
	warning, err = writeCodexConfigForWorkspace(RealSystem{}, configRoot, configRoot, project, true, false)
	require.NoError(t, err)
	require.Nil(t, warning)
	require.Equal(t, "trusted", readCodexTestProjects(t, configPath)[workspaceRoot]["trust_level"])

	head := fmt.Sprintf("[projects.%q]\n", workspaceRoot)
	userEdit := strings.Replace(readTestFile(t, configPath), head, head+"custom_setting = true\n", 1)
	require.NoError(t, os.WriteFile(configPath, []byte(userEdit), 0o600))
	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", worktree)
	warning, err = writeCodexConfigForWorkspace(RealSystem{}, configRoot, configRoot, project, true, false)
	require.NoError(t, err)
	require.Nil(t, warning)
	require.Equal(t, map[string]any{"custom_setting": true}, readCodexTestProjects(t, configPath)[workspaceRoot])
}

func readCodexTestProjects(t *testing.T, path string) map[string]map[string]any {
	t.Helper()
	var cfg struct {
		Projects map[string]map[string]any `toml:"projects"`
	}
	require.NoError(t, toml.Unmarshal([]byte(readTestFile(t, path)), &cfg))
	return cfg.Projects
}

func TestSyncConfinesCodexOutputs(t *testing.T) {
	main, _, wt := setupLinkedWorktreeSyncRepo(t, "gitignored")
	mainHome, wtHome := filepath.Join(main, ".codex"), filepath.Join(wt, ".codex")
	require.NoError(t, os.Mkdir(filepath.Join(wt, "home"), 0o700))
	require.NoError(t, os.Symlink("home", wtHome))
	_, err := RunForWorkspaceContext(t.Context(), main, wt)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(wt, "home", "rules", "default.rules"))

	outside, rules := t.TempDir(), t.TempDir()
	writeExistingCodexConfig(t, outside, "native = true\n")
	foreignHome := filepath.Join(outside, ".codex")
	foreignConfig := filepath.Join(outside, projection.CodexConfigPath)
	for _, tc := range []struct{ workspace, link, target string }{
		{wt, filepath.Join(wtHome, "rules"), rules},
		{wt, filepath.Join(mainHome, "rules"), rules},
		{wt, filepath.Join(wt, projection.CodexConfigPath), foreignConfig},
		{wt, filepath.Join(main, projection.CodexConfigPath), foreignConfig},
		{main, filepath.Join(main, projection.CodexConfigPath), foreignConfig},
		{wt, wtHome, mainHome},
		{wt, mainHome, foreignHome},
		{main, mainHome, foreignHome},
	} {
		instructions := filepath.Join(tc.workspace, "AGENTS.md")
		require.NoError(t, os.WriteFile(instructions, []byte("unchanged"), 0o600))
		require.NoError(t, os.RemoveAll(tc.link))
		require.NoError(t, os.Symlink(tc.target, tc.link))
		_, err := RunForWorkspaceContext(t.Context(), main, tc.workspace)
		require.ErrorContains(t, err, "outside checkout", tc.link)
		target, err := os.Readlink(tc.link)
		require.NoError(t, err)
		require.Equal(t, tc.target, target)
		require.Equal(t, "unchanged", readTestFile(t, instructions))
		require.NoError(t, os.Remove(tc.link))
	}
	require.Equal(t, "native = true\n", readCodexConfig(t, outside))
	require.NoDirExists(t, filepath.Join(foreignHome, "rules"))
	require.NoFileExists(t, filepath.Join(rules, "default.rules"))
}

// A linked-worktree sync refreshes everything it owns in main's shared provider
// homes: revoked Codex approval rules and disabled Antigravity outputs must not
// linger there until someone syncs from main.
func TestSyncLinkedWorktreeRefreshesMainSharedHomes(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	const revoked = "zz-revoked-command"
	allowPath := filepath.Join(mainDir, ".agent-layer", "commands.allow")
	mainRules := filepath.Join(mainDir, ".codex", "rules", "default.rules")
	agyMCP := filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json")

	if err := os.WriteFile(allowPath, []byte("git status\n"+revoked+" run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunContext(context.Background(), mainDir); err != nil {
		t.Fatalf("main sync: %v", err)
	}
	if !strings.Contains(readTestFile(t, mainRules), revoked) {
		t.Fatalf("fixture: main rules missing %s", revoked)
	}
	if _, err := os.Stat(agyMCP); err != nil {
		t.Fatalf("fixture: main Antigravity MCP config missing: %v", err)
	}

	if err := os.WriteFile(allowPath, []byte("git status\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	disabled := strings.Replace(testWorktreeConfigTOML, "[agents.antigravity]\nenabled = true", "[agents.antigravity]\nenabled = false", 1)
	if err := os.WriteFile(configPath, []byte(disabled), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
		t.Fatalf("worktree sync: %v", err)
	}

	wtRules := filepath.Join(extWT, ".codex", "rules", "default.rules")
	for _, rules := range []string{mainRules, wtRules} {
		if content := readTestFile(t, rules); strings.Contains(content, revoked) || !strings.Contains(content, `"status"`) {
			t.Fatalf("%s not refreshed from commands.allow:\n%s", rules, content)
		}
	}
	if _, err := os.Lstat(agyMCP); !os.IsNotExist(err) {
		t.Fatalf("main Antigravity MCP config survived disabling Antigravity from a worktree: %v", err)
	}
	if hooks, err := os.ReadFile(filepath.Join(mainDir, ".agy", "config", "hooks.json")); err == nil && strings.Contains(string(hooks), "herdr") { // #nosec G304 -- test-owned fixture path.
		t.Fatalf("main Antigravity HerdR hook survived disabling Antigravity from a worktree:\n%s", hooks)
	}

	// Disabling Codex CLI (even with local_config_dir turned off) while VS Code
	// remains enabled must clear generated rules in both the worktree and main
	// so revoked approvals cannot persist, while preserving user-authored rules.
	codexDisabled := strings.Replace(disabled, "[agents.codex]\nenabled = true\nlocal_config_dir = true", "[agents.codex]\nenabled = false\nlocal_config_dir = false", 1)
	if err := os.WriteFile(configPath, []byte(codexDisabled), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
		t.Fatalf("worktree sync with codex disabled: %v", err)
	}
	for _, rules := range []string{mainRules, wtRules} {
		if _, err := os.Lstat(rules); !os.IsNotExist(err) {
			t.Fatalf("%s survived disabling Codex CLI while VS Code stays enabled: %v", rules, err)
		}
	}
	if err := os.WriteFile(mainRules, []byte("# user-managed rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
		t.Fatalf("worktree sync preserving user rules: %v", err)
	}
	if got := readTestFile(t, mainRules); got != "# user-managed rule\n" {
		t.Fatalf("user-authored %s modified: %q", mainRules, got)
	}

	// cleanCodexRules must follow in-root symlinked .codex directories without
	// deleting generated rules outside the repository root.
	symRoot := t.TempDir()
	inRootCodex := filepath.Join(symRoot, "codex-target")
	outRootCodex := filepath.Join(t.TempDir(), "codex-outside")
	for _, tc := range []struct {
		name, target string
		wantRemoved  bool
	}{
		{"in-root symlink", inRootCodex, true},
		{"out-of-root symlink", outRootCodex, false},
	} {
		if err := os.MkdirAll(filepath.Join(tc.target, "rules"), 0o700); err != nil {
			t.Fatal(err)
		}
		rules := filepath.Join(tc.target, "rules", "default.rules")
		if err := os.WriteFile(rules, []byte(projection.CodexRulesGeneratedPrefix+"prefix_rule(pattern=[\"echo\"], decision=\"allow\")\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(symRoot, ".codex"))
		if err := os.Symlink(tc.target, filepath.Join(symRoot, ".codex")); err != nil {
			t.Fatal(err)
		}
		if err := cleanCodexRules(RealSystem{}, symRoot); err != nil {
			t.Fatalf("cleanCodexRules (%s): %v", tc.name, err)
		}
		_, err := os.Lstat(rules)
		if removed := os.IsNotExist(err); removed != tc.wantRemoved {
			t.Fatalf("%s: rules removed = %t, want %t (err=%v)", tc.name, removed, tc.wantRemoved, err)
		}
	}

	// Disabling both Codex CLI and VS Code (with local_config_dir = true) from a
	// linked worktree must clean managed HerdR/chime hooks from both roots.
	if err := os.WriteFile(configPath, []byte(testWorktreeConfigTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
		t.Fatalf("re-enable codex sync: %v", err)
	}
	codexConfigs := []string{filepath.Join(mainDir, ".codex", "config.toml"), filepath.Join(extWT, ".codex", "config.toml")}
	for _, cfg := range codexConfigs {
		if content := readTestFile(t, cfg); !strings.Contains(content, codexmerge.HerdRBeginMarker) {
			t.Fatalf("fixture: expected HerdR hook in %s before disabling", cfg)
		}
	}
	bothDisabled := strings.Replace(
		strings.Replace(disabled, "[agents.codex]\nenabled = true", "[agents.codex]\nenabled = false", 1),
		"[agents.vscode]\nenabled = true", "[agents.vscode]\nenabled = false", 1,
	)
	if err := os.WriteFile(configPath, []byte(bothDisabled), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
		t.Fatalf("worktree sync with codex and vscode disabled: %v", err)
	}
	for _, cfg := range codexConfigs {
		if content := readTestFile(t, cfg); strings.Contains(content, codexmerge.HerdRBeginMarker) {
			t.Fatalf("HerdR hook survived disabling Codex and VS Code in %s:\n%s", cfg, content)
		}
	}
}

// The worktree's disposable Codex layer runs a development build rooted in
// either checkout; main's shared home only ever runs one rooted in main.
func TestSyncLinkedWorktreeCodexDevelopmentExecutableRoots(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	source := filepath.Join(testutil.PhysicalPath(t, t.TempDir()), "al-dev-fixture")
	if err := os.WriteFile(source, []byte("fixture"), 0o700); err != nil { // #nosec G306 -- executable development fixture.
		t.Fatal(err)
	}
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "1")
	t.Setenv("AL_DEV_EXECUTABLE", source)
	// The HerdR hook names the executable too, so inspect only the built-in
	// Agent Dispatch MCP launcher.
	dispatchUses := func(root string) bool {
		t.Helper()
		var doc struct {
			MCPServers map[string]struct {
				Args []string `toml:"args"`
			} `toml:"mcp_servers"`
		}
		if err := toml.Unmarshal([]byte(readTestFile(t, filepath.Join(root, ".codex", "config.toml"))), &doc); err != nil {
			t.Fatal(err)
		}
		server, ok := doc.MCPServers[projection.BuiltInDispatchServerID]
		if !ok {
			t.Fatalf("%s Codex config has no built-in dispatch server", root)
		}
		return slices.Contains(server.Args, source)
	}

	for _, tc := range []struct {
		name, devRoot string
		wantMain      bool
	}{
		{"rooted in main", mainDir, true},
		{"rooted in the worktree", extWT, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AL_DEV_SOURCE_ROOT", tc.devRoot)
			if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
				t.Fatalf("worktree sync: %v", err)
			}
			if !dispatchUses(extWT) {
				t.Fatal("worktree Codex layer dropped the development executable")
			}
			if got := dispatchUses(mainDir); got != tc.wantMain {
				t.Fatalf("main shared Codex home runs the development executable = %t, want %t", got, tc.wantMain)
			}
		})
	}
}

// al doctor must report every working/cache entry al sync refuses to overwrite.
func TestInspectLinkedWorktreeWarningsMatchesSyncRefusals(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	cache := filepath.Join(extWT, ".agent-layer", "cache")
	conflict := func() bool {
		for _, w := range linkedworktree.InspectWarnings(mainDir, extWT) {
			if w.Code == warnings.CodeLinkedWorktreeSharedStorageConflict {
				return true
			}
		}
		return false
	}

	// Before the first sync creates main's directories, and after it links
	// them, the managed link is not a conflict.
	if err := os.RemoveAll(filepath.Join(mainDir, ".agent-layer", "cache")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cache), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mainDir, ".agent-layer", "cache"), cache); err != nil {
		t.Fatal(err)
	}
	if conflict() {
		t.Fatal("link to main's not-yet-created directory reported as a conflict")
	}
	// A relative link through a missing intermediate directory (`missing/..`)
	// cannot resolve to mainDir and must be rejected; a valid relative link is accepted.
	relToMain, err := filepath.Rel(filepath.Dir(cache), filepath.Join(mainDir, ".agent-layer", "cache"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, target string
		wantConflict bool
	}{
		{"valid relative link to missing main", relToMain, false},
		{"missing intermediate before dotdot", filepath.Dir(relToMain) + string(os.PathSeparator) + "missing" + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "cache", true},
	} {
		if err := os.Remove(cache); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tc.target, cache); err != nil {
			t.Fatal(err)
		}
		if got := conflict(); got != tc.wantConflict {
			t.Fatalf("%s: conflict = %t, want %t", tc.name, got, tc.wantConflict)
		}
	}
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mainDir, ".agent-layer", "cache"), cache); err != nil {
		t.Fatal(err)
	}
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
		t.Fatalf("worktree sync: %v", err)
	}
	if conflict() {
		t.Fatal("managed shared-storage links reported as a conflict")
	}

	elsewhere := t.TempDir()
	for name, occupy := range map[string]func() error{
		"unmanaged file":      func() error { return os.WriteFile(cache, []byte("local"), 0o600) },
		"dangling symlink":    func() error { return os.Symlink(filepath.Join(elsewhere, "missing"), cache) },
		"misdirected symlink": func() error { return os.Symlink(elsewhere, cache) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.Remove(cache); err != nil {
				t.Fatal(err)
			}
			if err := occupy(); err != nil {
				t.Fatal(err)
			}
			if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err == nil {
				t.Fatal("expected sync to refuse the conflicting entry")
			}
			if !conflict() {
				t.Fatal("al doctor inspection missed a conflict al sync refuses")
			}
		})
	}

	// Symlinks and non-directories at main's shared-storage path must also be
	// refused by both sync and doctor regardless of what occupies the worktree.
	mainCache := filepath.Join(mainDir, ".agent-layer", "cache")
	for mainName, occupyMain := range map[string]func() error{
		"main symlink to dir":   func() error { return os.Symlink(elsewhere, mainCache) },
		"main dangling symlink": func() error { return os.Symlink(filepath.Join(elsewhere, "missing"), mainCache) },
		"main regular file":     func() error { return os.WriteFile(mainCache, []byte("file"), 0o600) },
	} {
		for wtName, occupyWT := range map[string]func() error{
			"worktree linked":    func() error { return os.Symlink(mainCache, cache) },
			"worktree missing":   func() error { return nil },
			"worktree empty dir": func() error { return os.Mkdir(cache, 0o750) },
		} {
			t.Run(mainName+"/"+wtName, func(t *testing.T) {
				if err := os.RemoveAll(mainCache); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(cache); err != nil {
					t.Fatal(err)
				}
				if err := occupyMain(); err != nil {
					t.Fatal(err)
				}
				if err := occupyWT(); err != nil {
					t.Fatal(err)
				}
				if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err == nil {
					t.Fatal("expected sync to refuse invalid main shared storage")
				}
				if !conflict() {
					t.Fatal("al doctor inspection missed invalid main shared storage")
				}
			})
		}
	}

	// A symlink or file at <workspaceRoot>/.agent-layer must also fail both sync and doctor.
	if err := os.RemoveAll(mainCache); err != nil {
		t.Fatal(err)
	}
	wsAgentLayer := filepath.Join(extWT, ".agent-layer")
	for name, occupy := range map[string]func() error{
		"worktree .agent-layer symlink": func() error { return os.Symlink(elsewhere, wsAgentLayer) },
		"worktree .agent-layer file":    func() error { return os.WriteFile(wsAgentLayer, []byte("file"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.RemoveAll(wsAgentLayer); err != nil {
				t.Fatal(err)
			}
			if err := occupy(); err != nil {
				t.Fatal(err)
			}
			if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err == nil {
				t.Fatal("expected sync to refuse invalid worktree .agent-layer")
			}
			if !conflict() {
				t.Fatal("al doctor inspection missed invalid worktree .agent-layer")
			}
		})
	}
}

type failWriteSystem struct {
	RealSystem
	suffix string
}

func (s failWriteSystem) WriteFileAtomic(name string, data []byte, perm os.FileMode) error {
	if strings.HasSuffix(filepath.ToSlash(name), s.suffix) {
		return fmt.Errorf("injected write failure for %s", name)
	}
	return s.RealSystem.WriteFileAtomic(name, data, perm)
}

func TestInitialLinkedWorktreeSyncGitignoreCoverage(t *testing.T) {
	for _, tc := range []struct {
		name            string
		copilotEnabled  bool
		directoryOnly   bool
		ignoredParent   bool
		missingMuseTemp bool
		invalidBlock    bool
	}{
		{name: "covers enabled outputs"},
		{name: "shared storage covered by ignored parent", ignoredParent: true},
		{name: "missing enabled client rule", copilotEnabled: true},
		{name: "missing Muse temporary file rule", missingMuseTemp: true},
		{name: "directory-only shared storage rule", directoryOnly: true},
		{name: "invalid template despite coverage", invalidBlock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mainDir, _, wt := setupLinkedWorktreeSyncRepo(t, "tracked")
			blockPath := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
			block := readTestFile(t, blockPath)
			worktreeBlock := strings.ReplaceAll(block, "/.copilot/\n", "")
			if tc.ignoredParent {
				worktreeBlock = strings.ReplaceAll(worktreeBlock, "# /.agent-layer/\n", "/.agent-layer/\n")
			}
			if tc.missingMuseTemp {
				worktreeBlock = strings.ReplaceAll(worktreeBlock, "/.mcp.json.tmp-*\n", "")
			}
			cache := filepath.Join(wt, ".agent-layer", "cache")
			require.NoError(t, os.Mkdir(cache, 0o750))
			if tc.directoryOnly {
				worktreeBlock = strings.ReplaceAll(worktreeBlock, "/.agent-layer/cache\n", "/.agent-layer/cache/\n")
				inner := filepath.Join(wt, ".agent-layer", ".gitignore")
				require.NoError(t, os.WriteFile(inner, []byte("/cache/\n"), 0o600))
				testutil.RunGit(t, wt, "add", ".agent-layer/.gitignore")
			}
			gitignore := filepath.Join(wt, ".gitignore")
			require.NoError(t, install.EnsureGitignore(RealSystem{}, gitignore, worktreeBlock))
			testutil.RunGit(t, wt, "add", ".gitignore")
			testutil.RunGit(t, wt, "commit", "-qm", "use worktree ignore rules")
			require.Equal(t, tc.directoryOnly, slices.ContainsFunc(linkedworktree.InspectWarnings(mainDir, wt), func(w warnings.Warning) bool {
				return w.Code == warnings.CodeLinkedWorktreeGitignoreOutdated
			}))
			require.DirExists(t, cache)
			require.Empty(t, testutil.RunGit(t, wt, "status", "--porcelain"))
			if !tc.copilotEnabled {
				configPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
				cfg := strings.ReplaceAll(readTestFile(t, configPath), "[agents.copilot_cli]\nenabled = true", "[agents.copilot_cli]\nenabled = false")
				require.NoError(t, os.WriteFile(configPath, []byte(cfg), 0o600))
			}
			const upgradeComment = "# updated template in main"
			mainBlock := block + "\n" + upgradeComment + "\n"
			if tc.invalidBlock {
				mainBlock += "# >>> agent-layer\n"
			}
			require.NoError(t, os.WriteFile(blockPath, []byte(mainBlock), 0o600))

			res, err := EnsureForWorkspaceContext(t.Context(), mainDir, wt)
			if tc.invalidBlock {
				require.ErrorContains(t, err, "must not include managed markers")
				require.NoFileExists(t, filepath.Join(wt, "AGENTS.md"))
				require.DirExists(t, cache)
				return
			}
			require.NoError(t, err)
			require.False(t, slices.ContainsFunc(res.AllWarnings, func(w warnings.Warning) bool {
				return w.Code == warnings.CodeLinkedWorktreeGitignoreOutdated
			}))
			require.FileExists(t, filepath.Join(wt, "AGENTS.md"))
			_, err = os.Readlink(cache)
			require.NoError(t, err)
			if tc.copilotEnabled {
				require.FileExists(t, filepath.Join(wt, ".copilot", "mcp-config.json"))
			}
			if tc.missingMuseTemp {
				testutil.RunGit(t, wt, "check-ignore", "--quiet", "--", ".mcp.json.tmp-987654321")
			}
			if tc.copilotEnabled || tc.directoryOnly || tc.missingMuseTemp {
				require.Contains(t, readTestFile(t, gitignore), upgradeComment)
				require.Equal(t, "M .gitignore", testutil.RunGit(t, wt, "status", "--porcelain"))
			} else {
				require.Empty(t, testutil.RunGit(t, wt, "status", "--porcelain"))
				_, err = RunForWorkspaceContext(context.Background(), mainDir, wt)
				require.NoError(t, err)
				require.Contains(t, readTestFile(t, gitignore), upgradeComment)
			}
		})
	}
}

func TestEnsureLockedProjectForWorkspaceContextStopsProjection(t *testing.T) {
	mainDir, _, wt := setupLinkedWorktreeSyncRepo(t, "gitignored")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	instructions := filepath.Join(wt, "AGENTS.md")
	real := RealSystem{}
	sys := &MockSystem{WriteFileAtomicFunc: func(path string, data []byte, perm os.FileMode) error {
		err := real.WriteFileAtomic(path, data, perm)
		if path == instructions {
			cancel()
		}
		return err
	}}
	_, err := runForWorkspace(ctx, sys, mainDir, wt, true)
	require.ErrorIs(t, err, context.Canceled)
	require.FileExists(t, instructions)
	_, err = os.Lstat(filepath.Join(wt, ".agent-layer", "cache"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestEnsureLockedProjectForWorkspace_InitialOnlyPreflightsAndWarnings(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	ensure := func(sys system, ws string) (*Result, error) {
		return runForWorkspace(t.Context(), sys, mainDir, ws, true)
	}
	synced := func() bool {
		ok, err := isLinkedWorktreeSynced(RealSystem{}, mainDir, extWT)
		require.NoError(t, err)
		return ok
	}

	require.False(t, synced())
	_, err := ensure(failWriteSystem{suffix: "/.mcp.json"}, extWT)
	require.Error(t, err)
	require.False(t, synced())
	_, err = ensure(RealSystem{}, extWT)
	require.NoError(t, err)
	require.True(t, synced())

	// Main storage removed mid-check leaves a dangling link, which is not a completed sync.
	mainCache := filepath.Join(mainDir, ".agent-layer", "cache")
	duringLinkCheck := func(change func()) system {
		return &MockSystem{LstatFunc: func(name string) (os.FileInfo, error) {
			if name == filepath.Join(extWT, ".agent-layer", "cache") {
				change()
			}
			return os.Lstat(name)
		}}
	}
	ok, err := isLinkedWorktreeSynced(duringLinkCheck(func() { require.NoError(t, os.RemoveAll(mainCache)) }), mainDir, extWT)
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, os.Mkdir(mainCache, 0o750))

	// Main storage replaced mid-preflight by a symlink to the same directory
	// must stop sync before it rewrites workspace files.
	instructions, moved := filepath.Join(extWT, "AGENTS.md"), filepath.Join(t.TempDir(), "cache")
	original := readTestFile(t, instructions)
	require.NoError(t, os.WriteFile(instructions, []byte("stale"), 0o600))
	before := testutil.SnapshotEvidence(t, extWT)
	_, err = runForWorkspace(t.Context(), duringLinkCheck(sync.OnceFunc(func() {
		require.NoError(t, os.Rename(mainCache, moved))
		require.NoError(t, os.Symlink(moved, mainCache))
	})), mainDir, extWT, false)
	require.Error(t, err)
	require.Equal(t, before, testutil.SnapshotEvidence(t, extWT))
	require.NoError(t, os.Remove(mainCache))
	require.NoError(t, os.Rename(moved, mainCache))
	require.NoError(t, os.WriteFile(instructions, []byte(original), 0o600))

	hasWarn := func(res *Result, code string) bool {
		for _, w := range res.AllWarnings {
			if w.Code == code {
				require.Equal(t, warnings.SeverityWarning, w.Severity, code)
				return true
			}
		}
		return false
	}

	// Unchanged main inputs emit no staleness warning and write no state inside the worktree.
	res, err := ensure(RealSystem{}, extWT)
	require.NoError(t, err)
	require.False(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))
	_, statErr := os.Lstat(filepath.Join(extWT, ".agent-layer", "state"))
	require.True(t, os.IsNotExist(statErr))

	blockPath := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
	require.NoError(t, os.WriteFile(blockPath, []byte(readTestFile(t, blockPath)+"\n/upgraded-mid-flight/\n"), 0o600))
	agentsPath := filepath.Join(extWT, "AGENTS.md")
	agentsBefore := readTestFile(t, agentsPath)
	require.NoError(t, os.WriteFile(filepath.Join(mainDir, ".agent-layer", "instructions", "00_rules.md"), []byte("# Updated rules\n"), 0o600))
	res, err = EnsureForWorkspaceContext(t.Context(), mainDir, extWT)
	require.NoError(t, err)
	require.Equal(t, agentsBefore, readTestFile(t, agentsPath))
	require.NotContains(t, readTestFile(t, filepath.Join(extWT, ".gitignore")), "/upgraded-mid-flight/")
	require.Empty(t, testutil.RunGit(t, extWT, "status", "--porcelain"))
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeAntigravityHTTPMCP))
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))

	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "1")
	t.Setenv("AL_DEV_SOURCE_ROOT", mainDir)
	t.Setenv("AL_DEV_EXECUTABLE", filepath.Join(t.TempDir(), "missing-al"))
	_, err = ensure(RealSystem{}, extWT)
	require.Error(t, err)
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "")

	_, err = ensure(RealSystem{}, mainDir)
	require.NoError(t, err)
	require.Contains(t, readTestFile(t, filepath.Join(mainDir, ".gitignore")), "/upgraded-mid-flight/")
	_, err = RunForWorkspaceContext(context.Background(), mainDir, extWT)
	require.NoError(t, err)
	require.Contains(t, readTestFile(t, filepath.Join(extWT, ".gitignore")), "/upgraded-mid-flight/")
	require.Contains(t, readTestFile(t, agentsPath), "# Updated rules")
	res, err = ensure(RealSystem{}, extWT)
	require.NoError(t, err)
	require.False(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))

	// Legacy statusline.sh and outdated gitignore warnings work on skip; stamp-write failure is non-fatal.
	require.NoError(t, os.WriteFile(filepath.Join(mainDir, ".agent-layer", "statusline.sh"), []byte("#!/bin/sh\n"), 0o600))
	res, err = ensure(RealSystem{}, extWT)
	require.NoError(t, err)
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))
	res, err = runForWorkspace(t.Context(), failWriteSystem{suffix: ".sha256"}, mainDir, extWT, false)
	require.NoError(t, err)
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))
	require.NoError(t, os.WriteFile(blockPath, []byte("/.agent-layer/working/\n/.agent-layer/cache/\n"), 0o600))
	res, err = ensure(RealSystem{}, extWT)
	require.NoError(t, err)
	require.False(t, hasWarn(res, warnings.CodeLinkedWorktreeGitignoreOutdated))
	require.NoError(t, os.WriteFile(filepath.Join(extWT, ".gitignore"), []byte("/.agent-layer/working\n/.agent-layer/cache/\n"), 0o600))
	res, err = ensure(RealSystem{}, extWT)
	require.NoError(t, err)
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeGitignoreOutdated))
}

func TestLinkedWorktreeInheritsAndRefreshesUserConfigWithoutRewritingUnrelatedFiles(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[[instructions.local]]\nselectors = [\"user-rule.md\"]\norder = 0\n"), 0o600))
	userRule := filepath.Join(userDir, "instructions", "user-rule.md")
	userSkill := filepath.Join(userDir, "skills", "user-wt-skill", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(userSkill), 0o700))
	require.NoError(t, os.WriteFile(userRule, []byte("USER_WT_V1\n"), 0o600))
	require.NoError(t, os.WriteFile(userSkill, []byte("---\nname: user-wt-skill\ndescription: d.\n---\nSKILL_V1\n"), 0o600))

	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")
	hasStale := func(res *Result) bool {
		return slices.ContainsFunc(res.AllWarnings, func(w warnings.Warning) bool { return w.Code == warnings.CodeLinkedWorktreeSyncStale })
	}

	res, err := EnsureForWorkspaceContext(t.Context(), mainDir, extWT)
	require.NoError(t, err)
	require.False(t, hasStale(res))
	require.Contains(t, readTestFile(t, filepath.Join(extWT, "AGENTS.md")), "USER_WT_V1")
	require.Contains(t, readTestFile(t, filepath.Join(extWT, ".agents", "skills", "user-wt-skill", "SKILL.md")), "SKILL_V1")

	sentinel := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	unrelated := []string{filepath.Join(extWT, ".gitignore"), filepath.Join(extWT, ".mcp.json"), filepath.Join(extWT, ".claude", "settings.json"), filepath.Join(extWT, ".codex", "config.toml")}
	for _, p := range unrelated {
		require.NoError(t, os.Chtimes(p, sentinel, sentinel))
	}

	require.NoError(t, os.WriteFile(userRule, []byte("USER_WT_V2\n"), 0o600))
	require.NoError(t, os.WriteFile(userSkill, []byte("---\nname: user-wt-skill\ndescription: d.\n---\nSKILL_V2\n"), 0o600))
	res, err = EnsureForWorkspaceContext(t.Context(), mainDir, extWT)
	require.NoError(t, err)
	require.False(t, hasStale(res))
	require.Contains(t, readTestFile(t, filepath.Join(extWT, "AGENTS.md")), "USER_WT_V2")
	require.Contains(t, readTestFile(t, filepath.Join(extWT, ".agents", "skills", "user-wt-skill", "SKILL.md")), "SKILL_V2")
	require.Empty(t, testutil.RunGit(t, extWT, "status", "--porcelain"))
	for _, p := range unrelated {
		info, statErr := os.Stat(p)
		require.NoError(t, statErr)
		require.Equal(t, sentinel.Unix(), info.ModTime().Unix(), "unrelated file %s must not be rewritten", p)
	}

	// Cleared, malformed legacy, or unreadable sync stamps must reconcile stale personal outputs when disabled.
	stampPath := linkedWorktreeSyncStampPath(RealSystem{}, mainDir, extWT)
	for _, corrupt := range []string{"missing", "garbage", "dir"} {
		t.Setenv(config.EnvNoUserConfig, "")
		_, err = EnsureForWorkspaceContext(t.Context(), mainDir, extWT)
		require.NoError(t, err)
		require.NoError(t, os.RemoveAll(stampPath))
		switch corrupt {
		case "garbage":
			require.NoError(t, os.WriteFile(stampPath, []byte("garbage\n"), 0o600))
		case "dir":
			require.NoError(t, os.MkdirAll(stampPath, 0o700))
		}
		t.Setenv(config.EnvNoUserConfig, "1")
		res, err = EnsureForWorkspaceContext(t.Context(), mainDir, extWT)
		require.NoError(t, err)
		require.True(t, hasStale(res))
		require.NotContains(t, readTestFile(t, filepath.Join(extWT, "AGENTS.md")), "USER_WT_V2")
		require.NoFileExists(t, filepath.Join(extWT, ".agents", "skills", "user-wt-skill", "SKILL.md"))
	}

	// Disabling a client tier while opting out of User Config cleans stale personal skill copies from that disabled root.
	require.NoError(t, os.RemoveAll(stampPath))
	t.Setenv(config.EnvNoUserConfig, "")
	_, err = EnsureForWorkspaceContext(t.Context(), mainDir, extWT)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(extWT, ".claude", "skills", "user-wt-skill", "SKILL.md"))
	cfgPath := config.DefaultPaths(mainDir).ConfigPath
	cfgBytes := strings.Replace(readTestFile(t, cfgPath), "[agents.claude]\nenabled = true", "[agents.claude]\nenabled = false", 1)
	cfgBytes = strings.Replace(cfgBytes, "[agents.claude_vscode]\nenabled = true", "[agents.claude_vscode]\nenabled = false", 1)
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgBytes), 0o600))
	t.Setenv(config.EnvNoUserConfig, "1")
	_, err = EnsureForWorkspaceContext(t.Context(), mainDir, extWT)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(extWT, ".claude", "skills", "user-wt-skill", "SKILL.md"))

	// Partial failure after writing personal instructions to AGENTS.md during either
	// refresh or full sync must invalidate the prior no-User-Config stamp so a later
	// AL_NO_USER_CONFIG=1 launch cleans up the personal instructions.
	agentsPath := filepath.Join(extWT, "AGENTS.md")
	for _, ifUnsynced := range []bool{true, false} {
		t.Setenv(config.EnvNoUserConfig, "1")
		_, err = RunForWorkspaceContext(t.Context(), mainDir, extWT)
		require.NoError(t, err)
		require.NotContains(t, readTestFile(t, agentsPath), "USER_WT_V2")

		t.Setenv(config.EnvNoUserConfig, "")
		ctx, cancel := context.WithCancel(t.Context())
		realSys := RealSystem{}
		failAfterAgents := &MockSystem{WriteFileAtomicFunc: func(path string, data []byte, perm os.FileMode) error {
			writeErr := realSys.WriteFileAtomic(path, data, perm)
			if path == agentsPath {
				cancel()
			}
			return writeErr
		}}
		_, err = runForWorkspace(ctx, failAfterAgents, mainDir, extWT, ifUnsynced)
		cancel()
		require.ErrorIs(t, err, context.Canceled)
		require.Contains(t, readTestFile(t, agentsPath), "USER_WT_V2")
		require.NoFileExists(t, stampPath)

		t.Setenv(config.EnvNoUserConfig, "1")
		_, err = EnsureForWorkspaceContext(t.Context(), mainDir, extWT)
		require.NoError(t, err)
		require.NotContains(t, readTestFile(t, agentsPath), "USER_WT_V2")
	}
}

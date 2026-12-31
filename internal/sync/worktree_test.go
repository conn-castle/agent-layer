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

func setupLinkedWorktreeSyncRepo(t *testing.T, layout string) (mainDir, nestedWT, extWT string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")

	base := t.TempDir()
	mainDir = testutil.InitGitRepo(t, filepath.Join(base, "main"))
	require.NoError(t, install.Run(mainDir, install.Options{System: install.RealSystem{}}))
	for rel, body := range map[string]string{
		".agent-layer/config.toml":              testWorktreeConfigTOML,
		".agent-layer/.env":                     "AL_SECRET_TOKEN=secret-42\n",
		".agent-layer/instructions/00_rules.md": "# Rules\nFollow rules.\n",
	} {
		writeTestFile(t, filepath.Join(mainDir, filepath.FromSlash(rel)), body)
	}

	switch layout {
	case "tracked":
		blockPath := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
		updated := strings.Replace(readTestFile(t, blockPath), "\n/.agent-layer/\n", "\n# /.agent-layer/\n", 1)
		writeTestFile(t, blockPath, updated)
		require.NoError(t, install.EnsureGitignore(install.RealSystem{}, filepath.Join(mainDir, ".gitignore"), updated))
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

	_, err := RunContext(t.Context(), mainDir)
	require.NoError(t, err)
	nestedWT = testutil.AddWorktree(t, mainDir, filepath.Join(mainDir, ".agent-layer", "worktrees", "wt-nested"), "feat-nested")
	extWT = testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt-ext"), "feat-ext")
	return mainDir, nestedWT, extWT
}

func syncWorktree(t *testing.T, mainDir, workspace string) *Result {
	t.Helper()
	result, err := RunForWorkspaceContext(t.Context(), mainDir, workspace)
	require.NoError(t, err)
	return result
}

func ensureWorktree(t *testing.T, mainDir, workspace string) *Result {
	t.Helper()
	result, err := EnsureForWorkspaceContext(t.Context(), mainDir, workspace)
	require.NoError(t, err)
	return result
}

func removeWorktrees(t *testing.T, mainDir string, worktrees ...string) {
	t.Helper()
	for _, worktree := range worktrees {
		testutil.RunGit(t, mainDir, "worktree", "remove", "--force", worktree)
	}
}

func TestSyncLinkedWorktreeLayoutsAndSharedStorage(t *testing.T) {
	for _, layout := range []string{"tracked", "gitignored", "partly-tracked"} {
		t.Run(layout, func(t *testing.T) {
			mainDir, nestedWT, extWT := setupLinkedWorktreeSyncRepo(t, layout)
			mainAgentsBefore := readTestFile(t, filepath.Join(mainDir, "AGENTS.md"))

			for _, wt := range []string{nestedWT, extWT} {
				syncWorktree(t, mainDir, wt)
				require.Contains(t, readTestFile(t, filepath.Join(wt, "AGENTS.md")), "Main checkout: "+mainDir)
				require.Contains(t, readTestFile(t, filepath.Join(wt, ".mcp.json")), wt, "AL_REPO_ROOT must resolve to the worktree")
				for _, forbidden := range []string{"open-vscode.command", "open-vscode.sh", ".claude-config", ".grok-config", ".agy", ".agent-layer/.env"} {
					requireNoEntry(t, filepath.Join(wt, filepath.FromSlash(forbidden)))
				}
				require.Empty(t, testutil.RunGit(t, wt, "status", "--porcelain"))
			}

			require.Equal(t, mainAgentsBefore, readTestFile(t, filepath.Join(mainDir, "AGENTS.md")))
			shared := map[string]string{".agent-layer/working/note.md": "keep", ".agent-layer/cache/item.bin": "cached"}
			for rel, want := range shared {
				require.NoError(t, os.WriteFile(filepath.Join(extWT, rel), []byte(want), 0o600))
			}
			removeWorktrees(t, mainDir, extWT)
			for rel, want := range shared {
				require.Equal(t, want, readTestFile(t, filepath.Join(mainDir, rel)))
			}
		})
	}
}

func TestSyncLinkedWorktreeSharedStorageConflictAndWarnings(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	require.Empty(t, linkedworktree.InspectWarnings(mainDir, mainDir+"/."))
	require.Empty(t, linkedworktree.InspectWarnings(mainDir, extWT))
	localFile := filepath.Join(extWT, ".agent-layer", "working", "local.txt")
	writeTestFile(t, localFile, "preserve-me")
	_, err := RunForWorkspaceContext(t.Context(), mainDir, extWT)
	require.Error(t, err, "non-empty local working/ must conflict")
	require.Equal(t, "preserve-me", readTestFile(t, localFile))
	inspected := linkedworktree.InspectWarnings(mainDir, extWT)
	for _, w := range inspected {
		require.Equal(t, warnings.SeverityWarning, w.Severity)
	}
	require.True(t, hasWarning(inspected, warnings.CodeLinkedWorktreeSharedStorageConflict))
	require.False(t, hasWarning(inspected, warnings.CodeLinkedWorktreeGitignoreOutdated), "Git ignores the paths")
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
	syncWorktree(t, main, wt)
	require.NoError(t, os.Remove(managed))
	check("", managed, managed)
	writeTestFile(t, managed, mainConfig)
	check("", "") // Trust inherited from the main checkout.

	const entry = "[projects.%q]\ntrust_level = %q\n"
	mainTrust := fmt.Sprintf(entry, main, "trusted")
	for _, content := range []string{mainTrust, fmt.Sprintf(entry, wt, "trusted")} {
		writeTestFile(t, external, content)
		check(foreign, "")
	}
	for content, untrusted := range map[string]bool{
		"":                                    false,
		"[":                                   false,
		fmt.Sprintf(entry, main, "untrusted"): false,
		mainTrust + fmt.Sprintf(entry, wt, "untrusted"): true,
	} {
		writeTestFile(t, external, content)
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
		require.NoError(t, err)
	}

	mainCodexCfg := readTestFile(t, filepath.Join(mainDir, ".codex", "config.toml"))
	for _, expected := range []string{mainDir, nestedWT, extWT} {
		require.Contains(t, mainCodexCfg, expected)
	}

	agyPath := filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json")
	checkAgyWrapped := func(wantWrapped bool) {
		t.Helper()
		var doc struct {
			MCPServers map[string]struct {
				Args []string `json:"args"`
			} `json:"mcpServers"`
		}
		require.NoError(t, json.Unmarshal([]byte(readTestFile(t, agyPath)), &doc))
		require.Equal(t, wantWrapped, strings.Contains(strings.Join(doc.MCPServers["repo-fs"].Args, " "), "__mcp-exec"))
	}
	checkAgyWrapped(true)

	extCodexHome := t.TempDir()
	t.Setenv("CODEX_HOME", extCodexHome)
	res := syncWorktree(t, mainDir, extWT)
	require.True(t, hasWarning(res.AllWarnings, warnings.CodeLinkedWorktreeCodexTrustRequired))
	require.True(t, hasWarning(res.AllWarnings, warnings.CodeLinkedWorktreeAntigravityHTTPMCP))
	writeTestFile(t, filepath.Join(extCodexHome, "config.toml"), "[projects.\""+extWT+"\"]\ntrust_level = \"trusted\"\n")
	require.False(t, hasWarning(syncWorktree(t, mainDir, extWT).AllWarnings, warnings.CodeLinkedWorktreeCodexTrustRequired))

	// A caller environment selects the home to check instead of the process one.
	policy := PolicyForEnv([]string{"CODEX_HOME=" + t.TempDir()})
	require.NoError(t, policy.WithLockedProjectForWorkspace(t.Context(), mainDir, extWT, func(project *config.ProjectConfig) error {
		var err error
		res, err = policy.EnsureLockedProjectForWorkspace(t.Context(), mainDir, extWT, project)
		return err
	}))
	require.True(t, hasWarning(res.AllWarnings, warnings.CodeLinkedWorktreeCodexTrustRequired))

	removeWorktrees(t, mainDir, nestedWT, extWT)
	syncWorktree(t, mainDir, mainDir)
	checkAgyWrapped(false)
}

func TestSyncPrunesOnlyManagedCodexWorktreeTrust(t *testing.T) {
	mainDir, liveWT, removedWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	manualWT := testutil.AddWorktree(t, mainDir, filepath.Join(filepath.Dir(mainDir), "manual-wt"), "feat-manual")
	configPath := filepath.Join(mainDir, ".codex", "config.toml")
	manualGrant := fmt.Sprintf("\n[projects.%q]\ntrust_level = \"trusted\" # trusted by hand\n", manualWT)
	writeTestFile(t, configPath, readTestFile(t, configPath)+manualGrant)
	for _, wt := range []string{liveWT, removedWT, manualWT} {
		syncWorktree(t, mainDir, wt)
	}
	projects := readCodexTestProjects(t, configPath)
	for _, wt := range []string{liveWT, removedWT, manualWT} {
		require.Equal(t, "trusted", projects[wt]["trust_level"], wt)
	}

	removeWorktrees(t, mainDir, removedWT, manualWT)
	// A directory at the former worktree path must not inherit the trust grant.
	require.NoError(t, os.Mkdir(removedWT, 0o750))
	syncWorktree(t, mainDir, liveWT)
	projects = readCodexTestProjects(t, configPath)
	require.NotContains(t, projects, removedWT)
	require.Equal(t, "trusted", projects[liveWT]["trust_level"])
	require.Equal(t, "trusted", projects[manualWT]["trust_level"])
	require.Contains(t, readTestFile(t, configPath), manualGrant)

	removeWorktrees(t, mainDir, liveWT)
	syncWorktree(t, mainDir, mainDir)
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
		syncWorktree(t, mainDir, wt)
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
	writeTestFile(t, codexPath, content)

	projectPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	project := readTestFile(t, projectPath) + fmt.Sprintf(`
[agents.codex.agent_specific.projects.%q]
trust_level = "trusted"

[agents.codex.agent_specific.projects.%q]
custom_setting = true

[agents.codex.agent_specific.projects.%q]
trust_level = "untrusted"
`, explicitTrust, otherSettings, explicitUntrusted)
	writeTestFile(t, projectPath, project)
	removeWorktrees(t, mainDir, worktrees...)

	syncWorktree(t, mainDir, mainDir)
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
		syncWorktree(t, mainDir, wt)
	}
	configPath := filepath.Join(mainDir, ".codex", "config.toml")
	content := readTestFile(t, configPath)
	editedGrant := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"", edited)
	require.Contains(t, content, editedGrant)
	content = strings.Replace(content, editedGrant, strings.Replace(editedGrant, `"trusted"`, `"untrusted"`, 1), 1)
	content = strings.ReplaceAll(content, "# Agent Layer managed linked worktree trust", "#\tAgent Layer managed linked worktree trust")
	writeTestFile(t, configPath, content)

	for _, wt := range []string{offline, reoccupied} {
		testutil.RunGit(t, mainDir, "worktree", "lock", "--reason", "removable storage", wt)
	}
	for _, wt := range []string{offline, reoccupied, prunable, edited} {
		require.NoError(t, os.Rename(wt, wt+"-away"))
	}
	require.NoError(t, os.Mkdir(reoccupied, 0o750))
	// Another checkout's gitfile can resolve to the same repository, but
	// its registration still points back to that other checkout.
	writeTestFile(t, filepath.Join(reoccupied, ".git"), readTestFile(t, filepath.Join(live, ".git")))
	require.Contains(t, testutil.RunGit(t, mainDir, "worktree", "list", "--porcelain"), "prunable gitdir")

	syncWorktree(t, mainDir, mainDir)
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
	syncWorktree(t, mainDir, mainDir)
	require.NotContains(t, readCodexTestProjects(t, configPath), offline)
}

func TestSyncCodexWorktreeTrustWithGitDiscoveryUnavailable(t *testing.T) {
	mainDir, _, worktree := setupLinkedWorktreeSyncRepo(t, "gitignored")
	syncWorktree(t, mainDir, worktree)
	configPath := filepath.Join(mainDir, ".codex", "config.toml")
	require.Equal(t, "trusted", readCodexTestProjects(t, configPath)[worktree]["trust_level"])
	assertPruningWarning := func(t *testing.T, result *Result) warnings.Warning {
		t.Helper()
		i := slices.IndexFunc(result.Warnings, func(w warnings.Warning) bool { return w.Code == warnings.CodeCodexWorktreeTrustPruneFailed })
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
			writeTestFile(t, configPath, content)
			result := syncWorktree(t, mainDir, mainDir)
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
		writeTestFile(t, projectConfig, withoutMuse)
		t.Cleanup(func() {
			writeTestFile(t, projectConfig, original)
		})

		marker := filepath.Join(mainDir, ".git")
		saved := filepath.Join(filepath.Dir(mainDir), "saved-git")
		require.NoError(t, os.Rename(marker, saved))
		t.Cleanup(func() {
			require.NoError(t, os.Remove(marker))
			require.NoError(t, os.Rename(saved, marker))
		})
		require.NoError(t, os.Symlink(saved+"-unavailable", marker))
		result := syncWorktree(t, mainDir, mainDir)
		assertPruningWarning(t, result)
	})

	t.Run("no repository metadata", func(t *testing.T) {
		require.NoError(t, os.Rename(filepath.Join(mainDir, ".git"), filepath.Join(filepath.Dir(mainDir), "old-git")))
		result := syncWorktree(t, mainDir, mainDir)
		require.NotContains(t, readCodexTestProjects(t, configPath), worktree)
		require.False(t, hasWarning(result.AllWarnings, warnings.CodeCodexWorktreeTrustPruneFailed))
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
	syncWorktree(t, mainDir, worktree)
	configPath := filepath.Join(mainDir, ".codex", "config.toml")
	content := readTestFile(t, configPath)
	require.Contains(t, content, fmt.Sprintf("[projects.%q]", worktree))
	content = strings.Replace(content, fmt.Sprintf("[projects.%q]", worktree), fmt.Sprintf("[projects.%q]", alias), 1)
	writeTestFile(t, configPath, content)

	syncWorktree(t, mainDir, mainDir)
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
	writeTestFile(t, configPath, content)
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
	writeTestFile(t, configPath, userEdit)
	removeWorktrees(t, mainDir, worktree)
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
	syncWorktree(t, main, wt)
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
		writeTestFile(t, instructions, "unchanged")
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

	writeTestFile(t, allowPath, "git status\n"+revoked+" run\n")
	syncWorktree(t, mainDir, mainDir)
	require.Contains(t, readTestFile(t, mainRules), revoked, "fixture")
	require.FileExists(t, agyMCP, "fixture")

	writeTestFile(t, allowPath, "git status\n")
	configPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	disabled := strings.Replace(testWorktreeConfigTOML, "[agents.antigravity]\nenabled = true", "[agents.antigravity]\nenabled = false", 1)
	writeTestFile(t, configPath, disabled)
	syncWorktree(t, mainDir, extWT)

	wtRules := filepath.Join(extWT, ".codex", "rules", "default.rules")
	for _, rules := range []string{mainRules, wtRules} {
		content := readTestFile(t, rules)
		require.NotContains(t, content, revoked)
		require.Contains(t, content, `"status"`)
	}
	requireNoEntry(t, agyMCP)
	if hooks, err := os.ReadFile(filepath.Join(mainDir, ".agy", "config", "hooks.json")); err == nil { // #nosec G304 -- test-owned fixture path.
		require.NotContains(t, string(hooks), "herdr")
	}

	// Disabling Codex CLI (even with local_config_dir turned off) while VS Code
	// remains enabled must clear generated rules in both the worktree and main
	// so revoked approvals cannot persist, while preserving user-authored rules.
	codexDisabled := strings.Replace(disabled, "[agents.codex]\nenabled = true\nlocal_config_dir = true", "[agents.codex]\nenabled = false\nlocal_config_dir = false", 1)
	writeTestFile(t, configPath, codexDisabled)
	syncWorktree(t, mainDir, extWT)
	for _, rules := range []string{mainRules, wtRules} {
		requireNoEntry(t, rules)
	}
	writeTestFile(t, mainRules, "# user-managed rule\n")
	syncWorktree(t, mainDir, extWT)
	require.Equal(t, "# user-managed rule\n", readTestFile(t, mainRules))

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
		rules := filepath.Join(tc.target, "rules", "default.rules")
		writeTestFile(t, rules, projection.CodexRulesGeneratedPrefix+"prefix_rule(pattern=[\"echo\"], decision=\"allow\")\n")
		_ = os.Remove(filepath.Join(symRoot, ".codex"))
		require.NoError(t, os.Symlink(tc.target, filepath.Join(symRoot, ".codex")))
		require.NoError(t, cleanCodexRules(RealSystem{}, symRoot), "cleanCodexRules (%s)", tc.name)
		_, err := os.Lstat(rules)
		require.Equal(t, tc.wantRemoved, os.IsNotExist(err), "%s: %v", tc.name, err)
	}

	// Disabling both Codex CLI and VS Code (with local_config_dir = true) from a
	// linked worktree must clean managed HerdR/chime hooks from both roots.
	writeTestFile(t, configPath, testWorktreeConfigTOML)
	syncWorktree(t, mainDir, extWT)
	codexConfigs := []string{filepath.Join(mainDir, ".codex", "config.toml"), filepath.Join(extWT, ".codex", "config.toml")}
	for _, cfg := range codexConfigs {
		require.Contains(t, readTestFile(t, cfg), codexHerdRBeginMarker, "fixture: %s", cfg)
	}
	bothDisabled := strings.Replace(
		strings.Replace(disabled, "[agents.codex]\nenabled = true", "[agents.codex]\nenabled = false", 1),
		"[agents.vscode]\nenabled = true", "[agents.vscode]\nenabled = false", 1,
	)
	writeTestFile(t, configPath, bothDisabled)
	syncWorktree(t, mainDir, extWT)
	for _, cfg := range codexConfigs {
		require.NotContains(t, readTestFile(t, cfg), codexHerdRBeginMarker, cfg)
	}
}

// The worktree's disposable Codex layer runs a development build rooted in
// either checkout; main's shared home only ever runs one rooted in main.
func TestSyncLinkedWorktreeCodexDevelopmentExecutableRoots(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	source := filepath.Join(testutil.PhysicalPath(t, t.TempDir()), "al-dev-fixture")
	require.NoError(t, os.WriteFile(source, []byte("fixture"), 0o700)) // #nosec G306 -- executable development fixture.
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
		require.NoError(t, toml.Unmarshal([]byte(readTestFile(t, filepath.Join(root, ".codex", "config.toml"))), &doc))
		server, ok := doc.MCPServers[projection.BuiltInDispatchServerID]
		require.True(t, ok, "%s Codex config has no built-in dispatch server", root)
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
			syncWorktree(t, mainDir, extWT)
			require.True(t, dispatchUses(extWT), "worktree Codex layer")
			require.Equal(t, tc.wantMain, dispatchUses(mainDir), "main shared Codex home")
		})
	}
}

// al doctor must report every working/cache entry al sync refuses to overwrite.
func TestInspectLinkedWorktreeWarningsMatchesSyncRefusals(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	mainCache, wsAgentLayer := filepath.Join(mainDir, ".agent-layer", "cache"), filepath.Join(extWT, ".agent-layer")
	cache := filepath.Join(wsAgentLayer, "cache")
	conflict := func() bool {
		return hasWarning(linkedworktree.InspectWarnings(mainDir, extWT), warnings.CodeLinkedWorktreeSharedStorageConflict)
	}
	link := func(target, path string) func() error {
		return func() error { return os.Symlink(target, path) }
	}
	file := func(path string) func() error {
		return func() error { return os.WriteFile(path, []byte("local"), 0o600) }
	}
	requireRefusal := func(t *testing.T) {
		t.Helper()
		_, err := RunForWorkspaceContext(t.Context(), mainDir, extWT)
		require.Error(t, err, "sync must refuse the conflicting entry")
		require.True(t, conflict(), "al doctor inspection missed a conflict al sync refuses")
	}

	// Before the first sync creates main's directories, and after it links
	// them, the managed link is not a conflict.
	require.NoError(t, os.RemoveAll(mainCache))
	require.NoError(t, os.MkdirAll(wsAgentLayer, 0o750))
	relToMain, err := filepath.Rel(wsAgentLayer, mainCache)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, target string
		wantConflict bool
	}{
		{"valid relative link to missing main", relToMain, false},
		// A link through a missing intermediate directory cannot resolve to main.
		{"missing intermediate before dotdot", strings.Join([]string{filepath.Dir(relToMain), "missing", "..", "cache"}, string(os.PathSeparator)), true},
		{"absolute link to missing main", mainCache, false}, // Stays in place for the first sync.
	} {
		require.NoError(t, os.RemoveAll(cache))
		require.NoError(t, os.Symlink(tc.target, cache))
		require.Equal(t, tc.wantConflict, conflict(), tc.name)
	}
	syncWorktree(t, mainDir, extWT)
	require.False(t, conflict(), "managed shared-storage links reported as a conflict")

	elsewhere := t.TempDir()
	missing := filepath.Join(elsewhere, "missing")
	for name, occupy := range map[string]func() error{
		"unmanaged file":      file(cache),
		"dangling symlink":    link(missing, cache),
		"misdirected symlink": link(elsewhere, cache),
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, os.Remove(cache))
			require.NoError(t, occupy())
			requireRefusal(t)
		})
	}

	// Symlinks and non-directories at main's shared-storage path must also be
	// refused by both sync and doctor regardless of what occupies the worktree.
	for mainName, occupyMain := range map[string]func() error{
		"main symlink to dir":   link(elsewhere, mainCache),
		"main dangling symlink": link(missing, mainCache),
		"main regular file":     file(mainCache),
	} {
		for wtName, occupyWT := range map[string]func() error{
			"worktree linked":    link(mainCache, cache),
			"worktree missing":   func() error { return nil },
			"worktree empty dir": func() error { return os.Mkdir(cache, 0o750) },
		} {
			t.Run(mainName+"/"+wtName, func(t *testing.T) {
				require.NoError(t, os.RemoveAll(mainCache))
				require.NoError(t, os.RemoveAll(cache))
				require.NoError(t, occupyMain())
				require.NoError(t, occupyWT())
				requireRefusal(t)
			})
		}
	}

	// A symlink or file at <workspaceRoot>/.agent-layer must also fail both sync and doctor.
	require.NoError(t, os.RemoveAll(mainCache))
	for name, occupy := range map[string]func() error{
		"worktree .agent-layer symlink": link(elsewhere, wsAgentLayer),
		"worktree .agent-layer file":    file(wsAgentLayer),
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, os.RemoveAll(wsAgentLayer))
			require.NoError(t, occupy())
			requireRefusal(t)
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
				writeTestFile(t, inner, "/cache/\n")
				testutil.RunGit(t, wt, "add", ".agent-layer/.gitignore")
			}
			gitignore := filepath.Join(wt, ".gitignore")
			require.NoError(t, install.EnsureGitignore(RealSystem{}, gitignore, worktreeBlock))
			testutil.RunGit(t, wt, "add", ".gitignore")
			testutil.RunGit(t, wt, "commit", "-qm", "use worktree ignore rules")
			require.Equal(t, tc.directoryOnly, hasWarning(linkedworktree.InspectWarnings(mainDir, wt), warnings.CodeLinkedWorktreeGitignoreOutdated))
			require.DirExists(t, cache)
			require.Empty(t, testutil.RunGit(t, wt, "status", "--porcelain"))
			if !tc.copilotEnabled {
				configPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
				cfg := strings.ReplaceAll(readTestFile(t, configPath), "[agents.copilot_cli]\nenabled = true", "[agents.copilot_cli]\nenabled = false")
				writeTestFile(t, configPath, cfg)
			}
			const upgradeComment = "# updated template in main"
			mainBlock := block + "\n" + upgradeComment + "\n"
			if tc.invalidBlock {
				mainBlock += "# >>> agent-layer\n"
			}
			writeTestFile(t, blockPath, mainBlock)

			res, err := EnsureForWorkspaceContext(t.Context(), mainDir, wt)
			if tc.invalidBlock {
				require.ErrorContains(t, err, "must not include managed markers")
				require.NoFileExists(t, filepath.Join(wt, "AGENTS.md"))
				require.DirExists(t, cache)
				return
			}
			require.NoError(t, err)
			require.False(t, hasWarning(res.AllWarnings, warnings.CodeLinkedWorktreeGitignoreOutdated))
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
				syncWorktree(t, mainDir, wt)
				require.Contains(t, readTestFile(t, gitignore), upgradeComment)
			}
		})
	}
}

// cancelAfterWrite returns a system that cancels ctx once it has written path.
func cancelAfterWrite(t *testing.T, path string) (context.Context, system) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return ctx, &MockSystem{WriteFileAtomicFunc: func(name string, data []byte, perm os.FileMode) error {
		err := RealSystem{}.WriteFileAtomic(name, data, perm)
		if name == path {
			cancel()
		}
		return err
	}}
}

func TestEnsureLockedProjectForWorkspaceContextStopsProjection(t *testing.T) {
	mainDir, _, wt := setupLinkedWorktreeSyncRepo(t, "gitignored")
	instructions := filepath.Join(wt, "AGENTS.md")
	ctx, sys := cancelAfterWrite(t, instructions)
	_, err := runForWorkspace(ctx, sys, mainDir, wt, true)
	require.ErrorIs(t, err, context.Canceled)
	require.FileExists(t, instructions)
	requireNoEntry(t, filepath.Join(wt, ".agent-layer", "cache"))
}

func TestEnsureLockedProjectForWorkspace_InitialOnlyPreflightsAndWarnings(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	synced := func() bool {
		ok, err := isLinkedWorktreeSynced(RealSystem{}, mainDir, extWT)
		require.NoError(t, err)
		return ok
	}

	require.False(t, synced())
	_, err := runForWorkspace(t.Context(), failWriteSystem{suffix: "/.mcp.json"}, mainDir, extWT, true)
	require.Error(t, err)
	require.False(t, synced())
	ensureWorktree(t, mainDir, extWT)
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
	writeTestFile(t, instructions, "stale")
	before := testutil.SnapshotEvidence(t, extWT)
	_, err = runForWorkspace(t.Context(), duringLinkCheck(sync.OnceFunc(func() {
		require.NoError(t, os.Rename(mainCache, moved))
		require.NoError(t, os.Symlink(moved, mainCache))
	})), mainDir, extWT, false)
	require.Error(t, err)
	require.Equal(t, before, testutil.SnapshotEvidence(t, extWT))
	require.NoError(t, os.Remove(mainCache))
	require.NoError(t, os.Rename(moved, mainCache))
	writeTestFile(t, instructions, original)

	hasWarn := func(res *Result, code string) bool {
		for _, w := range res.AllWarnings {
			if w.Code == code {
				require.Equal(t, warnings.SeverityWarning, w.Severity, code)
			}
		}
		return hasWarning(res.AllWarnings, code)
	}

	// Unchanged main inputs emit no staleness warning and write no state inside the worktree.
	res := ensureWorktree(t, mainDir, extWT)
	require.False(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))
	requireNoEntry(t, filepath.Join(extWT, ".agent-layer", "state"))

	blockPath := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
	writeTestFile(t, blockPath, readTestFile(t, blockPath)+"\n/upgraded-mid-flight/\n")
	writeTestFile(t, filepath.Join(mainDir, ".agent-layer", "instructions", "00_rules.md"), "# Updated rules\n")
	res = ensureWorktree(t, mainDir, extWT)
	require.Equal(t, original, readTestFile(t, instructions))
	require.NotContains(t, readTestFile(t, filepath.Join(extWT, ".gitignore")), "/upgraded-mid-flight/")
	require.Empty(t, testutil.RunGit(t, extWT, "status", "--porcelain"))
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeAntigravityHTTPMCP))
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))

	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "1")
	t.Setenv("AL_DEV_SOURCE_ROOT", mainDir)
	t.Setenv("AL_DEV_EXECUTABLE", filepath.Join(t.TempDir(), "missing-al"))
	_, err = EnsureForWorkspaceContext(t.Context(), mainDir, extWT)
	require.Error(t, err)
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "")

	ensureWorktree(t, mainDir, mainDir)
	require.Contains(t, readTestFile(t, filepath.Join(mainDir, ".gitignore")), "/upgraded-mid-flight/")
	syncWorktree(t, mainDir, extWT)
	require.Contains(t, readTestFile(t, filepath.Join(extWT, ".gitignore")), "/upgraded-mid-flight/")
	require.Contains(t, readTestFile(t, instructions), "# Updated rules")
	res = ensureWorktree(t, mainDir, extWT)
	require.False(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))

	// Legacy statusline.sh and outdated gitignore warnings work on skip; stamp-write failure is non-fatal.
	writeTestFile(t, filepath.Join(mainDir, ".agent-layer", "statusline.sh"), "#!/bin/sh\n")
	res = ensureWorktree(t, mainDir, extWT)
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))
	res, err = runForWorkspace(t.Context(), failWriteSystem{suffix: ".sha256"}, mainDir, extWT, false)
	require.NoError(t, err)
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeSyncStale))
	writeTestFile(t, blockPath, "/.agent-layer/working/\n/.agent-layer/cache/\n")
	res = ensureWorktree(t, mainDir, extWT)
	require.False(t, hasWarn(res, warnings.CodeLinkedWorktreeGitignoreOutdated))
	writeTestFile(t, filepath.Join(extWT, ".gitignore"), "/.agent-layer/working\n/.agent-layer/cache/\n")
	res = ensureWorktree(t, mainDir, extWT)
	require.True(t, hasWarn(res, warnings.CodeLinkedWorktreeGitignoreOutdated))
}

func TestLinkedWorktreeInheritsAndRefreshesUserConfigWithoutRewritingUnrelatedFiles(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored")
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	writeTestFile(t, filepath.Join(userDir, "config.toml"), "[[instructions.local]]\nselectors = [\"user-rule.md\"]\norder = 0\n")
	agentsPath := filepath.Join(extWT, "AGENTS.md")
	sharedSkill, claudeSkill := filepath.Join(agentSkillsRoot(extWT), "user-wt-skill", "SKILL.md"), filepath.Join(claudeSkillsRoot(extWT), "user-wt-skill", "SKILL.md")
	requireRefreshed := func(version string) {
		t.Helper()
		writeTestFile(t, filepath.Join(userDir, "instructions", "user-rule.md"), "USER_WT_"+version+"\n")
		writeTestFile(t, filepath.Join(userDir, "skills", "user-wt-skill", "SKILL.md"), "---\nname: user-wt-skill\ndescription: d.\n---\nSKILL_"+version+"\n")
		require.False(t, hasWarning(ensureWorktree(t, mainDir, extWT).AllWarnings, warnings.CodeLinkedWorktreeSyncStale))
		require.Contains(t, readTestFile(t, agentsPath), "USER_WT_"+version)
		require.Contains(t, readTestFile(t, sharedSkill), "SKILL_"+version)
	}

	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")
	requireRefreshed("V1")

	sentinel := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	unrelated := []string{filepath.Join(extWT, ".gitignore"), filepath.Join(extWT, ".mcp.json"), filepath.Join(extWT, ".claude", "settings.json"), filepath.Join(extWT, ".codex", "config.toml")}
	for _, p := range unrelated {
		require.NoError(t, os.Chtimes(p, sentinel, sentinel))
	}

	requireRefreshed("V2")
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
		ensureWorktree(t, mainDir, extWT)
		require.NoError(t, os.RemoveAll(stampPath))
		switch corrupt {
		case "garbage":
			writeTestFile(t, stampPath, "garbage\n")
		case "dir":
			require.NoError(t, os.MkdirAll(stampPath, 0o700))
		}
		t.Setenv(config.EnvNoUserConfig, "1")
		require.True(t, hasWarning(ensureWorktree(t, mainDir, extWT).AllWarnings, warnings.CodeLinkedWorktreeSyncStale))
		require.NotContains(t, readTestFile(t, agentsPath), "USER_WT_V2")
		require.NoFileExists(t, sharedSkill)
	}

	// Disabling a client tier while opting out of User Config cleans stale personal skill copies from that disabled root.
	require.NoError(t, os.RemoveAll(stampPath))
	t.Setenv(config.EnvNoUserConfig, "")
	ensureWorktree(t, mainDir, extWT)
	require.FileExists(t, claudeSkill)
	cfgPath := config.DefaultPaths(mainDir).ConfigPath
	cfgBytes := strings.Replace(readTestFile(t, cfgPath), "[agents.claude]\nenabled = true", "[agents.claude]\nenabled = false", 1)
	cfgBytes = strings.Replace(cfgBytes, "[agents.claude_vscode]\nenabled = true", "[agents.claude_vscode]\nenabled = false", 1)
	writeTestFile(t, cfgPath, cfgBytes)
	t.Setenv(config.EnvNoUserConfig, "1")
	ensureWorktree(t, mainDir, extWT)
	require.NoFileExists(t, claudeSkill)

	// Partial failure after writing personal instructions to AGENTS.md during either
	// refresh or full sync must invalidate the prior no-User-Config stamp so a later
	// AL_NO_USER_CONFIG=1 launch cleans up the personal instructions.
	for _, ifUnsynced := range []bool{true, false} {
		t.Setenv(config.EnvNoUserConfig, "1")
		syncWorktree(t, mainDir, extWT)
		require.NotContains(t, readTestFile(t, agentsPath), "USER_WT_V2")

		t.Setenv(config.EnvNoUserConfig, "")
		ctx, sys := cancelAfterWrite(t, agentsPath)
		_, err := runForWorkspace(ctx, sys, mainDir, extWT, ifUnsynced)
		require.ErrorIs(t, err, context.Canceled)
		require.Contains(t, readTestFile(t, agentsPath), "USER_WT_V2")
		require.NoFileExists(t, stampPath)

		t.Setenv(config.EnvNoUserConfig, "1")
		ensureWorktree(t, mainDir, extWT)
		require.NotContains(t, readTestFile(t, agentsPath), "USER_WT_V2")
	}
}

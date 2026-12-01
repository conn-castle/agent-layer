package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func readSyncTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned fixture path.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func writeSyncTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil { // #nosec G703 -- test-owned fixture path.
		t.Fatalf("write %s: %v", path, err)
	}
}

func runGitSync(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- fixed test helper.
	cmd.Env = append(gitenv.WithoutDiscovery(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupLinkedWorktreeSyncRepo(t *testing.T, layout string, configTOML string) (mainDir, nestedWT, extWT string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	t.Setenv("HOME", t.TempDir())

	base := t.TempDir()
	mainDir = filepath.Join(base, "main")
	if err := os.MkdirAll(mainDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGitSync(t, mainDir, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatalf("install.Run: %v", err)
	}
	if configTOML != "" {
		if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "config.toml"), []byte(configTOML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", ".env"), []byte("AL_SECRET_TOKEN=top-secret-42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	instDir := filepath.Join(mainDir, ".agent-layer", "instructions")
	if entries, err := os.ReadDir(instDir); err == nil {
		for _, entry := range entries {
			_ = os.RemoveAll(filepath.Join(instDir, entry.Name()))
		}
	}
	if err := os.WriteFile(filepath.Join(instDir, "00_rules.md"), []byte("# Rules\nAlways follow rules.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "commands.allow"), []byte("git status\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	switch layout {
	case "tracked":
		// Uncomment /.agent-layer/ in gitignore.block so .agent-layer/ is tracked.
		blockPath := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
		blockBytes := readSyncTestFile(t, blockPath)
		updated := strings.Replace(string(blockBytes), "\n/.agent-layer/\n", "\n# /.agent-layer/\n", 1)
		writeSyncTestFile(t, blockPath, updated)
		if err := install.EnsureGitignore(install.RealSystem{}, filepath.Join(mainDir, ".gitignore"), updated); err != nil {
			t.Fatal(err)
		}
		runGitSync(t, mainDir, "add", "README.md", ".gitignore", ".agent-layer")
		runGitSync(t, mainDir, "commit", "--quiet", "-m", "tracked init")
	case "gitignored":
		runGitSync(t, mainDir, "add", "README.md", ".gitignore")
		runGitSync(t, mainDir, "commit", "--quiet", "-m", "gitignored init")
	case "partly-tracked":
		// Track only instructions/ (no config.toml tracked).
		runGitSync(t, mainDir, "add", "README.md", ".gitignore")
		runGitSync(t, mainDir, "add", "-f", ".agent-layer/instructions/00_rules.md")
		runGitSync(t, mainDir, "commit", "--quiet", "-m", "partly-tracked init")
	default:
		t.Fatalf("unknown layout %q", layout)
	}

	// Run sync in main first so we can verify main's workspace files stay untouched.
	if _, err := RunContext(context.Background(), mainDir); err != nil {
		t.Fatalf("main sync: %v", err)
	}

	nestedWT = filepath.Join(mainDir, ".agent-layer", "worktrees", "wt-nested")
	extWT = filepath.Join(base, "wt-ext")
	runGitSync(t, mainDir, "worktree", "add", "--quiet", "-b", "feat-nested", nestedWT)
	runGitSync(t, mainDir, "worktree", "add", "--quiet", "-b", "feat-ext", extWT)
	return testutil.PhysicalPath(t, mainDir), testutil.PhysicalPath(t, nestedWT), testutil.PhysicalPath(t, extWT)
}

func fullAllAgentsConfigTOML(extraMCP string) string {
	return fmt.Sprintf(`[approvals]
mode = "all"

[[instructions.local]]
order = 0
selectors = ["00_rules.md"]

[agents.claude]
enabled = true
local_config_dir = true

[agents.claude_vscode]
enabled = true

[agents.codex]
enabled = true
local_config_dir = true

[agents.vscode]
enabled = true

[agents.antigravity]
enabled = true

[agents.copilot_cli]
enabled = true

[agents.grok]
enabled = true

[agents.muse]
enabled = true

%s
`, extraMCP)
}

func TestSyncLinkedWorktree_AllLayoutsIsolationCleanGitStatusAndHeaders(t *testing.T) {
	extraMCP := `[[mcp.servers]]
id = "local-tool"
enabled = true
transport = "stdio"
command = "${AL_REPO_ROOT}/bin/tool"
args = ["--root=${AL_REPO_ROOT}", "--token=${AL_SECRET_TOKEN}"]
env = { WORKSPACE = "${AL_REPO_ROOT}", SECRET_COMBO = "${AL_REPO_ROOT}:${AL_SECRET_TOKEN}" }
`
	for _, layout := range []string{"tracked", "gitignored", "partly-tracked"} {
		t.Run(layout, func(t *testing.T) {
			mainDir, nestedWT, extWT := setupLinkedWorktreeSyncRepo(t, layout, fullAllAgentsConfigTOML(extraMCP))

			// Snapshot main's workspace outputs before syncing worktrees.
			mainAgentsBefore := readSyncTestFile(t, filepath.Join(mainDir, "AGENTS.md"))
			if strings.Contains(string(mainAgentsBefore), "Main checkout:") {
				t.Fatalf("ordinary main checkout AGENTS.md must not include linked-worktree Main checkout header:\n%s", mainAgentsBefore)
			}
			mainMCPBefore := readSyncTestFile(t, filepath.Join(mainDir, ".mcp.json"))
			mainClaudeBefore := readSyncTestFile(t, filepath.Join(mainDir, ".claude", "settings.json"))

			for _, wt := range []string{nestedWT, extWT} {
				_, err := RunForWorkspaceContext(context.Background(), mainDir, wt)
				if err != nil {
					t.Fatalf("RunForWorkspaceContext(%s, %s): %v", mainDir, wt, err)
				}

				// Both working/ and cache/ linked to main; git status stays completely clean.
				for _, rel := range []string{".agent-layer/working", ".agent-layer/cache"} {
					p := filepath.Join(wt, filepath.FromSlash(rel))
					info, err := os.Lstat(p)
					if err != nil || info.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("expected %s to be a symlink to main, got err=%v", p, err)
					}
				}
				if status := runGitSync(t, wt, "status", "--porcelain"); status != "" {
					t.Fatalf("expected clean git status in %s worktree %s, got:\n%s", layout, wt, status)
				}

				// Instruction header in linked worktree MUST include Main checkout source.
				wtAgents := readSyncTestFile(t, filepath.Join(wt, "AGENTS.md"))
				if !strings.Contains(string(wtAgents), "Main checkout: "+mainDir) {
					t.Fatalf("linked worktree AGENTS.md missing Main checkout header:\n%s", wtAgents)
				}

				// open-vscode.* launchers MUST NOT be generated in linked worktree.
				for _, launcher := range []string{"open-vscode.sh", "open-vscode.command", "open-vscode.desktop", "open-vscode.app"} {
					if _, err := os.Lstat(filepath.Join(wt, ".agent-layer", launcher)); !os.IsNotExist(err) {
						t.Fatalf("open-vscode launcher %s must not be generated in linked worktree", launcher)
					}
				}

				// ${AL_REPO_ROOT} resolves to worktree in generated workspace files.
				wtMCP := readSyncTestFile(t, filepath.Join(wt, ".mcp.json"))
				if !strings.Contains(string(wtMCP), filepath.Join(wt, "bin", "tool")) {
					t.Fatalf("worktree .mcp.json did not resolve AL_REPO_ROOT to worktree %s:\n%s", wt, wtMCP)
				}

				// Codex disposable project layer <wt>/.codex/config.toml has 0o600 perms and resolves mixed root+secret.
				wtCodexPath := filepath.Join(wt, ".codex", "config.toml")
				wtCodexInfo, err := os.Stat(wtCodexPath)
				if err != nil {
					t.Fatalf("stat %s: %v", wtCodexPath, err)
				}
				if wtCodexInfo.Mode().Perm() != 0o600 {
					t.Fatalf("worktree .codex/config.toml mode = %o, want 0600", wtCodexInfo.Mode().Perm())
				}
				wtCodexBytes := readSyncTestFile(t, wtCodexPath)
				if !strings.Contains(string(wtCodexBytes), filepath.Join(wt, "bin", "tool")) || !strings.Contains(string(wtCodexBytes), wt+":top-secret-42") {
					t.Fatalf("worktree .codex/config.toml missing worktree-resolved mixed value:\n%s", wtCodexBytes)
				}

				// Zero provider homes, .env copies, or dispatch/run records in worktree.
				for _, forbidden := range []string{".agy", ".grok-config", ".claude-config", filepath.Join(".agent-layer", ".env"), filepath.Join(".agent-layer", "state")} {
					if _, err := os.Lstat(filepath.Join(wt, forbidden)); !os.IsNotExist(err) {
						t.Fatalf("forbidden main-owned state %q exists in worktree %s", forbidden, wt)
					}
				}

				// Antigravity shared mcp_config.json wraps stdio ${AL_REPO_ROOT} server via __mcp-exec with ZERO secrets.
				agyMCPBytes := readSyncTestFile(t, filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json"))
				if strings.Contains(string(agyMCPBytes), "top-secret-42") {
					t.Fatalf("Antigravity shared mcp_config.json leaked secret:\n%s", agyMCPBytes)
				}
				var agyMCP struct {
					MCPServers map[string]struct {
						Command string   `json:"command"`
						Args    []string `json:"args"`
					} `json:"mcpServers"`
				}
				if err := json.Unmarshal(agyMCPBytes, &agyMCP); err != nil {
					t.Fatal(err)
				}
				localTool, ok := agyMCP.MCPServers["local-tool"]
				if !ok || localTool.Command != "/bin/sh" || !strings.Contains(strings.Join(localTool.Args, " "), "__mcp-exec") {
					t.Fatalf("expected Antigravity local-tool to use __mcp-exec wrapper, got %+v", localTool)
				}
			}

			// Main's workspace files must remain byte-for-byte untouched after worktree syncs!
			mainAgentsAfter := readSyncTestFile(t, filepath.Join(mainDir, "AGENTS.md"))
			mainMCPAfter := readSyncTestFile(t, filepath.Join(mainDir, ".mcp.json"))
			mainClaudeAfter := readSyncTestFile(t, filepath.Join(mainDir, ".claude", "settings.json"))
			if string(mainAgentsAfter) != string(mainAgentsBefore) || string(mainMCPAfter) != string(mainMCPBefore) || string(mainClaudeAfter) != string(mainClaudeBefore) {
				t.Fatal("linked worktree sync modified main checkout workspace files")
			}

			// Main's shared .codex/config.toml trusts both main and both worktrees.
			mainCodex := readSyncTestFile(t, filepath.Join(mainDir, ".codex", "config.toml"))
			for _, trustedRoot := range []string{mainDir, nestedWT, extWT} {
				if !strings.Contains(string(mainCodex), trustedRoot) {
					t.Fatalf("main .codex/config.toml missing trust stanza for %s:\n%s", trustedRoot, mainCodex)
				}
			}
		})
	}
}

func TestSyncLinkedWorktree_SharedStoragePersistenceAndRemoval(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "tracked", fullAllAgentsConfigTOML(""))
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extWT, ".agent-layer", "working", "note.md"), []byte("shared note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extWT, ".agent-layer", "cache", "item.bin"), []byte("cached"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status := runGitSync(t, extWT, "status", "--porcelain"); status != "" {
		t.Fatalf("expected clean git status after writing to shared working/cache, got:\n%s", status)
	}
	runGitSync(t, mainDir, "worktree", "remove", "--force", extWT)

	note := readSyncTestFile(t, filepath.Join(mainDir, ".agent-layer", "working", "note.md"))
	if string(note) != "shared note\n" {
		t.Fatalf("working/note.md did not survive worktree removal: %q", note)
	}
	item := readSyncTestFile(t, filepath.Join(mainDir, ".agent-layer", "cache", "item.bin"))
	if string(item) != "cached" {
		t.Fatalf("cache/item.bin did not survive worktree removal: %q", item)
	}
}

func TestSyncLinkedWorktree_PreUpgradeGitignoreWarningAndRepair(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "tracked", fullAllAgentsConfigTOML(""))

	// Simulate pre-change tracked install: commit old gitignore.block without /.agent-layer/working & /.agent-layer/cache,
	// and old .agent-layer/.gitignore using /working/ & /cache/ with trailing slashes.
	blockPath := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
	oldBlockBytes := readSyncTestFile(t, blockPath)
	oldBlock := strings.ReplaceAll(string(oldBlockBytes), "/.agent-layer/working\n", "")
	oldBlock = strings.ReplaceAll(oldBlock, "/.agent-layer/cache\n", "")
	writeSyncTestFile(t, blockPath, oldBlock)
	if err := install.EnsureGitignore(install.RealSystem{}, filepath.Join(mainDir, ".gitignore"), oldBlock); err != nil {
		t.Fatal(err)
	}
	oldInner := ".env\n/working/\n/cache/\nstate/\n"
	writeSyncTestFile(t, filepath.Join(mainDir, ".agent-layer", ".gitignore"), oldInner)
	writeSyncTestFile(t, filepath.Join(extWT, ".agent-layer", ".gitignore"), oldInner)

	res, err := RunForWorkspaceContext(context.Background(), mainDir, extWT)
	if err != nil {
		t.Fatalf("sync with pre-upgrade gitignore: %v", err)
	}
	foundOutdated := false
	for _, w := range res.AllWarnings {
		if w.Code == warnings.CodeLinkedWorktreeGitignoreOutdated {
			foundOutdated = true
		}
	}
	if !foundOutdated {
		t.Fatalf("expected %s warning, got %+v", warnings.CodeLinkedWorktreeGitignoreOutdated, res.AllWarnings)
	}
	// Main's gitignore.block MUST NOT have been mutated by linked sync!
	afterBlock := readSyncTestFile(t, blockPath)
	if string(afterBlock) != oldBlock {
		t.Fatal("linked worktree sync must never mutate main checkout's .agent-layer/gitignore.block")
	}
	// Doctor inspection also surfaces the outdated warning.
	docWarnings := InspectLinkedWorktreeWarnings(mainDir, extWT)
	foundDoc := false
	for _, w := range docWarnings {
		if w.Code == warnings.CodeLinkedWorktreeGitignoreOutdated {
			foundDoc = true
		}
	}
	if !foundDoc {
		t.Fatalf("expected InspectLinkedWorktreeWarnings to report outdated gitignore, got %+v", docWarnings)
	}

	// Repair in main, then re-sync worktree -> warning disappears and git status is clean.
	if err := install.RepairGitignoreBlock(mainDir, install.RepairGitignoreBlockOptions{System: install.RealSystem{}}); err != nil {
		t.Fatalf("RepairGitignoreBlock: %v", err)
	}
	runGitSync(t, extWT, "checkout", "--", ".agent-layer/.gitignore")
	res2, err := RunForWorkspaceContext(context.Background(), mainDir, extWT)
	if err != nil {
		t.Fatalf("post-repair sync: %v", err)
	}
	for _, w := range res2.AllWarnings {
		if w.Code == warnings.CodeLinkedWorktreeGitignoreOutdated {
			t.Fatalf("unexpected outdated gitignore warning after repair: %+v", w)
		}
	}
	if status := runGitSync(t, extWT, "status", "--porcelain"); status != "" {
		t.Fatalf("expected clean git status after repair and sync, got:\n%s", status)
	}
}

func TestSyncLinkedWorktree_ContainmentDisabledCleanupsAndAntigravityHTTPWarning(t *testing.T) {
	t.Run("symlinked_workspace_parents_fail_closed", func(t *testing.T) {
		for _, parent := range []string{".github", ".vscode", ".claude", ".codex"} {
			t.Run(parent, func(t *testing.T) {
				mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored", fullAllAgentsConfigTOML(""))
				mainTarget := filepath.Join(mainDir, parent)
				if err := os.MkdirAll(mainTarget, 0o750); err != nil {
					t.Fatal(err)
				}
				sentinel := filepath.Join(mainTarget, "sentinel.txt")
				if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
				wtParent := filepath.Join(extWT, parent)
				_ = os.RemoveAll(wtParent)
				if err := os.Symlink(mainTarget, wtParent); err != nil {
					t.Fatal(err)
				}
				if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err == nil {
					t.Fatalf("expected fail-closed error when worktree %s is a symlink to main", parent)
				}
				got := readSyncTestFile(t, sentinel)
				if string(got) != "keep" {
					t.Fatalf("main %s sentinel was damaged: %q", parent, got)
				}
			})
		}
	})

	t.Run("symlinked_main_working_fails_closed", func(t *testing.T) {
		mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored", fullAllAgentsConfigTOML(""))
		outside := t.TempDir()
		mainWorking := filepath.Join(mainDir, ".agent-layer", "working")
		_ = os.RemoveAll(mainWorking)
		if err := os.Symlink(outside, mainWorking); err != nil {
			t.Fatal(err)
		}
		if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err == nil {
			t.Fatal("expected fail-closed error when main .agent-layer/working is a symlink")
		}
	})

	t.Run("disabled_agent_cleanups_leave_main_homes_untouched", func(t *testing.T) {
		mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored", fullAllAgentsConfigTOML(""))
		if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
			t.Fatal(err)
		}
		// Seed marker files in main's shared homes.
		agyBefore := readSyncTestFile(t, filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json"))
		grokSentinel := filepath.Join(mainDir, ".grok-config", "auth.json")
		if err := os.MkdirAll(filepath.Dir(grokSentinel), 0o750); err != nil {
			t.Fatal(err)
		}
		writeSyncTestFile(t, grokSentinel, `{"token":"keep"}`)
		codexBefore := readSyncTestFile(t, filepath.Join(mainDir, ".codex", "config.toml"))

		// Disable all agents and sync linked worktree.
		disabledCfg := `[approvals]
mode = "none"

[[instructions.local]]
order = 0
selectors = ["00_rules.md"]

[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.antigravity]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
[agents.muse]
enabled = false
`
		if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "config.toml"), []byte(disabledCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
			t.Fatalf("disabled-agent worktree sync: %v", err)
		}

		// Stale worktree outputs cleaned, main homes and workspace outputs untouched.
		for _, cleaned := range []string{
			filepath.Join(extWT, ".mcp.json"),
			filepath.Join(extWT, ".copilot", "mcp-config.json"),
			filepath.Join(extWT, ".grok", "config.toml"),
		} {
			if _, err := os.Stat(cleaned); !os.IsNotExist(err) {
				t.Fatalf("expected stale worktree output %s to be removed", cleaned)
			}
		}
		if got := readSyncTestFile(t, filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json")); string(got) != string(agyBefore) {
			t.Fatalf("disabled-agent worktree sync modified main .agy/mcp_config.json")
		}
		if got := readSyncTestFile(t, grokSentinel); string(got) != `{"token":"keep"}` {
			t.Fatalf("disabled-agent worktree sync modified main .grok-config/auth.json")
		}
		if got := readSyncTestFile(t, filepath.Join(mainDir, ".codex", "config.toml")); string(got) != string(codexBefore) {
			t.Fatalf("disabled-agent worktree sync modified main .codex/config.toml")
		}
	})

	t.Run("foreign_codex_home_does_not_create_unused_main_codex_and_preserves_http_auth_encoding", func(t *testing.T) {
		foreignCodex := filepath.Join(t.TempDir(), "foreign-codex")
		t.Setenv("CODEX_HOME", foreignCodex)
		cfg := `[approvals]
mode = "all"

[[instructions.local]]
order = 0
selectors = ["00_rules.md"]

[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = true
local_config_dir = true
[agents.vscode]
enabled = false
[agents.antigravity]
enabled = true
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
[agents.muse]
enabled = false

[[mcp.servers]]
id = "api-srv"
enabled = true
transport = "http"
url = "https://example.com/${AL_REPO_ROOT}/mcp"
headers = { Authorization = "Bearer ${AL_SECRET_TOKEN}", X-Api = "${AL_SECRET_TOKEN}", X-Static = "plain" }
`
		mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored", cfg)
		// Remove main/.codex created during setup if any so we prove linked sync does not create it when foreign CODEX_HOME is active.
		_ = os.RemoveAll(filepath.Join(mainDir, ".codex"))

		res, err := RunForWorkspaceContext(context.Background(), mainDir, extWT)
		if err != nil {
			t.Fatalf("foreign CODEX_HOME worktree sync: %v", err)
		}
		if _, err := os.Stat(filepath.Join(mainDir, ".codex")); !os.IsNotExist(err) {
			t.Fatalf("expected unused <main>/.codex/ not to be created when foreign CODEX_HOME is active and vscode is disabled")
		}
		wtCodex := readSyncTestFile(t, filepath.Join(extWT, ".codex", "config.toml"))
		if !strings.Contains(string(wtCodex), `bearer_token_env_var = "AL_SECRET_TOKEN"`) ||
			!strings.Contains(string(wtCodex), `"X-Api" = "AL_SECRET_TOKEN"`) ||
			!strings.Contains(string(wtCodex), `"X-Static" = "plain"`) ||
			strings.Contains(string(wtCodex), "top-secret-42") {
			t.Fatalf("worktree .codex/config.toml did not preserve secret-safe HTTP header encoding:\n%s", wtCodex)
		}
		// Antigravity HTTP ${AL_REPO_ROOT} warning MUST be emitted.
		foundHTTPWarn := false
		for _, w := range res.AllWarnings {
			if w.Code == warnings.CodeLinkedWorktreeAntigravityHTTPMCP {
				foundHTTPWarn = true
			}
		}
		if !foundHTTPWarn {
			t.Fatalf("expected %s warning for Antigravity HTTP MCP referencing AL_REPO_ROOT, got %+v", warnings.CodeLinkedWorktreeAntigravityHTTPMCP, res.AllWarnings)
		}
	})
}

func TestSyncLinkedWorktree_ConcurrentSyncPreservesAllTrustEntries(t *testing.T) {
	mainDir, nestedWT, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored", fullAllAgentsConfigTOML(""))
	thirdWT := filepath.Join(filepath.Dir(extWT), "wt-third")
	runGitSync(t, mainDir, "worktree", "add", "--quiet", "-b", "feat-third", thirdWT)
	thirdWT = testutil.PhysicalPath(t, thirdWT)

	targets := []string{mainDir, nestedWT, extWT, thirdWT}
	var wg sync.WaitGroup
	errs := make(chan error, len(targets))
	for _, target := range targets {
		wg.Add(1)
		go func(ws string) {
			defer wg.Done()
			_, err := RunForWorkspaceContext(context.Background(), mainDir, ws)
			errs <- err
		}(target)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent sync failed: %v", err)
		}
	}

	codexCfg := readSyncTestFile(t, filepath.Join(mainDir, ".codex", "config.toml"))
	grokTrust := readSyncTestFile(t, filepath.Join(mainDir, ".grok-config", "trusted_folders.toml"))
	for _, target := range targets {
		if !strings.Contains(string(codexCfg), target) {
			t.Fatalf("main .codex/config.toml lost trust entry for %s after concurrent sync:\n%s", target, codexCfg)
		}
		if !strings.Contains(string(grokTrust), target) {
			t.Fatalf("main .grok-config/trusted_folders.toml lost trust entry for %s after concurrent sync:\n%s", target, grokTrust)
		}
	}
}

func TestSyncLinkedWorktree_NonEmptySharedStorageConflictFailsAndPreservesData(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored", fullAllAgentsConfigTOML(""))
	localNote := filepath.Join(extWT, ".agent-layer", "working", "preexisting-note.md")
	if err := os.MkdirAll(filepath.Dir(localNote), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localNote, []byte("precious local note\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := RunForWorkspaceContext(context.Background(), mainDir, extWT)
	if err == nil {
		t.Fatal("expected actionable conflict error when worktree .agent-layer/working is non-empty")
	}
	if !strings.Contains(err.Error(), filepath.Join(extWT, ".agent-layer", "working")) || !strings.Contains(err.Error(), filepath.Join(mainDir, ".agent-layer", "working")) {
		t.Fatalf("conflict error missing actionable paths: %v", err)
	}
	// Pre-existing note MUST remain completely untouched.
	if got := string(readSyncTestFile(t, localNote)); got != "precious local note\n" {
		t.Fatalf("pre-existing note was modified or lost: %q", got)
	}
	// Once moved to main and local directory removed, sync establishes sharing cleanly.
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer", "working"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(localNote, filepath.Join(mainDir, ".agent-layer", "working", "preexisting-note.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Dir(localNote)); err != nil {
		t.Fatal(err)
	}
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, extWT); err != nil {
		t.Fatalf("sync after resolving shared-storage conflict: %v", err)
	}
	if info, err := os.Lstat(filepath.Join(extWT, ".agent-layer", "working")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected working to be symlinked after resolving conflict: err=%v", err)
	}
}

func TestSyncLinkedWorktree_PartlyTrackedWorkingDirPreservedAndFailsClosed(t *testing.T) {
	mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "partly-tracked", fullAllAgentsConfigTOML(""))
	trackedRel := filepath.Join(".agent-layer", "working", "tracked-note.md")
	writeSyncTestFile(t, filepath.Join(mainDir, trackedRel), "tracked-branch-content\n")
	runGitSync(t, mainDir, "add", "-f", trackedRel)
	runGitSync(t, mainDir, "commit", "--quiet", "-m", "track file under .agent-layer/working")

	partlyWT := filepath.Join(filepath.Dir(extWT), "wt-partly-tracked-working")
	runGitSync(t, mainDir, "worktree", "add", "--quiet", "-b", "partly-working", partlyWT)
	partlyWT = testutil.PhysicalPath(t, partlyWT)

	_, err := RunForWorkspaceContext(context.Background(), mainDir, partlyWT)
	if err == nil {
		t.Fatal("expected sync to fail closed when worktree has Git-tracked files under .agent-layer/working/")
	}
	if !strings.Contains(err.Error(), "untrack") {
		t.Fatalf("expected conflict error to mention untracking if Git-tracked, got: %v", err)
	}
	if got := string(readSyncTestFile(t, filepath.Join(partlyWT, trackedRel))); got != "tracked-branch-content\n" {
		t.Fatalf("Git-tracked file under .agent-layer/working was modified: %q", got)
	}
	inspected := InspectLinkedWorktreeWarnings(mainDir, partlyWT)
	foundConflict := false
	for _, w := range inspected {
		if w.Code == warnings.CodeLinkedWorktreeSharedStorageConflict {
			foundConflict = true
		}
	}
	if !foundConflict {
		t.Fatalf("expected InspectLinkedWorktreeWarnings to report %s for partly-tracked working dir, got %+v", warnings.CodeLinkedWorktreeSharedStorageConflict, inspected)
	}
}

func TestSyncAntigravityMCP_OrdinaryDirectProjectionVsLinkedWrapper(t *testing.T) {
	extraMCP := `
[[mcp.servers]]
id = "local-tool"
enabled = true
transport = "stdio"
command = "python3"
args = ["${AL_REPO_ROOT}/tool.py"]
`
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg"))
	t.Setenv("HOME", filepath.Join(base, "home"))
	if err := os.MkdirAll(filepath.Join(base, "home"), 0o750); err != nil {
		t.Fatal(err)
	}
	mainDir := filepath.Join(base, "main")
	if err := os.MkdirAll(mainDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGitSync(t, mainDir, "init", "--quiet")
	writeSyncTestFile(t, filepath.Join(mainDir, "README.md"), "hello\n")
	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatalf("install.Run: %v", err)
	}
	writeSyncTestFile(t, filepath.Join(mainDir, ".agent-layer", "config.toml"), fullAllAgentsConfigTOML(extraMCP))
	writeSyncTestFile(t, filepath.Join(mainDir, ".agent-layer", ".env"), "AL_SECRET_TOKEN=s\n")
	writeSyncTestFile(t, filepath.Join(mainDir, ".agent-layer", "instructions", "00_rules.md"), "# Rules\n")
	runGitSync(t, mainDir, "add", "README.md", ".gitignore")
	runGitSync(t, mainDir, "commit", "--quiet", "-m", "init")
	mainDir = testutil.PhysicalPath(t, mainDir)

	readLocalTool := func() (string, []string) {
		t.Helper()
		raw := readSyncTestFile(t, filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json"))
		var doc struct {
			MCPServers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		srv, ok := doc.MCPServers["local-tool"]
		if !ok {
			t.Fatalf("missing local-tool in %s", raw)
		}
		return srv.Command, srv.Args
	}

	// 1. Ordinary checkout with NO linked worktrees keeps direct projection!
	if _, err := RunContext(context.Background(), mainDir); err != nil {
		t.Fatalf("ordinary main sync: %v", err)
	}
	cmd, args := readLocalTool()
	if cmd != "python3" || len(args) != 1 || args[0] != filepath.Join(mainDir, "tool.py") {
		t.Fatalf("ordinary checkout regressed Antigravity MCP projection: cmd=%q args=%v, want python3 [%s]", cmd, args, filepath.Join(mainDir, "tool.py"))
	}

	// 2. Adding a linked worktree switches BOTH worktree sync and main sync to __mcp-exec
	// so syncing main never clobbers overlapping worktree sessions.
	wtDir := filepath.Join(base, "wt-a")
	runGitSync(t, mainDir, "worktree", "add", "--quiet", "-b", "wt-a", wtDir)
	wtDir = testutil.PhysicalPath(t, wtDir)
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, wtDir); err != nil {
		t.Fatalf("worktree sync: %v", err)
	}
	cmd, args = readLocalTool()
	if cmd != "/bin/sh" || !strings.Contains(strings.Join(args, " "), "__mcp-exec") {
		t.Fatalf("linked worktree sync expected __mcp-exec wrapper, got cmd=%q args=%v", cmd, args)
	}
	if _, err := RunContext(context.Background(), mainDir); err != nil {
		t.Fatalf("main sync while linked worktree exists: %v", err)
	}
	cmd, args = readLocalTool()
	if cmd != "/bin/sh" || !strings.Contains(strings.Join(args, " "), "__mcp-exec") {
		t.Fatalf("main sync with live linked worktree clobbered __mcp-exec wrapper: cmd=%q args=%v", cmd, args)
	}

	// 3. Removing the linked worktree restores the direct projection on next main sync.
	runGitSync(t, mainDir, "worktree", "remove", "--force", wtDir)
	if _, err := RunContext(context.Background(), mainDir); err != nil {
		t.Fatalf("main sync after worktree removal: %v", err)
	}
	cmd, args = readLocalTool()
	if cmd != "python3" || len(args) != 1 || args[0] != filepath.Join(mainDir, "tool.py") {
		t.Fatalf("post-removal main sync did not restore direct projection: cmd=%q args=%v", cmd, args)
	}
}

func TestSyncLinkedWorktree_SharedHomeLaunchersExcludeWorktreeDevExecutables(t *testing.T) {
	extraMCP := `
[[mcp.servers]]
id = "local-tool"
enabled = true
transport = "stdio"
command = "python3"
args = ["${AL_REPO_ROOT}/tool.py"]
`
	mainDir, wtA, wtB := setupLinkedWorktreeSyncRepo(t, "gitignored", fullAllAgentsConfigTOML(extraMCP))
	// Provide a stub installed `al` on PATH so shared launchers fall back to it cleanly.
	installedBinDir := t.TempDir()
	installedAL := filepath.Join(installedBinDir, "al")
	writeSyncTestFile(t, installedAL, "#!/bin/sh\necho \"INSTALLED_AL:$*\"\n")
	if err := os.Chmod(installedAL, 0o700); err != nil { // #nosec G302 -- test executable stub.
		t.Fatal(err)
	}
	t.Setenv("PATH", installedBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AL_INSTALLED_EXECUTABLE", "")

	// Sync from wtA with a wtA-rooted dev executable, then from wtB with a wtB-rooted dev executable.
	devA := filepath.Join(t.TempDir(), "dev-a-al")
	devB := filepath.Join(t.TempDir(), "dev-b-al")
	for _, dev := range []string{devA, devB} {
		writeSyncTestFile(t, dev, "#!/bin/sh\necho \"DEV:"+dev+":$*\"\n")
		if err := os.Chmod(dev, 0o700); err != nil { // #nosec G302 -- test executable stub.
			t.Fatal(err)
		}
	}

	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "1")
	t.Setenv("AL_DEV_SOURCE_ROOT", wtA)
	t.Setenv("AL_DEV_EXECUTABLE", devA)
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, wtA); err != nil {
		t.Fatalf("sync wtA with devA: %v", err)
	}

	t.Setenv("AL_DEV_SOURCE_ROOT", wtB)
	t.Setenv("AL_DEV_EXECUTABLE", devB)
	if _, err := RunForWorkspaceContext(context.Background(), mainDir, wtB); err != nil {
		t.Fatalf("sync wtB with devB: %v", err)
	}

	// Shared main-checkout files MUST NOT embed either worktree's dev executable!
	for _, sharedPath := range []string{
		filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json"),
		filepath.Join(mainDir, ".agy", "config", "hooks.json"),
		filepath.Join(mainDir, ".codex", "config.toml"),
	} {
		content := string(readSyncTestFile(t, sharedPath))
		if strings.Contains(content, devA) || strings.Contains(content, devB) {
			t.Fatalf("shared main file %s embedded worktree dev executable (devA=%s devB=%s):\n%s", sharedPath, devA, devB, content)
		}
	}

	// Worktree-local disposable projections still honor their own worktree dev build.
	if !strings.Contains(string(readSyncTestFile(t, filepath.Join(wtA, ".codex", "config.toml"))), devA) {
		t.Fatalf("expected wtA worktree-local .codex/config.toml to honor devA")
	}
	if !strings.Contains(string(readSyncTestFile(t, filepath.Join(wtB, ".codex", "config.toml"))), devB) {
		t.Fatalf("expected wtB worktree-local .codex/config.toml to honor devB")
	}

	// Delete devA and execute the shared Antigravity MCP launcher from both main and wtB:
	// both must succeed using the installed `al` without breaking!
	if err := os.Remove(devA); err != nil {
		t.Fatal(err)
	}
	var agyDoc struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(readSyncTestFile(t, filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json")), &agyDoc); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"agent-layer", "local-tool"} {
		srv := agyDoc.MCPServers[id]
		for _, launchDir := range []string{mainDir, wtB} {
			cmd := exec.Command(srv.Command, srv.Args...) // #nosec G204 -- test executes generated launcher against stub al.
			cmd.Dir = launchDir
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "INSTALLED_AL:") {
				t.Fatalf("shared launcher %s from %s failed after devA removal: err=%v out=%s", id, launchDir, err, out)
			}
		}
	}
}

func TestSyncLinkedWorktree_CodexExternalHomeTrustPrerequisiteAndNativeLoader(t *testing.T) {
	extraMCP := `
[[mcp.servers]]
id = "wt-probe"
enabled = true
transport = "stdio"
command = "/bin/echo"
args = ["${AL_REPO_ROOT}/marker.txt"]
`
	hasWarning := func(ws []warnings.Warning, code string) bool {
		for _, w := range ws {
			if w.Code == code {
				return true
			}
		}
		return false
	}

	// 1. Default local_config_dir = true (CODEX_HOME = <main>/.codex): trusted automatically,
	//    and explicit managed-home `untrusted` is preserved by mergeCodexConfig, warned by sync,
	//    and confirmed by native `codex mcp get` distinguishing main vs worktree project MCP.
	t.Run("local_config_dir_managed_home_native_loader", func(t *testing.T) {
		t.Setenv("CODEX_HOME", "")
		mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored", fullAllAgentsConfigTOML(extraMCP))
		// Sync main first so <main>/.codex/config.toml has wt-probe pointing to <main>/marker.txt.
		if _, err := RunForWorkspaceContext(context.Background(), mainDir, mainDir); err != nil {
			t.Fatalf("sync main: %v", err)
		}
		res, err := RunForWorkspaceContext(context.Background(), mainDir, extWT)
		if err != nil {
			t.Fatalf("sync linked worktree: %v", err)
		}
		if hasWarning(res.AllWarnings, warnings.CodeLinkedWorktreeCodexTrustRequired) {
			t.Fatalf("unexpected trust warning when managed main .codex is effective: %+v", res.AllWarnings)
		}
		codexBin, codexErr := exec.LookPath("codex")
		if codexErr == nil {
			cmd := exec.Command(codexBin, "mcp", "get", "wt-probe") // #nosec G204 -- invokes installed codex read-only to verify native config loading.
			cmd.Dir = extWT
			cmd.Env = append(gitenv.WithoutDiscovery(), "CODEX_HOME="+filepath.Join(mainDir, ".codex"))
			out, runErr := cmd.CombinedOutput()
			if runErr != nil {
				t.Fatalf("native codex mcp get with managed main home failed: %v\n%s", runErr, out)
			}
			if !strings.Contains(string(out), filepath.Join(extWT, "marker.txt")) {
				t.Fatalf("native codex did not load worktree project MCP from trusted managed main home:\n%s", out)
			}
		}

		// Explicitly mark extWT untrusted in managed <main>/.codex/config.toml.
		mainCodexCfg := filepath.Join(mainDir, ".codex", "config.toml")
		existingMainCfg := string(readSyncTestFile(t, mainCodexCfg))
		updatedMainCfg := strings.Replace(existingMainCfg, fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"", extWT), fmt.Sprintf("[projects.%q]\ntrust_level = \"untrusted\"", extWT), 1)
		if updatedMainCfg == existingMainCfg {
			t.Fatalf("did not find trusted stanza for %s in managed %s:\n%s", extWT, mainCodexCfg, existingMainCfg)
		}
		writeSyncTestFile(t, mainCodexCfg, updatedMainCfg)

		resUntrusted, err := RunForWorkspaceContext(context.Background(), mainDir, extWT)
		if err != nil {
			t.Fatalf("sync linked worktree with explicit managed-home untrusted: %v", err)
		}
		afterSyncMainCfg := string(readSyncTestFile(t, mainCodexCfg))
		if !strings.Contains(afterSyncMainCfg, fmt.Sprintf("[projects.%q]\ntrust_level = \"untrusted\"", extWT)) {
			t.Fatalf("al sync must preserve explicit managed-home untrusted entry:\n%s", afterSyncMainCfg)
		}
		if !hasWarning(resUntrusted.AllWarnings, warnings.CodeLinkedWorktreeCodexTrustRequired) {
			t.Fatalf("expected %s warning for explicit managed-home untrusted entry, got %+v", warnings.CodeLinkedWorktreeCodexTrustRequired, resUntrusted.AllWarnings)
		}
		trueVal := true
		if prereq := CheckLinkedWorktreeCodexTrust(mainDir, extWT, os.Environ(), nil, config.CodexConfig{LocalConfigDir: &trueVal}); prereq == nil || !prereq.Untrusted || !prereq.ManagedMainHome {
			t.Fatalf("expected managed-home Untrusted prerequisite, got %+v", prereq)
		}
		if codexErr == nil {
			cmd := exec.Command(codexBin, "mcp", "get", "wt-probe") // #nosec G204 -- read-only native Codex verification.
			cmd.Dir = extWT
			cmd.Env = append(gitenv.WithoutDiscovery(), "CODEX_HOME="+filepath.Join(mainDir, ".codex"))
			out, runErr := cmd.CombinedOutput()
			if runErr != nil {
				t.Fatalf("native codex mcp get (managed untrusted) failed: %v\n%s", runErr, out)
			}
			if !strings.Contains(string(out), filepath.Join(mainDir, "marker.txt")) || strings.Contains(string(out), filepath.Join(extWT, "marker.txt")) {
				t.Fatalf("expected managed-home untrusted worktree to fall back to main's wt-probe marker, got:\n%s", out)
			}
		}
	})

	// 2. Explicit foreign CODEX_HOME (via shell OR project.Env) and
	//    user-level home (local_config_dir = false):
	//    must surface actionable trust prerequisite until trusted in the selected home,
	//    and once trusted native codex must load the worktree's project MCP.
	for _, tc := range []struct {
		name           string
		localConfigDir bool
		fromProjectEnv bool
	}{
		{name: "foreign_codex_home_with_local_config_dir_true", localConfigDir: true, fromProjectEnv: false},
		{name: "foreign_codex_home_from_project_env", localConfigDir: true, fromProjectEnv: true},
		{name: "user_codex_home_with_local_config_dir_false", localConfigDir: false, fromProjectEnv: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fullAllAgentsConfigTOML(extraMCP)
			// Disable VS Code here so we isolate pure Codex CLI home selection
			// (VS Code with local_config_dir=true intentionally seeds <main>/.codex).
			cfg = strings.Replace(cfg, "[agents.vscode]\nenabled = true", "[agents.vscode]\nenabled = false", 1)
			if !tc.localConfigDir {
				// Only flip Codex's local_config_dir (keep Claude's unchanged).
				cfg = strings.Replace(cfg, "[agents.codex]\nenabled = true\nlocal_config_dir = true", "[agents.codex]\nenabled = true\nlocal_config_dir = false", 1)
			}
			mainDir, _, extWT := setupLinkedWorktreeSyncRepo(t, "gitignored", cfg)
			// Remove main/.codex if main sync created it so we also prove foreign override doesn't re-seed it.
			_ = os.RemoveAll(filepath.Join(mainDir, ".codex"))

			var selectedHome string
			var projectEnv map[string]string
			if tc.localConfigDir {
				selectedHome = filepath.Join(t.TempDir(), "foreign-codex-home")
				if err := os.MkdirAll(selectedHome, 0o700); err != nil {
					t.Fatal(err)
				}
				if tc.fromProjectEnv {
					t.Setenv("CODEX_HOME", "")
					projectEnv = map[string]string{"CODEX_HOME": selectedHome}
				} else {
					t.Setenv("CODEX_HOME", selectedHome)
				}
			} else {
				fakeHome := t.TempDir()
				selectedHome = filepath.Join(fakeHome, ".codex")
				if err := os.MkdirAll(selectedHome, 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", fakeHome)
				t.Setenv("CODEX_HOME", "")
			}

			runSync := func() (*Result, error) {
				if !tc.fromProjectEnv {
					return RunForWorkspaceContext(context.Background(), mainDir, extWT)
				}
				var out *Result
				err := WithLockedProjectForWorkspace(RealSystem{}, mainDir, extWT, func(loaded *config.ProjectConfig) error {
					loaded.Env["CODEX_HOME"] = selectedHome
					var rerr error
					out, rerr = RunLockedProjectForWorkspace(RealSystem{}, mainDir, extWT, loaded)
					return rerr
				})
				return out, err
			}

			// A. Untrusted external home -> emits actionable prerequisite naming config path + stanza.
			res, err := runSync()
			if err != nil {
				t.Fatalf("sync with untrusted external home: %v", err)
			}
			if _, statErr := os.Stat(filepath.Join(mainDir, ".codex")); !os.IsNotExist(statErr) {
				t.Fatalf("external CODEX_HOME sync should not seed unused %s/.codex", mainDir)
			}
			if !hasWarning(res.AllWarnings, warnings.CodeLinkedWorktreeCodexTrustRequired) {
				t.Fatalf("expected %s warning for untrusted external home %s, got %+v", warnings.CodeLinkedWorktreeCodexTrustRequired, selectedHome, res.AllWarnings)
			}
			var trustWarning warnings.Warning
			for _, w := range res.AllWarnings {
				if w.Code == warnings.CodeLinkedWorktreeCodexTrustRequired {
					trustWarning = w
				}
			}
			selectedCfgPath := filepath.Join(selectedHome, "config.toml")
			if !strings.Contains(trustWarning.Message, selectedCfgPath) || !strings.Contains(trustWarning.Fix, extWT) {
				t.Fatalf("trust warning missing selected config path or worktree stanza: %+v", trustWarning)
			}

			// Native Codex confirms untrusted external home omits worktree MCP.
			codexBin, codexErr := exec.LookPath("codex")
			if codexErr == nil {
				cmd := exec.Command(codexBin, "mcp", "list") // #nosec G204 -- read-only native Codex verification.
				cmd.Dir = extWT
				cmd.Env = append(gitenv.WithoutDiscovery(), "CODEX_HOME="+selectedHome)
				out, runErr := cmd.CombinedOutput()
				if runErr != nil {
					t.Fatalf("native codex mcp list (untrusted) failed: %v\n%s", runErr, out)
				}
				if strings.Contains(string(out), "wt-probe") {
					t.Fatalf("expected untrusted external home to omit wt-probe, got:\n%s", out)
				}
			}

			// B. Explicitly untrusted worktree even when main is trusted STILL warns.
			untrustedCfg := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n[projects.%q]\ntrust_level = \"untrusted\"\n", mainDir, extWT)
			writeSyncTestFile(t, selectedCfgPath, untrustedCfg)
			if prereq := CheckLinkedWorktreeCodexTrust(mainDir, extWT, os.Environ(), projectEnv, config.CodexConfig{LocalConfigDir: &tc.localConfigDir}); prereq == nil || !prereq.Untrusted {
				t.Fatalf("expected Untrusted prerequisite when worktree is explicitly untrusted, got %+v", prereq)
			}

			// C. Trusting the worktree in selectedHome/config.toml clears the warning AND native Codex loads wt-probe!
			trustedCfg := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", extWT)
			writeSyncTestFile(t, selectedCfgPath, trustedCfg)
			resTrusted, err := runSync()
			if err != nil {
				t.Fatalf("sync with trusted external home: %v", err)
			}
			if hasWarning(resTrusted.AllWarnings, warnings.CodeLinkedWorktreeCodexTrustRequired) {
				t.Fatalf("unexpected trust warning after trusting %s in %s: %+v", extWT, selectedCfgPath, resTrusted.AllWarnings)
			}
			if codexErr == nil {
				cmd := exec.Command(codexBin, "mcp", "list") // #nosec G204 -- read-only native Codex verification.
				cmd.Dir = extWT
				cmd.Env = append(gitenv.WithoutDiscovery(), "CODEX_HOME="+selectedHome)
				out, runErr := cmd.CombinedOutput()
				if runErr != nil {
					t.Fatalf("native codex mcp list (trusted) failed: %v\n%s", runErr, out)
				}
				if !strings.Contains(string(out), "wt-probe") || !strings.Contains(string(out), filepath.Join(extWT, "marker.txt")) {
					t.Fatalf("native codex did not load wt-probe from trusted external home:\n%s", out)
				}
			}
		})
	}
}

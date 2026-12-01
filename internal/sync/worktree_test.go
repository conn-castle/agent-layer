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
		// Track only instructions/ and a file under working/ (no config.toml tracked).
		if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer", "working"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "working", "tracked-note.txt"), []byte("tracked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGitSync(t, mainDir, "add", "README.md", ".gitignore")
		runGitSync(t, mainDir, "add", "-f", ".agent-layer/instructions/00_rules.md", ".agent-layer/working/tracked-note.txt")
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
				res, err := RunForWorkspaceContext(context.Background(), mainDir, wt)
				if err != nil {
					t.Fatalf("RunForWorkspaceContext(%s, %s): %v", mainDir, wt, err)
				}

				// Partly-tracked repo has a tracked file in .agent-layer/working/ -> expect conflict warning, no deletion.
				if layout == "partly-tracked" {
					foundConflict := false
					for _, w := range res.AllWarnings {
						if w.Code == warnings.CodeLinkedWorktreeSharedStorageConflict {
							foundConflict = true
						}
					}
					if !foundConflict {
						t.Fatalf("expected %s warning for partly-tracked repo with tracked file in working/, got %+v", warnings.CodeLinkedWorktreeSharedStorageConflict, res.AllWarnings)
					}
					data := readSyncTestFile(t, filepath.Join(wt, ".agent-layer", "working", "tracked-note.txt"))
					if string(data) != "tracked\n" {
						t.Fatalf("tracked file under working/ was modified: %q", data)
					}
					// cache/ was absent so it MUST still be linked to main!
					cacheInfo, err := os.Lstat(filepath.Join(wt, ".agent-layer", "cache"))
					if err != nil || cacheInfo.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("expected cache to be symlinked even when working was skipped: %v", err)
					}
				} else {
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

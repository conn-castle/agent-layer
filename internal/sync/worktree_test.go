package sync

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/agent-layer/internal/install"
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
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "gitignore.block"), []byte("/.agent-layer/working/\n/.agent-layer/cache/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var hasConflict, hasGitignore bool
	for _, w := range InspectLinkedWorktreeWarnings(mainDir, extWT) {
		hasConflict = hasConflict || w.Code == warnings.CodeLinkedWorktreeSharedStorageConflict
		hasGitignore = hasGitignore || w.Code == warnings.CodeLinkedWorktreeGitignoreOutdated
	}
	if !hasConflict || !hasGitignore {
		t.Fatalf("expected conflict and outdated-gitignore warnings")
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

	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", nestedWT)
	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", extWT)
	if _, err := RunContext(context.Background(), mainDir); err != nil {
		t.Fatal(err)
	}
	checkAgyWrapped(false)
}

package musepolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func runGitMuse(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- fixed test helper.
	cmd.Env = append(gitenv.WithoutDiscovery(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
}

func TestInspect_LiveLinkedWorktreesNotFlaggedAsNestedAndPrunedOnRemoval(t *testing.T) {
	base := t.TempDir()
	museDir := filepath.Join(base, "muse")
	if err := os.MkdirAll(museDir, 0o750); err != nil {
		t.Fatal(err)
	}
	museDir = testutil.PhysicalPath(t, museDir)
	mainDir := filepath.Join(base, "main")
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mainDir, "packages", "app", ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	runGitMuse(t, mainDir, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(mainDir, "packages", "app", "keep.txt"), []byte("app\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitMuse(t, mainDir, "add", "packages/app/keep.txt")
	runGitMuse(t, mainDir, "commit", "--quiet", "-m", "init")

	nestedWT := filepath.Join(mainDir, ".agent-layer", "worktrees", "wt-nested")
	extWT := filepath.Join(base, "wt-ext")
	runGitMuse(t, mainDir, "worktree", "add", "--quiet", "-b", "nested", nestedWT)
	runGitMuse(t, mainDir, "worktree", "add", "--quiet", "-b", "ext", extWT)

	mainDir = testutil.PhysicalPath(t, mainDir)
	nestedWT = testutil.PhysicalPath(t, nestedWT)
	extWT = testutil.PhysicalPath(t, extWT)
	monoWT := filepath.Join(extWT, "packages", "app")
	throwaway := filepath.Join(mainDir, ".agent-layer", "working", "throwaway-copy")
	if err := os.MkdirAll(throwaway, 0o750); err != nil {
		t.Fatal(err)
	}

	// Sync Muse ownership receipts and command rules for main, nestedWT, extWT, monorepo subdir in extWT, and a throwaway dir.
	for _, ws := range []string{mainDir, nestedWT, extWT, monoWT, throwaway} {
		if err := os.MkdirAll(filepath.Join(ws, ".muse"), 0o750); err != nil {
			t.Fatal(err)
		}
		receiptBytes, err := json.Marshal(Receipt{GeneratedBy: "agent-layer", Directory: museDir, Root: ws})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".muse", "agent-layer-policy.json"), receiptBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SyncCommands(museDir, ws, []string{"git status"}); err != nil {
			t.Fatalf("SyncCommands(%s): %v", ws, err)
		}
	}

	inspection, err := Inspect(context.Background(), museDir, nestedWT)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if len(inspection.Orphans) != 0 {
		t.Fatalf("expected 0 orphans while all worktrees exist, got %+v", inspection.Orphans)
	}
	// ONLY throwaway should be flagged as nested — NOT nestedWT, extWT, or monoWT!
	if len(inspection.Nested) != 1 || inspection.Nested[0].Root != throwaway {
		t.Fatalf("expected only throwaway %q in Nested, got %+v", throwaway, inspection.Nested)
	}

	// Remove nestedWT via git worktree remove --force -> becomes orphan and gets pruned on next sync!
	runGitMuse(t, mainDir, "worktree", "remove", "--force", nestedWT)
	afterRemove, err := Inspect(context.Background(), museDir, mainDir)
	if err != nil {
		t.Fatalf("Inspect after removal: %v", err)
	}
	foundOrphan := false
	for _, o := range afterRemove.Orphans {
		if o.Root == nestedWT {
			foundOrphan = true
		}
	}
	if !foundOrphan {
		t.Fatalf("expected removed worktree %q in Orphans, got %+v", nestedWT, afterRemove.Orphans)
	}

	// Next Muse-enabled sync prunes orphaned rules automatically.
	if err := SyncEnabledCommands(museDir, mainDir, []string{"git status"}); err != nil {
		t.Fatalf("SyncEnabledCommands prune: %v", err)
	}
	afterPrune, err := Inspect(context.Background(), museDir, mainDir)
	if err != nil {
		t.Fatalf("Inspect after prune: %v", err)
	}
	for _, r := range afterPrune.Roots {
		if r.Root == nestedWT {
			t.Fatalf("removed worktree %q was not pruned from Muse policy", nestedWT)
		}
	}
}

func TestHandleMCP_LinkedWorktreeReadsMainConfigAndSessionGrants(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	runGitMuse(t, mainDir, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitMuse(t, mainDir, "add", "README.md")
	runGitMuse(t, mainDir, "commit", "--quiet", "-m", "init")

	cfg := `[approvals]
mode = "mcp"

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
[agents.muse]
enabled = true

[[mcp.servers]]
id = "project-srv"
enabled = true
transport = "stdio"
command = "echo"
`
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	wtDir := filepath.Join(base, "wt")
	runGitMuse(t, mainDir, "worktree", "add", "--quiet", "-b", "muse-mcp-wt", wtDir)
	mainDir = testutil.PhysicalPath(t, mainDir)
	wtDir = testutil.PhysicalPath(t, wtDir)

	// Record a session-scoped MCP grant in main (where dispatch stores grants).
	const sessionUUID = "11111111-1111-4111-8111-111111111111"
	if err := WriteSessionMCPGrant(mainDir, sessionUUID, []string{"ephemeral-srv"}); err != nil {
		t.Fatal(err)
	}

	checkAllow := func(tool, cwd string) bool {
		t.Helper()
		req := map[string]any{
			"hook_event_name": "PermissionRequest",
			"tool_name":       tool,
			"cwd":             cwd,
			"session_id":      sessionUUID,
		}
		raw, _ := json.Marshal(req)
		var out bytes.Buffer
		if err := HandleMCP(wtDir, bytes.NewReader(raw), &out); err != nil {
			t.Fatalf("HandleMCP(%s): %v", tool, err)
		}
		return strings.Contains(out.String(), `"behavior":"allow"`)
	}

	if !checkAllow("mcp__project_srv__read", wtDir) {
		t.Fatal("expected HandleMCP to allow project MCP server read from main config")
	}
	if !checkAllow("mcp__ephemeral_srv__call", wtDir) {
		t.Fatal("expected HandleMCP to allow session-scoped MCP grant stored in main")
	}
	if checkAllow("mcp__project_srv__read", mainDir) {
		t.Fatal("expected HandleMCP to deny request whose cwd is outside the worktree")
	}

	// Move main's .agent-layer aside and plant a permissive inactive branch copy
	// in the worktree (approvals.mode = "all"): HandleMCP MUST fail closed and
	// NEVER fall back to the worktree's branch config!
	permissiveBranchCfg := strings.Replace(cfg, `mode = "mcp"`, `mode = "all"`, 1)
	if err := os.MkdirAll(filepath.Join(wtDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".agent-layer", "config.toml"), []byte(permissiveBranchCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(mainDir, ".agent-layer"), filepath.Join(mainDir, ".agent-layer.disabled")); err != nil {
		t.Fatal(err)
	}
	req := map[string]any{
		"hook_event_name": "PermissionRequest",
		"tool_name":       "mcp__project_srv__read",
		"cwd":             wtDir,
		"session_id":      sessionUUID,
	}
	raw, _ := json.Marshal(req)
	var out bytes.Buffer
	if err := HandleMCP(wtDir, bytes.NewReader(raw), &out); err == nil {
		t.Fatalf("expected HandleMCP to fail when main .agent-layer is missing despite permissive worktree config; output=%q", out.String())
	}
	if strings.Contains(out.String(), `"behavior":"allow"`) {
		t.Fatalf("HandleMCP must never emit allow from inactive branch config: %q", out.String())
	}
}

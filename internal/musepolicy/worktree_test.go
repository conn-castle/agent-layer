package musepolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestInspect_LiveLinkedWorktreesRecognizedAndPrunedOnRemoval(t *testing.T) {
	base := t.TempDir()
	museDir := filepath.Join(base, "muse")
	if err := os.MkdirAll(museDir, 0o750); err != nil {
		t.Fatal(err)
	}
	museDir = testutil.PhysicalPath(t, museDir)
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	nestedWT := testutil.AddWorktree(t, mainDir, filepath.Join(mainDir, ".agent-layer", "worktrees", "wt-nested"), "nested")
	throwaway := filepath.Join(mainDir, ".agent-layer", "working", "throwaway")
	if err := os.MkdirAll(throwaway, 0o750); err != nil {
		t.Fatal(err)
	}

	for _, ws := range []string{mainDir, nestedWT, throwaway} {
		if err := os.MkdirAll(filepath.Join(ws, ".muse"), 0o750); err != nil {
			t.Fatal(err)
		}
		receiptBytes, _ := json.Marshal(Receipt{GeneratedBy: "agent-layer", Directory: museDir, Root: ws})
		if err := os.WriteFile(filepath.Join(ws, ".muse", "agent-layer-policy.json"), receiptBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SyncCommands(museDir, ws, []string{"git status"}); err != nil {
			t.Fatalf("SyncCommands(%s): %v", ws, err)
		}
	}

	insp, err := Inspect(context.Background(), museDir, nestedWT)
	if err != nil {
		t.Fatal(err)
	}
	if len(insp.Orphans) != 0 || len(insp.Nested) != 1 || insp.Nested[0].Root != throwaway {
		t.Fatalf("expected only throwaway in Nested, got orphans=%+v nested=%+v", insp.Orphans, insp.Nested)
	}

	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", nestedWT)
	if err := SyncEnabledCommands(museDir, mainDir, []string{"git status"}); err != nil {
		t.Fatal(err)
	}
	afterPrune, err := Inspect(context.Background(), museDir, mainDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range afterPrune.Roots {
		if r.Root == nestedWT {
			t.Fatalf("removed worktree %q was not pruned", nestedWT)
		}
	}
}

func TestHandleMCP_LinkedWorktreeReadsMainConfigAndSessionGrants(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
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
	wtDir := testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "muse-mcp")

	const sid = "11111111-1111-4111-8111-111111111111"
	if err := WriteSessionMCPGrant(mainDir, sid, []string{"ephemeral-srv"}); err != nil {
		t.Fatal(err)
	}
	checkAllow := func(tool, cwd string) bool {
		raw, _ := json.Marshal(map[string]any{"hook_event_name": "PermissionRequest", "tool_name": tool, "cwd": cwd, "session_id": sid})
		var out bytes.Buffer
		if err := HandleMCP(wtDir, bytes.NewReader(raw), &out); err != nil {
			t.Fatalf("HandleMCP(%s): %v", tool, err)
		}
		return strings.Contains(out.String(), `"behavior":"allow"`)
	}
	if !checkAllow("mcp__project_srv__read", wtDir) || !checkAllow("mcp__ephemeral_srv__call", wtDir) || checkAllow("mcp__project_srv__read", mainDir) {
		t.Fatal("unexpected HandleMCP allow/deny results for linked worktree")
	}
}

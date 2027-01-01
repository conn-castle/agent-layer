package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestRootedMCPWorkspace(t *testing.T) {
	base := t.TempDir()
	root := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	wtA := testutil.AddWorktree(t, root, filepath.Join(base, "wt-a"), "branch-a")
	wtB := testutil.AddWorktree(t, root, filepath.Join(base, "wt-b"), "branch-b")
	subdir, spaced, wtASub, wtBSub, agyHome := filepath.Join(root, "nested"), filepath.Join(root, "nested "), filepath.Join(wtA, "sub"), filepath.Join(wtB, "sub"), filepath.Join(root, ".agy")
	for _, d := range []string{subdir, spaced, wtASub, wtBSub, agyHome} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	outside := t.TempDir()

	deps := defaultCLIDeps()
	for _, tc := range []struct {
		name, fbWS, fbWD, envWS, mcpWD, wantWS, wantWD string
		fbLinked, sharedHome                           bool
	}{
		{"same-project", root, root, "", subdir, root, subdir, false, false},
		{"outside", root, root, "", outside, root, root, false, false},
		{"relative", root, root, "", "relative", root, root, false, false},
		{"spaced", root, root, "", spaced, root, spaced, false, false},
		{"shared-env-over-main", root, root, wtA, root, wtA, wtA, false, true},
		{"shared-env-refines-sub", root, root, wtA, wtASub, wtA, wtASub, false, true},
		{"shared-provider-home-neutral", root, root, wtA, agyHome, wtA, wtA, false, true},
		{"shared-cwd-fallback", root, root, "", wtBSub, wtB, wtBSub, false, true},
		{"main-local-overrides-stale-env", root, root, wtA, subdir, root, subdir, false, false},
		{"wt-local-ignores-other-env", wtB, wtB, wtA, wtBSub, wtB, wtBSub, true, false},
		{"wt-local-neutral-cwd", wtB, wtB, root, outside, wtB, wtB, true, false},
	} {
		ws, wd, err := rootedMCPWorkspace(deps, root, tc.fbWS, tc.fbWD, tc.fbLinked, tc.sharedHome, tc.envWS, tc.mcpWD)
		if err != nil || ws != tc.wantWS || wd != tc.wantWD {
			t.Fatalf("%s: got (%q, %q, %v), want (%q, %q, nil)", tc.name, ws, wd, err, tc.wantWS, tc.wantWD)
		}
	}

	for _, home := range []string{".agy", ".codex", ".grok-config", ".claude-config", ".muse-data", ".muse-data/muse/sessions"} {
		dir := filepath.Join(root, home)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for _, sharedHome := range []bool{false, true} {
			if ws, wd, err := rootedMCPWorkspace(deps, root, root, root, false, sharedHome, "", dir); err != nil || ws != root || wd != root {
				t.Fatalf("%s sharedHome=%t: got (%q, %q, %v), want fallback %q", home, sharedHome, ws, wd, err, root)
			}
		}
	}

	brokenWT := t.TempDir()
	if err := os.WriteFile(filepath.Join(brokenWT, ".git"), []byte("gitdir: /nonexistent/.git/worktrees/broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rootedMCPWorkspace(deps, root, root, root, false, true, brokenWT, outside); err == nil {
		t.Fatal("expected fail-closed error on malformed linked-worktree metadata")
	}
}

func TestDispatchHelpWiresAsyncSurface(t *testing.T) {
	cmd := newDispatchCmd(defaultCLIDeps())
	cmd.SetArgs([]string{"--help"})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("help error: %v", err)
	}
	if !strings.Contains(stdout.String(), messages.DispatchLong) {
		t.Fatalf("expected DispatchLong in help")
	}
	for _, name := range []string{"options", "quota", "reserve", "start", "wait", "continue", "fork", "steer", "cancel", "inspect", "output"} {
		child, _, err := cmd.Find([]string{name})
		if err != nil || child == cmd || child.Name() != name {
			t.Fatalf("dispatch subcommand %q not wired: child=%v err=%v", name, child, err)
		}
	}
	for _, removed := range []string{"fanout", "resume", "history", "list", "delete"} {
		if child, _, err := cmd.Find([]string{removed}); err == nil && child != cmd {
			t.Fatalf("removed dispatch subcommand %q remains public", removed)
		}
	}
}

// TestDispatchMCPServerIsWiredButHidden proves the stdio entry point exists for
// generated MCP client configuration while staying out of the documented five
// command public surface an agent reads from `al dispatch --help`.
func TestDispatchMCPServerIsWiredButHidden(t *testing.T) {
	cmd := newDispatchCmd(defaultCLIDeps())
	child, _, err := cmd.Find([]string{dispatchMCPServerCommand})
	if err != nil || child == cmd || child.Name() != dispatchMCPServerCommand {
		t.Fatalf("mcp-server not wired: child=%v err=%v", child, err)
	}
	if !child.Hidden {
		t.Fatal("mcp-server must stay hidden from the public dispatch surface")
	}
	cmd.SetArgs([]string{"--help"})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("help error: %v", err)
	}
	if strings.Contains(stdout.String(), dispatchMCPServerCommand) {
		t.Fatalf("mcp-server leaked into dispatch help:\n%s", stdout.String())
	}
}

func TestDispatchStartMaxDepthFlagValidation(t *testing.T) {
	newReservationTestRepo(t, "")
	t.Setenv(clients.EnvDispatchActive, "0")
	t.Setenv(clients.EnvDispatchMaxDepth, "")

	cmd := newDispatchCmd(defaultCLIDeps())
	startCmd, _, err := cmd.Find([]string{"start"})
	if err != nil {
		t.Fatal(err)
	}
	if startCmd.Flags().Lookup("max-depth") == nil {
		t.Fatal("start --max-depth flag missing")
	}

	for _, arg := range []string{"0", "-1", "bogus", ""} {
		t.Run("max_depth="+arg, func(t *testing.T) {
			_, stderr, code := runDispatchCLI(t, "start", "--agent", "codex", "--max-depth="+arg, "--prompt", "Review")
			if code != agentdispatch.ExitUsage {
				t.Fatalf("exit code = %d, want %d (stderr: %q)", code, agentdispatch.ExitUsage, stderr)
			}
		})
	}
}

func TestDispatchSandboxFlagValidation(t *testing.T) {
	newReservationTestRepo(t, "")
	t.Setenv(clients.EnvDispatchActive, "0")
	for _, tc := range []struct {
		args []string
		want string
	}{
		// An explicitly empty value (such as an unset shell variable) never falls back to host.
		{[]string{"start", "--agent", "codex", "--sandbox=", "--prompt", "Review"}, "--sandbox cannot be empty"},
		{[]string{"continue", "missing", "--sandbox=", "--prompt", "Review"}, "--sandbox cannot be empty"},
		{[]string{"fork", "missing", "--sandbox=", "--prompt", "Review"}, "--sandbox cannot be empty"},
		{[]string{"start", "--agent", "codex", "--sandbox=vm", "--prompt", "Review"}, `invalid sandbox "vm"`},
		{[]string{"fork", "missing", "--sandbox=vm", "--prompt", "Review"}, `invalid sandbox "vm"`},
	} {
		_, stderr, code := runDispatchCLI(t, tc.args...)
		if code != agentdispatch.ExitUsage || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: exit code = %d, stderr = %q, want usage error %q", tc.args, code, stderr, tc.want)
		}
	}
}

func TestDispatchCLIBlocksMutatingOpsAtCapAndAllowsReadOnly(t *testing.T) {
	newReservationTestRepo(t, "")
	t.Setenv(clients.EnvDispatchActive, "0")
	t.Setenv(clients.EnvDispatchMaxDepth, "")
	t.Setenv("AL_NO_NETWORK", "1")

	// Reserve one unstarted handle at depth 0 so inspect/wait/cancel/start --reservation have a real target.
	reserved, stderr, code := runDispatchCLI(t, "reserve")
	if code != 0 || reserved.Handle == "" || reserved.InvocationID == "" {
		t.Fatalf("setup reserve failed: code=%d res=%+v stderr=%q", code, reserved, stderr)
	}

	// Switch to at-cap worker environment.
	t.Setenv(clients.EnvDispatchActive, "1")
	t.Setenv(clients.EnvDispatchMaxDepth, "1")

	mutating := [][]string{
		{"reserve"},
		{"reserve", "--continue", reserved.Handle},
		{"start", "--agent", "codex", "--prompt", "Blocked"},
		{"start", "--agent", "codex", "--reservation", reserved.Handle, "--prompt", "Blocked"},
		{"continue", reserved.Handle, "--prompt", "Blocked"},
		{"fork", reserved.Handle, "--prompt", "Blocked"},
		{"continue", "--reservation", reserved.InvocationID, "--prompt", "Blocked"},
		{"steer", reserved.Handle, "--prompt", "Blocked"},
		{"cancel", reserved.Handle},
	}
	for _, args := range mutating {
		t.Run("blocked_"+strings.Join(args[:min(2, len(args))], "_"), func(t *testing.T) {
			_, stderr, code := runDispatchCLI(t, args...)
			if code != agentdispatch.ExitNested {
				t.Fatalf("al dispatch %v: exit code = %d, want %d (stderr: %q)", args, code, agentdispatch.ExitNested, stderr)
			}
			if !strings.Contains(stderr, "nested dispatch is blocked") {
				t.Fatalf("al dispatch %v: stderr = %q, want depth-cap message", args, stderr)
			}
		})
	}

	// Read-only operations remain allowed at cap (never ExitNested).
	inspected, stderr, code := runDispatchCLI(t, "inspect", reserved.Handle)
	if code != 0 || inspected.State != "reserved" {
		t.Fatalf("inspect at cap failed: code=%d state=%q stderr=%q", code, inspected.State, stderr)
	}
	_, stderr, code = runDispatchCLI(t, "options")
	if code != 0 {
		t.Fatalf("options at cap failed: code=%d stderr=%q", code, stderr)
	}
	_, stderr, code = runDispatchCLI(t, "output", reserved.InvocationID, "--artifact", "events")
	if code == agentdispatch.ExitNested {
		t.Fatalf("output at cap was unexpectedly blocked with ExitNested: stderr=%q", stderr)
	}
	_, stderr, code = runDispatchCLI(t, "quota")
	if code == agentdispatch.ExitNested {
		t.Fatalf("quota at cap was unexpectedly blocked with ExitNested: stderr=%q", stderr)
	}
}

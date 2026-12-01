package herdr

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func runGitHerdR(t *testing.T, dir string, args ...string) {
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

func TestCaptureAndHandleExternalLinkedWorktreeWithRelativeSocket(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer", "state", "runs", "run-1"), 0o750); err != nil {
		t.Fatal(err)
	}
	runGitHerdR(t, mainDir, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitHerdR(t, mainDir, "add", "README.md")
	runGitHerdR(t, mainDir, "commit", "--quiet", "-m", "init")

	extWT := filepath.Join(base, "external-wt")
	runGitHerdR(t, mainDir, "worktree", "add", "--quiet", "-b", "herdr-wt", extWT)
	mainDir = testutil.PhysicalPath(t, mainDir)
	extWT = testutil.PhysicalPath(t, extWT)

	// Start fake HerdR listener on a relative socket path inside the EXTERNAL worktree.
	_, reports, done := fakeHerdR(t, fakeHerdROptions{
		workingDir: extWT,
		socketPath: "session/herdr.sock",
	})

	t.Chdir(extWT)
	runDir := filepath.Join(mainDir, ".agent-layer", "state", "runs", "run-1")
	env := []string{
		EnvEnabled + "=1",
		EnvSocketPath + "=session/herdr.sock",
		EnvPaneID + "=w1:p1",
		"CODEX_HOME=" + filepath.Join(mainDir, ".codex"),
	}
	if err := CaptureLaunchForWorkspace(mainDir, extWT, runDir, env, providerMuse); err != nil {
		t.Fatalf("CaptureLaunchForWorkspace: %v", err)
	}

	// Record MUST live in main's run directory, NEVER in the worktree.
	entries, err := os.ReadDir(runDir)
	if err != nil {
		t.Fatal(err)
	}
	foundRecord := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), launchContextPrefix) {
			foundRecord = true
		}
	}
	if !foundRecord {
		t.Fatalf("expected herdr launch context record in %s, got %v", runDir, entries)
	}
	if _, err := os.Stat(filepath.Join(extWT, ".agent-layer", "state")); !os.IsNotExist(err) {
		t.Fatal("worktree must not contain .agent-layer/state")
	}

	// Switch cwd away from extWT before calling HandleForRoot to prove it resolves
	// the relative socket via the captured external worktree launch context.
	t.Chdir(mainDir)
	var stdout, stderr bytes.Buffer
	payload := `{"hook_event_name":"SessionStart","session_id":"wt-session-123"}`
	if err := HandleForRoot(providerMuse, mainDir, strings.NewReader(payload), &stdout, &stderr, env); err != nil {
		t.Fatalf("HandleForRoot failed: %v (stderr=%s)", err, stderr.String())
	}
	waitFakeHerdR(t, done)
	select {
	case req := <-reports:
		params, _ := req["params"].(map[string]any)
		if got := stringValue(params["agent_session_id"]); got != "wt-session-123" {
			t.Fatalf("reported agent_session_id = %q, want wt-session-123", got)
		}
	default:
		t.Fatal("fakeHerdR ended before report")
	}

	// Per-record Codex terminal_title check: disable title in extWT only, keep enabled in main.
	if err := os.MkdirAll(filepath.Join(mainDir, ".codex"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".codex", "config.toml"), []byte("[tui]\nterminal_title = [\"project\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(extWT, ".codex"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extWT, ".codex", "config.toml"), []byte("[tui]\nterminal_title = []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mainRec := launchContext{ProjectRoot: mainDir, WorkspaceRoot: mainDir, LaunchCWD: mainDir}
	wtRec := launchContext{ProjectRoot: mainDir, WorkspaceRoot: extWT, LaunchCWD: extWT}
	mainDisabled, err := codexLaunchTitleDisabled(mainDir, mainRec)
	if err != nil {
		t.Fatalf("codexLaunchTitleDisabled(main): %v", err)
	}
	if mainDisabled {
		t.Fatal("expected main launch record to keep terminal_title enabled")
	}
	wtDisabled, err := codexLaunchTitleDisabled(mainDir, wtRec)
	if err != nil {
		t.Fatalf("codexLaunchTitleDisabled(wt): %v", err)
	}
	if !wtDisabled {
		t.Fatal("expected worktree launch record to observe terminal_title = [] from worktree .codex/config.toml")
	}
}

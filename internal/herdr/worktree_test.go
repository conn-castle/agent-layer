package herdr

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestCaptureAndHandleExternalLinkedWorktree(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	runDir := filepath.Join(mainDir, ".agent-layer", "state", "runs", "run-1")
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		t.Fatal(err)
	}
	extWT := testutil.AddWorktree(t, mainDir, filepath.Join(base, "ext-wt"), "herdr-wt")

	_, reports, done := fakeHerdR(t, fakeHerdROptions{workingDir: extWT, socketPath: "session/herdr.sock"})
	t.Chdir(extWT)
	env := []string{EnvEnabled + "=1", EnvSocketPath + "=session/herdr.sock", EnvPaneID + "=w1:p1"}
	if err := CaptureLaunchForWorkspace(mainDir, extWT, runDir, env, providerMuse); err != nil {
		t.Fatalf("CaptureLaunchForWorkspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(extWT, ".agent-layer", "state")); !os.IsNotExist(err) {
		t.Fatal("worktree must not contain .agent-layer/state")
	}

	// Switch cwd away from extWT; HandleForRoot still resolves relative socket from captured context.
	t.Chdir(mainDir)
	var stdout, stderr bytes.Buffer
	if err := HandleForRoot(providerMuse, mainDir, strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"wt-sess"}`), &stdout, &stderr, env); err != nil {
		t.Fatalf("HandleForRoot: %v (stderr=%s)", err, stderr.String())
	}
	waitFakeHerdR(t, done)
	req := <-reports
	if params, _ := req["params"].(map[string]any); stringValue(params["agent_session_id"]) != "wt-sess" {
		t.Fatalf("unexpected report params: %+v", params)
	}

	// Per-record Codex terminal_title check reads worktree .codex/config.toml.
	for path, content := range map[string]string{
		filepath.Join(mainDir, ".codex", "config.toml"): "[tui]\nterminal_title = [\"project\"]\n",
		filepath.Join(extWT, ".codex", "config.toml"):   "[tui]\nterminal_title = []\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if disabled, err := codexLaunchTitleDisabled(mainDir, launchContext{ProjectRoot: mainDir, WorkspaceRoot: mainDir}); err != nil || disabled {
		t.Fatalf("main codexLaunchTitleDisabled = (%t, %v), want (false, nil)", disabled, err)
	}
	if disabled, err := codexLaunchTitleDisabled(mainDir, launchContext{ProjectRoot: mainDir, WorkspaceRoot: extWT}); err != nil || !disabled {
		t.Fatalf("wt codexLaunchTitleDisabled = (%t, %v), want (true, nil)", disabled, err)
	}
}

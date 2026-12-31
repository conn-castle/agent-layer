package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestLaunchCapturesAbsoluteEffectiveHome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(root)
	outside := t.TempDir()
	physicalOutside := testutil.PhysicalPath(t, outside)
	if err := os.Mkdir(filepath.Join(outside, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "child"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "claude")
	t.Setenv("PATH", binDir)
	call, execFn := testutil.ExecRecorder(t, nil)
	runDir := filepath.Join(root, ".agent-layer", "tmp", "runs", "fixture")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{"CLAUDE_CONFIG_DIR=link/../relative-home", "CLAUDE_CONFIG_DIR=" + filepath.Join(t.TempDir(), "second-home"), herdr.EnvEnabled + "=1", herdr.EnvSocketPath + "=/fixture/socket", herdr.EnvPaneID + "=w1:p1"}
	enabled := true
	cfg := &config.ProjectConfig{Root: root}
	cfg.Config.Agents.Claude = config.ClaudeConfig{LocalConfigDir: &enabled}
	if err := launchWithDeps(cfg, &run.Info{Dir: runDir}, env, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range call.Env {
		if strings.HasPrefix(entry, "CLAUDE_CONFIG_DIR=") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("exec received %d provider home entries: %v", count, call.Env)
	}
	if got, _ := clients.GetEnv(call.Env, "CLAUDE_CONFIG_DIR"); !call.Called || got != filepath.Join(physicalOutside, "relative-home") {
		t.Fatalf("child home %q", got)
	}
	paths, err := filepath.Glob(filepath.Join(runDir, "herdr-launch-*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("records=%v err=%v", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		ProviderHome string `json:"provider_home"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.ProviderHome != filepath.Join(physicalOutside, "relative-home") {
		t.Fatalf("captured home %q", record.ProviderHome)
	}
}

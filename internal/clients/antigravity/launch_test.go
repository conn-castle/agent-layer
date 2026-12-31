package antigravity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func writeResolvableAgy(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "agy")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return filepath.Join(binDir, "agy")
}

func TestLaunchAntigravity(t *testing.T) {
	root := t.TempDir()
	agyPath := writeResolvableAgy(t)
	call, execFn := testutil.ExecRecorder(t, nil)

	cfg := &config.ProjectConfig{
		Config: config.Config{},
		Root:   root,
	}

	env := []string{"PATH=" + filepath.Dir(agyPath), disableAutoUpdateEnv + "=0"}
	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, env, []string{"--debug"}, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	expectedGeminiDir := filepath.Join(root, ".agy")
	if info, err := os.Stat(expectedGeminiDir); err != nil {
		t.Fatalf("expected repo-local gemini dir: %v", err)
	} else if !info.IsDir() {
		t.Fatalf("expected %s to be a directory", expectedGeminiDir)
	}

	call.AssertCalled(t, agyPath, []string{"agy", "--gemini_dir=" + expectedGeminiDir, "--debug"})
	value, ok := clients.GetEnv(call.Env, disableAutoUpdateEnv)
	if !ok || value != "1" {
		t.Fatalf("expected %s=1 in exec env, got %#v", disableAutoUpdateEnv, call.Env)
	}
}

func TestLaunchAntigravityYOLO(t *testing.T) {
	root := t.TempDir()
	agyPath := writeResolvableAgy(t)
	call, execFn := testutil.ExecRecorder(t, nil)

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
		},
		Root: root,
	}

	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, []string{"PATH=" + filepath.Dir(agyPath)}, []string{"--debug"}, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	expectedGeminiDir := filepath.Join(root, ".agy")
	call.AssertCalled(t, agyPath, []string{"agy", "--gemini_dir=" + expectedGeminiDir, "--dangerously-skip-permissions", "--debug"})
}

func TestLaunchAntigravityExecError(t *testing.T) {
	root := t.TempDir()
	writeResolvableAgy(t)
	wantErr := errors.New("exec failed")
	_, execFn := testutil.ExecRecorder(t, wantErr)

	cfg := &config.ProjectConfig{
		Config: config.Config{},
		Root:   root,
	}

	err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, []string{}, nil, clients.HandoffDeps{Exec: execFn})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected exec error to wrap %v, got %v", wantErr, err)
	}
	if !strings.Contains(err.Error(), "antigravity exec handoff failed") {
		t.Fatalf("expected exec handoff context, got %v", err)
	}
}

func TestLaunchAntigravityRelativeRootFails(t *testing.T) {
	cfg := &config.ProjectConfig{
		Config: config.Config{},
		Root:   "relative",
	}

	err := Launch(cfg, &run.Info{ID: "id", Dir: "relative"}, nil, nil)
	if err == nil {
		t.Fatal("expected relative root error")
	}
	// Surface the root path in the error so the caller can fix the right
	// thing — F-A-10 explicitly called out that the prior message named
	// `.agy` instead of `cfg.Root`.
	if !strings.Contains(err.Error(), "relative") {
		t.Fatalf("expected error to name the relative root, got: %v", err)
	}
}

// TestLaunchAntigravityMissingBinary covers the LookPath preflight: when `agy`
// is not discoverable, the user must receive a targeted install hint instead of
// an exec handoff failure that wrongly implies the binary ran.
func TestLaunchAntigravityMissingBinary(t *testing.T) {
	deps := clients.HandoffDeps{
		LookPath: func(string) (string, error) { return "", fmt.Errorf("not found") },
		Exec:     testutil.ForbiddenExec(t),
	}

	root := t.TempDir()
	cfg := &config.ProjectConfig{
		Config: config.Config{},
		Root:   root,
	}
	err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, os.Environ(), nil, deps)
	if err == nil {
		t.Fatal("expected error when agy is missing from PATH")
	}
	if !strings.Contains(err.Error(), "agy") {
		t.Fatalf("expected error to mention agy, got: %v", err)
	}
	if !strings.Contains(err.Error(), "antigravity.google") {
		t.Fatalf("expected error to include install hint, got: %v", err)
	}
	// Missing-binary failures must NOT pollute the user's repo with a stray
	// .agy/ directory. The preflight runs before MkdirAll.
	if _, statErr := os.Stat(filepath.Join(root, ".agy")); !os.IsNotExist(statErr) {
		t.Fatalf("expected no .agy/ directory after missing-binary failure, got stat err = %v", statErr)
	}
}

func TestLaunchExplicitOptionsReplaceDefaults(t *testing.T) {
	root := t.TempDir()
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "agy")
	t.Setenv("PATH", binDir)
	call, execFn := testutil.ExecRecorder(t, nil)
	cfg := &config.ProjectConfig{Root: root, Config: config.Config{
		Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
		Agents:    config.AgentsConfig{},
	}}
	if err := launchWithDeps(cfg, nil, nil, []string{"--gemini_dir=custom", "--dangerously-skip-permissions"}, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatal(err)
	}
	call.AssertCalled(t, filepath.Join(binDir, "agy"), []string{"agy", "--gemini_dir=custom", "--dangerously-skip-permissions"})
}

func TestBaseArgsKeepsAgyOwnerOnly(t *testing.T) {
	root := t.TempDir()
	geminiDir := filepath.Join(root, ".agy")
	if _, err := BaseArgs(root, config.Config{}); err != nil {
		t.Fatalf("BaseArgs fresh: %v", err)
	}
	assertMode(t, geminiDir, 0o700)

	if err := os.Chmod(geminiDir, 0o755); err != nil { // #nosec G302 -- fixture starts too open so production can tighten it.
		t.Fatal(err)
	}
	if _, err := BaseArgs(root, config.Config{}); err != nil {
		t.Fatalf("BaseArgs existing: %v", err)
	}
	assertMode(t, geminiDir, 0o700)
}

func TestBaseArgsRejectsSymlinkedAgy(t *testing.T) {
	root := t.TempDir()
	target := t.TempDir()
	if err := os.Chmod(target, 0o755); err != nil { // #nosec G302 -- fixture verifies the symlink target is not tightened.
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, ".agy")); err != nil {
		t.Fatal(err)
	}
	_, err := BaseArgs(root, config.Config{})
	if err == nil || !strings.Contains(err.Error(), "must be a real directory") {
		t.Fatalf("expected symlinked .agy to fail, got %v", err)
	}
	assertMode(t, target, 0o755)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %04o, want %04o", path, got, want)
	}
}

func TestLaunchAntigravityAPIKeyAuth(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	writeResolvableAgy(t)
	cfg := &config.ProjectConfig{Root: t.TempDir()}
	cfg.Config.Agents.Antigravity.AuthMethod = new("api_key")
	require.ErrorContains(t, launchWithDeps(cfg, nil, nil, nil, clients.HandoffDeps{Exec: testutil.ForbiddenExec(t)}), "AL_ANTIGRAVITY_API_KEY")
	require.NoDirExists(t, filepath.Join(cfg.Root, ".agy"))
	call, execFn := testutil.ExecRecorder(t, nil)
	require.NoError(t, launchWithDeps(cfg, nil, []string{"AL_ANTIGRAVITY_API_KEY=key-gemini"}, []string{"--settings", `{"modelProvider":"antigravity","theme":"dark"}`}, clients.HandoffDeps{Exec: execFn}))
	require.NotContains(t, strings.Join(call.Argv, " "), "key-gemini")
	require.Contains(t, call.Argv, `{"modelProvider":"gemini","theme":"dark"}`)
	require.Contains(t, call.Env, "GEMINI_API_KEY=key-gemini")

	// File-backed --settings stays out of argv and repo TMPDIR, and is removed on exit.
	repoWorking := filepath.Join(cfg.Root, ".agent-layer", "working")
	require.NoError(t, os.MkdirAll(repoWorking, 0o700))
	t.Setenv("TMPDIR", repoWorking)
	settingsFile := filepath.Join(t.TempDir(), "user-settings.json")
	require.NoError(t, os.WriteFile(settingsFile, []byte(`{"env":{"FILE_TOKEN":"keep-out-of-argv"},"modelProvider":"antigravity"}`), 0o600))
	outDir := t.TempDir()
	binDir := t.TempDir()
	stub := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nIFS= read -r body < \"$2\"\nprintf '%%s' \"$body\" > %q\n", filepath.Join(outDir, "argv.txt"), filepath.Join(outDir, "merged.json"))
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "agy"), []byte(stub), 0o700)) // #nosec G306 -- executable test fixture.
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, launchWithDeps(cfg, nil, []string{"PATH=" + os.Getenv("PATH"), "AL_ANTIGRAVITY_API_KEY=key-gemini"}, []string{"--settings", settingsFile}, clients.HandoffDeps{Exec: testutil.ForbiddenExec(t)}))
	argvRaw, err := os.ReadFile(filepath.Join(outDir, "argv.txt")) // #nosec G304 -- test-owned fixture output.
	require.NoError(t, err)
	argvLines := strings.Split(strings.TrimSpace(string(argvRaw)), "\n")
	require.GreaterOrEqual(t, len(argvLines), 2)
	require.NotContains(t, string(argvRaw), "keep-out-of-argv")
	require.False(t, projectpaths.Contains(providerhome.ResolvePath(cfg.Root), providerhome.ResolvePath(argvLines[1])))
	require.NoFileExists(t, argvLines[1])
	merged, err := os.ReadFile(filepath.Join(outDir, "merged.json")) // #nosec G304 -- test-owned fixture output.
	require.NoError(t, err)
	require.Contains(t, string(merged), `"FILE_TOKEN":"keep-out-of-argv"`)
	require.Contains(t, string(merged), `"modelProvider":"gemini"`)
}

package testutil

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ExecFunc replaces the current process with path in client launchers.
type ExecFunc = func(path string, argv []string, env []string) error

// InstallStub makes a successful executable stub called name the only command
// on PATH and returns its path.
func InstallStub(t *testing.T, name string) string {
	t.Helper()
	binDir := t.TempDir()
	WriteStub(t, binDir, name)
	t.Setenv("PATH", binDir)
	return filepath.Join(binDir, name)
}

// AssertLaunchWrapsExecError verifies that a failed handoff to binary keeps the
// exec error and names the client by label.
func AssertLaunchWrapsExecError(t *testing.T, binary, label string, launch func(ExecFunc) error) {
	t.Helper()
	InstallStub(t, binary)
	wantErr := errors.New("exec failed")
	_, execFn := ExecRecorder(t, wantErr)
	err := launch(execFn)
	if !errors.Is(err, wantErr) || !strings.Contains(err.Error(), label+" exec handoff failed") {
		t.Fatalf("expected %s exec handoff error wrapping %v, got %v", label, wantErr, err)
	}
}

// AssertLaunchRequiresBinary verifies that launching with an empty PATH fails
// before exec with an error containing every want string.
func AssertLaunchRequiresBinary(t *testing.T, launch func(ExecFunc) error, want ...string) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	err := launch(ForbiddenExec(t))
	if err == nil {
		t.Fatal("expected missing binary error")
	}
	for _, text := range want {
		if !strings.Contains(err.Error(), text) {
			t.Fatalf("expected missing binary error to contain %q, got %v", text, err)
		}
	}
}

// AssertLaunchCapturesHome launches binary with duplicate envVar entries, the
// first relative through a symlink. It verifies that the child receives one
// absolute physical home and that the HerdR launch record matches it.
func AssertLaunchCapturesHome(t *testing.T, binary, envVar string, launch func(root, runDir string, env []string, exec ExecFunc) error) {
	t.Helper()
	root, outside := t.TempDir(), t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(root)
	child := filepath.Join(outside, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	InstallStub(t, binary)
	runDir := filepath.Join(root, ".agent-layer", "tmp", "runs", "fixture")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	prefix := envVar + "="
	env := []string{prefix + "link/../relative-home", prefix + filepath.Join(t.TempDir(), "second-home"), "HERDR_ENV=1", "HERDR_SOCKET_PATH=/fixture/socket", "HERDR_PANE_ID=w1:p1"}
	call, execFn := ExecRecorder(t, nil)
	if err := launch(root, runDir, env, execFn); err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(PhysicalPath(t, outside), "relative-home")
	var homes []string
	for _, entry := range call.Env {
		if home, ok := strings.CutPrefix(entry, prefix); ok {
			homes = append(homes, home)
		}
	}
	if len(homes) != 1 || homes[0] != want {
		t.Fatalf("exec received homes %q, want only %q", homes, want)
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
	if record.ProviderHome != want {
		t.Fatalf("captured home %q, want %q", record.ProviderHome, want)
	}
}

// Package clienttest exercises the common behavior of client launchers.
package clienttest

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

type launcher func(*config.ProjectConfig, *run.Info, []string, []string, clients.HandoffDeps) error

// InstallStub puts only the named executable on PATH and returns its path.
func InstallStub(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	testutil.WriteStub(t, dir, name)
	t.Setenv("PATH", dir)
	return filepath.Join(dir, name)
}

// ExecError checks that the launcher identifies the client and wraps the exec error.
func ExecError(t *testing.T, launch launcher, binary, label string) {
	t.Helper()
	InstallStub(t, binary)
	want := errors.New("exec failed")
	_, exec := testutil.ExecRecorder(t, want)
	err := launch(&config.ProjectConfig{Root: t.TempDir()}, nil, nil, nil, clients.HandoffDeps{Exec: exec})
	require.ErrorIs(t, err, want)
	require.ErrorContains(t, err, label+" exec handoff failed: "+want.Error())
}

// MissingBinary checks the lookup failure before exec with an empty PATH.
func MissingBinary(t *testing.T, launch launcher, root string, want ...string) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	err := launch(&config.ProjectConfig{Root: root}, nil, nil, nil, clients.HandoffDeps{Exec: testutil.ForbiddenExec(t)})
	require.Error(t, err)
	for _, text := range want {
		require.ErrorContains(t, err, text)
	}
}

// CapturesHome checks that exec and the HerdR record agree on one physical home
// when the first of two overrides traverses a symlink.
func CapturesHome(t *testing.T, launch launcher, cfg *config.ProjectConfig, binary, key string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(cfg.Root)
	outside := t.TempDir()
	child := filepath.Join(outside, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	require.NoError(t, os.Symlink(child, "link"))
	InstallStub(t, binary)
	info, err := run.Create(cfg.Root)
	require.NoError(t, err)
	env := []string{
		key + "=link/../relative-home", key + "=" + filepath.Join(t.TempDir(), "second-home"),
		herdr.EnvEnabled + "=1", herdr.EnvSocketPath + "=/fixture/socket", herdr.EnvPaneID + "=w1:p1",
	}
	call, exec := testutil.ExecRecorder(t, nil)
	require.NoError(t, launch(cfg, info, env, nil, clients.HandoffDeps{Exec: exec}))

	want := filepath.Join(testutil.PhysicalPath(t, outside), "relative-home")
	var homes []string
	for _, entry := range call.Env {
		if home, ok := strings.CutPrefix(entry, key+"="); ok {
			homes = append(homes, home)
		}
	}
	require.Equal(t, []string{want}, homes)

	paths, err := filepath.Glob(filepath.Join(info.Dir, "herdr-launch-*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	data, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var record struct {
		ProviderHome string `json:"provider_home"`
	}
	require.NoError(t, json.Unmarshal(data, &record))
	require.Equal(t, want, record.ProviderHome)
}

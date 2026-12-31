package mcpprocs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func requireFenced(t *testing.T, dir string) {
	t.Helper()
	require.ErrorIs(t, Register(dir, func() (Process, error) {
		t.Error("claimed a process after shutdown")
		return Process{}, nil
	}), ErrClosed)
}

func TestRegistrationAndShutdown(t *testing.T) {
	dir := t.TempDir()
	requireFenced(t, dir)
	require.NoError(t, Activate(dir))
	first := Process{Server: "a", PID: 42, ProcessGroupID: 42, ProcessStartIdentity: "first"}
	second := Process{Server: "b", PID: 43, ProcessGroupID: 43, ProcessStartIdentity: "second"}
	require.NoError(t, Register(dir, func() (Process, error) { return first, nil }))
	got, err := TrySnapshot(dir, false)
	require.NoError(t, err)
	require.Equal(t, []Process{first}, got)

	require.NoError(t, Register(dir, func() (Process, error) {
		_, err := TrySnapshot(dir, true)
		require.Error(t, err, "registration in progress")
		return second, nil
	}))
	got, err = Close(dir)
	require.NoError(t, err)
	require.Equal(t, []Process{first, second}, got)
	requireFenced(t, dir)
	// Cleanup can delete the fence before the rest of the directory.
	require.NoError(t, os.Remove(filepath.Join(dir, closedFile)))
	requireFenced(t, dir)

	got, err = Close(filepath.Join(dir, "missing"))
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestSnapshotFencesEvenUnreadableLists(t *testing.T) {
	for _, list := range []string{`{"processes":[`, `{"processes":[]}{}`, `null`, `{}`, `{"processes":null}`, "dangling link"} {
		dir := t.TempDir()
		require.NoError(t, Activate(dir))
		path := filepath.Join(dir, listFile)
		if list == "dangling link" {
			require.NoError(t, os.Symlink("missing", path))
		} else {
			require.NoError(t, os.WriteFile(path, []byte(list), 0o600))
		}
		_, err := TrySnapshot(dir, true)
		require.ErrorContains(t, err, "session MCP process list", list)
		requireFenced(t, dir)
	}
}

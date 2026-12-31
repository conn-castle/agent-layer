package mcpprocs_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcpprocs"
)

// Other al versions share these file names and the list's JSON format.
const (
	listFile   = "session-mcp-procs.json"
	closedFile = "session-mcp.closed"
)

var process = mcpprocs.Process{Server: "wf", PID: 42, ProcessGroupID: 42, ProcessStartIdentity: "start"}

func claim() (mcpprocs.Process, error) { return process, nil }

func activeDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, mcpprocs.Activate(dir))
	return dir
}

func requireFenced(t *testing.T, dir string) {
	t.Helper()
	require.ErrorIs(t, mcpprocs.Register(dir, func() (mcpprocs.Process, error) {
		t.Error("claimed a process after shutdown")
		return process, nil
	}), mcpprocs.ErrClosed)
}

func TestCloseFencesRegistration(t *testing.T) {
	requireFenced(t, t.TempDir()) // Never activated.

	dir := activeDir(t)
	require.NoError(t, mcpprocs.Register(dir, claim))
	require.NoError(t, mcpprocs.Register(dir, claim))
	procs, err := mcpprocs.TrySnapshot(dir, false)
	require.NoError(t, err)
	require.Equal(t, []mcpprocs.Process{process, process}, procs)
	require.NoError(t, mcpprocs.Register(dir, claim), "an unfenced snapshot must not stop registration")

	procs, err = mcpprocs.Close(dir)
	require.NoError(t, err)
	require.Len(t, procs, 3)
	requireFenced(t, dir)
	// Cleanup can delete the fence before the rest of the directory.
	require.NoError(t, os.Remove(filepath.Join(dir, closedFile)))
	requireFenced(t, dir)

	procs, err = mcpprocs.Close(filepath.Join(dir, "missing"))
	require.NoError(t, err)
	require.Empty(t, procs)
}

func TestCloseWaitsForRegistration(t *testing.T) {
	dir := activeDir(t)
	closed := make(chan []mcpprocs.Process, 1)
	require.NoError(t, mcpprocs.Register(dir, func() (mcpprocs.Process, error) {
		_, err := mcpprocs.TrySnapshot(dir, true)
		require.Error(t, err, "a busy list must not be reported")
		go func() {
			procs, err := mcpprocs.Close(dir)
			if err != nil {
				t.Error(err)
			}
			closed <- procs
		}()
		select {
		case <-closed:
			t.Error("Close did not wait for registration")
		case <-time.After(50 * time.Millisecond):
		}
		return process, nil
	}))
	require.Equal(t, []mcpprocs.Process{process}, <-closed)
}

// An unreadable list cannot prove which servers ran, but must still be fenced.
func TestUnreadableListIsReportedAndFenced(t *testing.T) {
	for _, list := range []string{`{"processes":[`, `{"processes":[]}{}`, `null`, `{}`, `{"processes":null}`, "dangling link"} {
		dir := activeDir(t)
		path := filepath.Join(dir, listFile)
		if list == "dangling link" {
			require.NoError(t, os.Symlink("missing", path))
		} else {
			require.NoError(t, os.WriteFile(path, []byte(list), 0o600))
		}
		_, err := mcpprocs.TrySnapshot(dir, true)
		require.ErrorContains(t, err, "session MCP process list", list)
		requireFenced(t, dir)
	}
	dir := activeDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, listFile), []byte(`{"processes":[],"future":1}`), 0o600))
	procs, err := mcpprocs.TrySnapshot(dir, true)
	require.NoError(t, err, "fields from newer versions are ignored")
	require.Empty(t, procs)
}

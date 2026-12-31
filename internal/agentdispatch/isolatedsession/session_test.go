package isolatedsession_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedsession"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func writeHistory(t *testing.T, session, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(session, "nested"), 0o755))                              // #nosec G301 -- the snapshot must tighten this mode.
	require.NoError(t, os.WriteFile(filepath.Join(session, "nested", "history"), []byte(content), 0o644)) // #nosec G306 -- the snapshot must tighten this mode.
}

func readHistory(t *testing.T, dir string) string {
	t.Helper()
	file, err := isolatedsession.OpenRegular(dir, "nested", "history")
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	require.NoError(t, err)
	return string(data)
}

func TestSaveCheckpoint(t *testing.T) {
	run, session := t.TempDir(), t.TempDir()
	checkpoint := filepath.Join(run, isolatedsession.CheckpointDir)
	writeHistory(t, session, "first")

	// A bad entry after valid history must leave neither a checkpoint nor staging files.
	fifo := testutil.MakeFIFO(t, filepath.Join(session, "pipe"), false)
	err := testutil.BoundedFIFO(t, fifo, func() error { return isolatedsession.SaveCheckpoint(run, session) })
	require.ErrorContains(t, err, "special file")
	entries, err := os.ReadDir(run)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.NoError(t, os.Remove(fifo))

	require.NoError(t, isolatedsession.SaveCheckpoint(run, session))
	for path, mode := range map[string]os.FileMode{".": 0o700, "nested": 0o700, "nested/history": 0o600} {
		info, err := os.Stat(filepath.Join(checkpoint, path))
		require.NoError(t, err)
		require.Equal(t, mode, info.Mode().Perm(), path)
	}

	// A failed rename must leave the published snapshot intact.
	writeHistory(t, session, "second")
	require.Error(t, isolatedsession.SaveCheckpoint(run, session))
	entries, err = os.ReadDir(run)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "first", readHistory(t, checkpoint))
}

func TestContainerPlantedLinksAreNotFollowed(t *testing.T) {
	session, outside := t.TempDir(), t.TempDir()
	writeHistory(t, session, "kept")
	writeHistory(t, outside, "secret")
	require.NoError(t, os.Symlink(filepath.Join(outside, "nested"), filepath.Join(session, "dir-link")))
	require.NoError(t, os.Symlink("nested/history", filepath.Join(session, "file-link")))
	fifo := testutil.MakeFIFO(t, filepath.Join(session, "pipe"), false)
	for _, parts := range [][]string{{"dir-link", "history"}, {"file-link"}, {"pipe"}, {"nested"}} {
		require.Error(t, testutil.BoundedFIFO(t, fifo, func() error {
			_, err := isolatedsession.OpenRegular(session, parts...)
			return err
		}), parts)
	}
	require.ErrorContains(t, isolatedsession.CopyTree(t.Context(), session, t.TempDir(), "dir-link"), "symlink")

	copied := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(copied, "nested"), 0o700))
	require.NoError(t, isolatedsession.CopyTree(t.Context(), session, filepath.Join(copied, "nested"), "nested"))
	require.Equal(t, "kept", readHistory(t, copied))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, isolatedsession.CopyTree(ctx, session, t.TempDir(), "nested"), context.Canceled)
}

package isolatedsession

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestSaveCheckpoint(t *testing.T) {
	run, session := t.TempDir(), t.TempDir()
	checkpoint := filepath.Join(run, CheckpointDir)
	history := filepath.Join(session, "nested", "history")
	require.NoError(t, os.Mkdir(filepath.Dir(history), 0o755))        // #nosec G301 -- the snapshot must tighten this mode.
	require.NoError(t, os.WriteFile(history, []byte("first"), 0o644)) // #nosec G306 -- the snapshot must tighten this mode.

	// A special file after valid history must leave no staging files.
	fifo := testutil.MakeFIFO(t, filepath.Join(session, "pipe"), false)
	err := testutil.BoundedFIFO(t, fifo, func() error { return SaveCheckpoint(run, session) })
	require.ErrorContains(t, err, "special file")
	entries, err := os.ReadDir(run)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.NoError(t, os.Remove(fifo))

	require.NoError(t, SaveCheckpoint(run, session))
	for path, mode := range map[string]os.FileMode{".": 0o700, "nested": 0o700, "nested/history": 0o600} {
		info, err := os.Stat(filepath.Join(checkpoint, path))
		require.NoError(t, err)
		require.Equal(t, mode, info.Mode().Perm(), path)
	}

	// A failed rename must leave the published snapshot intact.
	require.NoError(t, os.WriteFile(history, []byte("second"), 0o600))
	require.Error(t, SaveCheckpoint(run, session))
	entries, err = os.ReadDir(run)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	file, err := OpenRegular(checkpoint, "nested", "history")
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	require.NoError(t, err)
	require.Equal(t, "first", string(data))
}

func TestContainerPlantedLinksAreNotFollowed(t *testing.T) {
	session, copied := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(session, "nested"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(session, "nested", "history"), []byte("kept"), 0o600))
	require.NoError(t, CopyTree(t.Context(), session, copied, "nested"))
	data, err := os.ReadFile(filepath.Join(copied, "history")) // #nosec G304 -- test fixture path.
	require.NoError(t, err)
	require.Equal(t, "kept", string(data))

	require.NoError(t, os.Symlink(copied, filepath.Join(session, "dir-link")))
	require.NoError(t, os.Symlink("nested/history", filepath.Join(session, "file-link")))
	fifo := testutil.MakeFIFO(t, filepath.Join(session, "pipe"), false)
	for _, parts := range [][]string{{"dir-link", "history"}, {"file-link"}, {"pipe"}, {"nested"}} {
		require.Error(t, testutil.BoundedFIFO(t, fifo, func() error {
			_, err := OpenRegular(session, parts...)
			return err
		}), parts)
	}
	require.ErrorContains(t, CopyTree(t.Context(), session, t.TempDir(), "dir-link"), "symlink")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, CopyTree(ctx, session, copied, "nested"), context.Canceled)
}

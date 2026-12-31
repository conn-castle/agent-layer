package linkedworktree

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInspectEntry(t *testing.T) {
	dir := t.TempDir()
	main, link := filepath.Join(dir, "main"), filepath.Join(dir, "link")
	check := func(path string, allowMissing bool, want EntryState) {
		t.Helper()
		got, err := InspectEntry(osFS{}, path, main, allowMissing)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	conflict := func(path string) {
		t.Helper()
		_, err := InspectEntry(osFS{}, path, main, false)
		require.ErrorAs(t, err, new(*Conflict))
	}
	check(link, false, Missing)
	require.NoError(t, os.Symlink("main", link))
	check(link, true, Linked)
	conflict(link) // Only preflight can accept a missing target.
	require.NoError(t, os.Mkdir(main, 0o700))
	check(link, false, Linked)
	other := filepath.Join(dir, "other")
	require.NoError(t, os.Symlink(dir, other))
	conflict(other)

	empty := t.TempDir()
	check(empty, false, EmptyDir)
	file := filepath.Join(empty, "keep")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	conflict(file)
	conflict(empty)
}

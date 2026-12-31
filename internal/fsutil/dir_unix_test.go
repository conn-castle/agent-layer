//go:build unix

package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestEnsurePrivateDirReportsChmodFailure(t *testing.T) {
	t.Cleanup(func() { privateDirFchmod = unix.Fchmod })
	path := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.Mkdir(path, 0o700))
	require.NoError(t, os.Chmod(path, 0o755)) // #nosec G302 -- fixture starts too open so the chmod failure path is reachable.

	injected := errors.New("injected")
	privateDirFchmod = func(int, uint32) error { return injected }
	err := EnsurePrivateDir(path)
	require.ErrorIs(t, err, injected)
	require.Contains(t, err.Error(), "restrict")
}

func TestPrivateDirectorySymlinks(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	store, link := filepath.Join(root, "store"), filepath.Join(root, "link")
	require.NoError(t, EnsureOwnedPrivateDir(store))
	require.NoError(t, os.Symlink(store, link))
	require.ErrorContains(t, EnsureOwnedPrivateDir(link), "must be a real directory")

	leaf := filepath.Join(link, "missing", "leaf")
	resolved, err := ResolveThroughExistingAncestors(leaf)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(store, "missing", "leaf"), resolved)

	require.NoError(t, os.Remove(store))
	for _, path := range []string{link, leaf} {
		_, err = ResolveThroughExistingAncestors(path)
		require.ErrorContains(t, err, "dangling symlink")
	}
}

func TestEnsureOwnedPrivateDirRequiresExactMode(t *testing.T) {
	path := t.TempDir()
	require.NoError(t, os.Chmod(path, 0o500)) // #nosec G302 -- owner-only but not the exact required mode.
	require.NoError(t, EnsurePrivateDir(path))
	require.ErrorContains(t, EnsureOwnedPrivateDir(path), "want 0700")
}

func TestMayBeWithinFollowsLinksAndFailsClosed(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Symlink(root, filepath.Join(outside, "into-root")))
	require.NoError(t, os.Symlink(filepath.Join(root, "missing"), filepath.Join(outside, "dangling")))
	for path, want := range map[string]bool{
		root:                                   true,
		filepath.Join(root, "missing", "leaf"): true,
		filepath.Join(outside, "into-root", "missing", "leaf"): true,
		filepath.Join(outside, "dangling", "leaf"):             true,
		"":                             true,
		filepath.Join(outside, "leaf"): false,
		root + "-sibling":              false,
	} {
		require.Equal(t, want, MayBeWithin(path, root), "path %q", path)
	}
}

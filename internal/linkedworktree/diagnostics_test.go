package linkedworktree

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func init() { testutil.IsolateGit() }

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

func TestInspectWarnings(t *testing.T) {
	main := testutil.InitGitRepo(t, filepath.Join(t.TempDir(), "main"))
	linked := testutil.AddWorktree(t, main, filepath.Join(t.TempDir(), "linked"), "linked")
	check := func(ignore string, want ...string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(linked, ".gitignore"), []byte(ignore), 0o600))
		var got []string
		for _, w := range InspectWarnings(main, linked) {
			got = append(got, w.Code+" "+w.Subject)
		}
		require.Equal(t, want, got)
	}
	const (
		ignored       = "/.agent-layer/working\n/.agent-layer/cache\n"
		directoryOnly = "/.agent-layer/working/\n/.agent-layer/cache/\n"
		outdated      = warnings.CodeLinkedWorktreeGitignoreOutdated + " .gitignore"
		conflict      = warnings.CodeLinkedWorktreeSharedStorageConflict + " "
	)
	require.Empty(t, InspectWarnings(main, main+"/."))
	check("", outdated)
	check(ignored)

	working, cache := filepath.Join(linked, ".agent-layer/working"), filepath.Join(linked, ".agent-layer/cache")
	require.NoError(t, os.MkdirAll(working, 0o700))
	require.NoError(t, os.Mkdir(cache, 0o700))
	check(ignored)
	check(directoryOnly, outdated) // Would stop matching once sync creates symlinks.
	check("/.agent-layer/\n")
	require.NoError(t, os.WriteFile(filepath.Join(working, "keep"), nil, 0o600))
	check(ignored, conflict+".agent-layer/working")

	require.NoError(t, os.Mkdir(filepath.Join(main, ".agent-layer"), 0o700))
	require.NoError(t, os.Symlink(linked, filepath.Join(main, ".agent-layer/cache")))
	check(ignored, conflict+".agent-layer/working", conflict+".agent-layer/cache")
}

package linkedworktree

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func TestInspectEntry(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		setup                               func(link, main string) error
		mainMissing, allowMissing, conflict bool
		want                                EntryState
	}{
		{name: "missing", setup: func(string, string) error { return nil }, want: Missing},
		{name: "empty directory", setup: func(link, _ string) error { return os.Mkdir(link, 0o700) }, want: EmptyDir},
		{name: "directory with files", setup: func(link, _ string) error { return os.MkdirAll(filepath.Join(link, "keep"), 0o700) }, conflict: true},
		{name: "regular file", setup: func(link, _ string) error { return os.WriteFile(link, nil, 0o600) }, conflict: true},
		{name: "link to main", setup: func(link, main string) error { return os.Symlink(main, link) }, want: Linked},
		{name: "link elsewhere", setup: func(link, _ string) error { return os.Symlink(filepath.Dir(link), link) }, conflict: true},
		{name: "link before main exists", setup: func(link, _ string) error { return os.Symlink("main", link) }, mainMissing: true, allowMissing: true, want: Linked},
		{name: "link to missing main at write time", setup: func(link, _ string) error { return os.Symlink("main", link) }, mainMissing: true, conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			link, main := filepath.Join(dir, "link"), filepath.Join(dir, "main")
			if !tc.mainMissing {
				require.NoError(t, os.Mkdir(main, 0o700))
			}
			require.NoError(t, tc.setup(link, main))
			state, err := InspectEntry(osFS{}, link, main, tc.allowMissing)
			_, conflict := errors.AsType[*Conflict](err)
			require.Equal(t, tc.conflict, conflict, "error: %v", err)
			if !tc.conflict {
				require.NoError(t, err)
				require.Equal(t, tc.want, state)
			}
		})
	}
}

func TestInspectWarnings(t *testing.T) {
	base := t.TempDir()
	main := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	wt := testutil.AddWorktree(t, main, filepath.Join(base, "wt"), "wt")
	check := func(ignore string, want ...string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(wt, ".gitignore"), []byte(ignore), 0o600))
		var codes []string
		for _, w := range InspectWarnings(main, wt) {
			codes = append(codes, w.Code)
		}
		require.Equal(t, want, codes)
	}
	const ignored = "/.agent-layer/working\n/.agent-layer/cache\n"
	cache := filepath.Join(wt, ".agent-layer", "cache")

	require.Empty(t, InspectWarnings(main, main+"/."), "a main checkout shares nothing")
	check("", warnings.CodeLinkedWorktreeGitignoreOutdated)
	check(ignored)
	require.NoError(t, os.MkdirAll(cache, 0o700))
	// A directory-only rule stops matching once sync replaces the directory with a link.
	check("/.agent-layer/working\n/.agent-layer/cache/\n", warnings.CodeLinkedWorktreeGitignoreOutdated)
	require.NoError(t, os.WriteFile(filepath.Join(cache, "keep"), nil, 0o600))
	check(ignored, warnings.CodeLinkedWorktreeSharedStorageConflict)
}

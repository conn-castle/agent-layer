package root

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestFindProjectRootsLinkedWorktrees(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "config.toml"), []byte("[approvals]\nmode = \"all\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, mainDir, "add", ".agent-layer/config.toml")
	testutil.RunGit(t, mainDir, "commit", "--quiet", "-m", "track config")

	nestedWT := testutil.AddWorktree(t, mainDir, filepath.Join(mainDir, ".agent-layer", "worktrees", "nested"), "feat-nested")
	externalWT := testutil.AddWorktree(t, mainDir, filepath.Join(base, "external-wt"), "feat-ext")
	extSub := filepath.Join(externalWT, "pkg", "sub")
	if err := os.MkdirAll(extSub, 0o750); err != nil {
		t.Fatal(err)
	}

	// Inherited Git discovery vars pointing elsewhere must be ignored.
	decoy := testutil.InitGitRepo(t, filepath.Join(base, "decoy"))
	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	t.Setenv("GIT_WORK_TREE", decoy)
	t.Setenv("GIT_COMMON_DIR", filepath.Join(decoy, ".git"))

	for _, tc := range []struct {
		name     string
		start    string
		wantWS   string
		wantWT   string
		wantMain string
	}{
		{"nested", nestedWT, nestedWT, nestedWT, mainDir},
		{"external-root", externalWT, externalWT, externalWT, mainDir},
		{"external-subdir", extSub, externalWT, externalWT, mainDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots, found, err := FindProjectRoots(tc.start)
			if err != nil || !found || !roots.LinkedWorktree {
				t.Fatalf("FindProjectRoots(%s) = (%+v, %t, %v), want linked found", tc.start, roots, found, err)
			}
			if roots.ConfigRoot != tc.wantMain || roots.WorkspaceRoot != tc.wantWS || roots.WorktreeRoot != tc.wantWT || !roots.HasWorktreeConfig {
				t.Fatalf("unexpected roots: %+v", roots)
			}
		})
	}

	// Monorepo subdirectory project inside linked worktree.
	mainPkg := filepath.Join(mainDir, "services", "api")
	wtPkgSub := filepath.Join(externalWT, "services", "api", "cmd")
	if err := os.MkdirAll(filepath.Join(mainPkg, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtPkgSub, 0o750); err != nil {
		t.Fatal(err)
	}
	roots, found, err := FindProjectRoots(wtPkgSub)
	if err != nil || !found || !roots.LinkedWorktree || roots.ConfigRoot != mainPkg || roots.WorkspaceRoot != filepath.Join(externalWT, "services", "api") {
		t.Fatalf("monorepo FindProjectRoots = (%+v, %t, %v)", roots, found, err)
	}
}

func TestSubmodulesAndBareWorktreesAreStandalone(t *testing.T) {
	base := t.TempDir()

	// Bare repo worktree nested under an outer directory with .agent-layer must stay bounded.
	outer := filepath.Join(base, "outer")
	if err := os.MkdirAll(filepath.Join(outer, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	seed := testutil.InitGitRepo(t, filepath.Join(base, "seed"))
	bare := filepath.Join(base, "repo.git")
	testutil.RunGit(t, base, "clone", "--bare", "--quiet", seed, bare)
	bareWT := filepath.Join(outer, "bare-wt")
	testutil.RunGit(t, bare, "worktree", "add", "--quiet", "-b", "bare-branch", bareWT)
	bareWT = testutil.PhysicalPath(t, bareWT)

	if _, isLinked, err := DetectLinkedWorktree(bareWT); err != nil || isLinked {
		t.Fatalf("bare worktree DetectLinkedWorktree = (%t, %v), want (false, nil)", isLinked, err)
	}
	if _, found, err := FindProjectRoots(bareWT); err != nil || found {
		t.Fatalf("bare worktree without .agent-layer should not escape to outer: found=%t err=%v", found, err)
	}
	if repoRoot, err := FindRepoRoot(bareWT); err != nil || repoRoot != bareWT {
		t.Fatalf("FindRepoRoot(bareWT) = (%s, %v), want %s", repoRoot, err, bareWT)
	}
	_, _, err := LiveWorktreeRoots(bareWT)
	require.Error(t, err)

	// Submodule is standalone (not a linked worktree).
	subSrc := testutil.InitGitRepo(t, filepath.Join(base, "sub-src"))
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, mainDir, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", subSrc, "libs/sub")
	subDir := testutil.PhysicalPath(t, filepath.Join(mainDir, "libs", "sub"))
	if _, isLinked, err := DetectLinkedWorktree(subDir); err != nil || isLinked {
		t.Fatalf("submodule DetectLinkedWorktree = (%t, %v), want (false, nil)", isLinked, err)
	}
	roots, found, err := FindProjectRoots(subDir)
	if err != nil || !found || roots.LinkedWorktree || roots.ConfigRoot != mainDir {
		t.Fatalf("submodule without own .agent-layer = (%+v, %t, %v), want standalone main", roots, found, err)
	}
}

func TestBrokenLinkedWorktreeGitFileFailsClosed(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(mainDir, ".agent-layer", "worktrees", "broken")
	if err := os.MkdirAll(broken, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, ".git"), []byte("gitdir: /nonexistent/worktree/meta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := FindProjectRoots(broken); err == nil {
		t.Fatal("expected broken .git gitfile to fail closed instead of falling back to outer main")
	}
	if _, _, err := DetectLinkedWorktree(broken); err == nil {
		t.Fatal("expected DetectLinkedWorktree on broken .git gitfile to fail closed")
	}
}

func TestLiveLinkedWorktreeHelpers(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	if HasLiveLinkedWorktrees(mainDir) {
		t.Fatal("expected HasLiveLinkedWorktrees false before adding a worktree")
	}
	if IsLiveLinkedWorktreeRoot(mainDir) {
		t.Fatal("main checkout must not report IsLiveLinkedWorktreeRoot")
	}

	wtDir := testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "feat-live")
	subDir := filepath.Join(wtDir, "plain-sub")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if !HasLiveLinkedWorktrees(mainDir) {
		t.Fatal("expected HasLiveLinkedWorktrees true with live worktree")
	}
	if !IsLiveLinkedWorktreeRoot(wtDir) || IsLiveLinkedWorktreeRoot(subDir) {
		t.Fatalf("unexpected IsLiveLinkedWorktreeRoot: wt=%t sub=%t", IsLiveLinkedWorktreeRoot(wtDir), IsLiveLinkedWorktreeRoot(subDir))
	}

	// Uninitialized main still detects linked worktree via DetectLinkedWorktree.
	uninitMain := testutil.InitGitRepo(t, filepath.Join(base, "uninit"))
	uninitWT := testutil.AddWorktree(t, uninitMain, filepath.Join(base, "uninit-wt"), "feat-uninit")
	if roots, isLinked, err := DetectLinkedWorktree(uninitWT); err != nil || !isLinked || roots.ConfigRoot != uninitMain {
		t.Fatalf("DetectLinkedWorktree(uninitWT) = (%+v, %t, %v)", roots, isLinked, err)
	}

	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", wtDir)
	if HasLiveLinkedWorktrees(mainDir) {
		t.Fatal("expected HasLiveLinkedWorktrees false after worktree removal")
	}
}

func TestHasLiveLinkedWorktreesSkipsUnresolvableEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a symlink loop and a directory named with a space")
	}
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	broken := testutil.AddWorktree(t, mainDir, filepath.Join(base, "broken"), "broken")
	live := testutil.AddWorktree(t, mainDir, filepath.Join(base, "live"), "live")
	testutil.RunGit(t, mainDir, "worktree", "lock", broken)
	require.NoError(t, os.Rename(broken, filepath.Join(base, "moved")))
	require.NoError(t, os.Symlink(broken, broken))

	require.True(t, HasLiveLinkedWorktrees(mainDir))
	t.Chdir(mainDir)
	require.NoError(t, os.Mkdir(" ", 0o750))
	require.False(t, HasLiveLinkedWorktrees(" "))

	testutil.RunGit(t, mainDir, "worktree", "remove", live)
	require.False(t, HasLiveLinkedWorktrees(mainDir))
}

func TestLiveWorktreeRootsSkipsMalformedGitFile(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	broken := testutil.AddWorktree(t, mainDir, filepath.Join(base, "broken"), "broken")
	live := testutil.AddWorktree(t, mainDir, filepath.Join(base, "live"), "live")
	testutil.RunGit(t, mainDir, "worktree", "lock", broken)
	require.NoError(t, os.WriteFile(filepath.Join(broken, ".git"), []byte("invalid gitfile\n"), 0o600))

	root, roots, err := LiveWorktreeRoots(mainDir)
	require.NoError(t, err)
	require.Equal(t, mainDir, root)
	require.Equal(t, []string{live}, roots)
}

// Git paths are data: a checkout whose name ends in a space or contains a
// newline must resolve to itself, never to a trimmed or truncated sibling.
func TestFindProjectRootsPreservesGitPathsVerbatim(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names cannot end in a space or contain a newline")
	}
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main checkout "))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	// The trimmed spelling exists too, so a trimmed path would resolve silently.
	if err := os.MkdirAll(filepath.Join(base, "main checkout", ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	testutil.AddWorktree(t, mainDir, filepath.Join(base, "feature"), "feat-trimmed")

	for i, name := range []string{"feature ", " feature", "feature\nbranch"} {
		wtDir := testutil.AddWorktree(t, mainDir, filepath.Join(base, name), "feat-verbatim-"+string(rune('a'+i)))
		roots, found, err := FindProjectRoots(wtDir)
		if err != nil || !found || !roots.LinkedWorktree {
			t.Fatalf("FindProjectRoots(%q) = (%+v, %t, %v), want linked found", wtDir, roots, found, err)
		}
		if roots.WorkspaceRoot != wtDir || roots.WorktreeRoot != wtDir || roots.ConfigRoot != mainDir {
			t.Fatalf("FindProjectRoots(%q) altered Git paths: %+v (main %q)", wtDir, roots, mainDir)
		}
	}
	if !HasLiveLinkedWorktrees(mainDir) {
		t.Fatal("HasLiveLinkedWorktrees missed worktrees with unusual names")
	}
}

func TestParseWorktreeList(t *testing.T) {
	want := []worktreeEntry{
		{path: "/repo/main "},
		{path: "/repo/wt", prunable: true},
		{path: "/repo/locked", locked: true},
		{path: "/repo/locked-with-reason", locked: true},
		{path: "/repo/bare", bare: true},
	}
	for name, separator := range map[string]string{"nul": "\x00", "line": "\n"} {
		t.Run(name, func(t *testing.T) {
			lines := []string{
				"worktree /repo/main ", "HEAD abc", "branch refs/heads/main", "",
				"worktree /repo/wt", "HEAD def", "detached", "prunable gitdir file points to non-existent location", "",
				"worktree /repo/locked", "HEAD abc", "detached", "locked", "",
				"worktree /repo/locked-with-reason", "HEAD def", "detached", "locked external storage", "",
				"worktree /repo/bare", "bare", "",
			}
			out := ""
			for _, line := range lines {
				out += line + separator
			}
			if got := parseWorktreeList(out, separator); !reflect.DeepEqual(got, want) {
				t.Fatalf("parseWorktreeList = %+v, want %+v", got, want)
			}
		})
	}
}

func TestWorktreeIgnoreHelpers(t *testing.T) {
	// Inherited pathspec overrides (for example from `git --literal-pathspecs`)
	// cause `git check-ignore` to exit 128 unless stripped from the subprocess env.
	t.Setenv("GIT_LITERAL_PATHSPECS", "1")
	repo := testutil.InitGitRepo(t, t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.local\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "project"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "project", "tracked.local"), []byte("tracked\n"), 0o600))
	testutil.RunGit(t, repo, "add", "-f", "project/tracked.local")
	testutil.RunGit(t, repo, "commit", "--quiet", "-m", "track ignored file")

	ctx := context.Background()
	for _, tc := range []struct {
		name, dir string
		paths     []string
		want      bool
	}{
		{name: "all ignored", paths: []string{"first.local", "second.local"}, want: true},
		{name: "partially ignored", paths: []string{"first.local", "second.txt"}},
		{name: "tracked despite matching rule", paths: []string{"first.local", "project/tracked.local"}},
		{name: "relative to subdirectory", dir: "project", paths: []string{"first.local", "second.local"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := IgnoredWorktreePaths(ctx, filepath.Join(repo, tc.dir), tc.paths)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	env := checkIgnoreEnv([]string{
		"PATH=/usr/bin",
		"GIT_DIR=/elsewhere/.git",
		"GIT_NAMESPACE=team-a",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_DISCOVERY_ACROSS_FILESYSTEM=1",
	})
	require.True(t, slices.Contains(env, "GIT_DISCOVERY_ACROSS_FILESYSTEM=1"))
	for _, dropped := range []string{"GIT_DIR=", "GIT_NAMESPACE=", "GIT_LITERAL_PATHSPECS="} {
		require.False(t, slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, dropped) }))
	}

	// A stalled git wrapper that spawns a pipe-holding child must terminate when
	// ctx expires rather than hanging past the deadline, without a trailing ": ".
	fakeBin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(fakeBin, "git"), []byte("#!/bin/sh\n/bin/sleep 30 &\nwait\n"), 0o700)) // #nosec G306 -- owner-executable shell fixture.
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	timeoutCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := IgnoredWorktreePath(timeoutCtx, repo, "first.local")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, strings.HasSuffix(err.Error(), ": "))
	require.Less(t, time.Since(start), 5*time.Second)
}

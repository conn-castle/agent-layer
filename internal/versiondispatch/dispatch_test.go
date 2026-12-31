package versiondispatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/skilljournal"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// TestMain keeps dispatch tests independent of the outer development launcher.
// Individual tests exercise the bypass explicitly through testSystem.
func TestMain(m *testing.M) {
	imageHelper()
	if err := os.Unsetenv(EnvDevelopmentBypassVersionDispatch); err != nil {
		fmt.Fprintf(os.Stderr, "clear %s: %v\n", EnvDevelopmentBypassVersionDispatch, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// pinnedRoot returns a new repository root whose al.version holds content.
func pinnedRoot(t *testing.T, content string) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".agent-layer"), 0o700))
	require.NoError(t, os.WriteFile(pinPath(root), []byte(content), 0o600))
	return root
}

func pinPath(root string) string {
	return filepath.Join(root, ".agent-layer", "al.version")
}

func TestReadPinnedVersion(t *testing.T) {
	for _, tc := range []struct {
		name, content, want, wantWarning string
	}{
		{name: "version", content: "v0.5.0\n", want: "0.5.0"},
		{name: "comments and blank lines", content: "\n# repo pin\n\nv0.6.1\n", want: "0.6.1"},
		{name: "empty", content: "\n", wantWarning: "is empty"},
		{name: "invalid", content: "not-a-version\n", wantWarning: "invalid pinned version"},
		{name: "multiple versions", content: "0.5.0\n0.5.1\n", wantWarning: "multiple version lines"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, warning, err := readPinnedVersion(RealSystem{}, pinnedRoot(t, tc.content))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.want != "", ok)
			if tc.wantWarning == "" {
				require.Empty(t, warning)
			}
			require.Contains(t, warning, tc.wantWarning)
		})
	}

	t.Run("permission denied", func(t *testing.T) {
		root := pinnedRoot(t, "1.0.0")
		require.NoError(t, os.Chmod(pinPath(root), 0))
		_, _, warning, err := readPinnedVersion(RealSystem{}, root)
		require.ErrorIs(t, err, os.ErrPermission)
		require.Empty(t, warning)
	})
}

func TestResolveRequestedVersion(t *testing.T) {
	for _, tc := range []struct {
		name, override, pin, want, wantSource string
	}{
		{name: "prefers override", override: "v1.2.3", want: "1.2.3", wantSource: EnvVersionOverride},
		{name: "uses pin", pin: "0.9.0\n", want: "0.9.0", wantSource: "pin"},
		{name: "uses current", want: "0.5.0", wantSource: "current"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvVersionOverride, tc.override)
			got, source, warning, overridePinned, hasOverridePinned, err := resolveRequestedVersion(RealSystem{}, pinnedRoot(t, tc.pin), tc.pin != "", "0.5.0")
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantSource, source)
			require.Empty(t, warning)
			require.False(t, hasOverridePinned, "override pin %q", overridePinned)
		})
	}
}

func TestCacheRootDir(t *testing.T) {
	t.Setenv(EnvCacheDir, "/custom/cache")
	got, err := cacheRootDir(RealSystem{})
	if err != nil {
		t.Fatalf("cacheRootDir error: %v", err)
	}
	if got != "/custom/cache" {
		t.Errorf("got %q, want /custom/cache", got)
	}

	t.Setenv(EnvCacheDir, "")
	// Just check it doesn't error and looks like a path
	got, err = cacheRootDir(RealSystem{})
	if err != nil {
		t.Fatalf("cacheRootDir error: %v", err)
	}
	if got == "" {
		t.Error("expected non-empty cache dir")
	}
}

// TestMaybeExec_KeepsCurrentBinary covers every decision that does not hand off
// to another binary; wantStderr counts occurrences of each diagnostic.
func TestMaybeExec_KeepsCurrentBinary(t *testing.T) {
	for _, tc := range []struct {
		name, current, override, shim, pin string
		unreadablePin                      bool
		wantErr                            string
		wantStderr                         map[string]int
	}{
		{name: "no pin or override", current: "1.0.0"},
		{name: "current is dev", current: "dev"},
		{name: "invalid current version", current: "invalid-version", wantErr: "invalid build version"},
		{name: "override matches current", current: "1.0.0", override: "1.0.0"},
		{name: "invalid override", current: "1.0.0", override: "invalid-version", wantErr: "invalid " + EnvVersionOverride},
		{name: "dev override", current: "1.0.0", override: "dev", wantErr: "invalid " + EnvVersionOverride},
		{name: "dispatch already active", current: "1.0.0", override: "1.1.0", shim: "1", wantErr: "version dispatch already active"},
		{name: "override warns about pin", current: "1.0.0", override: "1.0.0", pin: "0.9.0\n",
			wantStderr: map[string]int{"version source: 1.0.0 (AL_VERSION)": 1, "overrides repo pin 0.9.0": 1}},
		{name: "pin matches current", current: "1.0.0", pin: "1.0.0\n", wantStderr: map[string]int{"version source": 1}},
		{name: "corrupt pin", current: "1.0.0", pin: "garbage\n", wantStderr: map[string]int{"invalid pinned version": 1}},
		{name: "unreadable pin", current: "0.9.0", pin: "1.0.0", unreadablePin: true, wantErr: "permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvVersionOverride, tc.override)
			t.Setenv(EnvShimActive, tc.shim)
			root := t.TempDir()
			if tc.pin != "" {
				root = pinnedRoot(t, tc.pin)
			}
			if tc.unreadablePin {
				require.NoError(t, os.Chmod(pinPath(root), 0))
			}
			var stderr bytes.Buffer
			err := MaybeExec(t.Context(), RealSystem{StderrWriter: &stderr}, []string{"cmd"}, tc.current, root)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			for want, count := range tc.wantStderr {
				require.Equal(t, count, strings.Count(stderr.String(), want), "%q in %q", want, stderr.String())
			}
		})
	}
}

func TestMaybeExec_RequiresArgsAndCwd(t *testing.T) {
	sys := RealSystem{StderrWriter: io.Discard}
	require.EqualError(t, MaybeExec(t.Context(), sys, []string{}, "1.0.0", "."), "missing argv[0]")
	require.EqualError(t, MaybeExec(t.Context(), sys, []string{"cmd"}, "1.0.0", ""), "working directory is required")
}

func TestMaybeExec_DispatchSuccess(t *testing.T) {
	version := "1.0.0"
	serveRelease(t, version, releaseFiles("binary-content", hostAsset))
	var execPath string
	var stderr bytes.Buffer
	sys := &testSystem{
		ExecBinaryFunc: func(path string, args []string, env []string) error {
			execPath = path
			return nil // Simulate success (process replaced)
		},
		StderrFunc: func() io.Writer { return &stderr },
	}
	t.Setenv(EnvVersionOverride, version)
	cacheDir := t.TempDir()
	t.Setenv(EnvCacheDir, cacheDir)

	root := t.TempDir()
	stage := filepath.Join(root, ".agent-layer", "skills-imported", skilljournal.StagingDirName)
	require.NoError(t, os.MkdirAll(stage, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(stage, skilljournal.FileName), []byte("{\"version\":3}"), 0o600))
	before := testutil.SnapshotEvidence(t, stage)

	require.ErrorIs(t, MaybeExec(t.Context(), sys, []string{"cmd"}, "0.9.0", root), ErrDispatched)
	require.Equal(t, cachedBinaryPath(cacheDir, version), execPath)
	require.Equal(t, before, testutil.SnapshotEvidence(t, stage))
	require.NoFileExists(t, filepath.Join(root, ".agent-layer", "sync.lock"))
	// The dispatched binary prints the version source, so this one must not.
	require.NotContains(t, stderr.String(), "version source")
}

func TestMaybeExec_CanceledWhileWaitingForCacheLockDoesNotExec(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits := 0
	sys := &testSystem{
		FlockFunc: func(int, int) error { return unix.EWOULDBLOCK },
		SleepFunc: func(time.Duration) {
			waits++
			cancel()
		},
		ExecBinaryFunc: func(string, []string, []string) error {
			t.Fatal("ExecBinary called after cancellation")
			return nil
		},
	}
	t.Setenv(EnvVersionOverride, "1.0.0")
	t.Setenv(EnvCacheDir, t.TempDir())
	t.Setenv("AL_DOWNLOAD_TIMEOUT", "1ms")

	err := MaybeExec(ctx, sys, []string{"al", "doctor"}, "0.9.0", t.TempDir())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if waits != 1 {
		t.Fatalf("lock waits = %d, want 1", waits)
	}
}

func TestMaybeExec_CanceledWithCachedBinaryDoesNotExec(t *testing.T) {
	cacheDir := t.TempDir()
	writeCachedBinary(t, cacheDir, "1.0.0")
	t.Setenv(EnvVersionOverride, "1.0.0")
	t.Setenv(EnvCacheDir, cacheDir)
	sys := &testSystem{
		ExecBinaryFunc: func(string, []string, []string) error {
			t.Fatal("ExecBinary called after cancellation")
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, MaybeExec(ctx, sys, []string{"al", "doctor"}, "0.9.0", t.TempDir()), context.Canceled)
}

func TestMaybeExec_OverrideReadsPinOnce(t *testing.T) {
	t.Setenv(EnvVersionOverride, "1.0.0")
	var stderr bytes.Buffer
	readCount := 0
	sys := &testSystem{
		ReadFileFunc: func(name string) ([]byte, error) {
			readCount++
			return os.ReadFile(name) // #nosec G304 -- test-owned pin path.
		},
		StderrFunc: func() io.Writer { return &stderr },
	}
	require.NoError(t, MaybeExec(t.Context(), sys, []string{"cmd"}, "1.0.0", pinnedRoot(t, "0.9.0\n")))
	require.Equal(t, 1, readCount)
	require.Contains(t, stderr.String(), "overrides repo pin 0.9.0")
}

func TestMaybeExec_DevelopmentBypassSkipsVersionResolution(t *testing.T) {
	sys := &testSystem{
		GetenvFunc: func(key string) string {
			if key == EnvDevelopmentBypassVersionDispatch {
				return "1"
			}
			return ""
		},
		FindAgentLayerRootFunc: func(string) (string, bool, error) {
			t.Fatal("development bypass must not inspect a repository version pin")
			return "", false, nil
		},
	}

	err := MaybeExec(context.Background(), sys, []string{"al", "dispatch"}, "dev", t.TempDir())
	if err != nil {
		t.Fatalf("expected development bypass to keep the source binary, got %v", err)
	}
}

// TestMaybeExec_DispatchRoundTrip_PrintsDiagnosticsOnce simulates the full
// round-trip: the dispatching binary (0.9.0) hands off to the dispatched one
// (1.0.0), and their combined stderr must hold each diagnostic exactly once.
func TestMaybeExec_DispatchRoundTrip_PrintsDiagnosticsOnce(t *testing.T) {
	for _, tc := range []struct {
		name, override, pin string
		wantOverrides       int
	}{
		{name: "pin", pin: "1.0.0\n"},
		{name: "override with a different pin", override: "1.0.0", pin: "0.8.0\n", wantOverrides: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveRelease(t, "1.0.0", releaseFiles("binary-content", hostAsset))
			t.Setenv(EnvVersionOverride, tc.override)
			t.Setenv(EnvCacheDir, t.TempDir())
			t.Setenv(EnvShimActive, "")
			root := pinnedRoot(t, tc.pin)
			var stderr bytes.Buffer
			sys := &testSystem{StderrFunc: func() io.Writer { return &stderr }}
			sys.ExecBinaryFunc = func(_ string, args []string, _ []string) error {
				t.Setenv(EnvShimActive, "1")
				return MaybeExec(t.Context(), &testSystem{StderrFunc: sys.StderrFunc}, args, "1.0.0", root)
			}
			require.ErrorIs(t, MaybeExec(t.Context(), sys, []string{"cmd"}, "0.9.0", root), ErrDispatched)
			require.Equal(t, 1, strings.Count(stderr.String(), "version source"), stderr.String())
			require.Equal(t, tc.wantOverrides, strings.Count(stderr.String(), "overrides repo pin"), stderr.String())
		})
	}
}

func TestArgsForRequestedVersion(t *testing.T) {
	_, err := argsForRequestedVersion([]string{"al", "--quiet=bad", "sync"}, "0.8.6")
	require.ErrorContains(t, err, "invalid value for --quiet")
	cases := []struct {
		name      string
		requested string
		args      []string
		want      []string
	}{
		{
			name:      "keeps quiet flags for supported target",
			requested: "0.8.7",
			args:      []string{"al", "--quiet", "-q=true", "--foo"},
			want:      []string{"al", "--quiet", "-q=true", "--foo"},
		},
		{
			name:      "strips quiet flags for older target",
			requested: "0.8.6",
			args:      []string{"-q", "--quiet", "-q", "--quiet=false", "-q=true", "-q=0", "--foo", "--", "--quiet=bad"},
			want:      []string{"-q", "--foo", "--", "--quiet=bad"},
		},
		{
			name:      "keeps quiet flags for newer target",
			requested: "1.0.0",
			args:      []string{"al", "-q", "--foo"},
			want:      []string{"al", "-q", "--foo"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := argsForRequestedVersion(tc.args, tc.requested)
			require.NoError(t, err)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("expected %v, got %v", tc.want, got)
			}
		})
	}
}

func TestSupportsQuietFlag(t *testing.T) {
	cases := []struct {
		name    string
		version string
		want    bool
	}{
		{name: "supports threshold", version: "0.8.7", want: true},
		{name: "supports newer patch", version: "0.8.8", want: true},
		{name: "supports newer major", version: "1.0.0", want: true},
		{name: "does not support older", version: "0.8.6", want: false},
		{name: "invalid semver", version: "latest", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := supportsQuietFlag(tc.version); got != tc.want {
				t.Fatalf("supportsQuietFlag(%q) = %v, want %v", tc.version, got, tc.want)
			}
		})
	}
}

func TestMaybeExec_UsesPinFromRealRootOfSymlinkedDescendant(t *testing.T) {
	repo := pinnedRoot(t, "1.0.0\n")
	descendant := filepath.Join(repo, "packages", "service")
	if err := os.MkdirAll(descendant, 0o700); err != nil {
		t.Fatalf("mkdir descendant: %v", err)
	}

	logicalParent := t.TempDir()
	linkedRepo := filepath.Join(logicalParent, "linked-repo")
	if err := os.Symlink(repo, linkedRepo); err != nil {
		t.Skipf("symlink not supported in this environment: %v", err)
	}

	var stderr bytes.Buffer
	err := MaybeExec(context.Background(), RealSystem{StderrWriter: &stderr},
		[]string{"al"},
		"1.0.0",
		filepath.Join(linkedRepo, "packages", "service"),
	)
	if err != nil {
		t.Fatalf("MaybeExec error: %v", err)
	}
	if !strings.Contains(stderr.String(), "(pin)") {
		t.Fatalf("expected repository pin to be resolved through symlinked descendant, got %q", stderr.String())
	}
}

// TestMaybeExec_PassesInvokingEntryToCachedBinary proves a pinned re-exec
// keeps the stable entry the user invoked: the cached binary's argv[0] is its
// cache path, so generated MCP launchers would otherwise lose it.
func TestMaybeExec_PassesInvokingEntryToCachedBinary(t *testing.T) {
	const version = "1.0.0"
	cacheDir := t.TempDir()
	cached := writeCachedBinary(t, cacheDir, version)
	t.Setenv(EnvVersionOverride, version)
	t.Setenv(EnvCacheDir, cacheDir)
	t.Setenv(EnvShimActive, "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	inherited := EnvInstalledExecutable + "=/inherited/al"
	notFound := func(string) (string, error) { return "", errors.New("not found") }
	for _, tc := range []struct {
		name, argv0, current string
		lookPath             func(string) (string, error)
		forbidLookPath       bool
		want                 string
	}{
		{name: "absolute invocation overrides inherited entry", argv0: "/custom/bin/al", want: "/custom/bin/al"},
		{name: "relative invocation is made absolute", argv0: "./bin/al", want: filepath.Join(cwd, "bin", "al")},
		{name: "bare invocation uses PATH", argv0: "al", lookPath: func(string) (string, error) { return "/usr/local/bin/al", nil }, want: "/usr/local/bin/al"},
		{name: "relative PATH result keeps inherited entry", argv0: "al", lookPath: func(string) (string, error) { return "bin/al", nil }, want: "/inherited/al"},
		{name: "unresolved invocation keeps inherited entry", argv0: "al", lookPath: notFound, want: "/inherited/al"},
		{name: "source build keeps inherited entry", argv0: "/tmp/go-build1/b001/exe/al", current: "dev", want: "/inherited/al"},
		{name: "cached binary keeps inherited entry", argv0: filepath.Join(cacheDir, "versions", "0.9.0", "al"), want: "/inherited/al"},
		{name: "wrapper target keeps inherited entry", argv0: "/usr/local/bin/al-real", want: "/inherited/al"},
		{name: "renamed bare invocation keeps inherited entry", argv0: "al-1.0", lookPath: func(string) (string, error) { return "/usr/local/bin/al-1.0", nil }, want: "/inherited/al"},
		{name: "source build skips PATH lookup", argv0: "al", current: "dev", forbidLookPath: true, want: "/inherited/al"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var execArgs, execEnv []string
			lookPath := tc.lookPath
			if tc.forbidLookPath {
				lookPath = func(string) (string, error) {
					t.Error("searched PATH for an entry that is discarded")
					return "/usr/local/bin/al", nil
				}
			}
			sys := &testSystem{
				EnvironFunc:  func() []string { return []string{"PATH=/usr/bin", inherited} },
				LookPathFunc: lookPath,
				ExecBinaryFunc: func(path string, args []string, env []string) error {
					execArgs, execEnv = args, env
					return nil
				},
			}
			current := tc.current
			if current == "" {
				current = "0.9.0"
			}
			err := MaybeExec(context.Background(), sys, []string{tc.argv0, "sync"}, current, t.TempDir())
			require.ErrorIs(t, err, ErrDispatched)
			require.Equal(t, []string{cached, "sync"}, execArgs)
			var entries []string
			for _, entry := range execEnv {
				if value, ok := strings.CutPrefix(entry, EnvInstalledExecutable+"="); ok {
					entries = append(entries, value)
				}
			}
			require.Equal(t, []string{tc.want}, entries)
			require.Contains(t, execEnv, EnvShimActive+"=1")
		})
	}
}

// TestInvokingEntryExcludesCacheBehindRelativeOrSymlinkedDir proves a cached
// binary is never recorded as the installed entry when AL_CACHE_DIR is relative
// or reaches the cache through a symlink.
func TestInvokingEntryExcludesCacheBehindRelativeOrSymlinkedDir(t *testing.T) {
	base := t.TempDir()
	realCache := filepath.Join(base, "real-cache")
	cached := filepath.Join(realCache, "versions", "1.0.0", "al")
	require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0o700))
	require.NoError(t, os.WriteFile(cached, []byte("#!/bin/sh\n"), 0o700)) // #nosec G306 -- test-owned cached binary fixture.
	linkedCache := filepath.Join(base, "linked-cache")
	require.NoError(t, os.Symlink(realCache, linkedCache))
	t.Chdir(base)
	sys := &testSystem{}
	for _, tc := range []struct{ name, cacheRoot, argv0 string }{
		{name: "relative cache dir", cacheRoot: "real-cache", argv0: cached},
		{name: "symlinked cache dir, real entry", cacheRoot: linkedCache, argv0: cached},
		{name: "real cache dir, entry through symlink", cacheRoot: realCache, argv0: filepath.Join(linkedCache, "versions", "1.0.0", "al")},
		{name: "relative symlinked cache dir", cacheRoot: "linked-cache", argv0: cached},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := invokingEntry(sys, tc.argv0, tc.cacheRoot); got != "" {
				t.Fatalf("invokingEntry(%q, %q) = %q, want cached binary excluded", tc.argv0, tc.cacheRoot, got)
			}
		})
	}
	outside := filepath.Join(base, "bin", "al")
	if got := invokingEntry(sys, outside, "linked-cache"); got != outside {
		t.Fatalf("invokingEntry outside the cache = %q, want %q", got, outside)
	}
}

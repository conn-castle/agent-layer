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

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// TestMain keeps dispatch tests independent of the outer development launcher
// and the caller's download settings. Individual tests set these explicitly.
func TestMain(m *testing.M) {
	imageHelper()
	for _, key := range []string{alenv.EnvDevelopmentBypassVersionDispatch, alenv.EnvNoNetwork, "AL_MAX_DOWNLOAD_BYTES"} {
		if err := os.Unsetenv(key); err != nil {
			fmt.Fprintf(os.Stderr, "clear %s: %v\n", key, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

// dispatchRoot creates a repository only when a pin is supplied.
func dispatchRoot(t *testing.T, pin string) string {
	t.Helper()
	root := t.TempDir()
	if pin != "" {
		dir := filepath.Join(root, ".agent-layer")
		require.NoError(t, os.Mkdir(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "al.version"), []byte(pin), 0o600))
	}
	return root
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
			got, ok, warning, err := ReadPinnedVersion(dispatchRoot(t, tc.content))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.want != "", ok)
			if tc.wantWarning == "" {
				require.Empty(t, warning)
			} else {
				require.Contains(t, warning, tc.wantWarning)
			}
		})
	}
}

func TestUnreadablePin(t *testing.T) {
	t.Setenv(alenv.EnvVersionOverride, "")
	root := dispatchRoot(t, "1.0.0")
	require.NoError(t, os.Chmod(filepath.Join(root, ".agent-layer", "al.version"), 0))
	_, _, warning, err := ReadPinnedVersion(root)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Empty(t, warning)
	require.ErrorIs(t, MaybeExec(t.Context(), &testSystem{}, []string{"cmd"}, "0.9.0", root), os.ErrPermission)
}

func TestResolveRequestedVersion(t *testing.T) {
	for _, tc := range []struct {
		name, override, pin, want, wantSource string
	}{
		{name: "prefers override", override: "v1.2.3", want: "1.2.3", wantSource: alenv.EnvVersionOverride},
		{name: "uses pin", pin: "0.9.0\n", want: "0.9.0", wantSource: "pin"},
		{name: "uses current", want: "0.5.0", wantSource: "current"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(alenv.EnvVersionOverride, tc.override)
			root := dispatchRoot(t, tc.pin)
			got, source, warning, overridePinned, hasOverridePinned, err := resolveRequestedVersion(RealSystem{}, root, tc.pin != "", "0.5.0")
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantSource, source)
			require.Empty(t, warning)
			require.False(t, hasOverridePinned, "override pin %q", overridePinned)
		})
	}
}

func TestCacheRootDir(t *testing.T) {
	t.Setenv(alenv.EnvCacheDir, "/custom/cache")
	got, err := cacheRootDir(RealSystem{})
	if err != nil {
		t.Fatalf("cacheRootDir error: %v", err)
	}
	if got != "/custom/cache" {
		t.Errorf("got %q, want /custom/cache", got)
	}

	t.Setenv(alenv.EnvCacheDir, "")
	// Just check it doesn't error and looks like a path
	got, err = cacheRootDir(RealSystem{})
	if err != nil {
		t.Fatalf("cacheRootDir error: %v", err)
	}
	if got == "" {
		t.Error("expected non-empty cache dir")
	}
}

func TestMaybeExec_KeepsCurrentBinary(t *testing.T) {
	for _, tc := range []struct {
		name, current, override, shim, pin string
		wantErr, wantStderr                string
	}{
		{name: "no pin or override", current: "1.0.0"},
		{name: "current is dev", current: "dev"},
		{name: "invalid current version", current: "invalid-version", wantErr: "invalid build version"},
		{name: "override matches current", current: "1.0.0", override: "1.0.0"},
		{name: "invalid override", current: "1.0.0", override: "invalid-version", wantErr: "invalid " + alenv.EnvVersionOverride},
		{name: "dev override", current: "1.0.0", override: "dev", wantErr: "invalid " + alenv.EnvVersionOverride},
		{name: "dispatch already active", current: "1.0.0", override: "1.1.0", shim: "1", wantErr: "version dispatch already active"},
		{name: "pin matches current", current: "1.0.0", pin: "1.0.0\n", wantStderr: "version source"},
		{name: "corrupt pin", current: "1.0.0", pin: "garbage\n", wantStderr: "invalid pinned version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(alenv.EnvVersionOverride, tc.override)
			t.Setenv(alenv.EnvShimActive, tc.shim)
			root := dispatchRoot(t, tc.pin)
			var stderr bytes.Buffer
			err := MaybeExec(t.Context(), RealSystem{StderrWriter: &stderr}, []string{"cmd"}, tc.current, root)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			if tc.wantStderr != "" {
				require.Equal(t, 1, strings.Count(stderr.String(), tc.wantStderr), stderr.String())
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
	t.Setenv(alenv.EnvVersionOverride, version)
	cacheDir := t.TempDir()
	t.Setenv(alenv.EnvCacheDir, cacheDir)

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
	t.Setenv(alenv.EnvVersionOverride, "1.0.0")
	t.Setenv(alenv.EnvCacheDir, t.TempDir())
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
	t.Setenv(alenv.EnvVersionOverride, "1.0.0")
	t.Setenv(alenv.EnvCacheDir, cacheDir)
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
	t.Setenv(alenv.EnvVersionOverride, "1.0.0")
	var stderr bytes.Buffer
	readCount := 0
	sys := &testSystem{
		ReadFileFunc: func(name string) ([]byte, error) {
			readCount++
			return os.ReadFile(name) // #nosec G304 -- test-owned pin path.
		},
		StderrFunc: func() io.Writer { return &stderr },
	}
	require.NoError(t, MaybeExec(t.Context(), sys, []string{"cmd"}, "1.0.0", dispatchRoot(t, "0.9.0\n")))
	require.Equal(t, 1, readCount)
	require.Equal(t, 1, strings.Count(stderr.String(), "version source: 1.0.0 (AL_VERSION)"), stderr.String())
	require.Equal(t, 1, strings.Count(stderr.String(), "overrides repo pin 0.9.0"), stderr.String())
}

func TestMaybeExec_DevelopmentBypassSkipsVersionResolution(t *testing.T) {
	t.Setenv(alenv.EnvDevelopmentBypassVersionDispatch, "1")
	t.Setenv(alenv.EnvDevelopmentSourceRoot, "")
	sys := &testSystem{
		FindAgentLayerRootFunc: func(string) (string, bool, error) {
			t.Fatal("development bypass must not inspect a repository version pin")
			return "", false, nil
		},
	}

	require.NoError(t, MaybeExec(t.Context(), sys, []string{"al", "dispatch"}, "dev", t.TempDir()))
}

// Both binaries share stderr, so duplicate diagnostics are visible.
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
			t.Setenv(alenv.EnvVersionOverride, tc.override)
			t.Setenv(alenv.EnvCacheDir, t.TempDir())
			t.Setenv(alenv.EnvShimActive, "")
			root := dispatchRoot(t, tc.pin)
			var stderr bytes.Buffer
			sys := &testSystem{StderrFunc: func() io.Writer { return &stderr }}
			sys.ExecBinaryFunc = func(_ string, args []string, _ []string) error {
				t.Setenv(alenv.EnvShimActive, "1")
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
	repo := dispatchRoot(t, "1.0.0\n")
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
	t.Setenv(alenv.EnvVersionOverride, version)
	t.Setenv(alenv.EnvCacheDir, cacheDir)
	t.Setenv(alenv.EnvShimActive, "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	inherited := alenv.EnvInstalledExecutable + "=/inherited/al"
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
				if value, ok := strings.CutPrefix(entry, alenv.EnvInstalledExecutable+"="); ok {
					entries = append(entries, value)
				}
			}
			require.Equal(t, []string{tc.want}, entries)
			require.Contains(t, execEnv, alenv.EnvShimActive+"=1")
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

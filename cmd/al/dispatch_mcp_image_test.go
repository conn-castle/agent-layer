//go:build unix

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

// TestDispatchMCPLauncherRunsPinnedServerFromImage starts the generated
// launcher for a project pinned to the installed release. The server process
// must run from the immutable image copy rather than the replaceable install.
func TestDispatchMCPLauncherRunsPinnedServerFromImage(t *testing.T) {
	base := t.TempDir()
	root := writeLauncherProject(t, filepath.Join(base, "repo"))
	installDir, cacheDir, home := t.TempDir(), t.TempDir(), t.TempDir()
	installed := filepath.Join(installDir, "al")
	build := exec.Command("go", "build", "-ldflags=-X main.Version=1.2.3", "-o", installed, ".") // #nosec G204 -- test build of this package.
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "al.version"), []byte("1.2.3\n"), 0o600))
	env := []string{"HOME=" + home, "PATH=" + installDir + ":/usr/bin:/bin", versiondispatch.EnvNoNetwork + "=1", versiondispatch.EnvCacheDir + "=" + cacheDir}
	runLauncherAL(t, root, env, installed, "sync")
	command, args := codexDispatchLauncher(t, readGeneratedLauncherConfig(t, root))

	cmd := exec.Command(command, args...) // #nosec G204 -- generated launcher under test.
	cmd.Dir = t.TempDir()
	cmd.Env = env
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "image-test", Version: "test"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	data, err := os.ReadFile(installed) // #nosec G304 -- test-built executable.
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	want := filepath.Join(cacheDir, "images", hex.EncodeToString(sum[:]), "al")
	require.Equal(t, resolveTestPath(t, want), processImage(t, cmd.Process.Pid))
	entries, _ := os.ReadDir(filepath.Join(cacheDir, "versions"))
	require.Empty(t, entries, "image handoff wrote the versions cache")

	// Pass two valid copies. Startup Git must see fd 4 still open and only
	// the explicitly selected fd 5 closed, even with the real worker argv.
	lease, err := os.Open(want + ".lease") // #nosec G304,G703 -- test image lease.
	require.NoError(t, err)
	defer func() { _ = lease.Close() }()
	require.NoError(t, os.WriteFile(filepath.Join(base, ".git"), []byte("gitdir: elsewhere\n"), 0o600))
	git := "#!/bin/sh\nif (: <&4) 2>/dev/null && ! (: <&5) 2>/dev/null; then echo lease-closed >&2; fi\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(installDir, "git"), []byte(git), 0o700))                                  // #nosec G306 -- test Git stub.
	worker := exec.CommandContext(ctx, want, "__dispatch-worker", "--root", root, "--run", "unprepared", "--lease-fd", "5") // #nosec G204 -- test image.
	worker.Dir = base
	worker.Env = []string{"PATH=" + installDir, versiondispatch.EnvDevelopmentBypassVersionDispatch + "=1", versiondispatch.EnvDevelopmentSourceRoot + "=" + base}
	worker.ExtraFiles = []*os.File{os.Stdin, lease, lease}
	out, err := worker.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(out), "lease-closed")
}

// processImage returns the executable path a running process was started from.
func processImage(t *testing.T, pid int) string {
	t.Helper()
	if runtime.GOOS == "linux" {
		path, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
		if err != nil {
			t.Fatal(err)
		}
		return resolveTestPath(t, path)
	}
	output, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output() // #nosec G204 -- fixed ps query for a test-owned process.
	if err != nil {
		t.Fatal(err)
	}
	return resolveTestPath(t, strings.TrimSpace(string(output)))
}

func resolveTestPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return path
	}
	return filepath.Join(resolved, filepath.Base(path))
}

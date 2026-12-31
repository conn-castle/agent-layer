//go:build unix

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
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

	"github.com/conn-castle/agent-layer/internal/imagelease"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

// TestDispatchMCPLauncherRunsPinnedServerFromImage starts the generated
// launcher for a project pinned to the installed release. The server process
// must run from the immutable image copy rather than the replaceable install.
func TestDispatchMCPLauncherRunsPinnedServerFromImage(t *testing.T) {
	base := t.TempDir()
	root := writeLauncherProject(t, filepath.Join(base, "repo"))
	installDir, cacheDir, home := filepath.Join(base, "install"), filepath.Join(base, "cache"), filepath.Join(base, "home")
	for _, dir := range []string{installDir, home} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	installed := filepath.Join(installDir, "al")
	build := exec.Command("go", "build", "-ldflags=-X main.Version=1.2.3", "-o", installed, ".") // #nosec G204 -- test build of this package.
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "al.version"), []byte("1.2.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, "PATH=" + installDir + ":/usr/bin:/bin", versiondispatch.EnvNoNetwork + "=1", versiondispatch.EnvCacheDir + "=" + cacheDir}
	runLauncherAL(t, root, env, installed, "sync")
	command, args := codexDispatchLauncher(t, readGeneratedLauncherConfig(t, root))

	cmd := exec.Command(command, args...) // #nosec G204 -- generated launcher under test.
	cmd.Dir = t.TempDir()
	cmd.Env = env
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "image-test", Version: "test"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	data, err := os.ReadFile(installed) // #nosec G304 -- test-built executable.
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	want := filepath.Join(cacheDir, "images", hex.EncodeToString(sum[:]), "al")
	if got := processImage(t, cmd.Process.Pid); got != resolveTestPath(t, want) {
		t.Fatalf("pinned server runs %q, want image copy %q", got, want)
	}
	if entries, _ := os.ReadDir(filepath.Join(cacheDir, "versions")); len(entries) != 0 {
		t.Fatalf("image handoff wrote the versions cache: %v", entries)
	}
}

// TestDispatchWorkerCommandAdoptsLeaseFD re-executes itself from an image path
// in a linked-worktree layout, where development startup runs git. The fake git
// fails startup before the worker could lease its own image, so a held lease can
// only come from --lease-fd, and git must not have inherited it.
func TestDispatchWorkerCommandAdoptsLeaseFD(t *testing.T) {
	if os.Getenv("AL_TEST_WORKER_LEASE") != "" {
		args := []string{"al", dispatchWorkerCommand, "--root", t.TempDir(), "--run", "unprepared", "--lease-fd", "4"}
		code := 0
		runMain(context.Background(), defaultCLIDeps(), args, io.Discard, os.Stderr, func(c int) { code = c })
		if code != 1 || imagelease.Current() == nil {
			t.Fatalf("worker exit = %d, lease = %v", code, imagelease.Current())
		}
		return
	}
	self, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(self) // #nosec G304 -- own test binary.
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "images", strings.Repeat("a", 64), "al")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data, 0o700)) // #nosec G306,G703 -- disposable test executable.
	lease, err := os.Create(path + ".lease")            // #nosec G304 -- disposable lease.
	require.NoError(t, err)
	defer func() { _ = lease.Close() }()
	gate, writer, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = gate.Close() }()
	require.NoError(t, writer.Close())
	worktree, bin := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: elsewhere\n"), 0o600))
	fakeGit := "#!/bin/sh\nif (: <&4) 2>/dev/null; then echo leaked; else echo closed; fi >>git-lease\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(fakeGit), 0o700)) // #nosec G306 -- disposable fake executable.
	cmd := exec.Command(path, "-test.run=^TestDispatchWorkerCommandAdoptsLeaseFD$")     // #nosec G204 -- test binary re-exec.
	cmd.Dir = worktree
	cmd.Env = append(os.Environ(), "AL_TEST_WORKER_LEASE=1", "PATH="+bin+":/usr/bin:/bin",
		versiondispatch.EnvDevelopmentBypassVersionDispatch+"=1", versiondispatch.EnvDevelopmentSourceRoot+"="+worktree)
	cmd.ExtraFiles = []*os.File{gate, lease}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	seen, err := os.ReadFile(filepath.Join(worktree, "git-lease")) // #nosec G304 -- written by the fake git.
	require.NoError(t, err)
	require.Equal(t, "closed\n", string(seen))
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

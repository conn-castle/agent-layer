package isolateddocker_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolateddocker"
)

// fakeDocker installs a docker script that logs its arguments and runs in the
// returned directory.
func fakeDocker(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf("#!/bin/sh\ncd %q\necho \"$*\" >> calls\n%s\n", dir, script)
	// A concurrent fork can inherit the writable descriptor and fail exec with ETXTBSY.
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(body), 0o700)) // #nosec G306 -- test-owned executable fixture.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "")
	return dir
}

func TestRemoteDaemonIsRejectedWithoutRunningDocker(t *testing.T) {
	dir := fakeDocker(t, "")
	for host, local := range map[string]bool{
		"": true, "unix:///var/run/docker.sock": true, "tcp://10.0.0.1:2376": false, "SSH://user@host": false,
	} {
		t.Setenv("DOCKER_HOST", host)
		for _, docker := range []isolateddocker.CLI{{}, {Env: []string{"DOCKER_HOST=" + host}}} {
			_, err := docker.Run(t.Context(), nil, "version")
			if local {
				require.NoError(t, err, host)
				require.NoError(t, os.Remove(filepath.Join(dir, "calls")))
				continue
			}
			require.ErrorContains(t, err, "local Docker daemon", host)
			require.NoFileExists(t, filepath.Join(dir, "calls"), host)
		}
	}
}

func TestInfoAcceptsOnlySupportedDaemons(t *testing.T) {
	dir := fakeDocker(t, "cat info")
	for _, tc := range []struct{ out, arch, wantErr string }{
		{"x86_64\nid-1\nname=seccomp,profile=builtin ", "amd64", ""},
		{"aarch64\nid-1\n", "arm64", ""},
		{"riscv64\nid-1\n", "", "architecture"},
		{"x86_64\n\n", "", "empty daemon ID"},
		{"x86_64\nid-1\nname=seccomp name=rootless ", "", "name=rootless"},
		{"x86_64\nid-1\nname=userns,mode=x ", "", "name=userns"},
	} {
		if strings.HasPrefix(tc.wantErr, "name=") && runtime.GOOS != "linux" {
			continue // Only Linux daemons are checked for remapped UIDs.
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "info"), []byte(tc.out), 0o600))
		info, err := isolateddocker.CLI{}.Info(t.Context())
		if tc.wantErr != "" {
			require.ErrorContains(t, err, tc.wantErr)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, isolateddocker.Info{Arch: tc.arch, DaemonID: "id-1"}, info)
	}
}

func TestCreateRequiresOneContainerID(t *testing.T) {
	fakeDocker(t, `shift; printf '%s\n' "$*"`)
	id, err := isolateddocker.CLI{}.Create([]string{"create", "abc"})
	require.NoError(t, err)
	require.Equal(t, "abc", id)
	for _, args := range [][]string{{"create"}, {"create", "warning", "abc"}} {
		_, err := isolateddocker.CLI{}.Create(args)
		require.ErrorContains(t, err, "unexpected container ID")
	}
}

// Removal is proven only by an empty listing from the daemon that ran the container.
func TestRemoveAndVerify(t *testing.T) {
	for _, tc := range []struct{ name, daemon, rm, wantErr string }{
		{"removed", "id-1", ": > containers", ""},
		{"concurrent remover wins", "id-1", ": > containers; exit 1", ""},
		{"removal fails", "id-1", "echo busy >&2; exit 1", "busy"},
		{"containers survive", "id-1", ":", "still present: c1, c2"},
		{"listing fails", "id-1", "rm containers", "docker ps"},
		{"another daemon", "id-2", "", `belongs to Docker daemon "id-2"`},
		{"unrecorded daemon", "", "", "cannot identify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fakeDocker(t, "case \"$1\" in info) echo id-1 ;; ps) cat containers ;; rm) "+tc.rm+"\n;; esac")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "containers"), []byte("c1\nc2\n"), 0o600))
			err := isolateddocker.RunContainers{DaemonID: tc.daemon, RunID: "run-1"}.RemoveAndVerify()
			calls, _ := os.ReadFile(filepath.Join(dir, "calls")) // #nosec G304 -- test fixture path.
			if tc.rm == "" {
				require.NotContains(t, string(calls), "rm ")
			} else {
				require.Contains(t, string(calls), "--filter label=al.run_id=run-1\nrm -f c1 c2\n")
			}
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

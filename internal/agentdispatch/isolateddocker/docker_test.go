package isolateddocker

import (
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func fakeDocker(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "")
	require.NoError(t, os.WriteFile("docker", []byte("#!/bin/sh\necho \"$*\" >> calls\n"+script+"\n"), 0o700)) // #nosec G306 -- test-owned executable.
}

func TestLocalDaemonRequired(t *testing.T) {
	fakeDocker(t, "exit 0")
	for _, host := range []string{"tcp://10.0.0.1:2376", "SSH://user@host"} {
		t.Setenv("DOCKER_HOST", host)
		_, err := CLI{}.Run(t.Context(), nil, "version")
		require.ErrorContains(t, err, "local Docker daemon")
		t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
		_, err = CLI{Env: []string{"DOCKER_HOST=" + host}}.Run(t.Context(), nil, "version")
		require.ErrorContains(t, err, "local Docker daemon")
	}
	require.NoFileExists(t, "calls")
	require.NoError(t, CLI{}.CheckLocal())
	require.NoError(t, CLI{Env: []string{}}.CheckLocal())
}

func TestInfo(t *testing.T) {
	fakeDocker(t, `printf '%s\n' "$REPLY"`)
	for reply, arch := range map[string]string{"x86_64\nid-1\nname=seccomp": "amd64", "aarch64\nid-1": "arm64"} {
		t.Setenv("REPLY", reply)
		info, err := CLI{}.Info(t.Context())
		require.NoError(t, err)
		require.Equal(t, Info{Arch: arch, DaemonID: "id-1"}, info)
	}
	unsupported := map[string]string{"riscv64\nid-1": "architecture", "x86_64\n": "empty daemon ID"}
	if runtime.GOOS == "linux" {
		unsupported["x86_64\nid-1\nname=seccomp name=rootless"] = "name=rootless"
		unsupported["x86_64\nid-1\nname=userns,mode=x"] = "name=userns"
	}
	for reply, problem := range unsupported {
		t.Setenv("REPLY", reply)
		_, err := CLI{}.Info(t.Context())
		require.ErrorContains(t, err, problem)
	}
}

func TestCreateRequiresOneContainerID(t *testing.T) {
	fakeDocker(t, `printf '%s\n' "$REPLY"`)
	t.Setenv("REPLY", "abc")
	id, err := CLI{}.Create([]string{"create"})
	require.NoError(t, err)
	require.Equal(t, "abc", id)
	for _, reply := range []string{"", "warning\nabc"} {
		t.Setenv("REPLY", reply)
		_, err := CLI{}.Create([]string{"create"})
		require.ErrorContains(t, err, "unexpected container ID")
	}
}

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
			fakeDocker(t, `case "$1" in
				info) echo id-1 ;;
				ps) cat containers ;;
				rm) : > removed; `+tc.rm+`
				;;
			esac`)
			require.NoError(t, os.WriteFile("containers", []byte("c1\nc2\n"), 0o600))
			err := RunContainers{DaemonID: tc.daemon, RunID: "run-1"}.RemoveAndVerify()
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			if tc.rm == "" {
				require.NoFileExists(t, "removed")
				return
			}
			calls, err := os.ReadFile("calls")
			require.NoError(t, err)
			require.Contains(t, string(calls), "--filter label=al.run_id=run-1\nrm -f c1 c2\n")
		})
	}
}

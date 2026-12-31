package isolatedbridge

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

func serve(t *testing.T, home string) (net.Conn, <-chan int) {
	client, server := net.Pipe()
	done := make(chan int, 1)
	cfg := Config{HomeDir: home, HomeSeedDir: t.TempDir(), ProxyListenAddr: "127.0.0.1:0"}
	go func() { done <- Serve(t.Context(), cfg, server, nil) }()
	return client, done
}

func TestUnsafeHandshakeIsRejectedBeforeStaging(t *testing.T) {
	dir := t.TempDir()
	homeDir := filepath.Join(dir, "home")
	for _, bad := range []Handshake{
		{ProviderPath: "sh"},
		{ProviderPath: "/bin/sh", SessionSubdir: ".claude/projects", CredentialRelPath: ".claude/projects/.credentials.json"},
		{ProviderPath: "/bin/sh", SessionSubdir: "."},
		{ProviderPath: "/bin/sh", CredentialRelPath: "."},
		{ProviderPath: "/bin/sh", CredentialRelPath: "../escape"},
	} {
		bad.CredentialBytes = []byte("private-credential")
		client, done := serve(t, homeDir)
		in, out := io.Pipe()
		_, err := StartHost(t.Context(), client, HostConfig{Handshake: bad, Stdin: in, Stdout: out})
		require.ErrorContains(t, err, "isolated container bridge setup failed: ")
		require.NotContains(t, err.Error(), "private-credential")
		require.Equal(t, 1, <-done)
		require.NoDirExists(t, homeDir)
		require.NoFileExists(t, filepath.Join(dir, "escape"))
	}
}

func TestInputFailureRequestsStopWithoutExposingCause(t *testing.T) {
	client, done := serve(t, t.TempDir())
	broken := io.NopCloser(iotest.ErrReader(errors.New("private-input")))
	_, stdout := io.Pipe()
	stopped := false
	host, err := StartHost(t.Context(), client, HostConfig{
		Handshake: Handshake{ProviderPath: "/bin/cat"}, Stdin: broken, Stdout: stdout,
		RequestStop: func() { stopped = true },
	})
	require.NoError(t, err)
	_, err = host.Finish()
	require.True(t, stopped)
	require.EqualError(t, err, "isolated provider input transfer failed after 0 bytes")
	<-done
}

// Every case leaves a descendant in the provider's group that ignores SIGTERM.
func TestServeStopsProviderGroup(t *testing.T) {
	const descendant = `trap '' TERM; echo $$ > child.tmp; mv child.tmp child; `
	for _, tc := range []struct {
		name, child, leader string
		disconnect          bool
		code                int
		drained             bool
		output              string
	}{
		{"disconnect is graceful then forced", "exec sleep 30", `trap 'echo graceful > stopped; exit 7' TERM; echo ready; while :; do sleep 0.05; done`, true, 7, false, "ready\n"},
		{"late descendant output drains", "sleep 0.3; echo late", "echo early; exit 3", false, 3, true, "early\nlate\n"},
		{"held stdout is cut off", "exec sleep 30", "echo early; exit 3", false, 3, false, "early\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			client, done := serve(t, dir)
			stdout, hostOut := io.Pipe()
			script := "cd " + dir + "\n(exec sh -c '" + strings.ReplaceAll(descendant+tc.child, "'", `'\''`) + "') &\nwhile [ ! -f child ]; do sleep 0.01; done\n" + tc.leader
			host, err := StartHost(t.Context(), client, HostConfig{
				Handshake: Handshake{ProviderPath: "/bin/sh", ProviderArgs: []string{"-c", script}},
				Stdin:     io.NopCloser(strings.NewReader("")), Stdout: hostOut,
			})
			require.NoError(t, err)
			first := make([]byte, len("ready\n"))
			_, err = io.ReadFull(stdout, first)
			require.NoError(t, err)
			if tc.disconnect {
				require.NoError(t, client.Close())
			}
			rest, _ := io.ReadAll(stdout)
			require.Equal(t, tc.output, string(first)+string(rest))
			require.Equal(t, tc.code, <-done)
			drained, _ := host.Finish()
			require.Equal(t, tc.drained, drained)
			if tc.disconnect {
				require.FileExists(t, filepath.Join(dir, "stopped"))
			}
			data, err := os.ReadFile(filepath.Join(dir, "child")) // #nosec G304 -- test-owned path.
			require.NoError(t, err)
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			require.NoError(t, err)
			require.Eventually(t, func() bool { return ownedprocess.ProvenDead(pid, "") }, 5*time.Second, 10*time.Millisecond)
		})
	}
}

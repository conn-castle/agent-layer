package isolatedbridge

import (
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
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

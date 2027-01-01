package isolatedbridge

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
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

func TestCloseDuringFailedPromptWrite(t *testing.T) {
	for name, pending := range map[string]bool{"pending": true, "failed": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bridgeIn, hostOut := io.Pipe()
				hostIn, bridgeOut := io.Pipe()
				transport := newIsolatedMuxTransport(&Stdio{hostIn, hostOut})
				go func() {
					_, _ = io.WriteString(bridgeOut, "provider error")
					_ = bridgeOut.Close()
				}()
				if !pending {
					_ = bridgeIn.Close()
				}
				go func() { _, _ = io.WriteString(transport, "late prompt") }()
				synctest.Wait()
				go func() {
					transport.stopWrites()
					_ = transport.Close()
				}()
				synctest.Wait()
				_ = bridgeIn.Close()
				synctest.Wait()
				got, _ := io.ReadAll(transport)
				require.Equal(t, "provider error", string(got))
			})
		})
	}
}

func TestHostDrainsAfterFailedWindowUpdate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command Handshake
		exit    int
	}{
		{"confirmed", Handshake{ProviderPath: "/bin/cat"}, 0},
		{"no receipt", Handshake{ProviderPath: "/bin/sh", ProviderArgs: []string{"-c", "cat; kill -KILL $$"}}, 137},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, done := serve(t, t.TempDir())
			// Hold EOF open after the bridge exits so the window update hits a
			// broken pipe before yamux notices the disconnect on its read side.
			hostIn, relay := io.Pipe()
			go func() { _, _ = io.Copy(relay, client) }()
			output, stdout := io.Pipe()
			want := strings.Repeat("x", 128<<10) + "final\n"
			var outputErr error
			host, err := StartHost(t.Context(), &Stdio{hostIn, client}, HostConfig{
				Handshake: tc.command, Stdin: io.NopCloser(strings.NewReader(want)),
				Stdout: stdout, OutputError: func(err error) { outputErr = err },
			})
			require.NoError(t, err)
			require.Equal(t, tc.exit, <-done)
			got, _ := io.ReadAll(output)
			drained, err := host.Finish()
			require.NoError(t, err)
			require.Equal(t, tc.exit == 0, drained)
			require.True(t, want == string(got), "got %d of %d bytes", len(got), len(want))
			if drained {
				require.NoError(t, outputErr)
			} else {
				require.ErrorContains(t, outputErr, "timed out")
			}
		})
	}
}

func TestServeStopsProviderGroup(t *testing.T) {
	// The descendant inherits ignored SIGTERM. On disconnect only the
	// leader can exit gracefully, and its trap distinguishes TERM from KILL.
	for _, tc := range []struct {
		name, child, leader string
		disconnect          bool
		code                int
		drained             bool
		output              string
	}{
		{"disconnect is graceful then forced", "exec sleep 30", "wait", true, 7, false, ""},
		{"late descendant output drains", "sleep 0.3; echo late", "echo early; exit 3", false, 3, true, "early\nlate\n"},
		{"held stdout is cut off", "exec sleep 30", "echo early; exit 3", false, 3, false, "early\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, done := serve(t, t.TempDir())
			stdout, hostOut := io.Pipe()
			script := "trap '' TERM; (" + tc.child + ") & trap 'exit 7' TERM; echo $!; " + tc.leader
			host, err := StartHost(t.Context(), client, HostConfig{
				Handshake: Handshake{ProviderPath: "/bin/sh", ProviderArgs: []string{"-c", script}},
				Stdin:     io.NopCloser(strings.NewReader("")), Stdout: hostOut,
			})
			require.NoError(t, err)
			out := bufio.NewReader(stdout)
			var pid int
			_, err = fmt.Fscanln(out, &pid)
			require.NoError(t, err)
			if tc.disconnect {
				require.NoError(t, client.Close())
			}
			output, err := io.ReadAll(out)
			require.NoError(t, err)
			require.Equal(t, tc.output, string(output))
			require.Equal(t, tc.code, <-done)
			drained, err := host.Finish()
			require.NoError(t, err)
			require.Equal(t, tc.drained, drained)
			require.Eventually(t, func() bool { return ownedprocess.ProvenDead(pid, "") }, 5*time.Second, 10*time.Millisecond)
		})
	}
}

// heldWrites delivers what the host writes once the bridge is ready, but
// reports each write as done only after the session ends.
type heldWrites struct {
	net.Conn
	ready  atomic.Bool
	closed chan struct{}
}

func (c *heldWrites) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if bytes.Contains(p[:n], []byte(`"ok":true`)) {
		c.ready.Store(true)
	}
	return n, err
}

func (c *heldWrites) Write(p []byte) (int, error) {
	hold := c.ready.Load()
	n, err := c.Conn.Write(p)
	if hold {
		<-c.closed
	}
	return n, err
}

func (c *heldWrites) Close() error {
	defer close(c.closed)
	return c.Conn.Close()
}

// A provider can exit before the host's first write after the handshake returns.
func TestHostKeepsOutputOfProviderThatExitsAtOnce(t *testing.T) {
	client, done := serve(t, t.TempDir())
	output, stdout := io.Pipe()
	host, err := StartHost(t.Context(), &heldWrites{Conn: client, closed: make(chan struct{})}, HostConfig{
		Handshake: Handshake{ProviderPath: "/bin/echo", ProviderArgs: []string{"early"}},
		Stdin:     io.NopCloser(strings.NewReader("")), Stdout: stdout,
	})
	require.NoError(t, err)
	got, _ := io.ReadAll(output)
	require.Equal(t, "early\n", string(got))
	require.Equal(t, 0, <-done)
	drained, err := host.Finish()
	require.NoError(t, err)
	require.True(t, drained)
}

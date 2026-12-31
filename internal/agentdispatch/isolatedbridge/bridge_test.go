package isolatedbridge_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/connectproxy"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
)

// TestMain lets fixture scripts run this binary as an MCP relay, or as an MCP
// server whose helper outlives it in another process group holding its output.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "--mcp-socket" {
		os.Exit(isolatedbridge.RelayMCPSocket(context.Background(), os.Args[2], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) == 3 && os.Args[1] == "--detached-helper" {
		helper := exec.Command("sleep", "60")
		helper.Stdout, helper.Stderr = os.Stdout, os.Stderr
		helper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if helper.Start() != nil || os.WriteFile(os.Args[2], []byte(strconv.Itoa(helper.Process.Pid)), 0o600) != nil { // #nosec G703 -- path passed by TestMCPRelay.
			os.Exit(1)
		}
		fmt.Println("detached-ok")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type bridge struct {
	*testing.T
	dir string
	cfg isolatedbridge.Config
}

func newBridge(t *testing.T) *bridge {
	// t.TempDir can exceed the kernel's Unix socket path limit.
	mcpDir, err := os.MkdirTemp("/tmp", "al-mcp-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(mcpDir) })
	dir := t.TempDir()
	return &bridge{t, dir, isolatedbridge.Config{
		HomeDir: filepath.Join(dir, "home"), WorkDir: dir, SessionMountDir: filepath.Join(dir, "session"),
		MCPSocketDir: mcpDir, ProxyListenAddr: "127.0.0.1:0",
	}}
}

func (b *bridge) script(name, body string) string {
	path := filepath.Join(b.dir, name)
	// A concurrent fork can inherit the writable descriptor and fail exec with ETXTBSY.
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	require.NoError(b, os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700)) // #nosec G306 -- test-owned executable fixture.
	return path
}

// read waits for a script to write its one-line file and returns the line.
func (b *bridge) read(name string) string {
	var data []byte
	require.Eventually(b, func() bool {
		data, _ = os.ReadFile(filepath.Join(b.dir, name)) // #nosec G304 -- test fixture path.
		return len(data) > 0
	}, 5*time.Second, 10*time.Millisecond, name)
	return strings.TrimSpace(string(data))
}

func (b *bridge) serve() (net.Conn, <-chan int) {
	client, server := net.Pipe()
	exit := make(chan int, 1)
	go func() {
		defer close(exit)
		exit <- isolatedbridge.Serve(b.Context(), b.cfg, server, os.Stderr)
	}()
	return client, exit
}

type result struct {
	drained  bool
	inputErr error
	code     int
}

type session struct {
	out    *os.File
	exit   <-chan int
	cancel func()
	finish func() result
}

func (b *bridge) start(handshake isolatedbridge.Handshake, wrapper string, input io.ReadCloser, requestStop func()) session {
	out, writer, err := os.Pipe()
	require.NoError(b, err)
	require.NoError(b, out.SetReadDeadline(time.Now().Add(10*time.Second)))
	cfg := isolatedbridge.HostConfig{
		Handshake: handshake, Proxy: connectproxy.New("api.example.com"), Stdin: input, Stdout: writer,
		RequestStop: requestStop, OutputError: func(err error) { b.Errorf("unexpected output failure: %v", err) },
	}
	if requestStop == nil {
		cfg.RequestStop = func() { b.Error("unexpected stop request") }
	}
	if wrapper != "" {
		cfg.MCPCommand = func(server string) *exec.Cmd { return exec.Command(wrapper, server) } //nolint:noctx // the bridge owns the wrapper's lifetime.
	}
	client, exit := b.serve()
	ctx, cancel := context.WithCancel(b.Context())
	host, err := isolatedbridge.StartHost(ctx, client, cfg)
	require.NoError(b, err)
	s := session{out: out, exit: exit, cancel: cancel, finish: sync.OnceValue(func() result {
		done := make(chan result, 1)
		go func() {
			var r result
			r.drained, r.inputErr = host.Finish()
			r.code = <-exit
			done <- r
		}()
		select {
		case r := <-done:
			return r
		case <-time.After(5 * time.Second):
			b.Error("bridge shutdown timed out")
			return result{code: -1}
		}
	})}
	b.Cleanup(func() { cancel(); s.finish(); _ = out.Close() })
	return s
}

func text(data string) io.ReadCloser { return io.NopCloser(strings.NewReader(data)) }

func piped(t *testing.T, data string) io.ReadCloser {
	r, w, err := os.Pipe()
	require.NoError(t, err)
	go func() { _, _ = io.WriteString(w, data); _ = w.Close() }()
	return r
}

func groupDead(pgid int) bool { return errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) }

func TestProviderRunsInStagedHome(t *testing.T) {
	b := newBridge(t)
	b.cfg.HomeSeedDir = filepath.Join(b.dir, "seed")
	require.NoError(t, os.MkdirAll(filepath.Join(b.cfg.HomeSeedDir, ".claude"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(b.cfg.HomeSeedDir, ".claude", "seeded"), []byte("seed"), 0o600))
	t.Setenv("AL_TEST_BRIDGE_SECRET", "leaked")
	self, err := os.Executable()
	require.NoError(t, err)
	provider := b.script("provider", fmt.Sprintf(`set -eu
[ -z "${AL_TEST_BRIDGE_SECRET+x}" ]
cd "$HOME/.claude"
echo "$(cat)|$(cat seeded)|$(cat .credentials.json)|$(readlink projects)|$(echo ping | %q --mcp-socket %q)"
exit 7
`, self, isolatedbridge.MCPSocketPath(b.cfg.MCPSocketDir, "tools")))
	s := b.start(isolatedbridge.Handshake{ // #nosec G101 -- synthetic credential.
		CredentialRelPath: ".claude/.credentials.json", CredentialBytes: []byte("cred"), SessionSubdir: ".claude/projects",
		ProviderPath: provider, AllowedMCPServers: []string{"tools"}, ExtraEnv: []string{"HOME=/escape"},
	}, b.script("wrapper", "sed \"s/^/$1:/\"\n"), text("prompt"), nil)
	out, err := io.ReadAll(s.out)
	require.NoError(t, err)
	require.Equal(t, "prompt|seed|cred|"+b.cfg.SessionMountDir+"|tools:ping\n", string(out))
	require.Equal(t, result{drained: true, code: 7}, s.finish())
	info, err := os.Stat(filepath.Join(b.cfg.HomeDir, ".claude", ".credentials.json"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestUnsafeHandshakeIsRejectedBeforeStaging(t *testing.T) {
	b := newBridge(t)
	for _, bad := range []isolatedbridge.Handshake{
		{ProviderPath: "sh"},
		{ProviderPath: "/bin/sh", SessionSubdir: ".claude/projects", CredentialRelPath: ".claude/projects/.credentials.json"},
		{ProviderPath: "/bin/sh", SessionSubdir: "."},
		{ProviderPath: "/bin/sh", CredentialRelPath: "."},
		{ProviderPath: "/bin/sh", CredentialRelPath: "../escape"},
	} {
		bad.CredentialBytes = []byte("private-credential")
		client, exit := b.serve()
		in, out := io.Pipe()
		_, err := isolatedbridge.StartHost(t.Context(), client, isolatedbridge.HostConfig{Handshake: bad, Stdin: in, Stdout: out})
		require.ErrorContains(t, err, "isolated container bridge setup failed: ")
		require.NotContains(t, err.Error(), "private-credential")
		require.Equal(t, 1, <-exit)
		require.NoDirExists(t, b.cfg.HomeDir)
		require.NoFileExists(t, filepath.Join(b.dir, "escape"))
	}
}

func TestProviderInputAndOutputDrain(t *testing.T) {
	b := newBridge(t)
	cat := isolatedbridge.Handshake{ProviderPath: "/bin/cat"}

	// The reply fits in yamux but backs up the stdout pipe. Cancelling after a
	// successful exit must leave it available to a slow reader.
	reply := strings.Repeat("x", 128<<10) + "final\n"
	s := b.start(cat, "", piped(t, reply), nil)
	require.Zero(t, <-s.exit)
	s.cancel()
	out, err := io.ReadAll(s.out)
	require.NoError(t, err)
	require.True(t, reply == string(out), "got %d bytes, want %d", len(out), len(reply))
	require.Equal(t, result{drained: true}, s.finish())

	// Exit after one line with more than a full yamux window still pending.
	input := "private-input\n" + strings.Repeat("x", 2<<20)
	for _, source := range []io.ReadCloser{text(input), piped(t, input)} {
		s := b.start(isolatedbridge.Handshake{ProviderPath: "/bin/sh", ProviderArgs: []string{"-c", "read -r line"}}, "", source, nil)
		_, err := io.ReadAll(s.out)
		require.NoError(t, err)
		r := s.finish()
		require.ErrorContains(t, r.inputErr, "isolated provider input")
		require.NotContains(t, r.inputErr.Error(), "private-input")
		require.True(t, r.drained)
		require.Zero(t, r.code)
	}

	// A local read failure must request a stop without exposing its cause.
	broken, writer := io.Pipe()
	require.NoError(t, writer.CloseWithError(errors.New("private-input")))
	stopRequested := false
	r := b.start(cat, "", broken, func() { stopRequested = true }).finish()
	require.True(t, stopRequested)
	require.EqualError(t, r.inputErr, "isolated provider input transfer failed after 0 bytes")
}

func TestMuxCloseKillsProviderGroup(t *testing.T) {
	b := newBridge(t)
	s := b.start(isolatedbridge.Handshake{ProviderPath: b.script("sleeper", "echo $$ > pid\nsleep 60\n")}, "", text("prompt"), nil)
	pid, err := strconv.Atoi(b.read("pid"))
	require.NoError(t, err)
	s.cancel()
	r := s.finish()
	require.NoError(t, r.inputErr)
	require.False(t, r.drained)
	require.NotZero(t, r.code)
	require.True(t, groupDead(pid), "provider group survived mux close")
}

func TestMCPRelay(t *testing.T) {
	b := newBridge(t)
	sleeper := isolatedbridge.Handshake{ProviderPath: b.script("sleeper", "exec sleep 60\n"), AllowedMCPServers: []string{"tools"}}
	dial := func() net.Conn {
		conn, err := net.Dial("unix", isolatedbridge.MCPSocketPath(b.cfg.MCPSocketDir, "tools"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		return conn
	}
	stop := func(s session) { s.cancel(); require.NoError(t, s.finish().inputErr) }
	request := func(wrapper string, beforeRead func()) string {
		s := b.start(sleeper, wrapper, text(""), nil)
		conn := dial()
		_, err := io.WriteString(conn, "request\n")
		require.NoError(t, err)
		beforeRead()
		reply, err := io.ReadAll(conn)
		require.NoError(t, err)
		_ = conn.Close()
		stop(s)
		return string(reply)
	}

	// A socket alone cannot launch a server without a staged wrapper.
	require.Empty(t, request("", func() {}))

	// A reply larger than yamux's 256 KiB window must survive a server that
	// exits before the client starts reading.
	large := strings.Repeat("x", 280<<10)
	require.NoError(t, os.WriteFile(filepath.Join(b.dir, "large"), []byte(large), 0o600))
	reply := request(b.script("fast", fmt.Sprintf("cd %q\nread -r _\ncat large\necho 1 > exited\n", b.dir)), func() {
		b.read("exited")
		time.Sleep(100 * time.Millisecond)
	})
	require.True(t, reply == large, "got %d bytes, want %d", len(reply), len(large))

	// A helper that keeps the server's output open cannot delay the reply or shutdown.
	self, err := os.Executable()
	require.NoError(t, err)
	pidFile := filepath.Join(b.dir, "helper.pid")
	require.Equal(t, "detached-ok\n", request(b.script("detached", fmt.Sprintf("read -r _\nexec %q --detached-helper %q\n", self, pidFile)), func() {}))
	helper, err := strconv.Atoi(b.read("helper.pid"))
	require.NoError(t, err)
	require.False(t, groupDead(helper), "helper must outlive the relay for this case")
	require.NoError(t, syscall.Kill(-helper, syscall.SIGKILL))

	// With all 32 wrapper slots busy, the next request closes without a wrapper.
	s := b.start(sleeper, b.script("blocking", "echo ready\nexec cat >/dev/null\n"), text(""), nil)
	for range 32 {
		line, err := bufio.NewReader(dial()).ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "ready\n", line)
	}
	extra, err := io.ReadAll(dial())
	require.NoError(t, err)
	require.Empty(t, extra)
	stop(s)
}

// A client that ignores the proxy's 403 and EOF must not hang bridge shutdown.
func TestHalfClosedProxyClientDoesNotBlockShutdown(t *testing.T) {
	b := newBridge(t)
	s := b.start(isolatedbridge.Handshake{ProviderPath: b.script("sleeper", "echo \"$HTTPS_PROXY\" > proxy\nexec sleep 60\n")}, "", text(""), nil)
	conn, err := net.Dial("tcp", strings.TrimPrefix(b.read("proxy"), "http://"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = io.WriteString(conn, "CONNECT evil.example:443 HTTP/1.1\r\n\r\n")
	require.NoError(t, err)
	status, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, status, "HTTP/1.1 403 ")
	s.cancel()
	require.NoError(t, s.finish().inputErr)
}

// failSignal reports a failed write after giving the session time to close.
type failSignal struct {
	io.WriteCloser
	failed chan struct{}
}

func (w *failSignal) Write(p []byte) (int, error) {
	n, err := w.WriteCloser.Write(p)
	if err != nil {
		time.AfterFunc(20*time.Millisecond, func() { close(w.failed) })
	}
	return n, err
}

// A provider can exit before a busy host sends its input or reads its output.
// The failed input write must not discard that output or wait forever for EOF.
func TestOutputSurvivesInputWriteFailure(t *testing.T) {
	for name, stdoutHeldOpen := range map[string]bool{"stdout closes": false, "helper holds stdout open": true} {
		t.Run(name, func(t *testing.T) {
			bridgeIn, hostOut := io.Pipe()
			bridgeOutput, bridgeOut := io.Pipe()
			hostIn, relay := io.Pipe()
			stdout, stdoutWrite := io.Pipe()
			input, inputWrite, err := os.Pipe()
			require.NoError(t, err)
			t.Cleanup(func() { _ = errors.Join(relay.Close(), stdout.Close(), input.Close(), inputWrite.Close()) })
			cfg := isolatedbridge.Config{HomeDir: t.TempDir(), ProxyListenAddr: "127.0.0.1:0"}
			go isolatedbridge.Serve(t.Context(), cfg, &isolatedbridge.Stdio{ReadCloser: bridgeIn, WriteCloser: bridgeOut}, nil)
			signal := &failSignal{WriteCloser: hostOut, failed: make(chan struct{})}
			go func() {
				// Hold the provider's output until the bridge exits and input fails.
				var held bytes.Buffer
				buf := make([]byte, 4096)
				for err := error(nil); err == nil; {
					var n int
					n, err = bridgeOutput.Read(buf)
					if held.Len() > 0 || bytes.Contains(buf[:n], []byte("kept")) {
						held.Write(buf[:n])
					} else {
						_, _ = relay.Write(buf[:n])
					}
				}
				_, _ = io.WriteString(inputWrite, "late")
				select {
				case <-signal.failed:
				case <-t.Context().Done():
				}
				_, _ = held.WriteTo(relay)
				if !stdoutHeldOpen {
					_ = relay.Close()
				}
			}()
			host, err := isolatedbridge.StartHost(t.Context(), &isolatedbridge.Stdio{ReadCloser: hostIn, WriteCloser: signal}, isolatedbridge.HostConfig{
				Handshake: isolatedbridge.Handshake{ProviderPath: "/bin/sh", ProviderArgs: []string{"-c", "printf kept"}},
				Stdin:     input, Stdout: stdoutWrite,
				RequestStop: func() { t.Error("disconnect requested provider termination") },
				OutputError: func(err error) { t.Error(err) },
			})
			require.NoError(t, err)
			out, err := io.ReadAll(stdout)
			require.NoError(t, err)
			require.Equal(t, "kept", string(out))
			drained, failure := host.Finish()
			require.ErrorContains(t, failure, "isolated provider input")
			require.True(t, drained, "drain confirmation was lost")
		})
	}
}

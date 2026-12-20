package agentdispatch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
)

const (
	isolatedProxyHeaderTimeout = 15 * time.Second
	isolatedProxyDialTimeout   = 30 * time.Second
	isolatedProxyMaxHeaderLen  = 16 * 1024
)

// isolatedAllowedHosts returns the narrow first-party provider inference
// host:port allowlist for opaque CONNECT tunneling in isolated mode. Only port
// 443 inference hosts are permitted; OAuth token-refresh endpoints are excluded
// so a sandboxed client with read-only host credentials can never spend or
// rotate single-use host refresh tokens.
func isolatedAllowedHosts(agent string) map[string]bool {
	switch agent {
	case AgentClaude:
		return map[string]bool{
			"api.anthropic.com:443": true,
		}
	case AgentCodex:
		return map[string]bool{
			"chatgpt.com:443": true,
		}
	case AgentAntigravity:
		return map[string]bool{
			"daily-cloudcode-pa.googleapis.com:443": true,
		}
	case AgentGrok:
		return map[string]bool{
			"cli-chat-proxy.grok.com:443": true,
		}
	case AgentMuse:
		return map[string]bool{
			"api.meta.ai:443": true,
		}
	default:
		return nil
	}
}

// connTracker serves accepted connections and force-closes every tracked
// connection on shutdown so no tunnel or bridge outlives its isolated run.
type connTracker struct {
	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

// serve accepts connections until ln closes, handling each on its own goroutine.
func (t *connTracker) serve(ln net.Listener, handle func(net.Conn)) {
	t.wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil || !t.add(conn) {
				return
			}
			t.wg.Go(func() {
				defer t.remove(conn)
				handle(conn)
			})
		}
	})
}

func (t *connTracker) add(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		_ = c.Close()
		return false
	}
	if t.conns == nil {
		t.conns = make(map[net.Conn]struct{})
	}
	t.conns[c] = struct{}{}
	return true
}

func (t *connTracker) remove(c net.Conn) {
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
	_ = c.Close()
}

// shutdown closes all tracked connections and waits for their handlers. The
// caller closes the listeners first.
func (t *connTracker) shutdown() {
	t.mu.Lock()
	t.closed = true
	for c := range t.conns {
		_ = c.Close()
	}
	t.mu.Unlock()
	t.wg.Wait()
}

type isolatedConnectProxy struct {
	allowed map[string]bool
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	ln      net.Listener
	conns   connTracker
}

func startIsolatedConnectProxy(sockPath string, allowed map[string]bool, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (*isolatedConnectProxy, error) {
	if len(allowed) == 0 {
		return nil, exitError(ExitConfig, "isolated proxy requires a non-empty provider host allowlist")
	}
	if dial == nil {
		d := &net.Dialer{Timeout: isolatedProxyDialTimeout}
		dial = d.DialContext
	}
	ln, err := listenIsolatedSocket(sockPath)
	if err != nil {
		return nil, wrapExitError(ExitConfig, "bind isolated proxy socket", err)
	}
	p := &isolatedConnectProxy{allowed: allowed, dial: dial, ln: ln}
	p.conns.serve(ln, p.handleConn)
	return p, nil
}

// listenIsolatedSocket binds an owner-only Unix socket at sockPath.
func listenIsolatedSocket(sockPath string) (net.Listener, error) {
	_ = os.Remove(sockPath)
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", sockPath)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, err
	}
	return ln, nil
}

func (p *isolatedConnectProxy) handleConn(client net.Conn) {
	_ = client.SetReadDeadline(time.Now().Add(isolatedProxyHeaderTimeout))
	br := bufio.NewReader(io.LimitReader(client, isolatedProxyMaxHeaderLen))
	reqLine, err := br.ReadString('\n')
	if err != nil {
		return
	}
	reqLine = strings.TrimRight(reqLine, "\r\n")
	parts := strings.Split(reqLine, " ")
	if len(parts) < 2 {
		_, _ = io.WriteString(client, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	// Drain request headers through the blank line.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	if !strings.EqualFold(parts[0], "CONNECT") {
		_, _ = io.WriteString(client, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	target := strings.ToLower(strings.TrimSpace(parts[1]))
	if !p.allowed[target] {
		_, _ = io.WriteString(client, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), isolatedProxyDialTimeout)
	upstream, err := p.dial(ctx, "tcp", target)
	cancel()
	if err != nil {
		_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	if !p.conns.add(upstream) {
		return
	}
	defer p.conns.remove(upstream)

	_ = client.SetReadDeadline(time.Time{})
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	// Flush any bytes already buffered by bufio.Reader (if pipelined) then splice.
	if buffered := br.Buffered(); buffered > 0 {
		if _, err := io.CopyN(upstream, br, int64(buffered)); err != nil {
			return
		}
	}
	spliceConns(client, upstream)
}

func spliceConns(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	copyOne := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		closeConnWrite(dst)
	}
	go copyOne(b, a)
	go copyOne(a, b)
	wg.Wait()
}

func closeConnWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

func (p *isolatedConnectProxy) Close() error {
	if p == nil {
		return nil
	}
	err := p.ln.Close()
	p.conns.shutdown()
	return err
}

// IsolatedExecExitError reports the raw exit code of a provider launched by
// `al __dispatch-isolated-exec` so the CLI exits silently with that exact code.
type IsolatedExecExitError struct {
	Code int
}

// Error formats the provider exit code.
func (e *IsolatedExecExitError) Error() string {
	return fmt.Sprintf("isolated provider exited with code %d", e.Code)
}

// RunIsolatedExec is the hidden `al __dispatch-isolated-exec` entry point that
// runs inside Bubblewrap. It opens a private loopback TCP listener forwarding
// raw bytes to the bind-mounted host CONNECT proxy socket, sets proxy env vars,
// executes the provider command, and forwards signals and exit status cleanly.
func RunIsolatedExec(proxySock string, args []string) error {
	if strings.TrimSpace(proxySock) == "" || len(args) == 0 {
		return exitError(ExitUsage, "isolated exec requires --proxy-sock and a target command")
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return wrapExitError(ExitTargetFailure, "bind isolated loopback proxy listener", err)
	}
	defer func() { _ = ln.Close() }()

	// Relay loopback connections to the host proxy socket for the lifetime of
	// this wrapper process, which exits with the provider.
	go func() {
		for {
			local, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer func() { _ = local.Close() }()
				upstream, dialErr := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(context.Background(), "unix", proxySock)
				if dialErr != nil {
					return
				}
				defer func() { _ = upstream.Close() }()
				spliceConns(local, upstream)
			}()
		}
	}()

	proxyURL := "http://" + ln.Addr().String()
	env := os.Environ()
	for _, key := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		env = clients.SetEnv(env, key, proxyURL)
	}
	env = clients.SetEnv(env, "NO_PROXY", "localhost,127.0.0.1")
	env = clients.SetEnv(env, "no_proxy", "localhost,127.0.0.1")

	cmd := exec.CommandContext(context.Background(), args[0], args[1:]...) // #nosec G204 -- target binary is bind-mounted by Agent Layer inside Bubblewrap.
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return wrapExitError(ExitTargetFailure, "start isolated provider", err)
	}

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	doneCh := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigCh:
				_ = cmd.Process.Signal(sig)
			case <-doneCh:
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	close(doneCh)
	signal.Stop(sigCh)

	if waitErr == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		code := exitErr.ExitCode()
		if code < 0 {
			code = 1
		}
		return &IsolatedExecExitError{Code: code}
	}
	return wrapExitError(ExitTargetFailure, "wait for isolated provider", waitErr)
}

// RunIsolatedMCPBridge is the hidden `al __dispatch-isolated-mcp-bridge` entry
// point that runs inside Bubblewrap to connect a provider's stdio MCP transport
// to a trusted host-side MCP server socket.
func RunIsolatedMCPBridge(sockPath string) error {
	if strings.TrimSpace(sockPath) == "" {
		return exitError(ExitUsage, "isolated MCP bridge requires --sock")
	}
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(context.Background(), "unix", sockPath)
	if err != nil {
		return wrapExitError(ExitTargetFailure, "connect to host job MCP socket", err)
	}
	defer func() { _ = conn.Close() }()

	done := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(conn, os.Stdin)
		closeConnWrite(conn)
		done <- copyErr
	}()
	_, outErr := io.Copy(os.Stdout, conn)
	_ = conn.Close()
	<-done
	if outErr != nil && !errors.Is(outErr, net.ErrClosed) {
		return outErr
	}
	return nil
}

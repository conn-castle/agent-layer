//go:build linux

package agentdispatch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	isolatedProxyHeaderLimit = 8192
	isolatedProxyReadTimeout = 10 * time.Second
	isolatedProxyDialTimeout = 15 * time.Second
	isolatedHTTPSPort        = "443"
	proxyStatusBadRequest    = "Bad Request"
	proxyStatusForbidden     = "Forbidden"
)

// isolatedConnectProxy enforces an opaque HTTP CONNECT allowlist over a private
// Unix domain socket. Only CONNECT <allowed-host>:443 is permitted; TLS bytes
// pass through without termination or inspection.
type isolatedConnectProxy struct {
	listener    net.Listener
	allowed     map[string]struct{}
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)

	ctx    context.Context
	cancel context.CancelFunc
	conns  connTracker
}

type connTracker struct {
	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

func (t *connTracker) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

func (t *connTracker) track(conn net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	if t.conns == nil {
		t.conns = make(map[net.Conn]struct{})
	}
	t.conns[conn] = struct{}{}
	return true
}

func (t *connTracker) untrack(conn net.Conn) {
	t.mu.Lock()
	delete(t.conns, conn)
	t.mu.Unlock()
}

func (t *connTracker) closeAll(beforeClose func() error) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		t.wg.Wait()
		return nil
	}
	t.closed = true
	active := make([]net.Conn, 0, len(t.conns))
	for conn := range t.conns {
		active = append(active, conn)
	}
	t.mu.Unlock()

	var err error
	if beforeClose != nil {
		err = beforeClose()
	}
	for _, conn := range active {
		_ = conn.Close()
	}
	t.wg.Wait()
	return err
}

func startIsolatedConnectProxy(
	socketPath string,
	allowed map[string]struct{},
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error),
) (*isolatedConnectProxy, error) {
	if dialContext == nil {
		dialContext = (&net.Dialer{Timeout: isolatedProxyDialTimeout}).DialContext
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("listen on isolated proxy socket: %w", err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil { // #nosec G302 -- restrict Unix socket to current user.
		_ = listener.Close()
		return nil, fmt.Errorf("restrict isolated proxy socket permissions: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	proxy := &isolatedConnectProxy{
		listener:    listener,
		allowed:     allowed,
		dialContext: dialContext,
		ctx:         ctx,
		cancel:      cancel,
	}
	proxy.conns.wg.Add(1)
	go proxy.serve()
	return proxy, nil
}

func (p *isolatedConnectProxy) serve() {
	defer p.conns.wg.Done()
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			if p.conns.isClosed() || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		p.conns.wg.Add(1)
		go func() {
			defer p.conns.wg.Done()
			p.handleConn(conn)
		}()
	}
}

func (p *isolatedConnectProxy) Close() error {
	return p.conns.closeAll(func() error {
		p.cancel()
		err := p.listener.Close()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		return err
	})
}

func (p *isolatedConnectProxy) handleConn(client net.Conn) {
	if !p.conns.track(client) {
		_ = client.Close()
		return
	}
	defer func() {
		p.conns.untrack(client)
		_ = client.Close()
	}()

	if err := client.SetReadDeadline(time.Now().Add(isolatedProxyReadTimeout)); err != nil {
		return
	}
	reader := bufio.NewReaderSize(client, isolatedProxyHeaderLimit)
	host, status, reason := p.parseConnectRequest(reader)
	if status != 0 {
		writeProxyStatus(client, status, reason)
		return
	}

	dialCtx, dialCancel := context.WithTimeout(p.ctx, isolatedProxyDialTimeout)
	// Root the validated FQDN with a trailing dot so DNS search domains and
	// ndots cannot redirect the lookup to a different host.
	upstream, err := p.dialContext(dialCtx, "tcp", net.JoinHostPort(host+".", isolatedHTTPSPort))
	dialCancel()
	if err != nil {
		writeProxyStatus(client, 502, "Bad Gateway")
		return
	}
	if !p.conns.track(upstream) {
		_ = upstream.Close()
		return
	}
	defer func() {
		p.conns.untrack(upstream)
		_ = upstream.Close()
	}()

	if err := client.SetReadDeadline(time.Time{}); err != nil {
		return
	}
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	tunnelStreams(client, reader, upstream)
}

func (p *isolatedConnectProxy) parseConnectRequest(reader *bufio.Reader) (host string, status int, reason string) {
	remaining := isolatedProxyHeaderLimit
	reqLine, ok := readBoundedHeaderLine(reader, &remaining)
	if !ok {
		return "", 400, proxyStatusBadRequest
	}
	parts := strings.Split(reqLine, " ")
	if len(parts) != 3 || (parts[2] != "HTTP/1.1" && parts[2] != "HTTP/1.0") {
		return "", 400, proxyStatusBadRequest
	}
	if parts[0] != "CONNECT" {
		return "", 405, "Method Not Allowed"
	}
	rawHost, port, err := net.SplitHostPort(parts[1])
	if err != nil {
		return "", 400, proxyStatusBadRequest
	}
	canonicalHost, hostErr := validateAllowedHost(rawHost)
	for {
		line, ok := readBoundedHeaderLine(reader, &remaining)
		if !ok {
			return "", 400, proxyStatusBadRequest
		}
		if line == "" {
			break
		}
		name, value, hasColon := strings.Cut(line, ":")
		if !hasColon || strings.TrimSpace(name) == "" {
			return "", 400, proxyStatusBadRequest
		}
		trimmedValue := strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "transfer-encoding":
			return "", 400, proxyStatusBadRequest
		case "content-length":
			if trimmedValue != "0" {
				return "", 400, proxyStatusBadRequest
			}
		case "host":
			if hostErr == nil {
				lowerHost := strings.ToLower(trimmedValue)
				if lowerHost != canonicalHost && lowerHost != net.JoinHostPort(canonicalHost, port) {
					return "", 400, proxyStatusBadRequest
				}
			}
		}
	}
	if hostErr != nil || port != isolatedHTTPSPort {
		return "", 403, proxyStatusForbidden
	}
	if _, permitted := p.allowed[canonicalHost]; !permitted {
		return "", 403, proxyStatusForbidden
	}
	return canonicalHost, 0, ""
}

func readBoundedHeaderLine(reader *bufio.Reader, remaining *int) (string, bool) {
	if *remaining <= 0 {
		return "", false
	}
	raw, err := reader.ReadSlice('\n')
	if err != nil || len(raw) > *remaining {
		return "", false
	}
	*remaining -= len(raw)
	line := strings.TrimSuffix(string(raw), "\n")
	line = strings.TrimSuffix(line, "\r")
	return line, true
}

func writeProxyStatus(conn net.Conn, code int, reason string) {
	_ = conn.SetWriteDeadline(time.Now().Add(isolatedProxyReadTimeout))
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n", code, reason)
	closeWriteConn(conn)
}

func closeWriteConn(conn net.Conn) {
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

func tunnelStreams(a net.Conn, aReader io.Reader, b net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := io.Copy(b, aReader); err != nil {
			_ = a.Close()
			_ = b.Close()
			return
		}
		closeWriteConn(b)
	}()
	if _, err := io.Copy(a, b); err != nil {
		_ = a.Close()
		_ = b.Close()
	} else {
		closeWriteConn(a)
	}
	<-done
}

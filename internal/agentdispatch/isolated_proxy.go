package agentdispatch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	isolatedProxyPort           = "443"
	isolatedProxyMaxTunnels     = 64
	isolatedProxyMaxHeaderBytes = 16 * 1024
	isolatedProxySetupTimeout   = 15 * time.Second
	isolatedProxyDialTimeout    = 15 * time.Second
	isolatedProxyIdleTimeout    = 10 * time.Minute
	httpStatusBadRequest        = "400 Bad Request"
	httpStatusForbidden         = "403 Forbidden"
)

// isolatedProviderHosts maps each supported dispatch provider to the single
// HTTPS destination host its isolated container may tunnel to on port 443.
var isolatedProviderHosts = map[string]string{
	AgentClaude:      "api.anthropic.com",
	AgentCodex:       "chatgpt.com",
	AgentAntigravity: "daily-cloudcode-pa.googleapis.com",
	AgentGrok:        "cli-chat-proxy.grok.com",
	AgentMuse:        "api.meta.ai",
}

func isolatedAllowedHost(agent string) (string, error) {
	host, ok := isolatedProviderHosts[agent]
	if !ok {
		return "", fmt.Errorf("isolated dispatch has no allowed destination host for provider %q", agent)
	}
	return host, nil
}

// isIsolatedPublicIP rejects any non-public address using Go's netip.Addr
// classification without hand-rolled prefix tables.
func isIsolatedPublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	return true
}

// isolatedConnectProxy is a minimal host-side HTTP CONNECT tunnel proxy that
// allows opaque TLS connections to exactly one hardcoded destination host on
// port 443.
type isolatedConnectProxy struct {
	allowedHost    string
	maxHeaderBytes int
	setupTimeout   time.Duration
	dialTimeout    time.Duration
	idleTimeout    time.Duration
	lookupNetIP    func(ctx context.Context, network, host string) ([]netip.Addr, error)
	dialContext    func(ctx context.Context, network, address string) (net.Conn, error)
	sem            chan struct{}
}

func newIsolatedConnectProxy(allowedHost string) *isolatedConnectProxy {
	dialer := &net.Dialer{Timeout: isolatedProxyDialTimeout, KeepAlive: 30 * time.Second}
	return &isolatedConnectProxy{
		allowedHost:    allowedHost,
		maxHeaderBytes: isolatedProxyMaxHeaderBytes,
		setupTimeout:   isolatedProxySetupTimeout,
		dialTimeout:    isolatedProxyDialTimeout,
		idleTimeout:    isolatedProxyIdleTimeout,
		lookupNetIP:    net.DefaultResolver.LookupNetIP,
		dialContext:    dialer.DialContext,
		sem:            make(chan struct{}, isolatedProxyMaxTunnels),
	}
}

func (p *isolatedConnectProxy) handleConn(ctx context.Context, client net.Conn) {
	defer func() { _ = client.Close() }()
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	default:
		writeConnectResponse(client, "503 Service Unavailable")
		return
	}

	stopClient := context.AfterFunc(ctx, func() {
		_ = client.SetDeadline(time.Now())
		_ = client.Close()
	})
	defer stopClient()

	if p.setupTimeout > 0 {
		_ = client.SetDeadline(time.Now().Add(p.setupTimeout))
	}
	br := bufio.NewReaderSize(client, 4096)
	status, err := p.readAndValidateConnect(br)
	if err != nil {
		if status != "" {
			writeConnectResponse(client, status)
		}
		return
	}

	upstream, status := p.dialAllowedHost(ctx)
	if upstream == nil {
		writeConnectResponse(client, status)
		return
	}
	defer func() { _ = upstream.Close() }()
	stopUpstream := context.AfterFunc(ctx, func() {
		_ = upstream.SetDeadline(time.Now())
		_ = upstream.Close()
	})
	defer stopUpstream()

	_ = client.SetDeadline(time.Time{})
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if buffered := br.Buffered(); buffered > 0 {
		if _, err := io.CopyN(upstream, br, int64(buffered)); err != nil {
			return
		}
	}
	relayConnsWithIdleTimeout(client, upstream, p.idleTimeout)
}

func (p *isolatedConnectProxy) readAndValidateConnect(br *bufio.Reader) (string, error) {
	remaining := p.maxHeaderBytes
	if remaining <= 0 {
		remaining = isolatedProxyMaxHeaderBytes
	}
	reqLine, tooLarge, err := readBoundedHTTPLine(br, &remaining)
	if err != nil {
		return httpStatusBadRequest, err
	}
	if tooLarge {
		return "431 Request Header Fields Too Large", errors.New("CONNECT request line too large")
	}
	parts := strings.Split(reqLine, " ")
	if len(parts) != 3 {
		return httpStatusBadRequest, errors.New("malformed CONNECT request line")
	}
	method, target, proto := parts[0], parts[1], parts[2]
	if proto != "HTTP/1.1" && proto != "HTTP/1.0" {
		return httpStatusBadRequest, errors.New("unsupported HTTP version")
	}
	if method != "CONNECT" {
		return "405 Method Not Allowed", errors.New("method not allowed")
	}

	var hostHeader string
	for {
		line, lineTooLarge, lineErr := readBoundedHTTPLine(br, &remaining)
		if lineErr != nil {
			return httpStatusBadRequest, lineErr
		}
		if lineTooLarge {
			return "431 Request Header Fields Too Large", errors.New("CONNECT headers too large")
		}
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "" {
			return httpStatusBadRequest, errors.New("malformed HTTP header")
		}
		trimmedValue := strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "transfer-encoding":
			return httpStatusBadRequest, errors.New("transfer-encoding not allowed on CONNECT")
		case "content-length":
			if trimmedValue != "0" {
				return httpStatusBadRequest, errors.New("request body not allowed on CONNECT")
			}
		case "host":
			hostHeader = trimmedValue
		}
	}

	if !p.allowedTarget(target) {
		return httpStatusForbidden, fmt.Errorf("destination %q is not allowed", target)
	}
	if hostHeader != "" && !strings.EqualFold(hostHeader, p.allowedHost) && !strings.EqualFold(hostHeader, net.JoinHostPort(p.allowedHost, isolatedProxyPort)) {
		return httpStatusForbidden, fmt.Errorf("host header %q does not match allowed destination", hostHeader)
	}
	return "", nil
}

func (p *isolatedConnectProxy) allowedTarget(target string) bool {
	if target == "" || strings.ContainsAny(target, " \t\r\n/@") {
		return false
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil || port != isolatedProxyPort {
		return false
	}
	return strings.EqualFold(host, p.allowedHost)
}

func (p *isolatedConnectProxy) dialAllowedHost(ctx context.Context) (net.Conn, string) {
	dialTimeout := p.dialTimeout
	if dialTimeout <= 0 {
		dialTimeout = isolatedProxyDialTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	// Resolve with a trailing dot so host search domains cannot redirect DNS.
	addrs, err := p.lookupNetIP(dialCtx, "ip", p.allowedHost+".")
	if err != nil || len(addrs) == 0 {
		return nil, "502 Bad Gateway"
	}
	validated := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		if !isIsolatedPublicIP(addr) {
			return nil, httpStatusForbidden
		}
		validated = append(validated, addr.Unmap())
	}
	for _, ip := range validated {
		if dialCtx.Err() != nil {
			break
		}
		conn, dialErr := p.dialContext(dialCtx, "tcp", net.JoinHostPort(ip.String(), isolatedProxyPort))
		if dialErr == nil {
			return conn, ""
		}
	}
	return nil, "502 Bad Gateway"
}

func readBoundedHTTPLine(br *bufio.Reader, remaining *int) (string, bool, error) {
	var buf []byte
	for {
		b, err := br.ReadByte()
		if err != nil {
			return "", false, err
		}
		*remaining--
		if *remaining < 0 {
			return "", true, nil
		}
		if b == '\n' {
			if len(buf) > 0 && buf[len(buf)-1] == '\r' {
				buf = buf[:len(buf)-1]
			}
			return string(buf), false, nil
		}
		buf = append(buf, b)
	}
}

func writeConnectResponse(w io.Writer, status string) {
	_, _ = io.WriteString(w, "HTTP/1.1 "+status+"\r\nConnection: close\r\n\r\n")
}

func halfCloseWrite(c any) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	if ys, ok := c.(*yamux.Stream); ok {
		_ = ys.Close()
		return
	}
	if cl, ok := c.(io.Closer); ok {
		_ = cl.Close()
	}
}

// relayConnsWithIdleTimeout bidirectionally copies bytes between a and b,
// propagating half-close on clean EOF and enforcing an idle deadline across
// both directions when idle > 0.
func relayConnsWithIdleTimeout(a, b net.Conn, idle time.Duration) {
	bump := func() {
		if idle <= 0 {
			return
		}
		deadline := time.Now().Add(idle)
		_ = a.SetDeadline(deadline)
		_ = b.SetDeadline(deadline)
	}
	abort := func() {
		_ = a.SetDeadline(time.Now())
		_ = b.SetDeadline(time.Now())
		_ = a.Close()
		_ = b.Close()
	}
	bump()
	var wg sync.WaitGroup
	copyDir := func(dst, src net.Conn) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := src.Read(buf)
			if n > 0 {
				bump()
				if _, werr := dst.Write(buf[:n]); werr != nil {
					abort()
					return
				}
				bump()
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					halfCloseWrite(dst)
				} else {
					abort()
				}
				return
			}
		}
	}
	wg.Add(2)
	go copyDir(b, a)
	go copyDir(a, b)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

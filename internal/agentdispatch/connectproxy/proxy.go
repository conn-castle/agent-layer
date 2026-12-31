// Package connectproxy handles HTTP CONNECT tunnels to a single HTTPS destination.
package connectproxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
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

// isIsolatedPublicIP rejects any non-public address using Go's netip.Addr
// classification without hand-rolled prefix tables.
func isIsolatedPublicIP(ip netip.Addr) bool {
	// Global unicast excludes invalid, unspecified, loopback, multicast and
	// link-local addresses, but includes private networks.
	return ip.Zone() == "" && ip.IsGlobalUnicast() && !ip.IsPrivate()
}

// Proxy tunnels opaque TLS connections to one configured host on port 443.
type Proxy struct {
	allowedHost string
	lookupNetIP func(ctx context.Context, network, host string) ([]netip.Addr, error)
	dialContext func(ctx context.Context, network, address string) (net.Conn, error)
	sem         chan struct{}
}

// New creates a proxy for one run, restricted to allowedHost on port 443.
func New(allowedHost string) *Proxy {
	dialer := &net.Dialer{Timeout: isolatedProxyDialTimeout, KeepAlive: 30 * time.Second}
	return NewWithNetwork(allowedHost, net.DefaultResolver.LookupNetIP, dialer.DialContext)
}

// NewWithNetwork uses the supplied DNS lookup and TCP dial functions.
// The proxy checks the entire DNS answer before passing a numeric address to dial.
func NewWithNetwork(
	allowedHost string,
	lookup func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) *Proxy {
	return &Proxy{
		allowedHost: allowedHost,
		lookupNetIP: lookup,
		dialContext: dial,
		sem:         make(chan struct{}, isolatedProxyMaxTunnels),
	}
}

// ServeConn handles one CONNECT request and closes client when the tunnel ends.
// Concurrent calls share the proxy's tunnel limit.
func (p *Proxy) ServeConn(ctx context.Context, client net.Conn) {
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

	_ = client.SetDeadline(time.Now().Add(isolatedProxySetupTimeout))
	// Bound the entire request, including read-ahead on an unterminated
	// line. Any buffered tunnel payload is forwarded before direct relay.
	br := bufio.NewReaderSize(io.LimitReader(client, isolatedProxyMaxHeaderBytes+1), isolatedProxyMaxHeaderBytes)
	if status := p.ValidateConnect(br); status != "" {
		writeConnectResponse(client, status)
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
	Relay(client, upstream, isolatedProxyIdleTimeout)
}

// ValidateConnect reads the CONNECT headers and returns an HTTP rejection
// status, or an empty string if the requested destination is allowed.
func (p *Proxy) ValidateConnect(br *bufio.Reader) string {
	remaining := isolatedProxyMaxHeaderBytes
	readLine := func() (string, string) {
		line, err := br.ReadSlice('\n')
		remaining -= len(line)
		if remaining < 0 || errors.Is(err, bufio.ErrBufferFull) {
			return "", "431 Request Header Fields Too Large"
		}
		if err != nil {
			return "", httpStatusBadRequest
		}
		return strings.TrimSuffix(string(line[:len(line)-1]), "\r"), ""
	}
	reqLine, status := readLine()
	if status != "" {
		return status
	}
	parts := strings.Split(reqLine, " ")
	if len(parts) != 3 || (parts[2] != "HTTP/1.1" && parts[2] != "HTTP/1.0") {
		return httpStatusBadRequest
	}
	if parts[0] != "CONNECT" {
		return "405 Method Not Allowed"
	}

	var hostHeader string
	for {
		line, status := readLine()
		if status != "" {
			return status
		}
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "" {
			return httpStatusBadRequest
		}
		trimmedValue := strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "transfer-encoding":
			return httpStatusBadRequest
		case "content-length":
			if trimmedValue != "0" {
				return httpStatusBadRequest
			}
		case "host":
			hostHeader = trimmedValue
		}
	}

	authority := net.JoinHostPort(p.allowedHost, isolatedProxyPort)
	host, port, err := net.SplitHostPort(parts[1])
	if err != nil || port != isolatedProxyPort || !strings.EqualFold(host, p.allowedHost) {
		return httpStatusForbidden
	}
	if hostHeader != "" && !strings.EqualFold(hostHeader, p.allowedHost) && !strings.EqualFold(hostHeader, authority) {
		return httpStatusForbidden
	}
	return ""
}

func (p *Proxy) dialAllowedHost(ctx context.Context) (net.Conn, string) {
	dialCtx, cancel := context.WithTimeout(ctx, isolatedProxyDialTimeout)
	defer cancel()

	// Resolve with a trailing dot so host search domains cannot redirect DNS.
	addrs, err := p.lookupNetIP(dialCtx, "ip", p.allowedHost+".")
	if err != nil || len(addrs) == 0 {
		return nil, "502 Bad Gateway"
	}
	// Reject the entire answer before dialing any address.
	for _, addr := range addrs {
		if !isIsolatedPublicIP(addr) {
			return nil, httpStatusForbidden
		}
	}
	for _, ip := range addrs {
		if dialCtx.Err() != nil {
			break
		}
		conn, dialErr := p.dialContext(dialCtx, "tcp", net.JoinHostPort(ip.Unmap().String(), isolatedProxyPort))
		if dialErr == nil {
			return conn, ""
		}
	}
	return nil, "502 Bad Gateway"
}

func writeConnectResponse(w io.Writer, status string) {
	_, _ = io.WriteString(w, "HTTP/1.1 "+status+"\r\nConnection: close\r\n\r\n")
}

// HalfCloseWrite sends EOF to the peer while preserving reads where supported.
func HalfCloseWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	// yamux.Stream.Close sends FIN while leaving the read side open.
	_ = c.Close()
}

// Relay copies bytes in both directions and closes both connections on return,
// propagating half-close on clean EOF and enforcing an idle deadline across
// both directions when idle > 0.
func Relay(a, b net.Conn, idle time.Duration) {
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
					HalfCloseWrite(dst)
				} else {
					abort()
				}
				return
			}
		}
	}
	wg.Go(func() { copyDir(b, a) })
	copyDir(a, b)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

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

	"github.com/conn-castle/agent-layer/internal/config"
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
// HTTPS destination host its isolated container may tunnel to on port 443 when
// using subscription auth.
var isolatedProviderHosts = map[string]string{
	AgentClaude:      "api.anthropic.com",
	AgentCodex:       "chatgpt.com",
	AgentAntigravity: "daily-cloudcode-pa.googleapis.com",
	AgentGrok:        "cli-chat-proxy.grok.com",
	AgentMuse:        "api.meta.ai",
}

// isolatedAPIKeyProviderHosts maps each supported dispatch provider to the
// single HTTPS destination host its isolated container may tunnel to on port
// 443 when using auth_method = "api_key".
var isolatedAPIKeyProviderHosts = map[string]string{
	AgentClaude:      "api.anthropic.com",
	AgentCodex:       "api.openai.com",
	AgentAntigravity: "generativelanguage.googleapis.com",
	AgentGrok:        "api.x.ai",
	AgentMuse:        "api.meta.ai",
}

func isolatedAllowedHost(agent, authMethod string) (string, error) {
	hosts := isolatedProviderHosts
	if config.EffectiveAuthMethod(authMethod) == config.AuthMethodAPIKey {
		hosts = isolatedAPIKeyProviderHosts
	}
	host, ok := hosts[agent]
	if !ok {
		return "", fmt.Errorf("isolated dispatch has no allowed destination host for provider %q", agent)
	}
	return host, nil
}

// isIsolatedPublicIP rejects any non-public address using Go's netip.Addr
// classification without hand-rolled prefix tables.
func isIsolatedPublicIP(ip netip.Addr) bool {
	// Global unicast excludes invalid, unspecified, loopback, multicast and
	// link-local addresses, but includes private networks.
	return ip.Zone() == "" && ip.IsGlobalUnicast() && !ip.IsPrivate()
}

// isolatedConnectProxy is a minimal host-side HTTP CONNECT tunnel proxy that
// allows opaque TLS connections to exactly one hardcoded destination host on
// port 443.
type isolatedConnectProxy struct {
	allowedHost string
	lookupNetIP func(ctx context.Context, network, host string) ([]netip.Addr, error)
	dialContext func(ctx context.Context, network, address string) (net.Conn, error)
	sem         chan struct{}
}

func newIsolatedConnectProxy(allowedHost string) *isolatedConnectProxy {
	dialer := &net.Dialer{Timeout: isolatedProxyDialTimeout, KeepAlive: 30 * time.Second}
	return &isolatedConnectProxy{
		allowedHost: allowedHost,
		lookupNetIP: net.DefaultResolver.LookupNetIP,
		dialContext: dialer.DialContext,
		sem:         make(chan struct{}, isolatedProxyMaxTunnels),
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

	_ = client.SetDeadline(time.Now().Add(isolatedProxySetupTimeout))
	// Bound the entire request, including read-ahead on an unterminated
	// line. Any buffered tunnel payload is forwarded before direct relay.
	br := bufio.NewReaderSize(io.LimitReader(client, isolatedProxyMaxHeaderBytes+1), isolatedProxyMaxHeaderBytes)
	if status := p.validateConnect(br); status != "" {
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
	relayConnsWithIdleTimeout(client, upstream, isolatedProxyIdleTimeout)
}

func (p *isolatedConnectProxy) validateConnect(br *bufio.Reader) string {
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

func (p *isolatedConnectProxy) dialAllowedHost(ctx context.Context) (net.Conn, string) {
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

func halfCloseWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	// yamux.Stream.Close sends FIN while leaving the read side open.
	_ = c.Close()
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
	wg.Go(func() { copyDir(b, a) })
	copyDir(a, b)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

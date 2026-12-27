package connectproxy_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/connectproxy"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/connectproxy/proxytest"
)

func TestConnectProxy(t *testing.T) {
	const connect = "CONNECT api.example.com:443 HTTP/1.1\r\n"
	proxy := proxytest.Echo(t, "api.example.com")
	// Send payload with the headers and require a reply after FIN.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	server, err := ln.Accept()
	require.NoError(t, err)
	go proxy.ServeConn(t.Context(), server)
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = io.WriteString(conn, connect+"Host: api.example.com:443\r\n\r\nhello-half-close")
	require.NoError(t, err)
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	reply, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 200 Connection Established\r\n\r\necho:hello-half-close", string(reply))

	for _, tc := range []struct{ name, req, want string }{
		{"other host", "CONNECT evil.example:443 HTTP/1.1\r\n\r\n", "403"},
		{"wrong port", "CONNECT api.example.com:80 HTTP/1.1\r\n\r\n", "403"},
		{"host mismatch", connect + "Host: evil.example:443\r\n\r\n", "403"},
		{"non-connect", "GET https://api.example.com/ HTTP/1.1\r\n\r\n", "405"},
		{"oversized header", connect + "X-Pad: " + strings.Repeat("a", 16*1024) + "\r\n\r\n", "431"},
		{"unterminated over limit", connect + "X-Pad: " + strings.Repeat("a", 16*1024-len(connect)), "431"},
		{"body", connect + "Content-Length: 1\r\n\r\n", "400"},
		{"chunked", connect + "Transfer-Encoding: chunked\r\n\r\n", "400"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkProxyDenial(t, proxy, tc.req, tc.want) })
	}
	for _, ip := range []string{
		"127.0.0.1", "10.0.0.5", "169.254.169.254", "224.0.0.1", "0.0.0.0",
		"::ffff:127.0.0.1", "::ffff:10.0.0.5", "::ffff:169.254.169.254",
		"::1", "fd00::1", "2001:4860:4860::8888%eth0",
	} {
		t.Run(ip, func(t *testing.T) {
			checkProxyDenial(t, proxytest.Echo(t, "api.example.com", netip.MustParseAddr(ip)), connect+"\r\n", "403")
		})
	}
}

func TestTunnelLimitAndCancellation(t *testing.T) {
	proxy := connectproxy.New("api.example.com")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const limit = 64
	done := make(chan struct{}, limit)
	for range limit {
		client, server := net.Pipe()
		defer func() { _ = client.Close() }()
		require.NoError(t, client.SetDeadline(time.Now().Add(3*time.Second)))
		go func() {
			proxy.ServeConn(ctx, server)
			done <- struct{}{}
		}()
		// A synchronous pipe write proves the handler has started reading headers.
		_, err := io.WriteString(client, "CONNECT ")
		require.NoError(t, err)
	}
	checkProxyDenial(t, proxy, "", "503")
	cancel()
	deadline := time.After(3 * time.Second)
	for range limit {
		select {
		case <-done:
		case <-deadline:
			t.Fatal("cancellation did not stop pending tunnels")
		}
	}
	checkProxyDenial(t, proxy, "CONNECT other.example:443 HTTP/1.1\r\n\r\n", "403")
}

func checkProxyDenial(t *testing.T, p *connectproxy.Proxy, req, want string) {
	t.Helper()
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	require.NoError(t, client.SetDeadline(time.Now().Add(3*time.Second)))
	go p.ServeConn(t.Context(), server)
	go func() { _, _ = io.WriteString(client, req) }()
	line, err := bufio.NewReader(client).ReadString('\n')
	require.NoError(t, err)
	if !strings.HasPrefix(line, "HTTP/1.1 "+want+" ") {
		t.Fatalf("status = %q, want %s", line, want)
	}
}

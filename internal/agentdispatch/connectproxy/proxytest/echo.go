// Package proxytest provides a local CONNECT fixture for transport and container tests.
package proxytest

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/connectproxy"
)

// Echo returns a proxy that routes one public IP to a local TCP echo server.
// extra is appended to the DNS answer to exercise mixed-address rejection.
func Echo(t *testing.T, host string, extra ...netip.Addr) *connectproxy.Proxy {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			data, _ := io.ReadAll(conn)
			_, _ = conn.Write(append([]byte("echo:"), data...))
			_ = conn.Close()
		}
	}()
	ips := append([]netip.Addr{netip.MustParseAddr("93.184.216.34")}, extra...)
	lookup := func(_ context.Context, _, name string) ([]netip.Addr, error) {
		if name != host+"." {
			return nil, fmt.Errorf("expected absolute DNS name, got %q", name)
		}
		return ips, nil
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "93.184.216.34:443" {
			return nil, fmt.Errorf("unexpected dial target %q", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
	}
	return connectproxy.NewWithNetwork(host, lookup, dial)
}

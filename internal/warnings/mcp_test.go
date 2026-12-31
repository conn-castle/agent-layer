package warnings

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envref"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
)

// MockConnector implements Connector for testing. Servers missing from
// Results go to Next when set; the built-in Agent Dispatch server otherwise
// reports reachable with no tools so tests never launch al.
type MockConnector struct {
	Results map[string]DiscoveryResult
	Next    Connector
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (m *MockConnector) ConnectAndDiscover(ctx context.Context, server projection.ResolvedMCPServer) DiscoveryResult {
	if res, ok := m.Results[server.ID]; ok {
		return res
	}
	if server.ID == projection.BuiltInDispatchServerID {
		return DiscoveryResult{ServerID: server.ID}
	}
	if m.Next != nil {
		return m.Next.ConnectAndDiscover(ctx, server)
	}
	return DiscoveryResult{ServerID: server.ID, Error: fmt.Errorf("mock not found")}
}

// receivingAgents enables a client so user-configured servers reach generated
// config. It also adds the built-in Agent Dispatch server, which MockConnector
// reports as reachable with no tools.
func receivingAgents() config.AgentsConfig {
	return config.AgentsConfig{Claude: config.ClaudeConfig{Enabled: new(true)}}
}

func stdioServer(id string) config.MCPServer {
	return config.MCPServer{ID: id, Enabled: new(true), Transport: config.TransportStdio, Command: "echo"}
}

func httpServer(id, url string) config.MCPServer {
	return config.MCPServer{ID: id, Enabled: new(true), Transport: config.TransportHTTP, URL: url}
}

// mcpProject returns a project whose servers reach a receiving agent.
func mcpProject(servers ...config.MCPServer) *config.ProjectConfig {
	return &config.ProjectConfig{
		Config: config.Config{Agents: receivingAgents(), MCP: config.MCPConfig{Servers: servers}},
		Env:    map[string]string{},
	}
}

func toolResult(id string, schemaTokens int, toolNames ...string) DiscoveryResult {
	result := DiscoveryResult{ServerID: id, SchemaTokens: schemaTokens}
	for _, name := range toolNames {
		result.Tools = append(result.Tools, ToolDef{Name: name})
	}
	return result
}

func mockResults(results ...DiscoveryResult) *MockConnector {
	mock := &MockConnector{Results: map[string]DiscoveryResult{}}
	for _, result := range results {
		mock.Results[result.ServerID] = result
	}
	return mock
}

func warningCodes(warnings []Warning) map[string]bool {
	codes := make(map[string]bool)
	for _, w := range warnings {
		codes[w.Code] = true
	}
	return codes
}

// checkRecordingEvents runs CheckMCPServers and also returns its progress
// events, which arrive from concurrent workers.
func checkRecordingEvents(cfg *config.ProjectConfig, connector Connector) ([]Warning, MCPSummary, []MCPDiscoveryEvent) {
	var mu sync.Mutex
	var events []MCPDiscoveryEvent
	warnings, summary := CheckMCPServers(context.Background(), cfg, connector, func(event MCPDiscoveryEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	})
	return warnings, summary, events
}

// checkRecordingErrors runs CheckMCPServers and also returns the error each
// server's progress event reported.
func checkRecordingErrors(cfg *config.ProjectConfig, connector Connector) ([]Warning, map[string]error) {
	warnings, _, events := checkRecordingEvents(cfg, connector)
	errs := make(map[string]error)
	for _, event := range events {
		if event.Status == MCPDiscoveryStatusError {
			errs[event.ServerID] = event.Err
		}
	}
	return warnings, errs
}

// TestCheckMCPServers_NoEnabledServers verifies that a config whose servers are
// all disabled produces an *available* summary with EnabledServers == 0. The
// unavailable summary (MCPSummary{}) is reserved for genuine resolution failures
// of an enabled server; "no enabled servers" resolves cleanly. This guards the
// doctor size summary against reporting "size unavailable" when there is simply
// nothing to discover.
func TestCheckMCPServers_NoEnabledServers(t *testing.T) {
	cfg := mcpProject(stdioServer("s1"))
	cfg.Config.Agents = config.AgentsConfig{} // Also drops the built-in server.
	cfg.Config.MCP.Servers[0].Enabled = new(false)

	warnings, summary := CheckMCPServers(context.Background(), cfg, &MockConnector{}, nil)
	assert.Empty(t, warnings)
	assert.Equal(t, MCPSummary{Available: true}, summary, "no enabled servers is not a discovery failure")
}

func TestCheckMCPServers_Summary(t *testing.T) {
	cfg := mcpProject(stdioServer("s1"), httpServer("s2", "http://localhost"))
	for _, tc := range []struct {
		name      string
		s2        DiscoveryResult
		wantCodes map[string]bool
		want      MCPSummary
	}{
		// Counts include the built-in server.
		{"all reachable", toolResult("s2", 100, "tool2"), map[string]bool{},
			MCPSummary{Available: true, EnabledServers: 3, ReachableServers: 3, TotalTools: 2, TotalSchemaTokens: 200}},
		{"excludes unreachable", DiscoveryResult{ServerID: "s2", Error: fmt.Errorf("connection refused")}, map[string]bool{CodeMCPServerUnreachable: true},
			MCPSummary{Available: true, EnabledServers: 3, ReachableServers: 2, TotalTools: 1, TotalSchemaTokens: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings, summary := CheckMCPServers(context.Background(), cfg, mockResults(toolResult("s1", 100, "tool1"), tc.s2), nil)
			assert.Equal(t, tc.wantCodes, warningCodes(warnings))
			assert.Equal(t, tc.want, summary)
		})
	}
}

func TestCheckMCPServers_Thresholds(t *testing.T) {
	manyTools := make([]string, 26)
	for i := range manyTools {
		manyTools[i] = fmt.Sprintf("t%d", i)
	}
	for _, tc := range []struct {
		name       string
		thresholds config.WarningsConfig
		results    []DiscoveryResult
		want       map[string]bool
	}{
		{
			name: "every threshold exceeded",
			thresholds: config.WarningsConfig{
				MCPServerThreshold:             new(6),
				MCPServerToolsThreshold:        new(25),
				MCPSchemaTokensServerThreshold: new(7500),
				MCPToolsTotalThreshold:         new(28),
				MCPSchemaTokensTotalThreshold:  new(8000),
			},
			results: []DiscoveryResult{
				{ServerID: "s0", Error: fmt.Errorf("connection refused")},
				toolResult("s1", 100, manyTools...),
				{ServerID: "s2", Tools: []ToolDef{{Name: "t", Tokens: 7501}}, SchemaTokens: 8000},
				toolResult("s3", 0, "collision"),
				toolResult("s4", 0, "collision"),
				toolResult("s5", 0),
				toolResult("s6", 0),
			},
			want: map[string]bool{
				CodeMCPTooManyServers:        true, // 7 > 6
				CodeMCPServerUnreachable:     true, // s0
				CodeMCPServerTooManyTools:    true, // s1
				CodeMCPToolSchemaBloatServer: true, // s2
				CodeMCPToolNameCollision:     true, // s3, s4
				CodeMCPTooManyToolsTotal:     true, // 29 > 28
				CodeMCPToolSchemaBloatTotal:  true, // 8100 > 8000
			},
		},
		{
			name:    "thresholds unset",
			results: []DiscoveryResult{toolResult("s1", 9000, "collision"), toolResult("s2", 9000, "collision")},
			want:    map[string]bool{CodeMCPToolNameCollision: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mcpProject()
			cfg.Config.Warnings = tc.thresholds
			for _, result := range tc.results {
				cfg.Config.MCP.Servers = append(cfg.Config.MCP.Servers, stdioServer(result.ServerID))
			}
			warnings, _ := CheckMCPServers(context.Background(), cfg, mockResults(tc.results...), nil)
			assert.Equal(t, tc.want, warningCodes(warnings))
			for _, w := range warnings {
				switch w.Code {
				case CodeMCPServerUnreachable:
					assert.Equal(t, "s0", w.Subject)
					assert.Equal(t, SourceExternalDependency, w.Source)
					assert.Equal(t, SeverityCritical, w.Severity)
				case CodeMCPToolSchemaBloatServer:
					require.GreaterOrEqual(t, len(w.Details), 2)
					assert.Contains(t, w.Details[0], "Top contributors")
					assert.Contains(t, w.Details[1], "t: 7501 tokens")
				}
			}
		})
	}
}

func TestCheckMCPServers_ToolNameCollisionWarningsDeterministicOrder(t *testing.T) {
	cfg := mcpProject(stdioServer("s2"), stdioServer("s1"))
	mock := mockResults(toolResult("s1", 0, "zeta", "alpha"), toolResult("s2", 0, "zeta", "alpha"))
	for range 25 {
		warnings, _ := CheckMCPServers(context.Background(), cfg, mock, nil)
		require.Len(t, warnings, 2)
		for i, tool := range []string{"alpha", "zeta"} {
			assert.Equal(t, CodeMCPToolNameCollision, warnings[i].Code)
			assert.Equal(t, tool, warnings[i].Subject)
			assert.Contains(t, warnings[i].Message, "[s1 s2]")
		}
	}
}

func TestCheckMCPServers_ResolveServerError(t *testing.T) {
	cfg := mcpProject(httpServer("bad-server", "${XYZZY_NONEXISTENT_VAR_12345}"))
	warnings, _ := CheckMCPServers(context.Background(), cfg, mockResults(), nil)
	require.Len(t, warnings, 1)
	assert.Equal(t, CodeMCPServerUnreachable, warnings[0].Code)
	assert.Equal(t, "bad-server", warnings[0].Subject)
	assert.Contains(t, warnings[0].Message, "Failed to resolve configuration")
	assert.Equal(t, SourceInternal, warnings[0].Source)
	assert.Equal(t, SeverityCritical, warnings[0].Severity)
}

func TestCheckMCPServers_ResolvesProcessEnv(t *testing.T) {
	t.Setenv("AL_PROCESS_TOKEN", "from-shell")
	cfg := mcpProject(httpServer("remote", "https://example.com/mcp?token=${AL_PROCESS_TOKEN}"))
	warnings, summary := CheckMCPServers(context.Background(), cfg, mockResults(toolResult("remote", 0)), nil)
	assert.Empty(t, warnings)
	assert.True(t, summary.Available)
}

func TestDiscoverTools(t *testing.T) {
	boom := fmt.Errorf("connection failed")
	want := []DiscoveryResult{toolResult("s1", 0, "tool1"), toolResult("s2", 0, "tool2"), {ServerID: "s3", Error: boom}}
	servers := []projection.ResolvedMCPServer{{ID: "s1"}, {ID: "s2"}, {ID: "s3"}}

	var mu sync.Mutex
	var events []MCPDiscoveryEvent
	results := discoverTools(context.Background(), servers, mockResults(want...), func(event MCPDiscoveryEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}, nil)

	assert.Equal(t, want, results, "results keep server order")
	assert.ElementsMatch(t, []MCPDiscoveryEvent{
		{ServerID: "s1", Status: MCPDiscoveryStatusStart},
		{ServerID: "s1", Status: MCPDiscoveryStatusDone},
		{ServerID: "s2", Status: MCPDiscoveryStatusStart},
		{ServerID: "s2", Status: MCPDiscoveryStatusDone},
		{ServerID: "s3", Status: MCPDiscoveryStatusStart},
		{ServerID: "s3", Status: MCPDiscoveryStatusError, Err: boom},
	}, events)
}

type blockingConnector struct {
	started chan struct{}
	release chan struct{}
	mu      sync.Mutex
	active  int
	max     int
}

func (b *blockingConnector) ConnectAndDiscover(ctx context.Context, server projection.ResolvedMCPServer) DiscoveryResult {
	b.mu.Lock()
	b.active++
	if b.active > b.max {
		b.max = b.active
	}
	b.mu.Unlock()

	b.started <- struct{}{}
	<-b.release

	b.mu.Lock()
	b.active--
	b.mu.Unlock()

	return DiscoveryResult{ServerID: server.ID}
}

func (b *blockingConnector) MaxActive() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.max
}

func TestDiscoverTools_ConcurrencyLimit(t *testing.T) {
	original := runtime.GOMAXPROCS(0)
	runtime.GOMAXPROCS(6)
	t.Cleanup(func() { runtime.GOMAXPROCS(original) })

	servers := make([]projection.ResolvedMCPServer, 10)
	for i := range servers {
		servers[i] = projection.ResolvedMCPServer{ID: fmt.Sprintf("s%d", i)}
	}

	expected := mcpDiscoveryConcurrency(len(servers))
	require.Greater(t, expected, 0, "expected positive concurrency limit")

	connector := &blockingConnector{
		started: make(chan struct{}, len(servers)),
		release: make(chan struct{}),
	}

	done := make(chan struct{})
	go func() {
		_ = discoverTools(context.Background(), servers, connector, nil, nil)
		close(done)
	}()

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()

	for i := 0; i < expected; i++ {
		select {
		case <-connector.started:
		case <-timer.C:
			t.Fatalf("timed out waiting for %d workers to start, got %d", expected, i)
		}
	}

	close(connector.release)
	<-done

	assert.Equal(t, expected, connector.MaxActive(), "unexpected max concurrency")
}

func TestHeaderTransport_RoundTrip(t *testing.T) {
	// Create a test server that echoes back the received headers
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return the header values we care about
		w.Header().Set("X-Received-Auth", r.Header.Get("Authorization"))
		w.Header().Set("X-Received-Custom", r.Header.Get("X-Custom-Header"))
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	origin, err := url.Parse(ts.URL)
	require.NoError(t, err)
	transport := &headerTransport{
		base:   http.DefaultTransport,
		origin: origin,
		headers: map[string]string{
			"Authorization":   "Bearer test-token",
			"X-Custom-Header": "custom-value",
		},
	}

	client := &http.Client{Transport: transport}
	resp, err := client.Get(ts.URL)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "Bearer test-token", resp.Header.Get("X-Received-Auth"))
	assert.Equal(t, "custom-value", resp.Header.Get("X-Received-Custom"))
}

func TestHeaderTransport_DoesNotMutateOriginalRequest(t *testing.T) {
	origin, err := url.Parse("HTTPS://EXAMPLE.COM:443/mcp")
	require.NoError(t, err)
	transport := &headerTransport{
		origin: origin,
		base: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, "dummy-key", req.Header.Get("X-Api-Key"))
			return &http.Response{
				Body: http.NoBody,
			}, nil
		}),
		headers: map[string]string{"Authorization": "Bearer token", "X-Api-Key": "dummy-key"},
	}

	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	require.NoError(t, err)
	req.Header.Set("X-Existing", "value")

	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	assert.Equal(t, "", req.Header.Get("Authorization"))
	assert.Equal(t, "", req.Header.Get("X-Api-Key"))
	assert.Equal(t, "value", req.Header.Get("X-Existing"))
}

func TestSameHTTPOrigin(t *testing.T) {
	for origin, destinations := range map[string]map[string]bool{
		"HTTPS://EXAMPLE.COM:443/mcp":    {"https://example.com/messages": true, "https://other.example": false, "https://example.com:444": false, "http://example.com:443": false},
		"HTTP://EXAMPLE.COM:80/mcp":      {"http://example.com/messages": true},
		"http://[fe80::A%25eth0]:80/mcp": {"http://[fe80::a%25eth0]": true, "http://[fe80::a%25ETH0]": false, "http://[fe80::a]": false},
	} {
		a, err := url.Parse(origin)
		require.NoError(t, err)
		for endpoint, want := range destinations {
			b, err := url.Parse(endpoint)
			require.NoError(t, err)
			assert.Equal(t, want, sameHTTPOrigin(a, b), "%s -> %s", origin, endpoint)
		}
	}
}

func TestCheckMCPServers_OriginRefusal(t *testing.T) {
	var calls atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer destination.Close()
	refusedURL := destination.URL + "/messages?session=destination-secret"
	for _, mode := range []string{"sse-redirect", "streamable", "sse-endpoint"} {
		t.Run(mode, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "configured-secret", r.Header.Get("X-Api-Key"))
				if mode != "sse-endpoint" {
					http.Redirect(w, r, refusedURL, http.StatusTemporaryRedirect)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", refusedURL)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer origin.Close()
			server := httpServer(mode, origin.URL)
			server.Headers = map[string]string{"X-Api-Key": "configured-secret"}
			if mode == "streamable" {
				server.HTTPTransport = config.HTTPTransportStreamable
			}
			warnings, eventErrs := checkRecordingErrors(mcpProject(server), &MockConnector{Next: &RealConnector{}})
			assert.EqualError(t, eventErrs[mode], messages.WarningsMCPOriginRefused)
			require.Len(t, warnings, 1)
			assert.Equal(t, CodeMCPServerUnreachable, warnings[0].Code)
			assert.Equal(t, fmt.Sprintf(messages.WarningsMCPConnectFailedFmt, errMCPOriginRefused), warnings[0].Message)
			assert.NotContains(t, warnings[0].Message, refusedURL)
			assert.Zero(t, calls.Load(), "refuse before transmission")
		})
	}
}

func TestBuildMCPCommandEnv(t *testing.T) {
	for _, tc := range []struct {
		name      string
		base      []string
		serverEnv map[string]string
		want      []string
	}{
		{
			name: "allowlists base env",
			base: []string{
				"PATH=/usr/bin", "HOME=/tmp/home", "XDG_CACHE_HOME=/tmp/cache", "AL_TAVILY_API_KEY=abc123", "AL_SHIM_ACTIVE=1",
				"GITHUB_TOKEN=should-not-pass", "AWS_SECRET_ACCESS_KEY=should-not-pass",
			},
			serverEnv: map[string]string{"CUSTOM_TOKEN": "server-value", "PATH": "/custom/bin", "AL_SHIM_ACTIVE": "server-value"},
			want:      []string{"AL_TAVILY_API_KEY=abc123", "CUSTOM_TOKEN=server-value", "HOME=/tmp/home", "PATH=/custom/bin", "XDG_CACHE_HOME=/tmp/cache"},
		},
		{
			name:      "normalizes allowlisted key casing",
			base:      []string{"path=/usr/bin"},
			serverEnv: map[string]string{"PATH": "/custom/bin"},
			want:      []string{"PATH=/custom/bin"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.ElementsMatch(t, tc.want, buildMCPCommandEnv(tc.base, tc.serverEnv))
		})
	}
}

func TestRealConnector_Errors(t *testing.T) {
	for _, tc := range []struct {
		server  projection.ResolvedMCPServer
		wantErr string
	}{
		{projection.ResolvedMCPServer{ID: "unsupported", Transport: "unsupported"}, "unsupported transport"},
		{projection.ResolvedMCPServer{ID: "unsupported-http", Transport: config.TransportHTTP, HTTPTransport: "grpc", URL: "http://example.com"}, "unsupported http transport"},
		{projection.ResolvedMCPServer{ID: "stdio", Transport: config.TransportStdio, Command: "nonexistent-command-xyzzy-12345"}, "connection failed"},
		// The port is unlikely to be listening.
		{projection.ResolvedMCPServer{ID: "http", Transport: config.TransportHTTP, URL: "http://127.0.0.1:59999/nonexistent"}, "connection failed"},
		// Doctor's lenient-config fallback skips validation, so a malformed stdio
		// server can still carry auth = "oauth". Discovery must use the stdio path
		// rather than treating leftover OAuth as unvalidated HTTP auth.
		{projection.ResolvedMCPServer{ID: "stdio-oauth", Transport: config.TransportStdio, Command: "nonexistent-command-xyzzy-oauth", Auth: config.MCPAuthOAuth}, "connection failed"},
	} {
		t.Run(tc.server.ID, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result := (&RealConnector{}).ConnectAndDiscover(ctx, tc.server)
			assert.Equal(t, tc.server.ID, result.ServerID)
			assert.False(t, result.OAuthUnvalidated)
			require.ErrorContains(t, result.Error, tc.wantErr)
		})
	}
}

func TestWarningString(t *testing.T) {
	for _, tc := range []struct {
		warning Warning
		want    []string
	}{
		{
			Warning{Code: CodeMCPTooManyServers, Subject: "mcp.servers", Message: "too many servers enabled", Fix: "disable some servers"},
			[]string{"WARNING MCP_TOO_MANY_SERVERS_ENABLED", "too many servers enabled", "source: internal", "severity: warning", "subject: mcp.servers", "fix: disable some servers"},
		},
		{
			Warning{Code: CodeMCPToolNameCollision, Subject: "tool1", Message: "name collision", Fix: "rename tools",
				Details: []string{"server1", "server2"}, Source: SourceNetwork, Severity: SeverityCritical},
			[]string{"WARNING MCP_TOOL_NAME_COLLISION", "source: network", "severity: critical", "details: server1", "details: server2"},
		},
	} {
		for _, text := range tc.want {
			assert.Contains(t, tc.warning.String(), text)
		}
	}
}

func TestMCPDiscoveryTransport_Stdio(t *testing.T) {
	transport, err := mcpDiscoveryTransport(context.Background(), projection.ResolvedMCPServer{
		ID:        "test-stdio-env",
		Transport: config.TransportStdio,
		Command:   "mcp-server",
		Args:      []string{"arg1", "arg2"},
		Env:       map[string]string{"TEST_VAR": "test_value"},
	})
	require.NoError(t, err)

	stdioTransport, ok := transport.(*ownedStdioTransport)
	require.True(t, ok, "expected owned stdio transport, got %T", transport)
	assert.Equal(t, []string{"mcp-server", "arg1", "arg2"}, stdioTransport.cmd.Args)
	assert.Contains(t, stdioTransport.cmd.Env, "TEST_VAR=test_value")
}

func TestMCPDiscoveryTransport_HTTP(t *testing.T) {
	headers := map[string]string{"Authorization": "Bearer token"}
	tests := []struct {
		name          string
		httpTransport string
		headers       map[string]string
		streamable    bool
	}{
		{name: "default SSE"},
		{name: "SSE with headers", httpTransport: config.HTTPTransportSSE, headers: headers},
		{name: "streamable", httpTransport: config.HTTPTransportStreamable, streamable: true},
		{name: "streamable with headers", httpTransport: config.HTTPTransportStreamable, headers: headers, streamable: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			transport, err := mcpDiscoveryTransport(context.Background(), projection.ResolvedMCPServer{
				ID:            "test-http",
				Transport:     config.TransportHTTP,
				HTTPTransport: tc.httpTransport,
				URL:           "http://example.com/mcp",
				Headers:       tc.headers,
			})
			require.NoError(t, err)

			var endpoint string
			var client *http.Client
			switch typed := transport.(type) {
			case *mcp.SSEClientTransport:
				require.False(t, tc.streamable, "expected StreamableClientTransport, got SSE")
				endpoint, client = typed.Endpoint, typed.HTTPClient
			case *mcp.StreamableClientTransport:
				require.True(t, tc.streamable, "expected SSEClientTransport, got streamable")
				endpoint, client = typed.Endpoint, typed.HTTPClient
			default:
				t.Fatalf("unexpected transport %T", transport)
			}
			assert.Equal(t, "http://example.com/mcp", endpoint)
			if tc.headers == nil {
				assert.Nil(t, client, "transports without headers use the SDK default client")
				return
			}
			require.NotNil(t, client)
			ht, ok := client.Transport.(*headerTransport)
			require.True(t, ok, "expected headerTransport, got %T", client.Transport)
			assert.Equal(t, tc.headers, ht.headers)
			assert.Equal(t, "http://example.com/mcp", ht.origin.String())
		})
	}
}

func TestMCPDiscovery_StdioContextCancellationKillsAndReapsChild(t *testing.T) {
	const helperEnv = "GO_TEST_MCP_HANGING_STDIO_CHILD"
	if os.Getenv(helperEnv) == "1" {
		ready := os.NewFile(3, "mcp-test-ready")
		if ready == nil {
			os.Exit(2)
		}
		if _, err := ready.Write([]byte{1}); err != nil {
			os.Exit(3)
		}
		if err := ready.Close(); err != nil {
			os.Exit(4)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}

	readyReader, readyWriter, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = readyReader.Close() }()
	defer func() { _ = readyWriter.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	transport, err := mcpDiscoveryTransport(ctx, projection.ResolvedMCPServer{
		ID:        "hanging-stdio",
		Transport: config.TransportStdio,
		Command:   os.Args[0],
		Args:      []string{"-test.run=^TestMCPDiscovery_StdioContextCancellationKillsAndReapsChild$"},
		Env:       map[string]string{helperEnv: "1"},
	})
	require.NoError(t, err)
	stdioTransport, ok := transport.(*ownedStdioTransport)
	require.True(t, ok, "expected owned stdio transport, got %T", transport)
	cmd := stdioTransport.cmd
	cmd.ExtraFiles = append(cmd.ExtraFiles, readyWriter)

	// The child can signal readiness before the parent's start returns, so
	// only this signal makes cmd.Process safe to read.
	realStart := startOwnedProcess
	t.Cleanup(func() { startOwnedProcess = realStart })
	started := make(chan error, 1)
	startOwnedProcess = func(ctx context.Context, cmd *exec.Cmd) (func() error, error) {
		wait, err := realStart(ctx, cmd)
		started <- err
		return wait, err
	}

	resultCh := make(chan DiscoveryResult, 1)
	resultDone := make(chan struct{})
	go func() {
		defer close(resultDone)
		resultCh <- discoverMCPTools(ctx, "hanging-stdio", transport)
	}()
	// Join discovery before the deferred closes and the seam restore, so a
	// failed assertion cannot close a file the starting child still uses.
	defer func() {
		cancel()
		<-resultDone
	}()

	lifecycleTimer := time.NewTimer(5 * time.Second)
	defer lifecycleTimer.Stop()

	select {
	case startErr := <-started:
		require.NoError(t, startErr)
	case <-lifecycleTimer.C:
		t.Fatal("timed out waiting for the hanging MCP child to start")
	}

	readyCh := make(chan error, 1)
	go func() {
		var signal [1]byte
		_, readErr := io.ReadFull(readyReader, signal[:])
		if readErr == nil && signal[0] != 1 {
			readErr = fmt.Errorf("unexpected readiness signal %d", signal[0])
		}
		readyCh <- readErr
	}()

	select {
	case readyErr := <-readyCh:
		require.NoError(t, readyErr)
	case <-lifecycleTimer.C:
		t.Fatal("timed out waiting for the hanging MCP child to signal readiness")
	}

	require.NotNil(t, cmd.Process)
	require.Nil(t, cmd.ProcessState, "hanging MCP child must still be live before cancellation")
	select {
	case earlyResult := <-resultCh:
		t.Fatalf("MCP discovery returned before cancellation: %#v", earlyResult)
	default:
	}

	cancel()

	var result DiscoveryResult
	select {
	case result = <-resultCh:
	case <-lifecycleTimer.C:
		t.Fatal("timed out waiting for MCP discovery to return after cancellation")
	}
	select {
	case <-resultDone:
	case <-lifecycleTimer.C:
		t.Fatal("timed out waiting for the MCP discovery result goroutine to exit")
	}

	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "connection failed")
	require.NotNil(t, cmd.ProcessState, "owned stdio transport must reap the canceled child")
	assert.ErrorIs(t, cmd.Process.Signal(os.Kill), os.ErrProcessDone)
}

// newToolServer returns an in-memory-capable SDK server exposing the named
// tools, paginating tools/list at pageSize (0 uses the SDK default).
func newToolServer(pageSize int, names ...string) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "server", Version: "v0.0.1"}, &mcp.ServerOptions{PageSize: pageSize})
	for _, name := range names {
		server.AddTool(&mcp.Tool{
			Name:        name,
			Description: "test tool " + name,
			InputSchema: map[string]any{"type": "object"},
		}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})
	}
	return server
}

// discoverFromServer runs discoverMCPTools against server over in-memory
// transports and requires discovery to close its client session. Discovery
// gets a deadline so a pagination loop fails the test instead of hanging it.
func discoverFromServer(t *testing.T, server *mcp.Server) DiscoveryResult {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)

	discoveryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result := discoverMCPTools(discoveryCtx, "test-server", clientTransport)

	closed := make(chan struct{})
	go func() {
		_ = serverSession.Wait()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		_ = serverSession.Close()
		t.Fatal("discovery did not close its MCP session")
	}
	return result
}

func TestDiscoverMCPTools_ListsToolsAndEstimatesTokens(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pageSize int
		tools    []string
	}{
		{"single page", 0, []string{"tool1", "tool2"}},
		{"follows pagination", 1, []string{"tool1", "tool2", "tool3"}},
		{"no tools", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := discoverFromServer(t, newToolServer(tc.pageSize, tc.tools...))
			require.NoError(t, result.Error)
			assert.Equal(t, "test-server", result.ServerID)
			var names []string
			for _, tool := range result.Tools {
				names = append(names, tool.Name)
				assert.Greater(t, tool.Tokens, 0)
			}
			assert.Equal(t, tc.tools, names)
			assert.Equal(t, len(tc.tools) > 0, result.SchemaTokens > 0, "schema tokens = %d", result.SchemaTokens)
		})
	}
}

func TestDiscoverMCPTools_ListToolsError(t *testing.T) {
	server := newToolServer(0, "tool1")
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				return nil, fmt.Errorf("list tools error")
			}
			return next(ctx, method, req)
		}
	})

	result := discoverFromServer(t, server)
	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "list tools failed")
}

func TestDiscoverMCPTools_TooManyToolsGuard(t *testing.T) {
	// One page larger than the guard, with another page still pending, trips
	// the guard before discovery requests the next page.
	names := make([]string, maxToolsToDiscover+2)
	for i := range names {
		names[i] = fmt.Sprintf("tool%d", i)
	}

	result := discoverFromServer(t, newToolServer(maxToolsToDiscover+1, names...))
	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "too many tools or infinite loop")
}

// newCursorServer answers tools/list from pages keyed by request cursor and
// counts the requests it receives.
func newCursorServer(pages map[string]*mcp.ListToolsResult, calls *atomic.Int32) *mcp.Server {
	server := newToolServer(0)
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/list" {
				return next(ctx, method, req)
			}
			calls.Add(1)
			page, ok := pages[req.GetParams().(*mcp.ListToolsParams).Cursor]
			if !ok {
				return nil, fmt.Errorf("unexpected cursor")
			}
			return page, nil
		}
	})
	return server
}

func TestDiscoverMCPTools_RepeatedCursorGuard(t *testing.T) {
	tests := []struct {
		name  string
		pages map[string]*mcp.ListToolsResult
		calls int32
	}{
		{
			name: "empty page repeats its cursor",
			pages: map[string]*mcp.ListToolsResult{
				"":                {Tools: []*mcp.Tool{}, NextCursor: "secret-cursor-a"},
				"secret-cursor-a": {Tools: []*mcp.Tool{}, NextCursor: "secret-cursor-a"},
			},
			calls: 2,
		},
		{
			name: "two cursors cycle",
			pages: map[string]*mcp.ListToolsResult{
				"":                {Tools: []*mcp.Tool{}, NextCursor: "secret-cursor-a"},
				"secret-cursor-a": {Tools: []*mcp.Tool{}, NextCursor: "secret-cursor-b"},
				"secret-cursor-b": {Tools: []*mcp.Tool{}, NextCursor: "secret-cursor-a"},
			},
			calls: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			result := discoverFromServer(t, newCursorServer(tt.pages, &calls))
			require.Error(t, result.Error)
			assert.Equal(t, "tools/list repeated a pagination cursor", result.Error.Error())
			assert.NotContains(t, result.Error.Error(), "secret-cursor")
			assert.Equal(t, tt.calls, calls.Load())
		})
	}
}

func TestDiscoverMCPTools_FollowsAdvancingEmptyPages(t *testing.T) {
	tool := &mcp.Tool{Name: "tool1", InputSchema: map[string]any{"type": "object"}}
	var calls atomic.Int32
	result := discoverFromServer(t, newCursorServer(map[string]*mcp.ListToolsResult{
		"":  {Tools: []*mcp.Tool{}, NextCursor: "a"},
		"a": {Tools: []*mcp.Tool{}, NextCursor: "b"},
		"b": {Tools: []*mcp.Tool{tool}},
	}, &calls))
	require.NoError(t, result.Error)
	require.Len(t, result.Tools, 1)
	assert.Equal(t, "tool1", result.Tools[0].Name)
	assert.Equal(t, int32(3), calls.Load())
}

func TestRealConnector_OAuthNotVerifiable(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()

	result := (&RealConnector{}).ConnectAndDiscover(context.Background(), projection.ResolvedMCPServer{
		ID: "figma", Transport: config.TransportHTTP, HTTPTransport: config.HTTPTransportStreamable, URL: server.URL, Auth: config.MCPAuthOAuth,
	})
	assert.NoError(t, result.Error)
	assert.True(t, result.OAuthUnvalidated)
	assert.Zero(t, requests.Load(), "OAuth discovery must not connect without the client-managed credentials")
}

func TestCheckMCPServers_OAuthServerNotValidated(t *testing.T) {
	server := httpServer("figma", "https://mcp.figma.com/mcp")
	server.HTTPTransport, server.Auth = config.HTTPTransportStreamable, config.MCPAuthOAuth

	warnings, summary, events := checkRecordingEvents(mcpProject(server), &MockConnector{Next: &RealConnector{}})
	assert.Empty(t, warnings, "OAuth server with AuthStatusNotVerifiable should not produce warnings")
	// figma and the built-in server are enabled; only the built-in one is reachable.
	assert.Equal(t, MCPSummary{Available: true, EnabledServers: 2, ReachableServers: 1, OAuthUnvalidatedServers: 1}, summary)
	assert.Contains(t, events, MCPDiscoveryEvent{ServerID: "figma", Status: MCPDiscoveryStatusAuthNotValidated})
}

// echoingConnector fails every user-configured server with an error that quotes
// each resolved field, the way transport and SDK errors echo request URLs.
type echoingConnector struct{}

func (echoingConnector) ConnectAndDiscover(_ context.Context, server projection.ResolvedMCPServer) DiscoveryResult {
	if server.ID == projection.BuiltInDispatchServerID {
		return DiscoveryResult{ServerID: server.ID}
	}
	return DiscoveryResult{ServerID: server.ID, Error: fmt.Errorf("url=%q headers=%v command=%q args=%v env=%v",
		server.URL, server.Headers, server.Command, server.Args, server.Env)}
}

// TestCheckMCPServers_RedactsResolvedSecretsFromDiscoveryErrors proves doctor
// never prints a resolved secret: both the progress event and the
// MCP_SERVER_UNREACHABLE warning show the configured placeholder instead.
func TestCheckMCPServers_RedactsResolvedSecretsFromDiscoveryErrors(t *testing.T) {
	t.Setenv("AL_SHELL_TOKEN", "shell-secret-value")
	repoRoot := t.TempDir()
	remote := httpServer("remote", "https://mcp.example.test/mcp?apiKey=${AL_URL_KEY}&shell=${AL_SHELL_TOKEN}")
	remote.Headers = map[string]string{"Authorization": "Bearer ${AL_HEADER_TOKEN}"}
	local := stdioServer("local")
	local.Command, local.Args = "${AL_REPO_ROOT}/bin/server", []string{"--key=${AL_ARG_KEY}"}
	local.Env = map[string]string{"TOKEN": "${AL_ENV_TOKEN}"} // #nosec G101 -- placeholder reference in a redaction test.
	cfg := mcpProject(remote, local)
	cfg.Env = map[string]string{
		"AL_URL_KEY":      "url-secret-value",
		"AL_HEADER_TOKEN": "header-secret-value",
		"AL_ARG_KEY":      "arg-secret",
		// Contains AL_ARG_KEY's value, so the longer value must win.
		"AL_ENV_TOKEN":               "arg-secret-and-more",
		config.BuiltinRepoRootEnvVar: repoRoot,
	}

	warnings, eventErrs := checkRecordingErrors(cfg, echoingConnector{})
	require.Len(t, eventErrs, 2)
	messages := map[string]string{}
	for _, w := range warnings {
		if w.Code == CodeMCPServerUnreachable {
			messages[w.Subject] = w.Message
		}
	}
	require.Len(t, messages, 2)

	for id, placeholders := range map[string][]string{
		"remote": {"apiKey=${AL_URL_KEY}&shell=${AL_SHELL_TOKEN}", "Bearer ${AL_HEADER_TOKEN}"},
		// The repo root is a built-in, non-secret path and stays readable.
		"local": {"--key=${AL_ARG_KEY}", "TOKEN:${AL_ENV_TOKEN}", repoRoot + "/bin/server"},
	} {
		for _, text := range []string{eventErrs[id].Error(), messages[id]} {
			for _, secret := range []string{"url-secret-value", "shell-secret-value", "header-secret-value", "arg-secret", "and-more"} {
				assert.NotContains(t, text, secret, "server %s", id)
			}
			for _, placeholder := range placeholders {
				assert.Contains(t, text, placeholder, "server %s", id)
			}
		}
	}
}

// TestCheckMCPServers_RedactsNormalizedSecretPaths covers the command and args
// after projection expands and cleans them, including a real exec failure.
func TestCheckMCPServers_RedactsNormalizedSecretPaths(t *testing.T) {
	const repoPath, homePath, traversal = "${AL_REPO_ROOT}/${AL_PATH_TOKEN}", "~/${AL_PATH_TOKEN}", "private/../topsecret"
	for _, tc := range []struct {
		name      string
		path      string
		pathValue string
		argument  bool
		connector Connector
	}{
		{"repo command exec failure", repoPath, traversal, false, &MockConnector{Next: &RealConnector{}}},
		{"home command", homePath, traversal, false, echoingConnector{}},
		{"repo argument", repoPath, traversal, true, echoingConnector{}},
		{"home argument", homePath, traversal, true, echoingConnector{}},
		{"parent traversal argument", "${AL_REPO_ROOT}/prefix/${AL_PATH_TOKEN}", "private/../../topsecret", true, echoingConnector{}},
		{"quoted command", repoPath, traversal + `"suffix`, false, echoingConnector{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := stdioServer("local")
			if tc.argument {
				server.Args = []string{tc.path}
			} else {
				server.Command = tc.path
			}
			cfg := mcpProject(server)
			cfg.Env = map[string]string{config.BuiltinRepoRootEnvVar: t.TempDir(), "AL_PATH_TOKEN": tc.pathValue}
			warnings, eventErrs := checkRecordingErrors(cfg, tc.connector)
			require.Len(t, warnings, 1)
			assert.Equal(t, CodeMCPServerUnreachable, warnings[0].Code)
			require.Error(t, eventErrs["local"])
			for _, text := range []string{eventErrs["local"].Error(), warnings[0].Message} {
				assert.NotContains(t, text, "topsecret")
				assert.Contains(t, text, "${AL_PATH_TOKEN}")
			}
		})
	}
}

// TestCheckMCPServers_KeepsErrorsWithoutResolvedValues proves redaction leaves
// an error that echoes no resolved value untouched, chain included.
func TestCheckMCPServers_KeepsErrorsWithoutResolvedValues(t *testing.T) {
	cause := fmt.Errorf("dial: %w", context.DeadlineExceeded)
	cfg := mcpProject(httpServer("remote", "https://mcp.example.test/mcp?token=${AL_TOKEN}"))
	cfg.Env["AL_TOKEN"] = "secret-token"

	warnings, eventErrs := checkRecordingErrors(cfg, mockResults(DiscoveryResult{ServerID: "remote", Error: cause}))
	require.Len(t, warnings, 1)
	assert.Equal(t, fmt.Sprintf("cannot connect, initialize, or list tools: %v", cause), warnings[0].Message)
	assert.Same(t, cause, eventErrs["remote"])
}

// TestCheckMCPServers_RedactsRealHTTPConnectionError drives the real SDK
// transport against a closed port: Go's HTTP client quotes the full request
// URL in its error, and the query-string secret must not survive into output.
func TestCheckMCPServers_RedactsRealHTTPConnectionError(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	streamable := httpServer("streamable", closed.URL+"/mcp/?tavilyApiKey=${AL_TAVILY_API_KEY}")
	streamable.HTTPTransport = config.HTTPTransportStreamable
	cfg := mcpProject(streamable, httpServer("sse", closed.URL+"/sse?tavilyApiKey=${AL_TAVILY_API_KEY}"))
	cfg.Env["AL_TAVILY_API_KEY"] = "tvly-SUPERSECRET123"

	warnings, _ := CheckMCPServers(context.Background(), cfg, &MockConnector{Next: &RealConnector{}}, nil)
	require.Len(t, warnings, 2)
	for _, w := range warnings {
		assert.Equal(t, CodeMCPServerUnreachable, w.Code)
		assert.NotContains(t, w.Message, "tvly-SUPERSECRET123", "server %s", w.Subject)
		assert.Contains(t, w.Message, "tavilyApiKey=${AL_TAVILY_API_KEY}", "server %s", w.Subject)
	}
}

// TestMCPSecretPlaceholdersCoversEncodedForms proves a secret still redacts
// when a transport error quotes it or re-encodes it inside a URL.
func TestMCPSecretPlaceholdersCoversEncodedForms(t *testing.T) {
	servers := []config.MCPServer{httpServer("remote", "https://${AL_USER}@mcp.example.test/mcp?k=${AL_KEY}&empty=${AL_EMPTY}")}
	placeholders := mcpSecretPlaceholders(servers, map[string]string{
		"AL_USER":  "us%40er",
		"AL_KEY":   " \t" + `a"b\c d` + " \t",
		"AL_EMPTY": " \t",
	})
	assert.NotContains(t, placeholders, "")
	for _, text := range []string{
		`Get "https://us@er@mcp.example.test/mcp?k=a\"b\\c d"`, // %q of the decoded URL
		"https://us%2540er@mcp.example.test/mcp?k=a%22b%5Cc+d", // query-escaped
		"path a%22b%5Cc%20d", // path-escaped
		`plain a"b\c d`,
	} {
		redacted := envref.Redact(text, placeholders)
		for _, leak := range []string{"us@er", "us%40er", "40er", `b\c`, `b\\c`, "b%5Cc"} {
			assert.NotContains(t, redacted, leak, "text %q", text)
		}
	}
}

package agentdispatch

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	isolatedMCPInitTimeout  = 30 * time.Second
	isolatedMCPCallTimeout  = 5 * time.Minute
	isolatedMCPMaxLineSize  = 16 * 1024 * 1024
	isolatedMCPMaxToolPages = 256
)

// isolatedMCPHost runs trusted host-side job MCP servers outside Bubblewrap
// behind per-server Unix sockets. Each sandboxed bridge connection launches
// `al __dispatch-session-mcp` on the host so process-group registration,
// handshake verification, working directory, and host env remain trusted-side.
type isolatedMCPHost struct {
	runDir          string
	staged          stagedSessionMCP
	verifyHandshake bool
	listeners       []net.Listener
	conns           connTracker
	// ctx is cancelled on Close to kill every bridged host wrapper process.
	ctx    context.Context
	cancel context.CancelFunc
}

func isolatedMCPSockName(serverName string) string {
	sum := sha256.Sum256([]byte(serverName))
	return "m-" + hex.EncodeToString(sum[:8]) + ".sock"
}

func startIsolatedMCPHost(runDir, sockDir, workDir string, hostEnv []string, servers []SessionMCPServer, verifyHandshake bool) (*isolatedMCPHost, stagedSessionMCP, error) {
	if len(servers) == 0 {
		return nil, stagedSessionMCP{}, nil
	}
	staged, err := stageSessionMCPSpec(runDir, workDir, hostEnv, servers)
	if err != nil {
		return nil, stagedSessionMCP{}, err
	}
	host := &isolatedMCPHost{runDir: runDir, staged: staged, verifyHandshake: verifyHandshake}
	host.ctx, host.cancel = context.WithCancel(context.Background())
	for _, srv := range normalizeSessionMCPServers(servers) {
		ln, err := listenIsolatedSocket(filepath.Join(sockDir, isolatedMCPSockName(srv.Name)))
		if err != nil {
			_ = host.Close()
			return nil, stagedSessionMCP{}, wrapExitError(ExitConfig, fmt.Sprintf("bind isolated MCP socket for %q", srv.Name), err)
		}
		host.listeners = append(host.listeners, ln)
		host.conns.serve(ln, func(conn net.Conn) { host.serveConn(conn, srv.Name) })
	}
	return host, staged, nil
}

func (h *isolatedMCPHost) serveConn(conn net.Conn, serverName string) {
	args := sessionMCPWrapperArgsWithSpec(h.runDir, serverName, h.staged.SpecPath, h.staged.Digest, h.verifyHandshake)
	// #nosec G204 -- staged.Executable is Agent Layer's own verified binary.
	cmd := exec.CommandContext(h.ctx, h.staged.Executable, args...)
	cmd.Stderr = io.Discard
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return
	}
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return
	}
	var copyWG sync.WaitGroup
	copyWG.Go(func() {
		_, _ = io.Copy(stdinPipe, conn)
		_ = stdinPipe.Close()
	})
	copyWG.Go(func() {
		_, _ = io.Copy(conn, stdoutPipe)
		closeConnWrite(conn)
	})
	copyWG.Wait()
	_ = cmd.Wait()
}

func (h *isolatedMCPHost) Close() error {
	if h == nil {
		return nil
	}
	h.cancel()
	var err error
	for _, ln := range h.listeners {
		err = errors.Join(err, ln.Close())
	}
	h.conns.shutdown()
	return err
}

// codexDynamicToolSpec matches Codex app-server v2 FunctionDynamicToolSpec.
type codexDynamicToolSpec struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// codexDynamicToolContentItem matches DynamicToolCallOutputContentItem (inputText).
type codexDynamicToolContentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// codexDynamicToolResult matches DynamicToolCallContentItems response.
type codexDynamicToolResult struct {
	Success      bool                          `json:"success"`
	ContentItems []codexDynamicToolContentItem `json:"contentItems"`
}

func codexToolFailure(text string) codexDynamicToolResult {
	return codexDynamicToolResult{ContentItems: []codexDynamicToolContentItem{{Type: jsonInputTextType, Text: text}}}
}

type hostMCPClient struct {
	serverName string
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	reader     *bufio.Reader
	mu         sync.Mutex
	nextID     int64
}

func startHostMCPClient(ctx context.Context, runDir string, staged stagedSessionMCP, serverName string) (*hostMCPClient, error) {
	args := sessionMCPWrapperArgsWithSpec(runDir, serverName, staged.SpecPath, staged.Digest, false)
	// #nosec G204 -- staged.Executable is Agent Layer's own verified binary.
	cmd := exec.CommandContext(context.Background(), staged.Executable, args...)
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	c := &hostMCPClient{
		serverName: serverName,
		cmd:        cmd,
		stdin:      stdin,
		reader:     bufio.NewReaderSize(stdout, 64*1024),
	}
	initCtx, cancel := context.WithTimeout(ctx, isolatedMCPInitTimeout)
	defer cancel()
	if _, err := c.call(initCtx, "initialize", map[string]any{
		"protocolVersion":   "2024-11-05",
		jsonCapabilitiesKey: map[string]any{},
		jsonClientInfoKey:   map[string]any{jsonNameKey: acpClientName, museRPCVersionKey: acpClientVersion},
	}); err != nil {
		c.Close()
		return nil, fmt.Errorf("initialize host MCP server %q: %w", serverName, err)
	}
	if err := c.send(map[string]any{"method": "notifications/initialized", "params": map[string]any{}}); err != nil {
		c.Close()
		return nil, fmt.Errorf("notify initialized on host MCP server %q: %w", serverName, err)
	}
	return c, nil
}

func (c *hostMCPClient) send(msg map[string]any) error {
	msg["jsonrpc"] = "2.0"
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = c.stdin.Write(append(payload, '\n'))
	return err
}

func (c *hostMCPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := c.nextID
	if err := c.send(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}

	type readResult struct {
		result json.RawMessage
		err    error
	}
	done := make(chan readResult, 1)
	go func() {
		for {
			line, readErr := readIsolatedMCPLine(c.reader, isolatedMCPMaxLineSize)
			if readErr != nil {
				done <- readResult{err: readErr}
				return
			}
			trimmed := strings.TrimSpace(string(line))
			if trimmed == "" {
				continue
			}
			var msg struct {
				ID     *int64          `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if unmarshalErr := json.Unmarshal([]byte(trimmed), &msg); unmarshalErr != nil {
				done <- readResult{err: fmt.Errorf("malformed JSON-RPC response from %q: %w", c.serverName, unmarshalErr)}
				return
			}
			if msg.ID == nil || *msg.ID != id {
				continue // skip server notifications or unrelated frames
			}
			if msg.Error != nil {
				done <- readResult{err: fmt.Errorf("MCP server %q error %d: %s", c.serverName, msg.Error.Code, msg.Error.Message)}
				return
			}
			done <- readResult{result: msg.Result}
			return
		}
	}()

	select {
	case res := <-done:
		return res.result, res.err
	case <-ctx.Done():
		c.Close()
		return nil, ctx.Err()
	}
}

func readIsolatedMCPLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var out []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		if len(out)+len(frag) > maxBytes {
			return nil, fmt.Errorf("JSON-RPC frame exceeds %d bytes", maxBytes)
		}
		out = append(out, frag...)
		if !isPrefix {
			return out, nil
		}
	}
}

func (c *hostMCPClient) listTools(ctx context.Context) ([]codexDynamicToolSpec, error) {
	var specs []codexDynamicToolSpec
	seenCursors := make(map[string]bool)
	cursor := ""
	for page := 0; page < isolatedMCPMaxToolPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("parse tools/list from %q: %w", c.serverName, err)
		}
		for _, t := range parsed.Tools {
			if strings.TrimSpace(t.Name) == "" {
				continue
			}
			schema := json.RawMessage(bytes.TrimSpace(t.InputSchema))
			if len(schema) == 0 || bytes.Equal(schema, []byte("null")) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			desc := t.Description
			if desc == "" {
				desc = fmt.Sprintf("Tool %s from %s", t.Name, c.serverName)
			}
			specs = append(specs, codexDynamicToolSpec{
				Type:        "function",
				Name:        t.Name,
				Description: desc,
				InputSchema: schema,
			})
		}
		if parsed.NextCursor == "" {
			return specs, nil
		}
		if seenCursors[parsed.NextCursor] {
			return nil, fmt.Errorf("cyclic tools/list pagination cursor from %q", c.serverName)
		}
		seenCursors[parsed.NextCursor] = true
		cursor = parsed.NextCursor
	}
	return nil, fmt.Errorf("tools/list pagination from %q exceeded %d pages", c.serverName, isolatedMCPMaxToolPages)
}

func (c *hostMCPClient) callTool(ctx context.Context, toolName string, arguments json.RawMessage) codexDynamicToolResult {
	trimmedArgs := json.RawMessage(bytes.TrimSpace(arguments))
	if len(trimmedArgs) == 0 || bytes.Equal(trimmedArgs, []byte("null")) {
		trimmedArgs = json.RawMessage("{}")
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{
		jsonNameKey: toolName,
		"arguments": trimmedArgs,
	})
	if err != nil {
		return codexToolFailure(err.Error())
	}
	var parsed struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return codexToolFailure(fmt.Sprintf("malformed tool response from %s: %v", c.serverName, err))
	}
	items := make([]codexDynamicToolContentItem, 0, len(parsed.Content))
	for _, item := range parsed.Content {
		if item.Text != "" {
			items = append(items, codexDynamicToolContentItem{Type: jsonInputTextType, Text: item.Text})
		}
	}
	if len(items) == 0 {
		items = []codexDynamicToolContentItem{{Type: jsonInputTextType, Text: "{}"}}
	}
	return codexDynamicToolResult{
		Success:      !parsed.IsError,
		ContentItems: items,
	}
}

func (c *hostMCPClient) Close() {
	_ = c.stdin.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	}
}

// codexIsolatedMCPPool owns trusted host MCP clients backing Codex app-server
// isolatedDynamicTools calls.
type codexIsolatedMCPPool struct {
	clients []*hostMCPClient
	byTool  map[string]*hostMCPClient
}

func startCodexIsolatedMCPPool(ctx context.Context, runDir, workDir string, hostEnv []string, servers []SessionMCPServer) (*codexIsolatedMCPPool, []codexDynamicToolSpec, error) {
	pool := &codexIsolatedMCPPool{byTool: map[string]*hostMCPClient{}}
	specs := []codexDynamicToolSpec{}
	if len(servers) == 0 {
		return pool, specs, nil
	}
	staged, err := stageSessionMCPSpec(runDir, workDir, hostEnv, servers)
	if err != nil {
		return nil, nil, err
	}
	for _, srv := range normalizeSessionMCPServers(servers) {
		client, err := startHostMCPClient(ctx, runDir, staged, srv.Name)
		if err != nil {
			pool.Close()
			return nil, nil, wrapExitError(ExitTargetFailure, fmt.Sprintf("start host MCP server %q for isolated Codex", srv.Name), err)
		}
		pool.clients = append(pool.clients, client)
		listCtx, cancel := context.WithTimeout(ctx, isolatedMCPInitTimeout)
		tools, err := client.listTools(listCtx)
		cancel()
		if err != nil {
			pool.Close()
			return nil, nil, wrapExitError(ExitTargetFailure, fmt.Sprintf("discover tools from host MCP server %q for isolated Codex", srv.Name), err)
		}
		for _, spec := range tools {
			if prev, dup := pool.byTool[spec.Name]; dup {
				pool.Close()
				return nil, nil, exitError(ExitConfig, fmt.Sprintf("duplicate tool name %q across isolated session MCP servers %q and %q", spec.Name, prev.serverName, srv.Name))
			}
			pool.byTool[spec.Name] = client
			specs = append(specs, spec)
		}
	}
	return pool, specs, nil
}

func (p *codexIsolatedMCPPool) CallTool(ctx context.Context, toolName string, arguments json.RawMessage) codexDynamicToolResult {
	var client *hostMCPClient
	if p != nil {
		client = p.byTool[toolName]
	}
	if client == nil {
		return codexToolFailure(fmt.Sprintf("tool %q is not authorized in isolated mode", toolName))
	}
	callCtx, cancel := context.WithTimeout(ctx, isolatedMCPCallTimeout)
	defer cancel()
	return client.callTool(callCtx, toolName, arguments)
}

func (p *codexIsolatedMCPPool) Close() {
	if p == nil {
		return
	}
	for _, c := range p.clients {
		c.Close()
	}
}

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
	"os"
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
	sockPaths       []string
	mu              sync.Mutex
	closed          bool
	conns           map[net.Conn]struct{}
	procs           map[*exec.Cmd]struct{}
	wg              sync.WaitGroup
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
	host := &isolatedMCPHost{
		runDir:          runDir,
		staged:          staged,
		verifyHandshake: verifyHandshake,
		conns:           make(map[net.Conn]struct{}),
		procs:           make(map[*exec.Cmd]struct{}),
	}
	for _, srv := range normalizeSessionMCPServers(servers) {
		sockPath := filepath.Join(sockDir, isolatedMCPSockName(srv.Name))
		_ = os.Remove(sockPath)
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", sockPath)
		if err != nil {
			_ = host.Close()
			return nil, stagedSessionMCP{}, wrapExitError(ExitConfig, fmt.Sprintf("bind isolated MCP socket for %q", srv.Name), err)
		}
		if err := os.Chmod(sockPath, 0o600); err != nil {
			_ = ln.Close()
			_ = os.Remove(sockPath)
			_ = host.Close()
			return nil, stagedSessionMCP{}, wrapExitError(ExitConfig, fmt.Sprintf("chmod isolated MCP socket for %q", srv.Name), err)
		}
		host.listeners = append(host.listeners, ln)
		host.sockPaths = append(host.sockPaths, sockPath)
		host.wg.Add(1)
		go host.acceptServer(ln, srv.Name)
	}
	return host, staged, nil
}

func (h *isolatedMCPHost) acceptServer(ln net.Listener, serverName string) {
	defer h.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			_ = conn.Close()
			return
		}
		h.conns[conn] = struct{}{}
		h.mu.Unlock()

		h.wg.Add(1)
		go func(c net.Conn) {
			defer h.wg.Done()
			defer func() {
				h.mu.Lock()
				delete(h.conns, c)
				h.mu.Unlock()
				_ = c.Close()
			}()
			h.serveConn(c, serverName)
		}(conn)
	}
}

func (h *isolatedMCPHost) serveConn(conn net.Conn, serverName string) {
	args := sessionMCPWrapperArgsWithSpec(h.runDir, serverName, h.staged.SpecPath, h.staged.Digest, h.verifyHandshake)
	// #nosec G204 -- staged.Executable is Agent Layer's own verified binary.
	cmd := exec.CommandContext(context.Background(), h.staged.Executable, args...)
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
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return
	}
	h.procs[cmd] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.procs, cmd)
		h.mu.Unlock()
	}()

	var copyWG sync.WaitGroup
	copyWG.Add(2)
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(stdinPipe, conn)
		_ = stdinPipe.Close()
	}()
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(conn, stdoutPipe)
		closeConnWrite(conn)
	}()
	copyWG.Wait()
	_ = cmd.Wait()
}

func (h *isolatedMCPHost) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	conns := make([]net.Conn, 0, len(h.conns))
	for c := range h.conns {
		conns = append(conns, c)
	}
	procs := make([]*exec.Cmd, 0, len(h.procs))
	for p := range h.procs {
		procs = append(procs, p)
	}
	h.mu.Unlock()

	var errs []error
	for _, ln := range h.listeners {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	for _, c := range conns {
		_ = c.Close()
	}
	for _, p := range procs {
		if p.Process != nil {
			_ = p.Process.Kill()
		}
	}
	h.wg.Wait()
	for _, p := range h.sockPaths {
		_ = os.Remove(p)
	}
	return errors.Join(errs...)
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
		_ = c.Close()
		return nil, fmt.Errorf("initialize host MCP server %q: %w", serverName, err)
	}
	if err := c.notify("notifications/initialized", map[string]any{}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("notify initialized on host MCP server %q: %w", serverName, err)
	}
	return c, nil
}

func (c *hostMCPClient) notify(method string, params any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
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
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	if _, err := c.stdin.Write(append(payload, '\n')); err != nil {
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
		_ = c.Close()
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
		return codexDynamicToolResult{
			Success:      false,
			ContentItems: []codexDynamicToolContentItem{{Type: jsonInputTextType, Text: err.Error()}},
		}
	}
	var parsed struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return codexDynamicToolResult{
			Success:      false,
			ContentItems: []codexDynamicToolContentItem{{Type: jsonInputTextType, Text: fmt.Sprintf("malformed tool response from %s: %v", c.serverName, err)}},
		}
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

func (c *hostMCPClient) Close() error {
	if c == nil {
		return nil
	}
	_ = c.stdin.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	}
	return nil
}

// codexIsolatedMCPPool owns trusted host MCP clients backing Codex app-server
// isolatedDynamicTools calls.
type codexIsolatedMCPPool struct {
	clients []*hostMCPClient
	byTool  map[string]*hostMCPClient
}

func startCodexIsolatedMCPPool(ctx context.Context, runDir, workDir string, hostEnv []string, servers []SessionMCPServer) (*codexIsolatedMCPPool, []codexDynamicToolSpec, error) {
	if len(servers) == 0 {
		return &codexIsolatedMCPPool{byTool: map[string]*hostMCPClient{}}, []codexDynamicToolSpec{}, nil
	}
	staged, err := stageSessionMCPSpec(runDir, workDir, hostEnv, servers)
	if err != nil {
		return nil, nil, err
	}
	pool := &codexIsolatedMCPPool{
		byTool: make(map[string]*hostMCPClient),
	}
	var specs []codexDynamicToolSpec
	for _, srv := range normalizeSessionMCPServers(servers) {
		client, err := startHostMCPClient(ctx, runDir, staged, srv.Name)
		if err != nil {
			_ = pool.Close()
			return nil, nil, wrapExitError(ExitTargetFailure, fmt.Sprintf("start host MCP server %q for isolated Codex", srv.Name), err)
		}
		pool.clients = append(pool.clients, client)
		listCtx, cancel := context.WithTimeout(ctx, isolatedMCPInitTimeout)
		tools, err := client.listTools(listCtx)
		cancel()
		if err != nil {
			_ = pool.Close()
			return nil, nil, wrapExitError(ExitTargetFailure, fmt.Sprintf("discover tools from host MCP server %q for isolated Codex", srv.Name), err)
		}
		for _, spec := range tools {
			if prev, dup := pool.byTool[spec.Name]; dup {
				_ = pool.Close()
				return nil, nil, exitError(ExitConfig, fmt.Sprintf("duplicate tool name %q across isolated session MCP servers %q and %q", spec.Name, prev.serverName, srv.Name))
			}
			pool.byTool[spec.Name] = client
			specs = append(specs, spec)
		}
	}
	if specs == nil {
		specs = []codexDynamicToolSpec{}
	}
	return pool, specs, nil
}

func (p *codexIsolatedMCPPool) CallTool(ctx context.Context, toolName string, arguments json.RawMessage) codexDynamicToolResult {
	if p == nil {
		return codexDynamicToolResult{
			Success:      false,
			ContentItems: []codexDynamicToolContentItem{{Type: jsonInputTextType, Text: fmt.Sprintf("tool %q is not authorized in isolated mode", toolName)}},
		}
	}
	client, ok := p.byTool[toolName]
	if !ok {
		return codexDynamicToolResult{
			Success:      false,
			ContentItems: []codexDynamicToolContentItem{{Type: jsonInputTextType, Text: fmt.Sprintf("tool %q is not authorized in isolated mode", toolName)}},
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, isolatedMCPCallTimeout)
	defer cancel()
	return client.callTool(callCtx, toolName, arguments)
}

func (p *codexIsolatedMCPPool) Close() error {
	if p == nil {
		return nil
	}
	var errs []error
	for _, c := range p.clients {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

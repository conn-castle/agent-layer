package agentdispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

const (
	codexInputTextType            = "inputText"
	codexInputImageType           = "inputImage"
	codexMaxDynamicToolNameLen    = 128
	codexMaxDeferredToolCalls     = 64
	codexIsolatedBaseInstructions = "You are running in an isolated sandbox without built-in tools or filesystem access. Use only the tools explicitly provided in this session."
	codexIsolatedMCPCallTimeout   = 5 * time.Minute
	codexIsolatedMCPInitTimeout   = 30 * time.Second
)

// codexIsolatedConfig carries the host-side setup of an isolated
// `codex app-server --stdio` invocation.
type codexIsolatedConfig struct {
	DeveloperInstructions string
	MCPServers            []isolatedMCPBridge
}

type codexDynamicToolSpec struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type codexThreadStartParams struct {
	Cwd                   string                 `json:"cwd"`
	Ephemeral             bool                   `json:"ephemeral"`
	IsolatedDynamicTools  bool                   `json:"isolatedDynamicTools"`
	Environments          []string               `json:"environments"`
	BaseInstructions      string                 `json:"baseInstructions"`
	DeveloperInstructions string                 `json:"developerInstructions"`
	DynamicTools          []codexDynamicToolSpec `json:"dynamicTools"`
	ApprovalPolicy        string                 `json:"approvalPolicy"`
	Model                 string                 `json:"model,omitempty"`
}

type codexTextItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type codexImageItem struct {
	Type     string `json:"type"`
	ImageURL string `json:"imageUrl"`
}

type codexTurnStartParams struct {
	ThreadID     string          `json:"threadId"`
	Input        []codexTextItem `json:"input"`
	Environments []string        `json:"environments"`
	Model        string          `json:"model,omitempty"`
	Effort       string          `json:"effort,omitempty"`
}

type codexToolResult struct {
	Success      bool  `json:"success"`
	ContentItems []any `json:"contentItems"`
}

// codexAppServerTokens matches pricing.CodexTokens field for field so the
// app-server's camelCase counters convert directly. Cache writes are not read.
type codexAppServerTokens struct {
	InputTokens           *int `json:"inputTokens"`
	CachedInputTokens     *int `json:"cachedInputTokens"`
	CacheWriteInputTokens *int `json:"-"`
	OutputTokens          *int `json:"outputTokens"`
	ReasoningOutputTokens *int `json:"reasoningOutputTokens"`
}

// codexHostMCPTool routes one dynamic tool to its host session MCP server.
type codexHostMCPTool struct {
	session *mcp.ClientSession
	name    string
}

// connectCodexHostMCPTools starts each host `al __dispatch-session-mcp` wrapper
// and maps its tools to Codex dynamic tools. The caller closes the returned
// sessions, including after an error.
func connectCodexHostMCPTools(bridges []isolatedMCPBridge) ([]*mcp.ClientSession, []codexDynamicToolSpec, map[string]codexHostMCPTool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), codexIsolatedMCPInitTimeout)
	defer cancel()
	var sessions []*mcp.ClientSession
	specs, tools := []codexDynamicToolSpec{}, make(map[string]codexHostMCPTool)
	for _, bridge := range bridges {
		// #nosec G204 -- the executable is the verified Agent Layer binary running __dispatch-session-mcp.
		cmd := exec.CommandContext(context.Background(), bridge.Executable, bridge.Args...)
		session, err := mcp.NewClient(&mcp.Implementation{Name: acpClientName, Version: acpClientVersion}, nil).
			Connect(ctx, &mcp.CommandTransport{Command: cmd, TerminateDuration: time.Second}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		if err != nil {
			return sessions, nil, nil, fmt.Errorf("connect Codex host MCP server %q: %w", bridge.ServerName, err)
		}
		sessions = append(sessions, session)
		seenInServer := make(map[string]bool)
		for tool, err := range session.Tools(ctx, nil) {
			if err != nil {
				return sessions, nil, nil, fmt.Errorf("list tools from Codex host MCP server %q: %w", bridge.ServerName, err)
			}
			if tool.Name == "" || seenInServer[tool.Name] {
				return sessions, nil, nil, fmt.Errorf("MCP server %q returned an empty or duplicate tool name %q", bridge.ServerName, tool.Name)
			}
			seenInServer[tool.Name] = true
			name := codexIsolatedDynamicToolName(bridge.ServerName, tool.Name, tools)
			schema := json.RawMessage(`{"type":"object","properties":{}}`)
			if encoded, err := json.Marshal(tool.InputSchema); err == nil && tool.InputSchema != nil {
				schema = encoded
			}
			tools[name] = codexHostMCPTool{session: session, name: tool.Name}
			specs = append(specs, codexDynamicToolSpec{Type: "function", Name: name, Description: tool.Description, InputSchema: schema})
		}
	}
	return sessions, specs, tools, nil
}

// sanitizeCodexToolSegment replaces any character outside Codex's permitted
// dynamic tool identifier alphabet ([a-zA-Z0-9_-]) with '_'.
func sanitizeCodexToolSegment(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))
	changed := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
			changed = true
		}
	}
	return b.String(), changed
}

// codexIsolatedDynamicToolName namespaces a tool as "<server>__<tool>" using
// only Codex's permitted characters ([a-zA-Z0-9_-]), within Codex's 128-byte
// ceiling, avoiding Codex's reserved "mcp__" prefix, and disambiguating any
// remapped, truncated, or colliding aliases with a deterministic hash suffix.
func codexIsolatedDynamicToolName(serverName, toolName string, used map[string]codexHostMCPTool) string {
	sanServer, serverChanged := sanitizeCodexToolSegment(serverName)
	sanTool, toolChanged := sanitizeCodexToolSegment(toolName)
	base := sanServer + "__" + sanTool
	needsHash := serverChanged || toolChanged || len(base) > codexMaxDynamicToolNameLen
	if strings.HasPrefix(strings.ToLower(base), acpKindMCP+"__") {
		base = "session_" + base
		needsHash = true
	}
	if !needsHash {
		if _, exists := used[base]; !exists {
			return base
		}
	}
	sum := sha256.Sum256([]byte(serverName + "\x00" + toolName))
	suffix := "_" + hex.EncodeToString(sum[:8])
	maxPrefix := codexMaxDynamicToolNameLen - len(suffix)
	prefix := base
	if len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	if strings.HasPrefix(strings.ToLower(prefix), acpKindMCP+"__") {
		prefix = "s_" + prefix
		if len(prefix) > maxPrefix {
			prefix = prefix[:maxPrefix]
		}
	}
	candidate := prefix + suffix
	for i := 1; ; i++ {
		if _, exists := used[candidate]; !exists {
			return candidate
		}
		extra := fmt.Sprintf("_%d", i)
		p := prefix
		if maxP := codexMaxDynamicToolNameLen - len(suffix) - len(extra); len(p) > maxP {
			p = p[:maxP]
		}
		candidate = p + suffix + extra
	}
}

func (t codexHostMCPTool) call(ctx context.Context, arguments json.RawMessage) codexToolResult {
	if trimmed := bytes.TrimSpace(arguments); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		arguments = json.RawMessage("{}")
	}
	res, err := t.session.CallTool(ctx, &mcp.CallToolParams{Name: t.name, Arguments: arguments})
	if err != nil {
		return codexToolError(err.Error())
	}
	result := codexToolResult{Success: !res.IsError, ContentItems: []any{}}
	for _, entry := range res.Content {
		switch item := entry.(type) {
		case *mcp.TextContent:
			result.ContentItems = append(result.ContentItems, codexTextItem{Type: codexInputTextType, Text: item.Text})
		case *mcp.ImageContent:
			mime := strings.TrimSpace(item.MIMEType)
			if mime == "" {
				mime = "application/octet-stream"
			}
			url := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(item.Data)
			result.ContentItems = append(result.ContentItems, codexImageItem{Type: codexInputImageType, ImageURL: url})
		default:
			if raw, err := json.Marshal(entry); err == nil {
				result.ContentItems = append(result.ContentItems, codexTextItem{Type: codexInputTextType, Text: string(raw)})
			}
		}
	}
	if len(result.ContentItems) == 0 && res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil {
			result.ContentItems = append(result.ContentItems, codexTextItem{Type: codexInputTextType, Text: string(raw)})
		}
	}
	if len(result.ContentItems) == 0 && res.IsError {
		result.ContentItems = append(result.ContentItems, codexTextItem{Type: codexInputTextType, Text: "tool returned an error"})
	}
	return result
}

func codexToolError(message string) codexToolResult {
	return codexToolResult{ContentItems: []any{codexTextItem{Type: codexInputTextType, Text: message}}}
}

// codexIsolatedClient speaks the Codex app-server protocol over acpClient's
// newline-delimited JSON-RPC writer, event emission, and cancellation polling.
type codexIsolatedClient struct {
	acpClient
	tools             map[string]codexHostMCPTool
	threadID          string
	turnID            string
	turnPending       bool
	deferredToolCalls []acpJSONRPCMessage
	turnDone          bool
	turnErr           error
	finalAnswer       string
	pricingTable      pricing.Table
	usageCost         pricing.CodexCost
	usageTotal        *pricing.CodexTokens
	unpriced          bool
	pricedInput       int
	pricedCached      int
	pricedOutput      int
}

// runCodexIsolatedDispatch drives `codex app-server --stdio` inside the
// sandbox with `isolatedDynamicTools: true`, `ephemeral: true`, and
// `environments: []`, exposing only the attached session MCP servers' tools as
// dynamic tools served by host `al __dispatch-session-mcp` processes.
func runCodexIsolatedDispatch(
	stdin io.WriteCloser,
	stdout io.Reader,
	rawWriter io.Writer,
	command providerCommand,
	prompt []byte,
	root string,
	run *dispatchRun,
	consume func(providerEvent) error,
	pipesForceClosed *atomic.Bool,
) error {
	sessions, dynamicTools, tools, err := connectCodexHostMCPTools(command.CodexIsolated.MCPServers)
	defer func() {
		for _, session := range sessions {
			_ = session.Close()
		}
	}()
	if err != nil {
		return err
	}

	frames := make(chan acpIncomingFrame, 64)
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	go readACPFrames(stdout, rawWriter, frames, stopReader, readerDone)
	defer func() {
		_ = stdin.Close()
		close(stopReader)
	}()

	table, _ := pricing.Load()
	client := &codexIsolatedClient{
		acpClient:    acpClient{stdin: stdin, frames: frames, root: root, runID: run.Record.ID, consume: consume, model: command.Model},
		tools:        tools,
		pricingTable: table,
	}
	initialize := fmt.Sprintf(`{"clientInfo":{"name":%q,"version":%q},"capabilities":{"experimentalApi":true}}`, acpClientName, acpClientVersion)
	if err := client.call(acpMethodInitialize, json.RawMessage(initialize), nil); err != nil {
		return err
	}
	if err := client.sendMessage(map[string]any{jsonMethodKey: "initialized", jsonParamsKey: struct{}{}}); err != nil {
		return fmt.Errorf("codex app-server initialized notification failed: %w", err)
	}
	var started struct {
		IsolatedDynamicTools bool   `json:"isolatedDynamicTools"`
		Model                string `json:"model"`
		Thread               struct {
			ID        string `json:"id"`
			Ephemeral bool   `json:"ephemeral"`
		} `json:"thread"`
	}
	if err := client.call("thread/start", codexThreadStartParams{
		Cwd: isolatedSandboxWorkspace, Ephemeral: true, IsolatedDynamicTools: true, Environments: []string{},
		BaseInstructions: codexIsolatedBaseInstructions, DeveloperInstructions: command.CodexIsolated.DeveloperInstructions,
		DynamicTools: dynamicTools, ApprovalPolicy: "never", Model: command.Model,
	}, &started); err != nil {
		return err
	}
	if !started.IsolatedDynamicTools || !started.Thread.Ephemeral || started.Thread.ID == "" {
		return errors.New("codex app-server did not acknowledge an ephemeral isolatedDynamicTools thread (upgrade Codex CLI to a version supporting isolatedDynamicTools); refusing to send prompt")
	}
	client.threadID = started.Thread.ID
	if started.Model != "" {
		client.model = started.Model
	}

	if client.checkCancelled() {
		return errors.New("dispatch was cancelled")
	}
	// As with ACP, the session event fences prompt delivery before turn/start.
	if err := client.emit(providerEvent{Kind: eventSession, SessionID: client.threadID}); err != nil {
		return err
	}
	if err := client.runTurn(command, prompt); err != nil {
		if !client.cancelled && !isForcedPipeClose(err, pipesForceClosed) {
			_ = client.emit(providerEvent{Kind: eventFailure, Reason: err.Error(), failureKind: failureKindFromError(err)})
		}
		return err
	}
	return drainACPFrames(stdin, frames, readerDone, "codex app-server")
}

// call sends one request and decodes its response into result when non-nil.
func (c *codexIsolatedClient) call(method string, params any, result any) error {
	c.nextID++
	if err := c.sendMessage(map[string]any{"id": c.nextID, jsonMethodKey: method, jsonParamsKey: params}); err != nil {
		return fmt.Errorf("codex app-server %s failed: %w", method, err)
	}
	raw, err := c.serve(c.nextID, acpHandshakeTimeout)
	if err == nil && result != nil {
		err = json.Unmarshal(raw, result)
	}
	if err != nil {
		return fmt.Errorf("codex app-server %s failed: %w", method, err)
	}
	return nil
}

// serve handles incoming frames until the response to pendingID arrives or,
// when pendingID is zero, until the turn completes.
func (c *codexIsolatedClient) serve(pendingID int64, timeout time.Duration) (json.RawMessage, error) {
	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	ticker := time.NewTicker(acpCancelPollInterval)
	defer ticker.Stop()
	for pendingID != 0 || !c.turnDone {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return nil, errors.New("codex app-server stdout closed")
			}
			if frame.err != nil {
				return nil, frame.err
			}
			hasID := len(frame.msg.ID) > 0 && !bytes.Equal(bytes.TrimSpace(frame.msg.ID), []byte("null"))
			switch {
			case frame.msg.Method != "" && hasID:
				if err := c.handleServerRequest(frame.msg); err != nil {
					return nil, err
				}
			case frame.msg.Method != "":
				if err := c.handleNotification(frame.msg); err != nil {
					return nil, err
				}
			case pendingID != 0 && matchRPCID(frame.msg.ID, pendingID):
				if frame.msg.Error != nil {
					return nil, frame.msg.Error
				}
				return frame.msg.Result, nil
			}
		case <-ticker.C:
			if c.checkCancelled() {
				return nil, errors.New("dispatch was cancelled")
			}
		case <-deadline:
			return nil, fmt.Errorf("timed out after %s", timeout)
		}
	}
	return nil, nil
}

// runTurn sends the prompt and serves the turn until Codex completes it.
func (c *codexIsolatedClient) runTurn(command providerCommand, prompt []byte) error {
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	c.turnPending = true
	err := c.call("turn/start", codexTurnStartParams{
		ThreadID: c.threadID, Input: []codexTextItem{{Type: jsonTextKey, Text: string(prompt)}},
		Environments: []string{}, Model: command.Model, Effort: command.Effort,
	}, &started)
	c.turnPending = false
	if err != nil {
		return err
	}
	if c.turnID = started.Turn.ID; c.turnID == "" {
		return errors.New("codex app-server turn/start returned an empty turn id")
	}
	if err := c.flushDeferredToolCalls(); err != nil {
		return err
	}
	if _, err := c.serve(0, 0); err != nil {
		return err
	}
	if c.turnErr != nil {
		return c.turnErr
	}
	if c.finalAnswer == "" {
		return errors.New("codex isolated turn completed without a final answer")
	}
	if err := c.emit(providerEvent{Kind: eventAnswer, Answer: c.finalAnswer}); err != nil {
		return err
	}
	return c.emit(providerEvent{Kind: eventComplete})
}

func (c *codexIsolatedClient) flushDeferredToolCalls() error {
	deferred := c.deferredToolCalls
	c.deferredToolCalls = nil
	for _, msg := range deferred {
		if err := c.handleServerRequest(msg); err != nil {
			return err
		}
	}
	return nil
}

// callHostMCPTool executes one host session MCP tool while polling for durable
// dispatch cancellation so an in-flight call unblocks promptly on cancel.
func (c *codexIsolatedClient) callHostMCPTool(tool codexHostMCPTool, arguments json.RawMessage) (codexToolResult, error) {
	if c.checkCancelled() {
		return codexToolResult{}, errors.New("dispatch was cancelled")
	}
	callCtx, cancel := context.WithTimeout(context.Background(), codexIsolatedMCPCallTimeout)
	defer cancel()
	done, watched := make(chan struct{}), make(chan struct{})
	root, runID := c.root, c.runID
	go func() {
		defer close(watched)
		ticker := time.NewTicker(acpCancelPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if current, err := loadRunRecord(root, runID); err == nil && current.State == dispatchStateCancelled {
					cancel()
					return
				}
			}
		}
	}()
	result := tool.call(callCtx, arguments)
	close(done)
	<-watched
	if c.checkCancelled() {
		return codexToolResult{}, errors.New("dispatch was cancelled")
	}
	return result, nil
}

// handleServerRequest serves a dynamic tool call for the authorized turn and
// fails closed on every other server request.
func (c *codexIsolatedClient) handleServerRequest(msg acpJSONRPCMessage) error {
	if msg.Method != "item/tool/call" {
		return fmt.Errorf("codex isolated dispatch received unexpected server request %q", msg.Method)
	}
	var req struct {
		ThreadID  string          `json:"threadId"`
		TurnID    string          `json:"turnId"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(msg.Params, &req); err != nil {
		return fmt.Errorf("decode codex item/tool/call request: %w", err)
	}
	if c.turnPending && c.turnID == "" && !c.turnDone {
		if c.threadID == "" || req.ThreadID != c.threadID || req.TurnID == "" {
			return fmt.Errorf("codex isolated dispatch received item/tool/call for thread %q turn %q outside the authorized turn", req.ThreadID, req.TurnID)
		}
		if len(c.deferredToolCalls) >= codexMaxDeferredToolCalls {
			return errors.New("codex isolated dispatch exceeded maximum buffered tool calls while awaiting turn/start response")
		}
		c.deferredToolCalls = append(c.deferredToolCalls, msg)
		return nil
	}
	if c.turnID == "" || c.turnDone || req.ThreadID != c.threadID || req.TurnID != c.turnID {
		return fmt.Errorf("codex isolated dispatch received item/tool/call for thread %q turn %q outside the authorized turn", req.ThreadID, req.TurnID)
	}
	if c.checkCancelled() {
		return errors.New("dispatch was cancelled")
	}
	result := codexToolError(fmt.Sprintf("tool %q is not exposed in this isolated session", req.Tool))
	if tool, ok := c.tools[req.Tool]; ok {
		var err error
		result, err = c.callHostMCPTool(tool, req.Arguments)
		if err != nil {
			return err
		}
	}
	if err := c.emit(providerEvent{Kind: eventProgress, Activity: "dynamic_tool_call"}); err != nil {
		return err
	}
	return c.sendMessage(map[string]any{"id": msg.ID, "result": result})
}

func (c *codexIsolatedClient) handleNotification(msg acpJSONRPCMessage) error {
	var params struct {
		ThreadID string `json:"threadId"`
		Item     struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"item"`
		Turn struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Message        string `json:"message"`
				CodexErrorInfo any    `json:"codexErrorInfo"`
			} `json:"error"`
		} `json:"turn"`
		TokenUsage struct {
			Total *codexAppServerTokens `json:"total"`
			Last  *codexAppServerTokens `json:"last"`
		} `json:"tokenUsage"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	// Only a turn completion must decode; any other shape is progress.
	decodeErr := json.Unmarshal(msg.Params, &params)
	if c.threadID != "" && params.ThreadID != "" && params.ThreadID != c.threadID {
		return nil
	}
	activity := msg.Method
	switch msg.Method {
	case "turn/started":
		activity = "turn.started"
	case "item/agentMessage/delta":
		activity = textDeltaActivity
	case "item/completed":
		if params.Item.Type == "agentMessage" && params.Item.Text != "" {
			c.finalAnswer = params.Item.Text
		}
	case "thread/tokenUsage/updated":
		return c.handleTokenUsage(params.TokenUsage.Total, params.TokenUsage.Last)
	case "turn/completed":
		if decodeErr != nil {
			return fmt.Errorf("decode codex turn/completed notification: %w", decodeErr)
		}
		if c.turnID != "" && params.Turn.ID != "" && params.Turn.ID != c.turnID {
			return nil
		}
		c.turnDone = true
		if params.Turn.Status != dispatchStateCompleted {
			reason, kind := fmt.Sprintf("Codex isolated turn ended with status %q", params.Turn.Status), ""
			if failure := params.Turn.Error; failure != nil {
				if strings.TrimSpace(failure.Message) != "" {
					reason = failure.Message
				}
				if failure.CodexErrorInfo == "unauthorized" {
					kind = FailureKindAuthRequired
				}
			}
			c.turnErr = withFailureKind(errors.New(reason), kind)
		}
		return nil
	}
	return c.emit(providerEvent{Kind: eventProgress, Activity: activity, Reason: params.Error.Message})
}

// handleTokenUsage reports the thread's cumulative tokens, with a cost
// estimate only while the priced requests account for those totals.
func (c *codexIsolatedClient) handleTokenUsage(total, last *codexAppServerTokens) error {
	// Codex repeats its latest snapshot.
	if total == nil || (c.usageTotal != nil && pricing.CodexTokens(*total).RequestKey() == c.usageTotal.RequestKey()) {
		return nil
	}
	c.usageTotal = new(pricing.CodexTokens(*total))
	if last == nil || last.InputTokens == nil || last.CachedInputTokens == nil || last.OutputTokens == nil ||
		c.usageCost.AddRequest(c.pricingTable, "dispatch", c.model, pricing.CodexTokens(*last)) != nil {
		c.unpriced = true
	} else {
		c.pricedInput += *last.InputTokens
		c.pricedCached += *last.CachedInputTokens
		c.pricedOutput += *last.OutputTokens
	}
	usage := &Usage{Tokens: c.usageTotal.Tokens(), Model: c.model}
	if !c.unpriced && matchesCount(total.InputTokens, c.pricedInput) &&
		matchesCount(total.CachedInputTokens, c.pricedCached) && matchesCount(total.OutputTokens, c.pricedOutput) {
		usage.EstimatedCostUSD = new(c.usageCost.Range().Midpoint())
	}
	return c.emit(providerEvent{Kind: eventProgress, Activity: jsonUsageKey, Usage: usage})
}

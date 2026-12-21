package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

const (
	codexIsolatedBaseInstructions = "You are running in an isolated sandbox without built-in tools or filesystem access. Use only the tools explicitly provided in this session."
	codexIsolatedMCPCallTimeout   = 5 * time.Minute
	codexIsolatedMCPInitTimeout   = 30 * time.Second
)

// codexIsolatedConfig carries the host-side setup needed to drive an isolated
// `codex app-server --stdio` invocation.
type codexIsolatedConfig struct {
	DeveloperInstructions string
	MCPServers            []isolatedMCPBridgeSpec
}

type codexDynamicToolSpec struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type codexDynamicToolBinding struct {
	session *mcp.ClientSession
	rawName string
}

func connectCodexHostMCPServer(spec isolatedMCPBridgeSpec) (*mcp.ClientSession, []codexDynamicToolSpec, []string, error) {
	args := sessionMCPWrapperArgsWithSpec(spec.RunDir, spec.ServerName, spec.SpecPath, spec.Digest, false)
	// #nosec G204 -- spec.Executable is the verified Agent Layer executable running __dispatch-session-mcp.
	cmd := exec.CommandContext(context.Background(), spec.Executable, args...)
	cmd.Stderr = io.Discard
	initCtx, cancel := context.WithTimeout(context.Background(), codexIsolatedMCPInitTimeout)
	defer cancel()
	session, err := mcp.NewClient(&mcp.Implementation{Name: acpClientName, Version: acpClientVersion}, nil).
		Connect(initCtx, &mcp.CommandTransport{Command: cmd, TerminateDuration: time.Second}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("connect Codex host MCP server %q: %w", spec.ServerName, err)
	}
	var (
		specs       []codexDynamicToolSpec
		rawNames    []string
		cursor      string
		seenCursors = make(map[string]bool)
	)
	for {
		page, err := session.ListTools(initCtx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			_ = session.Close()
			return nil, nil, nil, fmt.Errorf("list tools from Codex host MCP server %q: %w", spec.ServerName, err)
		}
		for _, tool := range page.Tools {
			if strings.TrimSpace(tool.Name) == "" {
				_ = session.Close()
				return nil, nil, nil, fmt.Errorf("MCP server %q returned tool with empty name", spec.ServerName)
			}
			schema := json.RawMessage(`{"type":"object","properties":{}}`)
			if tool.InputSchema != nil {
				if encoded, err := json.Marshal(tool.InputSchema); err == nil {
					if trimmed := bytes.TrimSpace(encoded); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
						schema = trimmed
					}
				}
			}
			specs = append(specs, codexDynamicToolSpec{
				Type:        "function",
				Name:        codexIsolatedDynamicToolName(spec.ServerName, tool.Name),
				Description: tool.Description,
				InputSchema: schema,
			})
			rawNames = append(rawNames, tool.Name)
		}
		if page.NextCursor == "" {
			break
		}
		if seenCursors[page.NextCursor] {
			_ = session.Close()
			return nil, nil, nil, fmt.Errorf("MCP server %q repeated tools/list pagination cursor", spec.ServerName)
		}
		seenCursors[page.NextCursor] = true
		cursor = page.NextCursor
	}
	return session, specs, rawNames, nil
}

// codexIsolatedDynamicToolName formats a dynamic tool name for Codex app-server.
// Codex reserves the "mcp__" prefix for native MCP integrations, so tools are
// namespaced as "<server>__<tool>" (avoiding a bare "mcp" server prefix).
func codexIsolatedDynamicToolName(serverName, toolName string) string {
	normServer := strings.ReplaceAll(serverName, "-", "_")
	if normServer == acpKindMCP {
		normServer = "session_mcp"
	}
	return normServer + "__" + toolName
}

func callCodexHostMCPTool(binding codexDynamicToolBinding, arguments json.RawMessage) map[string]any {
	argsVal := any(map[string]any{})
	if trimmed := bytes.TrimSpace(arguments); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var parsed any
		if err := json.Unmarshal(trimmed, &parsed); err != nil {
			return map[string]any{jsonSuccessKey: false, jsonErrorMessageKey: "invalid tool arguments JSON: " + err.Error()}
		}
		argsVal = parsed
	}
	callCtx, cancel := context.WithTimeout(context.Background(), codexIsolatedMCPCallTimeout)
	defer cancel()
	res, err := binding.session.CallTool(callCtx, &mcp.CallToolParams{Name: binding.rawName, Arguments: argsVal})
	if err != nil {
		return map[string]any{jsonSuccessKey: false, jsonErrorMessageKey: err.Error()}
	}
	items := make([]map[string]any, 0, len(res.Content))
	for _, entry := range res.Content {
		if textContent, ok := entry.(*mcp.TextContent); ok {
			items = append(items, map[string]any{jsonTypeKey: codexInputTextType, jsonTextKey: textContent.Text})
			continue
		}
		if raw, err := json.Marshal(entry); err == nil {
			items = append(items, map[string]any{jsonTypeKey: codexInputTextType, jsonTextKey: string(raw)})
		}
	}
	if len(items) == 0 && res.IsError {
		items = append(items, map[string]any{jsonTypeKey: codexInputTextType, jsonTextKey: "tool returned an error"})
	}
	return map[string]any{jsonSuccessKey: !res.IsError, "contentItems": items}
}

type codexIsolatedClient struct {
	stdin           io.WriteCloser
	writeMu         sync.Mutex
	frames          <-chan acpIncomingFrame
	nextID          int64
	root            string
	runID           string
	model           string
	consume         func(providerEvent) error
	tools           map[string]codexDynamicToolBinding
	threadID        string
	turnID          string
	allowToolCalls  bool
	answer          strings.Builder
	completedAnswer string
	answerTruncated bool
	turnDone        bool
	turnErr         error
	cancelled       bool
	pricingTable    pricing.Table
	usageCost       pricing.CodexCost
	usagePriced     bool
	pricedInput     int
	pricedCached    int
	pricedOutput    int
	lastTotalKey    [2]int
	hasUsageTotal   bool
}

// runCodexIsolatedDispatch drives `codex app-server --stdio` inside the
// isolated sandbox with `isolatedDynamicTools: true`, `ephemeral: true`, and
// `environments: []`, routing ONLY explicitly attached SessionMCPServers tools
// as dynamic tools to host-side `al __dispatch-session-mcp` processes.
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
	if command.CodexIsolated == nil {
		return exitError(ExitConfig, "isolated Codex dispatch missing configuration")
	}
	if command.RunMode == dispatchModeResume {
		return exitError(ExitUnavailable, "isolated Codex threads are ephemeral and cannot be resumed")
	}

	var (
		hostSessions []*mcp.ClientSession
		dynamicSpecs = []codexDynamicToolSpec{}
		bindings     = make(map[string]codexDynamicToolBinding)
	)
	defer func() {
		for _, s := range hostSessions {
			_ = s.Close()
		}
	}()
	for _, spec := range command.CodexIsolated.MCPServers {
		session, specs, rawNames, err := connectCodexHostMCPServer(spec)
		if err != nil {
			return err
		}
		hostSessions = append(hostSessions, session)
		for i, toolSpec := range specs {
			if _, dup := bindings[toolSpec.Name]; dup {
				return fmt.Errorf("duplicate Codex isolated dynamic tool name %q", toolSpec.Name)
			}
			bindings[toolSpec.Name] = codexDynamicToolBinding{session: session, rawName: rawNames[i]}
			dynamicSpecs = append(dynamicSpecs, toolSpec)
		}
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
		stdin: stdin, frames: frames, root: root, runID: run.Record.ID,
		model: command.Model, consume: consume, tools: bindings,
		pricingTable: table, usagePriced: true,
	}

	if _, err := client.call(acpMethodInitialize, map[string]any{
		jsonClientInfoKey: map[string]any{"name": acpClientName, "version": acpClientVersion},
		"capabilities":    map[string]any{"experimentalApi": true},
	}, acpHandshakeTimeout); err != nil {
		return fmt.Errorf("codex app-server initialize failed: %w", err)
	}
	if err := client.sendMessage(map[string]any{jsonMethodKey: "initialized", jsonParamsKey: map[string]any{}}); err != nil {
		return fmt.Errorf("codex app-server initialized notification failed: %w", err)
	}

	threadParams := map[string]any{
		jsonCwdKey:              isolatedSandboxWorkspace,
		"ephemeral":             true,
		"isolatedDynamicTools":  true,
		"environments":          []string{},
		"baseInstructions":      codexIsolatedBaseInstructions,
		"developerInstructions": command.CodexIsolated.DeveloperInstructions,
		"dynamicTools":          dynamicSpecs,
		"approvalPolicy":        "never",
	}
	if command.Model != "" {
		threadParams["model"] = command.Model
	}
	rawThread, err := client.call("thread/start", threadParams, acpHandshakeTimeout)
	if err != nil {
		return fmt.Errorf("codex app-server thread/start failed: %w", err)
	}
	var threadResp struct {
		IsolatedDynamicTools bool   `json:"isolatedDynamicTools"`
		Model                string `json:"model"`
		Thread               struct {
			ID        string `json:"id"`
			Ephemeral bool   `json:"ephemeral"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(rawThread, &threadResp); err != nil {
		return fmt.Errorf("decode codex app-server thread/start response: %w", err)
	}
	if !threadResp.IsolatedDynamicTools {
		return errors.New("codex app-server did not acknowledge isolatedDynamicTools: true; refusing to send prompt")
	}
	if !threadResp.Thread.Ephemeral {
		return errors.New("codex app-server did not acknowledge ephemeral: true; refusing to send prompt")
	}
	threadID := strings.TrimSpace(threadResp.Thread.ID)
	if threadID == "" {
		return errors.New("codex app-server thread/start returned an empty thread id")
	}
	client.threadID = threadID
	if threadResp.Model != "" {
		client.model = threadResp.Model
	}

	if client.checkCancelled() {
		return errors.New("dispatch was cancelled")
	}
	// Fence prompt delivery before sending turn/start, matching ACP.
	if err := client.emit(providerEvent{Kind: eventSession, SessionID: threadID}); err != nil {
		return err
	}

	turnParams := map[string]any{
		"threadId":     threadID,
		"input":        []map[string]any{{jsonTypeKey: jsonTextKey, jsonTextKey: string(prompt)}},
		"environments": []string{},
	}
	if command.Model != "" {
		turnParams["model"] = command.Model
	}
	if command.Effort != "" {
		turnParams["effort"] = command.Effort
	}
	rawTurn, err := client.call("turn/start", turnParams, acpHandshakeTimeout)
	if err != nil {
		if !client.cancelled && !isForcedPipeClose(err, pipesForceClosed) {
			_ = client.emit(providerEvent{Kind: eventFailure, Reason: err.Error(), failureKind: failureKindFromError(err)})
		}
		return fmt.Errorf("codex app-server turn/start failed: %w", err)
	}
	var turnResp struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := json.Unmarshal(rawTurn, &turnResp); err != nil {
		decodeErr := fmt.Errorf("decode codex app-server turn/start response: %w", err)
		_ = client.emit(providerEvent{Kind: eventFailure, Reason: decodeErr.Error()})
		return decodeErr
	}
	turnID := strings.TrimSpace(turnResp.Turn.ID)
	if turnID == "" {
		emptyErr := errors.New("codex app-server turn/start returned an empty turn id")
		_ = client.emit(providerEvent{Kind: eventFailure, Reason: emptyErr.Error()})
		return emptyErr
	}
	client.turnID = turnID
	client.allowToolCalls = true

	if err := client.waitForTurnCompletion(); err != nil {
		if !client.cancelled && !isForcedPipeClose(err, pipesForceClosed) {
			_ = client.emit(providerEvent{Kind: eventFailure, Reason: err.Error(), failureKind: failureKindFromError(err)})
		}
		return err
	}

	_ = stdin.Close()
	drainTimer := time.NewTimer(providerShutdownGrace)
	defer drainTimer.Stop()
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				<-readerDone
				return nil
			}
			if frame.err != nil {
				<-readerDone
				return frame.err
			}
		case <-drainTimer.C:
			return fmt.Errorf("codex app-server stdout did not close within %s after turn completion", providerShutdownGrace)
		}
	}
}

func (c *codexIsolatedClient) emit(event providerEvent) error {
	if event.ReceivedAt.IsZero() {
		event.ReceivedAt = time.Now().UTC()
	}
	return c.consume(event)
}

func (c *codexIsolatedClient) sendMessage(payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if deadliner, ok := c.stdin.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = deadliner.SetWriteDeadline(time.Now().Add(acpWriteDeadline))
		defer func() { _ = deadliner.SetWriteDeadline(time.Time{}) }()
	}
	_, err = c.stdin.Write(encoded)
	return err
}

func (c *codexIsolatedClient) checkCancelled() bool {
	if c.cancelled {
		return true
	}
	current, err := loadRunRecord(c.root, c.runID)
	if err == nil && current.State == dispatchStateCancelled {
		c.cancelled = true
		return true
	}
	return false
}

func (c *codexIsolatedClient) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	c.nextID++
	id := c.nextID
	if err := c.sendMessage(map[string]any{"id": id, jsonMethodKey: method, jsonParamsKey: params}); err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(acpCancelPollInterval)
	defer ticker.Stop()
	for {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return nil, fmt.Errorf("codex app-server stdout closed while awaiting %s response", method)
			}
			if frame.err != nil {
				return nil, frame.err
			}
			if matched, result, err := c.dispatchFrame(frame.msg, id); matched || err != nil {
				return result, err
			}
		case <-ticker.C:
			if c.checkCancelled() {
				return nil, errors.New("dispatch was cancelled")
			}
		case <-timer.C:
			return nil, fmt.Errorf("timed out waiting for codex app-server %s response after %s", method, timeout)
		}
	}
}

func (c *codexIsolatedClient) waitForTurnCompletion() error {
	ticker := time.NewTicker(acpCancelPollInterval)
	defer ticker.Stop()
	for !c.turnDone {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return errors.New("codex app-server stdout closed before turn/completed")
			}
			if frame.err != nil {
				return frame.err
			}
			if _, _, err := c.dispatchFrame(frame.msg, 0); err != nil {
				return err
			}
		case <-ticker.C:
			if c.checkCancelled() {
				return errors.New("dispatch was cancelled")
			}
		}
	}
	if c.turnErr != nil {
		return c.turnErr
	}
	answer := c.completedAnswer
	if answer == "" {
		answer = c.answer.String()
		if c.answerTruncated {
			answer += truncatedAnswerNotice
		}
	}
	if answer == "" {
		return errors.New("codex isolated turn completed without a final answer")
	}
	if err := c.emit(providerEvent{Kind: eventAnswer, Answer: answer}); err != nil {
		return err
	}
	return c.emit(providerEvent{Kind: eventComplete})
}

func (c *codexIsolatedClient) dispatchFrame(msg acpJSONRPCMessage, pendingID int64) (bool, json.RawMessage, error) {
	if msg.JSONRPC != "" && msg.JSONRPC != jsonRPCVersion {
		return false, nil, fmt.Errorf("unexpected codex app-server JSON-RPC version %q", msg.JSONRPC)
	}
	trimmedID := bytes.TrimSpace(msg.ID)
	hasID := len(trimmedID) > 0 && !bytes.Equal(trimmedID, []byte("null"))
	if msg.Method != "" && hasID {
		return false, nil, c.handleServerRequest(msg)
	}
	if msg.Method != "" {
		return false, nil, c.handleNotification(msg)
	}
	if pendingID != 0 && matchRPCID(msg.ID, pendingID) {
		if msg.Error != nil {
			return true, nil, msg.Error
		}
		return true, msg.Result, nil
	}
	return false, nil, nil
}

func (c *codexIsolatedClient) sendServerError(id json.RawMessage, code int, message string) {
	_ = c.sendMessage(map[string]any{
		"id": id,
		jsonErrorKey: map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func (c *codexIsolatedClient) handleServerRequest(msg acpJSONRPCMessage) error {
	if msg.Method != "item/tool/call" {
		c.sendServerError(msg.ID, acpRPCMethodNotFound, fmt.Sprintf("isolated codex dispatch refuses server request %q", msg.Method))
		return fmt.Errorf("codex isolated dispatch received unexpected server request %q", msg.Method)
	}
	if !c.allowToolCalls || c.threadID == "" || c.turnID == "" {
		c.sendServerError(msg.ID, -32600, "isolated codex dispatch refuses item/tool/call outside an authorized turn")
		return errors.New("codex isolated dispatch received item/tool/call outside an authorized turn")
	}
	var req struct {
		ThreadID  string          `json:"threadId"`
		TurnID    string          `json:"turnId"`
		CallID    string          `json:"callId"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(msg.Params, &req); err != nil {
		c.sendServerError(msg.ID, -32602, "invalid item/tool/call parameters")
		return fmt.Errorf("decode codex item/tool/call request: %w", err)
	}
	if req.ThreadID == "" || req.ThreadID != c.threadID {
		c.sendServerError(msg.ID, -32600, "item/tool/call targeted unexpected thread")
		return fmt.Errorf("codex item/tool/call targeted unexpected thread %q (want %q)", req.ThreadID, c.threadID)
	}
	if req.TurnID == "" || req.TurnID != c.turnID {
		c.sendServerError(msg.ID, -32600, "item/tool/call targeted unexpected turn")
		return fmt.Errorf("codex item/tool/call targeted unexpected turn %q (want %q)", req.TurnID, c.turnID)
	}
	var response map[string]any
	if binding, ok := c.tools[req.Tool]; !ok {
		response = map[string]any{jsonSuccessKey: false, jsonErrorMessageKey: fmt.Sprintf("tool %q is not exposed in this isolated session", req.Tool)}
	} else {
		response = callCodexHostMCPTool(binding, req.Arguments)
	}
	if err := c.emit(providerEvent{Kind: eventProgress, Activity: "dynamic_tool_call"}); err != nil {
		return err
	}
	return c.sendMessage(map[string]any{"id": msg.ID, "result": response})
}

func (c *codexIsolatedClient) handleNotification(msg acpJSONRPCMessage) error {
	switch msg.Method {
	case "turn/started":
		return c.emit(providerEvent{Kind: eventProgress, Activity: "turn.started"})
	case "item/agentMessage/delta":
		var delta struct {
			ThreadID string `json:"threadId"`
			Delta    string `json:"delta"`
		}
		if json.Unmarshal(msg.Params, &delta) == nil && (delta.ThreadID == "" || delta.ThreadID == c.threadID) && delta.Delta != "" {
			if !c.answerTruncated && appendRetainedText(&c.answer, delta.Delta) {
				c.answerTruncated = true
			}
			return c.emit(providerEvent{Kind: eventProgress, Activity: textDeltaActivity})
		}
		return nil
	case "item/completed":
		var completed struct {
			ThreadID string `json:"threadId"`
			Item     struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(msg.Params, &completed) == nil && (completed.ThreadID == "" || completed.ThreadID == c.threadID) &&
			completed.Item.Type == "agentMessage" && completed.Item.Text != "" {
			c.completedAnswer = completed.Item.Text
		}
		return c.emit(providerEvent{Kind: eventProgress, Activity: "item.completed"})
	case "thread/tokenUsage/updated":
		return c.handleTokenUsage(msg.Params)
	case "turn/completed":
		var completed struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Error  *struct {
					Message        string          `json:"message"`
					CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
				} `json:"error"`
			} `json:"turn"`
		}
		if err := json.Unmarshal(msg.Params, &completed); err != nil {
			return fmt.Errorf("decode codex turn/completed notification: %w", err)
		}
		if c.threadID != "" && completed.ThreadID != "" && completed.ThreadID != c.threadID {
			return nil
		}
		if c.turnID != "" && completed.Turn.ID != "" && completed.Turn.ID != c.turnID {
			return nil
		}
		c.turnDone = true
		c.allowToolCalls = false
		if completed.Turn.Status != dispatchStateCompleted {
			reason := fmt.Sprintf("Codex isolated turn ended with status %q", completed.Turn.Status)
			var kind string
			if completed.Turn.Error != nil {
				if strings.TrimSpace(completed.Turn.Error.Message) != "" {
					reason = completed.Turn.Error.Message
				}
				if codexErrorInfoIsAuth(completed.Turn.Error.CodexErrorInfo) {
					kind = FailureKindAuthRequired
				}
			}
			c.turnErr = withFailureKind(errors.New(reason), kind)
		}
		return nil
	case jsonErrorKey:
		var errNotif struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(msg.Params, &errNotif) == nil && errNotif.Error.Message != "" {
			return c.emit(providerEvent{Kind: eventProgress, Activity: jsonErrorKey, Reason: errNotif.Error.Message})
		}
		return nil
	default:
		return c.emit(providerEvent{Kind: eventProgress, Activity: msg.Method})
	}
}

func (c *codexIsolatedClient) handleTokenUsage(raw json.RawMessage) error {
	var payload struct {
		ThreadID   string `json:"threadId"`
		TokenUsage struct {
			Total *codexAppServerTokenBreakdown `json:"total"`
			Last  *codexAppServerTokenBreakdown `json:"last"`
		} `json:"tokenUsage"`
	}
	_ = json.Unmarshal(raw, &payload)
	if payload.TokenUsage.Total == nil {
		return nil
	}
	if c.threadID != "" && payload.ThreadID != "" && payload.ThreadID != c.threadID {
		return nil
	}
	total := payload.TokenUsage.Total.toCodexTokens()
	key := total.RequestKey()
	if c.hasUsageTotal && key == c.lastTotalKey {
		return nil
	}
	c.hasUsageTotal, c.lastTotalKey = true, key
	if payload.TokenUsage.Last != nil {
		last := payload.TokenUsage.Last.toCodexTokens()
		if last.InputTokens == nil || last.CachedInputTokens == nil || last.OutputTokens == nil ||
			c.usageCost.AddRequest(c.pricingTable, "dispatch", c.model, last) != nil {
			c.usagePriced = false
		} else {
			c.pricedInput += *last.InputTokens
			c.pricedCached += *last.CachedInputTokens
			c.pricedOutput += *last.OutputTokens
		}
	} else {
		c.usagePriced = false
	}
	usage := &Usage{Tokens: total.Tokens(), Model: c.model}
	if c.usagePriced && matchesCount(total.InputTokens, c.pricedInput) &&
		matchesCount(total.CachedInputTokens, c.pricedCached) && matchesCount(total.OutputTokens, c.pricedOutput) {
		usage.EstimatedCostUSD = new(c.usageCost.Range().Midpoint())
	}
	return c.emit(providerEvent{Kind: eventProgress, Activity: jsonUsageKey, Usage: usage})
}

type codexAppServerTokenBreakdown struct {
	InputTokens           *int `json:"inputTokens"`
	CachedInputTokens     *int `json:"cachedInputTokens"`
	OutputTokens          *int `json:"outputTokens"`
	ReasoningOutputTokens *int `json:"reasoningOutputTokens"`
}

func (b codexAppServerTokenBreakdown) toCodexTokens() pricing.CodexTokens {
	return pricing.CodexTokens{
		InputTokens:           b.InputTokens,
		CachedInputTokens:     b.CachedInputTokens,
		OutputTokens:          b.OutputTokens,
		ReasoningOutputTokens: b.ReasoningOutputTokens,
	}
}

func codexErrorInfoIsAuth(raw json.RawMessage) bool {
	var code string
	return json.Unmarshal(bytes.TrimSpace(raw), &code) == nil && code == "unauthorized"
}

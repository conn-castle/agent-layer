package agentdispatch

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

const (
	codexTurnCompleted            = "turn/completed"
	codexMaxDynamicToolNameLen    = 128
	codexIsolatedBaseInstructions = "You are running in an isolated sandbox without built-in tools or filesystem access. Use only the tools explicitly provided in this session."
	codexIsolatedConfigTOML       = "[analytics]\nenabled = false\n"
	codexIsolatedMCPCallTimeout   = 5 * time.Minute
	codexIsolatedMCPInitTimeout   = 30 * time.Second
)

// formatIsolatedSkillsInstructions inlines the allowlisted skills for isolated
// Codex and Muse, which have no tool to load a skill from the filesystem.
func formatIsolatedSkillsInstructions(skills []config.Skill) string {
	var b strings.Builder
	for _, skill := range skills {
		if file, ok := skill.Tree.File(skillEntryFile); ok {
			fmt.Fprintf(&b, "\n<skill name=%q>\n%s\n</skill>\n", skill.Name, bytes.TrimRight(file.Data, "\n"))
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "Allowlisted skills for this isolated session:\n" + b.String()
}

type codexToolResult struct {
	Success      bool                `json:"success"`
	ContentItems []map[string]string `json:"contentItems"`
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

// Each dynamic tool routes to a host session MCP wrapper. Close all opened
// sessions on return from dispatch, including on partial setup failure.
func (c *codexIsolatedClient) connectTools(launch *isolatedProviderLaunch, servers []string) ([]map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), codexIsolatedMCPInitTimeout)
	defer cancel()
	specs := []map[string]any{}
	for _, serverName := range servers {
		session, err := mcp.NewClient(&mcp.Implementation{Name: acpClientName, Version: acpClientVersion}, nil).
			Connect(ctx, &mcp.CommandTransport{Command: launch.mcpCommand(serverName), TerminateDuration: time.Second}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		if err != nil {
			return nil, fmt.Errorf("connect Codex host MCP server %q: %w", serverName, err)
		}
		c.sessions = append(c.sessions, session)
		seenInServer := make(map[string]bool)
		for tool, err := range session.Tools(ctx, nil) {
			if err != nil {
				return nil, fmt.Errorf("list tools from Codex host MCP server %q: %w", serverName, err)
			}
			if tool.Name == "" || seenInServer[tool.Name] {
				return nil, fmt.Errorf("MCP server %q returned an empty or duplicate tool name %q", serverName, tool.Name)
			}
			seenInServer[tool.Name] = true
			name := codexIsolatedDynamicToolName(serverName, tool.Name, c.tools)
			if _, duplicate := c.tools[name]; duplicate {
				return nil, fmt.Errorf("MCP server %q tool %q collided with dynamic tool alias %q", serverName, tool.Name, name)
			}
			schema := tool.InputSchema
			if schema == nil {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			c.tools[name] = codexHostMCPTool{session: session, name: tool.Name}
			specs = append(specs, map[string]any{
				jsonTypeKey: "function", jsonNameKey: name, "description": tool.Description, "inputSchema": schema,
			})
		}
	}
	return specs, nil
}

var invalidCodexToolChar = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// Hash names that need escaping, truncation or disambiguation. Codex
// reserves the mcp__ prefix even for tools served outside its MCP client.
func codexIsolatedDynamicToolName(serverName, toolName string, used map[string]codexHostMCPTool) string {
	base := serverName + "__" + toolName
	_, taken := used[base]
	if strings.HasPrefix(strings.ToLower(base), "mcp__") {
		base = "session_" + base
	} else if !taken && len(base) <= codexMaxDynamicToolNameLen && !invalidCodexToolChar.MatchString(base) {
		return base
	}
	base = invalidCodexToolChar.ReplaceAllString(base, "_")
	sum := sha256.Sum256([]byte(serverName + "\x00" + toolName))
	suffix := fmt.Sprintf("_%x", sum[:8])
	return base[:min(len(base), codexMaxDynamicToolNameLen-len(suffix))] + suffix
}

func codexText(text string) map[string]string {
	return map[string]string{jsonTypeKey: "inputText", jsonTextKey: text}
}

func (t codexHostMCPTool) call(ctx context.Context, arguments json.RawMessage) codexToolResult {
	if len(arguments) == 0 || string(arguments) == "null" {
		arguments = json.RawMessage("{}")
	}
	res, err := t.session.CallTool(ctx, &mcp.CallToolParams{Name: t.name, Arguments: arguments})
	if err != nil {
		return codexToolError(err.Error())
	}
	items := make([]map[string]string, 0, len(res.Content))
	for _, entry := range res.Content {
		switch item := entry.(type) {
		case *mcp.TextContent:
			items = append(items, codexText(item.Text))
		case *mcp.ImageContent:
			mime := cmp.Or(strings.TrimSpace(item.MIMEType), "application/octet-stream")
			url := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(item.Data)
			items = append(items, map[string]string{jsonTypeKey: "inputImage", "imageUrl": url})
		default:
			raw, err := json.Marshal(entry)
			if err != nil {
				return codexToolError(err.Error())
			}
			items = append(items, codexText(string(raw)))
		}
	}
	if res.StructuredContent != nil {
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			return codexToolError(err.Error())
		}
		// Servers usually repeat the structured result as text. Forward it
		// separately only when they did not.
		if !slices.ContainsFunc(items, func(item map[string]string) bool { return sameJSON(item[jsonTextKey], raw) }) {
			items = append(items, codexText(string(raw)))
		}
	}
	if len(items) == 0 && res.IsError {
		return codexToolError("tool returned an error")
	}
	return codexToolResult{Success: !res.IsError, ContentItems: items}
}

func sameJSON(text string, raw []byte) bool {
	var a, b any
	return json.Unmarshal([]byte(text), &a) == nil && json.Unmarshal(raw, &b) == nil && reflect.DeepEqual(a, b)
}

func codexToolError(message string) codexToolResult {
	return codexToolResult{ContentItems: []map[string]string{codexText(message)}}
}

// codexIsolatedClient speaks the Codex app-server protocol over acpClient's
// newline-delimited JSON-RPC writer, event emission, and cancellation polling.
type codexIsolatedClient struct {
	acpClient
	tools       map[string]codexHostMCPTool
	threadID    string
	turnID      string
	turnSent    bool
	turnDone    bool
	sessions    []*mcp.ClientSession
	finalAnswer string
	usage       codexUsageAccumulator
}

func runCodexIsolatedDispatch(
	stdin io.WriteCloser, stdout io.Reader, rawWriter io.Writer, command providerCommand,
	prompt []byte, root string, run *dispatchRun, consume func(providerEvent) error, pipesForceClosed *atomic.Bool,
) error {
	frames := make(chan acpIncomingFrame, 64)
	client := &codexIsolatedClient{
		acpClient: acpClient{stdin: stdin, frames: frames, root: root, runID: run.Record.ID, consume: consume, model: command.Model},
		tools:     make(map[string]codexHostMCPTool),
		usage:     newCodexUsageAccumulator(nil),
	}
	defer func() {
		for _, session := range client.sessions {
			_ = session.Close()
		}
	}()
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	go readACPFrames(stdout, rawWriter, frames, stopReader, readerDone)
	defer func() {
		_ = stdin.Close()
		close(stopReader)
	}()
	// The app-server is already running. A setup failure closes its stdin
	// through the defer above and records why.
	dynamicTools, err := client.connectTools(command.Isolated, command.SessionMCPServers)
	if err != nil {
		_ = client.emit(providerEvent{Kind: eventFailure, Reason: err.Error()})
		return err
	}

	initialize := map[string]any{
		jsonClientInfoKey: map[string]string{jsonNameKey: acpClientName, jsonVersionKey: acpClientVersion},
		"capabilities":    map[string]bool{"experimentalApi": true},
	}
	if err := client.call(acpMethodInitialize, initialize, nil); err != nil {
		return err
	}
	if err := client.sendMessage(map[string]any{jsonMethodKey: rpcInitializedMethod, jsonParamsKey: struct{}{}}); err != nil {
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
	thread := map[string]any{
		jsonCWDKey: isolatedbridge.WorkspaceDir, "ephemeral": true, "isolatedDynamicTools": true,
		"environments": []string{}, "approvalPolicy": "never", "dynamicTools": dynamicTools,
		"baseInstructions": codexIsolatedBaseInstructions, "developerInstructions": command.Isolated.CodexInstructions,
	}
	if command.Model != "" {
		thread[modelParameter] = command.Model
	}
	if err := client.call("thread/start", thread, &started); err != nil {
		return err
	}
	if !started.IsolatedDynamicTools || !started.Thread.Ephemeral || started.Thread.ID == "" {
		return errors.New("codex app-server did not acknowledge an ephemeral isolatedDynamicTools thread (upgrade Codex CLI to a version supporting isolatedDynamicTools); refusing to send prompt")
	}
	client.threadID = started.Thread.ID
	client.model = cmp.Or(started.Model, client.model)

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
	raw, err := c.awaitResponse("codex app-server", method, c.nextID, acpHandshakeTimeout, c.dispatchFrame)
	if err == nil && result != nil {
		err = json.Unmarshal(raw, result)
	}
	if err != nil {
		return fmt.Errorf("codex app-server %s failed: %w", method, err)
	}
	return nil
}

// Codex omits the JSON-RPC version. After turn/start the terminal frame
// is a notification, so no response ID is pending.
func (c *codexIsolatedClient) dispatchFrame(msg acpJSONRPCMessage, pendingID int64) (bool, json.RawMessage, error) {
	switch {
	case msg.Method != "" && len(msg.ID) != 0 && string(msg.ID) != "null":
		return false, nil, c.handleServerRequest(msg)
	case msg.Method != "":
		err := c.handleNotification(msg)
		return pendingID == 0 && c.turnDone, nil, err
	case pendingID != 0 && matchRPCID(msg.ID, pendingID):
		if msg.Error != nil {
			return true, nil, msg.Error
		}
		return true, msg.Result, nil
	}
	return false, nil, nil
}

// runTurn sends the prompt and serves the turn until Codex completes it.
func (c *codexIsolatedClient) runTurn(command providerCommand, prompt []byte) error {
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	turn := map[string]any{
		jsonThreadIDKey: c.threadID, "environments": []string{},
		"input": []map[string]string{{jsonTypeKey: jsonTextKey, jsonTextKey: string(prompt)}},
	}
	if command.Model != "" {
		turn[modelParameter] = command.Model
	}
	if command.Effort != "" {
		turn["effort"] = command.Effort
	}
	c.turnSent = true
	if err := c.call("turn/start", turn, &started); err != nil {
		return err
	}
	if !c.authorizedTurn(c.threadID, started.Turn.ID) {
		return fmt.Errorf("codex app-server turn/start returned turn id %q, which is empty or not the turn already reported", started.Turn.ID)
	}
	if !c.turnDone {
		if _, err := c.awaitResponse("codex app-server", codexTurnCompleted, 0, 0, c.dispatchFrame); err != nil {
			return err
		}
	}
	if c.finalAnswer == "" {
		return errors.New("codex isolated turn completed without a final answer")
	}
	if err := c.emit(providerEvent{Kind: eventAnswer, Answer: c.finalAnswer}); err != nil {
		return err
	}
	return c.emit(providerEvent{Kind: eventComplete})
}

// authorizedTurn reports whether a frame belongs to the one turn this client
// started. Codex can report that turn before answering turn/start, so the
// first turn ID seen on the thread after the request binds it.
func (c *codexIsolatedClient) authorizedTurn(threadID, turnID string) bool {
	if !c.turnSent || threadID != c.threadID || turnID == "" {
		return false
	}
	c.turnID = cmp.Or(c.turnID, turnID)
	return turnID == c.turnID
}

// callTool runs a host MCP tool while polling for cancellation, which the
// frame loop cannot do while it waits here. It reports false when cancelled.
func (c *codexIsolatedClient) callTool(tool codexHostMCPTool, arguments json.RawMessage) (codexToolResult, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), codexIsolatedMCPCallTimeout)
	defer cancel()
	done := make(chan codexToolResult, 1)
	go func() { done <- tool.call(ctx, arguments) }()
	ticker := time.NewTicker(acpCancelPollInterval)
	defer ticker.Stop()
	for {
		select {
		case result := <-done:
			return result, !c.checkCancelled()
		case <-ticker.C:
			if c.checkCancelled() {
				return codexToolResult{}, false
			}
		}
	}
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
	if !c.authorizedTurn(req.ThreadID, req.TurnID) {
		return fmt.Errorf("codex isolated dispatch received item/tool/call for thread %q turn %q outside the authorized turn", req.ThreadID, req.TurnID)
	}
	if c.checkCancelled() {
		return errors.New("dispatch was cancelled")
	}
	result := codexToolError(fmt.Sprintf("tool %q is not exposed in this isolated session", req.Tool))
	if tool, ok := c.tools[req.Tool]; ok {
		var ok bool
		if result, ok = c.callTool(tool, req.Arguments); !ok {
			return errors.New("dispatch was cancelled")
		}
	}
	if err := c.emit(providerEvent{Kind: eventProgress, Activity: "dynamic_tool_call"}); err != nil {
		return err
	}
	return c.sendMessage(map[string]any{"id": msg.ID, jsonResultKey: result})
}

func (c *codexIsolatedClient) handleNotification(msg acpJSONRPCMessage) error {
	var params struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Item     struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"item"`
		Turn struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  struct {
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
	err := json.Unmarshal(msg.Params, &params)
	if msg.Method == "item/completed" || msg.Method == codexTurnCompleted {
		if err != nil {
			return fmt.Errorf("decode codex %s notification: %w", msg.Method, err)
		}
		id := params.TurnID
		if msg.Method == codexTurnCompleted {
			id = params.Turn.ID
		}
		if !c.authorizedTurn(params.ThreadID, id) {
			return fmt.Errorf("codex received %s for thread %q turn %q outside the authorized turn", msg.Method, params.ThreadID, id)
		}
	} else if c.threadID != "" && params.ThreadID != "" && params.ThreadID != c.threadID {
		return nil
	}
	activity := msg.Method
	switch msg.Method {
	case "turn/started":
		activity = "turn.started"
	case "item/agentMessage/delta":
		activity = textDeltaActivity
	case "item/completed":
		// Codex can follow its answer with a blank message.
		if params.Item.Type == "agentMessage" && strings.TrimSpace(params.Item.Text) != "" {
			c.finalAnswer = params.Item.Text
		}
	case "thread/tokenUsage/updated":
		total, last := (*pricing.CodexTokens)(params.TokenUsage.Total), (*pricing.CodexTokens)(params.TokenUsage.Last)
		if !c.usage.record(c.model, total, last) {
			return nil
		}
		return c.emit(providerEvent{Kind: eventProgress, Activity: jsonUsageKey, Usage: c.usage.usage(*total, c.model)})
	case codexTurnCompleted:
		if params.Turn.Status != dispatchStateCompleted {
			reason := params.Turn.Error.Message
			if strings.TrimSpace(reason) == "" {
				reason = fmt.Sprintf("Codex isolated turn ended with status %q", params.Turn.Status)
			}
			if codexErrorInfoIsUnauthorized(params.Turn.Error.CodexErrorInfo) {
				return withFailureKind(errors.New(reason), FailureKindAuthRequired)
			}
			return errors.New(reason)
		}
		c.turnDone = true
		return nil
	}
	return c.emit(providerEvent{Kind: eventProgress, Activity: activity, Reason: params.Error.Message})
}

func codexErrorInfoIsUnauthorized(info any) bool {
	if s, ok := info.(string); ok {
		return s == "unauthorized"
	}
	m, ok := info.(map[string]any)
	if !ok {
		return false
	}
	if status, ok := m["httpStatusCode"].(float64); ok && status == 401 {
		return true
	}
	for _, value := range m {
		if codexErrorInfoIsUnauthorized(value) {
			return true
		}
	}
	return false
}

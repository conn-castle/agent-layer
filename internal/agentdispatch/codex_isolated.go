package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

const (
	codexAppServerInitTimeout   = 30 * time.Second
	codexAppServerThreadTimeout = 30 * time.Second
	codexAppServerTurnTimeout   = 24 * time.Hour
	codexAppServerPollInterval  = 200 * time.Millisecond
)

type codexIsolatedConfig struct {
	Model                 string
	Effort                string
	BaseInstructions      string
	DeveloperInstructions string
	DynamicTools          []codexDynamicToolSpec
	MCPPool               *codexIsolatedMCPPool
}

type codexAppServerClient struct {
	stdin      io.WriteCloser
	writeMu    sync.Mutex
	frames     <-chan acpIncomingFrame
	nextID     int64
	root       string
	runID      string
	consume    func(providerEvent) error
	cfg        codexIsolatedConfig
	answer     strings.Builder
	truncated  bool
	turnDone   bool
	turnErr    error
	cancelled  bool
	threadID   string
	usageModel string
}

// runCodexIsolatedDispatch drives `codex app-server --stdio` with
// `thread/start` `isolatedDynamicTools: true`, `ephemeral: true`, and
// `environments: []`. It verifies that Codex explicitly acknowledges
// `isolatedDynamicTools: true` before sending any untrusted prompt via
// `turn/start`, and routes `item/tool/call` requests to the trusted host MCP
// pool while failing closed on any unexpected server request.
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
		return &acpConfigError{exitError(ExitConfig, "isolated Codex command missing app-server configuration")}
	}
	frames := make(chan acpIncomingFrame, 64)
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	go readACPFrames(stdout, rawWriter, frames, stopReader, readerDone)

	client := &codexAppServerClient{
		stdin:      stdin,
		frames:     frames,
		root:       root,
		runID:      run.Record.ID,
		consume:    consume,
		cfg:        *command.CodexIsolated,
		usageModel: command.Model,
	}
	defer func() {
		_ = stdin.Close()
		close(stopReader)
	}()

	// Step 1: initialize handshake with experimentalApi opted in.
	if _, err := client.call("initialize", map[string]any{
		jsonClientInfoKey: map[string]any{
			jsonNameKey:       acpClientName,
			museRPCVersionKey: acpClientVersion,
		},
		jsonCapabilitiesKey: map[string]any{
			"experimentalApi": true,
		},
	}, codexAppServerInitTimeout); err != nil {
		return fmt.Errorf("codex app-server initialize failed: %w", err)
	}
	if err := client.sendNotification("initialized", nil); err != nil {
		return fmt.Errorf("codex app-server initialized notification failed: %w", err)
	}

	// Step 2: start an isolated ephemeral thread with dynamic tools ONLY.
	dynamicTools := client.cfg.DynamicTools
	if dynamicTools == nil {
		dynamicTools = []codexDynamicToolSpec{}
	}
	threadParams := map[string]any{
		"ephemeral":            true,
		"isolatedDynamicTools": true,
		"environments":         []any{},
		jsonCWDKey:             sandboxWorkDir,
		"sandbox":              "read-only",
		"approvalPolicy":       "never",
		"baseInstructions":     client.cfg.BaseInstructions,
		"dynamicTools":         dynamicTools,
	}
	if client.cfg.Model != "" {
		threadParams["model"] = client.cfg.Model
	}
	if client.cfg.DeveloperInstructions != "" {
		threadParams["developerInstructions"] = client.cfg.DeveloperInstructions
	}
	threadRaw, err := client.call("thread/start", threadParams, codexAppServerThreadTimeout)
	if err != nil {
		return fmt.Errorf("codex app-server thread/start failed: %w", err)
	}
	var threadResp struct {
		IsolatedDynamicTools bool   `json:"isolatedDynamicTools"`
		Model                string `json:"model"`
		Thread               struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(threadRaw, &threadResp); err != nil {
		return fmt.Errorf("codex app-server thread/start response malformed: %w", err)
	}
	// Fail closed BEFORE exposing any untrusted prompt if Codex did not
	// explicitly confirm isolatedDynamicTools=true.
	if !threadResp.IsolatedDynamicTools {
		return exitError(ExitTargetFailure, "codex app-server did not acknowledge isolatedDynamicTools=true; refusing to send prompt")
	}
	if strings.TrimSpace(threadResp.Thread.ID) == "" {
		return exitError(ExitTargetFailure, "codex app-server thread/start returned empty thread ID")
	}
	client.threadID = threadResp.Thread.ID
	if threadResp.Model != "" {
		client.usageModel = threadResp.Model
	}

	// Step 3: fence prompt delivery (transitions PromptDelivery to unknown on
	// disk before any untrusted prompt bytes leave the process), then start turn.
	if client.checkCancelled() {
		return errors.New("dispatch was cancelled")
	}
	if err := client.emit(providerEvent{Kind: eventProgress, Activity: "turn.starting"}); err != nil {
		return err
	}
	turnParams := map[string]any{
		"threadId": client.threadID,
		"input": []map[string]any{
			{
				jsonTypeKey: jsonTextKey,
				jsonTextKey: string(prompt),
			},
		},
	}
	if client.cfg.Effort != "" {
		turnParams["effort"] = client.cfg.Effort
	}
	if _, err := client.call("turn/start", turnParams, codexAppServerThreadTimeout); err != nil {
		if !client.cancelled && !isForcedPipeClose(err, pipesForceClosed) {
			_ = client.emit(providerEvent{Kind: eventFailure, Reason: err.Error()})
		}
		return err
	}
	if err := client.emit(providerEvent{Kind: eventProgress, Activity: "turn.started"}); err != nil {
		return err
	}

	// Step 4: pump tool calls, streaming deltas, usage, and turn/completed.
	if err := client.waitTurnComplete(codexAppServerTurnTimeout); err != nil {
		if !client.cancelled && !isForcedPipeClose(err, pipesForceClosed) {
			_ = client.emit(providerEvent{Kind: eventFailure, Reason: err.Error()})
		}
		return err
	}

	answer := client.answer.String()
	if client.truncated {
		answer += truncatedAnswerNotice
	}
	if err := client.emit(providerEvent{Kind: eventAnswer, Answer: answer}); err != nil {
		return err
	}
	if err := client.emit(providerEvent{Kind: eventComplete}); err != nil {
		return err
	}
	return nil
}

func (c *codexAppServerClient) emit(event providerEvent) error {
	if event.ReceivedAt.IsZero() {
		event.ReceivedAt = time.Now().UTC()
	}
	return c.consume(event)
}

func (c *codexAppServerClient) sendMessage(payload any) error {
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

func (c *codexAppServerClient) sendRequest(method string, params any) (int64, error) {
	c.nextID++
	id := c.nextID
	err := c.sendMessage(map[string]any{
		jsonRPCKey:    jsonRPCVersion,
		"id":          id,
		jsonMethodKey: method,
		jsonParamsKey: params,
	})
	return id, err
}

func (c *codexAppServerClient) sendNotification(method string, params any) error {
	msg := map[string]any{
		jsonRPCKey:    jsonRPCVersion,
		jsonMethodKey: method,
	}
	if params != nil {
		msg[jsonParamsKey] = params
	}
	return c.sendMessage(msg)
}

func (c *codexAppServerClient) sendResponse(id json.RawMessage, result any) error {
	return c.sendMessage(map[string]any{
		jsonRPCKey: jsonRPCVersion,
		"id":       id,
		"result":   result,
	})
}

func (c *codexAppServerClient) sendError(id json.RawMessage, code int, message string) error {
	return c.sendMessage(map[string]any{
		jsonRPCKey: jsonRPCVersion,
		"id":       id,
		jsonErrorKey: map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func (c *codexAppServerClient) checkCancelled() bool {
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

func (c *codexAppServerClient) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	id, err := c.sendRequest(method, params)
	if err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(codexAppServerPollInterval)
	defer ticker.Stop()

	for {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return nil, fmt.Errorf("codex app-server closed stdout while awaiting %s", method)
			}
			if frame.err != nil {
				return nil, frame.err
			}
			matched, res, handleErr := c.handleFrame(frame.msg, id)
			if handleErr != nil {
				return nil, handleErr
			}
			if matched {
				return res, nil
			}
		case <-ticker.C:
			if c.checkCancelled() {
				return nil, errors.New("dispatch was cancelled")
			}
		case <-timer.C:
			return nil, fmt.Errorf("timed out waiting for codex app-server %s response", method)
		}
	}
}

func (c *codexAppServerClient) waitTurnComplete(timeout time.Duration) error {
	if c.turnDone {
		return c.turnErr
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(codexAppServerPollInterval)
	defer ticker.Stop()

	for !c.turnDone {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return errors.New("codex app-server closed stdout before turn/completed")
			}
			if frame.err != nil {
				return frame.err
			}
			if _, _, err := c.handleFrame(frame.msg, 0); err != nil {
				return err
			}
		case <-ticker.C:
			if c.checkCancelled() {
				return errors.New("dispatch was cancelled")
			}
		case <-timer.C:
			return errors.New("timed out waiting for isolated Codex turn completion")
		}
	}
	return c.turnErr
}

func (c *codexAppServerClient) handleFrame(msg acpJSONRPCMessage, waitID int64) (bool, json.RawMessage, error) {
	// Response to one of our outgoing client requests.
	if msg.Method == "" && len(msg.ID) > 0 {
		var respID int64
		if err := json.Unmarshal(msg.ID, &respID); err == nil && waitID > 0 && respID == waitID {
			if msg.Error != nil {
				return true, nil, msg.Error
			}
			return true, msg.Result, nil
		}
		return false, nil, nil
	}
	// Server-initiated request (has both method and id).
	if msg.Method != "" && len(msg.ID) > 0 {
		return false, nil, c.handleServerRequest(msg)
	}
	// Server notification.
	if msg.Method != "" {
		return false, nil, c.handleNotification(msg)
	}
	return false, nil, nil
}

func (c *codexAppServerClient) handleServerRequest(msg acpJSONRPCMessage) error {
	if msg.Method != "item/tool/call" {
		// Fail closed on any non-dynamic-tool request (approvals, shell, file, etc.).
		return c.sendError(msg.ID, acpRPCMethodNotFound, fmt.Sprintf("server request %q is disallowed in isolated mode", msg.Method))
	}
	var params struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
		CallID    string          `json:"callId"`
		ThreadID  string          `json:"threadId"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return c.sendResponse(msg.ID, codexDynamicToolResult{
			Success:      false,
			ContentItems: []codexDynamicToolContentItem{{Type: jsonInputTextType, Text: fmt.Sprintf("invalid tool call payload: %v", err)}},
		})
	}
	if params.ThreadID != "" && c.threadID != "" && params.ThreadID != c.threadID {
		return c.sendResponse(msg.ID, codexDynamicToolResult{
			Success:      false,
			ContentItems: []codexDynamicToolContentItem{{Type: jsonInputTextType, Text: "mismatched thread ID on tool call"}},
		})
	}
	_ = c.emit(providerEvent{Kind: eventProgress, Activity: "tool_call:" + params.Tool})
	result := c.cfg.MCPPool.CallTool(context.Background(), params.Tool, params.Arguments)
	return c.sendResponse(msg.ID, result)
}

func (c *codexAppServerClient) handleNotification(msg acpJSONRPCMessage) error {
	switch msg.Method {
	case "item/agentMessage/delta":
		var params struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(msg.Params, &params) == nil && params.Delta != "" {
			c.appendAnswer(params.Delta)
			return c.emit(providerEvent{Kind: eventProgress, Activity: textDeltaActivity})
		}
	case "item/completed":
		var params struct {
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(msg.Params, &params) == nil && params.Item.Type == "agentMessage" && params.Item.Text != "" && c.answer.Len() == 0 {
			c.appendAnswer(params.Item.Text)
		}
	case "thread/tokenUsage/updated":
		var params struct {
			TokenUsage struct {
				Total struct {
					InputTokens           int `json:"inputTokens"`
					CachedInputTokens     int `json:"cachedInputTokens"`
					CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
					OutputTokens          int `json:"outputTokens"`
					ReasoningOutputTokens int `json:"reasoningOutputTokens"`
				} `json:"total"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(msg.Params, &params) == nil {
			t := params.TokenUsage.Total
			if t.InputTokens > 0 || t.OutputTokens > 0 || t.CachedInputTokens > 0 {
				raw := pricing.CodexTokens{
					InputTokens:           &t.InputTokens,
					CachedInputTokens:     &t.CachedInputTokens,
					CacheWriteInputTokens: &t.CacheWriteInputTokens,
					OutputTokens:          &t.OutputTokens,
					ReasoningOutputTokens: &t.ReasoningOutputTokens,
				}
				u := &Usage{Tokens: raw.Tokens(), Model: c.usageModel}
				if table, err := pricing.Load(); err == nil {
					if cost, _, err := table.PriceCodexRequest("dispatch", c.usageModel, raw); err == nil {
						u.EstimatedCostUSD = new(cost.Midpoint())
					}
				}
				return c.emit(providerEvent{Kind: eventProgress, Activity: "token_usage", Usage: u})
			}
		}
	case "turn/completed":
		var params struct {
			Turn struct {
				Status string `json:"status"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"turn"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			c.turnDone = true
			c.turnErr = fmt.Errorf("malformed turn/completed notification: %w", err)
			return nil
		}
		c.turnDone = true
		switch params.Turn.Status {
		case dispatchStateCompleted:
			return nil
		default:
			reason := "isolated Codex turn ended with status " + params.Turn.Status
			if params.Turn.Error != nil && strings.TrimSpace(params.Turn.Error.Message) != "" {
				reason = strings.TrimSpace(params.Turn.Error.Message)
			}
			c.turnErr = errors.New(reason)
			return nil
		}
	}
	return nil
}

func (c *codexAppServerClient) appendAnswer(text string) {
	if c.truncated || text == "" {
		return
	}
	remaining := maxRetainedAnswerBytes - c.answer.Len()
	if remaining <= 0 {
		c.truncated = true
		return
	}
	if len(text) > remaining {
		c.answer.WriteString(text[:remaining])
		c.truncated = true
		return
	}
	c.answer.WriteString(text)
}

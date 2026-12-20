package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

type codexIsolatedConfig struct {
	Model                 string
	Effort                string
	BaseInstructions      string
	DeveloperInstructions string
	DynamicTools          []codexDynamicToolSpec
	MCPPool               *codexIsolatedMCPPool
}

// codexAppServerClient reuses acpClient's JSON-RPC stdio plumbing (framing,
// cancellation polling, retained answer) but handles Codex app-server frames.
type codexAppServerClient struct {
	*acpClient
	cfg        codexIsolatedConfig
	turnDone   bool
	turnErr    error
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
		acpClient:  &acpClient{stdin: stdin, frames: frames, root: root, runID: run.Record.ID, consume: consume},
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
	}, acpHandshakeTimeout); err != nil {
		return fmt.Errorf("codex app-server initialize failed: %w", err)
	}
	if err := client.sendMessage(map[string]any{jsonRPCKey: jsonRPCVersion, jsonMethodKey: "initialized"}); err != nil {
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
	threadRaw, err := client.call("thread/start", threadParams, acpHandshakeTimeout)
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
	_, err = client.call("turn/start", turnParams, acpHandshakeTimeout)
	if err == nil {
		err = client.emit(providerEvent{Kind: eventProgress, Activity: "turn.started"})
	}
	// Step 4: pump tool calls, streaming deltas, usage, and turn/completed.
	if err == nil {
		_, err = client.await("turn/completed", 0, acpPromptTimeout)
	}
	if err != nil {
		if !client.cancelled && !isForcedPipeClose(err, pipesForceClosed) {
			_ = client.emit(providerEvent{Kind: eventFailure, Reason: err.Error()})
		}
		return err
	}

	answer := client.answer.String()
	if client.answerTruncated {
		answer += truncatedAnswerNotice
	}
	if err := client.emit(providerEvent{Kind: eventAnswer, Answer: answer}); err != nil {
		return err
	}
	return client.emit(providerEvent{Kind: eventComplete})
}

func (c *codexAppServerClient) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	id, err := c.sendRequest(method, params)
	if err != nil {
		return nil, err
	}
	return c.await(method+" response", id, timeout)
}

// await handles incoming frames until the response to waitID arrives or, when
// waitID is zero, until the turn completes.
func (c *codexAppServerClient) await(what string, waitID int64, timeout time.Duration) (json.RawMessage, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(acpCancelPollInterval)
	defer ticker.Stop()

	for waitID != 0 || !c.turnDone {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return nil, fmt.Errorf("codex app-server closed stdout while awaiting %s", what)
			}
			if frame.err != nil {
				return nil, frame.err
			}
			msg := frame.msg
			switch {
			case msg.Method == "":
				if waitID != 0 && matchRPCID(msg.ID, waitID) {
					if msg.Error != nil {
						return nil, msg.Error
					}
					return msg.Result, nil
				}
			case len(msg.ID) > 0:
				if err := c.handleServerRequest(msg); err != nil {
					return nil, err
				}
			default:
				if err := c.handleNotification(msg); err != nil {
					return nil, err
				}
			}
		case <-ticker.C:
			if c.checkCancelled() {
				return nil, errors.New("dispatch was cancelled")
			}
		case <-timer.C:
			return nil, fmt.Errorf("timed out waiting for codex app-server %s", what)
		}
	}
	return nil, c.turnErr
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
		return c.sendResponse(msg.ID, codexToolFailure(fmt.Sprintf("invalid tool call payload: %v", err)))
	}
	if params.ThreadID != "" && c.threadID != "" && params.ThreadID != c.threadID {
		return c.sendResponse(msg.ID, codexToolFailure("mismatched thread ID on tool call"))
	}
	_ = c.emit(providerEvent{Kind: eventProgress, Activity: "tool_call:" + params.Tool})
	return c.sendResponse(msg.ID, c.cfg.MCPPool.CallTool(context.Background(), params.Tool, params.Arguments))
}

func (c *codexAppServerClient) handleNotification(msg acpJSONRPCMessage) error {
	switch msg.Method {
	case "item/agentMessage/delta":
		var params struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(msg.Params, &params) == nil && params.Delta != "" {
			if !c.answerTruncated {
				c.answerTruncated = appendRetainedText(&c.answer, params.Delta)
			}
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
			c.answerTruncated = appendRetainedText(&c.answer, params.Item.Text)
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
		c.turnDone = true
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			c.turnErr = fmt.Errorf("malformed turn/completed notification: %w", err)
		} else if params.Turn.Status != dispatchStateCompleted {
			reason := "isolated Codex turn ended with status " + params.Turn.Status
			if params.Turn.Error != nil && strings.TrimSpace(params.Turn.Error.Message) != "" {
				reason = strings.TrimSpace(params.Turn.Error.Message)
			}
			c.turnErr = errors.New(reason)
		}
	}
	return nil
}

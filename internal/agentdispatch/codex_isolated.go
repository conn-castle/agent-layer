package agentdispatch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/codextools"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

const (
	codexIsolatedBaseInstructions = "You are running in an isolated sandbox without built-in tools or filesystem access. Use only the tools explicitly provided in this session."
	codexIsolatedConfigTOML       = "[analytics]\nenabled = false\n"
	codexIsolatedMCPCallTimeout   = 5 * time.Minute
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

// codexAppServerTokens matches pricing.CodexTokens field for field so the
// app-server's camelCase counters convert directly. Cache writes are not read.
type codexAppServerTokens struct {
	InputTokens           *int `json:"inputTokens"`
	CachedInputTokens     *int `json:"cachedInputTokens"`
	CacheWriteInputTokens *int `json:"-"`
	OutputTokens          *int `json:"outputTokens"`
	ReasoningOutputTokens *int `json:"reasoningOutputTokens"`
}

type codexAppServerUsage struct {
	Total *codexAppServerTokens `json:"total"`
	Last  *codexAppServerTokens `json:"last"`
}

// openIsolatedThread starts the ephemeral thread whose only tools are the
// session MCP tools that Agent Layer serves from the host.
func (c *codexClient) openIsolatedThread(command providerCommand) error {
	// The app-server is already running. A setup failure closes its stdin
	// when the dispatch returns and records why.
	dynamicTools, err := c.tools.Connect(command.Isolated.mcpCommand, command.SessionMCPServers)
	if err != nil {
		_ = c.emit(providerEvent{Kind: eventFailure, Reason: err.Error()})
		return err
	}
	if err := c.initialize(); err != nil {
		return err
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
		"environments": []string{}, codexApprovalPolicyParameter: codexApprovalNever, "dynamicTools": dynamicTools,
		"baseInstructions": codexIsolatedBaseInstructions, "developerInstructions": command.Isolated.CodexInstructions,
	}
	if command.Model != "" {
		thread[modelParameter] = command.Model
	}
	if err := c.call(codexThreadStart, thread, acpHandshakeTimeout, &started); err != nil {
		return err
	}
	if !started.IsolatedDynamicTools || !started.Thread.Ephemeral || started.Thread.ID == "" {
		return errors.New("codex app-server did not acknowledge an ephemeral isolatedDynamicTools thread (upgrade Codex CLI to a version supporting isolatedDynamicTools); refusing to send prompt")
	}
	c.threadID = started.Thread.ID
	c.model = cmp.Or(started.Model, c.model)
	return nil
}

func (c *codexClient) recordUsage(reported codexAppServerUsage) error {
	total, last := (*pricing.CodexTokens)(reported.Total), (*pricing.CodexTokens)(reported.Last)
	if !c.usage.record(c.model, total, last) {
		return nil
	}
	return c.emit(providerEvent{Kind: eventProgress, Activity: jsonUsageKey, Usage: c.usage.usage(*total, c.model)})
}

// callTool runs a host MCP tool while polling for cancellation, which the
// frame loop cannot do while it waits here. It reports false when cancelled.
func (c *codexClient) callTool(name string, arguments json.RawMessage) (codextools.Result, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), codexIsolatedMCPCallTimeout)
	defer cancel()
	done := make(chan codextools.Result, 1)
	go func() { done <- c.tools.Call(ctx, name, arguments) }()
	ticker := time.NewTicker(acpCancelPollInterval)
	defer ticker.Stop()
	for {
		select {
		case result := <-done:
			return result, !c.checkCancelled()
		case <-ticker.C:
			if c.checkCancelled() {
				return codextools.Result{}, false
			}
		}
	}
}

// handleToolCall serves a dynamic tool call for the authorized turn and
// fails closed on every other server request.
func (c *codexClient) handleToolCall(msg acpJSONRPCMessage) error {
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
	result, ok := c.callTool(req.Tool, req.Arguments)
	if !ok {
		return errors.New("dispatch was cancelled")
	}
	if err := c.emit(providerEvent{Kind: eventProgress, Activity: "dynamic_tool_call"}); err != nil {
		return err
	}
	return c.sendResponse(msg.ID, result)
}

package agentdispatch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/codextools"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

const (
	codexAppServerSubcommand     = "app-server"
	codexProtocol                = "codex app-server"
	codexLogin                   = "account/login/start"
	codexApprovalPolicyParameter = "approvalPolicy"
	codexApprovalNever           = "never"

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

// codexClient drives one turn of a Codex app-server.
type codexClient struct {
	turnClient
	isolated bool
	tools    codextools.Set        // serves isolated dynamic tools
	usage    codexUsageAccumulator // isolated threads keep no rollout to read
	threadID string
	turnID   string
	turnSent bool
	neverAsk bool // no one can answer this turn's approval requests
}

func runCodexDispatch(
	stdin io.WriteCloser, stdout io.Reader, rawWriter io.Writer, command providerCommand,
	prompt []byte, root string, run *dispatchRun, consume func(providerEvent) error, pipesForceClosed *atomic.Bool,
) error {
	client := &codexClient{
		turnClient: newTurnClient(codexProtocol, stdin, command, root, run, consume),
		isolated:   command.Isolated != nil,
		usage:      newCodexUsageAccumulator(nil),
	}
	client.handler = client
	defer client.tools.Close()
	return client.dispatch(stdout, rawWriter, command, prompt, pipesForceClosed)
}

// openSession applies host settings on the RPC because resume otherwise
// restores the saved settings. Isolated threads must have no built-in tools.
func (c *codexClient) openSession(command providerCommand) (string, error) {
	method, thread := "thread/start", command.CodexThread
	// Host MCP servers have their own startup timeouts.
	var timeout time.Duration
	if c.isolated {
		dynamicTools, err := c.tools.Connect(command.Isolated.mcpCommand, command.SessionMCPServers)
		if err != nil {
			_ = c.emit(providerEvent{Kind: eventFailure, Reason: err.Error()})
			return "", err
		}
		timeout = acpHandshakeTimeout
		thread = map[string]any{
			jsonCWDKey: isolatedbridge.WorkspaceDir, "ephemeral": true, "isolatedDynamicTools": true,
			"environments": []string{}, codexApprovalPolicyParameter: codexApprovalNever, "dynamicTools": dynamicTools,
			"baseInstructions": codexIsolatedBaseInstructions, "developerInstructions": command.Isolated.CodexInstructions,
		}
		if command.Model != "" {
			thread[modelParameter] = command.Model
		}
	} else if command.RunMode == dispatchModeResume {
		method = "thread/resume"
		thread[jsonThreadIDKey], thread["excludeTurns"] = command.SessionID, true
		// A resumed thread otherwise keeps its saved directory. A new one uses
		// the process directory; naming it would mark the project as trusted.
		thread[jsonCWDKey] = command.WorkDir
	}

	initialize := map[string]any{
		jsonClientInfoKey: map[string]string{jsonNameKey: acpClientName, jsonVersionKey: acpClientVersion},
		// Skip duplicate output and diffs already captured in completed items.
		"capabilities": map[string]any{
			"experimentalApi":           true,
			"optOutNotificationMethods": []string{"item/commandExecution/outputDelta", "turn/diff/updated"},
		},
	}
	if err := c.call(acpMethodInitialize, initialize, acpHandshakeTimeout, nil); err != nil {
		return "", err
	}
	if err := c.sendNotification(rpcInitializedMethod, struct{}{}); err != nil {
		return "", fmt.Errorf("%s initialized notification failed: %w", codexProtocol, err)
	}
	if command.CodexAPIKey != "" {
		if err := c.call(codexLogin, codexAPIKeyLogin(command.CodexAPIKey), acpHandshakeTimeout, nil); err != nil {
			return "", err
		}
	}
	var started struct {
		IsolatedDynamicTools bool   `json:"isolatedDynamicTools"`
		Model                string `json:"model"`
		ApprovalsReviewer    string `json:"approvalsReviewer"`
		Thread               struct {
			ID        string `json:"id"`
			Ephemeral bool   `json:"ephemeral"`
		} `json:"thread"`
	}
	if err := c.call(method, thread, timeout, &started); err != nil {
		return "", err
	}
	if c.isolated && (!started.IsolatedDynamicTools || !started.Thread.Ephemeral || started.Thread.ID == "") {
		return "", errors.New("codex app-server did not acknowledge an ephemeral isolatedDynamicTools thread (upgrade Codex CLI to a version supporting isolatedDynamicTools); refusing to send prompt")
	}
	c.threadID = started.Thread.ID
	c.model = cmp.Or(started.Model, c.model)
	// Codex's own reviewer can answer approval requests without a human.
	c.neverAsk = command.CodexNeverAsk && started.ApprovalsReviewer != "auto_review"
	return c.threadID, nil
}

// codexAPIKeyLogin signs in for the life of the app-server process.
func codexAPIKeyLogin(apiKey string) map[string]string {
	return map[string]string{jsonTypeKey: "apiKey", "apiKey": apiKey}
}

func (c *codexClient) turnParams(prompt string) map[string]any {
	return map[string]any{
		jsonThreadIDKey: c.threadID,
		rpcInputKey:     []map[string]string{{jsonTypeKey: jsonTextKey, jsonTextKey: prompt}},
	}
}

// runTurn sends the prompt and serves the turn until Codex completes it.
func (c *codexClient) runTurn(command providerCommand, prompt []byte) error {
	turn := c.turnParams(string(prompt))
	if c.isolated {
		turn["environments"] = []string{}
		if command.Model != "" {
			turn[modelParameter] = command.Model
		}
		if command.Effort != "" {
			turn["effort"] = command.Effort
		}
	}
	if c.neverAsk {
		turn[codexApprovalPolicyParameter] = codexApprovalNever
	}
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	defer c.endSteering()
	c.turnSent = true
	if err := c.call(rpcTurnStart, turn, acpHandshakeTimeout, &started); err != nil {
		return err
	}
	if !c.authorizedTurn(c.threadID, started.Turn.ID) {
		return fmt.Errorf("%s %s returned turn id %q, which is empty or not the turn already reported", codexProtocol, rpcTurnStart, started.Turn.ID)
	}
	if err := c.awaitTurn(); err != nil {
		return err
	}
	readErr := c.settleSteers()
	if err := cmp.Or(c.turnErr, readErr); err != nil {
		return err
	}
	return c.emit(providerEvent{Kind: eventComplete})
}

// authorizedTurn reports whether a frame belongs to the one turn this client
// started. Codex can report that turn before answering turn/start, so the
// first turn ID seen on the thread after the request binds it.
func (c *codexClient) authorizedTurn(threadID, turnID string) bool {
	if !c.turnSent || threadID != c.threadID || turnID == "" {
		return false
	}
	if c.turnID == "" {
		c.turnID = turnID // Steering reads this once the turn starts.
	}
	return turnID == c.turnID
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

// Host dispatch has no human to approve requests. Isolated dispatch
// authorizes only dynamic tool calls for its own turn.
func (c *codexClient) handleServerRequest(msg acpJSONRPCMessage) error {
	if !c.isolated {
		if msg.Method == "mcpServer/elicitation/request" {
			return c.sendResponse(msg.ID, map[string]string{"action": "cancel"})
		}
		return c.sendError(msg.ID, -32000, msg.Method+" is not supported in a dispatch")
	}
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

func (c *codexClient) handleNotification(msg acpJSONRPCMessage) error {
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
	foreign := params.ThreadID != "" && params.ThreadID != c.threadID
	switch msg.Method {
	case rpcTurnStarted, rpcItemCompleted, rpcTurnCompleted:
		if err != nil {
			return fmt.Errorf("decode codex %s notification: %w", msg.Method, err)
		}
		if foreign && !c.isolated { // A host subagent reports on its own thread.
			return nil
		}
		id := params.TurnID
		if msg.Method != rpcItemCompleted {
			id = params.Turn.ID
		}
		if !c.authorizedTurn(params.ThreadID, id) {
			return fmt.Errorf("codex received %s for thread %q turn %q outside the authorized turn", msg.Method, params.ThreadID, id)
		}
	default:
		if foreign {
			return nil
		}
	}
	activity := msg.Method
	switch msg.Method {
	case rpcTurnStarted:
		// Older versions reject steering until now, even after answering
		// turn/start. An isolated tool call would hold up the answer.
		if !c.isolated {
			c.steering.open(c.sendSteer)
		}
	case "item/agentMessage/delta":
		activity = textDeltaActivity
	case rpcItemCompleted:
		// Codex can follow its answer with a blank message.
		if params.Item.Type == "agentMessage" && strings.TrimSpace(params.Item.Text) != "" {
			return c.emit(providerEvent{Kind: eventAnswer, Answer: params.Item.Text})
		}
	case "thread/tokenUsage/updated":
		if !c.isolated {
			break // Host usage comes from the rollout.
		}
		total, last := (*pricing.CodexTokens)(params.TokenUsage.Total), (*pricing.CodexTokens)(params.TokenUsage.Last)
		if !c.usage.record(c.model, total, last) {
			return nil
		}
		return c.emit(providerEvent{Kind: eventProgress, Activity: jsonUsageKey, Usage: c.usage.usage(*total, c.model)})
	case rpcTurnCompleted:
		c.turnDone = true
		c.steering.close(true)
		if params.Turn.Status != dispatchStateCompleted {
			reason := params.Turn.Error.Message
			if strings.TrimSpace(reason) == "" {
				reason = fmt.Sprintf("Codex turn ended with status %q", params.Turn.Status)
			}
			c.turnErr = errors.New(reason)
			if codexErrorInfoIsUnauthorized(params.Turn.Error.CodexErrorInfo) {
				c.turnErr = withFailureKind(c.turnErr, FailureKindAuthRequired)
			}
		}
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

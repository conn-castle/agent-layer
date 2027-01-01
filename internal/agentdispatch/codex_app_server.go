package agentdispatch

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/codextools"
)

const (
	codexAppServerSubcommand = "app-server"
	codexProtocol            = "codex app-server"
	codexLogin               = "account/login/start"
	codexThreadStart         = "thread/start"
	codexTurnStarted         = "turn/started"
	codexTurnCompleted       = "turn/completed"
	codexRPCRejected         = -32000
	codexItemKey             = "item"

	codexApprovalPolicyParameter = "approvalPolicy"
	codexApprovalNever           = "never"
)

// codexUnusedNotifications repeat large command output and diffs that Agent
// Layer does not read but would capture.
var codexUnusedNotifications = []string{"item/commandExecution/outputDelta", "turn/diff/updated"}

// codexClient drives one turn of a Codex app-server over acpClient's framing,
// event emission, and cancellation polling.
type codexClient struct {
	acpClient
	isolated bool
	tools    codextools.Set        // serves isolated dynamic tools
	usage    codexUsageAccumulator // isolated threads keep no rollout to read
	threadID string
	turnID   string
	turnSent bool
	turnDone bool
	turnErr  error
	steers   map[int64]chan<- steerReply // unanswered; guarded by steering
}

func runCodexDispatch(
	stdin io.WriteCloser, stdout io.Reader, rawWriter io.Writer, command providerCommand,
	prompt []byte, root string, run *dispatchRun, consume func(providerEvent) error, pipesForceClosed *atomic.Bool,
) error {
	frames := make(chan acpIncomingFrame, 64)
	client := &codexClient{
		acpClient: acpClient{
			stdin: stdin, frames: frames, root: root, runID: run.Record.ID, runDir: run.Dir,
			consume: consume, model: command.Model, steering: &run.steering,
		},
		isolated: command.Isolated != nil,
		usage:    newCodexUsageAccumulator(nil),
		steers:   make(map[int64]chan<- steerReply),
	}
	defer client.tools.Close()
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	go readACPFrames(stdout, rawWriter, reduceOversizedCodexItem, frames, stopReader, readerDone)
	defer func() {
		_ = stdin.Close()
		close(stopReader)
	}()
	if err := client.serve(command, prompt, pipesForceClosed); err != nil {
		if errors.Is(err, errRPCStdoutClosed) {
			return nil // The exit status and last diagnostic explain it better.
		}
		return err
	}
	if err := drainACPFrames(stdin, frames, readerDone, codexProtocol); err != nil {
		return err
	}
	return client.readErr // settleSteers may have received it before the drain.
}

// reduceOversizedCodexItem streams an item notification that is too long to
// buffer, such as one with a large tool result, and keeps only the fields that
// handleNotification reads. Other messages have no part that is safe to drop.
func reduceOversizedCodexItem(line io.Reader) (acpJSONRPCMessage, error) {
	parser := newSelectiveJSONReader()
	parser.reset(line)
	record, err := parser.next()
	if err == nil {
		if _, err = parser.next(); err == nil {
			err = errors.New("line contains multiple values")
		} else if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	if err != nil {
		return acpJSONRPCMessage{}, fmt.Errorf("decode oversized %s message: %w", codexProtocol, err)
	}
	method, _ := record.Fields[jsonMethodKey].(string)
	params, _ := mapValue(record.Fields, jsonParamsKey)
	if _, item := mapValue(params, codexItemKey); !item || method == "" || record.Fields["id"] != nil {
		return acpJSONRPCMessage{}, fmt.Errorf("%s message %q exceeded %d byte limit", codexProtocol, method, acpMaxFrameBytes)
	}
	raw, err := json.Marshal(params)
	return acpJSONRPCMessage{Method: method, Params: raw}, err
}

func (c *codexClient) serve(command providerCommand, prompt []byte, pipesForceClosed *atomic.Bool) error {
	openThread := c.openHostThread
	if c.isolated {
		openThread = c.openIsolatedThread
	}
	if err := openThread(command); err != nil {
		return err
	}
	if c.checkCancelled() {
		return errors.New("dispatch was cancelled")
	}
	// As with ACP, the session event fences prompt delivery before turn/start.
	if err := c.emit(providerEvent{Kind: eventSession, SessionID: c.threadID}); err != nil {
		return err
	}
	err := c.runTurn(command, prompt)
	if err != nil && !c.cancelled && !errors.Is(err, errRPCStdoutClosed) && !isForcedPipeClose(err, pipesForceClosed) {
		_ = c.emit(providerEvent{Kind: eventFailure, Reason: err.Error(), failureKind: failureKindFromError(err)})
	}
	return err
}

func (c *codexClient) initialize() error {
	if err := c.call(acpMethodInitialize, map[string]any{
		jsonClientInfoKey: map[string]string{jsonNameKey: acpClientName, jsonVersionKey: acpClientVersion},
		"capabilities":    map[string]any{"experimentalApi": true, "optOutNotificationMethods": codexUnusedNotifications},
	}, acpHandshakeTimeout, nil); err != nil {
		return err
	}
	if err := c.sendNotification(rpcInitializedMethod, struct{}{}); err != nil {
		return fmt.Errorf("%s initialized notification failed: %w", codexProtocol, err)
	}
	return nil
}

// openHostThread starts or resumes a persistent thread. Resuming keeps the
// saved settings unless they are request parameters, so command.CodexThread
// cannot be process flags.
func (c *codexClient) openHostThread(command providerCommand) error {
	if err := c.initialize(); err != nil {
		return err
	}
	if command.CodexAPIKey != "" {
		if err := c.call(codexLogin, codexAPIKeyLogin(command.CodexAPIKey), acpHandshakeTimeout, nil); err != nil {
			return err
		}
	}
	method, params := codexThreadStart, command.CodexThread
	if command.RunMode == dispatchModeResume {
		method = "thread/resume"
		params[jsonThreadIDKey], params["excludeTurns"] = command.SessionID, true
	}
	var opened struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	// Codex first starts the configured MCP servers, which have their own timeouts.
	if err := c.call(method, params, 0, &opened); err != nil {
		return err
	}
	c.threadID = opened.Thread.ID
	return nil
}

// codexAPIKeyLogin signs in for the life of the app-server process.
func codexAPIKeyLogin(apiKey string) map[string]string {
	const apiKeyParameter = "apiKey" // names both the login type and its value
	return map[string]string{jsonTypeKey: apiKeyParameter, apiKeyParameter: apiKey}
}

// call sends one request and decodes its response into result when non-nil.
func (c *codexClient) call(method string, params any, timeout time.Duration, result any) error {
	id, _, err := c.sendRequest(method, params)
	var raw json.RawMessage
	if err == nil || errors.Is(err, syscall.EPIPE) { // Let the closed output explain a closed input.
		raw, err = c.awaitResponse(codexProtocol, method, id, timeout, c.dispatchFrame)
	}
	if err == nil && result != nil {
		err = json.Unmarshal(raw, result)
	}
	if err != nil {
		return fmt.Errorf("%s %s failed: %w", codexProtocol, method, err)
	}
	return nil
}

// dispatchFrame handles one frame. After turn/start the terminal frame is a
// notification, so no response ID is pending.
func (c *codexClient) dispatchFrame(msg acpJSONRPCMessage, pendingID int64) (bool, json.RawMessage, error) {
	switch {
	case msg.Method != "" && len(msg.ID) != 0 && string(msg.ID) != "null":
		if c.isolated {
			return false, nil, c.handleToolCall(msg)
		}
		return false, nil, c.rejectServerRequest(msg)
	case msg.Method != "":
		err := c.handleNotification(msg)
		return pendingID == 0 && c.turnDone, nil, err
	case pendingID != 0 && matchRPCID(msg.ID, pendingID):
		if msg.Error != nil {
			return true, nil, msg.Error
		}
		return true, msg.Result, nil
	}
	c.answerSteer(msg)
	return false, nil, nil
}

// rejectServerRequest answers as `codex exec` does, because nobody is present to
// approve or reply. Codex reports the refusal to the model and continues.
func (c *codexClient) rejectServerRequest(msg acpJSONRPCMessage) error {
	if msg.Method == "mcpServer/elicitation/request" {
		return c.sendResponse(msg.ID, map[string]string{"action": "cancel"})
	}
	return c.sendError(msg.ID, codexRPCRejected, msg.Method+" is not supported in a dispatch")
}

func codexPromptInput(prompt string) []map[string]string {
	return []map[string]string{{jsonTypeKey: jsonTextKey, jsonTextKey: prompt}}
}

// runTurn sends the prompt and serves the turn until Codex completes it.
func (c *codexClient) runTurn(command providerCommand, prompt []byte) error {
	turn := map[string]any{jsonThreadIDKey: c.threadID, "input": codexPromptInput(string(prompt))}
	if c.isolated {
		turn["environments"] = []string{}
		if command.Model != "" {
			turn[modelParameter] = command.Model
		}
		if command.Effort != "" {
			turn["effort"] = command.Effort
		}
	}
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	defer c.endSteering()
	c.turnSent = true
	if err := c.call("turn/start", turn, acpHandshakeTimeout, &started); err != nil {
		return err
	}
	if !c.authorizedTurn(c.threadID, started.Turn.ID) {
		return fmt.Errorf("%s turn/start returned turn id %q, which is empty or not the turn already reported", codexProtocol, started.Turn.ID)
	}
	if !c.turnDone {
		if _, err := c.awaitResponse(codexProtocol, codexTurnCompleted, 0, 0, c.dispatchFrame); err != nil {
			return err
		}
	}
	c.settleSteers()
	if c.turnErr != nil {
		return c.turnErr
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
		TokenUsage codexAppServerUsage `json:"tokenUsage"`
		Error      struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	err := json.Unmarshal(msg.Params, &params)
	foreign := params.ThreadID != "" && params.ThreadID != c.threadID
	switch msg.Method {
	case codexTurnStarted, "item/completed", codexTurnCompleted:
		if err != nil {
			return fmt.Errorf("decode codex %s notification: %w", msg.Method, err)
		}
		if foreign && !c.isolated { // A host subagent reports on its own thread.
			return nil
		}
		id := cmp.Or(params.TurnID, params.Turn.ID)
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
	case codexTurnStarted:
		// Older versions reject steering until now, even after answering
		// turn/start. An isolated tool call would hold up the answer.
		if !c.isolated {
			c.steering.open(c.sendSteer)
		}
	case "item/agentMessage/delta":
		activity = textDeltaActivity
	case "item/completed":
		// Codex can follow its answer with a blank message.
		if params.Item.Type == "agentMessage" && strings.TrimSpace(params.Item.Text) != "" {
			return c.emit(providerEvent{Kind: eventAnswer, Answer: params.Item.Text})
		}
	case "thread/tokenUsage/updated":
		if c.isolated {
			return c.recordUsage(params.TokenUsage)
		}
	case codexTurnCompleted:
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

// sendSteer writes one steering prompt. The gate calls it with its lock held.
func (c *codexClient) sendSteer(prompt string) (int, <-chan steerReply, error) {
	id, written, err := c.sendRequest("turn/steer", map[string]any{
		jsonThreadIDKey: c.threadID, "expectedTurnId": c.turnID, "input": codexPromptInput(prompt),
	})
	if err != nil {
		return written, nil, err
	}
	answer := make(chan steerReply, 1)
	c.steers[id] = answer
	return written, answer, nil
}

func (c *codexClient) answerSteer(msg acpJSONRPCMessage) {
	var id int64
	_ = json.Unmarshal(msg.ID, &id)
	c.steering.mu.Lock()
	defer c.steering.mu.Unlock()
	answer, ok := c.steers[id]
	if !ok {
		return
	}
	delete(c.steers, id)
	// Never log the provider's own text here because it can contain secrets.
	reply := steerReply{Outcome: steerUnknown}
	if msg.Error == nil {
		var accepted struct {
			TurnID string `json:"turnId"`
		}
		if json.Unmarshal(msg.Result, &accepted) == nil && accepted.TurnID == c.turnID {
			answer <- steerReply{Outcome: steerDelivered}
			return
		}
		reply.Error = "codex answered a steering prompt without confirming the active turn"
	} else {
		reply.Error = fmt.Sprintf("codex answered a steering prompt with RPC error %d", msg.Error.Code)
		switch msg.Error.Code {
		case acpRPCInvalidRequest: // Codex has no active turn with the expected ID.
			reply.Outcome = steerFinishing
		case acpRPCInvalidParams, acpRPCMethodNotFound:
			reply.Outcome = steerUnavailable
		}
	}
	appendWorkerLog(c.runDir, "dispatch: "+reply.Error)
	answer <- reply
}

// settleSteers gives Codex time to answer prompts that raced the end of the turn.
func (c *codexClient) settleSteers() {
	settled := func() bool {
		c.steering.mu.Lock()
		defer c.steering.mu.Unlock()
		return len(c.steers) == 0
	}
	if settled() {
		return
	}
	// The turn is already complete, so no error changes its result here.
	// endSteering reports an unanswered prompt as unknown, and runCodexDispatch
	// returns a reader error.
	_, _ = c.awaitResponse(codexProtocol, "turn/steer", 0, providerShutdownGrace, func(msg acpJSONRPCMessage, _ int64) (bool, json.RawMessage, error) {
		if msg.Method == "" {
			c.answerSteer(msg)
		}
		return settled(), nil, nil
	})
}

func (c *codexClient) endSteering() {
	c.steering.close(true)
	for _, answer := range c.steers {
		answer <- steerReply{Outcome: steerUnknown, Error: "the turn ended before Codex answered the steering prompt"}
	}
}

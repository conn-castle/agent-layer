package agentdispatch

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

const (
	museProtocol             = "muse serve"
	museApprovalRequest      = "approval/request"
	museUserInputRequest     = "userInput/request"
	museAccepted             = "accepted"
	museExcludeItems         = "excludeItems"
	museViewUnavailable      = "projectionUnavailable"
	museWaitingForBackground = "muse_waiting_for_background_answer"

	museItemMessage  = "agentMessage"
	museItemTool     = "toolCall"
	museItemWorkflow = "workflow"
	museItemSubagent = "subagent"

	// Muse can start another turn on its own shortly after one completes, with
	// nothing on the wire to announce it. Measured delays were under 250 ms.
	museFollowUpGrace = time.Second
	museNoFollowUp    = time.Duration(-1)
	// Muse answers a line over 10 MiB without saying which request it refused.
	// Leave room for the rest of the request.
	museMaxInputBytes = 10<<20 - 1024
	// One page must fit in a frame even if JSON escapes most of its bytes.
	museOutputPageBytes = 2 << 20
)

var (
	errMuseViewLost     = errors.New("muse stopped reporting this session's progress, and its session log does not have the running turn")
	errMuseInputTooLong = errors.New("the prompt is too long: " + museProtocol + " accepts at most 10 MiB, including JSON escapes")
)

type museItem struct {
	ID        string `json:"itemId"`
	Kind      string `json:"kind"`
	TurnID    string `json:"turnId"`
	CommandID string `json:"commandId"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
	OutputRef struct {
		ID string `json:"id"`
	} `json:"outputRef"`
}

// museClient drives one invocation of a host Muse session. Muse can answer a
// prompt over several turns, so the invocation ends only when no further turn
// can follow the last one.
type museClient struct {
	turnClient
	session   string
	commandID string // the last turn/start; empty until the prompt is sent
	turnID    string // steering reads this while its gate is open
	usage     museRootUsage
	answer    museItem            // the turn's last message since its last tool call
	usedTools bool                // since this turn began
	running   map[string]struct{} // unfinished tools, workflows and subagents
	stale     map[string]struct{} // human requests left by an earlier process
	accepted  []map[string]any    // steering requests
	absorbed  map[string]struct{} // command IDs of the messages Muse has read
	announced map[string]struct{} // turns whose start was reported
	log       museLog
}

func runMuseDispatch(
	stdin io.WriteCloser, stdout io.Reader, rawWriter io.Writer, command providerCommand,
	prompt []byte, root string, run *dispatchRun, consume func(providerEvent) error, pipesForceClosed *atomic.Bool,
) error {
	client := &museClient{
		running: make(map[string]struct{}), stale: make(map[string]struct{}), absorbed: make(map[string]struct{}),
		announced: make(map[string]struct{}), log: museLog{queued: make(map[string]string)},
	}
	client.turnClient = newTurnClient(museProtocol, stdin, command, root, run, func(event providerEvent) error {
		if client.turnID != "" {
			event.RootID, event.LineageSource = client.turnID, rpcTurnStarted
		}
		return consume(event)
	})
	client.handler = client
	return client.dispatch(stdout, rawWriter, command, prompt, pipesForceClosed)
}

// openSession applies the approval mode, model and effort on the RPC because
// resume otherwise restores the saved ones.
func (c *museClient) openSession(command providerCommand) (string, error) {
	c.session = command.SessionID
	var initialized json.RawMessage
	if err := c.call(acpMethodInitialize, museInitializeParams(), acpHandshakeTimeout, &initialized); err != nil {
		return "", err
	}
	if !museSchemaSupported(initialized) {
		return "", fmt.Errorf("%s %s returned an unsupported protocol version", museProtocol, acpMethodInitialize)
	}
	if err := c.sendNotification(rpcInitializedMethod, struct{}{}); err != nil {
		return "", fmt.Errorf("%s initialized notification failed: %w", museProtocol, err)
	}
	resume := command.RunMode == dispatchModeResume
	method, params := "session/start", map[string]any{"workspaceRoot": command.MuseWorkspace, "approvalMode": command.MuseApprovalMode}
	if resume {
		method, params = acpMethodSessionResume, map[string]any{museExcludeItems: true}
	} else if command.Model != "" {
		params["modelId"] = command.Model
	}
	var opened struct {
		Session struct {
			ID   string `json:"sessionId"`
			Path string `json:"path"` // the session's log
		} `json:"session"`
		History struct {
			NoneReason string `json:"noneReason"`
		} `json:"history"`
		PendingRequests []museHumanRequest `json:"pendingRequests"`
	}
	// Session MCP servers have their own startup timeouts.
	if err := c.command(method, params, 0, &opened); err != nil {
		return "", err
	}
	if opened.Session.ID != c.session {
		return "", fmt.Errorf("%s %s returned session %q instead of %q", museProtocol, method, opened.Session.ID, c.session)
	}
	c.log.path = opened.Session.Path
	if opened.History.NoneReason == museViewUnavailable {
		if err := c.followLog(); err != nil {
			return "", err
		}
	}
	for _, request := range opened.PendingRequests {
		if id := request.id(); id != "" {
			c.stale[id] = struct{}{}
		}
	}
	if resume {
		if command.Model != "" {
			if err := c.configure("session/setModel", modelParameter, map[string]string{"modelId": command.Model}); err != nil {
				return "", err
			}
		}
		if err := c.configure("session/setApprovalMode", "mode", command.MuseApprovalMode); err != nil {
			return "", err
		}
	}
	// Unlike turn/start's own effort, this also covers turns Muse starts itself.
	if command.Effort != "" {
		if err := c.configure("session/setReasoningEffort", "reasoningEffort", command.Effort); err != nil {
			return "", err
		}
	}
	return c.session, nil
}

// command calls a method that changes the session, which needs a command ID.
func (c *museClient) command(method string, params map[string]any, timeout time.Duration, result any) error {
	id, err := dispatchcontract.NewUUIDv7()
	if err != nil {
		return err
	}
	params[jsonSessionIDCamelKey], params[museCommandIDKey] = c.session, id
	return c.call(method, params, timeout, result)
}

func (c *museClient) configure(method, key string, value any) error {
	var ack museAck
	if err := c.command(method, map[string]any{key: value}, acpConfigRequestTimeout, &ack); err != nil {
		return err
	}
	if ack.Status != museAccepted {
		return fmt.Errorf("%s %s was not accepted (status %q)", museProtocol, method, ack.Status)
	}
	return nil
}

type museAck struct {
	Status string `json:"status"`
	TurnID string `json:"turnId"`
}

func (c *museClient) runTurn(_ providerCommand, prompt []byte) error {
	defer c.endSteering()
	input := []map[string]string{museInput(string(prompt))}
	for len(input) > 0 {
		if err := c.startTurn(input); err != nil {
			return err
		}
		for again := true; again; {
			if err := c.await(rpcTurnCompleted, 0, func() bool { return c.turnDone }); err != nil {
				return err
			}
			if c.turnErr != nil {
				_ = c.settleSteers() // The turn's own failure is the one to report.
				return c.turnErr
			}
			var err error
			if again, err = c.awaitFollowUp(); err != nil {
				return err
			}
		}
		// Muse loses a prompt it accepts between its answer and the turn's end.
		if input = c.unabsorbedInput(); len(input) > 0 {
			appendWorkerLog(c.runDir, "dispatch: muse ended its turn without reading an accepted steering prompt, so it was sent again as a new turn")
		}
		c.accepted = nil
	}
	c.steering.close(true)
	answer, err := c.fullAnswer()
	if err != nil {
		return err
	}
	if strings.TrimSpace(answer) == "" {
		return errors.New("muse completed without a final answer")
	}
	if err := c.emit(providerEvent{Kind: eventAnswer, Answer: answer}); err != nil {
		return err
	}
	return c.emit(providerEvent{Kind: eventComplete, CompletionScope: "provider_turn"})
}

func museInput(text string) map[string]string {
	return map[string]string{jsonTypeKey: jsonTextKey, jsonTextKey: text}
}

// startTurn sends input unless a cancellation is recorded first.
func (c *museClient) startTurn(input []map[string]string) error {
	commandID, err := dispatchcontract.NewUUIDv7()
	if err != nil {
		return err
	}
	request := map[string]any{jsonSessionIDCamelKey: c.session, museCommandIDKey: commandID, rpcInputKey: input}
	if museInputTooLong(input) {
		return errMuseInputTooLong
	}
	if c.commandID == "" {
		// A new session has no log yet.
		if info, err := os.Stat(c.log.path); err == nil {
			c.log.start, c.log.next = info.Size(), info.Size()
		}
	}
	c.commandID, c.turnID, c.turnDone = commandID, "", false
	var id int64
	var sendErr error
	err = withSteerLock(c.runDir, func() error {
		if c.checkCancelled() {
			return errors.New("dispatch was cancelled")
		}
		id, _, sendErr = c.sendRequest(rpcTurnStart, request)
		return nil
	})
	if err != nil {
		return err
	}
	var ack museAck
	if err := c.awaitCall(rpcTurnStart, id, sendErr, acpHandshakeTimeout, &ack); err != nil {
		return err
	}
	if ack.Status != museAccepted || ack.TurnID == "" || (c.turnID != "" && ack.TurnID != c.turnID) {
		return fmt.Errorf("%s %s was not accepted (status %q, turn %q)", museProtocol, rpcTurnStart, ack.Status, ack.TurnID)
	}
	if c.turnID == "" {
		c.beginTurn(ack.TurnID)
	}
	if !c.log.following {
		return nil
	}
	// Without the turn in the log, nothing would ever report its end.
	err = c.await(rpcTurnStarted, acpHandshakeTimeout, func() bool { return c.log.turn == ack.TurnID })
	if errors.Is(err, errRPCTimeout) {
		return errMuseViewLost
	}
	return err
}

func museInputTooLong(input []map[string]string) bool {
	encoded, err := encodeRPCLine(input)
	return err == nil && len(encoded) > museMaxInputBytes
}

func (c *museClient) beginTurn(id string) {
	c.turnID, c.turnDone = id, false
	c.answer, c.usedTools = museItem{}, false
	c.usage.addRoot(id)
}

// awaitFollowUp reports whether Muse starts another turn by itself after one
// completes: to report background work, or to read a late steering prompt.
func (c *museClient) awaitFollowUp() (bool, error) {
	for {
		wait, following := c.followUpWait(), c.log.following
		switch wait {
		case museNoFollowUp:
			return false, nil
		case 0:
			// Only a continuation can reach Muse while background work runs.
			c.steering.close(false)
			if err := c.emit(providerEvent{Kind: eventProgress, Activity: museWaitingForBackground}); err != nil {
				return false, err
			}
		default:
			c.steering.pause()
		}
		// A new turn reopens steering, so check for one first. Following the log
		// replays earlier turns, which also changes steering.
		err := c.await("follow-up turn", wait, func() bool {
			return !c.turnDone || c.followUpWait() != wait || c.log.following != following
		})
		switch {
		case errors.Is(err, errRPCTimeout):
			return false, nil
		case err != nil:
			return false, err
		case !c.turnDone:
			return true, nil
		}
	}
}

// await serves the session until done. Zero waits for as long as that takes.
func (c *museClient) await(event string, wait time.Duration, done func() bool) error {
	deadline := time.Now().Add(wait)
	for !done() {
		slice, following := wait, c.log.following
		if following {
			if err := c.readLog(done); err != nil || done() {
				return err
			}
			slice = museLogPollInterval
		}
		if wait != 0 && !time.Now().Before(deadline) {
			return errRPCTimeout
		}
		_, err := c.awaitResponse(c.protocol, event, 0, slice, func(msg acpJSONRPCMessage, _ int64) (bool, json.RawMessage, error) {
			_, _, err := c.dispatchFrame(msg, 0)
			return done() || c.log.following != following, nil, err
		})
		if err != nil && !errors.Is(err, errRPCTimeout) {
			return err
		}
	}
	return nil
}

// followUpWait returns how long to wait for another turn after the completed
// one. Zero means for as long as background work runs.
func (c *museClient) followUpWait() time.Duration {
	switch {
	case len(c.running) > 0:
		return 0
	case len(c.steers) > 0: // Steering is paused, so only this reader changes it.
		return providerShutdownGrace
	case c.usedTools || c.answer.Text == "" || len(c.unabsorbedInput()) > 0:
		return museFollowUpGrace
	}
	return museNoFollowUp
}

// fullAnswer fetches the rest of an answer that Muse cut in its item.
func (c *museClient) fullAnswer() (string, error) {
	if !c.answer.Truncated {
		return c.answer.Text, nil
	}
	if c.answer.OutputRef.ID == "" {
		return c.loggedAnswer(c.answer.ID)
	}
	var text strings.Builder
	for offset := int64(0); ; {
		var page struct {
			Content string `json:"content"`
			ByteLen int64  `json:"byteLen"`
			EOF     bool   `json:"eof"`
		}
		if err := c.call("item/readOutput", map[string]any{
			jsonSessionIDCamelKey: c.session, "itemId": c.answer.ID, "outputRef": c.answer.OutputRef.ID,
			"offsetBytes": offset, "lengthBytes": museOutputPageBytes,
		}, acpHandshakeTimeout, &page); err != nil {
			return "", err
		}
		if appendRetainedText(&text, page.Content) {
			return text.String() + truncatedAnswerNotice, nil
		}
		if page.EOF {
			return text.String(), nil
		}
		if page.ByteLen <= 0 {
			return "", errors.New("muse serve stopped returning the final answer before its end")
		}
		offset += page.ByteLen
	}
}

// museHumanRequest is a request that only a human could answer.
type museHumanRequest struct {
	ApprovalID  string `json:"approvalId"`
	UserInputID string `json:"userInputId"`
	ToolName    string `json:"toolName"`
}

func (r museHumanRequest) id() string { return cmp.Or(r.ApprovalID, r.UserInputID) }

// checkHumanRequest fails the dispatch on a request made by this invocation.
// Muse repeats one that an earlier process left open when it resumes a session.
func (c *museClient) checkHumanRequest(params json.RawMessage) error {
	var request museHumanRequest
	if err := json.Unmarshal(params, &request); err != nil {
		return fmt.Errorf("decode Muse request for a human: %w", err)
	}
	id := request.id()
	if c.commandID == "" {
		if id != "" {
			c.stale[id] = struct{}{}
		}
		return nil
	}
	if _, stale := c.stale[id]; stale {
		return nil
	}
	if request.ApprovalID == "" {
		return fmt.Errorf("muse dispatch is waiting for human input %s", request.UserInputID)
	}
	return museApprovalError(request.ApprovalID, request.ToolName)
}

func (c *museClient) handleServerRequest(msg acpJSONRPCMessage) error {
	switch msg.Method {
	case museApprovalRequest, museUserInputRequest:
		if err := c.sendResponse(msg.ID, struct{}{}); err != nil {
			return err
		}
		return c.checkHumanRequest(msg.Params)
	}
	return c.sendError(msg.ID, acpRPCMethodNotFound, "Method not found")
}

func (c *museClient) handleNotification(msg acpJSONRPCMessage) error {
	var params struct {
		SessionID   string   `json:"sessionId"`
		TurnID      string   `json:"turnId"`
		CommandID   string   `json:"commandId"`
		ViewCursor  string   `json:"viewCursor"`
		Item        museItem `json:"item"`
		Health      string   `json:"health"`
		SourceRange struct {
			First struct {
				Sequence json.Number `json:"sequence"`
			} `json:"first"`
		} `json:"sourceRange"`
		Terminal string `json:"terminal"`
		Reason   string `json:"reason"`
		Error    struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"error"`
		ModelID string `json:"modelId"`
		Usage   struct {
			InputTokens     *int `json:"inputTokens"`
			OutputTokens    *int `json:"outputTokens"`
			CachedTokens    *int `json:"cachedTokens"`
			ReasoningTokens *int `json:"reasoningTokens"`
		} `json:"usage"`
	}
	err := json.Unmarshal(msg.Params, &params)
	// A subagent's request blocks this session too.
	if msg.Method == "approval/requested" || msg.Method == "userInput/requested" {
		if err := c.checkHumanRequest(msg.Params); err != nil {
			return err
		}
	}
	// A subagent otherwise reports on its own session.
	if c.log.following || (params.SessionID != "" && params.SessionID != c.session) {
		return nil
	}
	event := providerEvent{Kind: eventProgress, Activity: msg.Method}
	switch msg.Method {
	case "session/viewHealthChanged":
		if params.Health == "unavailable" {
			return c.followLog()
		}
	case "view/gap":
		return errors.New("muse serve dropped progress events, so the dispatch cannot tell how the turn ended")
	case "session/tokenUsage":
		if c.commandID == "" || params.TurnID == "" {
			break
		}
		c.addUsage(params.TurnID, params.ModelID, pricing.StreamUsage{
			InputTokens: params.Usage.InputTokens, OutputTokens: params.Usage.OutputTokens,
			CacheReadInputTokens: params.Usage.CachedTokens, ReasoningTokens: params.Usage.ReasoningTokens,
		})
		event.Usage = c.usage.total()
	case rpcTurnStarted, rpcItemStarted, rpcItemCompleted, rpcTurnCompleted:
		if err != nil {
			return fmt.Errorf("decode muse %s notification: %w", msg.Method, err)
		}
		if c.commandID == "" {
			return nil // A resumed session can first settle an earlier turn.
		}
		switch msg.Method {
		case rpcTurnStarted:
			if !c.turnStarted(params.TurnID, params.CommandID) {
				return nil
			}
			return c.announceTurn(params.ViewCursor, params.SourceRange.First.Sequence.String())
		case rpcTurnCompleted:
			if params.TurnID == c.turnID {
				c.endTurn(params.Terminal, cmp.Or(params.Error.Message, params.Reason), params.Error.Kind == "authRequired")
			}
		default:
			c.recordItem(params.Item, msg.Method == rpcItemCompleted)
		}
	}
	return c.emit(event)
}

// turnStarted reports whether the turn is part of this invocation.
func (c *museClient) turnStarted(id, commandID string) bool {
	// Another turn is Muse's own follow-up only once the last one ends.
	if commandID != c.commandID && id != c.turnID && !c.turnDone {
		return false
	}
	if id != c.turnID {
		c.beginTurn(id)
	}
	if !c.log.replaying {
		c.steering.open(c.sendSteer)
	}
	return true
}

// announceTurn reports the start of the current turn, unless Muse did so before
// its log took over.
func (c *museClient) announceTurn(cursor, sequence string) error {
	if _, announced := c.announced[c.turnID]; announced {
		return nil
	}
	c.announced[c.turnID] = struct{}{}
	return c.emit(providerEvent{Kind: eventProgress, Activity: rpcTurnStarted, Cursor: cursor, Sequence: sequence, Usage: c.usage.total()})
}

// addUsage counts one model call. An earlier turn can still report one, so only
// beginTurn decides which turns this invocation pays for.
func (c *museClient) addUsage(turnID, model string, tokens pricing.StreamUsage) {
	c.usage.set(turnID, addUsage(c.usage.runs[turnID], museModelUsage(model, tokens)))
}

func (c *museClient) recordItem(item museItem, completed bool) {
	switch item.Kind {
	case "userMessage":
		c.absorbed[item.CommandID] = struct{}{}
	case museItemMessage:
		if completed && item.TurnID == c.turnID && strings.TrimSpace(item.Text) != "" {
			c.answer = item
		}
	case museItemTool, museItemWorkflow, museItemSubagent:
		c.usedTools = true
		if completed {
			delete(c.running, item.ID)
		} else if item.TurnID == c.turnID {
			c.running[item.ID] = struct{}{}
			c.answer = museItem{}
		}
	}
}

func (c *museClient) endTurn(terminal, reason string, signedOut bool) {
	c.turnDone = true
	if terminal == dispatchStateCompleted {
		c.steering.pause()
		return
	}
	c.steering.close(true)
	c.turnErr = errors.New(cmp.Or(strings.TrimSpace(reason), fmt.Sprintf("Muse reported terminal state %q", terminal)))
	if signedOut {
		c.turnErr = withFailureKind(c.turnErr, FailureKindAuthRequired)
	}
}

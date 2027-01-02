package agentdispatch

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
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

// MSP requires UUIDv7 for both session IDs and command IDs.
func newMuseID() (string, error) {
	id, err := dispatchcontract.NewUUID()
	if err != nil {
		return "", err
	}
	return museUUIDv7(id, time.Now()), nil
}

// Keep the random suffix and variant of a dispatch UUID.
func museUUIDv7(id string, created time.Time) string {
	stamp := created.UnixMilli()
	return fmt.Sprintf("%08x-%04x-7%s", stamp>>16, stamp&0xffff, id[15:])
}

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
	*turnClient
	commandID string // the last turn/start; empty until the prompt is sent
	museRootUsage
	answer    museItem        // the turn's last message since its last tool call
	usedTools bool            // since this turn began
	running   map[string]bool // unfinished tools, workflows and subagents
	stale     map[string]bool // human requests left by an earlier process
	accepted  []string        // command IDs of the steering prompts Muse took
	absorbed  map[string]bool // command IDs of the messages Muse has read
	announced map[string]bool // turns whose start was reported
	log       museLog
}

// openSession applies the approval mode, model and effort on the RPC because
// resume otherwise restores the saved ones.
func (c *museClient) openSession(command providerCommand) error {
	var initialized json.RawMessage
	if err := c.call(acpMethodInitialize, museInitializeParams(), acpHandshakeTimeout, &initialized); err != nil {
		return err
	}
	if !museSchemaSupported(initialized) {
		return fmt.Errorf("%s %s returned an unsupported protocol version", museProtocol, acpMethodInitialize)
	}
	if err := c.sendNotification(rpcInitializedMethod, struct{}{}); err != nil {
		return fmt.Errorf("%s initialized notification failed: %w", museProtocol, err)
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
		PendingRequests []json.RawMessage `json:"pendingRequests"`
	}
	// Session MCP servers have their own startup timeouts.
	if err := c.command(method, params, 0, &opened); err != nil {
		return err
	}
	if opened.Session.ID != c.session {
		return fmt.Errorf("%s %s returned session %q instead of %q", museProtocol, method, opened.Session.ID, c.session)
	}
	c.log.path = opened.Session.Path
	if opened.History.NoneReason == "projectionUnavailable" {
		if err := c.followLog(); err != nil {
			return err
		}
	}
	for _, request := range opened.PendingRequests {
		if err := c.checkHumanRequest(request); err != nil {
			return err
		}
	}
	if resume {
		if command.Model != "" {
			if err := c.configure("session/setModel", modelParameter, map[string]string{"modelId": command.Model}); err != nil {
				return err
			}
		}
		if err := c.configure("session/setApprovalMode", "mode", command.MuseApprovalMode); err != nil {
			return err
		}
	}
	// Unlike turn/start's own effort, this also covers turns Muse starts itself.
	if command.Effort != "" {
		if err := c.configure("session/setReasoningEffort", "reasoningEffort", command.Effort); err != nil {
			return err
		}
	}
	return nil
}

// command calls a method that changes the session, which needs a command ID.
func (c *museClient) command(method string, params map[string]any, timeout time.Duration, result any) error {
	id, err := newMuseID()
	if err != nil {
		return err
	}
	params[jsonSessionIDCamelKey], params["commandId"] = c.session, id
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
	if err := c.startTurn(textInput(string(prompt))); err != nil {
		return err
	}
	var answer string
	// Muse can start another turn while its answer is fetched. That turn's
	// answer or failure then replaces this one.
	for turn := ""; turn != c.turnID; {
		if err := c.awaitTurns(); err != nil {
			return err
		}
		c.steering.pause()
		turn = c.turnID
		var err error
		if answer, err = c.fullAnswer(); err != nil && turn == c.turnID {
			return err
		}
	}
	c.steering.close(true)
	if strings.TrimSpace(answer) == "" {
		return errors.New("muse completed without a final answer")
	}
	if err := c.emit(providerEvent{Kind: eventAnswer, Answer: answer}); err != nil {
		return err
	}
	return c.emit(providerEvent{Kind: eventComplete, CompletionScope: "provider_turn"})
}

// startTurn sends the prompt unless a cancellation is recorded first.
func (c *museClient) startTurn(input []map[string]string) error {
	commandID, err := newMuseID()
	if err != nil {
		return err
	}
	request := museTurnRequest{SessionID: c.session, CommandID: commandID, Input: input}
	// A new session has no log yet.
	if info, err := os.Stat(c.log.path); err == nil {
		c.log.start, c.log.next = info.Size(), info.Size()
	}
	c.commandID = commandID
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
	err = c.await(rpcTurnStarted, acpHandshakeTimeout, func() bool { return c.announced[ack.TurnID] })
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
	c.addRoot(id)
}

// awaitTurns waits for the requested turn and any turns Muse starts itself
// to report background work or read a late steering prompt.
func (c *museClient) awaitTurns() error {
	for {
		if err := c.await(rpcTurnCompleted, 0, func() bool { return c.turnDone }); err != nil {
			return err
		}
		if c.turnErr != nil {
			_ = c.settleSteers() // The turn's own failure is the one to report.
			return c.turnErr
		}
		wait, following := c.followUpWait(), c.log.following
		switch wait {
		case museNoFollowUp:
			return nil
		case 0:
			// Only a continuation can reach Muse while background work runs.
			c.steering.close(false)
			// The work may never end, so keep what Muse has answered in the events.
			if c.answer.Text != "" {
				if err := c.emit(providerEvent{Kind: eventAnswer, Answer: c.answer.Text}); err != nil {
					return err
				}
			}
			if err := c.emit(providerEvent{Kind: eventProgress, Activity: museWaitingForBackground}); err != nil {
				return err
			}
		default:
			c.steering.pause()
		}
		err := c.await("follow-up turn", wait, func() bool {
			return !c.turnDone || c.log.following != following || c.followUpWait() != wait
		})
		if errors.Is(err, errRPCTimeout) {
			if c.unread() {
				return errors.New("muse ended its turn without reading a steering prompt that it accepted")
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// await serves the session until done. Zero waits for as long as that takes.
func (c *museClient) await(event string, wait time.Duration, done func() bool) error {
	deadline := time.Now().Add(wait)
	for !done() {
		following := c.log.following
		if following {
			if err := c.readLog(done); err != nil || done() {
				return err
			}
		}
		slice := time.Duration(0)
		if wait != 0 {
			if slice = time.Until(deadline); slice <= 0 {
				return errRPCTimeout
			}
		}
		if following && (slice == 0 || slice > museLogPollInterval) {
			slice = museLogPollInterval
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
	case c.unread(): // Muse starts another turn to read it.
		return providerShutdownGrace
	case len(c.running) > 0:
		return 0
	case len(c.steers) > 0: // Steering is paused, so only this reader changes it.
		return providerShutdownGrace
	case c.usedTools || c.answer.Text == "":
		return museFollowUpGrace
	}
	return museNoFollowUp
}

// fullAnswer fetches the rest of an answer that Muse cut in its item.
func (c *museClient) fullAnswer() (string, error) {
	answer := c.answer // A turn that starts during a call clears it.
	if !answer.Truncated {
		return answer.Text, nil
	}
	if answer.OutputRef.ID == "" {
		return c.loggedAnswer(answer.ID)
	}
	var text strings.Builder
	for offset := int64(0); ; {
		var page struct {
			Content string `json:"content"`
			ByteLen int64  `json:"byteLen"`
			EOF     bool   `json:"eof"`
		}
		if err := c.call("item/readOutput", map[string]any{
			jsonSessionIDCamelKey: c.session, "itemId": answer.ID, "outputRef": answer.OutputRef.ID,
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

// Muse repeats requests left open by an earlier process. Only a new request
// blocks this invocation.
func (c *museClient) checkHumanRequest(raw json.RawMessage) error {
	var request struct {
		ApprovalID  string `json:"approvalId"`
		UserInputID string `json:"userInputId"`
		ToolName    string `json:"toolName"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return fmt.Errorf("decode Muse request for a human: %w", err)
	}
	id := cmp.Or(request.ApprovalID, request.UserInputID)
	if c.commandID == "" {
		if id != "" {
			c.stale[id] = true
		}
		return nil
	}
	if c.stale[id] {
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
	case "view/gap": // Muse dropped some events.
		if c.commandID != "" {
			return c.followLog()
		}
	case "session/tokenUsage":
		if c.commandID == "" || params.TurnID == "" {
			break
		}
		c.addUsage(params.TurnID, params.ModelID, pricing.StreamUsage{
			InputTokens: params.Usage.InputTokens, OutputTokens: params.Usage.OutputTokens,
			CacheReadInputTokens: params.Usage.CachedTokens, ReasoningTokens: params.Usage.ReasoningTokens,
		})
		event.Usage = c.usage()
	case rpcTurnStarted, rpcItemStarted, rpcItemCompleted, rpcTurnCompleted:
		if err != nil {
			return fmt.Errorf("decode muse %s notification: %w", msg.Method, err)
		}
		if c.commandID == "" {
			return nil // A resumed session can first settle an earlier turn.
		}
		switch msg.Method {
		case rpcTurnStarted:
			return c.turnStarted(params.TurnID, params.CommandID, params.ViewCursor, params.SourceRange.First.Sequence.String())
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

// turnStarted rebuilds state during log replay without admitting steering or
// announcing a turn twice. Only a completed turn can have a new follow-up.
func (c *museClient) turnStarted(id, commandID, cursor, sequence string) error {
	if id == "" || (commandID != c.commandID && id != c.turnID && !c.turnDone) {
		return nil
	}
	if id != c.turnID {
		c.beginTurn(id)
	}
	c.log.signedOut = false
	if !c.log.replaying {
		c.steering.open(c.sendSteer)
	}
	if c.announced[id] {
		return nil
	}
	c.announced[id] = true
	return c.emit(providerEvent{Kind: eventProgress, Activity: rpcTurnStarted, Cursor: cursor, Sequence: sequence, Usage: c.usage()})
}

// addUsage counts one model call. An earlier turn can still report one, so only
// beginTurn decides which turns this invocation pays for.
func (c *museClient) addUsage(turnID, model string, tokens pricing.StreamUsage) {
	c.usageByRun[turnID] = addUsage(c.usageByRun[turnID], museModelUsage(model, tokens))
}

func (c *museClient) recordItem(item museItem, completed bool) {
	switch item.Kind {
	case "userMessage":
		c.absorbed[item.CommandID] = true
	case museItemMessage:
		if completed && item.TurnID == c.turnID && strings.TrimSpace(item.Text) != "" {
			c.answer = item
		}
	case museItemTool, museItemWorkflow, museItemSubagent:
		c.usedTools = true
		if completed {
			delete(c.running, item.ID)
		} else if item.TurnID == c.turnID {
			c.running[item.ID] = true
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

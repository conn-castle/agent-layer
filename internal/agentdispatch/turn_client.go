package agentdispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	rpcTurnStart     = "turn/start"
	rpcTurnSteer     = "turn/steer"
	rpcTurnStarted   = "turn/started"
	rpcTurnCompleted = "turn/completed"
	rpcItemStarted   = "item/started"
	rpcItemCompleted = "item/completed"
	rpcItemKey       = "item"

	steerTooLong = "; the prompt is probably too long"
)

func textInput(text string) []map[string]string {
	return []map[string]string{{jsonTypeKey: jsonTextKey, jsonTextKey: text}}
}

// turnHandler is the part of a turnClient session that differs by provider.
type turnHandler interface {
	// openSession establishes the session before prompt delivery.
	openSession(command providerCommand) error
	// runTurn sends the prompt and serves the session until its final answer.
	runTurn(command providerCommand, prompt []byte) error
	sendSteer(prompt string) (int, <-chan steerReply, error)
	handleServerRequest(msg acpJSONRPCMessage) error
	handleNotification(msg acpJSONRPCMessage) error
}

// turnClient drives a provider whose JSON-RPC host takes turn/start and
// turn/steer and reports the turn's end as a notification. It builds on
// acpClient's framing, event emission, and cancellation polling.
type turnClient struct {
	acpClient
	handler  turnHandler
	protocol string // names the host in errors
	session  string // Codex thread ID or Muse session ID
	turnID   string // steering reads this while its gate is open
	turnDone bool
	turnErr  error
	steers   map[int64]pendingSteer // unanswered; guarded by steering
}

type pendingSteer struct {
	classify func(acpJSONRPCMessage) steerReply
	answer   chan<- steerReply
}

func newTurnClient(stdin io.WriteCloser, command providerCommand, root string, run *dispatchRun, consume func(providerEvent) error) *turnClient {
	c := &turnClient{
		acpClient: acpClient{
			stdin: stdin, root: root, runID: run.Record.ID, runDir: run.Dir,
			consume: consume, model: command.Model, steering: &run.steering,
		},
		steers: make(map[int64]pendingSteer),
	}
	if command.UseMSP {
		c.protocol, c.session = museProtocol, command.SessionID
		c.handler = &museClient{
			turnClient:    c,
			museRootUsage: museRootUsage{usageByRun: make(map[string]*Usage)},
			running:       make(map[string]bool),
			stale:         make(map[string]bool),
			absorbed:      make(map[string]bool),
			announced:     make(map[string]bool),
			log:           museLog{queued: make(map[string]string)},
		}
		c.consume = func(event providerEvent) error {
			if c.turnID != "" {
				event.RootID, event.LineageSource = c.turnID, rpcTurnStarted
			}
			return consume(event)
		}
	} else {
		c.protocol = codexProtocol
		c.handler = &codexClient{turnClient: c, isolated: command.Isolated != nil, usage: newCodexUsageAccumulator(nil)}
	}
	return c
}

// runTurnDispatch runs one invocation over the provider's stdin and stdout.
func runTurnDispatch(
	stdin io.WriteCloser, stdout io.Reader, rawWriter io.Writer, command providerCommand,
	prompt []byte, root string, run *dispatchRun, consume func(providerEvent) error, pipesForceClosed *atomic.Bool,
) error {
	c := newTurnClient(stdin, command, root, run, consume)
	if codex, ok := c.handler.(*codexClient); ok {
		defer codex.tools.Close()
	}
	frames := make(chan acpIncomingFrame, 64)
	c.frames = frames
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	go readACPFrames(stdout, rawWriter, c.reduceOversizedItem, frames, stopReader, readerDone)
	defer func() {
		_ = c.stdin.Close()
		close(stopReader)
	}()
	if err := c.handler.openSession(command); err != nil {
		return err
	}
	if c.checkCancelled() {
		return errors.New("dispatch was cancelled")
	}
	// As with ACP, the session event fences prompt delivery before turn/start.
	if err := c.emit(providerEvent{Kind: eventSession, SessionID: c.session}); err != nil {
		return err
	}
	err := c.handler.runTurn(command, prompt)
	c.endSteering()
	if err != nil {
		if !c.cancelled && !errors.Is(err, errRPCStdoutClosed) && !isForcedPipeClose(err, pipesForceClosed) {
			_ = c.emit(providerEvent{Kind: eventFailure, Reason: err.Error(), failureKind: failureKindFromError(err)})
		}
		return err
	}
	return drainACPFrames(c.stdin, frames, readerDone)
}

// call sends one request and decodes its response into result when non-nil.
func (c *turnClient) call(method string, params any, timeout time.Duration, result any) error {
	id, _, err := c.sendRequest(method, params)
	return c.awaitCall(method, id, err, timeout, result)
}

// awaitCall finishes the request that sendRequest wrote, or failed to write.
func (c *turnClient) awaitCall(method string, id int64, err error, timeout time.Duration, result any) error {
	var raw json.RawMessage
	if err == nil || errors.Is(err, syscall.EPIPE) { // Let the closed output explain a closed input.
		raw, err = c.awaitResponse(c.protocol, method, id, timeout, c.dispatchFrame)
	}
	if err == nil && result != nil {
		err = json.Unmarshal(raw, result)
	}
	if err != nil {
		return fmt.Errorf("%s %s failed: %w", c.protocol, method, err)
	}
	return nil
}

// dispatchFrame handles one frame. After turn/start the terminal frame is a
// notification, so no response ID is pending.
func (c *turnClient) dispatchFrame(msg acpJSONRPCMessage, pendingID int64) (bool, json.RawMessage, error) {
	switch {
	case msg.Method != "" && len(msg.ID) != 0 && string(msg.ID) != "null":
		return false, nil, c.handler.handleServerRequest(msg)
	case msg.Method != "":
		err := c.handler.handleNotification(msg)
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

// writeSteer writes one turn/steer request. The gate's lock must be held.
func (c *turnClient) writeSteer(request any, classify func(acpJSONRPCMessage) steerReply) (int, <-chan steerReply, error) {
	id, written, err := c.sendRequest(rpcTurnSteer, request)
	if err != nil {
		return written, nil, err
	}
	answer := make(chan steerReply, 1)
	c.steers[id] = pendingSteer{classify: classify, answer: answer}
	return written, answer, nil
}

func (c *turnClient) answerSteer(msg acpJSONRPCMessage) {
	var id int64
	if json.Unmarshal(msg.ID, &id) != nil {
		return
	}
	c.steering.mu.Lock()
	steer, pending := c.steers[id]
	if !pending {
		c.steering.mu.Unlock()
		return
	}
	delete(c.steers, id)
	// Classify without quoting provider text, which can contain secrets.
	reply := steer.classify(msg)
	c.steering.mu.Unlock()
	if reply.Error != "" {
		appendWorkerLog(c.runDir, "dispatch: "+reply.Error)
	}
	steer.answer <- reply
}

// The gate is closed, so only this reader can change steers. Give the provider
// time to answer prompts racing turn completion before closing stdin.
func (c *turnClient) settleSteers() error {
	deadline := time.After(providerShutdownGrace)
	for len(c.steers) > 0 {
		select {
		case frame, ok := <-c.frames:
			if !ok || frame.err != nil {
				return frame.err
			}
			if frame.msg.Method == "" {
				c.answerSteer(frame.msg)
			}
		case <-deadline:
			return nil // endSteering reports unanswered prompts as unknown.
		}
	}
	return nil
}

func (c *turnClient) endSteering() {
	c.steering.close(true)
	for _, steer := range c.steers {
		steer.answer <- steerReply{Outcome: steerUnknown, Error: "the turn ended before " + c.protocol + " answered the steering prompt"}
	}
}

// reduceOversizedItem streams an item notification that is too long to buffer,
// such as one with a large tool result, and keeps only the fields that
// handleNotification reads. Other messages have no part that is safe to drop.
func (c *turnClient) reduceOversizedItem(line io.Reader) (acpJSONRPCMessage, error) {
	parser := newSelectiveJSONReader()
	parser.reset(line)
	record, err := parser.next()
	if err != nil {
		return acpJSONRPCMessage{}, fmt.Errorf("decode oversized %s message: %w", c.protocol, err)
	}
	if _, err := parser.readNonSpace(); err != io.EOF {
		return acpJSONRPCMessage{}, fmt.Errorf("unexpected trailing data in oversized %s message", c.protocol)
	}
	method, _ := record.Fields[jsonMethodKey].(string)
	params, _ := mapValue(record.Fields, jsonParamsKey)
	if _, item := mapValue(params, rpcItemKey); !item || method == "" || record.Fields["id"] != nil {
		return acpJSONRPCMessage{}, fmt.Errorf("%s message %q exceeded %d byte limit", c.protocol, method, acpMaxFrameBytes)
	}
	raw, err := json.Marshal(params)
	return acpJSONRPCMessage{Method: method, Params: raw}, err
}

package agentdispatch

import (
	"bufio"
	"bytes"
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/internal/sessionruntime"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

const antigravityExecutorErrorPrefix = "⚠ agent executor error:"

const (
	acpProtocolVersion        = 1
	acpHandshakeTimeout       = 30 * time.Second
	acpMCPVerifyTimeout       = 30 * time.Second
	acpConfigRequestTimeout   = 15 * time.Second
	acpPromptTimeout          = 24 * time.Hour
	acpWriteDeadline          = 30 * time.Second
	acpMaxFrameBytes          = 16 * 1024 * 1024
	acpMaxCachedToolCalls     = 256
	acpCancelPollInterval     = 200 * time.Millisecond
	acpClientName             = "agent-layer"
	acpClientVersion          = "1.0"
	acpStopReasonEndTurn      = dispatchcontract.ACPStopReasonEndTurn
	acpStopReasonCancelled    = "cancelled"
	acpMethodInitialize       = "initialize"
	acpMethodAuthenticate     = "authenticate"
	acpRPCAuthRequired        = -32000
	acpMethodSessionNew       = "session/new"
	acpMethodSessionResume    = "session/resume"
	acpMethodSessionSetModel  = "session/set_model"
	acpMethodSessionSetConfig = "session/set_config_option"
	acpMethodSessionPrompt    = "session/prompt"
	acpMethodSessionCancel    = "session/cancel"
	acpMethodSessionUpdate    = "session/update"
	acpMethodRequestPerm      = "session/request_permission"
	acpGrokMCPInitMethod      = "_x.ai/mcp_initialized"
	acpGrokMCPStatusMethod    = "_x.ai/mcp/server_status"
	acpGrokQueueMethod        = "_x.ai/queue/changed"
	jsonMCPServersKey         = "mcpServers"
	jsonPromptKey             = "prompt"
	modelParameter            = "model"
	jsonCommandKey            = "command"
	jsonOutcomeKey            = "outcome"
)

type acpMCPServerSpec struct {
	Name    string      `json:"name"`
	Command string      `json:"command"`
	Args    []string    `json:"args"`
	Env     []acpEnvVar `json:"env"`
}

type acpEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type acpJSONRPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *acpRPCError    `json:"error,omitempty"`
}

type acpRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *acpRPCError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != 0 {
		return fmt.Sprintf("RPC error %d: %s", e.Code, e.Message)
	}
	return e.Message
}

func acpRPCErrorIsAuthRequired(rpcErr *acpRPCError) bool {
	var status struct {
		HTTPStatus     int `json:"http_status"`
		HTTPStatusCode int `json:"httpStatusCode"`
	}
	return rpcErr.Code == acpRPCAuthRequired || (json.Unmarshal(rpcErr.Data, &status) == nil && (status.HTTPStatus == 401 || status.HTTPStatusCode == 401))
}

// acpConfigError identifies configuration failures detected by the ACP adapter.
// Its wrapped ExitError also exposes the exit code to callers of the adapter.
type acpConfigError struct{ *ExitError }

func (e *acpConfigError) Unwrap() error { return e.ExitError }

var errRPCStdoutClosed = errors.New("stdout closed")

type acpIncomingFrame struct {
	msg acpJSONRPCMessage
	err error
}

// session/load replays the source transcript. Keep that history out of the
// child's raw capture while the reader and the protocol loop run concurrently.
type acpForkCapture struct {
	io.Writer
	ready atomic.Bool
}

func (w *acpForkCapture) Write(p []byte) (int, error) {
	if !w.ready.Load() {
		return len(p), nil
	}
	return w.Writer.Write(p)
}

// acpPrompt is one prompt request in the live turn. For a steering prompt,
// answer receives whether the provider took it.
type acpPrompt struct {
	id       int64
	promptID string // names the prompt in Grok's queue
	answer   chan steerReply
}

// report sends the first known outcome. Later ones add nothing.
func (p *acpPrompt) report(reply steerReply) {
	if p.answer != nil {
		p.answer <- reply
		p.answer = nil
	}
}

type acpClient struct {
	replayCheckpoint *string
	stdin            io.WriteCloser
	writeMu          sync.Mutex
	frames           <-chan acpIncomingFrame
	readErr          error // the reader reports an error once, then closes frames
	nextID           int64
	model            string
	provider         string
	cfg              acpLaunchConfig
	root             string
	runID            string
	runDir           string
	consume          func(providerEvent) error
	answer           strings.Builder
	answerTruncated  bool
	sawToolSinceText bool
	executorErr      strings.Builder
	executorErrMsgID string
	deniedTools      []string
	toolCalls        map[string]*list.Element
	toolCallOrder    *list.List
	grokMCPReady     map[string]acpGrokMCPStatus
	grokMCPDone      bool
	grokMCPDoneAt    time.Time
	sessionID        string
	promptActive     bool
	cancelled        bool
	steering         *steerGate
	prompts          []*acpPrompt    // without a response, oldest first; guarded by steering
	nextTurn         *acpPrompt      // confirmed by the first activity after a turn ends
	endedTurn        json.RawMessage // the result before nextTurn, without its recorded usage
	usage            *Usage          // total across answered prompts
}

type acpCachedToolEntry struct {
	id   string
	tool acpPermissionTool
}

type acpGrokMCPStatus struct {
	Status string
	Reason string
}

// runACPDispatch executes one full ACP v1 dispatch invocation over stdin/stdout,
// translating ACP lifecycle, streaming updates, permission callbacks, and token
// usage into Agent Dispatch's providerEvent contract.
func runACPDispatch(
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
	if command.ACP == nil {
		return &acpConfigError{exitError(ExitConfig, "ACP dispatch command missing ACP configuration")}
	}
	if command.RunMode == dispatchModeResume && command.SessionID == "" {
		return &acpConfigError{exitError(ExitConfig, fmt.Sprintf("%s ACP resume requires a provider session ID", command.Provider))}
	}
	frames := make(chan acpIncomingFrame, 64)
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	var capture *acpForkCapture
	if command.Fork != nil && command.Provider == AgentAntigravity {
		capture = &acpForkCapture{Writer: rawWriter}
		rawWriter = capture
	}
	go readACPFrames(stdout, rawWriter, nil, frames, stopReader, readerDone)

	client := &acpClient{
		stdin:         stdin,
		frames:        frames,
		provider:      command.Provider,
		cfg:           *command.ACP,
		root:          root,
		runID:         run.Record.ID,
		runDir:        run.Dir,
		consume:       consume,
		toolCalls:     make(map[string]*list.Element),
		toolCallOrder: list.New(),
		grokMCPReady:  make(map[string]acpGrokMCPStatus),
		steering:      &run.steering,
	}

	defer func() {
		_ = stdin.Close()
		close(stopReader)
	}()

	initResp, err := client.call(acpMethodInitialize, map[string]any{
		"protocolVersion":    acpProtocolVersion,
		"clientCapabilities": map[string]any{},
		jsonClientInfoKey: map[string]any{
			"name":         acpClientName,
			jsonVersionKey: acpClientVersion,
		},
	}, acpHandshakeTimeout)
	if err != nil {
		return fmt.Errorf("%s ACP initialize failed: %w", command.Provider, err)
	}
	var initParsed struct {
		ProtocolVersion *int `json:"protocolVersion"`
		Capabilities    struct {
			Sessions struct {
				Fork *struct{} `json:"fork"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(initResp, &initParsed); err != nil {
		return fmt.Errorf("%s ACP initialize response malformed: %w", command.Provider, err)
	}
	if initParsed.ProtocolVersion == nil {
		return fmt.Errorf("%s ACP initialize response omitted protocolVersion (want %d)", command.Provider, acpProtocolVersion)
	}
	if *initParsed.ProtocolVersion != acpProtocolVersion {
		return fmt.Errorf("%s ACP initialize negotiated unsupported protocolVersion %d (want %d)", command.Provider, *initParsed.ProtocolVersion, acpProtocolVersion)
	}

	if client.cfg.Authenticate {
		if err := client.authenticate(initResp); err != nil {
			return fmt.Errorf("%s ACP authenticate failed: %w", command.Provider, err)
		}
	}

	if command.Fork != nil && command.Provider == AgentAntigravity && initParsed.Capabilities.Sessions.Fork == nil {
		return fmt.Errorf("missing Antigravity ACP session/fork capability")
	}
	sessionID, err := client.openSession(command)
	if err != nil {
		return err
	}
	client.sessionID = sessionID
	if capture != nil {
		if err := client.verifyAntigravityFork(command.Fork.Checkpoint); err != nil {
			return err
		}
		capture.ready.Store(true)
	}

	if err := client.configureSession(command, sessionID); err != nil {
		return err
	}

	if len(client.cfg.SessionMCPServers) > 0 {
		if err := client.verifySessionMCPReady(sessionID); err != nil {
			if !isForcedPipeClose(err, pipesForceClosed) {
				_ = client.emit(providerEvent{Kind: eventFailure, Reason: err.Error()})
			}
			return err
		}
	}

	promptResp, err := client.callPrompt(sessionID, string(prompt))
	if err != nil {
		if !client.cancelled && !isForcedPipeClose(err, pipesForceClosed) {
			_ = client.emit(providerEvent{Kind: eventFailure, Reason: err.Error(), failureKind: failureKindFromError(err)})
		}
		return err
	}

	if err := client.finishPrompt(promptResp); err != nil {
		return err
	}
	return drainACPFrames(stdin, frames, readerDone, command.Provider+" ACP")
}

// drainACPFrames closes stdin to signal clean shutdown and drains frames until
// EOF so trailing read/decode errors are surfaced and readerDone finishes cleanly.
func drainACPFrames(stdin io.Closer, frames <-chan acpIncomingFrame, readerDone <-chan struct{}, name string) error {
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
			return fmt.Errorf("%s stdout did not close within %s after prompt completion", name, providerShutdownGrace)
		}
	}
}

// readACPFrames decodes one message per line. reduceOversized, when set, streams
// a line too long to buffer instead of failing on it.
func readACPFrames(stdout io.Reader, rawWriter io.Writer, reduceOversized func(io.Reader) (acpJSONRPCMessage, error), out chan<- acpIncomingFrame, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	defer close(out)
	send := func(frame acpIncomingFrame) bool {
		select {
		case out <- frame:
			return true
		case <-stop:
			return false
		}
	}
	reader := bufio.NewReaderSize(io.TeeReader(stdout, rawWriter), structuredJSONBufferBytes)
	var lineBuf bytes.Buffer
	for {
		chunk, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			oversized := lineBuf.Len()+len(chunk) > acpMaxFrameBytes
			if oversized && reduceOversized == nil {
				send(acpIncomingFrame{err: fmt.Errorf("ACP JSON-RPC frame exceeded %d byte limit", acpMaxFrameBytes)})
				return
			}
			lineBuf.Write(chunk)
			if !oversized {
				continue
			}
			rest := &structuredJSONLineReader{source: reader}
			msg, reduceErr := reduceOversized(io.MultiReader(&lineBuf, rest))
			if rest.sourceErr != nil {
				reduceErr = rest.sourceErr
			}
			if !send(acpIncomingFrame{msg: msg, err: reduceErr}) || reduceErr != nil || rest.sourceEOF {
				return
			}
			lineBuf = bytes.Buffer{} // Release the large buffer.
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			// A non-EOF read error (such as os.ErrClosed when the runner forcibly
			// closes pipes during shutdown/abandon) truncated any buffered partial
			// frame; surface the read error instead of a spurious JSON decode failure.
			send(acpIncomingFrame{err: err})
			return
		}
		if len(chunk) > 0 {
			payload := chunk
			if err == nil && payload[len(payload)-1] == '\n' {
				payload = payload[:len(payload)-1]
				if len(payload) > 0 && payload[len(payload)-1] == '\r' {
					payload = payload[:len(payload)-1]
				} else if len(payload) == 0 && lineBuf.Len() > 0 && lineBuf.Bytes()[lineBuf.Len()-1] == '\r' {
					lineBuf.Truncate(lineBuf.Len() - 1)
				}
			}
			// A last chunk just over the limit is already in memory, so only a
			// reader that cannot reduce oversized lines rejects it.
			if reduceOversized == nil && lineBuf.Len()+len(payload) > acpMaxFrameBytes {
				send(acpIncomingFrame{err: fmt.Errorf("ACP JSON-RPC frame exceeded %d byte limit", acpMaxFrameBytes)})
				return
			}
			lineBuf.Write(payload)
		}
		if lineBuf.Len() > 0 {
			trimmed := bytes.TrimSpace(lineBuf.Bytes())
			if len(trimmed) > 0 {
				var msg acpJSONRPCMessage
				if unmarshalErr := json.Unmarshal(trimmed, &msg); unmarshalErr != nil {
					send(acpIncomingFrame{err: fmt.Errorf("decode ACP JSON-RPC frame: %w", unmarshalErr)})
					return
				}
				if !send(acpIncomingFrame{msg: msg}) {
					return
				}
			}
			lineBuf.Reset()
		}
		if errors.Is(err, io.EOF) {
			return
		}
	}
}

func (c *acpClient) emit(event providerEvent) error {
	if event.ReceivedAt.IsZero() {
		event.ReceivedAt = time.Now().UTC()
	}
	return c.consume(event)
}

func (c *acpClient) sendMessage(payload any) error {
	_, err := c.writeMessage(payload)
	return err
}

// writeMessage reports how many bytes were written, including on failure.
func (c *acpClient) writeMessage(payload any) (int, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	encoded = append(encoded, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if deadliner, ok := c.stdin.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = deadliner.SetWriteDeadline(time.Now().Add(acpWriteDeadline))
		defer func() { _ = deadliner.SetWriteDeadline(time.Time{}) }()
	}
	written, err := c.stdin.Write(encoded)
	if err != nil && written > 0 {
		_ = c.stdin.Close() // Another message would join the broken line.
	}
	return written, err
}

// sendRequest returns the request's ID and how many bytes were written.
func (c *acpClient) sendRequest(method string, params any) (int64, int, error) {
	c.nextID++
	id := c.nextID
	written, err := c.writeMessage(map[string]any{
		jsonRPCKey:    jsonRPCVersion,
		"id":          id,
		jsonMethodKey: method,
		jsonParamsKey: params,
	})
	return id, written, err
}

func (c *acpClient) sendNotification(method string, params any) error {
	return c.sendMessage(map[string]any{
		jsonRPCKey:    jsonRPCVersion,
		jsonMethodKey: method,
		jsonParamsKey: params,
	})
}

func (c *acpClient) sendResponse(id json.RawMessage, result any) error {
	return c.sendMessage(map[string]any{
		jsonRPCKey: jsonRPCVersion,
		"id":       id,
		"result":   result,
	})
}

func (c *acpClient) sendError(id json.RawMessage, code int, message string) error {
	return c.sendMessage(map[string]any{
		jsonRPCKey: jsonRPCVersion,
		"id":       id,
		jsonErrorKey: map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func (c *acpClient) checkCancelled() bool {
	if c.cancelled {
		return true
	}
	current, err := loadRunRecord(c.root, c.runID)
	if err == nil && current.State == dispatchStateCancelled {
		c.cancelled = true
		if c.sessionID != "" {
			_ = c.sendNotification(acpMethodSessionCancel, map[string]any{jsonSessionIDCamelKey: c.sessionID})
		}
		return true
	}
	return false
}

func (c *acpClient) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	id, _, err := c.sendRequest(method, params)
	if err != nil {
		return nil, err
	}
	return c.awaitResponse("ACP", method, id, timeout, c.dispatchFrame)
}

// ACP and Codex app-server share framing, deadlines, and cancellation, but
// differ in message validation and how they signal turn completion.
func (c *acpClient) awaitResponse(protocol, method string, id int64, timeout time.Duration, dispatch func(acpJSONRPCMessage, int64) (bool, json.RawMessage, error)) (json.RawMessage, error) {
	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	ticker := time.NewTicker(acpCancelPollInterval)
	defer ticker.Stop()

	for {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return nil, fmt.Errorf("%s %w while awaiting %s response", protocol, errRPCStdoutClosed, method)
			}
			if frame.err != nil {
				c.readErr = frame.err
				return nil, frame.err
			}
			if matched, result, err := dispatch(frame.msg, id); matched || err != nil {
				return result, err
			}
		case <-ticker.C:
			if c.checkCancelled() {
				return nil, errors.New("dispatch was cancelled")
			}
		case <-deadline:
			return nil, fmt.Errorf("timed out waiting for %s response after %s", method, timeout)
		}
	}
}

func (c *acpClient) callPrompt(sessionID string, prompt string) (json.RawMessage, error) {
	if c.checkCancelled() {
		return nil, errors.New("dispatch was cancelled")
	}
	// Only publish a fresh session once setup has succeeded. The consumer
	// fences the prompt write and rejects a concurrent cancellation.
	if err := c.emit(providerEvent{Kind: eventSession, SessionID: sessionID}); err != nil {
		return nil, err
	}
	c.promptActive = true
	defer func() { c.promptActive = false }()
	send := func(prompt string) (int, <-chan steerReply, error) {
		params := map[string]any{
			jsonSessionIDCamelKey: sessionID,
			jsonPromptKey: []map[string]any{
				{"type": jsonTextKey, jsonTextKey: prompt},
			},
		}
		sent := &acpPrompt{}
		if c.provider == AgentGrok {
			promptID, err := dispatchcontract.NewUUID()
			if err != nil {
				return 0, nil, err
			}
			sent.promptID = promptID
			params["_meta"] = map[string]any{"promptId": promptID}
		}
		id, written, err := c.sendRequest(acpMethodSessionPrompt, params)
		if err != nil {
			return written, nil, err
		}
		sent.id = id
		if len(c.prompts) > 0 {
			sent.answer = make(chan steerReply, 1)
		}
		c.prompts = append(c.prompts, sent)
		return written, sent.answer, nil
	}
	if _, err := c.steering.start(prompt, send); err != nil {
		return nil, err
	}
	defer func() {
		c.steering.close(true)
		for _, prompt := range c.prompts {
			prompt.report(steerReply{Outcome: steerUnknown, Error: "the turn ended before the provider accepted the prompt"})
		}
	}()
	return c.awaitResponse("ACP", acpMethodSessionPrompt, 0, acpPromptTimeout, c.dispatchFrame)
}

// answerPrompt matches and retires one request under the same lock that
// admits new prompts. Only a final result ends awaitResponse.
func (c *acpClient) answerPrompt(msg acpJSONRPCMessage) (final json.RawMessage, intermediate *dispatchcontract.ACPPromptResult[json.RawMessage], err error) {
	var id int64
	if json.Unmarshal(msg.ID, &id) != nil || id == 0 {
		return nil, nil, nil
	}
	c.steering.mu.Lock()
	defer c.steering.mu.Unlock()
	i := slices.IndexFunc(c.prompts, func(p *acpPrompt) bool { return p.id == id })
	if i < 0 {
		return nil, nil, nil
	}
	p := c.prompts[i]
	if msg.Error != nil {
		if p.answer == nil { // The original prompt, or a correction already taken.
			return nil, nil, msg.Error
		}
		// Never log the provider's message here because it can contain secrets.
		reply := steerReply{Outcome: steerUnknown, Error: fmt.Sprintf("%s answered a steering prompt with RPC error %d", c.provider, msg.Error.Code)}
		appendWorkerLog(c.runDir, "dispatch: "+reply.Error)
		// Other errors can follow work on the prompt, so it is not safe to resend.
		if msg.Error.Code >= acpRPCInvalidParams && msg.Error.Code <= acpRPCInvalidRequest {
			reply.Outcome = steerUnavailable
		}
		c.prompts = slices.Delete(c.prompts, i, i+1)
		if len(c.prompts) == 0 { // The turn before it has ended, so its answer stands.
			if reply.Outcome == steerUnavailable {
				reply.Outcome = steerFinishing
			}
			c.steering.send, c.steering.finished = nil, true
			final = c.endedTurn
		} else if c.nextTurn == p {
			c.nextTurn = c.prompts[0]
		}
		p.report(reply)
		return final, nil, nil
	}
	var resp dispatchcontract.ACPPromptResult[json.RawMessage]
	if err := json.Unmarshal(msg.Result, &resp); err != nil {
		return nil, nil, fmt.Errorf("parse %s ACP session/prompt response: %w", c.provider, err)
	}
	if c.nextTurn == p {
		c.confirmTurn()
	}
	p.report(steerReply{Outcome: steerDelivered})
	c.prompts = slices.Delete(c.prompts, i, i+1)
	// Antigravity answers the newest request. Grok cancels absorbed
	// corrections and leaves the request owning the answer outstanding.
	if len(c.prompts) == 0 || (c.provider == AgentAntigravity && i == len(c.prompts)) {
		c.steering.send, c.steering.finished = nil, true
		return msg.Result, nil, nil
	}
	if c.provider == AgentGrok && resp.StopReason == acpStopReasonCancelled {
		c.sawToolSinceText = true // Separate text before and after the correction.
		return nil, &resp, nil
	}
	c.nextTurn = c.prompts[0]
	c.endedTurn, err = json.Marshal(map[string]string{"stopReason": resp.StopReason})
	// Antigravity ends a prompt while its tool still runs only to take the next one.
	if c.provider == AgentAntigravity && len(c.toolCalls) > 0 {
		c.nextTurn.report(steerReply{Outcome: steerDelivered})
	}
	return nil, &resp, err
}

// confirmTurn hands the answer over to the next turn. Until then, the provider
// can still reject its prompt and leave the previous answer standing.
func (c *acpClient) confirmTurn() {
	if c.nextTurn != nil {
		c.nextTurn.report(steerReply{Outcome: steerDelivered})
		c.nextTurn = nil
		c.answer.Reset()
		c.answerTruncated, c.sawToolSinceText = false, false
	}
}

func (c *acpClient) dispatchFrame(msg acpJSONRPCMessage, pendingID int64) (bool, json.RawMessage, error) {
	if msg.JSONRPC != jsonRPCVersion {
		return false, nil, fmt.Errorf("unexpected ACP JSON-RPC version %q (want %q)", msg.JSONRPC, jsonRPCVersion)
	}
	trimmedID := bytes.TrimSpace(msg.ID)
	hasID := len(trimmedID) > 0
	isNullID := bytes.Equal(trimmedID, []byte("null"))
	if msg.Method != "" && hasID && isNullID {
		return false, nil, fmt.Errorf("malformed ACP JSON-RPC frame: method %q must not have null id", msg.Method)
	}
	// Incoming agent-to-client request (has both method and non-null id).
	if msg.Method != "" && hasID {
		if err := c.handleAgentRequest(msg); err != nil {
			return false, nil, err
		}
		return false, nil, nil
	}
	// Incoming notification (has method, omitted id).
	if msg.Method != "" {
		if err := c.handleNotification(msg); err != nil {
			return false, nil, err
		}
		return false, nil, nil
	}
	if c.promptActive {
		final, intermediate, err := c.answerPrompt(msg)
		if err == nil && intermediate != nil {
			err = c.recordPromptUsage(*intermediate)
		}
		return final != nil, final, err
	}
	// Request IDs start at 1. Zero means nothing is pending.
	if pendingID != 0 && matchRPCID(msg.ID, pendingID) {
		if msg.Error != nil {
			return true, nil, msg.Error
		}
		return true, msg.Result, nil
	}
	return false, nil, nil
}

func matchRPCID(raw json.RawMessage, want int64) bool {
	if len(raw) == 0 {
		return false
	}
	var numeric int64
	return json.Unmarshal(raw, &numeric) == nil && numeric == want
}

var acpNonInteractiveAuthMethods = []string{"cached_token", config.AuthMethodAPIKey, "xai.api_key"}

func (cfg acpLaunchConfig) authMethods(agent string) []string {
	if !cfg.APIKeyAuth {
		return acpNonInteractiveAuthMethods
	}
	switch agent {
	case AgentAntigravity:
		return []string{"gemini-api-key"}
	case AgentGrok:
		return []string{"xai.api_key", config.AuthMethodAPIKey}
	default:
		return nil
	}
}

func (c *acpClient) authConfigError(cause error) error {
	hint := "sign in to the provider CLI or configure non-interactive credentials"
	if c.cfg.APIKeyAuth {
		hint = fmt.Sprintf("verify %s for agents.%s.auth_method = %q", config.AgentAPIKeyEnvVar(c.provider), c.provider, config.AuthMethodAPIKey)
	} else if c.provider == AgentGrok {
		hint = "sign in using `al grok` or configure non-interactive credentials"
	}
	message := fmt.Sprintf("%s. Before dispatching, %s", cause, hint)
	return &acpConfigError{wrapExitError(ExitConfig, message, withFailureKind(cause, FailureKindAuthRequired))}
}

func (c *acpClient) authenticate(initResult json.RawMessage) error {
	var parsed struct {
		AuthMethods []struct {
			ID string `json:"id"`
		} `json:"authMethods"`
	}
	if err := json.Unmarshal(initResult, &parsed); err != nil {
		return fmt.Errorf("parse initialize authMethods: %w", err)
	}
	if len(parsed.AuthMethods) == 0 && !c.cfg.APIKeyAuth {
		return nil
	}
	preferredMethods := c.cfg.authMethods(c.provider)
	methodID := ""
	for _, preferred := range preferredMethods {
		for _, candidate := range parsed.AuthMethods {
			if candidate.ID == preferred {
				methodID = preferred
				break
			}
		}
		if methodID != "" {
			break
		}
	}
	if methodID == "" {
		offered := make([]string, 0, len(parsed.AuthMethods))
		seen := make(map[string]struct{}, len(parsed.AuthMethods))
		for _, candidate := range parsed.AuthMethods {
			id := candidate.ID
			if strings.TrimSpace(id) == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			offered = append(offered, strconv.Quote(id))
		}
		offeredDesc := "none with an id"
		if len(offered) > 0 {
			offeredDesc = strings.Join(offered, ", ")
		}
		return c.authConfigError(fmt.Errorf(
			"not authenticated: no supported non-interactive auth method offered (offered: %s, supported: %s)",
			offeredDesc,
			strings.Join(preferredMethods, ", "),
		))
	}
	_, err := c.call(acpMethodAuthenticate, map[string]any{
		"methodId": methodID,
		"_meta":    map[string]any{"headless": true},
	}, acpHandshakeTimeout)
	var rpcErr *acpRPCError
	if errors.As(err, &rpcErr) && acpRPCErrorIsAuthRequired(rpcErr) {
		return c.authConfigError(fmt.Errorf("authentication method %q rejected: %w", methodID, err))
	}
	return err
}

type acpSessionIdentity struct {
	SessionID string `json:"sessionId"`
	Models    struct {
		Current string `json:"currentModelId"`
	} `json:"models"`
}

func (c *acpClient) sessionServers() []acpMCPServerSpec {
	if c.cfg.MCPServers == nil {
		return []acpMCPServerSpec{}
	}
	return c.cfg.MCPServers
}

func (c *acpClient) verifyAntigravityFork(checkpoint string) error {
	var last string
	c.replayCheckpoint = &last
	defer func() { c.replayCheckpoint = nil }()
	raw, err := c.call("session/load", map[string]any{
		jsonSessionIDCamelKey: c.sessionID, jsonCWDKey: c.cfg.WorkDir, jsonMCPServersKey: c.sessionServers(),
	}, acpHandshakeTimeout)
	if err != nil {
		return fmt.Errorf("load Antigravity fork: %w", err)
	}
	var resp acpSessionIdentity
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("parse Antigravity fork history response: %w", err)
	}
	if resp.SessionID != c.sessionID || last != checkpoint {
		return errors.New("unexpected final message in Antigravity fork")
	}
	return nil
}

func (c *acpClient) openSession(command providerCommand) (string, error) {
	mcpSpecs := c.sessionServers()
	if source := command.Fork; source != nil && command.Provider == AgentGrok {
		index, err := strconv.Atoi(source.Checkpoint)
		if err != nil || index < 0 {
			return "", fmt.Errorf("invalid Grok fork prompt index")
		}
		raw, err := c.call("_x.ai/session/fork", map[string]any{
			"sourceSessionId": source.SessionID, "sourceCwd": c.cfg.WorkDir, "newCwd": c.cfg.WorkDir, "targetPromptIndex": index,
		}, acpHandshakeTimeout)
		if err != nil {
			return "", fmt.Errorf("fork Grok session: %w", err)
		}
		var fork struct {
			ID     string `json:"newSessionId"`
			Parent string `json:"parentSessionId"`
		}
		if err := json.Unmarshal(raw, &fork); err != nil {
			return "", fmt.Errorf("parse Grok fork: %w", err)
		}
		if fork.Parent != source.SessionID || fork.ID == "" || fork.ID == source.SessionID {
			return "", fmt.Errorf("invalid Grok fork identity")
		}
		copied, err := grokPromptIndex(command, c.cfg.WorkDir, fork.ID)
		if err != nil {
			return "", fmt.Errorf("verify Grok fork: %w", err)
		}
		if copied != index {
			return "", fmt.Errorf("copied Grok history ends at prompt %d, expected %d", copied, index)
		}
		command.SessionID = fork.ID
		command.RunMode = dispatchModeResume
	}
	if command.RunMode == dispatchModeResume {
		raw, err := c.call(acpMethodSessionResume, map[string]any{
			jsonSessionIDCamelKey: command.SessionID,
			jsonCWDKey:            c.cfg.WorkDir,
			jsonMCPServersKey:     mcpSpecs,
		}, acpHandshakeTimeout)
		if err != nil {
			return "", fmt.Errorf("%s ACP session/resume failed: %w", command.Provider, err)
		}
		var resp acpSessionIdentity
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &resp); err != nil {
				return "", fmt.Errorf("parse %s ACP session/resume response: %w", command.Provider, err)
			}
		}
		if resp.SessionID != "" && resp.SessionID != command.SessionID {
			return "", exitError(ExitTargetFailure, fmt.Sprintf("%s ACP resume returned a different session ID (%q vs %q)", command.Provider, resp.SessionID, command.SessionID))
		}
		c.model = resp.Models.Current
		return command.SessionID, nil
	}
	method := acpMethodSessionNew
	params := map[string]any{jsonCWDKey: c.cfg.WorkDir, jsonMCPServersKey: mcpSpecs}
	if source := command.Fork; source != nil {
		method = "session/fork"
		params[jsonMCPServersKey] = []acpMCPServerSpec{} // Attach once on session/load.
		params[jsonSessionIDCamelKey] = source.SessionID
		params["_meta"] = map[string]any{"jetbrains": map[string]any{"air": map[string]any{"fork": map[string]any{jsonVersionKey: 1, "messageId": source.Checkpoint}}}}
	}
	raw, err := c.call(method, params, acpHandshakeTimeout)
	if err != nil {
		return "", fmt.Errorf("%s ACP %s failed: %w", command.Provider, method, err)
	}
	var resp acpSessionIdentity
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("parse %s ACP %s response: %w", command.Provider, method, err)
	}
	if command.Fork != nil && strings.TrimSpace(resp.SessionID) == command.Fork.SessionID {
		return "", fmt.Errorf("%s fork reused its parent session", command.Provider)
	}
	if strings.TrimSpace(resp.SessionID) == "" {
		return "", exitError(ExitTargetFailure, fmt.Sprintf("%s ACP %s returned an empty sessionId", command.Provider, method))
	}
	c.model = resp.Models.Current
	return strings.TrimSpace(resp.SessionID), nil
}

func (c *acpClient) configureSession(command providerCommand, sessionID string) error {
	switch command.Provider {
	case AgentAntigravity:
		if command.Model != "" {
			if _, err := c.call(acpMethodSessionSetModel, map[string]any{
				jsonSessionIDCamelKey: sessionID,
				"modelId":             command.Model,
			}, acpConfigRequestTimeout); err != nil {
				return fmt.Errorf("antigravity ACP set model %q failed: %w", command.Model, err)
			}
		}
	case AgentGrok:
		if command.Model != "" {
			if _, err := c.call(acpMethodSessionSetConfig, map[string]any{
				jsonSessionIDCamelKey: sessionID,
				"configId":            modelParameter,
				"value":               command.Model,
			}, acpConfigRequestTimeout); err != nil {
				return fmt.Errorf("grok ACP set model %q failed: %w", command.Model, err)
			}
		}
		if command.Effort != "" {
			if _, err := c.call(acpMethodSessionSetConfig, map[string]any{
				jsonSessionIDCamelKey: sessionID,
				"configId":            "reasoning_effort",
				"value":               command.Effort,
			}, acpConfigRequestTimeout); err != nil {
				return fmt.Errorf("grok ACP set reasoning_effort %q failed: %w", command.Effort, err)
			}
		}
	}
	if command.Model != "" {
		c.model = command.Model
	}
	return nil
}

func (c *acpClient) verifySessionMCPReady(sessionID string) error {
	deadline := time.Now().Add(acpMCPVerifyTimeout)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	const grokMCPDoneGrace = 2 * time.Second

	for {
		if c.provider == AgentGrok {
			if err := c.checkGrokMCPStatusError(); err != nil {
				return err
			}
			// Grok 1.0.25 can emit _x.ai/mcp_initialized immediately before
			// trailing _x.ai/mcp/server_status notifications. Check any
			// already-reported non-ready status after the brief grace window so
			// trailing ready statuses are consumed while dropped servers still fail fast.
			if c.grokMCPDone && time.Since(c.grokMCPDoneAt) >= grokMCPDoneGrace {
				for _, name := range c.cfg.SessionMCPServers {
					status, ok := c.grokMCPReady[name]
					if !ok {
						return fmt.Errorf("grok ACP finished MCP initialization without reporting session MCP server %q ready", name)
					}
					if !strings.EqualFold(status.Status, "ready") {
						return fmt.Errorf("grok session MCP server %q failed to initialize (status=%q reason=%q)", name, status.Status, status.Reason)
					}
				}
			}
		}
		handshakesReady, pending, err := sessionruntime.Root.HandshakesReady(c.runDir, c.cfg.SessionMCPServers, c.cfg.HandshakeNonce)
		if err != nil {
			return err
		}
		grokReady := c.provider != AgentGrok || c.grokSessionMCPAllReady()
		if grokReady && handshakesReady {
			drainedAll, err := c.drainQueuedFrames()
			if err != nil {
				return err
			}
			if c.provider == AgentGrok {
				if err := c.checkGrokMCPStatusError(); err != nil {
					return err
				}
				if !c.grokSessionMCPAllReady() {
					continue
				}
			}
			if !drainedAll {
				if time.Now().After(deadline) {
					return fmt.Errorf("timed out draining queued ACP frames while verifying session MCP readiness for session %s", sessionID)
				}
				if c.checkCancelled() {
					return errors.New("dispatch was cancelled")
				}
				continue
			}
			// Re-verify handshake status and live process ownership after draining
			// queued ACP frames so a server that crashed during drain cannot slip through.
			recheckReady, _, err := sessionruntime.Root.HandshakesReady(c.runDir, c.cfg.SessionMCPServers, c.cfg.HandshakeNonce)
			if err != nil {
				return err
			}
			if !recheckReady {
				continue
			}
			return nil
		}
		if time.Now().After(deadline) {
			if c.provider == AgentGrok && !grokReady {
				return fmt.Errorf("timed out waiting for Grok ACP session %s to initialize session MCP servers (%s)", sessionID, strings.Join(c.cfg.SessionMCPServers, ", "))
			}
			return fmt.Errorf("session MCP servers did not complete startup handshake before inference: %s", strings.Join(pending, ", "))
		}
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return fmt.Errorf("%s ACP stdout closed while initializing session MCP servers", c.provider)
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
}

func (c *acpClient) grokSessionMCPAllReady() bool {
	for _, name := range c.cfg.SessionMCPServers {
		status, ok := c.grokMCPReady[name]
		if !ok || !strings.EqualFold(status.Status, "ready") {
			return false
		}
	}
	return len(c.cfg.SessionMCPServers) > 0
}

func (c *acpClient) checkGrokMCPStatusError() error {
	for _, name := range c.cfg.SessionMCPServers {
		status, ok := c.grokMCPReady[name]
		if !ok {
			continue
		}
		switch strings.ToLower(status.Status) {
		case "failed", "error", "disconnected":
			return fmt.Errorf("grok session MCP server %q failed to start (status=%q reason=%q)", name, status.Status, status.Reason)
		}
	}
	return nil
}

func (c *acpClient) drainQueuedFrames() (bool, error) {
	budget := cap(c.frames)
	if budget <= 0 {
		budget = 64
	}
	for range budget {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return false, fmt.Errorf("%s ACP stdout closed while initializing session MCP servers", c.provider)
			}
			if frame.err != nil {
				return false, frame.err
			}
			if _, _, err := c.dispatchFrame(frame.msg, 0); err != nil {
				return false, err
			}
		default:
			return true, nil
		}
	}
	return len(c.frames) == 0, nil
}

func (c *acpClient) handleNotification(msg acpJSONRPCMessage) error {
	switch msg.Method {
	case acpGrokMCPInitMethod:
		c.grokMCPDone = true
		c.grokMCPDoneAt = time.Now()
		return c.emit(providerEvent{Kind: eventProgress, Activity: "mcp_initialized"})
	case acpGrokMCPStatusMethod:
		var status struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(msg.Params, &status); err == nil && status.Name != "" {
			c.grokMCPReady[status.Name] = acpGrokMCPStatus{Status: status.Status, Reason: status.Reason}
		}
		if err := c.emit(providerEvent{Kind: eventProgress, Activity: "mcp_server_status"}); err != nil {
			return err
		}
		return c.checkGrokMCPStatusError()
	case acpGrokQueueMethod:
		if c.provider != AgentGrok || !c.promptActive {
			return nil
		}
		// Grok lists every prompt here at once. Its response can wait for a tool.
		var queue struct {
			Entries []struct {
				ID string `json:"id"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(msg.Params, &queue); err != nil {
			return c.emit(providerEvent{Kind: eventProgress, Activity: invalidStructuredEvent, Reason: "malformed Grok prompt queue: " + err.Error()})
		}
		c.steering.mu.Lock()
		defer c.steering.mu.Unlock()
		for _, entry := range queue.Entries {
			for _, sent := range c.prompts {
				if sent.promptID == entry.ID {
					sent.report(steerReply{Outcome: steerDelivered})
				}
			}
		}
		return nil
	case acpMethodSessionUpdate:
		return c.handleSessionUpdate(msg.Params)
	default:
		return nil
	}
}

func (c *acpClient) handleSessionUpdate(raw json.RawMessage) error {
	var envelope struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string          `json:"sessionUpdate"`
			MessageID     string          `json:"messageId"`
			ToolCallID    string          `json:"toolCallId"`
			Status        string          `json:"status"`
			Name          string          `json:"name"`
			Kind          string          `json:"kind"`
			Title         string          `json:"title"`
			Args          map[string]any  `json:"args"`
			RawInput      map[string]any  `json:"rawInput"`
			Content       json.RawMessage `json:"content"`
		} `json:"update"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return c.emit(providerEvent{Kind: eventProgress, Activity: invalidStructuredEvent, Reason: err.Error()})
	}
	if envelope.SessionID != "" && c.sessionID != "" && envelope.SessionID != c.sessionID {
		return nil
	}
	if c.replayCheckpoint != nil {
		if envelope.SessionID != c.sessionID {
			return errors.New("missing Antigravity history session identity")
		}
		if envelope.Update.SessionUpdate == "agent_message_chunk" {
			*c.replayCheckpoint = envelope.Update.MessageID
		} else if antigravityEndsCheckpoint(envelope.Update.SessionUpdate) {
			*c.replayCheckpoint = ""
		}
		return nil
	}
	// A live turn must lose its checkpoint on the updates that replay rejects.
	var checkpoint *string
	if c.provider == AgentAntigravity && antigravityEndsCheckpoint(envelope.Update.SessionUpdate) {
		checkpoint = new("")
	}
	switch envelope.Update.SessionUpdate {
	case "agent_message_chunk":
		c.confirmTurn()
		var content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if len(envelope.Update.Content) > 0 && json.Unmarshal(envelope.Update.Content, &content) != nil {
			return c.emit(providerEvent{Kind: eventProgress, Activity: invalidStructuredEvent, Reason: "malformed agent_message_chunk content"})
		}
		if c.promptActive && content.Type == jsonTextKey && content.Text != "" {
			if c.provider == AgentAntigravity && strings.HasPrefix(strings.TrimPrefix(content.Text, "\n"), antigravityExecutorErrorPrefix) {
				c.executorErr.Reset()
				appendRetainedText(&c.executorErr, content.Text)
				c.executorErrMsgID = envelope.Update.MessageID
				return c.emit(providerEvent{Kind: eventProgress, Activity: "agent_executor_error", Reason: strings.TrimSpace(c.executorErr.String())})
			}
			if c.provider == AgentAntigravity && c.executorErr.Len() > 0 && c.executorErrMsgID != "" && envelope.Update.MessageID == c.executorErrMsgID {
				appendRetainedText(&c.executorErr, content.Text)
				return nil
			}
			c.executorErr.Reset()
			c.executorErrMsgID = ""
			if !c.answerTruncated {
				if c.sawToolSinceText && c.answer.Len() > 0 {
					if appendRetainedText(&c.answer, "\n\n") {
						c.answerTruncated = true
					}
				}
				c.sawToolSinceText = false
				if !c.answerTruncated && appendRetainedText(&c.answer, content.Text) {
					c.answerTruncated = true
				}
			}
			event := providerEvent{Kind: eventProgress, Activity: textDeltaActivity}
			if c.provider == AgentAntigravity {
				event.checkpoint = new(envelope.Update.MessageID)
			}
			return c.emit(event)
		}
		return nil
	case "agent_thought_chunk":
		c.confirmTurn()
		return c.emit(providerEvent{Kind: eventProgress, Activity: thoughtActivity, checkpoint: checkpoint})
	case "tool_call", "tool_call_update":
		c.confirmTurn()
		if id := envelope.Update.ToolCallID; id != "" {
			switch strings.ToLower(strings.TrimSpace(envelope.Update.Status)) {
			case "completed", "failed", "cancelled", "canceled":
				c.evictToolCall(id)
			default:
				c.cacheToolCall(id, trimACPPermissionToolForCache(acpPermissionTool{
					ToolCallID: id,
					Name:       envelope.Update.Name,
					Kind:       envelope.Update.Kind,
					Title:      envelope.Update.Title,
					Args:       envelope.Update.Args,
					RawInput:   envelope.Update.RawInput,
				}))
			}
		}
		c.executorErr.Reset()
		c.executorErrMsgID = ""
		if c.promptActive && c.answer.Len() > 0 {
			c.sawToolSinceText = true
		}
		return c.emit(providerEvent{Kind: eventProgress, Activity: envelope.Update.SessionUpdate, checkpoint: checkpoint})
	case "":
		return nil
	default:
		return c.emit(providerEvent{Kind: eventProgress, Activity: envelope.Update.SessionUpdate, checkpoint: checkpoint})
	}
}

// antigravityEndsCheckpoint reports the updates after which an earlier answer
// message is no longer the end of the history.
func antigravityEndsCheckpoint(update string) bool {
	return update == "user_message_chunk" || update == "agent_thought_chunk" || update == "tool_call"
}

func (c *acpClient) lookupCachedToolCall(id string) (acpPermissionTool, bool) {
	if c.toolCalls == nil {
		return acpPermissionTool{}, false
	}
	elem, ok := c.toolCalls[id]
	if !ok {
		return acpPermissionTool{}, false
	}
	entry, ok := elem.Value.(*acpCachedToolEntry)
	if !ok || entry == nil {
		return acpPermissionTool{}, false
	}
	return entry.tool, true
}

func (c *acpClient) evictToolCall(id string) {
	if c.toolCalls == nil {
		return
	}
	if elem, ok := c.toolCalls[id]; ok {
		delete(c.toolCalls, id)
		if c.toolCallOrder != nil {
			c.toolCallOrder.Remove(elem)
		}
	}
}

func (c *acpClient) cacheToolCall(id string, incoming acpPermissionTool) {
	if c.toolCalls == nil {
		c.toolCalls = make(map[string]*list.Element)
	}
	if c.toolCallOrder == nil {
		c.toolCallOrder = list.New()
	}
	if elem, exists := c.toolCalls[id]; exists {
		if entry, ok := elem.Value.(*acpCachedToolEntry); ok && entry != nil {
			entry.tool = mergeACPToolCallUpdate(entry.tool, incoming)
			c.toolCallOrder.MoveToBack(elem)
			return
		}
	}
	for len(c.toolCalls) >= acpMaxCachedToolCalls {
		front := c.toolCallOrder.Front()
		if front == nil {
			break
		}
		c.toolCallOrder.Remove(front)
		if entry, ok := front.Value.(*acpCachedToolEntry); ok && entry != nil {
			delete(c.toolCalls, entry.id)
		}
	}
	elem := c.toolCallOrder.PushBack(&acpCachedToolEntry{id: id, tool: incoming})
	c.toolCalls[id] = elem
}

func appendRetainedText(builder *strings.Builder, chunk string) bool {
	return appendRetainedTextLimit(builder, chunk, maxRetainedAnswerBytes)
}

func appendRetainedTextLimit(builder *strings.Builder, chunk string, limit int) bool {
	if builder == nil || chunk == "" {
		return false
	}
	remaining := limit - builder.Len()
	if remaining <= 0 {
		return true
	}
	truncated := false
	if len(chunk) > remaining {
		truncated = true
		cut := remaining
		for cut > 0 && !utf8.RuneStart(chunk[cut]) {
			cut--
		}
		chunk = chunk[:cut]
	}
	builder.WriteString(chunk)
	return truncated
}

// recordPromptUsage adds one answered prompt's usage to the turn's total.
func (c *acpClient) recordPromptUsage(resp dispatchcontract.ACPPromptResult[json.RawMessage]) error {
	// Antigravity reports usage on the result and Grok under _meta.
	rawUsage := resp.Usage
	if len(rawUsage) == 0 {
		rawUsage = resp.Meta.Usage
	}
	if len(rawUsage) == 0 {
		return nil
	}
	var reported pricing.ACPUsage
	if err := json.Unmarshal(rawUsage, &reported); err != nil {
		appendWorkerLog(c.runDir, "dispatch: invalid "+c.provider+" ACP prompt usage: "+err.Error())
	} else if usage := streamUsage(c.provider, c.model, reported.StreamUsage(c.provider), reported.ReportedCost()); usage != nil {
		c.usage = addUsage(c.usage, usage)
		return c.emit(providerEvent{Kind: eventProgress, Activity: jsonUsageKey, Usage: c.usage})
	}
	return nil
}

func (c *acpClient) finishPrompt(raw json.RawMessage) error {
	var resp dispatchcontract.ACPPromptResult[json.RawMessage]
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("parse %s ACP session/prompt response: %w", c.provider, err)
	}
	// Record usage before validating the stop reason, because a failed turn
	// still has usage.
	if err := c.recordPromptUsage(resp); err != nil {
		return err
	}
	if msg := strings.TrimSpace(c.executorErr.String()); msg != "" {
		err := errors.New(msg)
		_ = c.emit(providerEvent{Kind: eventFailure, Reason: err.Error()})
		return err
	}
	if resp.StopReason == "" {
		return fmt.Errorf("%s ACP session/prompt response omitted stopReason", c.provider)
	}
	if resp.StopReason != acpStopReasonEndTurn {
		if c.provider != AgentGrok || !grok.IsSuccessfulStopReason(resp.StopReason) {
			return fmt.Errorf("%s terminated with abnormal stop reason %q", c.provider, resp.StopReason)
		}
	}
	if len(c.deniedTools) > 0 {
		return fmt.Errorf("%s denied tool call(s) (%s), so the dispatch could not do the requested work; check approvals.mode and .agent-layer/commands.allow before dispatching again", c.provider, strings.Join(c.deniedTools, ", "))
	}
	answer := c.answer.String()
	if c.answerTruncated {
		answer += truncatedAnswerNotice
	}
	if answer == "" {
		return fmt.Errorf("%s ACP terminal result did not contain a final answer", c.provider)
	}
	if err := c.emit(providerEvent{Kind: eventAnswer, Answer: answer}); err != nil {
		return err
	}
	return c.emit(providerEvent{Kind: eventComplete})
}

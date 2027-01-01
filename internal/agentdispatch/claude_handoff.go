package agentdispatch

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"
	"time"
)

const (
	claudeMCPStatus      = "mcp_status"
	claudeUserEventType  = "user"
	claudeSuccessSubtype = "success"

	claudeWaitingForTasks = "claude_waiting_for_background_tasks"
	claudeWaitingForExit  = "claude_waiting_for_exit"
)

// claudeHandoff consumes startup replies before the stdout capture sees them.
// These replies can contain account details and MCP credentials. Other events
// (including hooks and errors) stream through to the usual parser.
//
// It sets no startup deadline. Claude answers only after its startup hooks
// finish, and it reports an unresponsive MCP server as failed by itself.
type claudeHandoff struct {
	acpClient
	execution *providerExecution
	records   *bufio.Reader
	prompt    []byte
	unread    []byte // aliases the buffer of records
	partial   bool   // unread ends partway through a line
	request   string // one request at a time, empty after handoff
	awaiting  string
	// completionHeld delays completion of a steered run until Claude exits.
	completionHeld bool
}

func (e *providerExecution) startClaudeHandoff(prompt []byte) (*claudeHandoff, error) {
	h := &claudeHandoff{
		acpClient: acpClient{stdin: e.pipes.acpWrite, consume: e.consumeProviderEvent},
		execution: e, records: bufio.NewReaderSize(e.pipes.stdout, structuredJSONBufferBytes), prompt: prompt,
	}
	return h, h.requestControl(acpMethodInitialize, "Claude to initialize")
}

func (h *claudeHandoff) requestControl(subtype, awaiting string) error {
	h.request, h.awaiting = subtype, awaiting
	return claudeInputError(h.sendMessage(map[string]any{
		jsonTypeKey: "control_request", "request_id": subtype, "request": map[string]string{"subtype": subtype},
	}))
}

func (h *claudeHandoff) Read(p []byte) (int, error) {
	for len(h.unread) == 0 {
		if h.request == "" {
			return h.records.Read(p)
		}
		chunk, err := h.records.ReadSlice('\n')
		// Claude writes the type first, so the first chunk of a line has it.
		if !h.partial && bytes.Contains(chunk, []byte(`"control_response"`)) {
			if err := h.readReply(chunk, err); err != nil {
				return 0, err
			}
			continue
		}
		if len(chunk) == 0 {
			return 0, h.startupReadError(err)
		}
		h.unread, h.partial = chunk, err != nil
	}
	n := copy(p, h.unread)
	h.unread = h.unread[n:]
	return n, nil
}

// readReply collects the rest of a control reply and handles it.
func (h *claudeHandoff) readReply(chunk []byte, err error) error {
	line := bytes.Clone(chunk)
	for errors.Is(err, bufio.ErrBufferFull) {
		if len(line) > acpMaxFrameBytes {
			return h.fail(fmt.Sprintf("Claude's reply to %q exceeded the %d byte limit", h.request, acpMaxFrameBytes))
		}
		chunk, err = h.records.ReadSlice('\n')
		line = append(line, chunk...)
	}
	if err != nil {
		// Never authorize handoff on an unterminated reply, even if valid JSON.
		return h.startupReadError(err)
	}
	return h.handleReply(line)
}

func (h *claudeHandoff) startupReadError(err error) error {
	if errors.Is(err, io.EOF) {
		// Keep the process exit status as the primary error.
		reason := fmt.Sprintf("Claude closed its output while dispatch waited for %s; the prompt was not sent", h.awaiting)
		if emitErr := h.emit(providerEvent{Kind: eventProgress, Activity: "claude_startup_ended", Reason: reason}); emitErr != nil {
			return emitErr
		}
	}
	return err
}

func (h *claudeHandoff) handleReply(line []byte) error {
	var reply struct {
		Response struct {
			RequestID      string `json:"request_id"`
			Subtype, Error string
			Response       struct{ MCPServers []claudeMCPServerStatus }
		}
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return h.fail(fmt.Sprintf("Claude sent an unreadable reply to %q: %v", h.request, err))
	}
	response := reply.Response
	if response.RequestID != h.request {
		return nil
	}
	if response.Subtype != claudeSuccessSubtype {
		return h.fail(fmt.Sprintf("Claude rejected the startup request %q (%s); install a Claude Code version that supports it", h.request, response.Error))
	}
	pending := h.execution.command.SessionMCPServers
	if h.request == claudeMCPStatus {
		var failure string
		pending, failure = checkClaudeSessionMCP(pending, response.Response.MCPServers, true)
		if failure != "" {
			return h.fail(failure)
		}
	}
	if len(pending) == 0 {
		return h.sendPrompt()
	}
	if h.request == claudeMCPStatus {
		time.Sleep(100 * time.Millisecond)
	}
	return h.requestControl(claudeMCPStatus, "session MCP servers "+strings.Join(pending, ", "))
}

func (h *claudeHandoff) sendPrompt() error {
	// No reply can match this, so a repeated one cannot hand off again.
	h.request, h.awaiting = "prompt", "Claude to accept the prompt"
	written := 0
	// Durably revoke non-delivery before writing any prompt bytes.
	err := h.emit(providerEvent{Kind: eventHandoff})
	if err == nil {
		written, err = h.writeUser(string(h.prompt))
		err = claudeInputError(err)
	}
	if written == 0 {
		_ = h.stdin.Close()
		// This restores the proof even if saving the handoff failed or
		// cancellation won the run revision.
		h.execution.run.Record.PromptDelivery = promptNotDelivered
		return err
	}
	h.request = ""
	h.execution.run.steering.open(func(prompt string) (int, <-chan steerReply, error) {
		written, err := h.writeUser(prompt)
		return written, nil, err // Claude does not answer prompts.
	})
	return err
}

func (h *claudeHandoff) writeUser(prompt string) (int, error) {
	return h.writeMessage(map[string]any{
		jsonTypeKey: claudeUserEventType, jsonMessageKey: map[string]string{"role": claudeUserEventType, jsonContentKey: prompt},
	})
}

// consumeEvent closes Claude's input at the first result, because Claude waits
// for more messages while its input is open. A steering prompt that missed the
// turn then runs as another one, so a steered run completes only at exit.
func (h *claudeHandoff) consumeEvent(event providerEvent) error {
	if event.Kind == eventComplete || event.Kind == eventFailure || event.Activity == claudeWaitingForTasks {
		// A run waiting for background tasks can still be stopped and continued.
		steered := h.execution.run.steering.close(event.Activity != claudeWaitingForTasks)
		_ = h.stdin.Close()
		if steered && event.Kind == eventComplete {
			h.completionHeld = true
			event.Kind, event.Activity = eventProgress, claudeWaitingForExit
		}
	}
	return h.execution.consumeProviderEvent(event)
}

func (h *claudeHandoff) fail(reason string) error {
	return h.emit(providerEvent{Kind: eventFailure, Reason: reason})
}

// Let Claude's output and exit status explain a closed input.
func claudeInputError(err error) error {
	if err != nil && !errors.Is(err, syscall.EPIPE) {
		return fmt.Errorf("write Claude input: %w", err)
	}
	return nil
}

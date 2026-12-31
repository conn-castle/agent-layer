package agentdispatch

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	claudeStartupTimeout = 2 * time.Minute
	claudeMCPStatus      = "mcp_status"
	claudeControlReply   = "control_response"
	claudeUserEventType  = "user"
	claudeSuccessSubtype = "success"
)

// claudeHandoff consumes startup replies before the stdout capture sees them.
// These replies can contain account details and MCP credentials. Other events
// (including hooks and errors) pass through to the usual stream parser.
type claudeHandoff struct {
	acpClient
	execution *providerExecution
	records   *bufio.Reader
	prompt    []byte
	unread    []byte
	request   string // one request at a time, empty after handoff
	awaiting  string
}

func (e *providerExecution) startClaudeHandoff(prompt []byte) (*claudeHandoff, error) {
	if err := e.pipes.stdout.SetReadDeadline(time.Now().Add(claudeStartupTimeout)); err != nil {
		return nil, fmt.Errorf("bound Claude startup: %w", err)
	}
	h := &claudeHandoff{
		acpClient: acpClient{stdin: e.pipes.acpWrite, consume: e.consumeProviderEvent},
		execution: e, records: bufio.NewReader(e.pipes.stdout), prompt: prompt,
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
		line, err := h.records.ReadBytes('\n')
		control := bytes.Contains(line, []byte(claudeControlReply))
		if err != nil && (len(line) == 0 || control) {
			return 0, h.startupReadError(err)
		}
		if !control {
			h.unread = line
			break
		}
		if err := h.handleReply(line); err != nil {
			return 0, err
		}
	}
	n := copy(p, h.unread)
	h.unread = h.unread[n:]
	return n, nil
}

func (h *claudeHandoff) startupReadError(err error) error {
	// Never authorize handoff on an unterminated reply, even if valid JSON.
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return h.emit(providerEvent{Kind: eventFailure, Reason: fmt.Sprintf("Claude did not finish starting within %s while dispatch waited for %s; the prompt was not sent", claudeStartupTimeout, h.awaiting)})
	}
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
		Type     string
		Response struct {
			RequestID      string `json:"request_id"`
			Subtype, Error string
			Response       struct{ MCPServers []claudeMCPServerStatus }
		}
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return h.emit(providerEvent{Kind: eventFailure, Reason: fmt.Sprintf("Claude sent an unreadable reply to %q: %v", h.request, err)})
	}
	if reply.Type != claudeControlReply {
		h.unread = line
		return nil
	}
	response := reply.Response
	if response.RequestID != h.request {
		return nil
	}
	if response.Subtype != claudeSuccessSubtype {
		return h.emit(providerEvent{Kind: eventFailure, Reason: fmt.Sprintf("Claude rejected the startup request %q (%s); install a Claude Code version that supports it", h.request, response.Error)})
	}
	pending := h.execution.command.SessionMCPServers
	if h.request == claudeMCPStatus {
		var failure string
		pending, failure = checkClaudeSessionMCP(pending, response.Response.MCPServers, true)
		if failure != "" {
			return h.emit(providerEvent{Kind: eventFailure, Reason: failure})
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
	// Durably revoke non-delivery before writing any prompt bytes.
	if err := h.emit(providerEvent{Kind: eventHandoff}); err != nil {
		return err
	}
	n, err := h.writeMessage(map[string]any{
		jsonTypeKey: claudeUserEventType, jsonMessageKey: map[string]string{"role": claudeUserEventType, jsonContentKey: string(h.prompt)},
	})
	_ = h.stdin.Close()
	if n == 0 {
		// Only a zero-byte write restores proof, even if cancellation won
		// the run revision. Keep the startup deadline while draining output.
		h.awaiting = "Claude to accept the prompt"
		h.execution.run.Record.PromptDelivery = promptNotDelivered
	} else {
		h.request = ""
		if deadlineErr := h.execution.pipes.stdout.SetReadDeadline(time.Time{}); deadlineErr != nil {
			return fmt.Errorf("end Claude startup: %w", deadlineErr)
		}
	}
	return claudeInputError(err)
}

// Let Claude's output and exit status explain a closed input.
func claudeInputError(err error) error {
	if err != nil && !errors.Is(err, syscall.EPIPE) {
		return fmt.Errorf("write Claude input: %w", err)
	}
	return nil
}

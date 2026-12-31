package agentdispatch

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// Claude itself fails a hung MCP server after 30 seconds by default. The
	// margin lets a loaded host report that instead of this coarser timeout.
	claudeStartupTimeout  = 2 * time.Minute
	claudeMCPPollInterval = 100 * time.Millisecond

	claudeControlRequestType  = "control_request"
	claudeControlResponseType = "control_response"
	claudeControlMCPStatus    = "mcp_status"
	claudeMCPConnected        = "connected"
	claudeMCPPending          = "pending"
)

// claudeHandoff withholds the prompt until Claude has started. Claude answers
// control requests on stream-json input before it receives a user message, so
// a failed startup proves that the prompt was never delivered.
//
// It reads as Claude's output without the replies to its own requests. Those
// list account details and the credentials of every configured MCP server,
// which must not reach the run's captures.
type claudeHandoff struct {
	e       *providerExecution
	input   *acpClient
	records *bufio.Reader
	prompt  []byte
	unread  []byte   // rest of the record being passed through
	request string   // startup request awaiting its reply; empty after handoff
	pending []string // session MCP servers that are still starting
}

type claudeControlReply struct {
	Type     string `json:"type"`
	Response struct {
		RequestID string `json:"request_id"`
		Subtype   string `json:"subtype"`
		Error     string `json:"error"`
		Response  struct {
			MCPServers []claudeMCPServerStatus `json:"mcpServers"`
		} `json:"response"`
	} `json:"response"`
}

func (e *providerExecution) startClaudeHandoff(prompt []byte) (*claudeHandoff, error) {
	if err := e.pipes.stdout.SetReadDeadline(time.Now().Add(claudeStartupTimeout)); err != nil {
		return nil, fmt.Errorf("bound Claude startup: %w", err)
	}
	h := &claudeHandoff{e: e, input: &acpClient{stdin: e.pipes.acpWrite}, records: bufio.NewReader(e.pipes.stdout), prompt: prompt}
	return h, h.sendRequest(acpMethodInitialize)
}

func (h *claudeHandoff) Read(p []byte) (int, error) {
	for len(h.unread) == 0 {
		if h.request == "" {
			return h.records.Read(p)
		}
		record, err := h.records.ReadBytes('\n')
		if len(record) == 0 {
			return 0, h.startupReadError(err)
		}
		if err := h.handleRecord(record); err != nil {
			return 0, err
		}
	}
	n := copy(p, h.unread)
	h.unread = h.unread[n:]
	return n, nil
}

func (h *claudeHandoff) startupReadError(err error) error {
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		awaiting := fmt.Sprintf("a reply to its %q request", h.request)
		if len(h.pending) > 0 {
			awaiting = "session MCP servers " + strings.Join(h.pending, ", ")
		}
		return h.fail(fmt.Sprintf("Claude did not finish starting within %s while waiting for %s; the prompt was not sent", claudeStartupTimeout, awaiting))
	case errors.Is(err, io.EOF):
		// Claude's exit status stays the primary error. This adds the context.
		reason := fmt.Sprintf("Claude closed its output before replying to the startup request %q; the prompt was not sent", h.request)
		if consumeErr := h.emit(providerEvent{Kind: eventProgress, Activity: "claude_startup_ended", Reason: reason}); consumeErr != nil {
			return consumeErr
		}
	}
	return err
}

// handleRecord consumes a reply to a startup request and passes on any other
// record, such as a startup hook or an error result.
func (h *claudeHandoff) handleRecord(record []byte) error {
	// Match before decoding so that a truncated reply is not passed on either.
	if !bytes.Contains(record, []byte(strconv.Quote(claudeControlResponseType))) {
		h.unread = record
		return nil
	}
	var reply claudeControlReply
	if err := json.Unmarshal(record, &reply); err != nil {
		return h.fail(fmt.Sprintf("Claude sent an unreadable reply to the startup request %q: %v", h.request, err))
	}
	if reply.Type != claudeControlResponseType {
		h.unread = record
		return nil
	}
	if reply.Response.RequestID != h.request {
		return nil
	}
	if reply.Response.Subtype != claudeSuccessSubtype {
		return h.fail(fmt.Sprintf("Claude rejected the startup request %q (%s); install a Claude Code version that supports it", h.request, reply.Response.Error))
	}
	required := h.e.command.SessionMCPServers
	if len(required) == 0 {
		return h.sendPrompt()
	}
	if h.request == claudeControlMCPStatus {
		var failure string
		if h.pending, failure = checkClaudeSessionMCP(required, reply.Response.Response.MCPServers); failure != "" {
			return h.fail(failure)
		}
		if len(h.pending) == 0 {
			return h.sendPrompt()
		}
		time.Sleep(claudeMCPPollInterval)
	}
	return h.sendRequest(claudeControlMCPStatus)
}

// checkClaudeSessionMCP returns the required servers that are still starting,
// or why one cannot be used. A missing server can still appear while Claude
// reports any server as pending.
func checkClaudeSessionMCP(required []string, servers []claudeMCPServerStatus) (pending []string, failure string) {
	isPending := func(s claudeMCPServerStatus) bool { return s.Status == claudeMCPPending }
	anyPending := slices.ContainsFunc(servers, isPending)
	for _, name := range required {
		i := slices.IndexFunc(servers, func(s claudeMCPServerStatus) bool { return s.Name == name })
		if (i < 0 && anyPending) || (i >= 0 && isPending(servers[i])) {
			pending = append(pending, name)
		} else if failure := claudeSessionMCPFailure(name, servers); failure != "" {
			return nil, failure
		}
	}
	return pending, ""
}

// sendRequest reuses the subtype as the request ID because only one startup
// request is ever outstanding.
func (h *claudeHandoff) sendRequest(subtype string) error {
	h.request = subtype
	return h.send(map[string]any{
		jsonTypeKey: claudeControlRequestType, "request_id": subtype, "request": map[string]string{"subtype": subtype},
	})
}

// sendPrompt delivers the only user message, then closes the input so that
// Claude exits after the turn.
func (h *claudeHandoff) sendPrompt() error {
	// This write durably revokes non-delivery before any prompt byte can
	// escape. It refuses a cancelled or fenced run.
	if err := h.emit(providerEvent{Kind: eventHandoff}); err != nil {
		return err
	}
	h.request = ""
	if err := h.e.pipes.stdout.SetReadDeadline(time.Time{}); err != nil {
		return fmt.Errorf("end Claude startup: %w", err)
	}
	defer h.close()
	return h.send(map[string]any{
		jsonTypeKey: claudeUserEventType, jsonMessageKey: map[string]string{"role": claudeUserEventType, jsonContentKey: string(h.prompt)},
	})
}

func (h *claudeHandoff) send(message any) error {
	err := h.input.sendMessage(message)
	if err == nil || errors.Is(err, syscall.EPIPE) {
		// An exited Claude explains itself through its output and exit status.
		return nil
	}
	return fmt.Errorf("write Claude input: %w", err)
}

func (h *claudeHandoff) close() { _ = h.e.pipes.acpWrite.Close() }

func (h *claudeHandoff) emit(event providerEvent) error {
	event.ReceivedAt = time.Now().UTC()
	return h.e.consumeProviderEvent(event)
}

func (h *claudeHandoff) fail(reason string) error {
	return h.emit(providerEvent{Kind: eventFailure, Reason: reason})
}

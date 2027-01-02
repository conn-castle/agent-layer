package agentdispatch

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

const (
	museLogActivity = "muse_session_log"
	// Longer than acpCancelPollInterval, so each wait also checks for cancellation.
	museLogPollInterval = 500 * time.Millisecond
)

// museLog is the session's log, which Muse writes before it reports an event.
// Muse 1.3.0 cuts long answers in its events, and stops reporting a session at
// all after one command prints several megabytes. The log has both.
type museLog struct {
	path      string
	start     int64 // where this invocation begins
	next      int64
	following bool              // Muse no longer reports the session
	replaying bool              // catching up with what Muse had reported
	turn      string            // the last one to start
	signedOut bool              // what the running turn failed on
	queued    map[string]string // steering prompts: queue entry to command ID
}

type museLogRecord struct {
	Type        string      `json:"payload_type"`
	Sequence    json.Number `json:"sequence"`
	CausationID string      `json:"causation_id"`
	Payload     struct {
		Kind     string `json:"kind"`
		RunID    string `json:"run_id"`
		SourceID string `json:"source_run_record_id"`
		Record   struct {
			ActionID string `json:"pending_action_id"`
			ToolName string `json:"tool_name"`
		} `json:"record"`
		Event struct {
			Kind       string `json:"kind"`
			TaskID     string `json:"task_id"`
			TaskKind   string `json:"task_kind"`
			ItemID     string `json:"item_id"`
			MessageID  string `json:"message_id"`
			Text       string `json:"text"`
			Terminal   string `json:"terminal"`
			Reason     string `json:"reason"`
			ErrorClass string `json:"error_class"`
			Model      string `json:"model"`
			Usage      struct {
				InputTokens     *int `json:"input_tokens"`
				OutputTokens    *int `json:"output_tokens"`
				CachedTokens    *int `json:"cached_tokens"`
				ReasoningTokens *int `json:"reasoning_tokens"`
			} `json:"usage"`
		} `json:"event"`
	} `json:"payload"`
}

// readMuseLog passes consume each complete record from offset on until it is
// done, and returns where the next one will start.
func readMuseLog(path string, offset int64, consume func(museLogRecord) (done bool, err error)) (int64, error) {
	file, err := os.Open(path) // #nosec G304 -- Muse names the log of its own session.
	if err != nil {
		return offset, err
	}
	defer func() { _ = file.Close() }()
	source := bufio.NewReaderSize(file, structuredJSONBufferBytes)
	if offset > 0 {
		// Start after a line break, in case the offset fell inside a record.
		if _, err := file.Seek(offset-1, io.SeekStart); err != nil {
			return offset, err
		}
		if _, err := io.Copy(io.Discard, &structuredJSONLineReader{source: source}); err != nil {
			return offset, err
		}
	}
	parser := newSelectiveJSONReader()
	for {
		line := &structuredJSONLineReader{source: source}
		parser.reset(line)
		parsed, parseErr := parser.next()
		if err := errors.Join(parser.discard(), line.sourceErr); err != nil {
			return offset, err
		}
		if line.sourceEOF {
			return offset, nil // Muse is still writing this record.
		}
		end, err := file.Seek(0, io.SeekCurrent)
		if err != nil {
			return offset, err
		}
		offset = end - int64(source.Buffered())
		var record museLogRecord
		raw, err := json.Marshal(parsed.Fields)
		if err == nil {
			err = json.Unmarshal(raw, &record)
		}
		if err := errors.Join(parseErr, err); err != nil {
			return offset, fmt.Errorf("decode a Muse session log record: %w", err)
		}
		if done, err := consume(record); done || err != nil {
			return offset, err
		}
	}
}

// loggedAnswer reads the whole text of a message that Muse cut in its event.
func (c *museClient) loggedAnswer(id string) (string, error) {
	var text strings.Builder
	cut := false
	_, err := readMuseLog(c.log.path, c.log.start, func(record museLogRecord) (bool, error) {
		event := record.Payload.Event
		if event.Kind != "assistant_message_committed" || event.MessageID != id {
			return false, nil
		}
		cut = appendRetainedText(&text, event.Text)
		return true, nil
	})
	switch {
	case err != nil:
		return "", fmt.Errorf("read the full answer from the Muse session log: %w", err)
	case text.Len() == 0:
		return "", errors.New("the Muse session log does not have the full answer")
	case cut:
		return text.String() + truncatedAnswerNotice, nil
	}
	return text.String(), nil
}

// followLog replaces what Muse reported with what its log says from the start
// of this invocation to the same point. From then on await reads the log.
func (c *museClient) followLog() error {
	if c.log.path == "" {
		return errMuseViewLost
	}
	c.log.following, c.log.next = true, c.log.start
	if c.commandID == "" {
		return nil
	}
	c.steering.pause() // Steering reads turnID.
	known, current, ended := c.turnID != "", cmp.Or(c.turnID, c.commandID), c.turnDone
	reached := func() bool { return c.turnID == current && c.turnDone == ended }
	c.turnID, c.turnDone = "", true
	c.usage, c.running = museRootUsage{}, make(map[string]struct{})
	c.log.replaying = true
	err := c.readLog(reached)
	c.log.replaying = false
	switch {
	case err != nil:
		return err
	case reached():
		if !c.turnDone {
			c.steering.open(c.sendSteer)
		}
	case known:
		return errMuseViewLost
	default:
		c.turnID, c.turnDone = "", false // startTurn is waiting for this turn.
	}
	return nil
}

// readLog handles new records until done. Like a notification, one record can
// change what the client does next, so it must not read past that one.
func (c *museClient) readLog(done func() bool) error {
	from := c.log.next
	next, err := readMuseLog(c.log.path, from, func(record museLogRecord) (bool, error) {
		err := c.handleLogRecord(record)
		return done(), err
	})
	c.log.next = next
	if err != nil || next == from {
		return err
	}
	return c.emit(providerEvent{Kind: eventProgress, Activity: museLogActivity, Usage: c.usage.total()})
}

// handleLogRecord gives a record the effect of the notification it replaces.
func (c *museClient) handleLogRecord(record museLogRecord) error {
	run, event := record.Payload.RunID, record.Payload.Event
	switch record.Type {
	case "approval_wait.effect.started":
		return museApprovalError(record.Payload.Record.ActionID, record.Payload.Record.ToolName)
	case "runtime.session":
	default:
		return nil
	}
	switch record.Payload.Kind + "/" + event.Kind {
	case "run/started":
		// A turn that turn/start began has the ID of that command.
		if !c.turnStarted(run, run) {
			return nil
		}
		c.log.turn, c.log.signedOut = run, false
		return c.announceTurn("", record.Sequence.String())
	case "run/model_completed":
		c.addUsage(run, event.Model, pricing.StreamUsage{
			InputTokens: event.Usage.InputTokens, OutputTokens: event.Usage.OutputTokens,
			CacheReadInputTokens: event.Usage.CachedTokens, ReasoningTokens: event.Usage.ReasoningTokens,
		})
	case "run/assistant_message_committed":
		c.recordItem(museItem{ID: event.MessageID, Kind: museItemMessage, TurnID: run, Text: event.Text}, true)
	case "task/proposed":
		// The other tasks are model calls and Muse's own reminders.
		switch kind, _, _ := strings.Cut(event.TaskKind, "."); kind {
		case "tool", museItemWorkflow, museItemSubagent:
			c.recordItem(museItem{ID: event.TaskID, Kind: museItemTool, TurnID: run}, false)
		}
	case "task/completed", "task/failed", "task/cancelled", "task/rejected":
		if _, running := c.running[event.TaskID]; running {
			c.recordItem(museItem{ID: event.TaskID, Kind: museItemTool, TurnID: run}, true)
		}
	case "run/inbox_item_queued":
		c.log.queued[record.Payload.SourceID] = record.CausationID
	case "run/inbox_item_drained":
		c.absorbed[c.log.queued[event.ItemID]] = struct{}{}
	case "run/user_input_prompt_requested":
		return errors.New("muse dispatch is waiting for human input")
	case "run/run_fatal_error_classified":
		c.log.signedOut = run == c.turnID && event.ErrorClass == FailureKindAuthRequired
	case "run/terminal":
		if run == c.turnID {
			c.endTurn(event.Terminal, event.Reason, c.log.signedOut)
		}
	}
	return nil
}

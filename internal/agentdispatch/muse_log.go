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
	following bool              // Muse stopped reporting the session, or skipped events
	replaying bool              // catching up with what Muse had reported
	signedOut bool              // what the running turn failed on
	queued    map[string]string // steering prompts: queue entry to command ID
}

// readMuseLog passes consume each complete record from offset on until it is
// done, and returns where the next one will start.
func readMuseLog(path string, offset int64, consume func(map[string]any) (done bool, err error)) (int64, error) {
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
		if parseErr != nil {
			return offset, fmt.Errorf("decode a Muse session log record: %w", parseErr)
		}
		if done, err := consume(parsed.Fields); done || err != nil {
			return offset, err
		}
	}
}

// loggedAnswer uses the same bounded text the structured event reader retains.
func (c *museClient) loggedAnswer(id string) (string, error) {
	var text string
	_, err := readMuseLog(c.log.path, c.log.start, func(record map[string]any) (bool, error) {
		payload, _ := mapValue(record, jsonPayloadKey)
		event, _ := mapValue(payload, jsonEventKey)
		if event[jsonKindKey] != "assistant_message_committed" || event["message_id"] != id {
			return false, nil
		}
		text = firstString(event, jsonTextKey)
		return true, nil
	})
	if err != nil {
		return "", fmt.Errorf("read the full answer from the Muse session log: %w", err)
	}
	if text == "" {
		return "", errors.New("the Muse session log does not have the full answer")
	}
	return text, nil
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
	c.rootRuns = nil
	clear(c.usageByRun)
	clear(c.running)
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
	next, err := readMuseLog(c.log.path, from, func(record map[string]any) (bool, error) {
		err := c.handleLogRecord(record)
		return done(), err
	})
	c.log.next = next
	if err != nil || next == from {
		return err
	}
	return c.emit(providerEvent{Kind: eventProgress, Activity: museLogActivity, Usage: c.usage()})
}

// handleLogRecord gives a record the effect of the notification it replaces.
func (c *museClient) handleLogRecord(record map[string]any) error {
	payload, _ := mapValue(record, jsonPayloadKey)
	switch record["payload_type"] {
	case "approval_wait.effect.started":
		request, _ := mapValue(payload, "record")
		return museApprovalError(firstString(request, "pending_action_id"), firstString(request, "tool_name"))
	case "runtime.session":
	default:
		return nil
	}
	run := firstString(payload, "run_id")
	event, _ := mapValue(payload, jsonEventKey)
	task := firstString(event, jsonTaskIDKey)
	switch firstString(payload, jsonKindKey) + "/" + firstString(event, jsonKindKey) {
	case "run/started":
		// A turn that turn/start began has the ID of that command.
		sequence, _ := record["sequence"].(json.Number)
		return c.turnStarted(run, run, "", sequence.String())
	case "run/model_completed":
		usage, _ := mapValue(event, jsonUsageKey)
		c.addUsage(run, firstString(event, modelParameter), museTokens(usage))
	case "run/assistant_message_committed":
		c.recordItem(museItem{Kind: museItemMessage, TurnID: run, Text: firstString(event, jsonTextKey)}, true)
	case "task/proposed":
		// The other tasks are model calls and Muse's own reminders.
		switch kind, _, _ := strings.Cut(firstString(event, "task_kind"), "."); kind {
		case "tool", museItemWorkflow, museItemSubagent:
			c.recordItem(museItem{ID: task, Kind: museItemTool, TurnID: run}, false)
		}
	case "task/completed", "task/failed", "task/cancelled", "task/rejected":
		if c.running[task] {
			c.recordItem(museItem{ID: task, Kind: museItemTool, TurnID: run}, true)
		}
	case "run/inbox_item_queued":
		c.log.queued[firstString(payload, "source_run_record_id")] = firstString(record, "causation_id")
	case "run/inbox_item_drained":
		c.absorbed[c.log.queued[firstString(event, "item_id")]] = true
	case "run/user_input_prompt_requested":
		return errors.New("muse dispatch is waiting for human input")
	case "run/run_fatal_error_classified":
		if run == c.turnID {
			c.log.signedOut = event["error_class"] == FailureKindAuthRequired
		}
	case "run/terminal":
		if run == c.turnID {
			c.endTurn(firstString(event, "terminal"), firstString(event, jsonReasonKey), c.log.signedOut)
		}
	}
	return nil
}

package dispatchcontract

import (
	"bufio"
	"encoding/json"
	"io"
	"os"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

// Codex rollout JSONL event and message type markers.
const (
	CodexEventSessionMeta  = "session_meta"
	CodexEventTurnContext  = "turn_context"
	CodexEventMsg          = "event_msg"
	CodexEventResponseItem = "response_item"
	CodexMsgTokenCount     = "token_count"
	CodexMsgTaskStarted    = "task_started"
	CodexMsgTaskComplete   = "task_complete"
)

// ACPStopReasonEndTurn is the normal terminal stopReason in an ACP prompt result.
const ACPStopReasonEndTurn = "end_turn"

// CodexRolloutEvent is one decoded JSONL record from a Codex session rollout.
type CodexRolloutEvent struct {
	Type    string              `json:"type"`
	Payload CodexRolloutPayload `json:"payload"`
}

// CodexRolloutPayload holds the fields read from a Codex rollout event payload.
type CodexRolloutPayload struct {
	ID     string                   `json:"id"`
	Source any                      `json:"source"`
	TurnID string                   `json:"turn_id"`
	Model  string                   `json:"model"`
	Type   string                   `json:"type"`
	Name   string                   `json:"name"`
	Item   json.RawMessage          `json:"item"`
	Info   *pricing.CodexTokenCount `json:"info"`
}

// TokenCount returns the token_count payload when event is a token_count
// event_msg. Info may be nil on rate-limit-only snapshots.
func (e CodexRolloutEvent) TokenCount() (*pricing.CodexTokenCount, bool) {
	if e.Type != CodexEventMsg || e.Payload.Type != CodexMsgTokenCount {
		return nil, false
	}
	return e.Payload.Info, true
}

// CheckpointUpdate returns the updated turn checkpoint when event is a
// task_started (empty checkpoint) or task_complete (turn ID) event_msg.
func (e CodexRolloutEvent) CheckpointUpdate() (string, bool) {
	if e.Type != CodexEventMsg {
		return "", false
	}
	switch e.Payload.Type {
	case CodexMsgTaskStarted:
		return "", true
	case CodexMsgTaskComplete:
		return e.Payload.TurnID, true
	default:
		return "", false
	}
}

// SubagentParent reports whether a session_meta event identifies a native Codex
// subagent thread and returns its parent thread ID when present.
func (e CodexRolloutEvent) SubagentParent() (bool, string) {
	if e.Type != CodexEventSessionMeta {
		return false, ""
	}
	source, _ := e.Payload.Source.(map[string]any)
	subagent, ok := source["subagent"].(map[string]any)
	if !ok {
		return false, ""
	}
	rawSpawn, hasSpawn := subagent["thread_spawn"]
	if !hasSpawn {
		return false, ""
	}
	if spawn, ok := rawSpawn.(map[string]any); ok {
		if parentID, ok := spawn["parent_thread_id"].(string); ok {
			return true, parentID
		}
	}
	return true, ""
}

// ScanCodexRolloutFile reads Codex rollout JSONL records from path starting at
// offset, tracking the active turn_context model and invoking onEvent for each
// decoded record. When onDecodeError is non-nil, malformed lines are passed to
// it and scanning aborts if it returns a non-nil error; when nil, malformed
// lines are skipped. It returns the file size read up to.
func ScanCodexRolloutFile(
	path string,
	offset int64,
	onDecodeError func(line []byte, err error) error,
	onEvent func(model string, event CodexRolloutEvent) error,
) (int64, error) {
	file, err := os.Open(path) // #nosec G304 -- path is validated by caller under a provider sessions or attempt stage directory.
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if offset < 0 {
		offset = 0
	}
	if offset > size {
		offset = size
	}
	if err := scanCodexRollout(io.NewSectionReader(file, offset, size-offset), onDecodeError, onEvent); err != nil {
		return size, err
	}
	return size, nil
}

func scanCodexRollout(
	reader io.Reader,
	onDecodeError func(line []byte, err error) error,
	onEvent func(model string, event CodexRolloutEvent) error,
) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	model := ""
	for scanner.Scan() {
		line := scanner.Bytes()
		var event CodexRolloutEvent
		if err := json.Unmarshal(line, &event); err != nil {
			if onDecodeError != nil {
				if handleErr := onDecodeError(line, err); handleErr != nil {
					return handleErr
				}
			}
			continue
		}
		if event.Type == CodexEventTurnContext {
			model = event.Payload.Model
		}
		if onEvent != nil {
			if err := onEvent(model, event); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

// ACPPromptResult holds the shared fields of an ACP session/prompt JSON-RPC
// result payload inspected by both agentdispatch and benchmark normalization.
type ACPPromptResult struct {
	SessionID  string          `json:"sessionId"`
	StopReason string          `json:"stopReason"`
	Usage      json.RawMessage `json:"usage"`
	Meta       struct {
		SessionID string          `json:"sessionId"`
		Usage     json.RawMessage `json:"usage"`
	} `json:"_meta"`
}

// ParseDirectUsage decodes result.usage when present and falls back to
// result._meta.usage only when result.usage is omitted. This preserves live
// agentdispatch ACP prompt handling where a present direct usage payload takes
// precedence over _meta.usage.
func (r ACPPromptResult) ParseDirectUsage() (pricing.ACPUsage, bool, error) {
	raw := r.Usage
	if len(raw) == 0 {
		raw = r.Meta.Usage
	}
	return decodeACPUsage(raw)
}

// ParseMetaPreferredUsage decodes both result._meta.usage and result.usage,
// returning _meta.usage whenever it provides inputTokens and falling back to
// result.usage otherwise. This preserves benchmark cost attribution where
// provider-billed metadata (such as Grok costUsdTicks) takes precedence.
func (r ACPPromptResult) ParseMetaPreferredUsage() (pricing.ACPUsage, bool, error) {
	meta, hasMeta, err := decodeACPUsage(r.Meta.Usage)
	if err != nil {
		return pricing.ACPUsage{}, true, err
	}
	direct, hasDirect, err := decodeACPUsage(r.Usage)
	if err != nil {
		return pricing.ACPUsage{}, true, err
	}
	if hasMeta && meta.InputTokens != nil {
		return meta, true, nil
	}
	if hasDirect && direct.InputTokens != nil {
		return direct, true, nil
	}
	return pricing.ACPUsage{}, false, nil
}

func decodeACPUsage(raw json.RawMessage) (pricing.ACPUsage, bool, error) {
	if len(raw) == 0 {
		return pricing.ACPUsage{}, false, nil
	}
	var usage pricing.ACPUsage
	if err := json.Unmarshal(raw, &usage); err != nil {
		return pricing.ACPUsage{}, true, err
	}
	return usage, true, nil
}

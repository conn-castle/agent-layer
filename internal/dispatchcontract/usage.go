package dispatchcontract

import (
	"bufio"
	"encoding/json"
	"io"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

// CodexEvent is one record in a Codex session rollout.
type CodexEvent struct {
	Type    string `json:"type"`
	Payload struct {
		ID     string                   `json:"id"`
		Source any                      `json:"source"`
		TurnID string                   `json:"turn_id"`
		Model  string                   `json:"model"`
		Type   string                   `json:"type"`
		Name   string                   `json:"name"`
		Item   json.RawMessage          `json:"item"`
		Info   *pricing.CodexTokenCount `json:"info"`
	} `json:"payload"`
}

// TokenCount excludes unrelated messages and rate-limit-only snapshots.
func (e CodexEvent) TokenCount() *pricing.CodexTokenCount {
	if e.Type == "event_msg" && e.Payload.Type == "token_count" {
		return e.Payload.Info
	}
	return nil
}

// CodexScanner tracks the active model across rollout events.
type CodexScanner struct {
	*bufio.Scanner
	Model string
}

// NewCodexScanner scans rollout JSONL from the current reader position.
func NewCodexScanner(r io.Reader) *CodexScanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64*1024), 16*1024*1024)
	return &CodexScanner{Scanner: s}
}

// Event decodes the current line. Callers decide which interrupted appends
// they can tolerate when estimating usage or reconstructing billed costs.
func (s *CodexScanner) Event() (CodexEvent, error) {
	var event CodexEvent
	err := json.Unmarshal(s.Bytes(), &event)
	if err == nil && event.Type == "turn_context" {
		s.Model = event.Payload.Model
	}
	return event, err
}

// ACPStopReasonEndTurn identifies a successfully completed ACP turn.
const ACPStopReasonEndTurn = "end_turn"

// ACPPromptResult shares the usage locations and stop reason. Live dispatch
// defers decoding usage to tolerate malformed telemetry, while billing decodes
// both payloads strictly, including historical Antigravity counters.
type ACPPromptResult[Usage any] struct {
	SessionID  string `json:"sessionId"`
	StopReason string `json:"stopReason"`
	Usage      Usage  `json:"usage"`
	Meta       struct {
		SessionID string `json:"sessionId"`
		Usage     Usage  `json:"usage"`
	} `json:"_meta"`
}

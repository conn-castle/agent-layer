package dispatchcontract

import (
	"bufio"
	"encoding/json"
	"io"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

// CodexEvent is the shared rollout record decoded during Codex usage scans.
type CodexEvent struct {
	Type    string `json:"type"`
	Payload struct {
		TurnID string                   `json:"turn_id"`
		Model  string                   `json:"model"`
		Type   string                   `json:"type"`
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

// ACPPromptResult holds the stop reason and usage locations shared by live ACP
// dispatch and benchmark billing. Live dispatch uses json.RawMessage to
// tolerate malformed telemetry; billing uses pricing.ACPUsage.
type ACPPromptResult[Usage any] struct {
	StopReason string `json:"stopReason"`
	Usage      Usage  `json:"usage"`
	Meta       struct {
		Usage Usage `json:"usage"`
	} `json:"_meta"`
}

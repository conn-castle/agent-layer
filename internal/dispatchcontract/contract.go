// Package dispatchcontract defines the contracts shared between Agent Dispatch,
// its subpackages, and benchmark tooling without linking benchmark code into
// cmd/al.
package dispatchcontract

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Dispatch run lifecycle states persisted in RunRecord JSON files.
const (
	StateReserved    = "reserved"
	StatePending     = "pending"
	StateStarting    = "starting"
	StateRunning     = "running"
	StateCompleted   = "completed"
	StateFailed      = "failed"
	StateCancelled   = "cancelled"
	StateInterrupted = "interrupted"
)

// Dispatch run launch modes persisted in RunRecord JSON files.
const (
	ModeFresh  = "fresh"
	ModeResume = "resume"
	ModeFork   = "fork"
)

// TerminalReasonCancelledByCaller is the terminal_reason recorded when an
// active dispatch is explicitly cancelled by its caller.
const TerminalReasonCancelledByCaller = "cancelled by caller"

// Target is one exact Agent Dispatch execution identity shared on the
// benchmark-to-dispatch wire contract.
type Target struct {
	Agent           string `toml:"agent" json:"agent"`
	Model           string `toml:"model" json:"model"`
	ReasoningEffort string `toml:"reasoning_effort" json:"reasoning_effort"`
}

// Complete reports whether every identifying field of target is non-empty and
// free of leading or trailing whitespace.
func (t Target) Complete() bool {
	return trimmedNonEmpty(t.Agent) &&
		trimmedNonEmpty(t.Model) &&
		trimmedNonEmpty(t.ReasoningEffort)
}

func trimmedNonEmpty(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}

// ParseTargets decodes the AL_BENCHMARK_DISPATCH_TARGETS array exported by the gate.
func ParseTargets(raw string) ([]Target, error) {
	var targets []Target
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &targets) != nil || len(targets) == 0 {
		return nil, errors.New("benchmark dispatch target policy must be a non-empty JSON array")
	}
	for i := range targets {
		target := &targets[i]
		target.Agent = strings.TrimSpace(target.Agent)
		target.Model = strings.TrimSpace(target.Model)
		target.ReasoningEffort = strings.TrimSpace(target.ReasoningEffort)
		if !target.Complete() {
			return nil, errors.New("benchmark dispatch target policy contains an incomplete target")
		}
	}
	return targets, nil
}

// RunEvidence is the stable subset of a dispatch RunRecord JSON file shared
// between agentdispatch persistence and external evidence readers.
type RunEvidence struct {
	ID                string `json:"id"`
	Agent             string `json:"agent"`
	Model             string `json:"model,omitempty"`
	ReasoningEffort   string `json:"reasoning_effort,omitempty"`
	Role              string `json:"role,omitempty"`
	Mode              string `json:"mode"`
	State             string `json:"state"`
	ProviderSessionID string `json:"provider_session_id,omitempty"`
	ParentRunID       string `json:"parent_run_id,omitempty"`
	TerminalReason    string `json:"terminal_reason,omitempty"`
}

// Target returns the execution identity recorded for the run.
func (r RunEvidence) Target() Target {
	return Target{Agent: r.Agent, Model: r.Model, ReasoningEffort: r.ReasoningEffort}
}

// NewUUID returns a random version 4 UUID in the form ValidateUUID accepts.
func NewUUID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return formatUUID(buf, 4), nil
}

// NewUUIDv7 returns a version 7 UUID, which starts with the current time in
// milliseconds. Muse requires this version for its session and command IDs.
func NewUUIDv7() (string, error) {
	buf := binary.BigEndian.AppendUint64(nil, uint64(time.Now().UnixMilli())<<16) // #nosec G115 -- the clock is past 1970.
	buf = append(buf, make([]byte, 8)...)
	if _, err := rand.Read(buf[6:]); err != nil {
		return "", err
	}
	return formatUUID(buf, 7), nil
}

func formatUUID(buf []byte, version byte) string {
	buf[6] = (buf[6] & 0x0f) | version<<4
	buf[8] = (buf[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(buf)
	return fmt.Sprintf("%s-%s-%s-%s-%s", encoded[:8], encoded[8:12], encoded[12:16], encoded[16:20], encoded[20:])
}

// ValidateUUID requires the canonical lowercase form used by dispatch
// identifiers, which also name files.
func ValidateUUID(value string) error {
	if len(value) != 36 {
		return errors.New("invalid UUID length")
	}
	for index, r := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			if r != '-' {
				return errors.New("invalid UUID separator")
			}
			continue
		}
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return errors.New("invalid UUID character")
		}
	}
	return nil
}

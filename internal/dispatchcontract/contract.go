// Package dispatchcontract defines the shared wire contracts between Agent
// Dispatch and benchmark tooling without linking benchmark code into cmd/al.
package dispatchcontract

import (
	"encoding/json"
	"errors"
	"strings"
)

// EnvBenchmarkDispatchTargets carries the JSON-encoded target policy exported
// by the benchmark dispatch gate into al.
const EnvBenchmarkDispatchTargets = "AL_BENCHMARK_DISPATCH_TARGETS"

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

// Complete reports whether every identifying field of target is non-empty.
func (t Target) Complete() bool {
	return strings.TrimSpace(t.Agent) != "" &&
		strings.TrimSpace(t.Model) != "" &&
		strings.TrimSpace(t.ReasoningEffort) != ""
}

// Constraints is the JSON document written for al_dispatch_gate.py to export
// into EnvBenchmarkDispatchTargets.
type Constraints struct {
	Targets []Target `json:"targets"`
}

// ParseTargets decodes and validates a JSON array of benchmark dispatch targets
// from EnvBenchmarkDispatchTargets, trimming whitespace from each field.
func ParseTargets(raw string) ([]Target, error) {
	encoded := strings.TrimSpace(raw)
	var targets []Target
	if encoded == "" || json.Unmarshal([]byte(encoded), &targets) != nil || len(targets) == 0 {
		return nil, errors.New("benchmark dispatch target policy must be a non-empty JSON array")
	}
	for i := range targets {
		targets[i] = Target{
			Agent:           strings.TrimSpace(targets[i].Agent),
			Model:           strings.TrimSpace(targets[i].Model),
			ReasoningEffort: strings.TrimSpace(targets[i].ReasoningEffort),
		}
		if !targets[i].Complete() {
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

// IsCompleted reports whether the dispatch invocation reached StateCompleted.
func (r RunEvidence) IsCompleted() bool {
	return r.State == StateCompleted
}

// IsFreshTopLevel reports whether the dispatch invocation is a fresh root-level
// run without a parent invocation.
func (r RunEvidence) IsFreshTopLevel() bool {
	return r.Mode == ModeFresh && r.ParentRunID == ""
}

// IsCallerCancelled reports whether the dispatch invocation was explicitly
// cancelled by its caller.
func (r RunEvidence) IsCallerCancelled() bool {
	return r.State == StateCancelled && r.TerminalReason == TerminalReasonCancelledByCaller
}

// MatchesTarget reports whether the dispatch invocation ran with target's exact
// agent, model, and reasoning effort.
func (r RunEvidence) MatchesTarget(target Target) bool {
	return r.Agent == target.Agent &&
		r.Model == target.Model &&
		r.ReasoningEffort == target.ReasoningEffort
}

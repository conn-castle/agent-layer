package agentdispatch

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/internal/sessionruntime"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

const (
	promptNotDelivered = "not_delivered"
	promptDelivered    = "delivered"
)

func (r RunRecord) beforeLaunch() bool {
	return usesLaunchIntentProtocol(r) && !r.ProviderLaunchIntent && r.PID == 0 &&
		r.ProcessGroupID == 0 && r.ProcessStartIdentity == ""
}

func (r RunRecord) preExecutionProviderRejection() bool {
	return r.Agent == AgentClaude &&
		r.Mode == dispatchModeFresh &&
		r.State == dispatchStateFailed &&
		r.RecoveryState == recoveryRetrySafe &&
		r.ProviderLaunchIntent &&
		r.ProviderSessionID == ""
}

func (r RunRecord) promptDelivery() string {
	if r.State == dispatchStateCompleted || r.PromptDelivery == promptDelivered {
		return promptDelivered
	}
	// A live worker may still hand off the prompt. Only advertise
	// non-delivery once submission is fenced and termination is proven.
	if !r.TerminationConfirmed || !terminalDispatchState(r.State) {
		return statusUnknown
	}
	// Never let a stale negative override evidence of a turn.
	if r.LastOutputAt != nil || r.MuseRootID != "" || !usesLaunchIntentProtocol(r) {
		return statusUnknown
	}
	// Legacy records have no prompt fence. Only the old explicit safe-retry
	// classification with corroborating launch proof survives that omission.
	if r.PromptDelivery == "" && r.RecoveryState == recoveryRetrySafe &&
		r.TerminationProof == terminationProofPrelaunchNoIntent && r.beforeLaunch() {
		return promptNotDelivered
	}
	if r.PromptDelivery == promptNotDelivered && (r.beforeLaunch() ||
		(r.ProviderLaunchIntent && (r.usesPromptFence() || r.usesForkHost())) ||
		r.preExecutionProviderRejection()) {
		return promptNotDelivered
	}
	return statusUnknown
}

// Codex isolatedDynamicTools threads are ephemeral: no rollout is persisted,
// so a turn can never be resumed.
func (r RunRecord) isEphemeralIsolatedCodex() bool {
	return r.Agent == AgentCodex && r.Sandbox == SandboxIsolated
}

// usesPromptFence reports providers that record their session and submit the
// prompt under one fence, so an unrecorded session means no prompt was sent.
func (r RunRecord) usesPromptFence() bool {
	return usesACP(r.Agent) || r.isEphemeralIsolatedCodex()
}

// Only the durable mapping still bound to this invocation can corroborate
// a missing ID. Never borrow identity from a later conversation or turn.
func (r RunRecord) mappedSessionID(root string) string {
	s, err := loadSession(root, r.Name)
	if err != nil || s.RunID != r.ID || (s.ActiveRunID != "" && s.ActiveRunID != r.ID) || s.Agent != r.Agent || s.State != sessionStateDurable {
		return ""
	}
	return s.ProviderSessionID
}

func (r RunRecord) confirmedSessionID(root string) string {
	if r.NotResumable || r.isEphemeralIsolatedCodex() || r.freshRetryAllowed() {
		return ""
	}
	if r.ProviderSessionID != "" {
		return r.ProviderSessionID
	}
	// Older resumes inherited the mapping without copying its ID. Legacy
	// fresh mappings held unconfirmed IDs and never qualify.
	legacy := r.PromptDelivery == "" && (r.Mode == dispatchModeResume || r.State == dispatchStateCompleted)
	// A direct provider's worker can stop after publishing a validated
	// session but before recording it.
	unrecorded := r.PromptDelivery == statusUnknown && r.ProviderLaunchIntent && !r.usesPromptFence()
	if legacy || unrecorded {
		return r.mappedSessionID(root)
	}
	return ""
}

func (r RunRecord) freshRetryAllowed() bool {
	return r.Mode == dispatchModeFresh && r.promptDelivery() == promptNotDelivered
}

func publicResult(root string, record RunRecord) Result {
	state := record.State
	if state == dispatchStateInterrupted {
		state = dispatchStateFailed
	}
	result := Result{
		Handle:                 record.Name,
		InvocationID:           record.ID,
		State:                  state,
		Error:                  strings.TrimSpace(record.TerminalReason),
		FailureKind:            record.FailureKind,
		LastActivityAt:         record.LastActivityAt,
		LastOutputAt:           record.LastOutputAt,
		TerminationConfirmed:   record.TerminationConfirmed,
		TerminationConfirmedAt: record.TerminationConfirmedAt,
		Usage:                  record.invocationUsage(),

		PromptDelivery:            record.promptDelivery(),
		ResumableSessionConfirmed: record.confirmedSessionID(root) != "",
	}
	if record.Fork != nil {
		result.ForkedFrom = &record.Fork.ForkOrigin
	}
	if record.State == dispatchStateReserved {
		result.ReservationExpiresAt = record.ReservationExpiresAt
	}
	return result
}

func boolPtr(value bool) *bool { return &value }

func usesLaunchIntentProtocol(record RunRecord) bool {
	return record.LaunchProtocol == launchProtocolIntentBeforeStart
}

func submittersGone(record RunRecord) bool {
	if record.SupervisorPID != 0 && !ownedprocess.ProvenDead(record.SupervisorPID, record.SupervisorStartIdentity) {
		return false
	}
	if record.LauncherPID != 0 && !ownedprocess.ProvenDead(record.LauncherPID, record.LauncherStartIdentity) {
		return false
	}
	return true
}

func observeTermination(record RunRecord) (confirmed bool, observation string, proof string) {
	if record.TerminationConfirmed {
		return true, record.TerminationObservation, record.TerminationProof
	}
	if record.PID != 0 || record.ProcessGroupID != 0 || record.ProcessStartIdentity != "" {
		if record.ProcessStartIdentity == "" || record.PID <= 0 || record.ProcessGroupID <= 0 {
			return false, terminationObservationIncompleteID, ""
		}
		switch {
		case record.processGroup().Reused():
			proof = terminationProofGroupReused
		case ownedprocess.GroupDead(record.ProcessGroupID):
			// The provider can leave its original group. Group death alone
			// cannot establish that the owned provider process stopped.
			if !ownedprocess.ProvenDead(record.PID, record.ProcessStartIdentity) {
				return false, terminationObservationProviderLive, ""
			}
			proof = terminationProofGroupDead
		default:
			return false, terminationObservationGroupLive, ""
		}
		if usesLaunchIntentProtocol(record) {
			if !record.LaunchFenced {
				return false, terminationObservationUnconfirmed, ""
			}
			return true, "", proof
		}
		if !submittersGone(record) {
			return false, terminationObservationUnconfirmed, ""
		}
		return true, "", proof
	}
	if !usesLaunchIntentProtocol(record) {
		return false, terminationObservationUnconfirmed, ""
	}
	if record.ProviderLaunchIntent {
		return false, terminationObservationUncertainLaunch, ""
	}
	if !record.LaunchFenced {
		return false, terminationObservationUnconfirmed, ""
	}
	return true, "", terminationProofPrelaunchNoIntent
}

func observeTerminationInDir(dir string, record RunRecord) (confirmed bool, observation string, proof string) {
	return observeTerminationInDirEnv(dir, nil, record)
}

func observeTerminationInDirEnv(dir string, env []string, record RunRecord) (confirmed bool, observation string, proof string) {
	if record.TerminationConfirmed {
		return true, record.TerminationObservation, record.TerminationProof
	}
	confirmed, observation, proof = observeTermination(record)
	if confirmed && dir != "" && !sessionruntime.Root.Stopped(dir, true) {
		return false, terminationObservationGroupLive, ""
	}
	if confirmed && isolatedContainerTracked(record) && isolatedRunContainers(env, record).VerifyAbsent() != nil {
		return false, terminationObservationContainerLive, ""
	}
	return confirmed, observation, proof
}

func applyLaunchFence(record *RunRecord) {
	record.LaunchFenced = true
}

func applyTerminationObservation(record *RunRecord, observation string, attemptErr error) {
	if observation != "" {
		record.TerminationObservation = observation
	}
	if attemptErr != nil {
		record.TerminationAttemptError = attemptErr.Error()
	}
}

func applyTerminationConfirmationInDir(dir string, record *RunRecord, now time.Time) bool {
	return applyTerminationConfirmationInDirEnv(dir, nil, record, now)
}

func applyTerminationConfirmationInDirEnv(dir string, env []string, record *RunRecord, now time.Time) bool {
	if usesLaunchIntentProtocol(*record) {
		applyLaunchFence(record)
	}
	confirmed, observation, proof := observeTerminationInDirEnv(dir, env, *record)
	if observation != "" {
		record.TerminationObservation = observation
	}
	if !confirmed {
		return false
	}
	applyLaunchFence(record)
	record.TerminationConfirmed = true
	if record.TerminationConfirmedAt == nil {
		stamp := now.UTC()
		record.TerminationConfirmedAt = &stamp
	}
	record.TerminationProof = proof
	record.TerminationObservation = ""
	return true
}

func applyTerminationEvidenceInDir(dir string, record *RunRecord, attemptErr error, confirm bool, now time.Time) {
	applyTerminationEvidenceInDirEnv(dir, nil, record, attemptErr, confirm, now)
}

func applyTerminationEvidenceInDirEnv(dir string, env []string, record *RunRecord, attemptErr error, confirm bool, now time.Time) {
	if attemptErr != nil {
		record.TerminationAttemptError = attemptErr.Error()
	}
	if confirm {
		applyTerminationConfirmationInDirEnv(dir, env, record, now)
		return
	}
	if usesLaunchIntentProtocol(*record) {
		applyLaunchFence(record)
	}
	_, observation, _ := observeTerminationInDirEnv(dir, env, *record)
	applyTerminationObservation(record, observation, attemptErr)
}

func persistTerminationEvidence(dir string, env []string, attemptErr error, confirm bool) (RunRecord, error) {
	now := time.Now().UTC()
	return updateRunEvidence(dir, func(current *RunRecord) error {
		applyTerminationEvidenceInDirEnv(dir, env, current, attemptErr, confirm, now)
		return nil
	})
}

func persistConfirmedTermination(dir string, env []string) (RunRecord, error) {
	return persistTerminationEvidence(dir, env, nil, true)
}

func releaseIfConfirmed(root string, record RunRecord) error {
	if !record.TerminationConfirmed {
		return nil
	}
	return releaseConversation(root, record)
}

// cancelledBeforeLaunchError keeps one wording and ExitTargetFailure for every
// pre-launch cancellation path; callers and tests match this message.
func cancelledBeforeLaunchError(runID string) error {
	return exitError(ExitTargetFailure, fmt.Sprintf("dispatch run %s was cancelled before provider launch", runID))
}

// startFencedProviderError returns why record may not launch its provider:
// cancellation, then a launch fence; otherwise it returns err (nil allowed).
func startFencedProviderError(record RunRecord, err error) error {
	if record.State == dispatchStateCancelled {
		return cancelledBeforeLaunchError(record.ID)
	}
	if record.LaunchFenced {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s launch is fenced", record.ID))
	}
	return err
}

func primaryUnprovenError(err error) error {
	var unproven *unprovenProviderTerminationError
	if errors.As(err, &unproven) {
		return unproven.Unwrap()
	}
	return err
}

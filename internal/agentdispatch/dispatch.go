package agentdispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedimage"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"
	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerauth"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/sync"
)

// finishRejectedResume makes claim rejection and its attempted-run evidence one
// durable outcome. A publication failure is joined with the rejection because
// either error alone would hide material recovery state from the caller.
func finishRejectedResume(run *dispatchRun, claimErr error, publish func(string, *RunRecord) error) error {
	now := time.Now().UTC()
	setDispatchFailure(&run.Record, claimErr, recoveryRetrySafe, now)
	applyTerminationEvidenceInDir(run.Dir, &run.Record, nil, true, now)
	if err := publish(run.Dir, &run.Record); err != nil {
		return wrapExitError(ExitConfig, "resume claim rejected; publish rejected resume terminal evidence", errors.Join(claimErr, err))
	}
	return claimErr
}

type dispatchExecution struct {
	Root          string
	WorkDir       string
	Project       *config.ProjectConfig
	Target        targetMeta
	Version       string
	ALVersion     string
	Prompt        []byte
	Mode          string
	Run           *dispatchRun
	Session       Session
	Stdout        io.Writer
	Stderr        io.Writer
	Env           []string
	Depth         int
	MaxDepth      int
	Model         string
	Effort        string
	TargetPinned  bool
	Skill         string
	NewCommand    CommandFactory
	VersionLookup func(path string, agent string) (string, error)
	redactSecrets []string
}

func executeDispatch(request dispatchExecution) error {
	if request.Run == nil || request.Project == nil {
		return exitError(ExitConfig, "dispatch execution was not initialized")
	}
	request.redactSecrets = config.CollectAPIKeySecrets(request.Env, request.Project.Env)
	if current, err := loadRunRecord(request.Root, request.Run.Record.ID); err == nil && current.State == dispatchStateCancelled {
		return finishDispatchCancellation(request, nil)
	}
	// Preparation checked compatibility, so a failure here means the recorded or
	// tested version changed since. Reject it before creating a provider session.
	warning, compatErr := providerVersionCompatibility(request.Target.Name, request.Version)
	if compatErr != nil {
		return finishDispatchFailure(request, &preStartFailure{err: exitError(ExitUnavailable, compatErr.Error())})
	}
	if _, keyErr := request.Project.APIKey(request.Target.Name, request.Env); keyErr != nil {
		return finishDispatchFailure(request, &preStartFailure{err: exitError(ExitConfig, keyErr.Error())})
	}
	effectiveWorkDir := request.WorkDir
	if effectiveWorkDir == "" {
		effectiveWorkDir = request.Project.EffectiveWorkspaceRoot()
	}
	session := request.Session
	sessionMCP := session.SessionMCPServers
	assignID := (request.Mode == dispatchModeFresh && callerAssignsSessionID(request.Target.Name)) || (request.Mode == dispatchModeFork && request.Target.Name == AgentClaude)
	separateFork := request.Run.Record.usesForkHost()
	var (
		isolatedImg  isolatedimage.Image
		isolatedCred providerauth.IsolatedCredential
	)
	if separateFork && request.Run.Record.Sandbox == SandboxIsolated {
		var provErr error
		isolatedImg, provErr = provisionIsolatedImage(request.Root, request.Run.Record.ID, request.Target.Name, request.ALVersion, request.Env)
		if provErr != nil {
			return finishDispatchFailure(request, provErr)
		}
	}
	if assignID || separateFork {
		var id string
		var err error
		if separateFork {
			id, err = materializeFork(request, isolatedImg)
			request.Mode = dispatchModeResume
		} else {
			id, err = dispatchcontract.NewUUID()
		}
		if err != nil {
			return finishDispatchFailure(request, wrapExitError(ExitTargetFailure, fmt.Sprintf("prepare %s dispatch session", request.Target.Name), err))
		}
		updated, err := persistOwnedSession(request.Root, session.Name, request.Run.Record.ID, func(current *Session) {
			current.ProviderSessionID = id
			current.State = sessionStatePending
		})
		if err != nil {
			return finishDispatchFailure(request, &preStartFailure{err: err})
		}
		updated.SessionMCPServers = sessionMCP
		session = updated
	}
	if err := writeIdentity(request.Stderr, session.Name, request.Target.Name, request.Run.Record.Mode, session.State == sessionStateDurable); err != nil {
		return finishDispatchFailure(request, &preStartFailure{err: wrapExitError(ExitTargetFailure, "write dispatch identity", err)})
	}
	if warning != "" {
		if _, err := fmt.Fprintln(request.Stderr, warning); err != nil {
			return finishDispatchFailure(request, &preStartFailure{err: wrapExitError(ExitTargetFailure, "write dispatch compatibility warning", err)})
		}
	}
	if request.Run.Record.Sandbox == SandboxIsolated {
		var provErr error
		if isolatedImg.ImageID == "" {
			isolatedImg, provErr = provisionIsolatedImage(request.Root, request.Run.Record.ID, request.Target.Name, request.ALVersion, request.Env)
			if provErr != nil {
				return finishDispatchFailure(request, provErr)
			}
		}
		// Select the stripped credential after image provisioning and any fork
		// host so token freshness is checked immediately before container launch.
		isolatedCred, provErr = selectIsolatedRunCredential(
			request.Root, request.Run.Record.ID, request.Target.Name,
			request.Project, effectiveWorkDir, request.Env, request.Model,
		)
		if provErr != nil {
			return finishDispatchFailure(request, provErr)
		}
	}

	persist := func(id string) error {
		if request.Mode == dispatchModeResume && id != session.ProviderSessionID {
			return exitError(ExitTargetFailure, fmt.Sprintf("%s resume returned a different provider session ID", request.Target.Name))
		}
		updated, err := persistOwnedSession(request.Root, session.Name, request.Run.Record.ID, func(current *Session) {
			current.ProviderSessionID = id
			current.Agent = request.Target.Name
			current.State = sessionStateDurable
			current.RunID = request.Run.Record.ID
			current.Model = session.Model
			current.ReasoningEffort = session.ReasoningEffort
			current.TargetPinned = true
			current.LastUsedAt = time.Now().UTC()
		})
		if err != nil {
			return err
		}
		updated.SessionMCPServers = sessionMCP
		session = updated
		return nil
	}

	// Isolated Muse approves session MCP tools through its in-container hook.
	museGrants := request.Target.Name == AgentMuse && len(sessionMCP) > 0 && request.Run.Record.Sandbox != SandboxIsolated
	for attempt := 1; attempt <= 2; attempt++ {
		request.Run.Record.Attempt = attempt
		request.Run.Record.State = dispatchStateStarting
		request.Run.Record.RecoveryState = recoveryRetrySafe
		if err := writeRunRecord(request.Run.Dir, &request.Run.Record); err != nil {
			return finishDispatchFailure(request, err)
		}
		if assignID && attempt == 2 {
			previousSessionID := session.ProviderSessionID
			id, err := dispatchcontract.NewUUID()
			if err != nil {
				return wrapExitError(ExitTargetFailure, fmt.Sprintf("generate retry %s session ID", request.Target.Name), err)
			}
			updated, err := persistOwnedSession(request.Root, session.Name, request.Run.Record.ID, func(current *Session) {
				current.ProviderSessionID = id
			})
			if err != nil {
				return finishDispatchFailure(request, &preStartFailure{err: err})
			}
			updated.SessionMCPServers = sessionMCP
			session = updated
			if museGrants && previousSessionID != "" {
				_ = musepolicy.RemoveSessionMCPGrant(request.Root, previousSessionID)
			}
		}
		if museGrants && session.ProviderSessionID != "" {
			if err := musepolicy.WriteSessionMCPGrant(request.Root, session.ProviderSessionID, sessionmcp.ServerNames(sessionMCP)); err != nil {
				return finishDispatchFailure(request, &preStartFailure{err: wrapExitError(ExitConfig, "write Muse session MCP grant", err)})
			}
		}
		maxDepth := minPositive(request.MaxDepth, session.MaxDepth)
		childEnv := dispatchEnvironment(request.Env, request.Project, request.Run, request.Depth, maxDepth)
		overrides := sessionOverrides{MCP: sessionMCP, Skills: session.SessionSkills}
		var (
			command providerCommand
			err     error
		)
		if request.Run.Record.Sandbox == SandboxIsolated {
			command, err = buildIsolatedProviderCommand(
				request.Target, request.Project, effectiveWorkDir, request.Env, childEnv, request.Prompt,
				request.Model, request.Effort, request.TargetPinned, request.Mode, session.ProviderSessionID,
				overrides, request.Run, isolatedImg, isolatedCred,
			)
		} else {
			command, err = buildProviderCommandForSession(request.Target, request.Project, request.WorkDir, childEnv, request.Prompt, request.Model, request.Effort, request.TargetPinned, request.Mode, session.ProviderSessionID, overrides, request.Run, request.Stderr)
		}
		if err != nil {
			return finishDispatchFailure(request, &preStartFailure{err: err})
		}
		session.Model = command.Model
		session.ReasoningEffort = command.Effort
		if session.ProviderSessionID != "" {
			updated, err := persistOwnedSession(request.Root, session.Name, request.Run.Record.ID, func(current *Session) {
				current.Model = command.Model
				current.ReasoningEffort = command.Effort
				current.TargetPinned = true
			})
			if err != nil {
				return finishDispatchFailure(request, &preStartFailure{err: err})
			}
			updated.SessionMCPServers = sessionMCP
			session = updated
		}
		command.WorkDir = effectiveWorkDir
		command.RedactSecrets = request.redactSecrets
		request.Run.Record.ProviderLogPath = command.LogPath
		request.Run.Record.Model = command.Model
		request.Run.Record.ReasoningEffort = command.Effort
		request.Run.Record.Skill = strings.TrimSpace(request.Skill)
		if err := writeRunRecord(request.Run.Dir, &request.Run.Record); err != nil {
			return finishDispatchFailure(request, err)
		}
		if current, err := loadRunRecord(request.Root, request.Run.Record.ID); err == nil && current.State == dispatchStateCancelled {
			return finishDispatchFailure(request, cancelledBeforeLaunchError(request.Run.Record.ID))
		}
		if command.Isolated == nil && request.Mode == dispatchModeFresh && attempt == 1 {
			if err := checkFreshLogin(command, request.Project); err != nil {
				return finishDispatchFailure(request, err)
			}
		}
		if err := herdr.WriteBoundary(request.Root, request.Run.Dir); err != nil {
			return finishDispatchFailure(request, fmt.Errorf("create HerdR dispatch boundary: %w", err))
		}
		var codexBaseline *codexUsageBaseline
		if command.Provider == AgentCodex && command.RunMode == dispatchModeResume {
			codexBaseline = captureCodexUsageBaseline(command, request.Run.Dir)
		}
		result, err := executeProvider(command, request.Prompt, request.Run, request.Root, request.NewCommand, persist)
		// Isolated Codex reports usage on its app-server stream and has no rollout.
		if command.Provider == AgentCodex && command.Isolated == nil && request.Run.Record.ProviderSessionID != "" {
			result.Usage = collectCodexUsage(command, request.Run, codexBaseline)
		}
		if result.Usage != nil && result.Usage.Model != "" {
			result.Usage.Model = config.RedactSecrets(result.Usage.Model, request.redactSecrets...)
		}
		if config.ContainsAnySecret(request.Run.checkpoint, request.redactSecrets) {
			request.Run.checkpoint = ""
		}
		request.Run.Record.setUsage(summarizeUsage(result.Usage))
		if err != nil {
			if attempt == 1 && isSafePreStartFailure(request.Run.Record, err) {
				if cleanupErr := removeDispatchPrompt(request); cleanupErr != nil {
					return recordDispatchFailure(request, errors.Join(err, cleanupErr))
				}
				if cleanupErr := clearPreStartCaptures(request.Run.Record); cleanupErr != nil {
					return finishDispatchFailure(request, cleanupErr)
				}
				continue
			}
			return finishDispatchFailure(request, err)
		}
		recordCheckpoint(command, request.Run)
		return completeDispatchSuccess(request, result, session)
	}
	return finishDispatchFailure(request, exitError(ExitTargetFailure, "dispatch retry exhausted"))
}

// removeDispatchPrompt also covers command construction failing after staging,
// before buildProviderCommandForSession returns a usable command.
func removeDispatchPrompt(request dispatchExecution) error {
	var errs []error
	if request.Run != nil {
		if err := removeSessionMCPArtifacts(request.Run.Dir); err != nil {
			errs = append(errs, err)
		}
	}
	if request.Target.Name == AgentMuse {
		path := filepath.Join(request.Run.Dir, "prompt.txt")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, wrapExitError(ExitConfig, fmt.Sprintf("remove dispatch prompt file %s; private prompt may remain; remove it after correcting filesystem permissions", path), err))
		}
	}
	return errors.Join(errs...)
}

func callerAssignsSessionID(agent string) bool {
	return agent == AgentClaude || agent == AgentMuse
}

func completeDispatchSuccess(request dispatchExecution, result executionResult, session Session) error {
	if err := publishBytes(request.Run.Record.AnswerPath, []byte(result.Answer), os.Rename); err != nil {
		return finishDispatchFailure(request, wrapExitError(ExitConfig, "publish dispatch terminal answer", err))
	}
	// Keep the validated answer even if removing the private staged prompt fails.
	if err := removeDispatchPrompt(request); err != nil {
		return recordDispatchFailure(request, fmt.Errorf("%w; validated answer retained at %s", err, request.Run.Record.AnswerPath))
	}

	now := time.Now().UTC()
	request.Run.Record.State = dispatchStateCompleted
	request.Run.Record.RecoveryState = recoveryResumeRequired
	if request.Run.Record.isEphemeralIsolatedCodex() {
		request.Run.Record.NotResumable = true
		request.Run.Record.RecoveryState = recoveryNotResumable
	}
	request.Run.Record.CompletedAt = &now
	request.Run.Record.TerminalExitCode = 0
	request.Run.Record.ProviderSessionID = session.ProviderSessionID
	request.Run.Record.LaunchFenced = true
	if err := writeRunRecord(request.Run.Dir, &request.Run.Record); err != nil {
		cause := err
		if removeErr := os.Remove(request.Run.Record.AnswerPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			cause = wrapExitError(ExitConfig, "retract dispatch answer after terminal record failure", errors.Join(err, removeErr))
		}
		return finishDispatchFailure(request, cause)
	}
	updated, err := persistConfirmedTermination(request.Run.Dir, request.Env)
	if err != nil {
		return finishDispatchFailure(request, err)
	}
	request.Run.Record = updated
	if updated.TerminationConfirmed {
		if rmErr := removeSessionMCPRuntimeDir(request.Run.Dir); rmErr != nil {
			_, _ = fmt.Fprintf(writerOrDiscard(request.Stderr), "warning: dispatch run %s completed but session MCP runtime cleanup failed: %v\n", request.Run.Record.ID, rmErr)
		}
	}
	if err := releaseIfConfirmed(request.Root, updated); err != nil {
		_, _ = fmt.Fprintf(writerOrDiscard(request.Stderr), "warning: dispatch run %s completed but active claim cleanup failed: %v\n", request.Run.Record.ID, err)
	}
	return replayAnswer(request.Run.Record.AnswerPath, request.Stdout)
}

func finishDispatchFailure(request dispatchExecution, cause error) error {
	if cleanupErr := removeDispatchPrompt(request); cleanupErr != nil {
		cause = errors.Join(cause, cleanupErr)
	}
	return recordDispatchFailure(request, cause)
}

func recordDispatchFailure(request dispatchExecution, cause error) error {
	cause = redactError(cause, request.redactSecrets...)
	var terminationFailure *unprovenProviderTerminationError
	if errors.As(cause, &terminationFailure) {
		if err := retainUnprovenProviderOwnership(request); err != nil {
			return errors.Join(cause, err)
		}
		if err := persistUnprovenFailure(request, cause); err != nil {
			return errors.Join(cause, err)
		}
		return cause
	}
	now := time.Now().UTC()
	recovery := recoveryAcceptanceUnknown
	if request.Run.Record.PromptDelivery == "" && request.Run.Record.beforeLaunch() {
		request.Run.Record.PromptDelivery = promptNotDelivered
	}
	switch {
	case isSafePreStartFailure(request.Run.Record, cause):
		recovery = recoveryRetrySafe
	case isPreExecutionRejection(request.Run.Record, cause):
		request.Run.Record.PromptDelivery = promptNotDelivered
		recovery = recoveryRetrySafe
	}
	setDispatchFailure(&request.Run.Record, cause, recovery, now)
	request.Run.Record.LaunchFenced = true
	writeErr := writeRunRecord(request.Run.Dir, &request.Run.Record)
	if writeErr == nil {
		updated, persistErr := persistConfirmedTermination(request.Run.Dir, request.Env)
		if persistErr != nil {
			writeErr = persistErr
		} else {
			request.Run.Record = updated
		}
	} else if current, err := loadRunRecord(request.Root, request.Run.Record.ID); err == nil && current.State == dispatchStateCancelled {
		// A cancelled run always rejects the write above, so checking only
		// afterwards leaves no gap for a cancellation to slip through.
		if _, retained := errors.AsType[retainedSessionMCPError](cause); !retained {
			cause = nil
		}
		return finishDispatchCancellation(request, cause)
	}
	if request.Run.Record.TerminationConfirmed {
		if rmErr := removeSessionMCPRuntimeDir(request.Run.Dir); rmErr != nil {
			_, _ = fmt.Fprintf(writerOrDiscard(request.Stderr), "warning: dispatch run %s failed and session MCP runtime cleanup failed: %v\n", request.Run.Record.ID, rmErr)
		}
	}
	cause = withSecondaryFailure(cause, "record dispatch failure", writeErr)
	return withSecondaryFailure(cause, "release dispatch conversation", releaseIfConfirmed(request.Root, request.Run.Record))
}

func setDispatchFailure(record *RunRecord, cause error, recovery string, now time.Time) {
	record.State = dispatchStateFailed
	record.RecoveryState = recovery
	record.CompletedAt = &now
	record.TerminalReason = cause.Error()
	record.TerminalExitCode = dispatchcontract.ExitCode(cause)
	record.FailureKind = failureKindFromError(cause)
}

// Cancellation may win the run revision after a validated session event
// updated its mapping or the prompt write proved non-delivery. Merge only that
// owner's corroborated evidence. An ACP session still before the prompt
// fence cannot qualify.
func (request dispatchExecution) retainSessionEvidence(current *RunRecord) {
	owned := request.Run.Record
	if current.ID != owned.ID || !current.ProviderLaunchIntent || current.PromptDelivery != statusUnknown {
		return
	}
	// The worker alone can prove the fenced write sent zero bytes.
	if owned.Agent == AgentClaude && owned.PromptDelivery == promptNotDelivered {
		current.PromptDelivery = promptNotDelivered
		return
	}
	if owned.ProviderSessionID == "" {
		return
	}
	if current.ProviderSessionID == "" && current.mappedSessionID(request.Root) == owned.ProviderSessionID {
		current.ProviderSessionID = owned.ProviderSessionID
	}
	if current.ProviderSessionID != owned.ProviderSessionID {
		return
	}
	if owned.PromptDelivery == promptDelivered {
		current.PromptDelivery = promptDelivered
	}
}

func persistUnprovenFailure(request dispatchExecution, cause error) error {
	now := time.Now().UTC()
	primary := primaryUnprovenError(cause)
	_, err := updateRunEvidence(request.Run.Dir, func(current *RunRecord) error {
		request.retainSessionEvidence(current)
		if request.Run.Record.Usage != nil {
			current.setUsage(request.Run.Record.Usage)
		}
		if current.State == dispatchStateCancelled {
			applyTerminationEvidenceInDirEnv(request.Run.Dir, request.Env, current, cause, false, now)
			if current.TerminalReason == "" {
				current.TerminalReason = cause.Error()
			}
			return nil
		}
		if !terminalDispatchState(current.State) {
			current.State = dispatchStateFailed
			current.RecoveryState = recoveryAcceptanceUnknown
			current.CompletedAt = &now
			current.TerminalReason = cause.Error()
			current.TerminalExitCode = dispatchcontract.ExitCode(primary)
			current.FailureKind = failureKindFromError(primary)
		}
		applyTerminationEvidenceInDirEnv(request.Run.Dir, request.Env, current, cause, false, now)
		return nil
	})
	return err
}

func retainUnprovenProviderOwnership(request dispatchExecution) error {
	owned := request.Run.Record
	if owned.PID == 0 {
		return nil
	}
	return withRunLock(request.Run.Dir, func() error {
		current, err := loadRunRecord(request.Root, owned.ID)
		if err != nil {
			return err
		}
		if current.PID != 0 {
			if current.PID != owned.PID || current.ProcessGroupID != owned.ProcessGroupID || current.ProcessStartIdentity != owned.ProcessStartIdentity {
				return exitError(ExitUnavailable, "cannot retain unproven provider ownership: recorded process identity conflicts with the started provider")
			}
			return nil
		}
		// Preserve concurrent cancellation and all newer state. Only add the
		// owned identity; a stale revision must not erase this safety evidence.
		current.PID = owned.PID
		current.ProcessGroupID = owned.ProcessGroupID
		current.ProcessStartIdentity = owned.ProcessStartIdentity
		current.Revision++
		current.UpdatedAt = time.Now().UTC()
		if err := writeJSONAtomic(filepath.Join(request.Run.Dir, dispatchRunFile), current); err != nil {
			return wrapExitError(ExitConfig, "retain unproven provider ownership", err)
		}
		return nil
	})
}

// finishDispatchCancellation is called only by the owning execution after no
// provider was launched or the provider wait path returned. That ownership
// boundary, rather than publication of the cancelled state, releases the
// conversation for another execution. cleanupErr is an earlier cleanup failure
// to record and report with the cancellation.
func finishDispatchCancellation(request dispatchExecution, cleanupErr error) error {
	cancelled := exitError(ExitTargetFailure, fmt.Sprintf("dispatch run %s was cancelled", request.Run.Record.ID))
	cleanupErr = redactError(errors.Join(cleanupErr, removeDispatchPrompt(request)), request.redactSecrets...)
	now := time.Now().UTC()
	updated, err := updateRunEvidence(request.Run.Dir, func(record *RunRecord) error {
		if cleanupErr != nil {
			record.TerminalReason = strings.TrimSpace(record.TerminalReason + "\n" + cleanupErr.Error())
		}
		request.retainSessionEvidence(record)
		if request.Run.Record.Usage != nil {
			record.setUsage(request.Run.Record.Usage)
		}
		applyTerminationEvidenceInDirEnv(request.Run.Dir, request.Env, record, nil, true, now)
		return nil
	})
	if err != nil {
		return withSecondaryFailure(cancelled, "record dispatch cancellation", errors.Join(cleanupErr, err))
	}
	request.Run.Record = updated
	if updated.TerminationConfirmed {
		if rmErr := removeSessionMCPRuntimeDir(request.Run.Dir); rmErr != nil {
			cleanupErr = errors.Join(cleanupErr, rmErr)
		}
	}
	if err := releaseIfConfirmed(request.Root, updated); err != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("release dispatch conversation: %w", err))
	}
	return withSecondaryFailure(cancelled, "cleanup failed", cleanupErr)
}

func isSafePreStartFailure(record RunRecord, err error) bool {
	// If clearing launch intent failed, the joined error can still contain a
	// preStartFailure. Durable launch evidence takes precedence.
	if record.ProviderLaunchIntent || record.PID != 0 || record.ProcessGroupID != 0 || record.ProcessStartIdentity != "" {
		return false
	}
	var start *preStartFailure
	return errors.As(err, &start)
}

// clearPreStartCaptures removes only empty/private artifacts created before a
// provider process could start, allowing the one permitted retry to reserve
// its capture paths without erasing evidence from a running provider.
func clearPreStartCaptures(record RunRecord) error {
	for _, path := range []string{record.AnswerPath, record.StdoutPath, record.StderrPath, record.EventsPath, record.LineagePath, record.ProviderLogPath} {
		if path == "" {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return wrapExitError(ExitConfig, "remove pre-start dispatch capture", err)
		}
	}
	return nil
}

type preStartFailure struct{ err error }

func (e *preStartFailure) Error() string { return e.err.Error() }
func (e *preStartFailure) Unwrap() error { return e.err }

// preExecutionRejectionError marks a structured provider rejection proven to
// occur before any model turn, streaming output, tool execution, or usage on a
// fresh invocation. Unlike preStartFailure, the provider process ran, so
// executeDispatch must not retry automatically; failure finalization records
// prompt_delivery="not_delivered" and recovery_state="retry_safe".
type preExecutionRejectionError struct{ err error }

func (e *preExecutionRejectionError) Error() string { return e.err.Error() }
func (e *preExecutionRejectionError) Unwrap() error { return e.err }

func isPreExecutionRejection(record RunRecord, err error) bool {
	if record.Agent != AgentClaude || record.Mode != dispatchModeFresh ||
		!record.ProviderLaunchIntent || record.ProviderSessionID != "" ||
		record.LastOutputAt != nil || record.PromptDelivery != statusUnknown {
		return false
	}
	var rejected *preExecutionRejectionError
	return errors.As(err, &rejected)
}

func writeIdentity(stderr io.Writer, name string, agent string, mode string, durable bool) error {
	if stderr == nil {
		return nil
	}
	line := fmt.Sprintf("[%s] %s · %s", name, agent, map[string]string{dispatchModeFresh: dispatchModeFresh, dispatchModeResume: "resumed", dispatchModeFork: "forked"}[mode])
	if durable {
		line += " · durable"
	}
	_, err := fmt.Fprintln(stderr, line)
	return err
}

type dispatchDepthState struct {
	Depth    int
	MaxDepth int
}

func dispatchRuntimeInputs(stderr io.Writer, env []string) (io.Writer, []string, dispatchDepthState, error) {
	if stderr == nil {
		stderr = io.Discard
	}
	if env == nil {
		env = os.Environ()
	}
	state, err := dispatchDepthStateFromEnv(env)
	if err != nil {
		return nil, nil, dispatchDepthState{}, err
	}
	return stderr, env, state, nil
}

func dispatchDepthStateFromEnv(env []string) (dispatchDepthState, error) {
	if env == nil {
		env = os.Environ()
	}
	depth, err := dispatchDepthFromEnv(env)
	if err != nil {
		return dispatchDepthState{}, err
	}
	maxDepth, err := dispatchMaxDepthFromEnv(env)
	if err != nil {
		return dispatchDepthState{}, err
	}
	return dispatchDepthState{Depth: depth, MaxDepth: maxDepth}, nil
}

func validateRequestedMaxDepth(maxDepth *int) error {
	if maxDepth != nil && *maxDepth <= 0 {
		return exitError(ExitUsage, fmt.Sprintf("--max-depth must be a positive integer, got %d", *maxDepth))
	}
	return nil
}

func minPositive(values ...int) int {
	minVal := 0
	for _, value := range values {
		if value > 0 && (minVal == 0 || value < minVal) {
			minVal = value
		}
	}
	return minVal
}

func effectiveDispatchMaxDepth(cfg config.Config, caps ...int) int {
	effective := config.DispatchMaxDepth(cfg)
	if capDepth := minPositive(caps...); capDepth > 0 && capDepth < effective {
		effective = capDepth
	}
	return effective
}

// clampExplicitCap combines explicit, inherited, and persisted depth caps and,
// when any cap is present, clamps it to cfg's dispatch.max_depth so an explicit
// cap never exceeds the launch repository's ceiling. When no explicit cap is
// present, it returns 0 (uncapped).
func clampExplicitCap(cfg config.Config, caps ...int) int {
	explicit := minPositive(caps...)
	if explicit == 0 {
		return 0
	}
	return effectiveDispatchMaxDepth(cfg, explicit)
}

func loadDispatchConfig(root string) (*config.Config, error) {
	cfgPath := config.DefaultPaths(root).ConfigPath
	cfg, err := config.LoadConfigFS(os.DirFS(root), root, cfgPath)
	if err != nil {
		return nil, wrapExitError(ExitConfig, err.Error(), err)
	}
	return cfg, nil
}

func checkDispatchDepthCap(cfg config.Config, depth int, caps ...int) error {
	repoMaxDepth := config.DispatchMaxDepth(cfg)
	effective := effectiveDispatchMaxDepth(cfg, caps...)
	if depth >= effective {
		if effective < repoMaxDepth {
			return exitError(ExitNested, fmt.Sprintf("nested dispatch is blocked at depth %d by max_depth cap = %d; this agent is already running inside `al dispatch`, use the built-in subagent tool instead", depth, effective))
		}
		return exitError(ExitNested, fmt.Sprintf("nested dispatch is blocked at depth %d by dispatch.max_depth = %d; this agent is already running inside `al dispatch`, use the built-in subagent tool instead", depth, effective))
	}
	return nil
}

// checkExplicitDepthCap rejects a caller at depth >= the tightest explicit cap
// without reading repository configuration.
func checkExplicitDepthCap(depth int, caps ...int) error {
	minCap := minPositive(caps...)
	if minCap > 0 && depth >= minCap {
		return exitError(ExitNested, fmt.Sprintf("nested dispatch is blocked at depth %d by max_depth cap = %d; this agent is already running inside `al dispatch`, use the built-in subagent tool instead", depth, minCap))
	}
	return nil
}

// checkDispatchStateAllowed rejects state-changing dispatch operations at or
// above the effective depth cap (the tighter of repo dispatch.max_depth and any
// inherited, persisted, or requested cap) with ExitNested.
func checkDispatchStateAllowed(root string, state dispatchDepthState, extraCaps ...int) error {
	minCap := minPositive(append([]int{state.MaxDepth}, extraCaps...)...)
	if err := checkExplicitDepthCap(state.Depth, minCap); err != nil {
		return err
	}
	if state.Depth == 0 {
		// Every valid dispatch.max_depth is positive (>= 1), so depth 0 is never blocked.
		return nil
	}
	cfg, err := loadDispatchConfig(root)
	if err != nil {
		return err
	}
	return checkDispatchDepthCap(*cfg, state.Depth, minCap)
}

// checkDispatchOperationAllowed validates the caller's dispatch depth and cap
// environment and rejects state-changing dispatch operations at or above the
// effective depth cap with ExitNested.
func checkDispatchOperationAllowed(root string, env []string, extraCaps ...int) (dispatchDepthState, error) {
	state, err := dispatchDepthStateFromEnv(env)
	if err != nil {
		return dispatchDepthState{}, err
	}
	if err := checkDispatchStateAllowed(root, state, extraCaps...); err != nil {
		return dispatchDepthState{}, err
	}
	return state, nil
}

func prepareFresh(ctx context.Context, project *config.ProjectConfig, target targetMeta, opts runOptions) (targetMeta, string, []byte, error) {
	if strings.TrimSpace(opts.Model) != "" && !agentoptions.Supports(target.Name, agentoptions.KindModel) {
		return targetMeta{}, "", nil, exitError(ExitUsage, fmt.Sprintf("%s does not support --model", target.Name))
	}
	if effort := strings.TrimSpace(opts.ReasoningEffort); effort != "" && !agentoptions.Supports(target.Name, agentoptions.KindReasoningEffort) {
		// Antigravity has no --reasoning-effort flag. Benchmark children still
		// carry the thinking-tier identity encoded in the exact model slug.
		if !antigravityEffortMatchesSlug(target.Name, opts.Model, effort) {
			return targetMeta{}, "", nil, exitError(ExitUsage, fmt.Sprintf("%s does not support --reasoning-effort", target.Name))
		}
	}
	if err := validateSessionMCPServersForProject(project, target, opts.SessionMCPServers); err != nil {
		return targetMeta{}, "", nil, err
	}
	if _, err := validateSessionSkills(project, target, opts.SessionSkills, opts.Skill, opts.RequireKnownSessionSkills); err != nil {
		return targetMeta{}, "", nil, err
	}
	if !targetEnabled(project.Config, target.Name) {
		return targetMeta{}, "", nil, exitError(ExitConfig, fmt.Sprintf("`al dispatch` target %s is disabled in config", target.Name))
	}
	if _, err := project.APIKey(target.Name, opts.Env); err != nil {
		return targetMeta{}, "", nil, exitError(ExitConfig, err.Error())
	}
	if opts.Sandbox == SandboxIsolated {
		if err := validateIsolatedStart(opts.Skill, opts.SessionSkills); err != nil {
			return targetMeta{}, "", nil, err
		}
		version, err := isolatedPinnedProviderVersion(target.Name)
		if err != nil {
			return targetMeta{}, "", nil, err
		}
		prompt, err := BuildChildPrompt(project, target.Name, opts.Prompt, opts.Skill)
		if err != nil {
			return targetMeta{}, "", nil, err
		}
		return target, version, prompt, nil
	}
	if target.Name == AgentClaude {
		if _, err := applyClaudeDispatchEnv(nil, project.Config.Agents.Claude.AgentSpecific); err != nil {
			return targetMeta{}, "", nil, err
		}
	}
	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	path, err := lookPath(target.Binary)
	if err != nil {
		return targetMeta{}, "", nil, exitError(ExitUnavailable, providerLookupMessage(target.Name, target.Binary, path, err))
	}
	target, version, err := compatibleTargetVersionCached(ctx, project.Root, path, target, opts.VersionLookup)
	if err != nil {
		return targetMeta{}, "", nil, redactError(err, config.CollectAPIKeySecrets(opts.Env, project.Env)...)
	}
	prompt, err := BuildChildPrompt(project, target.Name, opts.Prompt, opts.Skill)
	if err != nil {
		return targetMeta{}, "", nil, err
	}
	return target, version, prompt, nil
}

func prepareProjection(ctx context.Context, project *config.ProjectConfig, configRoot string, workspaceRoot string, policy sync.Policy, stderr io.Writer) error {
	// The caller holds the project lock and passes the one canonical snapshot
	// used for prompt construction and every dispatch projection. In linked
	// Git worktrees this runs full workspace sync only on initial use so
	// workspace-root generated files and .gitignore are not rewritten mid-flight;
	// explicit `al sync` refreshes them.
	if err := ctx.Err(); err != nil {
		return err
	}
	// Sync writes in steps without rollback. Once it starts, let it finish
	// updating generated files and the linked worktree stamp under the lock.
	result, err := policy.EnsureLockedProjectForWorkspace(context.WithoutCancel(ctx), configRoot, workspaceRoot, project)
	if err != nil {
		return syncRunExitError(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(project.Config.Warnings.NoiseMode), "quiet") {
		return nil
	}
	for _, warning := range result.Warnings {
		if _, err := fmt.Fprintln(stderr, warning.String()); err != nil {
			return wrapExitError(ExitTargetFailure, "write dispatch sync warning", err)
		}
	}
	if project.Config.Approvals.Mode == config.ApprovalModeYOLO {
		if _, err := fmt.Fprintln(stderr, messages.WarningsPolicyYOLOAck); err != nil {
			return wrapExitError(ExitTargetFailure, "write dispatch approvals acknowledgement", err)
		}
	}
	return nil
}

// prepareTargetProjection makes the configured skills visible from the
// provider launch directory. Dispatch state stays rooted at ConfigRoot while
// the canonical generated projection lives in workspaceRoot; a distinct working
// directory receives a derived target-specific projection so native skill
// references resolve there.
//
// The derived projection is built from the same locked combined source snapshot
// ordinary sync uses, so user-managed and imported skills are equally visible
// and a concurrent `al skills` mutation cannot be observed half-applied.
func prepareTargetProjection(project *config.ProjectConfig, workspaceRoot string, workingDir string, target targetMeta) (string, error) {
	if workspaceRoot == "" && project != nil {
		workspaceRoot = project.EffectiveWorkspaceRoot()
	}
	projectionRoot := workingDir
	if projectionRoot == "" {
		projectionRoot = workspaceRoot
	}
	if project != nil && project.IsLinkedWorktree() {
		validated, err := validateWorkspaceWorkDir(workspaceRoot, projectionRoot)
		if err != nil {
			return "", err
		}
		projectionRoot = validated
	}
	if filepath.Clean(projectionRoot) == filepath.Clean(workspaceRoot) {
		return projectionRoot, nil
	}
	// Subdirectories inside workspaceRoot inherit the canonical gitignored
	// projections already written at workspaceRoot (/.agents/skills and
	// /.claude/skills). Writing a duplicate tree inside a subdirectory would
	// create unignored, trackable files (including personal User Config skills)
	// in the repository working tree.
	if workspaceRoot != "" && projectpaths.Contains(providerhome.ResolvePath(filepath.Clean(workspaceRoot)), providerhome.ResolvePath(filepath.Clean(projectionRoot))) {
		return workspaceRoot, nil
	}

	var err error
	if target.SharedSkillProject {
		err = sync.WriteAgentSkills(projectionRoot, project.Skills)
	} else {
		err = sync.WriteClaudeSkills(projectionRoot, project.Skills)
	}
	if err != nil {
		return "", syncRunExitError(err)
	}
	return projectionRoot, nil
}

func syncRunExitError(err error) *ExitError {
	if errors.Is(err, sync.ErrPostWriteLockCleanup) {
		return wrapExitError(ExitConfig, fmt.Sprintf(messages.DispatchRunSyncCleanupFailedFmt, err), err)
	}
	return wrapExitError(ExitConfig, fmt.Sprintf(messages.DispatchRunSyncFailedFmt, err), err)
}

func writerOrDiscard(writer io.Writer) io.Writer {
	if writer == nil {
		return io.Discard
	}
	return writer
}

// dispatchDepthFromEnv preserves the three intentional nesting boundaries.
func dispatchDepthFromEnv(env []string) (int, error) {
	value, ok := clients.GetEnv(env, clients.EnvDispatchActive)
	if !ok {
		return 0, nil
	}
	depth, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || depth < 0 {
		return 0, exitError(ExitNested, fmt.Sprintf("invalid %s value %q; expected a non-negative integer dispatch depth", clients.EnvDispatchActive, value))
	}
	return depth, nil
}

// dispatchMaxDepthFromEnv reads an inherited per-conversation depth cap from env.
// An absent or empty value means no inherited cap because shared .mcp.json forwards
// optional launch-time variables via "${AL_DISPATCH_MAX_DEPTH:-}", which expands to
// "" in top-level sessions. Any non-empty malformed or non-positive value fails
// closed with ExitNested.
func dispatchMaxDepthFromEnv(env []string) (int, error) {
	value, ok := clients.GetEnv(env, clients.EnvDispatchMaxDepth)
	if !ok || value == "" {
		return 0, nil
	}
	maxDepth, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || maxDepth <= 0 {
		return 0, exitError(ExitNested, fmt.Sprintf("invalid %s value %q; expected a positive integer max depth", clients.EnvDispatchMaxDepth, value))
	}
	return maxDepth, nil
}

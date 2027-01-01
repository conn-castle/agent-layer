package agentdispatch

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

func TestContinueValidatesPromptAndVersionBeforeLaunch(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	_, session := terminalConversationForAsyncTest(t, root)
	err := Continue(ContinueOptions{Root: root, Handle: session.Name, Env: []string{}, LookPath: alwaysFound})
	requireDispatchExitCode(t, err, ExitUsage)
	err = Continue(ContinueOptions{Root: root, Handle: session.Name, Prompt: "Continue", Env: []string{}, LookPath: alwaysFound, VersionLookup: func(string, string) (string, error) { return "0.1.0", nil }})
	requireDispatchExitCode(t, err, ExitUnavailable)
}

func TestRejectedResumeExposesTerminalPublicationFailure(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	active, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeResume)
	if err != nil {
		t.Fatal(err)
	}
	active.Record.Name = "short-bright-transistor"
	mustNoErr(t, writeRunRecord(active.Dir, &active.Record))
	session := Session{
		Name: active.Record.Name, Agent: AgentCodex, State: sessionStateDurable,
		ProviderSessionID: runtimeSessionID, RunID: active.Record.ID,
		ActiveRunID: active.Record.ID, ActiveClaimKnown: true,
	}
	mustNoErr(t, persistSession(root, session))

	attempted, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeResume)
	if err != nil {
		t.Fatal(err)
	}
	attempted.Record.Name = session.Name
	attempted.Record.PreviousRunID = active.Record.ID
	mustNoErr(t, writeRunRecord(attempted.Dir, &attempted.Record))
	_, claimErr := claimConversationWithMaxDepth(root, session.Name, attempted.Record.ID, "", 0, 0)
	if claimErr == nil {
		t.Fatal("claim against an active run unexpectedly succeeded")
	}
	publicationErr := errors.New("injected rejected-resume publication failure")
	err = finishRejectedResume(attempted, claimErr, func(string, *RunRecord) error {
		return publicationErr
	})
	requireDispatchExitCode(t, err, ExitConfig)
	if !errors.Is(err, publicationErr) || strings.Count(err.Error(), "already active in run "+active.Record.ID) != 1 || strings.Count(err.Error(), publicationErr.Error()) != 1 {
		t.Fatalf("rejected resume error = %v, want claim rejection and publication failure", err)
	}
	retained := mustLoadSession(t, root, session.Name)
	if !reflect.DeepEqual(retained, session) {
		t.Fatalf("publication failure mutated active mapping: before = %#v, after = %#v", session, retained)
	}
	durable := mustLoadRun(t, root, attempted.Record.ID)
	if durable.State != dispatchStatePending {
		t.Fatalf("failed terminal publication changed attempted record: %#v", durable)
	}
}

func TestRejectedResumePublishesConfirmedPrelaunchTermination(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	attempted, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeResume)
	if err != nil {
		t.Fatal(err)
	}
	attempted.Record.Name = "short-bright-transistor"
	mustNoErr(t, writeRunRecord(attempted.Dir, &attempted.Record))
	claimErr := exitError(ExitUnavailable, "conversation is already active")
	if err := finishRejectedResume(attempted, claimErr, writeRunRecord); err != claimErr {
		t.Fatalf("finishRejectedResume error = %v, want claim rejection", err)
	}
	durable := mustLoadRun(t, root, attempted.Record.ID)
	if durable.State != dispatchStateFailed || !durable.LaunchFenced || !durable.TerminationConfirmed || durable.TerminationProof != terminationProofPrelaunchNoIntent {
		t.Fatalf("rejected resume termination evidence = %#v", durable)
	}
}

func TestExecuteDispatchPreservesFailedFreshRunForRecoveryHistory(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], "fresh")
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatalf("reserve session: %v", err)
	}
	project := &config.ProjectConfig{Root: root, Config: dispatchTestConfig(AgentCodex)}
	err = finishDispatchFailure(dispatchExecution{Root: root, Project: project, Run: run, Session: session, Mode: "fresh"}, exitError(ExitTargetFailure, "failed"))
	requireDispatchExitCode(t, err, ExitTargetFailure)
	retained := mustLoadSession(t, root, session.Name)
	if retained.ActiveRunID != "" || retained.RunID != run.Record.ID {
		t.Fatalf("failed fresh mapping = %#v", retained)
	}
	record := mustLoadRun(t, root, run.Record.ID)
	if record.State != dispatchStateFailed || record.RecoveryState != recoveryAcceptanceUnknown || record.TerminalReason != "failed" {
		t.Fatalf("failed record = %#v", record)
	}
}

func TestUnprovenProviderTerminationRetainsRunAndActiveClaim(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatal(err)
	}
	run.Record.State = dispatchStateRunning
	run.Record.RecoveryState = recoveryAcceptanceUnknown
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	cause := &unprovenProviderTerminationError{err: exitError(ExitTargetFailure, "provider process group death was not proven")}
	// Simulate ownership captured by Start but not yet published, including
	// a stale revision from a concurrent running-state update.
	current := run.Record
	mustNoErr(t, writeRunRecord(run.Dir, &current))
	run.Record.PID = os.Getpid()
	run.Record.ProcessGroupID = os.Getpid()
	run.Record.ProcessStartIdentity = ownedprocess.StartIdentity(os.Getpid())
	if err := finishDispatchFailure(dispatchExecution{Root: root, Run: run, Session: session, Mode: dispatchModeFresh}, cause); !errors.Is(err, cause) {
		t.Fatalf("finishDispatchFailure error = %v, want unproven termination failure", err)
	}
	retained := mustLoadSession(t, root, session.Name)
	if retained.ActiveRunID != run.Record.ID {
		t.Fatalf("unproven termination released active claim: %#v", retained)
	}
	durable := mustLoadRun(t, root, run.Record.ID)
	if durable.State != dispatchStateFailed || durable.TerminationConfirmed || durable.TerminalReason == "" {
		t.Fatalf("unproven termination evidence = %#v", durable)
	}
	if durable.PID != run.Record.PID || durable.ProcessGroupID != run.Record.ProcessGroupID || durable.ProcessStartIdentity != run.Record.ProcessStartIdentity {
		t.Fatalf("unproven termination lost unpublished process ownership: %#v", durable)
	}
	run.Record.ProcessStartIdentity = "conflicting-owner"
	err = finishDispatchFailure(dispatchExecution{Root: root, Run: run, Session: session, Mode: dispatchModeFresh}, cause)
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "recorded process identity conflicts") {
		t.Fatalf("conflicting ownership was not reported: %v", err)
	}
	unchanged, err := loadRunRecord(root, run.Record.ID)
	if err != nil || unchanged.ProcessStartIdentity != durable.ProcessStartIdentity || unchanged.Revision != durable.Revision {
		t.Fatalf("conflicting ownership overwrote durable evidence: %#v, %v", unchanged, err)
	}
}

func TestFailureFinalizationRetainsClaimWhenTerminalWriteFails(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatalf("reserve session: %v", err)
	}
	conflicting := run.Record
	conflicting.Revision += 5
	if err := writeJSONAtomic(filepath.Join(run.Dir, dispatchRunFile), conflicting); err != nil {
		t.Fatalf("force revision conflict: %v", err)
	}
	project := &config.ProjectConfig{Root: root, Config: dispatchTestConfig(AgentCodex)}
	err = finishDispatchFailure(dispatchExecution{Root: root, Project: project, Run: run, Session: session, Mode: dispatchModeFresh}, exitError(ExitTargetFailure, "provider failed"))
	failure := requireDispatchExitError(t, err, ExitTargetFailure)
	if !strings.HasPrefix(failure.Error(), "provider failed; ") || !strings.Contains(failure.Error(), "changed concurrently") {
		t.Fatalf("failed terminal write hid a failure: %v", failure)
	}
	retained := mustLoadSession(t, root, session.Name)
	if retained.ActiveRunID != run.Record.ID {
		t.Fatalf("unconfirmed failed write released the claim: %#v", retained)
	}
}

// cancelOnReadError cancels the run when its text is first read, which failure
// recording does just before it writes the run record.
type cancelOnReadError struct{ cancel func() }

func (e cancelOnReadError) Error() string {
	e.cancel()
	return "definition was not removed"
}

func TestCancellationDuringFailureWriteKeepsRetainedDefinitionWarning(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	mustNoErr(t, err)
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	mustNoErr(t, err)
	cause := retainedSessionMCPError{cancelOnReadError{sync.OnceFunc(func() {
		_, _, _, cancelErr := beginCancellation(root, run.Record.ID, nil, false)
		mustNoErr(t, cancelErr)
	})}}
	failure := requireDispatchExitError(t, finishDispatchFailure(dispatchExecution{Root: root, Run: run, Session: session}, cause), ExitTargetFailure)
	record, err := loadRunRecord(root, run.Record.ID)
	mustNoErr(t, err)
	if record.State != dispatchStateCancelled || !record.TerminationConfirmed || !strings.Contains(record.TerminalReason, "definition was not removed") || !strings.Contains(failure.Error(), "definition was not removed") {
		t.Fatalf("cancelled record = %#v, returned %v", record, failure)
	}
}

func TestFailedRunRecordPublicationPreservesCallerRevisionForFailureFinalization(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatalf("reserve session: %v", err)
	}
	durableBefore := mustLoadRun(t, root, run.Record.ID)

	run.Record.State = dispatchStateStarting
	publicationErr := errors.New("injected run-record publication failure")
	err = writeRunRecordWithPublisher(run.Dir, &run.Record, func(string, any) error {
		return publicationErr
	})
	if !errors.Is(err, publicationErr) {
		t.Fatalf("writeRunRecordWithPublisher error = %v, want injected failure", err)
	}
	if run.Record.Revision != durableBefore.Revision || !run.Record.UpdatedAt.Equal(durableBefore.UpdatedAt) {
		t.Fatalf("failed publication advanced caller state: caller revision/time = %d/%s, durable = %d/%s", run.Record.Revision, run.Record.UpdatedAt, durableBefore.Revision, durableBefore.UpdatedAt)
	}
	durableAfter := mustLoadRun(t, root, run.Record.ID)
	if durableAfter.Revision != run.Record.Revision || !durableAfter.UpdatedAt.Equal(run.Record.UpdatedAt) {
		t.Fatalf("caller and durable state diverged after failed publication: caller = %#v, durable = %#v", run.Record, durableAfter)
	}

	project := &config.ProjectConfig{Root: root, Config: dispatchTestConfig(AgentCodex)}
	cause := exitError(ExitTargetFailure, "provider failed after publication error")
	err = finishDispatchFailure(dispatchExecution{Root: root, Project: project, Run: run, Session: session, Mode: dispatchModeFresh}, cause)
	requireDispatchExitCode(t, err, ExitTargetFailure)
	terminal := mustLoadRun(t, root, run.Record.ID)
	if terminal.State != dispatchStateFailed || terminal.CompletedAt == nil || terminal.TerminalReason != cause.Error() {
		t.Fatalf("failure finalization did not persist canonical terminal history: %#v", terminal)
	}
	if run.Record.Revision != terminal.Revision || !run.Record.UpdatedAt.Equal(terminal.UpdatedAt) {
		t.Fatalf("terminal caller/durable state mismatch: caller = %#v, durable = %#v", run.Record, terminal)
	}
	if terminal.Revision <= durableBefore.Revision {
		t.Fatalf("failure finalization did not advance revision: before %d after %d", durableBefore.Revision, terminal.Revision)
	}
}

func TestPreLaunchCancellationAllowsSafeReplacementWithoutProcessIdentity(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatalf("reserve session: %v", err)
	}
	if err := Cancel(CancelRequest{Root: root, ID: run.Record.ID}); err != nil {
		t.Fatalf("Cancel pending run: %v", err)
	}
	claimed := mustLoadSession(t, root, session.Name)
	if claimed.ActiveRunID != "" {
		t.Fatalf("fenced pre-launch cancellation kept the claim: %#v", claimed)
	}
	cancelled := mustLoadRun(t, root, run.Record.ID)
	if !cancelled.TerminationConfirmed || !cancelled.LaunchFenced {
		t.Fatalf("pre-launch cancellation without launch intent was not confirmed: %#v", cancelled)
	}
	replacement, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeResume)
	if err != nil {
		t.Fatal(err)
	}
	replaced, err := claimConversationWithMaxDepth(root, session.Name, replacement.Record.ID, "", 0, 0)
	if err != nil {
		t.Fatalf("replace never-launched cancelled claim: %v", err)
	}
	if replaced.ActiveRunID != replacement.Record.ID || replaced.RunID != replacement.Record.ID {
		t.Fatalf("replacement claim was not published: %#v", replaced)
	}

	var launches atomic.Int32
	project := &config.ProjectConfig{Root: root, Config: dispatchTestConfig(AgentCodex)}
	err = executeDispatch(dispatchExecution{
		Root: root, Project: project, Target: targetMeta{Name: AgentCodex},
		Run: run, Session: session, Mode: dispatchModeFresh,
		NewCommand: func(string, ...string) *exec.Cmd {
			launches.Add(1)
			return exec.Command("/bin/sh", "-c", "exit 0") // #nosec G204 -- fixed test command must remain unlaunched.
		},
	})
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if launches.Load() != 0 {
		t.Fatalf("provider launches after pre-launch cancellation = %d, want 0", launches.Load())
	}
	finalized := mustLoadSession(t, root, session.Name)
	if finalized.ActiveRunID != replacement.Record.ID || finalized.RunID != replacement.Record.ID {
		t.Fatalf("old owner finalization released replacement claim: %#v", finalized)
	}
}

func TestNeverLaunchedCancelledClaimRecoveryOperations(t *testing.T) {
	setup := func(t *testing.T) (string, *dispatchRun, Session) {
		t.Helper()
		root := t.TempDir()
		run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
		if err != nil {
			t.Fatalf("new run: %v", err)
		}
		session, err := reserveSession(root, run, testDispatchSessionRetention)
		if err != nil {
			t.Fatalf("reserve session: %v", err)
		}
		if err := Cancel(CancelRequest{Root: root, ID: run.Record.ID}); err != nil {
			t.Fatalf("cancel pending run: %v", err)
		}
		return root, run, session
	}

	t.Run("orphan reconciliation releases stale claim", func(t *testing.T) {
		root, run, session := setup(t)
		record := mustLoadRun(t, root, run.Record.ID)
		if _, err := tryReconcileOrphan(root, record); err != nil {
			t.Fatalf("reconcile cancelled run: %v", err)
		}
		reconciled := mustLoadSession(t, root, session.Name)
		if reconciled.ActiveRunID != "" {
			t.Fatalf("reconciliation retained never-launched claim: %#v", reconciled)
		}
	})

}

func TestCancellationRevisionRaceIsFinalizedByOwningExecution(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatalf("reserve session: %v", err)
	}

	var cancelErr error
	var cancelled atomic.Bool
	var launches atomic.Int32
	project := &config.ProjectConfig{Root: root, Config: dispatchTestConfig(AgentCodex)}
	err = executeDispatch(dispatchExecution{
		Root: root, Project: project, Target: targetMeta{Name: AgentCodex},
		Version: supportedProviderVersions[AgentCodex], Run: run, Session: session, Mode: dispatchModeFresh,
		Stderr: dispatchTestWriter(func(data []byte) (int, error) {
			if cancelled.CompareAndSwap(false, true) {
				cancelErr = Cancel(CancelRequest{Root: root, ID: run.Record.ID})
			}
			return len(data), nil
		}),
		NewCommand: func(string, ...string) *exec.Cmd {
			launches.Add(1)
			return exec.Command("/bin/sh", "-c", "exit 0") // #nosec G204 -- fixed test command must remain unlaunched.
		},
	})
	if cancelErr != nil {
		t.Fatalf("Cancel during identity publication: %v", cancelErr)
	}
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if launches.Load() != 0 {
		t.Fatalf("provider launches after cancellation revision race = %d, want 0", launches.Load())
	}
	finalized := mustLoadSession(t, root, session.Name)
	if finalized.ActiveRunID != "" {
		t.Fatalf("cancellation revision race left the owner claim stuck: %#v", finalized)
	}
	record := mustLoadRun(t, root, run.Record.ID)
	if record.State != dispatchStateCancelled {
		t.Fatalf("cancellation revision race lost terminal evidence: %#v", record)
	}
}

type dispatchTestWriter func([]byte) (int, error)

func (write dispatchTestWriter) Write(data []byte) (int, error) { return write(data) }

func TestDiagnosticWriteFailureFinalizesRun(t *testing.T) {
	for _, line := range []string{"codex · fresh", "999.0.0"} {
		t.Run(line, func(t *testing.T) {
			root := t.TempDir()
			run, err := newDispatchRun(root, AgentCodex, "999.0.0", dispatchModeFresh)
			mustNoErr(t, err)
			session, err := reserveSession(root, run, testDispatchSessionRetention)
			mustNoErr(t, err)
			err = executeDispatch(dispatchExecution{
				Root: root, Project: &config.ProjectConfig{Root: root, Config: dispatchTestConfig(AgentCodex)}, Target: targetMeta{Name: AgentCodex},
				Version: "999.0.0", Run: run, Session: session, Mode: dispatchModeFresh,
				Stderr: dispatchTestWriter(func(data []byte) (int, error) {
					if strings.Contains(string(data), line) {
						return 0, errors.New("log write failed")
					}
					return len(data), nil
				}),
			})
			requireDispatchExitCode(t, err, ExitTargetFailure)
			record := mustLoadRun(t, root, run.Record.ID)
			if record.State != dispatchStateFailed || record.RecoveryState != recoveryRetrySafe || !strings.Contains(record.TerminalReason, "log write failed") {
				t.Fatalf("run was not finalized as retry-safe: %+v", record)
			}
			if active := mustLoadSession(t, root, session.Name).ActiveRunID; active != "" {
				t.Fatalf("failed run kept its active claim %q", active)
			}
		})
	}
}

func TestClaimReplacementBlockedByCompatibilityOwnerWithUnprovableOwnership(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatalf("reserve session: %v", err)
	}
	run.Record.State = dispatchStateRunning
	run.Record.RecoveryState = recoveryAcceptanceUnknown
	run.Record.PID = os.Getpid()
	run.Record.ProcessStartIdentity = ""
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	// Compatibility mappings created before explicit active claims use RunID
	// as their only owner reference.
	session.ActiveRunID = ""
	session.ActiveClaimKnown = false
	mustNoErr(t, persistSession(root, session))
	beforeClaim := mustLoadSession(t, root, session.Name)
	replacement, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeResume)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claimConversationWithMaxDepth(root, session.Name, replacement.Record.ID, "", 0, 0); err == nil {
		t.Fatal("replacement bypassed compatibility owner evidence")
	} else {
		requireDispatchExitCode(t, err, ExitUnavailable)
	}
	afterClaim := mustLoadSession(t, root, session.Name)
	if !reflect.DeepEqual(afterClaim, beforeClaim) {
		t.Fatalf("blocked compatibility claim mutated mapping: before = %#v, after = %#v", beforeClaim, afterClaim)
	}
}

func TestPreStartFailureDowngradesUnstartedDurableMapping(t *testing.T) {
	root := t.TempDir()
	run, session := newWaitTestRun(t, root)
	session.ProviderSessionID = runtimeSessionID
	session.State = sessionStateDurable
	mustNoErr(t, persistSession(root, session))

	var stderr strings.Builder
	err := executeDispatch(dispatchExecution{
		Root: root, Project: &config.ProjectConfig{Root: root}, Target: targetMeta{Name: session.Agent},
		Version: "corrupted", Run: run, Session: session, Mode: dispatchModeFresh, Stderr: &stderr,
	})
	requireDispatchExitCode(t, err, ExitUnavailable)
	if stderr.Len() != 0 {
		t.Fatalf("rejected run announced a session: %q", stderr.String())
	}
	retained := mustLoadSession(t, root, session.Name)
	if retained.State == sessionStateDurable || retained.ProviderSessionID != "" {
		t.Fatalf("mapping still advertises an uncreated provider session: %#v", retained)
	}
	if retained.RunID != run.Record.ID {
		t.Fatalf("mapping lost run history: %#v", retained)
	}
	record, err := loadRunRecord(root, run.Record.ID)
	mustNoErr(t, err)
	if record.State != dispatchStateFailed || record.RecoveryState != recoveryRetrySafe ||
		!record.TerminationConfirmed || !strings.Contains(record.TerminalReason, "not a semantic version") {
		t.Fatalf("pre-start failure record = %#v", record)
	}
}

func TestResumeFailureWithUnclearedLaunchIntentIsNotRetrySafe(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeResume)
	if err != nil {
		t.Fatal(err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatal(err)
	}
	run.Record.State = dispatchStateStarting
	run.Record.ProviderSessionID = "inherited-provider-id"
	run.Record.ProviderLaunchIntent = true
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	// This is the evidence and error shape left when cmd.Start and persisting
	// clearance of its launch intent both fail.
	cause := errors.Join(
		&preStartFailure{err: exitError(ExitTargetFailure, "provider start failed")},
		exitError(ExitConfig, "clear dispatch launch intent after start failure"),
	)
	if isSafePreStartFailure(run.Record, cause) {
		t.Fatal("a worker could retry while launch intent is still recorded")
	}
	err = finishDispatchFailure(dispatchExecution{Root: root, Run: run, Session: session, Mode: dispatchModeResume}, cause)
	requireDispatchExitCode(t, err, ExitTargetFailure)
	record, err := loadRunRecord(root, run.Record.ID)
	if err != nil || record.State != dispatchStateFailed || record.RecoveryState != recoveryAcceptanceUnknown ||
		!record.ProviderLaunchIntent || !record.LaunchFenced || record.TerminationConfirmed ||
		record.TerminationObservation != terminationObservationUncertainLaunch {
		t.Fatalf("uncertain launch evidence was lost: %#v, %v", record, err)
	}
	mapping, err := loadSession(root, session.Name)
	if err != nil || mapping.ActiveRunID != run.Record.ID {
		t.Fatalf("uncertain launch released the conversation: %#v, %v", mapping, err)
	}
}

func TestWorkerPublishesPreStartOwnershipRefusal(t *testing.T) {
	for _, attempt := range []string{"initial", "retry"} {
		t.Run(attempt, func(t *testing.T) {
			root := t.TempDir()
			run, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			session, err := reserveSession(root, run, testDispatchSessionRetention)
			if err != nil {
				t.Fatal(err)
			}
			releaseClaim := func() {
				if err := releaseConversation(root, run.Record); err != nil {
					t.Fatal(err)
				}
			}
			if attempt == "initial" {
				releaseClaim()
			}
			project := &config.ProjectConfig{Root: root, Config: dispatchTestConfig(AgentClaude)}
			err = executeDispatch(dispatchExecution{
				Root: root, Project: project, Target: targetMeta{Name: AgentClaude},
				Version: supportedProviderVersions[AgentClaude], Run: run, Session: session, Mode: dispatchModeFresh,
				Stderr: io.Discard, Stdout: io.Discard,
				NewCommand: func(string, ...string) *exec.Cmd {
					if attempt == "initial" {
						t.Fatal("worker reached the provider without ownership")
					}
					releaseClaim()
					return exec.Command(filepath.Join(root, "missing-provider")) // #nosec G204 -- missing test executable simulates a safe start failure.
				},
			})
			requireDispatchExitCode(t, err, ExitUnavailable)
			record, err := loadRunRecord(root, run.Record.ID)
			if err != nil || record.State != dispatchStateFailed || record.RecoveryState != recoveryRetrySafe ||
				!record.TerminationConfirmed || !strings.Contains(record.TerminalReason, "no longer owns conversation") {
				t.Fatalf("worker did not finalize the ownership refusal: %#v, %v", record, err)
			}
		})
	}
}

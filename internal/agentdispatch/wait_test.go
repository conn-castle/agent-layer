package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

func TestWaitReturnsDurableCompletedResult(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newWaitTestRun(t, root)
	if err := os.WriteFile(run.Record.AnswerPath, []byte("done"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run.Record.State = dispatchStateCompleted
	run.Record.RecoveryState = recoveryResumeRequired
	run.Record.CompletedAt = &now
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	if err := releaseConversation(root, run.Record); err != nil {
		t.Fatal(err)
	}
	got := mustWait(t, WaitRequest{Root: root, ID: session.Name})
	if got.Handle != session.Name || got.State != dispatchStateCompleted || got.ResultPath != run.Record.AnswerPath {
		t.Fatalf("wait result = %#v", got)
	}
}

func TestCompletedResultPathRejectsEmptyAndNonFilePaths(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, _ := newWaitTestRun(t, root)
	for _, answerPath := range []string{"", run.Dir, t.TempDir()} {
		_, err := completedResultPath(root, RunRecord{RunEvidence: dispatchcontract.RunEvidence{ID: run.Record.ID}, AnswerPath: answerPath})
		requireDispatchExitCode(t, err, ExitConfig)
	}
}

func TestCompletedResultPathResolvesRelativePathInsideRun(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, _ := newWaitTestRun(t, root)
	if err := os.WriteFile(run.Record.AnswerPath, []byte("done"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := completedResultPath(root, RunRecord{RunEvidence: dispatchcontract.RunEvidence{ID: run.Record.ID}, AnswerPath: filepath.Base(run.Record.AnswerPath)})
	if err != nil {
		t.Fatal(err)
	}
	if path != run.Record.AnswerPath {
		t.Fatalf("completed result path = %q, want %q", path, run.Record.AnswerPath)
	}
}

func TestWaitReturnsFailedJSONAndExitCategory(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newWaitTestRun(t, root)
	now := time.Now().UTC()
	run.Record.State = dispatchStateFailed
	run.Record.CompletedAt = &now
	run.Record.TerminalReason = "authentication failed"
	run.Record.TerminalExitCode = ExitUnavailable
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	var stdout bytes.Buffer
	err := Wait(WaitRequest{Root: root, ID: session.Name, Stdout: &stdout})
	requireDispatchExitCode(t, err, ExitUnavailable)
	var got Result
	if jsonErr := json.Unmarshal(stdout.Bytes(), &got); jsonErr != nil {
		t.Fatal(jsonErr)
	}
	if got.State != dispatchStateFailed || got.Error != "authentication failed" {
		t.Fatalf("wait result = %#v", got)
	}
}

func TestWaitBlocksUntilTerminal(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newWaitTestRun(t, root)
	run.Record.State = dispatchStateRunning
	run.Record.SupervisorPID = os.Getpid()
	run.Record.SupervisorStartIdentity = ownedprocess.StartIdentity(os.Getpid())
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	done := make(chan error, 1)
	go func() { done <- Wait(WaitRequest{Root: root, ID: session.Name, Stdout: io.Discard}) }()
	select {
	case err := <-done:
		t.Fatalf("wait returned early: %v", err)
	case <-time.After(2 * dispatchWaitInterval):
	}
	current := mustLoadRun(t, root, run.Record.ID)
	now := time.Now().UTC()
	current.State = dispatchStateCancelled
	current.CompletedAt = &now
	current.TerminalReason = "cancelled"
	current.TerminalExitCode = ExitTargetFailure
	mustNoErr(t, writeRunRecord(run.Dir, &current))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestWaitYieldsRunningWithoutChangingInvocation(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newWaitTestRun(t, root)
	run.Record.State = dispatchStateRunning
	run.Record.SupervisorPID = os.Getpid()
	run.Record.SupervisorStartIdentity = ownedprocess.StartIdentity(os.Getpid())
	activity := time.Now().UTC().Add(-time.Minute)
	output := activity.Add(-time.Minute)
	run.Record.LastActivityAt = &activity
	run.Record.LastOutputAt = &output
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))

	got := mustWait(t, WaitRequest{
		Root: root, ID: session.Name,
		Timeout: 2 * dispatchWaitInterval,
	})
	if got.Handle != session.Name || got.State != dispatchStateRunning {
		t.Fatalf("wait result = %#v", got)
	}
	if got.LastActivityAt == nil || !got.LastActivityAt.Equal(activity) || got.LastOutputAt == nil || !got.LastOutputAt.Equal(output) {
		t.Fatalf("wait lost recorded activity timestamps: %#v", got)
	}
	current := mustLoadRun(t, root, run.Record.ID)
	if current.State != dispatchStateRunning {
		t.Fatalf("invocation state = %q, want running", current.State)
	}
}

// TestWaitReturnsPromptlyWhenContextIsCancelled ensures that a CLI interrupted
// with Ctrl-C stops polling without changing the provider invocation state.
func TestWaitReturnsPromptlyWhenContextIsCancelled(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newWaitTestRun(t, root)
	run.Record.State = dispatchStateRunning
	run.Record.SupervisorPID = os.Getpid()
	run.Record.SupervisorStartIdentity = ownedprocess.StartIdentity(os.Getpid())
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Wait(WaitRequest{Context: ctx, Root: root, ID: session.Name, Stdout: io.Discard})
	}()
	select {
	case err := <-done:
		t.Fatalf("wait returned before cancellation: %v", err)
	case <-time.After(2 * dispatchWaitInterval):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wait error = %v, want context cancellation", err)
		}
	case <-time.After(2 * dispatchWaitInterval):
		t.Fatal("wait did not return after cancellation")
	}
}

// TestReconcileOrphanKeepsReapedProviderWithLiveWorker guards the completion
// window: after the worker reaps the provider process, the run record still
// says running with a provably dead provider PID until the terminal record is
// written. A concurrent waiter must not terminalize the run while the worker
// is alive, or successful runs intermittently fail and lose their answers.
func TestReconcileOrphanKeepsReapedProviderWithLiveWorker(t *testing.T) {
	root := t.TempDir()
	run, _ := newWaitTestRun(t, root)
	reaped := exec.Command("true")
	prepareProviderProcessGroup(reaped)
	if err := reaped.Run(); err != nil {
		t.Fatal(err)
	}
	run.Record.State = dispatchStateRunning
	run.Record.PID = reaped.Process.Pid
	run.Record.ProcessGroupID = reaped.Process.Pid
	run.Record.ProcessStartIdentity = "reaped-provider"
	run.Record.SupervisorPID = os.Getpid()
	run.Record.SupervisorStartIdentity = ownedprocess.StartIdentity(os.Getpid())
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	record, err := tryReconcileOrphan(root, run.Record)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != dispatchStateRunning {
		t.Fatalf("live worker with reaped provider was reconciled to %q", record.State)
	}

	// Once the worker exits into zombie state, it can no longer publish results.
	zombie := exec.Command("true")
	if err := zombie.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = zombie.Wait() })
	waitForProcessZombie(t, zombie.Process.Pid)
	run.Record.SupervisorPID = zombie.Process.Pid
	if run.Record.SupervisorStartIdentity = ownedprocess.StartIdentity(zombie.Process.Pid); run.Record.SupervisorStartIdentity == "" {
		t.Fatal("could not read zombie worker start identity")
	}
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	if record, err = tryReconcileOrphan(root, run.Record); err != nil {
		t.Fatal(err)
	}
	if record.State != dispatchStateFailed || !record.TerminationConfirmed {
		t.Fatalf("zombie worker reconciled to %q, confirmed=%t", record.State, record.TerminationConfirmed)
	}
}

// TestWaitFailsInvocationAbandonedBeforeWorkerLaunch covers the only
// crash window without a self-healing process: the launching CLI died after
// claiming the run but before publishing any worker identity. Without
// launcher-identity reconciliation, wait would poll such a run forever.
func TestWaitFailsInvocationAbandonedBeforeWorkerLaunch(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newWaitTestRun(t, root)
	record, err := tryReconcileOrphan(root, run.Record)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != dispatchStatePending {
		t.Fatalf("pending run with live launcher was reconciled to %q", record.State)
	}
	run.Record.LauncherPID = 99999999
	run.Record.LauncherStartIdentity = "gone"
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	var stdout bytes.Buffer
	err = Wait(WaitRequest{Root: root, ID: session.Name, Stdout: &stdout})
	requireDispatchExitCode(t, err, ExitTargetFailure)
	var got Result
	if jsonErr := json.Unmarshal(stdout.Bytes(), &got); jsonErr != nil {
		t.Fatal(jsonErr)
	}
	if got.State != dispatchStateFailed || got.Error != "dispatch was interrupted before launching its worker" {
		t.Fatalf("wait result = %#v", got)
	}
}

func TestWaitRetainsOrphanClaimWhileDescendantsSurvive(t *testing.T) {
	root := t.TempDir()
	run, session := newWaitTestRun(t, root)
	childPath := filepath.Join(root, "child.pid")
	cmd := exec.Command("/bin/sh", "-c", `sleep 60 & echo $! > "$1"`, "sh", childPath) // #nosec G204 -- fixed test command and test-owned path.
	prepareProviderProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	waitForProviderChildPID(t, childPath)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	run.Record.State = dispatchStateRunning
	run.Record.PID = cmd.Process.Pid
	run.Record.ProcessGroupID = cmd.Process.Pid
	run.Record.ProcessStartIdentity = "reaped-leader"
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	waited := mustWait(t, WaitRequest{Root: root, ID: session.Name, Timeout: time.Millisecond, PollInterval: time.Millisecond})
	if waited.TerminationConfirmed || (waited.ConditionMet != nil && *waited.ConditionMet) {
		t.Fatalf("wait confirmed a live descendant group: %#v", waited)
	}
	observed := mustLoadRun(t, root, run.Record.ID)
	if observed.TerminationObservation != terminationObservationGroupLive || observed.TerminationAttemptError == "" {
		t.Fatalf("live descendant evidence was not persisted: %#v", observed)
	}
	current, err := loadSession(root, session.Name)
	if err != nil || current.ActiveRunID != run.Record.ID {
		t.Fatalf("orphan recovery released a live descendant claim: %#v, %v", current, err)
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForProviderProcessGroupExit(t, cmd.Process.Pid)
	requireDispatchExitCode(t, Wait(WaitRequest{Root: root, ID: session.Name}), ExitTargetFailure)
	current, err = loadSession(root, session.Name)
	if err != nil || current.ActiveRunID != "" {
		t.Fatalf("dead orphan claim was not released: %#v, %v", current, err)
	}
}

func TestWaitRecoversReusedProcessGroupWithoutSignallingIt(t *testing.T) {
	for _, state := range []string{dispatchStateRunning, dispatchStateCancelled} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			run, session := newWaitTestRun(t, root)
			unrelated := exec.Command("sleep", "60")
			prepareProviderProcessGroup(unrelated)
			if err := unrelated.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = unrelated.Process.Kill(); _ = unrelated.Wait() })
			run.Record.State = state
			run.Record.PID = unrelated.Process.Pid
			run.Record.ProcessGroupID = unrelated.Process.Pid
			run.Record.ProcessStartIdentity = "previous-owner"
			if state == dispatchStateCancelled {
				now := time.Now().UTC()
				run.Record.CompletedAt = &now
			}
			mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
			err := Wait(WaitRequest{Root: root, ID: session.Name, Timeout: time.Millisecond})
			if state == dispatchStateRunning {
				requireDispatchExitCode(t, err, ExitTargetFailure)
			} else if err != nil {
				t.Fatal(err)
			}
			wantActive := ""
			if state == dispatchStateCancelled {
				// Cancelled waits are idempotent reads. A replacement claim is
				// the boundary that checks whether cancelled work still lives.
				replacement, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeResume)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := claimConversationWithMaxDepth(root, session.Name, replacement.Record.ID, "", 0, 0); err != nil {
					t.Fatal(err)
				}
				wantActive = replacement.Record.ID
			}
			current, err := loadSession(root, session.Name)
			if err != nil || current.ActiveRunID != wantActive {
				t.Fatalf("reused group prevented claim recovery: %#v, %v", current, err)
			}
			if err := unrelated.Process.Signal(syscall.Signal(0)); err != nil {
				t.Fatalf("recovery signalled an unrelated process: %v", err)
			}
		})
	}
}

func TestWaitRejectsUnknownHandle(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	err := Wait(WaitRequest{Root: root, ID: "missing-handle", Stdout: io.Discard})
	var dispatchErr *ExitError
	if !errors.As(err, &dispatchErr) || dispatchErr.Code != ExitUsage {
		t.Fatalf("error = %v", err)
	}
}

func newWaitTestRun(t *testing.T, root string) (*dispatchRun, Session) {
	t.Helper()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatal(err)
	}
	return run, session
}

// checkWaitParity proves the typed wait reports what the CLI wait writes,
// except that a failed invocation is data rather than an error.
func checkWaitParity(t *testing.T, root, handle, condition string, exit int) Result {
	t.Helper()
	var out bytes.Buffer
	err := Wait(WaitRequest{Root: root, Handle: handle, Condition: condition, Stdout: &out, Timeout: 50 * time.Millisecond})
	if exit == 0 {
		mustNoErr(t, err)
	} else {
		requireDispatchExitCode(t, err, exit)
	}
	got, err := WaitInvocation(WaitRequest{Root: root, Handle: handle, Condition: condition, Timeout: 50 * time.Millisecond})
	mustNoErr(t, err)
	require.Equal(t, decodeResultJSON(t, out.Bytes()), *got)
	return *got
}

// TestWaitReportsRunningWithoutTouchingTheDispatch proves expiry is reported as
// `running` and the provider invocation is left exactly as it was.
func TestWaitReportsRunningWithoutTouchingTheDispatch(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, dispatchSession := newRunningTestRun(t, root)
	result := checkWaitParity(t, root, dispatchSession.Name, "", 0)
	require.Equal(t, new(false), result.ConditionMet)
	require.False(t, result.TerminationConfirmed)
	if result.Handle != dispatchSession.Name || result.State != dispatchStateRunning {
		t.Fatalf("wait result = %#v, want running handle %q", result, dispatchSession.Name)
	}
	current := mustLoadRun(t, root, run.Record.ID)
	if current.State != dispatchStateRunning {
		t.Fatalf("invocation state = %q, want running", current.State)
	}
}

func TestWaitReportsTerminalFailureAsData(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	now := time.Now().UTC()
	run, session := newWaitTestRun(t, root)
	run.Record.State, run.Record.CompletedAt = dispatchStateFailed, &now
	run.Record.TerminalReason, run.Record.TerminalExitCode = "authentication failed", ExitUnavailable
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	failed := checkWaitParity(t, root, session.Name, "", ExitUnavailable)
	require.Equal(t, dispatchStateFailed, failed.State)
	require.Equal(t, "authentication failed", failed.Error)
	require.Equal(t, new(true), failed.ConditionMet)
	require.True(t, failed.TerminationConfirmed)
	require.Equal(t, failed, checkWaitParity(t, root, session.Name, waitConditionTerminationConfirmed, 0))

	run, session = newWaitTestRun(t, root)
	run.Record.State, run.Record.CompletedAt = dispatchStateInterrupted, &now
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	interrupted := checkWaitParity(t, root, session.Name, "", ExitTargetFailure)
	require.Equal(t, dispatchStateFailed, interrupted.State)
	require.Equal(t, "dispatch invocation failed without a recorded reason", interrupted.Error)
	require.Equal(t, new(true), interrupted.ConditionMet)
	require.True(t, interrupted.TerminationConfirmed)
}

func TestWaitTerminationTimeoutKeepsFailure(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newRunningTestRun(t, root)
	now := time.Now().UTC()
	run.Record.State, run.Record.CompletedAt, run.Record.TerminalReason = dispatchStateFailed, &now, "still stopping"
	run.Record.PID, run.Record.ProcessGroupID = os.Getpid(), os.Getpid()
	run.Record.ProcessStartIdentity, run.Record.ProviderLaunchIntent = ownedprocess.StartIdentity(os.Getpid()), true
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	got := checkWaitParity(t, root, session.Name, waitConditionTerminationConfirmed, 0)
	require.Equal(t, dispatchStateFailed, got.State)
	require.Equal(t, "still stopping", got.Error)
	require.Equal(t, new(false), got.ConditionMet)
	require.False(t, got.TerminationConfirmed)
}

// TestWaitHonorsTransitionDuringFinalPoll changes the record while the CLI wait
// sleeps in its only poll. The result must match the typed wait that follows,
// which starts after the transition.
func TestWaitHonorsTransitionDuringFinalPoll(t *testing.T) {
	for _, tc := range []struct {
		name, condition, state string
		exit                   int
		confirmed, met         bool
	}{
		{"completed", waitConditionTerminal, dispatchStateCompleted, 0, false, true},
		{"failed", waitConditionTerminal, dispatchStateFailed, ExitUnavailable, false, true},
		{"termination confirmed", waitConditionTerminationConfirmed, dispatchStateCompleted, 0, true, true},
		{"termination unconfirmed", waitConditionTerminationConfirmed, dispatchStateFailed, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := writeDispatchRepo(t, dispatchRepoConfig{})
				run, session := newRunningTestRun(t, root)
				mustNoErr(t, os.WriteFile(run.Record.AnswerPath, []byte("done"), 0o600))
				// A live provider keeps termination unconfirmed unless the record says otherwise.
				run.Record.PID, run.Record.ProcessGroupID = os.Getpid(), os.Getpid()
				run.Record.ProcessStartIdentity, run.Record.ProviderLaunchIntent = ownedprocess.StartIdentity(os.Getpid()), true
				time.AfterFunc(25*time.Millisecond, func() {
					now := time.Now().UTC()
					run.Record.State, run.Record.CompletedAt, run.Record.RecoveryState = tc.state, &now, recoveryResumeRequired
					run.Record.TerminalExitCode = tc.exit
					if tc.confirmed {
						run.Record.LaunchFenced, run.Record.TerminationConfirmed, run.Record.TerminationConfirmedAt = true, true, &now
					}
					if err := writeRunRecord(run.Dir, &run.Record); err != nil {
						t.Error(err)
					}
				})
				got := checkWaitParity(t, root, session.Name, tc.condition, tc.exit)
				require.Equal(t, tc.state, got.State)
				require.Equal(t, &tc.met, got.ConditionMet)
				require.Equal(t, tc.confirmed, got.TerminationConfirmed)
				require.Equal(t, tc.state == dispatchStateCompleted, got.ResultPath == run.Record.AnswerPath)
			})
		})
	}
}

func TestWaitRejectsInvalidCondition(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	_, session := newWaitTestRun(t, root)
	var out bytes.Buffer
	requireDispatchExitCode(t, Wait(WaitRequest{Root: root, Handle: session.Name, Condition: "invalid", Stdout: &out}), ExitUsage)
	require.Empty(t, out.String())
}

func newRunningTestRun(t *testing.T, root string) (*dispatchRun, Session) {
	t.Helper()
	run, session := newWaitTestRun(t, root)
	run.Record.State = dispatchStateRunning
	run.Record.SupervisorPID = os.Getpid()
	run.Record.SupervisorStartIdentity = ownedprocess.StartIdentity(os.Getpid())
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	return run, session
}

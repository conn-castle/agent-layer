package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/testutil"
)

// TestReservedStartInterruptedMidLaunchIsNeverRelaunched covers the crash
// window the CLI cannot reproduce: a start that claimed its reservation dies
// before its worker exists. The repeat start must resolve that invocation
// through launch recovery and return it rather than launching again.
func TestReservedStartInterruptedMidLaunchIsNeverRelaunched(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := filepath.Join(t.TempDir(), "bin")
	writeDispatchStub(t, binDir, "codex", `printf '{"type":"item.completed","item":{"type":"agent_message","text":"answer"}}\n'`)
	reservation := mustReserve(t, ReserveOptions{Root: root})
	start := func(stdout *bytes.Buffer, launcher workerLauncher) error {
		opts := testStartOpts(root, reservation.Handle, "Reserved work", launcher)
		opts.Stdout, opts.LookPath = stdout, mockLookPath(binDir)
		return Start(opts)
	}

	crashDuringWorkerLaunch(t, root, func(launch workerLauncher) error { return start(&bytes.Buffer{}, launch) })

	var repeated bytes.Buffer
	err := start(&repeated, refuseWorkerLaunch(t, "repeated start launched a second worker"))
	requireDispatchExitCode(t, err, ExitReservationAlreadyStarted)
	if repeated.Len() != 0 {
		t.Fatalf("repeated start returned success output: %s", repeated.String())
	}
	var waited bytes.Buffer
	err = Wait(WaitRequest{Root: root, InvocationID: reservation.InvocationID, Stdout: &waited, Timeout: 2 * time.Second})
	requireDispatchExitCode(t, err, ExitTargetFailure)
	var result Result
	if err := json.Unmarshal(waited.Bytes(), &result); err != nil || result.State != dispatchStateFailed {
		t.Fatalf("wait after interrupted launch = %q, %v", waited.String(), err)
	}
	record := mustLoadRun(t, root, reservation.InvocationID)
	if record.RecoveryState != recoveryAcceptanceUnknown || !record.LaunchFenced {
		t.Fatalf("interrupted reservation recovery = %q fenced=%t", record.RecoveryState, record.LaunchFenced)
	}
}

func reserveInTest(t *testing.T, root string) Result {
	t.Helper()
	return mustReserve(t, ReserveOptions{Root: root})
}

func TestPreparationFailuresLeaveReservationStartable(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"start", "continue"} {
		t.Run(command, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			var stdout bytes.Buffer
			var launches atomic.Int32
			launcher := fakeWorkerLauncher(&launches)
			var launch func(context.Context) error
			// A cancellation observed under the claim locks must leave the same
			// reservation available for the subsequent public calls.
			claimCtx, cancelClaim := context.WithCancel(t.Context())
			defer cancelClaim()
			var claimErr error
			if command == "start" {
				reservation := reserveInTest(t, root)
				_, _, claimErr = claimReservation(claimCtx, root, reservation.InvocationID, func(*RunRecord) { cancelClaim() })
				launch = func(ctx context.Context) error {
					return Start(StartOptions{
						Context: ctx, Root: root, Agent: AgentClaude, Reservation: &reservation.Handle, Prompt: "Reserved work",
						Stdout: &stdout, Env: []string{}, LookPath: alwaysFound,
						VersionLookup: supportedVersionsLookup, launchWorker: launcher,
					})
				}
			} else {
				session, _ := completedConversationForTest(t, root, AgentClaude, runtimeSessionID, false)
				reservation := reserveContinuationInTest(t, root, session.Name)
				_, _, _, claimErr = claimContinuationReservationWithMaxDepth(claimCtx, root, session.Name, reservation.InvocationID, 0, 0,
					func(*RunRecord, Session, RunRecord) { cancelClaim() }, writeJSONAtomic)
				launch = func(ctx context.Context) error {
					return Continue(ContinueOptions{
						Context: ctx, Root: root, Reservation: &reservation.InvocationID, Prompt: "Reserved work",
						Stdout: &stdout, Env: []string{}, LookPath: alwaysFound,
						VersionLookup: supportedVersionsLookup, launchWorker: launcher,
					})
				}
			}
			requireDispatchExitCode(t, claimErr, ExitUnavailable)
			testutil.AssertCanceledLockWaitPreservesProject(t, root, launch)

			path := filepath.Join(root, ".agent-layer", "config.toml")
			original := readTestFile(t, path)
			malformed := original + "\n[agents.claude.agent_specific.env]\nDISPATCH_FIXTURE = 123\n"
			mustNoErr(t, os.WriteFile(path, []byte(malformed), 0o600)) // #nosec G703 -- test-owned config path.
			requireDispatchExitCode(t, launch(t.Context()), ExitConfig)
			if launches.Load() != 0 || stdout.Len() != 0 {
				t.Fatalf("malformed config published a launch: launches=%d stdout=%q", launches.Load(), stdout.String())
			}

			mustNoErr(t, os.WriteFile(path, []byte(original), 0o600)) // #nosec G703 -- test-owned config path.
			// Cancel while sync reads its first input. The remaining writes must
			// finish together, but the reservation must still be available.
			block := filepath.Join(root, ".agent-layer", "gitignore.block")
			data := readTestFile(t, block)
			mustNoErr(t, os.Remove(block))
			fifo := testutil.MakeFIFO(t, block, false)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			writer := promptFileWriter(t, fifo, func(fd int) error {
				cancel()
				return writePromptFileBytes(fd, []byte(data))
			})
			err := testutil.BoundedFIFO(t, fifo, func() error { return launch(ctx) })
			joinPromptFileWriter(t, writer)
			requireDispatchExitCode(t, err, ExitUnavailable)
			if !errors.Is(err, context.Canceled) || launches.Load() != 0 || stdout.Len() != 0 {
				t.Fatalf("cancelled sync: err=%v launches=%d stdout=%q", err, launches.Load(), stdout.String())
			}
			assertFileContains(t, filepath.Join(root, "AGENTS.md"), "base")
			_, err = os.Stat(filepath.Join(root, ".codex", "config.toml"))
			mustNoErr(t, err)

			mustNoErr(t, os.Remove(fifo))
			writeTestFile(t, block, data, 0o600)
			mustNoErr(t, launch(t.Context()))
			if launches.Load() != 1 {
				t.Fatalf("worker launches after retry = %d, want 1", launches.Load())
			}
		})
	}
}

// TestReservedStartLaunchesOnce proves that concurrent starts claim the
// reservation once and every later start fails without launching.
func TestReservedStartLaunchesOnce(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	reservation := reserveInTest(t, root)
	var launches atomic.Int32
	launcher := fakeWorkerLauncher(&launches)
	start := func(agent string, prompt string) (Result, error) {
		var stdout bytes.Buffer
		opts := testStartOpts(root, reservation.Handle, prompt, launcher)
		opts.Agent, opts.Stdout = agent, &stdout
		err := Start(opts)
		var result Result
		if err == nil {
			if decodeErr := json.Unmarshal(stdout.Bytes(), &result); decodeErr != nil {
				t.Errorf("start wrote invalid JSON %q: %v", stdout.String(), decodeErr)
			}
		}
		return result, err
	}

	const concurrent = 8
	results := make([]Result, concurrent)
	errs := make([]error, concurrent)
	var group sync.WaitGroup
	for index := range concurrent {
		group.Add(1)
		go func() {
			defer group.Done()
			results[index], errs[index] = start(AgentCodex, "Reserved work")
		}()
	}
	group.Wait()
	already := 0
	started := 0
	for index := range concurrent {
		if errs[index] == nil {
			started++
			if results[index].InvocationID != reservation.InvocationID || results[index].Handle != reservation.Handle {
				t.Fatalf("concurrent start %d returned %#v, want reservation %#v", index, results[index], reservation)
			}
			continue
		}
		requireDispatchExitCode(t, errs[index], ExitReservationAlreadyStarted)
		already++
	}
	if got := launches.Load(); got != 1 || started != 1 || already != concurrent-1 {
		t.Fatalf("concurrent starts launched %d workers with %d successes and %d already started errors, want 1, 1, and %d", got, started, already, concurrent-1)
	}

	// A second start is rejected regardless of whether its arguments match.
	for _, repeat := range []struct{ agent, prompt string }{{"Codex", "Reserved work"}, {AgentCodex, "Reserved work\n"}} {
		result, err := start(repeat.agent, repeat.prompt)
		requireDispatchExitCode(t, err, ExitReservationAlreadyStarted)
		if result.InvocationID != "" {
			t.Fatalf("repeated start %#v = %#v, %v", repeat, result, err)
		}
	}
	_, err := start(AgentCodex, "Different work")
	requireDispatchExitCode(t, err, ExitReservationAlreadyStarted)
	if got := launches.Load(); got != 1 {
		t.Fatalf("repeated starts launched %d workers, want 1", got)
	}
}

// TestContinueExplainsInterruptedReservedStart covers a start that claimed its
// reservation before recording the conversation: a live claim stays unavailable,
// while a dead launcher reports ExitContinuationAcceptanceUnknown instead of
// claiming the reservation never started.
func TestContinueExplainsInterruptedReservedStart(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	reservation := reserveInTest(t, root)
	if _, claimed, err := claimReservation(t.Context(), root, reservation.InvocationID, func(current *RunRecord) {
		current.Agent = AgentCodex
	}); err != nil || !claimed {
		t.Fatalf("claim reservation = %t, %v", claimed, err)
	}
	opts := testContinueOpts(root, reservation.Handle, "More", nil)
	err := Continue(opts)
	requireDispatchExitCode(t, err, ExitUnavailable)
	if !strings.Contains(err.Error(), "already active") {
		t.Fatalf("continue during live reserved start claim = %v, want ExitUnavailable", err)
	}
	mustUpdateRun(t, root, reservation.InvocationID, markLauncherDead)
	err = Continue(opts)
	requireDispatchExitCode(t, err, ExitContinuationAcceptanceUnknown)
	if strings.Contains(err.Error(), "never started") || !strings.Contains(err.Error(), reservation.InvocationID) {
		t.Fatalf("continue after an interrupted reserved start = %v", err)
	}
	// An expired unstarted reservation is retired on disk and reports exit 81.
	expiredRes := reserveInTest(t, root)
	mustUpdateRun(t, root, expiredRes.InvocationID, markReservationExpired)
	opts.Handle = expiredRes.Handle
	requireDispatchExitCode(t, Continue(opts), ExitReservationExpired)
	retired := mustLoadRun(t, root, expiredRes.InvocationID)
	if retired.State != dispatchStateCancelled || retired.TerminalReason != terminalReasonReservationExpired || !retired.TerminationConfirmed {
		t.Fatalf("expired reservation not retired on disk: %#v", retired)
	}
	// An unconfigured direct start (before settings are persisted) also fails closed.
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	mustNoErr(t, err)
	unconfigured, err := reserveSession(root, run, testDispatchSessionRetention)
	mustNoErr(t, err)
	opts.Handle = unconfigured.Name
	requireDispatchExitCode(t, Continue(opts), ExitUnavailable)
	mustUpdateRun(t, root, run.Record.ID, markLauncherDead)
	requireDispatchExitCode(t, Continue(opts), ExitContinuationAcceptanceUnknown)
	requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &unconfigured.Name}), ExitContinuationAcceptanceUnknown)

	// Pre-upgrade bare "pending" mappings (no origin or settings saved) also fail
	// closed, including after a pre-upgrade `reserve --continue` saved MaxDepth
	// or an interrupted pre-upgrade continuation advanced RunID.
	for _, tc := range []struct {
		sandbox                  string
		reserved, interruptedTry bool
	}{
		{sandbox: ""},
		{sandbox: SandboxIsolated},
		{sandbox: "", reserved: true},
		{sandbox: "", interruptedTry: true},
	} {
		legacyRun, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
		mustNoErr(t, err)
		legacy, err := reserveSession(root, legacyRun, testDispatchSessionRetention)
		mustNoErr(t, err)
		legacyRun.Record.Sandbox = tc.sandbox
		legacyRun.Record.PromptDelivery = promptNotDelivered
		settleRecord(&legacyRun.Record, dispatchStateFailed, recoveryRetrySafe)
		mustNoErr(t, writeRunRecord(legacyRun.Dir, &legacyRun.Record))
		legacy.State, legacy.ActiveRunID = sessionStatePending, ""
		cont := testContinueOpts(root, legacy.Name, "Follow-up", refuseWorkerLaunch(t, "legacy bare mapping continued"))
		if tc.reserved {
			legacyRes, err := newReservedContinuationRun(root, legacy, legacyRun.Record.ID, dispatchModeFresh, time.Now().UTC().Add(time.Hour))
			mustNoErr(t, err)
			legacy.MaxDepth = 2
			legacy.ContinuationReservationID = legacyRes.Record.ID
			cont.Handle = ""
			cont.Reservation = &legacyRes.Record.ID
		}
		if tc.interruptedTry {
			retryRun, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
			mustNoErr(t, err)
			retryRun.Record.Name = legacy.Name
			retryRun.Record.PreviousRunID = legacyRun.Record.ID
			retryRun.Record.PromptDelivery = promptNotDelivered
			markLauncherDead(&retryRun.Record)
			mustNoErr(t, writeRunRecord(retryRun.Dir, &retryRun.Record))
			legacy.RunID, legacy.ActiveRunID = retryRun.Record.ID, retryRun.Record.ID
		}
		mustNoErr(t, persistSession(root, legacy))
		requireDispatchExitCode(t, Continue(cont), ExitContinuationAcceptanceUnknown)
		if !tc.reserved {
			requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &legacy.Name}), ExitContinuationAcceptanceUnknown)
		}
	}
}

// TestRepeatedStartAfterInterruptedClaimGuidesInspect covers the crash window
// after claimReservation and before claimReservedSession: a later start must
// fail without launching and tell the caller to inspect before continuing.
func TestRepeatedStartAfterInterruptedClaimGuidesInspect(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	reservation := reserveInTest(t, root)
	if _, claimed, err := claimReservation(t.Context(), root, reservation.InvocationID, func(current *RunRecord) {
		current.Agent = AgentCodex
	}); err != nil || !claimed {
		t.Fatalf("claim reservation = %t, %v", claimed, err)
	}
	var stdout bytes.Buffer
	opts := testStartOpts(root, reservation.Handle, "Reserved work", refuseWorkerLaunch(t, "repeated start launched a worker"))
	opts.Stdout = &stdout
	err := Start(opts)
	requireDispatchExitCode(t, err, ExitReservationAlreadyStarted)
	if stdout.Len() != 0 {
		t.Fatalf("repeated start returned success output: %s", stdout.String())
	}
	message := err.Error()
	if !strings.Contains(message, "already started") || !strings.Contains(message, "`al dispatch inspect "+reservation.Handle+"`") || !strings.Contains(message, "continue only when available") {
		t.Fatalf("already-started guidance = %q, want inspect-then-continue-when-available", message)
	}
	if strings.Contains(message, "wait for it to finish, then use") {
		t.Fatalf("already-started guidance still promised continue: %q", message)
	}
}

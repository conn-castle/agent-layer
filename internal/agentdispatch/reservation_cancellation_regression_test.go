package agentdispatch

import (
	"strings"
	"testing"
)

// TestCancelledReservationCannotReopenSession exercises cancellation between
// the run claim and session claim, both before and after active claim cleanup.
func TestCancelledReservationCannotReopenSession(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		name := "before_cleanup"
		if cleanup {
			name = "after_cleanup"
		}
		t.Run(name, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			reservation := reserveInTest(t, root)
			if _, claimed, err := claimReservation(t.Context(), root, reservation.InvocationID, func(record *RunRecord) {
				record.Agent = AgentCodex
			}); err != nil || !claimed {
				t.Fatalf("claim reservation = %t, %v", claimed, err)
			}
			if cleanup {
				mustCancel(t, CancelRequest{Root: root, InvocationID: reservation.InvocationID})
			} else if _, _, _, err := beginCancellation(root, reservation.InvocationID, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := claimReservedSession(runOptions{Root: root}, reservation.Handle, reservation.InvocationID, AgentCodex, 3, nil); err == nil {
				t.Fatal("cancelled reservation reopened its session")
			}
			session := mustLoadSession(t, root, reservation.Handle)
			if session.State != sessionStateReserved || (cleanup && session.ActiveRunID != "") {
				t.Fatalf("cancelled reservation session = %#v", session)
			}
			err := Continue(ContinueOptions{Root: root, Handle: reservation.Handle, Prompt: "More", Env: []string{}, LookPath: alwaysFound})
			requireDispatchExitCode(t, err, ExitContinuationAcceptanceUnknown)
			if !strings.Contains(err.Error(), "reserved start") {
				t.Fatalf("continue cancelled reservation = %v", err)
			}
		})
	}
}

// TestCancelSettlesReservationExpiry verifies cancellation is the first
// observer of expiry, and repeated cancellation preserves the expired result.
func TestCancelSettlesReservationExpiry(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "unexpired"
		wantReason, wantCode := terminalReasonCancelledByCaller, ExitReservationCancelled
		if expired {
			name = "expired"
			wantReason, wantCode = terminalReasonReservationExpired, ExitReservationExpired
		}
		t.Run(name, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			reservation := reserveInTest(t, root)
			if expired {
				mustUpdateRun(t, root, reservation.InvocationID, markReservationExpired)
			}
			for range 2 {
				mustCancel(t, CancelRequest{Root: root, InvocationID: reservation.InvocationID})
			}
			record := mustLoadRun(t, root, reservation.InvocationID)
			if record.TerminalReason != wantReason || !record.TerminationConfirmed || !record.LaunchFenced {
				t.Fatalf("cancelled reservation = %#v", record)
			}
			session := mustLoadSession(t, root, reservation.Handle)
			if session.ActiveRunID != "" {
				t.Fatalf("cancel retained active claim %q", session.ActiveRunID)
			}
			requireDispatchExitCode(t, Start(StartOptions{Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Work", Reservation: &reservation.Handle, Env: []string{}, launchWorker: refuseWorkerLaunch(t, "cancelled reservation launched a worker")}), wantCode)
			requireDispatchExitCode(t, Continue(ContinueOptions{Root: root, Handle: reservation.Handle, Prompt: "More", Env: []string{}, LookPath: alwaysFound}), wantCode)
			handle := reservation.Handle
			requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &handle}), wantCode)
		})
	}
}

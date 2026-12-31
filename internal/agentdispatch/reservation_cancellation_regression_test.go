package agentdispatch

import (
	"errors"
	"strings"
	"testing"
	"time"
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
				if err := Cancel(CancelRequest{Root: root, InvocationID: reservation.InvocationID}); err != nil {
					t.Fatal(err)
				}
			} else if _, _, _, err := beginCancellation(root, reservation.InvocationID, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := claimReservedSession(root, reservation.Handle, reservation.InvocationID, AgentCodex, "", "", 3, nil, nil, "", "", nil); err == nil {
				t.Fatal("cancelled reservation reopened its session")
			}
			session := mustLoadSession(t, root, reservation.Handle)
			if session.State != sessionStateReserved || (cleanup && session.ActiveRunID != "") {
				t.Fatalf("cancelled reservation session = %#v", session)
			}
			err := Continue(ContinueOptions{Root: root, Handle: reservation.Handle, Prompt: "More", Env: []string{}, LookPath: alwaysFound})
			var exitErr *ExitError
			if !errors.As(err, &exitErr) || exitErr.Code != ExitContinuationAcceptanceUnknown || !strings.Contains(err.Error(), "reserved start") {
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
				if _, err := updateRunEvidence(filepathForRun(root, reservation.InvocationID), func(record *RunRecord) error {
					past := time.Now().UTC().Add(-time.Minute)
					record.ReservationExpiresAt = &past
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := Cancel(CancelRequest{Root: root, InvocationID: reservation.InvocationID}); err != nil {
					t.Fatal(err)
				}
			}
			record := mustLoadRun(t, root, reservation.InvocationID)
			if record.TerminalReason != wantReason || !record.TerminationConfirmed || !record.LaunchFenced {
				t.Fatalf("cancelled reservation = %#v", record)
			}
			session := mustLoadSession(t, root, reservation.Handle)
			if session.ActiveRunID != "" {
				t.Fatalf("cancel retained active claim %q", session.ActiveRunID)
			}
			err := Start(StartOptions{Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Work", Reservation: &reservation.Handle, Env: []string{}, launchWorker: refuseWorkerLaunch(t, "cancelled reservation launched a worker")})
			var exitErr *ExitError
			if !errors.As(err, &exitErr) || exitErr.Code != wantCode {
				t.Fatalf("start cancelled reservation = %v, want exit %d", err, wantCode)
			}
			err = Continue(ContinueOptions{Root: root, Handle: reservation.Handle, Prompt: "More", Env: []string{}, LookPath: alwaysFound})
			if !errors.As(err, &exitErr) || exitErr.Code != wantCode {
				t.Fatalf("continue retired reservation = %v, want exit %d", err, wantCode)
			}
			handle := reservation.Handle
			err = Reserve(ReserveOptions{Root: root, ContinueHandle: &handle})
			if !errors.As(err, &exitErr) || exitErr.Code != wantCode {
				t.Fatalf("reserve --continue retired reservation = %v, want exit %d", err, wantCode)
			}
		})
	}
}

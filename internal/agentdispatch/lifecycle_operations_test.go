package agentdispatch

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReconcileDoesNotTerminalizeRunWithUnprovableOwnership(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reserveSession(root, run, testDispatchSessionRetention); err != nil {
		t.Fatal(err)
	}
	run.Record.State = dispatchStateRunning
	run.Record.RecoveryState = recoveryAcceptanceUnknown
	run.Record.PID = os.Getpid()
	run.Record.ProcessStartIdentity = ""
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}

	record, err := tryReconcileOrphan(root, run.Record)
	if err != nil {
		t.Fatalf("tryReconcileOrphan: %v", err)
	}
	if record.State != dispatchStateRunning {
		t.Fatalf("unprovable ownership was terminalized to %q", record.State)
	}
	current, err := loadRunRecord(root, run.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != dispatchStateRunning {
		t.Fatalf("unprovable ownership was terminalized on disk to %q", current.State)
	}

	// An invalid PID makes observation fail without proving the run dead.
	current.PID = -1
	if err := writeRunRecord(run.Dir, &current); err != nil {
		t.Fatal(err)
	}
	record, err = tryReconcileOrphan(root, current)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != dispatchStateRunning || record.LaunchFenced || record.TerminationConfirmed ||
		!strings.Contains(record.TerminationAttemptError, "invalid process ID -1") {
		t.Fatalf("lookup failure did not preserve the run and record the diagnostic: %#v", record)
	}
	repeated, err := tryReconcileOrphan(root, record)
	if err != nil || repeated.Revision != record.Revision {
		t.Fatalf("repeated lookup failure changed the run record revision: %v (got %d, want %d)", err, repeated.Revision, record.Revision)
	}
}

func TestRetentionRemovesOnlyExpiredUnreferencedTerminalEvidence(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UTC()
	old := now.Add(-testDispatchSessionRetention - time.Hour)
	makeRecord := func(state string, completed *time.Time) *dispatchRun {
		run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
		if err != nil {
			t.Fatal(err)
		}
		run.Record.State = state
		if state == dispatchStateCompleted {
			run.Record.RecoveryState = recoveryResumeRequired
		} else {
			run.Record.RecoveryState = recoveryAcceptanceUnknown
		}
		run.Record.CompletedAt = completed
		if err := writeRunRecord(run.Dir, &run.Record); err != nil {
			t.Fatal(err)
		}
		return run
	}
	expired := makeRecord(dispatchStateCompleted, &old)
	expired.Record.LaunchFenced = true
	expired.Record.TerminationConfirmed = true
	expired.Record.TerminationConfirmedAt = &old
	if err := writeJSONAtomic(filepath.Join(expired.Dir, dispatchRunFile), expired.Record); err != nil {
		t.Fatal(err)
	}
	unconfirmed := makeRecord(dispatchStateCompleted, &old)
	active := makeRecord(dispatchStateRunning, nil)
	current := makeRecord(dispatchStateCompleted, &old)
	legacyRuns := filepath.Join(root, ".agent-layer", "tmp", "runs")
	if err := os.MkdirAll(legacyRuns, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyDir := filepath.Join(legacyRuns, expired.Record.ID)
	if err := os.Rename(expired.Dir, legacyDir); err != nil {
		t.Fatal(err)
	}
	if record, err := loadRunRecord(root, expired.Record.ID); err != nil || record.ID != expired.Record.ID {
		t.Fatalf("load legacy run = %s, %v", record.ID, err)
	}
	session := Session{Name: "tiny-round-capacitor", Agent: AgentCodex, State: "durable", ProviderSessionID: runtimeSessionID, RunID: current.Record.ID, CreatedAt: now, LastUsedAt: now}
	if err := persistSession(root, session); err != nil {
		t.Fatal(err)
	}
	if err := pruneDispatchEvidence(root, now, testDispatchSessionRetention); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacyDir); !os.IsNotExist(err) {
		t.Fatalf("expired terminal evidence remains: %v", err)
	}
	for _, dir := range []string{active.Dir, current.Dir, unconfirmed.Dir} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("preserved evidence removed: %v", err)
		}
	}
}

func TestCancelEscalatesButRetainsClaimUntilOwnedProcessIsReaped(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{AgentCodex, AgentMuse} {
		t.Run(agent, func(t *testing.T) {
			t.Parallel()
			testCancelEscalatesButRetainsClaimUntilOwnedProcessIsReaped(t, agent)
		})
	}
}

func testCancelEscalatesButRetainsClaimUntilOwnedProcessIsReaped(t *testing.T, agent string) {
	root := t.TempDir()
	run, err := newDispatchRun(root, agent, supportedProviderVersions[agent], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatal(err)
	}
	readyPath := filepath.Join(t.TempDir(), "sigterm-handler-ready")
	// Ignored SIGTERM survives exec, keeping escalation deterministic without
	// orphaned sleep children whose reaping depends on the host's init process.
	cmd := exec.Command("/bin/sh", "-c", `trap '' TERM; touch "$1"; exec sleep 60`, "sh", readyPath) // #nosec G204 -- test-owned path passed as a positional argument.
	prepareProviderProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	waitStarted := false
	waitDone := make(chan error, 1)
	defer func() {
		if !stopped {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if waitStarted {
				<-waitDone
			} else {
				_ = cmd.Wait()
			}
		}
	}()
	waitForTestPath(t, readyPath)
	run.Record.State = dispatchStateRunning
	run.Record.PID = cmd.Process.Pid
	run.Record.ProcessGroupID = cmd.Process.Pid
	run.Record.ProcessStartIdentity = processStartIdentity(cmd.Process.Pid)
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	waitStarted = true
	go func() { waitDone <- cmd.Wait() }()
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- Cancel(CancelRequest{Root: root, ID: run.Record.ID}) }()
	waitForRunState(t, root, run.Record.ID, dispatchStateCancelled, 2*time.Second)
	record, err := loadRunRecord(root, run.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != dispatchStateCancelled || record.RecoveryState != recoveryAcceptanceUnknown {
		t.Fatalf("cancelled record = %#v", record)
	}
	retainedDuringGrace, err := loadSession(root, session.Name)
	if err != nil {
		t.Fatal(err)
	}
	ownership, err := ownershipForIdentity(record.PID, record.ProcessStartIdentity)
	if retainedDuringGrace.ActiveRunID != run.Record.ID || err != nil || ownership != ownershipOwned {
		t.Fatalf("cancel released a claim during the graceful shutdown window: session = %#v, record = %#v", retainedDuringGrace, record)
	}
	select {
	case err := <-cancelDone:
		if err != nil {
			t.Fatalf("Cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Cancel did not finish after bounded forced escalation")
	}
	if err := <-waitDone; err == nil {
		t.Fatal("automatically SIGKILLed test process exited successfully")
	}
	stopped = true
	released, err := loadSession(root, session.Name)
	if err != nil {
		t.Fatal(err)
	}
	if released.ActiveRunID != "" {
		t.Fatalf("cancel retained the claim after proving process-group death: %#v", released)
	}
	replacement, err := newDispatchRun(root, agent, supportedProviderVersions[agent], dispatchModeResume)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claimConversation(root, session.Name, replacement.Record.ID); err != nil {
		t.Fatalf("replace cancelled claim after process-group death proof: %v", err)
	}
	recovered, err := loadSession(root, session.Name)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.ActiveRunID != replacement.Record.ID || recovered.RunID != replacement.Record.ID {
		t.Fatalf("dead-owner recovery did not publish replacement claim: %#v", recovered)
	}
	if _, err := os.Stat(filepath.Join(run.Dir, dispatchRunFile)); err != nil {
		t.Fatalf("cancel removed evidence: %v", err)
	}
}

// TestRetentionRemovesRetiredFanoutState proves the retired synchronous
// fanout state root cannot survive as on-disk garbage after the asynchronous
// cutover: no code can create, read, or finish those manifests again.
func TestRetentionRemovesRetiredFanoutState(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, ".agent-layer", "tmp", "fanouts", "old-fanout")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "manifest.json"), []byte(`{"id":"old-fanout"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pruneDispatchEvidence(root, time.Now(), testDispatchSessionRetention); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agent-layer", "tmp", "fanouts")); !os.IsNotExist(err) {
		t.Fatalf("retired fanout state remains: %v", err)
	}
}

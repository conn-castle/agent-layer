package ownedprocess

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPIDLiveRejectsInvalidPIDs(t *testing.T) {
	pids := []int{-1, 0}
	tooLarge := int64(math.MaxInt32) + 1
	if strconv.IntSize == 64 {
		pids = append(pids, int(tooLarge))
	}
	for _, pid := range pids {
		if live, err := PIDLive(pid); live || err == nil || !strings.Contains(err.Error(), "invalid process ID") {
			t.Fatalf("PIDLive(%d) = %t, %v, want an invalid PID error", pid, live, err)
		}
		if stopped, err := GroupStopped(pid); stopped || err == nil || !strings.Contains(err.Error(), "invalid process ID") {
			t.Fatalf("GroupStopped(%d) = %t, %v, want an invalid PID error", pid, stopped, err)
		}
		if err := signalGroup(pid, 0); err == nil || !strings.Contains(err.Error(), "invalid process group ID") {
			t.Fatalf("signalGroup(%d) = %v, want an invalid PGID error", pid, err)
		}
	}
	if err := signalGroup(1, 0); err == nil || !strings.Contains(err.Error(), "invalid process group ID") {
		t.Fatalf("signalGroup(1, 0) = %v, want rejection before kill(-1)", err)
	}
	if err := TerminateGroup(nil); err == nil || !strings.Contains(err.Error(), "invalid process leader") {
		t.Fatalf("TerminateGroup(nil) = %v, want invalid leader error", err)
	}
	if err := TerminateGroup(&os.Process{Pid: 1}); err == nil || !strings.Contains(err.Error(), "invalid process group ID") {
		t.Fatalf("TerminateGroup(pid 1) = %v, want invalid PGID error", err)
	}
	if err := signalGroup(math.MaxInt32, 0); err != nil {
		t.Fatalf("absent group: %v", err)
	}
}

func TestTerminateGroup(t *testing.T) {
	release, err := RetainChildProcesses()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	}()
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	if stopped, err := GroupStopped(pgid); err != nil || stopped {
		t.Fatalf("GroupStopped(%d) = %t, %v; want running group", pgid, stopped, err)
	}
	if err := stopGroup(cmd.Process, 0); err == nil {
		t.Fatal("stopGroup(0) on running group unexpectedly succeeded")
	}
	if err := TerminateGroup(cmd.Process); err != nil {
		t.Fatalf("TerminateGroup(%d) = %v", pgid, err)
	}
	if stopped, err := GroupStopped(pgid); err != nil || !stopped {
		t.Fatalf("GroupStopped(%d) after TerminateGroup = %t, %v; want stopped", pgid, stopped, err)
	}
}

// startRecordedGroup starts a group leader that ignores SIGTERM. Until the
// caller waits, a killed leader stays a zombie that still holds its group.
func startRecordedGroup(t *testing.T) (*exec.Cmd, Group) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", `trap '' TERM; printf 'ready\n' >&3; exec sleep 30`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	ready := fixtureReadiness(t, cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ready()
	pid := cmd.Process.Pid
	group := Group{PID: pid, PGID: pid, Start: StartIdentity(pid)}
	if err := group.Verify(); err != nil {
		t.Fatal(err)
	}
	return cmd, group
}

func TestGroupNeverSignalsReusedPID(t *testing.T) {
	_, group := startRecordedGroup(t)
	recorded := group
	recorded.Start += "-other"
	for name, err := range map[string]error{
		"verify": recorded.Verify(), "signal": recorded.Signal(syscall.SIGKILL), "terminate": recorded.Terminate(0),
	} {
		if !errors.Is(err, ErrGroupIdentityMismatch) {
			t.Errorf("%s = %v, want identity mismatch", name, err)
		}
	}
	if !recorded.Reused() || group.Reused() {
		t.Errorf("reused = %t for another identity and %t for its own", recorded.Reused(), group.Reused())
	}
	// A record that never identified this group must not signal it either.
	for _, bad := range []Group{{}, {PGID: group.PGID, Start: group.Start}, {PID: group.PID, PGID: group.PGID}, {PID: math.MaxInt32, PGID: group.PGID, Start: group.Start}} {
		for name, err := range map[string]error{"verify": bad.Verify(), "signal": bad.Signal(syscall.SIGKILL), "terminate": bad.Terminate(0)} {
			if err == nil || !strings.Contains(err.Error(), "ownership identity") {
				t.Errorf("%s %+v = %v, want an identity error", name, bad, err)
			}
		}
	}
	for start, want := range map[string]Ownership{group.Start: OwnershipOwned, recorded.Start: OwnershipDead, "": OwnershipUnknown} {
		if got, err := ObserveOwnership(group.PID, start); got != want || err != nil {
			t.Errorf("ownership of %q = %q, %v, want %q", start, got, err, want)
		}
	}
	if state, err := ObservePID(group.PID); state != PIDAlive || err != nil {
		t.Fatalf("reused process = %q, %v, want it left alive", state, err)
	}
}

func TestGroupTerminateRequiresDeathProof(t *testing.T) {
	cmd, group := startRecordedGroup(t)
	want := fmt.Sprintf("provider process group %d remained live 50ms after SIGKILL", group.PGID)
	if err := group.terminate(20*time.Millisecond, 50*time.Millisecond); err == nil || err.Error() != want {
		t.Fatalf("terminate = %v, want %q", err, want)
	}
	if state, err := ObservePID(group.PID); state != PIDZombie || err != nil || !ProvenDead(group.PID, group.Start) || GroupDead(group.PGID) {
		t.Fatalf("killed leader = %q, %v, want a zombie that holds its group", state, err)
	}
	// Reaping can lag well behind SIGKILL.
	done := make(chan error, 1)
	go func() { done <- group.Terminate(0) }()
	select {
	case err := <-done:
		t.Fatalf("terminate returned before the group died: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	_ = cmd.Wait()
	if err := <-done; err != nil || !GroupDead(group.PGID) {
		t.Fatalf("terminate after reaping = %v", err)
	}
	if state, err := ObservePID(group.PID); state != PIDDead || err != nil {
		t.Fatalf("reaped leader = %q, %v", state, err)
	}
}

func TestRunOwnsDescendants(t *testing.T) {
	sentinel := exec.Command("/bin/sleep", "30")
	sentinel.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sentinel.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sentinel.Process.Kill(); _ = sentinel.Wait() }()
	for _, mode := range []string{"deadline", "exited", "closed", "nonzero"} {
		t.Run(mode, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "child")
			script := `trap '' TERM; /bin/sleep 30 & printf '%s\n' "$!" > "$1.tmp"; mv "$1.tmp" "$1"
				for i in 1 2 3 4; do echo retained; echo err >&2; done
				printf 'ready\n' >&3; `
			switch mode {
			case "exited":
				script += "exit 0"
			case "closed":
				script = `exec >/dev/null 2>&1; ` + script + "wait"
			case "nonzero":
				script += "exit 7"
			default:
				script += "wait"
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			t.Cleanup(func() {
				if data, err := os.ReadFile(pidFile); t.Failed() && err == nil { // #nosec G304 -- owned fixture PID path.
					if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
				}
			})
			var output bytes.Buffer
			cmd := exec.Command("/bin/sh", "-c", script, "fixture", pidFile)
			cmd.Stdout, cmd.Stderr = &output, &output
			awaitReady := fixtureReadiness(t, cmd)
			done := make(chan error, 1)
			joined := false
			defer func() {
				cancel()
				if !joined {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("fixture did not join after cleanup")
					}
				}
			}()
			go func() { done <- Run(ctx, cmd) }()
			// fd 3 survives closed-mode output redirection; readiness follows atomic
			// PID publication, so the PID record must still be checked.
			awaitReady()
			if data, err := os.ReadFile(pidFile); err != nil || strings.TrimSpace(string(data)) == "" { // #nosec G304 -- owned fixture PID path.
				t.Fatalf("ready fixture PID: %q, %v", data, err)
			}
			// A pre-armed deadline could preempt PID publication; cancel after readiness.
			// Run propagates ctx.Err() for both; TestRunDeadline covers real deadlines.
			if mode == "deadline" || mode == "closed" {
				timer := time.AfterFunc(300*time.Millisecond, cancel)
				defer timer.Stop()
			}
			var err error
			select {
			case err = <-done:
				joined = true
			case <-time.After(2 * time.Second):
				t.Fatal("unbounded return")
			}
			var cleanupErr *CleanupError
			if errors.As(err, &cleanupErr) {
				t.Fatalf("unexpected cleanup failure: %v", err)
			}
			if mode == "deadline" || mode == "closed" {
				if !errors.Is(err, context.Canceled) || !errors.Is(err, ctx.Err()) || strings.Contains(err.Error(), "process group") {
					t.Fatalf("context outcome: %v", err)
				}
			} else if mode == "nonzero" {
				exit, ok := err.(*exec.ExitError)
				if !ok || exit.ExitCode() != 7 || strings.Contains(err.Error(), "process group") {
					t.Fatalf("exit outcome: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			data, readErr := os.ReadFile(pidFile) // #nosec G304 -- owned fixture PID path.
			if readErr != nil {
				t.Fatal(readErr)
			}
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			state, psErr := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
			var exit *exec.ExitError
			if parseErr != nil || pid <= 0 || (psErr != nil && (!errors.As(psErr, &exit) || exit.ExitCode() != 1)) || (psErr == nil && !strings.HasPrefix(strings.TrimSpace(string(state)), "Z")) {
				t.Fatalf("child stop unproven: pid=%q parse=%v state=%q ps=%v", data, parseErr, state, psErr)
			}
			if mode != "closed" && output.String() != strings.Repeat("retained\nerr\n", 4) {
				t.Fatalf("combined output lost or reordered: %q", output.String())
			}
			if pid, err := syscall.Wait4(sentinel.Process.Pid, nil, syscall.WNOHANG, nil); err != nil || pid != 0 {
				t.Fatalf("unrelated sentinel: %v", err)
			}
		})
	}
}

func TestStartPreservesCallerOwnedOutput(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); t.Failed() && err == nil { // #nosec G304 -- owned fixture PID path.
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 && !sessionFixtureStopped(pid) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.Command("/bin/sh", "-c", `/bin/sleep 30 & printf '%s\n' "$!" > "$1.tmp"; mv "$1.tmp" "$1"; echo retained; printf 'ready\n' >&3; exit 0`, "fixture", pidFile)
	cmd.Stdout = writer
	awaitReady := fixtureReadiness(t, cmd)
	wait, err := Start(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = wait() }()
	awaitReady()
	timer := time.AfterFunc(5*time.Second, cancel)
	defer timer.Stop()
	if cmd.Stdout != writer {
		t.Fatal("caller-owned stdout was wrapped")
	}
	_ = writer.Close()
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	if err := wait(); err != nil {
		t.Fatalf("second wait: %v", err)
	}
	output, err := io.ReadAll(reader)
	if err != nil || string(output) != "retained\n" {
		t.Fatalf("output=%q err=%v", output, err)
	}
	data, err := os.ReadFile(pidFile) // #nosec G304 -- owned fixture PID path.
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 || !sessionFixtureStopped(pid) {
		t.Fatalf("child stop unproven: pid=%q err=%v", data, err)
	}
}

func TestRunDeadline(t *testing.T) {
	for _, mode := range []string{"running", "expired"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			if mode == "expired" {
				<-ctx.Done()
			}
			cmd := exec.Command("/bin/sleep", "30")
			start := time.Now()
			err := Run(ctx, cmd)
			if time.Since(start) > 2*time.Second {
				t.Fatalf("unbounded deadline return: %v", err)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline outcome: %v", err)
			}
			var cleanupErr *CleanupError
			if errors.As(err, &cleanupErr) {
				t.Fatalf("unexpected cleanup failure: %v", err)
			}
			if mode == "expired" && cmd.Process != nil {
				t.Fatal("expired context started the process")
			}
		})
	}
}

func TestRunResult(t *testing.T) {
	observeErr := errors.New("observe failed")
	cleanupErr := errors.New("stop unproven")
	waitErr := errors.New("wait failed")
	for _, tc := range []struct {
		name                                    string
		ctxErr, observeErr, cleanupErr, waitErr error
	}{
		{"success", nil, nil, nil, nil},
		{"plain wait", nil, nil, nil, waitErr},
		{"cancelled", context.Canceled, nil, nil, nil},
		{"cancelled wait", context.Canceled, nil, nil, waitErr},
		{"deadline", context.DeadlineExceeded, nil, nil, waitErr},
		{"observe", context.Canceled, observeErr, nil, waitErr},
		{"cleanup", context.Canceled, nil, cleanupErr, waitErr},
		{"both", context.Canceled, observeErr, cleanupErr, waitErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runResult(tc.ctxErr, tc.observeErr, tc.cleanupErr, tc.waitErr)
			if tc.ctxErr == nil && tc.observeErr == nil && tc.cleanupErr == nil && err != tc.waitErr {
				t.Fatalf("plain wait error changed: %v", err)
			}
			var cleanup *CleanupError
			if want := tc.observeErr != nil || tc.cleanupErr != nil; errors.As(err, &cleanup) != want {
				t.Fatalf("cleanup classification: %v want=%v", err, want)
			}
			for _, original := range []error{tc.ctxErr, tc.observeErr, tc.cleanupErr, tc.waitErr} {
				if original != nil && !errors.Is(err, original) {
					t.Errorf("result %v lost %v", err, original)
				}
			}
		})
	}
}

func TestReapBoundsLiveLeaderAndDetachesOutput(t *testing.T) {
	var output bytes.Buffer
	guard := &outputGuard{}
	cmd := exec.Command("/bin/sh", "-c", "while :; do echo retained; done")
	cmd.Stdout = guardedWriter{guard, &output}
	cmd.Stderr = guardedWriter{guard, &output}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	start := time.Now()
	// Exercise failed stop proof with a live, writing leader; SIGKILL cannot
	// reliably simulate a process stuck in uninterruptible sleep in a test.
	err := reap(cmd, guard, true)
	if err == nil || !strings.Contains(err.Error(), "reap") || time.Since(start) > 2*cleanupAllowance {
		t.Fatalf("bounded reap: %v (%v)", err, time.Since(start))
	}
	if !strings.Contains(output.String(), "retained") {
		t.Fatal("output lost before detachment")
	}
}

// TestRunPreservesSession proves a requested session has no inherited session
// leader and its retained-output child is stopped before the successful return.
func TestRunPreservesSession(t *testing.T) {
	dir := t.TempDir()
	ready, release := filepath.Join(dir, "ready"), filepath.Join(dir, "release")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var output bytes.Buffer
	cmd := exec.Command("/bin/sh", "-c", `trap '' TERM
/bin/sleep 30 &
printf '%s %s\n' "$$" "$!" > "$1.tmp"
mv "$1.tmp" "$1"
while [ ! -f "$2" ]; do /bin/sleep 0.01; done
printf 'retained\n'
exit 0`, "fixture", ready, release)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = &output, &output
	done := make(chan error, 1)
	received := false
	t.Cleanup(func() {
		cancel()
		// Only a failed test may still own live fixtures; a passing one proved
		// they stopped, so signaling could hit a reused PID.
		pids, _ := sessionFixturePIDs(ready)
		for _, pid := range pids {
			if t.Failed() && !sessionFixtureStopped(pid) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		if !received {
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Error("session fixture did not join after cleanup")
			}
		}
	})
	go func() { done <- Run(ctx, cmd) }()
	deadline := time.Now().Add(5 * time.Second)
	var pids []int
	for {
		var err error
		pids, err = sessionFixturePIDs(ready)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session fixture readiness: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	session, sessionErr := unix.Getsid(pids[0])
	if err := os.WriteFile(release+".tmp", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(release+".tmp", release); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		received = true
		if err != nil {
			t.Fatalf("session outcome: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session command blocked on retained output")
	}
	if sessionErr != nil || session != pids[0] {
		t.Fatalf("leader %d session=%d err=%v", pids[0], session, sessionErr)
	}
	if output.String() != "retained\n" {
		t.Fatalf("output lost: %q", output.String())
	}
	for _, pid := range pids {
		if !sessionFixtureStopped(pid) {
			t.Errorf("session process %d still running after Run returned", pid)
		}
	}
}

// sessionFixturePIDs accepts a complete atomic readiness record for both PIDs.
func sessionFixturePIDs(path string) ([]int, error) {
	content, err := os.ReadFile(path) // #nosec G304 -- owned fixture readiness path.
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(content))
	if len(fields) != 2 || !strings.HasSuffix(string(content), "\n") {
		return nil, errors.New("incomplete session readiness record")
	}
	pids := make([]int, 2)
	for i, field := range fields {
		pids[i], err = strconv.Atoi(field)
		if err != nil || pids[i] <= 0 {
			return nil, errors.New("invalid session fixture PID")
		}
	}
	return pids, nil
}

// TestNextObservationDelay keeps initial checks quick and long-running checks
// capped at the existing steady interval.
func TestNextObservationDelay(t *testing.T) {
	var delay time.Duration
	for i, want := range []time.Duration{5, 10, 20, 40, 80, 160, 250, 250, 250} {
		delay = nextObservationDelay(delay)
		if delay != want*time.Millisecond {
			t.Fatalf("delay %d: got %s, want %s", i, delay, want*time.Millisecond)
		}
	}
}

// sessionFixtureStopped accepts vanished, zombie and dead fixture processes.
func sessionFixtureStopped(pid int) bool {
	state, err := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		var exit *exec.ExitError
		return errors.As(err, &exit) && exit.ExitCode() == 1
	}
	stat := strings.TrimSpace(string(state))
	return stat == "" || strings.ContainsAny(stat[:1], "ZXx")
}

// fixtureReadiness uses fd 3 so closing stdout/stderr cannot hide readiness.
func fixtureReadiness(t *testing.T, cmd *exec.Cmd) func() {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	cmd.ExtraFiles = []*os.File{writer}
	return func() {
		t.Helper()
		if err := reader.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		line := make([]byte, len("ready\n"))
		if _, err := io.ReadFull(reader, line); err != nil || string(line) != "ready\n" {
			t.Fatalf("fixture readiness: %q, %v", line, err)
		}
	}
}

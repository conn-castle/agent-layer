// Package ownedprocess runs commands in owned process groups and stops and joins
// the whole group before its wait returns. It also identifies and stops groups
// recorded by an earlier process.
package ownedprocess

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	cleanupAllowance       = time.Second
	firstObservationDelay  = 5 * time.Millisecond
	steadyObservationDelay = 250 * time.Millisecond
	stopPollInterval       = 10 * time.Millisecond
)

// nextObservationDelay doubles short initial waits up to the steady interval.
func nextObservationDelay(previous time.Duration) time.Duration {
	if previous == 0 {
		return firstObservationDelay
	}
	return min(previous*2, steadyObservationDelay)
}

// CleanupError reports failed observation of the owned leader or failed proof
// that the leader and its group stopped.
type CleanupError struct{ Err error }

func (e *CleanupError) Error() string { return "owned process cleanup failed: " + e.Err.Error() }

func (e *CleanupError) Unwrap() error { return e.Err }

// PIDLive reports whether a process has any live threads. A retained exited
// process returns false. A missing or unreadable process entry returns an error.
func PIDLive(pid int) (bool, error) {
	if pid <= 0 || pid > math.MaxInt32 {
		return false, fmt.Errorf("invalid process ID %d", pid)
	}
	return pidLive(pid)
}

// GroupStopped checks an unreaped leader and its original group while
// RetainChildProcesses is active. Avoid a full scan while the leader runs.
func GroupStopped(pgid int) (bool, error) { return groupStopped(pgid, false) }

// groupStopped checks whether the unreaped leader and its original group have
// stopped. killed reports that SIGKILL was delivered to the leader and group
// without error (on Linux without a subreaper, this relies on SIGKILL/fork
// serialization for signalable members and accepts that unsignalable
// descendants reaped before Getpgid cannot be distinguished from host churn).
func groupStopped(pgid int, killed bool) (bool, error) {
	if live, err := PIDLive(pgid); err != nil || live {
		return false, err
	}
	return confirmStopped(pgid, func(id int, dead map[int]string, confirm bool) (bool, bool, error) {
		return groupState(id, dead, confirm, killed)
	})
}

// A member can fork after the listing and exit before its state is read.
// Once all listed members are dead, only those identities may appear again.
func confirmStopped(pgid int, scan func(int, map[int]string, bool) (bool, bool, error)) (bool, error) {
	first, second := make(map[int]string), make(map[int]string)
	for i, dead := range []map[int]string{first, second} {
		leader, group, err := scan(pgid, dead, i == 1)
		if err != nil || leader || group {
			return false, err
		}
		if dead[pgid] == "" {
			return false, fmt.Errorf("owned process leader %d missing from process table", pgid)
		}
	}
	for pid, start := range second {
		if first[pid] != start {
			return false, nil
		}
	}
	return true, nil
}

// TerminateGroup gives an unreaped group time for exit traps before killing
// any survivors. Call with RetainChildProcesses active, before Wait.
func TerminateGroup(leader *os.Process) error {
	if _, err := validateLeader(leader); err != nil {
		return err
	}
	termErr := stopGroup(leader, syscall.SIGTERM)
	// Always follow with SIGKILL and two-pass confirmation before Wait,
	// including on Darwin where launchd can reap orphans between passes.
	if err := stopGroup(leader, syscall.SIGKILL); err != nil {
		return errors.Join(termErr, err)
	}
	return nil
}

// Run owns a new process group until all signaling is finished, then reaps its
// leader once. Callers supply a plain command, output writers and context. A
// caller-requested Setsid is preserved; otherwise Run creates a process group.
// An ordinary exit returns the plain wait error; other failures are joined.
func Run(ctx context.Context, cmd *exec.Cmd) error {
	wait, err := Start(ctx, cmd)
	if err != nil {
		return err
	}
	return wait()
}

// Start starts a command in an owned process group, preserving a requested Setsid.
// Callers join cleanup by calling wait; later calls return the stored result.
// Non-file Stdout and Stderr destinations must not be read until wait returns.
func Start(ctx context.Context, cmd *exec.Cmd) (wait func() error, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	cmd.WaitDelay = cleanupAllowance
	output := &outputGuard{}
	// Caller-owned files pass straight to the child; no Go-side writes outlive wait.
	if _, file := cmd.Stdout.(*os.File); cmd.Stdout != nil && !file {
		cmd.Stdout = guardedWriter{output, cmd.Stdout}
	}
	if _, file := cmd.Stderr.(*os.File); cmd.Stderr != nil && !file {
		cmd.Stderr = guardedWriter{output, cmd.Stderr}
	}
	// Child-exit notifications wake observation promptly without reaping the
	// leader. Observation never forks, so it cannot wake itself. The timer
	// remains the fallback when notifications are coalesced.
	exited := make(chan os.Signal, 1)
	signal.Notify(exited, syscall.SIGCHLD)
	if err := cmd.Start(); err != nil {
		signal.Stop(exited)
		return nil, err
	}
	done := make(chan struct{})
	var result error
	go func() {
		// No Wait has run: even an exited leader reserves this freshly owned ID.
		pgid := cmd.Process.Pid
		delay := time.Duration(0)
		var observeErr error
		var ctxErr error
		observationFailures := 0
	observe:
		for ctxErr = ctx.Err(); ctxErr == nil; ctxErr = ctx.Err() {
			leaderLive, err := PIDLive(pgid)
			switch {
			case errors.Is(err, syscall.ESRCH):
				break observe
			case err != nil:
				observationFailures++
				if errors.Is(err, os.ErrNotExist) || observationFailures >= 3 {
					observeErr = err
					break observe
				}
			case !leaderLive:
				break observe
			default:
				observationFailures = 0
			}
			delay = nextObservationDelay(delay)
			exitNotification := (<-chan os.Signal)(exited)
			if err != nil {
				delay = steadyObservationDelay
				exitNotification = nil
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
			case <-exitNotification:
			case <-timer.C:
			}
			timer.Stop()
		}
		cleanupErr := stopGroup(cmd.Process, syscall.SIGKILL)
		// All signal decisions precede Wait; there is no delayed escalation that
		// could hit a reused group. WaitDelay also bounds escaped pipe holders.
		waitErr := reap(cmd, output, cleanupErr != nil)
		result = runResult(ctxErr, observeErr, cleanupErr, waitErr)
		signal.Stop(exited)
		close(done)
	}()
	return func() error {
		<-done
		return result
	}, nil
}

func runResult(ctxErr, observeErr, cleanupErr, waitErr error) error {
	if ctxErr == nil && observeErr == nil && cleanupErr == nil {
		return waitErr
	}
	var ownedErr error
	if observeErr != nil || cleanupErr != nil {
		ownedErr = &CleanupError{errors.Join(observeErr, cleanupErr)}
	}
	return errors.Join(ctxErr, ownedErr, waitErr)
}

// A failed stop proof cannot guarantee that Wait will return. Keep one eventual
// reaper, but detach caller output before returning so it can be read safely.
func reap(cmd *exec.Cmd, output *outputGuard, bounded bool) error {
	defer func() {
		output.Lock()
		output.stopped = true
		output.Unlock()
	}()
	if !bounded {
		return cmd.Wait()
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(cleanupAllowance)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New("owned process reap did not finish within cleanup allowance")
	}
}

type outputGuard struct {
	sync.Mutex
	stopped bool
}

// guardedWriter is used by value so that guards around the same writer compare
// equal. os/exec then gives stdout and stderr one pipe, which keeps their order.
type guardedWriter struct {
	*outputGuard
	writer io.Writer
}

func (w guardedWriter) Write(data []byte) (int, error) {
	w.Lock()
	defer w.Unlock()
	if w.stopped {
		return len(data), nil
	}
	return w.writer.Write(data)
}

func validateLeader(leader *os.Process) (int, error) {
	if leader == nil {
		return 0, errors.New("invalid process leader: nil")
	}
	if leader.Pid <= 1 || leader.Pid > math.MaxInt32 {
		return 0, fmt.Errorf("invalid process group ID %d", leader.Pid)
	}
	return leader.Pid, nil
}

// Signal only the original group, never a group the leader moved into.
func signalGroup(pgid int, sig syscall.Signal) error {
	// kill(-1, sig) would broadcast to all signalable processes.
	if pgid <= 1 || pgid > math.MaxInt32 {
		return fmt.Errorf("invalid process group ID %d", pgid)
	}
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// Darwin may reject zombie signals. Only the bounded two-pass proof of both
// stops decides cleanup success. On SIGKILL, retry signaling survivors within
// the cleanup deadline in case a child forked during initial signal delivery.
func stopGroup(leader *os.Process, sig syscall.Signal) error {
	pgid, err := validateLeader(leader)
	if err != nil {
		return err
	}
	send := func() error {
		var err error
		if sig == syscall.SIGKILL {
			err = leader.Kill() // Also stop a leader that moved groups.
		}
		return errors.Join(err, signalGroup(pgid, sig))
	}
	signalErr := send()
	deadline := time.Now().Add(cleanupAllowance)
	for {
		done, err := groupStopped(pgid, sig == syscall.SIGKILL && signalErr == nil)
		if err == nil && done {
			return nil
		}
		if errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			if err != nil {
				return errors.Join(signalErr, fmt.Errorf("owned leader or process group %d stop unproven after %s: %w", pgid, unix.SignalName(sig), err))
			}
			return errors.Join(signalErr, fmt.Errorf("owned leader or process group %d remained running after %s", pgid, unix.SignalName(sig)))
		}
		if sig == syscall.SIGKILL && err == nil {
			signalErr = send()
		}
		time.Sleep(stopPollInterval)
	}
}

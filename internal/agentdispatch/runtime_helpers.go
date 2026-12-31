package agentdispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

func defaultProviderCommandFactory(name string, args ...string) *exec.Cmd {
	// #nosec G204 -- the provider binary comes from the fixed Agent Dispatch registry.
	return exec.CommandContext(context.Background(), name, args...)
}

func prepareProviderProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

const (
	providerTerminationGrace        = time.Second
	providerTerminationPollInterval = 10 * time.Millisecond
	// Darwin's identity probe invokes ps. Pre-terminal observation is slower
	// there; termination still uses the 10ms poll.
	darwinProviderObserveInterval = 250 * time.Millisecond
)

func providerObservePollInterval() time.Duration {
	if runtime.GOOS == "darwin" {
		return darwinProviderObserveInterval
	}
	return providerTerminationPollInterval
}

func (r RunRecord) processGroup() ownedprocess.Group {
	return ownedprocess.Group{PID: r.PID, PGID: r.ProcessGroupID, Start: r.ProcessStartIdentity}
}

type providerTermination struct {
	group        ownedprocess.Group
	grace        time.Duration
	done         chan struct{}
	err          error
	mu           sync.Mutex
	requested    bool
	onBeforeStop func()
	onStop       func() error
}

// newStartedProviderTermination latches process-group ownership after cmd.Start
// only when a durable process-start identity was captured. Once captured, a
// later ESRCH is safe for a short-lived provider that exited during setup.
func newStartedProviderTermination(cmd *exec.Cmd, record RunRecord, grace time.Duration) (*providerTermination, error) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid != record.PID || record.PID <= 0 || record.ProcessGroupID != record.PID {
		return nil, errors.New("started provider command does not match recorded process group")
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		return nil, errors.New("started provider command has no isolated process group")
	}
	if record.ProcessStartIdentity == "" {
		return nil, errors.New("started provider process has no durable start identity")
	}
	if current := ownedprocess.StartIdentity(record.PID); current != "" && current != record.ProcessStartIdentity {
		return nil, errors.New("started provider process identity changed before ownership capture")
	}
	if pgid, err := syscall.Getpgid(record.PID); err == nil {
		if pgid != record.ProcessGroupID {
			return nil, fmt.Errorf("started provider process group mismatch: recorded group %d, live group %d", record.ProcessGroupID, pgid)
		}
	} else if !errors.Is(err, syscall.ESRCH) {
		return nil, fmt.Errorf("read started provider process group: %w", err)
	}
	return &providerTermination{group: record.processGroup(), grace: grace, done: make(chan struct{})}, nil
}

func (termination *providerTermination) request() {
	termination.mu.Lock()
	if termination.requested {
		termination.mu.Unlock()
		return
	}
	termination.requested = true
	termination.mu.Unlock()
	go func() {
		if termination.onBeforeStop != nil {
			termination.onBeforeStop()
		}
		termErr := termination.group.Terminate(termination.grace)
		if termination.onStop != nil {
			termErr = errors.Join(termErr, termination.onStop())
		}
		termination.err = termErr
		close(termination.done)
	}()
}

func (termination *providerTermination) hasRequested() bool {
	termination.mu.Lock()
	defer termination.mu.Unlock()
	return termination.requested
}

// providerStopped joins any in-flight escalation. If termination was not
// started while the leader identity was still reserved, it signals only when
// ownership can still be proven; a reused or unprovable group is not signalled.
func (termination *providerTermination) providerStopped() error {
	if termination.hasRequested() {
		<-termination.done
		return termination.err
	}
	if err := termination.group.CheckSignal(); err != nil {
		if errors.Is(err, ownedprocess.ErrGroupDead) {
			return nil
		}
		return err
	}
	termination.request()
	<-termination.done
	return termination.err
}

type providerWaitStatusError struct {
	status syscall.WaitStatus
}

func (e *providerWaitStatusError) Error() string {
	if e.status.Exited() {
		return fmt.Sprintf("exit status %d", e.status.ExitStatus())
	}
	if e.status.Signaled() {
		return fmt.Sprintf("signal: %s", e.status.Signal())
	}
	return "process wait failed"
}

func (e *providerWaitStatusError) ExitCode() int {
	if e.status.Exited() {
		return e.status.ExitStatus()
	}
	return -1
}

func waitStatusToError(status syscall.WaitStatus) error {
	if status.Exited() && status.ExitStatus() == 0 {
		return nil
	}
	return &providerWaitStatusError{status: status}
}

// reapOwnedProviderLeader reaps the started leader without blocking. It never
// waits on a PID whose start identity no longer matches, so a reused process
// is not collected as if it were the provider.
func reapOwnedProviderLeader(cmd *exec.Cmd, start string) (bool, error) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return true, nil
	}
	pid := cmd.Process.Pid
	if (ownedprocess.Group{PID: pid, PGID: pid, Start: start}).Reused() {
		return false, ownedprocess.ErrGroupIdentityMismatch
	}
	if current := ownedprocess.StartIdentity(pid); current != "" && start != "" && current != start {
		return false, ownedprocess.ErrGroupIdentityMismatch
	}
	var (
		status syscall.WaitStatus
		rusage syscall.Rusage
		wpid   int
		err    error
	)
	for {
		wpid, err = syscall.Wait4(pid, &status, syscall.WNOHANG, &rusage)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, syscall.ECHILD) {
			_ = cmd.Process.Release()
			return true, nil
		}
		return false, err
	}
	if wpid == 0 {
		return false, nil
	}
	_ = cmd.Process.Release()
	return true, waitStatusToError(status)
}

func releaseUnreapedProvider(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	_ = cmd.Process.Release()
}

func installProviderSignalForwarder(requestTermination func()) (caught func() os.Signal, stop func()) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	exited := make(chan struct{})
	var (
		mu    sync.Mutex
		first os.Signal
	)
	go func() {
		defer close(exited)
		for {
			select {
			case sig := <-signals:
				mu.Lock()
				if first == nil {
					first = sig
				}
				mu.Unlock()
				requestTermination()
			case <-done:
				return
			}
		}
	}()
	return func() os.Signal {
			mu.Lock()
			defer mu.Unlock()
			return first
		}, func() {
			signal.Stop(signals)
			close(done)
			<-exited
		}
}

// providerStartError classifies a provider start failure. The worker resolves
// the provider on PATH again, so a missing binary or one whose first PATH match
// is under a relative entry reports the same unavailable message as preflight.
func providerStartError(target string, err error) error {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, exec.ErrDot) {
		meta, ok := lookupTarget(target)
		binary := target
		if ok {
			binary = meta.Binary
		}
		return exitError(ExitUnavailable, providerLookupMessage(target, binary, "", err))
	}
	return wrapExitError(ExitTargetFailure, fmt.Sprintf("start %s: %v", target, err), err)
}

// providerLookupMessage explains why PATH lookup did not select a provider
// binary, including the lookup error and the PATH this process searched.
// located is the path lookup returned, or "" when unknown.
func providerLookupMessage(target, binary, located string, err error) string {
	if errors.Is(err, exec.ErrDot) {
		return fmt.Sprintf("`al dispatch` target %s cannot run `%s`: %s (%v; PATH=%q; for an MCP client, restart the client or reconnect the agent-layer MCP server afterward)", target, binary, relativeProviderReason(binary, located), err, os.Getenv("PATH"))
	}
	return providerNotFoundMessage(target, binary)
}

// relativeProviderReason explains exec.ErrDot: lookup stops at the first match
// and refuses one relative to the current directory, which a relative or empty
// PATH entry produces, or on Windows an implicit current-directory match when
// PATH has none. located is that relative path, or "" when unknown.
func relativeProviderReason(binary, located string) string {
	if located != "" {
		located = fmt.Sprintf(" (%q)", located)
	}
	return fmt.Sprintf("the first `%s` found%s is relative to the current directory, which is refused; remove the relative or empty PATH entry that matched it, or put an absolute directory containing the intended `%s` earlier on the PATH of the process that starts Agent Layer", binary, located, binary)
}

// providerNotFoundMessage names the missing provider binary and the PATH this
// process searched. MCP clients started from a GUI or background service often
// pass a shorter PATH than the user's terminal.
func providerNotFoundMessage(target, binary string) string {
	return fmt.Sprintf("`al dispatch` target %s requires `%s` on PATH, but it was not found in PATH=%q; install `%s` in one of those directories, or add its directory to the PATH of the process that starts Agent Layer (for an MCP client, restart the client or reconnect the agent-layer MCP server afterward)", target, binary, os.Getenv("PATH"), binary)
}

type waitExitCoder interface {
	ExitCode() int
}

func providerWaitError(target string, err error) error {
	if err == nil {
		return nil
	}
	var coder waitExitCoder
	if errors.As(err, &coder) {
		code := coder.ExitCode()
		if code <= 0 {
			code = 1
		}
		return exitError(ExitTargetFailure, fmt.Sprintf("%s exited with code %d; `al dispatch` exiting 70", target, code))
	}
	return wrapExitError(ExitTargetFailure, fmt.Sprintf("wait for %s: %v", target, err), err)
}

// withProviderDiagnostic appends the provider's last reported error to a
// failure that otherwise carries no provider explanation.
func withProviderDiagnostic(err error, diagnostic string) error {
	var exit *ExitError
	if diagnostic == "" || !errors.As(err, &exit) {
		return err
	}
	return &ExitError{Code: exit.Code, Message: exit.Error() + "; last provider error: " + diagnostic, Err: exit.Err}
}

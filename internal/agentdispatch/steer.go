package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/internal/sessionruntime"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
)

const (
	steerSocketFile    = "steer.sock"
	steerAnswerTimeout = 30 * time.Second
	// Allow time for both the provider write and its acknowledgement.
	steerReplyTimeout = acpWriteDeadline + steerAnswerTimeout + 5*time.Second
)

var steerTerminationTimeout = 30 * time.Second

// SteerOptions selects a running invocation and supplies its follow-up prompt.
type SteerOptions struct {
	ContinueOptions
	// ID is a single positional selector: a conversation handle or invocation UUID.
	ID           string
	InvocationID string
}

// steerOutcome is the worker's answer to one steering request.
type steerOutcome string

const (
	steerDelivered   steerOutcome = "delivered"
	steerUnavailable steerOutcome = "unavailable" // Known non-delivery allows fallback.
	steerRefused     steerOutcome = "refused"     // A continuation would fail too.
	steerFinishing   steerOutcome = "finishing"
	steerCancelled   steerOutcome = "cancelled"
	steerUnknown     steerOutcome = "unknown" // Retrying could duplicate the prompt.
)

type steerReply struct {
	Outcome steerOutcome `json:"outcome"`
	Error   string       `json:"error,omitempty"`
}

// steerSend writes one prompt and reports how many bytes were written. A provider
// that accepts or rejects prompts does so on the returned channel.
type steerSend func(prompt string) (written int, answer <-chan steerReply, err error)

// steerGate orders steering against the end of the provider's turn. A prompt is
// either written before the turn closes or refused.
type steerGate struct {
	mu       sync.Mutex
	send     steerSend // set while the turn accepts input
	sent     bool
	paused   bool // between turns, where another turn can still open it
	finished bool
}

// start admits corrections only after writing the initial prompt.
func (g *steerGate) start(prompt string, send steerSend) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	n, _, err := send(prompt)
	if err == nil {
		g.send, g.finished = send, false
	}
	return n, err
}

// open admits corrections once the provider reports a turn it can steer, unless
// that turn has already ended.
func (g *steerGate) open(send steerSend) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.finished {
		g.send, g.paused = send, false
	}
}

// pause refuses prompts as finishing until the provider starts another turn.
func (g *steerGate) pause() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.send, g.paused = nil, true
}

// close stops further steering and reports whether any prompt was sent. An
// unfinished turn can still be stopped and continued.
func (g *steerGate) close(finished bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.send, g.paused, g.finished = nil, false, finished
	return g.sent
}

// write returns the outcome, or a channel for the provider's answer.
func (g *steerGate) write(prompt string) (steerReply, <-chan steerReply) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.finished || g.paused:
		return steerReply{Outcome: steerFinishing}, nil
	case g.send == nil:
		return steerReply{Outcome: steerUnavailable}, nil
	}
	written, answer, err := g.send(prompt)
	if err != nil && written == 0 {
		return steerReply{Outcome: steerUnavailable, Error: err.Error()}, nil
	}
	g.sent = true
	if err != nil {
		g.send = nil // Another prompt would continue the broken line.
		return steerReply{Outcome: steerUnknown, Error: err.Error()}, nil
	}
	return steerReply{Outcome: steerDelivered}, answer
}

// steer gives the live turn another prompt, unless a cancellation is recorded
// first, and waits for a provider that accepts or rejects prompts.
func (run *dispatchRun) steer(root, prompt string) steerReply {
	var reply steerReply
	var answer <-chan steerReply
	err := withSteerLock(run.Dir, func() error {
		current, err := loadRunRecord(root, filepath.Base(run.Dir))
		if err != nil {
			return err
		}
		if current.State == dispatchStateCancelled {
			reply.Outcome = steerCancelled
			return nil
		}
		reply, answer = run.steering.write(prompt)
		return nil
	})
	if err != nil {
		return steerReply{Outcome: steerUnavailable, Error: err.Error()}
	}
	if answer == nil {
		return reply
	}
	select {
	case reply = <-answer:
		return reply
	case <-time.After(steerAnswerTimeout):
		return steerReply{Outcome: steerUnknown, Error: fmt.Sprintf("the provider did not answer within %s", steerAnswerTimeout)}
	}
}

// withSteerLock orders steering writes against recorded cancellation, so that no
// prompt is written after it. This is not the run lock because a provider can
// need its output recorded before it reads the rest of a long prompt.
func withSteerLock(dir string, fn func() error) error {
	_, err := flockAndRun(filepath.Join(dir, ".steer.lock"), unix.LOCK_EX, "open dispatch steering lock", "lock dispatch steering", fn)
	return err
}

// listenForSteering serves the worker's private control socket until stop.
func (run *dispatchRun) listenForSteering(root string) (stop func(), err error) {
	dir, err := sessionruntime.Root.EnsureDir(run.Dir)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, steerSocketFile)
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	var serving sync.WaitGroup
	serving.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serving.Go(func() { run.serveSteering(ctx, root, conn) })
		}
	})
	return func() {
		_ = listener.Close()
		cancel()
		serving.Wait()
		// Session files outlive the worker only if termination is unconfirmed.
		_ = os.Remove(dir)
	}, nil
}

// serveSteering answers one request.
func (run *dispatchRun) serveSteering(ctx context.Context, root string, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	// Stopping ends a blocked read but still lets an accepted request reply.
	defer context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })()
	var prompt string
	if err := json.NewDecoder(conn).Decode(&prompt); err != nil {
		return
	}
	// A caller that is gone reads the lost reply as an uncertain delivery.
	_ = json.NewEncoder(conn).Encode(run.steer(root, prompt))
}

// requestSteer asks the live worker to deliver prompt. Without a worker to ask,
// the prompt is unavailable. The socket is under the shared /tmp, so the prompt
// is sent only through directories that no other user can replace or enter.
func requestSteer(ctx context.Context, runDir, prompt string) (steerReply, error) {
	dir, err := sessionruntime.Root.VerifyDir(runDir)
	if errors.Is(err, os.ErrNotExist) {
		return steerReply{Outcome: steerUnavailable}, nil
	}
	if err != nil {
		return steerReply{}, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, steerSocketFile))
	if err != nil {
		return steerReply{Outcome: steerUnavailable}, nil
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(steerReplyTimeout))
	// Registered last, so an ended request always shortens the deadline.
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	var reply steerReply
	err = json.NewEncoder(conn).Encode(prompt)
	if err == nil {
		err = json.NewDecoder(conn).Decode(&reply)
	}
	if err != nil {
		return steerReply{Outcome: steerUnknown, Error: errors.Join(ctx.Err(), err).Error()}, nil
	}
	return reply, nil
}

// Steer publishes the result before authorizing a fallback worker.
func Steer(opts SteerOptions) error {
	return opts.steer(cliPublisher(opts.Stdout))
}

// SteerInvocation gives a running invocation another prompt, continuing the
// conversation if the provider cannot accept it mid-turn.
func SteerInvocation(opts SteerOptions) (*Result, error) {
	return captureResult(opts.steer)
}

func (opts SteerOptions) steer(publish publishResult) error {
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	request := CancelRequest{Root: opts.Root, Env: opts.Env, ID: opts.ID, Handle: opts.Handle, InvocationID: opts.InvocationID}
	record, err := request.resolve()
	if err != nil {
		return err
	}
	opts.Prompt, err = resolvePromptSource(opts.Context, opts.Prompt, opts.PromptFile)
	if err != nil {
		return err
	}
	opts.PromptFile = ""
	record, err = tryReconcileOrphan(opts.Root, record)
	if err != nil {
		return err
	}
	if err := checkSteerable(opts.Root, record); err != nil {
		return err
	}
	// Host Muse cannot take it mid-turn or in a continuation. Refuse it before sending
	// it to the worker, which can stall for most of a minute on a busy Mac.
	if record.Agent == AgentMuse && record.Sandbox != SandboxIsolated && museInputTooLong(opts.Prompt) {
		return exitError(ExitUsage, fmt.Sprintf("dispatch run %s is still running and was not steered: %s", record.ID, errMuseInputTooLong))
	}
	reply, err := requestSteer(opts.Context, filepathForRun(opts.Root, record.ID), opts.Prompt)
	if err != nil {
		return err
	}
	switch reply.Outcome {
	case steerDelivered:
		record, err = loadRunRecord(opts.Root, record.ID)
		if err != nil {
			return err
		}
		if record.State == dispatchStateCancelled {
			return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s was cancelled after it took the steering prompt; inspect the invocation before retrying", record.ID))
		}
		result := publicResult(opts.Root, record)
		result.Delivery = "native"
		return publish(result)
	case steerUnavailable:
		// Stop only the invocation selected before contacting the worker.
		return opts.stopAndContinue(request, record.ID, publish)
	case steerFinishing:
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is finishing its turn, so it was not steered; wait for its result, then continue the conversation", record.ID))
	case steerRefused:
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is still running, but its provider refused the steering prompt: %s", record.ID, reply.Error))
	case steerCancelled:
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s was cancelled before it took the steering prompt; once termination_confirmed is true, continue the conversation with the prompt", record.ID))
	default:
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s did not confirm the steering prompt, so it may or may not have been delivered; inspect the invocation before retrying: %s", record.ID, reply.Error))
	}
}

// checkSteerable refuses an invocation that has no live work.
func checkSteerable(root string, record RunRecord) error {
	if record.State == dispatchStateReserved {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is a reservation that has not started, so there is no work to steer", record.ID))
	}
	if terminalDispatchState(record.State) {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s has already ended (%s), so it cannot be steered; continue the conversation instead", record.ID, publicResult(root, record).State))
	}
	return nil
}

// checkStoppable refuses to stop an invocation that could not then be resumed,
// or that the caller no longer waits for.
func (opts SteerOptions) checkStoppable(record RunRecord) error {
	if err := opts.Context.Err(); err != nil {
		return wrapExitError(ExitUnavailable, fmt.Sprintf("the steering request ended before dispatch run %s was stopped; it is still running", record.ID), err)
	}
	if err := checkSteerable(opts.Root, record); err != nil {
		return err
	}
	if record.isEphemeralIsolatedCodex() {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s cannot be steered: %s; it is still running", record.ID, isolatedCapabilities(record.Agent).Continue.Reason))
	}
	if record.promptDelivery() != promptDelivered || record.confirmedSessionID(opts.Root) == "" {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s has not confirmed its prompt and a resumable session yet; it is still running, so retry shortly", record.ID))
	}
	return nil
}

// stopAndContinue stops an invocation that cannot take the prompt mid-turn and
// continues its conversation with the prompt.
func (opts SteerOptions) stopAndContinue(request CancelRequest, id string, publish publishResult) error {
	record, err := loadRunRecord(opts.Root, id)
	if err != nil {
		return err
	}
	if err := opts.checkStoppable(record); err != nil {
		return err
	}
	session, err := loadSession(opts.Root, record.Name)
	if err != nil {
		return err
	}
	// The continuation redirects this invocation's work, so it runs where the
	// invocation does and not where the caller is.
	opts.Handle, opts.predecessor = record.Name, id
	opts.WorkspaceRoot, opts.WorkDir = session.OriginWorkspaceRoot, record.WorkDir
	if err := checkContinuationLaunch(opts.ContinueOptions, session); err != nil {
		return wrapExitError(dispatchcontract.ExitCode(err), fmt.Sprintf("dispatch run %s is still running: it cannot take the steering prompt mid-turn, and its conversation cannot be continued", id), err)
	}
	stopped, cancelErr := request.cancel(id, opts.checkStoppable)
	if stopped == nil {
		return cancelErr
	}
	if !stopped.TerminationConfirmed {
		if err := awaitTermination(opts.Context, opts.Root, id); err != nil {
			return steerStoppedError(ExitTargetFailure, id, errors.Join(cancelErr, err))
		}
	}
	// Another caller may continue the conversation once it is released.
	err = continueConversation(opts.ContinueOptions, func(result Result) error {
		result.Delivery = "continuation"
		return publish(result)
	})
	if err != nil {
		return steerStoppedError(dispatchcontract.ExitCode(err), id, err)
	}
	return nil
}

// checkContinuationLaunch finds problems that would stop a continuation from
// launching while the invocation it replaces is still running.
func checkContinuationLaunch(opts ContinueOptions, session Session) error {
	_, env, depthState, err := dispatchRuntimeInputs(nil, opts.Env)
	if err != nil {
		return err
	}
	target, ok := lookupTarget(session.Agent)
	if !ok {
		return exitError(ExitConfig, fmt.Sprintf("dispatch conversation %q has unsupported provider %q", session.Name, session.Agent))
	}
	opts.Env, opts.Stderr = env, io.Discard // The continuation repeats any warning.
	_, release, err := prepareContinuation(opts, depthState, opts.Prompt, &session, target)
	release()
	return err
}

// awaitTermination waits until a cancelled invocation is recorded as stopped.
// Every record change replaces a file in the run directory, which is one event.
func awaitTermination(ctx context.Context, root, runID string) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("watch for termination: %w", err)
	}
	defer func() { _ = watcher.Close() }()
	if err := watcher.Add(filepathForRun(root, runID)); err != nil {
		return fmt.Errorf("watch for termination: %w", err)
	}
	deadline := time.NewTimer(steerTerminationTimeout)
	defer deadline.Stop()
	// Nothing records the end of a process whose worker is gone, so look once
	// before waiting and once at the deadline.
	reconcile, expired := true, false
	for {
		record, err := loadRunRecord(root, runID)
		if err == nil && reconcile {
			record, err = tryReconcileOrphan(root, record)
		}
		if err != nil || record.TerminationConfirmed {
			return err
		}
		if expired {
			return fmt.Errorf("termination is not confirmed after %s", steerTerminationTimeout)
		}
		reconcile = false
		select {
		case <-watcher.Events:
		case err := <-watcher.Errors:
			return fmt.Errorf("watch for termination: %w", err)
		case <-ctx.Done():
			return fmt.Errorf("termination is not confirmed: %w", ctx.Err())
		case <-deadline.C:
			reconcile, expired = true, true
		}
	}
}

func steerStoppedError(code int, runID string, cause error) error {
	return wrapExitError(code, fmt.Sprintf("dispatch run %s was cancelled to apply the steering prompt, but no continuation was started; once termination_confirmed is true, continue the conversation with the prompt", runID), cause)
}

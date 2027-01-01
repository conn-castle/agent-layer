package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// SteerDeliveryNative means the running invocation took the prompt.
	SteerDeliveryNative = "native"
	// SteerDeliveryContinuation means the invocation was stopped and the prompt
	// started the conversation's next invocation.
	SteerDeliveryContinuation = "continuation"

	// The socket lives in the short private runtime directory because a path
	// inside the run directory can exceed the Unix socket length limit.
	steerSocketFile = "steer.sock"
	// steerAnswerTimeout bounds the wait for a provider that accepts or rejects
	// each prompt. Live providers answer within milliseconds.
	steerAnswerTimeout = 30 * time.Second
	// The worker writes the prompt and then waits for the provider's answer.
	steerReplyTimeout = acpWriteDeadline + steerAnswerTimeout + 5*time.Second
)

// steerTerminationTimeout bounds the wait for durable proof that a cancelled
// invocation has stopped.
var steerTerminationTimeout = 30 * time.Second

// SteerOptions selects one running invocation and the prompt to give it. The
// remaining continuation settings apply only if the prompt needs a new
// invocation.
type SteerOptions struct {
	ContinueOptions
	// ID is a single positional selector: a conversation handle or invocation UUID.
	ID           string
	InvocationID string
}

// SteerResult is the invocation that received the prompt.
type SteerResult struct {
	Result
	Delivery string `json:"delivery"`
}

type steerRequest struct {
	Prompt string `json:"prompt"`
}

// steerOutcome is the worker's answer to one steering request.
type steerOutcome string

const (
	steerDelivered steerOutcome = "delivered"
	// steerUnavailable means the prompt was not delivered, and the invocation
	// can still be stopped and continued with it.
	steerUnavailable steerOutcome = "unavailable"
	steerFinishing   steerOutcome = "finishing"
	steerCancelled   steerOutcome = "cancelled"
	// steerUnknown means the provider may or may not have the prompt.
	steerUnknown steerOutcome = "unknown"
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
	finished bool
}

func (g *steerGate) open(send steerSend) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.send, g.finished = send, false
}

// close stops further steering and reports whether any prompt was sent. An
// unfinished turn can still be stopped and continued.
func (g *steerGate) close(finished bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.send, g.finished = nil, finished
	return g.sent
}

// write returns the outcome, or a channel for the provider's answer.
func (g *steerGate) write(prompt string) (steerReply, <-chan steerReply) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.finished:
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
	timer := time.NewTimer(steerAnswerTimeout)
	defer timer.Stop()
	select {
	case reply = <-answer:
		return reply
	case <-timer.C:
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
	ctx, cancel := context.WithCancel(context.Background())
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		cancel()
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		cancel()
		_ = listener.Close()
		return nil, err
	}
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
	var request steerRequest
	if err := json.NewDecoder(conn).Decode(&request); err != nil {
		return
	}
	// A caller that is gone reads the lost reply as an uncertain delivery.
	_ = json.NewEncoder(conn).Encode(run.steer(root, request.Prompt))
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
		return steerReply{Outcome: steerUnavailable}, ctx.Err()
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(steerReplyTimeout))
	// Registered last, so an ended request always shortens the deadline.
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	var reply steerReply
	err = json.NewEncoder(conn).Encode(steerRequest{Prompt: prompt})
	if err == nil {
		err = json.NewDecoder(conn).Decode(&reply)
	}
	if err != nil {
		return steerReply{Outcome: steerUnknown, Error: errors.Join(ctx.Err(), err).Error()}, nil
	}
	return reply, nil
}

// Steer is SteerInvocation writing its result as JSON. Like Continue, it writes
// the result before a new invocation may contact the provider.
func Steer(opts SteerOptions) error {
	return opts.steer(func(result SteerResult) error { return writeJSONResult(opts.Stdout, result) })
}

// SteerInvocation gives a running invocation another prompt. When the provider
// cannot take one mid-turn, it stops the invocation and continues the
// conversation with the prompt.
func SteerInvocation(opts SteerOptions) (*SteerResult, error) {
	var result SteerResult
	if err := opts.steer(func(steered SteerResult) error { result = steered; return nil }); err != nil {
		return nil, err
	}
	return &result, nil
}

func (opts SteerOptions) steer(publish func(SteerResult) error) error {
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	record, err := resolveControlledInvocation(opts.Root, opts.Env, opts.ID, opts.Handle, opts.InvocationID)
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
	if record.State == dispatchStateReserved {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is a reservation that has not started, so there is no work to steer", record.ID))
	}
	if terminalDispatchState(record.State) {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s has already ended (%s), so it cannot be steered; continue the conversation instead", record.ID, publicResult(opts.Root, record).State))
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
		return publish(SteerResult{Result: publicResult(opts.Root, record), Delivery: SteerDeliveryNative})
	case steerUnavailable:
		return opts.stopAndContinue(record.ID, publish)
	case steerFinishing:
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is finishing its turn, so it was not steered; wait for its result, then continue the conversation", record.ID))
	case steerCancelled:
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s was cancelled before it took the steering prompt; once termination_confirmed is true, continue the conversation with the prompt", record.ID))
	default:
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s did not confirm the steering prompt, so it may or may not have been delivered; inspect the invocation before retrying: %s", record.ID, reply.Error))
	}
}

// stopAndContinue replaces a running invocation with a continuation.
func (opts SteerOptions) stopAndContinue(runID string, publish func(SteerResult) error) error {
	record, err := loadRunRecord(opts.Root, runID)
	if err != nil {
		return err
	}
	// Stopping earlier would lose the work or drop its prompt.
	if record.isEphemeralIsolatedCodex() {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s cannot be steered: %s; it is still running", runID, isolatedCapabilities(record.Agent).Continue.Reason))
	}
	if record.promptDelivery() != promptDelivered || record.confirmedSessionID(opts.Root) == "" {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s has not confirmed its prompt and a resumable session yet, so it cannot be steered; it is still running, so retry shortly", runID))
	}
	if err := opts.Context.Err(); err != nil {
		return wrapExitError(ExitUnavailable, fmt.Sprintf("steering request ended; dispatch run %s is still running", runID), err)
	}
	stopped, cancelErr := CancelInvocation(CancelRequest{Root: opts.Root, InvocationID: runID, Env: opts.Env, runningOnly: true})
	if stopped == nil {
		return cancelErr
	}
	if !stopped.TerminationConfirmed {
		if err := awaitTermination(opts.Context, opts.Root, runID); err != nil {
			return steerStoppedError(ExitTargetFailure, runID, errors.Join(cancelErr, err))
		}
	}
	// Another caller may continue the conversation once it is released.
	opts.Handle, opts.predecessor = record.Name, runID
	err = continueConversation(opts.ContinueOptions, func(result Result) error {
		return publish(SteerResult{Result: result, Delivery: SteerDeliveryContinuation})
	})
	if err != nil {
		return steerStoppedError(dispatchcontract.ExitCode(err), runID, err)
	}
	return nil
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
	ctx, cancel := context.WithTimeout(ctx, steerTerminationTimeout)
	defer cancel()
	for {
		record, err := loadRunRecord(root, runID)
		if err != nil || record.TerminationConfirmed {
			return err
		}
		select {
		case <-watcher.Events:
		case err := <-watcher.Errors:
			return fmt.Errorf("watch for termination: %w", err)
		case <-ctx.Done():
			// Nothing records the end of a process whose worker is gone.
			if record, err = tryReconcileOrphan(root, record); err != nil || record.TerminationConfirmed {
				return err
			}
			return fmt.Errorf("termination is not confirmed: %w", ctx.Err())
		}
	}
}

func steerStoppedError(code int, runID string, cause error) error {
	return wrapExitError(code, fmt.Sprintf("dispatch run %s was cancelled to apply the steering prompt, but no continuation was started; once termination_confirmed is true, continue the conversation with the prompt", runID), cause)
}

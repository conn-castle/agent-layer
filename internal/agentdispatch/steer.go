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
	// Delivery is one provider write, which has its own shorter deadline.
	steerReplyTimeout = acpWriteDeadline + 5*time.Second
)

// steerTerminationTimeout bounds the wait for a cancelled worker to exit.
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
	// steerUnavailable means the worker has no live turn that accepts input.
	steerUnavailable steerOutcome = "unavailable"
	steerFinishing   steerOutcome = "finishing"
	steerFailed      steerOutcome = "failed"
)

type steerReply struct {
	Outcome steerOutcome `json:"outcome"`
	Error   string       `json:"error,omitempty"`
}

// steerGate orders steering against the end of the provider's turn. A prompt is
// either written before the turn closes or refused.
type steerGate struct {
	mu       sync.Mutex
	send     func(prompt string) error // set while the turn accepts input
	sent     bool
	finished bool
}

func (g *steerGate) open(send func(prompt string) error) {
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

func (g *steerGate) steer(prompt string) steerReply {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.finished:
		return steerReply{Outcome: steerFinishing}
	case g.send == nil:
		return steerReply{Outcome: steerUnavailable}
	}
	g.sent = true
	if err := g.send(prompt); err != nil {
		return steerReply{Outcome: steerFailed, Error: err.Error()}
	}
	return steerReply{Outcome: steerDelivered}
}

// listenForSteering serves the worker's private control socket until stop.
func (run *dispatchRun) listenForSteering() (stop func(), err error) {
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
			serving.Go(func() { run.serveSteering(ctx, conn) })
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

// serveSteering answers one request, then holds the connection open so that its
// end tells the caller this worker has finished with the invocation.
func (run *dispatchRun) serveSteering(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	// Stopping ends blocked reads but still lets an accepted request reply.
	defer context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })()
	var request steerRequest
	if err := json.NewDecoder(conn).Decode(&request); err != nil {
		return
	}
	if err := json.NewEncoder(conn).Encode(run.steering.steer(request.Prompt)); err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, conn)
}

// requestSteer asks the live worker to deliver prompt. Without a worker to ask,
// the connection is nil and the outcome is unavailable.
func requestSteer(ctx context.Context, runDir, prompt string) (net.Conn, steerReply, error) {
	dir, err := sessionruntime.Root.Dir(runDir)
	if err != nil {
		return nil, steerReply{}, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, steerSocketFile))
	if err != nil {
		return nil, steerReply{Outcome: steerUnavailable}, ctx.Err()
	}
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	_ = conn.SetDeadline(time.Now().Add(steerReplyTimeout))
	var reply steerReply
	err = json.NewEncoder(conn).Encode(steerRequest{Prompt: prompt})
	if err == nil {
		err = json.NewDecoder(conn).Decode(&reply)
	}
	if err != nil {
		_ = conn.Close()
		return nil, steerReply{}, wrapExitError(ExitUnavailable, "the dispatch worker did not acknowledge the steering prompt, so it may or may not have been delivered; inspect the invocation before retrying", errors.Join(ctx.Err(), err))
	}
	return conn, reply, nil
}

// Steer writes the SteerInvocation result as JSON.
func Steer(opts SteerOptions) error {
	result, err := SteerInvocation(opts)
	if err != nil {
		return err
	}
	return writeJSONResult(opts.Stdout, result)
}

// SteerInvocation gives a running invocation another prompt. When the provider
// cannot take one mid-turn, it stops the invocation and continues the
// conversation with the prompt.
func SteerInvocation(opts SteerOptions) (*SteerResult, error) {
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	record, err := resolveControlledInvocation(opts.Root, opts.Env, opts.ID, opts.Handle, opts.InvocationID)
	if err != nil {
		return nil, err
	}
	opts.Prompt, err = resolvePromptSource(opts.Context, opts.Prompt, opts.PromptFile)
	if err != nil {
		return nil, err
	}
	opts.PromptFile = ""
	record, err = tryReconcileOrphan(opts.Root, record)
	if err != nil {
		return nil, err
	}
	if record.State == dispatchStateReserved {
		return nil, exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is a reservation that has not started, so there is no work to steer", record.ID))
	}
	if terminalDispatchState(record.State) {
		return nil, exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s has already ended (%s), so it cannot be steered; continue the conversation instead", record.ID, publicResult(opts.Root, record).State))
	}
	worker, reply, err := requestSteer(opts.Context, filepathForRun(opts.Root, record.ID), opts.Prompt)
	if err != nil {
		return nil, err
	}
	if worker != nil {
		defer func() { _ = worker.Close() }()
	}
	switch reply.Outcome {
	case steerDelivered:
		record, err = loadRunRecord(opts.Root, record.ID)
		if err != nil {
			return nil, err
		}
		return &SteerResult{Result: publicResult(opts.Root, record), Delivery: SteerDeliveryNative}, nil
	case steerUnavailable:
		return opts.stopAndContinue(record.ID, worker)
	case steerFinishing:
		return nil, exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is finishing its turn, so it was not steered; wait for its result, then continue the conversation", record.ID))
	default:
		return nil, exitError(ExitTargetFailure, fmt.Sprintf("could not deliver the steering prompt to dispatch run %s: %s", record.ID, reply.Error))
	}
}

// stopAndContinue replaces a running invocation with a continuation. worker is
// the control connection, or nil if the worker has none.
func (opts SteerOptions) stopAndContinue(runID string, worker net.Conn) (*SteerResult, error) {
	record, err := loadRunRecord(opts.Root, runID)
	if err != nil {
		return nil, err
	}
	// Stopping earlier would lose the work or drop its prompt.
	if record.isEphemeralIsolatedCodex() {
		return nil, exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s cannot be steered: %s; it is still running", runID, isolatedCapabilities(record.Agent).Continue.Reason))
	}
	if record.promptDelivery() != promptDelivered || record.confirmedSessionID(opts.Root) == "" {
		return nil, exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s has not confirmed its prompt and a resumable session yet, so it cannot be steered; it is still running, so retry shortly", runID))
	}
	if err := opts.Context.Err(); err != nil {
		return nil, wrapExitError(ExitUnavailable, fmt.Sprintf("steering request ended; dispatch run %s is still running", runID), err)
	}
	stopped, cancelErr := CancelInvocation(CancelRequest{Root: opts.Root, InvocationID: runID, Env: opts.Env, runningOnly: true})
	if stopped == nil {
		return nil, cancelErr
	}
	if worker != nil {
		// The worker records its last session evidence before it exits.
		defer context.AfterFunc(opts.Context, func() { _ = worker.SetReadDeadline(time.Now()) })()
		_ = worker.SetReadDeadline(time.Now().Add(steerTerminationTimeout))
		if _, err := worker.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
			cancelErr = errors.Join(cancelErr, opts.Context.Err(), fmt.Errorf("wait for its worker to exit: %w", err))
			return nil, steerStoppedError(ExitTargetFailure, runID, cancelErr)
		}
	}
	record, err = loadRunRecord(opts.Root, runID)
	if err != nil {
		return nil, err
	}
	if !record.TerminationConfirmed {
		return nil, steerStoppedError(ExitTargetFailure, runID, errors.Join(cancelErr, errors.New("termination is not confirmed")))
	}
	opts.Handle = record.Name
	result, err := ContinueConversation(opts.ContinueOptions)
	if err != nil {
		return nil, steerStoppedError(dispatchcontract.ExitCode(err), runID, err)
	}
	return &SteerResult{Result: *result, Delivery: SteerDeliveryContinuation}, nil
}

func steerStoppedError(code int, runID string, cause error) error {
	return wrapExitError(code, fmt.Sprintf("dispatch run %s was cancelled to apply the steering prompt, but no continuation was started; once termination_confirmed is true, continue the conversation with the prompt", runID), cause)
}

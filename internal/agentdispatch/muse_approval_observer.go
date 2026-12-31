package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/stdiorpc"
)

const (
	museApprovalMinPollDelay = 250 * time.Millisecond
	museApprovalMaxPollDelay = 5 * time.Second
)

// museObserverReadyTimeout bounds the initialize handshake with `muse serve`.
// Without it a started-but-silent observer host blocks dispatch start forever.
// A var so tests can shrink the bound without waiting out the production value.
var museObserverReadyTimeout = 30 * time.Second

type museApprovalObserver struct {
	cancel context.CancelFunc
	done   chan struct{}
	ready  chan error
	mu     sync.Mutex
	err    error
}

type museRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Reason string `json:"reason"`
		Kind   string `json:"kind"`
	} `json:"data"`
}

func (err *museRPCError) Error() string {
	return fmt.Sprintf("MSP error %d: %s", err.Code, err.Message)
}

type museRPCClient = stdiorpc.Client[museRPCError]
type museRPCFrame = stdiorpc.Frame[museRPCError]

type musePendingRequests struct {
	Approvals []struct {
		ApprovalID string `json:"approvalId"`
		ToolName   string `json:"toolName"`
	} `json:"approvals"`
	UserInputs []struct {
		UserInputID string `json:"userInputId"`
	} `json:"userInputs"`
}

type musePendingRequestIDs struct {
	approvals map[string]struct{}
}

func startMuseApprovalObserver(command providerCommand, root string) (*museApprovalObserver, error) {
	if !command.ObserveMuseApprovals {
		return nil, nil
	}
	if command.Provider != AgentMuse || command.SessionID == "" {
		return nil, errors.New("muse approval observer requires a Muse command with a session ID")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd, release, err := newMuseServeCommand(command, root)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("prepare Muse approval observer: %w", err)
	}
	stdin, stdout, wait, err := startMuseHost(ctx, cmd)
	if err != nil {
		cancel()
		action := "start Muse approval observer"
		var pipeErr *museHostPipeError
		if errors.As(err, &pipeErr) {
			action = "open Muse approval observer " + pipeErr.pipe
		}
		return nil, errors.Join(fmt.Errorf("%s: %w", action, err), release())
	}
	observer := &museApprovalObserver{cancel: func() { cancel(); _ = stdin.Close(); _ = stdout.Close() }, done: make(chan struct{}), ready: make(chan error, 1)}
	go func() {
		ready := false
		reportReady := func(err error) {
			if ready {
				return
			}
			ready = true
			observer.ready <- err
		}
		protocolErr := observeMuseApprovals(ctx, stdin, stdout, command.SessionID, command.RunMode, reportReady)
		reportReady(protocolErr)
		stopped := ctx.Err() != nil
		if protocolErr != nil && !stopped {
			// The observer host is otherwise long-lived. Stop it before waiting
			// when the protocol has reached a terminal finding or failure.
			cancel()
		}
		waitErr := wait()
		_ = stdin.Close()
		_ = stdout.Close()
		observer.finish(museObserverResult(stopped, protocolErr, waitErr, release()))
	}()
	select {
	case err := <-observer.ready:
		if err != nil {
			cancel()
			_ = observer.wait()
			return nil, err
		}
	case <-time.After(museObserverReadyTimeout):
		cancel()
		// Close the pipes as well as stopping the host: a descendant that
		// left its process group can keep the pipe write ends open, which would
		// leave the goroutine blocked in Decode and wait() hung in turn.
		_ = stdin.Close()
		_ = stdout.Close()
		stopErr := observer.wait()
		return nil, errors.Join(fmt.Errorf("muse approval observer did not complete initialization within %s", museObserverReadyTimeout), stopErr)
	}
	return observer, nil
}

// museObserverResult is what an ended observer reports. A host that could not be
// proven stopped is always a finding.
func museObserverResult(stopped bool, protocolErr, waitErr, releaseErr error) error {
	var cleanupErr *ownedprocess.CleanupError
	unproven := errors.As(waitErr, &cleanupErr)
	switch {
	case stopped && unproven:
		return cleanupErr
	case stopped:
		// The caller stopped a working observer. Its helper container is
		// also removed by run label, which is where a failure is reported.
		return nil
	case protocolErr == nil && waitErr != nil:
		protocolErr = fmt.Errorf("muse approval observer exited before dispatch completed: %w", waitErr)
	case protocolErr == nil:
		protocolErr = errors.New("muse approval observer exited before dispatch completed")
	case unproven:
		protocolErr = errors.Join(protocolErr, cleanupErr)
	}
	return errors.Join(protocolErr, releaseErr)
}

func (observer *museApprovalObserver) finish(err error) {
	observer.mu.Lock()
	observer.err = err
	observer.mu.Unlock()
	close(observer.done)
}

func (observer *museApprovalObserver) wait() error {
	if observer == nil {
		return nil
	}
	<-observer.done
	observer.mu.Lock()
	defer observer.mu.Unlock()
	return observer.err
}

func (observer *museApprovalObserver) stop() error {
	if observer == nil {
		return nil
	}
	observer.cancel()
	return observer.wait()
}

func observeMuseApprovals(ctx context.Context, stdin io.Writer, stdout io.Reader, sessionID, mode string, reportReady func(error)) error {
	client, err := newMuseRPCClient(stdin, stdout, true)
	if err != nil {
		return err
	}

	sessionObserved := false
	baseline := musePendingRequestIDs{approvals: map[string]struct{}{}}
	lastLatency := time.Duration(0)
	if mode == dispatchModeResume {
		pending, latency, err := queryMusePendingRequests(client, sessionID)
		lastLatency = latency
		if err != nil {
			var rpcErr *museRPCError
			if !errors.As(err, &rpcErr) || rpcErr.Data.Kind != "sessionNotFound" {
				return fmt.Errorf("query Muse pending approvals baseline: %w", err)
			}
		} else {
			sessionObserved = true
			var baselineErr error
			baseline, baselineErr = pending.requestIDs()
			if baselineErr != nil {
				return fmt.Errorf("decode Muse pending approvals baseline: %w", baselineErr)
			}
		}
	}
	reportReady(nil)

	for {
		if !waitMuseApprovalPoll(ctx, museApprovalPollDelay(lastLatency)) {
			return nil
		}
		pending, latency, err := queryMusePendingRequests(client, sessionID)
		lastLatency = latency
		if err != nil {
			var rpcErr *museRPCError
			// The observer may initialize before exec creates the session. This
			// read-only missing-session response is expected only until it exists.
			if !sessionObserved && errors.As(err, &rpcErr) && rpcErr.Data.Kind == "sessionNotFound" {
				continue
			}
			return fmt.Errorf("query Muse pending approvals: %w", err)
		}
		sessionObserved = true
		for _, userInput := range pending.UserInputs {
			if userInput.UserInputID == "" {
				return errors.New("muse pending-request response contained user input without an ID")
			}
			// exec --user-input-auto-resolve owns these requests. Observing a
			// transient pending row must not race its native cancellation.
		}
		for _, approval := range pending.Approvals {
			if approval.ApprovalID == "" {
				return errors.New("muse pending-request response contained approval without an ID")
			}
			if _, stale := baseline.approvals[approval.ApprovalID]; stale {
				continue
			}
			if approval.ToolName == "" {
				return fmt.Errorf("muse dispatch is waiting for human approval %s", approval.ApprovalID)
			}
			return fmt.Errorf("muse dispatch is waiting for human approval %s for tool %s", approval.ApprovalID, approval.ToolName)
		}
	}
}

func queryMusePendingRequests(client *museRPCClient, sessionID string) (musePendingRequests, time.Duration, error) {
	started := time.Now()
	frame, err := callMuseRPC(client, "approval/listPending", map[string]any{jsonSessionIDCamelKey: sessionID})
	latency := time.Since(started)
	if err != nil {
		return musePendingRequests{}, latency, err
	}
	var pending musePendingRequests
	if err := json.Unmarshal(frame.Result, &pending); err != nil {
		return musePendingRequests{}, latency, err
	}
	if pending.Approvals == nil || pending.UserInputs == nil {
		return musePendingRequests{}, latency, errors.New("muse pending-request response omitted approvals or userInputs arrays")
	}
	return pending, latency, nil
}

func (pending musePendingRequests) requestIDs() (musePendingRequestIDs, error) {
	ids := musePendingRequestIDs{approvals: map[string]struct{}{}}
	for _, approval := range pending.Approvals {
		if approval.ApprovalID == "" {
			return musePendingRequestIDs{}, errors.New("muse pending-request response contained approval without an ID")
		}
		ids.approvals[approval.ApprovalID] = struct{}{}
	}
	for _, userInput := range pending.UserInputs {
		if userInput.UserInputID == "" {
			return musePendingRequestIDs{}, errors.New("muse pending-request response contained user input without an ID")
		}
	}
	return ids, nil
}

func museApprovalPollDelay(latency time.Duration) time.Duration {
	delay := 10 * latency
	if delay < museApprovalMinPollDelay {
		return museApprovalMinPollDelay
	}
	if delay > museApprovalMaxPollDelay {
		return museApprovalMaxPollDelay
	}
	return delay
}

func waitMuseApprovalPoll(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func callMuseRPC(client *museRPCClient, method string, params any) (museRPCFrame, error) {
	frame, err := client.Call(method, params)
	if frame.Error != nil {
		return frame, frame.Error
	}
	if err == nil && len(frame.Result) == 0 {
		return frame, errors.New("MSP response omitted result")
	}
	return frame, err
}

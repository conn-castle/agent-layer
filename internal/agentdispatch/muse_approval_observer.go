package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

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
	cmd, release, err := newMuseServeCommand(ctx, command, root)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("prepare Muse approval observer: %w", err)
	}
	// Bound Wait after the host exits or is killed: orphaned host children can
	// keep the observer pipes open, and without this the error-path wait below
	// hangs the same way the handshake once did. This complements the explicit
	// pipe closes on the readiness-timeout path.
	cmd.WaitDelay = providerShutdownGrace
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, errors.Join(fmt.Errorf("open Muse approval observer stdin: %w", err), release())
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, errors.Join(fmt.Errorf("open Muse approval observer stdout: %w", err), release())
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, errors.Join(fmt.Errorf("start Muse approval observer: %w", err), release())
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
		waitErr := cmd.Wait()
		releaseErr := release()
		switch {
		case stopped:
			// The caller stopped a working observer. Its helper container is
			// also removed by run label, which is where a failure is reported.
			protocolErr, releaseErr = nil, nil
		case protocolErr == nil && waitErr != nil:
			protocolErr = fmt.Errorf("muse approval observer exited before dispatch completed: %w", waitErr)
		case protocolErr == nil:
			protocolErr = errors.New("muse approval observer exited before dispatch completed")
		}
		observer.finish(errors.Join(protocolErr, releaseErr))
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
		// Close the pipes as well as killing the host: orphaned host
		// children can keep the pipe write ends open, which would leave
		// the goroutine blocked in Decode and wait() hung in turn.
		_ = stdin.Close()
		_ = stdout.Close()
		_ = observer.wait()
		return nil, fmt.Errorf("muse approval observer did not complete initialization within %s", museObserverReadyTimeout)
	}
	return observer, nil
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
	client, err := newMuseRPCClient(stdin, stdout)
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

func queryMusePendingRequests(client *stdiorpc.Client, sessionID string) (musePendingRequests, time.Duration, error) {
	started := time.Now()
	raw, err := callMuseRPC(client, "approval/listPending", map[string]any{jsonSessionIDCamelKey: sessionID})
	latency := time.Since(started)
	if err != nil {
		return musePendingRequests{}, latency, err
	}
	var pending musePendingRequests
	if err := json.Unmarshal(raw, &pending); err != nil {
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

// newMuseRPCClient completes the MSP handshake on a `muse serve` host's pipes.
func newMuseRPCClient(stdin io.Writer, stdout io.Reader) (*stdiorpc.Client, error) {
	client := stdiorpc.New(stdout, stdin, stdiorpc.Options{Version: stdiorpc.Version2, Handle: handleMuseRPCMessage})
	raw, err := callMuseRPC(client, acpMethodInitialize, map[string]any{
		jsonClientInfoKey: map[string]any{jsonNameKey: "agent_layer", jsonVersionKey: "1"}, "capabilities": map[string]any{"userInputDialogs": false},
	})
	var sendErr *stdiorpc.SendError
	if errors.As(err, &sendErr) {
		return nil, fmt.Errorf("initialize Muse session observer: %w", err)
	}
	if err != nil {
		return nil, err
	}
	var initialized struct {
		Schema struct {
			Version int `json:"version"`
		} `json:"schema"`
	}
	if err := json.Unmarshal(raw, &initialized); err != nil || initialized.Schema.Version != 1 {
		return nil, errors.New("initialize Muse session observer: unsupported protocol response")
	}
	return client, client.Notify(rpcInitializedMethod, map[string]any{})
}

// callMuseRPC requires a result and returns rejections as *museRPCError.
func callMuseRPC(client *stdiorpc.Client, method string, params any) (json.RawMessage, error) {
	raw, err := client.Call(method, params)
	var rejection *stdiorpc.Error
	if errors.As(err, &rejection) {
		var museErr museRPCError
		if err := json.Unmarshal(rejection.Raw, &museErr); err != nil {
			return nil, err
		}
		return nil, &museErr
	}
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("MSP response omitted result")
	}
	return raw, nil
}

// handleMuseRPCMessage acknowledges human-input requests and fails on an
// approval, which no dispatch can answer. Other frames are ignored.
func handleMuseRPCMessage(client *stdiorpc.Client, message stdiorpc.Message) error {
	if message.Method != "approval/request" && message.Method != "userInput/request" {
		return nil
	}
	if len(message.ID) > 0 {
		if err := client.Reply(message.ID, map[string]any{}); err != nil {
			return err
		}
	}
	if message.Method == "userInput/request" {
		return nil
	}
	return fmt.Errorf("muse dispatch is waiting for a human: %s", message.Method)
}

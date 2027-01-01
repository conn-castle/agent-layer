package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/stdiorpc"
)

// The view cursor and turn identity are provider-authoritative, point-in-time
// evidence, obtained without attaching or submitting a turn. A completed last
// turn cannot authorize an unlinked terminal in a new invocation.
type museRecoveryBaseline struct {
	SessionID      string    `json:"session_id"`
	RootID         string    `json:"root_id,omitempty"`
	ViewCursor     string    `json:"view_cursor"`
	ObservedAt     time.Time `json:"observed_at"`
	Source         string    `json:"source,omitempty"`
	ActiveAtRead   bool      `json:"active_at_read,omitempty"`
	PreviousRunID  string    `json:"previous_invocation_id,omitempty"`
	RootCursor     string    `json:"root_cursor,omitempty"`
	RootSequence   string    `json:"root_sequence,omitempty"`
	TerminalRootID string    `json:"terminal_root_id,omitempty"`
	TerminalState  string    `json:"terminal_state,omitempty"`

	verifyRoot func(string) (*museRecoveryBaseline, error) `json:"-"`
}

// museBaselineAttemptTimeout bounds one pre-launch `muse serve` baseline query.
// It is separate from providerVersionTimeout: Muse occasionally starts its host
// and then never answers the handshake (#526).
const museBaselineAttemptTimeout = 30 * time.Second

// museBaselineAttempts includes one retry of a hung pre-launch host. The query
// never mutates the session, so a fresh host is safe.
const museBaselineAttempts = 2

// museResumedRootTimeout bounds the single in-stream resumed-root check. That
// check runs inside the provider's stdout event handler, so it keeps the short
// version-check bound and never retries.
const museResumedRootTimeout = providerVersionTimeout

// museBaselineStderrTail is how much of the host's stderr is scanned for the
// last line; museBaselineStderrLineLimit bounds the line kept in errors.
const (
	museBaselineStderrTail      = 4096
	museBaselineStderrLineLimit = 300
)

// museBaselineStderrFile is the run-directory file that receives every
// baseline host's stderr, like provider.stderr for the provider itself.
const museBaselineStderrFile = "muse-baseline.stderr"

// museHostExitGrace is how long a host that closed its pipes gets to exit on
// its own, so its exit status survives, before it is killed.
const museHostExitGrace = time.Second

// museBaselineRead is the attempt policy for one baseline read.
type museBaselineRead struct {
	attempts int
	timeout  time.Duration
	// stderrPath, when set, receives host stderr in append mode; otherwise it
	// is discarded.
	stderrPath string
	// stop, when set, is checked before every attempt; a non-nil error ends the
	// read and is returned inside museBaselineStopped.
	stop func() error
	// logRetry, when set, records a retried attempt.
	logRetry func(string)
}

// museBaselineStopped carries the stop hook's refusal so callers can return it
// unchanged rather than as a baseline failure.
type museBaselineStopped struct{ err error }

func (e *museBaselineStopped) Error() string { return e.err.Error() }
func (e *museBaselineStopped) Unwrap() error { return e.err }

// museBaselineTimeoutError is a host that started but never answered a step.
// It is the only failure that is retried: early exits, closed pipes, and
// protocol answers repeat on a fresh host.
type museBaselineTimeoutError struct {
	step     string
	timeout  time.Duration
	attempts int
	stderr   string
}

func (e *museBaselineTimeoutError) Error() string {
	message := fmt.Sprintf("muse serve did not answer %s within %s", e.step, e.timeout)
	if e.attempts > 1 {
		message += fmt.Sprintf(" (%d attempts)", e.attempts)
	}
	return message + e.stderr
}

// museBaselineStepError names the protocol step whose response never arrived.
type museBaselineStepError struct {
	step string
	err  error
}

func (e *museBaselineStepError) Error() string { return e.step + ": " + e.err.Error() }
func (e *museBaselineStepError) Unwrap() error { return e.err }

func readMuseRecoveryBaseline(command providerCommand, root string, read museBaselineRead) (*museRecoveryBaseline, error) {
	var earlier *museBaselineTimeoutError
	for attempt := 1; ; attempt++ {
		if read.stop != nil {
			if err := read.stop(); err != nil {
				return nil, &museBaselineStopped{err: err}
			}
		}
		if earlier != nil && read.logRetry != nil {
			read.logRetry(fmt.Sprintf("agent-layer: Muse recovery baseline attempt %d failed, retrying with a fresh host: %v", attempt-1, earlier))
		}
		baseline, err := readMuseRecoveryBaselineOnce(command, root, read)
		if err == nil {
			return baseline, nil
		}
		var timeout *museBaselineTimeoutError
		if !errors.As(err, &timeout) {
			if earlier != nil {
				return nil, fmt.Errorf("%w (after attempt %d timed out waiting for %s)", err, attempt-1, earlier.step)
			}
			return nil, err
		}
		if attempt >= read.attempts {
			timeout.attempts = attempt
			return nil, timeout
		}
		earlier = timeout
	}
}

// newMuseServeCommand returns an unstarted `muse serve` for the dispatch,
// attached to a freshly created offline helper container when the dispatch is
// isolated. Run it with startMuseHost; release removes any helper container
// after it exits.
func newMuseServeCommand(command providerCommand, root string) (*exec.Cmd, func() error, error) {
	if command.Isolated != nil {
		return isolatedMuseServeCommand(command, root)
	}
	// #nosec G204 -- command.Path is the already resolved, version-checked Muse binary.
	//nolint:noctx // ownedprocess.Start owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(command.Path, "serve")
	cmd.Dir = command.WorkDir
	if cmd.Dir == "" {
		cmd.Dir = root
	}
	cmd.Env = command.Env
	// Muse's launcher updates in the background, and stopping the host's group
	// would kill that update. Leave updates to the provider itself.
	cmd.Env = append(cmd.Environ(), "MUSE_NO_AUTO_UPDATE=1")
	return cmd, func() error { return nil }, nil
}

// museHostPipeError names the host pipe that could not be opened.
type museHostPipeError struct {
	pipe string
	err  error
}

func (e *museHostPipeError) Error() string { return e.err.Error() }
func (e *museHostPipeError) Unwrap() error { return e.err }

// startMuseHost starts a `muse serve` host whose process group stops when ctx
// ends or the host exits. The caller closes both pipes. They are not exec's own
// pipes, which are closed once the host exits: a read must then see its
// remaining output and EOF, not a pipe closed on this side.
func startMuseHost(ctx context.Context, cmd *exec.Cmd) (stdin, stdout *os.File, wait func() error, err error) {
	hostIn, stdin, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, &museHostPipeError{"stdin", err}
	}
	defer func() { _ = hostIn.Close() }()
	stdout, hostOut, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, nil, nil, &museHostPipeError{"stdout", err}
	}
	defer func() { _ = hostOut.Close() }()
	cmd.Stdin, cmd.Stdout = hostIn, hostOut
	wait, err = ownedprocess.Start(ctx, cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, nil, nil, err
	}
	return stdin, stdout, wait, nil
}

func readMuseRecoveryBaselineOnce(command providerCommand, root string, read museBaselineRead) (baseline *museRecoveryBaseline, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), read.timeout)
	defer cancel()
	cmd, release, err := newMuseServeCommand(command, root)
	if err != nil {
		return nil, err
	}
	defer func() {
		if releaseErr := release(); releaseErr != nil {
			baseline, err = nil, errors.Join(err, fmt.Errorf("remove isolated muse serve container: %w", releaseErr))
		}
	}()
	// A file needs no exec copy goroutine, so a descendant holding stderr never
	// delays this read. Only this attempt's bytes are scanned on failure.
	stderr, stderrStart := openMuseBaselineStderr(read.stderrPath)
	if stderr != nil {
		defer func() { _ = stderr.Close() }()
		cmd.Stderr = stderr
	}
	// The deadline must not stop the host itself: its EOF could then arrive
	// before the watcher closes the pipes and look like the host's own exit.
	hostCtx, stopHost := context.WithCancel(context.Background())
	defer stopHost()
	started := time.Now()
	stdin, stdout, wait, err := startMuseHost(hostCtx, cmd)
	if err != nil {
		return nil, err
	}
	// Only a local close interrupts I/O with os.ErrClosed. EOF means the host
	// exited on its own, even if the deadline elapsed before we handled it.
	closePipes := func() { _ = stdout.Close(); _ = stdin.Close() }
	defer closePipes()
	stopDeadline := context.AfterFunc(ctx, closePipes)
	baseline, err = queryMuseRecoveryBaseline(stdin, stdout, command.SessionID)
	timedOut := !stopDeadline() && errors.Is(err, os.ErrClosed)
	elapsed := time.Since(started).Round(time.Millisecond)
	_ = stdin.Close()
	if err != nil && !timedOut && isMuseTransportError(err) {
		// A host that closed its pipes is likely exiting; keep its exit status.
		defer time.AfterFunc(museHostExitGrace, stopHost).Stop()
	} else {
		stopHost()
	}
	waitErr := wait()
	if err == nil {
		// This read stopped the host itself. On a busy machine that stop can be
		// unprovable, which says nothing about the answer already received.
		return baseline, nil
	}
	step := "the recovery baseline query"
	var stepErr *museBaselineStepError
	if errors.As(err, &stepErr) {
		step = stepErr.step
	}
	detail := museStderrDetail(read.stderrPath, stderrStart)
	if timedOut {
		return nil, &museBaselineTimeoutError{step: step, timeout: read.timeout, stderr: detail}
	}
	if isMuseTransportError(err) {
		// Report the host's own exit code; a kill by this read's cleanup is not one.
		status := ""
		if waitErr == nil {
			status = " (exit status 0)"
		} else if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok && exitErr.Exited() {
			status = fmt.Sprintf(" (exit status %d)", exitErr.ExitCode())
		}
		return nil, fmt.Errorf("muse serve stopped before answering %s after %s%s: %w%s", step, elapsed, status, err, detail)
	}
	return nil, err
}

// openMuseBaselineStderr opens path for appended host stderr and returns its
// size before this attempt. Without a path, or if it cannot be opened, stderr
// is discarded: diagnostics never fail the read.
func openMuseBaselineStderr(path string) (*os.File, int64) {
	if path == "" {
		return nil, 0
	}
	// #nosec G304 -- Agent Layer-owned run directory.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, 0
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0
	}
	return file, info.Size()
}

// isMuseTransportError reports a host that exited or closed its pipes, as
// opposed to a protocol answer such as an RPC error or a mismatched session.
func isMuseTransportError(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EPIPE)
}

// museStderrDetail returns the last stderr line this attempt wrote to path,
// read with one bounded ReadAt from the end, and names the file that keeps
// the full output.
func museStderrDetail(path string, start int64) string {
	if path == "" {
		return ""
	}
	file, err := os.Open(path) // #nosec G304 -- Agent Layer-owned run directory.
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return ""
	}
	offset := max(start, info.Size()-museBaselineStderrTail)
	if offset >= info.Size() {
		return ""
	}
	tail := make([]byte, info.Size()-offset)
	n, _ := file.ReadAt(tail, offset)
	line := sanitizeMuseStderrLine(tail[:n])
	if line == "" {
		return ""
	}
	return "; muse serve stderr: " + line + " (full stderr: " + path + ")"
}

// sanitizeMuseStderrLine returns the last non-empty line, bounded and made
// single-line, for use in an error.
func sanitizeMuseStderrLine(tail []byte) string {
	lines := strings.Split(strings.ToValidUTF8(string(tail), "�"), "\n")
	line := ""
	for i := len(lines) - 1; i >= 0 && line == ""; i-- {
		line = singleLineMuseText(lines[i])
	}
	if len(line) <= museBaselineStderrLineLimit {
		return line
	}
	cut := museBaselineStderrLineLimit
	for cut > 0 && !utf8.RuneStart(line[cut]) {
		cut--
	}
	return line[:cut] + "..."
}

// singleLineMuseText replaces control, line/paragraph separator, and format
// (including bidi override) runes with spaces, so provider text cannot split
// or visually reorder a single-line error.
func singleLineMuseText(text string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf) {
			return ' '
		}
		return r
	}, text))
}

func queryMuseRecoveryBaseline(stdin io.Writer, stdout io.Reader, sessionID string) (*museRecoveryBaseline, error) {
	client, err := newMuseRPCClient(stdin, stdout, false)
	if err != nil {
		return nil, &museBaselineStepError{step: acpMethodInitialize, err: err}
	}
	frame, err := callMuseRPC(client, museSessionRead, map[string]any{jsonSessionIDCamelKey: sessionID, museExcludeItems: true})
	if err != nil {
		return nil, &museBaselineStepError{step: museSessionRead, err: err}
	}
	var result struct {
		Session struct {
			ID           string `json:"sessionId"`
			ActiveTurnID string `json:"activeTurnId"`
		} `json:"session"`
		LastTurn struct {
			TurnID   string `json:"turnId"`
			Terminal string `json:"terminal"`
		} `json:"lastTurn"`
		ViewCursor string `json:"viewCursor"`
	}
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		return nil, err
	}
	if result.Session.ID != sessionID {
		return nil, errors.New("muse recovery baseline omitted the expected session")
	}
	switch result.LastTurn.Terminal {
	case dispatchStateCompleted, dispatchStateFailed, dispatchStateCancelled:
	default:
		result.LastTurn.Terminal, result.LastTurn.TurnID = "", ""
	}
	id := result.Session.ActiveTurnID
	if id == "" && (result.LastTurn.Terminal == dispatchStateFailed || result.LastTurn.Terminal == dispatchStateCancelled) {
		id = result.LastTurn.TurnID
	}
	return &museRecoveryBaseline{SessionID: sessionID, RootID: id, ViewCursor: result.ViewCursor, ObservedAt: time.Now().UTC(), Source: museSessionRead, ActiveAtRead: result.Session.ActiveTurnID != "", TerminalRootID: result.LastTurn.TurnID, TerminalState: result.LastTurn.Terminal}, nil
}

// museInitializeParams withholds the tool that asks the user questions, which
// no one could answer.
func museInitializeParams() map[string]any {
	return map[string]any{
		jsonClientInfoKey: map[string]any{jsonNameKey: "agent_layer", jsonVersionKey: "1"}, "capabilities": map[string]any{"userInputDialogs": false},
	}
}

func museSchemaSupported(initialized json.RawMessage) bool {
	var result struct {
		Schema struct {
			Version int `json:"version"`
		} `json:"schema"`
	}
	return json.Unmarshal(initialized, &result) == nil && result.Schema.Version == 1
}

// newMuseRPCClient completes the MSP handshake. Fork and recovery hosts reject
// unknown server requests as unsupported. An observer only watches a session
// that `muse exec` is running, so it leaves unknown requests unanswered.
func newMuseRPCClient(stdin io.Writer, stdout io.Reader, observer bool) (*museRPCClient, error) {
	client := stdiorpc.New[museRPCError](stdout, stdin, jsonRPCVersion)
	client.Handle = func(_ string, frame museRPCFrame) error {
		if frame.Method != museApprovalRequest && frame.Method != museUserInputRequest {
			if !observer && frame.Method != "" && len(frame.ID) > 0 {
				return client.Reply(frame.ID, nil, &stdiorpc.Error{Code: acpRPCMethodNotFound, Message: "Method not found"})
			}
			return nil
		}
		if len(frame.ID) > 0 {
			if err := client.Reply(frame.ID, map[string]any{}, nil); err != nil {
				return err
			}
		}
		if frame.Method == museUserInputRequest {
			return nil
		}
		return fmt.Errorf("muse dispatch is waiting for a human: %s", frame.Method)
	}
	frame, err := callMuseRPC(client, acpMethodInitialize, museInitializeParams())
	if _, ok := errors.AsType[*stdiorpc.SendError](err); ok {
		return nil, fmt.Errorf("initialize Muse session observer: %w", err)
	}
	if err != nil {
		return nil, err
	}
	if !museSchemaSupported(frame.Result) {
		return nil, errors.New("initialize Muse session observer: unsupported protocol response")
	}
	if err := client.Notify(rpcInitializedMethod, map[string]any{}); err != nil {
		return nil, err
	}
	return client, nil
}

// The view fold can lag runtime linkage after a crash. Retained root evidence
// from this conversation's stopped, failed invocation supplies that missing
// baseline. It never authorizes an arbitrary root solely by session equality.
func resolveMuseRecoveryBaseline(root, previousID string, baseline *museRecoveryBaseline) (*museRecoveryBaseline, error) {
	if previousID != "" {
		previous, err := loadRunRecord(root, previousID)
		if err != nil {
			return nil, err
		}
		if previous.Agent != AgentMuse || previous.ProviderSessionID != baseline.SessionID {
			return nil, errors.New("muse previous invocation belongs to another provider or session")
		}
		if !previous.TerminationConfirmed {
			return nil, errors.New("muse previous invocation termination is unconfirmed")
		}
		if previous.State == dispatchStateFailed || previous.State == dispatchStateInterrupted || previous.State == dispatchStateCancelled {
			id, cursor, sequence := previous.MuseRootID, previous.MuseRootCursor, previous.MuseRootSequence
			if id == "" && previous.ProviderLaunchIntent {
				// Old records predate normalized root provenance. Replay only the owned
				// captured stream with the same lineage validation used for live stdout.
				file, err := openOwnedRegularFile(filepathForRun(root, previousID), previous.StdoutPath)
				if err != nil {
					return nil, err
				}
				var replayErr error
				if !isMuseServeCapture(file) { // A serve run records each turn as it starts.
					replayErr = readStructuredEventsWithLineage(file, io.Discard, AgentMuse, baseline.SessionID, false, func(event providerEvent) error {
						if event.Kind == eventSession && event.RootID != "" {
							id, cursor, sequence = event.RootID, event.Cursor, event.Sequence
						}
						if event.Kind == eventFailure {
							return errors.New("retained Muse stream ended at rejection")
						}
						return nil
					}, nil)
				}
				_ = file.Close()
				if replayErr != nil {
					return nil, fmt.Errorf("replay retained Muse stream: %w", replayErr)
				}
			}
			if id != "" {
				if baseline.ActiveAtRead && baseline.RootID != id {
					return nil, errors.New("muse active snapshot conflicts with the previous owned root")
				}
				baseline.RootID, baseline.RootCursor, baseline.RootSequence = id, cursor, sequence
				baseline.Source = "previous_invocation"
				baseline.PreviousRunID = previousID
			}
		}
	}
	if baseline.RootID == "" && baseline.ViewCursor == "" {
		return nil, errors.New("muse session has no authoritative root or view cursor baseline")
	}
	return baseline, nil
}

// isMuseServeCapture reads the first record and rewinds.
func isMuseServeCapture(file *os.File) bool {
	var first struct {
		JSONRPC string `json:"jsonrpc"`
	}
	err := json.NewDecoder(file).Decode(&first)
	_, seekErr := file.Seek(0, io.SeekStart)
	return err == nil && seekErr == nil && first.JSONRPC != ""
}

// A resumed exec can submit a new turn yet omit command/root announcements on
// stdout. Require its earlier task linkage AND an independent, advanced session
// view naming that exact root terminal, never just an equal session ID.
func verifyMuseResumedRoot(command providerCommand, root, stderrPath string, baseline *museRecoveryBaseline, id string, timeout time.Duration) (*museRecoveryBaseline, error) {
	observed, err := readMuseRecoveryBaseline(command, root, museBaselineRead{attempts: 1, timeout: timeout, stderrPath: stderrPath})
	if err != nil {
		return nil, err
	}
	if observed.TerminalRootID != id || observed.ViewCursor == "" || observed.ViewCursor == baseline.ViewCursor {
		return nil, errors.New("muse resumed root lacks a new authoritative terminal cursor")
	}
	switch observed.TerminalState {
	case dispatchStateCompleted, dispatchStateFailed, dispatchStateCancelled:
	default:
		return nil, errors.New("muse resumed root snapshot has no terminal state")
	}
	observed.RootID = id
	observed.Source = museRecoveredRoot
	return observed, nil
}

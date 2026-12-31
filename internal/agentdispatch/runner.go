package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolateddocker"
	"github.com/conn-castle/agent-layer/internal/config"
)

type captureWriter struct {
	file    *os.File
	mu      sync.Mutex
	closed  bool
	secrets []string
	pending string
}

func newCaptureWriter(path string, secrets []string) (*captureWriter, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- path is in an isolated dispatch run directory.
	if err != nil {
		return nil, err
	}
	return &captureWriter{file: file, secrets: secrets}, nil
}

func (w *captureWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.file == nil {
		return 0, fs.ErrClosed
	}
	if len(w.secrets) == 0 {
		return w.file.Write(data)
	}
	// A key can span writes. Retain only a suffix that could start a key.
	text := config.RedactSecrets(w.pending+string(data), w.secrets...)
	cut := len(text) - longestSecretPrefixSuffix(text, w.secrets)
	if _, err := w.file.WriteString(text[:cut]); err != nil {
		return 0, err
	}
	w.pending = strings.Clone(text[cut:])
	return len(data), nil
}

func (w *captureWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.file == nil {
		return nil
	}
	w.closed = true
	var err error
	if w.pending != "" {
		_, err = w.file.WriteString(w.pending)
	}
	return errors.Join(err, w.file.Close())
}

func longestSecretPrefixSuffix(text string, secrets []string) int {
	best := 0
	for _, secret := range secrets {
		limit := min(len(text), len(secret)-1)
		for n := limit; n > best; n-- {
			if text[len(text)-n:] == secret[:n] {
				best = n
				break
			}
		}
	}
	return best
}

// redactError replaces any configured secret values in err while preserving
// dispatch exit codes, failure kinds, and retry/termination wrapper markers.
func redactError(err error, secrets ...string) error {
	if err == nil || len(secrets) == 0 {
		return err
	}
	orig := err.Error()
	redacted := config.RedactSecrets(orig, secrets...)
	if redacted == orig {
		return err
	}
	out := withFailureKind(errors.New(redacted), failureKindFromError(err))
	var dispatchErr *ExitError
	if errors.As(err, &dispatchErr) {
		out = &ExitError{Code: dispatchErr.Code, Err: out}
	}
	var rejection *preExecutionRejectionError
	if errors.As(err, &rejection) {
		out = &preExecutionRejectionError{err: out}
	}
	var preStart *preStartFailure
	if errors.As(err, &preStart) {
		out = &preStartFailure{err: out}
	}
	var unproven *unprovenProviderTerminationError
	if errors.As(err, &unproven) {
		out = &unprovenProviderTerminationError{err: out}
	}
	return out
}

type executionResult struct {
	SessionID  string
	Complete   bool
	AnswerSeen bool
	Answer     string
	Usage      *Usage
}

// After terminal evidence or process exit, only shutdown and output draining
// remain. This is not an idle timeout for an actively working provider.
const providerShutdownGrace = 5 * time.Second

const shutdownSemanticTerminal = "semantic_terminal"

// Each run-record write is locked and fsynced, and token-level progress events
// can outpace it. Persisting every one stalls the stream reader until a
// finished provider misses providerShutdownGrace, so progress-only activity is
// persisted at most this often. The in-memory timestamp stays current for the
// next write.
const progressActivityPersistInterval = time.Second

// unprovenProviderTerminationError marks a provider failure whose process
// group may still be live. Failure finalization must preserve the active claim
// and nonterminal run evidence until a later cancellation or recovery proves
// that ownership is dead.
type unprovenProviderTerminationError struct{ err error }

func (e *unprovenProviderTerminationError) Error() string { return e.err.Error() }
func (e *unprovenProviderTerminationError) Unwrap() error { return e.err }

// newUnprovenProviderTerminationError preserves the primary provider exit
// classification while adding the failed group-death proof. The returned type
// tells dispatch finalization to retain the active claim and run evidence.
func newUnprovenProviderTerminationError(primary error, message string, proofErr error) *unprovenProviderTerminationError {
	return &unprovenProviderTerminationError{err: errors.Join(
		primary,
		wrapExitError(ExitTargetFailure, fmt.Sprintf("%s: %v", message, proofErr), proofErr),
	)}
}

func startFencedProvider(root string, run *dispatchRun, cmd *exec.Cmd, command providerCommand, promptAtStart bool) error {
	return withRunLock(run.Dir, func() error {
		current, err := loadRunRecord(root, run.Record.ID)
		if err != nil {
			return err
		}
		if current.EventsPath == "" && run.Record.EventsPath != "" {
			current.EventsPath = run.Record.EventsPath
		}
		if err := startFencedProviderError(current, nil); err != nil {
			run.Record = current
			return err
		}
		if terminalDispatchState(current.State) {
			run.Record = current
			return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is already %s", current.ID, current.State))
		}
		// Even a failed create can leave a labelled container. Prove
		// cleanup under the launch lock before declaring a safe failure.
		failLaunch := func(primary error, stage string, preStart bool) error {
			if command.Isolated != nil {
				if err := isolatedRunContainers(command.Env, current).RemoveAndVerify(); err != nil {
					return newUnprovenProviderTerminationError(primary, "remove isolated dispatch container after "+stage+" failure", err)
				}
			}
			if preStart {
				return &preStartFailure{err: primary}
			}
			return primary
		}
		// Include launch metadata in the first intent write, which replaces run.Record.
		current.AgentLayerBuild = run.Record.AgentLayerBuild
		current.MuseRecovery = run.Record.MuseRecovery
		path := filepath.Join(run.Dir, dispatchRunFile)
		if command.Isolated != nil {
			docker := isolateddocker.CLI{Env: command.Env}
			if err := docker.CheckLocal(); err != nil {
				return &preStartFailure{err: wrapExitError(ExitTargetFailure, "create isolated dispatch container", err)}
			}
			now := time.Now().UTC()
			current.IsolatedCreateIntent = true
			current.IsolatedDaemonID = command.Isolated.DaemonID
			current.Revision++
			current.UpdatedAt = now
			if err := validateRunRecord(current); err != nil {
				return err
			}
			if err := writeJSONAtomic(path, current); err != nil {
				return &preStartFailure{err: wrapExitError(ExitConfig, "write isolated container create intent", err)}
			}
			run.Record = current
			containerID, err := docker.Create(command.Isolated.CreateArgs)
			if err != nil {
				primary := wrapExitError(ExitTargetFailure, "create isolated dispatch container", err)
				return failLaunch(primary, "create", true)
			}
			current.IsolatedContainerID = containerID
			cmd.Args = append(cmd.Args, containerID)
		}
		now := time.Now().UTC()
		current.ProviderLaunchIntent = true
		// Setup hosts never receive a prompt. RPC providers submit it under a separate fence.
		current.PromptDelivery = statusUnknown
		if !promptAtStart {
			current.PromptDelivery = promptNotDelivered
		}
		current.Revision++
		current.UpdatedAt = now
		if err := validateRunRecord(current); err != nil {
			return failLaunch(err, "record validation", false)
		}
		if err := writeJSONAtomic(path, current); err != nil {
			primary := wrapExitError(ExitConfig, "write dispatch launch intent", err)
			return failLaunch(primary, "launch intent write", false)
		}
		run.Record = current
		if err := cmd.Start(); err != nil {
			startErr := providerStartError(command.Provider, err)
			cleared := current
			cleared.ProviderLaunchIntent = false
			cleared.PromptDelivery = promptNotDelivered
			cleared.Revision++
			cleared.UpdatedAt = time.Now().UTC()
			if writeErr := writeJSONAtomic(path, cleared); writeErr != nil {
				primary := errors.Join(&preStartFailure{err: startErr}, wrapExitError(ExitConfig, "clear dispatch launch intent after start failure", writeErr))
				return failLaunch(primary, "start", false)
			}
			run.Record = cleared
			return failLaunch(startErr, "start", true)
		}
		started := current
		started.PID = cmd.Process.Pid
		started.ProcessGroupID = cmd.Process.Pid
		started.ProcessStartIdentity = processStartIdentity(cmd.Process.Pid)
		started.State = dispatchStateRunning
		started.RecoveryState = recoveryAcceptanceUnknown
		now = time.Now().UTC()
		started.LastActivityAt = &now
		started.Revision++
		started.UpdatedAt = now
		if err := validateRunRecord(started); err != nil {
			run.Record.PID = started.PID
			run.Record.ProcessGroupID = started.ProcessGroupID
			run.Record.ProcessStartIdentity = started.ProcessStartIdentity
			return stopUnpublishedProvider(cmd, command.Env, started, err, "terminate dispatch provider process group after record validation failure")
		}
		if err := writeJSONAtomic(path, started); err != nil {
			run.Record.PID = started.PID
			run.Record.ProcessGroupID = started.ProcessGroupID
			run.Record.ProcessStartIdentity = started.ProcessStartIdentity
			return stopUnpublishedProvider(cmd, command.Env, started,
				wrapExitError(ExitConfig, "write dispatch provider identity", err),
				"terminate dispatch provider process group after identity publication failure")
		}
		run.Record = started
		return nil
	})
}

// dispatchLaunchRefused reports the cancellation or fence that
// startFencedProvider would refuse anyway, so pre-launch work can stop early.
// A record that cannot be read is left to that fence.
func dispatchLaunchRefused(root, runID string) error {
	if current, err := loadRunRecord(root, runID); err == nil {
		return startFencedProviderError(current, nil)
	}
	return nil
}

// appendWorkerLog adds one diagnostic line to the run's worker.log, which the
// detached worker launcher opens in append mode for the worker's own output.
func appendWorkerLog(runDir, line string) {
	// #nosec G304 -- Agent Layer-owned run directory.
	log, err := os.OpenFile(filepath.Join(runDir, workerLogFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = log.WriteString(line + "\n")
	_ = log.Close()
}

func stopUnpublishedProvider(cmd *exec.Cmd, env []string, record RunRecord, primary error, proofMessage string) error {
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	var containerErr error
	if isolatedContainerTracked(record) {
		containerErr = isolatedRunContainers(env, record).RemoveAndVerify()
	}
	if !providerProcessGroupDead(record.ProcessGroupID) || containerErr != nil {
		return newUnprovenProviderTerminationError(primary, proofMessage, errors.Join(killErr, waitErr, containerErr))
	}
	return primary
}

type providerTerminationFactory func(cmd *exec.Cmd, record RunRecord, grace time.Duration) (*providerTermination, error)

func executeProvider(
	command providerCommand,
	prompt []byte,
	run *dispatchRun,
	root string,
	newCommand CommandFactory,
	persist func(string) error,
) (executionResult, error) {
	return executeProviderWithTermination(command, prompt, run, root, newCommand, persist, newStartedProviderTermination)
}

// usesRPC reports whether the provider is driven over stdin by ACP or the
// isolated Codex app-server. Both exchange only setup messages until the
// prompt request is fenced.
func (command providerCommand) usesRPC() bool {
	return command.UseACP || (command.Provider == AgentCodex && command.Isolated != nil)
}

// RPC providers report text only for the active prompt of their own session.
func (command providerCommand) progressProvesDelivery(activity string) bool {
	return (command.Provider == AgentCodex && activity == "turn.started") || (command.usesRPC() && activity == textDeltaActivity)
}

func (command providerCommand) validateSessionEvent(current RunRecord, loadErr error, previous, id string) error {
	switch {
	case command.usesRPC() && loadErr != nil:
		return loadErr
	case command.usesRPC() && (current.LaunchFenced || current.PromptDelivery != promptNotDelivered || !current.ProviderLaunchIntent):
		return exitError(ExitUnavailable, "provider prompt handoff is no longer authorized")
	case id == "":
		return errors.New("provider returned an empty session ID")
	case previous != "" && previous != id:
		return errors.New("provider returned conflicting session IDs")
	case command.SessionID != "" && command.SessionID != id:
		return errors.New("provider returned a session ID different from the requested conversation")
	}
	return nil
}

type providerPipes struct {
	childIn, childOut, stderrWrite *os.File
	stdout, stderr, stdoutWrite    *os.File
	acpRead, acpWrite              *os.File
	transport                      *isolatedbridge.Stdio
}

// close also covers partial setup and failures before cmd.Start.
func (p *providerPipes) close() {
	for _, f := range []*os.File{p.childIn, p.childOut, p.stderrWrite, p.stdout, p.stderr, p.stdoutWrite, p.acpRead, p.acpWrite} {
		if f != nil {
			_ = f.Close()
		}
	}
	if p.transport != nil {
		_ = p.transport.Close()
	}
}

func (p *providerPipes) open(cmd *exec.Cmd, command providerCommand, runDir string, prompt []byte) error {
	var err error
	if command.usesRPC() {
		p.acpRead, p.acpWrite, err = os.Pipe()
		if err != nil {
			return wrapExitError(ExitTargetFailure, "open dispatch ACP stdin", err)
		}
		p.childIn = p.acpRead
	} else if command.Isolated == nil {
		// An unlinked file avoids an exec copy goroutine that can outlive
		// the leader when a descendant inherits an unread pipe.
		p.childIn, err = os.CreateTemp(runDir, "provider-stdin-*")
		if err != nil {
			return wrapExitError(ExitConfig, "create dispatch provider stdin", err)
		}
		if err := os.Remove(p.childIn.Name()); err != nil {
			return wrapExitError(ExitConfig, "unlink dispatch provider stdin", err)
		}
		if _, err := p.childIn.Write(prompt); err != nil {
			return wrapExitError(ExitConfig, "write dispatch provider stdin", err)
		}
		if _, err := p.childIn.Seek(0, io.SeekStart); err != nil {
			return wrapExitError(ExitConfig, "rewind dispatch provider stdin", err)
		}
	}
	// Own the output pipes so cmd.Wait cannot close them before the readers drain.
	p.stdout, p.stdoutWrite, err = os.Pipe()
	if err != nil {
		return wrapExitError(ExitTargetFailure, "open dispatch provider stdout", err)
	}
	p.stderr, p.stderrWrite, err = os.Pipe()
	if err != nil {
		return wrapExitError(ExitTargetFailure, "open dispatch provider stderr", err)
	}
	p.childOut = p.stdoutWrite
	if command.Isolated != nil {
		// Docker carries yamux frames. The mux owns the provider ends of
		// stdout and (for ACP) stdin until shutdown.
		var writer, reader *os.File
		p.childIn, writer, err = os.Pipe()
		if err != nil {
			return wrapExitError(ExitTargetFailure, "open isolated container stdin", err)
		}
		reader, p.childOut, err = os.Pipe()
		if err != nil {
			_ = writer.Close()
			return wrapExitError(ExitTargetFailure, "open isolated container stdout", err)
		}
		p.transport = &isolatedbridge.Stdio{ReadCloser: reader, WriteCloser: writer}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = p.childIn, p.childOut, p.stderrWrite
	return nil
}

func (p *providerPipes) closeChildEnds() {
	_ = p.childIn.Close()
	_ = p.childOut.Close()
	_ = p.stderrWrite.Close()
}

func (p *providerPipes) startMux(
	ctx context.Context, command providerCommand, prompt []byte, requestStop func(), setFailure func(error),
) (*isolatedbridge.Host, error) {
	if command.Provider == AgentMuse {
		// stageIsolatedMuseConfig supplies the entire prompt via --prompt-file.
		prompt = nil
	}
	launch := command.Isolated
	cfg := isolatedbridge.HostConfig{
		Handshake: launch.Handshake, Proxy: launch.Proxy,
		Stdin: io.NopCloser(bytes.NewReader(prompt)), Stdout: p.stdoutWrite,
		RequestStop: requestStop, OutputError: setFailure,
	}
	if p.acpRead != nil {
		cfg.Stdin = p.acpRead
	}
	if launch.StagedMCP.Executable != "" {
		cfg.MCPCommand = launch.mcpCommand
	}
	return isolatedbridge.StartHost(ctx, p.transport, cfg)
}

// Sanitize before persisting or interpreting events. Rewriting an identifier
// would break subsequent resume or fork requests, so reject it instead.
func (event *providerEvent) sanitize(secrets []string) error {
	if len(secrets) == 0 {
		return nil
	}
	ids := []string{event.SessionID, event.RootID, event.CandidateID, event.BackgroundID, event.Cursor, event.Sequence}
	if event.checkpoint != nil {
		ids = append(ids, *event.checkpoint)
	}
	if r := event.Recovery; r != nil {
		ids = append(ids, r.SessionID, r.RootID, r.ViewCursor, r.Source, r.PreviousRunID, r.RootCursor, r.RootSequence, r.TerminalRootID, r.TerminalState)
	}
	for _, id := range ids {
		if config.ContainsAnySecret(id, secrets) {
			return exitError(ExitTargetFailure, "provider emitted an identifier containing a configured API key")
		}
	}
	fields := []*string{&event.Answer, &event.Reason, &event.Activity, &event.LineageSource, &event.CompletionScope}
	if denial := event.ToleratedDenial; denial != nil {
		fields = append(fields, &denial.ToolName, &denial.ToolUseID)
	}
	for _, field := range fields {
		*field = config.RedactSecrets(*field, secrets...)
	}
	if event.Usage != nil && event.Usage.Model != "" {
		event.Usage.Model = config.RedactSecrets(event.Usage.Model, secrets...)
	}
	return nil
}

type providerCaptures struct {
	stdout  *captureWriter
	stderr  *captureWriter
	events  *captureWriter
	lineage *captureWriter
}

func openProviderCaptures(run *dispatchRun, command providerCommand) (*providerCaptures, error) {
	captures := &providerCaptures{}
	var err error
	if captures.stdout, err = newCaptureWriter(run.Record.StdoutPath, command.RedactSecrets); err != nil {
		return nil, wrapExitError(ExitConfig, "create dispatch stdout capture", err)
	}
	if captures.stderr, err = newCaptureWriter(run.Record.StderrPath, command.RedactSecrets); err != nil {
		captures.close()
		return nil, wrapExitError(ExitConfig, "create dispatch stderr capture", err)
	}
	if run.Record.EventsPath == "" {
		run.Record.EventsPath = filepath.Join(run.Dir, "provider.events")
	}
	if captures.events, err = newCaptureWriter(run.Record.EventsPath, command.RedactSecrets); err != nil {
		captures.close()
		return nil, wrapExitError(ExitConfig, "create dispatch event capture", err)
	}
	if command.ClaudeLineage {
		if run.Record.LineagePath == "" {
			captures.close()
			return nil, exitError(ExitConfig, "Claude lineage-capable command has no lineage artifact path")
		}
		if captures.lineage, err = newCaptureWriter(run.Record.LineagePath, command.RedactSecrets); err != nil {
			captures.close()
			return nil, wrapExitError(ExitConfig, "create dispatch lineage capture", err)
		}
	}
	return captures, nil
}

func (c *providerCaptures) close() {
	if c == nil {
		return
	}
	for _, writer := range []*captureWriter{c.lineage, c.events, c.stderr, c.stdout} {
		_ = writer.Close()
	}
}

func prepareMuseRecoveryBaseline(command *providerCommand, run *dispatchRun, root string) error {
	if command.Provider != AgentMuse || command.RunMode != dispatchModeResume {
		return nil
	}
	if command.MuseBaseline == nil {
		baseline, err := readMuseRecoveryBaseline(*command, root, museBaselineRead{
			attempts:   museBaselineAttempts,
			timeout:    museBaselineAttemptTimeout,
			stderrPath: filepath.Join(run.Dir, museBaselineStderrFile),
			stop:       func() error { return dispatchLaunchRefused(root, run.Record.ID) },
			logRetry:   func(line string) { appendWorkerLog(run.Dir, line) },
		})
		// A cancellation or fence keeps the refusal startFencedProvider would give.
		var stopped *museBaselineStopped
		if errors.As(err, &stopped) {
			return stopped.err
		}
		if err != nil {
			return wrapExitError(ExitTargetFailure, "read Muse recovery baseline before launch", err)
		}
		baseline, err = resolveMuseRecoveryBaseline(root, run.Record.PreviousRunID, baseline)
		if err != nil {
			return wrapExitError(ExitTargetFailure, "establish Muse recovery ownership before launch", err)
		}
		command.MuseBaseline = baseline
	}
	if command.MuseBaseline.SessionID != command.SessionID {
		return exitError(ExitTargetFailure, "Muse recovery baseline belongs to another session")
	}
	cmdCopy := *command
	baseline := command.MuseBaseline
	baseline.verifyRoot = func(id string) (*museRecoveryBaseline, error) {
		return verifyMuseResumedRoot(cmdCopy, root, filepath.Join(run.Dir, museBaselineStderrFile), baseline, id)
	}
	run.Record.MuseRecovery = command.MuseBaseline
	return nil
}

type asyncSessionMCPStopper struct {
	runDir string
	once   sync.Once
	done   chan struct{}
	err    error
}

func newAsyncSessionMCPStopper(runDir string) *asyncSessionMCPStopper {
	return &asyncSessionMCPStopper{runDir: runDir, done: make(chan struct{})}
}

func (s *asyncSessionMCPStopper) start() {
	s.once.Do(func() {
		go func() {
			defer close(s.done)
			s.err = closeAndTerminateSessionMCPProcesses(s.runDir, providerTerminationGrace)
		}()
	})
}

func (s *asyncSessionMCPStopper) wait() error {
	s.start()
	<-s.done
	return s.err
}

type providerExecution struct {
	command       providerCommand
	root          string
	run           *dispatchRun
	persist       func(string) error
	buildIdentity agentLayerBuildIdentity
	leader        RunRecord
	termination   *providerTermination
	captures      *providerCaptures
	stdoutPipe    *os.File
	stderrPipe    *os.File
	terminal      chan struct{}

	stdoutDrained    atomic.Bool
	stderrDrained    atomic.Bool
	stdoutReaderDone atomic.Bool
	stderrReaderDone atomic.Bool
	pipesForceClosed atomic.Bool

	mu              sync.Mutex
	result          executionResult
	pendingAnswer   string
	pendingWorkflow bool
	// lastDiagnostic keeps the latest non-terminal provider error, such as a
	// Codex error event, so a run that then exits without a terminal failure
	// event still includes the last reported diagnostic.
	lastDiagnostic        string
	usage                 *Usage
	semanticErr           error
	preExecutionRejection bool
	lastPersisted         time.Time
	lastEvent             providerEvent
}

func newProviderExecution(
	command providerCommand,
	root string,
	run *dispatchRun,
	persist func(string) error,
	buildIdentity agentLayerBuildIdentity,
	leader RunRecord,
	termination *providerTermination,
	captures *providerCaptures,
	stdoutPipe, stderrPipe *os.File,
) *providerExecution {
	return &providerExecution{
		command:       command,
		root:          root,
		run:           run,
		persist:       persist,
		buildIdentity: buildIdentity,
		leader:        leader,
		termination:   termination,
		captures:      captures,
		stdoutPipe:    stdoutPipe,
		stderrPipe:    stderrPipe,
		terminal:      make(chan struct{}, 1),
	}
}

func (e *providerExecution) semanticTerminal() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.result.Complete || e.preExecutionRejection
}

func (e *providerExecution) reportLifecycle(snapshot providerLifecycleSnapshot) error {
	e.mu.Lock()
	snapshot.SemanticTerminal = e.result.Complete || e.preExecutionRejection
	snapshot.PendingWorkflow = e.pendingWorkflow
	snapshot.RootID, snapshot.BackgroundID = e.lastEvent.RootID, e.lastEvent.BackgroundID
	snapshot.CandidateRootID, snapshot.RootEvidence = e.lastEvent.CandidateID, e.lastEvent.Recovery
	snapshot.Cursor, snapshot.Sequence, snapshot.LineageSource = e.lastEvent.Cursor, e.lastEvent.Sequence, e.lastEvent.LineageSource
	if !e.lastEvent.ReceivedAt.IsZero() {
		received := e.lastEvent.ReceivedAt
		snapshot.LastReceivedAt = &received
	}
	e.mu.Unlock()
	snapshot.ObservedAt = time.Now().UTC()
	snapshot.StdoutDrained, snapshot.StderrDrained = e.stdoutDrained.Load(), e.stderrDrained.Load()
	snapshot.StdoutReaderDone, snapshot.StderrReaderDone = e.stdoutReaderDone.Load(), e.stderrReaderDone.Load()
	snapshot.StdoutWritersClosed = snapshot.StdoutDrained || providerPipeWritersClosed(e.stdoutPipe)
	snapshot.StderrWritersClosed = snapshot.StderrDrained || providerPipeWritersClosed(e.stderrPipe)
	snapshot.Build = e.buildIdentity
	snapshot.Recovery = e.command.MuseBaseline
	return json.NewEncoder(e.captures.events).Encode(providerEvent{Kind: "lifecycle", ReceivedAt: snapshot.ObservedAt, Lifecycle: &snapshot})
}

func (e *providerExecution) setFailure(err error) {
	if err == nil {
		return
	}
	e.mu.Lock()
	e.preExecutionRejection = false
	if e.semanticErr == nil {
		e.semanticErr = err
	}
	e.mu.Unlock()
	e.termination.request()
}

func (e *providerExecution) consumeEvent(event providerEvent) error {
	current, loadErr := loadRunRecord(e.root, e.run.Record.ID)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.usage = latestUsage(e.usage, e.command.RunMode, event)
	if event.checkpoint != nil {
		e.run.checkpoint = *event.checkpoint
	}
	if loadErr == nil && current.State == dispatchStateCancelled {
		e.preExecutionRejection = false
		e.semanticErr = errors.New("dispatch was cancelled")
		return e.semanticErr
	}
	if e.preExecutionRejection {
		e.preExecutionRejection = false
		return e.semanticErr
	}
	now := time.Now().UTC()
	e.run.Record.LastActivityAt = &now
	delivery := e.run.Record.PromptDelivery
	if e.command.Provider == AgentMuse && event.Kind == eventSession && event.RootID != "" {
		e.run.Record.PromptDelivery = promptDelivered
		e.run.Record.MuseRootID = event.RootID
		e.run.Record.MuseRootCursor = event.Cursor
		e.run.Record.MuseRootSequence = event.Sequence
		if event.Recovery != nil {
			e.run.Record.MuseRecovery = event.Recovery
		}
	}
	switch event.Kind {
	case eventSession:
		if err := e.command.validateSessionEvent(current, loadErr, e.result.SessionID, event.SessionID); err != nil {
			e.semanticErr = err
			return err
		}
		if e.command.Provider == AgentClaude {
			e.run.Record.PromptDelivery = promptDelivered
		}
		e.result.SessionID = event.SessionID
		e.run.Record.ProviderSessionID = event.SessionID
		// Only this reader updates run.Record. Local persistence must not
		// hold the result lock needed by provider shutdown containment.
		e.mu.Unlock()
		persistErr := e.persist(event.SessionID)
		e.mu.Lock()
		if persistErr != nil {
			if e.semanticErr == nil {
				e.semanticErr = persistErr
			}
			return persistErr
		}
		if e.command.usesRPC() {
			// The synchronous session event is the last step before
			// the prompt request. The revision-checked write below must
			// revoke non-delivery before any prompt bytes can escape.
			e.run.Record.PromptDelivery = statusUnknown
		}
	case eventProgress:
		if e.command.progressProvesDelivery(event.Activity) {
			e.run.Record.PromptDelivery = promptDelivered
		}
		if event.Activity == "muse_waiting_for_background_answer" || event.Activity == "claude_waiting_for_background_tasks" {
			e.pendingWorkflow = true
		}
		if event.Reason != "" {
			e.lastDiagnostic = event.Reason
		}
	case eventAnswer:
		e.run.Record.PromptDelivery = promptDelivered
		e.pendingAnswer = event.Answer
		e.result.AnswerSeen = true
		e.run.Record.LastOutputAt = &now
	case eventContinuation:
		e.pendingWorkflow = true
		e.result.Complete = false
		e.result.AnswerSeen = false
		e.pendingAnswer = ""
		notifyTerminal(e.terminal)
	case eventComplete:
		e.run.Record.PromptDelivery = promptDelivered
		e.pendingWorkflow = false
		e.result.Complete = true
		notifyTerminal(e.terminal)
	case eventFailure:
		if e.command.allowPreExecutionRejection(event, e.result, e.run.Record, e.semanticErr) {
			e.semanticErr = withFailureKind(errors.New(event.Reason), event.failureKind)
			e.preExecutionRejection = true
			notifyTerminal(e.terminal)
			return nil
		}
		e.preExecutionRejection = false
		e.semanticErr = withFailureKind(errors.New(event.Reason), event.failureKind)
		return e.semanticErr
	}
	// Never leave new delivery evidence only in memory.
	if event.Kind == eventProgress && e.run.Record.PromptDelivery == delivery && now.Sub(e.lastPersisted) < progressActivityPersistInterval {
		return nil
	}
	e.mu.Unlock()
	writeErr := writeRunRecord(e.run.Dir, &e.run.Record)
	e.mu.Lock()
	if writeErr != nil {
		if e.semanticErr == nil {
			e.semanticErr = writeErr
		}
		return writeErr
	}
	e.lastPersisted = now
	return nil
}

func (e *providerExecution) recordAndConsumeEvent(event providerEvent) error {
	if err := event.sanitize(e.command.RedactSecrets); err != nil {
		return err
	}
	e.mu.Lock()
	e.lastEvent = event
	e.mu.Unlock()
	if err := json.NewEncoder(e.captures.events).Encode(event); err != nil {
		return err
	}
	if event.Kind == eventFailure {
		snapshot := providerLifecycleSnapshot{
			Trigger:              "protocol_rejection",
			LeaderObservation:    processStatus(e.leader.PID, e.leader.ProcessStartIdentity),
			TerminationRequested: e.termination.hasRequested(),
		}
		_, snapshot.GroupObservation, snapshot.GroupProof = observeTermination(e.leader)
		if err := e.reportLifecycle(snapshot); err != nil {
			return err
		}
	}
	return e.consumeEvent(event)
}

func (e *providerExecution) consumeClaudeLineage(evidence claudeLineageEvidence) error {
	if writeErr := json.NewEncoder(e.captures.lineage).Encode(evidence); writeErr != nil {
		return writeErr
	}
	activity := "claude_lineage_invalid"
	switch evidence.Kind {
	case lineageKindToolUse:
		activity = "claude_agent_tool_use"
	case lineageKindTaskStarted:
		activity = "claude_task_started"
	case lineageKindTaskTerminal:
		activity = "claude_task_" + evidence.Status
	}
	return e.consumeEvent(providerEvent{Kind: eventProgress, Activity: activity})
}

func (e *providerExecution) runProviderStream(pipes *providerPipes, prompt []byte) error {
	switch {
	case e.command.UseACP:
		return runACPDispatch(pipes.acpWrite, e.stdoutPipe, e.captures.stdout, e.command, prompt, e.root, e.run, e.recordAndConsumeEvent, &e.pipesForceClosed)
	case e.command.usesRPC():
		return runCodexIsolatedDispatch(pipes.acpWrite, e.stdoutPipe, e.captures.stdout, e.command, prompt, e.root, e.run, e.recordAndConsumeEvent, &e.pipesForceClosed)
	default:
		return readStructuredEventsWithSessionMCP(
			e.stdoutPipe, e.captures.stdout,
			e.command.Provider, e.command.SessionID, e.command.ClaudeLineage, e.command.ClaudeYOLO, e.command.SessionMCPServers,
			e.recordAndConsumeEvent, e.consumeClaudeLineage, e.command.MuseBaseline,
		)
	}
}

func (e *providerExecution) startStreamReaders(pipes *providerPipes, prompt []byte) (chan error, chan error) {
	streamErr := make(chan error, 1)
	stderrErr := make(chan error, 1)
	go func() {
		err := e.runProviderStream(pipes, prompt)
		e.stdoutDrained.Store(err == nil)
		e.stdoutReaderDone.Store(true)
		err = filterForcedPipeClose(err, &e.pipesForceClosed)
		if err != nil {
			e.setFailure(err)
		}
		streamErr <- err
	}()
	go func() {
		_, err := io.Copy(e.captures.stderr, e.stderrPipe)
		e.stderrDrained.Store(err == nil)
		e.stderrReaderDone.Store(true)
		err = filterForcedPipeClose(err, &e.pipesForceClosed)
		if err != nil {
			e.setFailure(fmt.Errorf("capture provider stderr: %w", err))
		}
		stderrErr <- err
	}()
	return streamErr, stderrErr
}

func (e *providerExecution) finalize(
	signal os.Signal,
	bridgeDrained bool,
	inputErr, streamResult, stderrResult, waitErr, terminationErr error,
) (executionResult, error) {
	e.mu.Lock()
	currentSemanticErr := e.semanticErr
	diagnostic := e.lastDiagnostic
	rejectedBeforeExecution := e.preExecutionRejection && bridgeDrained &&
		e.stdoutDrained.Load() && e.stderrDrained.Load() &&
		streamResult == nil && stderrResult == nil &&
		!e.pipesForceClosed.Load() && !e.termination.hasRequested() &&
		terminationErr == nil && providerExitedNormally(waitErr)
	e.result.Usage = e.usage
	result := e.result
	terminalAnswer := e.pendingAnswer
	e.mu.Unlock()

	primaryErr := resolveProviderPrimaryError(e.command.Provider, signal, currentSemanticErr, rejectedBeforeExecution, streamResult, stderrResult, waitErr, diagnostic)
	if inputErr != nil && signal == nil && !rejectedBeforeExecution {
		if primaryErr == nil {
			primaryErr = withProviderDiagnostic(providerSemanticError(e.command.Provider, inputErr, false), diagnostic)
		} else {
			primaryErr = errors.Join(primaryErr, inputErr)
		}
	}
	if terminationErr != nil {
		return executionResult{Usage: result.Usage}, newUnprovenProviderTerminationError(primaryErr, "terminate dispatch provider process group", terminationErr)
	}
	if primaryErr != nil {
		return executionResult{Usage: result.Usage}, primaryErr
	}
	if !result.Complete || !result.AnswerSeen || result.SessionID == "" {
		return executionResult{Usage: result.Usage}, withProviderDiagnostic(exitError(ExitTargetFailure, fmt.Sprintf("%s dispatch completed without required terminal result, session ID, and final answer", e.command.Provider)), diagnostic)
	}
	result.Answer = terminalAnswer
	return result, nil
}

func finishProviderExecution(
	command providerCommand,
	run *dispatchRun,
	pipes *providerPipes,
	host *isolatedbridge.Host,
	termination *providerTermination,
	sessionMCP *asyncSessionMCPStopper,
	approvalObserver *museApprovalObserver,
	setFailure func(error),
	terminationErr error,
) (bool, error, error) {
	bridgeDrained := command.Isolated == nil
	var inputErr error
	if host != nil {
		_ = pipes.stdout.Close()
		bridgeDrained, inputErr = host.Finish()
		// Join any termination requested by the last input write.
		if terminationErr == nil && termination.hasRequested() {
			terminationErr = termination.providerStopped()
		}
	}
	sessionMCPErr := sessionMCP.wait()
	// Stop the observer first: an isolated observer runs in a helper container
	// that the run-wide removal below would otherwise kill underneath it.
	if err := approvalObserver.stop(); err != nil {
		setFailure(err)
	}
	if command.Isolated != nil {
		if rmErr := isolatedRunContainers(command.Env, run.Record).Remove(); rmErr != nil {
			terminationErr = errors.Join(terminationErr, rmErr)
		}
	}
	if sessionMCPErr != nil {
		terminationErr = errors.Join(terminationErr, sessionMCPErr)
	}
	return bridgeDrained, inputErr, terminationErr
}

func executeProviderWithTermination(
	command providerCommand,
	prompt []byte,
	run *dispatchRun,
	root string,
	newCommand CommandFactory,
	persist func(string) error,
	newTermination providerTerminationFactory,
) (executionResult, error) {
	if newCommand == nil {
		newCommand = defaultProviderCommandFactory
	}
	captures, err := openProviderCaptures(run, command)
	if err != nil {
		return executionResult{}, err
	}
	defer captures.close()

	cmd := newCommand(command.Path, command.Args...)
	cmd.Dir = command.WorkDir
	if cmd.Dir == "" {
		cmd.Dir = root
	}
	cmd.Env = command.Env
	var pipes providerPipes
	defer pipes.close()
	if err := pipes.open(cmd, command, run.Dir, prompt); err != nil {
		return executionResult{}, err
	}
	prepareProviderProcessGroup(cmd)
	buildIdentity := currentBuildIdentity()
	run.Record.AgentLayerBuild = buildIdentity
	if err := recordIsolatedHelperIntent(root, run, command); err != nil {
		return executionResult{}, err
	}
	if err := prepareMuseRecoveryBaseline(&command, run, root); err != nil {
		return executionResult{}, err
	}

	approvalObserver, observerErr := startMuseApprovalObserver(command, root)
	if observerErr != nil {
		return executionResult{}, wrapExitError(ExitTargetFailure, "start Muse approval observer", observerErr)
	}
	if err := startFencedProvider(root, run, cmd, command, !command.usesRPC()); err != nil {
		// A failed isolated launch has already removed the observer's helper
		// container by run label, so the observer's own exit is not a finding.
		_ = approvalObserver.stop()
		return executionResult{}, err
	}
	pipes.closeChildEnds()

	leader := RunRecord{
		PID:                  run.Record.PID,
		ProcessGroupID:       run.Record.ProcessGroupID,
		ProcessStartIdentity: run.Record.ProcessStartIdentity,
	}
	termination, err := newTermination(cmd, run.Record, providerTerminationGrace)
	if err != nil {
		_ = approvalObserver.stop()
		return executionResult{}, stopUnpublishedProvider(cmd, command.Env, run.Record,
			wrapExitError(ExitTargetFailure, "verify dispatch provider process-group ownership", err),
			"verify dispatch provider process-group ownership and prove group death")
	}
	// Install cancellation before starting the handshake.
	muxCtx, cancelMux := context.WithCancel(context.Background())
	defer cancelMux()
	if command.Isolated != nil {
		termination.onBeforeStop = cancelMux
		termination.onStop = func() error {
			return isolatedRunContainers(command.Env, run.Record).Remove()
		}
	}
	caughtSignal, stopForwarder := installProviderSignalForwarder(termination.request)
	defer stopForwarder()

	execState := newProviderExecution(command, root, run, persist, buildIdentity, leader, termination, captures, pipes.stdout, pipes.stderr)
	if approvalObserver != nil {
		go func() {
			if err := approvalObserver.wait(); err != nil {
				execState.setFailure(err)
			}
		}()
	}
	streamErr, stderrErr := execState.startStreamReaders(&pipes, prompt)

	var host *isolatedbridge.Host
	if command.Isolated != nil {
		host, err = pipes.startMux(muxCtx, command, prompt, termination.request, execState.setFailure)
		if err != nil {
			execState.setFailure(err)
		}
	}

	sessionMCP := newAsyncSessionMCPStopper(run.Dir)
	streamResult, stderrResult, waitErr, terminationErr := awaitProviderCompletion(
		cmd, termination, leader.PID, leader.ProcessGroupID, leader.ProcessStartIdentity,
		pipes.stdout, pipes.stderr, &execState.pipesForceClosed, streamErr, stderrErr,
		execState.terminal, execState.setFailure, execState.semanticTerminal, execState.reportLifecycle, sessionMCP.start,
	)
	sessionMCP.start()

	bridgeDrained, inputErr, terminationErr := finishProviderExecution(
		command, run, &pipes, host, termination, sessionMCP, approvalObserver, execState.setFailure, terminationErr,
	)
	return execState.finalize(caughtSignal(), bridgeDrained, inputErr, streamResult, stderrResult, waitErr, terminationErr)
}

func notifyTerminal(terminal chan<- struct{}) {
	select {
	case terminal <- struct{}{}:
	default:
	}
}

func resolveProviderPrimaryError(provider string, signal os.Signal, semanticErr error, rejectedBeforeExecution bool, streamResult, stderrResult, waitErr error, diagnostic string) error {
	switch {
	case signal != nil:
		if signal == os.Interrupt {
			return exitError(ExitSigint, fmt.Sprintf("%s interrupted by signal SIGINT", provider))
		}
		return exitError(ExitSigterm, fmt.Sprintf("%s interrupted by signal SIGTERM", provider))
	case semanticErr != nil:
		return providerSemanticError(provider, semanticErr, rejectedBeforeExecution)
	case streamResult != nil:
		return wrapExitError(ExitTargetFailure, fmt.Sprintf("capture dispatch provider output: %v", streamResult), streamResult)
	case stderrResult != nil:
		return wrapExitError(ExitTargetFailure, fmt.Sprintf("capture dispatch provider diagnostics: %v", stderrResult), stderrResult)
	case waitErr != nil:
		return withProviderDiagnostic(providerWaitError(provider, waitErr), diagnostic)
	default:
		return nil
	}
}

func providerSemanticError(provider string, cause error, rejectedBeforeExecution bool) error {
	message := fmt.Sprintf("%s dispatch did not complete: %v", provider, cause)
	var configErr *acpConfigError
	if errors.As(cause, &configErr) {
		return wrapExitError(ExitConfig, message, cause)
	}
	err := wrapExitError(ExitTargetFailure, message, cause)
	if rejectedBeforeExecution {
		return &preExecutionRejectionError{err: err}
	}
	return err
}

func (command providerCommand) allowPreExecutionRejection(event providerEvent, result executionResult, record RunRecord, semanticErr error) bool {
	return semanticErr == nil &&
		event.preExecutionRejection &&
		command.Provider == AgentClaude &&
		command.RunMode == dispatchModeFresh &&
		result.SessionID == "" &&
		!result.AnswerSeen &&
		record.PromptDelivery == statusUnknown &&
		record.ProviderSessionID == "" &&
		record.LastOutputAt == nil
}

func providerExitedNormally(waitErr error) bool {
	if waitErr == nil {
		return true
	}
	var statusErr *providerWaitStatusError
	if errors.As(waitErr, &statusErr) {
		return statusErr.status.Exited()
	}
	var exitErr *exec.ExitError
	return errors.As(waitErr, &exitErr) && exitErr.Exited()
}

type providerWaitState struct {
	cmd              *exec.Cmd
	termination      *providerTermination
	leader           RunRecord
	stdoutPipe       *os.File
	stderrPipe       *os.File
	pipesForceClosed *atomic.Bool
	reaped           bool
	waitErr          error
	terminationErr   error
	terminationDone  <-chan struct{}
	shutdownTimer    *time.Timer
	shutdownDeadline <-chan time.Time
	shutdownTrigger  string
	triggeredAt      *time.Time
	deadlineAt       *time.Time
}

func awaitProviderCompletion(
	cmd *exec.Cmd,
	termination *providerTermination,
	leaderPID, leaderGroupID int,
	leaderStart string,
	stdoutPipe, stderrPipe *os.File,
	pipesForceClosed *atomic.Bool,
	streamErr, stderrErr chan error,
	terminal <-chan struct{},
	setFailure func(error),
	semanticComplete func() bool,
	reportLifecycle func(providerLifecycleSnapshot) error,
	onLeaderStopped func(),
) (streamResult, stderrResult, waitErr, terminationErr error) {
	wait := &providerWaitState{
		cmd:              cmd,
		termination:      termination,
		leader:           RunRecord{PID: leaderPID, ProcessGroupID: leaderGroupID, ProcessStartIdentity: leaderStart},
		stdoutPipe:       stdoutPipe,
		stderrPipe:       stderrPipe,
		pipesForceClosed: pipesForceClosed,
		terminationDone:  termination.done,
	}
	startShutdownDeadline := func(trigger string) {
		// Once an independent shutdown condition appears, semantic continuation
		// must not erase its deadline or revive an exiting/failed provider.
		if wait.shutdownTimer != nil && wait.shutdownTrigger == shutdownSemanticTerminal && trigger != shutdownSemanticTerminal {
			wait.shutdownTrigger = trigger
		}
		if wait.shutdownTimer == nil && (streamErr != nil || stderrErr != nil || !wait.reaped) {
			now := time.Now().UTC()
			deadline := now.Add(providerShutdownGrace)
			wait.shutdownTrigger, wait.triggeredAt, wait.deadlineAt = trigger, &now, &deadline
			wait.shutdownTimer = time.NewTimer(providerShutdownGrace)
			wait.shutdownDeadline = wait.shutdownTimer.C
		}
	}
	defer func() {
		if wait.shutdownTimer != nil {
			wait.shutdownTimer.Stop()
		}
	}()
	observeInterval := providerObservePollInterval()
	waitPoll := time.NewTicker(observeInterval)
	defer waitPoll.Stop()
	terminationPolling := observeInterval == providerTerminationPollInterval
	for {
		if wait.shutdownTrigger == shutdownSemanticTerminal && !semanticComplete() && !wait.reaped && !wait.termination.hasRequested() && streamErr != nil {
			if wait.shutdownTimer != nil {
				wait.shutdownTimer.Stop()
			}
			wait.shutdownTimer, wait.shutdownDeadline = nil, nil
			wait.shutdownTrigger, wait.triggeredAt, wait.deadlineAt = "", nil, nil
		}
		wait.observeLeader(func() {
			if onLeaderStopped != nil {
				onLeaderStopped()
			}
			startShutdownDeadline("leader_exit")
		})
		if !terminationPolling && (wait.termination.hasRequested() || wait.shutdownTimer != nil) {
			waitPoll.Reset(providerTerminationPollInterval)
			terminationPolling = true
		}
		needReap := !wait.reaped && wait.terminationErr == nil && wait.cmd.Process != nil && wait.cmd.Process.Pid > 0
		if streamErr == nil && stderrErr == nil && !needReap && wait.terminationDone == nil {
			break
		}
		if streamErr == nil && stderrErr == nil && wait.reaped && wait.shutdownTimer != nil {
			// Process exit and I/O met their deadline. Group termination has
			// its own bounded grace/proof windows; do not spend this deadline
			// a second time on that independent cleanup phase.
			wait.shutdownTimer.Stop()
			wait.shutdownDeadline = nil
		}
		select {
		case <-terminal:
			if semanticComplete() {
				startShutdownDeadline(shutdownSemanticTerminal)
			}
		case streamResult = <-streamErr:
			streamErr = nil
			startShutdownDeadline("stdout_reader_done")
		case stderrResult = <-stderrErr:
			stderrErr = nil
		case <-wait.terminationDone:
			wait.terminationDone = nil
			wait.terminationErr = wait.termination.err
			startShutdownDeadline("termination_done")
			if wait.terminationErr != nil {
				// Do not hang on an unkillable provider. Retain its active claim
				// through the unproven-termination error below.
				wait.abandonUnproven()
			}
		case <-wait.shutdownDeadline:
			// An announcement can arrive concurrently with an expired timer.
			// Recheck semantic ownership before turning the deadline into failure.
			if wait.shutdownTrigger == shutdownSemanticTerminal && !semanticComplete() && !wait.reaped && !wait.termination.hasRequested() && streamErr != nil {
				continue
			}
			wait.shutdownDeadline = nil
			if wait.reaped && (streamErr == nil || providerPipeWritersClosed(wait.stdoutPipe)) &&
				(stderrErr == nil || providerPipeWritersClosed(wait.stderrPipe)) {
				// The provider and its writers finished. Remaining buffered
				// parsing or local persistence is not provider shutdown; join
				// the existing readers and still require their successful result.
				continue
			}
			snapshot := providerLifecycleSnapshot{Trigger: wait.shutdownTrigger, TriggeredAt: wait.triggeredAt, Deadline: wait.deadlineAt, LeaderReaped: wait.reaped, LeaderReapedKnown: true, LeaderObservation: processStatus(leaderPID, leaderStart), TerminationRequested: termination.hasRequested()}
			if wait.reaped {
				if wait.waitErr == nil {
					snapshot.ExitStatus = "success"
				} else {
					snapshot.ExitStatus = "nonzero"
				}
			}
			_, snapshot.GroupObservation, snapshot.GroupProof = observeTermination(wait.leader)
			if err := reportLifecycle(snapshot); err != nil {
				setFailure(err)
			}
			setFailure(fmt.Errorf("provider did not exit and close output streams within %s of terminal evidence or shutdown (trigger=%s, leader_reaped=%t, stdout_drained=%t, stderr_drained=%t)", providerShutdownGrace, wait.shutdownTrigger, wait.reaped, streamErr == nil, stderrErr == nil))
			wait.forceClosePipes()
		case <-waitPoll.C:
		}
	}
	if wait.terminationErr == nil {
		wait.terminationErr = wait.termination.providerStopped()
	}
	return streamResult, stderrResult, wait.waitErr, wait.terminationErr
}

func providerPipeWritersClosed(pipe *os.File) bool {
	conn, err := pipe.SyscallConn()
	if err != nil {
		return false
	}
	closed := false
	err = conn.Control(func(fd uintptr) {
		// Darwin registers hangup notifications through a requested read filter.
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} //nolint:gosec // owned Unix file descriptor.
		_, pollErr := unix.Poll(fds, 0)
		closed = pollErr == nil && fds[0].Revents&unix.POLLHUP != 0 &&
			fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) == 0
	})
	return err == nil && closed
}

func (wait *providerWaitState) observeLeader(startShutdown func()) {
	if wait.reaped || wait.terminationErr != nil || wait.cmd.Process == nil || wait.cmd.Process.Pid <= 0 {
		return
	}
	if providerProcessGroupReused(wait.leader) {
		wait.abandonIdentityMismatch()
		return
	}
	if wait.termination.hasRequested() {
		_ = wait.reapLeader(startShutdown)
		return
	}
	zombie := processIsZombie(wait.cmd.Process.Pid)
	if !zombie && !providerProcessGroupDead(wait.leader.ProcessGroupID) {
		return
	}
	// On Linux an unreaped zombie leader still reserves its process group, so
	// reap the leader before checking whether descendants remain alive.
	reapErr := wait.reapLeader(startShutdown)
	if wait.terminationErr != nil {
		return
	}
	if providerProcessGroupDead(wait.leader.ProcessGroupID) {
		wait.terminationDone = nil
		return
	}
	if wait.reaped || reapErr != nil {
		wait.termination.request()
	}
}

func (wait *providerWaitState) reapLeader(startShutdown func()) error {
	reaped, err := reapOwnedProviderLeader(wait.cmd, wait.leader.ProcessStartIdentity)
	if errors.Is(err, errProviderGroupIdentityMismatch) {
		wait.abandonIdentityMismatch()
		return err
	}
	wait.noteReap(reaped, err)
	if wait.reaped {
		startShutdown()
	}
	return err
}

func (wait *providerWaitState) abandonIdentityMismatch() {
	wait.terminationErr = errProviderGroupIdentityMismatch
	wait.terminationDone = nil
	releaseUnreapedProvider(wait.cmd)
	wait.forceClosePipes()
}

func (wait *providerWaitState) noteReap(done bool, err error) {
	if done {
		wait.reaped = true
		wait.waitErr = err
		return
	}
	if err != nil && wait.waitErr == nil {
		wait.waitErr = err
	}
}

func (wait *providerWaitState) abandonUnproven() {
	if !wait.reaped {
		done, err := reapOwnedProviderLeader(wait.cmd, wait.leader.ProcessStartIdentity)
		if done {
			wait.reaped = true
			wait.waitErr = err
		} else {
			if err != nil && wait.waitErr == nil {
				wait.waitErr = err
			}
			releaseUnreapedProvider(wait.cmd)
		}
	}
	wait.forceClosePipes()
}

func (wait *providerWaitState) forceClosePipes() {
	if wait.pipesForceClosed != nil {
		wait.pipesForceClosed.Store(true)
	}
	if wait.stdoutPipe != nil {
		_ = wait.stdoutPipe.Close()
	}
	if wait.stderrPipe != nil {
		_ = wait.stderrPipe.Close()
	}
}

func isForcedPipeClose(err error, forced *atomic.Bool) bool {
	return err != nil && forced != nil && forced.Load() && errors.Is(err, os.ErrClosed)
}

func filterForcedPipeClose(err error, forced *atomic.Bool) error {
	if isForcedPipeClose(err, forced) {
		return nil
	}
	return err
}

func replayAnswer(path string, stdout io.Writer) error {
	file, err := os.Open(path) // #nosec G304 -- path belongs to the completed dispatch run.
	if err != nil {
		return wrapExitError(ExitTargetFailure, "open captured final answer", err)
	}
	defer func() { _ = file.Close() }()
	if _, err := io.Copy(stdout, file); err != nil {
		return wrapExitError(ExitTargetFailure, "write captured final answer to stdout", err)
	}
	return nil
}

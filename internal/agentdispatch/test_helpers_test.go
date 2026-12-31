package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
)

const testDispatchSessionRetention = 30 * 24 * time.Hour

// dispatchExecRequest configures one in-process engine execution for tests.
// It mirrors the live pipeline: Start/Continue prepare and publish an
// invocation, and the detached worker replays it through executeDispatch.
// Tests collapse those two halves into one synchronous call so they can
// inject stub providers and observe the terminal result directly.
type dispatchExecRequest struct {
	Root            string
	WorkDir         string
	Agent           string
	Model           string
	ReasoningEffort string
	Skill           string
	Prompt          string
	Env             []string
	Stdout          io.Writer
	Stderr          io.Writer
	LookPath        func(string) (string, error)
	NewCommand      CommandFactory
	VersionLookup   func(path string, agent string) (string, error)
}

// executeFreshDispatch runs one fresh conversation end to end in-process,
// following the same preparation and execution steps as Start plus RunWorker.
func executeFreshDispatch(req dispatchExecRequest) error {
	project, stderr, env, depth, err := loadDispatchProject(req.Root, req.Stderr, req.Env)
	if err != nil {
		return err
	}
	if err := checkDispatchDepthCap(project.Config, depth); err != nil {
		return err
	}
	target, ok := lookupTarget(req.Agent)
	if !ok {
		return exitError(ExitUsage, fmt.Sprintf(messages.DispatchUnknownTargetFmt, req.Agent))
	}
	target, version, prompt, err := prepareFresh(context.Background(), project, target, runOptions{
		Root: req.Root, Model: req.Model, ReasoningEffort: req.ReasoningEffort,
		Skill: req.Skill, Prompt: req.Prompt, LookPath: req.LookPath, VersionLookup: req.VersionLookup,
	})
	if err != nil {
		return err
	}
	if err := prepareProjection(context.Background(), project, req.Root, req.Root, alsync.PolicyForEnv(env), stderr); err != nil {
		return err
	}
	projectionRoot, err := prepareTargetProjection(project, req.Root, req.WorkDir, target)
	if err != nil {
		return err
	}
	if err := validateSkillProjection(projectionRoot, target, req.Skill); err != nil {
		return err
	}
	retention := config.DispatchSessionRetention(project.Config)
	if err := pruneDispatchEvidence(req.Root, time.Now(), retention); err != nil {
		return err
	}
	run, err := newDispatchRun(req.Root, target.Name, version, dispatchModeFresh)
	if err != nil {
		return err
	}
	run.Record.Skill = strings.TrimSpace(req.Skill)
	session, err := reserveSession(req.Root, run, retention)
	if err != nil {
		return abandonUnpublishedDispatchRun(run.Dir, err)
	}
	return executeDispatch(dispatchExecution{
		Root: req.Root, WorkDir: req.WorkDir, Project: project, Target: target,
		Version: version, Prompt: prompt, Mode: dispatchModeFresh, Run: run, Session: session,
		Stdout: writerOrDiscard(req.Stdout), Stderr: stderr, Env: env, Depth: depth + 1,
		Model: req.Model, Effort: req.ReasoningEffort, Skill: req.Skill,
		NewCommand: req.NewCommand, VersionLookup: req.VersionLookup,
	})
}

// executeContinueDispatch runs the next invocation of an existing conversation
// in-process, following the same steps as Continue plus RunWorker.
func executeContinueDispatch(req dispatchExecRequest, handle string) error {
	project, stderr, env, depth, err := loadDispatchProject(req.Root, req.Stderr, req.Env)
	if err != nil {
		return err
	}
	if err := checkDispatchDepthCap(project.Config, depth); err != nil {
		return err
	}
	session, err := loadSession(req.Root, strings.TrimSpace(handle))
	if err != nil {
		return err
	}
	current, err := currentSessionRun(req.Root, session)
	if err != nil {
		return err
	}
	if !terminalDispatchState(current.State) {
		return exitError(ExitUnavailable, fmt.Sprintf("dispatch conversation %q is running", session.Name))
	}
	target, ok := lookupTarget(session.Agent)
	if !ok {
		return exitError(ExitConfig, fmt.Sprintf("dispatch conversation %q has unsupported provider %q", session.Name, session.Agent))
	}
	if !targetEnabled(project.Config, target.Name) {
		return exitError(ExitConfig, fmt.Sprintf("`al dispatch` target %s is disabled in config", target.Name))
	}
	lookPath := req.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	path, err := lookPath(target.Binary)
	if err != nil {
		return exitError(ExitUnavailable, providerLookupMessage(target.Name, target.Binary, path, err))
	}
	target, version, err := compatibleTargetVersionCached(context.Background(), req.Root, path, target, req.VersionLookup)
	if err != nil {
		return err
	}
	prompt, err := BuildChildPrompt(project, target.Name, req.Prompt, "")
	if err != nil {
		return err
	}
	if err := prepareProjection(context.Background(), project, req.Root, req.Root, alsync.PolicyForEnv(env), stderr); err != nil {
		return err
	}
	if _, err := prepareTargetProjection(project, req.Root, req.WorkDir, target); err != nil {
		return err
	}
	run, err := newDispatchRun(req.Root, target.Name, version, dispatchModeResume)
	if err != nil {
		return err
	}
	run.Record.Name = session.Name
	run.Record.PreviousRunID = current.ID
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		return err
	}
	session, err = claimConversationWithMaxDepth(req.Root, session.Name, run.Record.ID, "", 0, 0)
	if err != nil {
		return finishRejectedResume(run, err, writeRunRecord)
	}
	mode := dispatchModeResume
	if session.ProviderSessionID == "" {
		mode = dispatchModeFresh
	}
	return executeDispatch(dispatchExecution{
		Root: req.Root, WorkDir: req.WorkDir, Project: project, Target: target,
		Version: version, Prompt: prompt, Mode: mode, Run: run, Session: session,
		Stdout: writerOrDiscard(req.Stdout), Stderr: stderr, Env: env, Depth: depth + 1,
		Model: session.Model, Effort: session.ReasoningEffort, TargetPinned: session.TargetPinned,
		NewCommand: req.NewCommand, VersionLookup: req.VersionLookup,
	})
}

func buildProviderCommand(target targetMeta, project *config.ProjectConfig, env []string, prompt []byte,
	model, effort string, targetPinned bool, mode, sessionID string, run *dispatchRun, diagnostics io.Writer,
) (providerCommand, error) {
	return buildProviderCommandForSession(target, project, "", env, prompt, model, effort, targetPinned, mode, sessionID, sessionOverrides{}, run, diagnostics)
}

// mustDispatch runs one dispatch entry point against a private stdout and
// decodes its JSON response.
func mustDispatch[T any](t *testing.T, call func(stdout io.Writer) error) T {
	t.Helper()
	var stdout bytes.Buffer
	mustNoErr(t, call(&stdout))
	var response T
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("decode dispatch response %q: %v", stdout.String(), err)
	}
	return response
}

func mustStart(t *testing.T, opts StartOptions) Result {
	t.Helper()
	return mustDispatch[Result](t, func(w io.Writer) error { opts.Stdout = w; return Start(opts) })
}

func mustContinue(t *testing.T, opts ContinueOptions) Result {
	t.Helper()
	return mustDispatch[Result](t, func(w io.Writer) error { opts.Stdout = w; return Continue(opts) })
}

func mustReserve(t *testing.T, opts ReserveOptions) Result {
	t.Helper()
	return mustDispatch[Result](t, func(w io.Writer) error { opts.Stdout = w; return Reserve(opts) })
}

func mustWait(t *testing.T, req WaitRequest) Result {
	t.Helper()
	return mustDispatch[Result](t, func(w io.Writer) error { req.Stdout = w; return Wait(req) })
}

func mustCancel(t *testing.T, req CancelRequest) Result {
	t.Helper()
	return mustDispatch[Result](t, func(w io.Writer) error { req.Stdout = w; return Cancel(req) })
}

func mustInspect(t *testing.T, req InspectRequest) InspectResult {
	t.Helper()
	return mustDispatch[InspectResult](t, func(w io.Writer) error { req.Stdout = w; return Inspect(req) })
}

func mustOutput(t *testing.T, req OutputRequest) OutputResult {
	t.Helper()
	return mustDispatch[OutputResult](t, func(w io.Writer) error { req.Stdout = w; return Output(req) })
}

func reserveSession(root string, run *dispatchRun, retention time.Duration) (Session, error) {
	return defaultDispatchNamePool().reserveSession(root, run, retention, 0)
}

func singleNamePool() *dispatchNamePool {
	return &dispatchNamePool{sizes: []string{"x"}, shapes: []string{"y"}, electrical: []string{"z"}}
}

func persistSession(root string, session Session) error {
	return persistSessionWithWriter(root, session, nil)
}

func mustLoadRun(t *testing.T, root, runID string) RunRecord {
	t.Helper()
	record, err := loadRunRecord(root, runID)
	mustNoErr(t, err)
	return record
}

// mustUpdateRun applies one evidence change to a run, bypassing its lifecycle.
func mustUpdateRun(t *testing.T, root, runID string, change func(*RunRecord)) RunRecord {
	t.Helper()
	updated, err := updateRunEvidence(filepathForRun(root, runID), func(r *RunRecord) error {
		change(r)
		return nil
	})
	mustNoErr(t, err)
	return updated
}

// settleRecord ends an invocation with confirmed termination before launch.
func settleRecord(r *RunRecord, state, recovery string) {
	now := time.Now().UTC()
	r.State, r.RecoveryState, r.CompletedAt = state, recovery, &now
	r.LaunchFenced, r.TerminationConfirmed, r.TerminationConfirmedAt = true, true, &now
	r.TerminationProof = terminationProofPrelaunchNoIntent
}

// markLauncherDead records a launcher process that no longer exists.
func markLauncherDead(r *RunRecord) {
	r.LauncherPID, r.LauncherStartIdentity = 99999999, "gone"
}

// markReservationExpired backdates a reservation's expiry.
func markReservationExpired(r *RunRecord) {
	past := time.Now().UTC().Add(-time.Hour)
	r.ReservationExpiresAt = &past
}

func mustLoadSession(t *testing.T, root, name string) Session {
	t.Helper()
	session, err := loadSession(root, name)
	mustNoErr(t, err)
	return session
}

func mustLoadWorkerRequest(t *testing.T, root, runID string) workerRequest {
	t.Helper()
	var req workerRequest
	mustNoErr(t, readJSON(filepath.Join(filepathForRun(root, runID), workerRequestFile), &req))
	return req
}

// gatedWorker stands in for a spawned worker: it reports the test process as
// the worker and returns the read end of its authorization gate, which the
// caller must close.
func gatedWorker() (*os.File, launchedWorker, error) {
	read, write, err := os.Pipe()
	if err != nil {
		return nil, launchedWorker{}, err
	}
	return read, launchedWorker{gate: write, pid: os.Getpid(), startIdentity: ownedprocess.StartIdentity(os.Getpid())}, nil
}

type capturedWorker struct {
	runID string
	gate  *os.File
}

// captureWorker keeps the gate available for a synchronous RunWorker or a
// publication check. Each launch gets a separate pipe, even on retries.
func captureWorker(t *testing.T, dst *capturedWorker) workerLauncher {
	t.Helper()
	return func(_ string, id string, _ string) (launchedWorker, error) {
		read, worker, err := gatedWorker()
		if err != nil {
			return launchedWorker{}, err
		}
		t.Cleanup(func() {
			_ = read.Close()
			_ = worker.gate.Close()
		})
		if dst != nil {
			*dst = capturedWorker{runID: id, gate: read}
		}
		return worker, nil
	}
}

// drainedWorker is a gatedWorker whose authorization is consumed and discarded.
func drainedWorker() (launchedWorker, error) {
	read, worker, err := gatedWorker()
	if err != nil {
		return worker, err
	}
	go func() {
		defer func() { _ = read.Close() }()
		var token [1]byte
		_, _ = read.Read(token[:])
	}()
	return worker, nil
}

// refuseWorkerLaunch fails the test with reason if a worker is launched.
func refuseWorkerLaunch(t *testing.T, reason string) workerLauncher {
	return func(string, string, string) (launchedWorker, error) {
		t.Fatal(reason)
		return launchedWorker{}, nil
	}
}

// Force the unproven-termination path by mismatching the process identity.
// If ready is nil the runner's own failure triggers termination.
func runUnprovenTermination(t *testing.T, command providerCommand, prompt []byte, run *dispatchRun, root string, ready func(RunRecord) bool) error {
	t.Helper()
	var trigger sync.WaitGroup
	var observed bool
	_, err := executeProviderWithTermination(command, prompt, run, root, nil, func(string) error { return nil },
		func(cmd *exec.Cmd, record RunRecord, _ time.Duration) (*providerTermination, error) {
			pid := cmd.Process.Pid
			t.Cleanup(func() {
				trigger.Wait()
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				var status syscall.WaitStatus
				_, _ = syscall.Wait4(pid, &status, 0, nil)
			})
			group := ownedprocess.Group{PID: record.PID, PGID: record.ProcessGroupID, Start: record.ProcessStartIdentity + "-unproven"}
			termination := &providerTermination{group: group, grace: 50 * time.Millisecond, done: make(chan struct{})}
			if ready != nil {
				trigger.Go(func() {
					deadline := time.Now().Add(5 * time.Second)
					for time.Now().Before(deadline) {
						if ready(record) {
							observed = true
							break
						}
						select {
						case <-t.Context().Done():
							return
						case <-time.After(10 * time.Millisecond):
						}
					}
					termination.request()
				})
			}
			return termination, nil
		},
	)
	trigger.Wait()
	if ready != nil && !observed {
		t.Fatalf("did not observe provider output before requesting termination: %v", err)
	}
	requireDispatchExitCode(t, err, ExitTargetFailure)
	var unproven *unprovenProviderTerminationError
	if !errors.As(err, &unproven) || !errors.Is(err, ownedprocess.ErrGroupIdentityMismatch) {
		t.Fatalf("expected unproven termination caused by %v, got %T: %v", ownedprocess.ErrGroupIdentityMismatch, err, err)
	}
	for _, forbidden := range []string{"file already closed", "capture provider stderr", "capture dispatch provider diagnostics", "capture dispatch provider output"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("forced pipe close leaked spurious error %q in: %v", forbidden, err)
		}
	}
	return err
}

// fileContains reports whether the test-owned file at path currently holds want.
func fileContains(path, want string) bool {
	data, _ := os.ReadFile(path) // #nosec G304 -- test-owned run directory.
	return strings.Contains(string(data), want)
}

func requireDispatchExitCode(t *testing.T, err error, code int) {
	t.Helper()
	_ = requireDispatchExitError(t, err, code)
}

func requireDispatchExitError(t *testing.T, err error, code int) *ExitError {
	t.Helper()
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != code {
		t.Fatalf("expected ExitError code %d, got %T: %v", code, err, err)
	}
	return exitErr
}

func dispatchTestConfig(enabledAgents ...string) config.Config {
	cfg := config.Config{}
	for _, agent := range enabledAgents {
		switch agent {
		case AgentCodex:
			cfg.Agents.Codex.Enabled = boolPtr(true)
		case AgentClaude:
			cfg.Agents.Claude.Enabled = boolPtr(true)
		case AgentAntigravity:
			cfg.Agents.Antigravity.Enabled = boolPtr(true)
		case AgentGrok:
			cfg.Agents.Grok.Enabled = boolPtr(true)
		}
	}
	return cfg
}

func alwaysFound(name string) (string, error) { return "/mock/" + name, nil }

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func disableAgentInDispatchConfig(t *testing.T, root string, agent string) {
	t.Helper()
	replaceDispatchConfigText(t, root, "[agents."+agent+"]\nenabled = true", "[agents."+agent+"]\nenabled = false")
}

func replaceDispatchConfigText(t *testing.T, root string, old string, replacement string) {
	t.Helper()
	configPath := config.DefaultPaths(root).ConfigPath
	data, err := os.ReadFile(configPath) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	updated := strings.Replace(string(data), old, replacement, 1)
	if updated == string(data) {
		t.Fatalf("config did not contain %q", old)
	}
	if err := os.WriteFile(configPath, []byte(updated), 0o600); err != nil { // #nosec G306 G703 -- configPath is rooted in the test's temporary repository.
		t.Fatalf("write config: %v", err)
	}
}

func waitForTestPath(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("inspect test path %s: %v", path, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for test path %s", path)
}

func waitForRunState(t *testing.T, root string, runID string, state string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		record := mustLoadRun(t, root, runID)
		if record.State == state {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out after %s waiting for run %s to reach %q (last state %q)", timeout, runID, state, record.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type nopCloseWriter struct{ io.Writer }

func (nopCloseWriter) Close() error { return nil }

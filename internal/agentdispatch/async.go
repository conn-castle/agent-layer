package agentdispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/executableimage"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/imagelease"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const (
	// WorkerCommand runs a detached worker with its authorization gate on fd 3.
	WorkerCommand = "__dispatch-worker"

	workerRequestFile = "worker-request.json"
	workerLogFile     = "worker.log"
	envHome           = "HOME"
)

type workerRequest struct {
	Root          string   `json:"root"`
	WorkspaceRoot string   `json:"workspace_root,omitempty"`
	WorkDir       string   `json:"work_dir"`
	RunID         string   `json:"run_id"`
	Mode          string   `json:"mode"`
	Prompt        []byte   `json:"prompt"`
	Depth         int      `json:"depth"`
	MaxDepth      int      `json:"max_depth,omitempty"`
	Model         string   `json:"model"`
	Effort        string   `json:"effort"`
	Skill         string   `json:"skill,omitempty"`
	TargetPinned  bool     `json:"target_pinned,omitempty"`
	UserConfigEnv []string `json:"user_config_env,omitempty"`
}

type launchedWorker struct {
	gate          *os.File
	pid           int
	startIdentity string
}

type workerLauncher func(root string, runID string, logPath string) (launchedWorker, error)

// publishResult delivers the running acknowledgement before worker authorization.
type publishResult func(Result) error

func cliPublisher(stdout io.Writer) publishResult {
	return func(result Result) error { return writeJSONResult(stdout, result) }
}

// captureResult runs an operation whose acknowledgement is returned as a value
// instead of being written before worker authorization.
func captureResult(run func(publishResult) error) (*Result, error) {
	var result Result
	if err := run(func(published Result) error { result = published; return nil }); err != nil {
		return nil, err
	}
	return &result, nil
}

// StartConversation is Start for long-lived servers: it returns the
// acknowledgement, after the worker is authorized, and ignores opts.Stdout.
func StartConversation(opts StartOptions) (*Result, error) {
	return captureResult(func(publish publishResult) error { return startConversation(opts, nil, publish) })
}

// Start creates a durable conversation and returns as soon as its worker is
// authorized to begin. The worker cannot contact the provider before the
// complete handle response has been written.
func Start(opts StartOptions) error {
	return startConversation(opts, nil, cliPublisher(opts.Stdout))
}

func startConversation(opts StartOptions, source *forkSource, publish publishResult) error {
	if strings.TrimSpace(opts.Agent) == "" || strings.TrimSpace(opts.Agent) == AgentRandom {
		return exitError(ExitUsage, "dispatch start requires an explicit --agent")
	}
	if err := validateRequestedMaxDepth(opts.MaxDepth); err != nil {
		return err
	}
	sandbox, err := normalizeSandbox(opts.Sandbox)
	if err != nil {
		return err
	}
	allowedSkills, err := validateSessionSkillsSyntax(opts.AllowedSkills)
	if err != nil {
		return err
	}
	requestedMaxDepth := 0
	if opts.MaxDepth != nil {
		requestedMaxDepth = *opts.MaxDepth
	}
	stderr, env, depthState, err := dispatchRuntimeInputs(opts.Stderr, opts.Env)
	if err != nil {
		return err
	}
	if err := checkDispatchStateAllowed(opts.Root, depthState, requestedMaxDepth); err != nil {
		return err
	}
	policy, err := loadBenchmarkPolicy(env)
	if err != nil {
		return err
	}
	requested, ok := lookupTarget(opts.Agent)
	if !ok {
		return exitError(ExitUsage, fmt.Sprintf(messages.DispatchUnknownTargetFmt, opts.Agent))
	}
	opts.Sandbox = sandbox
	if sandbox == SandboxIsolated {
		if err := validateIsolatedStart(opts.Skill, allowedSkills); err != nil {
			return err
		}
	}
	allowedSkills, err = validateSessionSkills(nil, requested, allowedSkills, opts.Skill, false)
	if err != nil {
		return err
	}
	if policy.active {
		model := strings.TrimSpace(opts.Model)
		effort := strings.TrimSpace(opts.ReasoningEffort)
		if err := policy.constrainStart(requested.Name, &model, &effort); err != nil {
			return exitError(ExitUsage, err.Error())
		}
		if source != nil && (model != opts.Model || effort != opts.ReasoningEffort) {
			return exitError(ExitUsage, "benchmark policy conflicts with inherited fork settings")
		}
		opts.Model = model
		opts.ReasoningEffort = effort
	}
	// Resolve any start reservation once when needed for early depth-cap or
	// skill-inventory gating, keeping prompt-first / ExitReservationNotFound
	// behavior for missing reservations.
	var resolvedReservation *RunRecord
	if opts.Reservation != nil && (depthState.Depth > 0 || (allowedSkills != nil && len(*allowedSkills) > 0 && opts.Root != "")) {
		if record, resolveErr := resolveReservation(opts.Root, *opts.Reservation); resolveErr == nil {
			resolvedReservation = &record
		} else if depthState.Depth > 0 {
			var exitErr *ExitError
			if !errors.As(resolveErr, &exitErr) || exitErr.Code != ExitReservationNotFound {
				return resolveErr
			}
		}
	}
	if resolvedReservation != nil && depthState.Depth > 0 {
		if reservedSession, loadErr := loadSession(opts.Root, resolvedReservation.Name); loadErr == nil {
			if reservedSession.MaxDepth > 0 {
				if err := checkExplicitDepthCap(depthState.Depth, depthState.MaxDepth, reservedSession.MaxDepth, requestedMaxDepth); err != nil {
					return err
				}
			}
		} else if !errors.Is(loadErr, errDispatchSessionNotFound) {
			return loadErr
		}
	}
	// Validate allowlisted repository skill names before reading prompt input
	// (which may block on a FIFO) or acquiring the MCP provider slot.
	// Skip for already-claimed or expired reservations so checkStartReservation
	// returns ExitReservationAlreadyStarted / ExitReservationExpired, and
	// validate any linked worktree first so stale worktrees preserve ExitUnavailable.
	skipEarlySkillInventoryCheck := source != nil || (resolvedReservation != nil && (resolvedReservation.State != dispatchStateReserved ||
		(resolvedReservation.ReservationExpiresAt != nil && !time.Now().UTC().Before(*resolvedReservation.ReservationExpiresAt))))
	if !skipEarlySkillInventoryCheck && allowedSkills != nil && len(*allowedSkills) > 0 && opts.Root != "" {
		workspaceRoot, _, wsErr := validateStartWorkspace(opts.Root, opts.WorkspaceRoot, opts.WorkDir)
		if wsErr != nil {
			return wsErr
		}
		project, loadErr := loadWorkerProjectForWorkspace(opts.Context, opts.Root, workspaceRoot, env)
		if loadErr != nil {
			return loadErr
		}
		if _, err := validateSessionSkills(project, requested, allowedSkills, opts.Skill, true); err != nil {
			return err
		}
	}
	promptText, err := resolvePromptSource(opts.Context, opts.Prompt, opts.PromptFile)
	if err != nil {
		return err
	}
	if opts.BeforeProvider != nil {
		release, err := opts.BeforeProvider(opts.Context, requested.Name)
		if err != nil {
			return err
		}
		defer release()
	}
	reservationID, reservedCap, err := checkStartReservation(opts, depthState, requestedMaxDepth)
	if err != nil {
		return err
	}
	sessionMCP, err := sessionmcp.ResolveServers(opts.MCPConfigs, opts.SessionMCPServers)
	if err != nil {
		return err
	}
	workspaceRoot, workDir, err := validateStartWorkspace(opts.Root, opts.WorkspaceRoot, opts.WorkDir)
	if err != nil {
		return err
	}
	explicitCap := minPositive(depthState.MaxDepth, reservedCap, requestedMaxDepth)
	runOpts := runOptions{
		Root: opts.Root, WorkspaceRoot: workspaceRoot, WorkDir: workDir, Sandbox: sandbox,
		Model: opts.Model, ReasoningEffort: opts.ReasoningEffort, Skill: opts.Skill, Prompt: promptText,
		SessionMCPServers: sessionMCP, SessionSkills: allowedSkills, RequireKnownSessionSkills: source == nil,
		Env: env, LookPath: opts.LookPath, VersionLookup: opts.VersionLookup,
	}
	launch, err := prepareStart(opts.Context, runOpts, requested, stderr, depthState.Depth, explicitCap)
	if err != nil {
		return err
	}
	mode := dispatchModeFresh
	var preserve, preserveRun string
	if source != nil {
		// Fork already checked an isolated source against its pinned provider.
		if capability := forkCapability(launch.agent, launch.version); sandbox != SandboxIsolated && !capability.Supported {
			return exitError(ExitUnavailable, capability.Reason)
		}
		mode = dispatchModeFork
		preserve = source.Handle
		preserveRun = source.InvocationID
	}
	retention := config.DispatchSessionRetention(launch.project.Config)
	if err := pruneDispatchEvidenceExcept(opts.Root, time.Now(), retention, preserve, preserveRun); err != nil {
		return err
	}
	isolatedHomeID, err := newIsolatedHomeID(opts.Sandbox)
	if err != nil {
		return err
	}
	if opts.Reservation != nil {
		return startReservation(opts, reservationID, launch, isolatedHomeID, explicitCap, publish)
	}
	run, err := newDispatchRun(opts.Root, launch.agent, launch.version, mode)
	if err != nil {
		return err
	}
	run.Record.Fork = source
	run.Record.PromptDelivery = promptNotDelivered
	launch.recordStart(&run.Record, opts.Role, isolatedHomeID)
	if run.Record.ParentRunID != "" || sandbox != "" {
		if err := writeRunRecord(run.Dir, &run.Record); err != nil {
			return err
		}
	}
	session, err := opts.namePool.reserveSession(opts.Root, run, retention, 0)
	if err != nil {
		return abandonUnpublishedDispatchRun(run.Dir, err)
	}
	session.TargetPinned = source != nil
	session.Model = opts.Model
	session.ReasoningEffort = opts.ReasoningEffort
	session.MaxDepth = explicitCap
	session.SessionMCPServers = sessionMCP
	session.SessionSkills = cloneSessionSkills(allowedSkills)
	session.OriginWorkspaceRoot = workspaceRoot
	session.OriginWorkDir = workDir
	session.Sandbox = sandbox
	session.IsolatedHomeID = isolatedHomeID
	if err := persistSessionWithWriter(opts.Root, session, opts.writeSpec); err != nil {
		return finishDispatchFailure(dispatchExecution{Root: opts.Root, Run: run, Session: session}, err)
	}
	// Seed only after the child run and session durably own isolatedHomeID so
	// an abrupt launcher kill mid-copy leaves a retention-reclaimable owner.
	if source != nil && sandbox == SandboxIsolated {
		if err := seedIsolatedSessionDir(opts.Context, opts.Root, isolatedHomeID, filepathForRun(opts.Root, source.InvocationID)); err != nil {
			return errors.Join(
				finishDispatchFailure(dispatchExecution{Root: opts.Root, Run: run, Session: session}, err),
				removeIsolatedSessionDir(opts.Root, isolatedHomeID),
			)
		}
	}
	return launch.publishInvocation(opts.Context, run, session, mode, publish, opts.launchWorker)
}

func (l preparedLaunch) recordStart(record *RunRecord, role, isolatedHomeID string) {
	record.Skill = strings.TrimSpace(l.Skill)
	record.Role = strings.TrimSpace(role)
	record.Sandbox = l.Sandbox
	record.IsolatedHomeID = isolatedHomeID
	record.ParentRunID, _ = clients.GetEnv(l.Env, clients.EnvRunID)
}

type preparedLaunch struct {
	runOptions
	project *config.ProjectConfig
	agent   string
	version string
	prompt  []byte
	depth   int
}

// prepareStart validates an invocation's target and prompt and ensures its
// projections under the project lock (always syncing in main checkouts;
// initial sync only in linked Git worktrees).
func prepareStart(ctx context.Context, opts runOptions, requested targetMeta, stderr io.Writer, depth int, caps ...int) (preparedLaunch, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	workspaceRoot := effectiveWorkspaceRoot(opts.Root, opts.WorkspaceRoot)
	var project *config.ProjectConfig
	var target targetMeta
	var version string
	var prompt []byte
	// Sync must check the home the worker uses, not a parent session's overlay.
	policy := sync.PolicyForEnv(withoutInjectedGrokSessionEnv(opts.Env))
	err := policy.WithLockedProjectForWorkspace(ctx, opts.Root, workspaceRoot, func(loaded *config.ProjectConfig) error {
		project = loaded
		if depthErr := checkDispatchDepthCap(project.Config, depth, caps...); depthErr != nil {
			return depthErr
		}
		var prepareErr error
		target, version, prompt, prepareErr = prepareFresh(ctx, project, requested, opts)
		if prepareErr != nil {
			return prepareErr
		}
		if opts.Sandbox == SandboxIsolated {
			return nil
		}
		if err := prepareProjection(ctx, project, opts.Root, workspaceRoot, policy, stderr); err != nil {
			return err
		}
		if err := checkProviderTrust(project, target.Name, opts.WorkDir, opts.Env); err != nil {
			return err
		}
		projectionRoot, err := prepareTargetProjection(project, workspaceRoot, opts.WorkDir, target)
		if err != nil {
			return err
		}
		return validateSkillProjection(projectionRoot, target, opts.Skill)
	})
	if canceled := ctx.Err(); canceled != nil {
		switch {
		case err == nil:
			err = dispatchRequestEnded(canceled)
		case errors.Is(err, canceled):
			// The lock error can also carry cleanup diagnostics.
			err = dispatchRequestEnded(err)
		default:
			err = errors.Join(err, canceled)
		}
	}
	return preparedLaunch{runOptions: opts, project: project, agent: target.Name, version: version, prompt: prompt, depth: depth}, err
}

// Continue starts the next invocation in an existing terminal conversation.
func Continue(opts ContinueOptions) error {
	return continueConversation(opts, cliPublisher(opts.Stdout))
}

// ContinueConversation is Continue for long-lived servers; see StartConversation.
func ContinueConversation(opts ContinueOptions) (*Result, error) {
	return captureResult(func(publish publishResult) error { return continueConversation(opts, publish) })
}

func continueConversation(opts ContinueOptions, publish publishResult) error {
	stderr, env, depthState, err := dispatchRuntimeInputs(opts.Stderr, opts.Env)
	if err != nil {
		return err
	}
	if err := checkDispatchStateAllowed(opts.Root, depthState); err != nil {
		return err
	}
	opts.Stderr, opts.Env = stderr, env
	handle := strings.TrimSpace(opts.Handle)
	var reservation RunRecord
	if opts.Reservation != nil {
		reservation, err = resolveContinuationReservation(opts.Root, *opts.Reservation, handle)
		if err != nil {
			return err
		}
		handle = reservation.Name
	} else if handle == "" {
		return exitError(ExitUsage, "dispatch continue requires a conversation handle")
	}
	// Check any persisted session cap before reading the prompt (so a caller
	// blocked by session.MaxDepth fails immediately without waiting on a FIFO)
	// while still letting unknown handles keep their prompt-validation order
	// when depth is 0.
	if initialSession, loadErr := loadSession(opts.Root, handle); loadErr == nil {
		if err := checkDispatchStateAllowed(opts.Root, depthState, initialSession.MaxDepth); err != nil {
			return err
		}
	} else if !errors.Is(loadErr, errDispatchSessionNotFound) {
		return loadErr
	}
	if opts.Reservation != nil {
		return continueReservation(opts, reservation.ID, depthState, publish)
	}
	promptText, err := resolvePromptSource(opts.Context, opts.Prompt, opts.PromptFile)
	if err != nil {
		return err
	}
	if _, err := loadSession(opts.Root, handle); err != nil {
		return err
	}
	var session Session
	var current RunRecord
	var target targetMeta
	err = withSessionLock(opts.Root, handle, func() error {
		now := time.Now().UTC()
		var loadErr error
		session, loadErr = loadSession(opts.Root, handle)
		if loadErr != nil {
			return loadErr
		}
		if capErr := checkDispatchStateAllowed(opts.Root, depthState, session.MaxDepth); capErr != nil {
			return capErr
		}
		if sandboxErr := validateSandboxAssertion(opts.Sandbox, session, "continued"); sandboxErr != nil {
			return sandboxErr
		}
		pending, hasPending, settleErr := settlePendingContinuationReservationLocked(opts.Root, &session, now)
		if settleErr != nil {
			return settleErr
		}
		if hasPending {
			return pendingContinuationReservationError(session.Name, pending.ID)
		}
		current, loadErr = reconcileCurrentSessionRunLocked(opts.Root, &session, now)
		if loadErr != nil {
			return loadErr
		}
		if opts.predecessor != "" && current.ID != opts.predecessor {
			return exitError(ExitUnavailable, fmt.Sprintf("dispatch conversation %q advanced to invocation %s", session.Name, current.ID))
		}
		target, loadErr = checkContinuationEligible(opts.Root, session, current)
		return loadErr
	})
	if err != nil {
		return err
	}
	return launchContinuation(opts, depthState, promptText, session, current, target, publish)
}

// prepareContinuation makes every launch check without changing the
// conversation. The caller must release the provider afterwards.
func prepareContinuation(opts ContinueOptions, depthState dispatchDepthState, promptText string, session *Session, target targetMeta) (launch preparedLaunch, release func(), err error) {
	release = func() {}
	if err := hydrateSessionMCPServers(opts.Root, session); err != nil {
		return launch, release, err
	}
	workspaceRoot, workDir, err := validateContinuationOrigin(opts.Root, opts, *session)
	if err != nil {
		return launch, release, err
	}
	if opts.BeforeProvider != nil {
		acquired, err := opts.BeforeProvider(opts.Context, target.Name)
		if err != nil {
			return launch, release, err
		}
		release = acquired
	}
	explicitCap := minPositive(depthState.MaxDepth, session.MaxDepth)
	launch, err = prepareStart(opts.Context, runOptions{
		Root: opts.Root, WorkspaceRoot: workspaceRoot, WorkDir: workDir, Sandbox: session.Sandbox, Prompt: promptText,
		SessionMCPServers: session.SessionMCPServers, SessionSkills: session.SessionSkills,
		Env: opts.Env, LookPath: opts.LookPath, VersionLookup: opts.VersionLookup,
	}, target, opts.Stderr, depthState.Depth, explicitCap)
	return launch, release, err
}

func launchContinuation(opts ContinueOptions, depthState dispatchDepthState, promptText string, session Session, current RunRecord, target targetMeta, publish publishResult) error {
	launch, release, err := prepareContinuation(opts, depthState, promptText, &session, target)
	defer release()
	if err != nil {
		if opts.Reservation != nil {
			return reportReservationChangeOrErr(opts.Root, session.ContinuationReservationID, err)
		}
		return err
	}
	if opts.Reservation != nil {
		return launchReservedContinuation(opts, session, depthState, launch, publish)
	}
	run, err := newDispatchRun(opts.Root, launch.agent, launch.version, continuationMode(session))
	if err != nil {
		return err
	}
	run.Record.Name = session.Name
	run.Record.PromptDelivery = promptNotDelivered
	launch.recordContinuation(&run.Record, session, current)
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		return err
	}
	session, err = claimConversationWithMaxDepth(opts.Root, session.Name, run.Record.ID, current.ID, depthState.Depth, depthState.MaxDepth)
	if err != nil {
		return finishRejectedResume(run, err, writeRunRecord)
	}
	return launch.publishInvocation(opts.Context, run, session, continuationMode(session), publish, opts.launchWorker)
}

func (l preparedLaunch) recordContinuation(record *RunRecord, session Session, previous RunRecord) {
	record.PreviousRunID = previous.ID
	record.Fork = previous.Fork
	record.ProviderSessionID = session.ProviderSessionID
	record.Sandbox = session.Sandbox
	record.IsolatedHomeID = session.IsolatedHomeID
	record.ParentRunID, _ = clients.GetEnv(l.Env, clients.EnvRunID)
}

func continuationMode(session Session) string {
	if session.ProviderSessionID == "" {
		return dispatchModeFresh
	}
	return dispatchModeResume
}

// workerUserConfigEnv captures only the non-secret environment variables that
// govern User Config resolution so background workers resolve the exact same
// skill inventory as foreground preparation without persisting secrets to disk.
func workerUserConfigEnv(env []string) []string {
	if env == nil {
		return nil
	}
	xdg, _ := clients.GetEnv(env, config.EnvXDGConfigHome)
	out := []string{config.EnvXDGConfigHome + "=" + xdg}
	for _, key := range []string{
		config.EnvNoUserConfig,
		envHome,
		config.EnvBenchmarkWorkspace,
		config.EnvBenchmarkDispatchTargets,
	} {
		if val, ok := clients.GetEnv(env, key); ok {
			out = append(out, key+"="+val)
		}
	}
	return out
}

func mergeWorkerUserConfigEnv(base []string, overrides []string) []string {
	if len(overrides) == 0 {
		return base
	}
	env := append([]string(nil), base...)
	for _, entry := range overrides {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if key == envHome && strings.TrimSpace(val) == "" {
			continue
		}
		env = clients.SetEnv(env, key, val)
	}
	return env
}

func resolvePromptSource(ctx context.Context, prompt string, promptFile string) (string, error) {
	trimmedPrompt := strings.TrimSpace(prompt)
	trimmedPromptFile := strings.TrimSpace(promptFile)
	hasText := trimmedPrompt != ""
	hasFile := trimmedPromptFile != ""
	if hasText == hasFile {
		return "", exitError(ExitUsage, "exactly one of --prompt or --prompt-file is required")
	}
	if hasText {
		if len(prompt) > MaxStdinPromptBytes {
			return "", exitError(ExitUsage, fmt.Sprintf("dispatch prompt is %d bytes; the maximum is %d bytes", len(prompt), MaxStdinPromptBytes))
		}
		return prompt, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	data, err := readPromptFile(ctx, fsutil.ResolvePaddedPath(promptFile))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", exitError(ExitUsage, "dispatch prompt file is empty or whitespace")
	}
	return string(data), nil
}

func dispatchRequestEnded(cause error) error {
	return wrapExitError(ExitUnavailable, "dispatch request ended before the agent was started; nothing was sent to the provider", cause)
}

func (l preparedLaunch) publishInvocation(ctx context.Context, run *dispatchRun, session Session, mode string, publish publishResult, launcher workerLauncher) error {
	root := l.Root
	// An MCP caller that cancelled or timed out during preparation never
	// receives the handle, so its worker must not be launched.
	if ctx != nil && ctx.Err() != nil {
		return failBeforePublication(root, run, session, dispatchRequestEnded(ctx.Err()))
	}
	request := workerRequest{
		Root: root, WorkspaceRoot: l.WorkspaceRoot, WorkDir: l.WorkDir, RunID: run.Record.ID,
		Mode: mode, Prompt: l.prompt, Depth: l.depth + 1, MaxDepth: clampExplicitCap(l.project.Config, session.MaxDepth),
		Model: session.Model, Effort: session.ReasoningEffort, Skill: l.Skill, TargetPinned: session.TargetPinned,
		UserConfigEnv: workerUserConfigEnv(l.Env),
	}
	requestPath := filepath.Join(run.Dir, workerRequestFile)
	if err := writeJSONAtomic(requestPath, request); err != nil {
		return failBeforePublication(root, run, session, wrapExitError(ExitConfig, "write dispatch worker request", err))
	}
	if launcher == nil {
		launcher = launchDetachedWorker
	}
	worker, err := launcher(root, run.Record.ID, filepath.Join(run.Dir, workerLogFile))
	if err != nil {
		return failBeforePublication(root, run, session, wrapExitError(ExitUnavailable, "start dispatch worker", err))
	}
	run.Record.SupervisorPID = worker.pid
	run.Record.SupervisorStartIdentity = worker.startIdentity
	run.Record.WorkDir = l.WorkDir
	run.Record.State = dispatchStateRunning
	run.Record.RecoveryState = recoveryAcceptanceUnknown
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		_ = worker.gate.Close()
		return failBeforePublication(root, run, session, err)
	}
	result := publicResult(root, run.Record)
	result.Handle = session.Name
	result.State = dispatchStateRunning
	result.Error = ""
	if err := publish(result); err != nil {
		_ = worker.gate.Close()
		return errors.Join(err, removeWorkerRequest(run.Dir))
	}
	if _, err := worker.gate.Write([]byte{1}); err != nil {
		_ = worker.gate.Close()
		return errors.Join(wrapExitError(ExitUnavailable, "authorize dispatch worker", err), removeWorkerRequest(run.Dir))
	}
	_ = worker.gate.Close()
	return nil
}

func failBeforePublication(root string, run *dispatchRun, session Session, cause error) error {
	failure := finishDispatchFailure(dispatchExecution{Root: root, Run: run, Session: session}, errors.Join(cause, removeWorkerRequest(run.Dir)))
	if run.Record.PreviousRunID == "" {
		if run.Record.Sandbox == SandboxIsolated && run.Record.IsolatedHomeID != "" {
			failure = errors.Join(failure, removeIsolatedSessionDir(root, run.Record.IsolatedHomeID))
		}
		return failure
	}
	restoreErr := restorePreviousInvocation(root, session.Name, run.Record.ID, run.Record.PreviousRunID)
	return errors.Join(failure, restoreErr)
}

func removeWorkerRequest(runDir string) error {
	err := os.Remove(filepath.Join(runDir, workerRequestFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapExitError(ExitConfig, "remove dispatch worker request", err)
	}
	return nil
}

func abandonUnpublishedDispatchRun(runDir string, cause error) error {
	if err := os.RemoveAll(runDir); err != nil {
		return errors.Join(cause, wrapExitError(ExitConfig, "remove unpublished dispatch run", err))
	}
	return cause
}

func restorePreviousInvocation(root string, handle string, rejectedRunID string, previousRunID string) error {
	return withSessionLock(root, handle, func() error {
		path, err := sessionPath(root, handle)
		if err != nil {
			return err
		}
		var session Session
		if err := readJSON(path, &session); err != nil {
			return wrapExitError(ExitConfig, "read dispatch conversation for invocation rollback", err)
		}
		if session.RunID != rejectedRunID {
			return nil
		}
		session.RunID = previousRunID
		if session.ActiveRunID == rejectedRunID {
			session.ActiveRunID = ""
			session.ActiveClaimKnown = true
		}
		return writeJSONAtomic(path, session)
	})
}

func launchDetachedWorker(root string, runID string, logPath string) (launchedWorker, error) {
	versiondispatch.RetryRunningImageLease()
	gateRead, gateWrite, err := os.Pipe()
	if err != nil {
		return launchedWorker{}, err
	}
	cleanup := func() { _ = gateRead.Close(); _ = gateWrite.Close() }
	executable, err := executableimage.Self()
	if err != nil {
		cleanup()
		return launchedWorker{}, err
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304,G703 -- Agent Layer-owned run directory, including isolated helper-process fixtures.
	if err != nil {
		cleanup()
		return launchedWorker{}, err
	}
	cmd := exec.CommandContext(context.Background(), executable, WorkerCommand, "--root", root, "--run", runID) // #nosec G204,G702 -- executableimage.Self verifies the executing image; the background worker intentionally outlives its caller.
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.ExtraFiles = []*os.File{gateRead}
	if lease := imagelease.Current(); lease != nil {
		cmd.Args = append(cmd.Args, "--lease-fd", strconv.Itoa(3+len(cmd.ExtraFiles)))
		cmd.ExtraFiles = append(cmd.ExtraFiles, lease)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = log.Close()
		cleanup()
		return launchedWorker{}, err
	}
	if _, err := executableimage.Self(); err != nil {
		cleanup()
		_ = log.Close()
		_ = cmd.Process.Release()
		return launchedWorker{}, err
	}
	_ = gateRead.Close()
	_ = log.Close()
	identity := ownedprocess.StartIdentity(cmd.Process.Pid)
	pid := cmd.Process.Pid
	if identity == "" {
		_ = gateWrite.Close()
		_ = cmd.Process.Release()
		return launchedWorker{}, errors.New("capture dispatch worker process identity")
	}
	if err := cmd.Process.Release(); err != nil {
		_ = gateWrite.Close()
		return launchedWorker{}, err
	}
	return launchedWorker{gate: gateWrite, pid: pid, startIdentity: identity}, nil
}

// RunWorker executes one prepared invocation after its parent authorizes it.
// alVersion is the running al release version, which isolated dispatch uses to
// resolve its Linux bridge binary.
func RunWorker(root string, runID string, gate io.Reader, alVersion string) error {
	var token [1]byte
	if _, err := io.ReadFull(gate, token[:]); err != nil || token[0] != 1 {
		cause := errors.New("dispatch worker was not authorized")
		record, loadErr := loadRunRecord(root, runID)
		if loadErr != nil {
			return errors.Join(cause, loadErr)
		}
		// Only the recorded worker may terminalize its own invocation. Any
		// other unauthorized caller (for example a manual `__dispatch-worker`
		// invocation against a live run) must not touch run state; a genuinely
		// abandoned run is reconciled from its recorded process identities.
		if record.SupervisorPID != os.Getpid() || record.SupervisorStartIdentity != ownedprocess.StartIdentity(os.Getpid()) {
			return cause
		}
		return failWorkerBeforeExecution(root, runID, &preStartFailure{err: cause})
	}
	if err := dispatchcontract.ValidateUUID(runID); err != nil {
		return exitError(ExitUsage, "invalid dispatch worker run ID")
	}
	versiondispatch.RetryRunningImageLease()
	var request workerRequest
	requestPath := filepath.Join(filepathForRun(root, runID), workerRequestFile)
	if err := readJSON(requestPath, &request); err != nil {
		return failWorkerBeforeExecution(root, runID, wrapExitError(ExitConfig, "read dispatch worker request", err))
	}
	if request.Root != root || request.RunID != runID {
		return failWorkerBeforeExecution(root, runID, exitError(ExitConfig, "dispatch worker request identity does not match its invocation"))
	}
	if err := os.Remove(requestPath); err != nil {
		return failWorkerBeforeExecution(root, runID, wrapExitError(ExitConfig, "remove consumed dispatch worker request", err))
	}
	record, err := loadRunRecord(root, runID)
	if err != nil {
		return err
	}
	session, err := loadSession(root, record.Name)
	if err != nil {
		return failWorkerBeforeExecution(root, runID, err)
	}
	if err := hydrateSessionMCPServers(root, &session); err != nil {
		return failWorkerBeforeExecution(root, runID, &preStartFailure{err: err})
	}
	workspaceRoot, workDir, err := validateWorkerWorktreeOrigin(root, request.WorkspaceRoot, request.WorkDir, session)
	if err != nil {
		return failWorkerBeforeExecution(root, runID, &preStartFailure{err: err})
	}
	project, err := loadWorkerProjectForWorkspace(context.Background(), root, workspaceRoot, request.UserConfigEnv)
	if err != nil {
		return failWorkerBeforeExecution(root, runID, err)
	}
	target, ok := lookupTarget(record.Agent)
	if !ok {
		return failWorkerBeforeExecution(root, runID, exitError(ExitConfig, fmt.Sprintf("unsupported dispatch provider %q", record.Agent)))
	}
	if request.Mode != record.Mode || (record.Mode == dispatchModeFork && record.Fork == nil) {
		return failWorkerBeforeExecution(root, runID, exitError(ExitConfig, "dispatch worker mode does not match its invocation"))
	}
	workerEnv := mergeWorkerUserConfigEnv(os.Environ(), request.UserConfigEnv)
	// Isolated execution never opens the host workspace.
	if record.Sandbox != SandboxIsolated {
		if err := checkProviderTrust(project, target.Name, workDir, workerEnv); err != nil {
			return failWorkerBeforeExecution(root, runID, &preStartFailure{err: err})
		}
	}
	run := &dispatchRun{Record: record, Dir: filepathForRun(root, runID)}
	if stop, err := run.listenForSteering(root); err != nil {
		// Steering then falls back to a continuation, or fails if the runtime
		// directory is not private.
		appendWorkerLog(run.Dir, "dispatch: cannot accept steering prompts: "+err.Error())
	} else {
		defer stop()
	}
	maxDepth := minPositive(request.MaxDepth, session.MaxDepth)
	return executeDispatch(dispatchExecution{
		Root: root, WorkDir: workDir, Project: project, Target: target,
		Version: record.ProviderVersion, ALVersion: alVersion, Prompt: request.Prompt, Mode: request.Mode,
		Run: run, Session: session,
		// launchDetachedWorker redirects this process's stderr to worker.log.
		Stdout: io.Discard, Stderr: os.Stderr, Env: workerEnv, Depth: request.Depth, MaxDepth: maxDepth,
		Model: request.Model, Effort: request.Effort, TargetPinned: request.TargetPinned, Skill: request.Skill,
	})
}

// loadWorkerProjectForWorkspace loads the combined skill-source snapshot inside
// the project lock so a background worker resolves `--skill` against the same
// validated set the foreground command did.
func loadWorkerProjectForWorkspace(ctx context.Context, configRoot, workspaceRoot string, env []string) (*config.ProjectConfig, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	project, err := sync.PolicyForEnv(env).LoadProjectForWorkspace(ctx, configRoot, workspaceRoot)
	if err != nil {
		return nil, wrapExitError(ExitConfig, err.Error(), err)
	}
	return project, nil
}

func failWorkerBeforeExecution(root string, runID string, cause error) error {
	record, err := loadRunRecord(root, runID)
	if err != nil {
		return errors.Join(cause, err)
	}
	session, err := loadSession(root, record.Name)
	if err != nil {
		return errors.Join(cause, err)
	}
	request := dispatchExecution{Root: root, Run: &dispatchRun{Record: record, Dir: filepathForRun(root, runID)}, Session: session}
	return finishDispatchFailure(request, cause)
}

package agentdispatch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
)

func intPtr(v int) *int { return &v }

func stubWorkerCapture(t *testing.T, root string) (workerLauncher, func(runID string) workerRequest) {
	t.Helper()
	launcher := fakeWorkerLauncher(nil)
	readReq := func(runID string) workerRequest {
		t.Helper()
		var req workerRequest
		if err := readJSON(filepath.Join(filepathForRun(root, runID), workerRequestFile), &req); err != nil {
			t.Fatalf("read worker request for %s: %v", runID, err)
		}
		return req
	}
	return launcher, readReq
}

func markInvocationTerminalConfirmed(t *testing.T, root string, runID string, handle string, state string, providerSessionID string) {
	t.Helper()
	dir := filepathForRun(root, runID)
	record := mustLoadRun(t, root, runID)
	if state == dispatchStateCompleted {
		if err := os.WriteFile(record.AnswerPath, []byte("ok\n"), 0o600); err != nil {
			t.Fatalf("write answer for %s: %v", runID, err)
		}
	}
	now := time.Now().UTC()
	updated, err := updateRunEvidence(dir, func(r *RunRecord) error {
		r.State = state
		r.CompletedAt = &now
		r.ProviderSessionID = providerSessionID
		if providerSessionID != "" {
			r.RecoveryState = recoveryResumeRequired
		} else {
			r.RecoveryState = recoveryRetrySafe
		}
		if state != dispatchStateCompleted {
			r.TerminalReason = "synthetic " + state
			r.TerminalExitCode = ExitTargetFailure
		}
		r.LaunchFenced = true
		r.TerminationConfirmed = true
		r.TerminationConfirmedAt = &now
		r.TerminationProof = terminationProofPrelaunchNoIntent
		return nil
	})
	if err != nil {
		t.Fatalf("update run %s: %v", runID, err)
	}
	if providerSessionID != "" {
		if _, err := persistOwnedSession(root, handle, runID, func(s *Session) {
			s.ProviderSessionID = providerSessionID
			s.State = sessionStateDurable
		}); err != nil {
			t.Fatalf("persist durable session %s: %v", handle, err)
		}
	}
	if err := releaseConversation(root, updated); err != nil {
		t.Fatalf("release conversation %s: %v", handle, err)
	}
	_ = removeWorkerRequest(dir)
}

func TestStartValidatesMaxDepth(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
	for _, value := range []int{0, -1, -42} {
		t.Run("invalid_"+strconv.Itoa(value), func(t *testing.T) {
			err := Start(StartOptions{
				Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review",
				MaxDepth: intPtr(value), Env: []string{},
			})
			requireDispatchExitCode(t, err, ExitUsage)
			if !strings.Contains(err.Error(), "--max-depth") {
				t.Fatalf("expected --max-depth error, got %q", err.Error())
			}
		})
	}
}

func TestStartMaxDepthTightenOnlyAndChildEnv(t *testing.T) {
	t.Parallel()
	t.Run("tightens below repo default and forwards env", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
		launcher, readReq := stubWorkerCapture(t, root)
		res := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review",
			MaxDepth: intPtr(1), Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		session := mustLoadSession(t, root, res.Handle)
		if session.MaxDepth != 1 {
			t.Fatalf("session.MaxDepth = %d, want 1", session.MaxDepth)
		}
		req := readReq(res.InvocationID)
		if req.Depth != 1 || req.MaxDepth != 1 {
			t.Fatalf("workerRequest depth/maxDepth = %d/%d, want 1/1", req.Depth, req.MaxDepth)
		}
	})

	t.Run("omitting max-depth leaves session uncapped and omits AL_DISPATCH_MAX_DEPTH", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 2})
		launcher, readReq := stubWorkerCapture(t, root)
		res := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review",
			Env:      []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		session := mustLoadSession(t, root, res.Handle)
		if session.MaxDepth != 0 {
			t.Fatalf("uncapped session.MaxDepth = %d, want 0", session.MaxDepth)
		}
		path, err := sessionPath(root, res.Handle)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path) // #nosec G304 -- test-owned fixture session.
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "max_depth") {
			t.Fatalf("uncapped session.json unexpectedly persisted max_depth: %s", raw)
		}
		req := readReq(res.InvocationID)
		if req.Depth != 1 || req.MaxDepth != 0 {
			t.Fatalf("uncapped workerRequest depth/maxDepth = %d/%d, want 1/0", req.Depth, req.MaxDepth)
		}
		project, err := loadWorkerProject(root)
		if err != nil {
			t.Fatal(err)
		}
		runRecord := mustLoadRun(t, root, res.InvocationID)
		childEnv := dispatchEnvironment([]string{"KEEP=1"}, project, &dispatchRun{Record: runRecord, Dir: filepathForRun(root, res.InvocationID)}, req.Depth, req.MaxDepth)
		if value, ok := clients.GetEnv(childEnv, clients.EnvDispatchMaxDepth); ok {
			t.Fatalf("uncapped child env unexpectedly set %s=%q", clients.EnvDispatchMaxDepth, value)
		}
	})

	t.Run("never relaxes repo max_depth", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 2})
		// Requesting --max-depth 5 at depth 2 still fails against repo dispatch.max_depth = 2.
		err := Start(StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review",
			MaxDepth: intPtr(5), Env: []string{clients.EnvDispatchActive + "=2"},
		})
		requireDispatchExitCode(t, err, ExitNested)

		// Starting at depth 1 with --max-depth 5 launches child at depth 2, where repo max_depth=2 blocks further dispatch.
		launcher, readReq := stubWorkerCapture(t, root)
		res := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review",
			MaxDepth: intPtr(5), Env: []string{clients.EnvDispatchActive + "=1"},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		session := mustLoadSession(t, root, res.Handle)
		if session.MaxDepth != 5 {
			t.Fatalf("session.MaxDepth = %d, want preserved explicit cap 5", session.MaxDepth)
		}
		req := readReq(res.InvocationID)
		if req.MaxDepth != 2 {
			t.Fatalf("workerRequest.MaxDepth = %d, want clamped repo cap 2", req.MaxDepth)
		}
		childEnv := []string{
			clients.EnvDispatchActive + "=" + strconv.Itoa(req.Depth),
			clients.EnvDispatchMaxDepth + "=" + strconv.Itoa(req.MaxDepth),
		}
		requireDispatchExitCode(t, Start(StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Too deep",
			Env: childEnv,
		}), ExitNested)
		// Even in another repo with a higher limit, the clamped cap 2 still blocks depth 2.
		higherRepo := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 5})
		requireDispatchExitCode(t, Start(StartOptions{
			Root: higherRepo, WorkDir: higherRepo, Agent: AgentCodex, Prompt: "Too deep in higher repo",
			Env: childEnv,
		}), ExitNested)
	})

	t.Run("never relaxes inherited cap and blocks when depth meets cap", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 5})
		// Caller at depth 1 with inherited cap 1 cannot relax by passing --max-depth 4.
		err := Start(StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review",
			MaxDepth: intPtr(4),
			Env:      []string{clients.EnvDispatchActive + "=1", clients.EnvDispatchMaxDepth + "=1"},
		})
		requireDispatchExitCode(t, err, ExitNested)

		// Caller at depth 1 with repo max_depth 5 requesting --max-depth 1 fails before launch.
		err = Start(StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review",
			MaxDepth: intPtr(1),
			Env:      []string{clients.EnvDispatchActive + "=1"},
		})
		requireDispatchExitCode(t, err, ExitNested)

		// Caller at depth 1 with inherited cap 2 requesting --max-depth 5 succeeds but clamps to 2.
		launcher, readReq := stubWorkerCapture(t, root)
		res := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review",
			MaxDepth: intPtr(5),
			Env:      []string{clients.EnvDispatchActive + "=1", clients.EnvDispatchMaxDepth + "=2"},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		session := mustLoadSession(t, root, res.Handle)
		if session.MaxDepth != 2 {
			t.Fatalf("session.MaxDepth = %d, want inherited clamp 2", session.MaxDepth)
		}
		req := readReq(res.InvocationID)
		if req.Depth != 2 || req.MaxDepth != 2 {
			t.Fatalf("workerRequest depth/maxDepth = %d/%d, want 2/2", req.Depth, req.MaxDepth)
		}
	})

	t.Run("dispatched child process receives AL_DISPATCH_MAX_DEPTH", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
		binDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "codex.log")
		writeDispatchStub(t, binDir, "codex", `printf '{"type":"agent_message","message":"codex ok"}\n'`)
		project, err := loadWorkerProject(root)
		if err != nil {
			t.Fatal(err)
		}
		run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
		if err != nil {
			t.Fatal(err)
		}
		session, err := reserveSession(root, run, testDispatchSessionRetention)
		if err != nil {
			t.Fatal(err)
		}
		session.MaxDepth = 1
		mustNoErr(t, persistSession(root, session))
		target, ok := lookupTarget(AgentCodex)
		if !ok {
			t.Fatal("missing codex target")
		}
		target.Binary = filepath.Join(binDir, "codex")
		err = executeDispatch(dispatchExecution{
			Root: root, WorkDir: root, Project: project, Target: target,
			Version: supportedProviderVersions[AgentCodex], Prompt: []byte("Review"),
			Mode: dispatchModeFresh, Run: run, Session: session,
			Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{},
			Env:      []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath},
			Depth:    1,
			MaxDepth: 1,
		})
		if err != nil {
			t.Fatalf("executeDispatch failed: %v", err)
		}
		assertFileContains(t, logPath, clients.EnvDispatchActive+"=1")
		assertFileContains(t, logPath, clients.EnvDispatchMaxDepth+"=1")
	})
}

func TestMaxDepthPropagatesAcrossRepositories(t *testing.T) {
	t.Parallel()
	// Repo A has default max_depth = 3; Repo B has higher max_depth = 5.
	repoA := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
	repoB := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 5})

	launcherA, readReqA := stubWorkerCapture(t, repoA)
	resA := mustStart(t, StartOptions{
		Root: repoA, WorkDir: repoA, Agent: AgentCodex, Prompt: "From A",
		MaxDepth: intPtr(2), Env: []string{},
		LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcherA,
	})
	reqA := readReqA(resA.InvocationID)
	childEnv := []string{
		clients.EnvDispatchActive + "=" + strconv.Itoa(reqA.Depth),
		clients.EnvDispatchMaxDepth + "=" + strconv.Itoa(reqA.MaxDepth),
	}

	// Child from repoA (depth=1, cap=2) starts in repoB (repo max_depth=5):
	// allowed at depth 1, but inherits cap=2 rather than repoB's 5.
	launcherB, readReqB := stubWorkerCapture(t, repoB)
	resB := mustStart(t, StartOptions{
		Root: repoB, WorkDir: repoB, Agent: AgentCodex, Prompt: "From B",
		Env:      childEnv,
		LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcherB,
	})
	reqB := readReqB(resB.InvocationID)
	if reqB.Depth != 2 || reqB.MaxDepth != 2 {
		t.Fatalf("repoB grandchild depth/maxDepth = %d/%d, want 2/2", reqB.Depth, reqB.MaxDepth)
	}

	// Grandchild in repoB (depth=2, cap=2) is blocked on every mutating op despite repoB max_depth=5.
	grandchildEnv := []string{
		clients.EnvDispatchActive + "=" + strconv.Itoa(reqB.Depth),
		clients.EnvDispatchMaxDepth + "=" + strconv.Itoa(reqB.MaxDepth),
	}
	requireDispatchExitCode(t, Reserve(ReserveOptions{Root: repoB, Env: grandchildEnv}), ExitNested)
	requireDispatchExitCode(t, Start(StartOptions{Root: repoB, Agent: AgentCodex, Prompt: "Nested", Env: grandchildEnv}), ExitNested)
	requireDispatchExitCode(t, Continue(ContinueOptions{Root: repoB, Handle: resB.Handle, Prompt: "Nested", Env: grandchildEnv}), ExitNested)
	requireDispatchExitCode(t, Cancel(CancelRequest{Root: repoB, Handle: resB.Handle, Env: grandchildEnv}), ExitNested)

	// Uncapped worker from repoLow (max_depth=1) does not leak repoLow's default into repoB (max_depth=5).
	repoLow := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 1})
	launcherLow, readReqLow := stubWorkerCapture(t, repoLow)
	resLow := mustStart(t, StartOptions{
		Root: repoLow, WorkDir: repoLow, Agent: AgentCodex, Prompt: "Uncapped in low repo",
		Env:      []string{},
		LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcherLow,
	})
	reqLow := readReqLow(resLow.InvocationID)
	if reqLow.MaxDepth != 0 {
		t.Fatalf("uncapped repoLow workerRequest.MaxDepth = %d, want 0", reqLow.MaxDepth)
	}
	// Child from uncapped repoLow has AL_DISPATCH_ACTIVE=1 and no AL_DISPATCH_MAX_DEPTH,
	// so it can still start in repoB (max_depth=5) while repoLow (max_depth=1) blocks it.
	uncappedChildEnv := []string{clients.EnvDispatchActive + "=" + strconv.Itoa(reqLow.Depth)}
	requireDispatchExitCode(t, Start(StartOptions{Root: repoLow, Agent: AgentCodex, Prompt: "Blocked in repoLow", Env: uncappedChildEnv}), ExitNested)
	var outFromLowInB bytes.Buffer
	if err := Start(StartOptions{
		Root: repoB, WorkDir: repoB, Agent: AgentCodex, Prompt: "Allowed in repoB",
		Stdout: &outFromLowInB, Env: uncappedChildEnv,
		LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcherB,
	}); err != nil {
		t.Fatalf("uncapped worker from repoLow should use repoB max_depth=5: %v", err)
	}
}

func TestMaxDepthRejectsMalformedInheritedEnv(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
	for _, value := range []string{"0", "-1", "bogus", "   ", "1.5"} {
		t.Run("value="+strconv.Quote(value), func(t *testing.T) {
			env := []string{clients.EnvDispatchMaxDepth + "=" + value}
			for name, err := range map[string]error{
				"reserve":  Reserve(ReserveOptions{Root: root, Env: env}),
				"start":    Start(StartOptions{Root: root, Agent: AgentCodex, Prompt: "Review", Env: env}),
				"continue": Continue(ContinueOptions{Root: root, Handle: "tiny-round-relay", Prompt: "Review", Env: env}),
				"cancel":   Cancel(CancelRequest{Root: root, Handle: "tiny-round-relay", Env: env}),
			} {
				var exitErr *ExitError
				if !errors.As(err, &exitErr) || exitErr.Code != ExitNested {
					t.Fatalf("%s with %s=%q: got %T (%v), want ExitNested", name, clients.EnvDispatchMaxDepth, value, err, err)
				}
				if !strings.Contains(exitErr.Error(), clients.EnvDispatchMaxDepth) {
					t.Fatalf("%s error %q did not name %s", name, exitErr.Error(), clients.EnvDispatchMaxDepth)
				}
			}
		})
	}

	// Empty string matches shared .mcp.json "${AL_DISPATCH_MAX_DEPTH:-}" in top-level sessions.
	launcher, readReq := stubWorkerCapture(t, root)
	res := mustStart(t, StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Top level",
		Env:      []string{clients.EnvDispatchActive + "=0", clients.EnvDispatchMaxDepth + "="},
		LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
	})
	if got := readReq(res.InvocationID).MaxDepth; got != 0 {
		t.Fatalf("workerRequest.MaxDepth = %d, want 0 (uncapped)", got)
	}
}

func TestMaxDepthPersistsAcrossContinueAndReservations(t *testing.T) {
	t.Parallel()
	t.Run("plain start and continue after completed, failed, and cancelled turns", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
		launcher, readReq := stubWorkerCapture(t, root)
		startRes := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Turn 1",
			MaxDepth: intPtr(1), Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(startRes.InvocationID); req.MaxDepth != 1 {
			t.Fatalf("turn 1 MaxDepth = %d, want 1", req.MaxDepth)
		}

		// Raise repo dispatch.max_depth to 5; persisted cap=1 must still hold across continuations.
		cfgPath := filepath.Join(root, ".agent-layer", "config.toml")
		cfgBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test-owned fixture.
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte(strings.ReplaceAll(string(cfgBytes), "max_depth = 3", "max_depth = 5")), 0o600); err != nil { // #nosec G703 -- test-owned fixture config.
			t.Fatal(err)
		}

		lastRunID := startRes.InvocationID
		for i, state := range []string{dispatchStateCompleted, dispatchStateFailed, dispatchStateCancelled} {
			markInvocationTerminalConfirmed(t, root, lastRunID, startRes.Handle, state, "provider-session-1")
			contRes := mustContinue(t, ContinueOptions{
				Root: root, WorkDir: root, Handle: startRes.Handle, Prompt: "Follow up " + strconv.Itoa(i+2),
				Env:      []string{},
				LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
			})
			if req := readReq(contRes.InvocationID); req.MaxDepth != 1 {
				t.Fatalf("continue after %s MaxDepth = %d, want persisted 1", state, req.MaxDepth)
			}
			lastRunID = contRes.InvocationID
		}
	})

	t.Run("reserve + start --reservation and reserve --continue + continue --reservation", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
		launcher, readReq := stubWorkerCapture(t, root)

		reserved := mustReserve(t, ReserveOptions{Root: root, Env: []string{}})

		started := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Reserved turn 1",
			MaxDepth: intPtr(1), Reservation: &reserved.Handle, Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		session := mustLoadSession(t, root, started.Handle)
		if session.MaxDepth != 1 {
			t.Fatalf("reserved session.MaxDepth = %d, want 1", session.MaxDepth)
		}
		if req := readReq(started.InvocationID); req.MaxDepth != 1 {
			t.Fatalf("reserved start MaxDepth = %d, want 1", req.MaxDepth)
		}

		markInvocationTerminalConfirmed(t, root, started.InvocationID, started.Handle, dispatchStateCompleted, "provider-session-res")

		contReserved := mustReserve(t, ReserveOptions{Root: root, ContinueHandle: &started.Handle, Env: []string{}})

		continued := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: started.Handle, Reservation: &contReserved.InvocationID,
			Prompt: "Reserved turn 2", Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(continued.InvocationID); req.MaxDepth != 1 {
			t.Fatalf("reserved continue MaxDepth = %d, want persisted 1", req.MaxDepth)
		}
	})

	t.Run("uncapped conversation honors raised repo max_depth on continue", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 1})
		launcher, readReq := stubWorkerCapture(t, root)
		startRes := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Turn 1",
			Env:      []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(startRes.InvocationID); req.MaxDepth != 0 {
			t.Fatalf("uncapped start MaxDepth = %d, want 0", req.MaxDepth)
		}
		markInvocationTerminalConfirmed(t, root, startRes.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-uncapped")

		// Raise repo dispatch.max_depth from 1 to 3; continuing from depth 1 must succeed.
		cfgPath := filepath.Join(root, ".agent-layer", "config.toml")
		cfgBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test-owned fixture.
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte(strings.ReplaceAll(string(cfgBytes), "max_depth = 1", "max_depth = 3")), 0o600); err != nil { // #nosec G703 -- test-owned fixture config.
			t.Fatal(err)
		}

		contRes := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: startRes.Handle, Prompt: "Turn 2",
			Env:      []string{clients.EnvDispatchActive + "=1"},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(contRes.InvocationID); req.Depth != 2 || req.MaxDepth != 0 {
			t.Fatalf("uncapped continue depth/maxDepth = %d/%d, want 2/0", req.Depth, req.MaxDepth)
		}
	})

	t.Run("lowering repo max_depth enforces tighter repo cap on continue without mutating session cap", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
		launcher, readReq := stubWorkerCapture(t, root)
		startRes := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Turn 1",
			MaxDepth: intPtr(2), Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		markInvocationTerminalConfirmed(t, root, startRes.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-2")

		cfgPath := filepath.Join(root, ".agent-layer", "config.toml")
		cfgBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test-owned fixture.
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte(strings.ReplaceAll(string(cfgBytes), "max_depth = 3", "max_depth = 1")), 0o600); err != nil { // #nosec G703 -- test-owned fixture config.
			t.Fatal(err)
		}

		// Depth 1 is now blocked by lowered repo dispatch.max_depth = 1.
		requireDispatchExitCode(t, Continue(ContinueOptions{
			Root: root, WorkDir: root, Handle: startRes.Handle, Prompt: "Blocked at depth 1",
			Env: []string{clients.EnvDispatchActive + "=1"},
		}), ExitNested)

		// Depth 0 still succeeds: workerRequest.MaxDepth is clamped to lowered repo cap (1)
		// without permanently overwriting the conversation's stored explicit cap (2).
		contRes := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: startRes.Handle, Prompt: "Turn 2",
			Env:      []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(contRes.InvocationID); req.MaxDepth != 1 {
			t.Fatalf("continue MaxDepth = %d, want clamped repo cap 1", req.MaxDepth)
		}
		persisted := mustLoadSession(t, root, startRes.Handle)
		if persisted.MaxDepth != 2 {
			t.Fatalf("session.MaxDepth = %d, want preserved explicit cap 2", persisted.MaxDepth)
		}

		// Reserved continuation under the lowered repo cap also clamps workerRequest.MaxDepth
		// to 1 without overwriting session.MaxDepth (2).
		markInvocationTerminalConfirmed(t, root, contRes.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-2")
		contReserved := mustReserve(t, ReserveOptions{Root: root, ContinueHandle: &startRes.Handle, Env: []string{}})
		cont3Res := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: startRes.Handle, Reservation: &contReserved.InvocationID,
			Prompt: "Turn 3 reserved", Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(cont3Res.InvocationID); req.MaxDepth != 1 {
			t.Fatalf("continue --reservation MaxDepth = %d, want clamped repo cap 1", req.MaxDepth)
		}
		persisted = mustLoadSession(t, root, startRes.Handle)
		if persisted.MaxDepth != 2 {
			t.Fatalf("session.MaxDepth after continue --reservation = %d, want preserved explicit cap 2", persisted.MaxDepth)
		}

		// A caller with inherited cap 3 reserving and starting while repo max_depth is temporarily 1
		// persists 3 (not 1) and clamps the worker to 1; once repo max_depth returns to 4, cap 3 applies.
		res3 := mustReserve(t, ReserveOptions{
			Root: root,
			Env:  []string{clients.EnvDispatchMaxDepth + "=3"},
		})
		start3 := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Reservation: &res3.Handle,
			Prompt:   "Reserved under lowered repo cap",
			Env:      []string{clients.EnvDispatchMaxDepth + "=3"},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(start3.InvocationID); req.MaxDepth != 1 {
			t.Fatalf("start --reservation worker MaxDepth = %d, want clamped repo cap 1", req.MaxDepth)
		}
		persisted3 := mustLoadSession(t, root, start3.Handle)
		if persisted3.MaxDepth != 3 {
			t.Fatalf("session.MaxDepth under temporary repo cap 1 = %d, want unclamped explicit cap 3", persisted3.MaxDepth)
		}
		if err := os.WriteFile(cfgPath, []byte(strings.ReplaceAll(string(cfgBytes), "max_depth = 3", "max_depth = 4")), 0o600); err != nil { // #nosec G703 -- test-owned fixture config.
			t.Fatal(err)
		}
		markInvocationTerminalConfirmed(t, root, start3.InvocationID, start3.Handle, dispatchStateCompleted, "provider-session-3")
		contAfterRestoreRes := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: start3.Handle, Prompt: "After repo restore",
			Env:      []string{clients.EnvDispatchActive + "=2"},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(contAfterRestoreRes.InvocationID); req.MaxDepth != 3 {
			t.Fatalf("continue after repo restore MaxDepth = %d, want 3", req.MaxDepth)
		}
	})

	t.Run("continue persists tighter inherited cap across later uncapped turns", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 4})
		launcher, readReq := stubWorkerCapture(t, root)
		startRes := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Turn 1",
			Env:      []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		markInvocationTerminalConfirmed(t, root, startRes.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-inherit-cont")

		// Turn 2: ordinary Continue with inherited AL_DISPATCH_MAX_DEPTH=2 tightens and persists cap=2.
		cont2Res := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: startRes.Handle, Prompt: "Turn 2",
			Env:      []string{clients.EnvDispatchMaxDepth + "=2"},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		session := mustLoadSession(t, root, startRes.Handle)
		if session.MaxDepth != 2 {
			t.Fatalf("session.MaxDepth after turn 2 = %d, want 2", session.MaxDepth)
		}
		if req := readReq(cont2Res.InvocationID); req.MaxDepth != 2 {
			t.Fatalf("turn 2 MaxDepth = %d, want 2", req.MaxDepth)
		}

		// Turn 3: uncapped Continue still preserves persisted cap=2.
		markInvocationTerminalConfirmed(t, root, cont2Res.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-inherit-cont")
		cont3Res := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: startRes.Handle, Prompt: "Turn 3",
			Env:      []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(cont3Res.InvocationID); req.MaxDepth != 2 {
			t.Fatalf("turn 3 MaxDepth = %d, want persisted 2", req.MaxDepth)
		}

		// Turn 4: reserved continuation with tighter inherited cap=1 persists cap=1.
		markInvocationTerminalConfirmed(t, root, cont3Res.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-inherit-cont")
		res4 := mustReserve(t, ReserveOptions{Root: root, ContinueHandle: &startRes.Handle, Env: []string{}})
		cont4Res := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: startRes.Handle, Reservation: &res4.InvocationID,
			Prompt: "Turn 4", Env: []string{clients.EnvDispatchMaxDepth + "=1"},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		session = mustLoadSession(t, root, startRes.Handle)
		if session.MaxDepth != 1 {
			t.Fatalf("session.MaxDepth after turn 4 = %d, want 1", session.MaxDepth)
		}
		if req := readReq(cont4Res.InvocationID); req.MaxDepth != 1 {
			t.Fatalf("turn 4 MaxDepth = %d, want 1", req.MaxDepth)
		}
	})

	t.Run("reserve under inherited cap preserves cap on uncapped start --reservation", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 4})
		launcher, readReq := stubWorkerCapture(t, root)
		reserved := mustReserve(t, ReserveOptions{
			Root: root,
			Env:  []string{clients.EnvDispatchActive + "=1", clients.EnvDispatchMaxDepth + "=2"},
		})
		started := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Reservation: &reserved.Handle,
			Prompt: "Uncapped launcher", Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		session := mustLoadSession(t, root, started.Handle)
		if session.MaxDepth != 2 {
			t.Fatalf("session.MaxDepth = %d, want creator cap 2", session.MaxDepth)
		}
		if req := readReq(started.InvocationID); req.MaxDepth != 2 {
			t.Fatalf("workerRequest.MaxDepth = %d, want creator cap 2", req.MaxDepth)
		}

		// A depth-2 caller trying start --reservation on a cap-2 reservation fails with ExitNested before reading a missing prompt file.
		res2 := mustReserve(t, ReserveOptions{
			Root: root,
			Env:  []string{clients.EnvDispatchActive + "=1", clients.EnvDispatchMaxDepth + "=2"},
		})
		requireDispatchExitCode(t, Start(StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Reservation: &res2.Handle,
			PromptFile: filepath.Join(root, "missing-prompt.txt"),
			Env:        []string{clients.EnvDispatchActive + "=2"},
		}), ExitNested)

		// Passing a plain (non-reservation) capped conversation handle to start --reservation
		// must report ExitReservationNotFound (80), not ExitNested (75).
		plainRes := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Plain capped conversation",
			MaxDepth: intPtr(1), Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		requireDispatchExitCode(t, Start(StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Reservation: &plainRes.Handle,
			Prompt: "Not a start reservation",
			Env:    []string{clients.EnvDispatchActive + "=1"},
		}), ExitReservationNotFound)
	})

	t.Run("reserve --continue under inherited cap preserves cap on uncapped continue --reservation", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 4})
		launcher, readReq := stubWorkerCapture(t, root)
		startRes := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Uncapped start",
			Env:      []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		markInvocationTerminalConfirmed(t, root, startRes.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-cont-res-cap")

		reserved := mustReserve(t, ReserveOptions{
			Root: root, ContinueHandle: &startRes.Handle,
			Env: []string{clients.EnvDispatchActive + "=1", clients.EnvDispatchMaxDepth + "=2"},
		})

		continued := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: startRes.Handle, Reservation: &reserved.InvocationID,
			Prompt: "Uncapped continue launcher", Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		session := mustLoadSession(t, root, startRes.Handle)
		if session.MaxDepth != 2 {
			t.Fatalf("session.MaxDepth = %d, want creator cap 2", session.MaxDepth)
		}
		if req := readReq(continued.InvocationID); req.MaxDepth != 2 {
			t.Fatalf("workerRequest.MaxDepth = %d, want creator cap 2", req.MaxDepth)
		}
	})

	t.Run("idempotent reserve --continue retry tightens pending session cap", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 4})
		launcher, readReq := stubWorkerCapture(t, root)
		startRes := mustStart(t, StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Uncapped start",
			Env:      []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		markInvocationTerminalConfirmed(t, root, startRes.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-pending-tighten")

		// First reserve --continue is uncapped.
		firstRes := mustReserve(t, ReserveOptions{Root: root, ContinueHandle: &startRes.Handle, Env: []string{}})

		// Idempotent retry from a caller with AL_DISPATCH_MAX_DEPTH=2 returns the same ID and tightens session.MaxDepth.
		retryRes := mustReserve(t, ReserveOptions{
			Root: root, ContinueHandle: &startRes.Handle,
			Env: []string{clients.EnvDispatchActive + "=1", clients.EnvDispatchMaxDepth + "=2"},
		})
		if retryRes.InvocationID != firstRes.InvocationID {
			t.Fatalf("idempotent retry returned %s, want %s", retryRes.InvocationID, firstRes.InvocationID)
		}
		session := mustLoadSession(t, root, startRes.Handle)
		if session.MaxDepth != 2 {
			t.Fatalf("session.MaxDepth after pending retry = %d, want 2", session.MaxDepth)
		}

		// Uncapped continue --reservation still inherits the tightened cap=2.
		continued := mustContinue(t, ContinueOptions{
			Root: root, WorkDir: root, Handle: startRes.Handle, Reservation: &retryRes.InvocationID,
			Prompt: "Launch after pending tighten", Env: []string{},
			LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
		})
		if req := readReq(continued.InvocationID); req.MaxDepth != 2 {
			t.Fatalf("workerRequest.MaxDepth = %d, want 2", req.MaxDepth)
		}
	})
}

func TestClaimChecksTightenedSessionCapUnderLock(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 4})
	launcher, _ := stubWorkerCapture(t, root)
	startRes := mustStart(t, StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Turn 1",
		MaxDepth: intPtr(2), Env: []string{},
		LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
	})
	markInvocationTerminalConfirmed(t, root, startRes.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-lock-cap")

	// Ordinary claimConversationWithMaxDepth rejects a depth-2 caller against session.MaxDepth=2 without mutating active claim.
	candidateRun, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeResume)
	if err != nil {
		t.Fatal(err)
	}
	_, err = claimConversationWithMaxDepth(root, startRes.Handle, candidateRun.Record.ID, startRes.InvocationID, 2, 0)
	requireDispatchExitCode(t, err, ExitNested)
	session := mustLoadSession(t, root, startRes.Handle)
	if session.ActiveRunID != "" || session.RunID != startRes.InvocationID {
		t.Fatalf("rejected claim mutated session: active=%q run=%q", session.ActiveRunID, session.RunID)
	}

	// claimContinuationReservationWithMaxDepth rejects a depth-2 caller against session.MaxDepth=2
	// without transitioning the reservation out of reserved state.
	reserved := mustReserve(t, ReserveOptions{Root: root, ContinueHandle: &startRes.Handle, Env: []string{}})
	_, _, claimed, err := claimContinuationReservationWithMaxDepth(t.Context(), root, startRes.Handle, reserved.InvocationID, 2, 0, func(*RunRecord, Session, RunRecord) {}, writeJSONAtomic)
	requireDispatchExitCode(t, err, ExitNested)
	if claimed {
		t.Fatal("claimContinuationReservationWithMaxDepth reported claimed=true on ExitNested")
	}
	rec := mustLoadRun(t, root, reserved.InvocationID)
	if rec.State != dispatchStateReserved {
		t.Fatalf("rejected continuation reservation mutated to state %q, want reserved", rec.State)
	}
}

func TestContinueRejectsAtSessionCapBeforeHousekeepingWrites(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
	launcher, _ := stubWorkerCapture(t, root)
	startRes := mustStart(t, StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Turn 1",
		MaxDepth: intPtr(1), Env: []string{},
		LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
	})
	markInvocationTerminalConfirmed(t, root, startRes.InvocationID, startRes.Handle, dispatchStateCompleted, "provider-session-early-cap")

	// Reserve a continuation and backdate its expiry so housekeeping under the session lock would retire it.
	reserved := mustReserve(t, ReserveOptions{Root: root, ContinueHandle: &startRes.Handle, Env: []string{}})
	past := time.Now().UTC().Add(-time.Hour)
	if _, err := updateRunEvidence(filepathForRun(root, reserved.InvocationID), func(r *RunRecord) error {
		r.ReservationExpiresAt = &past
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Caller at depth 1 with no AL_DISPATCH_MAX_DEPTH in env (repo max_depth=3, session.MaxDepth=1):
	// both plain continue and continue --reservation must fail immediately with ExitNested before
	// retiring the expired continuation reservation.
	requireDispatchExitCode(t, Continue(ContinueOptions{
		Root: root, WorkDir: root, Handle: startRes.Handle, Prompt: "Blocked by session cap",
		Env: []string{clients.EnvDispatchActive + "=1"},
	}), ExitNested)
	// Also fails immediately before opening a missing --prompt-file.
	requireDispatchExitCode(t, Continue(ContinueOptions{
		Root: root, WorkDir: root, Handle: startRes.Handle, PromptFile: filepath.Join(root, "does-not-exist.txt"),
		Env: []string{clients.EnvDispatchActive + "=1"},
	}), ExitNested)
	requireDispatchExitCode(t, Continue(ContinueOptions{
		Root: root, WorkDir: root, Handle: startRes.Handle, Reservation: &reserved.InvocationID,
		Prompt: "Blocked reservation by session cap",
		Env:    []string{clients.EnvDispatchActive + "=1"},
	}), ExitNested)
	// Cancel also respects the conversation's stored session.MaxDepth for both handle and invocation ID.
	requireDispatchExitCode(t, Cancel(CancelRequest{
		Root: root, Handle: startRes.Handle, Env: []string{clients.EnvDispatchActive + "=1"},
	}), ExitNested)
	requireDispatchExitCode(t, Cancel(CancelRequest{
		Root: root, InvocationID: reserved.InvocationID, Env: []string{clients.EnvDispatchActive + "=1"},
	}), ExitNested)

	rec := mustLoadRun(t, root, reserved.InvocationID)
	if rec.State != dispatchStateReserved {
		t.Fatalf("expired continuation reservation was mutated to %q despite ExitNested", rec.State)
	}
	session := mustLoadSession(t, root, startRes.Handle)
	if session.ContinuationReservationID != reserved.InvocationID {
		t.Fatalf("session.ContinuationReservationID = %q, want untouched %q", session.ContinuationReservationID, reserved.InvocationID)
	}
}

func TestAtCapBlocksStateChangingOpsAndAllowsReadOnlyViaAPIAndMCP(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
	launcher, _ := stubWorkerCapture(t, root)

	// Set up a completed conversation, an unstarted start reservation, and a continuation reservation at depth 0.
	completedRes := mustStart(t, StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Initial",
		Env:      []string{},
		LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
	})
	markInvocationTerminalConfirmed(t, root, completedRes.InvocationID, completedRes.Handle, dispatchStateCompleted, "provider-session-cap")

	startReserved := mustReserve(t, ReserveOptions{Root: root, Env: []string{}})

	contReserved := mustReserve(t, ReserveOptions{Root: root, ContinueHandle: &completedRes.Handle, Env: []string{}})

	// Also create a running invocation to ensure Cancel at cap cannot cancel it.
	runningRun, runningSession := newRunningMCPTestRun(t, root)

	atCapEnv := []string{clients.EnvDispatchActive + "=1", clients.EnvDispatchMaxDepth + "=1"}

	// Go API: all state-changing operations fail with ExitNested without mutating state.
	requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, Env: atCapEnv}), ExitNested)
	requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &completedRes.Handle, Env: atCapEnv}), ExitNested)
	requireDispatchExitCode(t, Start(StartOptions{Root: root, Agent: AgentCodex, Prompt: "Blocked", Env: atCapEnv}), ExitNested)
	requireDispatchExitCode(t, Start(StartOptions{Root: root, Agent: AgentCodex, Reservation: &startReserved.Handle, Prompt: "Blocked", Env: atCapEnv}), ExitNested)
	requireDispatchExitCode(t, Continue(ContinueOptions{Root: root, Handle: completedRes.Handle, Prompt: "Blocked", Env: atCapEnv}), ExitNested)
	requireDispatchExitCode(t, Continue(ContinueOptions{Root: root, Handle: completedRes.Handle, Reservation: &contReserved.InvocationID, Prompt: "Blocked", Env: atCapEnv}), ExitNested)
	requireDispatchExitCode(t, Cancel(CancelRequest{Root: root, Handle: runningSession.Name, Env: atCapEnv}), ExitNested)

	// Verify reservations and running invocation were untouched.
	if rec, err := loadRunRecord(root, startReserved.InvocationID); err != nil || rec.State != dispatchStateReserved {
		t.Fatalf("start reservation mutated by blocked call: %+v, %v", rec, err)
	}
	if rec, err := loadRunRecord(root, contReserved.InvocationID); err != nil || rec.State != dispatchStateReserved {
		t.Fatalf("continuation reservation mutated by blocked call: %+v, %v", rec, err)
	}
	if rec, err := loadRunRecord(root, runningRun.Record.ID); err != nil || rec.State != dispatchStateRunning {
		t.Fatalf("running invocation mutated by blocked cancel: %+v, %v", rec, err)
	}

	// MCP surface: fixed 8-tool list (no hiding), state-changing tools rejected, read-only tools allowed.
	mcpSession := newMCPTestSession(t, newMCPTestTools(root, atCapEnv...))
	listed, err := mcpSession.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listed.Tools) != 8 {
		t.Fatalf("ListTools returned %d tools at cap, want fixed 8 tools", len(listed.Tools))
	}

	for name, args := range map[string]any{
		ToolStart:    startInput{Agent: AgentCodex, Prompt: "Blocked"},
		ToolContinue: continueInput{Handle: completedRes.Handle, Prompt: "Blocked"},
		ToolFork:     forkInput{Handle: completedRes.Handle, Prompt: "Blocked"},
		ToolCancel:   selectorInput{Handle: runningSession.Name},
	} {
		res := callMCPTool(t, mcpSession, name, args)
		if !res.IsError {
			t.Fatalf("MCP %s succeeded at cap, want error", name)
		}
		if !strings.Contains(toolResultText(res), "nested dispatch is blocked") {
			t.Fatalf("MCP %s error = %q, want depth-cap explanation", name, toolResultText(res))
		}
	}

	// Read-only MCP tools remain allowed at cap.
	if res := callMCPTool(t, mcpSession, ToolOptions, map[string]any{}); res.IsError {
		t.Fatalf("MCP dispatch_options failed at cap: %s", toolResultText(res))
	}
	if res := callMCPTool(t, mcpSession, ToolInspect, selectorInput{InvocationID: completedRes.InvocationID}); res.IsError {
		t.Fatalf("MCP dispatch_inspect failed at cap: %s", toolResultText(res))
	}
	if res := callMCPTool(t, mcpSession, ToolWait, waitInput{InvocationID: completedRes.InvocationID}); res.IsError {
		t.Fatalf("MCP dispatch_wait failed at cap: %s", toolResultText(res))
	}
	if res := callMCPTool(t, mcpSession, ToolOutput, outputInput{InvocationID: completedRes.InvocationID, Artifact: artifactFinalAnswer}); res.IsError {
		t.Fatalf("MCP dispatch_output failed at cap: %s", toolResultText(res))
	}
}

func TestMCPStartInputMaxDepthValidationAndPropagation(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 3})
	mcpSession := newMCPTestSession(t, newMCPTestTools(root))

	for _, invalid := range []int{0, -1} {
		res := callMCPTool(t, mcpSession, ToolStart, startInput{
			Agent: AgentCodex, Prompt: "Review", MaxDepth: intPtr(invalid),
		})
		if !res.IsError {
			t.Fatalf("MCP dispatch_start with max_depth=%d succeeded, want error", invalid)
		}
		if !strings.Contains(toolResultText(res), "--max-depth") {
			t.Fatalf("MCP dispatch_start error = %q, want --max-depth validation", toolResultText(res))
		}
	}

	// Valid max_depth=1 from depth 1 fails immediately with nested-dispatch error.
	nestedSession := newMCPTestSession(t, newMCPTestTools(root, clients.EnvDispatchActive+"=1"))
	res := callMCPTool(t, nestedSession, ToolStart, startInput{
		Agent: AgentCodex, Prompt: "Review", MaxDepth: intPtr(1),
	})
	if !res.IsError || !strings.Contains(toolResultText(res), "nested dispatch is blocked") {
		t.Fatalf("MCP dispatch_start at depth 1 with max_depth=1 = (err=%v, text=%q)", res.IsError, toolResultText(res))
	}
}

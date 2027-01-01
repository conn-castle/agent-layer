package agentdispatch

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/internal/sessionruntime"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"
)

func TestGrokDispatchCommandUsesACP(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	grokTarget, ok := lookupTarget(AgentGrok)
	if !ok {
		t.Fatal("grok target missing from registry")
	}
	grokRun := newSkillTestRun(t, root, AgentGrok, dispatchModeFresh)
	grokCmd, err := buildProviderCommand(grokTarget, project, []string{}, []byte("private prompt"), "", "", false, dispatchModeFresh, "", grokRun, io.Discard)
	if err != nil {
		t.Fatalf("build grok command: %v", err)
	}
	if !grokCmd.UseACP || grokCmd.ACP == nil {
		t.Fatalf("grok command did not configure ACP: %#v", grokCmd)
	}
	if _, statErr := os.Stat(filepath.Join(grokRun.Dir, "prompt.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("grok ACP should not stage prompt.txt: %v", statErr)
	}
}

func TestGrokDispatchEarlyFailureRemovesPrompt(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	on := true
	project.Config.Agents.Grok.LocalConfigDir = &on
	// EnsureSelectedHome runs when local_config_dir is enabled.
	if err := os.WriteFile(filepath.Join(root, ".grok-config"), []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := newDispatchRun(root, AgentGrok, supportedProviderVersions[AgentGrok], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := lookupTarget(AgentGrok)
	err = executeDispatch(dispatchExecution{Root: root, Project: project, Target: target, Version: supportedProviderVersions[AgentGrok], Mode: dispatchModeFresh, Run: run, Session: session, Prompt: []byte("private prompt"), Stdout: io.Discard, Stderr: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "prepare Grok home") {
		t.Fatalf("expected post-staging home failure, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(run.Dir, "prompt.txt")); !os.IsNotExist(err) {
		t.Fatalf("prompt survived construction failure: %v", err)
	}
}

// blockSessionCleanup makes removing the run's private session files fail.
func blockSessionCleanup(t *testing.T, runDir string) {
	t.Helper()
	runtimeDir, err := sessionruntime.Root.Dir(runDir)
	mustNoErr(t, err)
	mustNoErr(t, os.MkdirAll(filepath.Join(runtimeDir, sessionmcp.SpecFile, "retained"), 0o700))
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })
}

const sessionCleanupError = "remove staged session artifact"

func TestPublicDispatchReportsSessionCleanupFailure(t *testing.T) {
	for _, script := range []string{`answer ok; finish`, `exit 11`} {
		t.Run(script, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			replaceDispatchConfigText(t, root, "[agents.muse]\nenabled = false", "[agents.muse]\nenabled = true")
			binDir := t.TempDir()
			writeDispatchStub(t, binDir, "muse", script)
			t.Setenv("PATH", testPath(binDir))
			t.Setenv("AL_TEST_LOG", filepath.Join(t.TempDir(), "provider.log"))
			t.Setenv("XDG_CONFIG_HOME", root)
			writeTestFile(t, filepath.Join(root, "muse", "auth.json"), "{}", 0o600)
			var worker capturedWorker
			result := mustStart(t, StartOptions{
				Root: root, WorkDir: root, Agent: AgentMuse, Prompt: "private prompt", Env: os.Environ(),
				LookPath: mockLookPath(binDir), VersionLookup: supportedVersionsLookup, launchWorker: captureWorker(t, &worker),
			})
			blockSessionCleanup(t, filepathForRun(root, result.InvocationID))
			require.ErrorContains(t, RunWorker(root, result.InvocationID, worker.gate, "dev"), sessionCleanupError)
			inspection := mustInspect(t, InspectRequest{Root: root, InvocationID: result.InvocationID})
			require.Equal(t, dispatchStateFailed, inspection.State)
			require.Contains(t, inspection.Error, sessionCleanupError)
			if script == `exit 11` {
				return
			}
			// The answer survives, and the error says where it is.
			record := mustLoadRun(t, root, result.InvocationID)
			assertFileContains(t, record.AnswerPath, "ok")
			require.Contains(t, inspection.Error, record.AnswerPath)
		})
	}
}

func TestPreLaunchFailurePersistsSessionCleanupError(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
	mustNoErr(t, err)
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	mustNoErr(t, err)
	target, _ := lookupTarget(AgentMuse)
	err = executeDispatch(dispatchExecution{Root: root, Project: project, Target: target, Version: supportedProviderVersions[AgentMuse], Mode: dispatchModeFresh, Run: run, Session: session, Prompt: []byte("private prompt"), Stdout: io.Discard, Stderr: io.Discard, NewCommand: func(string, ...string) *exec.Cmd {
		blockSessionCleanup(t, run.Dir)
		return exec.Command(filepath.Join(root, "missing-provider")) // #nosec G204 -- intentionally nonexistent test-owned executable.
	}})
	require.ErrorContains(t, err, sessionCleanupError)
	inspected := mustInspect(t, InspectRequest{Root: root, InvocationID: run.Record.ID})
	if inspected.State != dispatchStateFailed || !strings.Contains(inspected.Error, sessionCleanupError) || !strings.Contains(inspected.Error, "missing-provider") {
		t.Fatalf("pre-launch and cleanup failures not persisted: %+v", inspected)
	}
}

func TestCancelledSessionCleanupFailureReleasesConversation(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
	mustNoErr(t, err)
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	mustNoErr(t, err)
	target, _ := lookupTarget(AgentMuse)
	blockSessionCleanup(t, run.Dir)
	// Model cancellation published concurrently, before the owning execution has
	// finalized termination and released the conversation.
	now := time.Now().UTC()
	run.Record.State = dispatchStateCancelled
	run.Record.CompletedAt = &now
	run.Record.TerminalReason = terminalReasonCancelledByCaller
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	err = executeDispatch(dispatchExecution{Root: root, Project: project, Target: target, Run: run, Session: session})
	if err == nil || !strings.Contains(err.Error(), sessionCleanupError) || strings.Contains(err.Error(), "cannot erase cancellation") {
		t.Fatalf("cleanup failure = %v", err)
	}
	// Check before Inspect, which can independently release confirmed claims.
	released, err := loadSession(root, session.Name)
	if err != nil || released.ActiveRunID != "" {
		t.Fatalf("conversation remains claimed: %+v, %v", released, err)
	}
	result := mustInspect(t, InspectRequest{Root: root, InvocationID: run.Record.ID})
	if result.State != dispatchStateCancelled || !result.TerminationConfirmed || !strings.Contains(result.Error, sessionCleanupError) {
		t.Fatalf("cancellation cleanup evidence = %+v", result)
	}
}

func TestCancelledDispatchPreservesCleanupErrorWhenEvidenceFails(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := lookupTarget(AgentMuse)
	blockSessionCleanup(t, run.Dir)
	// A cancelled execution reaches cleanup before publishing termination.
	// Corrupt evidence makes both cleanup-error recording and termination fail.
	run.Record.State = dispatchStateCancelled
	if err := os.WriteFile(filepath.Join(run.Dir, dispatchRunFile), []byte("invalid JSON"), 0o600); err != nil { // #nosec G703 -- test-owned run path.
		t.Fatal(err)
	}
	err = finishDispatchCancellation(dispatchExecution{Root: root, Target: target, Run: run}, nil)
	if err == nil || !strings.Contains(err.Error(), sessionCleanupError) || !strings.Contains(err.Error(), "read dispatch run record before evidence update") {
		t.Fatalf("expected both session cleanup and evidence failures, got %v", err)
	}
}

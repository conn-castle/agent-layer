package agentdispatch

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

// TestPublishedInvocationIsExecutedExactlyOnceByItsWorker covers the async
// handoff that every background dispatch depends on: Start publishes a prepared
// invocation and hands the detached worker the authorization to run it, and the
// worker replays that published request — not a re-derived one — to completion.
// The request is consumed in the process, so a worker that runs again cannot
// bill the provider a second time for the same invocation.
func TestPublishedInvocationIsExecutedExactlyOnceByItsWorker(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := filepath.Join(t.TempDir(), "bin")
	providerLog := filepath.Join(t.TempDir(), "codex.log")
	writeDispatchStub(t, binDir, "codex", `printf '{"type":"item.completed","item":{"type":"agent_message","text":"worker answer"}}\n'`)
	t.Setenv("PATH", testPath(binDir))
	t.Setenv("AL_TEST_LOG", providerLog)

	var worker capturedWorker
	response := mustStart(t, StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review this",
		Env: []string{"PATH=" + testPath(binDir)}, LookPath: alwaysFound,
		VersionLookup: supportedVersionsLookup,
		launchWorker:  captureWorker(t, &worker),
	})

	session := mustLoadSession(t, root, response.Handle)
	runID := session.RunID
	if response.InvocationID != runID {
		t.Fatalf("start invocation ID = %q, want %q", response.InvocationID, runID)
	}
	requestPath := filepath.Join(dispatchRunPath(root), runID, workerRequestFile)
	if _, err := os.Stat(requestPath); err != nil {
		t.Fatalf("Start did not publish a worker request for the handle it returned: %v", err)
	}

	if err := RunWorker(root, runID, worker.gate, "dev"); err != nil {
		t.Fatalf("authorized worker failed to execute its published invocation: %v", err)
	}
	record := mustLoadRun(t, root, runID)
	if record.State != dispatchStateCompleted {
		t.Fatalf("worker run state = %q, want the invocation to complete", record.State)
	}
	if !record.TerminationConfirmed || record.TerminationConfirmedAt == nil || record.TerminationProof != terminationProofGroupDead {
		t.Fatalf("worker completion did not persist termination proof: %+v", record)
	}
	released := mustLoadSession(t, root, response.Handle)
	if released.ActiveRunID != "" {
		t.Fatalf("completed worker retained its active claim: %+v", released)
	}
	answer, err := os.ReadFile(record.AnswerPath) // #nosec G304 -- Agent Layer-owned run directory in a test repository.
	if err != nil || string(answer) != "worker answer" {
		t.Fatalf("worker answer = %q, %v", answer, err)
	}
	if _, err := os.Stat(requestPath); !os.IsNotExist(err) {
		t.Fatalf("worker request survived execution and could be replayed: %v", err)
	}

	// A second worker for the same invocation must not reach the provider again.
	before := readTestFile(t, providerLog)
	if err := RunWorker(root, runID, bytes.NewReader([]byte{1}), "dev"); err == nil {
		t.Fatal("a consumed invocation was executed a second time")
	}
	if readTestFile(t, providerLog) != before {
		t.Fatal("replayed worker invoked the provider again")
	}
}

// TestWorkerRejectsAnInvocationItWasNotPreparedFor covers the identity check on
// the published request. A worker that executed a request belonging to another
// root or invocation would run a prompt against the wrong project, so the
// mismatch must terminalize the run as failed instead of proceeding.
func TestWorkerRejectsAnInvocationItWasNotPreparedFor(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, _ := newWaitTestRun(t, root)
	run.Record.State = dispatchStateRunning
	run.Record.SupervisorPID = os.Getpid()
	run.Record.SupervisorStartIdentity = ownedprocess.StartIdentity(os.Getpid())
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	request := workerRequest{Root: filepath.Join(root, "other-project"), RunID: run.Record.ID, Prompt: []byte("Review this")}
	mustNoErr(t, writeJSONAtomic(filepath.Join(run.Dir, workerRequestFile), request))
	if err := RunWorker(root, run.Record.ID, bytes.NewReader([]byte{1}), "dev"); err == nil {
		t.Fatal("worker executed a request prepared for another project")
	}
	record := mustLoadRun(t, root, run.Record.ID)
	if record.State != dispatchStateFailed {
		t.Fatalf("run state = %q, want the mismatched invocation to fail", record.State)
	}
}

func TestStartReportsWorkerThatExitsBeforeAuthorization(t *testing.T) {
	binDir := t.TempDir()
	writeDispatchStub(t, binDir, "codex", "exit 0")
	reader, worker, err := gatedWorker()
	mustNoErr(t, err)
	mustNoErr(t, reader.Close())
	result, err := StartConversation(StartOptions{
		Root: writeDispatchRepo(t, dispatchRepoConfig{}), Agent: AgentCodex, Prompt: "hello", LookPath: mockLookPath(binDir),
		launchWorker: func(string, string, string) (launchedWorker, error) { return worker, nil },
	})
	requireDispatchExitCode(t, err, ExitUnavailable)
	require.ErrorContains(t, err, "authorize dispatch worker")
	require.Nil(t, result)
}

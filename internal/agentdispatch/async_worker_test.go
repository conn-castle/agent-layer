package agentdispatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func appendDispatchConfig(t *testing.T, root, snippet string) {
	t.Helper()
	path := filepath.Join(root, ".agent-layer", "config.toml")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0) // #nosec G304 -- test-owned config path.
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := fmt.Fprintln(file, "\n"+snippet)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("append dispatch fixture config: write %v, close %v", writeErr, closeErr)
	}
}

func TestClaudeWorkerStartupEnvironment(t *testing.T) {
	const configured = "dispatch-fixture=${AL_REPO_ROOT}"
	for _, tc := range []struct {
		name     string
		reserved bool
	}{
		{name: "clean caller"},
		{name: "conflicting caller with reservations", reserved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			appendDispatchConfig(t, root, `[agents.claude.agent_specific.env]
DISPATCH_CLAUDE_STARTUP = "`+configured+`"
DISPATCH_CLAUDE_CLEAR = ""`)
			binDir := t.TempDir()
			t.Setenv("PATH", testPath(binDir))
			t.Setenv("DISPATCH_CLAUDE_STARTUP", "caller-value")
			t.Setenv("DISPATCH_CLAUDE_CLEAR", "caller-value")
			if !tc.reserved {
				for _, key := range []string{"DISPATCH_CLAUDE_STARTUP", "DISPATCH_CLAUDE_CLEAR"} {
					if err := os.Unsetenv(key); err != nil {
						t.Fatal(err)
					}
				}
			}
			logPath := filepath.Join(t.TempDir(), "claude-argv")
			t.Setenv("AL_TEST_LOG", logPath)
			t.Setenv("AL_SECRET_TOKEN", "")
			writeDispatchProviderStub(t, binDir, "claude", `
[ "$DISPATCH_CLAUDE_STARTUP" = '`+configured+`' ] &&
  [ "${DISPATCH_CLAUDE_CLEAR+set}" = set ] &&
  [ -z "$DISPATCH_CLAUDE_CLEAR" ] || exit 1
`+stubClaudeOK)

			launch, waitForWorkers := trackWorktreeDispatchWorkers(t)
			inspectRequest := func(root, runID, logPath string) (launchedWorker, error) {
				path := filepath.Join(filepathForRun(root, runID), workerRequestFile)
				assertFileDoesNotContain(t, path, configured)
				return launch(root, runID, logPath)
			}
			var out bytes.Buffer
			finish := func(flag string) Result {
				t.Helper()
				var result Result
				if err := json.Unmarshal(out.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if err := Wait(WaitRequest{Root: root, InvocationID: result.InvocationID, Timeout: 15 * time.Second}); err != nil {
					t.Fatal(err)
				}
				waitForWorkers()
				assertFileContains(t, logPath, flag+" ")
				assertFileDoesNotContain(t, logPath, "--settings")
				assertFileDoesNotContain(t, logPath, configured)
				for _, artifact := range []string{dispatchRunFile, "provider.events", workerLogFile} {
					assertFileDoesNotContain(t, filepath.Join(filepathForRun(root, result.InvocationID), artifact), configured)
				}
				out.Reset()
				return result
			}
			start := StartOptions{Root: root, WorkDir: root, Agent: AgentClaude, Prompt: "First turn", Stdout: &out, launchWorker: inspectRequest}
			if tc.reserved {
				reservation := reserveInTest(t, root)
				start.Reservation = &reservation.Handle
			}
			if err := Start(start); err != nil {
				t.Fatal(err)
			}
			first := finish("--session-id")
			cont := ContinueOptions{Root: root, WorkDir: root, Handle: first.Handle, Prompt: "Second turn", Stdout: &out, launchWorker: inspectRequest}
			if tc.reserved {
				reservation := reserveContinuationInTest(t, root, first.Handle)
				cont.Handle, cont.Reservation = "", &reservation.InvocationID
			}
			if err := Continue(cont); err != nil {
				t.Fatal(err)
			}
			finish("--resume")
		})
	}
}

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

	var gate *os.File
	launcher := func(string, string, string) (launchedWorker, error) {
		read, write, err := os.Pipe()
		if err != nil {
			return launchedWorker{}, err
		}
		gate = read
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	var stdout bytes.Buffer
	if err := Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review this",
		Stdout: &stdout, Env: []string{"PATH=" + testPath(binDir)}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  launcher,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gate.Close() })

	var response Result
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	session, err := loadSession(root, response.Handle)
	if err != nil {
		t.Fatal(err)
	}
	runID := session.RunID
	if response.InvocationID != runID {
		t.Fatalf("start invocation ID = %q, want %q", response.InvocationID, runID)
	}
	requestPath := filepath.Join(dispatchRunPath(root), runID, workerRequestFile)
	if _, err := os.Stat(requestPath); err != nil {
		t.Fatalf("Start did not publish a worker request for the handle it returned: %v", err)
	}

	if err := RunWorker(root, runID, gate); err != nil {
		t.Fatalf("authorized worker failed to execute its published invocation: %v", err)
	}
	record, err := loadRunRecord(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != dispatchStateCompleted {
		t.Fatalf("worker run state = %q, want the invocation to complete", record.State)
	}
	if !record.TerminationConfirmed || record.TerminationConfirmedAt == nil || record.TerminationProof != terminationProofGroupDead {
		t.Fatalf("worker completion did not persist termination proof: %+v", record)
	}
	released, err := loadSession(root, response.Handle)
	if err != nil {
		t.Fatal(err)
	}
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
	before, err := os.ReadFile(providerLog) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatal(err)
	}
	replayGateRead, replayGateWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = replayGateRead.Close() }()
	if _, err := replayGateWrite.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := replayGateWrite.Close(); err != nil {
		t.Fatal(err)
	}
	if err := RunWorker(root, runID, replayGateRead); err == nil {
		t.Fatal("a consumed invocation was executed a second time")
	}
	after, err := os.ReadFile(providerLog) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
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
	run.Record.SupervisorStartIdentity = processStartIdentity(os.Getpid())
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	request := workerRequest{Root: filepath.Join(root, "other-project"), RunID: run.Record.ID, Prompt: []byte("Review this")}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run.Dir, workerRequestFile), data, 0o600); err != nil {
		t.Fatal(err)
	}

	gateRead, gateWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gateRead.Close() }()
	if _, err := gateWrite.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := gateWrite.Close(); err != nil {
		t.Fatal(err)
	}
	if err := RunWorker(root, run.Record.ID, gateRead); err == nil {
		t.Fatal("worker executed a request prepared for another project")
	}
	record, err := loadRunRecord(root, run.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != dispatchStateFailed {
		t.Fatalf("run state = %q, want the mismatched invocation to fail", record.State)
	}
}

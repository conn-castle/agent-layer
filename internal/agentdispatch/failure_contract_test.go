package agentdispatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/dispatchtest"
)

func TestContinueRejectsUnclaimableDisabledAndUnavailableConversations(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	pending := Session{Name: "calm-steady-rectifier", Agent: AgentCodex, State: "pending"}
	mustNoErr(t, persistSession(root, pending))
	err := Continue(ContinueOptions{Root: root, Handle: pending.Name, Prompt: "Continue", Env: []string{}})
	requireDispatchExitCode(t, err, ExitConfig)

	_, disabled := terminalConversationForAsyncTest(t, root)
	disableAgentInDispatchConfig(t, root, AgentCodex)
	err = Continue(ContinueOptions{Root: root, Handle: disabled.Name, Prompt: "Continue", Env: []string{}})
	requireDispatchExitCode(t, err, ExitConfig)

	root = writeDispatchRepo(t, dispatchRepoConfig{})
	_, unavailable := terminalConversationForAsyncTest(t, root)
	err = Continue(ContinueOptions{Root: root, Handle: unavailable.Name, Prompt: "Continue", Env: []string{}, LookPath: func(string) (string, error) { return "", exec.ErrNotFound }})
	requireDispatchExitCode(t, err, ExitUnavailable)
}

func TestWriteOptionsRendersJSONAndPropagatesWriterFailure(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	var text bytes.Buffer
	err := WriteOptions(OptionsRequest{
		Root:     root,
		Env:      []string{},
		Stdout:   &text,
		LookPath: func(string) (string, error) { return "", exec.ErrNotFound },
	})
	if err != nil {
		t.Fatalf("WriteOptions text: %v", err)
	}
	var response OptionsResponse
	if err := json.Unmarshal(text.Bytes(), &response); err != nil {
		t.Fatalf("options output is not JSON: %v: %q", err, text.String())
	}
	if len(response.Agents) != len(targetRegistry()) || response.Agents[0].Available {
		t.Fatalf("options response = %#v", response)
	}
	checkOptionsPricing(t, response.Agents)
	err = WriteOptions(OptionsRequest{Root: root, Env: []string{}, Stdout: failingWriter{}, LookPath: func(string) (string, error) { return "", exec.ErrNotFound }})
	if err == nil {
		t.Fatal("WriteOptions hid a writer error")
	}
}

func TestRunnerFailsLoudlyForProviderAndCaptureFailures(t *testing.T) {
	root := t.TempDir()
	newRun := func(t *testing.T) *dispatchRun {
		t.Helper()
		run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], "fresh")
		if err != nil {
			t.Fatalf("new run: %v", err)
		}
		return run
	}

	preStart := newRun(t)
	_, err := executeProvider(providerCommand{Path: filepath.Join(root, "missing-provider"), Provider: AgentCodex, SessionID: runtimeSessionID}, nil, preStart, root, nil, func(string) error { return nil })
	var start *preStartFailure
	if !errors.As(err, &start) {
		t.Fatalf("start error = %T: %v", err, err)
	}

	failedRun := newRun(t)
	terminationTestDeadline := 3 * providerTerminationGrace
	failedStarted := time.Now()
	_, err = executeProvider(providerCommand{
		Path:      "/bin/sh",
		Args:      []string{"-c", `trap '' TERM;` + dispatchtest.CodexServer + `fail '{"message":"provider refused"}'; while :; do sleep 1; done`},
		Env:       os.Environ(),
		Provider:  AgentCodex,
		SessionID: runtimeSessionID,
	}, nil, failedRun, root, nil, func(string) error { return nil })
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if elapsed := time.Since(failedStarted); elapsed > terminationTestDeadline {
		t.Fatalf("reducer failure waited %s for a SIGTERM-ignoring provider", elapsed)
	}

	publicationRun := newRun(t)
	publicationStarted := time.Now()
	_, err = executeProvider(providerCommand{
		Path: "/bin/sh", Env: os.Environ(), Provider: AgentCodex, SessionID: runtimeSessionID,
	}, nil, publicationRun, root, func(string, ...string) *exec.Cmd {
		current := mustLoadRun(t, root, publicationRun.Record.ID)
		mustNoErr(t, writeRunRecord(publicationRun.Dir, &current))
		return exec.Command("/bin/sh", "-c", `printf '{"method":"error","params":{"error":{"message":"provider refused"}}}\n'; exit 1`) // #nosec G204 -- fixed test-only shell command.
	}, func(string) error { return nil })
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if elapsed := time.Since(publicationStarted); elapsed > terminationTestDeadline {
		t.Fatalf("fenced launch after a concurrent record write waited %s", elapsed)
	}

	if err := replayAnswer(filepath.Join(root, "missing-answer"), io.Discard); err == nil {
		t.Fatal("replayAnswer accepted a missing capture")
	} else {
		requireDispatchExitCode(t, err, ExitTargetFailure)
	}
}

// TestRunnerTreatsCodexErrorEventsAsDiagnostics proves a Codex error event,
// which Codex also emits for stream retries it recovers from, does not end the
// dispatch; the turn outcome or exit decides, and the error explains failures.
func TestRunnerTreatsCodexErrorEventsAsDiagnostics(t *testing.T) {
	const retry = `note error '"error":{"message":"Reconnecting... 2/5 (request timed out)"}'; `
	// Codex sends the large payload before the thread and turn IDs.
	const oversized = `big() { printf '{"method":"%s",%s"params":{"item":{"type":"commandExecution","aggregatedOutput":"' "$1" "${3:-}"
head -c "${4:-17000000}" /dev/zero | tr '\0' x; printf '"},"threadId":"%s","turnId":"%s"}}\n' "$thread" "$2"; }
`
	for _, tc := range []struct {
		name, script, wantErr, wantKind string
	}{
		{"exit after turn started", "exit 1", "codex exited with code 1; `al dispatch` exiting 70", ""},
		{"recovered retry", retry + `answer final; finish`, "", ""},
		{"subagent on its own thread", `main=$thread; thread=child; answer nested; finish; thread=$main; answer final; finish`, "", ""},
		{"refuses requests that need a person", `echo '{"id":7,"method":"item/commandExecution/requestApproval","params":{}}'
IFS= read -r line; case "$line" in *'"code":-32000'*'"id":7'*) ;; *) exit 1 ;; esac
echo '{"id":8,"method":"mcpServer/elicitation/request","params":{}}'
IFS= read -r line; case "$line" in *'"id":8'*'"action":"cancel"'*) ;; *) exit 1 ;; esac
answer final; finish`, "", ""},
		{"oversized item", oversized + `big item/completed turn-1; answer final; finish`, "", ""},
		{"oversized item of another turn", oversized + `big item/completed turn-2`, `codex dispatch did not complete: codex received item/completed for thread "` + runtimeSessionID + `" turn "turn-2" outside the authorized turn`, ""},
		{"oversized request", oversized + `big item/tool/call turn-1 '"id":7,' 16777216`, `codex dispatch did not complete: codex app-server message "item/tool/call" exceeded 16777216 byte limit`, ""},
		{"aborted turn without reason", retry + `note turn/completed '"turn":{"id":"turn-1","status":"interrupted"}'`, `codex dispatch did not complete: Codex turn ended with status "interrupted"`, ""},
		{"latest diagnostic survives empty progress", retry + `note error '"error":{"message":"Reconnecting... 3/5 (connection reset)"}'; note error '"error":{}'; note item/started '"item":{}'; exit 1`, "codex exited with code 1; `al dispatch` exiting 70; last provider error: Reconnecting... 3/5 (connection reset)", ""},
		{"turn failure", retry + `fail '{"message":"quota exhausted"}'`, "codex dispatch did not complete: quota exhausted", ""},
		{"rejected login", retry + `fail '{"message":"signed out","codexErrorInfo":"unauthorized"}'`, "codex dispatch did not complete: signed out", FailureKindAuthRequired},
		{"rejected connection", retry + `fail '{"message":"401","codexErrorInfo":{"httpConnectionFailed":{"httpStatusCode":401}}}'`, "codex dispatch did not complete: 401", FailureKindAuthRequired},
		{"nonzero exit after completed turn", retry + `answer final; finish; exit 1`, "codex exited with code 1; `al dispatch` exiting 70; last provider error: Reconnecting... 2/5 (request timed out)", ""},
		{"exit without terminal event", retry + `exit 1`, "codex exited with code 1; `al dispatch` exiting 70; last provider error: Reconnecting... 2/5 (request timed out)", ""},
		{"clean exit without terminal event", retry, "codex dispatch completed without required terminal result, session ID, and final answer; last provider error: Reconnecting... 2/5 (request timed out)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			result, err := executeProvider(providerCommand{
				Path: "/bin/sh", Args: []string{"-c", dispatchtest.CodexServer + tc.script}, Env: os.Environ(), Provider: AgentCodex,
			}, nil, run, root, nil, func(string) error { return nil })
			require.Equal(t, promptDelivered, mustLoadRun(t, root, run.Record.ID).PromptDelivery)
			if tc.wantErr == "" {
				if err != nil || result.Answer != "final" {
					t.Fatalf("recovered Codex retry = %#v, %v", result, err)
				}
				return
			}
			requireDispatchExitCode(t, err, ExitTargetFailure)
			if err.Error() != tc.wantErr {
				t.Fatalf("error = %q, want %q", err.Error(), tc.wantErr)
			}
			require.Equal(t, tc.wantKind, failureKindFromError(err))
		})
	}
}

func TestProviderDiagnosticPreservesWrappedFailure(t *testing.T) {
	cause := errors.New("provider wait failed")
	err := withProviderDiagnostic(providerWaitError(AgentCodex, cause), "retry notice")
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if !errors.Is(err, cause) {
		t.Fatalf("wrapped wait cause was not preserved: %v", err)
	}
	if want := "wait for codex: provider wait failed; last provider error: retry notice"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

package agentdispatch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/dispatchtest"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedimage"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

func TestMuseReducerUsesLinkedRootTerminal(t *testing.T) {
	stream := []byte(`{"schema_version":1,"stream":{"kind":"session","id":"df759fc5-335d-4614-82c7-2322557d7817"},"payload_type":"session.run.linked","payload":{"kind":"session_run_linked","command_id":"6f12c390-27e9-4bed-b06e-e2cc6783d727","run_stream":{"kind":"run","id":"6f12c390-27e9-4bed-b06e-e2cc6783d727"}}}
{"schema_version":1,"stream":{"kind":"session","id":"df759fc5-335d-4614-82c7-2322557d7817"},"payload_type":"mcp.startup.task_handle","payload":{"kind":"mcp_startup_task_handle"}}
{"schema_version":1,"stream":{"kind":"session","id":"df759fc5-335d-4614-82c7-2322557d7817"},"payload_type":"task.lifecycle.failed","payload":{"kind":"task_lifecycle","command_id":"6f12c390-27e9-4bed-b06e-e2cc6783d727","run_stream":{"kind":"run","id":"6f12c390-27e9-4bed-b06e-e2cc6783d727"}}}
{"schema_version":1,"stream":{"kind":"session","id":"df759fc5-335d-4614-82c7-2322557d7817"},"payload_type":"run.terminal.completed","payload":{"kind":"run_terminal","command_id":"6f12c390-27e9-4bed-b06e-e2cc6783d727","run_stream":{"kind":"run","id":"6f12c390-27e9-4bed-b06e-e2cc6783d727"},"terminal":"completed","text":"done"}}
`)
	var events []providerEvent
	err := readStructuredEventsWithLineage(bytes.NewReader(stream), io.Discard, AgentMuse, "df759fc5-335d-4614-82c7-2322557d7817", false, func(event providerEvent) error { events = append(events, event); return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[len(events)-1].Kind != eventComplete {
		t.Fatalf("events = %#v", events)
	}
	found := false
	for _, event := range events {
		if event.Kind == eventAnswer && event.Answer == "done" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing final answer: %#v", events)
	}
}

func TestMuseReducerReportsRootTerminalFailureReason(t *testing.T) {
	stream := []byte(`{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"session.run.linked","payload":{"kind":"session_run_linked","command_id":"root","run_stream":{"kind":"run","id":"root"}}}
{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"run.terminal.failed","payload":{"kind":"run_terminal","command_id":"root","run_stream":{"kind":"run","id":"root"},"terminal":"failed","text":"","reason":"required MCP startup failed"}}
`)
	var events []providerEvent
	err := readStructuredEventsWithLineage(bytes.NewReader(stream), io.Discard, AgentMuse, "session", false, func(event providerEvent) error { events = append(events, event); return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := events[len(events)-1]; got.Kind != eventFailure || got.Reason != "required MCP startup failed" {
		t.Fatalf("terminal event = %#v", got)
	}
}

func TestMuseApprovalObserverFailsOnlyOnPendingApproval(t *testing.T) {
	clientToServerReader, clientToServerWriter := io.Pipe()
	serverToClientReader, serverToClientWriter := io.Pipe()
	serverErr := make(chan error, 1)
	go func() {
		decoder := json.NewDecoder(clientToServerReader)
		encoder := json.NewEncoder(serverToClientWriter)
		var request map[string]any
		if err := decoder.Decode(&request); err != nil {
			serverErr <- err
			return
		}
		if err := encoder.Encode(map[string]any{
			jsonRPCKey: jsonRPCVersion, "id": 1,
			"result": map[string]any{"schema": map[string]any{"version": 1}},
		}); err != nil {
			serverErr <- err
			return
		}
		if err := decoder.Decode(&request); err != nil {
			serverErr <- err
			return
		}
		if request[jsonMethodKey] != "initialized" {
			serverErr <- io.ErrUnexpectedEOF
			return
		}
		if err := decoder.Decode(&request); err != nil {
			serverErr <- err
			return
		}
		// Ordinary status commentary is not a human block and must not affect
		// classification. The authoritative pull result below is what matters.
		if err := encoder.Encode(map[string]any{
			jsonRPCKey: jsonRPCVersion, jsonMethodKey: "session/statusChanged",
			jsonParamsKey: map[string]any{jsonSessionIDCamelKey: runtimeSessionID, "status": "running"},
		}); err != nil {
			serverErr <- err
			return
		}
		serverErr <- encoder.Encode(map[string]any{
			jsonRPCKey: jsonRPCVersion, "id": 2,
			"result": map[string]any{
				"approvals":  []map[string]any{{"approvalId": "approval-1", "toolName": "bash"}},
				"userInputs": []any{},
			},
		})
	}()

	err := observeMuseApprovals(context.Background(), clientToServerWriter, serverToClientReader, runtimeSessionID, dispatchModeFresh, func(error) {})
	if err == nil || !strings.Contains(err.Error(), "waiting for human approval approval-1 for tool bash") {
		t.Fatalf("observer error = %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("fake MSP server: %v", err)
	}
}

func TestMusePendingApprovalTerminatesDispatchWithProof(t *testing.T) {
	root := t.TempDir()
	providerPath := filepath.Join(root, "fake-muse")
	script := `#!/bin/sh
if [ "$1" = "serve" ]; then
  IFS= read -r initialize
  printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"schema":{"version":1}}}'
  IFS= read -r initialized
  IFS= read -r pending
  printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"approvals":[{"approvalId":"approval-1","toolName":"bash"}],"userInputs":[]}}'
  exit 0
fi
printf '%s\n' '{"schema_version":1,"stream":{"kind":"session","id":"11111111-1111-4111-8111-111111111111"},"payload_type":"session.run.linked","payload":{"kind":"session_run_linked","command_id":"root","run_stream":{"kind":"run","id":"root"}}}'
while :; do sleep 1; done
`
	writeExecutable(t, providerPath, script)
	run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	_, err = executeProvider(providerCommand{
		Path:                 providerPath,
		Args:                 []string{execSubcommand},
		Env:                  os.Environ(),
		Provider:             AgentMuse,
		SessionID:            runtimeSessionID,
		ObserveMuseApprovals: true,
	}, nil, run, root, nil, func(string) error { return nil })
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if !strings.Contains(err.Error(), "waiting for human approval approval-1 for tool bash") {
		t.Fatalf("dispatch error = %v", err)
	}
	if !ownedprocess.GroupDead(run.Record.ProcessGroupID) {
		t.Fatalf("provider process group %d remained live after approval failure", run.Record.ProcessGroupID)
	}
}

func TestMuseServeDispatch(t *testing.T) {
	t.Parallel()
	const (
		oversized = `printf '{"jsonrpc":"2.0","method":"item/completed","params":{"item":{"kind":"toolCall","itemId":"t","turnId":"%s","output":"' "$turn"
head -c 17000000 /dev/zero | tr '\0' x; printf '"},"sessionId":"%s"}}\n' "$session"; `
		workflow = `item started workflow w; answer waiting; finish; `
		long     = `long() { item completed agentMessage a ",\"text\":\"fi\",\"truncated\":true$1"; finish; }
page() { receive; case "$line" in *'"itemId":"a"'*'"offsetBytes":'"$1,"*) ;; *) exit 3 ;; esac
reply "\"result\":{\"content\":\"$2\",\"byteLen\":5,\"eof\":$3}"; }
`
		lose   = `note session/viewHealthChanged '"health":"unavailable"'; `
		logged = `said() { record run assistant_message_committed ',"message_id":"a","text":"'"$1"'"'; }
over() { record run terminal ',"terminal":"completed"'; }
`
		approval = `{"payload_type":"approval_wait.effect.started","payload":{"record":{"pending_action_id":"logged","tool_name":"bash"}}}`
	)
	for _, tc := range []struct {
		name, mode, opened, script string
		wantAnswer, wantErr        string
		wantKind                   string
	}{
		{name: "start", script: `answer final; finish`},
		{name: "resume leaves earlier requests and turns alone", mode: dispatchModeResume, opened: `,"pendingRequests":[{"approvalId":"old"},{"userInputId":"question"}]`,
			script: `mine=$turn; turn=earlier; fail '{"message":"stale"}'; turn=$mine
note approval/requested '"approvalId":"old","toolName":"bash"'; note userInput/requested '"userInputId":"question"'; answer final; finish`},
		{name: "subagent on its own session", script: `main=$session; session=child; answer nested; fail '{}'; session=$main; answer final; finish`},
		{name: "progress before the answer", script: `answer progress; item started toolCall t; item completed toolCall t; answer final; finish`},
		{name: "approval notification", script: `note approval/requested '"approvalId":"new","toolName":"write"'; sleep 30`, wantErr: "waiting for human approval new for tool write"},
		{name: "subagent approval request", script: `echo '{"jsonrpc":"2.0","id":9,"method":"approval/request","params":{"sessionId":"child","approvalId":"new","toolName":"bash"}}'; sleep 30`, wantErr: "waiting for human approval new for tool bash"},
		{name: "question for the user", script: `note userInput/requested '"userInputId":"question"'; sleep 30`, wantErr: "waiting for human input question"},
		{name: "rejected login", script: `fail '{"kind":"authRequired","message":"signed out"}'; sleep 30`, wantErr: "signed out", wantKind: FailureKindAuthRequired},
		{name: "oversized item", script: oversized + `answer final; finish`},
		{name: "background workflow", script: workflow + `item completed workflow w; begin second; answer final; finish`},
		{name: "background turn fails", script: workflow + `begin second; fail '{"message":"workflow failed"}'`, wantErr: "workflow failed"},
		{name: "no answer", script: `finish`, wantErr: "muse completed without a final answer"},
		{name: "exit before the turn ends", script: `answer partial; exit 1`, wantErr: "muse exited with code 1"},
		{name: "long answer", script: long + `long ',"outputRef":{"id":"ref"}'; page 0 fi€ false; page 5 nal true`, wantAnswer: "fi€nal"},
		{name: "long answer only in the log", script: long + logged + `said fi€nal; long`, wantAnswer: "fi€nal"},
		{name: "long answer missing from the log", script: long + `long`, wantErr: "does not have the full answer"},
		{name: "view lost during the turn", script: logged + `answer stale; record run started; said final; over; ` + lose},
		{name: "view lost with background work", script: logged + `record run started; record task proposed ',"task_id":"w","task_kind":"workflow.run.native"'; said waiting; over; ` + lose +
			`sleep 1; record task completed ',"task_id":"w"'; turn=second; record run started; said final; printf '{"payload' >> "$0.log"; sleep 1; printf '_type":"other"}\n' >> "$0.log"; over`},
		{name: "view lost before the prompt", mode: dispatchModeResume, opened: `,"history":{"noneReason":"projectionUnavailable"}`, script: logged + `record run started; said final; over`},
		{name: "view lost and background turn fails", script: logged + `record run started; record task proposed ',"task_id":"t","task_kind":"tool.bash"'; said waiting; over; ` + lose +
			`sleep 1; record task completed ',"task_id":"t"'; turn=second; record run started; said partial; record run run_fatal_error_classified ',"error_class":"auth_required"'
record run terminal ',"terminal":"failed","reason":"signed out"'; sleep 30`, wantErr: "signed out", wantKind: FailureKindAuthRequired},
		{name: "view lost and approval needed", script: `record run started; ` + lose + `echo '` + approval + `' >> "$0.log"; sleep 30`, wantErr: "waiting for human approval logged for tool bash"},
		{name: "view lost and turn not in the log", script: lose + `sleep 30`, wantErr: errMuseViewLost.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			mode := cmp.Or(tc.mode, dispatchModeFresh)
			run := newSkillTestRun(t, root, AgentMuse, mode)
			log := filepath.Join(root, "calls")
			provider := filepath.Join(root, "fake-muse")
			mustNoErr(t, os.WriteFile(provider+".log", []byte(approval+"\n"), 0o600)) // from an earlier turn
			writeExecutable(t, provider, "#!/bin/sh\nopened='"+tc.opened+"'"+dispatchtest.MuseServer+tc.script+"\ncat >/dev/null")
			result, err := executeProvider(providerCommand{
				Path: provider, Env: append(os.Environ(), "AL_TEST_LOG="+log),
				Provider: AgentMuse, UseMSP: true, SessionID: runtimeSessionID, RunMode: mode,
				MuseWorkspace: "/workspace", MuseApprovalMode: "promptUnmatched", Model: "test-model", Effort: "high",
			}, []byte("prompt"), run, root, nil, func(string) error { return nil })
			record := mustLoadRun(t, root, run.Record.ID)
			require.Equal(t, promptDelivered, record.PromptDelivery)
			if tc.wantErr != "" {
				requireDispatchExitCode(t, err, ExitTargetFailure)
				require.ErrorContains(t, err, tc.wantErr)
				require.Equal(t, tc.wantKind, failureKindFromError(err))
				require.True(t, ownedprocess.GroupDead(run.Record.ProcessGroupID))
				return
			}
			mustNoErr(t, err)
			require.Equal(t, cmp.Or(tc.wantAnswer, "final"), result.Answer)
			calls := []string{`"approvalMode":"promptUnmatched",`, `"modelId":"test-model"`, `"workspaceRoot":"/workspace"`, `"reasoningEffort":"high"`}
			if mode == dispatchModeResume {
				calls = []string{`"method":"session/resume"`, `"mode":"promptUnmatched"`, `"model":{"modelId":"test-model"}`, `"reasoningEffort":"high"`}
			}
			for _, call := range calls {
				assertFileContains(t, log, call)
			}
			// The last turn is the one that recovery looks for.
			require.NotEmpty(t, record.MuseRootID)
			cursor, turns, background := "cursor-"+record.MuseRootID, 1, strings.Contains(tc.name, "background")
			if background {
				turns = 2
				require.Equal(t, "second", record.MuseRootID)
			}
			if tc.name == "view lost with background work" || tc.name == "view lost before the prompt" {
				cursor = "" // Only the log has the last turn, and it has no cursors.
			}
			require.Equal(t, []string{cursor, "7"}, []string{record.MuseRootCursor, record.MuseRootSequence})
			require.Equal(t, background, fileContains(run.Record.EventsPath, museWaitingForBackground))
			events, err := os.ReadFile(run.Record.EventsPath)
			mustNoErr(t, err)
			require.Equal(t, turns, strings.Count(string(events), `"Activity":"turn/started"`))
		})
	}
}

// Muse limits the JSON line that carries the prompt to 10 MiB.
func TestMusePromptLength(t *testing.T) {
	t.Run("sends 2 MiB of a character that HTML escapes", func(t *testing.T) {
		const replies = `{"id":1,"result":{"schema":{"version":1}}}
{"id":2,"result":{"session":{"sessionId":"t"}}}
{"id":3,"result":{"status":"accepted","turnId":"u"}}
{"method":"item/completed","params":{"item":{"kind":"agentMessage","turnId":"u","text":"final"}}}
{"method":"turn/completed","params":{"turnId":"u","terminal":"completed"}}
`
		root := t.TempDir()
		run, _ := newWaitTestRun(t, root)
		prompt := bytes.Repeat([]byte("&"), 2<<20)
		var sent bytes.Buffer
		mustNoErr(t, runMuseDispatch(nopCloseWriter{&sent}, strings.NewReader(replies), io.Discard, providerCommand{SessionID: "t"}, prompt, root, run, func(providerEvent) error { return nil }, &atomic.Bool{}))
		require.True(t, bytes.Contains(sent.Bytes(), prompt))
	})
	t.Run("refuses a longer line without stopping the run", func(t *testing.T) {
		root, bin, _ := claudeAuthFailureRepo(t)
		writeDispatchProviderStub(t, bin, AgentMuse, dispatchtest.MuseServer+`item started toolCall t; answer waiting; finish; exec sleep 60`)
		launch, wait := trackWorktreeDispatchWorkers(t)
		started := mustStart(t, StartOptions{Root: root, Agent: AgentMuse, Prompt: "first", launchWorker: launch})
		events := filepath.Join(filepathForRun(root, started.InvocationID), "provider.events")
		require.Eventually(t, func() bool { return fileContains(events, museWaitingForBackground) }, 15*time.Second, 10*time.Millisecond)
		prompt := strings.Repeat(`"`, 6<<20) // JSON needs two bytes for each.
		_, err := SteerInvocation(SteerOptions{ID: started.Handle, ContinueOptions: ContinueOptions{Root: root, WorkDir: root, Prompt: prompt, launchWorker: launch}})
		requireDispatchExitCode(t, err, ExitUsage)
		require.ErrorContains(t, err, errMuseInputTooLong.Error())
		require.Equal(t, dispatchStateRunning, mustLoadRun(t, root, started.InvocationID).State)
		mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: started.InvocationID, Stdout: io.Discard}))
		wait()
	})
}

func TestMuseObserverHandlesStartupAndHumanInput(t *testing.T) {
	t.Parallel()
	const initReply = `{"jsonrpc":"2.0","id":1,"result":{"schema":{"version":1}}}` + "\n"
	for _, test := range []struct{ name, mode, replies, want string }{
		{"fresh session not created yet", dispatchModeFresh, `{"jsonrpc":"2.0","id":2,"error":{"code":-32020,"message":"session not found","data":{"kind":"sessionNotFound"}}}
{"jsonrpc":"2.0","id":3,"result":{"approvals":[{"approvalId":"waiting","toolName":"bash"}],"userInputs":[]}}
`, "waiting for human approval waiting for tool bash"},
		{"resume session not found at baseline", dispatchModeResume, `{"jsonrpc":"2.0","id":2,"error":{"code":-32020,"message":"session not found","data":{"kind":"sessionNotFound"}}}
{"jsonrpc":"2.0","id":3,"result":{"approvals":[{"approvalId":"waiting","toolName":"bash"}],"userInputs":[]}}
`, "waiting for human approval waiting for tool bash"},
		{"pending user input", dispatchModeFresh, `{"jsonrpc":"2.0","id":2,"result":{"approvals":[],"userInputs":[{"userInputId":"question"}]}}
{"jsonrpc":"2.0","id":3,"result":{"approvals":[{"approvalId":"waiting","toolName":"bash"}],"userInputs":[]}}
`, "waiting for human approval waiting for tool bash"},
		{"pushed user input leaves native auto-resolution authoritative", dispatchModeFresh, `{"jsonrpc":"2.0","id":99,"method":"userInput/request","params":{}}
{"jsonrpc":"2.0","id":2,"result":{"approvals":[{"approvalId":"waiting","toolName":"bash"}],"userInputs":[]}}
`, "waiting for human approval waiting for tool bash"},
		{"invalid response", dispatchModeFresh, `{"jsonrpc":"2.0","id":2,"result":{}}
`, "omitted approvals or userInputs"},
		{"invalid resume baseline", dispatchModeResume, `{"jsonrpc":"2.0","id":2,"result":{}}
`, "pending approvals baseline: muse pending-request response omitted approvals or userInputs"},
		{"session disappeared", dispatchModeFresh, `{"jsonrpc":"2.0","id":2,"result":{"approvals":[],"userInputs":[]}}
{"jsonrpc":"2.0","id":3,"error":{"code":-32020,"message":"session not found","data":{"kind":"sessionNotFound"}}}
`, "MSP error -32020"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var requests bytes.Buffer
			err := observeMuseApprovals(context.Background(), &requests, strings.NewReader(initReply+test.replies), runtimeSessionID, test.mode, func(error) {})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %s", err, test.want)
			}
		})
	}
}

func TestMuseResumeIgnoresOnlyBaselinePendingRequests(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		postPending string
		execBody    string
		wantFailure string
	}{
		{
			name:        "stale approval and user input are ignored",
			postPending: `{"approvals":[{"approvalId":"stale-approval","toolName":"bash"}],"userInputs":[{"userInputId":"stale-input"}]}`,
			execBody: `sleep 0.6
printf '%s\n' '{"schema_version":1,"stream":{"kind":"session","id":"11111111-1111-4111-8111-111111111111"},"payload_type":"run.terminal.completed","payload":{"kind":"run_terminal","command_id":"root","run_stream":{"kind":"run","id":"root"},"terminal":"completed","text":"done"}}'`,
		},
		{
			name:        "new approval fails",
			postPending: `{"approvals":[{"approvalId":"stale-approval","toolName":"bash"},{"approvalId":"fresh-approval","toolName":"write"}],"userInputs":[{"userInputId":"stale-input"}]}`,
			execBody:    `while :; do sleep 1; done`,
			wantFailure: "waiting for human approval fresh-approval for tool write",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			providerPath := filepath.Join(root, "fake-muse")
			script := `#!/bin/sh
if [ "$1" = "serve" ]; then
  IFS= read -r initialize
  printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"schema":{"version":1}}}'
  IFS= read -r initialized
  IFS= read -r baseline
  : > "$BASELINE_MARKER"
  printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"approvals":[{"approvalId":"stale-approval","toolName":"bash"}],"userInputs":[{"userInputId":"stale-input"}]}}'
  IFS= read -r pending
  printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":POST_PENDING}'
  while IFS= read -r pending; do
    printf '%s\n' '{"jsonrpc":"2.0","id":4,"result":POST_PENDING}'
  done
  exit 0
fi
if ! [ -f "$BASELINE_MARKER" ]; then
  exit 42
fi
printf '%s\n' '{"schema_version":1,"stream":{"kind":"session","id":"11111111-1111-4111-8111-111111111111"},"payload_type":"session.run.linked","payload":{"kind":"session_run_linked","command_id":"root","run_stream":{"kind":"run","id":"root"}}}'
EXEC_BODY
`
			script = strings.ReplaceAll(script, "POST_PENDING", test.postPending)
			script = strings.ReplaceAll(script, "EXEC_BODY", test.execBody)
			writeExecutable(t, providerPath, script)
			run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeResume)
			if err != nil {
				t.Fatal(err)
			}
			result, err := executeProvider(providerCommand{
				Path:                 providerPath,
				Args:                 []string{execSubcommand},
				Env:                  append(os.Environ(), "BASELINE_MARKER="+filepath.Join(root, "baseline-ready")),
				Provider:             AgentMuse,
				SessionID:            runtimeSessionID,
				RunMode:              dispatchModeResume,
				MuseBaseline:         &museRecoveryBaseline{SessionID: runtimeSessionID, ViewCursor: "baseline"},
				ObserveMuseApprovals: true,
			}, nil, run, root, nil, func(string) error { return nil })
			if test.wantFailure == "" {
				if err != nil {
					t.Fatalf("resume failed on baseline requests: %v", err)
				}
				if !result.Complete || !result.AnswerSeen {
					t.Fatalf("result = %#v", result)
				}
				return
			}
			requireDispatchExitCode(t, err, ExitTargetFailure)
			if !strings.Contains(err.Error(), test.wantFailure) {
				t.Fatalf("dispatch error = %v, want %q", err, test.wantFailure)
			}
		})
	}
}

func TestMuseApprovalPollingPacesFromCompletedResponse(t *testing.T) {
	clientToServerReader, clientToServerWriter := io.Pipe()
	serverToClientReader, serverToClientWriter := io.Pipe()
	serverErr := make(chan error, 1)
	go func() {
		decoder := json.NewDecoder(clientToServerReader)
		encoder := json.NewEncoder(serverToClientWriter)
		var request map[string]any
		for range 3 {
			if err := decoder.Decode(&request); err != nil {
				serverErr <- err
				return
			}
			if request[jsonMethodKey] == "initialize" {
				if err := encoder.Encode(map[string]any{jsonRPCKey: jsonRPCVersion, "id": 1, "result": map[string]any{"schema": map[string]any{"version": 1}}}); err != nil {
					serverErr <- err
					return
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
		if err := encoder.Encode(map[string]any{jsonRPCKey: jsonRPCVersion, "id": 2, "result": map[string]any{"approvals": []any{}, "userInputs": []any{}}}); err != nil {
			serverErr <- err
			return
		}
		responseCompleted := time.Now()
		if err := decoder.Decode(&request); err != nil {
			serverErr <- err
			return
		}
		if elapsed := time.Since(responseCompleted); elapsed < 400*time.Millisecond {
			serverErr <- fmt.Errorf("next poll arrived %s after response, want at least 400ms", elapsed)
			return
		}
		serverErr <- encoder.Encode(map[string]any{jsonRPCKey: jsonRPCVersion, "id": 3, "result": map[string]any{"approvals": []map[string]any{{"approvalId": "fresh", "toolName": "bash"}}, "userInputs": []any{}}})
	}()

	err := observeMuseApprovals(context.Background(), clientToServerWriter, serverToClientReader, runtimeSessionID, dispatchModeResume, func(error) {})
	if err == nil || !strings.Contains(err.Error(), "fresh") {
		t.Fatalf("observer error = %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestMuseApprovalPollDelayBounds(t *testing.T) {
	for _, test := range []struct {
		latency time.Duration
		want    time.Duration
	}{
		{0, 250 * time.Millisecond},
		{20 * time.Millisecond, 250 * time.Millisecond},
		{30 * time.Millisecond, 300 * time.Millisecond},
		{600 * time.Millisecond, 5 * time.Second},
	} {
		if got := museApprovalPollDelay(test.latency); got != test.want {
			t.Errorf("museApprovalPollDelay(%s) = %s, want %s", test.latency, got, test.want)
		}
	}
}

func TestMuseDispatchCreatesHerdrBoundary(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	project.Config.Approvals.Mode = config.ApprovalModeYOLO
	run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := lookupTarget(AgentMuse)
	err = executeDispatch(dispatchExecution{Root: root, Project: project, Target: target, Version: supportedProviderVersions[AgentMuse], Mode: dispatchModeFresh, Run: run, Session: session, Prompt: []byte("private prompt"), Stdout: io.Discard, Stderr: io.Discard, NewCommand: func(string, ...string) *exec.Cmd {
		return exec.Command(filepath.Join(root, "missing-provider"))
	}})
	if err == nil {
		t.Fatal("expected pre-start failure")
	}
	entries, err := os.ReadDir(run.Dir)
	if err != nil {
		t.Fatal(err)
	}
	foundBoundary := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "herdr-dispatch-boundary-") {
			foundBoundary = true
		}
	}
	if !foundBoundary {
		t.Fatal("dispatch worker did not create a HerdR ancestry boundary before starting the provider")
	}
}

func TestMuseObserverReadinessTimeout(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	providerPath := filepath.Join(root, "fake-muse-silent")
	// The observer host starts but never answers the initialize handshake.
	writeExecutable(t, providerPath, "#!/bin/sh\nsleep 30\n")
	started := time.Now()
	_, err := startMuseApprovalObserver(providerCommand{
		Path:                 providerPath,
		Provider:             AgentMuse,
		SessionID:            runtimeSessionID,
		ObserveMuseApprovals: true,
	}, root, 200*time.Millisecond)
	elapsed := time.Since(started)
	if err == nil || !strings.Contains(err.Error(), "did not complete initialization") {
		t.Fatalf("observer error = %v, want readiness timeout", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("readiness timeout took %s", elapsed)
	}
}

// Fixture captured from native Muse 1.4.0 with a loopback model endpoint. A
// workflow returning a constant causes two root turns in one exec invocation.
func TestMuseBackgroundWorkflowStream(t *testing.T) {
	raw, err := os.ReadFile("testdata/muse/v1.4.0-background-workflow.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	const session = "01a0e83a-6b1e-7142-bb6f-f4cd1316399d"
	for _, test := range []struct {
		name        string
		stream      string
		wantFailure string
	}{
		{"workflow answer", string(raw), ""},
		{"empty invocation", strings.Join(lines[:3], "\n"), "without a final answer"},
		{"empty invocation with malformed trailing line", strings.Join(lines[:3], "\n") + "\n{", "without a final answer"},
		{"unannounced second run", strings.Join(append(append([]string{}, lines[:3]...), lines[4:]...), "\n"), "without a background continuation"},
		{"foreign client", strings.Replace(string(raw), `"client_id":"muse-runtime-background-terminal"`, `"client_id":"other-client"`, 1), "without a background continuation"},
		{"mismatched continuation command", strings.Replace(string(raw), `"command_kind":"turn.submit"`, `"command_kind":"other"`, 2), "without a background continuation"},
		{"overlapping root", strings.Join(append(append([]string{}, lines[:2]...), lines[3:]...), "\n"), "without a background continuation"},
		{"duplicate terminal", strings.Join(append(append([]string{}, lines[:3]...), lines[2]), "\n"), "multiple root terminal"},
		{"background failed", strings.Join(lines[:5], "\n") + "\n" + strings.ReplaceAll(strings.ReplaceAll(lines[5], "completed", "failed"), `"reason":null`, `"reason":"workflow failed"`), "workflow failed"},
		{"wrong session ID", strings.Join(lines[:3], "\n") + "\n" + strings.ReplaceAll(strings.Join(lines[3:], "\n"), session, "other-session"), "different provider session ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var answer string
			complete := false
			err := readStructuredEventsWithLineage(strings.NewReader(test.stream), io.Discard, AgentMuse, session, false, func(event providerEvent) error {
				if event.Kind == eventFailure {
					return fmt.Errorf("%s", event.Reason)
				}
				if event.Kind == eventAnswer {
					answer = event.Answer
				}
				if event.Kind == eventComplete {
					complete = true
				}
				return nil
			}, nil)
			if test.wantFailure != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantFailure) || complete || answer != "" {
					t.Fatalf("error = %v, complete = %v, answer = %q", err, complete, answer)
				}
			} else if err != nil || !complete || answer != "Fixture complete" {
				t.Fatalf("error = %v, complete = %v, answer = %q", err, complete, answer)
			}
		})
	}
}

func TestMuseDispatchWaitsForBackgroundWorkflow(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fixture, err := filepath.Abs("testdata/muse/v1.4.0-background-workflow.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	providerPath := filepath.Join(root, "fake-muse")
	// A workflow may take longer than the five-second post-terminal shutdown
	// grace. Its empty submitting turn must neither fail nor start that timer.
	script := "#!/bin/sh\nsed -n '1,3p' \"$1\"\nsleep 6\nsed -n '4,6p' \"$1\"\n"
	writeExecutable(t, providerPath, script)
	run, err := newDispatchRun(root, AgentMuse, "1.4.0", dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	result, err := executeProvider(providerCommand{
		Path: providerPath, Args: []string{fixture}, Env: os.Environ(), Provider: AgentMuse,
		SessionID: "01a0e83a-6b1e-7142-bb6f-f4cd1316399d",
	}, nil, run, root, nil, func(string) error { return nil })
	if err != nil || !result.Complete || result.Answer != "Fixture complete" {
		t.Fatalf("result = %#v, error = %v", result, err)
	}
}

func TestMuseLocalConfigDirAppliesToDispatchAndHostFork(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project, on := loadApprovalsTestProject(t, root), true
	project.Config.Agents.Muse.LocalConfigDir = &on
	target, _ := lookupTarget(AgentMuse)
	run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := buildProviderCommand(target, project, nil, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
	if err != nil || !slices.Contains(cmd.Env, "MUSE_SESSIONS_DIR="+filepath.Join(root, ".muse-data", "muse", "sessions")) {
		t.Fatalf("build muse command: env=%q err=%v", cmd.Env, err)
	}
	if err := os.RemoveAll(filepath.Join(root, ".muse-data")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".muse-data"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	forkRun, _ := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFork)
	if _, err = runForkHost(dispatchExecution{Root: root, WorkDir: root, Project: project, Target: target, Run: forkRun, Stderr: io.Discard}, &forkSource{Handle: "src", SessionID: runtimeSessionID}, isolatedimage.Image{}); err == nil || !strings.Contains(err.Error(), "prepare repo-local Muse data directory") {
		t.Fatalf("host fork error = %v", err)
	}
}

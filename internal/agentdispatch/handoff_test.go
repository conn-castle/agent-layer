package agentdispatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/dispatchtest"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// Exercise the published worker and public wait/continue boundary, including
// failure before a final result. A reducer-only test cannot prove resumability.
func TestAntigravityHandoffRetainsConversation(t *testing.T) {
	const id = "22222222-2222-4222-8222-222222222222"
	acpFailScript := func(promptAction string) string {
		return `while IFS= read -r line; do
  if [ -n "${AL_TEST_LOG:-}" ]; then printf 'ACP=%s\n' "$line" >> "$AL_TEST_LOG"; fi
  id="$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')"
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"` + id + `"}}\n' "$id" ;;
    *'"method":"session/set_model"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    *'"method":"session/prompt"'*) ` + promptAction + ` ;;
  esac
done`
	}
	const chunk = `printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + id + `","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial"}}}}\n'; `
	for _, tc := range []struct {
		name, script, reason, delivery string
	}{
		{"init then exit", acpFailScript("exit 1"), "ACP stdout closed", "unknown"},
		{"failed result identity", acpFailScript(`printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"handoff failed"}}\n' "$id"; exit 1`), "handoff failed", "unknown"},
		{"abnormal stop reason", acpFailScript(`printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"max_tokens"}}\n' "$id"`), "abnormal stop reason", "unknown"},
		{"partial answer then exit", acpFailScript(chunk + "exit 1"), "ACP stdout closed", "delivered"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			binDir := t.TempDir()
			writeDispatchStub(t, binDir, "agy", tc.script)
			t.Setenv("PATH", testPath(binDir))
			t.Setenv("AL_TEST_LOG", filepath.Join(root, "provider-args"))
			var worker capturedWorker
			launcher := captureWorker(t, &worker)
			response := mustStart(t, StartOptions{
				Root: root, WorkDir: root, Agent: AgentAntigravity, Prompt: "handoff",
				Env: os.Environ(), LookPath: mockLookPath(binDir), launchWorker: launcher,
				VersionLookup: supportedVersionsLookup,
			})
			session := mustLoadSession(t, root, response.Handle)
			if err := RunWorker(root, session.RunID, worker.gate, "dev"); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("worker failure = %v, want %q", err, tc.reason)
			}
			var out bytes.Buffer
			requireDispatchExitCode(t, Wait(WaitRequest{Root: root, ID: session.Name, Stdout: &out}), ExitTargetFailure)
			if err := json.Unmarshal(out.Bytes(), &response); err != nil || response.State != dispatchStateFailed || response.ResultPath != "" || response.PromptDelivery != tc.delivery {
				t.Fatalf("failed handoff published a result or wrong delivery: %s, %v", out.String(), err)
			}
			session, err := loadSession(root, session.Name)
			if err != nil || session.ProviderSessionID != id || session.ActiveRunID != "" {
				t.Fatalf("lost conversation after failure: %#v, %v", session, err)
			}
			// Continuation must send the captured identity via ACP session/resume, not
			// merely keep the same Agent Layer handle around a fresh conversation.
			writeDispatchStub(t, binDir, "agy", antigravityStructuredOK)
			t.Setenv("AL_TEST_AGY_ANSWER", "continued")
			if err := Continue(ContinueOptions{
				Root: root, WorkDir: root, Handle: session.Name, Prompt: "continue", Env: os.Environ(),
				LookPath: mockLookPath(binDir), launchWorker: launcher,
				VersionLookup: supportedVersionsLookup,
			}); err != nil {
				t.Fatal(err)
			}
			session = mustLoadSession(t, root, session.Name)
			if err := RunWorker(root, session.RunID, worker.gate, "dev"); err != nil {
				t.Fatal(err)
			}
			assertFileHasACPSessionResume(t, filepath.Join(root, "provider-args"), id)
			response = mustWait(t, WaitRequest{Root: root, ID: session.Name})
			if response.State != dispatchStateCompleted {
				t.Fatalf("continued handoff = %#v", response)
			}
			if answer := readTestFile(t, response.ResultPath); answer != "continued" {
				t.Fatalf("continued answer = %q", answer)
			}
		})
	}
}

func TestContinueWithoutIdentityRequiresProvenSafeRetry(t *testing.T) {
	t.Parallel()
	for _, recovery := range []string{recoveryAcceptanceUnknown, recoveryResumeRequired, recoveryRetrySafe} {
		t.Run(recovery, func(t *testing.T) {
			t.Parallel()
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			run, session := newWaitTestRun(t, root)
			session.ProviderSessionID = ""
			session.OriginWorkspaceRoot = root
			session.State = sessionStatePending
			mustNoErr(t, persistSession(root, session))
			run.Record.State = dispatchStateFailed
			run.Record.RecoveryState = recovery
			now := time.Now().UTC()
			run.Record.CompletedAt = &now
			mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
			if err := releaseConversation(root, run.Record); err != nil {
				t.Fatal(err)
			}
			// An inactive mapping alone cannot establish that the worker stopped.
			requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &session.Name}), ExitUnavailable)
			_, confirmErr := persistConfirmedTermination(run.Dir, nil)
			mustNoErr(t, confirmErr)
			launched := false
			err := Continue(ContinueOptions{
				Root: root, WorkDir: root, Handle: session.Name, Prompt: "retry", Env: []string{}, LookPath: alwaysFound,
				VersionLookup: supportedVersionsLookup,
				launchWorker: func(string, string, string) (launchedWorker, error) {
					launched = true
					return launchedWorker{}, fmt.Errorf("test launcher reached")
				},
			})
			if recovery == recoveryRetrySafe {
				if !launched {
					t.Fatalf("safe retry rejected: %v", err)
				}
			} else {
				requireDispatchExitCode(t, err, ExitContinuationAcceptanceUnknown)
				if launched || !strings.Contains(err.Error(), "no provider session ID") {
					t.Fatalf("unsafe continuation: launched=%t, err=%v", launched, err)
				}
				current, err := loadSession(root, session.Name)
				if err != nil || current.RunID != run.Record.ID {
					t.Fatalf("rejected continuation changed current invocation: %#v, %v", current, err)
				}
			}
		})
	}
}

func TestRunnerBoundsHandoffAndCleansDescendants(t *testing.T) {
	t.Parallel()
	const session = `printf '{"type":"thread.started","thread_id":"` + runtimeSessionID + `"}\n'; `
	const gate = `while [ ! -f "$PERSIST_GATE" ]; do sleep 0.01; done; `
	const answer = session + `printf '{"type":"agent_message","message":"final"}\n{"type":"turn.completed"}\n'; `
	for _, tc := range []struct {
		name, script string
		wantFailure  bool
		persistDelay time.Duration
	}{
		{"exit after turn started", session + `printf '{"type":"turn.started"}\n'; exit 1`, true, 0},
		{"terminal but live", answer + `trap '' TERM; while :; do sleep 1; done`, true, 0},
		{"failure after terminal", answer + `sleep 0.05; printf '{"type":"turn.failed","message":"late failure"}\n'`, true, 0},
		{"stdout closed but live", `exec 1>&-; trap '' TERM; while :; do sleep 1; done`, true, 0},
		{"inherited output", answer + `sleep 60 &`, false, 0},
		{"detached output", answer + `sleep 60 >/dev/null 2>&1 &`, false, 0},
		{"exit near deadline with slow descendant cleanup", answer + `(trap '' TERM; exec sleep 60) >/dev/null 2>&1 & sleep 3`, false, 0},
		{"exit without terminal with inherited output", `sleep 60 & exit 1`, true, 0},
		{"slow persistence after exit", answer + session + gate + `printf '{"type":"agent_message","message":"final"}\n'`, false, providerShutdownGrace + 2*providerTerminationGrace},
		{"slow persistence before late failure", answer + session + gate + `printf '{"type":"turn.failed","message":"late failure"}\n'`, true, providerShutdownGrace + 2*providerTerminationGrace},
		{"slow persistence while live", answer + session + gate + `trap '' TERM; while :; do sleep 1; done`, true, providerShutdownGrace + 2*providerTerminationGrace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			persistCalls := 0
			result, err := executeProvider(providerCommand{
				Path: "/bin/sh", Args: []string{"-c", tc.script}, Env: append(os.Environ(), "PERSIST_GATE="+filepath.Join(run.Dir, "persist-gate")), Provider: AgentCodex,
			}, nil, run, root, nil, func(string) error {
				persistCalls++
				// Delay the repeated session after terminal evidence, so the
				// existing provider shutdown deadline overlaps persistence.
				if persistCalls > 1 {
					if tc.persistDelay > 0 {
						if err := os.WriteFile(filepath.Join(run.Dir, "persist-gate"), nil, 0o600); err != nil {
							return err
						}
					}
					time.Sleep(tc.persistDelay)
					if state, _ := ownedprocess.ObservePID(run.Record.PID); tc.persistDelay > 0 && !ownedprocess.GroupDead(run.Record.ProcessGroupID) && state != ownedprocess.PIDZombie {
						t.Error("live provider survived its shutdown deadline while persistence was blocked")
					}
				}
				return nil
			})
			// Account for injected persistence; containment is checked while it is blocked.
			if time.Since(started) > tc.persistDelay+providerShutdownGrace+4*providerTerminationGrace {
				t.Fatalf("handoff did not finish within shutdown bounds: %v", err)
			}
			if tc.wantFailure {
				requireDispatchExitCode(t, err, ExitTargetFailure)
				// No later event can flush turn.started if the progress throttle skipped it.
				if tc.name == "exit after turn started" {
					record, err := loadRunRecord(root, run.Record.ID)
					mustNoErr(t, err)
					require.Equal(t, "delivered", record.PromptDelivery)
				}
				if tc.name == "slow persistence before late failure" && !strings.Contains(err.Error(), "late failure") {
					t.Fatalf("lost buffered provider failure: %v", err)
				}
				var unproven *unprovenProviderTerminationError
				if errors.As(err, &unproven) {
					t.Fatalf("test provider termination was unproven: %v", err)
				}
				if result.Answer != "" {
					t.Fatalf("failed shutdown returned final answer: %#v", result)
				}
			} else if err != nil || result.Answer != "final" {
				t.Fatalf("clean handoff = %#v, %v", result, err)
			}
			if !ownedprocess.GroupDead(run.Record.ProcessGroupID) {
				t.Fatalf("handoff left live descendants in group %d (recorded identity %q, current identity %q, reused %t): %v", run.Record.ProcessGroupID, run.Record.ProcessStartIdentity, ownedprocess.StartIdentity(run.Record.PID), run.Record.processGroup().Reused(), err)
			}
		})
	}
}

func TestRunnerLargePromptWithInheritedStdin(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	prompt := bytes.Repeat([]byte("prompt bytes\n"), 32*1024)
	// The child deliberately holds stdin without reading it. The leader
	// reads only a prefix; a pipe-backed prompt would leave exec's copy
	// goroutine blocked after its successful exit.
	script := `read -r first; [ "$first" = "prompt bytes" ] || exit 2
exec 3<&0
sleep 60 <&3 >/dev/null 2>&1 &
printf '{"type":"thread.started","thread_id":"` + runtimeSessionID + `"}\n{"type":"agent_message","message":"final"}\n{"type":"turn.completed"}\n'
`
	result, err := executeProvider(providerCommand{
		Path: "/bin/sh", Args: []string{"-c", script}, Env: os.Environ(), Provider: AgentCodex,
	}, prompt, run, root, nil, func(string) error { return nil })
	if err != nil || result.Answer != "final" {
		t.Fatalf("completed provider with inherited stdin = %#v, %v", result, err)
	}
	if !ownedprocess.GroupDead(run.Record.ProcessGroupID) {
		t.Fatal("provider left an stdin-holding descendant alive")
	}
	files, err := filepath.Glob(filepath.Join(run.Dir, "provider-stdin-*"))
	if err != nil || len(files) != 0 {
		t.Fatalf("private prompt was left on disk: %v, %v", files, err)
	}
}

func TestAntigravityIdentityEvidenceSurvivesPersistenceFailure(t *testing.T) {
	t.Parallel()
	for _, expected := range []string{"", runtimeSessionID} {
		t.Run("expected="+expected, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			mode := dispatchModeFresh
			if expected != "" {
				mode = dispatchModeResume
			}
			run, err := newDispatchRun(root, AgentAntigravity, supportedProviderVersions[AgentAntigravity], mode)
			if err != nil {
				t.Fatal(err)
			}
			session, err := reserveSession(root, run, testDispatchSessionRetention)
			if err != nil {
				t.Fatal(err)
			}
			const observed = "22222222-2222-4222-8222-222222222222"
			persistCalled := false
			script := `while IFS= read -r line; do
  id="$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')"
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*|*'"method":"session/resume"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"` + observed + `"}}\n' "$id"; exit 0 ;;
  esac
done`
			_, err = executeProvider(providerCommand{
				Path: "/bin/sh", Args: []string{"-c", script},
				Env: os.Environ(), Provider: AgentAntigravity, RunMode: mode, SessionID: expected,
				UseACP: true, ACP: &acpLaunchConfig{WorkDir: root},
			}, nil, run, root, nil, func(string) error {
				persistCalled = true
				return errors.New("session store unavailable")
			})
			requireDispatchExitCode(t, err, ExitTargetFailure)
			_ = finishDispatchFailure(dispatchExecution{Root: root, Run: run, Session: session, Mode: mode}, err)
			record := mustLoadRun(t, root, run.Record.ID)
			if expected == "" {
				if !persistCalled || record.ProviderSessionID != observed || !strings.Contains(record.TerminalReason, "session store unavailable") {
					t.Fatalf("lost observed identity on persistence failure: %#v", record)
				}
			} else if persistCalled || record.ProviderSessionID != "" || !strings.Contains(record.TerminalReason, "different session ID") {
				t.Fatalf("accepted mismatched resume identity: %#v", record)
			}
		})
	}
}

func TestRunnerForcedPipeCloseDoesNotMaskPrimaryFailure(t *testing.T) {
	t.Parallel()
	const terminalPrefix = `printf '{"type":"thread.started","thread_id":"` + runtimeSessionID + `"}\n{"type":"agent_message","message":"final"}\n{"type":"turn.completed"}\n'; `

	for _, tc := range []struct {
		name         string
		script       string
		wantPrimary  string
		waitForEvent string
	}{
		{
			name:         "abandon unproven with open stderr",
			script:       terminalPrefix + `exec 1>&-; printf 'provider stderr line\n' >&2; sleep 30`,
			waitForEvent: `"complete"`,
		},
		{
			name:         "abandon unproven with open stdout and stderr",
			script:       terminalPrefix + `printf 'provider stderr line\n' >&2; sleep 30`,
			waitForEvent: `"complete"`,
		},
		{
			name:        "abandon unproven preserves prior semantic failure",
			script:      `printf 'provider stderr line\n' >&2; printf '{"type":"thread.started","thread_id":"` + runtimeSessionID + `"}\n{"type":"turn.failed","message":"provider refused"}\n'; sleep 30`,
			wantPrimary: "provider refused",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			var observed func(RunRecord) bool
			if tc.waitForEvent != "" {
				observed = func(record RunRecord) bool {
					return fileContains(record.StderrPath, "provider stderr line") && fileContains(record.EventsPath, tc.waitForEvent)
				}
			}
			command := providerCommand{Path: "/bin/sh", Args: []string{"-c", tc.script}, Env: os.Environ(), Provider: AgentCodex}
			err = runUnprovenTermination(t, command, nil, run, root, observed)
			if tc.wantPrimary != "" && !strings.Contains(err.Error(), tc.wantPrimary) {
				t.Fatalf("expected primary failure %q in: %v", tc.wantPrimary, err)
			}
			if tc.waitForEvent != "" {
				assertFileContains(t, run.Record.StderrPath, "provider stderr line")
			}
		})
	}

	t.Run("shutdown deadline with open stderr", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
		if err != nil {
			t.Fatal(err)
		}
		_, err = executeProvider(
			providerCommand{
				Path:     "/bin/sh",
				Args:     []string{"-c", terminalPrefix + `exec 1>&-; printf 'provider stderr line\n' >&2; sleep 30`},
				Env:      os.Environ(),
				Provider: AgentCodex,
			},
			nil,
			run,
			root,
			nil,
			func(string) error { return nil },
		)
		requireDispatchExitCode(t, err, ExitTargetFailure)
		if !strings.Contains(err.Error(), "provider did not exit and close output streams within") || !strings.Contains(err.Error(), "stderr_drained=false") {
			t.Fatalf("expected shutdown deadline error with stderr_drained=false, got: %v", err)
		}
		for _, forbidden := range []string{"file already closed", "capture provider stderr", "capture dispatch provider diagnostics"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("forced pipe close leaked spurious error %q in: %v", forbidden, err)
			}
		}
		if !ownedprocess.GroupDead(run.Record.ProcessGroupID) {
			t.Fatal("shutdown deadline left provider process group alive")
		}
	})
}

func TestRunnerForcedPipeCloseDuringJSONLTrailingRead(t *testing.T) {
	t.Parallel()
	const sessionLine = `{"type":"thread.started","thread_id":"` + runtimeSessionID + `"}` + "\n"

	for _, tc := range []struct {
		name    string
		payload string
	}{
		{
			name:    "forced close during trailing parse",
			payload: sessionLine + `{"type":"progress"} {"type":"incomp`,
		},
		{
			// Exceed structuredJSONBufferBytes so line.Read returns the first 64 KiB
			// chunk cleanly, parser.next() rejects the trailing token 'x', and
			// parser.discard() blocks reading the remaining bytes until forced close.
			name:    "forced close during trailing discard",
			payload: sessionLine + `{"type":"progress"} x` + strings.Repeat("a", structuredJSONBufferBytes),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			fixturePath := filepath.Join(t.TempDir(), "stream.jsonl")
			writeTestFile(t, fixturePath, tc.payload, 0o600)
			wantSize := int64(len(tc.payload))
			command := providerCommand{Path: "/bin/sh", Args: []string{"-c", `cat "$1"; sleep 30`, "sh", fixturePath}, Env: os.Environ(), Provider: AgentCodex}
			_ = runUnprovenTermination(t, command, nil, run, root, func(record RunRecord) bool {
				info, statErr := os.Stat(record.StdoutPath)
				return statErr == nil && info.Size() >= wantSize && fileContains(record.EventsPath, runtimeSessionID)
			})
			assertFileDoesNotContain(t, run.Record.EventsPath, invalidStructuredEvent)
		})
	}

	t.Run("genuine malformed trailing token with newline still emits malformed diagnostic", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
		if err != nil {
			t.Fatal(err)
		}
		payload := sessionLine +
			`{"type":"progress"} x` + "\n" +
			`{"type":"agent_message","message":"final"}` + "\n" +
			`{"type":"turn.completed"}` + "\n"
		fixturePath := filepath.Join(t.TempDir(), "stream.jsonl")
		if err := os.WriteFile(fixturePath, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		result, err := executeProvider(
			providerCommand{
				Path:     "/bin/sh",
				Args:     []string{"-c", `cat "$1"`, "sh", fixturePath},
				Env:      os.Environ(),
				Provider: AgentCodex,
			},
			nil,
			run,
			root,
			nil,
			func(string) error { return nil },
		)
		if err != nil || result.Answer != "final" {
			t.Fatalf("malformed trailing record recovery = %#v, %v", result, err)
		}
		eventsData, readErr := os.ReadFile(run.Record.EventsPath) // #nosec G304 -- test-owned run directory.
		if readErr != nil {
			t.Fatalf("read events: %v", readErr)
		}
		if !strings.Contains(string(eventsData), invalidStructuredEvent) {
			t.Fatalf("genuine malformed trailing token did not record %q diagnostic: %s", invalidStructuredEvent, eventsData)
		}
	})
}

func TestPromptRecoveryThroughWorker(t *testing.T) {
	const checkFailed = `if [ "$*" = "login status" ]; then echo 'config error' >&2; exit 1; fi
exit 2`
	const codexSignedOut = `if [ "$*" = "login status" ]; then echo 'Not logged in' >&2; exit 1; fi
exit 2`
	const noClaudeLogin = `if [ "$*" = "auth status --json" ]; then echo '{"loggedIn":false}'; exit 1; fi
exit 2`
	const interrupted = stubClaudeSession + `printf '{"type":"assistant","session_id":"%s","parent_tool_use_id":null,"message":{"content":[{"type":"tool_use","name":"Read","id":"t"}]}}\n' "$session"; exit 1`
	const unconfirmed = stubClaudeSession + `
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$session"
printf '{"type":"assistant","session_id":"other","message":{"content":[{"type":"text","text":"wrong session"}]}}\n'
printf '{"type":"assistant","session_id":"%s","parent_tool_use_id":"child","message":{"content":[{"type":"text","text":"nested"}]}}\n' "$session"
printf '{"type":"assistant","session_id":"%s","error":"authentication_failed","message":{"content":[{"type":"text","text":"failure"}]}}\n' "$session"
echo 'Not logged in' >&2; exit 1`
	interactive := strings.Replace(antigravityStructuredOK, `"protocolVersion":1`, `"protocolVersion":1,"authMethods":[{"id":"grok.com"}]`, 1)
	setupFailure := strings.Replace(antigravityStructuredOK, `"result":{}`, `"error":{"code":-32000,"message":"configuration failed"}`, 1)
	for _, tc := range []struct {
		name, agent, first, retry, delivery string
		wantCall, forbiddenCall, loginFile  string
		wantFailureKind                     string
	}{
		{"codex/config_error", AgentCodex, checkFailed, stubCodexOK, "not_delivered", "ARGS=login status", "ARGS=exec", ".codex/auth.json", ""},
		{"codex/signed_out", AgentCodex, codexSignedOut, stubCodexOK, "not_delivered", "ARGS=login status", "ARGS=exec", ".codex/auth.json", FailureKindAuthRequired},
		{"claude/not_delivered", AgentClaude, noClaudeLogin, stubClaudeOK, "not_delivered", "ARGS=auth status --json", "ARGS=--print", ".claude/.credentials.json", FailureKindAuthRequired},
		{"muse/not_delivered", AgentMuse, stubMuseOK, stubMuseOK, "not_delivered", "", "", "xdg/muse/auth.json", FailureKindAuthRequired},
		{"antigravity/not_delivered", AgentAntigravity, setupFailure, antigravityStructuredOK, "not_delivered", "session/set_model", "session/prompt", "", FailureKindAuthRequired},
		{"grok/not_delivered", AgentGrok, interactive, antigravityStructuredOK, "not_delivered", "initialize", "session/new", "", FailureKindAuthRequired},
		{"claude/unknown", AgentClaude, unconfirmed, "", "unknown", "--session-id", "--resume", "", ""},
		{"claude/delivered", AgentClaude, interrupted, stubClaudeOK, "delivered", "--session-id", "--resume", "", ""},
		{"codex/unknown", AgentCodex, `echo 'Not logged in' >&2; exit 1`, "", "unknown", "ARGS=exec", "ARGS=login status", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, _ := lookupTarget(tc.agent)
			root := writeDispatchRepo(t, dispatchRepoConfig{CodexLocalConfigDir: true, AntigravityModel: "gemini-4-neon-medium"})
			bin := t.TempDir()
			log := filepath.Join(root, "calls")
			t.Setenv("PATH", testPath(bin))
			t.Setenv("AL_TEST_LOG", log)
			t.Setenv("HOME", root)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
			t.Setenv("TBH_CREDENTIAL_BACKEND", "file")
			replaceDispatchConfigText(t, root, "[agents.muse]\nenabled = false", "[agents.muse]\nenabled = true")
			replaceDispatchConfigText(t, root, "[agents.grok]\nenabled = false", "[agents.grok]\nenabled = true\nlocal_config_dir = true")
			for _, key := range []string{"META_API_KEY", "CLAUDE_CONFIG_DIR", "CLAUDE_SECURESTORAGE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CODEX_HOME", "CODEX_API_KEY", "OPENAI_API_KEY", "CODEX_PROFILE", "OPENAI_BASE_URL"} {
				t.Setenv(key, "")
			}
			if tc.agent == AgentCodex && tc.retry == "" {
				t.Setenv("OPENAI_BASE_URL", "https://custom.invalid")
			}
			writeDispatchProviderStub(t, bin, target.Binary, tc.first)
			launch, wait := trackWorktreeDispatchWorkers(t)
			first := mustStart(t, StartOptions{Root: root, WorkDir: root, Agent: tc.agent, Prompt: "first", launchWorker: launch})
			if first.PromptDelivery != "unknown" || first.TerminationConfirmed || first.ResumableSessionConfirmed {
				t.Fatalf("active invocation = %+v", first)
			}
			wait()
			got := mustInspect(t, InspectRequest{Root: root, InvocationID: first.InvocationID})
			resume := tc.delivery == "delivered"
			if got.State != "failed" || !got.TerminationConfirmed || got.ResumableSessionConfirmed != resume || got.PromptDelivery != tc.delivery || got.FailureKind != tc.wantFailureKind {
				t.Fatalf("first invocation = %+v, want failure_kind=%q", got, tc.wantFailureKind)
			}
			if tc.agent == AgentMuse {
				_, err := os.Stat(log)
				require.ErrorIs(t, err, os.ErrNotExist)
			} else {
				assertFileContains(t, log, tc.wantCall)
				assertFileDoesNotContain(t, log, tc.forbiddenCall)
			}
			if tc.retry == "" {
				mapping, err := loadSession(root, first.Handle)
				mustNoErr(t, err)
				require.Equal(t, tc.agent == AgentClaude, mapping.ProviderSessionID != "", "provisional identity")
				_, refused := ContinueConversation(ContinueOptions{Root: root, WorkDir: root, Handle: first.Handle, Prompt: "again"})
				requireDispatchExitCode(t, refused, 87)
				require.ErrorContains(t, refused, "no provider session")
				requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &first.Handle}), 87)
				return
			}
			opts := ContinueOptions{Root: root, WorkDir: root, Handle: first.Handle, Prompt: "retry", launchWorker: launch}
			if resume {
				assertFileContains(t, filepath.Join(filepathForRun(root, first.InvocationID), "provider.events"), `"Activity":"assistant"`)
			} else if tc.agent == AgentAntigravity {
				res := reserveContinuationInTest(t, root, first.Handle)
				opts.Reservation = &res.InvocationID
			} else if tc.loginFile != "" {
				writeTestFile(t, filepath.Join(root, tc.loginFile), "{}", 0o600)
			}
			writeDispatchProviderStub(t, bin, target.Binary, tc.retry)
			mustNoErr(t, Continue(opts))
			wait()
			retried := mustWait(t, WaitRequest{Root: root, Handle: first.Handle})
			if retried.State != "completed" || retried.InvocationID == first.InvocationID || retried.PromptDelivery != "delivered" || !retried.ResumableSessionConfirmed {
				t.Fatalf("retry = %+v", retried)
			}
			if resume {
				assertFileContains(t, log, "--resume")
			} else {
				assertFileDoesNotContain(t, log, "resume")
			}
		})
	}
}

// Steer a live worker through the public boundary. Providers and states that
// cannot take a prompt mid-turn stop and continue with it instead.
func TestSteerThroughWorker(t *testing.T) {
	const claude = stubClaudeSession + `
result() { printf '{"type":"result","session_id":"%s","result":"%s","is_error":false,"num_turns":%s}\n' "$session" "$1" "$2"; }
steered() { IFS= read -r line || exit 3; line=${line#*'"content":"'}; line=${line%%'"'*}; }
case "$*" in *--resume*) result "" 0; result "$prompt" 1; exit ;; esac
printf '{"type":"assistant","session_id":"%s","message":{"content":[{"type":"tool_use","name":"Bash","id":"t"}]}}\n' "$session"
`
	const claudeTask = `printf '{"type":"system","subtype":"task_started","session_id":"%s","task_id":"b","tool_use_id":"t","task_type":"local_bash"}\n' "$session"
result waiting 1; exec sleep 60`
	const codex = `case "$*" in *resume*) ` + stubCodexOK + `; exit ;; *exec*) ;; *) exit ;; esac
echo '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}'; echo '{"type":"turn.started"}'; exec sleep 60`
	for _, tc := range []struct{ name, agent, body, ready, delivery, answer string }{
		{"claude same turn", AgentClaude, claude + `steered; result "$line" 1; cat >/dev/null`, `"Activity":"assistant"`, SteerDeliveryNative, "correction"},
		{"claude next turn", AgentClaude, claude + `steered; result superseded 1; result "$line" 1; cat >/dev/null`, `"Activity":"assistant"`, SteerDeliveryNative, "correction"},
		{"claude background task", AgentClaude, claude + claudeTask, claudeWaitingForTasks, SteerDeliveryContinuation, "correction"},
		{"codex", AgentCodex, codex, "turn.started", SteerDeliveryContinuation, "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, bin, _ := claudeAuthFailureRepo(t)
			writeDispatchProviderStub(t, bin, tc.agent, tc.body)
			launch, wait := trackWorktreeDispatchWorkers(t)
			first := mustStart(t, StartOptions{Root: root, WorkDir: root, Agent: tc.agent, Prompt: "first", launchWorker: launch})
			events := filepath.Join(filepathForRun(root, first.InvocationID), "provider.events")
			require.Eventually(t, func() bool {
				return fileContains(events, tc.ready) && mustLoadRun(t, root, first.InvocationID).PromptDelivery == promptDelivered
			}, 15*time.Second, 10*time.Millisecond)

			steered := mustDispatch[SteerResult](t, func(w io.Writer) error {
				return Steer(SteerOptions{ID: first.Handle, ContinueOptions: ContinueOptions{Root: root, WorkDir: root, Prompt: "correction", Stdout: w, launchWorker: launch}})
			})
			require.Equal(t, tc.delivery, steered.Delivery)
			require.Equal(t, first.Handle, steered.Handle)
			require.False(t, steered.TerminationConfirmed)
			wantRuns := 1
			if tc.delivery == SteerDeliveryNative {
				require.Equal(t, first.InvocationID, steered.InvocationID)
			} else {
				wantRuns = 2
				stopped := mustLoadRun(t, root, first.InvocationID)
				require.Equal(t, dispatchStateCancelled, stopped.State)
				require.True(t, stopped.TerminationConfirmed)
				require.Equal(t, first.InvocationID, mustLoadRun(t, root, steered.InvocationID).PreviousRunID)
				// Another request that was about to stop the same run starts nothing.
				err := SteerOptions{ContinueOptions: ContinueOptions{Context: t.Context(), Root: root, WorkDir: root, Prompt: "raced"}}.stopAndContinue(first.InvocationID, func(SteerResult) error { return nil })
				require.ErrorContains(t, err, "already cancelled")
			}
			wait()
			done := mustWait(t, WaitRequest{Root: root, InvocationID: steered.InvocationID})
			require.Equal(t, dispatchStateCompleted, done.State)
			assertFileContains(t, done.ResultPath, tc.answer)
			runs, err := os.ReadDir(dispatchRunPath(root))
			mustNoErr(t, err)
			require.Len(t, runs, wantRuns)
		})
	}
}

// A refused steering request starts nothing, and stops the run only once a
// continuation was possible.
func TestSteerRefusals(t *testing.T) {
	timeout := steerTerminationTimeout
	steerTerminationTimeout = 20 * time.Millisecond
	t.Cleanup(func() { steerTerminationTimeout = timeout })
	for _, tc := range []struct {
		name, want, state string
		code              int
		change            func(*RunRecord)
		listen            func(string, *dispatchRun) // non-nil serves the control socket
	}{
		{"completed", "already ended (completed)", dispatchStateCompleted, ExitUnavailable, func(r *RunRecord) { settleRecord(r, dispatchStateCompleted, recoveryResumeRequired) }, nil},
		{"isolated Codex", "cannot be steered", dispatchStateRunning, ExitUnavailable, func(r *RunRecord) { r.Sandbox = SandboxIsolated }, nil},
		{"prompt not confirmed", "retry shortly", dispatchStateRunning, ExitUnavailable, func(r *RunRecord) { r.PromptDelivery = statusUnknown }, nil},
		{"session not confirmed", "retry shortly", dispatchStateRunning, ExitUnavailable, func(r *RunRecord) { r.ProviderSessionID = "" }, nil},
		{"turn just ended", "finishing its turn", dispatchStateRunning, ExitUnavailable, nil, func(_ string, run *dispatchRun) { run.steering.close(true) }},
		{"prompt partly written", "may or may not have been delivered", dispatchStateRunning, ExitUnavailable, nil, func(_ string, run *dispatchRun) {
			run.steering.open(func(string) (int, <-chan steerReply, error) { return 1, nil, errors.New("broken pipe") })
		}},
		{"cancelled after delivery", "was cancelled after it took the steering prompt", dispatchStateCancelled, ExitUnavailable, nil, func(root string, run *dispatchRun) {
			run.steering.open(func(string) (int, <-chan steerReply, error) {
				answer := make(chan steerReply, 1)
				go func() {
					_, _ = CancelInvocation(CancelRequest{Root: root, InvocationID: filepath.Base(run.Dir)})
					answer <- steerReply{Outcome: steerDelivered}
				}()
				return 1, answer, nil
			})
		}},
		{"runtime directory open to other users", "want 0700", dispatchStateRunning, ExitConfig, nil, func(_ string, run *dispatchRun) {
			run.steering.open(func(string) (int, <-chan steerReply, error) {
				t.Error("prompt sent through a directory that is not private")
				return 1, nil, nil
			})
			dir, err := sessionRuntime.Dir(run.Dir)
			mustNoErr(t, err)
			mustNoErr(t, os.Chmod(dir, 0o755)) // #nosec G302 -- the unsafe mode under test.
		}},
		{"termination not confirmed", "termination is not confirmed", dispatchStateCancelled, ExitTargetFailure, func(r *RunRecord) { r.ProviderLaunchIntent = true }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			run, session := newWaitTestRun(t, root)
			mustUpdateRun(t, root, run.Record.ID, func(r *RunRecord) {
				r.State, r.PromptDelivery, r.ProviderSessionID = dispatchStateRunning, promptDelivered, runtimeSessionID
				r.SupervisorPID, r.SupervisorStartIdentity = os.Getpid(), ownedprocess.StartIdentity(os.Getpid())
				if tc.change != nil {
					tc.change(r)
				}
			})
			if tc.listen != nil {
				stop, err := run.listenForSteering(root)
				mustNoErr(t, err)
				t.Cleanup(stop)
				tc.listen(root, run)
			}
			_, err := SteerInvocation(SteerOptions{ContinueOptions: ContinueOptions{
				Root: root, WorkDir: root, Handle: session.Name, Prompt: "correction", launchWorker: refuseWorkerLaunch(t, "a refused steer launched a worker"),
			}})
			require.ErrorContains(t, err, tc.want)
			requireDispatchExitCode(t, err, tc.code)
			require.Equal(t, tc.state, mustLoadRun(t, root, run.Record.ID).State)
			runs, err := os.ReadDir(dispatchRunPath(root))
			mustNoErr(t, err)
			require.Len(t, runs, 1)
		})
	}
}

// A prompt the provider never got continues the stopped conversation, unless
// another continuation already did, and only after the caller has the result.
func TestSteerContinuation(t *testing.T) {
	confirm := func(t *testing.T, root string, stopped RunRecord) {
		mustUpdateRun(t, root, stopped.ID, func(r *RunRecord) {
			r.ProviderLaunchIntent = false
			settleRecord(r, r.State, r.RecoveryState)
		})
	}
	for _, tc := range []struct {
		name, want string
		code       int
		stdout     io.Writer
		stopped    func(*testing.T, string, RunRecord) // confirms termination after the cancellation
	}{
		{"termination confirmed at once", "", 0, io.Discard, nil},
		{"termination confirmed later", "", 0, io.Discard, confirm},
		{"conversation already continued", "advanced to invocation", ExitUnavailable, io.Discard, func(t *testing.T, root string, stopped RunRecord) {
			next, err := newDispatchRun(root, stopped.Agent, supportedProviderVersions[stopped.Agent], dispatchModeResume)
			mustNoErr(t, err)
			next.Record.Name, next.Record.ProviderSessionID = stopped.Name, runtimeSessionID
			settleRecord(&next.Record, dispatchStateCompleted, recoveryResumeRequired)
			mustNoErr(t, writeRunRecord(next.Dir, &next.Record))
			session := mustLoadSession(t, root, stopped.Name)
			session.RunID, session.ActiveRunID = next.Record.ID, next.Record.ID
			mustNoErr(t, persistSession(root, session))
			confirm(t, root, stopped)
		}},
		{"result not written", "write failed", ExitTargetFailure, failingWriter{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			run, session := newWaitTestRun(t, root)
			session.ProviderSessionID, session.State = runtimeSessionID, sessionStateDurable
			session.Model, session.ReasoningEffort = "gpt-test", "high"
			mustNoErr(t, persistSession(root, session))
			mustUpdateRun(t, root, run.Record.ID, func(r *RunRecord) {
				r.State, r.PromptDelivery, r.ProviderSessionID = dispatchStateRunning, promptDelivered, runtimeSessionID
				r.SupervisorPID, r.SupervisorStartIdentity = os.Getpid(), ownedprocess.StartIdentity(os.Getpid())
				r.ProviderLaunchIntent = tc.stopped != nil
			})
			stop, err := run.listenForSteering(root)
			mustNoErr(t, err)
			t.Cleanup(func() { stop(); _ = removeSessionMCPRuntimeDir(run.Dir) })
			run.steering.open(func(string) (int, <-chan steerReply, error) { return 0, nil, errors.New("broken pipe") })
			var worker capturedWorker
			steered := make(chan error, 1)
			go func() {
				steered <- Steer(SteerOptions{ContinueOptions: ContinueOptions{
					Root: root, WorkDir: root, Handle: session.Name, Prompt: "correction", Stdout: tc.stdout,
					Env: []string{}, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: captureWorker(t, &worker),
				}})
			}()
			if tc.stopped != nil {
				waitForRunState(t, root, run.Record.ID, dispatchStateCancelled, 15*time.Second)
				tc.stopped(t, root, mustLoadRun(t, root, run.Record.ID))
			}
			err = <-steered
			if tc.want == "" {
				mustNoErr(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
				requireDispatchExitCode(t, err, tc.code)
			}
			if tc.stopped != nil && tc.want != "" {
				require.Empty(t, worker.runID)
				return
			}
			authorized, _ := worker.gate.Read(make([]byte, 1))
			require.Equal(t, tc.want == "", authorized == 1)
		})
	}
}

// Requests racing the end of the turn are either written before it or refused.
func TestSteerRacesTurnEnd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	run := newSkillTestRun(t, root, AgentClaude, dispatchModeFresh)
	stop, err := run.listenForSteering(root)
	mustNoErr(t, err)
	dir, err := sessionRuntime.Dir(run.Dir)
	mustNoErr(t, err)
	info, err := os.Stat(filepath.Join(dir, steerSocketFile))
	mustNoErr(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	written, started := 0, make(chan struct{})
	run.steering.open(func(string) (int, <-chan steerReply, error) {
		if written++; written == 1 {
			close(started)
		}
		return 1, nil, nil
	})
	var delivered atomic.Int64
	var answered sync.WaitGroup
	for range 16 {
		answered.Go(func() {
			reply, err := requestSteer(t.Context(), run.Dir, "correction")
			if err != nil || (reply.Outcome != steerDelivered && reply.Outcome != steerFinishing) {
				t.Errorf("steer reply = %+v, %v", reply, err)
			}
			if reply.Outcome == steerDelivered {
				delivered.Add(1)
			}
		})
	}
	<-started
	run.steering.close(true)
	atEnd := written
	answered.Wait()
	stop()
	require.Equal(t, atEnd, written)
	require.Equal(t, int64(atEnd), delivered.Load())
	require.NoDirExists(t, dir)
}

// Requests racing a cancellation are either written before it is recorded or
// refused, including those queued behind another write.
func TestSteerRacesCancellation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	run, _ := newWaitTestRun(t, root)
	mustUpdateRun(t, root, run.Record.ID, func(r *RunRecord) { r.State = dispatchStateRunning; r.SupervisorPID = os.Getpid() })
	written, cancelled := 0, make(chan error, 1)
	run.steering.open(func(string) (int, <-chan steerReply, error) {
		if written++; written == 1 {
			recorded := make(chan struct{})
			go func() {
				_, err := CancelInvocation(CancelRequest{Root: root, InvocationID: run.Record.ID})
				close(recorded)
				cancelled <- err
			}()
			select {
			case <-recorded: // The write is not ordered against cancellation.
			case <-time.After(50 * time.Millisecond):
			}
		}
		if mustLoadRun(t, root, run.Record.ID).State == dispatchStateCancelled {
			t.Error("prompt written after the cancellation")
		}
		return 1, nil, nil
	})
	var delivered atomic.Int64
	var answered sync.WaitGroup
	for range 8 {
		answered.Go(func() {
			if reply := run.steer(root, "correction"); reply.Outcome == steerDelivered {
				delivered.Add(1)
			} else if reply.Outcome != steerCancelled {
				t.Errorf("steer reply = %+v", reply)
			}
		})
	}
	answered.Wait()
	mustNoErr(t, <-cancelled)
	require.Equal(t, int64(written), delivered.Load())
	require.Equal(t, steerCancelled, run.steer(root, "late").Outcome)
}

// Claude holds the prompt back until startup succeeds. A failure before that
// must leave the same handle free to retry fresh.
func TestClaudeStartupFailureWithholdsPrompt(t *testing.T) {
	const poll = `IFS= read -r line || exit 3
case "$line" in *'"subtype":"mcp_status"'*) ;; *) echo "$line" >> "$AL_TEST_LOG"; exit 4 ;; esac
`
	status := func(name, state string) string {
		return `echo '{"type":"control_response","response":{"request_id":"mcp_status","subtype":"success","response":{"mcpServers":[{"name":"` + name + `","status":"` + state + `","error":"rejected server-secret","config":{"headers":{"Authorization":"project-secret"}}}]}}}'` + "\n"
	}
	pending := dispatchtest.ClaudeInitialize + poll + status("fixture", "pending") + poll
	connected := status("fixture", "connected")
	// Startup hooks can print more than one read buffer before Claude replies.
	const hook = `printf '{"type":"system","subtype":"hook_response","output":"%s hook-end"}\n' "$(head -c 200000 /dev/zero | tr '\0' x)"
`
	const linger = `touch "$AL_RUN_DIR/starting"; while [ -d "$AL_RUN_DIR" ] && [ ! -e "$AL_RUN_DIR/cancelled" ]; do sleep 0.01; done
`
	for _, tc := range []struct{ name, startup, state, reason string }{
		{"server failed", pending + status("fixture", "failed"), dispatchStateFailed, `"fixture" failed to start (status: "failed")`},
		{"server missing", pending + status("other", "connected"), dispatchStateFailed, `"fixture" was not initialized`},
		{"request rejected", `read -r line; echo '{"type":"control_response","response":{"request_id":"initialize","subtype":"error","error":"unsupported"}}'` + "\n", dispatchStateFailed, `rejected the startup request "initialize" (unsupported)`},
		{"process exit", "exit 3\n", dispatchStateFailed, "exited with code 3"},
		{"input closed", pending + "exec <&-\n" + connected, dispatchStateFailed, "exited with code 3; `al dispatch` exiting 70; last provider error: Claude closed its output while dispatch waited for Claude to accept the prompt"},
		{"reply unterminated", pending + strings.Replace(connected, "echo", "printf %s", 1) + "exec >&-\n", dispatchStateFailed, "closed its output while dispatch waited for session MCP servers fixture"},
		{"handoff not saved", pending + `trap '' TERM; chmod 500 "$AL_RUN_DIR"
` + connected + `read -r line; chmod 700 "$AL_RUN_DIR"; exit 3
`, dispatchStateFailed, "write dispatch run record"},
		{"cancelled", pending + linger + connected, dispatchStateCancelled, ""},
		{"cancelled at handoff", pending + "exec <&-\n" + connected + `while [ -d "$AL_RUN_DIR" ] && ! grep -q '"prompt_delivery":"unknown"' "$AL_RUN_DIR/dispatch.json"; do sleep 0.01; done
` + linger, dispatchStateCancelled, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateUserCacheDir(t)
			root, bin, log := claudeAuthFailureRepo(t)
			stub := func(startup string) {
				writeExecutable(t, filepath.Join(bin, "claude"), `#!/bin/sh
if [ "$1" = --version ]; then echo `+claudeTestedVersion+`; exit; fi
echo "$*" >> "$AL_TEST_LOG"
`+startup+`IFS= read -r line || exit 3
echo "$line" >> "$AL_TEST_LOG"
echo '{"type":"system","subtype":"init","mcp_servers":[{"name":"fixture","status":"connected"}]}'
`+stubClaudeOK)
			}
			stub(tc.startup)
			launch, wait := trackWorktreeDispatchWorkers(t)
			first := mustStart(t, StartOptions{Root: root, WorkDir: root, Agent: AgentClaude, Prompt: "first", launchWorker: launch,
				SessionMCPServers: []SessionMCPServer{{Name: "fixture", Command: "test-command"}}})
			if tc.state == dispatchStateCancelled {
				dir := filepathForRun(root, first.InvocationID)
				waitForTestPath(t, filepath.Join(dir, "starting"))
				_, _, _, err := beginCancellation(root, first.InvocationID, nil, false)
				mustNoErr(t, err)
				writeTestFile(t, filepath.Join(dir, "cancelled"), "", 0o600)
			}
			wait()
			got := mustInspect(t, InspectRequest{Root: root, InvocationID: first.InvocationID})
			require.Equal(t, tc.state, got.State)
			require.Contains(t, got.Error, tc.reason)
			require.Equal(t, promptNotDelivered, got.PromptDelivery)
			require.True(t, got.TerminationConfirmed)
			assertFileDoesNotContain(t, log, `"content":"first"`)

			stub(hook + pending + connected)
			second := mustContinue(t, ContinueOptions{Root: root, WorkDir: root, Handle: first.Handle, Prompt: "retry", launchWorker: launch})
			wait()
			got = mustInspect(t, InspectRequest{Root: root, InvocationID: second.InvocationID})
			require.Equal(t, dispatchStateCompleted, got.State, got.Error)
			require.Equal(t, promptDelivered, got.PromptDelivery)
			require.True(t, got.ResumableSessionConfirmed)
			assertFileContains(t, log, `"content":"retry"`)
			assertFileDoesNotContain(t, log, "--resume")
			assertFileContains(t, mustLoadRun(t, root, second.InvocationID).StdoutPath, " hook-end")
			for path, data := range testutil.SnapshotEvidence(t, dispatchStatePath(root)) {
				require.NotContains(t, data, "project-secret", path)
				require.NotContains(t, data, "server-secret", path)
			}
		})
	}
}

// The mapping reached disk before the worker could publish its next run
// revision. Legacy fresh Claude mappings could still be local allocations.
func TestInterruptedSessionEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, agent, mode, launchDelivery, cancelledDelivery string
		resumable                                            bool
	}{
		{"codex crash", AgentCodex, dispatchModeFresh, "unknown", "", true},
		{"claude crash", AgentClaude, dispatchModeFresh, "unknown", "", true},
		{"muse crash", AgentMuse, dispatchModeFresh, "unknown", "", true},
		{"legacy claude crash", AgentClaude, dispatchModeFresh, "", "", false},
		{"cancel after mapping", AgentCodex, dispatchModeFresh, "unknown", "unknown", true},
		{"cancel after turn", AgentCodex, dispatchModeFresh, "unknown", "delivered", true},
		{"legacy resume", AgentCodex, dispatchModeResume, "", "unknown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			replaceDispatchConfigText(t, root, "[agents.muse]\nenabled = false", "[agents.muse]\nenabled = true")
			run := newSkillTestRun(t, root, tc.agent, tc.mode)
			session, err := reserveSession(root, run, testDispatchSessionRetention)
			mustNoErr(t, err)
			session.State, session.ProviderSessionID = sessionStateDurable, runtimeSessionID
			mustNoErr(t, persistSession(root, session))

			r := &run.Record
			r.ProviderLaunchIntent, r.PromptDelivery = true, tc.launchDelivery
			var out bytes.Buffer
			wantState, wantDelivery := "failed", "unknown"
			if tc.cancelledDelivery == "" {
				reaped := exec.Command("true")
				prepareProviderProcessGroup(reaped)
				mustNoErr(t, reaped.Run())
				r.State, r.SupervisorPID, r.SupervisorStartIdentity = dispatchStateRunning, 1, "dead-supervisor"
				r.PID, r.ProcessGroupID, r.ProcessStartIdentity = reaped.Process.Pid, reaped.Process.Pid, "reaped-provider"
				mustNoErr(t, writeRunRecord(run.Dir, r))
				requireDispatchExitCode(t, Wait(WaitRequest{Root: root, ID: session.Name, Stdout: &out}), ExitTargetFailure)
			} else {
				wantState, wantDelivery = "cancelled", tc.cancelledDelivery
				now := time.Now().UTC()
				r.State, r.CompletedAt = dispatchStateCancelled, &now
				r.LaunchFenced, r.TerminationConfirmed, r.TerminationConfirmedAt = true, true, &now
				if tc.cancelledDelivery == "delivered" {
					r.ProviderSessionID = runtimeSessionID
				}
				mustNoErr(t, writeRunRecord(run.Dir, r))
				if tc.mode == dispatchModeFresh {
					r.ProviderSessionID, r.PromptDelivery = runtimeSessionID, tc.cancelledDelivery
					requireDispatchExitCode(t, finishDispatchCancellation(dispatchExecution{Root: root, Run: run}, nil), ExitTargetFailure)
				}
				mustNoErr(t, Inspect(InspectRequest{Root: root, InvocationID: r.ID, Stdout: &out}))
			}
			got := decodeResultJSON(t, out.Bytes())
			if got.State != wantState || !got.TerminationConfirmed || got.ResumableSessionConfirmed != tc.resumable || got.PromptDelivery != wantDelivery {
				t.Fatalf("interrupted invocation = %+v", got)
			}
			if !tc.resumable {
				requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &session.Name}), ExitContinuationAcceptanceUnknown)
				return
			}
			reserved, err := loadRunRecord(root, reserveContinuationInTest(t, root, session.Name).InvocationID)
			mustNoErr(t, err)
			require.Equal(t, dispatchModeResume, reserved.Mode)
			require.Equal(t, runtimeSessionID, reserved.ProviderSessionID)
		})
	}
}

// claudeAuthFailureSequence is the stream Claude emits when its login has
// expired: it rejects authentication without accepting a turn.
const claudeAuthFailureSequence = `
printf '{"type":"system","subtype":"hook_started","hook_event":"SessionStart","session_id":"%s"}\n' "$session"
printf '{"type":"system","subtype":"hook_response","hook_event":"SessionStart","session_id":"%s"}\n' "$session"
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$session"
printf '{"type":"system","subtype":"status","status":"requesting","session_id":"%s"}\n' "$session"
printf '{"type":"assistant","error":"authentication_failed","is_api_error_message":true,"session_id":"%s","message":{"model":"<synthetic>","role":"assistant","usage":{"output_tokens_details":null,"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":null,"cache_creation":{"ephemeral_1h_input_tokens":0,"ephemeral_5m_input_tokens":0},"inference_geo":null,"iterations":null,"speed":null,"fallback_credit":null},"content":[{"type":"text","text":"Failed to authenticate: this login reached its time limit and cannot be renewed"}]}}\n' "$session"
printf '{"type":"result","subtype":"success","is_error":true,"result":"Failed to authenticate: this login reached its time limit and cannot be renewed","session_id":"%s","num_turns":1,"duration_ms":65,"total_cost_usd":0,"permission_denials":[],"modelUsage":{},"model_usage_since_last_result":{},"usage":{"output_tokens_details":{"thinking_tokens":0},"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":0,"ephemeral_5m_input_tokens":0},"inference_geo":"","iterations":[],"speed":"standard","fallback_credit":null}}\n' "$session"
exit 1`

// claudeAuthFailureRepo prepares a repository whose existing Claude login file
// makes the fresh-login check defer to the stubbed claude.
func claudeAuthFailureRepo(t *testing.T) (root, bin, logPath string) {
	t.Helper()
	root = writeDispatchRepo(t, dispatchRepoConfig{})
	bin = t.TempDir()
	logPath = filepath.Join(root, "calls")
	t.Setenv("PATH", testPath(bin))
	t.Setenv("AL_TEST_LOG", logPath)
	t.Setenv("HOME", root)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_SECURESTORAGE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		t.Setenv(key, "")
	}
	writeTestFile(t, filepath.Join(root, ".claude", ".credentials.json"), `{"expired":true}`, 0o600)
	return root, bin, logPath
}

func TestClaudePreExecutionAuthFailureRecovery(t *testing.T) {
	event := func(json string) string { return `printf '` + json + `\n' "$session"` + "\n" }
	resultEvent := func(fields string) string {
		return event(`{"type":"result","subtype":"success","is_error":true,"result":"Failed to authenticate","session_id":"%s",` + fields + `}`)
	}
	result := func(fields string) string { return resultEvent(fields) + "exit 1" }
	initEvent := event(`{"type":"system","subtype":"init","session_id":"%s"}`)
	authFailed := event(`{"type":"assistant","error":"authentication_failed","session_id":"%s","message":{"role":"assistant","content":[{"type":"text","text":"Failed to authenticate"}]}}`)
	oneTurnEvent := resultEvent(`"num_turns":1`)
	oneTurn := oneTurnEvent + "exit 1"
	for _, tc := range []struct{ name, script, want string }{
		{"captured auth failure sequence", claudeAuthFailureSequence, promptNotDelivered},
		{"tool_use turn before auth failure", initEvent + event(`{"type":"assistant","session_id":"%s","parent_tool_use_id":null,"message":{"role":"assistant","content":[{"type":"tool_use","id":"tool-1","name":"Read"}]}}`) + authFailed + oneTurn, promptDelivered},
		{"streaming text before auth failure", initEvent + event(`{"type":"stream_event","session_id":"%s","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial"}}}`) + authFailed + oneTurn, statusUnknown},
		{"task activity before auth failure", initEvent + event(`{"type":"system","subtype":"task_started","session_id":"%s","task_id":"task-1","tool_use_id":"tool-1","task_type":"local_bash"}`) + authFailed + oneTurn, statusUnknown},
		{"tool hook before auth failure", initEvent + event(`{"type":"system","subtype":"hook_response","hook_event":"PostToolUse","session_id":"%s"}`) + authFailed + oneTurn, statusUnknown},
		{"unnamed hook before auth failure", initEvent + event(`{"type":"system","subtype":"hook_response","session_id":"%s"}`) + authFailed + oneTurn, statusUnknown},
		{"user prompt submit hook before auth failure", initEvent + event(`{"type":"system","subtype":"hook_response","hook_event":"UserPromptSubmit","session_id":"%s"}`) + authFailed + oneTurn, statusUnknown},
		{"system init after auth failure", initEvent + authFailed + initEvent + oneTurn, statusUnknown},
		{"malformed event before auth failure", initEvent + "printf '{broken\\n'\n" + authFailed + oneTurn, statusUnknown},
		{"auth failure carrying tool_use", initEvent + event(`{"type":"assistant","error":"authentication_failed","session_id":"%s","message":{"role":"assistant","content":[{"type":"tool_use","id":"tool-1","name":"Bash"}]}}`) + oneTurn, statusUnknown},
		{"assistant message usage", initEvent + event(`{"type":"assistant","error":"authentication_failed","session_id":"%s","message":{"role":"assistant","usage":{"input_tokens":5,"output_tokens":0},"content":[{"type":"text","text":"Failed to authenticate"}]}}`) + oneTurn, statusUnknown},
		{"other structured error", initEvent + event(`{"type":"assistant","error":"rate_limit","session_id":"%s","message":{"role":"assistant","content":[{"type":"text","text":"Rate limit exceeded"}]}}`) + oneTurn, statusUnknown},
		{"auth failure superseded by rate_limit result", initEvent + authFailed + event(`{"type":"assistant","error":"rate_limit","session_id":"%s","message":{"role":"assistant","content":[{"type":"text","text":"Rate limit exceeded"}]}}`) + oneTurn, statusUnknown},
		{"auth failure superseded by streamed text", initEvent + authFailed + event(`{"type":"stream_event","session_id":"%s","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"recovered"}}}`) + oneTurn, statusUnknown},
		{"auth failure superseded by deferred interim result", initEvent + event(`{"type":"system","subtype":"task_started","session_id":"%s","task_id":"task-1","tool_use_id":"tool-1","task_type":"local_bash"}`) + authFailed + event(`{"type":"result","subtype":"success","is_error":false,"result":"interim answer","session_id":"%s","num_turns":1}`) + event(`{"type":"system","subtype":"task_notification","session_id":"%s","task_id":"task-1","status":"failed"}`) + oneTurn, promptDelivered},
		{"foreign session auth failure", initEvent + `printf '{"type":"assistant","error":"authentication_failed","session_id":"other","message":{"role":"assistant","content":[{"type":"text","text":"Failed to authenticate"}]}}\n'` + "\n" + oneTurn, statusUnknown},
		{"nested subagent auth failure", initEvent + event(`{"type":"assistant","error":"authentication_failed","parent_tool_use_id":"child","session_id":"%s","message":{"role":"assistant","content":[{"type":"text","text":"Failed to authenticate"}]}}`) + oneTurn, statusUnknown},
		{"auth failure without result", initEvent + authFailed + "exit 1", statusUnknown},
		{"provider killed without result after auth failure", initEvent + authFailed + "kill -KILL $$", statusUnknown},
		{"error subtype without is_error", initEvent + authFailed + event(`{"type":"result","subtype":"error_during_execution","is_error":false,"result":"Failed to authenticate","session_id":"%s","num_turns":1}`) + "exit 1", statusUnknown},
		{"error_during_execution with is_error", initEvent + authFailed + event(`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Failed to authenticate","session_id":"%s","num_turns":1}`) + "exit 1", statusUnknown},
		{"more than one turn", initEvent + authFailed + result(`"num_turns":2`), statusUnknown},
		{"token usage", initEvent + authFailed + result(`"num_turns":1,"usage":{"input_tokens":12,"output_tokens":0}`), statusUnknown},
		{"cost", initEvent + authFailed + result(`"num_turns":1,"total_cost_usd":0.01`), statusUnknown},
		{"denied tool call", initEvent + authFailed + result(`"num_turns":1,"permission_denials":[{"tool_name":"Bash","tool_use_id":"tool-1"}]`), statusUnknown},
		{"server tool use", initEvent + authFailed + result(`"num_turns":1,"usage":{"server_tool_use":{"web_search_requests":1,"web_fetch_requests":0}}`), statusUnknown},
		{"nested thinking tokens usage", initEvent + authFailed + result(`"num_turns":1,"usage":{"output_tokens_details":{"thinking_tokens":5}}`), statusUnknown},
		{"per-model web search usage", initEvent + authFailed + result(`"num_turns":1,"modelUsage":{"claude-opus-5-5":{"webSearchRequests":1,"contextWindow":200000}}`), statusUnknown},
		{"usage iterations", initEvent + authFailed + result(`"num_turns":1,"usage":{"iterations":[{"type":"message","input_tokens":12,"output_tokens":4}]}`), statusUnknown},
		{"trailing malformed event after auth failure", initEvent + authFailed + oneTurnEvent + "printf '{broken\\n'\nexit 1", statusUnknown},
		{"trailing activity after auth failure", initEvent + authFailed + oneTurnEvent + event(`{"type":"system","subtype":"task_notification","session_id":"%s","task_id":"task-1","status":"completed"}`) + "exit 1", statusUnknown},
		{"trailing empty object after auth failure", initEvent + authFailed + oneTurnEvent + "printf '{}\\n'\nexit 1", statusUnknown},
		{"provider killed by signal after auth failure", initEvent + authFailed + oneTurnEvent + "kill -KILL $$", statusUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, bin, logPath := claudeAuthFailureRepo(t)
			writeDispatchProviderStub(t, bin, "claude", stubClaudeSession+tc.script)
			launch, wait := trackWorktreeDispatchWorkers(t)

			var out bytes.Buffer
			mustNoErr(t, Start(StartOptions{Root: root, WorkDir: root, Agent: AgentClaude, Prompt: "first", Stdout: &out, launchWorker: launch}))
			first := decodeResultJSON(t, out.Bytes())
			wait()

			out.Reset()
			mustNoErr(t, Inspect(InspectRequest{Root: root, InvocationID: first.InvocationID, Stdout: &out}))
			var got InspectResult
			mustNoErr(t, json.Unmarshal(out.Bytes(), &got))
			require.Equal(t, dispatchStateFailed, got.State)
			require.True(t, got.TerminationConfirmed)
			require.Equal(t, tc.want, got.PromptDelivery)
			require.Equal(t, tc.want == promptDelivered, got.ResumableSessionConfirmed)
			wantFailureKind := FailureKindAuthRequired
			if strings.Contains(tc.name, "superseded") ||
				strings.Contains(tc.name, "without result") ||
				tc.name == "other structured error" ||
				tc.name == "foreign session auth failure" ||
				tc.name == "nested subagent auth failure" {
				wantFailureKind = ""
			}
			require.Equal(t, wantFailureKind, got.FailureKind)

			if tc.want == statusUnknown {
				requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &first.Handle}), ExitContinuationAcceptanceUnknown)
				return
			}
			res := reserveContinuationInTest(t, root, first.Handle)
			writeDispatchProviderStub(t, bin, "claude", stubClaudeOK)
			mustNoErr(t, Continue(ContinueOptions{Root: root, WorkDir: root, Reservation: &res.InvocationID, Prompt: "retry after re-auth", launchWorker: launch}))
			wait()

			out.Reset()
			mustNoErr(t, Wait(WaitRequest{Root: root, ID: first.Handle, Stdout: &out}))
			require.Equal(t, dispatchStateCompleted, decodeResultJSON(t, out.Bytes()).State)
			// Only a proven rejection retries fresh; a delivered turn resumes.
			if tc.want == promptNotDelivered {
				assertFileDoesNotContain(t, logPath, "--resume")
			} else {
				assertFileContains(t, logPath, "--resume")
			}
		})
	}
}

func TestClaudeContinuationAuthFailurePreservesSession(t *testing.T) {
	root, bin, logPath := claudeAuthFailureRepo(t)
	writeDispatchProviderStub(t, bin, "claude", stubClaudeOK)
	launch, wait := trackWorktreeDispatchWorkers(t)

	var out bytes.Buffer
	mustNoErr(t, Start(StartOptions{Root: root, WorkDir: root, Agent: AgentClaude, Prompt: "turn 1", Stdout: &out, launchWorker: launch}))
	first := decodeResultJSON(t, out.Bytes())
	wait()
	session, err := loadSession(root, first.Handle)
	mustNoErr(t, err)
	require.NotEmpty(t, session.ProviderSessionID)

	writeDispatchProviderStub(t, bin, "claude", stubClaudeSession+claudeAuthFailureSequence)
	out.Reset()
	mustNoErr(t, Continue(ContinueOptions{Root: root, WorkDir: root, Handle: first.Handle, Prompt: "turn 2", Stdout: &out, launchWorker: launch}))
	second := decodeResultJSON(t, out.Bytes())
	wait()

	out.Reset()
	mustNoErr(t, Inspect(InspectRequest{Root: root, InvocationID: second.InvocationID, Stdout: &out}))
	var failed InspectResult
	mustNoErr(t, json.Unmarshal(out.Bytes(), &failed))
	require.Equal(t, dispatchStateFailed, failed.State)
	require.Equal(t, FailureKindAuthRequired, failed.FailureKind)
	require.Equal(t, statusUnknown, failed.PromptDelivery)
	require.True(t, failed.ResumableSessionConfirmed)

	// After re-authentication the handle resumes the session it already had.
	res := reserveContinuationInTest(t, root, first.Handle)
	reserved, err := loadRunRecord(root, res.InvocationID)
	mustNoErr(t, err)
	require.Equal(t, dispatchModeResume, reserved.Mode)
	require.Equal(t, session.ProviderSessionID, reserved.ProviderSessionID)
	assertFileContains(t, logPath, "--resume "+session.ProviderSessionID)
}

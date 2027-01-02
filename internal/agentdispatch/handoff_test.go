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
	"regexp"
	"strings"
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

// Muse's event stream for a root run that answers "final".
const (
	museRoot     = `{"schema_version":1,"stream":{"kind":"session","id":"` + runtimeSessionID + `"},"payload":{"command_id":"r","run_stream":{"kind":"run","id":"r"}`
	museLinked   = museRoot + `},"payload_type":"session.run.linked"}`
	museAnswered = museRoot + `,"terminal":"completed","text":"final"},"payload_type":"run.terminal.completed"}`
)

func TestRunnerBoundsHandoffAndCleansDescendants(t *testing.T) {
	t.Parallel()
	const session = "echo '" + museLinked + "'; "
	const gate = `while [ ! -f "$PERSIST_GATE" ]; do sleep 0.01; done; `
	const answer = session + "echo '" + museAnswered + "'; "
	const lateFailure = "echo '" + museAnswered + "'"
	for _, tc := range []struct {
		name, script string
		wantFailure  bool
		persistDelay time.Duration
	}{
		{"terminal but live", answer + `trap '' TERM; while :; do sleep 1; done`, true, 0},
		{"failure after terminal", answer + `sleep 0.05; ` + lateFailure, true, 0},
		{"stdout closed but live", `exec 1>&-; trap '' TERM; while :; do sleep 1; done`, true, 0},
		{"inherited output", answer + `sleep 60 &`, false, 0},
		{"detached output", answer + `sleep 60 >/dev/null 2>&1 &`, false, 0},
		{"exit near deadline with slow descendant cleanup", answer + `(trap '' TERM; exec sleep 60) >/dev/null 2>&1 & sleep 3`, false, 0},
		{"exit without terminal with inherited output", `sleep 60 & exit 1`, true, 0},
		{"slow persistence after exit", answer + session + gate, false, providerShutdownGrace + 2*providerTerminationGrace},
		{"slow persistence before late failure", answer + session + gate + lateFailure, true, providerShutdownGrace + 2*providerTerminationGrace},
		{"slow persistence while live", answer + session + gate + `trap '' TERM; while :; do sleep 1; done`, true, providerShutdownGrace + 2*providerTerminationGrace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			persistCalls := 0
			result, err := executeProvider(providerCommand{
				Path: "/bin/sh", Args: []string{"-c", tc.script}, Env: append(os.Environ(), "PERSIST_GATE="+filepath.Join(run.Dir, "persist-gate")), Provider: AgentMuse, SessionID: runtimeSessionID,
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
				if tc.name == "slow persistence before late failure" && !strings.Contains(err.Error(), "multiple root terminal events") {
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
	const terminalPrefix = dispatchtest.CodexServer + "answer final; finish; "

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
			script:      dispatchtest.CodexServer + `printf 'provider stderr line\n' >&2; fail '{"message":"provider refused"}'; sleep 30`,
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
	const sessionLine = museLinked + "\n"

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
			run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			fixturePath := filepath.Join(t.TempDir(), "stream.jsonl")
			writeTestFile(t, fixturePath, tc.payload, 0o600)
			wantSize := int64(len(tc.payload))
			command := providerCommand{Path: "/bin/sh", Args: []string{"-c", `cat "$1"; sleep 30`, "sh", fixturePath}, Env: os.Environ(), Provider: AgentMuse, SessionID: runtimeSessionID}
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
		run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
		if err != nil {
			t.Fatal(err)
		}
		payload := sessionLine +
			`{"type":"progress"} x` + "\n" +
			museAnswered + "\n"
		fixturePath := filepath.Join(t.TempDir(), "stream.jsonl")
		if err := os.WriteFile(fixturePath, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		result, err := executeProvider(
			providerCommand{
				Path:     "/bin/sh",
				Args:     []string{"-c", `cat "$1"`, "sh", fixturePath},
				Env:      os.Environ(),
				Provider: AgentMuse, SessionID: runtimeSessionID,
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
		{"codex/config_error", AgentCodex, checkFailed, stubCodexOK, "not_delivered", "ARGS=login status", "ARGS=app-server", ".codex/auth.json", ""},
		{"codex/signed_out", AgentCodex, codexSignedOut, stubCodexOK, "not_delivered", "ARGS=login status", "ARGS=app-server", ".codex/auth.json", FailureKindAuthRequired},
		{"claude/not_delivered", AgentClaude, noClaudeLogin, stubClaudeOK, "not_delivered", "ARGS=auth status --json", "ARGS=--print", ".claude/.credentials.json", FailureKindAuthRequired},
		{"muse/not_delivered", AgentMuse, stubMuseOK, stubMuseOK, "not_delivered", "", "", "xdg/muse/auth.json", FailureKindAuthRequired},
		{"antigravity/not_delivered", AgentAntigravity, setupFailure, antigravityStructuredOK, "not_delivered", "session/set_model", "session/prompt", "", FailureKindAuthRequired},
		{"grok/not_delivered", AgentGrok, interactive, antigravityStructuredOK, "not_delivered", "initialize", "session/new", "", FailureKindAuthRequired},
		{"claude/unknown", AgentClaude, unconfirmed, "", "unknown", "--session-id", "--resume", "", ""},
		{"claude/delivered", AgentClaude, interrupted, stubClaudeOK, "delivered", "--session-id", "--resume", "", ""},
		{"codex/custom_endpoint", AgentCodex, `echo 'Not logged in' >&2; exit 1`, stubCodexOK, "not_delivered", "ARGS=app-server", "ARGS=login status", "", ""},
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
			if tc.name == "codex/custom_endpoint" {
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
				require.NotEmpty(t, mapping.ProviderSessionID, "provisional identity")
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
result() { printf '{"type":"result","session_id":"%s","result":"%s","is_error":false,"num_turns":1}\n' "$session" "$1"; }
init() { printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$session"; }
steered() { IFS= read -r line || exit 3; line=${line#*'"content":"'}; line=${line%%'"'*}; }
case "$*" in *--resume*) result "$prompt"; exit ;; esac
printf '{"type":"assistant","session_id":"%s","message":{"content":[{"type":"tool_use","name":"Bash","id":"t"}]}}\n' "$session"
`
	const claudeTask = `printf '{"type":"system","subtype":"task_started","session_id":"%s","task_id":"b","tool_use_id":"t","task_type":"local_bash"}\n' "$session"
result waiting; exec sleep 60`
	const codex = dispatchtest.CodexServer + `[ "$prompt" = first ] || { answer "$prompt"; finish; exit; }
IFS= read -r line || exit 3
case "$line" in *'"expectedTurnId":"turn-1"'*) ;; *) exit 3 ;; esac
correction=${line#*'"text":"'}; correction=${correction%%'"'*}
`
	const muse = dispatchtest.MuseServer + `[ "$prompt" = first ] || { answer "$prompt"; finish; exit; }
`
	const museReceive = `receive
case "$line" in *'"method":"turn/steer"'*'"expectedTurnId":"'"$turn"'"'*) ;; *) exit 3 ;; esac
correction=$(field text); steer=$(field commandId)
accept() { reply '"result":{"status":"accepted","turnId":"'"$turn"'"}'; }
read_steer() { item completed userMessage u ',"commandId":"'"$steer"'"'; answer "$correction"; finish; cat >/dev/null; }
log_steer() { cause=$steer; record run inbox_item_queued; record run inbox_item_drained ',"item_id":"q"'
record run assistant_message_committed ',"text":"'"$correction"'"'; record run terminal ',"terminal":"completed"'; }
`
	const museSteered, museLost = muse + museReceive, `note session/viewHealthChanged '"health":"unavailable"'; `
	for _, tc := range []struct{ name, agent, body, ready, delivery, answer, failure string }{
		{"claude same turn", AgentClaude, claude + `steered; result "$line"; cat >/dev/null`, `"Activity":"assistant"`, "native", "correction", ""},
		{"claude next turn", AgentClaude, claude + `steered; result superseded; init; result "$line"; cat >/dev/null`, `"Activity":"assistant"`, "native", "correction", ""},
		{"claude next turn without a result", AgentClaude, claude + `steered; result superseded; init; cat >/dev/null`, `"Activity":"assistant"`, "native", "", "without required terminal result"},
		{"claude stays open after its answer", AgentClaude, claude + `steered; result "$line"; exec sleep 60`, `"Activity":"assistant"`, "native", "", "did not exit and close output streams"},
		{"claude background task", AgentClaude, claude + claudeTask, claudeWaitingForTasks, "continuation", "correction", ""},
		{"codex same turn", AgentCodex, codex + `reply '"result":{"turnId":"turn-1"}'; answer "$correction"; finish`, rpcTurnStarted, "native", "correction", ""},
		{"codex cannot steer", AgentCodex, codex + `reply '"error":{"code":-32601,"message":"unknown method"}'; exec sleep 60`, rpcTurnStarted, "continuation", "correction", ""},
		{"muse same turn", AgentMuse, museSteered + `accept; read_steer`, rpcTurnStarted, "native", "correction", ""},
		{"muse next turn", AgentMuse, museSteered + `accept; answer superseded; finish; begin "$steer"; read_steer`, rpcTurnStarted, "native", "correction", ""},
		{"muse next turn with a command left open", AgentMuse, museSteered + `item started toolCall t; accept; answer superseded; finish; begin "$steer"; item completed toolCall t; read_steer`, rpcTurnStarted, "native", "correction", ""},
		{"muse never reads the prompt", AgentMuse, museSteered + `item started toolCall t; accept; answer superseded; finish; exec sleep 60`, rpcTurnStarted, "native", "", "without reading a steering prompt"},
		{"muse reads the prompt after it loses its view", AgentMuse, museSteered + `accept; record run started; log_steer; ` + museLost + `cat >/dev/null`, rpcTurnStarted, "native", "correction", ""},
		{"muse loses its view before the prompt", AgentMuse, muse + `record run started; ` + museLost + museReceive + `accept; log_steer; cat >/dev/null`, museLogActivity, "native", "correction", ""},
		{"muse background task", AgentMuse, muse + `item started toolCall t; answer waiting; finish; exec sleep 60`, museWaitingForBackground, "continuation", "correction", ""},
		{"muse background task loses its view", AgentMuse, muse + `record run started; record task proposed ',"task_id":"t","task_kind":"tool.bash"'; record run terminal ',"terminal":"completed"'
item started toolCall t; answer waiting; finish; ` + museLost + `exec sleep 60`, museLogActivity, "continuation", "correction", ""},
		{"muse turn just ended", AgentMuse, museSteered + `reply '"error":{"code":-32030,"message":"rejected","data":{"reason":"already_terminal"}}'; answer first; finish`, rpcTurnStarted, "", "first", ""},
		{"muse cannot steer", AgentMuse, museSteered + `reply '"error":{"code":-32601,"message":"unknown method"}'; exec sleep 60`, rpcTurnStarted, "continuation", "correction", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, bin, _ := workerTestRepo(t, tc.agent)
			writeDispatchProviderStub(t, bin, tc.agent, tc.body)
			launch, wait := trackWorktreeDispatchWorkers(t)
			workDir := filepath.Join(root, "sub")
			mustNoErr(t, os.Mkdir(workDir, 0o700))
			first := mustStart(t, StartOptions{Root: root, WorkDir: workDir, Agent: tc.agent, Prompt: "first", launchWorker: launch})
			events := filepath.Join(filepathForRun(root, first.InvocationID), "provider.events")
			require.Eventually(t, func() bool {
				return fileContains(events, tc.ready) && mustLoadRun(t, root, first.InvocationID).PromptDelivery == promptDelivered
			}, 15*time.Second, 10*time.Millisecond)

			opts := SteerOptions{ID: first.Handle, ContinueOptions: ContinueOptions{Root: root, WorkDir: root, Prompt: "correction", launchWorker: launch}}
			if tc.agent == AgentMuse && tc.ready == museWaitingForBackground {
				// A continuation would exceed Muse's 10 MiB JSON line limit.
				// Refuse it before stopping the run, then try a valid correction.
				tooLong := opts
				tooLong.Prompt = strings.Repeat(`"`, 6<<20)
				_, err := SteerInvocation(tooLong)
				requireDispatchExitCode(t, err, ExitUsage)
				require.ErrorContains(t, err, errMuseInputTooLong.Error())
				require.Equal(t, dispatchStateRunning, mustLoadRun(t, root, first.InvocationID).State)
			}
			if tc.delivery == "" {
				_, err := SteerInvocation(opts)
				require.ErrorContains(t, err, "finishing its turn")
				wait()
				assertFileContains(t, mustWait(t, WaitRequest{Root: root, InvocationID: first.InvocationID}).ResultPath, tc.answer)
				return
			}
			steered := mustDispatch[Result](t, func(w io.Writer) error {
				opts.Stdout = w
				return Steer(opts)
			})
			require.Equal(t, tc.delivery, steered.Delivery)
			require.Equal(t, first.Handle, steered.Handle)
			require.False(t, steered.TerminationConfirmed)
			wantRuns := 1
			if tc.delivery == "native" {
				require.Equal(t, first.InvocationID, steered.InvocationID)
			} else {
				wantRuns = 2
				stopped := mustLoadRun(t, root, first.InvocationID)
				require.Equal(t, dispatchStateCancelled, stopped.State)
				require.True(t, stopped.TerminationConfirmed)
				next := mustLoadRun(t, root, steered.InvocationID)
				require.Equal(t, first.InvocationID, next.PreviousRunID)
				require.Equal(t, workDir, next.WorkDir, "the continuation moved to the caller's directory")
				// Another request that was about to stop the same run starts nothing.
				late := SteerOptions{ContinueOptions: ContinueOptions{Context: t.Context(), Root: root}}
				_, err := (CancelRequest{Root: root}).cancel(first.InvocationID, late.checkStoppable)
				require.ErrorContains(t, err, "already ended (cancelled)")
			}
			wait()
			done, err := WaitInvocation(WaitRequest{Root: root, InvocationID: steered.InvocationID})
			mustNoErr(t, err)
			if tc.failure != "" {
				require.Equal(t, dispatchStateFailed, done.State)
				require.Contains(t, done.Error, tc.failure)
				return
			}
			require.Equal(t, dispatchStateCompleted, done.State, done.Error)
			assertFileContains(t, done.ResultPath, tc.answer)
			runs, err := os.ReadDir(dispatchRunPath(root))
			mustNoErr(t, err)
			require.Len(t, runs, wantRuns)
		})
	}
}

// Start with a resumable invocation and capture any continuation worker.
func newSteerTestRun(t *testing.T, setup func(*dispatchRun)) (*dispatchRun, SteerOptions, *capturedWorker) {
	t.Helper()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newWaitTestRun(t, root)
	session.ProviderSessionID, session.State = runtimeSessionID, sessionStateDurable
	session.Model, session.ReasoningEffort = "gpt-test", "high"
	mustNoErr(t, persistSession(root, session))
	r := &run.Record
	r.State, r.PromptDelivery, r.ProviderSessionID = dispatchStateRunning, promptDelivered, runtimeSessionID
	r.SupervisorPID, r.SupervisorStartIdentity = os.Getpid(), ownedprocess.StartIdentity(os.Getpid())
	setup(run)
	mustNoErr(t, writeRunRecord(run.Dir, r))
	stop, err := run.listenForSteering(root)
	mustNoErr(t, err)
	t.Cleanup(func() { stop(); _ = removeSessionMCPRuntimeDir(run.Dir) })
	var worker capturedWorker
	opts := testContinueOpts(root, session.Name, "correction", captureWorker(t, &worker))
	return run, SteerOptions{ContinueOptions: opts}, &worker
}

func TestSteerRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*dispatchRun)
	}{
		{"completed", "already ended (completed)", func(r *dispatchRun) { settleRecord(&r.Record, dispatchStateCompleted, recoveryResumeRequired) }},
		{"isolated Codex", "cannot be steered", func(r *dispatchRun) { r.Record.Sandbox = SandboxIsolated }},
		{"prompt not confirmed", "retry shortly", func(r *dispatchRun) { r.Record.PromptDelivery = statusUnknown }},
		{"session not confirmed", "retry shortly", func(r *dispatchRun) { r.Record.ProviderSessionID = "" }},
		{"turn just ended", "finishing its turn", func(r *dispatchRun) { r.steering.close(true) }},
		{"partial write", "may or may not have been delivered", func(r *dispatchRun) {
			r.steering.send = func(string) (int, <-chan steerReply, error) { return 1, nil, errors.New("broken pipe") }
		}},
		{"prompt refused", "its provider refused the steering prompt", func(r *dispatchRun) {
			answer := make(chan steerReply, 1)
			answer <- steerReply{Outcome: steerRefused}
			r.steering.send = func(string) (int, <-chan steerReply, error) { return 1, answer, nil }
		}},
		{"continuation blocked", "is still running", func(*dispatchRun) {}},
		{"request ended before the stop", "is still running", func(*dispatchRun) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, opts, worker := newSteerTestRun(t, tc.change)
			switch tc.name {
			case "continuation blocked":
				opts.LookPath = func(string) (string, error) { return "", exec.ErrNotFound }
			case "request ended before the stop":
				ctx, expire := context.WithCancel(t.Context())
				opts.Context = ctx
				opts.BeforeProvider = func(context.Context, string) (func(), error) { return expire, nil }
			}
			_, err := SteerInvocation(opts)
			require.ErrorContains(t, err, tc.want)
			requireDispatchExitCode(t, err, ExitUnavailable)
			require.Equal(t, run.Record.State, mustLoadRun(t, opts.Root, run.Record.ID).State)
			require.Empty(t, worker.runID)
			runs, err := os.ReadDir(dispatchRunPath(opts.Root))
			mustNoErr(t, err)
			require.Len(t, runs, 1)
		})
	}
}

// An unwritten prompt can continue only the invocation that steer stopped.
// The continuation worker must wait for publication.
func TestSteerFallback(t *testing.T) {
	for _, tc := range []struct {
		name, want        string
		delayed, advanced bool
		stdout            io.Writer
		code              int
	}{
		{"confirmed immediately", "", false, false, io.Discard, 0},
		{"confirmed later", "", true, false, io.Discard, 0},
		{"already continued", "advanced to invocation", true, true, io.Discard, ExitUnavailable},
		{"timeout", "termination is not confirmed", true, false, io.Discard, ExitTargetFailure},
		{"publication failed", "write failed", false, false, failingWriter{}, ExitTargetFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, opts, worker := newSteerTestRun(t, func(run *dispatchRun) {
				run.Record.ProviderLaunchIntent = tc.delayed
				run.steering.send = func(string) (int, <-chan steerReply, error) { return 0, nil, errors.New("broken pipe") }
			})
			root, id := opts.Root, run.Record.ID
			opts.Stdout = tc.stdout
			timeout := tc.delayed && tc.code == ExitTargetFailure
			if timeout {
				old := steerTerminationTimeout
				defer func() { steerTerminationTimeout = old }()
				steerTerminationTimeout = 20 * time.Millisecond
			}
			steered := make(chan error, 1)
			go func() { steered <- Steer(opts) }()
			if tc.delayed && !timeout {
				waitForRunState(t, root, id, dispatchStateCancelled, 15*time.Second)
				if tc.advanced {
					next := newSkillTestRun(t, root, AgentCodex, dispatchModeResume)
					next.Record.Name, next.Record.ProviderSessionID = opts.Handle, runtimeSessionID
					settleRecord(&next.Record, dispatchStateCompleted, recoveryResumeRequired)
					mustNoErr(t, writeRunRecord(next.Dir, &next.Record))
					session := mustLoadSession(t, root, opts.Handle)
					session.RunID, session.ActiveRunID = next.Record.ID, next.Record.ID
					mustNoErr(t, persistSession(root, session))
				}
				mustUpdateRun(t, root, id, func(r *RunRecord) {
					r.ProviderLaunchIntent = false
					settleRecord(r, r.State, r.RecoveryState)
				})
			}
			err := <-steered
			require.Equal(t, dispatchStateCancelled, mustLoadRun(t, root, id).State)
			if tc.want == "" {
				mustNoErr(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
				requireDispatchExitCode(t, err, tc.code)
			}
			if timeout || tc.advanced {
				require.Empty(t, worker.runID)
				return
			}
			authorized, _ := worker.gate.Read(make([]byte, 1))
			require.Equal(t, tc.want == "", authorized == 1)
		})
	}
}

func TestSteerPrivateSocket(t *testing.T) {
	written, delivered := make(chan struct{}, 1), make(chan steerReply, 1)
	run, opts, worker := newSteerTestRun(t, func(run *dispatchRun) {
		run.steering.send = func(string) (int, <-chan steerReply, error) {
			written <- struct{}{}
			return 1, delivered, nil
		}
	})
	dir, err := sessionRuntime.Dir(run.Dir)
	mustNoErr(t, err)
	info, err := os.Stat(filepath.Join(dir, steerSocketFile))
	mustNoErr(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	mustNoErr(t, os.Chmod(dir, 0o755)) // #nosec G302 -- unsafe mode under test.
	_, err = SteerInvocation(opts)
	requireDispatchExitCode(t, err, ExitConfig)
	require.ErrorContains(t, err, "want 0700")
	require.Equal(t, dispatchStateRunning, mustLoadRun(t, opts.Root, run.Record.ID).State)

	require.Empty(t, written)
	_, err = sessionRuntime.EnsureDir(run.Dir)
	mustNoErr(t, err)
	// A cancellation can win between the write and acknowledgement.
	steered := make(chan error, 1)
	go func() { _, err := SteerInvocation(opts); steered <- err }()
	<-written
	_, err = CancelInvocation(CancelRequest{Root: opts.Root, InvocationID: run.Record.ID})
	mustNoErr(t, err)
	delivered <- steerReply{Outcome: steerDelivered}
	err = <-steered
	requireDispatchExitCode(t, err, ExitUnavailable)
	require.ErrorContains(t, err, "was cancelled after it took")
	require.Equal(t, dispatchStateCancelled, mustLoadRun(t, opts.Root, run.Record.ID).State)
	require.Empty(t, worker.runID)
}

// A write wins the race or is refused. No queued prompt may be written after
// the turn closes or cancellation has been recorded.
func TestSteerRaces(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent string
		late  steerOutcome
	}{{AgentCodex, steerFinishing}, {AgentCodex, steerCancelled}, {AgentMuse, steerFinishing}, {AgentMuse, steerCancelled}} {
		t.Run(tc.agent+" "+string(tc.late), func(t *testing.T) {
			late, root := tc.late, t.TempDir()
			run, _ := newWaitTestRun(t, root)
			id := run.Record.ID
			mustUpdateRun(t, root, id, func(r *RunRecord) { r.State = dispatchStateRunning; r.SupervisorPID = os.Getpid() })
			var written atomic.Int32
			started := make(chan struct{})
			client := newTurnClient(nil, providerCommand{UseMSP: tc.agent == AgentMuse}, root, run, nil)
			client.session, client.turnID = "t", "u"
			client.stdin = nopCloseWriter{dispatchTestWriter(func(data []byte) (int, error) {
				if written.Add(1) == 1 {
					close(started)
				}
				if mustLoadRun(t, root, id).State == dispatchStateCancelled {
					t.Error("wrote a prompt after cancellation")
				}
				var req acpJSONRPCMessage
				if err := json.Unmarshal(data, &req); err != nil {
					return 0, err
				}
				go client.answerSteer(acpJSONRPCMessage{ID: req.ID, Result: json.RawMessage(`{"status":"accepted","turnId":"u"}`)})
				return len(data), nil
			})}
			run.steering.open(client.handler.sendSteer)
			stop, err := run.listenForSteering(root)
			mustNoErr(t, err)
			dir, err := sessionRuntime.Dir(run.Dir)
			mustNoErr(t, err)
			replies := make(chan steerOutcome, 16)
			for range cap(replies) {
				go func() {
					reply, err := requestSteer(t.Context(), run.Dir, "correction")
					if err != nil {
						t.Error(err)
					}
					replies <- reply.Outcome
				}()
			}
			<-started
			if late == steerCancelled {
				// Record cancellation but leave the socket up for queued callers.
				_, _, _, err = beginCancellation(root, id, nil)
				mustNoErr(t, err)
			} else {
				run.steering.close(true)
			}
			atEnd, delivered := written.Load(), int32(0)
			for range cap(replies) {
				if outcome := <-replies; outcome == steerDelivered {
					delivered++
				} else {
					require.Equal(t, late, outcome)
				}
			}
			stop()
			require.Equal(t, late, run.steer(root, "late").Outcome)
			if muse, ok := client.handler.(*museClient); ok && late == steerCancelled {
				require.ErrorContains(t, muse.startTurn(textInput("late")), "cancelled")
			}
			require.Equal(t, atEnd, written.Load())
			require.Equal(t, atEnd, delivered)
			require.NoDirExists(t, dir)
		})
	}
}

// Outstanding steers can be answered out of order and after turn/completed.
// A missing reply must never cause automatic redelivery.
func TestNativeSteerOutcomes(t *testing.T) {
	const codex = `{"id":1,"result":{}}
{"id":2,"result":{"thread":{"id":"t"}}}
{"id":3,"result":{"turn":{"id":"u"}}}
{"method":"turn/started","params":{"threadId":"t","turn":{"id":"u"}}}
{"id":5,"result":null}
{"id":4,"result":{"turnId":"other"}}
{"id":6,"error":{"code":-32602,"message":"private text"}}
{"id":7,"error":{"code":-32603,"message":"private text"}}
{"method":"item/completed","params":{"threadId":"t","turnId":"u","item":{"type":"agentMessage","text":"final"}}}
{"method":"turn/completed","params":{"threadId":"t","turn":{"id":"u","status":"completed"}}}
{"id":9,"error":{"code":-32600,"message":"private text"}}
{"id":8,"result":{"turnId":"u"}}
`
	const muse = `{"id":1,"result":{"schema":{"version":1}}}
{"id":2,"result":{"session":{"sessionId":"t"}}}
{"id":3,"result":{"status":"accepted","turnId":"u"}}
{"method":"turn/started","params":{"sessionId":"t","turnId":"u"}}
{"id":5,"result":{"status":"rejected","turnId":"u"}}
{"id":4,"result":{"status":"accepted","turnId":"other"}}
{"id":6,"error":{"code":-32602,"message":"private text"}}
{"id":7,"error":{"code":-32030,"message":"private text","data":{"reason":"private text"}}}
{"method":"turn/completed","params":{"sessionId":"t","turnId":"u","terminal":"completed"}}
{"id":9,"error":{"code":-32030,"message":"private text","data":{"reason":"already_terminal"}}}
{"id":8,"result":{"status":"accepted","turnId":"u"}}
`
	codexWant := []steerOutcome{steerUnknown, steerUnknown, steerRefused, steerUnknown, steerDelivered, steerFinishing, steerUnknown}
	// Muse rejects a prompt only if no turn has it.
	museWant := []steerOutcome{steerUnknown, steerUnavailable, steerRefused, steerUnavailable, steerDelivered, steerFinishing, steerUnknown}
	uuidV7 := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`)
	for _, tc := range []struct{ agent, frames, tail, wantErr string }{
		{AgentCodex, codex, "", ""},
		{AgentCodex, codex, "{broken", "decode ACP JSON-RPC frame"},
		{AgentMuse, muse, "", errRPCStdoutClosed.Error()}, // while waiting for the turn that reads the prompt
		{AgentMuse, muse, "{broken", "decode ACP JSON-RPC frame"},
	} {
		command, want := providerCommand{}, codexWant
		sentSteer := `"method":"turn/steer","params":{"expectedTurnId":"u","input":[{"text":"correction","type":"text"}],"threadId":"t"}`
		if tc.agent == AgentMuse {
			command, want = providerCommand{UseMSP: true, SessionID: "t"}, museWant
			sentSteer = `"method":"turn/steer","params":{"commandId":"v7","expectedTurnId":"u","input":[{"text":"correction","type":"text"}],"sessionId":"t"}`
		}
		root := t.TempDir()
		run, _ := newWaitTestRun(t, root)
		var sent bytes.Buffer
		replies := make([]<-chan steerReply, len(want))
		err := runTurnDispatch(nopCloseWriter{&sent}, strings.NewReader(tc.frames+tc.tail), io.Discard, command, nil, root, run, func(event providerEvent) error {
			if event.Activity == rpcTurnStarted {
				for i := range replies {
					_, replies[i] = run.steering.write("correction")
				}
			}
			return nil
		}, &atomic.Bool{})
		if tc.wantErr == "" {
			mustNoErr(t, err)
		} else {
			require.ErrorContains(t, err, tc.wantErr)
		}
		require.Contains(t, uuidV7.ReplaceAllString(sent.String(), "v7"), sentSteer)
		for i, reply := range replies {
			require.Len(t, reply, 1)
			require.Equal(t, want[i], (<-reply).Outcome)
		}
		require.NotContains(t, readTestFile(t, filepath.Join(run.Dir, workerLogFile)), "private text")
		require.Equal(t, steerFinishing, run.steer(root, "late").Outcome)
	}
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
			root, bin, log := workerTestRepo(t, AgentClaude)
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
				_, _, _, err := beginCancellation(root, first.InvocationID, nil)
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

// workerTestRepo gives the stubbed provider an existing login.
func workerTestRepo(t *testing.T, agent string) (root, bin, logPath string) {
	t.Helper()
	root = writeDispatchRepo(t, dispatchRepoConfig{})
	bin = t.TempDir()
	logPath = filepath.Join(root, "calls")
	t.Setenv("PATH", testPath(bin))
	t.Setenv("AL_TEST_LOG", logPath)
	t.Setenv("HOME", root)
	if agent == AgentMuse {
		t.Setenv("XDG_CONFIG_HOME", root)
		writeTestFile(t, filepath.Join(root, "muse", "auth.json"), "{}", 0o600)
		replaceDispatchConfigText(t, root, "[agents.muse]\nenabled = false", "[agents.muse]\nenabled = true")
		return root, bin, logPath
	}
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
			root, bin, logPath := workerTestRepo(t, AgentClaude)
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
	root, bin, logPath := workerTestRepo(t, AgentClaude)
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

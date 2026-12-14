package agentdispatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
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
			var gate *os.File
			launcher := func(string, string, string) (launchedWorker, error) {
				read, write, err := os.Pipe()
				if err != nil {
					return launchedWorker{}, err
				}
				gate = read
				t.Cleanup(func() { _ = read.Close() })
				return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
			}
			var out bytes.Buffer
			if err := Start(StartOptions{
				Root: root, WorkDir: root, Agent: AgentAntigravity, Prompt: "handoff", Stdout: &out,
				Env: os.Environ(), LookPath: mockLookPath(binDir), launchWorker: launcher,
				VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentAntigravity], nil },
			}); err != nil {
				t.Fatal(err)
			}
			var response Result
			if err := json.Unmarshal(out.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			session, err := loadSession(root, response.Handle)
			if err != nil {
				t.Fatal(err)
			}
			if err := RunWorker(root, session.RunID, gate); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("worker failure = %v, want %q", err, tc.reason)
			}
			out.Reset()
			requireDispatchExitCode(t, Wait(WaitRequest{Root: root, ID: session.Name, Stdout: &out}), ExitTargetFailure)
			if err := json.Unmarshal(out.Bytes(), &response); err != nil || response.State != dispatchStateFailed || response.ResultPath != "" || response.PromptDelivery != tc.delivery {
				t.Fatalf("failed handoff published a result or wrong delivery: %s, %v", out.String(), err)
			}
			session, err = loadSession(root, session.Name)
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
				VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentAntigravity], nil },
			}); err != nil {
				t.Fatal(err)
			}
			session, err = loadSession(root, session.Name)
			if err != nil {
				t.Fatal(err)
			}
			if err := RunWorker(root, session.RunID, gate); err != nil {
				t.Fatal(err)
			}
			assertFileHasACPSessionResume(t, filepath.Join(root, "provider-args"), id)
			out.Reset()
			if err := Wait(WaitRequest{Root: root, ID: session.Name, Stdout: &out}); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(out.Bytes(), &response); err != nil || response.State != dispatchStateCompleted {
				t.Fatalf("continued handoff = %s, %v", out.String(), err)
			}
			answer, err := os.ReadFile(response.ResultPath) // #nosec G304 -- test-owned dispatch result.
			if err != nil || string(answer) != "continued" {
				t.Fatalf("continued answer = %q, %v", answer, err)
			}
		})
	}
}

func TestContinueWithoutIdentityRequiresProvenSafeRetry(t *testing.T) {
	for _, recovery := range []string{recoveryAcceptanceUnknown, recoveryResumeRequired, recoveryRetrySafe} {
		t.Run(recovery, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			run, session := newWaitTestRun(t, root)
			session.ProviderSessionID = ""
			session.State = sessionStatePending
			if err := persistSession(root, session); err != nil {
				t.Fatal(err)
			}
			run.Record.State = dispatchStateFailed
			run.Record.RecoveryState = recovery
			now := time.Now().UTC()
			run.Record.CompletedAt = &now
			if err := writeRunRecord(run.Dir, &run.Record); err != nil {
				t.Fatal(err)
			}
			if err := releaseConversation(root, run.Record); err != nil {
				t.Fatal(err)
			}
			// An inactive mapping alone cannot establish that the worker stopped.
			if recovery == recoveryRetrySafe {
				requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &session.Name}), ExitUnavailable)
			}
			if _, err := persistConfirmedTermination(run.Dir); err != nil {
				t.Fatal(err)
			}
			launched := false
			err := Continue(ContinueOptions{
				Root: root, WorkDir: root, Handle: session.Name, Prompt: "retry", Env: []string{}, LookPath: alwaysFound,
				VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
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
	const session = `printf '{"type":"thread.started","thread_id":"` + runtimeSessionID + `"}\n'; `
	const gate = `while [ ! -f "$PERSIST_GATE" ]; do sleep 0.01; done; `
	const answer = session + `printf '{"type":"agent_message","message":"final"}\n{"type":"turn.completed"}\n'; `
	for _, tc := range []struct {
		name, script string
		wantFailure  bool
		persistDelay time.Duration
	}{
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
					if tc.persistDelay > 0 && !providerProcessGroupDead(run.Record.ProcessGroupID) && !processIsZombie(run.Record.PID) {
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
			if !providerProcessGroupDead(run.Record.ProcessGroupID) {
				t.Fatalf("handoff left live descendants in group %d (recorded identity %q, current identity %q, reused %t): %v", run.Record.ProcessGroupID, run.Record.ProcessStartIdentity, processStartIdentity(run.Record.PID), providerProcessGroupReused(run.Record), err)
			}
		})
	}
}

func TestRunnerLargePromptWithInheritedStdin(t *testing.T) {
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
	if !providerProcessGroupDead(run.Record.ProcessGroupID) {
		t.Fatal("provider left an stdin-holding descendant alive")
	}
	files, err := filepath.Glob(filepath.Join(run.Dir, "provider-stdin-*"))
	if err != nil || len(files) != 0 {
		t.Fatalf("private prompt was left on disk: %v, %v", files, err)
	}
}

func TestAntigravityIdentityEvidenceSurvivesPersistenceFailure(t *testing.T) {
	for _, expected := range []string{"", runtimeSessionID} {
		t.Run("expected="+expected, func(t *testing.T) {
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
			record, loadErr := loadRunRecord(root, run.Record.ID)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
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
		name           string
		script         string
		wantPrimary    string
		waitForEvent   string
		triggerFromEnd bool
	}{
		{
			name:           "abandon unproven with open stderr",
			script:         terminalPrefix + `exec 1>&-; printf 'provider stderr line\n' >&2; sleep 30`,
			waitForEvent:   `"complete"`,
			triggerFromEnd: true,
		},
		{
			name:           "abandon unproven with open stdout and stderr",
			script:         terminalPrefix + `printf 'provider stderr line\n' >&2; sleep 30`,
			waitForEvent:   `"complete"`,
			triggerFromEnd: true,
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
			var (
				pid      int
				observed atomic.Bool
				timedOut atomic.Bool
			)
			triggerDone := make(chan struct{})
			stopTrigger := make(chan struct{})
			triggerStarted := false
			t.Cleanup(func() {
				close(stopTrigger)
				if triggerStarted {
					<-triggerDone
				}
				if pid > 0 {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					var status syscall.WaitStatus
					_, _ = syscall.Wait4(pid, &status, 0, nil)
				}
			})
			_, err = executeProviderWithTermination(
				providerCommand{
					Path:     "/bin/sh",
					Args:     []string{"-c", tc.script},
					Env:      os.Environ(),
					Provider: AgentCodex,
				},
				nil,
				run,
				root,
				nil,
				func(string) error { return nil },
				func(cmd *exec.Cmd, record RunRecord, grace time.Duration) (*providerTermination, error) {
					pid = record.PID
					// Use a mismatched start identity so termination fails immediately
					// and deterministically enters abandonUnproven() while pipes are open.
					group := ownedProviderProcessGroup{
						pid:   record.PID,
						pgid:  record.ProcessGroupID,
						start: record.ProcessStartIdentity + "-unproven",
					}
					termination := &providerTermination{group: group, grace: 50 * time.Millisecond, done: make(chan struct{})}
					if tc.triggerFromEnd {
						triggerStarted = true
						go func() {
							defer close(triggerDone)
							deadline := time.Now().Add(5 * time.Second)
							for time.Now().Before(deadline) {
								stderrData, _ := os.ReadFile(record.StderrPath) // #nosec G304 -- test-owned run directory.
								eventsData, _ := os.ReadFile(record.EventsPath) // #nosec G304 -- test-owned run directory.
								if strings.Contains(string(stderrData), "provider stderr line") && strings.Contains(string(eventsData), tc.waitForEvent) {
									observed.Store(true)
									termination.request()
									return
								}
								select {
								case <-stopTrigger:
									return
								case <-time.After(10 * time.Millisecond):
								}
							}
							timedOut.Store(true)
							termination.request()
						}()
					}
					return termination, nil
				},
			)
			if triggerStarted {
				<-triggerDone
				if timedOut.Load() || !observed.Load() {
					t.Fatalf("timed out waiting for stderr and %s before requesting termination (observed=%t timedOut=%t err=%v)", tc.waitForEvent, observed.Load(), timedOut.Load(), err)
				}
			}
			requireDispatchExitCode(t, err, ExitTargetFailure)
			var unproven *unprovenProviderTerminationError
			if !errors.As(err, &unproven) {
				t.Fatalf("expected unprovenProviderTerminationError, got %T: %v", err, err)
			}
			if !errors.Is(err, errProviderGroupIdentityMismatch) {
				t.Fatalf("expected termination error %v, got: %v", errProviderGroupIdentityMismatch, err)
			}
			if tc.wantPrimary != "" && !strings.Contains(err.Error(), tc.wantPrimary) {
				t.Fatalf("expected primary failure %q in: %v", tc.wantPrimary, err)
			}
			for _, forbidden := range []string{"file already closed", "capture provider stderr", "capture dispatch provider diagnostics", "capture dispatch provider output"} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("forced pipe close leaked spurious error %q in: %v", forbidden, err)
				}
			}
			if tc.triggerFromEnd {
				stderrCaptured, readErr := os.ReadFile(run.Record.StderrPath) // #nosec G304 -- test-owned run directory.
				if readErr != nil || !strings.Contains(string(stderrCaptured), "provider stderr line") {
					t.Fatalf("captured stderr = %q, %v", stderrCaptured, readErr)
				}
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
		if !providerProcessGroupDead(run.Record.ProcessGroupID) {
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
			if err := os.WriteFile(fixturePath, []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			wantSize := int64(len(tc.payload))
			var (
				pid      int
				observed atomic.Bool
				timedOut atomic.Bool
			)
			triggerDone := make(chan struct{})
			stopTrigger := make(chan struct{})
			triggerStarted := false
			t.Cleanup(func() {
				close(stopTrigger)
				if triggerStarted {
					<-triggerDone
				}
				if pid > 0 {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					var status syscall.WaitStatus
					_, _ = syscall.Wait4(pid, &status, 0, nil)
				}
			})
			_, err = executeProviderWithTermination(
				providerCommand{
					Path:     "/bin/sh",
					Args:     []string{"-c", `cat "$1"; sleep 30`, "sh", fixturePath},
					Env:      os.Environ(),
					Provider: AgentCodex,
				},
				nil,
				run,
				root,
				nil,
				func(string) error { return nil },
				func(cmd *exec.Cmd, record RunRecord, grace time.Duration) (*providerTermination, error) {
					pid = record.PID
					group := ownedProviderProcessGroup{
						pid:   record.PID,
						pgid:  record.ProcessGroupID,
						start: record.ProcessStartIdentity + "-unproven",
					}
					termination := &providerTermination{group: group, grace: 50 * time.Millisecond, done: make(chan struct{})}
					triggerStarted = true
					go func() {
						defer close(triggerDone)
						deadline := time.Now().Add(5 * time.Second)
						for time.Now().Before(deadline) {
							info, statErr := os.Stat(record.StdoutPath)
							eventsData, _ := os.ReadFile(record.EventsPath) // #nosec G304 -- test-owned run directory.
							if statErr == nil && info.Size() >= wantSize && strings.Contains(string(eventsData), runtimeSessionID) {
								observed.Store(true)
								termination.request()
								return
							}
							select {
							case <-stopTrigger:
								return
							case <-time.After(10 * time.Millisecond):
							}
						}
						timedOut.Store(true)
						termination.request()
					}()
					return termination, nil
				},
			)
			if triggerStarted {
				<-triggerDone
			}
			if timedOut.Load() || !observed.Load() {
				t.Fatalf("timed out waiting to observe trailing JSONL bytes before requesting termination (observed=%t timedOut=%t err=%v)", observed.Load(), timedOut.Load(), err)
			}
			requireDispatchExitCode(t, err, ExitTargetFailure)
			var unproven *unprovenProviderTerminationError
			if !errors.As(err, &unproven) {
				t.Fatalf("expected unprovenProviderTerminationError, got %T: %v", err, err)
			}
			if !errors.Is(err, errProviderGroupIdentityMismatch) {
				t.Fatalf("expected termination error %v, got: %v", errProviderGroupIdentityMismatch, err)
			}
			for _, forbidden := range []string{"file already closed", "capture provider stderr", "capture dispatch provider diagnostics", "capture dispatch provider output"} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("forced pipe close leaked spurious error %q in: %v", forbidden, err)
				}
			}
			eventsData, readErr := os.ReadFile(run.Record.EventsPath) // #nosec G304 -- test-owned run directory.
			if readErr != nil {
				t.Fatalf("read events: %v", readErr)
			}
			if strings.Contains(string(eventsData), invalidStructuredEvent) {
				t.Fatalf("forced pipe close during trailing JSONL read emitted spurious %q diagnostic: %s", invalidStructuredEvent, eventsData)
			}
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
	const noClaudeLogin = `if [ "$*" = "auth status --json" ]; then echo '{"loggedIn":false}'; exit 1; fi
exit 2`
	const interrupted = stubClaudeSession + `printf '{"type":"assistant","session_id":"%s","parent_tool_use_id":null,"message":{"content":[{"type":"tool_use","name":"Read","id":"t"}]}}\n' "$session"; exit 1`
	const unconfirmed = stubClaudeSession + `
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$session"
printf '{"type":"assistant","session_id":"other","message":{"content":[{"type":"text","text":"wrong session"}]}}\n'
printf '{"type":"assistant","session_id":"%s","parent_tool_use_id":"child","message":{"content":[{"type":"text","text":"nested"}]}}\n' "$session"
printf '{"type":"assistant","session_id":"%s","error":"authentication_failed","message":{"content":[{"type":"text","text":"failure"}]}}\n' "$session"
echo 'Not logged in' >&2; exit 1`
	setupFailure := strings.Replace(antigravityStructuredOK, `"result":{}`, `"error":{"code":-32000,"message":"configuration failed"}`, 1)
	for _, tc := range []struct {
		agent, bin, first, retry, delivery string
	}{
		{AgentCodex, "codex", checkFailed, stubCodexOK, "not_delivered"},
		{AgentClaude, "claude", noClaudeLogin, stubClaudeOK, "not_delivered"},
		{AgentMuse, "muse", stubMuseOK, stubMuseOK, "not_delivered"},
		{AgentAntigravity, "agy", setupFailure, antigravityStructuredOK, "not_delivered"},
		{AgentGrok, "grok", strings.Replace(antigravityStructuredOK, `"protocolVersion":1`, `"protocolVersion":1,"authMethods":[{"id":"grok.com"}]`, 1), antigravityStructuredOK, "not_delivered"},
		{AgentClaude, "claude", unconfirmed, "", "unknown"},
		{AgentClaude, "claude", interrupted, stubClaudeOK, "delivered"},
		{AgentCodex, "codex", `echo 'Not logged in' >&2; exit 1`, "", "unknown"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{CodexLocalConfigDir: true, AntigravityModel: "gemini-4-neon-medium"})
			bin := t.TempDir()
			log := filepath.Join(root, "calls")
			t.Setenv("PATH", testPath(bin))
			t.Setenv("AL_TEST_LOG", log)
			t.Setenv("HOME", root)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
			t.Setenv("TBH_CREDENTIAL_BACKEND", "file")
			replaceDispatchConfigText(t, root, "[agents.muse]\nenabled = false", "[agents.muse]\nenabled = true")
			replaceDispatchConfigText(t, root, "[agents.grok]\nenabled = false", "[agents.grok]\nenabled = true")
			for _, key := range []string{"META_API_KEY", "CLAUDE_CONFIG_DIR", "CLAUDE_SECURESTORAGE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CODEX_HOME", "CODEX_API_KEY", "OPENAI_API_KEY", "CODEX_PROFILE", "OPENAI_BASE_URL"} {
				t.Setenv(key, "")
			}
			if tc.agent == AgentCodex && tc.retry == "" {
				t.Setenv("OPENAI_BASE_URL", "https://custom.invalid")
			}
			writeDispatchProviderStub(t, bin, tc.bin, tc.first)
			launch, wait := trackWorktreeDispatchWorkers(t)
			var out bytes.Buffer
			if err := Start(StartOptions{Root: root, WorkDir: root, Agent: tc.agent, Prompt: "first", Stdout: &out, launchWorker: launch}); err != nil {
				t.Fatal(err)
			}
			var first Result
			if err := json.Unmarshal(out.Bytes(), &first); err != nil {
				t.Fatal(err)
			}
			if first.PromptDelivery != "unknown" || first.TerminationConfirmed || first.ResumableSessionConfirmed {
				t.Fatalf("active invocation = %+v", first)
			}
			wait()
			client := newMCPTestSession(t, newMCPTestTools(root))
			got := decodeToolResult(t, callMCPTool(t, client, ToolInspect, SelectorInput{InvocationID: first.InvocationID}))
			resume := tc.delivery == "delivered"
			if got.State != "failed" || !got.TerminationConfirmed || got.ResumableSessionConfirmed != resume || got.PromptDelivery != tc.delivery {
				t.Fatalf("first invocation = %+v", got)
			}
			if tc.retry == "" {
				if mapping, err := loadSession(root, first.Handle); err != nil || (tc.agent == AgentClaude && mapping.ProviderSessionID == "") {
					t.Fatalf("lost provisional identity: %+v, %v", mapping, err)
				}
				assertFileDoesNotContain(t, log, "ARGS=login status")
				refused := callMCPTool(t, client, ToolContinue, ContinueInput{Handle: first.Handle, Prompt: "again"})
				code, _ := refused.StructuredContent.(map[string]any)
				if !refused.IsError || code["exit_code"] != float64(87) || !strings.Contains(toolResultText(refused), "no provider session") {
					t.Fatalf("unsafe retry = %+v, %+v", got, refused)
				}
				requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &first.Handle}), 87)
				return
			}
			opts := ContinueOptions{Root: root, WorkDir: root, Handle: first.Handle, Prompt: "retry", launchWorker: launch}
			switch tc.agent {
			case AgentCodex:
				assertFileContains(t, log, "ARGS=login status")
				assertFileDoesNotContain(t, log, "ARGS=exec")
				writeTestFile(t, filepath.Join(root, ".codex", "auth.json"), "{}", 0o600)
			case AgentClaude:
				if resume {
					break
				}
				assertFileContains(t, log, "ARGS=auth status --json")
				assertFileDoesNotContain(t, log, "ARGS=--print")
				writeTestFile(t, filepath.Join(root, ".claude", ".credentials.json"), "{}", 0o600)
			case AgentMuse:
				if _, err := os.Stat(log); !os.IsNotExist(err) {
					t.Fatalf("unexpected Muse launch: %v", err)
				}
				writeTestFile(t, filepath.Join(root, "xdg", "muse", "auth.json"), "{}", 0o600)
			case AgentGrok:
				assertFileContains(t, log, "initialize")
				assertFileDoesNotContain(t, log, "session/new")
			case AgentAntigravity:
				assertFileContains(t, log, "session/set_model")
				assertFileDoesNotContain(t, log, "session/prompt")
				res := reserveContinuationInTest(t, root, first.Handle)
				opts.Reservation = &res.InvocationID
			}
			writeDispatchProviderStub(t, bin, tc.bin, tc.retry)
			if err := Continue(opts); err != nil {
				t.Fatal(err)
			}
			wait()
			got = decodeToolResult(t, callMCPTool(t, client, ToolWait, HandleInput{Handle: first.Handle}))
			if got.State != "completed" || got.InvocationID == first.InvocationID || got.PromptDelivery != "delivered" || !got.ResumableSessionConfirmed {
				t.Fatalf("retry = %+v", got)
			}
			if resume {
				assertFileContains(t, log, "--resume")
			} else {
				assertFileDoesNotContain(t, log, "resume")
			}
		})
	}
}

func TestCancelledSessionEvidence(t *testing.T) {
	for _, mode := range []string{dispatchModeFresh, dispatchModeResume} {
		t.Run(mode, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			run, session := newWaitTestRun(t, root)
			session.State, session.ProviderSessionID = sessionStateDurable, runtimeSessionID
			if err := persistSession(root, session); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			run.Record.State, run.Record.Mode, run.Record.CompletedAt = dispatchStateCancelled, mode, &now
			run.Record.LaunchFenced, run.Record.TerminationConfirmed, run.Record.TerminationConfirmedAt = true, true, &now
			if mode == dispatchModeFresh {
				run.Record.ProviderLaunchIntent, run.Record.PromptDelivery = true, "unknown"
			}
			if err := writeRunRecord(run.Dir, &run.Record); err != nil {
				t.Fatal(err)
			}
			if mode == dispatchModeFresh {
				// Cancellation won the run write after thread.started persisted the mapping.
				run.Record.ProviderSessionID = runtimeSessionID
				requireDispatchExitCode(t, finishDispatchCancellation(dispatchExecution{Root: root, Run: run}), ExitTargetFailure)
			}
			var out bytes.Buffer
			if err := Inspect(InspectRequest{Root: root, InvocationID: run.Record.ID, Stdout: &out}); err != nil {
				t.Fatal(err)
			}
			if got := decodeResultJSON(t, out.Bytes()); !got.ResumableSessionConfirmed || got.PromptDelivery != "unknown" {
				t.Fatalf("cancelled %s = %+v", mode, got)
			}
			reserveContinuationInTest(t, root, session.Name)
		})
	}
}

// A worker can die after publishing a validated session mapping but before
// its run record names that session. Continuation must resume that session.
func TestCrashedWorkerSessionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, agent, delivery string
		resumable             bool
	}{
		{"codex", AgentCodex, "unknown", true},
		{"claude", AgentClaude, "unknown", true},
		{"muse", AgentMuse, "unknown", true},
		// Legacy fresh launches stored caller-assigned IDs as durable.
		{"legacy claude", AgentClaude, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			replaceDispatchConfigText(t, root, "[agents.muse]\nenabled = false", "[agents.muse]\nenabled = true")
			run, err := newDispatchRun(root, tc.agent, supportedProviderVersions[tc.agent], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			session, err := reserveSession(root, run, testDispatchSessionRetention)
			if err != nil {
				t.Fatal(err)
			}
			session.State, session.ProviderSessionID = sessionStateDurable, runtimeSessionID
			if err := persistSession(root, session); err != nil {
				t.Fatal(err)
			}
			reaped := exec.Command("true")
			prepareProviderProcessGroup(reaped)
			if err := reaped.Run(); err != nil {
				t.Fatal(err)
			}
			// The record still holds what the launch fence wrote.
			run.Record.State = dispatchStateRunning
			run.Record.SupervisorPID, run.Record.SupervisorStartIdentity = 1, "dead-supervisor"
			run.Record.PID, run.Record.ProcessGroupID, run.Record.ProcessStartIdentity = reaped.Process.Pid, reaped.Process.Pid, "reaped-provider"
			run.Record.ProviderLaunchIntent, run.Record.PromptDelivery = true, tc.delivery
			if err := writeRunRecord(run.Dir, &run.Record); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			requireDispatchExitCode(t, Wait(WaitRequest{Root: root, ID: session.Name, Stdout: &out}), ExitTargetFailure)
			if got := decodeResultJSON(t, out.Bytes()); got.State != dispatchStateFailed || !got.TerminationConfirmed || got.ResumableSessionConfirmed != tc.resumable || got.PromptDelivery != "unknown" {
				t.Fatalf("crashed worker = %+v", got)
			}
			if !tc.resumable {
				requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &session.Name}), ExitContinuationAcceptanceUnknown)
				return
			}
			reserved, err := loadRunRecord(root, reserveContinuationInTest(t, root, session.Name).InvocationID)
			if err != nil || reserved.Mode != dispatchModeResume || reserved.ProviderSessionID != runtimeSessionID {
				t.Fatalf("continuation = %+v, %v", reserved, err)
			}
		})
	}
}

// Cancellation can win the run write after the worker observed a turn.
func TestCancellationRetainsDeliveryEvidence(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newWaitTestRun(t, root)
	session.State, session.ProviderSessionID = sessionStateDurable, runtimeSessionID
	if err := persistSession(root, session); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run.Record.State, run.Record.CompletedAt = dispatchStateCancelled, &now
	run.Record.LaunchFenced, run.Record.TerminationConfirmed, run.Record.TerminationConfirmedAt = true, true, &now
	run.Record.ProviderLaunchIntent, run.Record.PromptDelivery, run.Record.ProviderSessionID = true, "unknown", runtimeSessionID
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	run.Record.PromptDelivery = promptDelivered
	requireDispatchExitCode(t, finishDispatchCancellation(dispatchExecution{Root: root, Run: run}), ExitTargetFailure)
	var out bytes.Buffer
	if err := Inspect(InspectRequest{Root: root, InvocationID: run.Record.ID, Stdout: &out}); err != nil {
		t.Fatal(err)
	}
	if got := decodeResultJSON(t, out.Bytes()); !got.ResumableSessionConfirmed || got.PromptDelivery != "delivered" {
		t.Fatalf("cancelled after turn = %+v", got)
	}
}

// A worker can die before the next persisted event, so the first evidence
// of a turn must not wait behind the progress throttle.
func TestRunnerPersistsDeliveryBeforeProgressThrottle(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	id, gate := run.Record.ID, filepath.Join(run.Dir, "gate")
	script := `printf '{"type":"thread.started","thread_id":"` + runtimeSessionID + `"}\n{"type":"turn.started"}\n'
while [ ! -f "$GATE" ]; do sleep 0.01; done
printf '{"type":"agent_message","message":"final"}\n{"type":"turn.completed"}\n'`
	done := make(chan error, 1)
	go func() {
		_, err := executeProvider(providerCommand{
			Path: "/bin/sh", Args: []string{"-c", script}, Env: append(os.Environ(), "GATE="+gate), Provider: AgentCodex,
		}, nil, run, root, nil, func(string) error { return nil })
		done <- err
	}()
	delivered := false
	for deadline := time.Now().Add(progressActivityPersistInterval / 2); !delivered && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		record, err := loadRunRecord(root, id)
		delivered = err == nil && record.PromptDelivery == promptDelivered
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !delivered {
		t.Fatal("turn evidence stayed in memory behind the progress throttle")
	}
}

func TestClaudeFirstTurnKeepsProgress(t *testing.T) {
	const line = `{"type":"assistant","session_id":"` + runtimeSessionID + `","parent_tool_use_id":null,"message":{"content":[{"type":"text","text":"working"}]}}` + "\n"
	var kinds []string
	// The stream ends without a result; only the reduced events matter here.
	_ = readStructuredEventsWithLineage(strings.NewReader(line), &bytes.Buffer{}, AgentClaude, runtimeSessionID, false, func(event providerEvent) error {
		kinds = append(kinds, event.Kind+":"+event.Activity)
		return nil
	}, nil)
	if got := strings.Join(kinds, ","); got != eventSession+":,"+eventProgress+":assistant" {
		t.Fatalf("first assistant turn events = %q", got)
	}
}

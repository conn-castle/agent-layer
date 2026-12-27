package agentdispatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
)

// Use the public MCP surface and detached workers. The provider reports
// which source and boundary it received in its final answer.
func TestForkPinsCompletedInvocationAndIsolatesChildren(t *testing.T) {
	isolateSessionMCPCacheDir(t)
	root, bin := writeDispatchRepo(t, dispatchRepoConfig{}), t.TempDir()
	writeExecutable(t, filepath.Join(bin, "claude"), `#!/bin/sh
set -eu
case "$1" in
 --version) echo 2.1.355; exit;;
 auth) echo '{"loggedIn":true}'; exit;;
esac
id= parent= cut= branch=no
while [ "$#" -gt 0 ]; do
 case "$1" in
  --resume) parent=$2;;
  --session-id) id=$2;;
  --fork-session) branch=yes;;
  --resume-session-at) cut=$2;;
 esac
 shift
done
prompt=$(cat)
if [ "$prompt" = second ]; then
 for i in $(seq 1 500); do [ ! -f hold ] && break; sleep 0.02; done
fi
if [ "$branch" = no ] && [ -n "$parent" ]; then id=$parent; fi
printf '{"type":"system","subtype":"init","session_id":"%s","mcp_servers":[{"name":"fixture","status":"connected"}]}\n' "$id"
if [ "$prompt" = follow-up ]; then
 printf '{"type":"assistant","session_id":"%s","uuid":"early","message":{"content":[{"type":"text","text":"partial"}]}}\n' "$id"
 prompt=
fi
printf '{"type":"assistant","session_id":"%s","uuid":"%s","message":{"content":[{"type":"text","text":"done"}]}}\n' "$id" "$prompt"
printf '{"type":"result","session_id":"%s","is_error":false,"result":"%s/%s/%s"}\n' "$id" "$branch" "$parent" "$cut"
`)
	t.Setenv("PATH", testPath(bin))
	var out bytes.Buffer
	limit := 2
	mustNoErr(t, Start(StartOptions{Root: root, WorkDir: root, Agent: AgentClaude, Model: "sonnet", ReasoningEffort: "high", AllowedSkills: skillListPtr(), MaxDepth: &limit,
		SessionMCPServers: []SessionMCPServer{{Name: "fixture", Command: "test-command"}}, Prompt: "first", Stdout: &out}))
	done := func(r Result) Session {
		waitCompleted(t, root, r.InvocationID)
		s, err := loadSession(root, r.Handle)
		mustNoErr(t, err)
		return s
	}
	initial := decodeResultJSON(t, out.Bytes())
	source := done(initial)
	// Previous releases use strict decoders even for unrelated conversations.
	for _, path := range []string{filepath.Join(dispatchStatePath(root), source.Name+".json"), filepath.Join(filepathForRun(root, initial.InvocationID), dispatchRunFile)} {
		var fields map[string]json.RawMessage
		mustNoErr(t, readJSON(path, &fields))
		for _, field := range []string{"last_completed_run_id", "checkpoint", "checkpoint_work_dir", "fork"} {
			if fields[field] != nil {
				t.Fatalf("ordinary record %s would reject an older reader with %s", path, field)
			}
		}
	}
	client := newMCPTestSession(t, newMCPTestTools(root, os.Environ()...))
	hold := filepath.Join(root, "hold")
	writeTestFile(t, hold, "busy", 0o600)
	next := decodeToolResult(t, callMCPTool(t, client, ToolContinue, continueInput{Handle: source.Name, Prompt: "second"}))
	if !callMCPTool(t, client, ToolFork, forkInput{Handle: source.Name, FromInvocationID: &next.InvocationID, Prompt: "x"}).IsError {
		t.Fatal("accepted in-flight turn")
	}
	active := decodeToolResult(t, callMCPTool(t, client, ToolFork, forkInput{Handle: source.Name, Prompt: "while-active"}))
	done(active)
	if active.ForkedFrom == nil || active.ForkedFrom.InvocationID != initial.InvocationID {
		t.Fatal("did not select the last completed turn during a continuation")
	}
	mustNoErr(t, os.Remove(hold))
	done(next)
	a := decodeToolResult(t, callMCPTool(t, client, ToolFork, forkInput{Handle: source.Name, FromInvocationID: &initial.InvocationID, Prompt: "child-a"}))
	b := decodeToolResult(t, callMCPTool(t, client, ToolFork, forkInput{Handle: source.Name, Prompt: "child-b"}))
	if a.Handle == b.Handle || a.InvocationID == b.InvocationID || a.ForkedFrom == nil || a.ForkedFrom.Handle != source.Name || a.ForkedFrom.InvocationID != initial.InvocationID || b.ForkedFrom == nil || b.ForkedFrom.InvocationID != next.InvocationID {
		t.Fatalf("bad fork identities %+v %+v", a, b)
	}
	for _, tc := range []struct {
		r   Result
		cut string
	}{{a, "first"}, {b, "second"}} {
		s := done(tc.r)
		if s.Name == source.Name || s.ProviderSessionID == source.ProviderSessionID || s.Model != "sonnet" || s.ReasoningEffort != "high" || s.SessionSkills == nil || len(*s.SessionSkills) != 0 || s.MaxDepth != limit || s.SessionMCPID == "" || s.SessionMCPID == source.SessionMCPID {
			t.Fatalf("incorrect inheritance: %+v", s)
		}
		mustNoErr(t, hydrateSessionMCPServers(root, &s))
		if len(s.SessionMCPServers) != 1 || s.SessionMCPServers[0].Name != "fixture" {
			t.Fatal("missing session server")
		}
		result := decodeToolResult(t, callMCPTool(t, client, ToolWait, waitInput{InvocationID: tc.r.InvocationID}))
		if ans := strings.TrimSpace(readTestFile(t, result.ResultPath)); ans != "yes/"+source.ProviderSessionID+"/"+tc.cut {
			t.Fatalf("wrong native branch: %q", ans)
		}
	}
	continued := decodeToolResult(t, callMCPTool(t, client, ToolContinue, continueInput{Handle: a.Handle, Prompt: "follow-up"}))
	child := done(continued)
	if continued.ForkedFrom == nil || *continued.ForkedFrom != *a.ForkedFrom || child.ProviderSessionID == source.ProviderSessionID {
		t.Fatalf("lost branch ancestry on continuation: %+v", continued)
	}
	if !callMCPTool(t, client, ToolFork, forkInput{Handle: a.Handle, Prompt: "x"}).IsError {
		t.Fatal("fork used a partial answer when the last answer lacked a checkpoint")
	}
	if got := decodeToolResult(t, callMCPTool(t, client, ToolInspect, selectorInput{Handle: source.Name})); got.InvocationID != next.InvocationID {
		t.Fatal("fork advanced parent")
	}
	for _, input := range []map[string]any{
		{"handle": source.Name, "prompt": "x", "from_invocation_id": a.InvocationID},
		{"handle": source.Name, "prompt": "x", "from_invocation_id": ""},
		{"handle": source.Name, "prompt": "x", "model": "opus"},
		{"handle": source.Name, "prompt": "x", "sandbox": "isolated"},
	} {
		if !callMCPTool(t, client, ToolFork, input).IsError {
			t.Fatalf("accepted invalid fork %v", input)
		}
	}
	if !callMCPTool(t, client, ToolContinue, map[string]any{"handle": source.Name, "prompt": "x", "sandbox": "host"}).IsError {
		t.Fatal("MCP dispatch_continue accepted sandbox override")
	}
}

func TestForkPreservesUnsetAntigravityModel(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project, err := loadWorkerProject(root)
	mustNoErr(t, err)
	project.Config.Agents.Antigravity.Model = "gemini-4-neon-high"
	target, _ := lookupTarget(AgentAntigravity)
	for _, mode := range []string{dispatchModeFork, dispatchModeResume} {
		run := newSkillTestRun(t, root, AgentAntigravity, mode)
		run.Record.Fork = &forkSource{SessionID: "source", Checkpoint: "step-1"}
		cmd, err := buildProviderCommand(target, project, nil, []byte("x"), "", "", true, mode, "child", run, nil)
		mustNoErr(t, err)
		if cmd.Model != "" || cmd.Effort != "" {
			t.Fatalf("%s applied a new project default: %q %q", mode, cmd.Model, cmd.Effort)
		}
	}
}

func TestForkRefusesMissingCheckpoint(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, s := terminalConversationForAsyncTest(t, root)
	_, err := updateRunEvidence(run.Dir, func(r *RunRecord) error {
		r.ProviderSessionID = s.ProviderSessionID
		return nil
	})
	mustNoErr(t, err)
	var out bytes.Buffer
	err = Fork(ForkOptions{Root: root, Handle: s.Name, Prompt: "x", Stdout: &out})
	if err == nil || !strings.Contains(err.Error(), "from_invocation_id") || out.Len() != 0 {
		t.Fatalf("missing source accepted: %v %s", err, out.String())
	}
}

// A later turn that completed without termination confirmation must not
// hide the confirmed one from a default fork, nor be forked when pinned.
func TestForkSelectsLatestConfirmedCompletion(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	first, s := terminalConversationForAsyncTest(t, root)
	_, err := updateRunEvidence(first.Dir, func(r *RunRecord) error {
		r.ProviderSessionID = s.ProviderSessionID
		return nil
	})
	mustNoErr(t, err)
	next := newSkillTestRun(t, root, AgentCodex, dispatchModeResume)
	next.Record.Name, next.Record.ProviderSessionID, next.Record.PreviousRunID = s.Name, s.ProviderSessionID, first.Record.ID
	next.Record.State, next.Record.RecoveryState, next.Record.CompletedAt = dispatchStateCompleted, recoveryResumeRequired, first.Record.CompletedAt
	mustNoErr(t, writeRunRecord(next.Dir, &next.Record))
	s, err = loadSession(root, s.Name)
	mustNoErr(t, err)
	s.RunID = next.Record.ID
	if got, err := resolveForkRecord(root, s, nil); err != nil || got.ID != first.Record.ID {
		t.Fatalf("default fork chose %q: %v", got.ID, err)
	}
	if _, err := resolveForkRecord(root, s, &next.Record.ID); err == nil || !strings.Contains(err.Error(), "termination confirmation") {
		t.Fatalf("pinned unconfirmed invocation: %v", err)
	}
}

// A child whose native fork never produced a session has no inherited
// history, so continuing it must not fall back to a fresh conversation.
func TestForkChildWithoutProviderSessionCannotContinue(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run := newSkillTestRun(t, root, AgentCodex, dispatchModeFork)
	run.Record.Fork = &forkSource{ForkOrigin: ForkOrigin{Handle: "amber", InvocationID: grokChildID}, SessionID: "source", Checkpoint: "turn"}
	run.Record.PromptDelivery = promptNotDelivered
	child, err := reserveSession(root, run, testDispatchSessionRetention)
	mustNoErr(t, err)
	setDispatchFailure(&run.Record, errors.New("native fork failed"), recoveryAcceptanceUnknown, time.Now().UTC())
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	_, err = persistConfirmedTermination(run.Dir, nil)
	mustNoErr(t, err)
	var exit *ExitError
	err = Continue(ContinueOptions{Root: root, Handle: child.Name, Prompt: "x", Stdout: &bytes.Buffer{}})
	if !errors.As(err, &exit) || exit.Code != ExitContinuationAcceptanceUnknown {
		t.Fatalf("continued a failed fork: %v", err)
	}
}

func TestForkRefusesIsolatedSource(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := terminalConversationForAsyncTest(t, root)
	session.Sandbox = SandboxIsolated
	mustNoErr(t, persistSession(root, session))
	_, err := updateRunEvidence(run.Dir, func(r *RunRecord) error { r.Sandbox = SandboxIsolated; return nil })
	mustNoErr(t, err)
	// A sandbox mismatch (exit 64) wins over isolated Codex being single-turn (exit 69).
	var out bytes.Buffer
	for sandbox, code := range map[string]int{SandboxHost: ExitUsage, SandboxIsolated: ExitUnavailable} {
		requireDispatchExitCode(t, Fork(ForkOptions{Root: root, Handle: session.Name, Sandbox: sandbox, Prompt: "x", Stdout: &out}), code)
		requireDispatchExitCode(t, Continue(ContinueOptions{Root: root, Handle: session.Name, Sandbox: sandbox, Prompt: "x", Stdout: &out}), code)
	}
	requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &session.Name, Stdout: &out}), ExitUnavailable)
	client := newMCPTestSession(t, newMCPTestTools(root, os.Environ()...))
	for _, tool := range []string{ToolFork, ToolContinue} {
		res := callMCPTool(t, client, tool, map[string]any{"handle": session.Name, "prompt": "x"})
		raw, _ := json.Marshal(res.StructuredContent)
		if !res.IsError || !strings.Contains(string(raw), `"exit_code":69`) || out.Len() != 0 {
			t.Fatalf("MCP %s on isolated Codex = isError:%v structured:%s stdout:%s", tool, res.IsError, raw, out.String())
		}
	}
}

func TestForkRejectsAntigravityHistoryPastCut(t *testing.T) {
	const frames = `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"fork":{}}}}}
{"jsonrpc":"2.0","id":2,"result":{"sessionId":"kid"}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"kid","update":{"sessionUpdate":"agent_message_chunk","messageId":"step-1"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"kid","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"private"}}}}
{"jsonrpc":"2.0","id":3,"result":{"sessionId":"kid"}}
`
	var sent, raw bytes.Buffer
	cmd := providerCommand{Provider: AgentAntigravity, RunMode: dispatchModeFork, ACP: &acpLaunchConfig{}, Fork: &forkSource{SessionID: "source", Checkpoint: "step-1"}}
	err := runACPDispatch(mcpNopCloseWriter{&sent}, strings.NewReader(frames), &raw, cmd, []byte("child prompt"), t.TempDir(), &dispatchRun{}, func(providerEvent) error { return nil }, &atomic.Bool{})
	if err == nil || !strings.Contains(err.Error(), "unexpected final message") || strings.Contains(sent.String(), "child prompt") || strings.Contains(raw.String(), "private") {
		t.Fatalf("invalid replay handling: %v, sent %s, captured %s", err, &sent, &raw)
	}
}

// A live turn records a checkpoint only when replaying a fork cut at that
// message would end there too.
func TestForkAntigravityLiveCheckpointMatchesReplay(t *testing.T) {
	const update = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":`
	text := update + `"agent_message_chunk","messageId":"step-1","content":{"type":"text","text":"answer"}}}}` + "\n"
	for tail, want := range map[string]string{
		"": "step-1",
		update + `"tool_call","toolCallId":"t"}}}` + "\n":                             "",
		update + `"agent_thought_chunk"}}}` + "\n":                                    "",
		update + `"user_message_chunk"}}}` + "\n":                                     "",
		update + `"tool_call"}}}` + "\n" + text:                                       "step-1",
		update + `"tool_call_update","toolCallId":"t","status":"completed"}}}` + "\n": "step-1",
	} {
		frames := `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}` + "\n" + `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s"}}` + "\n" +
			text + tail + `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}` + "\n"
		var got string
		cmd := providerCommand{Provider: AgentAntigravity, RunMode: dispatchModeFresh, ACP: &acpLaunchConfig{}}
		err := runACPDispatch(mcpNopCloseWriter{&bytes.Buffer{}}, strings.NewReader(frames), &bytes.Buffer{}, cmd, []byte("x"), t.TempDir(), &dispatchRun{}, func(e providerEvent) error {
			if e.checkpoint != nil {
				got = *e.checkpoint
			}
			return nil
		}, &atomic.Bool{})
		if err != nil || got != want {
			t.Fatalf("after %q: checkpoint %q, want %q (%v)", tail, got, want, err)
		}
	}
}

func TestForkCancelDuringSetup(t *testing.T) {
	root, bin := writeDispatchRepo(t, dispatchRepoConfig{}), t.TempDir()
	run, s := terminalConversationForAsyncTest(t, root)
	_, err := updateRunEvidence(run.Dir, func(r *RunRecord) error {
		r.ProviderSessionID = s.ProviderSessionID
		return nil
	})
	mustNoErr(t, err)
	mustNoErr(t, writeJSONAtomic(filepath.Join(run.Dir, forkCheckpointFile), forkCheckpoint{Boundary: "first", WorkDir: root}))
	writeExecutable(t, filepath.Join(bin, "codex"), `#!/bin/sh
case "$1" in
 --version) echo 0.179.0;;
 app-server) touch setup; exec sleep 30;;
 *) touch unexpected; exit 1;;
esac
`)
	t.Setenv("PATH", testPath(bin))
	var out bytes.Buffer
	mustNoErr(t, Fork(ForkOptions{Root: root, Handle: s.Name, Prompt: "blocked", Stdout: &out}))
	child := decodeResultJSON(t, out.Bytes())
	waitForTestPath(t, filepath.Join(root, "setup"))
	out.Reset()
	mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: child.InvocationID, Stdout: &out}))
	got := decodeResultJSON(t, out.Bytes())
	if got.State != dispatchStateCancelled || !got.TerminationConfirmed || got.PromptDelivery != promptNotDelivered {
		t.Fatalf("setup cancellation: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(root, "unexpected")); !os.IsNotExist(err) {
		t.Fatalf("unexpected child command: %v", err)
	}
}

func TestForkMuseRetriesOnlyRejectedCut(t *testing.T) {
	const initReply = `{"id":1,"result":{"schema":{"version":1}}}`
	const invalid = `{"id":2,"error":{"code":-32023,"data":{"kind":"forkBoundaryInvalid","reason":"invalid_cut"}}}`
	for reply, count := range map[string]int{
		invalid + strings.Replace(invalid, `"id":2`, `"id":3`, 1): 2,
		strings.Replace(invalid, "invalid_cut", "other", 1):       1,
		"": 1, // EOF leaves the outcome unknown.
	} {
		var sent bytes.Buffer
		_, err := forkMuse(json.NewEncoder(&sent), json.NewDecoder(strings.NewReader(initReply+reply)),
			&forkSource{SessionID: "source", Checkpoint: "turn"}, RunRecord{RunEvidence: dispatchcontract.RunEvidence{ID: "12345678-1234-4234-8234-123456789abc"}, StartedAt: time.Unix(0, 0)})
		if err == nil || strings.Count(sent.String(), `"commandId":"00000000-0000-7234-8234-123456789abc"`) != count ||
			strings.Count(sent.String(), `"lastTurnId":"turn"`) != count {
			t.Fatalf("unexpected Muse fork attempts for %q: %v %s", reply, err, &sent)
		}
	}
}

func TestForkHostsRejectMissingOrWrongProvenance(t *testing.T) {
	source := &forkSource{SessionID: "source", Checkpoint: "turn"}
	const codexChild = `{"thread":{"id":"child","forkedFromId":"source"}}}{"id":3,"result":{"data":[{"id":`
	for _, tc := range []struct{ agent, response, want string }{
		{AgentCodex, `{"thread":{"id":"child","forkedFromId":"another"}}`, ""},
		{AgentCodex, codexChild + `"later","status":"completed"}]}`, ""},
		{AgentCodex, codexChild + `"turn","status":"inProgress"}]}`, ""},
		{AgentCodex, codexChild + `"turn","status":"completed"}]}`, "child"},
		{AgentMuse, `{"session":{"sessionId":"child","forkedFrom":{"sessionId":"source","cutExplicit":false}}}`, ""},
	} {
		var sent bytes.Buffer
		enc := json.NewEncoder(&sent)
		dec := json.NewDecoder(strings.NewReader(`{"id":1,"result":{"schema":{"version":1}}}{"id":2,"result":` + tc.response + `}`))
		var id string
		var err error
		if tc.agent == AgentCodex {
			id, err = forkCodex(enc, dec, source, "/work", "")
		} else {
			id, err = forkMuse(enc, dec, source, RunRecord{RunEvidence: dispatchcontract.RunEvidence{ID: "12345678-1234-4234-8234-123456789abc"}})
		}
		if id != tc.want || (err == nil) != (tc.want != "") || !strings.Contains(sent.String(), `"lastTurnId":"turn"`) {
			t.Fatalf("%s failed to enforce the cut for %s: %q %v %s", tc.agent, tc.response, id, err, &sent)
		}
	}
	var apiSent bytes.Buffer
	apiReplies := `{"id":1,"result":{}}{"id":2,"result":{"type":"apiKey"}}` +
		`{"id":3,"result":{"thread":{"id":"child","forkedFromId":"source"}}}` +
		`{"id":4,"result":{"data":[{"id":"turn","status":"completed"}]}}`
	if id, err := forkCodex(json.NewEncoder(&apiSent), json.NewDecoder(strings.NewReader(apiReplies)), source, "/work", "sk-fork-key"); err != nil || id != "child" || !strings.Contains(apiSent.String(), `"method":"account/login/start"`) || !strings.Contains(apiSent.String(), `"apiKey":"sk-fork-key"`) {
		t.Fatalf("forkCodex apiKey = (%q, %v), sent=%s", id, err, apiSent.String())
	}
}

// Codex and Grok checkpoints come from provider-owned history files.
func TestForkReadsNativeCheckpoints(t *testing.T) {
	dir := t.TempDir()
	const done = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}` + "\n"
	for lines, want := range map[string]string{
		done: "t1",
		done + `{"type":"event_msg","payload":{"type":"task_started","turn_id":"t2"}}` + "\n": "",
		`{"type":"response_item","payload":{"type":"task_complete","turn_id":"t1"}}` + "\n":   "",
	} {
		writeTestFile(t, filepath.Join(dir, "rollout.jsonl"), lines, 0o600)
		var got string
		if _, err := readCodexRollout(filepath.Join(dir, "rollout.jsonl"), 0, &got, nil); err != nil || got != want {
			t.Fatalf("Codex checkpoint after %q: %q, want %q (%v)", lines, got, want, err)
		}
	}
	history, env := grokHistoryForTest(dir, grokChildID)
	for lines, want := range map[string]int{
		`{"type":"user","prompt_index":0}` + "\n" + `{"type":"assistant","prompt_index":5}` + "\n" + `{"type":"user","prompt_index":2}` + "\n": 2,
		`{"type":"assistant","prompt_index":1}` + "\n": -1,
	} {
		writeTestFile(t, history, lines, 0o600)
		if got, err := grokPromptIndex(providerCommand{Env: env}, "/work", grokChildID); (err == nil) != (want >= 0) || (err == nil && got != want) {
			t.Fatalf("Grok prompt index after %q: %d, want %d (%v)", lines, got, want, err)
		}
	}
	// Host Grok allows a symlinked session directory while still rejecting a symlinked history file.
	linkHome := t.TempDir()
	realSession := filepath.Join(t.TempDir(), grokChildID)
	writeTestFile(t, filepath.Join(realSession, "chat_history.jsonl"), `{"type":"user","prompt_index":4}`+"\n", 0o600)
	linkParent := filepath.Join(linkHome, "sessions", "%2Fwork")
	mustNoErr(t, os.MkdirAll(linkParent, 0o700))
	mustNoErr(t, os.Symlink(realSession, filepath.Join(linkParent, grokChildID)))
	if got, err := grokPromptIndex(providerCommand{Env: []string{"GROK_HOME=" + linkHome}}, "/work", grokChildID); err != nil || got != 4 {
		t.Fatalf("symlinked host Grok session dir = %d, %v", got, err)
	}
	mustNoErr(t, os.Remove(filepath.Join(realSession, "chat_history.jsonl")))
	mustNoErr(t, os.Symlink(history, filepath.Join(realSession, "chat_history.jsonl")))
	if _, err := grokPromptIndex(providerCommand{Env: []string{"GROK_HOME=" + linkHome}}, "/work", grokChildID); err == nil {
		t.Fatal("host Grok accepted symlinked chat_history.jsonl")
	}
	// Shared-home mode leaves GROK_HOME unset and reads $HOME/.grok/sessions.
	userHome := t.TempDir()
	sharedHistory, _ := grokHistoryForTest(filepath.Join(userHome, ".grok"), grokChildID)
	writeTestFile(t, sharedHistory, `{"type":"user","prompt_index":7}`+"\n", 0o600)
	if got, err := grokPromptIndex(providerCommand{Env: []string{"HOME=" + userHome}}, "/work", grokChildID); err != nil || got != 7 {
		t.Fatalf("shared-home Grok prompt index = %d, %v; want 7", got, err)
	}
}

const grokChildID = "12345678-1234-4234-8234-123456789abc"

func grokHistoryForTest(home, id string) (string, []string) {
	return filepath.Join(home, "sessions", "%2Fwork", id, "chat_history.jsonl"), []string{"GROK_HOME=" + home}
}

// The prompt is only sent to a Grok child whose copied history ends at the cut.
func TestForkGrokRejectsUnverifiedChild(t *testing.T) {
	history, env := grokHistoryForTest(t.TempDir(), grokChildID)
	writeTestFile(t, history, `{"type":"user","prompt_index":3}`+"\n", 0o600)
	for parent, want := range map[string]string{"another": "invalid Grok fork identity", "source": "ends at prompt 3, expected 1"} {
		frames := `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"result":{"newSessionId":"` + grokChildID + `","parentSessionId":"` + parent + `"}}` + "\n"
		var sent bytes.Buffer
		cmd := providerCommand{Provider: AgentGrok, RunMode: dispatchModeFork, Env: env, ACP: &acpLaunchConfig{WorkDir: "/work"}, Fork: &forkSource{SessionID: "source", Checkpoint: "1"}}
		err := runACPDispatch(mcpNopCloseWriter{&sent}, strings.NewReader(frames), &bytes.Buffer{}, cmd, []byte("child prompt"), t.TempDir(), &dispatchRun{}, func(providerEvent) error { return nil }, &atomic.Bool{})
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(sent.String(), `"sourceSessionId":"source"`) || !strings.Contains(sent.String(), `"targetPromptIndex":1`) || strings.Contains(sent.String(), "child prompt") {
			t.Fatalf("parent %s: %v, sent %s", parent, err, &sent)
		}
	}
}

package agentdispatch

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Use the public MCP surface and detached workers. The provider reports
// which source and boundary it received in its final answer.
func TestForkPinsCompletedInvocationAndIsolatesChildren(t *testing.T) {
	isolateSessionMCPCacheDir(t)
	root, bin := writeDispatchRepo(t, dispatchRepoConfig{}), t.TempDir()
	writeTestFile(t, filepath.Join(bin, "claude"), `#!/bin/sh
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
`, 0o700)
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
	client := newMCPTestSession(t, newMCPTestTools(root, os.Environ()...))
	hold := filepath.Join(root, "hold")
	writeTestFile(t, hold, "busy", 0o600)
	next := decodeToolResult(t, callMCPTool(t, client, ToolContinue, ContinueInput{Handle: source.Name, Prompt: "second"}))
	if !callMCPTool(t, client, ToolFork, ForkInput{Handle: source.Name, FromInvocationID: &next.InvocationID, Prompt: "x"}).IsError {
		t.Fatal("accepted in-flight turn")
	}
	active := decodeToolResult(t, callMCPTool(t, client, ToolFork, ForkInput{Handle: source.Name, Prompt: "while-active"}))
	done(active)
	if active.ForkedFrom == nil || active.ForkedFrom.InvocationID != initial.InvocationID {
		t.Fatal("did not select the last completed turn during a continuation")
	}
	mustNoErr(t, os.Remove(hold))
	done(next)
	a := decodeToolResult(t, callMCPTool(t, client, ToolFork, ForkInput{Handle: source.Name, FromInvocationID: &initial.InvocationID, Prompt: "child-a"}))
	b := decodeToolResult(t, callMCPTool(t, client, ToolFork, ForkInput{Handle: source.Name, Prompt: "child-b"}))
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
		result := decodeToolResult(t, callMCPTool(t, client, ToolWait, WaitInput{InvocationID: tc.r.InvocationID}))
		if ans := strings.TrimSpace(readTestFile(t, result.ResultPath)); ans != "yes/"+source.ProviderSessionID+"/"+tc.cut {
			t.Fatalf("wrong native branch: %q", ans)
		}
	}
	continued := decodeToolResult(t, callMCPTool(t, client, ToolContinue, ContinueInput{Handle: a.Handle, Prompt: "follow-up"}))
	child := done(continued)
	if continued.ForkedFrom == nil || *continued.ForkedFrom != *a.ForkedFrom || child.ProviderSessionID == source.ProviderSessionID {
		t.Fatalf("lost branch ancestry on continuation: %+v", continued)
	}
	if !callMCPTool(t, client, ToolFork, ForkInput{Handle: a.Handle, Prompt: "x"}).IsError {
		t.Fatal("fork used a partial answer when the last answer lacked a checkpoint")
	}
	if got := decodeToolResult(t, callMCPTool(t, client, ToolInspect, HandleInput{Handle: source.Name})); got.InvocationID != next.InvocationID {
		t.Fatal("fork advanced parent")
	}
	for _, input := range []map[string]any{
		{"handle": source.Name, "prompt": "x", "from_invocation_id": a.InvocationID},
		{"handle": source.Name, "prompt": "x", "from_invocation_id": ""},
		{"handle": source.Name, "prompt": "x", "model": "opus"},
	} {
		if !callMCPTool(t, client, ToolFork, input).IsError {
			t.Fatalf("accepted invalid fork %v", input)
		}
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
	_, s := terminalConversationForAsyncTest(t, root)
	var out bytes.Buffer
	err := Fork(ForkOptions{Root: root, Handle: s.Name, Prompt: "x", Stdout: &out})
	if err == nil || out.Len() != 0 {
		t.Fatalf("missing source accepted: %v %s", err, out.String())
	}
}

func TestForkRefusesIsolatedSource(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	_, session := terminalConversationForAsyncTest(t, root)
	session.Sandbox = SandboxIsolated
	mustNoErr(t, persistSession(root, session))
	var out bytes.Buffer
	err := Fork(ForkOptions{Root: root, Handle: session.Name, Prompt: "x", Stdout: &out})
	if err == nil || !strings.Contains(err.Error(), "isolated") || out.Len() != 0 {
		t.Fatalf("isolated fork: %v %s", err, out.String())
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

func TestForkCancelDuringSetup(t *testing.T) {
	root, bin := writeDispatchRepo(t, dispatchRepoConfig{}), t.TempDir()
	run, s := terminalConversationForAsyncTest(t, root)
	_, err := updateRunEvidence(run.Dir, func(r *RunRecord) error {
		r.ProviderSessionID, r.Checkpoint, r.CheckpointWorkDir = s.ProviderSessionID, "first", root
		return nil
	})
	mustNoErr(t, err)
	writeTestFile(t, filepath.Join(bin, "codex"), `#!/bin/sh
case "$1" in
 --version) echo 0.179.0;;
 app-server) touch setup; exec sleep 30;;
 *) touch unexpected; exit 1;;
esac
`, 0o700)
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

func TestForkHostsRejectMissingOrWrongProvenance(t *testing.T) {
	source := &forkSource{SessionID: "source", Checkpoint: "turn"}
	for _, tc := range []struct{ agent, response string }{
		{AgentCodex, `{"thread":{"id":"child","forkedFromId":"another"}}`},
		{AgentMuse, `{"session":{"sessionId":"child","forkedFrom":{"sessionId":"source","cutExplicit":false}}}`},
	} {
		var sent bytes.Buffer
		enc := json.NewEncoder(&sent)
		dec := json.NewDecoder(strings.NewReader(`{"id":1,"result":{"schema":{"version":1}}}{"id":2,"result":` + tc.response + `}`))
		var err error
		if tc.agent == AgentCodex {
			_, err = forkCodex(enc, dec, source, "/work")
		} else {
			_, err = forkMuse(enc, dec, source, RunRecord{ID: "12345678-1234-4234-8234-123456789abc"})
		}
		if err == nil || !strings.Contains(sent.String(), `"lastTurnId":"turn"`) {
			t.Fatalf("%s failed to enforce the cut: %v %s", tc.agent, err, &sent)
		}
	}
}

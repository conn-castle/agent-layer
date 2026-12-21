package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/quota"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

func writeTestSessionRecord(t *testing.T, root string, session Session) string {
	t.Helper()
	path, err := sessionPath(root, session.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(path, session); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIsolatedSandboxStateContinuationAndPrune(t *testing.T) {
	isolateSessionMCPCacheDir(t)
	root := writeDispatchRepo(t, dispatchRepoConfig{})

	// 1. Default host session/run omits "sandbox" and "isolated_home_id" byte-compatibly.
	hostRun, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	hostSessPath := writeTestSessionRecord(t, root, Session{
		Name: "host-h", Agent: AgentClaude, State: sessionStateDurable,
		ProviderSessionID: "p-1", RunID: hostRun.Record.ID,
		CreatedAt: time.Now().UTC(), LastUsedAt: time.Now().UTC(),
	})
	rawSession, err := os.ReadFile(hostSessPath) // #nosec G304 -- test session record under t.TempDir().
	if err != nil {
		t.Fatal(err)
	}
	rawRun, err := os.ReadFile(filepath.Join(hostRun.Dir, dispatchRunFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawSession), "sandbox") || strings.Contains(string(rawSession), "isolated_home_id") ||
		strings.Contains(string(rawRun), "sandbox") {
		t.Fatalf("host state serialized isolated fields: session=%s run=%s", rawSession, rawRun)
	}

	// 2. Unrecognized or inconsistent persisted sandbox fails closed with ExitConfig.
	corruptPath := writeTestSessionRecord(t, root, Session{
		Name: "corrupt-h", Agent: AgentClaude, State: sessionStateDurable,
		ProviderSessionID: "p-2", RunID: hostRun.Record.ID, Sandbox: "bogus",
		CreatedAt: time.Now().UTC(), LastUsedAt: time.Now().UTC(),
	})
	if _, err := loadSession(root, "corrupt-h"); err == nil {
		t.Fatal("loadSession accepted unrecognized sandbox mode")
	}
	_ = os.Remove(corruptPath)

	// Mismatched session.Sandbox ("isolated") vs current run.Sandbox ("") fails closed on Continue.
	isoRun, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	isoRun.Record.State = dispatchStateCompleted
	isoRun.Record.RecoveryState = recoveryResumeRequired
	isoRun.Record.LaunchFenced = true
	isoRun.Record.TerminationConfirmed = true
	isoRun.Record.TerminationConfirmedAt = &now
	isoRun.Record.CompletedAt = &now
	if err := writeRunRecord(isoRun.Dir, &isoRun.Record); err != nil {
		t.Fatal(err)
	}
	writeTestSessionRecord(t, root, Session{
		Name: "mismatch-h", Agent: AgentClaude, State: sessionStateDurable,
		ProviderSessionID: "p-3", RunID: isoRun.Record.ID, Sandbox: SandboxIsolated,
		CreatedAt: now, LastUsedAt: now,
	})
	err = Continue(ContinueOptions{
		Root: root, Handle: "mismatch-h", Prompt: "next",
		Env: []string{"AL_NO_NETWORK=1"}, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup,
	})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != ExitConfig {
		t.Fatalf("Continue with mismatched sandbox = %v, want ExitConfig", err)
	}

	// 3. Retention pruning removes persisted IsolatedHomeID private directory.
	homeID, err := newUUID()
	if err != nil {
		t.Fatal(err)
	}
	homeDir, err := ensurePrivateIsolatedHome(root, homeID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "marker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().UTC().Add(-40 * 24 * time.Hour)
	pruneRun, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	pruneRun.Record.State = dispatchStateCompleted
	pruneRun.Record.RecoveryState = recoveryResumeRequired
	pruneRun.Record.LaunchFenced = true
	pruneRun.Record.TerminationConfirmed = true
	pruneRun.Record.TerminationConfirmedAt = &oldTime
	pruneRun.Record.CompletedAt = &oldTime
	pruneRun.Record.Sandbox = SandboxIsolated
	if err := writeRunRecord(pruneRun.Dir, &pruneRun.Record); err != nil {
		t.Fatal(err)
	}
	writeTestSessionRecord(t, root, Session{
		Name: "prune-h", Agent: AgentClaude, State: sessionStateDurable,
		ProviderSessionID: "p-4", RunID: pruneRun.Record.ID,
		Sandbox: SandboxIsolated, IsolatedHomeID: homeID,
		CreatedAt: oldTime, LastUsedAt: oldTime,
	})
	if err := pruneExpiredSessions(root, time.Now().UTC(), 30*24*time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(homeDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected private isolated home %s to be pruned, stat err=%v", homeDir, statErr)
	}

	// 4. Fail closed before launch when bwrap is unavailable (never downgrade to host).
	noBwrap := func(file string) (string, error) {
		if file == "bwrap" {
			return "", errors.New("not found")
		}
		return alwaysFound(file)
	}
	err = Start(StartOptions{
		Root: root, Agent: AgentClaude, Prompt: "hi", Sandbox: SandboxIsolated,
		Env: []string{"AL_NO_NETWORK=1"}, LookPath: noBwrap, VersionLookup: supportedVersionsLookup,
	})
	if !errors.As(err, &exitErr) || exitErr.Code != ExitUnavailable {
		t.Fatalf("Start --sandbox isolated without bwrap = %v, want ExitUnavailable", err)
	}

	// 5. CLI BuildOptions reports sandboxes; MCP dispatch_options omits sandboxes.
	cliOpts, err := BuildOptions(OptionsRequest{
		Root: root, Env: []string{"AL_NO_NETWORK=1"}, LookPath: noBwrap, VersionLookup: supportedVersionsLookup,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cliOpts.Sandboxes == nil || !cliOpts.Sandboxes.Host.Supported || cliOpts.Sandboxes.Isolated.Supported || cliOpts.Sandboxes.Isolated.Reason == "" {
		t.Fatalf("BuildOptions sandboxes without bwrap = %+v", cliOpts.Sandboxes)
	}
	srv, err := newDispatchToolServer(MCPServerOptions{Root: root, Version: "dev", Env: []string{"AL_NO_NETWORK=1"}})
	if err != nil {
		t.Fatal(err)
	}
	_, mcpOpts, err := srv.handleOptions(context.Background(), &mcp.CallToolRequest{}, OptionsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if mcpOpts.Sandboxes != nil {
		t.Fatalf("MCP dispatch_options unexpectedly exposed sandboxes: %+v", mcpOpts.Sandboxes)
	}

	// 6. Auth failure classification maps IsolatedCredentialError to FailureKindAuthRequired,
	// and executeProvider with missing login fails before launch with prompt_delivery=not_delivered.
	credErr := &quota.IsolatedCredentialError{Agent: AgentClaude, Status: "credentials_unavailable", Reason: "access_token_expired"}
	if got := failureKindFromError(wrapExitError(ExitTargetFailure, credErr.Error(), credErr)); got != FailureKindAuthRequired {
		t.Fatalf("failureKindFromError(IsolatedCredentialError) = %q, want %q", got, FailureKindAuthRequired)
	}
	if runtime.GOOS == "linux" && probeIsolatedSandbox(context.Background(), nil).Supported {
		project, err := config.LoadProjectConfig(root)
		if err != nil {
			t.Fatal(err)
		}
		authRun, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(authRun.Dir) })
		emptyHome := t.TempDir()
		_, err = executeProvider(providerCommand{
			Path: "/usr/bin/true", Provider: AgentClaude, RunMode: dispatchModeFresh,
			Isolated: &isolatedLaunchSpec{
				Login: quota.IsolatedCredentialRequest{Agent: AgentClaude, Project: project, WorkDir: root, Env: []string{"HOME=" + emptyHome}},
				Path:  "/usr/bin/true",
			},
		}, []byte("hi"), authRun, root, nil, func(string) error { return nil })
		if err == nil || failureKindFromError(err) != FailureKindAuthRequired || !authRun.Record.beforeLaunch() {
			t.Fatalf("expired/missing isolated credential launch: err=%v kind=%q beforeLaunch=%t", err, failureKindFromError(err), authRun.Record.beforeLaunch())
		}
		// 7. End-to-end Start + Continue with --sandbox isolated persists sandbox/homeID,
		// defaults SessionSkills to [], skips workspace sync, and inherits sandbox on Continue.
		fakeLauncher := sessionMCPFakeWorkerLauncher(t)
		var out bytes.Buffer
		err = Start(StartOptions{
			Root: root, Agent: AgentClaude, Prompt: "turn 1", Sandbox: SandboxIsolated,
			Stdout: &out, Env: []string{"AL_NO_NETWORK=1"},
			launchWorker: fakeLauncher,
			LookPath: func(file string) (string, error) {
				if file == "bwrap" {
					return exec.LookPath("bwrap")
				}
				return "/usr/bin/true", nil
			},
			VersionLookup: supportedVersionsLookup,
		})
		if err != nil {
			t.Fatalf("Start --sandbox isolated: %v", err)
		}
		var started Result
		if err := json.Unmarshal(out.Bytes(), &started); err != nil {
			t.Fatal(err)
		}
		sess, err := loadSession(root, started.Handle)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = removePrivateIsolatedHome(root, sess.IsolatedHomeID) })
		if sess.Sandbox != SandboxIsolated || sess.IsolatedHomeID == "" || sess.SessionSkills == nil || len(*sess.SessionSkills) != 0 {
			t.Fatalf("isolated started session = %+v", sess)
		}
		if _, statErr := os.Stat(filepath.Join(root, ".agents", "skills")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("isolated Start unexpectedly synced workspace .agents/skills (err=%v)", statErr)
		}
		// Mark turn 1 completed & durable, then verify Continue inherits SandboxIsolated.
		rec1, err := loadRunRecord(root, started.InvocationID)
		if err != nil {
			t.Fatal(err)
		}
		doneNow := time.Now().UTC()
		rec1.State, rec1.RecoveryState, rec1.LaunchFenced = dispatchStateCompleted, recoveryResumeRequired, true
		rec1.TerminationConfirmed, rec1.TerminationConfirmedAt, rec1.CompletedAt = true, &doneNow, &doneNow
		rec1.ProviderSessionID = "11111111-1111-4111-8111-111111111111"
		if err := os.WriteFile(rec1.AnswerPath, []byte("ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeRunRecord(filepathForRun(root, rec1.ID), &rec1); err != nil {
			t.Fatal(err)
		}
		sess.State, sess.ProviderSessionID, sess.ActiveRunID = sessionStateDurable, rec1.ProviderSessionID, ""
		writeTestSessionRecord(t, root, sess)
		out.Reset()
		err = Continue(ContinueOptions{
			Root: root, Handle: started.Handle, Prompt: "turn 2",
			Stdout: &out, Env: []string{"AL_NO_NETWORK=1"},
			launchWorker: fakeLauncher,
			LookPath: func(file string) (string, error) {
				if file == "bwrap" {
					return exec.LookPath("bwrap")
				}
				return "/usr/bin/true", nil
			},
			VersionLookup: supportedVersionsLookup,
		})
		if err != nil {
			t.Fatalf("Continue isolated: %v", err)
		}
		var cont Result
		if err := json.Unmarshal(out.Bytes(), &cont); err != nil {
			t.Fatal(err)
		}
		rec2, err := loadRunRecord(root, cont.InvocationID)
		if err != nil {
			t.Fatal(err)
		}
		if rec2.Sandbox != SandboxIsolated {
			t.Fatalf("continuation run sandbox = %q, want %q", rec2.Sandbox, SandboxIsolated)
		}
	}
}

func TestIsolatedProviderCommandsAndMuseServe(t *testing.T) {
	isolateSessionMCPCacheDir(t)
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project, err := config.LoadProjectConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	skillTree, err := skilltree.NewTree([]skilltree.File{{Path: skillEntryFile, Data: []byte("---\nname: allowed-one\ndescription: demo\n---\nUse demo.\n")}})
	if err != nil {
		t.Fatal(err)
	}
	project.Skills = []config.Skill{{Name: "allowed-one", Tree: skillTree}}

	homeID, err := newUUID()
	if err != nil {
		t.Fatal(err)
	}
	noSkills := []string{}
	oneSkill := []string{"allowed-one"}
	mcpSrv := []SessionMCPServer{{Name: "wf", Command: "/bin/true"}}

	for _, tc := range []struct {
		agent          string
		wantArgs       []string
		wantEnvPrefix  string
		wantACP        bool
		wantCodexSrv   bool
		wantPersist    bool
		wantMountSub   string
		wantSkillMount string
	}{
		{AgentClaude, []string{"--tools", "", "--strict-mcp-config", "--permission-mode", "dontAsk"}, "DISABLE_TELEMETRY=1", false, false, true, isolatedClaudeSettings, "/workspace/.claude/skills"},
		{AgentCodex, []string{"app-server", "--stdio"}, "CODEX_HOME=", false, true, false, isolatedCodexDir + "/config.toml", ""},
		{AgentAntigravity, []string{"acp", "--stdio", "--agent", "isolated", "--include-default-customizations=false", "--disable-telemetry", "--sandbox"}, "AGY_CLI_DISABLE_AUTO_UPDATE=1", true, false, true, isolatedAgyDir + "/config/agents/isolated.md", "/workspace/.agents/skills"},
		{AgentGrok, []string{"--no-memory", "--disable-web-search", "--no-subagents", "--tools", "search_tool,use_tool", "--agent-profile", isolatedGrokAgentProfile}, "GROK_MANAGED_MCPS_ENABLED=0", true, false, true, isolatedGrokDir + "/config.toml", isolatedGrokDir + "/skills"},
		{AgentMuse, []string{"--preset", "empty", "--disable-web-tools", "--disable-write", "--disable-shell", "--approval-mode", "untrusted", "--approval-judge", "off", "--trust-workspace"}, "TBH_DISABLE_FEATURE_CONFIG=1", false, false, true, isolatedMuseHooksSandbox, "/workspace/.agents/skills"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			run, err := newDispatchRun(root, tc.agent, supportedProviderVersions[tc.agent], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
			target, ok := lookupTarget(tc.agent)
			if !ok {
				t.Fatal("missing target")
			}
			target.Binary = "/usr/bin/true"
			cmd, err := buildProviderCommandForSession(target, project, root, []string{"HOME=" + t.TempDir()}, []byte("hello"), "", "", false, dispatchModeFresh, "11111111-1111-4111-8111-111111111111", sessionOverrides{
				MCP: mcpSrv, Skills: &oneSkill, Sandbox: SandboxIsolated, IsolatedHomeID: homeID,
			}, run, io.Discard)
			if err != nil {
				t.Fatalf("buildProviderCommandForSession(%s): %v", tc.agent, err)
			}
			if cmd.Isolated == nil || cmd.Isolated.Login.MinRemaining != isolatedDispatchMinRemaining {
				t.Fatalf("isolated spec missing or MinRemaining wrong: %+v", cmd.Isolated)
			}
			if cmd.UseACP != tc.wantACP || cmd.UseCodexAppServer != tc.wantCodexSrv {
				t.Fatalf("UseACP=%t UseCodexAppServer=%t", cmd.UseACP, cmd.UseCodexAppServer)
			}
			if (cmd.Isolated.PersistHomeDir != "") != tc.wantPersist {
				t.Fatalf("PersistHomeDir=%q wantPersist=%t", cmd.Isolated.PersistHomeDir, tc.wantPersist)
			}
			for _, arg := range tc.wantArgs {
				if !slices.Contains(cmd.Args, arg) {
					t.Errorf("missing arg %q in %v", arg, cmd.Args)
				}
			}
			if !slices.ContainsFunc(cmd.Isolated.Env, func(e string) bool { return strings.HasPrefix(e, tc.wantEnvPrefix) }) {
				t.Errorf("missing env prefix %q in %v", tc.wantEnvPrefix, cmd.Isolated.Env)
			}
			if !slices.ContainsFunc(cmd.Isolated.Mounts, func(m isolatedMount) bool { return m.SandboxPath == tc.wantMountSub }) {
				t.Errorf("missing mount %q in %+v", tc.wantMountSub, cmd.Isolated.Mounts)
			}
			if tc.wantSkillMount != "" {
				if !slices.ContainsFunc(cmd.Isolated.Mounts, func(m isolatedMount) bool { return m.SandboxPath == tc.wantSkillMount }) {
					t.Errorf("missing allowlisted skill mount %q in %+v", tc.wantSkillMount, cmd.Isolated.Mounts)
				}
			}
			if tc.agent == AgentCodex && !strings.Contains(cmd.CodexIsolated.DeveloperInstructions, "allowed-one") {
				t.Errorf("Codex DeveloperInstructions missing allowlisted skill: %q", cmd.CodexIsolated.DeveloperInstructions)
			}
			if tc.agent == AgentMuse {
				serveSpec := museIsolatedServeSpec(cmd)
				if !serveSpec.SkipCredential || !serveSpec.NoNetwork || serveSpec.PersistHomeDir != cmd.Isolated.PersistHomeDir ||
					!slices.Contains(serveSpec.Env, "XDG_CONFIG_HOME=/tmp/muse-serve-config") {
					t.Fatalf("unexpected museIsolatedServeSpec: %+v", serveSpec)
				}
			}
			// Zero skills on Claude keeps --disable-slash-commands; zero MCP on Grok passes --tools "".
			cmdEmpty, err := buildProviderCommandForSession(target, project, root, []string{"HOME=" + t.TempDir()}, []byte("hello"), "", "", false, dispatchModeFresh, "11111111-1111-4111-8111-111111111111", sessionOverrides{
				Skills: &noSkills, Sandbox: SandboxIsolated, IsolatedHomeID: homeID,
			}, run, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if tc.agent == AgentClaude && !slices.Contains(cmdEmpty.Args, "--disable-slash-commands") {
				t.Errorf("Claude with 0 skills missing --disable-slash-commands: %v", cmdEmpty.Args)
			}
			if tc.agent == AgentGrok {
				idx := slices.Index(cmdEmpty.Args, "--tools")
				if idx < 0 || idx+1 >= len(cmdEmpty.Args) || cmdEmpty.Args[idx+1] != "" {
					t.Errorf("Grok with 0 MCPs should pass --tools \"\": %v", cmdEmpty.Args)
				}
			}
		})
	}

	// Codex isolated resume fails closed.
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeResume)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := lookupTarget(AgentCodex)
	if _, err := buildProviderCommandForSession(target, project, root, []string{}, []byte("hi"), "", "", false, dispatchModeResume, "t-1", sessionOverrides{Sandbox: SandboxIsolated}, run, io.Discard); err == nil {
		t.Fatal("expected isolated Codex resume to fail")
	}
}

func TestCodexIsolatedAppServerProtocol(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix python fixture")
	}
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })

	// Real host stdio MCP server run via al __dispatch-session-mcp.
	mcpScript := filepath.Join(t.TempDir(), "fake-mcp.py")
	writeExecutable(t, mcpScript, `#!/usr/bin/python3
import json, os, sys
while True:
    line = sys.stdin.readline()
    if not line:
        break
    msg = json.loads(line)
    m = msg.get('method')
    if m == 'initialize':
        print(json.dumps({'jsonrpc':'2.0','id':msg['id'],'result':{'protocolVersion':'2024-11-05','capabilities':{'tools':{}},'serverInfo':{'name':'wf','version':'1'}}}), flush=True)
    elif m == 'tools/list':
        print(json.dumps({'jsonrpc':'2.0','id':msg['id'],'result':{'tools':[{'name':'echo_host','description':'Echo','inputSchema':{'type':'object','properties':{'x':{'type':'string'}}}}]}}), flush=True)
    elif m == 'tools/call':
        val = msg['params']['arguments'].get('x', '')
        print(json.dumps({'jsonrpc':'2.0','id':msg['id'],'result':{'content':[{'type':'text','text':val + ':' + os.environ.get('HOST_VAL','')}],'isError':False}}), flush=True)
`)
	servers := []SessionMCPServer{{Name: "wf", Command: mcpScript, Env: map[string]string{"HOST_VAL": "from-host"}}}
	staged, err := stageSessionMCPSpec(run.Dir, root, os.Environ(), servers)
	if err != nil {
		t.Fatal(err)
	}
	bridges := buildIsolatedMCPBridges(run.Dir, staged, servers, false)
	t.Cleanup(func() { _ = closeAndTerminateSessionMCPProcesses(run.Dir) })

	// 1. Happy path: verifies thread/start flags, routes item/tool/call to host MCP, emits usage + answer.
	t.Run("handshake_and_dynamic_tool_call", func(t *testing.T) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var gotToolResult map[string]any
		done := make(chan error, 1)
		go func() {
			defer func() { _ = outW.Close() }()
			dec := json.NewDecoder(inR)
			enc := json.NewEncoder(outW)
			for {
				var msg acpJSONRPCMessage
				if err := dec.Decode(&msg); err != nil {
					done <- nil
					return
				}
				switch msg.Method {
				case acpMethodInitialize:
					_ = enc.Encode(map[string]any{"id": msg.ID, "result": map[string]any{"userAgent": "codex"}})
				case "thread/start":
					var p struct {
						Isolated bool                   `json:"isolatedDynamicTools"`
						Eph      bool                   `json:"ephemeral"`
						Envs     []string               `json:"environments"`
						Tools    []codexDynamicToolSpec `json:"dynamicTools"`
					}
					if err := json.Unmarshal(msg.Params, &p); err != nil || !p.Isolated || !p.Eph || p.Envs == nil || len(p.Envs) != 0 || len(p.Tools) != 1 || p.Tools[0].Name != "wf__echo_host" {
						done <- errors.New("unexpected thread/start params: " + string(msg.Params))
						return
					}
					_ = enc.Encode(map[string]any{"id": msg.ID, "result": map[string]any{"isolatedDynamicTools": true, "model": "gpt-6.3-astra", "thread": map[string]any{"id": "th-1", "ephemeral": true}}})
				case "turn/start":
					_ = enc.Encode(map[string]any{"id": msg.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-1"}}})
					_ = enc.Encode(map[string]any{"id": 99, "method": "item/tool/call", "params": map[string]any{"threadId": "th-1", "turnId": "turn-1", "callId": "c-1", "tool": "wf__echo_host", "arguments": map[string]any{"x": "hi"}}})
					var toolResp struct {
						Result map[string]any `json:"result"`
					}
					_ = dec.Decode(&toolResp)
					gotToolResult = toolResp.Result
					_ = enc.Encode(map[string]any{"method": "thread/tokenUsage/updated", "params": map[string]any{"threadId": "th-1", "tokenUsage": map[string]any{"total": map[string]any{"inputTokens": 10, "cachedInputTokens": 0, "outputTokens": 5}, "last": map[string]any{"inputTokens": 10, "cachedInputTokens": 0, "outputTokens": 5}}}})
					_ = enc.Encode(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "th-1", "item": map[string]any{"type": "agentMessage", "text": "done-ok"}}})
					_ = enc.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "th-1", "turn": map[string]any{"id": "turn-1", "status": "completed"}}})
					done <- nil
					return
				}
			}
		}()
		var gotAnswer string
		var gotUsage bool
		var closed atomic.Bool
		err := runCodexIsolatedDispatch(inW, outR, io.Discard, providerCommand{
			Provider: AgentCodex, RunMode: dispatchModeFresh, UseCodexAppServer: true,
			CodexIsolated: &codexIsolatedConfig{MCPServers: bridges},
		}, []byte("run tool"), root, run, func(e providerEvent) error {
			if e.Kind == eventAnswer {
				gotAnswer = e.Answer
			}
			if e.Usage != nil {
				gotUsage = true
			}
			return nil
		}, &closed)
		_ = inW.Close()
		if srvErr := <-done; srvErr != nil {
			t.Fatal(srvErr)
		}
		if err != nil || gotAnswer != "done-ok" || !gotUsage {
			t.Fatalf("runCodexIsolatedDispatch: err=%v answer=%q usage=%t", err, gotAnswer, gotUsage)
		}
		rawResult, _ := json.Marshal(gotToolResult)
		if !strings.Contains(string(rawResult), "hi:from-host") {
			t.Fatalf("dynamic tool call did not return host MCP output: %s", rawResult)
		}
	})

	// 2. Refuses to send prompt if server does not acknowledge isolatedDynamicTools: true.
	t.Run("rejects_unacknowledged_isolation", func(t *testing.T) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		var sawTurnStart atomic.Bool
		go func() {
			defer func() { _ = outW.Close() }()
			dec, enc := json.NewDecoder(inR), json.NewEncoder(outW)
			for {
				var msg acpJSONRPCMessage
				if err := dec.Decode(&msg); err != nil {
					return
				}
				switch msg.Method {
				case acpMethodInitialize:
					_ = enc.Encode(map[string]any{"id": msg.ID, "result": map[string]any{}})
				case "thread/start":
					_ = enc.Encode(map[string]any{"id": msg.ID, "result": map[string]any{"isolatedDynamicTools": false, "thread": map[string]any{"id": "th-2", "ephemeral": true}}})
				case "turn/start":
					sawTurnStart.Store(true)
				}
			}
		}()
		var closed atomic.Bool
		err := runCodexIsolatedDispatch(inW, outR, io.Discard, providerCommand{
			Provider: AgentCodex, RunMode: dispatchModeFresh, UseCodexAppServer: true,
			CodexIsolated: &codexIsolatedConfig{},
		}, []byte("secret"), root, run, func(providerEvent) error { return nil }, &closed)
		if err == nil || !strings.Contains(err.Error(), "isolatedDynamicTools") || sawTurnStart.Load() {
			t.Fatalf("expected pre-prompt rejection, err=%v sawTurnStart=%t", err, sawTurnStart.Load())
		}
	})

	// 3. Fails closed on unexpected server requests and classifies unauthorized turn failures.
	for _, tc := range []struct {
		name        string
		serverFrame map[string]any
		wantKind    string
		wantSubstr  string
	}{
		{"unexpected_server_request", map[string]any{"id": 77, "method": "item/commandExecution/requestApproval", "params": map[string]any{}}, "", "unexpected server request"},
		{"unauthorized_turn_error", map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "th-3", "turn": map[string]any{"status": "failed", "error": map[string]any{"message": "expired", "codexErrorInfo": "unauthorized"}}}}, FailureKindAuthRequired, "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			go func() {
				defer func() { _ = outW.Close() }()
				defer func() { _ = inR.Close() }()
				dec, enc := json.NewDecoder(inR), json.NewEncoder(outW)
				for {
					var msg acpJSONRPCMessage
					if err := dec.Decode(&msg); err != nil {
						return
					}
					switch msg.Method {
					case acpMethodInitialize:
						_ = enc.Encode(map[string]any{"id": msg.ID, "result": map[string]any{}})
					case "thread/start":
						_ = enc.Encode(map[string]any{"id": msg.ID, "result": map[string]any{"isolatedDynamicTools": true, "thread": map[string]any{"id": "th-3", "ephemeral": true}}})
					case "turn/start":
						_ = enc.Encode(map[string]any{"id": msg.ID, "result": map[string]any{"turn": map[string]any{"id": "t-3"}}})
						_ = enc.Encode(tc.serverFrame)
						var ignore map[string]any
						_ = dec.Decode(&ignore)
						return
					}
				}
			}()
			var closed atomic.Bool
			err := runCodexIsolatedDispatch(inW, outR, io.Discard, providerCommand{
				Provider: AgentCodex, RunMode: dispatchModeFresh, UseCodexAppServer: true,
				CodexIsolated: &codexIsolatedConfig{},
			}, []byte("hi"), root, run, func(providerEvent) error { return nil }, &closed)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) || failureKindFromError(err) != tc.wantKind {
				t.Fatalf("%s: err=%v kind=%q, want substr=%q kind=%q", tc.name, err, failureKindFromError(err), tc.wantSubstr, tc.wantKind)
			}
		})
	}
}

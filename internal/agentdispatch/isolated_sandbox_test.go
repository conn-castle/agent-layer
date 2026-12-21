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

const isolatedTestSessionID = "11111111-1111-4111-8111-111111111111"

// sandboxedConversationForTest creates a completed conversation whose mapping
// and invocation record carry the given sandbox modes.
func sandboxedConversationForTest(t *testing.T, root, sessionSandbox, runSandbox string) (Session, *dispatchRun) {
	t.Helper()
	session, run := completedConversationForTest(t, root, AgentClaude, isolatedTestSessionID, false)
	run.Record.Sandbox = runSandbox
	if err := errors.Join(session.setSandbox(sessionSandbox, AgentClaude), writeJSONAtomic(filepath.Join(run.Dir, dispatchRunFile), run.Record), persistSession(root, session)); err != nil {
		t.Fatal(err)
	}
	return session, run
}

func requireExitCode(t *testing.T, err error, code int) {
	t.Helper()
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != code {
		t.Fatalf("error = %v, want exit code %d", err, code)
	}
}

// testMCPBridges stages servers for runDir and bridges each to its host wrapper.
func testMCPBridges(t *testing.T, runDir, workDir string, servers []SessionMCPServer) []isolatedMCPBridge {
	t.Helper()
	staged, err := stageSessionMCPSpec(runDir, workDir, os.Environ(), servers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeAndTerminateSessionMCPProcesses(runDir, providerTerminationGrace); err != nil {
			t.Errorf("host session MCP termination failed: %v", err)
		}
		_ = removeSessionMCPRuntimeDir(runDir)
	})
	bridges := make([]isolatedMCPBridge, 0, len(servers))
	for _, server := range servers {
		bridges = append(bridges, isolatedMCPBridge{
			ServerName: server.Name, Executable: staged.Executable,
			Args: sessionMCPWrapperArgsWithSpec(runDir, server.Name, staged.SpecPath, staged.Digest, false),
		})
	}
	return bridges
}

func TestSandboxStateFailsClosed(t *testing.T) {
	isolateSessionMCPCacheDir(t)
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	env := []string{"AL_NO_NETWORK=1"}

	// Host conversations stay byte-compatible: no sandbox field is written.
	host, hostRun := sandboxedConversationForTest(t, root, "", "")
	hostPath, err := sessionPath(root, host.Name)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{hostPath, filepath.Join(hostRun.Dir, dispatchRunFile)} {
		raw, err := os.ReadFile(path) // #nosec G304 -- test state under t.TempDir().
		if err != nil || strings.Contains(string(raw), "sandbox") || strings.Contains(string(raw), "isolated_home") {
			t.Fatalf("host state %s serialized sandbox fields (err=%v): %s", path, err, raw)
		}
	}

	// An unrecognized persisted mode is rejected.
	host.Sandbox = "bogus"
	if err := writeJSONAtomic(hostPath, host); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSession(root, host.Name); err == nil || os.Remove(hostPath) != nil {
		t.Fatal("loadSession accepted an unrecognized sandbox mode")
	}

	// A conversation cannot continue in a mode its last invocation did not use.
	mismatched, _ := sandboxedConversationForTest(t, root, SandboxIsolated, "")
	requireExitCode(t, Continue(ContinueOptions{
		Root: root, Handle: mismatched.Name, Prompt: "next", Env: env, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup,
	}), ExitConfig)

	// A continuation reservation recorded in another mode is never claimed.
	for _, modes := range [][2]string{{"", SandboxIsolated}, {SandboxIsolated, ""}} {
		session, previous := sandboxedConversationForTest(t, root, modes[0], modes[0])
		reserved, err := newReservedContinuationRun(root, session, previous.Record.ID, dispatchModeResume, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		reserved.Record.Sandbox = modes[1]
		session.ContinuationReservationID = reserved.Record.ID
		if err := errors.Join(writeRunRecord(reserved.Dir, &reserved.Record), persistSession(root, session)); err != nil {
			t.Fatal(err)
		}
		_, _, claimed, err := claimContinuationReservationWithMaxDepth(root, session.Name, reserved.Record.ID, 0, 0, func(*RunRecord, Session, RunRecord) {}, writeJSONAtomic)
		requireExitCode(t, err, ExitConfig)
		if modes[0] == "" {
			requireExitCode(t, Continue(ContinueOptions{
				Root: root, Reservation: &reserved.Record.ID, Prompt: "next", Env: env, LookPath: alwaysFound,
				VersionLookup: supportedVersionsLookup, launchWorker: sessionMCPFakeWorkerLauncher(t),
			}), ExitConfig)
		}
		reloaded, err := loadRunRecord(root, reserved.Record.ID)
		if err != nil || claimed || reloaded.State != dispatchStateReserved || reloaded.Sandbox != modes[1] {
			t.Fatalf("mismatched reservation changed: err=%v claimed=%t record=%+v", err, claimed, reloaded)
		}
	}

	// Without Bubblewrap, start fails before launch (honouring caller
	// cancellation outside the project lock) and options report why.
	noBwrap := func(file string) (string, error) {
		if file == "bwrap" {
			return "", exec.ErrNotFound
		}
		return "/usr/bin/true", nil
	}
	requireExitCode(t, Start(StartOptions{
		Root: root, Agent: AgentClaude, Prompt: "hi", Sandbox: SandboxIsolated, Env: env, LookPath: noBwrap, VersionLookup: supportedVersionsLookup,
	}), ExitUnavailable)
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	slowBwrap := filepath.Join(t.TempDir(), "bwrap")
	writeExecutable(t, slowBwrap, "#!/bin/sh\nsleep 10\n")
	requireExitCode(t, Start(StartOptions{
		Context: cancelledCtx, Root: root, Agent: AgentClaude, Prompt: "hi", Sandbox: SandboxIsolated, Env: env,
		LookPath: func(file string) (string, error) {
			if file == "bwrap" {
				return slowBwrap, nil
			}
			return "/usr/bin/true", nil
		},
		VersionLookup: supportedVersionsLookup,
	}), ExitUnavailable)
	options, err := BuildOptions(OptionsRequest{Root: root, Env: env, LookPath: noBwrap, VersionLookup: supportedVersionsLookup})
	if err != nil || !options.Sandboxes.Host.Supported || options.Sandboxes.Isolated.Supported || options.Sandboxes.Isolated.Reason == "" {
		t.Fatalf("BuildOptions sandboxes without bwrap = %+v, err=%v", options, err)
	}
	// MCP option requests skip the bwrap probe entirely.
	bwrapProbed := false
	mcpOpts, err := BuildOptions(OptionsRequest{
		Root: root, Env: env, VersionLookup: supportedVersionsLookup, skipSandboxProbe: true,
		LookPath: func(file string) (string, error) {
			if file == "bwrap" {
				bwrapProbed = true
			}
			return alwaysFound(file)
		},
	})
	if err != nil || mcpOpts.Sandboxes != nil || bwrapProbed {
		t.Fatalf("skipSandboxProbe BuildOptions: sandboxes=%+v probed=%t err=%v", mcpOpts.Sandboxes, bwrapProbed, err)
	}
	server, err := newDispatchToolServer(MCPServerOptions{Root: root, Version: "dev", Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if _, mcpOptions, err := server.handleOptions(context.Background(), &mcp.CallToolRequest{}, OptionsInput{}); err != nil || mcpOptions.Sandboxes != nil {
		t.Fatalf("MCP dispatch_options sandboxes = %+v, err=%v", mcpOptions.Sandboxes, err)
	}

	// Linked worktree XDG_CACHE_HOME inside the active workspace falls back
	// outside both roots for both isolated homes and private session MCP specs;
	// a failed home removal retains the session mapping for retry.
	worktree := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(worktree, "cache"))
	wtHome, err := privateIsolatedHomeDir(root, worktree, isolatedTestSessionID)
	if err != nil || pathWithinAnyRoot(wtHome, root, worktree) {
		t.Fatalf("linked worktree isolated home = %q (err=%v), want outside both roots", wtHome, err)
	}
	wtSpec, err := privateSessionSpecPath(root, worktree, isolatedTestSessionID)
	if err != nil || pathWithinAnyRoot(wtSpec, root, worktree) {
		t.Fatalf("linked worktree session MCP spec = %q (err=%v), want outside both roots", wtSpec, err)
	}

	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	pruned, _ := sandboxedConversationForTest(t, root, SandboxIsolated, SandboxIsolated)
	home, err := privateIsolatedHomeDir(root, root, pruned.IsolatedHomeID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// Make parent read-only so home removal fails; the mapping must stay for retry.
	parentDir := filepath.Dir(home)
	if err := os.Chmod(parentDir, 0o500); err != nil { // #nosec G302 -- test permission failure.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parentDir, 0o700) }) // #nosec G302 -- test cleanup.
	if err := pruneExpiredSessions(root, time.Now().Add(40*24*time.Hour), 30*24*time.Hour, ""); err == nil {
		t.Fatal("pruneExpiredSessions ignored isolated home removal failure")
	}
	if _, err := loadSession(root, pruned.Name); err != nil {
		t.Fatalf("session mapping was deleted despite isolated home removal failure: %v", err)
	}
	if err := os.Chmod(parentDir, 0o700); err != nil { // #nosec G302 -- restore test dir perms.
		t.Fatal(err)
	}
	if err := pruneExpiredSessions(root, time.Now().Add(40*24*time.Hour), 30*24*time.Hour, ""); err != nil {
		t.Fatalf("retry pruneExpiredSessions failed: %v", err)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private isolated home %s survived pruning: %v", home, err)
	}

	// Long valid session MCP server names stay well under Linux's 108-byte sun_path limit.
	if sock := isolatedSandboxMCPSocketPath(strings.Repeat("a", maxSessionMCPServerNameLen)); len(sock) >= 104 {
		t.Fatalf("sandbox MCP socket path too long (%d bytes): %s", len(sock), sock)
	}
}

func TestIsolatedStartAndContinue(t *testing.T) {
	if !probeIsolatedSandbox(t.Context(), exec.LookPath).Supported {
		t.Skip("isolated dispatch needs working Bubblewrap")
	}
	isolateSessionMCPCacheDir(t)
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project, err := config.LoadProjectConfig(root)
	if err != nil {
		t.Fatal(err)
	}

	// A missing subscription login fails before launch as an auth failure.
	run, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	_, err = executeProvider(providerCommand{
		Path: "/usr/bin/true", Provider: AgentClaude, RunMode: dispatchModeFresh,
		Isolated: &isolatedLaunchSpec{
			Login: quota.IsolatedCredentialRequest{Agent: AgentClaude, Project: project, WorkDir: root, Env: []string{"HOME=" + t.TempDir()}},
			Path:  "/usr/bin/true",
		},
	}, []byte("hi"), run, root, nil, func(string) error { return nil })
	if failureKindFromError(err) != FailureKindAuthRequired || !run.Record.beforeLaunch() {
		t.Fatalf("missing isolated login: err=%v kind=%q beforeLaunch=%t", err, failureKindFromError(err), run.Record.beforeLaunch())
	}

	// Start records the mode, a private home, and zero repo skills without
	// projecting into the workspace; continue inherits the mode.
	lookPath := func(file string) (string, error) {
		if file == "bwrap" {
			return exec.LookPath(file)
		}
		return "/usr/bin/true", nil
	}
	var out bytes.Buffer
	var started, continued Result
	err = Start(StartOptions{
		Root: root, Agent: AgentClaude, Prompt: "turn 1", Sandbox: SandboxIsolated, Stdout: &out, Env: []string{"AL_NO_NETWORK=1"},
		launchWorker: sessionMCPFakeWorkerLauncher(t), LookPath: lookPath, VersionLookup: supportedVersionsLookup,
	})
	if err := errors.Join(err, json.Unmarshal(out.Bytes(), &started)); err != nil {
		t.Fatalf("Start --sandbox isolated: %v", err)
	}
	session, err := loadSession(root, started.Handle)
	if err != nil || session.Sandbox != SandboxIsolated || session.IsolatedHomeID == "" || session.SessionSkills == nil || len(*session.SessionSkills) != 0 {
		t.Fatalf("isolated session = %+v, err=%v", session, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents", "skills")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated start projected workspace skills: %v", err)
	}
	markInvocationTerminalConfirmed(t, root, started.InvocationID, started.Handle, dispatchStateCompleted, isolatedTestSessionID)
	out.Reset()
	err = Continue(ContinueOptions{
		Root: root, Handle: started.Handle, Prompt: "turn 2", Stdout: &out, Env: []string{"AL_NO_NETWORK=1"},
		launchWorker: sessionMCPFakeWorkerLauncher(t), LookPath: lookPath, VersionLookup: supportedVersionsLookup,
	})
	if err := errors.Join(err, json.Unmarshal(out.Bytes(), &continued)); err != nil {
		t.Fatalf("Continue isolated: %v", err)
	}
	if record, err := loadRunRecord(root, continued.InvocationID); err != nil || record.Sandbox != SandboxIsolated {
		t.Fatalf("continuation sandbox = %q, err=%v", record.Sandbox, err)
	}
}

func TestIsolatedProviderCommands(t *testing.T) {
	isolateSessionMCPCacheDir(t)
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project, err := config.LoadProjectConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	skill, err := skilltree.NewTree([]skilltree.File{{Path: skillEntryFile, Data: []byte("---\nname: allowed-one\ndescription: demo\n---\nUse demo.\n")}})
	if err != nil {
		t.Fatal(err)
	}
	project.Skills = []config.Skill{{Name: "allowed-one", Tree: skill}}
	homeID, err := newUUID()
	if err != nil {
		t.Fatal(err)
	}
	build := func(t *testing.T, agent, mode string, overrides sessionOverrides) (providerCommand, error) {
		run, err := newDispatchRun(root, agent, supportedProviderVersions[agent], mode)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
		target, _ := lookupTarget(agent)
		target.Binary = "/usr/bin/true"
		overrides.Sandbox, overrides.IsolatedHomeID = SandboxIsolated, homeID
		return buildProviderCommandForSession(target, project, root, []string{"HOME=" + t.TempDir()}, []byte("hello"), "", "", false, mode, isolatedTestSessionID, overrides, run, io.Discard)
	}

	for _, tc := range []struct {
		agent      string
		args       []string
		env        string
		persist    bool
		mount      string
		skillMount string
	}{
		{AgentClaude, []string{"--tools", "", "--strict-mcp-config", "--permission-mode", "dontAsk"}, "DISABLE_TELEMETRY=1", true, isolatedClaudeSettings, "/workspace/.claude/skills"},
		{AgentCodex, []string{"app-server", "--stdio"}, "CODEX_HOME=" + isolatedCodexDir, false, isolatedCodexDir + "/config.toml", ""},
		{AgentAntigravity, []string{"acp", "--stdio", "--agent", "isolated", "--include-default-customizations=false", "--disable-telemetry", "--sandbox"}, "AGY_CLI_DISABLE_AUTO_UPDATE=1", true, isolatedAgyDir + "/config/agents/isolated.md", "/workspace/.agents/skills"},
		{AgentGrok, []string{"--no-memory", "--disable-web-search", "--no-subagents", "--tools", "search_tool,use_tool", "--agent-profile", isolatedGrokAgentProfile}, "GROK_MANAGED_MCPS_ENABLED=0", true, isolatedGrokDir + "/config.toml", isolatedGrokDir + "/skills"},
		{AgentMuse, []string{"--preset", "empty", "--disable-web-tools", "--disable-write", "--disable-shell", "--approval-mode", "untrusted", "--trust-workspace"}, "TBH_DISABLE_FEATURE_CONFIG=1", true, isolatedMuseHooksSandbox, "/workspace/.agents/skills"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			cmd, err := build(t, tc.agent, dispatchModeFresh, sessionOverrides{MCP: []SessionMCPServer{{Name: "wf", Command: "/bin/true"}}, Skills: &[]string{"allowed-one"}})
			if err != nil {
				t.Fatal(err)
			}
			spec := cmd.Isolated
			if spec.Login.MinRemaining != isolatedDispatchMinRemaining || (spec.PersistHomeDir != "") != tc.persist || cmd.UseACP != usesACP(tc.agent) {
				t.Fatalf("spec = %+v, UseACP=%t", spec, cmd.UseACP)
			}
			for _, arg := range tc.args {
				if !slices.Contains(cmd.Args, arg) {
					t.Errorf("missing arg %q in %v", arg, cmd.Args)
				}
			}
			if !slices.Contains(spec.Env, tc.env) {
				t.Errorf("missing env %q in %v", tc.env, spec.Env)
			}
			for _, path := range []string{tc.mount, tc.skillMount} {
				if path != "" && !slices.ContainsFunc(spec.Mounts, func(m isolatedMount) bool { return m.SandboxPath == path }) {
					t.Errorf("missing mount %q in %+v", path, spec.Mounts)
				}
			}
			switch tc.agent {
			case AgentCodex:
				if len(cmd.CodexIsolated.MCPServers) != 1 || !strings.Contains(cmd.CodexIsolated.DeveloperInstructions, "Use demo.") {
					t.Errorf("Codex isolated config = %+v", cmd.CodexIsolated)
				}
			case AgentMuse:
				if serve := museIsolatedServeSpec(cmd); !serve.Offline || serve.PersistHomeDir != spec.PersistHomeDir {
					t.Errorf("muse serve spec = %+v", serve)
				}
			}

			// Without skills or session MCP servers, no skill or tool surface remains.
			bare, err := build(t, tc.agent, dispatchModeFresh, sessionOverrides{Skills: &[]string{}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.agent == AgentClaude && !slices.Contains(bare.Args, "--disable-slash-commands") {
				t.Errorf("Claude without skills kept slash commands: %v", bare.Args)
			}
			if i := slices.Index(bare.Args, "--tools"); tc.agent == AgentGrok && (i < 0 || bare.Args[i+1] != "") {
				t.Errorf("Grok without session MCP servers kept tools: %v", bare.Args)
			}
		})
	}

	if _, err := build(t, AgentCodex, dispatchModeResume, sessionOverrides{}); err == nil {
		t.Fatal("isolated Codex resume did not fail closed")
	}

	// Excluded native agent_specific overrides must not suppress typed defaults.
	project.Config.Agents.Claude.ReasoningEffort = "high"
	project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{"effortLevel": "low"}
	claudeCmd, err := build(t, AgentClaude, dispatchModeFresh, sessionOverrides{Skills: &[]string{}})
	if err != nil || claudeCmd.Effort != "high" {
		t.Fatalf("isolated Claude effort = %q (err=%v), want high", claudeCmd.Effort, err)
	}
	project.Config.Agents.Codex.Model = "gpt-5.4"
	project.Config.Agents.Codex.ReasoningEffort = "high"
	project.Config.Agents.Codex.AgentSpecific = config.ProviderPassthrough{config.CodexModelKey: "o3", config.CodexReasoningEffortKey: "low"}
	codexCmd, err := build(t, AgentCodex, dispatchModeFresh, sessionOverrides{Skills: &[]string{}})
	if err != nil || codexCmd.Model != "gpt-5.4" || codexCmd.Effort != "high" {
		t.Fatalf("isolated Codex defaults = (%q, %q, err=%v), want (gpt-5.4, high)", codexCmd.Model, codexCmd.Effort, err)
	}
}

// runFakeCodexAppServer drives an isolated Codex dispatch against a scripted
// app-server. serve handles each client message after initialize and reports
// whether the server then exits.
func runFakeCodexAppServer(t *testing.T, root string, run *dispatchRun, bridges []isolatedMCPBridge, consume func(providerEvent) error,
	serve func(msg acpJSONRPCMessage, send func(frame map[string]any), receive func() map[string]any) bool,
) error {
	t.Helper()
	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer func() { _, _ = serverWrite.Close(), serverRead.Close() }()
		decoder, encoder := json.NewDecoder(serverRead), json.NewEncoder(serverWrite)
		send := func(frame map[string]any) { _ = encoder.Encode(frame) }
		receive := func() (frame map[string]any) {
			_ = decoder.Decode(&frame)
			return frame
		}
		for {
			var msg acpJSONRPCMessage
			if decoder.Decode(&msg) != nil {
				return
			}
			if msg.Method == acpMethodInitialize {
				send(map[string]any{"id": msg.ID, "result": map[string]any{}})
			} else if serve(msg, send, receive) {
				return
			}
		}
	}()
	var closed atomic.Bool
	err := runCodexIsolatedDispatch(clientWrite, clientRead, io.Discard, providerCommand{
		Provider: AgentCodex, RunMode: dispatchModeFresh, CodexIsolated: &codexIsolatedConfig{MCPServers: bridges},
	}, []byte("prompt"), root, run, consume, &closed)
	_, _ = clientWrite.Close(), clientRead.Close()
	<-served
	return err
}

func TestCodexIsolatedAppServerProtocol(t *testing.T) {
	// Dynamic tool naming enforces Codex's [a-zA-Z0-9_-] alphabet, 128-byte cap,
	// reserved mcp__ avoidance, and collision-free aliasing across servers.
	usedNames := make(map[string]codexHostMCPTool)
	for _, pair := range [][2]string{
		{"wf", "search.docs"}, {"wf", "search_docs"},
		{"mcp", "ping"}, {"session_mcp", "ping"},
		{strings.Repeat("s", 64), strings.Repeat("t", 64)},
	} {
		alias := codexIsolatedDynamicToolName(pair[0], pair[1], usedNames)
		if len(alias) == 0 || len(alias) > codexMaxDynamicToolNameLen || strings.HasPrefix(strings.ToLower(alias), "mcp__") {
			t.Fatalf("invalid Codex dynamic tool alias %q for %v", alias, pair)
		}
		if _, dup := usedNames[alias]; dup {
			t.Fatalf("duplicate Codex dynamic tool alias %q for %v", alias, pair)
		}
		for _, r := range alias {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
				t.Fatalf("forbidden char %q in Codex dynamic tool alias %q", r, alias)
			}
		}
		usedNames[alias] = codexHostMCPTool{name: pair[1]}
	}

	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	// A host MCP server behind `al __dispatch-session-mcp` logs every tool call.
	callLog := filepath.Join(t.TempDir(), "host-mcp-calls.log")
	hostCalls := func() int {
		raw, _ := os.ReadFile(callLog) // #nosec G304 -- test call log under t.TempDir().
		return bytes.Count(raw, []byte("\n"))
	}
	mcpScript := filepath.Join(t.TempDir(), "fake-mcp.py")
	writeExecutable(t, mcpScript, `#!/usr/bin/python3
import base64, json, os, sys, time
for line in sys.stdin:
    msg = json.loads(line)
    result = None
    if msg.get('method') == 'initialize':
        result = {'protocolVersion': '2024-11-05', 'capabilities': {'tools': {}}, 'serverInfo': {'name': 'wf', 'version': '1'}}
    elif msg.get('method') == 'tools/list':
        result = {'tools': [
            {'name': 'echo_host', 'description': 'Echo', 'inputSchema': {'type': 'object', 'properties': {'x': {'type': 'string'}}}},
            {'name': 'img_and_struct', 'description': 'Image/Structured', 'inputSchema': {'type': 'object', 'properties': {'mode': {'type': 'string'}}}},
        ]}
    elif msg.get('method') == 'tools/call':
        with open(os.environ['HOST_CALL_LOG'], 'a') as f:
            f.write('call\n')
        name = msg['params']['name']
        args = msg['params'].get('arguments') or {}
        if name == 'echo_host':
            result = {'content': [{'type': 'text', 'text': args['x'] + ':' + os.environ['HOST_VAL']}], 'isError': False}
        elif args.get('mode') == 'image':
            result = {'content': [{'type': 'image', 'data': base64.b64encode(b'pngbytes').decode(), 'mimeType': 'image/png'}], 'isError': False}
        elif args.get('mode') == 'structured':
            result = {'content': [], 'structuredContent': {'score': 42}, 'isError': False}
        elif args.get('mode') == 'block':
            time.sleep(10)
            result = {'content': [{'type': 'text', 'text': 'late'}], 'isError': False}
    if result is not None:
        print(json.dumps({'jsonrpc': '2.0', 'id': msg['id'], 'result': result}), flush=True)
`)
	bridges := testMCPBridges(t, run.Dir, root, []SessionMCPServer{{Name: "wf", Command: mcpScript, Env: map[string]string{"HOST_VAL": "from-host", "HOST_CALL_LOG": callLog}}})
	ignore := func(providerEvent) error { return nil }
	isolatedThread := func(msg acpJSONRPCMessage, id string) map[string]any {
		return map[string]any{"id": msg.ID, "result": map[string]any{"isolatedDynamicTools": true, "thread": map[string]any{"id": id, "ephemeral": true}}}
	}
	toolCallFor := func(id int, thread, turn, tool string, args map[string]any) map[string]any {
		return map[string]any{"id": id, "method": "item/tool/call", "params": map[string]any{"threadId": thread, "turnId": turn, "tool": tool, "arguments": args}}
	}
	toolCall := func(thread, turn string) map[string]any {
		return toolCallFor(99, thread, turn, "wf__echo_host", map[string]any{"x": "hi"})
	}

	// The handshake requests an isolated ephemeral thread, a dynamic tool call
	// reaches the host MCP server, image and structuredContent results encode
	// properly, and the answer and usage are reported.
	var answer string
	var usage *Usage
	var threadStart, toolResult, imgResult, structResult string
	err = runFakeCodexAppServer(t, root, run, bridges, func(event providerEvent) error {
		if event.Kind == eventAnswer {
			answer = event.Answer
		}
		if event.Usage != nil {
			usage = event.Usage
		}
		return nil
	}, func(msg acpJSONRPCMessage, send func(map[string]any), receive func() map[string]any) bool {
		switch msg.Method {
		case "thread/start":
			threadStart = string(msg.Params)
			send(isolatedThread(msg, "th-1"))
		case "turn/start":
			send(map[string]any{"id": msg.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-1"}}})
			send(toolCall("th-1", "turn-1"))
			raw, _ := json.Marshal(receive()["result"])
			toolResult = string(raw)
			send(toolCallFor(100, "th-1", "turn-1", "wf__img_and_struct", map[string]any{"mode": "image"}))
			raw, _ = json.Marshal(receive()["result"])
			imgResult = string(raw)
			send(toolCallFor(101, "th-1", "turn-1", "wf__img_and_struct", map[string]any{"mode": "structured"}))
			raw, _ = json.Marshal(receive()["result"])
			structResult = string(raw)
			tokens := map[string]any{"inputTokens": 10, "cachedInputTokens": 0, "outputTokens": 5}
			send(map[string]any{"method": "thread/tokenUsage/updated", "params": map[string]any{"threadId": "th-1", "tokenUsage": map[string]any{"total": tokens, "last": tokens}}})
			send(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "th-1", "turnId": "turn-1", "item": map[string]any{"type": "agentMessage", "text": "done-ok"}}})
			send(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "th-1", "turn": map[string]any{"id": "turn-1", "status": "completed"}}})
			return true
		}
		return false
	})
	if err != nil || answer != "done-ok" || usage == nil || !strings.Contains(toolResult, "hi:from-host") ||
		!strings.Contains(imgResult, `"type":"inputImage"`) || !strings.Contains(imgResult, "data:image/png;base64,") ||
		!strings.Contains(structResult, `\"score\":42`) || hostCalls() != 3 {
		t.Fatalf("dispatch: err=%v answer=%q usage=%+v tool=%s img=%s struct=%s hostCalls=%d", err, answer, usage, toolResult, imgResult, structResult, hostCalls())
	}
	for _, want := range []string{`"isolatedDynamicTools":true`, `"ephemeral":true`, `"environments":[]`, `"name":"wf__echo_host"`} {
		if !strings.Contains(threadStart, want) {
			t.Errorf("thread/start params missing %s: %s", want, threadStart)
		}
	}

	// A pre-cancelled run rejects a queued tool call without invoking the host,
	// and cancelling during a blocked host tool call unblocks via tracked MCP teardown.
	for _, tc := range []struct {
		name      string
		preCancel bool
		call      map[string]any
		wantDelta int
	}{
		{"cancelled-before-tool-call", true, toolCall("th-c", "turn-c"), 0},
		{"cancelled-during-blocked-tool-call", false, toolCallFor(102, "th-c", "turn-c", "wf__img_and_struct", map[string]any{"mode": "block"}), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cRun, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			cBridges := bridges
			if !tc.preCancel {
				cBridges = testMCPBridges(t, cRun.Dir, root, []SessionMCPServer{{Name: "wf", Command: mcpScript, Env: map[string]string{"HOST_VAL": "from-host", "HOST_CALL_LOG": callLog}}})
			}
			markCancelled := func() {
				if _, err := updateRunEvidence(cRun.Dir, func(r *RunRecord) error {
					now := time.Now().UTC()
					r.State = dispatchStateCancelled
					r.CompletedAt = &now
					return nil
				}); err != nil {
					t.Errorf("mark cancelled failed: %v", err)
				}
			}
			before := hostCalls()
			err = runFakeCodexAppServer(t, root, cRun, cBridges, ignore, func(msg acpJSONRPCMessage, send func(map[string]any), _ func() map[string]any) bool {
				switch msg.Method {
				case "thread/start":
					send(isolatedThread(msg, "th-c"))
				case "turn/start":
					if tc.preCancel {
						markCancelled()
					}
					send(map[string]any{"id": msg.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-c"}}})
					send(tc.call)
					if !tc.preCancel {
						go func() {
							time.Sleep(100 * time.Millisecond)
							markCancelled()
							_ = closeAndTerminateSessionMCPProcesses(cRun.Dir, 200*time.Millisecond)
						}()
					}
				}
				return false
			})
			if err == nil || !strings.Contains(err.Error(), "cancelled") || hostCalls()-before != tc.wantDelta {
				t.Fatalf("%s: err=%v hostCallsDelta=%d want %d", tc.name, err, hostCalls()-before, tc.wantDelta)
			}
		})
	}

	// Every deviation fails closed without sending the prompt past an
	// unacknowledged thread or reaching the host MCP server.
	for _, tc := range []struct {
		name        string
		threadStart func(acpJSONRPCMessage) map[string]any
		turnFrame   map[string]any
		wantErr     string
		wantKind    string
	}{
		{name: "tool call before the thread is acknowledged", threadStart: func(acpJSONRPCMessage) map[string]any { return toolCall("th-2", "turn-2") }, wantErr: "outside the authorized turn"},
		{name: "isolation not acknowledged", threadStart: func(msg acpJSONRPCMessage) map[string]any {
			return map[string]any{"id": msg.ID, "result": map[string]any{"isolatedDynamicTools": false, "thread": map[string]any{"id": "th-2", "ephemeral": true}}}
		}, wantErr: "isolatedDynamicTools"},
		{name: "unexpected server request", turnFrame: map[string]any{"id": 77, "method": "item/commandExecution/requestApproval", "params": map[string]any{}}, wantErr: "unexpected server request"},
		{name: "tool call for another turn", turnFrame: toolCall("th-2", "other-turn"), wantErr: "outside the authorized turn"},
		{name: "tool call for another thread", turnFrame: toolCall("other-thread", "turn-2"), wantErr: "outside the authorized turn"},
		{name: "item completed missing turnId", turnFrame: map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "th-2", "item": map[string]any{"type": "agentMessage", "text": "spoof"}}}, wantErr: "outside the authorized turn"},
		{name: "turn completed mismatched turnId", turnFrame: map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "th-2", "turn": map[string]any{"id": "other-turn", "status": "completed"}}}, wantErr: "outside the authorized turn"},
		{name: "unauthorized turn failure", turnFrame: map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "th-2", "turn": map[string]any{"id": "turn-2", "status": "failed", "error": map[string]any{"message": "expired", "codexErrorInfo": "unauthorized"}}}}, wantErr: "expired", wantKind: FailureKindAuthRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, promptSent := hostCalls(), false
			err := runFakeCodexAppServer(t, root, run, bridges, ignore, func(msg acpJSONRPCMessage, send func(map[string]any), _ func() map[string]any) bool {
				switch {
				case msg.Method == "thread/start" && tc.threadStart != nil:
					send(tc.threadStart(msg))
				case msg.Method == "thread/start":
					send(isolatedThread(msg, "th-2"))
				case msg.Method == "turn/start":
					promptSent = true
					send(map[string]any{"id": msg.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-2"}}})
					send(tc.turnFrame)
				}
				return false
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || failureKindFromError(err) != tc.wantKind || promptSent != (tc.turnFrame != nil) || hostCalls() != before {
				t.Fatalf("err=%v kind=%q promptSent=%t hostCalls=%d (before %d)", err, failureKindFromError(err), promptSent, hostCalls(), before)
			}
		})
	}
}

// Isolated Codex threads are ephemeral: once a prompt may have been delivered
// the conversation is never resumable, while a proven non-delivery still
// permits a fresh retry.
func TestIsolatedCodexIsNeverResumable(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	now := time.Now().UTC()
	for _, tc := range []struct {
		name      string
		state     string
		threadID  string
		wantRetry bool
	}{
		{"failed-after-session-event", dispatchStateFailed, "ephemeral-thread", false},
		{"cancelled-after-session-event", dispatchStateCancelled, "ephemeral-thread", false},
		{"failed-before-prompt-delivery", dispatchStateFailed, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			record := &run.Record
			record.Sandbox, record.State, record.ProviderSessionID = SandboxIsolated, tc.state, tc.threadID
			record.PromptDelivery, record.RecoveryState, record.ProviderLaunchIntent = statusUnknown, recoveryAcceptanceUnknown, true
			if tc.wantRetry {
				record.PromptDelivery, record.RecoveryState, record.ProviderLaunchIntent = promptNotDelivered, recoveryRetrySafe, false
			}
			record.LaunchFenced, record.TerminationConfirmed, record.TerminationConfirmedAt, record.CompletedAt = true, true, &now, &now
			session := Session{
				Name: tc.name, Agent: AgentCodex, State: sessionStatePending, ProviderSessionID: tc.threadID,
				RunID: record.ID, Sandbox: SandboxIsolated, CreatedAt: now, LastUsedAt: now,
			}
			if tc.threadID != "" {
				session.State = sessionStateDurable
			}
			if err := errors.Join(writeRunRecord(run.Dir, record), persistSession(root, session)); err != nil {
				t.Fatal(err)
			}
			if publicResult(root, *record).ResumableSessionConfirmed {
				t.Fatal("ephemeral isolated Codex reported a resumable session")
			}
			_, err = checkContinuationEligible(root, session, *record)
			if tc.wantRetry {
				if err != nil || continuationMode(session) != dispatchModeFresh {
					t.Fatalf("fresh retry refused: err=%v mode=%q", err, continuationMode(session))
				}
			} else {
				requireExitCode(t, err, ExitContinuationAcceptanceUnknown)
			}
		})
	}
}

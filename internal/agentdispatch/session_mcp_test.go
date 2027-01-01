package agentdispatch

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcpprocs"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func writeMCPConfigFile(t *testing.T, dir string, name string, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func supportedVersionsLookup(_ string, agent string) (string, error) {
	return supportedProviderVersions[agent], nil
}

func TestBuildOptionsReportsSessionMCPServerSupport(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	options, err := BuildOptions(OptionsRequest{
		Root:          root,
		Env:           []string{"AL_NO_NETWORK=1"},
		LookPath:      alwaysFound,
		VersionLookup: supportedVersionsLookup,
	})
	if err != nil {
		t.Fatalf("BuildOptions: %v", err)
	}
	wantSupport := map[string]bool{
		AgentCodex:       true,
		AgentClaude:      true,
		AgentMuse:        true,
		AgentAntigravity: true,
		AgentGrok:        true,
	}
	for _, option := range options.Agents {
		want, ok := wantSupport[option.Agent]
		if !ok {
			t.Fatalf("unexpected agent %q in options", option.Agent)
		}
		delete(wantSupport, option.Agent)
		if option.SessionMCPServers.Supported != want {
			t.Errorf("agent %s session_mcp_servers.supported = %t, want %t", option.Agent, option.SessionMCPServers.Supported, want)
		}
		if !want && strings.TrimSpace(option.SessionMCPServers.Reason) == "" {
			t.Errorf("unsupported agent %s omitted session_mcp_servers.reason", option.Agent)
		}
		if want && option.SessionMCPServers.Reason != "" {
			t.Errorf("supported agent %s had unexpected session_mcp_servers.reason %q", option.Agent, option.SessionMCPServers.Reason)
		}
	}
	if len(wantSupport) != 0 {
		t.Fatalf("BuildOptions omitted expected agents: %v", wantSupport)
	}
}

func TestBuildProviderCommandSessionMCPDeliveryAcrossApprovalsModes(t *testing.T) {
	executable, err := os.Executable()
	mustNoErr(t, err)
	executable = testutil.PhysicalPath(t, executable)
	servers := []SessionMCPServer{
		{Name: "beta-srv", Command: "/bin/beta", Args: []string{"--id", "2"}, Env: map[string]string{"PATH": "/b/bin"}},
		{Name: "alpha-srv", Command: "/bin/alpha", Args: []string{"--id", "1"}, Env: map[string]string{"TOK": "secret"}},
	}

	for _, mode := range []string{config.ApprovalModeNone, config.ApprovalModeCommands, config.ApprovalModeMCP, config.ApprovalModeAll, config.ApprovalModeYOLO} {
		for _, dispatchMode := range []string{dispatchModeFresh, dispatchModeResume} {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			project := loadApprovalsTestProject(t, root)
			project.Config.Approvals.Mode = mode
			project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{"env": map[string]any{"DISPATCH_CLAUDE_FIXTURE": "claude-only"}}
			project.CommandsAllow = []string{"git status"}
			enabled := true
			project.Config.MCP.Servers = []config.MCPServer{
				{ID: "proj-mcp", Enabled: &enabled, Transport: config.TransportStdio, Command: "/bin/proj"},
			}

			build := func(agent string, env []string) (*dispatchRun, providerCommand) {
				t.Helper()
				run := newSkillTestRun(t, root, agent, dispatchMode)
				return run, buildSkillCmd(t, agent, project, root, env, dispatchMode, runtimeSessionID, sessionOverrides{MCP: servers}, run)
			}
			// Session servers must be sorted -c overrides whose value contains every want.
			checkOverrides := func(agent, prefix string, args []string, wants ...string) {
				t.Helper()
				alpha, beta := -1, -1
				for i := 0; i+1 < len(args); i++ {
					if args[i] != "-c" {
						continue
					}
					arg := args[i+1]
					if strings.HasPrefix(arg, prefix+"alpha-srv=") {
						alpha = i
						requireAll(t, agent+" "+mode+"/"+dispatchMode, func(want string) bool { return strings.Contains(arg, want) }, arg, wants...)
					}
					if strings.HasPrefix(arg, prefix+"beta-srv=") {
						beta = i
					}
				}
				if alpha < 0 || beta <= alpha {
					t.Errorf("%s %s/%s missing or unsorted session MCP -c flags in %v", agent, mode, dispatchMode, args)
				}
			}

			// Claude: --mcp-config without --strict-mcp-config; session --allowedTools in all non-YOLO modes without adding project MCP in none/commands.
			claudeRun, claudeCmd := build(AgentClaude, []string{"DISPATCH_CLAUDE_FIXTURE=caller"})
			claudeRTDir, err := sessionRuntime.Dir(claudeRun.Dir)
			if err != nil {
				t.Fatal(err)
			}
			// The worker gets the configured value; session MCP servers keep the caller's.
			if got := envValues(claudeCmd.Env, "DISPATCH_CLAUDE_FIXTURE"); !slices.Equal(got, []string{"claude-only"}) {
				t.Fatalf("claude %s/%s worker environment = %q, want configured value", mode, dispatchMode, got)
			}
			assertFileContains(t, filepath.Join(claudeRTDir, sessionmcp.SpecFile), "DISPATCH_CLAUDE_FIXTURE=caller")
			wantMCPFile := filepath.Join(claudeRTDir, sessionmcp.ClaudeConfigFile)
			if !argPairPresent(claudeCmd.Args, "--mcp-config", wantMCPFile) {
				t.Errorf("claude %s/%s missing --mcp-config %s in %v", mode, dispatchMode, wantMCPFile, claudeCmd.Args)
			}
			if _, statErr := os.Stat(filepath.Join(claudeRun.Dir, sessionmcp.ClaudeConfigFile)); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("claude %s/%s unexpectedly wrote claude-mcp.json inside workspace run dir", mode, dispatchMode)
			}
			if slices.Contains(claudeCmd.Args, "--strict-mcp-config") {
				t.Errorf("claude %s/%s unexpectedly passed --strict-mcp-config", mode, dispatchMode)
			}
			if mode == config.ApprovalModeYOLO {
				if slices.Contains(claudeCmd.Args, "--allowedTools") {
					t.Errorf("claude yolo/%s should not pass --allowedTools: %v", dispatchMode, claudeCmd.Args)
				}
			} else {
				for _, rule := range []string{"mcp__alpha-srv__*", "mcp__beta-srv__*"} {
					if !argPairPresent(claudeCmd.Args, "--allowedTools", rule) {
						t.Errorf("claude %s/%s missing --allowedTools %s in %v", mode, dispatchMode, rule, claudeCmd.Args)
					}
				}
				projectMCPAllowed := mode == config.ApprovalModeMCP || mode == config.ApprovalModeAll
				if got := argPairPresent(claudeCmd.Args, "--allowedTools", "mcp__proj-mcp__*"); got != projectMCPAllowed {
					t.Errorf("claude %s/%s project MCP allow = %t, want %t", mode, dispatchMode, got, projectMCPAllowed)
				}
			}
			// Verify staged Claude MCP config JSON points to wrapper without leaking env secrets.
			claudeJSON, err := os.ReadFile(wantMCPFile) // #nosec G304 -- path is staged in this test's dispatch run directory.
			if err != nil {
				t.Fatalf("read staged claude session-mcp.json: %v", err)
			}
			if strings.Contains(string(claudeJSON), "secret") {
				t.Fatalf("staged claude session-mcp.json leaked caller env value: %s", claudeJSON)
			}

			// Codex: sorted -c mcp_servers.<name>=... with required=true and default_tools_approval_mode="approve".
			codexRun, codexCmd := build(AgentCodex, nil)
			// Staged spec must live outside the workspace checkout.
			if _, statErr := os.Stat(filepath.Join(codexRun.Dir, "session-mcp-spec.json")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("codex %s/%s wrote session-mcp-spec.json inside workspace run dir", mode, dispatchMode)
			}
			checkOverrides(AgentCodex, "mcp_servers.", codexCmd.Args, `required=true`, `default_tools_approval_mode="approve"`, `"--digest"`)
			if codexCmd.Args[len(codexCmd.Args)-1] != "-" {
				t.Errorf("codex %s/%s trailing arg = %q, want '-'", mode, dispatchMode, codexCmd.Args[len(codexCmd.Args)-1])
			}
			if strings.Contains(strings.Join(codexCmd.Args, " "), "secret") {
				t.Errorf("codex %s/%s leaked caller env secret on argv: %v", mode, dispatchMode, codexCmd.Args)
			}

			// Muse: sorted -c mcpServers.<name>=... with mode="required" and without changing approval flags.
			_, museCmd := build(AgentMuse, nil)
			checkOverrides(AgentMuse, "mcpServers.", museCmd.Args, `"mode":"required"`, `"--digest"`)

			// Grok & Antigravity: ACP transport with sorted --verify-handshake wrapper specs and zero secrets on wire.
			for _, acpAgent := range []string{AgentGrok, AgentAntigravity} {
				_, acpCmd := build(acpAgent, nil)
				if !acpCmd.UseACP || acpCmd.ACP == nil {
					t.Fatalf("%s %s/%s did not configure ACP launch", acpAgent, mode, dispatchMode)
				}
				if acpAgent == AgentGrok {
					if mode == config.ApprovalModeYOLO {
						if !slices.Contains(acpCmd.Args, "--always-approve") || argPairPresent(acpCmd.Args, "--permission-mode", "default") {
							t.Errorf("grok yolo/%s unexpected permission args: %v", dispatchMode, acpCmd.Args)
						}
					} else if !argPairPresent(acpCmd.Args, "--permission-mode", "default") {
						t.Errorf("grok %s/%s missing --permission-mode default: %v", mode, dispatchMode, acpCmd.Args)
					}
				}
				if len(acpCmd.ACP.MCPServers) != 2 || acpCmd.ACP.MCPServers[0].Name != "alpha-srv" || acpCmd.ACP.MCPServers[1].Name != "beta-srv" {
					t.Errorf("%s %s/%s ACP MCPServers not sorted: %#v", acpAgent, mode, dispatchMode, acpCmd.ACP.MCPServers)
				}
				for _, spec := range acpCmd.ACP.MCPServers {
					if spec.Command != executable || !slices.Contains(spec.Args, "--verify-handshake") || len(spec.Env) != 0 {
						t.Errorf("%s %s/%s invalid ACP MCP spec %#v", acpAgent, mode, dispatchMode, spec)
					}
				}
			}
		}
	}
}

func TestClaudeSessionMCPNoSilentDegradation(t *testing.T) {
	const okResult = `{"type":"result","session_id":"` + runtimeSessionID + `","is_error":false,"result":"done","permission_denials":[]}` + "\n"
	initEvent := func(servers string) string {
		return `{"type":"system","subtype":"init","session_id":"` + runtimeSessionID + `","mcp_servers":[` + servers + `]}` + "\n"
	}
	var manyServers strings.Builder
	for i := range claudeMCPServersLimit + 5 {
		_, _ = fmt.Fprintf(&manyServers, `{"name":"proj-%d","status":"connected"},`, i)
	}
	for _, tc := range []struct {
		name, init  string
		expected    []string
		wantFailure []string // parts of the failure reason; empty when the run completes
	}{
		{"all connected", initEvent(`{"name":"agent-layer","status":"connected"},{"name":"wf-a","status":"connected"},{"name":"wf-b","status":"connected"}`), []string{"wf-a", "wf-b"}, nil},
		{"failed status", initEvent(`{"name":"wf-a","status":"connected"},{"name":"wf-b","status":"failed"}`), []string{"wf-a", "wf-b"}, []string{"wf-b", "failed"}},
		{"missing server", initEvent(`{"name":"wf-a","status":"connected"}`), []string{"wf-a", "wf-b"}, []string{"wf-b", "not initialized"}},
		// A nested array must not spoof a scalar connected status.
		{"nested array status", initEvent(`{"name":"wf-a","status":["connected"]}`), []string{"wf-a"}, []string{"wf-a"}},
		{"required server after the project server limit", initEvent(manyServers.String() + `{"name":"wf-late","status":"connected"}`), []string{"wf-late"}, nil},
		{"no init event", "", []string{"wf-a"}, []string{"wf-a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var completed bool
			var failures []string
			mustNoErr(t, readStructuredEventsWithSessionMCP(strings.NewReader(tc.init+okResult), io.Discard, AgentClaude, runtimeSessionID, false, false, tc.expected, func(event providerEvent) error {
				completed = completed || event.Kind == eventComplete
				if event.Kind == eventFailure {
					failures = append(failures, event.Reason)
				}
				return nil
			}, nil))
			wantComplete := len(tc.wantFailure) == 0
			if completed != wantComplete || (len(failures) == 0) != wantComplete {
				t.Fatalf("completed = %t with failures %q, want completed = %t", completed, failures, wantComplete)
			}
			for _, want := range tc.wantFailure {
				if !strings.Contains(failures[0], want) {
					t.Fatalf("failure reason %q does not mention %q", failures[0], want)
				}
			}
		})
	}
}

func TestStartReservationAndContinuePersistSessionMCPServers(t *testing.T) {
	testutil.IsolateUserCacheDir(t)
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	cfgDir := t.TempDir()
	mcpCfg := writeMCPConfigFile(t, cfgDir, "wf.json", `{
		"mcpServers": {
			"wf-tools": {"command": "/bin/wf", "args": ["--run", "1"], "env": {"PATH": "/wf/bin", "WF_ID": "abc"}}
		}
	}`)

	// 1. Reserve a conversation.
	reservation := reserveInTest(t, root)

	// 2. Starting the reservation with a colliding session MCP config fails BEFORE claiming it.
	badCfg := writeMCPConfigFile(t, cfgDir, "bad.json", `{
		"mcpServers": {
			"agent-layer": {"command": "/bin/wf"}
		}
	}`)
	err := Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentGrok, Prompt: "Hello",
		Reservation: &reservation.Handle, MCPConfigs: []string{badCfg},
		Env: []string{}, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup,
	})
	requireDispatchExitCode(t, err, ExitUsage)
	stillReserved, err := loadRunRecord(root, reservation.InvocationID)
	if err != nil || stillReserved.State != dispatchStateReserved {
		t.Fatalf("failed pre-launch validation modified reservation: %#v err=%v", stillReserved, err)
	}

	// 3. Starting the reservation with a valid supported agent persists SessionMCPServers.
	start := testStartOpts(root, reservation.Handle, "First turn", captureWorker(t, nil))
	start.MCPConfigs = []string{mcpCfg}
	mustStart(t, start)
	session := mustLoadSession(t, root, reservation.Handle)
	if err := hydrateSessionMCPServers(root, &session); err != nil {
		t.Fatal(err)
	}
	wantServers := []SessionMCPServer{{Name: "wf-tools", Command: "/bin/wf", Args: []string{"--run", "1"}, Env: map[string]string{"PATH": "/wf/bin", "WF_ID": "abc"}}}
	if !reflect.DeepEqual(session.SessionMCPServers, wantServers) {
		t.Fatalf("persisted SessionMCPServers = %#v, want %#v", session.SessionMCPServers, wantServers)
	}

	// 4. Mark invocation failed (with provider session ID + confirmed termination) and Continue:
	// session servers must remain attached and be re-validated on Continue.
	failRun := func(r *RunRecord) {
		now := time.Now().UTC()
		r.State, r.CompletedAt = dispatchStateFailed, &now
		r.TerminalReason, r.TerminalExitCode = "simulated failure", ExitTargetFailure
		r.ProviderSessionID = runtimeSessionID
		r.LaunchFenced, r.TerminationConfirmed, r.TerminationConfirmedAt = true, true, &now
	}
	session.ProviderSessionID = runtimeSessionID
	session.State = sessionStateDurable
	session.ActiveRunID = ""
	session.ActiveClaimKnown = true
	sessionMCPID := session.SessionMCPID
	session.SessionMCPID = "" // Saving the mapping again must reuse its published ID.
	mustNoErr(t, persistSession(root, session))
	mustUpdateRun(t, root, reservation.InvocationID, failRun)

	cont := testContinueOpts(root, reservation.Handle, "Retry turn", captureWorker(t, nil))
	contRes := mustContinue(t, cont)
	afterContinue := mustLoadSession(t, root, reservation.Handle)
	if err := hydrateSessionMCPServers(root, &afterContinue); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, sessionMCPID, afterContinue.SessionMCPID)
	if !reflect.DeepEqual(afterContinue.SessionMCPServers, wantServers) {
		t.Fatalf("SessionMCPServers changed after Continue: %#v", afterContinue.SessionMCPServers)
	}

	// 4b. Deleting a conversation's private session MCP file must NOT brick
	// repo-wide operations (listSessions, Reserve, Start, expired pruning),
	// while Continue on that damaged conversation still fails closed.
	if err := sessionmcp.RemoveDefinition(root, afterContinue.SessionMCPID); err != nil {
		t.Fatal(err)
	}
	if sessions, listErr := listSessions(root); listErr != nil || len(sessions) == 0 {
		t.Fatalf("listSessions failed after missing private spec: %v", listErr)
	}
	if err := pruneDispatchEvidence(root, time.Now(), 24*time.Hour); err != nil {
		t.Fatalf("pruneDispatchEvidence failed after missing private spec: %v", err)
	}
	// Mark the continued run terminal so Continue reaches hydrateSessionMCPServers and fails closed.
	failed := mustUpdateRun(t, root, contRes.InvocationID, failRun)
	mustNoErr(t, releaseConversation(root, failed))
	cont.Prompt = "Should fail closed"
	if err := Continue(cont); err == nil {
		t.Fatal("Continue succeeded despite missing private session MCP spec")
	}

	// 5. Verify generated repo projections contain NO session MCP server entries.
	for _, rel := range []string{".mcp.json", filepath.Join(".codex", "config.toml"), filepath.Join(".claude", "settings.json")} {
		data, err := os.ReadFile(filepath.Join(root, rel)) // #nosec G304 -- path is within the test repository.
		if err == nil && strings.Contains(string(data), "wf-tools") {
			t.Errorf("repo projection %s was polluted with session MCP server wf-tools", rel)
		}
	}

	// 6. Parallel conversation in the same checkout gets its own independent servers (or none).
	otherResult := mustStart(t, StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Unrelated conversation",
		Env: []string{}, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup,
		launchWorker: captureWorker(t, nil),
	})
	otherSession := mustLoadSession(t, root, otherResult.Handle)
	if otherSession.SessionMCPID != "" || otherSession.SessionMCPDigest != "" {
		t.Fatalf("unrelated parallel session inherited SessionMCP metadata: id=%q digest=%q", otherSession.SessionMCPID, otherSession.SessionMCPDigest)
	}
	if err := hydrateSessionMCPServers(root, &otherSession); err != nil {
		t.Fatalf("hydrate unrelated session: %v", err)
	}
	if len(otherSession.SessionMCPServers) != 0 {
		t.Fatalf("unrelated parallel session inherited SessionMCPServers: %#v", otherSession.SessionMCPServers)
	}
}

func TestSessionMCPRetentionRetriesFailedRemoval(t *testing.T) {
	testutil.IsolateUserCacheDir(t)
	root := t.TempDir()
	s := Session{Name: "tiny-round-capacitor", Agent: AgentCodex, CreatedAt: time.Now(), SessionMCPServers: []SessionMCPServer{{Name: "wf", Command: "/bin/wf"}}}
	require.NoError(t, persistSession(root, s))
	path, err := sessionmcp.DefinitionPath(root, mustLoadSession(t, root, s.Name).SessionMCPID)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path)) // A non-empty directory cannot be unlinked.
	require.NoError(t, os.MkdirAll(filepath.Join(path, "child"), 0o700))
	// A cleanup failure must not fail the pass and block unrelated dispatch.
	prune := func() { require.NoError(t, pruneExpiredSessions(root, time.Now().Add(48*time.Hour), 24*time.Hour, "")) }
	prune()
	_, err = loadSession(root, s.Name)
	require.ErrorIs(t, err, errDispatchSessionNotFound)
	// Reusing the handle must not lose the old cleanup or affect the new session.
	s.CreatedAt = time.Now().Add(72 * time.Hour)
	require.NoError(t, persistSession(root, s))
	require.NoError(t, os.Remove(filepath.Join(path, "child")))
	prune()
	require.NoDirExists(t, path)
	current := mustLoadSession(t, root, s.Name)
	require.NoError(t, hydrateSessionMCPServers(root, &current))
}

func TestSessionMCPRetentionAfterInterruptedPublish(t *testing.T) {
	testutil.IsolateUserCacheDir(t)
	root, other := t.TempDir(), t.TempDir()
	s := Session{Name: "tiny-round-capacitor", Agent: AgentCodex, CreatedAt: time.Now(), SessionMCPServers: []SessionMCPServer{{Name: "wf", Command: "/bin/wf"}}}
	require.NoError(t, persistSession(other, s))
	foreign := mustLoadSession(t, other, s.Name)
	definition, err := sessionmcp.DefinitionPath(other, foreign.SessionMCPID)
	require.NoError(t, err)
	// A copy of the completed mapping cannot retire its owner's definition.
	copied := foreign
	copied.CreatedAt = time.Now().Add(-24 * time.Hour)
	require.NoError(t, persistSession(root, copied))
	require.NoError(t, pruneExpiredSessions(root, time.Now(), time.Hour, ""))
	require.FileExists(t, definition)
	prune := func(root string) { require.NoError(t, pruneExpiredSessions(root, time.Now(), time.Hour, "")) }
	for _, suffix := range []string{"", ".tmp-12345"} {
		var orphan string
		require.PanicsWithValue(t, "interrupted", func() {
			_ = persistSessionWithWriter(root, s, func(path string, data []byte, mode os.FileMode) error {
				orphan = path + suffix
				require.NoError(t, os.WriteFile(orphan, data, mode))
				// A copied workspace marker must not authorize another checkout to unlink this ID.
				id := strings.TrimSuffix(filepath.Base(path), ".json")
				require.NoError(t, os.WriteFile(filepath.Join(dispatchStatePath(other), s.Name+".mcp-pending."+id), nil, 0o600))
				prune(other)
				prune(root) // The publish is still in flight.
				require.FileExists(t, orphan)
				panic("interrupted")
			})
		})
		prune(other)
		require.FileExists(t, orphan)
		prune(root)
		require.NoFileExists(t, orphan)
	}
	require.NoError(t, hydrateSessionMCPServers(other, &foreign))
	require.NoError(t, pruneExpiredSessions(other, time.Now().Add(24*time.Hour), time.Hour, ""))
	require.NoFileExists(t, definition)
	// No ownership records remain after interrupted and completed publishes expire.
	entries, err := os.ReadDir(filepath.Dir(filepath.Dir(definition)))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "sessions", entries[0].Name())
}

func TestSessionMCPRetentionPreservesCopiedLegacyDefinition(t *testing.T) {
	testutil.IsolateUserCacheDir(t)
	owner, root := t.TempDir(), t.TempDir()
	path, err := sessionmcp.DefinitionPath(owner, runtimeSessionID)
	require.NoError(t, err)
	digest, err := sessionmcp.WriteDefinition(path, []SessionMCPServer{{Name: "wf", Command: "/bin/wf"}}, nil)
	require.NoError(t, err)
	legacy := Session{
		Name: "legacy", Agent: AgentCodex, CreatedAt: time.Now(), Sandbox: SandboxIsolated,
		IsolatedHomeID: runtimeSessionID, SessionMCPID: runtimeSessionID, SessionMCPDigest: digest,
	}
	require.NoError(t, persistSession(owner, legacy))
	require.NoError(t, persistSession(root, mustLoadSession(t, owner, legacy.Name)))
	require.NoError(t, persistSession(root, Session{Name: "malformed", Agent: AgentCodex, CreatedAt: time.Now(), SessionMCPID: "bad-id"}))
	// A blocked isolated home must not leave a resumable, partly cleaned session.
	home, err := isolatedSessionDirPath(root, runtimeSessionID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Dir(home), nil, 0o600))
	prune := func() { require.NoError(t, pruneExpiredSessions(root, time.Now().Add(48*time.Hour), time.Hour, "")) }
	prune()
	sessions, err := listSessions(root)
	require.NoError(t, err)
	require.Empty(t, sessions)
	require.NoError(t, os.Remove(filepath.Dir(home)))
	require.NoError(t, os.MkdirAll(home, 0o700))
	prune()
	require.NoDirExists(t, home)
	// Expiring the copy must leave the original conversation usable.
	current := mustLoadSession(t, owner, legacy.Name)
	require.NoError(t, hydrateSessionMCPServers(owner, &current))
	require.Len(t, current.SessionMCPServers, 1)
}

func TestFailedStartRollsBackPrivateSessionMCP(t *testing.T) {
	for name, tc := range map[string]struct {
		reserved, reusedID, failMapping, failRollback, cancel bool
		wantCode, wantFiles                                   int
	}{
		"start mapping":                 {failMapping: true, wantCode: 1},
		"start post-rename":             {wantCode: ExitConfig},
		"start mapping rollback":        {failMapping: true, failRollback: true, wantCode: 1, wantFiles: 1},
		"cancelled start rollback":      {cancel: true, failMapping: true, failRollback: true, wantCode: ExitTargetFailure, wantFiles: 1},
		"reserved mapping":              {reserved: true, failMapping: true, wantCode: ExitConfig},
		"reserved post-rename":          {reserved: true, wantCode: ExitConfig},
		"reserved post-rename rollback": {reserved: true, failRollback: true, wantCode: ExitConfig, wantFiles: 1},
		"reserved reused ID":            {reserved: true, reusedID: true, failMapping: true, wantCode: ExitConfig, wantFiles: 1},
	} {
		t.Run(name, func(t *testing.T) {
			testutil.IsolateUserCacheDir(t)
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			stateDir := dispatchStatePath(root)
			var launches atomic.Int32
			opts := StartOptions{
				Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Hello", Env: []string{},
				LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: fakeWorkerLauncher(&launches),
				SessionMCPServers: []SessionMCPServer{{Name: "wf", Command: "/bin/wf", Env: map[string]string{"TOKEN": "server-secret"}}},
			}
			if tc.reserved {
				opts.Reservation = new(reserveInTest(t, root).Handle)
			}
			mapping := func() Session {
				sessions, err := listSessions(root)
				require.NoError(t, err)
				require.Len(t, sessions, 1)
				return sessions[0]
			}
			if tc.reusedID {
				session := mapping()
				session.SessionMCPServers = opts.SessionMCPServers
				require.NoError(t, persistSession(root, session))
			}

			var before Session
			var privateDir string
			opts.writeSpec = func(path string, data []byte, perm os.FileMode) error {
				before, privateDir = mapping(), filepath.Dir(path)
				require.NoError(t, fsutil.WriteFileAtomic(path, data, perm))
				if tc.cancel {
					_, _, _, err := beginCancellation(root, before.RunID, nil)
					require.NoError(t, err)
				}
				if tc.failRollback { // A non-empty directory cannot be unlinked.
					require.NoError(t, os.Remove(path))
					require.NoError(t, os.MkdirAll(filepath.Join(path, "child"), 0o700))
				}
				if !tc.failMapping {
					return errors.New("sync directory failed")
				}
				require.NoError(t, os.Rename(stateDir, stateDir+".aside"))
				return os.WriteFile(stateDir, nil, 0o600)
			}
			failure := Start(opts)
			require.Zero(t, launches.Load())
			if tc.failMapping {
				require.NoError(t, os.Remove(stateDir))
				require.NoError(t, os.Rename(stateDir+".aside", stateDir))
			}
			files, err := os.ReadDir(privateDir)
			require.NoError(t, err)
			require.Len(t, files, tc.wantFiles)
			after := mapping()
			before.ActiveRunID = after.ActiveRunID // Failure handling may release the claim.
			require.Equal(t, before, after)
			require.NoError(t, hydrateSessionMCPServers(root, &after))

			record, err := loadRunRecord(root, after.RunID)
			require.NoError(t, err)
			require.Equal(t, tc.cancel, record.State == dispatchStateCancelled)
			require.True(t, record.LaunchFenced)
			require.Equal(t, tc.wantCode, record.TerminalExitCode)
			if exit, ok := errors.AsType[*ExitError](failure); ok {
				failure = exit // The CLI prints only this error.
			}
			require.Equal(t, tc.wantCode, dispatchcontract.ExitCode(failure))
			require.Equal(t, !tc.failMapping, strings.Contains(record.TerminalReason, "sync directory failed"))
			require.ErrorContains(t, failure, strings.TrimPrefix(record.TerminalReason, terminalReasonCancelledByCaller+"\n"))
			require.NotContains(t, failure.Error(), "server-secret")
			require.Equal(t, tc.failRollback, strings.Contains(record.TerminalReason, "definition was not removed"))
			require.Equal(t, tc.failMapping, strings.Contains(failure.Error(), "release dispatch conversation"))

			cont := testContinueOpts(root, after.Name, "Follow-up", refuseWorkerLaunch(t, "unpersisted start continued"))
			requireDispatchExitCode(t, Continue(cont), ExitContinuationAcceptanceUnknown)
			requireDispatchExitCode(t, Reserve(ReserveOptions{Root: root, ContinueHandle: &after.Name}), ExitContinuationAcceptanceUnknown)
		})
	}
}

func TestDispatchEnvironmentStripsSessionMCPEnvForNestedDispatches(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	env := dispatchEnvironment([]string{"KEEP=yes", "AL_SESSION_MCP_0_0=secret"}, project, run, 1, 3)
	if slices.Contains(env, "AL_SESSION_MCP_0_0=secret") {
		t.Fatalf("dispatchEnvironment leaked AL_SESSION_MCP_* into child env: %v", env)
	}
	if !slices.Contains(env, "KEEP=yes") {
		t.Fatalf("dispatchEnvironment dropped unrelated env var: %v", env)
	}
}

// Other al versions share this file and its JSON format.
const sessionMCPProcsFile = "session-mcp-procs.json"

func activeSessionMCPDir(t *testing.T, runDir string) string {
	t.Helper()
	rtDir, err := sessionRuntime.EnsureDir(runDir)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(runDir) })
	mustNoErr(t, mcpprocs.Activate(rtDir))
	return rtDir
}

func registerTestSessionMCPProcess(t *testing.T, runDir, server string, pid int, startIdentity string) string {
	t.Helper()
	rtDir := activeSessionMCPDir(t, runDir)
	mustNoErr(t, mcpprocs.Register(rtDir, func() (mcpprocs.Process, error) {
		return mcpprocs.Process{Server: server, PID: pid, ProcessGroupID: pid, ProcessStartIdentity: startIdentity}, nil
	}))
	return rtDir
}

func TestTerminationRequiresReadableSessionMCPProcessList(t *testing.T) {
	stopped := RunRecord{LaunchProtocol: launchProtocolIntentBeforeStart, LaunchFenced: true}
	late := func() (mcpprocs.Process, error) {
		t.Error("claimed a process after shutdown")
		return mcpprocs.Process{}, nil
	}
	check := func(list string, want bool) {
		t.Helper()
		runDir := t.TempDir()
		rtDir := activeSessionMCPDir(t, runDir)
		if list != "" {
			writeTestFile(t, filepath.Join(rtDir, sessionMCPProcsFile), list, 0o600)
		}
		confirmed, _, _ := observeTerminationInDir(runDir, stopped)
		require.Equal(t, want, confirmed, "process list %q", list)
		// Even an unreadable list must be fenced before returning.
		require.ErrorIs(t, mcpprocs.Register(rtDir, late), mcpprocs.ErrClosed)
	}
	check("", true)
	check(`{"processes":[],"future":1}`, true)
	check(`{"processes":[`, false)
	check(`{"processes":[{"server":"wf","pid":99999999,"process_group_id":99999999,"process_start_identity":"dead"}]}`, true)
	check(`{"processes":[{"server":"wf","pid":99999999,"process_group_id":99999999}]}`, false)

	runDir := t.TempDir()
	rtDir := activeSessionMCPDir(t, runDir)
	process := mcpprocs.Process{Server: "wf", PID: 42, ProcessGroupID: 42, ProcessStartIdentity: "start"}
	closed := make(chan error, 1)
	var procs []mcpprocs.Process
	mustNoErr(t, mcpprocs.Register(rtDir, func() (mcpprocs.Process, error) {
		confirmed, _, _ := observeTerminationInDir(runDir, stopped)
		require.False(t, confirmed, "termination confirmed during registration")
		go func() {
			var err error
			procs, err = mcpprocs.Close(rtDir)
			closed <- err
		}()
		select {
		case err := <-closed:
			t.Fatalf("Close did not wait for registration: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		return process, nil
	}))
	mustNoErr(t, <-closed)
	require.Equal(t, []mcpprocs.Process{process}, procs)

	// A waiting wrapper must also be refused if cleanup removes the fence
	// and another wrapper recreates the directory before the lock is released.
	runDir = t.TempDir()
	rtDir = activeSessionMCPDir(t, runDir)
	waiter := make(chan error, 1)
	mustNoErr(t, mcpprocs.Register(rtDir, func() (mcpprocs.Process, error) {
		go func() { waiter <- mcpprocs.Register(rtDir, late) }()
		time.Sleep(50 * time.Millisecond)
		mustNoErr(t, removeSessionMCPRuntimeDir(runDir))
		_, err := sessionRuntime.EnsureDir(runDir)
		return process, err
	}))
	require.Error(t, <-waiter)
}

func TestSessionMCPRuntimeCleanupRestoresPermissionsAndSparesLinkTargets(t *testing.T) {
	lockedRun := t.TempDir()
	locked := activeSessionMCPDir(t, lockedRun)
	mustNoErr(t, os.Chmod(locked, 0o500)) // #nosec G302 -- cleanup must restore owner write permission.
	require.NoError(t, removeSessionMCPRuntimeDir(lockedRun))
	require.NoDirExists(t, locked)

	other := activeSessionMCPDir(t, t.TempDir())
	linkedRun := t.TempDir()
	linked, err := sessionRuntime.Dir(linkedRun)
	mustNoErr(t, err)
	mustNoErr(t, os.Symlink(other, linked))
	require.NoError(t, removeSessionMCPRuntimeDir(linkedRun))
	_, err = os.Lstat(linked)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, mcpprocs.Register(other, func() (mcpprocs.Process, error) { return mcpprocs.Process{}, nil }))
}

func TestTerminationConfirmedWaitsForTrackedSessionMCPProcesses(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	session, err := reserveSession(root, run, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Spawn a real detached process in its own PGID simulating a session MCP
	// server that outlived a dead provider.
	sleeper := exec.Command("sleep", "60")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatalf("start sleeper: %v", err)
	}
	reaped := make(chan struct{})
	go func() {
		_ = sleeper.Wait()
		close(reaped)
	}()
	t.Cleanup(func() {
		select {
		case <-reaped:
		default:
			_ = syscall.Kill(-sleeper.Process.Pid, syscall.SIGKILL)
			<-reaped
		}
	})
	startID := ownedprocess.StartIdentity(sleeper.Process.Pid)
	if startID == "" {
		t.Fatal("could not capture sleeper start identity")
	}
	registerTestSessionMCPProcess(t, run.Dir, "wf", sleeper.Process.Pid, startID)

	// Simulate provider already stopped & cancelled, unconfirmed.
	now := time.Now().UTC()
	if _, err := updateRunEvidence(run.Dir, func(r *RunRecord) error {
		r.State = dispatchStateCancelled
		r.CompletedAt = &now
		r.TerminalReason = terminalReasonCancelledByCaller
		r.TerminalExitCode = ExitTargetFailure
		r.LaunchFenced = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// While sleeper is alive, observeTerminationInDir and Inspect MUST NOT confirm termination!
	rec := mustLoadRun(t, root, run.Record.ID)
	if confirmed, _, _ := observeTerminationInDir(run.Dir, rec); confirmed {
		t.Fatal("termination confirmed while session MCP server process was still running")
	}
	inspected := mustInspect(t, InspectRequest{Root: root, InvocationID: run.Record.ID})
	if inspected.TerminationConfirmed {
		t.Fatalf("Inspect confirmed termination while session MCP server was alive: %#v", inspected)
	}

	// Cancel must terminate the surviving session MCP process group and confirm termination.
	cancelled := mustCancel(t, CancelRequest{Root: root, Handle: session.Name})
	if !cancelled.TerminationConfirmed {
		t.Fatalf("Cancel did not confirm termination after killing session MCP process: %#v", cancelled)
	}
	select {
	case <-reaped:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancelled session MCP process to be reaped")
	}
	if !ownedprocess.GroupDead(sleeper.Process.Pid) {
		t.Fatal("session MCP process group still alive after termination_confirmed")
	}
}

func TestMuseExecuteDispatchWritesAndCleansSessionMCPGrant(t *testing.T) {
	testutil.IsolateUserCacheDir(t)
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	cfgPath := filepath.Join(root, ".agent-layer", "config.toml")
	rawCfg, err := os.ReadFile(cfgPath) // #nosec G304 -- test repository config.toml.
	if err != nil {
		t.Fatal(err)
	}
	updatedCfg := strings.Replace(string(rawCfg), "[agents.muse]\nenabled = false", "[agents.muse]\nenabled = true", 1)
	updatedCfg = strings.Replace(updatedCfg, `mode = "all"`, `mode = "none"`, 1)
	if err := os.WriteFile(cfgPath, []byte(updatedCfg), 0o600); err != nil { // #nosec G703 -- test repository config.toml.
		t.Fatal(err)
	}
	project := loadApprovalsTestProject(t, root)
	project.Config.Approvals.Mode = config.ApprovalModeYOLO
	target, _ := lookupTarget(AgentMuse)
	run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	session, err := reserveSession(root, run, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	session.SessionMCPServers = []SessionMCPServer{{Name: "wf-muse", Command: "/bin/wf"}}
	mustNoErr(t, persistSession(root, session))

	// Pre-start failure (nonexistent command) must write the private Muse grant before launch,
	// then downgrade the session AND remove the Muse grant + private runtime dir.
	evalMuseMCP := func(sessionID string) (string, error) {
		var out bytes.Buffer
		in := fmt.Sprintf(`{"hook_event_name":"PermissionRequest","cwd":%q,"session_id":%q,"tool_name":"mcp__wf_muse__ping"}`, root, sessionID)
		err := musepolicy.HandleMCP(root, strings.NewReader(in), &out)
		return out.String(), err
	}
	var observedSessionID string
	var grantDecisionAtLaunch string
	err = executeDispatch(dispatchExecution{
		Root: root, WorkDir: root, Project: project, Target: target,
		Version: supportedProviderVersions[AgentMuse], Prompt: []byte("hi"),
		Mode: dispatchModeFresh, Run: run, Session: session,
		Stdout: io.Discard, Stderr: io.Discard, Env: []string{}, Depth: 1,
		NewCommand: func(_ string, args ...string) *exec.Cmd {
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "--session-id" {
					observedSessionID = args[i+1]
					break
				}
			}
			if observedSessionID != "" {
				if out, hErr := evalMuseMCP(observedSessionID); hErr == nil {
					grantDecisionAtLaunch = out
				}
			}
			return exec.Command("/nonexistent-muse-binary-for-test")
		},
	})
	if err == nil {
		t.Fatal("expected pre-start failure, got nil")
	}
	if observedSessionID == "" {
		t.Fatal("Muse command did not pass provisional --session-id")
	}
	if !strings.Contains(grantDecisionAtLaunch, `"allow"`) {
		t.Fatalf("expected private Muse session MCP grant for %s to allow mcp__wf_muse__ping at launch, got %q", observedSessionID, grantDecisionAtLaunch)
	}
	if afterOut, hErr := evalMuseMCP(observedSessionID); hErr != nil || strings.Contains(afterOut, `"allow"`) {
		t.Fatalf("expected Muse session MCP grant for %s to be removed after pre-start failure, got out=%q err=%v", observedSessionID, afterOut, hErr)
	}
	// Verify session was downgraded back to pending with empty ProviderSessionID.
	reloaded := mustLoadSession(t, root, session.Name)
	if reloaded.State != sessionStatePending || reloaded.ProviderSessionID != "" {
		t.Fatalf("session not downgraded: %#v", reloaded)
	}
	// Private out-of-workspace runtime directory must be cleaned up after confirmed failure.
	if rtDir, pErr := sessionRuntime.Dir(run.Dir); pErr == nil {
		if _, statErr := os.Stat(rtDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("private session MCP runtime dir was not cleaned up after failure: %v", statErr)
		}
	}
	// Muse grants must live outside the workspace checkout.
	workspaceGrantDir := filepath.Join(root, ".agent-layer", "state", dispatchStateDir, "muse-mcp")
	if _, statErr := os.Stat(workspaceGrantDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Muse session MCP grants must not be stored inside workspace: %v", statErr)
	}
	// Ensure PruneSessionMCPGrants runs cleanly during pruneDispatchEvidence.
	orphanID := "99999999-9999-4999-8999-999999999999"
	if err := musepolicy.WriteSessionMCPGrant(root, orphanID, []string{"wf-muse"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = musepolicy.RemoveSessionMCPGrant(root, orphanID) })
	if err := pruneDispatchEvidence(root, time.Now(), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
}

func TestSessionMCPWrapperRejectsUnsafeServerNameBeforeCreatingFiles(t *testing.T) {
	runDir := t.TempDir()
	err := RunSessionMCPServerWithOptions(runDir, "../../escape", "/nonexistent", "deadbeef", true)
	requireDispatchExitCode(t, err, ExitUsage)
	require.ErrorContains(t, err, "must contain only ASCII")
	rtDir, err := sessionRuntime.Dir(runDir)
	mustNoErr(t, err)
	require.NoDirExists(t, rtDir)
}

func TestGrokDisableMemoryAppliesToACPLaunch(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	project.Config.Agents.Grok.DisableMemory = boolPtr(true)
	target, _ := lookupTarget(AgentGrok)
	run, err := newDispatchRun(root, AgentGrok, supportedProviderVersions[AgentGrok], dispatchModeFresh)
	mustNoErr(t, err)
	cmd, err := buildProviderCommandForSession(target, project, root, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, "", sessionOverrides{}, run, io.Discard)
	mustNoErr(t, err)
	require.Contains(t, cmd.Args, "--no-memory")
}

func TestCancelTerminatesSurvivingSessionMCPFromRunningState(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	session, err := reserveSession(root, run, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Spawn a short-lived process to represent a dead provider leader.
	deadCmd := exec.Command("true")
	deadCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := deadCmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadPID := deadCmd.Process.Pid
	deadStart := ownedprocess.StartIdentity(deadPID)
	_ = deadCmd.Wait()

	// Spawn a detached live MCP server process group and reap asynchronously
	// once killed (matching orphan reparenting semantics).
	sleeper := exec.Command("sleep", "60")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	sleeperPID := sleeper.Process.Pid
	sleeperStart := ownedprocess.StartIdentity(sleeperPID)
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		_ = sleeper.Wait()
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-sleeperPID, syscall.SIGKILL)
		<-reaped
	})
	registerTestSessionMCPProcess(t, run.Dir, "wf", sleeperPID, sleeperStart)
	// Leave invocation in running state with dead worker & dead provider leader.
	run.Record.State = dispatchStateRunning
	run.Record.PID = deadPID
	run.Record.ProcessGroupID = deadPID
	run.Record.ProcessStartIdentity = deadStart
	run.Record.SupervisorPID = deadPID
	run.Record.SupervisorStartIdentity = deadStart
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))

	res := mustCancel(t, CancelRequest{Root: root, ID: session.Name})
	if res.State != dispatchStateCancelled || !res.TerminationConfirmed {
		t.Fatalf("expected cancelled + termination_confirmed=true, got %+v", res)
	}
}

func TestSessionMCPTestsIsolateRuntimeAndCacheRoots(t *testing.T) {
	home := testutil.IsolateUserCacheDir(t)
	// Production runtime root must remain anchored under canonical /tmp independent of TMPDIR.
	t.Setenv("TMPDIR", t.TempDir())
	canonicalTmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil || canonicalTmp == "" {
		canonicalTmp = "/tmp"
	}
	defaultRoot := filepath.Join(canonicalTmp, fmt.Sprintf("agent-layer-dispatch-%d", os.Getuid()))
	require.Equal(t, defaultRoot, string(sessionmcp.DefaultRuntimeRoot()))
	require.NotEqual(t, defaultRoot, string(*sessionRuntime))

	root := writeDispatchRepo(t, dispatchRepoConfig{})
	definition, err := sessionmcp.DefinitionPath(root, runtimeSessionID)
	if err != nil {
		t.Fatalf("DefinitionPath: %v", err)
	}
	if !sessionMCPTestPathWithinDir(t, definition, home) {
		t.Fatalf("durable definition %q was not isolated inside test home %q", definition, home)
	}

	project := loadApprovalsTestProject(t, root)
	codexTarget, _ := lookupTarget(AgentCodex)
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	rtDir, err := sessionRuntime.Dir(run.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if sessionMCPTestPathWithinDir(t, rtDir, defaultRoot) {
		t.Fatalf("test runtime dir %q resolved inside production root %q", rtDir, defaultRoot)
	}
	if _, err := buildProviderCommandForSession(codexTarget, project, root, nil, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, sessionOverrides{MCP: []SessionMCPServer{{Name: "wf", Command: "/bin/wf"}}}, run, io.Discard); err != nil {
		t.Fatalf("buildProviderCommandForSession: %v", err)
	}
	if _, err := os.Stat(rtDir); err != nil {
		t.Fatalf("expected staged runtime dir %q to exist: %v", rtDir, err)
	}
	if err := removeSessionMCPRuntimeDir(run.Dir); err != nil {
		t.Fatalf("removeSessionMCPRuntimeDir: %v", err)
	}
	if _, err := os.Stat(rtDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtime dir %q still exists after cleanup: %v", rtDir, err)
	}
}

func sessionMCPTestPathWithinDir(t *testing.T, path, dir string) bool {
	t.Helper()
	resolvedPath, err := fsutil.ResolveThroughExistingAncestors(path)
	if err != nil {
		t.Fatalf("resolve %q: %v", path, err)
	}
	resolvedDir, err := fsutil.ResolveThroughExistingAncestors(dir)
	if err != nil {
		t.Fatalf("resolve %q: %v", dir, err)
	}
	rel, err := filepath.Rel(resolvedDir, resolvedPath)
	if err != nil {
		t.Fatalf("relate %q to %q: %v", resolvedPath, resolvedDir, err)
	}
	return filepath.IsLocal(rel)
}

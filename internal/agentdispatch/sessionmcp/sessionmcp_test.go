package sessionmcp

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcpprocs"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func requireExitCode(t *testing.T, err error, code int) {
	t.Helper()
	exit, ok := errors.AsType[*dispatchcontract.ExitError](err)
	require.True(t, ok, "expected ExitError, got %T: %v", err, err)
	require.Equal(t, code, exit.Code)
}

func testRuntime(t *testing.T) RuntimeRoot {
	return RuntimeRoot(filepath.Join(t.TempDir(), "runtime"))
}

func TestResolveServersStrictValidation(t *testing.T) {
	dir := t.TempDir()
	write := func(t *testing.T, name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	validA := write(t, "a.json", `{
		"mcpServers": {
			"z-tool": {"type": "stdio", "command": "/bin/z", "args": ["--a", "${LIT}"], "env": {"PATH": "/custom/bin", "TOK": "v"}},
			"a-tool": {"command": "/bin/a"}
		}
	}`)
	validB := write(t, "b.json", `{"mcpServers": {"m-tool": {"command": "/bin/m"}}}`)

	servers, err := ResolveServers([]string{validA, validB}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"a-tool", "m-tool", "z-tool"}, ServerNames(servers))
	require.Equal(t, "/custom/bin", servers[2].Env["PATH"])
	require.Equal(t, "${LIT}", servers[2].Args[1])

	invalidCases := []struct {
		name string
		json string
	}{
		{"empty object", `{}`},
		{"empty mcpServers", `{"mcpServers": {}}`},
		{"unknown top-level key", `{"mcp_servers": {"a": {"command": "/bin/a"}}}`},
		{"trailing data", `{"mcpServers": {"a": {"command": "/bin/a"}}} {}`},
		{"duplicate server in file", `{"mcpServers": {"a": {"command": "/bin/a"}, "a": {"command": "/bin/b"}}}`},
		{"duplicate env key", `{"mcpServers": {"a": {"command": "/bin/a", "env": {"K": "1", "K": "2"}}}}`},
		{"http transport rejected", `{"mcpServers": {"a": {"type": "http", "command": "/bin/a"}}}`},
		{"unknown server field", `{"mcpServers": {"a": {"command": "/bin/a", "url": "https://example.com"}}}`},
		{"missing command", `{"mcpServers": {"a": {"args": ["--x"]}}}`},
		{"command with newline", `{"mcpServers": {"a": {"command": "/bin/a\nbad"}}}`},
		{"invalid server name dot", `{"mcpServers": {"a.b": {"command": "/bin/a"}}}`},
		{"invalid server name leading dash", `{"mcpServers": {"-a": {"command": "/bin/a"}}}`},
		{"invalid server name double underscore", `{"mcpServers": {"a__b": {"command": "/bin/a"}}}`},
		{"invalid server name adjacent hyphen underscore", `{"mcpServers": {"a-_b": {"command": "/bin/a"}}}`},
		{"invalid env key", `{"mcpServers": {"a": {"command": "/bin/a", "env": {"BAD-KEY": "1"}}}}`},
		{"nul in env value", `{"mcpServers": {"a": {"command": "/bin/a", "env": {"K": "a\u0000b"}}}}`},
		{"nul in arg", `{"mcpServers": {"a": {"command": "/bin/a", "args": ["a\u0000b"]}}}`},
		{"null type rejected", `{"mcpServers": {"a": {"type": null, "command": "/bin/a"}}}`},
		{"empty type rejected", `{"mcpServers": {"a": {"type": "", "command": "/bin/a"}}}`},
		{"null arg element rejected", `{"mcpServers": {"a": {"command": "/bin/a", "args": [null]}}}`},
		{"null env value rejected", `{"mcpServers": {"a": {"command": "/bin/a", "env": {"K": null}}}}`},
		{"case-aliased top-level key rejected", `{"McpServers": {"a": {"command": "/bin/a"}}}`},
		{"case-aliased server command rejected", `{"mcpServers": {"a": {"Command": "/bin/a"}}}`},
		{"case-aliased server args rejected", `{"mcpServers": {"a": {"command": "/bin/a", "Args": ["--x"]}}}`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveServers([]string{write(t, "invalid.json", tc.json)}, nil)
			requireExitCode(t, err, dispatchcontract.ExitUsage)
		})
	}

	for _, paths := range [][]string{{""}, {"   "}, {dir}, {validA, validA}} {
		_, err := ResolveServers(paths, nil)
		requireExitCode(t, err, dispatchcontract.ExitUsage)
	}

	_, err = ResolveServers([]string{write(t, "utf8.json", "{\"mcpServers\":{\"wf\":{\"command\":\"/bin/\xff\"}}}")}, nil)
	require.ErrorContains(t, err, "UTF-8")
	_, err = ResolveServers([]string{write(t, "unpaired.json", `{"mcpServers":{"wf":{"command":"/bin/wf","args":["\uD800"]}}}`)}, nil)
	require.ErrorContains(t, err, "surrogate")
	_, err = ResolveServers([]string{write(t, "paired.json", `{"mcpServers":{"wf":{"command":"/bin/wf","args":["\uD83C\uDFF0"]}}}`)}, nil)
	require.NoError(t, err)
}

func TestValidateForProjectCollisionsAndPolicyConflicts(t *testing.T) {
	enabled, disabled := true, false
	project := &config.ProjectConfig{}
	project.Config.MCP.Servers = []config.MCPServer{
		{ID: "proj-enabled", Enabled: &enabled},
		{ID: "proj-disabled", Enabled: &disabled},
		{ID: "docs.internal", Enabled: &enabled, Clients: []string{"claude"}},
		{ID: "muse-srv", Enabled: &enabled, Clients: []string{"muse"}},
		{ID: "foo_bar", Enabled: &enabled},
		{ID: "grok__admin", Enabled: &enabled},
	}
	project.Config.Agents.Codex.AgentSpecific = config.ProviderPassthrough{
		config.CodexMCPServersKey: map[string]any{"codex-custom": map[string]any{"command": "/bin/c"}},
	}
	project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{
		"permissions": map[string]any{"deny": []any{"mcp__denied_srv__*"}},
	}

	servers := func(names ...string) []Server {
		var result []Server
		for _, name := range names {
			result = append(result, Server{Name: name, Command: "/bin/w"})
		}
		return result
	}
	for client, names := range map[string][]string{
		projection.ClientGrok:        {"agent-layer", "grok"},
		projection.ClientAntigravity: {"agent-layer", "foo", "proj-enabled_extra"},
		projection.ClientCodex:       {"agent-layer", "agent_layer", "codex-custom"},
		projection.ClientClaude:      {"proj-enabled", "proj-disabled", "docs_internal"},
		projection.ClientMuse:        {"muse_srv"},
	} {
		require.NoError(t, ValidateForProject(project, client, servers("wf")), client)
		for _, name := range names {
			t.Run(client+"/"+name, func(t *testing.T) {
				requireExitCode(t, ValidateForProject(project, client, servers(name)), dispatchcontract.ExitUsage)
			})
		}
	}
	requireExitCode(t, ValidateForProject(project, projection.ClientAntigravity, servers("wf", "wf_sub")), dispatchcontract.ExitUsage)
	collision := ValidateForProject(project, projection.ClientMuse, servers("wf-a", "wf_a"))
	requireExitCode(t, collision, dispatchcontract.ExitUsage)
	require.ErrorContains(t, collision, "share normalized namespace")
	require.ErrorContains(t, ValidateForProject(project, projection.ClientMuse, servers("wf", "wf")), "duplicate session MCP server")
	requireExitCode(t, ValidateForProject(project, projection.ClientClaude, servers("denied_srv")), dispatchcontract.ExitConfig)

	project.Config.MCP.Servers = []config.MCPServer{{ID: "foo-bar", Enabled: &enabled}}
	for _, name := range []string{"foo", "foo_bar"} {
		require.ErrorContains(t, ValidateForProject(project, projection.ClientAntigravity, servers(name)), "ambiguous Antigravity")
	}
	project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{
		"permissions": map[string]any{"ask": []any{"mcp__wf__*"}},
	}
	project.Config.Approvals.Mode = config.ApprovalModeAll
	require.ErrorContains(t, ValidateForProject(project, projection.ClientClaude, servers("wf")), "permissions.ask")
	project.Config.Approvals.Mode = config.ApprovalModeYOLO
	require.NoError(t, ValidateForProject(project, projection.ClientClaude, servers("wf")))
}

func TestRunServerEnvWorkDirAndClosedFence(t *testing.T) {
	root, runDir := testRuntime(t), t.TempDir()
	workDir, customBin := t.TempDir(), t.TempDir()
	testutil.WriteStub(t, customBin, "custom-wf-mcp")
	staged, err := root.Stage(runDir, workDir, []string{"AMBIENT_CALLER=kept-through-muse", "AL_SESSION_MCP_LEAK=strip-me"}, []Server{{
		Name:    "wf",
		Command: "custom-wf-mcp",
		Args:    []string{"--literal", "${KEEP_ME}"},
		Env:     map[string]string{"PATH": customBin, "CUSTOM_VAR": "val-${LITERAL}"},
	}})
	require.NoError(t, err)
	t.Chdir(runDir) // Restore the original directory after the wrapper changes it.
	err = root.runServer(runDir, "wf", staged.specPath, strings.Repeat("0", 64), false, testutil.ForbiddenExec(t))
	requireExitCode(t, err, dispatchcontract.ExitConfig)
	require.ErrorContains(t, err, "integrity check failed")

	call, record := testutil.ExecRecorder(t, nil)
	require.NoError(t, root.runServer(runDir, "wf", staged.specPath, staged.digest, false, record))
	call.AssertCalled(t, filepath.Join(customBin, "custom-wf-mcp"), []string{"custom-wf-mcp", "--literal", "${KEEP_ME}"})
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, testutil.PhysicalPath(t, workDir), testutil.PhysicalPath(t, wd))
	require.ElementsMatch(t, []string{"PATH=" + customBin, "CUSTOM_VAR=val-${LITERAL}", "AMBIENT_CALLER=kept-through-muse"}, call.Env)

	procs, err := mcpprocs.Close(filepath.Dir(staged.specPath))
	require.NoError(t, err)
	require.Len(t, procs, 1)
	require.Equal(t, "wf", procs[0].Server)
	require.Equal(t, os.Getpid(), procs[0].PID)
	err = root.runServer(runDir, "wf", staged.specPath, staged.digest, false, testutil.ForbiddenExec(t))
	requireExitCode(t, err, dispatchcontract.ExitUnavailable)
}

func TestCodexConfigArgEscapesTOML(t *testing.T) {
	const path = "/tmp/a\"b\\c\x01\n日本語"
	const quoted = `"/tmp/a\"b\\c\u0001\n日本語"`
	got := Staged{Executable: path, runDir: path}.CodexConfigArg("wf")
	if strings.Contains(got, `\x`) || !strings.Contains(got, "command="+quoted+",") || strings.Count(got, quoted) != 2 {
		t.Fatalf("invalid TOML escaping in Codex command or args: %s", got)
	}
}

func TestProcessExitsDuringIdentityLookup(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires the macOS ps identity lookup")
	}
	child := exec.Command("/bin/sleep", "30")
	require.NoError(t, child.Start())
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	pid := child.Process.Pid
	start := ownedprocess.StartIdentity(pid)
	require.NotEmpty(t, start)
	bin := t.TempDir()
	// Return the live child's identity after it exits. The production ps
	// timeout also bounds the fixture's wait for an unreaped zombie.
	script := fmt.Sprintf(`#!/bin/sh
set -eu
[ "$4" = %d ] || exec /bin/ps "$@"
start=$(/bin/ps "$@")
kill -TERM "$4"
while :; do
  state=$(/bin/ps -o stat= -p "$4")
  case "$state" in *Z*) break ;; esac
  /bin/sleep 0.01
done
printf '%%s\n' "$start"
`, pid)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ps"), []byte(script), 0o700)) // #nosec G306 -- executable fixture.
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.ErrorContains(t, verifyProcessLive(pid, start, "server", "child process"), "exited before inference started")
}

func TestStageStripsAgentAPIKeysUnlessExplicit(t *testing.T) {
	base := []string{"KEEP=1"}
	for _, key := range strings.Fields(`AL_CLAUDE_API_KEY AL_CODEX_API_KEY AL_GROK_API_KEY AL_MUSE_API_KEY AL_ANTIGRAVITY_API_KEY
		ANTHROPIC_API_KEY CODEX_API_KEY OPENAI_API_KEY XAI_API_KEY GROK_CODE_XAI_API_KEY META_API_KEY GEMINI_API_KEY`) {
		base = append(base, key+"=inherited-secret")
	}
	server := Server{Name: "demo", Command: "/bin/echo", Env: map[string]string{"ANTHROPIC_API_KEY": "explicit"}}
	staged, err := testRuntime(t).Stage(t.TempDir(), t.TempDir(), base, []Server{server})
	require.NoError(t, err)
	raw, err := os.ReadFile(staged.specPath)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "inherited-secret")
	require.Equal(t, []string{"KEEP=1", "ANTHROPIC_API_KEY=explicit"}, buildProcessEnv(base, server.Env))
}

func TestVerifyDirRequiresPrivateHierarchy(t *testing.T) {
	t.Parallel()
	root, runDir := testRuntime(t), t.TempDir()
	_, err := root.VerifyDir(runDir)
	require.ErrorIs(t, err, os.ErrNotExist)
	want, err := root.EnsureDir(runDir)
	require.NoError(t, err)
	got, err := root.VerifyDir(runDir)
	require.NoError(t, err)
	require.Equal(t, want, got)

	require.NoError(t, os.Chmod(filepath.Dir(want), 0o777)) // #nosec G302 -- the unsafe mode under test.
	_, err = root.VerifyDir(runDir)
	require.ErrorContains(t, err, "want 0700")
	if os.Getuid() == 0 {
		t.Skip("root owns /")
	}
	_, err = RuntimeRoot("/").VerifyDir(runDir)
	require.ErrorContains(t, err, "is not owned by current user")
}

func TestHandshakesReady(t *testing.T) {
	t.Parallel()
	root, runDir := testRuntime(t), t.TempDir()
	rtDir, err := root.EnsureDir(runDir)
	require.NoError(t, err)
	pid := os.Getpid()
	start := ownedprocess.StartIdentity(pid)
	require.NoError(t, mcpprocs.Activate(rtDir))
	require.NoError(t, mcpprocs.Register(rtDir, func() (mcpprocs.Process, error) {
		return mcpprocs.Process{Server: "wf", PID: pid, ProcessGroupID: pid, ProcessStartIdentity: start}, nil
	}))
	child := exec.Command("true")
	require.NoError(t, child.Start())
	t.Cleanup(func() { _ = child.Wait() })
	require.Eventually(t, func() bool {
		state, _ := ownedprocess.ObservePID(child.Process.Pid)
		return state == ownedprocess.PIDZombie
	}, 2*time.Second, 10*time.Millisecond)

	ready := handshakeStatus{Server: "wf", Nonce: "nonce", PID: pid, ProcessStartIdentity: start, ChildPID: pid, ChildStartIdentity: start, Ready: true}
	zombie := ready
	zombie.ChildPID, zombie.ChildStartIdentity = child.Process.Pid, ownedprocess.StartIdentity(child.Process.Pid)
	noChild := ready
	noChild.ChildPID, noChild.ChildStartIdentity = 0, ""
	starting := noChild
	starting.Ready = false
	noPID := ready
	noPID.PID, noPID.ProcessStartIdentity = 0, ""
	for _, tc := range []struct {
		status  handshakeStatus
		nonce   string
		pending []string
		wantErr string
	}{
		{ready, "nonce", nil, ""},
		{ready, "wrong", []string{"wf"}, ""},
		{starting, "nonce", []string{"wf"}, ""},
		{noPID, "nonce", nil, "missing process identity"},
		{noChild, "nonce", nil, "missing child process identity"},
		{zombie, "nonce", nil, "child process exited"},
	} {
		require.NoError(t, writeHandshakeStatus(rtDir, tc.status))
		ok, pending, err := root.HandshakesReady(runDir, []string{"wf"}, tc.nonce)
		if tc.wantErr != "" {
			require.ErrorContains(t, err, tc.wantErr)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, len(tc.pending) == 0, ok)
		require.Equal(t, tc.pending, pending)
	}
	require.NoError(t, writeHandshakeStatus(rtDir, ready))
	require.NoError(t, writeHandshakeStatus(rtDir, handshakeStatus{Server: "bad", Failed: true, Error: "boom"}))
	_, _, err = root.HandshakesReady(runDir, []string{"wf", "bad"}, "nonce")
	require.ErrorContains(t, err, "boom")
}

func TestPathWithinDirFollowsLinksAndFailsClosed(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Symlink(root, filepath.Join(outside, "into-root")))
	require.NoError(t, os.Symlink(filepath.Join(root, "missing"), filepath.Join(outside, "dangling")))
	for path, want := range map[string]bool{
		root:                                   true,
		filepath.Join(root, "missing", "leaf"): true,
		filepath.Join(outside, "into-root", "missing", "leaf"): true,
		filepath.Join(outside, "dangling", "leaf"):             true,
		"":                             true,
		filepath.Join(outside, "leaf"): false,
		root + "-sibling":              false,
	} {
		require.Equal(t, want, pathWithinDir(path, root), "path %q", path)
	}
}

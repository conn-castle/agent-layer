package sessionmcp

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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

func writeMCPConfigFile(t *testing.T, dir string, name string, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// registerSelf records this process as server's wrapper and returns a ready
// status that also names it as the child.
func registerSelf(t *testing.T, rtDir, server, nonce string) handshakeStatus {
	t.Helper()
	pid := os.Getpid()
	start := ownedprocess.StartIdentity(pid)
	require.NoError(t, mcpprocs.Activate(rtDir))
	require.NoError(t, mcpprocs.Register(rtDir, func() (mcpprocs.Process, error) {
		return mcpprocs.Process{Server: server, PID: pid, ProcessGroupID: pid, ProcessStartIdentity: start}, nil
	}))
	return handshakeStatus{Server: server, Nonce: nonce, PID: pid, ProcessStartIdentity: start, ChildPID: pid, ChildStartIdentity: start, Ready: true}
}

func TestResolveServersStrictValidation(t *testing.T) {
	dir := t.TempDir()
	validA := writeMCPConfigFile(t, dir, "a.json", `{
		"mcpServers": {
			"z-tool": {"type": "stdio", "command": "/bin/z", "args": ["--a", "${LIT}"], "env": {"PATH": "/custom/bin", "TOK": "v"}},
			"a-tool": {"command": "/bin/a"}
		}
	}`)
	validB := writeMCPConfigFile(t, dir, "b.json", `{"mcpServers": {"m-tool": {"command": "/bin/m"}}}`)

	servers, err := ResolveServers([]string{validA, validB}, nil)
	if err != nil {
		t.Fatalf("resolve valid configs: %v", err)
	}
	wantNames := []string{"a-tool", "m-tool", "z-tool"}
	if got := ServerNames(servers); !slices.Equal(got, wantNames) {
		t.Fatalf("resolved names = %v, want %v", got, wantNames)
	}
	if servers[2].Env["PATH"] != "/custom/bin" || servers[2].Args[1] != "${LIT}" {
		t.Fatalf("server fields not preserved verbatim: %#v", servers[2])
	}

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
		path := writeMCPConfigFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".json", tc.json)
		_, err := ResolveServers([]string{path}, nil)
		if err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
			continue
		}
		requireExitCode(t, err, dispatchcontract.ExitUsage)
	}

	// Empty path, directory path, and duplicate across files all fail with ExitUsage.
	for _, paths := range [][]string{{""}, {"   "}, {dir}, {validA, validA}} {
		_, err := ResolveServers(paths, nil)
		requireExitCode(t, err, dispatchcontract.ExitUsage)
	}
}

func TestValidateForProjectCollisionsAndPolicyConflicts(t *testing.T) {
	enabled := true
	disabled := false
	project := &config.ProjectConfig{}
	project.Config.MCP.Servers = []config.MCPServer{
		{ID: "proj-enabled", Enabled: &enabled, Transport: config.TransportStdio, Command: "/bin/p"},
		{ID: "proj-disabled", Enabled: &disabled, Transport: config.TransportStdio, Command: "/bin/d"},
		{ID: "docs.internal", Enabled: &enabled, Transport: config.TransportStdio, Command: "/bin/docs", Clients: []string{"claude"}},
		{ID: "muse-srv", Enabled: &enabled, Transport: config.TransportStdio, Command: "/bin/ms", Clients: []string{"muse"}},
		{ID: "foo_bar", Enabled: &enabled, Transport: config.TransportStdio, Command: "/bin/fb"},
		{ID: "grok__admin", Enabled: &enabled, Transport: config.TransportStdio, Command: "/bin/ga"},
	}
	project.Config.Agents.Codex.AgentSpecific = config.ProviderPassthrough{
		config.CodexMCPServersKey: map[string]any{"codex-custom": map[string]any{"command": "/bin/c"}},
	}
	project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{
		"permissions": map[string]any{"deny": []any{"mcp__denied_srv__*"}},
	}

	cases := []struct {
		name    string
		client  string
		servers []Server
		code    int
	}{
		{"collides with agent-layer on grok", projection.ClientGrok, []Server{{Name: "agent-layer", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"collides with agent-layer on antigravity", projection.ClientAntigravity, []Server{{Name: "agent-layer", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"collides with agent-layer", projection.ClientCodex, []Server{{Name: "agent-layer", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"collides with agent_layer normalized", projection.ClientCodex, []Server{{Name: "agent_layer", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"collides with enabled project server", projection.ClientClaude, []Server{{Name: "proj-enabled", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"collides with disabled project server", projection.ClientClaude, []Server{{Name: "proj-disabled", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"collides with codex agent_specific mcp_servers", projection.ClientCodex, []Server{{Name: "codex-custom", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"collides with claude normalized namespace", projection.ClientClaude, []Server{{Name: "docs_internal", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"collides with muse normalized namespace", projection.ClientMuse, []Server{{Name: "muse_srv", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"grok session prefix of project server with double underscore", projection.ClientGrok, []Server{{Name: "grok", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"antigravity session prefix of project server", projection.ClientAntigravity, []Server{{Name: "foo", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"antigravity project prefix of session server", projection.ClientAntigravity, []Server{{Name: "proj-enabled_extra", Command: "/bin/w"}}, dispatchcontract.ExitUsage},
		{"antigravity ambiguous session server pair", projection.ClientAntigravity, []Server{{Name: "wf", Command: "/bin/a"}, {Name: "wf_sub", Command: "/bin/b"}}, dispatchcontract.ExitUsage},
		{"duplicate normalized session servers", projection.ClientMuse, []Server{{Name: "wf-a", Command: "/bin/a"}, {Name: "wf_a", Command: "/bin/b"}}, dispatchcontract.ExitUsage},
		{"claude permissions.deny conflict", projection.ClientClaude, []Server{{Name: "denied_srv", Command: "/bin/w"}}, dispatchcontract.ExitConfig},
	}
	for _, tc := range cases {
		err := ValidateForProject(project, tc.client, tc.servers)
		if err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
			continue
		}
		requireExitCode(t, err, tc.code)
	}
	for _, client := range []string{projection.ClientCodex, projection.ClientClaude, projection.ClientMuse, projection.ClientGrok, projection.ClientAntigravity} {
		if err := ValidateForProject(project, client, []Server{{Name: "wf", Command: "/bin/w"}}); err != nil {
			t.Errorf("%s valid session MCP server rejected: %v", client, err)
		}
	}
}

func TestRunServerEnvWorkDirAndClosedFence(t *testing.T) {
	rtDir := t.TempDir()
	workDir := t.TempDir()
	customBin := t.TempDir()

	// Create an executable inside customBin (NOT on process PATH).
	toolPath := filepath.Join(customBin, "custom-wf-mcp")
	require.NoError(t, os.WriteFile(toolPath, []byte("#!/bin/sh\nexit 0\n"), 0o700)) // #nosec G306 -- executable fixture.
	staged, err := Stage(rtDir, workDir, []string{"AMBIENT_CALLER=kept-through-muse", "AL_SESSION_MCP_LEAK=strip-me"}, []Server{{
		Name:    "wf",
		Command: "custom-wf-mcp",
		Args:    []string{"--literal", "${KEEP_ME}"},
		Env:     map[string]string{"PATH": customBin, "CUSTOM_VAR": "val-${LITERAL}"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(rtDir) // Restore the original directory after the wrapper changes it.
	var gotPath string
	var gotArgv []string
	var gotEnv []string
	var gotWD string
	recordExec := func(argv0 string, argv []string, envv []string) error {
		gotPath = argv0
		gotArgv = slices.Clone(argv)
		gotEnv = slices.Clone(envv)
		var err error
		gotWD, err = os.Getwd()
		return err
	}

	// Wrong digest must fail closed without execing.
	if err := runServer(rtDir, "wf", staged.SpecPath, strings.Repeat("0", 64), false, recordExec); err == nil || gotPath != "" {
		t.Fatal("mismatched digest should have failed closed")
	}

	require.NoError(t, runServer(rtDir, "wf", staged.SpecPath, staged.Digest, false, recordExec))
	if gotPath != toolPath {
		t.Errorf("resolved binary = %q, want %q", gotPath, toolPath)
	}
	if !slices.Equal(gotArgv, []string{"custom-wf-mcp", "--literal", "${KEEP_ME}"}) {
		t.Errorf("argv = %v", gotArgv)
	}
	realWantWD, _ := filepath.EvalSymlinks(workDir)
	realGotWD, _ := filepath.EvalSymlinks(gotWD)
	if realGotWD != realWantWD {
		t.Errorf("working dir = %q, want %q", realGotWD, realWantWD)
	}
	if !slices.Contains(gotEnv, "PATH="+customBin) || !slices.Contains(gotEnv, "CUSTOM_VAR=val-${LITERAL}") {
		t.Errorf("env missing caller overrides: %v", gotEnv)
	}
	if !slices.Contains(gotEnv, "AMBIENT_CALLER=kept-through-muse") {
		t.Errorf("ambient caller env from BaseEnv lost: %v", gotEnv)
	}
	if slices.Contains(gotEnv, "AL_SESSION_MCP_LEAK=strip-me") {
		t.Errorf("internal AL_SESSION_MCP_* leaked into server env: %v", gotEnv)
	}

	// Process ownership must have been recorded in the private runtime dir before exec.
	procs, err := mcpprocs.Close(rtDir)
	if err != nil || len(procs) != 1 || procs[0].Server != "wf" || procs[0].PID != os.Getpid() {
		t.Fatalf("recorded session MCP processes = %#v err=%v", procs, err)
	}

	// Once fenced closed, wrapper must refuse to exec.
	gotPath = ""
	if err := runServer(rtDir, "wf", staged.SpecPath, staged.Digest, false, recordExec); err == nil || gotPath != "" {
		t.Fatalf("fenced wrapper should have refused without execing (err=%v, path=%q)", err, gotPath)
	}
}

func TestReviewHardeningRegressions(t *testing.T) {
	// 1. TOML basic string escaping must never emit Go-only \xNN escapes.
	const path = "/tmp/a\"b\\c\x01\n日本語"
	const quoted = `"/tmp/a\"b\\c\u0001\n日本語"`
	got := CodexConfigArg(path, Staged{Executable: path}, "wf")
	if strings.Contains(got, `\x`) || !strings.Contains(got, "command="+quoted+",") || strings.Count(got, quoted) != 2 {
		t.Fatalf("invalid TOML escaping in Codex command or args: %s", got)
	}

	// 2. Claude permissions.ask blocks session MCP in non-YOLO modes, allowed in YOLO.
	project := &config.ProjectConfig{}
	project.Config.Approvals.Mode = config.ApprovalModeAll
	project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{
		"permissions": map[string]any{"ask": []any{"mcp__wf__*"}},
	}
	if err := ValidateForProject(project, projection.ClientClaude, []Server{{Name: "wf", Command: "/bin/wf"}}); err == nil || !strings.Contains(err.Error(), "permissions.ask") {
		t.Fatalf("expected Claude permissions.ask error in non-YOLO mode, got %v", err)
	}
	project.Config.Approvals.Mode = config.ApprovalModeYOLO
	if err := ValidateForProject(project, projection.ClientClaude, []Server{{Name: "wf", Command: "/bin/wf"}}); err != nil {
		t.Fatalf("unexpected Claude permissions.ask error in YOLO mode: %v", err)
	}

	// 3. Invalid UTF-8 and unpaired UTF-16 surrogates rejected in --mcp-config.
	if _, err := parseConfigJSON([]byte("{\"mcpServers\":{\"wf\":{\"command\":\"/bin/\xff\"}}}")); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("expected invalid UTF-8 rejection, got %v", err)
	}
	if _, err := parseConfigJSON([]byte(`{"mcpServers":{"wf":{"command":"/bin/wf","args":["\uD800"]}}}`)); err == nil || !strings.Contains(err.Error(), "surrogate") {
		t.Fatalf("expected unpaired surrogate rejection, got %v", err)
	}
	// Valid surrogate pair must still be accepted.
	if _, err := parseConfigJSON([]byte(`{"mcpServers":{"wf":{"command":"/bin/wf","args":["\uD83C\uDFF0"]}}}`)); err != nil {
		t.Fatalf("valid surrogate pair rejected: %v", err)
	}

	// 4. Antigravity hyphen/underscore prefix AND normalized equality collisions rejected at preflight.
	project.Config.MCP.Servers = []config.MCPServer{{ID: "foo-bar", Enabled: testutil.BoolPtr(true), Transport: config.TransportStdio, Command: "/bin/true"}}
	if err := ValidateForProject(project, projection.ClientAntigravity, []Server{{Name: "foo", Command: "/bin/wf"}}); err == nil || !strings.Contains(err.Error(), "ambiguous Antigravity") {
		t.Fatalf("expected Antigravity hyphen/underscore prefix rejection, got %v", err)
	}
	if err := ValidateForProject(project, projection.ClientAntigravity, []Server{{Name: "foo_bar", Command: "/bin/wf"}}); err == nil || !strings.Contains(err.Error(), "ambiguous Antigravity") {
		t.Fatalf("expected Antigravity normalized equality rejection for foo_bar vs foo-bar, got %v", err)
	}

	// 5. Zombie child process is rejected by HandshakesReady.
	zombieCmd := exec.Command("true")
	if err := zombieCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = zombieCmd.Wait() })
	require.Eventually(t, func() bool {
		state, _ := ownedprocess.ObservePID(zombieCmd.Process.Pid)
		return state == ownedprocess.PIDZombie
	}, 2*time.Second, 10*time.Millisecond)
	zombieRT := t.TempDir()
	zombie := registerSelf(t, zombieRT, "z", "zn")
	zombie.ChildPID, zombie.ChildStartIdentity = zombieCmd.Process.Pid, ownedprocess.StartIdentity(zombieCmd.Process.Pid)
	require.NoError(t, writeHandshakeStatus(zombieRT, zombie))
	if _, _, err := HandshakesReady(zombieRT, []string{"z"}, "zn"); err == nil || !strings.Contains(err.Error(), "child process exited") {
		t.Fatalf("expected zombie child rejection, got %v", err)
	}
}

func TestProcessExitsDuringIdentityLookup(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires the macOS ps identity lookup")
	}
	child := exec.Command("/bin/sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	pid := child.Process.Pid
	start := ownedprocess.StartIdentity(pid)
	if start == "" {
		t.Fatal("could not read child start identity")
	}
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
	if err := verifyProcessLive(pid, start, "server", "child process"); err == nil || !strings.Contains(err.Error(), "exited before inference started") {
		t.Fatalf("expected exit during identity lookup, got %v", err)
	}
}

func TestStageStripsAgentAPIKeysUnlessExplicit(t *testing.T) {
	base := []string{"KEEP=1"}
	for _, key := range strings.Fields(`AL_CLAUDE_API_KEY AL_CODEX_API_KEY AL_GROK_API_KEY AL_MUSE_API_KEY AL_ANTIGRAVITY_API_KEY
		ANTHROPIC_API_KEY CODEX_API_KEY OPENAI_API_KEY XAI_API_KEY GROK_CODE_XAI_API_KEY META_API_KEY GEMINI_API_KEY`) {
		base = append(base, key+"=inherited-secret")
	}
	server := Server{Name: "demo", Command: "/bin/echo", Env: map[string]string{"ANTHROPIC_API_KEY": "explicit"}}
	staged, err := Stage(t.TempDir(), t.TempDir(), base, []Server{server})
	require.NoError(t, err)
	raw, err := os.ReadFile(staged.SpecPath)
	require.NoError(t, err)
	if bytes.Contains(raw, []byte("inherited-secret")) {
		t.Fatal("inherited billing key in session MCP spec")
	}
	if env := buildProcessEnv(base, server.Env); !slices.Equal(env, []string{"KEEP=1", "ANTHROPIC_API_KEY=explicit"}) {
		t.Fatalf("unexpected server environment: %v", env)
	}
}

func TestHandshakesReady(t *testing.T) {
	t.Parallel()
	const nonce = "hs-nonce-abc"
	for name, tc := range map[string]struct {
		change  func(*handshakeStatus)
		nonce   string
		pending bool
		wantErr string
	}{
		"ready":                    {},
		"wrong nonce":              {nonce: "wrong-nonce", pending: true},
		"startup incomplete":       {change: func(s *handshakeStatus) { s.Ready, s.ChildPID, s.ChildStartIdentity = false, 0, "" }, pending: true},
		"missing process identity": {change: func(s *handshakeStatus) { s.PID, s.ProcessStartIdentity = 0, "" }, wantErr: "missing process identity"},
		"ready without child":      {change: func(s *handshakeStatus) { s.ChildPID, s.ChildStartIdentity = 0, "" }, wantErr: "missing child process identity"},
		"failed":                   {change: func(s *handshakeStatus) { s.Failed, s.Error = true, "boom" }, wantErr: "boom"},
	} {
		t.Run(name, func(t *testing.T) {
			rtDir := t.TempDir()
			status := registerSelf(t, rtDir, "wf", nonce)
			if tc.change != nil {
				tc.change(&status)
			}
			require.NoError(t, writeHandshakeStatus(rtDir, status))
			ready, pending, err := HandshakesReady(rtDir, []string{"wf"}, cmp.Or(tc.nonce, nonce))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, !tc.pending, ready)
			require.Equal(t, tc.pending, slices.Equal(pending, []string{"wf"}))
		})
	}
}

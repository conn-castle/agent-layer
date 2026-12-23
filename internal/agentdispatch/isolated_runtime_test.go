package agentdispatch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/quota"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

func testEchoProxy(t *testing.T, ips ...netip.Addr) *isolatedConnectProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	mustNoErr(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			data, _ := io.ReadAll(conn)
			_, _ = conn.Write(append([]byte("echo:"), data...))
			_ = conn.Close()
		}
	}()
	p := newIsolatedConnectProxy("api.anthropic.com")
	p.lookupNetIP = func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host != "api.anthropic.com." {
			return nil, fmt.Errorf("expected absolute DNS name, got %q", host)
		}
		return ips, nil
	}
	p.dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "93.184.216.34:443" {
			return nil, fmt.Errorf("unexpected dial target %q", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
	}
	return p
}

func TestIsolatedConnectProxy(t *testing.T) {
	for _, target := range targetRegistry() {
		if host, err := isolatedAllowedHost(target.Name); err != nil || host == "" {
			t.Fatalf("provider %s allowed host: %q, %v", target.Name, host, err)
		}
	}
	const connect = "CONNECT api.anthropic.com:443 HTTP/1.1\r\n"
	public := netip.MustParseAddr("93.184.216.34")
	// Send payload with the headers and require a reply after FIN.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	mustNoErr(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	conn, err := net.Dial("tcp", ln.Addr().String())
	mustNoErr(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	server, err := ln.Accept()
	mustNoErr(t, err)
	go testEchoProxy(t, public).handleConn(t.Context(), server)
	mustNoErr(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = io.WriteString(conn, connect+"Host: api.anthropic.com:443\r\n\r\nhello-half-close")
	mustNoErr(t, err)
	mustNoErr(t, conn.(*net.TCPConn).CloseWrite())
	reply, err := io.ReadAll(conn)
	mustNoErr(t, err)
	if string(reply) != "HTTP/1.1 200 Connection Established\r\n\r\necho:hello-half-close" {
		t.Fatalf("half-close reply = %q", reply)
	}

	for _, tc := range []struct{ name, req, want string }{
		{"other host", "CONNECT evil.example:443 HTTP/1.1\r\n\r\n", "403"},
		{"wrong port", "CONNECT api.anthropic.com:80 HTTP/1.1\r\n\r\n", "403"},
		{"host mismatch", connect + "Host: evil.example:443\r\n\r\n", "403"},
		{"non-connect", "GET https://api.anthropic.com/ HTTP/1.1\r\n\r\n", "405"},
		{"oversized header", connect + "X-Pad: " + strings.Repeat("a", isolatedProxyMaxHeaderBytes) + "\r\n\r\n", "431"},
		{"unterminated over limit", connect + "X-Pad: " + strings.Repeat("a", isolatedProxyMaxHeaderBytes-len(connect)), "431"},
		{"body", connect + "Content-Length: 1\r\n\r\n", "400"},
		{"chunked", connect + "Transfer-Encoding: chunked\r\n\r\n", "400"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkProxyDenial(t, testEchoProxy(t, public), tc.req, tc.want) })
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.5", "169.254.169.254", "::ffff:127.0.0.1", "::ffff:10.0.0.5", "::ffff:169.254.169.254", "::1", "224.0.0.1", "0.0.0.0"} {
		t.Run(ip, func(t *testing.T) {
			checkProxyDenial(t, testEchoProxy(t, public, netip.MustParseAddr(ip)), connect+"\r\n", "403")
		})
	}
}

func checkProxyDenial(t *testing.T, p *isolatedConnectProxy, req, want string) {
	t.Helper()
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	mustNoErr(t, client.SetDeadline(time.Now().Add(3*time.Second)))
	go p.handleConn(t.Context(), server)
	go func() { _, _ = io.WriteString(client, req) }()
	line, err := bufio.NewReader(client).ReadString('\n')
	mustNoErr(t, err)
	if !strings.HasPrefix(line, "HTTP/1.1 "+want+" ") {
		t.Fatalf("status = %q, want %s", line, want)
	}
}

func TestIsolatedMuxHalfCloseMCPRelayAndChildKill(t *testing.T) {
	for _, bad := range []isolatedBridgeHandshake{
		{ProviderPath: "/bin/sh", SessionSubdir: ".claude/projects", CredentialRelPath: ".claude/projects/.credentials.json"},
		{ProviderPath: "/bin/sh", SessionSubdir: "."},
		{ProviderPath: "/bin/sh", CredentialRelPath: "."},
	} {
		if err := validateIsolatedBridgeHandshake(bad); err == nil {
			t.Fatalf("expected handshake rejection for %+v", bad)
		}
	}

	dir := t.TempDir()
	homeDir := filepath.Join(dir, "home")
	sessDir := filepath.Join(dir, "session")
	// Unix domain socket paths are kernel-limited (104 bytes on macOS, 108 on Linux),
	// which long t.TempDir() + test names can exceed.
	mcpDir, err := os.MkdirTemp("/tmp", "al-mcp-")
	mustNoErr(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(mcpDir) })
	mustNoErr(t, os.MkdirAll(homeDir, 0o700))
	mustNoErr(t, os.MkdirAll(sessDir, 0o700))

	// Stub host MCP wrapper script that echoes stdin lines with a prefix.
	fakeAl := filepath.Join(dir, "fake-al")
	writeExecutable(t, fakeAl, "#!/bin/sh\nsed 's/^/mcp-reply:/'\n")

	// Provider script: verify credential 0600, session symlink, MCP socket relay,
	// stdin EOF half-close, and custom exit code 7.
	selfExe, err := os.Executable()
	mustNoErr(t, err)
	sockPath := isolatedMCPSocketPath(mcpDir, "tools")
	provider := filepath.Join(dir, "provider.sh")
	writeExecutable(t, provider, fmt.Sprintf(`#!/bin/sh
set -eu
prompt="$(cat)"
cred="$(cat "$HOME/.claude/.credentials.json")"
link="$(readlink "$HOME/.claude/projects")"
mcp="$(printf 'ping\n' | AL_TEST_ISOLATED_BRIDGE=1 %q --mcp-socket %q)"
printf 'prompt=%%s|cred=%%s|link=%%s|mcp=%%s\n' "$prompt" "$cred" "$link" "$mcp"
exit 7
`, selfExe, sockPath))

	// The first launch seeds the provider home from the staged read-only tree.
	seedDir := filepath.Join(dir, "seed")
	writeTestFile(t, filepath.Join(seedDir, ".claude", "skills", "seeded.md"), "seed", 0o600)
	cfg := isolatedBridgeConfig{HomeDir: homeDir, HomeSeedDir: seedDir, WorkDir: dir, SessionMountDir: sessDir, MCPSocketDir: mcpDir, ProxyListenAddr: "127.0.0.1:0"}
	start := func(handshake isolatedBridgeHandshake, wrapper string) (*os.File, func() int) {
		t.Helper()
		client, server := net.Pipe()
		out, writer, err := os.Pipe()
		mustNoErr(t, err)
		t.Cleanup(func() { _ = out.Close(); _ = writer.Close() })
		done := make(chan int, 1)
		go func() { done <- runIsolatedBridgeServer(t.Context(), cfg, server, os.Stderr) }()
		launch := &isolatedProviderLaunch{
			Handshake: handshake, Proxy: newIsolatedConnectProxy("api.anthropic.com"), RunDir: dir, HostMCPEnv: os.Environ(),
			StagedMCP: stagedSessionMCP{Executable: wrapper, SpecPath: "/unused", Digest: "unused"},
		}
		host, err := startIsolatedMuxHost(t.Context(), client, launch, []byte("hello-prompt"), writer, nil, nil)
		mustNoErr(t, err)
		stop := sync.OnceValue(func() int {
			stopped := make(chan int, 1)
			go func() {
				host.close()
				host.wg.Wait()
				stopped <- <-done
			}()
			select {
			case code := <-stopped:
				return code
			case <-time.After(2 * time.Second):
				t.Error("bridge shutdown timed out")
				return -1
			}
		})
		t.Cleanup(func() { stop() })
		return out, stop
	}
	outR, stop := start(isolatedBridgeHandshake{ // #nosec G101 -- synthetic credential.
		CredentialRelPath: ".claude/.credentials.json", CredentialBytes: []byte(`{"ok":true}`),
		SessionSubdir: ".claude/projects", ProviderPath: provider, AllowedMCPServers: []string{"tools"},
	}, fakeAl)
	out, err := io.ReadAll(outR)
	mustNoErr(t, err)
	if code := stop(); code != 7 {
		t.Fatalf("bridge exit code = %d, want 7", code)
	}
	want := fmt.Sprintf("prompt=hello-prompt|cred={\"ok\":true}|link=%s|mcp=mcp-reply:ping\n", sessDir)
	if string(out) != want {
		t.Fatalf("bridge output = %q, want %q", string(out), want)
	}
	if got := readTestFile(t, filepath.Join(homeDir, ".claude", "skills", "seeded.md")); got != "seed" {
		t.Fatalf("seeded home file = %q", got)
	}
	cfg.HomeSeedDir = ""
	info, err := os.Stat(filepath.Join(homeDir, ".claude", ".credentials.json"))
	mustNoErr(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("credential mode = %o, want 0600", info.Mode().Perm())
	}

	// Child process group is killed promptly when the mux closes.
	pidFile := filepath.Join(dir, "child.pid")
	sleeper := filepath.Join(dir, "sleep.sh")
	writeExecutable(t, sleeper, fmt.Sprintf("#!/bin/sh\necho $$ > %q\nsleep 60\n", pidFile))
	_, stopSleeper := start(isolatedBridgeHandshake{ProviderPath: sleeper}, "")
	waitForTestPath(t, pidFile)
	pid, err := strconv.Atoi(strings.TrimSpace(readTestFile(t, pidFile)))
	mustNoErr(t, err)
	stopSleeper()
	if !providerProcessGroupDead(pid) {
		t.Fatalf("child process group %d survived mux close", pid)
	}

	// Fast-exiting MCP server writing >256 KiB (exceeding yamux's 256 KiB window
	// while still fitting in kernel pipe + copy buffers so the server exits before
	// reading starts) with a delayed reader must not lose its final response after cmd.Wait().
	largePayload := `{"jsonrpc":"2.0","id":1,"result":"` + strings.Repeat("x", 280*1024) + `"}` + "\n"
	largeFile := filepath.Join(dir, "large-mcp-reply.json")
	writeTestFile(t, largeFile, largePayload, 0o600)
	exitedMarker := filepath.Join(dir, "mcp-exited")
	fastMCP := filepath.Join(dir, "fast-mcp")
	writeExecutable(t, fastMCP, fmt.Sprintf("#!/bin/sh\nread -r _\ncat %q\ntouch %q\n", largeFile, exitedMarker))
	request := func(wrapper string) (net.Conn, func()) {
		t.Helper()
		_, stop := start(isolatedBridgeHandshake{ProviderPath: sleeper, AllowedMCPServers: []string{"tools"}}, wrapper)
		conn, err := net.Dial("unix", sockPath)
		mustNoErr(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		mustNoErr(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		_, err = io.WriteString(conn, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n")
		mustNoErr(t, err)
		return conn, func() {
			_ = conn.Close()
			stop()
		}
	}
	mcpConn, stopFast := request(fastMCP)
	// Confirm the fast MCP server has written and exited under backpressure before reading.
	waitForTestPath(t, exitedMarker)
	time.Sleep(100 * time.Millisecond)
	gotLarge, err := io.ReadAll(mcpConn)
	mustNoErr(t, err)
	stopFast()
	if string(gotLarge) != largePayload {
		t.Fatalf("delayed MCP read got %d bytes, want %d bytes", len(gotLarge), len(largePayload))
	}

	// An MCP server that spawns a long-lived helper in a separate process group
	// inheriting stdout and stderr must still deliver its reply + EOF within the
	// drain grace and must not block host shutdown/wait.
	helperPIDFile := filepath.Join(dir, "mcp-helper.pid")
	t.Cleanup(func() {
		raw, rerr := os.ReadFile(helperPIDFile) // #nosec G304 -- test temp path created above.
		if rerr != nil {
			return
		}
		if hpid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && hpid > 0 {
			_ = syscall.Kill(-hpid, syscall.SIGKILL)
			deadline := time.Now().Add(2 * time.Second)
			for !providerProcessGroupDead(hpid) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
		}
	})
	inheritedMCP := filepath.Join(dir, "inherited-mcp")
	writeExecutable(t, inheritedMCP, fmt.Sprintf("#!/bin/sh\nread -r _\nexec env AL_TEST_ISOLATED_BRIDGE=1 %q --test-mcp-inherited-helper %q\n", selfExe, helperPIDFile))
	inhConn, stopInherited := request(inheritedMCP)
	reply, err := io.ReadAll(inhConn)
	mustNoErr(t, err)
	if string(reply) != "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":\"inherited-ok\"}\n" {
		t.Fatalf("inherited-fd MCP reply = %q", reply)
	}
	helperPID, err := strconv.Atoi(strings.TrimSpace(readTestFile(t, helperPIDFile)))
	mustNoErr(t, err)
	if providerProcessGroupDead(helperPID) {
		t.Fatalf("expected separate-pgid helper %d to remain alive holding inherited fds", helperPID)
	}
	stopInherited()
	if providerProcessGroupDead(helperPID) {
		t.Fatalf("expected separate-pgid helper %d to still be alive after bounded shutdown", helperPID)
	}

	// A half-closed forwarder connection (host returned 403 + EOF while the
	// client kept conn open) must not hang bridge shutdown.
	proxyAddrFile := filepath.Join(dir, "proxy.addr")
	proxySleeper := filepath.Join(dir, "proxy-sleep.sh")
	writeExecutable(t, proxySleeper, fmt.Sprintf("#!/bin/sh\necho \"$HTTPS_PROXY\" > %q\nsleep 60\n", proxyAddrFile))
	_, stopHalfClosed := start(isolatedBridgeHandshake{ProviderPath: proxySleeper}, "")
	waitForTestPath(t, proxyAddrFile)
	proxyAddr := strings.TrimPrefix(strings.TrimSpace(readTestFile(t, proxyAddrFile)), "http://")
	dangling, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = dangling.Close() })
	_, err = io.WriteString(dangling, "CONNECT evil.example:443 HTTP/1.1\r\n\r\n")
	mustNoErr(t, err)
	respLine, err := bufio.NewReader(dangling).ReadString('\n')
	mustNoErr(t, err)
	if !strings.HasPrefix(respLine, "HTTP/1.1 403 ") {
		t.Fatalf("dangling proxy status = %q, want 403", respLine)
	}
	stopHalfClosed()

	// Concurrent host MCP stream spawns are bounded by isolatedMuxMaxMCPStreams.
	savedCap := isolatedMuxMaxMCPStreams
	isolatedMuxMaxMCPStreams = 1
	t.Cleanup(func() { isolatedMuxMaxMCPStreams = savedCap })
	spawnCount := filepath.Join(dir, "mcp-spawns")
	blockingMCP := filepath.Join(dir, "blocking-mcp")
	writeExecutable(t, blockingMCP, fmt.Sprintf("#!/bin/sh\necho x >> %q\ncat >/dev/null\n", spawnCount))
	mcp1, stopCap := request(blockingMCP)
	waitForTestPath(t, spawnCount)
	mcp2, err := net.Dial("unix", sockPath)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = mcp2.Close() })
	mustNoErr(t, mcp2.SetDeadline(time.Now().Add(2*time.Second)))
	_, _ = io.WriteString(mcp2, "{}\n")
	extra, err := io.ReadAll(mcp2)
	mustNoErr(t, err)
	if len(extra) != 0 {
		t.Fatalf("capped MCP stream returned unexpected bytes %q", extra)
	}
	_ = mcp1.Close()
	stopCap()
	if n := len(strings.Fields(readTestFile(t, spawnCount))); n != 1 {
		t.Fatalf("MCP wrapper spawns = %d, want 1", n)
	}
}

func TestIsolatedClaudeCommandAndContinuationConfig(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	skills := filepath.Join(root, ".agent-layer", "skills")
	writeSkillFixture(t, skills, "allowed-skill")
	writeSkillFixture(t, skills, "other-skill")
	project, err := config.LoadProjectConfig(root)
	mustNoErr(t, err)
	homeID, err := newUUID()
	mustNoErr(t, err)
	run, err := newDispatchRun(root, AgentClaude, "2.1.355", dispatchModeFresh)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
	run.Record.Sandbox = SandboxIsolated
	run.Record.IsolatedHomeID = homeID
	cred := quota.IsolatedCredential{RelativePath: ".claude/.credentials.json"}
	img := isolatedImage{ImageID: "sha256:abc123", ProviderVersion: "2.1.355", Arch: "amd64", DaemonID: "daemon-1"}
	mcpSrv := SessionMCPServer{Name: "my-tool", Command: "/bin/echo", Env: map[string]string{"SECRET_TOKEN": "top-secret"}}
	claudeTarget, _ := lookupTarget(AgentClaude)
	childEnv := append(os.Environ(), "AL_RUN_ID="+run.Record.ID)

	// Fresh without --allow-skill: disables slash commands & setting sources, only session MCP allowedTools.
	// Configured reasoning_effort is preserved even when agent_specific.effortLevel is present.
	project.Config.Agents.Claude.ReasoningEffort = "high"
	project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{"effortLevel": "medium"}
	cmd, err := buildIsolatedProviderCommand(claudeTarget, project, root, os.Environ(), childEnv, []byte("hello"), "claude-sonnet", "", false, dispatchModeFresh, "sess-1", sessionOverrides{MCP: []SessionMCPServer{mcpSrv}}, run, img, cred)
	mustNoErr(t, err)
	if !slices.Contains(cmd.Isolated.HostMCPEnv, "AL_RUN_ID="+run.Record.ID) {
		t.Fatalf("HostMCPEnv missing AL_RUN_ID from childEnv")
	}
	// Shared validation rejects oversized prompts on the isolated path.
	requireDispatchExitCode(t, func() error {
		_, err := buildIsolatedProviderCommand(claudeTarget, project, root, os.Environ(), childEnv, make([]byte, MaxStdinPromptBytes+1), "", "", false, dispatchModeFresh, "sess-1", sessionOverrides{}, run, img, cred)
		return err
	}(), ExitUsage)
	// Docker --mount CSV quotes the full key=value field when paths contain commas or quotes.
	for _, sample := range []string{"/tmp/dir,comma", `/tmp/dir"quote`} {
		fields, err := csv.NewReader(strings.NewReader(isolatedBindMount(sample, "/run/al-session", true))).Read()
		mustNoErr(t, err)
		if len(fields) != 4 || fields[1] != "src="+sample {
			t.Fatalf("parsed bind mount fields = %q, want src=%s", fields, sample)
		}
	}
	args := cmd.Isolated.Handshake.ProviderArgs
	for _, pair := range [][2]string{
		{"--tools", ""}, {"--mcp-config", "/run/al-isolated/config/claude-mcp.json"},
		{"--settings", "/run/al-isolated/config/claude-settings.json"},
		{"--permission-mode", "dontAsk"}, {"--allowedTools", "mcp__my-tool__*"},
		{"--setting-sources", ""}, {"--session-id", "sess-1"},
		{"--model", "claude-sonnet"}, {"--effort", "high"},
	} {
		if !argPairPresent(args, pair[0], pair[1]) {
			t.Fatalf("missing %q %q in %v", pair[0], pair[1], args)
		}
	}
	for _, flag := range []string{"--strict-mcp-config", "--no-chrome", "--disable-slash-commands", "--forward-subagent-text"} {
		if !slices.Contains(args, flag) {
			t.Fatalf("missing flag %q in %v", flag, args)
		}
	}
	if slices.Contains(args, "--dangerously-skip-permissions") {
		t.Fatalf("isolated Claude must never pass --dangerously-skip-permissions: %v", args)
	}
	if cmd.Isolated.Handshake.SessionSubdir != ".claude/projects" {
		t.Fatalf("SessionSubdir = %q", cmd.Isolated.Handshake.SessionSubdir)
	}
	// Verify staged config contains zero host secrets and points to --mcp-socket.
	rtDir, err := sessionMCPRuntimeDirPath(run.Dir)
	mustNoErr(t, err)
	mcpJSON := readTestFile(t, filepath.Join(rtDir, isolatedConfigSubdir, isolatedClaudeMCPFile))
	if strings.Contains(mcpJSON, "top-secret") || !strings.Contains(mcpJSON, "--mcp-socket") {
		t.Fatalf("unexpected staged claude-mcp.json: %s", mcpJSON)
	}
	settingsJSON := readTestFile(t, filepath.Join(rtDir, isolatedConfigSubdir, isolatedClaudeSettingsFile))
	if !strings.Contains(settingsJSON, `"disableAllHooks":true`) || !strings.Contains(settingsJSON, `"autoMemoryEnabled":false`) {
		t.Fatalf("unexpected staged claude-settings.json: %s", settingsJSON)
	}
	// Verify docker create hardening flags and no skills mount.
	createStr := strings.Join(cmd.Isolated.CreateArgs, " ")
	for _, want := range []string{"--network none", "--read-only", "--cap-drop ALL", "--security-opt no-new-privileges=true", "--log-driver none", "--pids-limit 256", "--init", "al.isolated=true", "al.run_id=" + run.Record.ID, "dst=/run/al-session", "dst=/run/al-isolated/config,readonly"} {
		if !strings.Contains(createStr, want) {
			t.Fatalf("docker create args missing %q: %s", want, createStr)
		}
	}
	if strings.Contains(createStr, "dst=/workspace/") {
		t.Fatalf("unexpected workspace mount: %s", createStr)
	}

	// Resume with --allow-skill seeds only allowlisted skills into the home and uses --setting-sources user.
	cmd2, err := buildIsolatedProviderCommand(claudeTarget, project, root, os.Environ(), childEnv, []byte("turn2"), "", "", true, dispatchModeResume, "sess-1", sessionOverrides{Skills: skillListPtr("allowed-skill")}, run, img, cred)
	mustNoErr(t, err)
	args2 := cmd2.Isolated.Handshake.ProviderArgs
	if !argPairPresent(args2, "--resume", "sess-1") || slices.Contains(args2, "--disable-slash-commands") {
		t.Fatalf("resume with skills args = %v", args2)
	}
	if !argPairPresent(args2, "--setting-sources", "user") {
		t.Fatalf("expected --setting-sources user, got %v", args2)
	}
	if strings.Contains(strings.Join(cmd2.Isolated.CreateArgs, " "), "dst=/workspace/") {
		t.Fatalf("skills must not be mounted into the workspace: %v", cmd2.Isolated.CreateArgs)
	}
	seededSkills := filepath.Join(rtDir, isolatedConfigSubdir, isolatedHomeSeedSubdir, ".claude", "skills")
	readTestFile(t, filepath.Join(seededSkills, "allowed-skill", "SKILL.md"))
	if _, err := os.Stat(filepath.Join(seededSkills, "other-skill")); !os.IsNotExist(err) {
		t.Fatalf("non-allowlisted skill was staged")
	}

	// Fork keeps isolated hardening, passes native fork flags, and skips removed skills.
	run.Record.Fork = &forkSource{SessionID: "parent-sess", Checkpoint: "cut-1"}
	cmdFork, err := buildIsolatedProviderCommand(claudeTarget, project, root, os.Environ(), childEnv, []byte("branch"), "", "", true, dispatchModeFork, "child-sess", sessionOverrides{MCP: []SessionMCPServer{mcpSrv}, Skills: skillListPtr("allowed-skill", "removed-skill")}, run, img, cred)
	mustNoErr(t, err)
	forkArgs := cmdFork.Isolated.Handshake.ProviderArgs
	for _, pair := range [][2]string{{"--resume", "parent-sess"}, {"--session-id", "child-sess"}, {"--resume-session-at", "cut-1"}, {"--tools", ""}, {"--permission-mode", "dontAsk"}, {"--allowedTools", "mcp__my-tool__*"}} {
		require.True(t, argPairPresent(forkArgs, pair[0], pair[1]))
	}
	require.Subset(t, forkArgs, []string{"--fork-session", "--strict-mcp-config"})
	require.NotContains(t, forkArgs, "--dangerously-skip-permissions")
}

func TestIsolatedProviderAdapters(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeSkillFixture(t, filepath.Join(root, ".agent-layer", "skills"), "allowed-skill")
	project, err := config.LoadProjectConfig(root)
	mustNoErr(t, err)
	project.Config.Agents.Antigravity.Model = "gemini-4-neon-high"
	sessionID, err := newUUID()
	mustNoErr(t, err)
	attached := sessionOverrides{MCP: []SessionMCPServer{{Name: "demo", Command: "/bin/echo"}}, Skills: skillListPtr("allowed-skill")}
	build := func(agent, mode string, overrides sessionOverrides) (providerCommand, string, error) {
		run, err := newDispatchRun(root, agent, "1", mode)
		mustNoErr(t, err)
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
		run.Record.Sandbox, run.Record.IsolatedHomeID = SandboxIsolated, sessionID
		switch mode {
		case dispatchModeResume:
			run.Record.PreviousRunID = sessionID
		case dispatchModeFork:
			run.Record.Fork = &forkSource{SessionID: "parent-sess", Checkpoint: "cut-1"}
		}
		target, _ := lookupTarget(agent)
		cmd, err := buildIsolatedProviderCommand(target, project, root, os.Environ(), os.Environ(), []byte("hello"), "", "", mode != dispatchModeFresh, mode, sessionID,
			overrides, run, isolatedImage{ImageID: "sha256:abc123", DaemonID: "daemon-1"}, quota.IsolatedCredential{RelativePath: "login.json"})
		rtDir, dirErr := sessionMCPRuntimeDirPath(run.Dir)
		mustNoErr(t, dirErr)
		return cmd, filepath.Join(rtDir, isolatedConfigSubdir), err
	}
	// Check skill removal at the command boundary. Existing conversations
	// retain their scope, while fresh starts reject the unknown skill.
	removed := sessionOverrides{Skills: skillListPtr("allowed-skill", "removed-skill")}
	_, _, err = build(AgentGrok, dispatchModeFresh, removed)
	requireDispatchExitCode(t, err, ExitUsage)

	for _, agent := range []string{AgentCodex, AgentAntigravity, AgentGrok, AgentMuse} {
		cmd, dir, err := build(agent, dispatchModeFresh, attached)
		mustNoErr(t, err)
		launch := cmd.Isolated
		h := launch.Handshake
		args, create := strings.Join(h.ProviderArgs, " "), strings.Join(launch.CreateArgs, " ")
		require.Equal(t, "/opt/al/bin/"+agent, h.ProviderPath)
		require.NotNil(t, launch.Proxy)
		require.Contains(t, create, "--network none")
		require.Contains(t, create, "dst=/run/al-isolated/config,readonly")
		require.NotContains(t, args+" "+create, "dst=/workspace")
		require.Equal(t, agent == AgentAntigravity || agent == AgentGrok, cmd.UseACP)
		if cmd.UseACP {
			require.True(t, cmd.ACP.Isolated && launch.VerifyMCPHandshake)
			require.NotEmpty(t, cmd.ACP.HandshakeNonce)
			require.Contains(t, cmd.ACP.MCPServers[0].Args, "--mcp-socket")
		}

		bare, _, err := build(agent, dispatchModeFresh, sessionOverrides{})
		mustNoErr(t, err)
		bareArgs := bare.Isolated.Handshake.ProviderArgs
		require.NotContains(t, strings.Join(bareArgs, " "), "hooks=")
		require.NotContains(t, bareArgs, "--trust-workspace")
		require.Empty(t, bare.Isolated.Handshake.AllowedMCPServers)

		_, resumed, err := build(agent, dispatchModeResume, removed)
		forkCmd, _, forkErr := build(agent, dispatchModeFork, removed)
		if agent == AgentCodex {
			requireDispatchExitCode(t, err, ExitUnavailable)
			requireDispatchExitCode(t, forkErr, ExitUnavailable)
			require.Empty(t, h.SessionSubdir)
			require.Empty(t, h.AllowedMCPServers)
			require.NotContains(t, args+" "+create, "dst=/run/al-session")
			require.NotContains(t, args+" "+create, "--mcp-socket")
			require.Contains(t, launch.CodexInstructions, "allowed-skill")
			require.Equal(t, "app-server --stdio", args)
			require.Contains(t, h.ExtraEnv, "CODEX_HOME=/home/agent/.codex")
			assertFileContains(t, filepath.Join(dir, "home/.codex/config.toml"), "[analytics]\nenabled = false")
			continue
		}
		mustNoErr(t, err)
		mustNoErr(t, forkErr)
		require.NotNil(t, forkCmd.Fork)
		require.Equal(t, []string{"demo"}, h.AllowedMCPServers)
		var skillsDir string
		switch agent {
		case AgentAntigravity:
			require.Contains(t, create, "dst=/run/al-session")
			require.Empty(t, forkCmd.Model)
			skillsDir = "home/.agy/config/skills"
			require.Equal(t, ".agy/antigravity-cli/conversations", h.SessionSubdir)
			require.Equal(t, "acp --stdio --gemini_dir=/home/agent/.agy --agent isolated --include-default-customizations=false --disable-telemetry", args)
			require.NotContains(t, create, "--sandbox")
			require.Contains(t, h.ExtraEnv, "AGY_CLI_DISABLE_AUTO_UPDATE=1")
			assertFileContains(t, filepath.Join(dir, "home/.agy/config/agents/isolated.md"), "tools: []")
			assertFileContains(t, filepath.Join(dir, "home/.agy/config/mcp_config.json"), `{"mcpServers":{}}`)
			assertFileContains(t, filepath.Join(dir, "home/.agy/antigravity-cli/settings.json"), `"allow":[]`)
		case AgentGrok:
			require.Contains(t, create, "dst=/run/al-session")
			skillsDir = "home/.grok/skills"
			require.Equal(t, ".grok/sessions", h.SessionSubdir)
			require.True(t, argPairPresent(bareArgs, "--tools", ""))
			require.Contains(t, args, "--no-auto-update --no-memory --disable-web-search --no-subagents --permission-mode default --tools search_tool,use_tool agent --no-leader --agent-profile /run/al-isolated/config/isolated-agent.md")
			require.Subset(t, h.ExtraEnv, []string{"GROK_HOME=/home/agent/.grok", "GROK_SANDBOX=off", "GROK_TELEMETRY_ENABLED=0", "GROK_MANAGED_MCPS_ENABLED=0"})
			assertFileContains(t, filepath.Join(dir, "isolated-agent.md"), "tools: [search_tool, use_tool]")
			assertFileContains(t, filepath.Join(dir, "home/.grok/config.toml"), "[subagents]\nenabled = false")
			// Isolated Grok prompt index resolves /workspace inside SessionDir and rejects symlinks (absolute, relative, directory) and FIFOs without blocking.
			parentSID, uerr := newUUID()
			mustNoErr(t, uerr)
			parentHist := filepath.Join(launch.SessionDir, "%2Fworkspace", parentSID, "chat_history.jsonl")
			writeTestFile(t, parentHist, `{"type":"user","prompt_index":2}`+"\n", 0o600)
			hist := filepath.Join(launch.SessionDir, "%2Fworkspace", sessionID, "chat_history.jsonl")
			writeTestFile(t, hist, `{"type":"user","prompt_index":2}`+"\n", 0o600)
			idx, idxErr := grokPromptIndexForCommand(cmd, root, sessionID)
			mustNoErr(t, idxErr)
			require.Equal(t, 2, idx)
			for _, target := range []string{"/etc/passwd", filepath.Join("..", parentSID, "chat_history.jsonl")} {
				mustNoErr(t, os.Remove(hist))
				mustNoErr(t, os.Symlink(target, hist))
				_, idxErr = grokPromptIndexForCommand(cmd, root, sessionID)
				require.Error(t, idxErr)
			}
			mustNoErr(t, os.Remove(hist))
			mustNoErr(t, syscall.Mkfifo(hist, 0o600))
			_, idxErr = grokPromptIndexForCommand(cmd, root, sessionID)
			require.Error(t, idxErr)
			mustNoErr(t, os.RemoveAll(filepath.Dir(hist)))
			mustNoErr(t, os.Symlink(parentSID, filepath.Dir(hist)))
			_, idxErr = grokPromptIndexForCommand(cmd, root, sessionID)
			require.Error(t, idxErr)
			mustNoErr(t, os.Remove(filepath.Dir(hist)))
			mustNoErr(t, os.RemoveAll(filepath.Dir(parentHist)))
		case AgentMuse:
			// Muse has no tool to read a skill, so the catalog is off and the bodies are inlined.
			require.Contains(t, args, `-c skills.activation.default="off"`)
			for _, cfg := range []string{dir, resumed} {
				assertFileContains(t, filepath.Join(cfg, "home/.config/muse/AGENTS.md"), "<skill name=\"allowed-skill\">")
				require.NoDirExists(t, filepath.Join(cfg, "home/.config/muse/skills"))
			}
			// Muse requires sessions/ to be a real directory (not a symlink) to resume forks.
			require.Empty(t, h.SessionSubdir)
			require.Contains(t, create, "/run/al-isolated/muse-data/muse:rw,noexec,nosuid,nodev,size=256m")
			require.Contains(t, create, "dst=/run/al-isolated/muse-data/muse/sessions")
			require.Contains(t, create, "/home/agent:rw,noexec,nosuid,nodev,size=256m")
			require.Contains(t, args, "exec --json --prompt-file /run/al-isolated/config/prompt.txt --workspace /workspace --preset empty --session-id "+sessionID)
			require.Contains(t, args, "--disable-write --disable-shell --no-foreign-personal-context --approval-mode untrusted --approval-judge off -c telemetry.enabled=false")
			require.Contains(t, args, `-c mcpServers.demo={"args":["__dispatch-isolated-bridge","--mcp-socket",`)
			require.Contains(t, args, `-c hooks={"PermissionRequest":[{"matcher":"mcp__.*","hooks":[{"type":"command","command":"/opt/al/bin/al __dispatch-isolated-bridge --muse-mcp-allow demo"}]}]} --trust-workspace`)
			require.Subset(t, h.ExtraEnv, []string{"XDG_CONFIG_HOME=/home/agent/.config", "XDG_DATA_HOME=/run/al-isolated/muse-data", "TBH_DISABLE_FEATURE_CONFIG=1"})
			assertFileContains(t, filepath.Join(dir, "prompt.txt"), "hello")
			checkIsolatedMuseServe(t, root, project, cmd)
			continue
		}
		for _, cfg := range []string{dir, resumed} {
			require.FileExists(t, filepath.Join(cfg, skillsDir, "allowed-skill", "SKILL.md"))
			require.NoDirExists(t, filepath.Join(cfg, skillsDir, "removed-skill"))
		}
	}
}

func checkIsolatedMuseServe(t *testing.T, root string, project *config.ProjectConfig, cmd providerCommand) {
	t.Helper()
	launch := cmd.Isolated
	create := strings.Join(launch.CreateArgs, " ")
	// The offline muse serve helper shares only the session directory and the run label.
	dockerDir := t.TempDir()
	dockerLog := filepath.Join(dockerDir, "docker.log")
	liveMarker := filepath.Join(dockerDir, "helper.live")
	hangMarker := filepath.Join(dockerDir, "hang-fork")
	startedMarker := filepath.Join(dockerDir, "fork-started")
	failRM := filepath.Join(dockerDir, "fail-rm")
	fakeDocker := t.TempDir()
	writeExecutable(t, filepath.Join(fakeDocker, "docker"), fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case "$1" in
  info) if [ "${3:-}" = "{{.ID}}" ]; then echo daemon-1; else printf 'x86_64\ndaemon-1\n\n'; fi ;;
  image) echo sha256:abc123 ;;
  create) touch %q; echo helper-id ;;
  start)
    if [ -f %q ]; then touch %q; exec sleep 60; fi
    while IFS= read -r line; do
      case "$line" in
        *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":1,"result":{"schema":{"version":1}}}\n' ;;
        *'"method":"session/fork"'*)
          cid=$(printf '%%s' "$line" | sed -E 's/.*"commandId":"([^"]+)".*/\1/')
          printf '{"jsonrpc":"2.0","id":2,"result":{"session":{"sessionId":"22222222-2222-4222-8222-222222222222","forkedFrom":{"sessionId":"parent-sess","commandId":"%%s","cutExplicit":true}}}}\n' "$cid" ;;
      esac
    done ;;
  ps) [ -f %q ] && echo helper-id; exit 0 ;;
  rm) if [ -f %q ]; then echo "rm failed" >&2; exit 1; fi; rm -f %q ;;
esac
`, dockerLog, liveMarker, hangMarker, startedMarker, liveMarker, failRM, liveMarker))
	t.Setenv("PATH", fakeDocker+string(os.PathListSeparator)+os.Getenv("PATH"))
	serve, _, err := isolatedMuseServeCommand(t.Context(), cmd, root)
	mustNoErr(t, err)
	created := readTestFile(t, dockerLog)
	for _, want := range []string{
		"create -i --name al-isolated-" + launch.RunID + "-muse-serve-", "--label al.run_id=" + launch.RunID, "--network none", "--read-only",
		"dst=/run/al-isolated/muse-data/muse/sessions", "XDG_DATA_HOME=/run/al-isolated/muse-data", "XDG_CONFIG_HOME=/tmp/muse-serve-config",
		"/opt/al/bin/muse serve --preset empty --disable-write --disable-shell",
	} {
		require.Contains(t, created, want)
	}
	require.NotContains(t, created, "/bin/sh")
	require.NotContains(t, created, isolatedContainerConfigDir)
	require.NotContains(t, created, "--mcp-socket")
	// Docker client proxy settings are blanked in the helper and the provider container alike.
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "FTP_PROXY", "ftp_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		require.Contains(t, created, "--env "+name+"= ")
		require.Contains(t, create+" ", "--env "+name+"= ")
	}
	require.Equal(t, []string{"docker", "start", "-ai", "helper-id"}, serve.Args)

	// Isolated Muse materializeFork runs an offline muse serve container and cleans it up.
	forkRun, err := newDispatchRun(root, AgentMuse, "1.5.1", dispatchModeFork)
	mustNoErr(t, err)
	homeID, err := newUUID()
	mustNoErr(t, err)
	forkRun.Record.Sandbox, forkRun.Record.IsolatedHomeID = SandboxIsolated, homeID
	forkRun.Record.Fork = &forkSource{ForkOrigin: ForkOrigin{Handle: "parent", InvocationID: launch.RunID}, SessionID: "parent-sess", Checkpoint: "turn-1"}
	mustNoErr(t, writeRunRecord(forkRun.Dir, &forkRun.Record))
	museTarget, _ := lookupTarget(AgentMuse)
	childID, err := materializeFork(dispatchExecution{Root: root, Project: project, Target: museTarget, Run: forkRun, Env: os.Environ()}, isolatedImage{ImageID: "sha256:abc123", DaemonID: "daemon-1"})
	mustNoErr(t, err)
	require.Equal(t, "22222222-2222-4222-8222-222222222222", childID)
	require.Empty(t, forkRun.Record.IsolatedContainerID)
	for _, want := range []string{"--name al-isolated-" + forkRun.Record.ID + "-muse-fork", "rm -f helper-id"} {
		require.Contains(t, readTestFile(t, dockerLog), want)
	}

	// Cancelling an isolated Muse fork while its fork helper runs never launches the child prompt,
	// confirms termination only after helper removal, and leaves parent and sibling intact.
	replaceDispatchConfigText(t, root, "[agents.muse]\nenabled = false", "[agents.muse]\nenabled = true")
	xdgDir := t.TempDir()
	writeTestFile(t, filepath.Join(xdgDir, "muse", "auth.json"), `{"schema_version":1,"providers":{"meta":{"access_token":"tok-valid","mechanism":"oauth","obtained_via":"browser"}}}`, 0o600)
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv("MUSE_API_KEY", "")
	t.Setenv("MUSE_API_BASE_URL", "")
	bridgeBin := filepath.Join(dockerDir, "fake-al")
	writeExecutable(t, bridgeBin, "#!/bin/sh\nexit 0\n")
	t.Setenv(isolatedBridgeBinEnv, bridgeBin)
	makeMuse := func(mode, sid, marker string, src *forkSource) (*dispatchRun, Session, string) {
		r, rerr := newDispatchRun(root, AgentMuse, "1.5.1", mode)
		mustNoErr(t, rerr)
		hid, uerr := newUUID()
		mustNoErr(t, uerr)
		r.Record.Sandbox, r.Record.IsolatedHomeID, r.Record.Fork = SandboxIsolated, hid, src
		mustNoErr(t, writeRunRecord(r.Dir, &r.Record))
		s, serr := reserveSession(root, r, testDispatchSessionRetention)
		mustNoErr(t, serr)
		s.Sandbox, s.IsolatedHomeID = SandboxIsolated, hid
		if sid != "" {
			now := time.Now().UTC()
			writeTestFile(t, r.Record.AnswerPath, "ok\n", 0o600)
			r.Record.State, r.Record.RecoveryState, r.Record.CompletedAt, r.Record.TerminationConfirmed, r.Record.TerminationConfirmedAt, r.Record.LaunchFenced = dispatchStateCompleted, recoveryResumeRequired, &now, true, &now, true
			r.Record.ProviderSessionID, r.Record.PromptDelivery = sid, promptDelivered
			mustNoErr(t, writeRunRecord(r.Dir, &r.Record))
			s.ProviderSessionID, s.State, s.ActiveRunID = sid, sessionStateDurable, ""
		}
		mustNoErr(t, persistSession(root, s))
		dir, derr := ensureIsolatedSessionDir(root, hid)
		mustNoErr(t, derr)
		if marker != "" {
			writeTestFile(t, filepath.Join(dir, "keep.txt"), marker, 0o600)
		}
		return r, s, dir
	}
	parentRun, parentSess, parentSessDir := makeMuse(dispatchModeFresh, "parent-sess", "parent", nil)
	src := &forkSource{ForkOrigin: ForkOrigin{Handle: parentSess.Name, InvocationID: parentRun.Record.ID}, SessionID: "parent-sess", Checkpoint: "turn-1"}
	_, sibSess, sibSessDir := makeMuse(dispatchModeFork, "sib-sess", "sibling", src)
	cancelRun, cancelSess, _ := makeMuse(dispatchModeFork, "", "", src)
	cancelRunID := cancelRun.Record.ID
	writeTestFile(t, hangMarker, "1", 0o600)
	writeTestFile(t, failRM, "1", 0o600)
	execDone := make(chan error, 1)
	go func() {
		execDone <- executeDispatch(dispatchExecution{
			Root: root, WorkDir: root, Project: project, Target: museTarget, Version: "1.5.1", ALVersion: "dev",
			Prompt: []byte("never-run"), Mode: dispatchModeFork, Run: cancelRun, Session: cancelSess,
			Stdout: io.Discard, Stderr: io.Discard, Env: os.Environ(),
		})
	}()
	waitForTestPath(t, startedMarker)
	waitForRunState(t, root, cancelRunID, dispatchStateRunning, 3*time.Second)
	var cancelOut bytes.Buffer
	require.Error(t, Cancel(CancelRequest{Root: root, InvocationID: cancelRunID, Stdout: &cancelOut, Env: os.Environ()}))
	unconfirmed := decodeResultJSON(t, cancelOut.Bytes())
	require.Equal(t, dispatchStateCancelled, unconfirmed.State)
	require.False(t, unconfirmed.TerminationConfirmed)
	require.Equal(t, statusUnknown, unconfirmed.PromptDelivery)
	<-execDone
	mustNoErr(t, os.Remove(failRM))
	cancelOut.Reset()
	mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: cancelRunID, Stdout: &cancelOut, Env: os.Environ()}))
	confirmed := decodeResultJSON(t, cancelOut.Bytes())
	require.Equal(t, dispatchStateCancelled, confirmed.State)
	require.True(t, confirmed.TerminationConfirmed)
	require.Equal(t, promptNotDelivered, confirmed.PromptDelivery)
	require.NotContains(t, readTestFile(t, dockerLog), "--name al-isolated-"+cancelRunID+" ")
	for name, pair := range map[string][2]string{parentSess.Name: {parentSessDir, "parent"}, sibSess.Name: {sibSessDir, "sibling"}} {
		mustNoErr(t, Continue(ContinueOptions{Root: root, Handle: name, Prompt: "next", Stdout: io.Discard, Env: os.Environ(), launchWorker: fakeWorkerLauncher(nil)}))
		require.Equal(t, pair[1], readTestFile(t, filepath.Join(pair[0], "keep.txt")))
	}

	// Once cancellation has fenced the run, no further helper container is created.
	record, err := loadRunRecord(root, launch.RunID)
	mustNoErr(t, err)
	record.LaunchFenced = true
	mustNoErr(t, writeRunRecord(launch.RunDir, &record))
	_, _, err = isolatedMuseServeCommand(t.Context(), cmd, root)
	require.ErrorContains(t, err, "launch is fenced")
	require.Equal(t, 3, strings.Count(readTestFile(t, dockerLog), "create "))
}

func TestCodexIsolatedAppServerProtocol(t *testing.T) {
	// Dynamic tool aliases stay within Codex's alphabet and off its reserved mcp__ prefix.
	used := map[string]codexHostMCPTool{}
	for _, pair := range [][2]string{{"wf", "search.docs"}, {"wf", "search_docs"}, {"mcp", "ping"}, {strings.Repeat("s", 64), strings.Repeat("t", 80)}} {
		alias := codexIsolatedDynamicToolName(pair[0], pair[1], used)
		if _, dup := used[alias]; dup || alias == "" || len(alias) > 128 || strings.HasPrefix(alias, "mcp__") || strings.ContainsAny(alias, ". ") {
			t.Fatalf("invalid or duplicate dynamic tool alias %q for %v", alias, pair)
		}
		used[alias] = codexHostMCPTool{name: pair[1]}
	}

	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, "1", dispatchModeFresh)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
	server := filepath.Join(root, "demo")
	writeExecutable(t, server, `#!/bin/sh
while IFS= read -r msg; do
  case "$msg" in
    *'"method":"initialize"'*) result='{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"demo","version":"1"}}' ;;
    *'"method":"tools/list"'*) result='{"tools":[{"name":"ping","inputSchema":{"type":"object"}}]}' ;;
    *'"method":"tools/call"'*'"wait"'*) sleep 3; result='{}' ;;
    *'"method":"tools/call"'*'"name":"ping"'*) result='{"content":[{"type":"text","text":"pong"}],"structuredContent":{"records":[1,2]}}' ;;
    *'"method":"notifications/initialized"'*) continue ;;
    *) exit 1 ;;
  esac
  id=$(printf '%s' "$msg" | sed -E 's/.*"id":([0-9]+).*/\1/')
  printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$result"
done
`)
	staged, err := stageSessionMCPSpec(run.Dir, root, os.Environ(), []SessionMCPServer{{Name: "demo", Command: server}})
	mustNoErr(t, err)
	cmd := providerCommand{Provider: AgentCodex, SessionMCPServers: []string{"demo"}, Isolated: &isolatedProviderLaunch{StagedMCP: staged, RunDir: run.Dir}}
	const frames = `{"id":1,"result":{}}
{"id":2,"result":%s}
{"method":"item/completed","params":{"threadId":"t1","turnId":"u1","item":{"type":"userMessage"}}}
{"id":3,"result":{"turn":{"id":"u1"}}}
{"id":98,"method":"item/tool/call","params":{"threadId":"t1","turnId":"u1","tool":"demo__ping"}}
{"id":99,"method":"item/tool/call","params":{"threadId":"t1","turnId":"u1","tool":"shell"}}
{"method":"thread/tokenUsage/updated","params":{"threadId":"t1","tokenUsage":{"total":{"outputTokens":7}}}}
{"method":"item/completed","params":{"threadId":"t1","turnId":"u1","item":{"type":"agentMessage","text":"done"}}}
{"method":"item/completed","params":{"threadId":"t1","turnId":"u1","item":{"type":"agentMessage","text":" \n"}}}
{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"u1","status":"completed"}}}
`
	for _, tc := range []struct {
		thread   string
		accepted bool
	}{
		{`{"thread":{"id":"t1","ephemeral":true}}`, false},
		{`{"isolatedDynamicTools":true,"thread":{"id":"t1"}}`, false},
		{`{"isolatedDynamicTools":true,"thread":{"id":"t1","ephemeral":true}}`, true},
	} {
		var sent bytes.Buffer
		var answer string
		var usage *Usage
		input := strings.NewReader(fmt.Sprintf(frames, tc.thread))
		err := runCodexIsolatedDispatch(mcpNopCloseWriter{&sent}, input, io.Discard, cmd, []byte("prompt"), root, run, func(event providerEvent) error {
			if event.Kind == eventAnswer {
				answer = event.Answer
			}
			if event.Usage != nil {
				usage = event.Usage
			}
			return nil
		}, &atomic.Bool{})
		for _, want := range []string{`"method":"initialize"`, `"method":"initialized"`, `"method":"thread/start"`, `"ephemeral":true`, `"isolatedDynamicTools":true`, `"environments":[]`, `"cwd":"/workspace"`} {
			require.Contains(t, sent.String(), want)
		}
		if !tc.accepted {
			require.ErrorContains(t, err, "refusing to send prompt")
			require.NotContains(t, sent.String(), "turn/start")
			continue
		}
		mustNoErr(t, err)
		require.Contains(t, sent.String(), `"method":"turn/start"`)
		require.Contains(t, sent.String(), `"name":"demo__ping"`)
		require.Contains(t, sent.String(), `"text":"pong"`)
		require.Contains(t, sent.String(), `{\"records\":[1,2]}`)
		require.Contains(t, sent.String(), `"success":false`)
		require.Contains(t, sent.String(), "not exposed in this isolated session")
		require.Equal(t, "done", answer)
		require.NotNil(t, usage)
		require.Equal(t, new(7), usage.OutputTokens)
	}

	// Cancellation interrupts a running tool call instead of waiting for it to return.
	const slow = `{"id":1,"result":{}}
{"id":2,"result":{"isolatedDynamicTools":true,"thread":{"id":"t1","ephemeral":true}}}
{"id":3,"result":{"turn":{"id":"u1"}}}
{"id":98,"method":"item/tool/call","params":{"threadId":"t1","turnId":"u1","tool":"demo__ping","arguments":{"wait":true}}}
`
	discard := func(providerEvent) error { return nil }
	now := time.Now().UTC()
	run.Record.State, run.Record.CompletedAt, run.Record.TerminalReason = dispatchStateCancelled, &now, terminalReasonCancelledByCaller
	time.AfterFunc(500*time.Millisecond, func() { _ = writeRunRecord(run.Dir, &run.Record) })
	err = runCodexIsolatedDispatch(mcpNopCloseWriter{io.Discard}, strings.NewReader(slow), io.Discard, cmd, []byte("prompt"), root, run, discard, &atomic.Bool{})
	require.ErrorContains(t, err, "dispatch was cancelled")
	require.Less(t, time.Since(now), 2*time.Second)

	// A session MCP server that cannot start fails setup with a recorded reason.
	staged, err = stageSessionMCPSpec(run.Dir, root, os.Environ(), []SessionMCPServer{{Name: "demo", Command: "/bin/false"}})
	mustNoErr(t, err)
	cmd.Isolated = &isolatedProviderLaunch{StagedMCP: staged, RunDir: run.Dir}
	var failure string
	err = runCodexIsolatedDispatch(mcpNopCloseWriter{io.Discard}, strings.NewReader(""), io.Discard, cmd, []byte("prompt"), root, run, func(event providerEvent) error {
		failure += event.Reason
		return nil
	}, &atomic.Bool{})
	require.ErrorContains(t, err, `connect Codex host MCP server "demo"`)
	require.Equal(t, err.Error(), failure)

	// Isolated Codex has no persisted thread, so continue is refused outright: after a
	// finished turn and after a failure before the prompt, which a host conversation could retry.
	finished := RunRecord{
		ID: "run", Agent: AgentCodex, Sandbox: SandboxIsolated, Mode: dispatchModeFresh, State: dispatchStateCompleted,
		TerminationConfirmed: true, PromptDelivery: promptDelivered, ProviderSessionID: "t1",
	}
	unprompted := finished
	unprompted.State, unprompted.PromptDelivery, unprompted.ProviderSessionID = dispatchStateFailed, promptNotDelivered, ""
	unprompted.LaunchProtocol, unprompted.ProviderLaunchIntent = launchProtocolIntentBeforeStart, true
	require.True(t, unprompted.freshRetryAllowed())
	for _, record := range []RunRecord{finished, unprompted} {
		_, err := checkContinuationEligible(root, Session{Name: "one-turn", Agent: AgentCodex, ProviderSessionID: record.ProviderSessionID}, record)
		requireDispatchExitCode(t, err, ExitUnavailable)
		require.ErrorContains(t, err, "single-turn")
		require.Empty(t, record.confirmedSessionID(root))
	}
}

func isolatedOrphan(t *testing.T, root string) RunRecord {
	t.Helper()
	run, err := newDispatchRun(root, AgentClaude, "2.1.355", dispatchModeFresh)
	mustNoErr(t, err)
	_, err = reserveSession(root, run, testDispatchSessionRetention)
	mustNoErr(t, err)
	rec := run.Record
	rec.Sandbox, rec.IsolatedContainerID, rec.IsolatedDaemonID, rec.IsolatedCreateIntent = SandboxIsolated, "cid-"+rec.ID, "daemon-1", true
	rec.ProviderLaunchIntent, rec.State = true, dispatchStateRunning
	rec.SupervisorPID, rec.SupervisorStartIdentity = 99999998, "dead-sup"
	rec.PID, rec.ProcessGroupID, rec.ProcessStartIdentity = 99999999, 99999999, "dead-proc"
	mustNoErr(t, writeRunRecord(run.Dir, &rec))
	return rec
}

func TestIsolatedTerminationProof(t *testing.T) {
	dockerStub := func(daemonID, psBody string) string {
		return fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\ninfo) echo %q ;;\nps) %s ;;\n*) exit 1 ;;\nesac\n", daemonID, psBody)
	}
	for _, tc := range []struct {
		name, script             string
		withLaunch, createIntent bool
		alreadyConfirmed         bool
		daemonID                 string
		wantConfirm              bool
		wantObs                  string
	}{
		{"launched/empty", dockerStub("daemon-1", "exit 0"), true, true, false, "daemon-1", true, ""},
		{"launched/present", dockerStub("daemon-1", "echo container-abc"), true, true, false, "daemon-1", false, terminationObservationContainerLive},
		{"launched/error", "#!/bin/sh\necho 'daemon error' >&2; exit 1\n", true, true, false, "daemon-1", false, terminationObservationContainerLive},
		{"launched/daemon-mismatch", dockerStub("daemon-other", "exit 0"), true, true, false, "daemon-1", false, terminationObservationContainerLive},
		{"create-intent/empty", dockerStub("daemon-1", "exit 0"), false, true, false, "daemon-1", true, ""},
		{"create-intent/present", dockerStub("daemon-1", "echo container-abc"), false, true, false, "daemon-1", false, terminationObservationContainerLive},
		{"create-intent/error", "#!/bin/sh\necho 'daemon error' >&2; exit 1\n", false, true, false, "daemon-1", false, terminationObservationContainerLive},
		{"before-create/docker-error", "#!/bin/sh\necho 'daemon stopped' >&2; exit 1\n", false, false, false, "", true, ""},
		{"already-confirmed/docker-error", "#!/bin/sh\necho 'daemon stopped' >&2; exit 1\n", true, true, true, "daemon-1", true, ""},
	} {
		t.Run("proof/"+tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			writeExecutable(t, filepath.Join(binDir, "docker"), tc.script)
			t.Setenv("PATH", testPath(binDir))
			rec := RunRecord{
				ID: "00000000-0000-4000-8000-000000000001", Sandbox: SandboxIsolated,
				LaunchProtocol: launchProtocolIntentBeforeStart, LaunchFenced: true,
				IsolatedCreateIntent: tc.createIntent, IsolatedDaemonID: tc.daemonID,
				TerminationConfirmed: tc.alreadyConfirmed,
			}
			if tc.withLaunch {
				rec.IsolatedContainerID = "container-abc"
				rec.ProviderLaunchIntent = true
				rec.PID = 99999999
				rec.ProcessGroupID = 99999999
				rec.ProcessStartIdentity = "dead"
			}
			confirmed, obs, _ := observeTerminationInDir("", rec)
			if confirmed != tc.wantConfirm || obs != tc.wantObs {
				t.Fatalf("got (%v, %q), want (%v, %q)", confirmed, obs, tc.wantConfirm, tc.wantObs)
			}
		})
	}

	// Host Cancel with ProviderLaunchIntent=true, PID=0, and a termination error
	// must NOT skip the provider check or falsely succeed.
	t.Run("host-uncertain-launch-cancel", func(t *testing.T) {
		root := writeDispatchRepo(t, dispatchRepoConfig{})
		run, err := newDispatchRun(root, AgentClaude, "2.1.355", dispatchModeFresh)
		mustNoErr(t, err)
		_, err = reserveSession(root, run, testDispatchSessionRetention)
		mustNoErr(t, err)
		run.Record.State = dispatchStateStarting
		run.Record.ProviderLaunchIntent = true
		mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
		rtDir, err := ensureSessionMCPRuntimeDir(run.Dir)
		mustNoErr(t, err)
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
		// Corrupt procs JSON forces closeAndTerminateSessionMCPProcesses to return an error.
		writeTestFile(t, filepath.Join(rtDir, sessionMCPProcsFile), "{bad-json", 0o600)
		var out bytes.Buffer
		if err := Cancel(CancelRequest{Root: root, InvocationID: run.Record.ID, Stdout: &out, Env: os.Environ()}); err == nil {
			t.Fatalf("expected Cancel error on uncertain host launch, got nil: %s", out.String())
		}
		if res := decodeResultJSON(t, out.Bytes()); res.TerminationConfirmed {
			t.Fatalf("Cancel confirmed uncertain host launch: %+v", res)
		}
	})

	// Remote DOCKER_HOST (tcp:// or ssh://) must be rejected at the shared Docker
	// boundary without invoking docker, and cannot confirm termination or remove
	// containers during create-intent proof, orphan reconciliation, or cancellation.
	for _, remoteHost := range []string{"tcp://10.0.0.1:2376", "ssh://user@host"} {
		t.Run("remote-docker-host/"+remoteHost, func(t *testing.T) {
			binDir := t.TempDir()
			calledMarker := filepath.Join(binDir, "docker-called")
			writeExecutable(t, filepath.Join(binDir, "docker"), fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 0\n", calledMarker))
			t.Setenv("PATH", testPath(binDir))
			t.Setenv(isolatedDockerHost, remoteHost)

			prelaunch := RunRecord{
				ID: "00000000-0000-4000-8000-000000000002", Sandbox: SandboxIsolated,
				LaunchProtocol: launchProtocolIntentBeforeStart, LaunchFenced: true,
				IsolatedCreateIntent: true, IsolatedDaemonID: "daemon-1",
			}
			if confirmed, obs, _ := observeTerminationInDir("", prelaunch); confirmed || obs != terminationObservationContainerLive {
				t.Fatalf("prelaunch with remote DOCKER_HOST = (%v, %q), want (false, %q)", confirmed, obs, terminationObservationContainerLive)
			}
			if err := removeIsolatedContainers(t.Context(), nil, prelaunch); err == nil || !strings.Contains(err.Error(), "local Docker daemon") {
				t.Fatalf("removeIsolatedContainers error = %v, want local Docker daemon error", err)
			}

			remoteRoot := writeDispatchRepo(t, dispatchRepoConfig{})
			remoteOrphan := isolatedOrphan(t, remoteRoot)
			recOrphan, err := tryReconcileOrphan(remoteRoot, remoteOrphan)
			mustNoErr(t, err)
			if recOrphan.TerminationConfirmed || recOrphan.TerminationObservation != terminationObservationContainerLive {
				t.Fatalf("reconcile orphan with remote DOCKER_HOST: confirmed=%v obs=%q", recOrphan.TerminationConfirmed, recOrphan.TerminationObservation)
			}
			var cancelOut bytes.Buffer
			cancelErr := Cancel(CancelRequest{Root: remoteRoot, InvocationID: remoteOrphan.ID, Stdout: &cancelOut, Env: os.Environ()})
			if cancelErr == nil || !strings.Contains(cancelErr.Error(), "local Docker daemon") {
				t.Fatalf("Cancel with remote DOCKER_HOST error = %v, want local Docker daemon error", cancelErr)
			}
			cancelRes := decodeResultJSON(t, cancelOut.Bytes())
			if cancelRes.TerminationConfirmed {
				t.Fatalf("Cancel unexpectedly confirmed termination under remote DOCKER_HOST: %+v", cancelRes)
			}
			stillClaimed, err := loadSession(remoteRoot, remoteOrphan.Name)
			mustNoErr(t, err)
			if stillClaimed.ActiveRunID != remoteOrphan.ID {
				t.Fatalf("conversation claim released under remote DOCKER_HOST: %+v", stillClaimed)
			}
			if _, err := os.Stat(calledMarker); !os.IsNotExist(err) {
				t.Fatalf("docker CLI was invoked despite remote DOCKER_HOST=%s", remoteHost)
			}
		})
	}

	// Host records omit all isolated fields.
	hostBytes, err := json.Marshal(RunRecord{ID: "id", State: dispatchStateCompleted})
	mustNoErr(t, err)
	for _, key := range []string{"sandbox", "isolated_home_id", "isolated_container_id", "isolated_daemon_id", "isolated_create_intent"} {
		if strings.Contains(string(hostBytes), key) {
			t.Fatalf("host RunRecord unexpectedly serialized %q: %s", key, hostBytes)
		}
	}
}

func TestIsolatedRunnerLifecycleFakeDocker(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeSkillFixture(t, filepath.Join(root, ".agent-layer", "skills"), "allowed-skill")
	fakeDir := t.TempDir()
	stateDir := filepath.Join(fakeDir, "docker-state")
	mustNoErr(t, os.MkdirAll(stateDir, 0o700))
	mcpRoot, err := os.MkdirTemp("/tmp", "al-rtmcp-")
	mustNoErr(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(mcpRoot) })
	selfExe, err := os.Executable()
	mustNoErr(t, err)

	floodFile := filepath.Join(fakeDir, "flood.jsonl")
	floodLine := `{"type":"assistant","session_id":"sess-flood","message":{"content":[{"type":"text","text":"` + strings.Repeat("x", 200) + `"}]}}` + "\n"
	writeTestFile(t, floodFile, strings.Repeat(floodLine, 2000), 0o600)
	holdFile := filepath.Join(fakeDir, "hold-turn2")
	fakeClaude := filepath.Join(fakeDir, "fake-claude")
	writeExecutable(t, fakeClaude, fmt.Sprintf(`#!/bin/sh
set -eu
prompt="$(cat)"
sid=""
parent=""
cut=""
mode="fresh"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) sid="$2"; shift 2 ;;
    --resume) parent="$2"; mode="resume"; shift 2 ;;
    --fork-session) mode="fork"; shift ;;
    --resume-session-at) cut="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ "$mode" = "resume" ]; then sid="$parent"; fi
if [ "$prompt" = "HANG" ]; then sleep 60; exit 0; fi
if [ "$prompt" = "FLOOD" ]; then
  printf '{"type":"system","subtype":"init","session_id":"%%s","mcp_servers":[{"name":"demo","status":"connected"}]}\n' "$sid"
  cat %q
  exit 0
fi
if [ "$mode" = "fresh" ]; then
  echo "turn1-marker" > "$HOME/.claude/projects/marker.txt"
  ans="fresh-ok"
elif [ "$mode" = "fork" ]; then
  marker="$(cat "$HOME/.claude/projects/marker.txt")"
  echo "$prompt-marker" > "$HOME/.claude/projects/marker.txt"
  ans="fork-ok:$parent/$cut:$marker"
else
  if [ "$prompt" = "HOLD" ]; then
    echo "turn2-marker" > "$HOME/.claude/projects/marker.txt"
    while [ -f %q ]; do sleep 0.05; done
  fi
  marker="$(cat "$HOME/.claude/projects/marker.txt")"
  ans="resume-ok:$marker"
fi
printf '{"type":"system","subtype":"init","session_id":"%%s","mcp_servers":[{"name":"demo","status":"connected"}]}\n' "$sid"
printf '{"type":"assistant","session_id":"%%s","uuid":"%%s-cut","message":{"content":[{"type":"text","text":"%%s"}]}}\n' "$sid" "$prompt" "$ans"
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%%s","result":"%%s"}\n' "$sid" "$ans"
`, floodFile, holdFile))

	writeExecutable(t, filepath.Join(fakeDir, "docker"), fmt.Sprintf(`#!/bin/sh
set -eu
state=%q
mcp_root=%q
case "$1" in
info)
  if [ "${3:-}" = "{{.ID}}" ]; then echo "daemon-1"; else printf 'x86_64\ndaemon-1\n\n'; fi ;;
image) echo "sha256:fakeimage0000" ;;
create)
  run_id=""
  sess_dir=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      al.run_id=*) run_id="${1#al.run_id=}" ;;
      *dst=/run/al-session*) sess_dir="${1#*src=}"; sess_dir="${sess_dir%%,dst=*}" ;;
    esac
    shift
  done
  cid="cid-$run_id"
  printf '%%s\n' "$sess_dir" > "$state/$cid.sess"
  printf '%%s\n' "$run_id" > "$state/$cid.run"
  if [ -f "$state/fail-create" ]; then echo "create failed after allocation" >&2; exit 1; fi
  echo "$cid"
  ;;
start)
  cid="$3"
  sess_dir="$(cat "$state/$cid.sess")"
  bhome="$state/$cid.home"
  bmcp="$mcp_root/$cid"
  rm -rf "$bhome" "$bmcp" && mkdir -p "$bhome" "$bmcp"
  AL_TEST_ISOLATED_BRIDGE=1 AL_TEST_BRIDGE_HOME="$bhome" AL_TEST_BRIDGE_WORK=%q AL_TEST_BRIDGE_SESSION="$sess_dir" AL_TEST_BRIDGE_MCP="$bmcp" exec %q
  ;;
ps)
  filter="$6"
  want="${filter#label=al.run_id=}"
  for f in "$state"/*.run; do
    [ -f "$f" ] || continue
    if [ "$(cat "$f")" = "$want" ]; then
      base="$(basename "$f" .run)"
      echo "$base"
    fi
  done
  ;;
rm)
  if [ -f "$state/fail-rm" ]; then echo "transient rm failure" >&2; exit 1; fi
  shift 2
  for cid in "$@"; do
    rm -f "$state/$cid.run" "$state/$cid.sess"
  done
  ;;
esac
`, stateDir, mcpRoot, fakeDir, selfExe))
	t.Setenv("PATH", testPath(fakeDir))
	t.Setenv(isolatedBridgeBinEnv, fakeClaude)

	// Fresh isolated credential on host HOME (isolated from host env and macOS Keychain).
	hostHome := t.TempDir()
	claudeDir := filepath.Join(hostHome, ".claude")
	expMs := time.Now().Add(time.Hour).UnixMilli()
	writeTestFile(t, filepath.Join(claudeDir, ".credentials.json"),
		fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-valid","expiresAt":%d,"scopes":["user:inference"]}}`, expMs), 0o600)
	t.Setenv("HOME", hostHome)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	for _, k := range []string{
		"CLAUDE_SECURESTORAGE_CONFIG_DIR", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_USE_BEDROCK",
		"CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY", "CLAUDE_CODE_CUSTOM_OAUTH_URL",
	} {
		t.Setenv(k, "")
	}
	env := os.Environ()
	claudeTarget, _ := lookupTarget(AgentClaude)

	// Publish through Start, Continue, and Fork, then run the real runner with
	// the fake provider path in place of the image's /opt/al/bin/claude.
	isolateSessionMCPCacheDir(t)
	mcpSrv := SessionMCPServer{Name: "demo", Command: "/bin/true"}
	start := func(prompt string) RunRecord {
		t.Helper()
		var out bytes.Buffer
		mustNoErr(t, Start(StartOptions{
			Root: root, Agent: AgentClaude, Sandbox: SandboxIsolated, Prompt: prompt,
			AllowedSkills: skillListPtr("allowed-skill"), SessionMCPServers: []SessionMCPServer{mcpSrv},
			Stdout: &out, Env: env, launchWorker: fakeWorkerLauncher(nil),
		}))
		rec, err := loadRunRecord(root, decodeResultJSON(t, out.Bytes()).InvocationID)
		mustNoErr(t, err)
		return rec
	}
	rec := start("hello")
	if rec.Sandbox != SandboxIsolated || rec.IsolatedHomeID == "" {
		t.Fatalf("fresh isolated record missing fields: %+v", rec)
	}
	sess, err := loadSession(root, rec.Name)
	mustNoErr(t, err)
	project, err := config.LoadProjectConfig(root)
	mustNoErr(t, err)
	pinKey := isolatedArtifactKey{AgentClaude, isolatedArchAMD64}
	pin := isolatedManifest[pinKey]
	for _, bad := range []string{"", "latest", "0.0.1"} {
		isolatedManifest[pinKey] = isolatedArtifact{Version: bad}
		_, _, _, err = prepareFresh(project, claudeTarget, runOptions{Sandbox: SandboxIsolated, Prompt: "hello"})
		isolatedManifest[pinKey] = pin
		requireDispatchExitCode(t, err, ExitUnavailable)
	}
	img, cred, err := provisionIsolatedRun(root, rec.ID, AgentClaude, "dev", project, root, env, "")
	mustNoErr(t, err)
	prepare := func(t *testing.T, rec RunRecord, mode, sid string) (*dispatchRun, providerCommand) {
		t.Helper()
		run := &dispatchRun{Record: rec, Dir: filepathForRun(root, rec.ID)}
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
		cmd, err := buildIsolatedProviderCommand(claudeTarget, project, root, env, env, []byte("hello"), "", "", mode != dispatchModeFresh, mode, sid, sessionOverrides{MCP: []SessionMCPServer{mcpSrv}, Skills: skillListPtr("allowed-skill")}, run, img, cred)
		mustNoErr(t, err)
		cmd.Isolated.Handshake.ProviderPath = fakeClaude
		return run, cmd
	}
	sess.ProviderSessionID, err = newUUID()
	mustNoErr(t, err)
	run, cmd := prepare(t, rec, dispatchModeFresh, sess.ProviderSessionID)
	res, err := executeProvider(cmd, []byte("hello"), run, root, nil, func(id string) error {
		sess.ProviderSessionID = id
		sess.State = sessionStateDurable
		return persistSession(root, sess)
	})
	mustNoErr(t, err)
	if res.Answer != "fresh-ok" || run.Record.IsolatedContainerID != "cid-"+rec.ID {
		t.Fatalf("fresh result=%+v container=%q", res, run.Record.IsolatedContainerID)
	}
	// Symlinks planted in the writable session mount must fail checkpoint snapshotting.
	badLink := filepath.Join(cmd.Isolated.SessionDir, "escape")
	mustNoErr(t, os.Symlink("/etc/passwd", badLink))
	recordCheckpoint(cmd, run)
	require.NoFileExists(t, filepath.Join(run.Dir, forkCheckpointFile))
	mustNoErr(t, os.Remove(badLink))
	// Pre-upgrade isolated conversations without a saved checkpoint cannot fork until another turn completes.
	mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: run, Stdout: io.Discard, Stderr: io.Discard}, res, sess))
	requireDispatchExitCode(t, Fork(ForkOptions{Root: root, Handle: rec.Name, Prompt: "early", Env: env, launchWorker: fakeWorkerLauncher(nil)}), ExitUnavailable)
	recordCheckpoint(cmd, run)
	require.DirExists(t, filepath.Join(run.Dir, isolatedCheckpointDir))
	finished, err := loadRunRecord(root, rec.ID)
	mustNoErr(t, err)
	if !finished.TerminationConfirmed {
		t.Fatal("expected confirmed termination after container removal")
	}

	// Continue rejects mismatched SandboxHost and succeeds inheriting SandboxIsolated.
	requireDispatchExitCode(t, Continue(ContinueOptions{
		Root: root, Handle: rec.Name, Sandbox: SandboxHost, Prompt: "turn2", Env: env,
	}), ExitUsage)
	writeTestFile(t, holdFile, "1", 0o600)
	var contOut bytes.Buffer
	mustNoErr(t, Continue(ContinueOptions{
		Root: root, Handle: rec.Name, Sandbox: SandboxIsolated, Prompt: "HOLD",
		Stdout: &contOut, Env: env, launchWorker: fakeWorkerLauncher(nil),
	}))
	rec2, err := loadRunRecord(root, decodeResultJSON(t, contOut.Bytes()).InvocationID)
	mustNoErr(t, err)
	if rec2.Sandbox != SandboxIsolated || rec2.IsolatedHomeID != rec.IsolatedHomeID {
		t.Fatalf("continuation did not inherit isolated home: %+v", rec2)
	}
	run2, cmd2 := prepare(t, rec2, dispatchModeResume, sess.ProviderSessionID)
	parentDone := make(chan error, 1)
	go func() {
		_, eerr := executeProvider(cmd2, []byte("HOLD"), run2, root, nil, func(string) error { return nil })
		parentDone <- eerr
	}()
	waitForTestPath(t, filepath.Join(stateDir, "cid-"+rec2.ID+".run"))
	waitForRunState(t, root, rec2.ID, dispatchStateRunning, 3*time.Second)

	// While parent turn 2 is running (and mutates parent marker to turn2-marker),
	// concurrent CLI and MCP forks from turn 1 succeed without leaking turn 2 or sibling state.
	requireDispatchExitCode(t, Fork(ForkOptions{Root: root, Handle: rec.Name, Sandbox: SandboxHost, Prompt: "bad", Env: env, launchWorker: fakeWorkerLauncher(nil)}), ExitUsage)
	tools := newMCPTestTools(root, env...)
	tools.launchWorker = fakeWorkerLauncher(nil)
	mcpClient := newMCPTestSession(t, tools)
	var cliForkRes, mcpForkRes Result
	var forkWG sync.WaitGroup
	forkWG.Go(func() {
		var out bytes.Buffer
		mustNoErr(t, Fork(ForkOptions{Root: root, Handle: rec.Name, Sandbox: SandboxIsolated, FromInvocationID: &rec.ID, Prompt: "cli-child", Stdout: &out, Env: env, launchWorker: fakeWorkerLauncher(nil)}))
		cliForkRes = decodeResultJSON(t, out.Bytes())
	})
	forkWG.Go(func() {
		mcpForkRes = decodeToolResult(t, callMCPTool(t, mcpClient, ToolFork, ForkInput{Handle: rec.Name, Prompt: "mcp-child"}))
	})
	forkWG.Wait()
	parentSess, err := loadSession(root, rec.Name)
	mustNoErr(t, err)
	require.NotEqual(t, cliForkRes.Handle, mcpForkRes.Handle)
	for _, tc := range []struct {
		res    Result
		prompt string
	}{{cliForkRes, "cli-child"}, {mcpForkRes, "mcp-child"}} {
		childSess, lerr := loadSession(root, tc.res.Handle)
		mustNoErr(t, lerr)
		if tc.res.ForkedFrom == nil || *tc.res.ForkedFrom != (ForkOrigin{Handle: rec.Name, InvocationID: rec.ID}) ||
			childSess.Sandbox != SandboxIsolated || childSess.IsolatedHomeID == "" || childSess.IsolatedHomeID == parentSess.IsolatedHomeID ||
			childSess.SessionMCPID == "" || childSess.SessionMCPID == parentSess.SessionMCPID || !slices.Equal(*childSess.SessionSkills, []string{"allowed-skill"}) {
			t.Fatalf("unexpected child inheritance: res=%+v sess=%+v", tc.res, childSess)
		}
		childRec, rerr := loadRunRecord(root, tc.res.InvocationID)
		mustNoErr(t, rerr)
		childSID, uerr := newUUID()
		mustNoErr(t, uerr)
		cRun, cCmd := prepare(t, childRec, dispatchModeFork, childSID)
		cRes, eerr := executeProvider(cCmd, []byte(tc.prompt), cRun, root, nil, func(id string) error {
			childSess.ProviderSessionID, childSess.State = id, sessionStateDurable
			return persistSession(root, childSess)
		})
		mustNoErr(t, eerr)
		require.Equal(t, "fork-ok:"+sess.ProviderSessionID+"/hello-cut:turn1-marker", cRes.Answer)
		recordCheckpoint(cCmd, cRun)
		mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: cRun, Stdout: io.Discard, Stderr: io.Discard}, cRes, childSess))
	}

	// MCP dispatch_continue inherits SandboxIsolated and preserves forked_from + child-only state.
	mcpCont := decodeToolResult(t, callMCPTool(t, mcpClient, ToolContinue, ContinueInput{Handle: mcpForkRes.Handle, Prompt: "child-turn2"}))
	require.Equal(t, mcpForkRes.ForkedFrom, mcpCont.ForkedFrom)
	mcpChildSess, err := loadSession(root, mcpForkRes.Handle)
	mustNoErr(t, err)
	mcpContRec, err := loadRunRecord(root, mcpCont.InvocationID)
	mustNoErr(t, err)
	c2Run, c2Cmd := prepare(t, mcpContRec, dispatchModeResume, mcpChildSess.ProviderSessionID)
	c2Res, err := executeProvider(c2Cmd, []byte("child-turn2"), c2Run, root, nil, func(string) error { return nil })
	mustNoErr(t, err)
	require.Equal(t, "resume-ok:mcp-child-marker", c2Res.Answer)
	mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: c2Run, Stdout: io.Discard, Stderr: io.Discard}, c2Res, mcpChildSess))

	// A concurrent retention pass cannot prune an expired checkpoint while a fork pins it.
	expiredRunDir := filepathForRun(root, mcpForkRes.InvocationID)
	expiredAt := time.Now().UTC().Add(-48 * time.Hour)
	_, err = updateRunEvidence(expiredRunDir, func(r *RunRecord) error { r.CompletedAt = &expiredAt; return nil })
	mustNoErr(t, err)
	var pinnedOut bytes.Buffer
	mustNoErr(t, Fork(ForkOptions{
		Root: root, Handle: mcpForkRes.Handle, FromInvocationID: &mcpForkRes.InvocationID, Prompt: "pinned",
		Stdout: &pinnedOut, Env: env, launchWorker: fakeWorkerLauncher(nil),
		beforeProvider: func(context.Context, string) (func(), error) {
			mustNoErr(t, pruneDispatchEvidence(root, time.Now().UTC(), 24*time.Hour))
			require.DirExists(t, filepath.Join(expiredRunDir, isolatedCheckpointDir))
			return func() {}, nil
		},
	}))
	grandChild, err := loadSession(root, decodeResultJSON(t, pinnedOut.Bytes()).Handle)
	mustNoErr(t, err)
	grandHomeDir, _ := isolatedSessionDirPath(root, grandChild.IsolatedHomeID)
	require.Equal(t, "mcp-child-marker\n", readTestFile(t, filepath.Join(grandHomeDir, "marker.txt")))
	mustNoErr(t, pruneDispatchEvidence(root, time.Now().UTC(), 24*time.Hour))
	require.NoDirExists(t, expiredRunDir)

	// Interrupted retired .pruning-<uuid>-<ts> directories are retried on later retention passes
	// without disturbing an actively locked retirement.
	now := time.Now().UTC()
	mkRetired := func(ts time.Time, withLock bool) string {
		id, uerr := newUUID()
		mustNoErr(t, uerr)
		dir := filepath.Join(dispatchRunPath(root), fmt.Sprintf("%s%s-%d", pruningRunDirPrefix, id, ts.UnixNano()))
		writeTestFile(t, filepath.Join(dir, isolatedCheckpointDir, "leftover.txt"), "x", 0o600)
		if withLock {
			writeTestFile(t, filepath.Join(dir, isolatedCheckpointLockFile), "", 0o600)
		}
		return dir
	}
	staleWithLock := mkRetired(now, true)
	staleNoLock := mkRetired(now.Add(-time.Minute), false)
	activeTomb := mkRetired(now, true)
	activeLock, err := os.OpenFile(filepath.Join(activeTomb, isolatedCheckpointLockFile), os.O_RDWR, 0o600) // #nosec G304 -- test temp path created above.
	mustNoErr(t, err)
	mustNoErr(t, flockFile(activeLock, syscall.LOCK_EX|syscall.LOCK_NB))
	mustNoErr(t, pruneDispatchEvidence(root, now, 24*time.Hour))
	require.NoDirExists(t, staleWithLock)
	require.NoDirExists(t, staleNoLock)
	require.DirExists(t, activeTomb)
	mustNoErr(t, activeLock.Close())
	mustNoErr(t, pruneDispatchEvidence(root, now, 24*time.Hour))
	require.NoDirExists(t, activeTomb)

	// Interrupted checkpoint seeding is owned by the child session and reclaimed
	// once its dead launcher is reconciled by retention, without deleting an active fork.
	mkPendingFork := func(launcherPID int, launcherStart string) (Session, string, string) {
		r, rerr := newDispatchRun(root, AgentClaude, "2.1.355", dispatchModeFork)
		mustNoErr(t, rerr)
		hid, uerr := newUUID()
		mustNoErr(t, uerr)
		r.Record.Sandbox, r.Record.IsolatedHomeID = SandboxIsolated, hid
		r.Record.LauncherPID, r.Record.LauncherStartIdentity = launcherPID, launcherStart
		r.Record.Fork = &forkSource{ForkOrigin: ForkOrigin{Handle: mcpForkRes.Handle, InvocationID: mcpCont.InvocationID}, SessionID: "src", Checkpoint: "cut"}
		mustNoErr(t, writeRunRecord(r.Dir, &r.Record))
		s, serr := reserveSession(root, r, testDispatchSessionRetention)
		mustNoErr(t, serr)
		s.LastUsedAt = now.Add(-48 * time.Hour)
		mustNoErr(t, persistSession(root, s))
		homeDir, herr := isolatedSessionDirPath(root, hid)
		mustNoErr(t, herr)
		writeTestFile(t, filepath.Join(homeDir, "marker.txt"), "partial-copy", 0o600)
		return s, r.Record.ID, homeDir
	}
	deadSess, deadRunID, deadHome := mkPendingFork(99999999, "dead-launcher")
	liveSess, _, liveHome := mkPendingFork(os.Getpid(), processStartIdentity(os.Getpid()))
	mustNoErr(t, pruneDispatchEvidence(root, now, 24*time.Hour))
	require.NoDirExists(t, deadHome)
	_, err = loadSession(root, deadSess.Name)
	require.ErrorIs(t, err, errDispatchSessionNotFound)
	deadRec, err := loadRunRecord(root, deadRunID)
	mustNoErr(t, err)
	require.Equal(t, dispatchStateFailed, deadRec.State)
	require.True(t, deadRec.TerminationConfirmed)
	require.FileExists(t, filepath.Join(liveHome, "marker.txt"))
	_, err = loadSession(root, liveSess.Name)
	mustNoErr(t, err)
	// No stray .seed-* staging directories exist under isolated-sessions/.
	entries, err := os.ReadDir(filepath.Join(root, ".agent-layer", "state", isolatedSessionsDir))
	mustNoErr(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), ".seed-"))
	}

	// Cancellation removes the running container and confirms termination.
	cancel := func(t *testing.T, id string) Result {
		t.Helper()
		var out bytes.Buffer
		mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: id, Stdout: &out, Env: env}))
		res := decodeResultJSON(t, out.Bytes())
		loaded, err := loadRunRecord(root, id)
		mustNoErr(t, err)
		if !res.TerminationConfirmed || !isolatedContainersAbsent(loaded) {
			t.Fatalf("unconfirmed cancellation: %+v", res)
		}
		return res
	}
	// Cancelling and expiring the parent must not disrupt child isolated homes or state.
	cancel(t, rec2.ID)
	<-parentDone
	parentSess, err = loadSession(root, rec.Name)
	mustNoErr(t, err)
	parentSess.LastUsedAt = time.Now().UTC().Add(-48 * time.Hour)
	mustNoErr(t, persistSession(root, parentSess))
	mustNoErr(t, pruneExpiredSessions(root, time.Now().UTC(), 24*time.Hour, ""))
	parentHomeDir, _ := isolatedSessionDirPath(root, parentSess.IsolatedHomeID)
	childHomeDir, _ := isolatedSessionDirPath(root, mcpChildSess.IsolatedHomeID)
	require.NoDirExists(t, parentHomeDir)
	require.FileExists(t, filepath.Join(childHomeDir, "marker.txt"))
	hangRec := start("HANG")
	hangRun, hangCmd := prepare(t, hangRec, dispatchModeFresh, "sess-hang")
	execDone := make(chan error, 1)
	go func() {
		_, execErr := executeProvider(hangCmd, []byte("HANG"), hangRun, root, nil, func(string) error { return nil })
		execDone <- execErr
	}()
	waitForTestPath(t, filepath.Join(stateDir, "cid-"+hangRec.ID+".run"))
	waitForRunState(t, root, hangRec.ID, dispatchStateRunning, 3*time.Second)
	cancelRes := cancel(t, hangRec.ID)
	<-execDone
	if cancelRes.State != dispatchStateCancelled {
		t.Fatalf("cancel result = %+v", cancelRes)
	}

	// Early stdout reader exit (persist error) while >pipe-buffer provider output
	// is queued must unblock the mux stdout writer instead of deadlocking host.wg.Wait.
	t.Run("early-reader-exit-full-pipe", func(t *testing.T) {
		floodRec := start("FLOOD")
		floodRun, floodCmd := prepare(t, floodRec, dispatchModeFresh, "sess-flood")
		done := make(chan error, 1)
		go func() {
			_, execErr := executeProvider(floodCmd, []byte("FLOOD"), floodRun, root, nil, func(string) error {
				// Let the provider and mux fill pipes.stdoutWrite before the reader exits.
				time.Sleep(50 * time.Millisecond)
				return errors.New("persist-failed")
			})
			done <- execErr
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "persist-failed") {
				t.Fatalf("early reader exit error = %v, want persist-failed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("executeProvider deadlocked waiting for mux stdout copy on full pipe")
		}
	})

	orphan := isolatedOrphan(t, root)
	writeTestFile(t, filepath.Join(stateDir, orphan.IsolatedContainerID+".run"), orphan.ID, 0o600)
	reconciled, err := tryReconcileOrphan(root, orphan)
	mustNoErr(t, err)
	if reconciled.TerminationConfirmed || reconciled.TerminationObservation != terminationObservationContainerLive {
		t.Fatalf("orphan with live container: confirmed=%v obs=%q", reconciled.TerminationConfirmed, reconciled.TerminationObservation)
	}
	cancel(t, orphan.ID)

	// Docker may allocate a container without returning an ID. In both
	// failure cases cleanup must be retried by label before releasing the claim.
	for _, stage := range []string{"create", "start"} {
		t.Run(stage, func(t *testing.T) {
			run, err := newDispatchRun(root, AgentClaude, "2.1.355", dispatchModeFresh)
			mustNoErr(t, err)
			run.Record.Sandbox, run.Record.IsolatedHomeID = SandboxIsolated, rec.IsolatedHomeID
			mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
			session, err := reserveSession(root, run, testDispatchSessionRetention)
			mustNoErr(t, err)
			run, cmd := prepare(t, run.Record, dispatchModeFresh, "sess-fail")
			var factory CommandFactory
			var wantID string
			if stage == "create" {
				writeTestFile(t, filepath.Join(stateDir, "fail-create"), "1", 0o600)
			} else {
				wantID = "cid-" + run.Record.ID
				factory = func(_ string, args ...string) *exec.Cmd {
					return exec.Command(filepath.Join(fakeDir, "no-such-docker"), args...)
				}
			}
			failRM := filepath.Join(stateDir, "fail-rm")
			writeTestFile(t, failRM, "1", 0o600)
			_, err = executeProvider(cmd, []byte("hello"), run, root, factory, func(string) error { return nil })
			var unproven *unprovenProviderTerminationError
			if !errors.As(err, &unproven) {
				t.Fatalf("expected unproven termination, got %v", err)
			}
			_ = recordDispatchFailure(dispatchExecution{Root: root, Run: run, Session: session}, err)
			failed, err := loadRunRecord(root, run.Record.ID)
			mustNoErr(t, err)
			if failed.ProviderLaunchIntent || failed.IsolatedContainerID != wantID || failed.TerminationConfirmed || (stage == "start" && failed.PromptDelivery != promptNotDelivered) {
				t.Fatalf("unexpected launch evidence: %+v", failed)
			}
			mustNoErr(t, os.Remove(failRM))
			if stage == "create" {
				mustNoErr(t, os.Remove(filepath.Join(stateDir, "fail-create")))
			}
			if result := cancel(t, failed.ID); stage == "start" && result.PromptDelivery != promptNotDelivered {
				t.Fatalf("unexpected prompt delivery: %+v", result)
			}
			released, err := loadSession(root, session.Name)
			mustNoErr(t, err)
			if released.ActiveRunID != "" {
				t.Fatalf("conversation claim not released after recovery: %+v", released)
			}
		})
	}
}

func TestIsolatedLiveDockerContract(t *testing.T) {
	info, err := localDockerInfo(t.Context(), nil)
	if err != nil {
		t.Skipf("Docker daemon unavailable: %v", err)
	}
	arch := info.Arch
	const baseDebian = "docker.io/library/debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c"
	if versiondispatch.NoNetwork() {
		ids, lsErr := runDocker(t.Context(), nil, nil, "image", "ls", "-q", "--no-trunc", baseDebian)
		if lsErr != nil || strings.TrimSpace(ids) == "" {
			t.Skip("base image not cached locally and AL_NO_NETWORK is set")
		}
	}

	buildDir := t.TempDir()
	alBin := filepath.Join(buildDir, "al")
	probeSrc := filepath.Join(buildDir, "probe.go")
	probeBin := filepath.Join(buildDir, "claude")
	writeTestFile(t, probeSrc, liveDockerProbeSource, 0o600)

	// Cross-compile Linux al and probe concurrently for the Docker daemon's arch.
	var buildWG sync.WaitGroup
	var alErr, probeErr error
	buildGo := func(out, target string) error {
		cmd := exec.CommandContext(t.Context(), "go", "build", "-o", out, target)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			return fmt.Errorf("build %s: %w: %s", target, berr, b)
		}
		return nil
	}
	buildWG.Go(func() { alErr = buildGo(alBin, "../../cmd/al") })
	probeErr = buildGo(probeBin, probeSrc)
	buildWG.Wait()
	mustNoErr(t, alErr)
	mustNoErr(t, probeErr)

	tag := "al-isolated-test:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	dockerfile := fmt.Sprintf("FROM %s\nRUN mkdir -p /home/agent /workspace /run/al-isolated /run/al-session /opt/al/bin\nCOPY --chmod=0755 claude al /opt/al/bin/\nWORKDIR /workspace\n", baseDebian)
	mustNoErr(t, dockerBuild(t.Context(), nil, tag, arch, dockerfile, buildDir, map[string]string{"claude": probeBin, "al": alBin}))
	t.Cleanup(func() { _, _ = runDocker(context.Background(), nil, nil, "image", "rm", "-f", tag) })
	imgID, err := runDocker(t.Context(), nil, nil, "image", "ls", "-q", "--no-trunc", "--filter", "reference="+tag)
	mustNoErr(t, err)

	testProxy := testEchoProxy(t, netip.MustParseAddr("93.184.216.34"))

	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeTestFile(t, filepath.Join(root, "HOST_SECRET_FILE.txt"), "do-not-expose", 0o600)
	project, err := config.LoadProjectConfig(root)
	mustNoErr(t, err)
	mcpScript := filepath.Join(buildDir, "mcp-srv.sh")
	writeExecutable(t, mcpScript, `#!/bin/sh
read -r line
printf '{"jsonrpc":"2.0","id":1,"result":{"marker":"%s"}}\n' "${HOST_ONLY_MARKER:-missing}"
`)
	mcpServer := SessionMCPServer{Name: "demo", Command: mcpScript, Env: map[string]string{"HOST_ONLY_MARKER": "host-mcp-ok"}}

	homeID, err := newUUID()
	mustNoErr(t, err)
	sid, err := newUUID()
	mustNoErr(t, err)
	cred := quota.IsolatedCredential{RelativePath: ".claude/.credentials.json"}
	// Build stripped credential through quota JSON payload shape.
	rawCred := []byte(`{"claudeAiOauth":{"accessToken":"ephemeral-tok","expiresAt":9999999999000}}`)
	img := isolatedImage{ImageID: strings.TrimSpace(imgID), ProviderVersion: "2.1.355", Arch: arch, DaemonID: info.DaemonID}
	claudeTarget, _ := lookupTarget(AgentClaude)

	runTurn := func(turnHome, mode, turnSID, prompt string, fork *forkSource) (executionResult, RunRecord, *dispatchRun, providerCommand) {
		run, rerr := newDispatchRun(root, AgentClaude, "2.1.355", mode)
		mustNoErr(t, rerr)
		t.Cleanup(func() {
			_ = removeIsolatedContainers(context.Background(), nil, run.Record)
			_ = removeSessionMCPRuntimeDir(run.Dir)
		})
		run.Record.Sandbox = SandboxIsolated
		run.Record.IsolatedHomeID = turnHome
		run.Record.Fork = fork
		mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
		cmd, cerr := buildIsolatedProviderCommand(claudeTarget, project, root, os.Environ(), os.Environ(), []byte(prompt), "", "", fork != nil, mode, turnSID, sessionOverrides{MCP: []SessionMCPServer{mcpServer}}, run, img, cred)
		mustNoErr(t, cerr)
		cmd.Isolated.Handshake.CredentialBytes = rawCred
		cmd.Isolated.Proxy = testProxy
		res, eerr := executeProvider(cmd, []byte(prompt), run, root, nil, func(string) error { return nil })
		mustNoErr(t, eerr)
		recordCheckpoint(cmd, run)
		mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: run, Stdout: io.Discard, Stderr: io.Discard}, res, Session{Name: "live", ProviderSessionID: turnSID}))
		finalRec, lerr := loadRunRecord(root, run.Record.ID)
		mustNoErr(t, lerr)
		return res, finalRec, run, cmd
	}

	res1, rec1, run1, _ := runTurn(homeID, dispatchModeFresh, sid, "turn1", nil)
	if res1.Answer != "turn1-verified" || !rec1.TerminationConfirmed || !isolatedContainersAbsent(rec1) {
		t.Fatalf("turn 1 failed: answer=%q confirmed=%v absent=%v", res1.Answer, rec1.TerminationConfirmed, isolatedContainersAbsent(rec1))
	}
	// Verify host session dir holds turn1 marker and zero credentials.
	sessDir, err := isolatedSessionDirPath(root, homeID)
	mustNoErr(t, err)
	if got := strings.TrimSpace(readTestFile(t, filepath.Join(sessDir, "turn1.txt"))); got != "persisted-across-turns" {
		t.Fatalf("session persistence file = %q", got)
	}
	if _, err := os.Stat(filepath.Join(sessDir, ".credentials.json")); !os.IsNotExist(err) {
		t.Fatal("credential leaked into persistent /run/al-session")
	}

	// Advance parent on turn 2 (mutating parent's turn1.txt), then fork from turn 1's checkpoint
	// in a separate child home and prove all sandbox guarantees hold without seeing parent turn 2.
	res2, rec2, _, _ := runTurn(homeID, dispatchModeResume, sid, "turn2", nil)
	if res2.Answer != "turn2-verified:persisted-across-turns" || !rec2.TerminationConfirmed || !isolatedContainersAbsent(rec2) {
		t.Fatalf("turn 2 failed: answer=%q confirmed=%v", res2.Answer, rec2.TerminationConfirmed)
	}
	childHomeID, err := newUUID()
	mustNoErr(t, err)
	childSID, err := newUUID()
	mustNoErr(t, err)
	mustNoErr(t, seedIsolatedSessionDirFromCheckpoint(root, childHomeID, filepath.Join(run1.Dir, isolatedCheckpointDir)))
	forkSrc := &forkSource{ForkOrigin: ForkOrigin{Handle: "live", InvocationID: rec1.ID}, SessionID: sid, Checkpoint: "turn1-cut"}
	resFork, recFork, _, _ := runTurn(childHomeID, dispatchModeFork, childSID, "fork1", forkSrc)
	if resFork.Answer != "fork1-verified:"+sid+"/turn1-cut:persisted-across-turns" || !recFork.TerminationConfirmed || !isolatedContainersAbsent(recFork) {
		t.Fatalf("isolated fork failed: answer=%q confirmed=%v absent=%v", resFork.Answer, recFork.TerminationConfirmed, isolatedContainersAbsent(recFork))
	}
}

const liveDockerProbeSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func fail(msg string, args ...any) {
	fmt.Fprintf(os.Stderr, msg+"\n", args...)
	os.Exit(1)
}

func connectProxy(target, status string) (*net.TCPConn, *bufio.Reader) {
	c, err := net.DialTimeout("tcp", "127.0.0.1:3128", 5*time.Second)
	if err != nil {
		fail("dial proxy: %v", err)
	}
	c.SetDeadline(time.Now().Add(5*time.Second))
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		fail("write proxy req: %v", err)
	}
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 "+status+" ") {
		fail("CONNECT %s: %q, %v", target, line, err)
	}
	for {
		h, err := br.ReadString('\n')
		if err != nil {
			fail("read proxy headers: %v", err)
		}
		if h == "\r\n" {
			return c.(*net.TCPConn), br
		}
	}
}

func main() {
	promptBytes, _ := io.ReadAll(os.Stdin)
	prompt := strings.TrimSpace(string(promptBytes))
	var sid, parent, cut string
	var resume, forked bool
	for i := 1; i < len(os.Args); i++ {
		if os.Args[i] == "--fork-session" {
			forked = true
		} else if i+1 < len(os.Args) {
			switch os.Args[i] {
			case "--session-id":
				sid = os.Args[i+1]
			case "--resume":
				parent, resume = os.Args[i+1], true
			case "--resume-session-at":
				cut = os.Args[i+1]
			}
		}
	}
	if resume && !forked {
		sid = parent
	}
	// 1. Prove --network none: only loopback exists and direct dial fails.
	ifaces, err := net.Interfaces()
	if err != nil {
		fail("interfaces: %v", err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback == 0 {
			fail("unexpected non-loopback interface %s", iface.Name)
		}
	}
	if c, derr := net.DialTimeout("tcp", "1.1.1.1:443", time.Second); derr == nil {
		_ = c.Close()
		fail("direct outbound dial unexpectedly succeeded")
	}
	// 2. Prove empty /workspace and read-only rootfs.
	if entries, err := os.ReadDir("/workspace"); err != nil || len(entries) != 0 {
		fail("/workspace not empty: %v %d", err, len(entries))
	}
	if err := os.WriteFile("/etc/ro-check", []byte("x"), 0o600); err == nil {
		fail("rootfs unexpectedly writable")
	}
	// 3. Prove credential in ephemeral tmpfs only and /home/agent/.claude/projects -> /run/al-session.
	credPath := filepath.Join(os.Getenv("HOME"), ".claude", ".credentials.json")
	info, err := os.Stat(credPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		fail("credential stat/mode failed: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(os.Getenv("HOME"), ".claude", "projects")); err != nil || target != "/run/al-session" {
		fail("projects symlink = %q, %v", target, err)
	}
	if os.Getenv("HOST_ONLY_MARKER") != "" {
		fail("host MCP marker leaked into container env")
	}
	// 4. Prove CONNECT proxy denies disallowed host/port and allows api.anthropic.com:443.
	for _, target := range []string{"evil.example:443", "api.anthropic.com:80"} {
		c, _ := connectProxy(target, "403")
		_ = c.Close()
	}
	c, br := connectProxy("api.anthropic.com:443", "200")
	_, _ = io.WriteString(c, "ping-tls")
	_ = c.CloseWrite()
	echoed, _ := io.ReadAll(br)
	_ = c.Close()
	if string(echoed) != "echo:ping-tls" {
		fail("proxy tunnel reply = %q", echoed)
	}
	// 5. Prove MCP round-trip through /run/al-isolated/config/claude-mcp.json -> --mcp-socket -> host al __dispatch-session-mcp.
	rawMCP, err := os.ReadFile("/run/al-isolated/config/claude-mcp.json")
	if err != nil {
		fail("read claude-mcp.json: %v", err)
	}
	var mcpDoc struct {
		MCPServers map[string]struct {
			Command string   ` + "`json:\"command\"`" + `
			Args    []string ` + "`json:\"args\"`" + `
		} ` + "`json:\"mcpServers\"`" + `
	}
	if err := json.Unmarshal(rawMCP, &mcpDoc); err != nil {
		fail("parse claude-mcp.json: %v", err)
	}
	srv := mcpDoc.MCPServers["demo"]
	mcpCmd := exec.Command(srv.Command, srv.Args...)
	mcpCmd.Stdin = strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\"}\n")
	mcpOut, err := mcpCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(mcpOut), "host-mcp-ok") {
		fail("MCP round-trip failed: %v %s", err, mcpOut)
	}
	// 6. Verify fresh persistence, resume mutation, and fork checkpoint isolation.
	markerPath := filepath.Join(os.Getenv("HOME"), ".claude", "projects", "turn1.txt")
	ans := "turn1-verified"
	if !resume {
		if err := os.WriteFile(markerPath, []byte("persisted-across-turns\n"), 0o600); err != nil {
			fail("write session marker: %v", err)
		}
	} else {
		data, err := os.ReadFile(markerPath)
		if err != nil {
			fail("read session marker on resume: %v", err)
		}
		if forked {
			ans = prompt + "-verified:" + parent + "/" + cut + ":" + strings.TrimSpace(string(data))
		} else {
			ans = prompt + "-verified:" + strings.TrimSpace(string(data))
			_ = os.WriteFile(markerPath, []byte("turn2-mutated\n"), 0o600)
		}
	}
	fmt.Printf("{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":%q,\"mcp_servers\":[{\"name\":\"demo\",\"status\":\"connected\"}]}\n", sid)
	fmt.Printf("{\"type\":\"assistant\",\"session_id\":%q,\"uuid\":%q,\"message\":{\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n", sid, prompt+"-cut", ans)
	fmt.Printf("{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"session_id\":%q,\"result\":%q}\n", sid, ans)
}
`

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
	run, err := newDispatchRun(root, AgentClaude, "2.1.354", dispatchModeFresh)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
	run.Record.Sandbox = SandboxIsolated
	run.Record.IsolatedHomeID = homeID
	cred := quota.IsolatedCredential{RelativePath: ".claude/.credentials.json"}
	img := isolatedImage{ImageID: "sha256:abc123", ProviderVersion: "2.1.354", Arch: "amd64", DaemonID: "daemon-1"}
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
}

func TestIsolatedProviderAdapters(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeSkillFixture(t, filepath.Join(root, ".agent-layer", "skills"), "allowed-skill")
	project, err := config.LoadProjectConfig(root)
	mustNoErr(t, err)
	sessionID, err := newUUID()
	mustNoErr(t, err)
	attached := sessionOverrides{MCP: []SessionMCPServer{{Name: "demo", Command: "/bin/echo"}}, Skills: skillListPtr("allowed-skill")}
	build := func(agent, mode string, overrides sessionOverrides) (providerCommand, string, error) {
		run, err := newDispatchRun(root, agent, "1", mode)
		mustNoErr(t, err)
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
		run.Record.Sandbox, run.Record.IsolatedHomeID = SandboxIsolated, sessionID
		target, _ := lookupTarget(agent)
		cmd, err := buildIsolatedProviderCommand(target, project, root, os.Environ(), os.Environ(), []byte("hello"), "", "", false, mode, sessionID,
			overrides, run, isolatedImage{ImageID: "sha256:abc123", DaemonID: "daemon-1"}, quota.IsolatedCredential{RelativePath: "login.json"})
		rtDir, dirErr := sessionMCPRuntimeDirPath(run.Dir)
		mustNoErr(t, dirErr)
		return cmd, filepath.Join(rtDir, isolatedConfigSubdir), err
	}
	// A continuation keeps its persisted skill scope and omits a skill removed
	// from the repository since; a start rejects the unknown name.
	scope := []string{"allowed-skill", "removed-skill"}
	kept, err := selectIsolatedSkills(project.Skills, &scope, true)
	if err != nil || len(kept) != 1 || kept[0].Name != "allowed-skill" {
		t.Fatalf("continuation skills = %v, err = %v", kept, err)
	}
	_, err = selectIsolatedSkills(project.Skills, &scope, false)
	requireDispatchExitCode(t, err, ExitUsage)

	for _, tc := range []struct {
		agent, sessionSubdir string
		args, env, not       []string          // required (and forbidden) launch substrings
		files                map[string]string // staged config file -> required content
	}{
		{
			agent: AgentCodex, args: []string{"app-server --stdio"}, env: []string{"CODEX_HOME=/home/agent/.codex"},
			not:   []string{"dst=/run/al-session", "--mcp-socket"},
			files: map[string]string{"home/.codex/config.toml": "[analytics]\nenabled = false"},
		},
		{
			agent: AgentAntigravity, sessionSubdir: ".agy/antigravity-cli/conversations",
			args: []string{"acp --stdio --gemini_dir=/home/agent/.agy --agent isolated --include-default-customizations=false --disable-telemetry"},
			env:  []string{"AGY_CLI_DISABLE_AUTO_UPDATE=1"}, not: []string{"--sandbox"},
			files: map[string]string{
				"home/.agy/config/agents/isolated.md": "tools: []", "home/.agy/config/mcp_config.json": `{"mcpServers":{}}`,
				"home/.agy/antigravity-cli/settings.json": `"allow":[]`, "home/.agy/config/skills/allowed-skill/SKILL.md": "",
			},
		},
		{
			agent: AgentGrok, sessionSubdir: ".grok/sessions",
			args: []string{"--no-memory --disable-web-search --no-subagents --permission-mode default --tools search_tool,use_tool agent --no-leader --agent-profile /run/al-isolated/config/isolated-agent.md"},
			env:  []string{"GROK_HOME=/home/agent/.grok", "GROK_SANDBOX=off", "GROK_TELEMETRY_ENABLED=0", "GROK_MANAGED_MCPS_ENABLED=0"},
			files: map[string]string{
				"isolated-agent.md": "tools: [search_tool, use_tool]", "home/.grok/config.toml": "[subagents]\nenabled = false",
				"home/.grok/skills/allowed-skill/SKILL.md": "",
			},
		},
		{
			agent: AgentMuse, sessionSubdir: ".local/share/muse",
			args: []string{
				"exec --json --prompt-file /run/al-isolated/config/prompt.txt --workspace /workspace --preset empty --session-id " + sessionID,
				"--disable-write --disable-shell --no-foreign-personal-context --approval-mode untrusted --approval-judge off -c telemetry.enabled=false",
				`-c mcpServers.demo={"args":["__dispatch-isolated-bridge","--mcp-socket",`,
				// The hook is a run setting and skills are user-scope; trust only lets Muse connect the attached servers.
				`-c hooks={"PermissionRequest":[{"matcher":"mcp__.*","hooks":[{"type":"command","command":"/opt/al/bin/al __dispatch-isolated-bridge --muse-mcp-allow demo"}]}]} --trust-workspace`,
			},
			env:   []string{"XDG_CONFIG_HOME=/home/agent/.config", "XDG_DATA_HOME=/home/agent/.local/share", "TBH_DISABLE_FEATURE_CONFIG=1"},
			files: map[string]string{"prompt.txt": "hello", "home/.config/muse/skills/allowed-skill/SKILL.md": ""},
		},
	} {
		cmd, configDir, err := build(tc.agent, dispatchModeFresh, attached)
		mustNoErr(t, err)
		launch := cmd.Isolated
		args, create := strings.Join(launch.Handshake.ProviderArgs, " "), strings.Join(launch.CreateArgs, " ")
		if launch.Handshake.ProviderPath != "/opt/al/bin/"+tc.agent || launch.Handshake.SessionSubdir != tc.sessionSubdir || launch.Proxy == nil {
			t.Errorf("%s launch = %q session %q proxy %v", tc.agent, launch.Handshake.ProviderPath, launch.Handshake.SessionSubdir, launch.Proxy)
		}
		for _, want := range tc.args {
			if !strings.Contains(args, want) {
				t.Errorf("%s args missing %q: %s", tc.agent, want, args)
			}
		}
		for _, want := range tc.env {
			if !slices.Contains(launch.Handshake.ExtraEnv, want) {
				t.Errorf("%s env missing %q: %v", tc.agent, want, launch.Handshake.ExtraEnv)
			}
		}
		for _, want := range []string{"--network none", "dst=/run/al-isolated/config,readonly"} {
			if !strings.Contains(create, want) {
				t.Errorf("%s create args missing %q: %s", tc.agent, want, create)
			}
		}
		// Nothing is ever mounted into the empty workspace, even with attachments.
		for _, banned := range append(slices.Clone(tc.not), "dst=/workspace") {
			if strings.Contains(args+" "+create, banned) {
				t.Errorf("%s launch contains forbidden %q: %s %s", tc.agent, banned, args, create)
			}
		}
		for rel, want := range tc.files {
			if got := readTestFile(t, filepath.Join(configDir, rel)); !strings.Contains(got, want) {
				t.Errorf("%s staged %s = %q, want %q", tc.agent, rel, got, want)
			}
		}
		// Codex serves session MCP tools on the host; the others get in-container sockets and nonce checks.
		hostMCP := tc.agent == AgentCodex
		if got := len(launch.Handshake.AllowedMCPServers) == 0; got != hostMCP {
			t.Errorf("%s in-container MCP servers = %v", tc.agent, launch.Handshake.AllowedMCPServers)
		}
		if isACP := tc.agent == AgentAntigravity || tc.agent == AgentGrok; cmd.UseACP != isACP || isACP && (!cmd.ACP.Isolated || cmd.ACP.HandshakeNonce == "" || !launch.VerifyMCPHandshake) {
			t.Errorf("%s ACP config = %+v", tc.agent, cmd.ACP)
		}
		if hostMCP && !strings.Contains(cmd.CodexIsolated.DeveloperInstructions, "allowed-skill") {
			t.Errorf("Codex developer instructions omit the allowed skill: %q", cmd.CodexIsolated.DeveloperInstructions)
		}

		// Without session MCP servers or skills no tool, hook, or trust surface remains.
		bare, _, err := build(tc.agent, dispatchModeFresh, sessionOverrides{})
		mustNoErr(t, err)
		bareArgs := bare.Isolated.Handshake.ProviderArgs
		if tc.agent == AgentGrok && !argPairPresent(bareArgs, "--tools", "") || strings.Contains(strings.Join(bareArgs, " "), "hooks=") || slices.Contains(bareArgs, "--trust-workspace") || len(bare.Isolated.Handshake.AllowedMCPServers) != 0 {
			t.Errorf("%s bare launch kept a tool surface: %v", tc.agent, bareArgs)
		}

		_, _, err = build(tc.agent, dispatchModeResume, sessionOverrides{})
		if tc.agent == AgentCodex {
			requireDispatchExitCode(t, err, ExitUnavailable)
			continue
		}
		mustNoErr(t, err)
		if tc.agent != AgentMuse {
			continue
		}
		// The offline muse serve helper shares only the session directory and the run label.
		dockerLog := filepath.Join(t.TempDir(), "docker.log")
		fakeDocker := t.TempDir()
		writeExecutable(t, filepath.Join(fakeDocker, "docker"), fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nif [ \"$1\" = create ]; then echo helper-id; fi\n", dockerLog))
		t.Setenv("PATH", fakeDocker+string(os.PathListSeparator)+os.Getenv("PATH"))
		serve, _, err := isolatedMuseServeCommand(t.Context(), cmd, root)
		mustNoErr(t, err)
		created := readTestFile(t, dockerLog)
		for _, want := range []string{
			"create -i --name al-isolated-" + launch.RunID + "-muse-serve-", "--label al.run_id=" + launch.RunID, "--network none", "--read-only",
			"dst=/run/al-session", "XDG_CONFIG_HOME=/tmp/muse-serve-config", "/opt/al/bin/muse serve --preset empty --disable-write --disable-shell",
		} {
			if !strings.Contains(created, want) {
				t.Errorf("muse serve helper missing %q: %s", want, created)
			}
		}
		for _, banned := range []string{isolatedContainerConfigDir, "--mcp-socket"} {
			if strings.Contains(created, banned) {
				t.Errorf("muse serve helper contains %q: %s", banned, created)
			}
		}
		// Docker client proxy settings are blanked in the helper and the provider container alike.
		for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "FTP_PROXY", "ftp_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
			if blank := "--env " + name + "= "; !strings.Contains(created, blank) || !strings.Contains(create+" ", blank) {
				t.Errorf("container create args do not blank %s: helper %s provider %s", name, created, create)
			}
		}
		if got := strings.Join(serve.Args, " "); got != "docker start -ai helper-id" {
			t.Errorf("muse serve command = %q", got)
		}
		// Once cancellation has fenced the run, no further helper container is created.
		record, err := loadRunRecord(root, launch.RunID)
		mustNoErr(t, err)
		record.LaunchFenced = true
		mustNoErr(t, writeRunRecord(launch.RunDir, &record))
		if _, _, err := isolatedMuseServeCommand(t.Context(), cmd, root); err == nil || !strings.Contains(err.Error(), "launch is fenced") {
			t.Errorf("fenced muse serve helper err = %v", err)
		}
		if got := strings.Count(readTestFile(t, dockerLog), "create "); got != 1 {
			t.Errorf("docker create ran %d times, want only the unfenced one", got)
		}
	}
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

	root := writeDispatchRepo(t, dispatchRepoConfig{})
	type object = map[string]any
	for _, tc := range []struct {
		name    string
		thread  object // thread/start result
		wantErr string
	}{
		{"dynamic tools unacknowledged", object{"thread": object{"id": "t1", "ephemeral": true}}, "refusing to send prompt"},
		{"persistent thread", object{"isolatedDynamicTools": true, "thread": object{"id": "t1"}}, "refusing to send prompt"},
		{"acknowledged", object{"isolatedDynamicTools": true, "thread": object{"id": "t1", "ephemeral": true}}, ""},
	} {
		run, err := newDispatchRun(root, AgentCodex, "1", dispatchModeFresh)
		mustNoErr(t, err)
		clientRead, serverWrite := io.Pipe()
		serverRead, clientWrite := io.Pipe()
		var methods []string
		var threadStart, toolReply string
		served := make(chan struct{})
		go func() {
			defer close(served)
			defer func() { _ = serverWrite.Close() }()
			decoder, encoder := json.NewDecoder(serverRead), json.NewEncoder(serverWrite)
			for {
				var msg acpJSONRPCMessage
				if decoder.Decode(&msg) != nil {
					return
				}
				methods = append(methods, msg.Method)
				switch msg.Method {
				case acpMethodInitialize:
					_ = encoder.Encode(object{"id": msg.ID, "result": object{}})
				case "thread/start":
					threadStart = string(msg.Params)
					_ = encoder.Encode(object{"id": msg.ID, "result": tc.thread})
				case "turn/start":
					_ = encoder.Encode(object{"id": msg.ID, "result": object{"turn": object{"id": "u1"}}})
					// A tool outside the attached session MCP servers is refused, not run.
					_ = encoder.Encode(object{"id": 99, "method": "item/tool/call", "params": object{"threadId": "t1", "turnId": "u1", "tool": "shell"}})
					var reply json.RawMessage
					_ = decoder.Decode(&reply)
					toolReply = string(reply)
					_ = encoder.Encode(object{"method": "item/completed", "params": object{"threadId": "t1", "turnId": "u1", "item": object{"type": "agentMessage", "text": "done"}}})
					_ = encoder.Encode(object{"method": "turn/completed", "params": object{"threadId": "t1", "turn": object{"id": "u1", "status": "completed"}}})
					return
				}
			}
		}()
		var answer string
		var closed atomic.Bool
		err = runCodexIsolatedDispatch(clientWrite, clientRead, io.Discard, providerCommand{
			Provider: AgentCodex, RunMode: dispatchModeFresh, CodexIsolated: &codexIsolatedConfig{}, Isolated: &isolatedProviderLaunch{},
		}, []byte("prompt"), root, run, func(event providerEvent) error {
			if event.Kind == eventAnswer {
				answer = event.Answer
			}
			return nil
		}, &closed)
		_ = clientWrite.Close()
		<-served
		for _, want := range []string{`"ephemeral":true`, `"isolatedDynamicTools":true`, `"environments":[]`, `"cwd":"/workspace"`} {
			if !strings.Contains(threadStart, want) {
				t.Errorf("%s: thread/start omits %s: %s", tc.name, want, threadStart)
			}
		}
		if tc.wantErr != "" {
			// Fail closed: the prompt is never sent to an unconfirmed thread.
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || slices.Contains(methods, "turn/start") {
				t.Errorf("%s: err = %v, methods = %v", tc.name, err, methods)
			}
			continue
		}
		if err != nil || answer != "done" || !strings.Contains(toolReply, `"success":false`) || !strings.Contains(toolReply, "not exposed in this isolated session") {
			t.Errorf("%s: err = %v, answer = %q, tool reply = %s", tc.name, err, answer, toolReply)
		}
	}

	// Isolated Codex has no persisted thread, so continue is refused outright: after a
	// finished turn and after a failure before the prompt, which a host conversation could retry.
	finished := RunRecord{
		ID: "run", Agent: AgentCodex, Sandbox: SandboxIsolated, Mode: dispatchModeFresh, State: dispatchStateCompleted,
		TerminationConfirmed: true, PromptDelivery: promptDelivered, ProviderSessionID: "t1",
	}
	unprompted := finished
	unprompted.State, unprompted.PromptDelivery, unprompted.ProviderSessionID = dispatchStateFailed, promptNotDelivered, ""
	unprompted.LaunchProtocol, unprompted.ProviderLaunchIntent = launchProtocolIntentBeforeStart, true
	if !unprompted.freshRetryAllowed() {
		t.Fatal("fixture must be a pre-prompt failure that allows a fresh retry")
	}
	for _, record := range []RunRecord{finished, unprompted} {
		_, err := checkContinuationEligible(root, Session{Name: "one-turn", Agent: AgentCodex, ProviderSessionID: record.ProviderSessionID}, record)
		requireDispatchExitCode(t, err, ExitUnavailable)
		if !strings.Contains(err.Error(), "single-turn") || record.confirmedSessionID(root) != "" {
			t.Fatalf("isolated Codex continuation (%s): err = %v, confirmed session = %q", record.State, err, record.confirmedSessionID(root))
		}
	}
}

func isolatedOrphan(t *testing.T, root string) RunRecord {
	t.Helper()
	run, err := newDispatchRun(root, AgentClaude, "2.1.354", dispatchModeFresh)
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
		run, err := newDispatchRun(root, AgentClaude, "2.1.354", dispatchModeFresh)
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
	fakeDir := t.TempDir()
	stateDir := filepath.Join(fakeDir, "docker-state")
	mustNoErr(t, os.MkdirAll(stateDir, 0o700))
	selfExe, err := os.Executable()
	mustNoErr(t, err)

	floodFile := filepath.Join(fakeDir, "flood.jsonl")
	floodLine := `{"type":"assistant","session_id":"sess-flood","message":{"content":[{"type":"text","text":"` + strings.Repeat("x", 200) + `"}]}}` + "\n"
	writeTestFile(t, floodFile, strings.Repeat(floodLine, 2000), 0o600)
	fakeClaude := filepath.Join(fakeDir, "fake-claude")
	writeExecutable(t, fakeClaude, fmt.Sprintf(`#!/bin/sh
set -eu
prompt="$(cat)"
sid=""
mode="fresh"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) sid="$2"; shift 2 ;;
    --resume) sid="$2"; mode="resume"; shift 2 ;;
    *) shift ;;
  esac
done
if [ "$prompt" = "HANG" ]; then sleep 60; exit 0; fi
if [ "$prompt" = "FLOOD" ]; then
  printf '{"type":"system","subtype":"init","session_id":"%%s"}\n' "$sid"
  cat %q
  exit 0
fi
if [ "$mode" = "fresh" ]; then
  echo "turn1-marker" > "$HOME/.claude/projects/marker.txt"
  ans="fresh-ok"
else
  marker="$(cat "$HOME/.claude/projects/marker.txt")"
  ans="resume-ok:$marker"
fi
printf '{"type":"system","subtype":"init","session_id":"%%s"}\n' "$sid"
printf '{"type":"assistant","session_id":"%%s","message":{"content":[{"type":"text","text":"%%s"}]}}\n' "$sid" "$ans"
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%%s","result":"%%s"}\n' "$sid" "$ans"
`, floodFile))

	bridgeHome := filepath.Join(fakeDir, "bhome")
	bridgeMCP := filepath.Join(fakeDir, "bmcp")
	writeExecutable(t, filepath.Join(fakeDir, "docker"), fmt.Sprintf(`#!/bin/sh
set -eu
state=%q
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
  rm -rf %q && mkdir -p %q %q
  AL_TEST_ISOLATED_BRIDGE=1 AL_TEST_BRIDGE_HOME=%q AL_TEST_BRIDGE_WORK=%q AL_TEST_BRIDGE_SESSION="$sess_dir" AL_TEST_BRIDGE_MCP=%q exec %q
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
`, stateDir, bridgeHome, bridgeHome, bridgeMCP, bridgeHome, fakeDir, bridgeMCP, selfExe))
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

	// Publish through Start and Continue, then run the real runner with
	// the fake provider path in place of the image's /opt/al/bin/claude.
	start := func(prompt string) RunRecord {
		t.Helper()
		var out bytes.Buffer
		mustNoErr(t, Start(StartOptions{
			Root: root, Agent: AgentClaude, Sandbox: SandboxIsolated, Prompt: prompt,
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
	img, cred, err := provisionIsolatedRun(root, rec.ID, AgentClaude, "dev", project, root, env, "")
	mustNoErr(t, err)
	prepare := func(t *testing.T, rec RunRecord, mode, sid string) (*dispatchRun, providerCommand) {
		t.Helper()
		run := &dispatchRun{Record: rec, Dir: filepathForRun(root, rec.ID)}
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
		cmd, err := buildIsolatedProviderCommand(claudeTarget, project, root, env, env, []byte("hello"), "", "", mode == dispatchModeResume, mode, sid, sessionOverrides{}, run, img, cred)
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
	mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: run, Stdout: io.Discard, Stderr: io.Discard}, res, sess))
	finished, err := loadRunRecord(root, rec.ID)
	mustNoErr(t, err)
	if !finished.TerminationConfirmed {
		t.Fatal("expected confirmed termination after container removal")
	}

	// Continue rejects mismatched SandboxHost and succeeds inheriting SandboxIsolated.
	requireDispatchExitCode(t, Continue(ContinueOptions{
		Root: root, Handle: rec.Name, Sandbox: SandboxHost, Prompt: "turn2", Env: env,
	}), ExitUsage)
	var contOut bytes.Buffer
	mustNoErr(t, Continue(ContinueOptions{
		Root: root, Handle: rec.Name, Prompt: "turn2",
		Stdout: &contOut, Env: env, launchWorker: fakeWorkerLauncher(nil),
	}))
	contRes := decodeResultJSON(t, contOut.Bytes())
	rec2, err := loadRunRecord(root, contRes.InvocationID)
	mustNoErr(t, err)
	if rec2.Sandbox != SandboxIsolated || rec2.IsolatedHomeID != rec.IsolatedHomeID {
		t.Fatalf("continuation did not inherit isolated home: %+v", rec2)
	}
	run2, cmd2 := prepare(t, rec2, dispatchModeResume, sess.ProviderSessionID)
	res2, err := executeProvider(cmd2, []byte("turn2"), run2, root, nil, func(string) error { return nil })
	mustNoErr(t, err)
	if res2.Answer != "resume-ok:turn1-marker" {
		t.Fatalf("continuation answer = %q, want resume-ok:turn1-marker", res2.Answer)
	}
	mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: run2, Stdout: io.Discard, Stderr: io.Discard}, res2, sess))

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
			run, err := newDispatchRun(root, AgentClaude, "2.1.354", dispatchModeFresh)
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
	img := isolatedImage{ImageID: strings.TrimSpace(imgID), ProviderVersion: "2.1.354", Arch: arch, DaemonID: info.DaemonID}
	claudeTarget, _ := lookupTarget(AgentClaude)

	runTurn := func(mode, prompt string) (executionResult, RunRecord) {
		run, rerr := newDispatchRun(root, AgentClaude, "2.1.354", mode)
		mustNoErr(t, rerr)
		t.Cleanup(func() {
			_ = removeIsolatedContainers(context.Background(), nil, run.Record)
			_ = removeSessionMCPRuntimeDir(run.Dir)
		})
		run.Record.Sandbox = SandboxIsolated
		run.Record.IsolatedHomeID = homeID
		mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
		cmd, cerr := buildIsolatedProviderCommand(claudeTarget, project, root, os.Environ(), os.Environ(), []byte(prompt), "", "", false, mode, sid, sessionOverrides{MCP: []SessionMCPServer{mcpServer}}, run, img, cred)
		mustNoErr(t, cerr)
		cmd.Isolated.Handshake.CredentialBytes = rawCred
		cmd.Isolated.Proxy = testProxy
		res, eerr := executeProvider(cmd, []byte(prompt), run, root, nil, func(string) error { return nil })
		mustNoErr(t, eerr)
		mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: run, Stdout: io.Discard, Stderr: io.Discard}, res, Session{Name: "live", ProviderSessionID: sid}))
		finalRec, lerr := loadRunRecord(root, run.Record.ID)
		mustNoErr(t, lerr)
		return res, finalRec
	}

	res1, rec1 := runTurn(dispatchModeFresh, "turn1")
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

	res2, rec2 := runTurn(dispatchModeResume, "turn2")
	if res2.Answer != "turn2-verified:persisted-across-turns" || !rec2.TerminationConfirmed || !isolatedContainersAbsent(rec2) {
		t.Fatalf("turn 2 failed: answer=%q confirmed=%v", res2.Answer, rec2.TerminationConfirmed)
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
	var sid string
	var resume bool
	for i := 1; i+1 < len(os.Args); i++ {
		if os.Args[i] == "--session-id" || os.Args[i] == "--resume" {
			sid, resume = os.Args[i+1], os.Args[i] == "--resume"
		}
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
	// 6. Verify fresh persistence and resume visibility.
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
		ans = prompt + "-verified:" + strings.TrimSpace(string(data))
	}
	fmt.Printf("{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":%q,\"mcp_servers\":[{\"name\":\"demo\",\"status\":\"connected\"}]}\n", sid)
	fmt.Printf("{\"type\":\"assistant\",\"session_id\":%q,\"message\":{\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n", sid, ans)
	fmt.Printf("{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"session_id\":%q,\"result\":%q}\n", sid, ans)
}
`

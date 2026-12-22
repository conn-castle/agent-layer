package agentdispatch

import (
	"bufio"
	"bytes"
	"context"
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
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/quota"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

func TestIsolatedConnectProxy(t *testing.T) {
	for _, target := range targetRegistry() {
		if host, err := isolatedAllowedHost(target.Name); err != nil || host == "" {
			t.Fatalf("provider %s allowed host: %q, %v", target.Name, host, err)
		}
	}
	// Upstream echo server that supports half-close (writes reply after client FIN).
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	mustNoErr(t, err)
	t.Cleanup(func() { _ = upstreamLn.Close() })
	go func() {
		for {
			c, aerr := upstreamLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				data, _ := io.ReadAll(conn)
				_, _ = conn.Write(append([]byte("echo:"), data...))
			}(c)
		}
	}()

	publicIP := netip.MustParseAddr("93.184.216.34")
	newTestProxy := func(ips []netip.Addr) *isolatedConnectProxy {
		p := newIsolatedConnectProxy("api.anthropic.com")
		p.setupTimeout = 2 * time.Second
		p.idleTimeout = 2 * time.Second
		p.lookupNetIP = func(_ context.Context, _, host string) ([]netip.Addr, error) {
			if host != "api.anthropic.com." {
				return nil, fmt.Errorf("expected trailing dot host, got %q", host)
			}
			return ips, nil
		}
		p.dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != net.JoinHostPort(publicIP.String(), "443") {
				return nil, fmt.Errorf("unexpected dial target %q", address)
			}
			return (&net.Dialer{}).DialContext(ctx, network, upstreamLn.Addr().String())
		}
		return p
	}
	dialProxy := func(t *testing.T, p *isolatedConnectProxy) net.Conn {
		t.Helper()
		ln, lerr := net.Listen("tcp", "127.0.0.1:0")
		mustNoErr(t, lerr)
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				go p.handleConn(t.Context(), c)
			}
		}()
		c, derr := net.Dial("tcp", ln.Addr().String())
		mustNoErr(t, derr)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	// Allowed host:443 succeeds with clean half-close relay.
	conn := dialProxy(t, newTestProxy([]netip.Addr{publicIP}))
	_, err = io.WriteString(conn, "CONNECT api.anthropic.com:443 HTTP/1.1\r\nHost: api.anthropic.com:443\r\n\r\n")
	mustNoErr(t, err)
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	mustNoErr(t, err)
	if !strings.Contains(status, "200") {
		t.Fatalf("allowed CONNECT status = %q", status)
	}
	_, _ = br.ReadString('\n')
	_, err = io.WriteString(conn, "hello-half-close")
	mustNoErr(t, err)
	mustNoErr(t, conn.(*net.TCPConn).CloseWrite())
	reply, err := io.ReadAll(br)
	mustNoErr(t, err)
	if string(reply) != "echo:hello-half-close" {
		t.Fatalf("half-close reply = %q", reply)
	}

	// Reject disallowed host/port/method/header/non-public IPs.
	cases := []struct {
		name, req, want string
		ips             []netip.Addr
	}{
		{"other host", "CONNECT evil.example:443 HTTP/1.1\r\nHost: evil.example:443\r\n\r\n", "403", []netip.Addr{publicIP}},
		{"wrong port", "CONNECT api.anthropic.com:80 HTTP/1.1\r\nHost: api.anthropic.com:80\r\n\r\n", "403", []netip.Addr{publicIP}},
		{"host mismatch", "CONNECT api.anthropic.com:443 HTTP/1.1\r\nHost: evil.example:443\r\n\r\n", "403", []netip.Addr{publicIP}},
		{"non-connect", "GET https://api.anthropic.com/ HTTP/1.1\r\nHost: api.anthropic.com\r\n\r\n", "405", []netip.Addr{publicIP}},
		{"oversized header", "CONNECT api.anthropic.com:443 HTTP/1.1\r\nX-Pad: " + strings.Repeat("a", isolatedProxyMaxHeaderBytes) + "\r\n\r\n", "431", []netip.Addr{publicIP}},
		{"loopback ipv4", "CONNECT api.anthropic.com:443 HTTP/1.1\r\n\r\n", "403", []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		{"private ipv4", "CONNECT api.anthropic.com:443 HTTP/1.1\r\n\r\n", "403", []netip.Addr{netip.MustParseAddr("10.0.0.5")}},
		{"link-local", "CONNECT api.anthropic.com:443 HTTP/1.1\r\n\r\n", "403", []netip.Addr{netip.MustParseAddr("169.254.169.254")}},
		{"mapped loopback", "CONNECT api.anthropic.com:443 HTTP/1.1\r\n\r\n", "403", []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1")}},
		{"ipv6 loopback", "CONNECT api.anthropic.com:443 HTTP/1.1\r\n\r\n", "403", []netip.Addr{netip.MustParseAddr("::1")}},
		{"multicast", "CONNECT api.anthropic.com:443 HTTP/1.1\r\n\r\n", "403", []netip.Addr{netip.MustParseAddr("224.0.0.1")}},
		{"unspecified", "CONNECT api.anthropic.com:443 HTTP/1.1\r\n\r\n", "403", []netip.Addr{netip.MustParseAddr("0.0.0.0")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := dialProxy(t, newTestProxy(tc.ips))
			_, _ = io.WriteString(c, tc.req)
			line, rerr := bufio.NewReader(c).ReadString('\n')
			mustNoErr(t, rerr)
			if !strings.Contains(line, tc.want) {
				t.Fatalf("status = %q, want %s", line, tc.want)
			}
		})
	}
}

func TestIsolatedMuxHalfCloseMCPRelayAndChildKill(t *testing.T) {
	if err := validateIsolatedBridgeHandshake(isolatedBridgeHandshake{
		ProviderPath: "/bin/sh", SessionSubdir: ".claude/projects", CredentialRelPath: ".claude/projects/.credentials.json",
	}); err == nil {
		t.Fatal("expected rejection when credential overlaps session_subdir")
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

	c2hR, c2hW, err := os.Pipe()
	mustNoErr(t, err)
	h2cR, h2cW, err := os.Pipe()
	mustNoErr(t, err)
	outR, outW, err := os.Pipe()
	mustNoErr(t, err)
	t.Cleanup(func() { _ = outR.Close() })

	cfg := isolatedBridgeConfig{HomeDir: homeDir, WorkDir: dir, SessionMountDir: sessDir, MCPSocketDir: mcpDir, ProxyListenAddr: "127.0.0.1:0"}
	bridgeCode := make(chan int, 1)
	go func() {
		bridgeCode <- runIsolatedBridgeServer(t.Context(), cfg, &isolatedStdioRWC{r: h2cR, w: c2hW}, io.Discard)
	}()

	launch := &isolatedProviderLaunch{
		Handshake: isolatedBridgeHandshake{ // #nosec G101 -- synthetic test fixture, not a real credential.
			CredentialRelPath: ".claude/.credentials.json",
			CredentialBytes:   []byte(`{"ok":true}`),
			SessionSubdir:     ".claude/projects",
			ProviderPath:      provider,
			AllowedMCPServers: []string{"tools"},
		},
		AllowedHost: "api.anthropic.com",
		StagedMCP:   stagedSessionMCP{Executable: fakeAl, SpecPath: "/unused", Digest: "unused"},
		HostMCPEnv:  os.Environ(),
		RunDir:      dir,
	}
	host, err := startIsolatedMuxHost(t.Context(), c2hR, h2cW, launch, []byte("hello-prompt"), false, outW, nil, nil)
	mustNoErr(t, err)
	out, err := io.ReadAll(outR)
	mustNoErr(t, err)
	host.close()
	host.wait()
	if code := <-bridgeCode; code != 7 {
		t.Fatalf("bridge exit code = %d, want 7", code)
	}
	want := fmt.Sprintf("prompt=hello-prompt|cred={\"ok\":true}|link=%s|mcp=mcp-reply:ping\n", sessDir)
	if string(out) != want {
		t.Fatalf("bridge output = %q, want %q", string(out), want)
	}
	info, err := os.Stat(filepath.Join(homeDir, ".claude", ".credentials.json"))
	mustNoErr(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("credential mode = %o, want 0600", info.Mode().Perm())
	}

	// Child process group is killed promptly when the mux closes.
	pidFile := filepath.Join(dir, "child.pid")
	sleeper := filepath.Join(dir, "sleep.sh")
	writeExecutable(t, sleeper, fmt.Sprintf("#!/bin/sh\necho $$ > %q\nsleep 60\n", pidFile))
	c2hR2, c2hW2, err := os.Pipe()
	mustNoErr(t, err)
	h2cR2, h2cW2, err := os.Pipe()
	mustNoErr(t, err)
	outR2, outW2, err := os.Pipe()
	mustNoErr(t, err)
	t.Cleanup(func() { _ = outR2.Close() })
	done2 := make(chan int, 1)
	go func() {
		done2 <- runIsolatedBridgeServer(t.Context(), cfg, &isolatedStdioRWC{r: h2cR2, w: c2hW2}, io.Discard)
	}()
	host2, err := startIsolatedMuxHost(t.Context(), c2hR2, h2cW2, &isolatedProviderLaunch{
		Handshake:   isolatedBridgeHandshake{ProviderPath: sleeper},
		AllowedHost: "api.anthropic.com",
	}, nil, false, outW2, nil, nil)
	mustNoErr(t, err)
	waitForTestPath(t, pidFile)
	pid, err := strconv.Atoi(strings.TrimSpace(readTestFile(t, pidFile)))
	mustNoErr(t, err)
	host2.close()
	host2.wait()
	select {
	case <-done2:
	case <-time.After(3 * time.Second):
		t.Fatal("bridge did not exit after mux close")
	}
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
	c2hR3, c2hW3, err := os.Pipe()
	mustNoErr(t, err)
	h2cR3, h2cW3, err := os.Pipe()
	mustNoErr(t, err)
	outR3, outW3, err := os.Pipe()
	mustNoErr(t, err)
	t.Cleanup(func() { _ = outR3.Close() })
	delayedClient := filepath.Join(dir, "delayed-mcp.sh")
	writeExecutable(t, delayedClient, "#!/bin/sh\nsleep 0.2\nexit 0\n")
	done3 := make(chan int, 1)
	go func() {
		done3 <- runIsolatedBridgeServer(t.Context(), cfg, &isolatedStdioRWC{r: h2cR3, w: c2hW3}, io.Discard)
	}()
	host3, err := startIsolatedMuxHost(t.Context(), c2hR3, h2cW3, &isolatedProviderLaunch{
		Handshake:   isolatedBridgeHandshake{ProviderPath: delayedClient, AllowedMCPServers: []string{"fast"}},
		AllowedHost: "api.anthropic.com",
		StagedMCP:   stagedSessionMCP{Executable: fastMCP, SpecPath: "/unused", Digest: "unused"},
		HostMCPEnv:  os.Environ(),
		RunDir:      dir,
	}, nil, false, outW3, nil, nil)
	mustNoErr(t, err)
	mcpConn, err := net.Dial("unix", isolatedMCPSocketPath(mcpDir, "fast"))
	mustNoErr(t, err)
	t.Cleanup(func() { _ = mcpConn.Close() })
	_, err = io.WriteString(mcpConn, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
	mustNoErr(t, err)
	// Confirm the fast MCP server has written and exited under backpressure before reading.
	waitForTestPath(t, exitedMarker)
	time.Sleep(100 * time.Millisecond)
	gotLarge, err := io.ReadAll(mcpConn)
	mustNoErr(t, err)
	_ = mcpConn.Close()
	_, _ = io.ReadAll(outR3)
	host3.close()
	host3.wait()
	<-done3
	if string(gotLarge) != largePayload {
		t.Fatalf("delayed MCP read got %d bytes, want %d bytes", len(gotLarge), len(largePayload))
	}

	// An MCP server that spawns a long-lived helper in a separate process group
	// inheriting stdout and stderr must still deliver its reply + EOF within the
	// drain grace and must not block host shutdown/wait.
	origDrainGrace := isolatedMCPDrainGrace
	isolatedMCPDrainGrace = 150 * time.Millisecond
	t.Cleanup(func() { isolatedMCPDrainGrace = origDrainGrace })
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
	c2hR4, c2hW4, err := os.Pipe()
	mustNoErr(t, err)
	h2cR4, h2cW4, err := os.Pipe()
	mustNoErr(t, err)
	outR4, outW4, err := os.Pipe()
	mustNoErr(t, err)
	t.Cleanup(func() { _ = outR4.Close() })
	done4 := make(chan int, 1)
	go func() {
		done4 <- runIsolatedBridgeServer(t.Context(), cfg, &isolatedStdioRWC{r: h2cR4, w: c2hW4}, io.Discard)
	}()
	host4, err := startIsolatedMuxHost(t.Context(), c2hR4, h2cW4, &isolatedProviderLaunch{
		Handshake:   isolatedBridgeHandshake{ProviderPath: sleeper, AllowedMCPServers: []string{"inherited"}},
		AllowedHost: "api.anthropic.com",
		StagedMCP:   stagedSessionMCP{Executable: inheritedMCP, SpecPath: "/unused", Digest: "unused"},
		HostMCPEnv:  os.Environ(),
		RunDir:      dir,
	}, nil, false, outW4, nil, nil)
	mustNoErr(t, err)
	inhConn, err := net.Dial("unix", isolatedMCPSocketPath(mcpDir, "inherited"))
	mustNoErr(t, err)
	t.Cleanup(func() { _ = inhConn.Close() })
	_, err = io.WriteString(inhConn, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
	mustNoErr(t, err)
	type readResult struct {
		data []byte
		err  error
	}
	readDone := make(chan readResult, 1)
	go func() {
		b, rerr := io.ReadAll(inhConn)
		readDone <- readResult{data: b, err: rerr}
	}()
	select {
	case rr := <-readDone:
		mustNoErr(t, rr.err)
		const wantReply = `{"jsonrpc":"2.0","id":1,"result":"inherited-ok"}` + "\n"
		if string(rr.data) != wantReply {
			t.Fatalf("inherited-fd MCP reply = %q, want %q", string(rr.data), wantReply)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("MCP relay hung waiting on inherited stdout/stderr descriptors")
	}
	helperPID, err := strconv.Atoi(strings.TrimSpace(readTestFile(t, helperPIDFile)))
	mustNoErr(t, err)
	if providerProcessGroupDead(helperPID) {
		t.Fatalf("expected separate-pgid helper %d to remain alive holding inherited fds", helperPID)
	}
	_ = inhConn.Close()
	waitDone := make(chan struct{})
	go func() {
		host4.close()
		host4.wait()
		<-done4
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("host shutdown/wait hung on separate-pgid MCP helper with inherited fds")
	}
	if providerProcessGroupDead(helperPID) {
		t.Fatalf("expected separate-pgid helper %d to still be alive after bounded shutdown", helperPID)
	}
}

func TestIsolatedClaudeCommandAndContinuationConfig(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeTestFile(t, filepath.Join(root, ".agent-layer", "skills", "allowed-skill", "SKILL.md"), "---\nname: allowed-skill\ndescription: Allowed\n---\n# Allowed\n", 0o600)
	writeTestFile(t, filepath.Join(root, ".agent-layer", "skills", "other-skill", "SKILL.md"), "---\nname: other-skill\ndescription: Other\n---\n# Other\n", 0o600)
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
	img := isolatedImage{ImageID: "sha256:abc123", ProviderVersion: "2.1.354", Arch: "amd64"}
	mcpSrv := SessionMCPServer{Name: "my-tool", Command: "/bin/echo", Env: map[string]string{"SECRET_TOKEN": "top-secret"}}

	// Fresh without --allow-skill: disables slash commands & setting sources, only session MCP allowedTools.
	cmd, err := buildIsolatedClaudeCommand(project, root, os.Environ(), os.Environ(), "claude-sonnet", "high", false, dispatchModeFresh, "sess-1", sessionOverrides{MCP: []SessionMCPServer{mcpSrv}}, run, img, cred)
	mustNoErr(t, err)
	args := cmd.Isolated.Handshake.ProviderArgs
	for _, pair := range [][2]string{
		{"--tools", ""}, {"--mcp-config", "/run/al-isolated/config/claude-mcp.json"},
		{"--settings", "/run/al-isolated/config/claude-settings.json"},
		{"--permission-mode", "dontAsk"}, {"--allowedTools", "mcp__my-tool__*"},
		{"--setting-sources", ""}, {"--session-id", "sess-1"},
	} {
		idx := slices.Index(args, pair[0])
		if idx < 0 || idx+1 >= len(args) || args[idx+1] != pair[1] {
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
	if strings.Contains(createStr, "/workspace/.claude/skills") {
		t.Fatalf("unexpected skills mount without --allow-skill: %s", createStr)
	}

	// Resume with --allow-skill mounts only allowlisted skills read-only and uses --setting-sources project.
	allow := []string{"allowed-skill"}
	cmd2, err := buildIsolatedClaudeCommand(project, root, os.Environ(), os.Environ(), "", "", true, dispatchModeResume, "sess-1", sessionOverrides{Skills: &allow}, run, img, cred)
	mustNoErr(t, err)
	args2 := cmd2.Isolated.Handshake.ProviderArgs
	if !slices.Contains(args2, "--resume") || slices.Contains(args2, "--disable-slash-commands") {
		t.Fatalf("resume with skills args = %v", args2)
	}
	if idx := slices.Index(args2, "--setting-sources"); idx < 0 || args2[idx+1] != "project" {
		t.Fatalf("expected --setting-sources project, got %v", args2)
	}
	if !strings.Contains(strings.Join(cmd2.Isolated.CreateArgs, " "), "dst=/workspace/.claude/skills,readonly") {
		t.Fatalf("missing skills ro mount: %v", cmd2.Isolated.CreateArgs)
	}
	if _, err := os.Stat(filepath.Join(rtDir, isolatedSkillsSubdir, ".claude", "skills", "other-skill")); !os.IsNotExist(err) {
		t.Fatalf("non-allowlisted skill was staged")
	}
}

func TestIsolatedTerminationProofAndRunnerLifecycleFakeDocker(t *testing.T) {
	// 1. Structured container termination proof: docker ps empty vs non-empty vs error,
	// both with persisted launch fields and with a fenced isolated record lacking any launch fields.
	for _, tc := range []struct {
		name, script string
		withLaunch   bool
		wantConfirm  bool
		wantObs      string
	}{
		{"launched/empty", "#!/bin/sh\nexit 0\n", true, true, ""},
		{"launched/present", "#!/bin/sh\necho container-abc\n", true, false, terminationObservationContainerLive},
		{"launched/error", "#!/bin/sh\necho 'daemon error' >&2; exit 1\n", true, false, terminationObservationContainerLive},
		{"prelaunch/empty", "#!/bin/sh\nexit 0\n", false, true, ""},
		{"prelaunch/present", "#!/bin/sh\necho container-abc\n", false, false, terminationObservationContainerLive},
		{"prelaunch/error", "#!/bin/sh\necho 'daemon error' >&2; exit 1\n", false, false, terminationObservationContainerLive},
	} {
		t.Run("proof/"+tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			writeExecutable(t, filepath.Join(binDir, "docker"), tc.script)
			t.Setenv("PATH", testPath(binDir))
			rec := RunRecord{
				ID: "00000000-0000-4000-8000-000000000001", Sandbox: SandboxIsolated,
				LaunchProtocol: launchProtocolIntentBeforeStart, LaunchFenced: true,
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

	// Remote DOCKER_HOST (tcp:// or ssh://) must be rejected at the shared Docker
	// boundary without invoking docker, and cannot confirm termination or remove
	// containers during prelaunch proof, orphan reconciliation, or cancellation.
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
			}
			if confirmed, obs, _ := observeTerminationInDir("", prelaunch); confirmed || obs != terminationObservationContainerLive {
				t.Fatalf("prelaunch with remote DOCKER_HOST = (%v, %q), want (false, %q)", confirmed, obs, terminationObservationContainerLive)
			}
			if err := removeIsolatedContainers(t.Context(), prelaunch.ID); err == nil || !strings.Contains(err.Error(), "local Docker daemon") {
				t.Fatalf("removeIsolatedContainers error = %v, want local Docker daemon error", err)
			}

			remoteRoot := writeDispatchRepo(t, dispatchRepoConfig{})
			remoteOrphan, err := newDispatchRun(remoteRoot, AgentClaude, "2.1.354", dispatchModeFresh)
			mustNoErr(t, err)
			remoteSess, err := reserveSession(remoteRoot, remoteOrphan, testDispatchSessionRetention)
			mustNoErr(t, err)
			remoteOrphan.Record.Sandbox = SandboxIsolated
			remoteOrphan.Record.IsolatedContainerID = "cid-" + remoteOrphan.Record.ID
			remoteOrphan.Record.ProviderLaunchIntent = true
			remoteOrphan.Record.State = dispatchStateRunning
			remoteOrphan.Record.SupervisorPID = 99999998
			remoteOrphan.Record.SupervisorStartIdentity = "dead-sup"
			remoteOrphan.Record.PID = 99999999
			remoteOrphan.Record.ProcessGroupID = 99999999
			remoteOrphan.Record.ProcessStartIdentity = "dead-proc"
			mustNoErr(t, writeRunRecord(remoteOrphan.Dir, &remoteOrphan.Record))

			recOrphan, err := tryReconcileOrphan(remoteRoot, remoteOrphan.Record)
			mustNoErr(t, err)
			if recOrphan.TerminationConfirmed || recOrphan.TerminationObservation != terminationObservationContainerLive {
				t.Fatalf("reconcile orphan with remote DOCKER_HOST: confirmed=%v obs=%q", recOrphan.TerminationConfirmed, recOrphan.TerminationObservation)
			}
			var cancelOut bytes.Buffer
			cancelErr := Cancel(CancelRequest{Root: remoteRoot, InvocationID: remoteOrphan.Record.ID, Stdout: &cancelOut, Env: os.Environ()})
			if cancelErr == nil || !strings.Contains(cancelErr.Error(), "local Docker daemon") {
				t.Fatalf("Cancel with remote DOCKER_HOST error = %v, want local Docker daemon error", cancelErr)
			}
			var cancelRes Result
			mustNoErr(t, json.Unmarshal(cancelOut.Bytes(), &cancelRes))
			if cancelRes.TerminationConfirmed {
				t.Fatalf("Cancel unexpectedly confirmed termination under remote DOCKER_HOST: %+v", cancelRes)
			}
			stillClaimed, err := loadSession(remoteRoot, remoteSess.Name)
			mustNoErr(t, err)
			if stillClaimed.ActiveRunID != remoteOrphan.Record.ID {
				t.Fatalf("conversation claim released under remote DOCKER_HOST: %+v", stillClaimed)
			}
			if _, err := os.Stat(calledMarker); !os.IsNotExist(err) {
				t.Fatalf("docker CLI was invoked despite remote DOCKER_HOST=%s", remoteHost)
			}
		})
	}

	// 2. Host RunRecord JSON omits isolated fields (byte-for-byte compatible).
	hostBytes, err := json.Marshal(RunRecord{ID: "id", State: dispatchStateCompleted})
	mustNoErr(t, err)
	for _, key := range []string{"sandbox", "isolated_home_id", "isolated_container_id"} {
		if strings.Contains(string(hostBytes), key) {
			t.Fatalf("host RunRecord unexpectedly serialized %q: %s", key, hostBytes)
		}
	}

	// 3. Full runner.go launch-intent, fresh/continuation, cancellation, and orphan recovery with fake docker.
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	fakeDir := t.TempDir()
	stateDir := filepath.Join(fakeDir, "docker-state")
	mustNoErr(t, os.MkdirAll(stateDir, 0o700))
	selfExe, err := os.Executable()
	mustNoErr(t, err)

	fakeClaude := filepath.Join(fakeDir, "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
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
if [ "$mode" = "fresh" ]; then
  echo "turn1-marker" > "$HOME/.claude/projects/marker.txt"
  ans="fresh-ok"
else
  marker="$(cat "$HOME/.claude/projects/marker.txt")"
  ans="resume-ok:$marker"
fi
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$sid"
printf '{"type":"assistant","session_id":"%s","message":{"content":[{"type":"text","text":"%s"}]}}\n' "$sid" "$ans"
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%s","result":"%s"}\n' "$sid" "$ans"
`)

	bridgeHome := filepath.Join(fakeDir, "bhome")
	bridgeMCP := filepath.Join(fakeDir, "bmcp")
	writeExecutable(t, filepath.Join(fakeDir, "docker"), fmt.Sprintf(`#!/bin/sh
set -eu
state=%q
case "$1" in
info) echo "x86_64" ;;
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

	// Fresh isolated credential on host HOME.
	hostHome := t.TempDir()
	expMs := time.Now().Add(time.Hour).UnixMilli()
	writeTestFile(t, filepath.Join(hostHome, ".claude", ".credentials.json"),
		fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-valid","expiresAt":%d,"scopes":["user:inference"]}}`, expMs), 0o600)
	env := append(os.Environ(), "HOME="+hostHome, "PATH="+testPath(fakeDir))

	// Override ProviderPath inside buildIsolatedClaudeCommand? Instead, run through
	// executeProviderWithTermination / Start+RunWorker by letting our fake docker's
	// bridge invoke fakeClaude via a tiny wrapper? Wait: handshake carries /opt/al/bin/claude!
	// Let's test via executeProvider directly with fakeClaude AND via Start/Continue!
	// Even cleaner: fake-claude runs via a tiny command override in executeProvider,
	// OR let's verify Start/Continue persistence + executeProviderWithTermination!
	var startOut bytes.Buffer
	mustNoErr(t, Start(StartOptions{
		Root: root, Agent: AgentClaude, Sandbox: SandboxIsolated, Prompt: "hello",
		Stdout: &startOut, Env: env, launchWorker: noopTestWorkerLauncher(t),
	}))
	var startRes Result
	mustNoErr(t, json.Unmarshal(startOut.Bytes(), &startRes))
	rec, err := loadRunRecord(root, startRes.InvocationID)
	mustNoErr(t, err)
	if rec.Sandbox != SandboxIsolated || rec.IsolatedHomeID == "" {
		t.Fatalf("fresh isolated record missing fields: %+v", rec)
	}
	sess, err := loadSession(root, startRes.Handle)
	mustNoErr(t, err)
	project, err := config.LoadProjectConfig(root)
	mustNoErr(t, err)
	img, cred, err := provisionIsolatedRun(root, rec.ID, AgentClaude, "dev", project, root, env, "")
	mustNoErr(t, err)
	run := &dispatchRun{Record: rec, Dir: filepathForRun(root, rec.ID)}
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
	sess.ProviderSessionID, err = newUUID()
	mustNoErr(t, err)
	cmd, err := buildIsolatedClaudeCommand(project, root, env, env, "", "", false, dispatchModeFresh, sess.ProviderSessionID, sessionOverrides{}, run, img, cred)
	mustNoErr(t, err)
	cmd.Isolated.Handshake.ProviderPath = fakeClaude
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
		Root: root, Handle: startRes.Handle, Sandbox: SandboxHost, Prompt: "turn2", Env: env,
	}), ExitUsage)
	var contOut bytes.Buffer
	mustNoErr(t, Continue(ContinueOptions{
		Root: root, Handle: startRes.Handle, Prompt: "turn2",
		Stdout: &contOut, Env: env, launchWorker: noopTestWorkerLauncher(t),
	}))
	var contRes Result
	mustNoErr(t, json.Unmarshal(contOut.Bytes(), &contRes))
	rec2, err := loadRunRecord(root, contRes.InvocationID)
	mustNoErr(t, err)
	if rec2.Sandbox != SandboxIsolated || rec2.IsolatedHomeID != rec.IsolatedHomeID {
		t.Fatalf("continuation did not inherit isolated home: %+v", rec2)
	}
	run2 := &dispatchRun{Record: rec2, Dir: filepathForRun(root, rec2.ID)}
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run2.Dir) })
	cmd2, err := buildIsolatedClaudeCommand(project, root, env, env, "", "", true, dispatchModeResume, sess.ProviderSessionID, sessionOverrides{}, run2, img, cred)
	mustNoErr(t, err)
	cmd2.Isolated.Handshake.ProviderPath = fakeClaude
	res2, err := executeProvider(cmd2, []byte("turn2"), run2, root, nil, func(string) error { return nil })
	mustNoErr(t, err)
	if res2.Answer != "resume-ok:turn1-marker" {
		t.Fatalf("continuation answer = %q, want resume-ok:turn1-marker", res2.Answer)
	}
	mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: run2, Stdout: io.Discard, Stderr: io.Discard}, res2, sess))

	// Cancellation removes the running container and confirms termination.
	var hangOut bytes.Buffer
	mustNoErr(t, Start(StartOptions{
		Root: root, Agent: AgentClaude, Sandbox: SandboxIsolated, Prompt: "HANG",
		Stdout: &hangOut, Env: env, launchWorker: noopTestWorkerLauncher(t),
	}))
	var hangRes Result
	mustNoErr(t, json.Unmarshal(hangOut.Bytes(), &hangRes))
	hangRec, err := loadRunRecord(root, hangRes.InvocationID)
	mustNoErr(t, err)
	hangRun := &dispatchRun{Record: hangRec, Dir: filepathForRun(root, hangRec.ID)}
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(hangRun.Dir) })
	hangCmd, err := buildIsolatedClaudeCommand(project, root, env, env, "", "", false, dispatchModeFresh, "sess-hang", sessionOverrides{}, hangRun, img, cred)
	mustNoErr(t, err)
	hangCmd.Isolated.Handshake.ProviderPath = fakeClaude
	execDone := make(chan error, 1)
	go func() {
		_, execErr := executeProvider(hangCmd, []byte("HANG"), hangRun, root, nil, func(string) error { return nil })
		execDone <- execErr
	}()
	waitForTestPath(t, filepath.Join(stateDir, "cid-"+hangRec.ID+".run"))
	waitForRunState(t, root, hangRec.ID, dispatchStateRunning, 3*time.Second)
	var cancelOut bytes.Buffer
	mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: hangRec.ID, Stdout: &cancelOut, Env: env}))
	<-execDone
	var cancelRes Result
	mustNoErr(t, json.Unmarshal(cancelOut.Bytes(), &cancelRes))
	if !cancelRes.TerminationConfirmed || cancelRes.State != dispatchStateCancelled {
		t.Fatalf("cancel result = %+v", cancelRes)
	}
	if !isolatedContainersAbsent(hangRec.ID) {
		t.Fatal("container still listed after cancellation")
	}

	// Orphan recovery: dead worker + surviving container stays unconfirmed until Cancel removes it.
	orphanRun, err := newDispatchRun(root, AgentClaude, "2.1.354", dispatchModeFresh)
	mustNoErr(t, err)
	_, err = reserveSession(root, orphanRun, testDispatchSessionRetention)
	mustNoErr(t, err)
	orphanRun.Record.Sandbox = SandboxIsolated
	orphanRun.Record.IsolatedHomeID = rec.IsolatedHomeID
	orphanRun.Record.IsolatedContainerID = "cid-" + orphanRun.Record.ID
	orphanRun.Record.ProviderLaunchIntent = true
	orphanRun.Record.State = dispatchStateRunning
	orphanRun.Record.SupervisorPID = 99999998
	orphanRun.Record.SupervisorStartIdentity = "dead-sup"
	orphanRun.Record.PID = 99999999
	orphanRun.Record.ProcessGroupID = 99999999
	orphanRun.Record.ProcessStartIdentity = "dead-proc"
	mustNoErr(t, writeRunRecord(orphanRun.Dir, &orphanRun.Record))
	writeTestFile(t, filepath.Join(stateDir, "cid-"+orphanRun.Record.ID+".run"), orphanRun.Record.ID, 0o600)

	reconciled, err := tryReconcileOrphan(root, orphanRun.Record)
	mustNoErr(t, err)
	if reconciled.TerminationConfirmed || reconciled.TerminationObservation != terminationObservationContainerLive {
		t.Fatalf("orphan with live container: confirmed=%v obs=%q", reconciled.TerminationConfirmed, reconciled.TerminationObservation)
	}
	var orphanCancelOut bytes.Buffer
	mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: orphanRun.Record.ID, Stdout: &orphanCancelOut, Env: env}))
	var orphanCancel Result
	mustNoErr(t, json.Unmarshal(orphanCancelOut.Bytes(), &orphanCancel))
	if !orphanCancel.TerminationConfirmed {
		t.Fatalf("cancel did not remove orphaned container and confirm termination: %+v", orphanCancel)
	}

	// Failed docker create after container allocation + failed cleanup propagates
	// unproven termination; once Docker recovers, Cancel removes the unrecorded container by label.
	failCreatePath := filepath.Join(stateDir, "fail-create")
	failRMPath := filepath.Join(stateDir, "fail-rm")
	createFailRun, err := newDispatchRun(root, AgentClaude, "2.1.354", dispatchModeFresh)
	mustNoErr(t, err)
	createFailRun.Record.Sandbox = SandboxIsolated
	createFailRun.Record.IsolatedHomeID = rec.IsolatedHomeID
	mustNoErr(t, writeRunRecord(createFailRun.Dir, &createFailRun.Record))
	createFailSess, err := reserveSession(root, createFailRun, testDispatchSessionRetention)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(createFailRun.Dir) })
	createFailCmd, err := buildIsolatedClaudeCommand(project, root, env, env, "", "", false, dispatchModeFresh, "sess-create-fail", sessionOverrides{}, createFailRun, img, cred)
	mustNoErr(t, err)
	writeTestFile(t, failCreatePath, "1", 0o600)
	writeTestFile(t, failRMPath, "1", 0o600)
	_, err = executeProvider(createFailCmd, []byte("hello"), createFailRun, root, nil, func(string) error { return nil })
	var unproven *unprovenProviderTerminationError
	if !errors.As(err, &unproven) {
		t.Fatalf("create failure with failed cleanup error = %T (%v), want unprovenProviderTerminationError", err, err)
	}
	_ = recordDispatchFailure(dispatchExecution{Root: root, Run: createFailRun, Session: createFailSess}, err)
	mustNoErr(t, os.Remove(failCreatePath))
	mustNoErr(t, os.Remove(failRMPath))
	var createCancelOut bytes.Buffer
	mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: createFailRun.Record.ID, Stdout: &createCancelOut, Env: env}))
	var createCancel Result
	mustNoErr(t, json.Unmarshal(createCancelOut.Bytes(), &createCancel))
	if !createCancel.TerminationConfirmed || !isolatedContainersAbsent(createFailRun.Record.ID) {
		t.Fatalf("cancel after create failure did not remove container and confirm: %+v", createCancel)
	}

	// Failed local cmd.Start + transient rm failure clears ProviderLaunchIntent and
	// records non-delivery while retaining IsolatedContainerID; once Docker recovers,
	// Cancel removes the container, confirms termination, and releases the active claim.
	startFailRun, err := newDispatchRun(root, AgentClaude, "2.1.354", dispatchModeFresh)
	mustNoErr(t, err)
	startFailRun.Record.Sandbox = SandboxIsolated
	startFailRun.Record.IsolatedHomeID = rec.IsolatedHomeID
	mustNoErr(t, writeRunRecord(startFailRun.Dir, &startFailRun.Record))
	startFailSess, err := reserveSession(root, startFailRun, testDispatchSessionRetention)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(startFailRun.Dir) })
	startFailCmd, err := buildIsolatedClaudeCommand(project, root, env, env, "", "", false, dispatchModeFresh, "sess-start-fail", sessionOverrides{}, startFailRun, img, cred)
	mustNoErr(t, err)
	writeTestFile(t, failRMPath, "1", 0o600)
	missingDocker := func(_ string, args ...string) *exec.Cmd {
		return exec.Command(filepath.Join(fakeDir, "no-such-docker"), args...)
	}
	_, startErr := executeProvider(startFailCmd, []byte("hello"), startFailRun, root, missingDocker, func(string) error { return nil })
	if !errors.As(startErr, &unproven) {
		t.Fatalf("start failure with failed cleanup error = %T (%v), want unprovenProviderTerminationError", startErr, startErr)
	}
	_ = recordDispatchFailure(dispatchExecution{Root: root, Run: startFailRun, Session: startFailSess}, startErr)
	failedRec, err := loadRunRecord(root, startFailRun.Record.ID)
	mustNoErr(t, err)
	if failedRec.ProviderLaunchIntent || failedRec.PromptDelivery != promptNotDelivered || failedRec.IsolatedContainerID != "cid-"+startFailRun.Record.ID || failedRec.TerminationConfirmed {
		t.Fatalf("post-start-failure record = %+v", failedRec)
	}
	mustNoErr(t, os.Remove(failRMPath))
	var startCancelOut bytes.Buffer
	mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: startFailRun.Record.ID, Stdout: &startCancelOut, Env: env}))
	var startCancel Result
	mustNoErr(t, json.Unmarshal(startCancelOut.Bytes(), &startCancel))
	if !startCancel.TerminationConfirmed || startCancel.PromptDelivery != promptNotDelivered || !isolatedContainersAbsent(startFailRun.Record.ID) {
		t.Fatalf("cancel after transient start-failure cleanup = %+v", startCancel)
	}
	releasedSess, err := loadSession(root, startFailSess.Name)
	mustNoErr(t, err)
	if releasedSess.ActiveRunID != "" {
		t.Fatalf("conversation claim not released after recovery cancel: %+v", releasedSess)
	}
}

func noopTestWorkerLauncher(t *testing.T) workerLauncher {
	t.Helper()
	return func(_, _, _ string) (launchedWorker, error) {
		r, w, err := os.Pipe()
		if err != nil {
			return launchedWorker{}, err
		}
		t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
		return launchedWorker{gate: w, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
}

func TestIsolatedLiveDockerContract(t *testing.T) {
	arch, err := localDockerArch(t.Context())
	if err != nil {
		t.Skipf("Docker daemon unavailable: %v", err)
	}
	const baseDebian = "docker.io/library/debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c"
	if versiondispatch.NoNetwork() {
		ids, lsErr := runDocker(t.Context(), nil, "image", "ls", "-q", "--no-trunc", baseDebian)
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
	buildWG.Add(2)
	go func() { defer buildWG.Done(); alErr = buildGo(alBin, "../../cmd/al") }()
	go func() { defer buildWG.Done(); probeErr = buildGo(probeBin, probeSrc) }()
	buildWG.Wait()
	mustNoErr(t, alErr)
	mustNoErr(t, probeErr)

	tag := "al-isolated-test:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	dockerfile := fmt.Sprintf("FROM %s\nRUN mkdir -p /home/agent /workspace /run/al-isolated /run/al-session /opt/al/bin\nCOPY --chmod=0755 claude al /opt/al/bin/\nWORKDIR /workspace\n", baseDebian)
	mustNoErr(t, dockerBuild(t.Context(), tag, arch, dockerfile, buildDir, map[string]string{"claude": probeBin, "al": alBin}))
	t.Cleanup(func() { _, _ = runDocker(context.Background(), nil, "image", "rm", "-f", tag) })
	imgID, err := runDocker(t.Context(), nil, "image", "ls", "-q", "--no-trunc", "--filter", "reference="+tag)
	mustNoErr(t, err)

	// Host echo server wired behind the single-host CONNECT proxy for api.anthropic.com:443.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	mustNoErr(t, err)
	t.Cleanup(func() { _ = echoLn.Close() })
	go func() {
		for {
			c, aerr := echoLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				b, _ := io.ReadAll(conn)
				_, _ = conn.Write(append([]byte("proxied:"), b...))
			}(c)
		}
	}()
	testProxy := newIsolatedConnectProxy("api.anthropic.com")
	testProxy.lookupNetIP = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	testProxy.dialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, echoLn.Addr().String())
	}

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
	img := isolatedImage{ImageID: strings.TrimSpace(imgID), ProviderVersion: "2.1.354", Arch: arch}

	runTurn := func(mode, prompt string) (executionResult, RunRecord) {
		run, rerr := newDispatchRun(root, AgentClaude, "2.1.354", mode)
		mustNoErr(t, rerr)
		t.Cleanup(func() {
			_ = removeIsolatedContainers(context.Background(), run.Record.ID)
			_ = removeSessionMCPRuntimeDir(run.Dir)
		})
		run.Record.Sandbox = SandboxIsolated
		run.Record.IsolatedHomeID = homeID
		mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
		cmd, cerr := buildIsolatedClaudeCommand(project, root, os.Environ(), os.Environ(), "", "", false, mode, sid, sessionOverrides{MCP: []SessionMCPServer{mcpServer}}, run, img, cred)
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
	if res1.Answer != "turn1-verified" || !rec1.TerminationConfirmed || !isolatedContainersAbsent(rec1.ID) {
		t.Fatalf("turn 1 failed: answer=%q confirmed=%v absent=%v", res1.Answer, rec1.TerminationConfirmed, isolatedContainersAbsent(rec1.ID))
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
	if res2.Answer != "turn2-verified:persisted-across-turns" || !rec2.TerminationConfirmed || !isolatedContainersAbsent(rec2.ID) {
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

func connectProxy(req string) (string, net.Conn, *bufio.Reader) {
	c, err := net.DialTimeout("tcp", "127.0.0.1:3128", 5*time.Second)
	if err != nil {
		fail("dial proxy: %v", err)
	}
	if _, err := io.WriteString(c, req); err != nil {
		fail("write proxy req: %v", err)
	}
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil {
		fail("read proxy status: %v", err)
	}
	for {
		h, err := br.ReadString('\n')
		if err != nil || h == "\r\n" || h == "\n" {
			break
		}
	}
	return line, c, br
}

func main() {
	promptBytes, _ := io.ReadAll(os.Stdin)
	prompt := strings.TrimSpace(string(promptBytes))
	var sid, mode string
	mode = "fresh"
	for i := 1; i < len(os.Args); i++ {
		if os.Args[i] == "--session-id" && i+1 < len(os.Args) {
			sid = os.Args[i+1]
		}
		if os.Args[i] == "--resume" && i+1 < len(os.Args) {
			sid = os.Args[i+1]
			mode = "resume"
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
	if st, c, _ := connectProxy("CONNECT evil.example:443 HTTP/1.1\r\nHost: evil.example:443\r\n\r\n"); !strings.Contains(st, "403") {
		_ = c.Close()
		fail("evil host status = %q", st)
	} else {
		_ = c.Close()
	}
	if st, c, _ := connectProxy("CONNECT api.anthropic.com:80 HTTP/1.1\r\nHost: api.anthropic.com:80\r\n\r\n"); !strings.Contains(st, "403") {
		_ = c.Close()
		fail("port 80 status = %q", st)
	} else {
		_ = c.Close()
	}
	st, c, br := connectProxy("CONNECT api.anthropic.com:443 HTTP/1.1\r\nHost: api.anthropic.com:443\r\n\r\n")
	if !strings.Contains(st, "200") {
		fail("allowed host status = %q", st)
	}
	_, _ = io.WriteString(c, "ping-tls")
	_ = c.(*net.TCPConn).CloseWrite()
	echoed, _ := io.ReadAll(br)
	_ = c.Close()
	if string(echoed) != "proxied:ping-tls" {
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
	if mode == "fresh" {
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

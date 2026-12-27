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
	"io/fs"
	"net"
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

	"github.com/conn-castle/agent-layer/internal/agentdispatch/connectproxy"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/connectproxy/proxytest"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolateddocker"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedimage"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedsession"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/providerauth"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

func TestIsolatedPinnedProviderVersion(t *testing.T) {
	for _, target := range targetRegistry() {
		version, err := isolatedPinnedProviderVersion(target.Name)
		require.NoError(t, err, target.Name)
		if target.Name == AgentMuse {
			require.Equal(t, "1.5.1", version)
		}
	}
	for _, bad := range []string{"", "latest", "0.0.1"} {
		_, err := validateIsolatedVersion(AgentClaude, bad)
		requireDispatchExitCode(t, err, ExitUnavailable)
	}
}

func TestIsolatedAllowedHost(t *testing.T) {
	for _, target := range targetRegistry() {
		for _, apiKey := range []bool{false, true} {
			if host, err := isolatedAllowedHost(target.Name, apiKey); err != nil || host == "" {
				t.Fatalf("provider %s (api_key=%t) allowed host: %q, %v", target.Name, apiKey, host, err)
			}
		}
	}
}

func TestIsolatedMuxHalfCloseMCPRelayAndChildKill(t *testing.T) {
	dir := t.TempDir()
	homeDir := filepath.Join(dir, "home")
	sessDir := filepath.Join(dir, "session")
	// Unix domain socket paths are kernel-limited (104 bytes on macOS, 108 on Linux),
	// which long t.TempDir() + test names can exceed.
	mcpDir, err := os.MkdirTemp("/tmp", "al-mcp-")
	mustNoErr(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(mcpDir) })
	mustNoErr(t, os.MkdirAll(sessDir, 0o700))

	// Stub host MCP wrapper script that echoes stdin lines with a prefix.
	fakeAl := filepath.Join(dir, "fake-al")
	writeExecutable(t, fakeAl, "#!/bin/sh\nsed 's/^/mcp-reply:/'\n")

	// Provider script: verify credential 0600, session symlink, MCP socket relay,
	// environment isolation, stdin EOF half-close, and custom exit code 7.
	t.Setenv("AL_TEST_BRIDGE_SECRET", "leaked")
	selfExe, err := os.Executable()
	mustNoErr(t, err)
	sockPath := isolatedbridge.MCPSocketPath(mcpDir, "tools")
	provider := filepath.Join(dir, "provider.sh")
	writeExecutable(t, provider, fmt.Sprintf(`#!/bin/sh
set -eu
[ -z "${AL_TEST_BRIDGE_SECRET+x}" ]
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
	cfg := isolatedbridge.Config{HomeDir: homeDir, HomeSeedDir: seedDir, WorkDir: dir, SessionMountDir: sessDir, MCPSocketDir: mcpDir, ProxyListenAddr: "127.0.0.1:0"}
	serve := func(stderr io.Writer) (net.Conn, <-chan int) {
		client, server := net.Pipe()
		done := make(chan int, 1)
		go func() { done <- isolatedbridge.Serve(t.Context(), cfg, server, stderr) }()
		return client, done
	}

	// Reject unsafe paths before seeding the home or exposing credentials.
	for _, bad := range []isolatedbridge.Handshake{
		{ProviderPath: "sh"},
		{ProviderPath: "/bin/sh", SessionSubdir: ".claude/projects", CredentialRelPath: ".claude/projects/.credentials.json"},
		{ProviderPath: "/bin/sh", SessionSubdir: "."},
		{ProviderPath: "/bin/sh", CredentialRelPath: "."},
		{ProviderPath: "/bin/sh", CredentialRelPath: "../escape"},
	} {
		bad.CredentialBytes = []byte("private-credential")
		client, done := serve(nil)
		in, out := io.Pipe()
		_, err := isolatedbridge.StartHost(t.Context(), client, isolatedbridge.HostConfig{Handshake: bad, Stdin: in, Stdout: out})
		require.ErrorContains(t, err, "isolated container bridge setup failed: ")
		require.NotContains(t, err.Error(), "private-credential")
		require.Equal(t, 1, <-done)
		require.NoDirExists(t, homeDir)
		require.NoFileExists(t, filepath.Join(dir, "escape"))
	}

	unexpectedStop := func() { t.Error("unexpected mux stop request") }
	unexpected := func(err error) { t.Errorf("unexpected mux failure: %v", err) }
	startMux := func(
		ctx context.Context, handshake isolatedbridge.Handshake, wrapper string, input io.ReadCloser, requestStop func(),
	) (*os.File, *isolatedbridge.Host, <-chan int) {
		t.Helper()
		client, done := serve(os.Stderr)
		out, writer, err := os.Pipe()
		mustNoErr(t, err)
		t.Cleanup(func() { _ = out.Close() })
		cfg := isolatedbridge.HostConfig{
			Handshake: handshake, Proxy: connectproxy.New("api.anthropic.com"),
			Stdin: input, Stdout: writer, RequestStop: requestStop, OutputError: unexpected,
		}
		if wrapper != "" {
			cfg.MCPCommand = func(server string) *exec.Cmd {
				return exec.CommandContext(context.Background(), wrapper, server)
			}
		}
		host, err := isolatedbridge.StartHost(ctx, client, cfg)
		mustNoErr(t, err)
		return out, host, done
	}
	start := func(handshake isolatedbridge.Handshake, wrapper string) (*os.File, func() int) {
		ctx, cancel := context.WithCancel(t.Context())
		out, host, done := startMux(ctx, handshake, wrapper, io.NopCloser(strings.NewReader("hello-prompt")), unexpectedStop)
		stop := sync.OnceValue(func() int {
			stopped := make(chan int, 1)
			go func() {
				cancel()
				if _, inputErr := host.Finish(); inputErr != nil {
					unexpected(inputErr)
				}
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
	outR, stop := start(isolatedbridge.Handshake{ // #nosec G101 -- synthetic credential.
		CredentialRelPath: ".claude/.credentials.json", CredentialBytes: []byte(`{"ok":true}`),
		SessionSubdir: ".claude/projects", ProviderPath: provider, AllowedMCPServers: []string{"tools"},
		ExtraEnv: []string{"HOME=/escape"},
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

	rpcInput := func(data string) *os.File {
		r, w, err := os.Pipe()
		mustNoErr(t, err)
		go func() { _, _ = io.WriteString(w, data); _ = w.Close() }()
		return r
	}
	// The reply fits in yamux but backs up the stdout pipe. Cleanup after a
	// successful exit must leave it available to a slow reader.
	echoCtx, cancelEcho := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelEcho()
	final := strings.Repeat("x", 128<<10) + "final\n"
	echo, host, done := startMux(echoCtx, isolatedbridge.Handshake{ProviderPath: "/bin/cat"}, "", rpcInput(final), unexpectedStop)
	require.Zero(t, <-done)
	cancelEcho()
	mustNoErr(t, echo.SetReadDeadline(time.Now().Add(3*time.Second)))
	replyRPC, err := io.ReadAll(echo)
	mustNoErr(t, err)
	require.Equal(t, len(final), len(replyRPC))
	require.Equal(t, final, string(replyRPC))
	drained, inputErr := host.Finish()
	mustNoErr(t, inputErr)
	require.True(t, drained)

	// Exit after one line with more than a full yamux window still pending.
	input := "private-input\n" + strings.Repeat("x", 2<<20)
	earlyExit := isolatedbridge.Handshake{ProviderPath: "/bin/sh", ProviderArgs: []string{"-c", "read -r line"}}
	for _, source := range []io.ReadCloser{io.NopCloser(strings.NewReader(input)), rpcInput(input)} {
		out, host, done := startMux(t.Context(), earlyExit, "", source, unexpectedStop)
		mustNoErr(t, out.SetReadDeadline(time.Now().Add(3*time.Second)))
		_, err := io.ReadAll(out)
		mustNoErr(t, err)
		drained, failure := host.Finish()
		require.ErrorContains(t, failure, "isolated provider input")
		require.NotContains(t, failure.Error(), "private-input")
		require.True(t, drained)
		require.Zero(t, <-done)
	}

	// A local read failure must request a stop without exposing its cause.
	broken, writer := io.Pipe()
	mustNoErr(t, writer.CloseWithError(errors.New("private-input")))
	stopRequested := false
	_, host, done = startMux(t.Context(), isolatedbridge.Handshake{ProviderPath: "/bin/cat"}, "", broken, func() { stopRequested = true })
	_, inputErr = host.Finish()
	require.True(t, stopRequested)
	require.EqualError(t, inputErr, "isolated provider input transfer failed after 0 bytes")
	<-done

	// Child process group is killed promptly when the mux closes.
	pidFile := filepath.Join(dir, "child.pid")
	sleeper := filepath.Join(dir, "sleep.sh")
	writeExecutable(t, sleeper, fmt.Sprintf("#!/bin/sh\necho $$ > %q\nsleep 60\n", pidFile))
	ctx, cancel := context.WithCancel(t.Context())
	_, host, done = startMux(ctx, isolatedbridge.Handshake{ProviderPath: sleeper}, "", io.NopCloser(strings.NewReader(input)), unexpectedStop)
	waitForTestPath(t, pidFile)
	pid, err := strconv.Atoi(strings.TrimSpace(readTestFile(t, pidFile)))
	mustNoErr(t, err)
	cancel()
	drained, inputErr = host.Finish()
	mustNoErr(t, inputErr)
	require.False(t, drained)
	require.NotZero(t, <-done)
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
		_, stop := start(isolatedbridge.Handshake{ProviderPath: sleeper, AllowedMCPServers: []string{"tools"}}, wrapper)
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
	// A socket alone cannot launch a server without a staged wrapper.
	denied, stopDenied := request("")
	response, err := io.ReadAll(denied)
	mustNoErr(t, err)
	require.Empty(t, response)
	stopDenied()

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
	_, stopHalfClosed := start(isolatedbridge.Handshake{ProviderPath: proxySleeper}, "")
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

	// Keep all 32 wrapper slots busy. The next request must close without
	// launching a wrapper, even while the other connections remain open.
	blockingMCP := filepath.Join(dir, "blocking-mcp")
	writeExecutable(t, blockingMCP, "#!/bin/sh\necho ready\nexec cat >/dev/null\n")
	_, stopCap := start(isolatedbridge.Handshake{ProviderPath: sleeper, AllowedMCPServers: []string{"tools"}}, blockingMCP)
	for i := range 33 {
		conn, err := net.Dial("unix", sockPath)
		mustNoErr(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		mustNoErr(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
		line, err := bufio.NewReader(conn).ReadString('\n')
		if i == 32 {
			require.ErrorIs(t, err, io.EOF)
			require.Empty(t, line)
		} else {
			mustNoErr(t, err)
			require.Equal(t, "ready\n", line)
		}
	}
	stopCap()
}

// failSignal reports a failed write after giving the session time to close.
type failSignal struct {
	io.WriteCloser
	failed chan struct{}
}

func (w *failSignal) Write(p []byte) (int, error) {
	n, err := w.WriteCloser.Write(p)
	if err != nil {
		time.AfterFunc(20*time.Millisecond, func() { close(w.failed) })
	}
	return n, err
}

// A provider can exit before a busy host sends its input or reads its output.
// The failed input write must not discard that output or wait forever for EOF.
func TestIsolatedMuxKeepsOutputWhenInputWriteFails(t *testing.T) {
	for name, stdoutHeldOpen := range map[string]bool{"stdout closes": false, "helper holds stdout open": true} {
		t.Run(name, func(t *testing.T) {
			bridgeIn, hostOut := io.Pipe()
			bridgeOutput, bridgeOut := io.Pipe()
			hostIn, relay := io.Pipe()
			stdout, stdoutWrite := io.Pipe()
			input, inputWrite, err := os.Pipe()
			mustNoErr(t, err)
			t.Cleanup(func() { _ = errors.Join(relay.Close(), stdout.Close(), input.Close(), inputWrite.Close()) })
			cfg := isolatedbridge.Config{HomeDir: t.TempDir(), ProxyListenAddr: "127.0.0.1:0"}
			go isolatedbridge.Serve(t.Context(), cfg, &isolatedbridge.Stdio{ReadCloser: bridgeIn, WriteCloser: bridgeOut}, nil)
			signal := &failSignal{WriteCloser: hostOut, failed: make(chan struct{})}
			go func() {
				// Hold the provider's output until the bridge exits and input fails.
				var held bytes.Buffer
				buf := make([]byte, 4096)
				for err := error(nil); err == nil; {
					var n int
					n, err = bridgeOutput.Read(buf)
					if held.Len() > 0 || bytes.Contains(buf[:n], []byte("kept")) {
						held.Write(buf[:n])
					} else {
						_, _ = relay.Write(buf[:n])
					}
				}
				_, _ = io.WriteString(inputWrite, "late")
				select {
				case <-signal.failed:
				case <-t.Context().Done():
				}
				_, _ = held.WriteTo(relay)
				if !stdoutHeldOpen {
					_ = relay.Close()
				}
			}()
			host, err := isolatedbridge.StartHost(t.Context(), &isolatedbridge.Stdio{ReadCloser: hostIn, WriteCloser: signal}, isolatedbridge.HostConfig{
				Handshake: isolatedbridge.Handshake{ProviderPath: "/bin/sh", ProviderArgs: []string{"-c", "printf kept"}},
				Stdin:     input, Stdout: stdoutWrite,
				RequestStop: func() { t.Error("disconnect requested provider termination") },
				OutputError: func(err error) { t.Error(err) },
			})
			mustNoErr(t, err)
			out, err := io.ReadAll(stdout)
			mustNoErr(t, err)
			require.Equal(t, "kept", string(out))
			drained, failure := host.Finish()
			require.ErrorContains(t, failure, "isolated provider input")
			require.True(t, drained, "drain confirmation was lost")
		})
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
	run, err := newDispatchRun(root, AgentClaude, isolatedimage.PinnedVersion(AgentClaude), dispatchModeFresh)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
	run.Record.Sandbox = SandboxIsolated
	run.Record.IsolatedHomeID = homeID
	cred := providerauth.IsolatedCredential{RelativePath: ".claude/.credentials.json"}
	img := isolatedimage.Image{ImageID: "sha256:abc123", ProviderVersion: isolatedimage.PinnedVersion(AgentClaude), Arch: "amd64", DaemonID: "daemon-1"}
	mcpSrv := SessionMCPServer{Name: "my-tool", Command: "/bin/echo", Env: map[string]string{"SECRET_TOKEN": "top-secret"}}
	claudeTarget, _ := lookupTarget(AgentClaude)
	childEnv := append(os.Environ(), "AL_RUN_ID="+run.Record.ID)

	// Fresh without --allow-skill: disables slash commands & setting sources, only session MCP allowedTools.
	// Configured reasoning_effort is preserved even when agent_specific.effortLevel is present.
	project.Config.Agents.Claude.ReasoningEffort = "high"
	project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{"effortLevel": "medium"}
	subDir := filepath.Join(root, "sub")
	mustNoErr(t, os.MkdirAll(subDir, 0o700))
	cmd, err := buildIsolatedProviderCommand(claudeTarget, project, subDir, os.Environ(), childEnv, []byte("hello"), "claude-sonnet", "", false, dispatchModeFresh, "sess-1", sessionOverrides{MCP: []SessionMCPServer{mcpSrv}}, run, img, cred)
	mustNoErr(t, err)
	if cmd.WorkDir != subDir {
		t.Fatalf("isolated command WorkDir = %q, want %q", cmd.WorkDir, subDir)
	}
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
	seededSkills := filepath.Join(rtDir, isolatedConfigSubdir, isolatedbridge.HomeSeedSubdir, ".claude", "skills")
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
		if mode == dispatchModeResume {
			run.Record.PreviousRunID = sessionID
		}
		if mode == dispatchModeFork {
			run.Record.Fork = &forkSource{SessionID: "parent-sess", Checkpoint: "cut-1"}
		}
		target, _ := lookupTarget(agent)
		cmd, err := buildIsolatedProviderCommand(target, project, root, os.Environ(), os.Environ(), []byte("hello"), "", "", false, mode, sessionID,
			overrides, run, isolatedimage.Image{ImageID: "sha256:abc123", DaemonID: "daemon-1"}, providerauth.IsolatedCredential{RelativePath: "login.json"})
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
			// The isolated Grok prompt index reads /workspace history from SessionDir and
			// rejects FIFOs and symlinks at any component, even ones that stay inside it.
			sessions := filepath.Join(launch.SessionDir, "%2Fworkspace")
			hist := filepath.Join(sessions, sessionID, "chat_history.jsonl")
			for _, path := range []string{hist, filepath.Join(sessions, "other", "chat_history.jsonl")} {
				writeTestFile(t, path, `{"type":"user","prompt_index":2}`+"\n", 0o600)
			}
			idx, idxErr := grokPromptIndex(cmd, root, sessionID)
			mustNoErr(t, idxErr)
			require.Equal(t, 2, idx)
			for _, plant := range []func() error{
				func() error { return os.Symlink(filepath.Join(sessions, "other", "chat_history.jsonl"), hist) },
				func() error { return os.Symlink("../other/chat_history.jsonl", hist) },
				func() error { return syscall.Mkfifo(hist, 0o600) },
				func() error {
					return errors.Join(os.Remove(filepath.Dir(hist)), os.Symlink("other", filepath.Dir(hist)))
				},
			} {
				mustNoErr(t, os.Remove(hist))
				mustNoErr(t, plant())
				_, idxErr = grokPromptIndex(cmd, root, sessionID)
				require.Error(t, idxErr)
			}
			mustNoErr(t, os.RemoveAll(sessions))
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
	dockerLog, liveMarker := filepath.Join(dockerDir, "docker.log"), filepath.Join(dockerDir, "helper.live")
	hangMarker, failRM, swapMarker := filepath.Join(dockerDir, "hang-fork"), filepath.Join(dockerDir, "fail-rm"), filepath.Join(dockerDir, "swap-sessions")
	fakeDocker := t.TempDir()
	writeExecutable(t, filepath.Join(fakeDocker, "docker"), fmt.Sprintf(`#!/bin/sh
echo "$@" >> %[1]q
case "$1" in
  info) if [ "${3:-}" = "{{.ID}}" ]; then echo daemon-1; else printf 'x86_64\ndaemon-1\n\n'; fi ;;
  image) echo sha256:abc123 ;;
  create) touch %[2]q; echo helper-id ;;
  start)
    if [ -f %[3]q ]; then touch %[3]q.started; exec sleep 60; fi
    while IFS= read -r line; do
      case "$line" in
        *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":1,"result":{"schema":{"version":1}}}\n' ;;
        *'"method":"session/fork"'*)
          m=$(sed -nE 's|.*src=([^,]+),dst=/run/al-isolated/muse-data/muse .*|\1|p' %[1]q | tail -n 1)
          mkdir "$m/.fork-staging" && echo child > "$m/.fork-staging/log" && ln "$m/.fork-staging/log" "$m/sessions/child"
          if [ -f %[5]q ]; then mv "$m/sessions" "$m/moved" && ln -s /tmp "$m/sessions"; fi
          cid=$(printf '%%s' "$line" | sed -E 's/.*"commandId":"([^"]+)".*/\1/')
          printf '{"jsonrpc":"2.0","id":2,"result":{"session":{"sessionId":"22222222-2222-4222-8222-222222222222","forkedFrom":{"sessionId":"parent-sess","commandId":"%%s","cutExplicit":true}}}}\n' "$cid" ;;
      esac
    done ;;
  ps) [ -f %[2]q ] && echo helper-id; exit 0 ;;
  rm) if [ -f %[4]q ]; then echo "rm failed" >&2; exit 1; fi; rm -f %[2]q ;;
esac
`, dockerLog, liveMarker, hangMarker, failRM, swapMarker))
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
	require.NotContains(t, created, isolatedbridge.ConfigDir)
	require.NotContains(t, created, "--mcp-socket")
	// Docker client proxy settings are blanked in the helper and the provider container alike.
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "FTP_PROXY", "ftp_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		require.Contains(t, created, "--env "+name+"= ")
		require.Contains(t, create+" ", "--env "+name+"= ")
	}
	require.Equal(t, []string{"docker", "start", "-ai", "helper-id"}, serve.Args)

	// An isolated Muse fork runs in an offline helper container that is removed before the child prompt.
	museTarget, _ := lookupTarget(AgentMuse)
	fork := func() (*dispatchRun, func() (string, error)) {
		run, rerr := newDispatchRun(root, AgentMuse, "1.5.1", dispatchModeFork)
		mustNoErr(t, rerr)
		homeID, uerr := newUUID()
		mustNoErr(t, uerr)
		run.Record.Sandbox, run.Record.IsolatedHomeID = SandboxIsolated, homeID
		run.Record.Fork = &forkSource{ForkOrigin: ForkOrigin{Handle: "parent", InvocationID: launch.RunID}, SessionID: "parent-sess", Checkpoint: "turn-1"}
		mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
		_, rerr = reserveSession(root, run, testDispatchSessionRetention)
		mustNoErr(t, rerr)
		return run, func() (string, error) {
			return materializeFork(dispatchExecution{Root: root, Project: project, Target: museTarget, Run: run, Env: os.Environ()}, isolatedimage.Image{ImageID: "sha256:abc123", DaemonID: "daemon-1"})
		}
	}
	forkRun, materialize := fork()
	forkSessions, err := ensureIsolatedSessionDir(root, forkRun.Record.IsolatedHomeID)
	mustNoErr(t, err)
	writeTestFile(t, filepath.Join(forkSessions, "parent"), "parent\n", 0o600)
	childID, err := materialize()
	mustNoErr(t, err)
	require.Equal(t, "22222222-2222-4222-8222-222222222222", childID)
	require.Empty(t, forkRun.Record.IsolatedContainerID)
	for _, want := range []string{
		"--name al-isolated-" + forkRun.Record.ID + "-muse-fork", "rm -f helper-id", "dst=/run/al-isolated/muse-data/muse ",
		"--tmpfs /run/al-isolated/muse-data/muse/skills:", "--tmpfs /run/al-isolated/muse-data/muse/plugins:",
	} {
		require.Contains(t, readTestFile(t, dockerLog), want)
	}
	// The helper linked the child out of .fork-staging on the same mount as the
	// seeded sessions, and only the session directory outlives it.
	require.Equal(t, "parent\n", readTestFile(t, filepath.Join(forkSessions, "parent")))
	require.Equal(t, "child\n", readTestFile(t, filepath.Join(forkSessions, "child")))
	require.NoDirExists(t, filepath.Join(forkSessions, ".fork-staging"))
	leftovers, err := filepath.Glob(filepath.Join(forkRun.Dir, ".muse-fork-*"))
	mustNoErr(t, err)
	require.Empty(t, leftovers)

	// A helper that swaps sessions/ for a symlink fails the fork without
	// destroying the seeded session directory, and cleans up its staging dir.
	writeTestFile(t, swapMarker, "1", 0o600)
	swapRun, materializeSwap := fork()
	swapSessions, err := ensureIsolatedSessionDir(root, swapRun.Record.IsolatedHomeID)
	mustNoErr(t, err)
	writeTestFile(t, filepath.Join(swapSessions, "parent"), "parent\n", 0o600)
	_, err = materializeSwap()
	require.ErrorContains(t, err, "symlink")
	require.Equal(t, "parent\n", readTestFile(t, filepath.Join(swapSessions, "parent")))
	_, statErr := os.Lstat(filepath.Join(swapSessions, "child"))
	require.ErrorIs(t, statErr, fs.ErrNotExist)
	leftovers, err = filepath.Glob(filepath.Join(swapRun.Dir, ".muse-fork-*"))
	mustNoErr(t, err)
	require.Empty(t, leftovers)
	mustNoErr(t, os.Remove(swapMarker))

	// A startup failure (fenced run) leaves the seeded session directory intact
	// and cleans up its staging directory.
	fencedRun, materializeFenced := fork()
	fencedSessions, err := ensureIsolatedSessionDir(root, fencedRun.Record.IsolatedHomeID)
	mustNoErr(t, err)
	writeTestFile(t, filepath.Join(fencedSessions, "parent"), "parent\n", 0o600)
	fencedRun.Record.LaunchFenced = true
	mustNoErr(t, writeRunRecord(fencedRun.Dir, &fencedRun.Record))
	_, err = materializeFenced()
	require.ErrorContains(t, err, "fenced")
	require.Equal(t, "parent\n", readTestFile(t, filepath.Join(fencedSessions, "parent")))
	leftovers, err = filepath.Glob(filepath.Join(fencedRun.Dir, ".muse-fork-*"))
	mustNoErr(t, err)
	require.Empty(t, leftovers)

	// Cancelling while the helper runs yields no child session and confirms
	// termination only after the helper container is removed.
	cancelRun, materialize := fork()
	cancelRunID := cancelRun.Record.ID
	writeTestFile(t, hangMarker, "1", 0o600)
	writeTestFile(t, failRM, "1", 0o600)
	forkDone := make(chan error, 1)
	go func() {
		_, ferr := materialize()
		forkDone <- ferr
	}()
	waitForTestPath(t, hangMarker+".started")
	waitForRunState(t, root, cancelRunID, dispatchStateRunning, 3*time.Second)
	var cancelOut bytes.Buffer
	require.Error(t, Cancel(CancelRequest{Root: root, InvocationID: cancelRunID, Stdout: &cancelOut, Env: os.Environ()}))
	require.False(t, decodeResultJSON(t, cancelOut.Bytes()).TerminationConfirmed)
	require.Error(t, <-forkDone)
	mustNoErr(t, os.Remove(failRM))
	cancelOut.Reset()
	mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: cancelRunID, Stdout: &cancelOut, Env: os.Environ()}))
	confirmed := decodeResultJSON(t, cancelOut.Bytes())
	require.Equal(t, dispatchStateCancelled, confirmed.State)
	require.True(t, confirmed.TerminationConfirmed)
	require.Equal(t, promptNotDelivered, confirmed.PromptDelivery)

	// runForkHost itself refuses isolated non-Muse targets even if called directly.
	codexTarget, _ := lookupTarget(AgentCodex)
	_, err = runForkHost(dispatchExecution{Root: root, Project: project, Target: codexTarget, Run: forkRun, Env: os.Environ()}, forkRun.Record.Fork, isolatedimage.Image{ImageID: "sha256:abc123", DaemonID: "daemon-1"})
	requireDispatchExitCode(t, err, ExitUnavailable)

	// Isolated start writes its stderr identity before provisioning fails, and an isolated
	// Muse fork checks credential freshness only after materializeFork finishes.
	mustNoErr(t, os.Remove(hangMarker))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("MUSE_API_KEY", "")
	t.Setenv("MUSE_API_BASE_URL", "")
	bridgeBin := filepath.Join(filepath.Dir(dockerLog), "fake-al")
	writeExecutable(t, bridgeBin, "#!/bin/sh\nexit 0\n")
	t.Setenv("AL_ISOLATED_BRIDGE_BIN", bridgeBin)
	credRun, _ := fork()
	credSess, err := loadSession(root, credRun.Record.Name)
	mustNoErr(t, err)
	var credStderr bytes.Buffer
	require.Error(t, executeDispatch(dispatchExecution{
		Root: root, WorkDir: root, Project: project, Target: museTarget, Version: "1.5.1", ALVersion: "dev",
		Prompt: []byte("p"), Mode: dispatchModeFork, Run: credRun, Session: credSess,
		Stdout: io.Discard, Stderr: &credStderr, Env: os.Environ(),
	}))
	require.Contains(t, credStderr.String(), "["+credSess.Name+"]")
	require.Contains(t, readTestFile(t, dockerLog), "--name al-isolated-"+credRun.Record.ID+"-muse-fork")

	// Once cancellation has fenced the run, no further helper container is created.
	record, err := loadRunRecord(root, launch.RunID)
	mustNoErr(t, err)
	record.LaunchFenced = true
	mustNoErr(t, writeRunRecord(launch.RunDir, &record))
	_, _, err = isolatedMuseServeCommand(t.Context(), cmd, root)
	require.ErrorContains(t, err, "launch is fenced")
	require.Equal(t, 5, strings.Count(readTestFile(t, dockerLog), "create "))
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
		RunEvidence: dispatchcontract.RunEvidence{
			ID: "run", Agent: AgentCodex, Mode: dispatchModeFresh, State: dispatchStateCompleted, ProviderSessionID: "t1",
		},
		Sandbox: SandboxIsolated, TerminationConfirmed: true, PromptDelivery: promptDelivered,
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
	run, err := newDispatchRun(root, AgentClaude, isolatedimage.PinnedVersion(AgentClaude), dispatchModeFresh)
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
		{"launched/unrecorded-daemon", dockerStub("daemon-1", "exit 0"), true, true, false, "", false, terminationObservationContainerLive},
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
				RunEvidence:    dispatchcontract.RunEvidence{ID: "00000000-0000-4000-8000-000000000001"},
				Sandbox:        SandboxIsolated,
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
		run, err := newDispatchRun(root, AgentClaude, isolatedimage.PinnedVersion(AgentClaude), dispatchModeFresh)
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
		writeTestFile(t, filepath.Join(rtDir, "session-mcp-procs.json"), "{bad-json", 0o600)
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
			t.Setenv("DOCKER_HOST", remoteHost)

			prelaunch := RunRecord{
				RunEvidence:    dispatchcontract.RunEvidence{ID: "00000000-0000-4000-8000-000000000002"},
				Sandbox:        SandboxIsolated,
				LaunchProtocol: launchProtocolIntentBeforeStart, LaunchFenced: true,
				IsolatedCreateIntent: true, IsolatedDaemonID: "daemon-1",
			}
			if confirmed, obs, _ := observeTerminationInDir("", prelaunch); confirmed || obs != terminationObservationContainerLive {
				t.Fatalf("prelaunch with remote DOCKER_HOST = (%v, %q), want (false, %q)", confirmed, obs, terminationObservationContainerLive)
			}
			require.ErrorContains(t, isolatedRunContainers(nil, prelaunch).Remove(), "local Docker daemon")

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
	const evidence = `{"id":"id","agent":"codex","model":"gpt-5","reasoning_effort":"high","role":"implementer",
		"mode":"fresh","state":"completed","provider_session_id":"sess","parent_run_id":"parent","terminal_reason":"success"}`
	var host RunRecord
	mustNoErr(t, json.Unmarshal([]byte(evidence), &host))
	hostBytes, err := json.Marshal(host)
	mustNoErr(t, err)
	var decoded dispatchcontract.RunEvidence
	mustNoErr(t, json.Unmarshal(hostBytes, &decoded))
	raw, err := json.Marshal(decoded)
	mustNoErr(t, err)
	require.JSONEq(t, evidence, string(raw))
	for _, key := range []string{"sandbox", "isolated_home_id", "isolated_container_id", "isolated_daemon_id", "isolated_create_intent"} {
		if strings.Contains(string(hostBytes), key) {
			t.Fatalf("host RunRecord unexpectedly serialized %q: %s", key, hostBytes)
		}
	}
}

func TestIsolatedCheckpoint(t *testing.T) {
	run, session := t.TempDir(), t.TempDir()
	history := filepath.Join("nested", "history")
	writeTestFile(t, filepath.Join(session, history), "first", 0o644)
	checkpoint := filepath.Join(run, "isolated-checkpoint")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, isolatedsession.CopyTree(ctx, session, run), context.Canceled)

	// A bad entry after valid history must leave neither a checkpoint nor staging files.
	fifo := testutil.MakeFIFO(t, filepath.Join(session, "pipe"), false)
	err := testutil.BoundedFIFO(t, fifo, func() error { return isolatedsession.SaveCheckpoint(run, session) })
	require.ErrorContains(t, err, "special file")
	entries, err := os.ReadDir(run)
	mustNoErr(t, err)
	require.Empty(t, entries)
	mustNoErr(t, os.Remove(fifo))
	mustNoErr(t, isolatedsession.SaveCheckpoint(run, session))
	for path, mode := range map[string]fs.FileMode{".": 0o700, "nested": 0o700, history: 0o600} {
		info, err := os.Stat(filepath.Join(checkpoint, path))
		mustNoErr(t, err)
		require.Equal(t, mode, info.Mode().Perm(), path)
	}

	// A failed rename must leave the published snapshot intact.
	writeTestFile(t, filepath.Join(session, history), "second", 0o600)
	require.Error(t, isolatedsession.SaveCheckpoint(run, session))
	entries, err = os.ReadDir(run)
	mustNoErr(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "first", readTestFile(t, filepath.Join(checkpoint, history)))

	// Retention removes the marker first. Even a successful copy must then fail.
	root := t.TempDir()
	id, err := newUUID()
	mustNoErr(t, err)
	err = seedIsolatedSessionDir(t.Context(), root, id, run)
	requireDispatchExitCode(t, err, ExitUnavailable)
	require.ErrorContains(t, err, "expired during the fork")
	home, err := isolatedSessionDirPath(root, id)
	mustNoErr(t, err)
	require.Equal(t, "first", readTestFile(t, filepath.Join(home, history)))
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
  echo "$prompt-marker" > "$HOME/.claude/projects/marker.txt"
  ans="resume-ok:$marker"
fi
if [ "$prompt" = "HANG" ]; then sleep 60; exit 0; fi
printf '{"type":"system","subtype":"init","session_id":"%%s"}\n' "$sid"
printf '{"type":"assistant","session_id":"%%s","uuid":"%%s-cut","message":{"content":[{"type":"text","text":"%%s"}]}}\n' "$sid" "$prompt" "$ans"
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%%s","result":"%%s"}\n' "$sid" "$ans"
`, floodFile))

	bridgeHome := filepath.Join(fakeDir, "bhome")
	bridgeMCP := filepath.Join(fakeDir, "bmcp")
	writeExecutable(t, filepath.Join(fakeDir, "docker"), fmt.Sprintf(`#!/bin/sh
set -eu
state=%q
case "$1" in
info)
  if [ -f "$state/unreachable" ]; then echo "daemon unreachable" >&2; exit 1; fi
  daemon="daemon-1"
  if [ -f "$state/other-daemon" ]; then daemon="daemon-2"; fi
  if [ "${3:-}" = "{{.ID}}" ]; then echo "$daemon"; else printf 'x86_64\n%%s\n\n' "$daemon"; fi ;;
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
  bhome=%q/$cid
  rm -rf "$bhome" && mkdir -p "$bhome" %q
  AL_TEST_ISOLATED_BRIDGE=1 AL_TEST_BRIDGE_HOME="$bhome" AL_TEST_BRIDGE_WORK=%q AL_TEST_BRIDGE_SESSION="$sess_dir" AL_TEST_BRIDGE_MCP=%q exec %q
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
`, stateDir, bridgeHome, bridgeMCP, fakeDir, bridgeMCP, selfExe))
	t.Setenv("PATH", testPath(fakeDir))
	t.Setenv("AL_ISOLATED_BRIDGE_BIN", fakeClaude)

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

	// Publish through Start, Continue and Fork, then run the real runner with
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
	require.Contains(t, cmd.Isolated.CreateArgs, "sha256:fakeimage0000")
	res, err := executeProvider(cmd, []byte("hello"), run, root, nil, func(id string) error {
		sess.ProviderSessionID = id
		sess.State = sessionStateDurable
		return persistSession(root, sess)
	})
	mustNoErr(t, err)
	require.Equal(t, "daemon-1", run.Record.IsolatedDaemonID)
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
	require.DirExists(t, filepath.Join(run.Dir, isolatedsession.CheckpointDir))
	finished, err := loadRunRecord(root, rec.ID)
	mustNoErr(t, err)
	require.Equal(t, currentBuildIdentity(), finished.AgentLayerBuild)
	if !finished.TerminationConfirmed {
		t.Fatal("expected confirmed termination after container removal")
	}

	// Only a proven rejection allows a fresh retry after an interrupted write.
	for _, tc := range []struct{ script, reason, delivery string }{
		{"exit 0", "isolated provider input", statusUnknown},
		{"echo '{broken'; exit 23", "exited with code 23; `al dispatch` exiting 70; last provider error:", statusUnknown},
		{stubClaudeOK, "isolated provider input", promptDelivered},
		{stubClaudeSession + claudeAuthFailureSequence, "Failed to authenticate", promptNotDelivered},
		{stubClaudeSession + strings.Replace(claudeAuthFailureSequence, "exit 1", "kill -KILL $$", 1), "Failed to authenticate", statusUnknown},
		{stubClaudeSession + strings.Replace(claudeAuthFailureSequence, "exit 1", "echo '{}'; exit 1", 1), "Failed to authenticate", statusUnknown},
	} {
		run, cmd := prepare(t, start("early exit"), dispatchModeFresh, runtimeSessionID)
		cmd.Isolated.Handshake.ProviderPath = filepath.Join(fakeDir, "early-exit")
		writeExecutable(t, cmd.Isolated.Handshake.ProviderPath, "#!/bin/sh\n"+tc.script)
		_, err := executeProvider(cmd, bytes.Repeat([]byte("x"), 2<<20), run, root, nil, func(string) error { return nil })
		require.ErrorContains(t, err, tc.reason)
		require.ErrorIs(t, recordDispatchFailure(dispatchExecution{Root: root, Run: run, Env: env}, err), err)
		require.True(t, run.Record.TerminationConfirmed)
		require.Equal(t, tc.delivery, run.Record.promptDelivery(), "%v", err)
	}

	t.Run("Muse prompt file leaves stdin empty", func(t *testing.T) {
		run, err := newDispatchRun(root, AgentMuse, "1.5.1", dispatchModeFresh)
		mustNoErr(t, err)
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
		run.Record.Sandbox, run.Record.IsolatedHomeID = SandboxIsolated, run.Record.ID
		mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
		target, _ := lookupTarget(AgentMuse)
		prompt := bytes.Repeat([]byte("x"), 2<<20)
		cmd, err := buildIsolatedProviderCommand(target, project, root, env, env, prompt, "", "", false, dispatchModeFresh, runtimeSessionID, sessionOverrides{}, run, img, cred)
		mustNoErr(t, err)
		cmd.ObserveMuseApprovals = false
		cmd.Isolated.Handshake.ProviderPath = filepath.Join(fakeDir, "muse-file")
		writeExecutable(t, cmd.Isolated.Handshake.ProviderPath, "#!/bin/sh\n[ \"$(wc -c)\" -eq 0 ] || exit 42\n"+stubMuseOK)
		result, err := executeProvider(cmd, prompt, run, root, nil, func(string) error { return nil })
		mustNoErr(t, err)
		require.Equal(t, "ok", result.Answer)
	})

	// Continue rejects mismatched SandboxHost and succeeds inheriting SandboxIsolated.
	requireDispatchExitCode(t, Continue(ContinueOptions{
		Root: root, Handle: rec.Name, Sandbox: SandboxHost, Prompt: "turn2", Env: env,
	}), ExitUsage)
	var contOut bytes.Buffer
	mustNoErr(t, Continue(ContinueOptions{
		Root: root, Handle: rec.Name, Sandbox: SandboxIsolated, Prompt: "HANG",
		Stdout: &contOut, Env: env, launchWorker: fakeWorkerLauncher(nil),
	}))
	contRes := decodeResultJSON(t, contOut.Bytes())
	rec2, err := loadRunRecord(root, contRes.InvocationID)
	mustNoErr(t, err)
	if rec2.Sandbox != SandboxIsolated || rec2.IsolatedHomeID != rec.IsolatedHomeID {
		t.Fatalf("continuation did not inherit isolated home: %+v", rec2)
	}
	// Turn 2 rewrites the parent's marker and keeps running during the forks below.
	hangRun, hangCmd := prepare(t, rec2, dispatchModeResume, sess.ProviderSessionID)
	execDone := make(chan error, 1)
	go func() {
		_, execErr := executeProvider(hangCmd, []byte("HANG"), hangRun, root, nil, func(string) error { return nil })
		execDone <- execErr
	}()
	waitForTestPath(t, filepath.Join(stateDir, "cid-"+rec2.ID+".run"))
	waitForRunState(t, root, rec2.ID, dispatchStateRunning, 3*time.Second)
	require.Eventually(t, func() bool {
		marker, _ := os.ReadFile(filepath.Join(cmd.Isolated.SessionDir, "marker.txt"))
		return string(marker) == "HANG-marker\n"
	}, 3*time.Second, 10*time.Millisecond)

	// Concurrent CLI and MCP forks of turn 1 get distinct handles and their own isolated homes.
	requireDispatchExitCode(t, Fork(ForkOptions{Root: root, Handle: rec.Name, Sandbox: SandboxHost, Prompt: "bad", Env: env}), ExitUsage)
	tools := newMCPTestTools(root, env...)
	tools.launchWorker = fakeWorkerLauncher(nil)
	mcpClient := newMCPTestSession(t, tools)
	var cliFork, mcpFork Result
	var forkWG sync.WaitGroup
	forkWG.Go(func() {
		var out bytes.Buffer
		mustNoErr(t, Fork(ForkOptions{Root: root, Handle: rec.Name, Sandbox: SandboxIsolated, FromInvocationID: &rec.ID, Prompt: "cli", Stdout: &out, Env: env, launchWorker: fakeWorkerLauncher(nil)}))
		cliFork = decodeResultJSON(t, out.Bytes())
	})
	forkWG.Go(func() {
		mcpFork = decodeToolResult(t, callMCPTool(t, mcpClient, ToolFork, forkInput{Handle: rec.Name, Prompt: "mcp"}))
	})
	forkWG.Wait()
	require.NotEqual(t, cliFork.Handle, mcpFork.Handle)
	// finish runs a published invocation to completion; its prompt names the marker it leaves behind.
	finish := func(id, mode, prompt string) string {
		t.Helper()
		turn, lerr := loadRunRecord(root, id)
		mustNoErr(t, lerr)
		s, lerr := loadSession(root, turn.Name)
		mustNoErr(t, lerr)
		sid := s.ProviderSessionID
		if mode == dispatchModeFork {
			sid, lerr = newUUID()
			mustNoErr(t, lerr)
		}
		turnRun, turnCmd := prepare(t, turn, mode, sid)
		turnRes, eerr := executeProvider(turnCmd, []byte(prompt), turnRun, root, nil, func(id string) error {
			s.ProviderSessionID, s.State = id, sessionStateDurable
			return persistSession(root, s)
		})
		mustNoErr(t, eerr)
		recordCheckpoint(turnCmd, turnRun)
		mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: turnRun, Stdout: io.Discard, Stderr: io.Discard}, turnRes, s))
		return turnRes.Answer
	}
	for _, child := range []Result{cliFork, mcpFork} {
		childSess, lerr := loadSession(root, child.Handle)
		mustNoErr(t, lerr)
		if child.ForkedFrom == nil || *child.ForkedFrom != (ForkOrigin{Handle: rec.Name, InvocationID: rec.ID}) ||
			childSess.Sandbox != SandboxIsolated || childSess.IsolatedHomeID == "" || childSess.IsolatedHomeID == rec.IsolatedHomeID {
			t.Fatalf("unexpected fork: res=%+v sess=%+v", child, childSess)
		}
		// Each child starts from turn 1, without the parent's turn 2 or its sibling.
		require.Equal(t, "resume-ok:turn1-marker", finish(child.InvocationID, dispatchModeFork, child.Handle))
	}
	// MCP dispatch_continue keeps the child's sandbox, provenance and own history.
	mcpCont := decodeToolResult(t, callMCPTool(t, mcpClient, ToolContinue, continueInput{Handle: mcpFork.Handle, Prompt: "next"}))
	require.Equal(t, mcpFork.ForkedFrom, mcpCont.ForkedFrom)
	require.Equal(t, "resume-ok:"+mcpFork.Handle+"-marker", finish(mcpCont.InvocationID, dispatchModeResume, "next"))

	// Retention that removes an expired source mid-fork fails the fork without leaving a child home.
	now := time.Now().UTC()
	expiredAt := now.Add(-48 * time.Hour)
	expiredRunDir := filepathForRun(root, mcpFork.InvocationID)
	_, err = updateRunEvidence(expiredRunDir, func(r *RunRecord) error { r.CompletedAt = &expiredAt; return nil })
	mustNoErr(t, err)
	homes, err := os.ReadDir(filepath.Dir(cmd.Isolated.SessionDir))
	mustNoErr(t, err)
	requireDispatchExitCode(t, Fork(ForkOptions{
		Root: root, Handle: mcpFork.Handle, FromInvocationID: &mcpFork.InvocationID, Prompt: "expired", Env: env,
		beforeProvider: func(context.Context, string) (func(), error) {
			return func() {}, pruneDispatchEvidence(root, now, 24*time.Hour)
		},
	}), ExitUnavailable)
	require.NoDirExists(t, expiredRunDir)
	// Cancelled seeding or pre-launch publication failure removes the seeded home immediately.
	cancelledCtx, cancelSeed := context.WithCancel(t.Context())
	cancelSeed()
	requireDispatchExitCode(t, Fork(ForkOptions{
		Context: cancelledCtx, Root: root, Handle: cliFork.Handle, Prompt: "aborted", Env: env, launchWorker: fakeWorkerLauncher(nil),
	}), ExitUnavailable)
	require.Error(t, Fork(ForkOptions{
		Root: root, Handle: cliFork.Handle, Prompt: "launch-fail", Env: env,
		launchWorker: func(string, string, string) (launchedWorker, error) { return launchedWorker{}, errors.New("boom") },
	}))
	homesAfter, err := os.ReadDir(filepath.Dir(cmd.Isolated.SessionDir))
	mustNoErr(t, err)
	require.Len(t, homesAfter, len(homes))

	// Retention reclaims a fork whose launcher died while seeding, and never one still being seeded.
	seedingFork := func(launcherPID int, launcherStart string) (Session, string) {
		r, rerr := newDispatchRun(root, AgentClaude, "2.1.355", dispatchModeFork)
		mustNoErr(t, rerr)
		r.Record.LauncherPID, r.Record.LauncherStartIdentity = launcherPID, launcherStart
		mustNoErr(t, writeRunRecord(r.Dir, &r.Record))
		s, rerr := reserveSession(root, r, testDispatchSessionRetention)
		mustNoErr(t, rerr)
		s.IsolatedHomeID, rerr = newUUID()
		mustNoErr(t, rerr)
		s.Sandbox, s.LastUsedAt = SandboxIsolated, expiredAt
		mustNoErr(t, persistSession(root, s))
		home := filepath.Join(filepath.Dir(cmd.Isolated.SessionDir), s.IsolatedHomeID)
		writeTestFile(t, filepath.Join(home, "marker.txt"), "partial-copy", 0o600)
		return s, home
	}
	dead, deadHome := seedingFork(99999999, "dead-launcher")
	_, liveHome := seedingFork(os.Getpid(), processStartIdentity(os.Getpid()))
	mustNoErr(t, pruneDispatchEvidence(root, now, 24*time.Hour))
	require.NoDirExists(t, deadHome)
	_, err = loadSession(root, dead.Name)
	require.ErrorIs(t, err, errDispatchSessionNotFound)
	deadRec, err := loadRunRecord(root, dead.RunID)
	mustNoErr(t, err)
	require.Equal(t, dispatchStateFailed, deadRec.State)
	require.True(t, deadRec.TerminationConfirmed)
	require.FileExists(t, filepath.Join(liveHome, "marker.txt"))

	// Cancellation removes the running container and confirms termination.
	cancel := func(t *testing.T, id string) Result {
		t.Helper()
		var out bytes.Buffer
		mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: id, Stdout: &out, Env: env}))
		res := decodeResultJSON(t, out.Bytes())
		require.True(t, res.TerminationConfirmed)
		require.NoFileExists(t, filepath.Join(stateDir, "cid-"+id+".run"))
		return res
	}
	// Cancelling a child leaves the running parent alone.
	contOut.Reset()
	mustNoErr(t, Continue(ContinueOptions{Root: root, Handle: cliFork.Handle, Prompt: "x", Stdout: &contOut, Env: env, launchWorker: fakeWorkerLauncher(nil)}))
	cancel(t, decodeResultJSON(t, contOut.Bytes()).InvocationID)
	require.FileExists(t, filepath.Join(stateDir, "cid-"+rec2.ID+".run"))
	cancelRes := cancel(t, rec2.ID)
	<-execDone
	cancelled, err := loadRunRecord(root, rec2.ID)
	mustNoErr(t, err)
	require.Equal(t, currentBuildIdentity(), cancelled.AgentLayerBuild)
	if cancelRes.State != dispatchStateCancelled {
		t.Fatalf("cancel result = %+v", cancelRes)
	}
	// Expiring the cancelled parent removes only its own isolated home.
	sess, err = loadSession(root, rec.Name)
	mustNoErr(t, err)
	sess.LastUsedAt = expiredAt
	mustNoErr(t, persistSession(root, sess))
	mustNoErr(t, pruneExpiredSessions(root, now, 24*time.Hour, ""))
	require.NoDirExists(t, cmd.Isolated.SessionDir)
	cliHome, err := loadSession(root, cliFork.Handle)
	mustNoErr(t, err)
	require.FileExists(t, filepath.Join(filepath.Dir(cmd.Isolated.SessionDir), cliHome.IsolatedHomeID, "marker.txt"))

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

	t.Run("Muse continuation create failure", func(t *testing.T) {
		run, err := newDispatchRun(root, AgentMuse, "1.5.1", dispatchModeResume)
		mustNoErr(t, err)
		run.Record.Sandbox, run.Record.IsolatedHomeID = SandboxIsolated, run.Record.ID
		mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
		session, err := reserveSession(root, run, testDispatchSessionRetention)
		mustNoErr(t, err)
		cmd := providerCommand{
			Provider: AgentMuse, RunMode: dispatchModeResume, SessionID: capturedMuseSession,
			Path: "docker", Env: env,
			Isolated: &isolatedProviderLaunch{
				DaemonID:   img.DaemonID,
				CreateArgs: []string{"create", "--label", "al.run_id=" + run.Record.ID},
			},
			MuseBaseline: &museRecoveryBaseline{SessionID: capturedMuseSession, ViewCursor: "before"},
		}
		flag := filepath.Join(stateDir, "fail-create")
		writeTestFile(t, flag, "1", 0o600)
		_, err = executeProvider(cmd, []byte("hello"), run, root, nil, nil)
		mustNoErr(t, os.Remove(flag))
		require.ErrorContains(t, err, "create failed after allocation")
		checkMetadata := func() RunRecord {
			t.Helper()
			saved, loadErr := loadRunRecord(root, run.Record.ID)
			mustNoErr(t, loadErr)
			require.Equal(t, currentBuildIdentity(), saved.AgentLayerBuild)
			require.NotNil(t, saved.MuseRecovery)
			require.Equal(t, "before", saved.MuseRecovery.ViewCursor)
			return saved
		}
		checkMetadata()
		request := dispatchExecution{Root: root, Run: run, Session: session, Env: env}
		require.ErrorIs(t, recordDispatchFailure(request, err), err)
		failed := checkMetadata()
		require.Equal(t, dispatchStateFailed, failed.State)
		require.True(t, failed.TerminationConfirmed)
	})

	// A failed create can leave a container without returning its ID.
	// Keep the claim until cleanup by label succeeds on the original daemon.
	for _, tc := range []struct{ stage, fault, wantErr string }{
		{"create", "fail-rm", "transient rm failure"},
		{"create", "unreachable", "daemon unreachable"},
		{"create", "other-daemon", "daemon-2"},
		{"start", "fail-rm", "transient rm failure"},
	} {
		stage := tc.stage
		t.Run(stage+"/"+tc.fault, func(t *testing.T) {
			run, cmd := prepare(t, start("hello"), dispatchModeFresh, "sess-fail")
			fault, failCreate := filepath.Join(stateDir, tc.fault), filepath.Join(stateDir, "fail-create")
			// The cases share one fake daemon, so restore it even after a failed assertion.
			restore := func() { _, _ = os.Remove(fault), os.Remove(failCreate) }
			t.Cleanup(restore)
			var factory CommandFactory
			var wantID string
			if stage == "create" {
				writeTestFile(t, failCreate, "1", 0o600)
			} else {
				wantID = "cid-" + run.Record.ID
				factory = func(_ string, args ...string) *exec.Cmd {
					return exec.Command(filepath.Join(fakeDir, "no-such-docker"), args...)
				}
			}
			writeTestFile(t, fault, "1", 0o600)
			_, err := executeProvider(cmd, []byte("hello"), run, root, factory, func(string) error { return nil })
			var unproven *unprovenProviderTerminationError
			require.ErrorAs(t, err, &unproven)
			require.ErrorContains(t, err, tc.wantErr)
			require.ErrorIs(t, recordDispatchFailure(dispatchExecution{Root: root, Run: run, Env: env}, err), err)
			failed, err := loadRunRecord(root, run.Record.ID)
			mustNoErr(t, err)
			require.Equal(t, currentBuildIdentity(), failed.AgentLayerBuild)
			if failed.ProviderLaunchIntent || failed.IsolatedContainerID != wantID || failed.TerminationConfirmed || (stage == "start" && failed.PromptDelivery != promptNotDelivered) {
				t.Fatalf("unexpected launch evidence: %+v", failed)
			}
			var out bytes.Buffer
			require.ErrorContains(t, Cancel(CancelRequest{Root: root, InvocationID: failed.ID, Stdout: &out, Env: env}), tc.wantErr)
			require.False(t, decodeResultJSON(t, out.Bytes()).TerminationConfirmed)
			claimed, err := loadSession(root, failed.Name)
			mustNoErr(t, err)
			require.Equal(t, failed.ID, claimed.ActiveRunID)
			require.FileExists(t, filepath.Join(stateDir, "cid-"+failed.ID+".run"))
			restore()
			if result := cancel(t, failed.ID); stage == "start" && result.PromptDelivery != promptNotDelivered {
				t.Fatalf("unexpected prompt delivery: %+v", result)
			}
			released, err := loadSession(root, failed.Name)
			mustNoErr(t, err)
			require.Empty(t, released.ActiveRunID)
		})
	}

	// Failed renewals stop the worker before launch and keep secrets out of evidence.
	store, client := filepath.Join(claudeDir, ".credentials.json"), filepath.Join(fakeDir, "claude")
	const stale = `{"claudeAiOauth":{"accessToken":"secret-old","refreshToken":"secret-refresh","expiresAt":1}}`
	writeTestFile(t, store, stale, 0o600)
	writeExecutable(t, client, "#!/bin/sh\nread -r frame\necho $$ > \"$HOME/renew.pid\"\nexec sleep 60")
	id := start("cancel renewal").ID
	go func() { execDone <- RunWorker(root, id, strings.NewReader("\x01"), "dev") }()
	pid := waitForProviderChildPID(t, filepath.Join(hostHome, "renew.pid"))
	mustNoErr(t, Cancel(CancelRequest{Root: root, InvocationID: id, Stdout: io.Discard, Env: env}))
	require.ErrorContains(t, <-execDone, "cancelled")
	waitForProviderProcessExit(t, pid)
	require.Equal(t, stale, readTestFile(t, store))
	for _, tc := range []struct{ script, message, kind string }{
		{`echo secret-error; exit 1`, "could not renew", ""},
		{`echo '{"claudeAiOauth":{"loginEnded":"time_limit"}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"`, "sign in to claude", FailureKindAuthRequired},
	} {
		writeExecutable(t, client, "#!/bin/sh\nread -r frame\n"+tc.script)
		id := start("renew").ID
		require.ErrorContains(t, RunWorker(root, id, strings.NewReader("\x01"), "dev"), tc.message)
		failed, err := loadRunRecord(root, id)
		mustNoErr(t, err)
		require.Equal(t, tc.kind, failed.FailureKind)
		require.NotContains(t, readTestFile(t, filepath.Join(filepathForRun(root, id), dispatchRunFile)), "secret-")
	}
}

func TestIsolatedLiveDockerContract(t *testing.T) {
	docker := isolateddocker.CLI{}
	info, err := docker.Info(t.Context())
	if err != nil {
		t.Skipf("Docker daemon unavailable: %v", err)
	}
	arch := info.Arch
	const baseDebian = "docker.io/library/debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c"
	if versiondispatch.NoNetwork() {
		ids, lsErr := docker.Run(t.Context(), nil, "image", "ls", "-q", "--no-trunc", baseDebian)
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
	mustNoErr(t, docker.Build(t.Context(), tag, arch, dockerfile, buildDir, map[string]string{"claude": probeBin, "al": alBin}))
	t.Cleanup(func() { _, _ = docker.Run(context.Background(), nil, "image", "rm", "-f", tag) })
	imgID, err := docker.Run(t.Context(), nil, "image", "ls", "-q", "--no-trunc", "--filter", "reference="+tag)
	mustNoErr(t, err)

	testProxy := proxytest.Echo(t, "api.anthropic.com")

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
	cred := providerauth.IsolatedCredential{RelativePath: ".claude/.credentials.json"}
	// Build stripped credential through quota JSON payload shape.
	rawCred := []byte(`{"claudeAiOauth":{"accessToken":"ephemeral-tok","expiresAt":9999999999000}}`)
	img := isolatedimage.Image{ImageID: strings.TrimSpace(imgID), ProviderVersion: isolatedimage.PinnedVersion(AgentClaude), Arch: arch, DaemonID: info.DaemonID}
	claudeTarget, _ := lookupTarget(AgentClaude)

	var forkSrc *forkSource
	runTurn := func(mode, prompt, wantAnswer string) RunRecord {
		t.Helper()
		run, rerr := newDispatchRun(root, AgentClaude, isolatedimage.PinnedVersion(AgentClaude), mode)
		mustNoErr(t, rerr)
		t.Cleanup(func() {
			_ = isolatedRunContainers(nil, run.Record).Remove()
			_ = removeSessionMCPRuntimeDir(run.Dir)
		})
		run.Record.Sandbox = SandboxIsolated
		run.Record.IsolatedHomeID = homeID
		run.Record.Fork = forkSrc
		mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
		cmd, cerr := buildIsolatedProviderCommand(claudeTarget, project, root, os.Environ(), os.Environ(), []byte(prompt), "", "", false, mode, sid, sessionOverrides{MCP: []SessionMCPServer{mcpServer}}, run, img, cred)
		mustNoErr(t, cerr)
		cmd.Isolated.Handshake.CredentialBytes = rawCred
		cmd.Isolated.Proxy = testProxy
		res, eerr := executeProvider(cmd, []byte(prompt), run, root, nil, func(string) error { return nil })
		mustNoErr(t, eerr)
		recordCheckpoint(cmd, run)
		mustNoErr(t, completeDispatchSuccess(dispatchExecution{Root: root, Run: run, Stdout: io.Discard, Stderr: io.Discard}, res, Session{Name: "live", ProviderSessionID: sid}))
		finalRec, lerr := loadRunRecord(root, run.Record.ID)
		mustNoErr(t, lerr)
		require.Equal(t, wantAnswer, res.Answer)
		require.True(t, finalRec.TerminationConfirmed)
		mustNoErr(t, isolatedRunContainers(nil, finalRec).VerifyAbsent())
		return finalRec
	}

	rec1 := runTurn(dispatchModeFresh, "turn1", "turn1-verified")
	// Verify host session dir holds turn1 marker and zero credentials.
	sessDir, err := isolatedSessionDirPath(root, homeID)
	mustNoErr(t, err)
	if got := strings.TrimSpace(readTestFile(t, filepath.Join(sessDir, "turn1.txt"))); got != "persisted-across-turns" {
		t.Fatalf("session persistence file = %q", got)
	}
	if _, err := os.Stat(filepath.Join(sessDir, ".credentials.json")); !os.IsNotExist(err) {
		t.Fatal("credential leaked into persistent /run/al-session")
	}

	runTurn(dispatchModeResume, "turn2", "turn2-verified:persisted-across-turns")

	// A fork of turn 1 runs in its own home under the same sandbox guarantees
	// and never sees the marker turn 2 left in the parent's home.
	forkSrc = &forkSource{ForkOrigin: ForkOrigin{Handle: "live", InvocationID: rec1.ID}, SessionID: sid, Checkpoint: "turn1-cut"}
	homeID, err = newUUID()
	mustNoErr(t, err)
	sid, err = newUUID()
	mustNoErr(t, err)
	mustNoErr(t, seedIsolatedSessionDir(t.Context(), root, homeID, filepathForRun(root, rec1.ID)))
	runTurn(dispatchModeFork, "fork1", "fork1-verified:persisted-across-turns")
}

func TestAPIKeyDispatchCredentials(t *testing.T) {
	const testKey = "fixture-isolated-key-value-42"
	for _, tc := range []struct{ agent, nativeVar, subHost, apiHost, conflict string }{
		{AgentClaude, "ANTHROPIC_API_KEY", "api.anthropic.com", "api.anthropic.com", "CLAUDE_CODE_OAUTH_TOKEN"},
		{AgentCodex, "CODEX_API_KEY", "chatgpt.com", "api.openai.com", "OPENAI_API_KEY"},
		{AgentAntigravity, "GEMINI_API_KEY", "daily-cloudcode-pa.googleapis.com", "generativelanguage.googleapis.com", ""},
		{AgentGrok, "XAI_API_KEY", "cli-chat-proxy.grok.com", "api.x.ai", "GROK_AUTH"},
		{AgentMuse, "META_API_KEY", "api.meta.ai", "api.meta.ai", ""},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			root := t.TempDir()
			project := &config.ProjectConfig{Root: root}
			cfg, err := config.ParseConfigLenient([]byte("agents."+tc.agent+".auth_method = 'api_key'"), "test")
			require.NoError(t, err)
			project.Config = *cfg
			project.Config.Approvals.Mode = config.ApprovalModeYOLO
			target, _ := lookupTarget(tc.agent)
			alVar := "AL_" + strings.ToUpper(tc.agent) + "_API_KEY"
			env := []string{alVar + "=" + testKey, tc.nativeVar + "=stale"}
			if tc.conflict != "" {
				env = append(env, tc.conflict+"=subscription")
			}
			run := newSkillTestRun(t, root, tc.agent, dispatchModeFresh)
			app := filepath.Join(root, ".agy", "antigravity-cli")
			if tc.agent == AgentAntigravity {
				require.NoError(t, os.MkdirAll(filepath.Join(app, "cache"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(app, "antigravity-oauth-token.json"), []byte(`{"token":"sub"}`), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(app, "settings.json"), []byte(`{"modelProvider":"antigravity"}`), 0o600))
			}
			_, err = buildProviderCommand(target, project, nil, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
			requireDispatchExitCode(t, err, ExitConfig)
			require.ErrorContains(t, err, alVar)
			require.ErrorContains(t, err, "auth_method")
			host, err := buildProviderCommand(target, project, env, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
			require.NoError(t, err)
			require.NotContains(t, strings.Join(host.Args, " "), testKey)
			require.Equal(t, []string{testKey}, envValues(host.Env, tc.nativeVar))
			if tc.conflict != "" {
				require.Empty(t, envValues(host.Env, tc.conflict))
			}
			switch tc.agent {
			case AgentCodex:
				require.Contains(t, host.Args, `cli_auth_credentials_store="ephemeral"`)
			case AgentAntigravity:
				var overlay string
				for _, arg := range host.Args {
					if dir, ok := strings.CutPrefix(arg, "--gemini_dir="); ok {
						overlay = filepath.Join(dir, "antigravity-cli")
					}
				}
				require.NotEmpty(t, overlay)
				require.NotEqual(t, app, overlay)
				_, err := os.Lstat(filepath.Join(overlay, "antigravity-oauth-token.json"))
				require.ErrorIs(t, err, os.ErrNotExist)
				cache, err := os.Lstat(filepath.Join(overlay, "cache"))
				require.NoError(t, err)
				require.True(t, cache.IsDir())
				assertFileContains(t, filepath.Join(overlay, "settings.json"), `"gemini"`)
				assertFileContains(t, filepath.Join(app, "settings.json"), `"antigravity"`)
			}
			gotSub, err := isolatedAllowedHost(tc.agent, false)
			require.NoError(t, err)
			require.Equal(t, tc.subHost, gotSub)
			ver, err := isolatedPinnedProviderVersion(tc.agent)
			require.NoError(t, err)
			isolatedRun, err := newDispatchRun(root, tc.agent, ver, dispatchModeFresh)
			require.NoError(t, err)
			t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(isolatedRun.Dir) })
			isolatedRun.Record.Sandbox = SandboxIsolated
			isolatedRun.Record.IsolatedHomeID, err = newUUID()
			require.NoError(t, err)

			_, err = buildIsolatedProviderCommand(target, project, root, nil, nil, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, sessionOverrides{}, isolatedRun, isolatedimage.Image{ImageID: "img"}, providerauth.IsolatedCredential{})
			requireDispatchExitCode(t, err, ExitConfig)

			cmd, err := buildIsolatedProviderCommand(target, project, root, env, env, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, sessionOverrides{}, isolatedRun, isolatedimage.Image{ImageID: "img"}, providerauth.IsolatedCredential{RelativePath: ".sub/login.json"})
			require.NoError(t, err)
			require.Equal(t, tc.apiHost, cmd.Isolated.Proxy.AllowedHost())
			require.NotContains(t, strings.Join(cmd.Isolated.CreateArgs, " "), testKey)
			require.Empty(t, envValues(cmd.Isolated.HostMCPEnv, alVar))
			require.Empty(t, envValues(cmd.Isolated.HostMCPEnv, tc.nativeVar))
			require.NotContains(t, strings.Join(cmd.Isolated.HostMCPEnv, " "), testKey)
			h := cmd.Isolated.Handshake
			require.NotEqual(t, ".sub/login.json", h.CredentialRelPath)
			if tc.agent == AgentCodex {
				require.Equal(t, ".codex/auth.json", h.CredentialRelPath)
				require.Contains(t, string(h.CredentialBytes), `"auth_mode":"apikey"`)
				require.Contains(t, string(h.CredentialBytes), testKey)
			} else {
				require.Empty(t, h.CredentialRelPath)
				require.Empty(t, h.CredentialBytes)
				require.Contains(t, h.ExtraEnv, tc.nativeVar+"="+testKey)
			}
			if tc.agent == AgentAntigravity || tc.agent == AgentGrok {
				methods := []string{"gemini-api-key"}
				if tc.agent == AgentGrok {
					methods = []string{"xai.api_key", "api_key"}
				}
				for _, acp := range []*acpLaunchConfig{host.ACP, cmd.ACP} {
					require.True(t, acp.Authenticate && acp.APIKeyAuth)
					require.Equal(t, methods, acp.authMethods(tc.agent))
				}
			}
			rtDir, err := sessionMCPRuntimeDirPath(isolatedRun.Dir)
			require.NoError(t, err)
			for path, data := range testutil.SnapshotEvidence(t, filepath.Join(rtDir, isolatedConfigSubdir)) {
				require.NotContains(t, data, testKey, path)
			}
		})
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
			sid, resume = os.Args[i+1], resume || os.Args[i] == "--resume"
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
		// Later turns mark the home so a fork proves it starts from its checkpoint.
		_ = os.WriteFile(markerPath, []byte(prompt+"\n"), 0o600)
	}
	fmt.Printf("{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":%q,\"mcp_servers\":[{\"name\":\"demo\",\"status\":\"connected\"}]}\n", sid)
	fmt.Printf("{\"type\":\"assistant\",\"session_id\":%q,\"uuid\":%q,\"message\":{\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n", sid, prompt+"-cut", ans)
	fmt.Printf("{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"session_id\":%q,\"result\":%q}\n", sid, ans)
}
`

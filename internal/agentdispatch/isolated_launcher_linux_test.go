//go:build linux

package agentdispatch

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// isolatedProbeCLI checks the sandbox from inside and exits 42 only if every check passes.
const isolatedProbeCLI = `#!/usr/bin/python3
import json, os, pwd, socket, ssl, sys, urllib.parse
host_secret, host_port, allowed, denied, login, token_path, ca_pem = sys.argv[1:]
# Stdin names the selected token, then every secret that must stay outside.
token, *outside = sys.stdin.read().split()
assert os.environ['HOME'] == '/home/agent' and os.getcwd() == '/workspace'
assert pwd.getpwuid(os.getuid()).pw_dir == '/home/agent'
assert any(item[4][:2] == ('127.0.0.1', 3128) for item in socket.getaddrinfo('localhost', 3128))
assert len(os.listdir('/proc/self/fd')) == 4, 'inherited a descriptor beyond the standard streams'
login = '/home/agent/' + login
assert os.stat(login).st_mode & 0o777 == 0o600
body = open(login).read()
selected = json.loads(body)
for key in token_path.split('|'):
    selected = selected[key]
assert selected == token
exposed = '\n'.join(os.environ.values()) + open('/proc/self/cmdline').read() + open(f'/proc/{os.getppid()}/cmdline').read()
for secret in outside:
    assert secret not in body + exposed, 'leaked: ' + secret
assert token not in exposed
try:
    open(login, 'w')
    sys.exit('login is writable')
except OSError:
    pass
assert [os.path.join(d, f) for d, _, files in os.walk('/home/agent') for f in files] == [login]
for d in ('/home/agent', os.path.dirname(login), '/workspace'):
    open(d + '/probe', 'w').write('ok')
for p in (host_secret, '/usr/local', '/usr/src', '/usr/include'):
    assert not os.path.exists(p), 'host path leaked: ' + p
try:
    socket.create_connection(('127.0.0.1', int(host_port)), timeout=1)
    sys.exit('reached host loopback')
except OSError:
    pass
proxy = urllib.parse.urlparse(os.environ['HTTPS_PROXY'])
def proxy_request(line):
    c = socket.create_connection((proxy.hostname, proxy.port), timeout=5)
    c.sendall((line + ' HTTP/1.1\r\nHost: ' + allowed + '\r\n\r\n').encode())
    return c, c.recv(256).split(b'\r\n')[0]
for line, status in (('CONNECT ' + denied + ':443', b' 403 '), ('CONNECT ' + allowed + ':8443', b' 403 '),
                     ('CONNECT 127.0.0.1:443', b' 403 '), ('GET http://' + allowed + '/', b' 405 ')):
    assert status in proxy_request(line)[1], line
c, status = proxy_request('CONNECT ' + allowed + ':443')
assert b' 200 ' in status, status
ctx = ssl.create_default_context(cadata=ca_pem)
with ctx.wrap_socket(c, server_hostname='example.com') as tls:
    tls.sendall(b'GET / HTTP/1.0\r\n\r\n')
    resp = b''
    while chunk := tls.recv(1024):
        resp += chunk
assert resp.endswith(b'tls-ok'), resp
print('stdout-ok')
print('stderr-ok', file=sys.stderr)
sys.exit(42)
`

func requireBubblewrap(t *testing.T) {
	t.Helper()
	bwrap, err := exec.LookPath("bwrap")
	if err == nil {
		err = exec.CommandContext(t.Context(), bwrap, "--unshare-all", "--ro-bind", "/", "/", "/bin/sh", "-c", "true").Run()
	}
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("usable Bubblewrap is required in CI: %v", err)
		}
		t.Skipf("usable Bubblewrap unavailable: %v", err)
	}
}

func TestIsolatedLaunchBoundary(t *testing.T) {
	requireBubblewrap(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("AL_ISOLATED_HOST_SECRET", "must-not-leak")
	// The CLI lives outside the system directories, beside a secret it must not see.
	hostDir := t.TempDir()
	secret := filepath.Join(hostDir, "host.secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(hostDir, "probe-cli")
	writeExecutable(t, cli, isolatedProbeCLI)
	// httptest's certificate is valid for example.com; the server stands in for each provider offline.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "tls-ok")
	}))
	t.Cleanup(server.Close)
	_, hostPort, _ := net.SplitHostPort(server.Listener.Addr().String())
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	// A descriptor the worker leaves inheritable must not reach the CLI.
	stray, err := syscall.Dup(int(os.Stdin.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(stray) })
	login := isolatedTestLogin(t, time.Now().Add(time.Hour))
	for _, tc := range []struct{ agent, allowed, denied, login, tokenPath, stdin string }{
		{AgentClaude, "api.anthropic.com", "cli-chat-proxy.grok.com", ".claude/.credentials.json", "claudeAiOauth|accessToken", "claude-tok claude-ref grok-tok grok-ref must-not-leak"},
		{AgentGrok, "cli-chat-proxy.grok.com", "api.anthropic.com", ".grok/auth.json", "https://auth.x.ai::cli|key", "grok-tok grok-ref claude-tok claude-ref must-not-leak"},
	} {
		login.Agent = tc.agent
		var stdout, stderr bytes.Buffer
		err := runIsolatedLaunch(context.Background(), isolatedLaunchSpec{
			Login:  login,
			Path:   cli,
			Args:   []string{secret, hostPort, tc.allowed, tc.denied, tc.login, tc.tokenPath, string(caPEM)},
			Stdin:  strings.NewReader(tc.stdin),
			Stdout: &stdout,
			Stderr: &stderr,
			dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr != tc.allowed+".:443" {
					return nil, fmt.Errorf("unexpected upstream dial %q", addr)
				}
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			},
		})
		var exitErr *exec.ExitError
		gotStderr := strings.TrimSuffix(stderr.String(), "warning: GOCOVERDIR not set, no coverage data emitted\n")
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 || stdout.String() != "stdout-ok\n" || gotStderr != "stderr-ok\n" {
			t.Fatalf("isolated %s run: err=%v stdout=%q stderr=%q", tc.agent, err, stdout.String(), stderr.String())
		}
		if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
			t.Fatalf("launch left %v in TMPDIR (err=%v)", left, err)
		}
	}

	// A deeply nested TMPDIR exceeding sun_path falls back to a short directory.
	deepTmp := filepath.Join(tmp, strings.Repeat("nested/", 14)+"dir")
	if err := os.MkdirAll(deepTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", deepTmp)
	login.Agent = AgentClaude
	var stdout, stderr bytes.Buffer
	err = runIsolatedLaunch(context.Background(), isolatedLaunchSpec{
		Login:  login,
		Path:   cli,
		Args:   []string{secret, hostPort, "api.anthropic.com", "cli-chat-proxy.grok.com", ".claude/.credentials.json", "claudeAiOauth|accessToken", string(caPEM)},
		Stdin:  strings.NewReader("claude-tok claude-ref grok-tok grok-ref must-not-leak"),
		Stdout: &stdout,
		Stderr: &stderr,
		dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	})
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("deep TMPDIR run: err=%v stderr=%q", err, stderr.String())
	}
	if left, err := os.ReadDir(deepTmp); err != nil || len(left) != 0 {
		t.Fatalf("deep TMPDIR retained %v (err=%v)", left, err)
	}
}

func findHostProcessByArg(t *testing.T, marker string) (int, string) {
	t.Helper()
	self := os.Getpid()
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries, err := os.ReadDir("/proc")
		if err == nil {
			for _, entry := range entries {
				pid, convErr := strconv.Atoi(entry.Name())
				if convErr != nil || pid <= 0 || pid == self {
					continue
				}
				raw, readErr := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
				if readErr != nil {
					continue
				}
				for arg := range bytes.SplitSeq(raw, []byte{0}) {
					if string(arg) == marker {
						if startID := processStartIdentity(pid); startID != "" {
							return pid, startID
						}
					}
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("did not observe live host process for marker %q", marker)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIsolatedLaunchTermination(t *testing.T) {
	requireBubblewrap(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	childToken := fmt.Sprintf("al-iso-child-%d", time.Now().UnixNano())
	grandToken := childToken + "-grand"
	spec := isolatedLaunchSpec{
		Login: isolatedTestLogin(t, time.Now().Add(time.Hour)),
		Path:  "/usr/bin/python3",
		Args: []string{
			"-c",
			"import subprocess, sys, time; subprocess.Popen(['/usr/bin/python3', '-c', 'import sys, time; time.sleep(60)', sys.argv[2]], start_new_session=True); print('ready', flush=True); time.sleep(60)",
			childToken,
			grandToken,
		},
	}

	// Cancellation reaps the sandbox, including its child and detached grandchild.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cancelChildPID, cancelGrandPID int
	var cancelChildID, cancelGrandID string
	cancelled := spec
	cancelled.Stdout = dispatchTestWriter(func(data []byte) (int, error) {
		cancelChildPID, cancelChildID = findHostProcessByArg(t, childToken)
		cancelGrandPID, cancelGrandID = findHostProcessByArg(t, grandToken)
		cancel()
		return len(data), nil
	})
	if err := runIsolatedLaunch(ctx, cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled launch err=%v, want context.Canceled", err)
	}
	if !processProvenDead(cancelChildPID, cancelChildID) || !processProvenDead(cancelGrandPID, cancelGrandID) {
		t.Fatalf("cancellation left sandbox descendants alive: child=%d/%q grand=%d/%q", cancelChildPID, cancelChildID, cancelGrandPID, cancelGrandID)
	}

	// The dispatch worker's own process-group termination also stops every sandbox descendant.
	cmd, cleanup, err := prepareIsolatedLaunch(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	prepareProviderProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	pid := cmd.Process.Pid
	record := RunRecord{PID: pid, ProcessGroupID: pid, ProcessStartIdentity: processStartIdentity(pid)}
	termination, err := newStartedProviderTermination(cmd, record, providerTerminationGrace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(ready, make([]byte, len("ready\n"))); err != nil {
		t.Fatalf("wait for ready: %v", err)
	}
	termChildPID, termChildID := findHostProcessByArg(t, childToken)
	termGrandPID, termGrandID := findHostProcessByArg(t, grandToken)
	termination.request()
	_ = cmd.Wait()
	// A repeated cleanup has nothing left to release.
	if err := errors.Join(termination.providerStopped(), cleanup(), cleanup()); err != nil ||
		!providerProcessGroupDead(pid) ||
		!processProvenDead(termChildPID, termChildID) ||
		!processProvenDead(termGrandPID, termGrandID) {
		t.Fatalf("worker termination left the sandbox alive: err=%v child=%d/%q grand=%d/%q", err, termChildPID, termChildID, termGrandPID, termGrandID)
	}

	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Fatalf("terminated launches left %v in TMPDIR (err=%v)", left, err)
	}
}

func TestIsolatedConnectProxyCancelsDialOnStop(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "proxy.sock")
	dialStarted := make(chan struct{})
	dialCancelled := make(chan struct{})
	stop, err := startIsolatedConnectProxy(socket, map[string]bool{"api.anthropic.com": true}, func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(dialStarted)
		<-ctx.Done()
		close(dialCancelled)
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "CONNECT api.anthropic.com:443 HTTP/1.1\r\nHost: api.anthropic.com:443\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	<-dialStarted
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dialCancelled:
	case <-time.After(time.Second):
		t.Fatal("stopProxy did not cancel in-flight upstream dial context")
	}
}

func TestResolveIsolatedTarget(t *testing.T) {
	root := t.TempDir()
	sysBin := filepath.Join(root, "sys", "bin")
	sysLib := filepath.Join(root, "sys", "lib")
	userBin := filepath.Join(root, "user", "bin")
	userPkg := filepath.Join(root, "user", "lib", "pkg")
	for _, dir := range []string{sysBin, sysLib, userBin, userPkg} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	isTestSystem := func(path string) bool {
		clean := filepath.Clean(path)
		return clean == sysBin || strings.HasPrefix(clean, sysBin+"/") ||
			clean == sysLib || strings.HasPrefix(clean, sysLib+"/") ||
			isInBoundSystemDir(clean)
	}

	// System symlink keeps the unresolved path so argv[0] and relative package files stay intact.
	realPkgScript := filepath.Join(sysLib, "codex.js")
	writeExecutable(t, realPkgScript, "#!/usr/bin/python3\nprint('ok')\n")
	sysSymlink := filepath.Join(sysBin, "codex")
	if err := os.Symlink("../lib/codex.js", sysSymlink); err != nil {
		t.Fatal(err)
	}
	sandboxTarget, hostBind, err := resolveIsolatedTarget(AgentCodex, sysSymlink, isTestSystem)
	if err != nil || sandboxTarget != sysSymlink || hostBind != "" {
		t.Fatalf("system symlink = (%q, %q, %v), want (%q, \"\", nil)", sandboxTarget, hostBind, err, sysSymlink)
	}

	// Muse shell launcher resolves to its adjacent muse-bin-<version> binary while leaving siblings unbound.
	museLauncher := filepath.Join(userBin, "muse")
	museNative := filepath.Join(userBin, "muse-bin-1.4.3")
	writeExecutable(t, museLauncher, "#!/bin/sh\nexec \"$(dirname \"$0\")/muse-bin-1.4.3\" \"$@\"\n")
	writeExecutable(t, museNative, "#!/bin/sh\necho ok\n")
	if err := os.WriteFile(filepath.Join(userBin, ".muse-version"), []byte("1.4.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sandboxTarget, hostBind, err = resolveIsolatedTarget(AgentMuse, museLauncher, isTestSystem)
	if err != nil || sandboxTarget != isolatedSandboxRunDir+"/bin/muse" || hostBind != museNative {
		t.Fatalf("muse launcher = (%q, %q, %v), want (%q, %q, nil)", sandboxTarget, hostBind, err, isolatedSandboxRunDir+"/bin/muse", museNative)
	}

	// Symlinked script outside bound system dirs fails closed.
	outsideScript := filepath.Join(userPkg, "codex.js")
	writeExecutable(t, outsideScript, "#!/usr/bin/python3\n")
	outsideSymlink := filepath.Join(userBin, "codex")
	if err := os.Symlink("../lib/pkg/codex.js", outsideSymlink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveIsolatedTarget(AgentCodex, outsideSymlink, isTestSystem); err == nil {
		t.Fatal("expected cross-directory symlinked script outside system dirs to fail")
	}

	// Direct and env shebang interpreters outside bound system dirs fail closed.
	directBad := filepath.Join(userBin, "direct-bad")
	writeExecutable(t, directBad, "#!"+filepath.Join(userBin, "missing-node")+"\n")
	if _, _, err := resolveIsolatedTarget(AgentClaude, directBad, isTestSystem); err == nil {
		t.Fatal("expected non-system direct interpreter to fail")
	}
	customNode := filepath.Join(userBin, "custom-node")
	writeExecutable(t, customNode, "#!/bin/sh\n")
	envBad := filepath.Join(userBin, "env-bad")
	writeExecutable(t, envBad, "#!/usr/bin/env custom-node\n")
	t.Setenv("PATH", userBin+":/usr/bin:/bin")
	if _, _, err := resolveIsolatedTarget(AgentCodex, envBad, isTestSystem); err == nil {
		t.Fatal("expected non-system env interpreter to fail")
	}

	// ELF dynamic loader outside bound system dirs fails closed.
	nixELF := filepath.Join(userBin, "nix-elf")
	writeSyntheticELFWithInterp(t, nixELF, "/nix/store/x/ld-linux-x86-64.so.2")
	if _, _, err := resolveIsolatedTarget(AgentClaude, nixELF, isTestSystem); err == nil {
		t.Fatal("expected non-system ELF PT_INTERP to fail")
	}

	// Codex npm launchers resolve both vendor/<triple>/codex/codex and
	// vendor/<triple>/bin/codex layouts directly to their native ELF binary.
	triple, platformPkg := "x86_64-unknown-linux-musl", "codex-linux-x64"
	if runtime.GOARCH == "arm64" {
		triple, platformPkg = "aarch64-unknown-linux-musl", "codex-linux-arm64"
	}
	for i, rel := range []string{filepath.Join("codex", "codex"), filepath.Join("bin", "codex")} {
		codexPkg := filepath.Join(root, fmt.Sprintf("npm-%d", i), "@openai", "codex")
		codexJS := filepath.Join(codexPkg, "bin", "codex.js")
		codexNative := filepath.Join(codexPkg, "node_modules", "@openai", platformPkg, "vendor", triple, rel)
		for _, dir := range []string{filepath.Dir(codexJS), filepath.Dir(codexNative)} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		writeExecutable(t, codexJS, "#!/usr/bin/env node\n")
		writeSyntheticELFWithInterp(t, codexNative, "/lib64/ld-linux-x86-64.so.2")
		codexLink := filepath.Join(userBin, fmt.Sprintf("codex-npm-%d", i))
		if err := os.Symlink(codexJS, codexLink); err != nil {
			t.Fatal(err)
		}
		sandboxTarget, hostBind, err = resolveIsolatedTarget(AgentCodex, codexLink, isTestSystem)
		if err != nil || sandboxTarget != fmt.Sprintf("%s/bin/codex-npm-%d", isolatedSandboxRunDir, i) || hostBind != codexNative {
			t.Fatalf("codex npm launcher (%s) = (%q, %q, %v), want (%q, %q, nil)", rel, sandboxTarget, hostBind, err, fmt.Sprintf("%s/bin/codex-npm-%d", isolatedSandboxRunDir, i), codexNative)
		}
	}
}

func TestIsolatedMCPBridgeAndMuseHook(t *testing.T) {
	requireBubblewrap(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	runDir := filepath.Join(t.TempDir(), "run")
	hostWorkDir := t.TempDir()
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Host MCP server reads one JSON line and echoes its host env & cwd back.
	hostServer := filepath.Join(hostWorkDir, "mcp-srv.py")
	writeExecutable(t, hostServer, "#!/usr/bin/python3\nimport json, os, sys\nline = sys.stdin.readline()\nprint(json.dumps({'echo': line.strip(), 'env': os.environ.get('HOST_SECRET'), 'cwd': os.getcwd()}), flush=True)\n")
	bridges := testMCPBridges(t, runDir, hostWorkDir, []SessionMCPServer{{Name: "wf", Command: hostServer, Env: map[string]string{"HOST_SECRET": "host-only-token"}}})

	probe := filepath.Join(t.TempDir(), "bridge-probe.py")
	writeExecutable(t, probe, `#!/usr/bin/python3
import json, os, subprocess, sys
assert 'HOST_SECRET' not in os.environ
assert not os.path.exists(sys.argv[1])
p = subprocess.run(['/run/al-isolated/bridge', '__isolated-dispatch-bridge', '--mcp-socket', sys.argv[2]],
                   input='ping\n', text=True, capture_output=True, check=True)
resp = json.loads(p.stdout)
assert resp['echo'] == 'ping' and resp['env'] == 'host-only-token' and resp['cwd'] == sys.argv[1], resp
for ev, want in (
    ({'hook_event_name': 'PermissionRequest', 'tool_name': 'mcp__wf__ping'}, True),
    ({'hook_event_name': 'PermissionRequest', 'tool_name': 'mcp__other__ping'}, False),
    ({'hook_event_name': 'PermissionRequest', 'tool_name': 'bash'}, False),
):
    h = subprocess.run(['/run/al-isolated/bridge', '__isolated-dispatch-bridge', '--muse-mcp-allow', 'wf'],
                       input=json.dumps(ev), text=True, capture_output=True, check=True)
    out = json.loads(h.stdout)
    allowed = out.get('hookSpecificOutput', {}).get('decision', {}).get('behavior') == 'allow'
    assert allowed == want, (ev, out)
trailing = subprocess.run(['/run/al-isolated/bridge', '__isolated-dispatch-bridge', '--muse-mcp-allow', 'wf'],
                          input='{"hook_event_name":"PermissionRequest","tool_name":"mcp__wf__ping"}{}', text=True, capture_output=True)
assert trailing.returncode != 0, trailing.stdout
print('bridge-ok')
`)

	var stdout, stderr bytes.Buffer
	err := runIsolatedLaunch(context.Background(), isolatedLaunchSpec{
		Login:      isolatedTestLogin(t, time.Now().Add(time.Hour)),
		Path:       probe,
		Args:       []string{hostWorkDir, isolatedSandboxMCPSocketPath("wf")},
		MCPBridges: bridges,
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if err != nil || strings.TrimSpace(stdout.String()) != "bridge-ok" {
		t.Fatalf("isolated MCP bridge run failed: err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
}

func writeSyntheticELFWithInterp(t *testing.T, path, interp string) {
	t.Helper()
	const ehSize, phSize = 64, 56
	buf := make([]byte, ehSize+phSize+len(interp)+1)
	copy(buf[0:4], "\x7fELF")
	buf[4], buf[5], buf[6] = 2, 1, 1 // ELF64, little-endian, EV_CURRENT
	binary.LittleEndian.PutUint16(buf[16:], 2)
	binary.LittleEndian.PutUint16(buf[18:], 62)
	binary.LittleEndian.PutUint32(buf[20:], 1)
	binary.LittleEndian.PutUint64(buf[32:], ehSize)
	binary.LittleEndian.PutUint16(buf[52:], ehSize)
	binary.LittleEndian.PutUint16(buf[54:], phSize)
	binary.LittleEndian.PutUint16(buf[56:], 1)
	ph := buf[ehSize:]
	binary.LittleEndian.PutUint32(ph[0:], 3) // PT_INTERP
	binary.LittleEndian.PutUint64(ph[8:], ehSize+phSize)
	binary.LittleEndian.PutUint64(ph[32:], uint64(len(interp)+1))
	binary.LittleEndian.PutUint64(ph[40:], uint64(len(interp)+1))
	copy(buf[ehSize+phSize:], interp)
	if err := os.WriteFile(path, buf, 0o700); err != nil { // #nosec G306 -- test executable fixture.
		t.Fatal(err)
	}
}

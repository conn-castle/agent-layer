package agentdispatch

import (
	"bytes"
	"context"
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
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/quota"
)

const runtimeSessionID = "11111111-1111-4111-8111-111111111111"

func TestProcStatStartTimeSurvivesCommWithSpacesAndParens(t *testing.T) {
	remainder := "S 1 42 42 0 -1 4194560 100 0 0 0 5 3 0 0 20 0 1 0 777 123456 0"
	for _, comm := range []string{"(codex)", "(tmux: server)", "(a) (b)"} {
		content := "42 " + comm + " " + remainder
		if got := procStatStartTime(content); got != "777" {
			t.Fatalf("comm %q shifted starttime: got %q", comm, got)
		}
	}
	if got := procStatStartTime("no stat shape"); got != "" {
		t.Fatalf("malformed stat produced identity %q", got)
	}
}

func TestSessionLifecycleIsExplicitAndInspectable(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], "fresh")
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatalf("reserve session: %v", err)
	}
	session.ProviderSessionID = runtimeSessionID
	session.State = "durable"
	if err := persistSession(root, session); err != nil {
		t.Fatalf("persist session: %v", err)
	}
	now := time.Now().UTC()
	run.Record.State = dispatchStateCompleted
	run.Record.RecoveryState = recoveryResumeRequired
	run.Record.CompletedAt = &now
	run.Record.ProviderSessionID = runtimeSessionID
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatalf("complete record: %v", err)
	}
	loaded, err := loadSession(root, session.Name)
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	if loaded.ProviderSessionID != runtimeSessionID || loaded.State != "durable" {
		t.Fatalf("session lifecycle state = %#v", loaded)
	}
	record, err := loadRunRecord(root, run.Record.ID)
	if err != nil {
		t.Fatalf("load record: %v", err)
	}
	if record.ProviderSessionID != runtimeSessionID || record.State != dispatchStateCompleted {
		t.Fatalf("completed record = %#v", record)
	}
}

func TestRunnerRequiresProviderTerminalEvidence(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], "fresh")
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	_, err = executeProvider(providerCommand{
		Path:      "/bin/sh",
		Args:      []string{"-c", `printf '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}\n{"type":"agent_message","message":"partial"}\n'`},
		Env:       os.Environ(),
		Provider:  AgentCodex,
		SessionID: runtimeSessionID,
	}, []byte("prompt"), run, root, nil, func(string) error { return nil })
	requireDispatchExitCode(t, err, ExitTargetFailure)

	events, err := reduceStructuredTestEvent(AgentClaude, runtimeSessionID, []byte(`{"type":"result","session_id":"22222222-2222-4222-8222-222222222222","is_error":false}`))
	if err != nil || len(events) != 1 || events[0].Kind != eventFailure {
		t.Fatalf("Claude mismatched result = %#v, %v", events, err)
	}
}

func TestPreStartRetryCleansOnlyPrivateCaptures(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	writeDispatchStub(t, binDir, "codex", "")
	attempts := 0
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentCodex,
		Prompt:   "retry",
		Env:      []string{"PATH=" + testPath(binDir)},
		Stdout:   &stdout,
		Stderr:   io.Discard,
		LookPath: mockLookPath(binDir),
		NewCommand: func(_ string, args ...string) *exec.Cmd {
			attempts++
			if attempts == 1 {
				return exec.Command(filepath.Join(root, "missing-provider")) // #nosec G204 -- test-only missing executable.
			}
			return exec.Command("/bin/sh", "-c", `cat >/dev/null; printf '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}\n{"type":"agent_message","message":"retried"}\n{"type":"turn.completed"}\n'`) // #nosec G204 -- fixed test shell command.
		},
	})
	if err != nil {
		t.Fatalf("retry run: %v", err)
	}
	if attempts != 2 || stdout.String() != "retried" {
		t.Fatalf("attempts=%d stdout=%q", attempts, stdout.String())
	}
}

func TestCapableClaudePreStartRetryRecreatesLineageCapture(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	writeDispatchStub(t, binDir, "claude", "")
	attempts := 0
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:          root,
		Agent:         AgentClaude,
		Prompt:        "retry",
		Env:           []string{"PATH=" + testPath(binDir)},
		Stdout:        &stdout,
		Stderr:        io.Discard,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return "2.1.212", nil },
		NewCommand: func(_ string, args ...string) *exec.Cmd {
			attempts++
			if attempts == 1 {
				return exec.Command(filepath.Join(root, "missing-provider")) // #nosec G204 -- test-only missing executable.
			}
			sessionID := ""
			for index, arg := range args {
				if arg == "--session-id" && index+1 < len(args) {
					sessionID = args[index+1]
				}
			}
			return exec.Command("/bin/sh", "-c", `printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool","name":"Agent"}]}}' '{"type":"system","subtype":"task_started","task_id":"task","tool_use_id":"tool","task_type":"local_agent"}' '{"type":"system","subtype":"task_notification","task_id":"task","status":"completed"}'; printf '{"type":"result","session_id":"%s","is_error":false,"result":"retried"}\n' "$1"`, "sh", sessionID) // #nosec G204 -- fixed test shell command with caller-assigned test session.
		},
	})
	if err != nil {
		t.Fatalf("retry run: %v", err)
	}
	if attempts != 2 || stdout.String() != "retried" {
		t.Fatalf("attempts=%d stdout=%q", attempts, stdout.String())
	}
	sessions, err := listSessions(root)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions=%#v err=%v", sessions, err)
	}
	record, err := loadRunRecord(root, sessions[0].RunID)
	if err != nil {
		t.Fatalf("load retried record: %v", err)
	}
	lineage, err := os.ReadFile(record.LineagePath)
	if err != nil {
		t.Fatalf("retried lineage capture missing: %v", err)
	}
	for _, want := range []string{`"kind":"task_started"`, `"kind":"task_terminal"`, `"status":"completed"`} {
		if !strings.Contains(string(lineage), want) {
			t.Fatalf("retried lineage capture missing %q: %s", want, lineage)
		}
	}
}

func TestProviderVersionFailureIsUnavailable(t *testing.T) {
	_, err := requireSupportedVersion("ignored", AgentCodex, func(string, string) (string, error) { return "", errors.New("unreadable") })
	requireDispatchExitCode(t, err, ExitUnavailable)
}

func TestProviderProcessErrorsNameTheCorrectLifecyclePhase(t *testing.T) {
	startErr := providerStartError(AgentCodex, errors.New("start failed"))
	if !strings.Contains(startErr.Error(), "start codex") {
		t.Fatalf("start error = %q", startErr)
	}
	waitErr := providerWaitError(AgentCodex, errors.New("wait failed"))
	if !strings.Contains(waitErr.Error(), "wait for codex") {
		t.Fatalf("wait error = %q", waitErr)
	}
}

// TestProviderNotFoundNamesBinaryAndSearchedPath proves a GUI-launched
// dispatch server reports which binary is missing and the PATH it searched.
func TestProviderNotFoundNamesBinaryAndSearchedPath(t *testing.T) {
	t.Setenv("PATH", "/gui/bin:/usr/bin")
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	preflight := Start(StartOptions{
		Root: root, Agent: AgentCodex, Prompt: "Review", Env: []string{},
		LookPath: func(string) (string, error) { return "", exec.ErrNotFound },
		launchWorker: func(string, string, string) (launchedWorker, error) {
			t.Fatal("missing provider launched a worker")
			return launchedWorker{}, nil
		},
	})
	for _, tc := range []struct {
		err    error
		binary string
	}{
		{preflight, "codex"},
		{providerStartError(AgentAntigravity, exec.ErrNotFound), "agy"},
	} {
		message := requireDispatchExitError(t, tc.err, ExitUnavailable).Error()
		for _, want := range []string{"requires `" + tc.binary + "` on PATH", `PATH="/gui/bin:/usr/bin"`, "reconnect the agent-layer MCP server"} {
			if !strings.Contains(message, want) {
				t.Fatalf("provider-not-found message %q missing %q", message, want)
			}
		}
	}
}

// TestProviderRelativePathEntryIsReportedAsFirstMatch proves a provider whose
// first PATH match is under a relative entry is not reported as missing, from
// preflight or from the worker's own start lookup.
func TestProviderRelativePathEntryIsReportedAsFirstMatch(t *testing.T) {
	t.Setenv("PATH", "bin:/usr/bin")
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	preflight := Start(StartOptions{
		Root: root, Agent: AgentCodex, Prompt: "Review", Env: []string{},
		LookPath: func(string) (string, error) { return "bin/codex", &exec.Error{Name: "codex", Err: exec.ErrDot} },
		launchWorker: func(string, string, string) (launchedWorker, error) {
			t.Fatal("relative provider launched a worker")
			return launchedWorker{}, nil
		},
	})
	relative := &exec.Error{Name: "codex", Err: exec.ErrDot}
	for _, tc := range []struct {
		err     error
		located string
	}{
		{preflight, "bin/codex"},
		{providerStartError(AgentCodex, relative), ""},
	} {
		message := requireDispatchExitError(t, tc.err, ExitUnavailable).Error()
		for _, want := range []string{"cannot run `codex`", relativeProviderReason("codex", tc.located), relative.Error(), `PATH="bin:/usr/bin"`} {
			if !strings.Contains(message, want) {
				t.Fatalf("relative PATH message %q missing %q", message, want)
			}
		}
		if strings.Contains(message, "was not found") {
			t.Fatalf("relative PATH message %q reports the provider as missing", message)
		}
	}
}

func TestTerminalCommitKeepsAnswerRunAndClaimCoherent(t *testing.T) {
	newRunning := func(t *testing.T) (string, *dispatchRun, Session) {
		t.Helper()
		root := t.TempDir()
		run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
		if err != nil {
			t.Fatalf("new run: %v", err)
		}
		session, err := reserveSession(root, run, testDispatchSessionRetention)
		if err != nil {
			t.Fatalf("reserve session: %v", err)
		}
		run.Record.State = dispatchStateRunning
		run.Record.RecoveryState = recoveryAcceptanceUnknown
		if err := writeRunRecord(run.Dir, &run.Record); err != nil {
			t.Fatalf("start run: %v", err)
		}
		return root, run, session
	}

	t.Run("answer write failure terminalizes without publication", func(t *testing.T) {
		root, run, session := newRunning(t)
		blockedParent := filepath.Join(root, "not-a-directory")
		if err := os.WriteFile(blockedParent, []byte("blocked"), 0o600); err != nil {
			t.Fatalf("write blocking file: %v", err)
		}
		run.Record.AnswerPath = filepath.Join(blockedParent, "answer.txt")
		err := completeDispatchSuccess(dispatchExecution{Root: root, Run: run, Session: session, Stderr: io.Discard}, executionResult{Answer: "validated"}, session)
		requireDispatchExitCode(t, err, ExitConfig)
		record, loadErr := loadRunRecord(root, run.Record.ID)
		if loadErr != nil || record.State != dispatchStateFailed {
			t.Fatalf("failed answer publication record = %#v, %v", record, loadErr)
		}
	})

	t.Run("completed record conflict retracts answer and releases claim", func(t *testing.T) {
		root, run, session := newRunning(t)
		current, err := loadRunRecord(root, run.Record.ID)
		if err != nil {
			t.Fatalf("load current run: %v", err)
		}
		now := time.Now().UTC()
		current.State = dispatchStateCancelled
		current.CompletedAt = &now
		if err := writeRunRecord(run.Dir, &current); err != nil {
			t.Fatalf("cancel current run: %v", err)
		}
		err = completeDispatchSuccess(dispatchExecution{Root: root, Run: run, Session: session, Stderr: io.Discard}, executionResult{Answer: "validated"}, session)
		requireDispatchExitCode(t, err, ExitTargetFailure)
		if _, statErr := os.Stat(run.Record.AnswerPath); !os.IsNotExist(statErr) {
			t.Fatalf("terminal record conflict retained published answer: %v", statErr)
		}
		retained, loadErr := loadSession(root, session.Name)
		if loadErr != nil || retained.ActiveRunID != "" {
			t.Fatalf("terminal record conflict retained claim = %#v, %v", retained, loadErr)
		}
	})

	t.Run("claim cleanup failure preserves durable success", func(t *testing.T) {
		root, run, session := newRunning(t)
		mappingPath, err := sessionPath(root, session.Name)
		if err != nil {
			t.Fatalf("session path: %v", err)
		}
		if err := os.WriteFile(mappingPath, []byte("not-json"), 0o600); err != nil {
			t.Fatalf("corrupt test mapping: %v", err)
		}
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		err = completeDispatchSuccess(dispatchExecution{Root: root, Run: run, Session: session, Stdout: &stdout, Stderr: &stderr}, executionResult{Answer: "validated"}, session)
		if err != nil {
			t.Fatalf("claim cleanup changed completed outcome: %v", err)
		}
		record, loadErr := loadRunRecord(root, run.Record.ID)
		if loadErr != nil || record.State != dispatchStateCompleted || stdout.String() != "validated" || stderr.Len() == 0 {
			t.Fatalf("claim cleanup result record=%#v stdout=%q stderr=%q err=%v", record, stdout.String(), stderr.String(), loadErr)
		}
	})
}

// isolatedProbeCLI checks the sandbox from inside and exits 42 only if every check passes.
const isolatedProbeCLI = `#!/usr/bin/python3
import json, os, socket, ssl, sys, urllib.parse
host_secret, host_port, allowed, denied, login, token_path, ca_pem = sys.argv[1:]
# Stdin names the selected token, then every secret that must stay outside.
token, *outside = sys.stdin.read().split()
assert os.environ['HOME'] == '/home/agent' and os.getcwd() == '/workspace'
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

// isolatedTestLogin writes synthetic Claude and Grok logins expiring at expires
// and returns the request that selects the Claude one.
func isolatedTestLogin(t *testing.T, expires time.Time) quota.IsolatedCredentialRequest {
	t.Helper()
	root, home := t.TempDir(), t.TempDir()
	for path, body := range map[string]string{
		filepath.Join(home, ".claude", ".credentials.json"): fmt.Sprintf(
			`{"claudeAiOauth":{"accessToken":"claude-tok","refreshToken":"claude-ref","expiresAt":%d}}`, expires.UnixMilli()),
		filepath.Join(root, ".grok-config", "auth.json"): fmt.Sprintf(
			`{"https://auth.x.ai::cli":{"auth_mode":"oidc","key":"grok-tok","refresh_token":"grok-ref","expires_at":%q}}`, expires.Format(time.RFC3339)),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return quota.IsolatedCredentialRequest{
		Agent: AgentClaude, Project: &config.ProjectConfig{Root: root}, WorkDir: root,
		Env: []string{"HOME=" + home, "AL_ISOLATED_HOST_SECRET=must-not-leak"},
	}
}

func TestIsolatedLaunchBoundary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isolated dispatch requires Linux Bubblewrap")
	}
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
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 || stdout.String() != "stdout-ok\n" || stderr.String() != "stderr-ok\n" {
			t.Fatalf("isolated %s run: err=%v stdout=%q stderr=%q", tc.agent, err, stdout.String(), stderr.String())
		}
		if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
			t.Fatalf("launch left %v in TMPDIR (err=%v)", left, err)
		}
	}
}

func TestIsolatedLaunchTermination(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isolated dispatch requires Linux Bubblewrap")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	spec := isolatedLaunchSpec{
		Login: isolatedTestLogin(t, time.Now().Add(time.Hour)),
		Path:  "/usr/bin/python3",
		Args:  []string{"-c", "import subprocess, time; subprocess.Popen(['/usr/bin/sleep', '60'], start_new_session=True); print('ready', flush=True); time.sleep(60)"},
	}

	// Cancellation reaps the sandbox, including its detached grandchild.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := spec
	cancelled.Stdout = dispatchTestWriter(func(data []byte) (int, error) {
		cancel()
		return len(data), nil
	})
	if err := runIsolatedLaunch(ctx, cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled launch err=%v, want context.Canceled", err)
	}

	// The dispatch worker's own process-group termination also owns the sandbox.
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
	termination.request()
	_ = cmd.Wait()
	// A repeated cleanup has nothing left to release.
	if err := errors.Join(termination.providerStopped(), cleanup(), cleanup()); err != nil || !providerProcessGroupDead(pid) {
		t.Fatalf("worker termination left the sandbox alive: %v", err)
	}

	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Fatalf("terminated launches left %v in TMPDIR (err=%v)", left, err)
	}
}

func TestIsolatedLaunchFailClosed(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	marker := filepath.Join(t.TempDir(), "host-ran")
	target := filepath.Join(t.TempDir(), "touch-host")
	// Exits 0 inside a sandbox, where the marker path does not exist, so a
	// case that wrongly launches is caught as a missing error.
	writeExecutable(t, target, "#!/bin/sh\necho ran >"+marker+"\nexit 0\n")
	failingBwrap := t.TempDir()
	if err := os.Symlink("/usr/bin/false", filepath.Join(failingBwrap, "bwrap")); err != nil {
		t.Fatal(err)
	}
	login := isolatedTestLogin(t, time.Now().Add(time.Hour))
	expiring := isolatedTestLogin(t, time.Now().Add(time.Minute))
	for name, tc := range map[string]struct {
		edit func(*isolatedLaunchSpec)
		path string
	}{
		"unsupported agent":  {edit: func(s *isolatedLaunchSpec) { s.Login.Agent = "copilot" }},
		"relative path":      {edit: func(s *isolatedLaunchSpec) { s.Path = "./touch-host" }},
		"missing login":      {edit: func(s *isolatedLaunchSpec) { s.Login.Env = []string{"HOME=" + t.TempDir()} }},
		"expiring login":     {edit: func(s *isolatedLaunchSpec) { s.Login = expiring }},
		"API key login":      {edit: func(s *isolatedLaunchSpec) { s.Login.Env = append(s.Login.Env, "ANTHROPIC_API_KEY=claude-tok") }},
		"missing Bubblewrap": {path: t.TempDir()},
		"failing Bubblewrap": {path: failingBwrap},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.path != "" {
				t.Setenv("PATH", tc.path)
			}
			spec := isolatedLaunchSpec{Login: login, Path: target}
			if tc.edit != nil {
				tc.edit(&spec)
			}
			err := runIsolatedLaunch(context.Background(), spec)
			if err == nil || strings.Contains(err.Error(), "claude-tok") {
				t.Fatalf("err=%v, want an error that names no credential", err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("target ran on the host (marker stat: %v)", err)
			}
			if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
				t.Fatalf("failed launch left %v in TMPDIR (err=%v)", left, err)
			}
		})
	}
}

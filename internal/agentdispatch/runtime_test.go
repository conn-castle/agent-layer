package agentdispatch

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

func TestIsolatedLaunchBoundary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Bubblewrap isolation tests require Linux")
	}
	hostProject := t.TempDir()
	planted := filepath.Join(hostProject, "planted.txt")
	if err := os.WriteFile(planted, []byte("host-secret"), 0o600); err != nil {
		t.Fatalf("write planted file: %v", err)
	}
	t.Setenv("AL_ISOLATED_HOST_SECRET", "must-not-leak")

	// External CLI outside /usr with a sibling secret that must stay invisible.
	cliDir := t.TempDir()
	siblingSecret := filepath.Join(cliDir, "sibling.secret")
	if err := os.WriteFile(siblingSecret, []byte("sibling"), 0o600); err != nil {
		t.Fatalf("write sibling secret: %v", err)
	}
	targetCLI := filepath.Join(cliDir, "probe-cli")
	cliScript := "#!/usr/bin/python3\n" +
		"import os, socket, ssl, sys, urllib.parse\n" +
		"payload = sys.stdin.read()\n" +
		"assert payload == 'stdin-payload', payload\n" +
		"assert os.environ.get('HOME') == '/home/agent', os.environ\n" +
		"assert os.getcwd() == '/workspace', os.getcwd()\n" +
		"assert 'AL_ISOLATED_HOST_SECRET' not in os.environ\n" +
		"assert os.environ.get('EXPLICIT_TOKEN') == 'visible'\n" +
		"open('/home/agent/h.txt', 'w').write('ok')\n" +
		"open('/workspace/w.txt', 'w').write('ok')\n" +
		"for p in (sys.argv[1], sys.argv[2], '/usr/local', '/usr/src', '/usr/include'):\n" +
		"    assert not os.path.exists(p), f'host path leaked: {p}'\n" +
		"try:\n" +
		"    socket.create_connection(('127.0.0.1', int(sys.argv[3])), timeout=1)\n" +
		"    raise AssertionError('reached host loopback')\n" +
		"except OSError:\n" +
		"    pass\n" +
		"proxy = urllib.parse.urlparse(os.environ['HTTPS_PROXY'])\n" +
		"def raw_req(req):\n" +
		"    with socket.create_connection((proxy.hostname, proxy.port), timeout=5) as c:\n" +
		"        c.sendall(req.encode())\n" +
		"        return c.recv(256).decode(errors='replace').splitlines()[0]\n" +
		"for req, want in [\n" +
		"    ('CONNECT denied.example:443 HTTP/1.1\\r\\nHost: denied.example:443\\r\\n\\r\\n', ' 403 '),\n" +
		"    ('CONNECT allowed.example:8443 HTTP/1.1\\r\\nHost: allowed.example:8443\\r\\n\\r\\n', ' 403 '),\n" +
		"    ('CONNECT 127.0.0.1:443 HTTP/1.1\\r\\nHost: 127.0.0.1:443\\r\\n\\r\\n', ' 403 '),\n" +
		"    ('GET http://allowed.example/ HTTP/1.1\\r\\nHost: allowed.example\\r\\n\\r\\n', ' 405 '),\n" +
		"    ('CONNECT allowed.example:443 HTTP/1.1\\r\\nHost: evil.example:443\\r\\n\\r\\n', ' 400 '),\n" +
		"]:\n" +
		"    line = raw_req(req)\n" +
		"    assert want in line, f'{req!r} -> {line!r}'\n" +
		"with socket.create_connection((proxy.hostname, proxy.port), timeout=5) as c:\n" +
		"    c.sendall(b'CONNECT allowed.example:443 HTTP/1.1\\r\\nHost: allowed.example:443\\r\\n\\r\\n')\n" +
		"    head = b''\n" +
		"    while b'\\r\\n\\r\\n' not in head:\n" +
		"        head += c.recv(1024)\n" +
		"    assert head.startswith(b'HTTP/1.1 200 '), head\n" +
		"    ctx = ssl.create_default_context(cafile='/home/agent/ca.pem')\n" +
		"    with ctx.wrap_socket(c, server_hostname='allowed.example') as tls:\n" +
		"        tls.sendall(b'GET / HTTP/1.1\\r\\nHost: allowed.example\\r\\nConnection: close\\r\\n\\r\\n')\n" +
		"        resp = b''\n" +
		"        while chunk := tls.recv(1024):\n" +
		"            resp += chunk\n" +
		"    assert resp.endswith(b'tls-ok'), resp\n" +
		"print('stdout-ok')\n" +
		"print('stderr-ok', file=sys.stderr)\n"
	if err := os.WriteFile(targetCLI, []byte(cliScript), 0o700); err != nil { // #nosec G306 -- executable synthetic test CLI fixture.
		t.Fatalf("write target CLI: %v", err)
	}

	hostListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("host listener: %v", err)
	}
	var hostHits atomic.Int32
	go func() {
		for {
			conn, acceptErr := hostListener.Accept()
			if acceptErr != nil {
				return
			}
			hostHits.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = hostListener.Close() })
	hostPort := hostListener.Addr().(*net.TCPAddr).Port

	tlsServer, caPEM := startOfflineTLSServer(t, "allowed.example", "tls-ok")
	var dialMu sync.Mutex
	var dialed []string
	var stdout, stderr bytes.Buffer
	launch, err := prepareIsolatedLaunch(isolatedLaunchSpec{
		Path:         targetCLI,
		Args:         []string{planted, siblingSecret, strconv.Itoa(hostPort)},
		Env:          []string{"EXPLICIT_TOKEN=visible"},
		AllowedHosts: []string{"ALLOWED.example"},
		Stdin:        strings.NewReader("stdin-payload"),
		Stdout:       &stdout,
		Stderr:       &stderr,
		dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialMu.Lock()
			dialed = append(dialed, addr)
			dialMu.Unlock()
			if addr != "allowed.example.:443" {
				return nil, fmt.Errorf("unexpected upstream dial %q", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, tlsServer.Listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatalf("prepareIsolatedLaunch: %v", err)
	}
	if err := os.WriteFile(filepath.Join(launch.HomeDir, "ca.pem"), caPEM, 0o600); err != nil {
		_ = launch.Close()
		t.Fatalf("write sandbox CA: %v", err)
	}
	wait, err := launch.Start(context.Background())
	if err != nil {
		t.Fatalf("launch.Start: %v", err)
	}
	if err := wait(); err != nil {
		t.Fatalf("isolated run failed: %v (stdout=%q stderr=%q)", err, stdout.String(), stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "stdout-ok" || strings.TrimSpace(stderr.String()) != "stderr-ok" {
		t.Fatalf("streams stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if hostHits.Load() != 0 {
		t.Fatalf("sandbox reached host loopback listener %d time(s)", hostHits.Load())
	}
	if !slices.Equal(dialed, []string{"allowed.example.:443"}) {
		t.Fatalf("dialed = %v, want [allowed.example.:443]", dialed)
	}
	if _, statErr := os.Stat(launch.HomeDir); !os.IsNotExist(statErr) {
		t.Fatalf("disposable home not reaped: %v", statErr)
	}
	if _, statErr := os.Stat(launch.WorkspaceDir); !os.IsNotExist(statErr) {
		t.Fatalf("disposable workspace not reaped: %v", statErr)
	}
}

func TestIsolatedLaunchExitCancellationAndOwnership(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Bubblewrap isolation tests require Linux")
	}
	t.Run("preserves exit status", func(t *testing.T) {
		err := runIsolatedLaunch(context.Background(), isolatedLaunchSpec{
			Path: "/usr/bin/python3",
			Args: []string{"-c", "import sys; sys.exit(42)"},
		})
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
			t.Fatalf("got err=%v, want exit code 42", err)
		}
	})

	t.Run("cancellation reaps sandbox and detached grandchild", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		defer func() { _ = r.Close() }()
		launch, err := prepareIsolatedLaunch(isolatedLaunchSpec{
			Path:   "/usr/bin/python3",
			Args:   []string{"-c", "import subprocess, time; subprocess.Popen(['/usr/bin/sleep', '60'], start_new_session=True); print('ready', flush=True); time.sleep(60)"},
			Stdout: w,
		})
		if err != nil {
			_ = w.Close()
			t.Fatalf("prepareIsolatedLaunch: %v", err)
		}
		wait, err := launch.Start(ctx)
		_ = w.Close()
		if err != nil {
			t.Fatalf("launch.Start: %v", err)
		}
		buf := make([]byte, 6)
		if _, err := io.ReadFull(r, buf); err != nil {
			cancel()
			_ = wait()
			t.Fatalf("wait for ready: %v", err)
		}
		cancel()
		if err := wait(); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled wait err=%v, want context.Canceled", err)
		}
		if _, statErr := os.Stat(launch.WorkspaceDir); !os.IsNotExist(statErr) {
			t.Fatalf("cancelled launch workspace not reaped: %v", statErr)
		}
	})

	t.Run("compatible with dispatch worker process ownership", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		defer func() { _ = r.Close() }()
		launch, err := prepareIsolatedLaunch(isolatedLaunchSpec{
			Path:   "/usr/bin/python3",
			Args:   []string{"-c", "import time; print('ready', flush=True); time.sleep(60)"},
			Stdout: w,
		})
		if err != nil {
			_ = w.Close()
			t.Fatalf("prepareIsolatedLaunch: %v", err)
		}
		defer func() { _ = launch.Close() }()
		prepareProviderProcessGroup(launch.Cmd)
		if err := launch.Cmd.Start(); err != nil {
			_ = w.Close()
			t.Fatalf("Cmd.Start: %v", err)
		}
		_ = w.Close()
		pid := launch.Cmd.Process.Pid
		record := RunRecord{PID: pid, ProcessGroupID: pid, ProcessStartIdentity: processStartIdentity(pid)}
		term, err := newStartedProviderTermination(launch.Cmd, record, providerTerminationGrace)
		if err != nil {
			_ = launch.Cmd.Process.Kill()
			_, _ = reapOwnedProviderLeader(launch.Cmd, record.ProcessStartIdentity)
			t.Fatalf("newStartedProviderTermination: %v", err)
		}
		if _, err := io.ReadFull(r, make([]byte, 6)); err != nil {
			t.Fatalf("wait for ready: %v", err)
		}
		term.request()
		// Mirror runner.go's awaitProviderCompletion: reap the exiting leader so
		// Linux releases its process group while termination proves group death.
		reaped := false
		for !reaped {
			reaped, _ = reapOwnedProviderLeader(launch.Cmd, record.ProcessStartIdentity)
			if !reaped {
				time.Sleep(10 * time.Millisecond)
			}
		}
		<-term.done
		if term.err != nil {
			t.Fatalf("provider termination failed: %v", term.err)
		}
		if !providerProcessGroupDead(pid) {
			t.Fatalf("process group %d still alive", pid)
		}
	})
}

func TestIsolatedLaunchFailClosed(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "host-ran.txt")
	target := filepath.Join(t.TempDir(), "touch-host")
	if err := os.WriteFile(target, []byte("#!/bin/sh\necho ran >"+marker+"\n"), 0o700); err != nil { // #nosec G306 -- executable synthetic test fixture.
		t.Fatalf("write target: %v", err)
	}
	cases := []struct {
		name string
		spec isolatedLaunchSpec
	}{
		{name: "empty path", spec: isolatedLaunchSpec{}},
		{name: "relative path", spec: isolatedLaunchSpec{Path: "./touch-host"}},
		{name: "reserved HOME env", spec: isolatedLaunchSpec{Path: target, Env: []string{"HOME=/tmp"}}},
		{name: "reserved HTTPS_PROXY env", spec: isolatedLaunchSpec{Path: target, Env: []string{"https_proxy=http://127.0.0.1:1"}}},
		{name: "IP literal host", spec: isolatedLaunchSpec{Path: target, AllowedHosts: []string{"127.0.0.1"}}},
		{name: "wildcard host", spec: isolatedLaunchSpec{Path: target, AllowedHosts: []string{"*.example.com"}}},
		{name: "single label host", spec: isolatedLaunchSpec{Path: target, AllowedHosts: []string{"localhost"}}},
		{name: "host with port", spec: isolatedLaunchSpec{Path: target, AllowedHosts: []string{"api.example.com:443"}}},
		{name: "missing bwrap", spec: isolatedLaunchSpec{Path: target, bwrapPath: filepath.Join(t.TempDir(), "missing-bwrap")}},
		{name: "failing bwrap", spec: isolatedLaunchSpec{Path: target, bwrapPath: "/usr/bin/false"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := runIsolatedLaunch(context.Background(), tc.spec); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("target executed on host for %s", tc.name)
			}
		})
	}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{path: "/usr/bin/python3", want: false},
		{path: "/bin/sh", want: false},
		{path: "/usr/local/bin/mycli", want: true},
		{path: "/usr/local/src/tool", want: true},
		{path: "/home/user/.local/bin/claude", want: true},
	} {
		if got := needsIndividualTargetMount(tc.path); got != tc.want {
			t.Fatalf("needsIndividualTargetMount(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	t.Run("direct out-of-sandbox bridge invocation refuses host execution", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("/tmp", "al-br-*")
		if err != nil {
			t.Fatalf("mkdtemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "p.sock")
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		for _, socketArg := range []string{sockPath, "/run/al-isolated/proxy.sock"} {
			if code := RunIsolatedBridge([]string{socketArg, "--", target}); code == 0 {
				t.Fatalf("out-of-sandbox bridge exited 0 for socket %q", socketArg)
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("out-of-sandbox bridge executed target on host for socket %q", socketArg)
			}
		}
	})

	if runtime.GOOS != "linux" {
		if err := runIsolatedLaunch(context.Background(), isolatedLaunchSpec{Path: target}); err == nil {
			t.Fatal("expected unsupported platform error on non-Linux")
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("target executed on non-Linux host")
		}
	}
}

func startOfflineTLSServer(t *testing.T, dnsName string, body string) (*httptest.Server, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		DNSNames:              []string{dnsName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

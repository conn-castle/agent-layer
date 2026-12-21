package agentdispatch

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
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
	"strings"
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

// isolatedProbeCLI checks the authenticated sandbox from inside and exits 42 only if every check passes.
const isolatedProbeCLI = `#!/usr/bin/python3
import errno, hashlib, json, os, socket, ssl, stat, sys, urllib.parse
secret_path, host_port, allowed_host, denied_host, cred_rel, tok_field, want_hash, forbid_toks_json, ca_pem = sys.argv[1:10]
forbid_toks = json.loads(forbid_toks_json)
assert sys.stdin.read() == 'stdin-payload'
assert os.environ['HOME'] == '/home/agent' and os.getcwd() == '/workspace'
assert 'AL_ISOLATED_HOST_SECRET' not in os.environ
assert sorted(int(fd) for fd in os.listdir('/proc/self/fd'))[:3] == [0, 1, 2]
assert len(os.listdir('/proc/self/fd')) == 4, os.listdir('/proc/self/fd')
cred_path = '/home/agent/' + cred_rel
st = os.stat(cred_path)
assert stat.S_IMODE(st.st_mode) == 0o600, oct(stat.S_IMODE(st.st_mode))
cred_body = open(cred_path).read()
doc = json.loads(cred_body)
val = doc
for part in tok_field.split('|'):
    val = val[part]
assert hashlib.sha256(val.encode()).hexdigest() == want_hash
env_blob = '\n'.join(f'{k}={v}' for k, v in os.environ.items())
cmd_blob = open('/proc/self/cmdline', 'rb').read().decode('latin-1') + open(f'/proc/{os.getppid()}/cmdline', 'rb').read().decode('latin-1')
assert val not in env_blob and val not in cmd_blob
for tok in forbid_toks:
    assert tok not in cred_body and tok not in env_blob, 'forbidden secret leaked: ' + tok
try:
    open(cred_path, 'w').write('mut')
    sys.exit('credential file is writable')
except OSError as e:
    assert e.errno == errno.EROFS, e
found = []
for walk_root, _, files in os.walk('/home/agent'):
    for f in files:
        found.append(os.path.relpath(os.path.join(walk_root, f), '/home/agent'))
assert found == [cred_rel], f'unexpected files in home: {found}'
for d in ('/home/agent', os.path.dirname(cred_path), '/workspace'):
    open(d + '/probe', 'w').write('ok')
for p in (secret_path, '/usr/local', '/usr/src', '/usr/include'):
    assert not os.path.exists(p), 'host path leaked: ' + p
try:
    socket.create_connection(('127.0.0.1', int(host_port)), timeout=1)
    sys.exit('reached host loopback')
except OSError:
    pass
proxy = urllib.parse.urlparse(os.environ['HTTPS_PROXY'])
def proxy_request(line):
    c = socket.create_connection((proxy.hostname, proxy.port), timeout=5)
    c.sendall((line + ' HTTP/1.1\r\nHost: ' + allowed_host + '\r\n\r\n').encode())
    return c, c.recv(256).split(b'\r\n')[0]
for line, status in ((f'CONNECT {denied_host}:443', b' 403 '), (f'CONNECT {allowed_host}:8443', b' 403 '),
                     ('CONNECT 127.0.0.1:443', b' 403 '), (f'GET http://{allowed_host}/', b' 405 ')):
    c, resp_line = proxy_request(line)
    c.close()
    assert status in resp_line, (line, resp_line)
c, status = proxy_request(f'CONNECT {allowed_host}:443')
assert b' 200 ' in status, status
ctx = ssl.create_default_context(cadata=ca_pem)
with ctx.wrap_socket(c, server_hostname=allowed_host) as tls:
    tls.sendall(b'GET / HTTP/1.0\r\n\r\n')
    resp = b''
    while chunk := tls.recv(1024):
        resp += chunk
assert resp.endswith(b'tls-ok'), resp
print('stdout-ok')
print('stderr-ok', file=sys.stderr)
sys.exit(42)
`

func writeIsolatedSyntheticAuth(t *testing.T, now time.Time) (project *config.ProjectConfig, hostEnv []string, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	root, home := filepath.Join(dir, "root"), filepath.Join(dir, "home")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	fresh := now.Add(2 * time.Hour)
	jwt := "a." + base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, fresh.Unix()))) + ".b"
	files = map[string]string{
		filepath.Join(home, ".claude", ".credentials.json"): fmt.Sprintf(
			`{"claudeAiOauth":{"accessToken":"claude-tok","refreshToken":"claude-ref","expiresAt":%d,"accountUuid":"acct-drop"},"mcpOAuth":{"s":{"accessToken":"mcp-secret"}}}`,
			fresh.UnixMilli()),
		filepath.Join(home, ".codex", "auth.json"): fmt.Sprintf(
			`{"auth_mode":"chatgpt","OPENAI_API_KEY":"sk-codex-drop","tokens":{"access_token":%q,"refresh_token":"codex-ref"}}`, jwt),
		filepath.Join(root, ".grok-config", "auth.json"): fmt.Sprintf(
			`{"https://auth.x.ai::cli":{"auth_mode":"oidc","key":"grok-tok","refresh_token":"grok-ref","expires_at":%q,"first_name":"GrokFirst","profile_image_asset_id":"img-drop"},"api":{"auth_mode":"api_key","key":"xai-drop"}}`,
			fresh.Format(time.RFC3339)),
	}
	for p, body := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &config.ProjectConfig{Root: root}, []string{"HOME=" + home, "AL_ISOLATED_HOST_SECRET=must-not-leak"}, files
}

func startOfflineDomainTLSServer(t *testing.T, dnsNames ...string) (*httptest.Server, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: dnsNames,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "tls-ok")
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestIsolatedLaunchBoundary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isolated dispatch requires Linux Bubblewrap")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("AL_ISOLATED_HOST_SECRET", "must-not-leak")
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	project, hostEnv, authFiles := writeIsolatedSyntheticAuth(t, now)
	// The CLI lives outside the system directories, beside a secret it must not see.
	hostDir := t.TempDir()
	secret := filepath.Join(hostDir, "host.secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(hostDir, "probe-cli")
	writeExecutable(t, cli, isolatedProbeCLI)
	server, caPEM := startOfflineDomainTLSServer(t, "api.anthropic.com", "cli-chat-proxy.grok.com")
	_, hostPort, _ := net.SplitHostPort(server.Listener.Addr().String())

	for _, tc := range []struct {
		agent, allowed, denied, rel, field, want string
		forbid                                   []string
	}{
		{
			agent: AgentClaude, allowed: "api.anthropic.com", denied: "chatgpt.com",
			rel: ".claude/.credentials.json", field: "claudeAiOauth|accessToken", want: "claude-tok",
			forbid: []string{"claude-ref", "mcp-secret", "acct-drop", "codex-ref", "sk-codex-drop", "grok-tok", "grok-ref", "xai-drop", "must-not-leak"},
		},
		{
			agent: AgentGrok, allowed: "cli-chat-proxy.grok.com", denied: "api.anthropic.com",
			rel: ".grok/auth.json", field: "https://auth.x.ai::cli|key", want: "grok-tok",
			forbid: []string{"grok-ref", "xai-drop", "GrokFirst", "img-drop", "claude-tok", "claude-ref", "sk-codex-drop", "must-not-leak"},
		},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			sum := sha256.Sum256([]byte(tc.want))
			forbidJSON, _ := json.Marshal(tc.forbid)
			var stdout, stderr bytes.Buffer
			err := runIsolatedLaunch(context.Background(), isolatedLaunchSpec{
				Agent: tc.agent, Project: project, WorkDir: project.Root, HostEnv: hostEnv, Now: now,
				Path:   cli,
				Args:   []string{secret, hostPort, tc.allowed, tc.denied, tc.rel, tc.field, hex.EncodeToString(sum[:]), string(forbidJSON), caPEM},
				Stdin:  strings.NewReader("stdin-payload"),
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
				t.Fatalf("isolated run: err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
			}
			if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
				t.Fatalf("launch left %v in TMPDIR (err=%v)", left, err)
			}
		})
	}
	for p, want := range authFiles {
		if got, err := os.ReadFile(p); err != nil || string(got) != want { // #nosec G304 -- synthetic test fixture path.
			t.Fatalf("host login %s modified (err=%v)", p, err)
		}
	}
}

func TestIsolatedLaunchTermination(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isolated dispatch requires Linux Bubblewrap")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	project, hostEnv, _ := writeIsolatedSyntheticAuth(t, now)
	spec := isolatedLaunchSpec{
		Agent: AgentClaude, Project: project, WorkDir: project.Root, HostEnv: hostEnv, Now: now,
		Path: "/usr/bin/python3",
		Args: []string{"-c", "import subprocess, time; subprocess.Popen(['/usr/bin/sleep', '60'], start_new_session=True); print('ready', flush=True); time.sleep(60)"},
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

	// The dispatch worker's own process-group termination owns the sandbox and closes resources once.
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
		_ = cleanup()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cleanup() })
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
	if err := errors.Join(termination.providerStopped(), cleanup(), cleanup()); err != nil || !providerProcessGroupDead(pid) {
		t.Fatalf("worker termination or double cleanup failed: %v", err)
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Fatalf("terminated launches left %v in TMPDIR (err=%v)", left, err)
	}
}

func TestIsolatedLaunchFailClosed(t *testing.T) {
	const secret = "fail-closed-sentinel-999"
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	project, hostEnv, _ := writeIsolatedSyntheticAuth(t, now)
	marker := filepath.Join(t.TempDir(), "host-ran")
	target := filepath.Join(t.TempDir(), "touch-host")
	writeExecutable(t, target, "#!/bin/sh\necho ran >"+marker+"\nexit 0\n")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	base := isolatedLaunchSpec{Agent: AgentClaude, Project: project, WorkDir: project.Root, HostEnv: hostEnv, Now: now, Path: target}
	if runtime.GOOS != "linux" {
		if err := runIsolatedLaunch(context.Background(), base); err == nil {
			t.Fatal("expected unsupported platform error on non-Linux")
		}
		if err := runIsolatedLaunch(canceled, base); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-cancelled non-Linux err=%v, want context.Canceled", err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("target ran on non-Linux host (marker stat: %v)", err)
		}
		if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
			t.Fatalf("failed non-Linux launch left %v in TMPDIR (err=%v)", left, err)
		}
		return
	}
	expiredHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(expiredHome, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(expiredHome, ".claude", ".credentials.json"),
		[]byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, secret, now.Add(time.Minute).UnixMilli())), 0o600); err != nil {
		t.Fatal(err)
	}
	failingBwrap := t.TempDir()
	if err := os.Symlink("/usr/bin/false", filepath.Join(failingBwrap, "bwrap")); err != nil {
		t.Fatal(err)
	}
	with := func(edit func(*isolatedLaunchSpec)) isolatedLaunchSpec {
		s := base
		edit(&s)
		return s
	}
	for name, tc := range map[string]struct {
		ctx      context.Context
		spec     isolatedLaunchSpec
		path     string
		credFail bool
		wantErr  error
	}{
		"unsupported agent":      {spec: with(func(s *isolatedLaunchSpec) { s.Agent = "copilot" })},
		"relative path":          {spec: with(func(s *isolatedLaunchSpec) { s.Path = "./touch-host" })},
		"negative min remaining": {spec: with(func(s *isolatedLaunchSpec) { s.MinRemaining = -time.Second })},
		"pre-cancelled context":  {ctx: canceled, spec: base, wantErr: context.Canceled},
		"missing credentials":    {spec: with(func(s *isolatedLaunchSpec) { s.HostEnv = []string{"HOME=" + t.TempDir()} }), credFail: true},
		"expired credentials":    {spec: with(func(s *isolatedLaunchSpec) { s.HostEnv = []string{"HOME=" + expiredHome} }), credFail: true},
		"API key host env": {spec: with(func(s *isolatedLaunchSpec) {
			s.HostEnv = append(append([]string(nil), hostEnv...), "ANTHROPIC_API_KEY="+secret)
		}), credFail: true},
		"missing Bubblewrap": {spec: base, path: t.TempDir()},
		"failing Bubblewrap": {spec: base, path: failingBwrap},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.path != "" {
				t.Setenv("PATH", tc.path)
			}
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			err := runIsolatedLaunch(ctx, tc.spec)
			if err == nil {
				t.Fatal("expected an error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
			if tc.credFail {
				var credErr *quota.IsolatedCredentialError
				if !errors.As(err, &credErr) {
					t.Fatalf("expected IsolatedCredentialError, got %T (%v)", err, err)
				}
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked secret: %v", err)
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

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcpprocs"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestDispatchCLISessionMCPValidationAndOptions(t *testing.T) {
	root := newReservationTestRepo(t, "")
	mcpDir := t.TempDir()
	t.Setenv("AL_NO_NETWORK", "1")
	t.Cleanup(func() { cleanupSessionMCPInvocations(t, root, "") })

	// 1. `al dispatch options` reports per-agent session_mcp_servers support.
	cmd := newDispatchCmd(defaultCLIDeps())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"options"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("al dispatch options: %v (stderr=%s)", err, stderr.String())
	}
	var options agentdispatch.OptionsResponse
	if err := json.Unmarshal(stdout.Bytes(), &options); err != nil {
		t.Fatalf("decode options JSON %q: %v", stdout.String(), err)
	}
	support := make(map[string]bool, len(options.Agents))
	for _, agent := range options.Agents {
		support[agent.Agent] = agent.SessionMCPServers.Supported
	}
	for agent, want := range map[string]bool{
		agentdispatch.AgentCodex:       true,
		agentdispatch.AgentClaude:      true,
		agentdispatch.AgentMuse:        true,
		agentdispatch.AgentAntigravity: true,
		agentdispatch.AgentGrok:        true,
	} {
		if support[agent] != want {
			t.Errorf("options[%s].session_mcp_servers.supported = %t, want %t", agent, support[agent], want)
		}
	}

	// 2. Empty --mcp-config fails before launch with ExitUsage.
	_, stderrText, code := runDispatchCLI(t, "start", "--agent", "codex", "--mcp-config", "", "--prompt", "hi")
	if code != agentdispatch.ExitUsage {
		t.Fatalf("empty --mcp-config exit %d, want %d: %s", code, agentdispatch.ExitUsage, stderrText)
	}

	// 3. Collision with reserved `agent-layer` fails before launch with ExitUsage on all harnesses (including ACP ones).
	colliding := filepath.Join(mcpDir, "collide.json")
	if err := os.WriteFile(colliding, []byte(`{"mcpServers":{"agent-layer":{"command":"/bin/true"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"codex", "grok", "antigravity"} {
		_, stderrText, code = runDispatchCLI(t, "start", "--agent", agent, "--mcp-config", colliding, "--prompt", "hi")
		if code != agentdispatch.ExitUsage || !strings.Contains(stderrText, "agent-layer") {
			t.Fatalf("%s colliding --mcp-config exit %d stderr=%q", agent, code, stderrText)
		}
	}

	// 5. Verify repo working tree was not polluted.
	if _, err := os.Stat(filepath.Join(root, ".mcp.json")); err == nil {
		data, _ := os.ReadFile(filepath.Join(root, ".mcp.json")) // #nosec G304 -- test repository .mcp.json path.
		if strings.Contains(string(data), `"wf"`) {
			t.Fatalf(".mcp.json was modified with session MCP server")
		}
	}
}

func sessionMCPRuntimeDirForTest(t *testing.T, runDir string) string {
	t.Helper()
	rtDir, err := sessionMCPRuntimeDirPathForTest(runDir)
	if err != nil {
		t.Fatal(err)
	}
	return rtDir
}

func sessionMCPRuntimeDirPathForTest(runDir string) (string, error) {
	canonicalTmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil || canonicalTmp == "" {
		canonicalTmp = "/tmp"
	}
	canonicalRunDir, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		return "", fmt.Errorf("resolve run dir %q: %w", runDir, err)
	}
	runKeySum := sha256.Sum256([]byte(filepath.Clean(canonicalRunDir)))
	return filepath.Join(canonicalTmp, "agent-layer-dispatch-"+strconv.Itoa(os.Getuid()), "runs", hex.EncodeToString(runKeySum[:16])), nil
}

// Match the lowercase UUID format accepted by agentdispatch.
var sessionMCPInvocationID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func cleanupSessionMCPInvocations(t *testing.T, root, alBin string) {
	t.Helper()
	runsDir := filepath.Join(root, projectpaths.Runs)
	entries, err := os.ReadDir(runsDir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Errorf("read dispatch runs for cleanup: %v", err)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && sessionMCPInvocationID.MatchString(entry.Name()) {
			cleanupSessionMCPInvocation(t, root, alBin, entry.Name())
		}
	}
}

func cleanupSessionMCPInvocation(t *testing.T, root, alBin, id string) {
	t.Helper()
	runDir := reservationRunDir(root, id)
	rtDir, err := sessionMCPRuntimeDirPathForTest(runDir)
	if err != nil {
		t.Error(err)
		return
	}

	record, err := readSessionMCPCleanupRecord(runDir)
	if errors.Is(err, os.ErrNotExist) {
		// A start can stop before publishing its record.
		if err := os.RemoveAll(rtDir); err != nil {
			t.Errorf("remove runtime dir %q for unpublished invocation: %v", rtDir, err)
		}
		return
	}
	if err != nil {
		t.Errorf("read dispatch record for cleanup: %v", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cleanupErr := reconcileSessionMCPInvocation(ctx, root, alBin, runDir, rtDir, record)
	if _, err := os.Lstat(rtDir); err == nil {
		entries, listErr := os.ReadDir(rtDir)
		if ctx.Err() != nil {
			cleanupErr = ctx.Err()
		}
		cleanupErr = errors.Join(fmt.Errorf("runtime dir %q still exists after cleanup (remaining entries: %v)", rtDir, entries), listErr, cleanupErr)
	} else if !errors.Is(err, os.ErrNotExist) {
		cleanupErr = errors.Join(err, cleanupErr)
	}
	if cleanupErr != nil {
		t.Errorf("clean up session MCP invocation %s: %v", id, cleanupErr)
	}
}

func readSessionMCPCleanupRecord(runDir string) (agentdispatch.RunRecord, error) {
	var record agentdispatch.RunRecord
	path := filepath.Join(runDir, "dispatch.json")
	data, err := os.ReadFile(path) // #nosec G304 -- record in the test-owned repository.
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, fmt.Errorf("decode %q: %w", path, err)
	}
	if record.ID != filepath.Base(runDir) {
		return record, fmt.Errorf("unexpected invocation ID %q in %q", record.ID, path)
	}
	return record, nil
}

func reconcileSessionMCPInvocation(ctx context.Context, root, alBin, runDir, rtDir string, record agentdispatch.RunRecord) error {
	waitArgs := []string{"wait", "--condition", "termination_confirmed", record.ID}
	if !record.TerminationConfirmed {
		cancelErr := runSessionMCPCleanupCommand(ctx, root, alBin, "cancel", record.ID)
		if err := runSessionMCPCleanupCommand(ctx, root, alBin, waitArgs...); err != nil {
			return errors.Join(cancelErr, err)
		}
		var err error
		record, err = readSessionMCPCleanupRecord(runDir)
		if err != nil {
			return err
		}
		if !record.TerminationConfirmed {
			return errors.Join(errors.New("invocation termination is still unconfirmed"), cancelErr)
		}
	}

	// A pre-launch cancellation can be confirmed before the worker stops
	// staging files. Let the worker exit before checking for leftover state.
	if err := waitForSessionMCPWorker(ctx, record.SupervisorPID); err != nil {
		return err
	}
	for {
		if _, err := os.Lstat(rtDir); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		// tryReconcileOrphan releases its lock before calling
		// removeSessionMCPRuntimeDir, which takes the run lock separately.
		// Wait can report confirmation without cleanup if the initial lock was busy.
		if err := runSessionMCPCleanupCommand(ctx, root, alBin, waitArgs...); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func waitForSessionMCPWorker(ctx context.Context, pid int) error {
	if pid <= 0 {
		return nil
	}
	for {
		// Reap a worker launched directly by the test binary. For workers
		// launched by al, a zombie has exited even if its parent has yet to reap it.
		reaped, err := syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
		if reaped == pid || errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return nil
		}
		if errors.Is(err, syscall.ECHILD) {
			probe := exec.CommandContext(ctx, "/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid))
			if output, err := probe.Output(); err == nil && strings.HasPrefix(strings.TrimSpace(string(output)), "Z") {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for detached worker %d to exit: %w", pid, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

const sessionMCPCleanupCommandEnv = "AL_TEST_SESSION_MCP_CLEANUP_COMMAND"

func runSessionMCPCleanupCommand(ctx context.Context, root, alBin string, args ...string) error {
	// CommandContext bounds both operations even if dispatch blocks on a lock.
	var cmd *exec.Cmd
	if alBin == "" {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		cmd = exec.CommandContext(ctx, self, append([]string{"-test.run=^TestDispatchSessionMCPCleanupCommand$", "--"}, args...)...) // #nosec G204 -- re-exec this test binary.
		cmd.Env = append(os.Environ(), sessionMCPCleanupCommandEnv+"=1")
	} else {
		cmd = exec.CommandContext(ctx, alBin, append([]string{"dispatch"}, args...)...)
	}
	cmd.Dir = root
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("dispatch %v: %w (%s)", args, errors.Join(err, ctx.Err()), out)
	}
	return nil
}

func TestDispatchSessionMCPCleanupCommand(t *testing.T) {
	if os.Getenv(sessionMCPCleanupCommandEnv) != "1" {
		return
	}
	cmd := newDispatchCmd(defaultCLIDeps())
	cmd.SetArgs(flag.Args())
	cmd.SetOut(os.Stdout)
	cmd.SetErr(os.Stderr)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
}

func TestDispatchSessionMCPCleanupWithoutBuiltBinary(t *testing.T) {
	root := newReservationTestRepo(t, "")
	reserved := reserveForTest(t)
	const incompleteID = "00000000-0000-4000-8000-000000000001"
	const unrelated = "unrelated"
	for _, id := range []string{reserved.InvocationID, incompleteID, unrelated} {
		runDir := reservationRunDir(root, id)
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		rtDir := sessionMCPRuntimeDirForTest(t, runDir)
		if err := os.MkdirAll(rtDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(rtDir) })
	}

	cleanupSessionMCPInvocations(t, root, "")
	result, stderr, code := runDispatchCLI(t, "inspect", reserved.InvocationID)
	if code != 0 || result.State != "cancelled" || !result.TerminationConfirmed {
		t.Errorf("expected confirmed cancellation, got %+v (exit %d, stderr %q)", result, code, stderr)
	}
	for _, id := range []string{reserved.InvocationID, incompleteID} {
		rtDir := sessionMCPRuntimeDirForTest(t, reservationRunDir(root, id))
		if _, err := os.Lstat(rtDir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("runtime dir %q still exists after cleanup: %v", rtDir, err)
		}
	}
	unrelatedRTDir := sessionMCPRuntimeDirForTest(t, reservationRunDir(root, unrelated))
	if _, err := os.Lstat(unrelatedRTDir); err != nil {
		t.Errorf("cleanup should leave unrelated runtime dir %q: %v", unrelatedRTDir, err)
	}
}

// sessionMCPWrapperFixture is a staged spec and an activated run directory for
// launching real `al __dispatch-session-mcp` wrappers.
type sessionMCPWrapperFixture struct {
	alBin, runDir, rtDir, specPath, digest string
}

func newSessionMCPWrapperFixture(t *testing.T, alBin, runDir string, spec any) sessionMCPWrapperFixture {
	t.Helper()
	specBytes, err := json.Marshal(spec)
	require.NoError(t, err)
	specPath := runDir + "-spec.json"
	writeTestFile(t, specPath, string(specBytes), 0o600)
	specSum := sha256.Sum256(specBytes)

	// The canonical private runtime directory is under /tmp (independent of TMPDIR).
	require.NoError(t, os.MkdirAll(runDir, 0o700))
	rtDir := sessionMCPRuntimeDirForTest(t, runDir)
	t.Cleanup(func() { _ = os.RemoveAll(rtDir) })
	require.NoError(t, os.MkdirAll(rtDir, 0o700))
	require.NoError(t, mcpprocs.Activate(rtDir))
	return sessionMCPWrapperFixture{alBin, runDir, rtDir, specPath, hex.EncodeToString(specSum[:])}
}

func (f sessionMCPWrapperFixture) command(server string, extraArgs ...string) *exec.Cmd {
	args := []string{"__dispatch-session-mcp", "--run-dir", f.runDir, "--server", server, "--spec", f.specPath, "--digest", f.digest}
	return exec.Command(f.alBin, append(args, extraArgs...)...)
}

func (f sessionMCPWrapperFixture) statusPath(server string) string {
	return filepath.Join(f.rtDir, "session-mcp-handshake", server+".json")
}

func (f sessionMCPWrapperFixture) requireReady(t *testing.T, server string) {
	t.Helper()
	status := readTestFile(t, f.statusPath(server))
	require.Contains(t, status, `"ready":true`, server)
	require.NotContains(t, status, `"failed":true`, server)
}

func (f sessionMCPWrapperFixture) requireFailed(t *testing.T, server, diagnostic string) {
	t.Helper()
	status := readTestFile(t, f.statusPath(server))
	require.Contains(t, status, `"failed":true`, server)
	require.Contains(t, status, diagnostic, server)
}

// startSessionMCPWrapper starts cmd and returns a bounded wait for its exit.
// Callers must finish reading cmd's pipes before waiting. Cleanup kills the
// wrapper's process group and reaps the wrapper if it has not exited by then.
func startSessionMCPWrapper(t *testing.T, cmd *exec.Cmd) (wait func(desc string) error) {
	t.Helper()
	require.NoError(t, cmd.Start())
	var waitErr error
	done := make(chan struct{})
	startWait := sync.OnceFunc(func() {
		go func() {
			defer close(done)
			waitErr = cmd.Wait()
		}()
	})
	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		startWait()
		<-done
	})
	return func(desc string) error {
		t.Helper()
		startWait()
		select {
		case <-done:
			return waitErr
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for wrapper exit: %s", desc)
			return nil
		}
	}
}

// readBounded fails the test, closing closer to unblock read, if read takes too long.
func readBounded[T any](t *testing.T, closer io.Closer, desc string, read func() (T, error)) T {
	t.Helper()
	var value T
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		value, err = read()
	}()
	select {
	case <-done:
		require.NoError(t, err, desc)
	case <-time.After(10 * time.Second):
		_ = closer.Close()
		t.Fatalf("timed out waiting for %s", desc)
	}
	return value
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if raw, err := os.ReadFile(path); err == nil { // #nosec G304 -- test PID file.
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				return pid
			}
		}
	}
	t.Fatalf("no valid PID written to %s within %s", path, timeout)
	return 0
}

// requireProcessGone accepts a negative pid to check a process group.
func requireProcessGone(t *testing.T, pid int, desc string) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("process %d still alive after %s: %v", pid, desc, err)
	}
}

func TestDispatchSessionMCPWrapperEndToEndWithBuiltBinary(t *testing.T) {
	tmp := t.TempDir()
	alBin := filepath.Join(tmp, "al")
	writeBuiltALBinary(t, alBin)
	testutil.IsolateUserCacheDir(t)

	// Create a fake stdio MCP server inside customBin (not on PATH) that records
	// cwd, env, and argv then exits 0.
	customBin := filepath.Join(tmp, "custom-bin")
	workDir := filepath.Join(tmp, "workdir")
	outFile := filepath.Join(tmp, "observed.txt")
	require.NoError(t, os.MkdirAll(workDir, 0o700))
	writeTestFile(t, filepath.Join(customBin, "wf-server"), "#!/bin/sh\n"+
		"printf 'CWD=%s\\n' \"$PWD\" > "+outFile+"\n"+
		"printf 'PATH=%s\\n' \"$PATH\" >> "+outFile+"\n"+
		"printf 'MARKER=%s\\n' \"$WF_MARKER\" >> "+outFile+"\n"+
		"printf 'ARGS=%s\\n' \"$*\" >> "+outFile+"\n", 0o700)

	run := newSessionMCPWrapperFixture(t, alBin, filepath.Join(tmp, "rundir"), map[string]any{
		"work_dir": workDir,
		"base_env": []string{"AMBIENT_MUSE_SURVIVOR=ok"},
		"servers": []map[string]any{{
			"name":    "wf",
			"command": "wf-server",
			"args":    []string{"--step", "${LITERAL}"},
			"env": map[string]string{
				"PATH":      customBin + ":/usr/bin:/bin",
				"WF_MARKER": "val-${LITERAL}",
			},
		}},
	}).command("wf")
	run.Dir = tmp
	// Simulate Muse scrubbing the wrapper's inherited environment down to minimal allowlist.
	run.Env = []string{"PATH=/usr/bin:/bin"}
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("al __dispatch-session-mcp failed: %v\n%s", err, out)
	}
	observed := readTestFile(t, outFile)
	realWorkDir, _ := filepath.EvalSymlinks(workDir)
	for _, want := range []string{
		"CWD=" + realWorkDir + "\n",
		"PATH=" + customBin + ":/usr/bin:/bin\n",
		"MARKER=val-${LITERAL}\n",
		"ARGS=--step ${LITERAL}\n",
	} {
		if !strings.Contains(observed, want) {
			t.Errorf("observed wrapper execution:\n%s\nmissing %q", observed, want)
		}
	}

	// Verify --verify-handshake records protocol-agnostic ready=true for MCP
	// 2025-11-25, MCP 2026-07-28 (server/discover), and -32601 version fallback,
	// streams >16 MiB frames intact after readiness, and records failed=true on
	// startup errors or premature exit.
	const (
		parseID   = "id=\"$(printf '%s\\n' \"$line\" | sed -n 's/.*\"id\":\\([0-9][0-9]*\\).*/\\1/p')\"\n"
		readID    = "IFS= read -r line\n" + parseID
		emitNoise = "while :; do\n  printf '{\"jsonrpc\":\"2.0\",\"method\":\"noise\",\"params\":{\"pad\":\"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\"}}\\n'\ndone\n"
	)
	postReadyNoisyPIDFile := filepath.Join(tmp, "post-ready-noisy.pid")
	noisyPIDFile := filepath.Join(tmp, "noisy.pid")
	stubbornPIDFile := filepath.Join(tmp, "stubborn.pid")
	// Build the bytes in Go so the fixture emits an oversized frame on both
	// BSD and GNU systems, then keep the writer alive until SIGKILL.
	stubbornFrame := filepath.Join(tmp, "stubborn-frame")
	writeTestFile(t, stubbornFrame, strings.Repeat("x", 17<<20), 0o600)

	servers := []map[string]any{{"name": "bad-srv", "command": "/bin/false"}}
	for name, script := range map[string]string{
		"ok-srv": "while IFS= read -r line; do\n" + parseID +
			"  case \"$line\" in\n" +
			"    *'\"method\":\"initialize\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"protocolVersion\":\"2024-11-05\",\"capabilities\":{},\"serverInfo\":{\"name\":\"mcp-ok\",\"version\":\"1.0\"}}}\\n' \"$id\" ;;\n" +
			"    *'\"method\":\"tools/list\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"tools\":[]}}\\n' \"$id\" ;;\n" +
			"  esac\n" +
			"done\n",
		// MCP 2026-07-28 server: answers server/discover (no initialize at all),
		// then switches to raw cat so post-readiness >16 MiB stdin+stdout passthrough
		// is exercised at full speed through the real wrapper binary.
		"discover-srv": readID +
			"printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"protocolVersion\":\"2026-07-28\",\"capabilities\":{}}}\\n' \"$id\"\n" +
			"exec cat\n",
		// Legacy server probed with server/discover (-32601) before falling back to initialize.
		"fallback-srv": "while IFS= read -r line; do\n" + parseID +
			"  case \"$line\" in\n" +
			"    *'\"method\":\"server/discover\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"error\":{\"code\":-32601,\"message\":\"Method not found\"}}\\n' \"$id\" ;;\n" +
			"    *'\"method\":\"initialize\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"protocolVersion\":\"2025-11-25\",\"capabilities\":{},\"serverInfo\":{\"name\":\"mcp-fallback\",\"version\":\"1.0\"}}}\\n' \"$id\" ;;\n" +
			"  esac\n" +
			"done\n",
		// Server returning a non--32601 startup JSON-RPC error.
		"err-srv": readID +
			"printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"error\":{\"code\":-32603,\"message\":\"boom\"}}\\n' \"$id\"\n",
		// Server that completes startup handshake then floods stdout to exercise post-readiness EPIPE.
		"post-ready-noisy-srv": "printf '%s\\n' \"$$\" > " + postReadyNoisyPIDFile + "\n" + readID +
			"printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"ok\":true}}\\n' \"$id\"\n" + emitNoise,
		"noisy-srv":    "printf '%s\\n' \"$$\" > " + noisyPIDFile + "\n" + emitNoise,
		"stubborn-srv": "trap '' TERM\nprintf '%s\\n' \"$$\" > " + stubbornPIDFile + "\ncat " + stubbornFrame + "\nexec sleep 60\n",
	} {
		path := filepath.Join(customBin, name)
		writeTestFile(t, path, "#!/bin/sh\n"+script, 0o700)
		servers = append(servers, map[string]any{"name": name, "command": path})
	}
	hs := newSessionMCPWrapperFixture(t, alBin, filepath.Join(tmp, "hs-run"), map[string]any{"work_dir": workDir, "servers": servers})

	hsTmp := filepath.Join(tmp, "hs-tmp")
	require.NoError(t, os.MkdirAll(hsTmp, 0o700))
	handshakeCmd := func(server string) *exec.Cmd {
		cmd := hs.command(server, "--verify-handshake")
		cmd.Env = append(os.Environ(), "TMPDIR="+hsTmp)
		return cmd
	}
	runHandshake := func(server, stdin string) (string, error) {
		cmd := handshakeCmd(server)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	const initialize = "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{}}\n"
	const discover = "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"server/discover\",\"params\":{}}\n"

	out, err := runHandshake("ok-srv", initialize+"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\",\"params\":{}}\n")
	require.NoError(t, err, out)
	if _, statErr := os.Stat(filepath.Join(hs.runDir, "session-mcp-handshake", "ok-srv.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("handshake status must not be written inside workspace runDir: %v", statErr)
	}
	if entries, _ := os.ReadDir(hsTmp); len(entries) != 0 {
		t.Fatalf("TMPDIR override unexpectedly redirected runtime state into %s: %v", hsTmp, entries)
	}
	hs.requireReady(t, "ok-srv")

	// Verify MCP 2026-07-28 (server/discover without initialize) marks ready=true
	// and switches both stdin and stdout to raw passthrough for >16 MiB frames
	// immediately upon receiving the handshake response (without waiting for status file).
	discoverCmd := handshakeCmd("discover-srv")
	discoverIn, err := discoverCmd.StdinPipe()
	require.NoError(t, err)
	discoverOut, err := discoverCmd.StdoutPipe()
	require.NoError(t, err)
	waitDiscover := startSessionMCPWrapper(t, discoverCmd)
	_, err = io.WriteString(discoverIn, discover)
	require.NoError(t, err)
	discoverReader := bufio.NewReaderSize(discoverOut, 64*1024)
	discoverInitLine := readBounded(t, discoverOut, "server/discover response", func() (string, error) { return discoverReader.ReadString('\n') })
	require.Contains(t, discoverInitLine, `"protocolVersion":"2026-07-28"`)
	// Blast >16 MiB payload immediately upon reading the startup response (without
	// polling discover-srv.json first) to exercise the passthrough-arming race.
	largePayload := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"blob":"` + strings.Repeat("Q", 17*1024*1024) + `"}}` + "\n"
	writeErrCh := make(chan error, 1)
	go func() {
		_, wErr := io.WriteString(discoverIn, largePayload)
		_ = discoverIn.Close()
		writeErrCh <- wErr
	}()
	echoedLarge := readBounded(t, discoverOut, "post-readiness >16 MiB stdout payload", func() ([]byte, error) { return io.ReadAll(discoverReader) })
	select {
	case wErr := <-writeErrCh:
		require.NoError(t, wErr, "write post-readiness >16 MiB stdin payload")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out writing post-readiness >16 MiB stdin payload")
	}
	require.NoError(t, waitDiscover("discover-srv"))
	if string(echoedLarge) != largePayload {
		t.Fatalf("post-readiness >16 MiB passthrough mismatch: got %d bytes, want %d bytes", len(echoedLarge), len(largePayload))
	}
	hs.requireReady(t, "discover-srv")

	// Verify -32601 version-negotiation fallback (server/discover -> -32601, then initialize -> result).
	out, err = runHandshake("fallback-srv", discover+"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"initialize\",\"params\":{}}\n")
	require.NoError(t, err, out)
	hs.requireReady(t, "fallback-srv")

	// Verify non--32601 startup JSON-RPC error records failed=true with generic sanitized diagnostic.
	_, _ = runHandshake("err-srv", initialize)
	hs.requireFailed(t, "err-srv", "startup request returned JSON-RPC error -32603")

	// Verify post-readiness stdout close (EPIPE in raw passthrough mode) still
	// terminates and reaps the child without deadlocking Wait.
	postNoisyCmd := handshakeCmd("post-ready-noisy-srv")
	postNoisyIn, err := postNoisyCmd.StdinPipe()
	require.NoError(t, err)
	postNoisyOut, err := postNoisyCmd.StdoutPipe()
	require.NoError(t, err)
	waitPostNoisy := startSessionMCPWrapper(t, postNoisyCmd)
	_, err = io.WriteString(postNoisyIn, initialize)
	require.NoError(t, err)
	postNoisyReader := bufio.NewReader(postNoisyOut)
	readBounded(t, postNoisyOut, "post-ready-noisy-srv handshake response", func() (string, error) { return postNoisyReader.ReadString('\n') })
	postNoisyPID := waitForPIDFile(t, postReadyNoisyPIDFile, 5*time.Second)
	require.Eventually(t, func() bool {
		status, err := os.ReadFile(hs.statusPath("post-ready-noisy-srv")) // #nosec G304 -- test-owned runtime directory.
		return err == nil && strings.Contains(string(status), `"ready":true`)
	}, 5*time.Second, 20*time.Millisecond, "post-ready-noisy-srv did not reach ready=true")
	_ = postNoisyOut.Close()
	_ = postNoisyIn.Close()
	_ = waitPostNoisy("post-readiness stdout closed (EPIPE)")
	requireProcessGone(t, postNoisyPID, "post-readiness wrapper exit on EPIPE")

	_, _ = runHandshake("bad-srv", initialize)
	hs.requireFailed(t, "bad-srv", "")

	// Verify closing wrapper stdout while child keeps writing never deadlocks Wait
	// and cleanly terminates/reaps the child process (SIGPIPE ignored).
	noisyCmd := handshakeCmd("noisy-srv")
	noisyOut, err := noisyCmd.StdoutPipe()
	require.NoError(t, err)
	waitNoisy := startSessionMCPWrapper(t, noisyCmd)
	// Read at least one byte so the child is confirmed running and emitting output.
	_, err = noisyOut.Read(make([]byte, 1))
	require.NoError(t, err, "read first byte from noisy-srv")
	noisyPID := waitForPIDFile(t, noisyPIDFile, 5*time.Second)
	_ = noisyOut.Close()
	_ = waitNoisy("stdout closed during handshake (EPIPE)")
	requireProcessGone(t, noisyPID, "wrapper exit on EPIPE")

	// Verify an oversized frame from a SIGTERM-ignoring server triggers bounded
	// SIGKILL escalation so the wrapper exits and reaps the child cleanly.
	stubbornCmd := handshakeCmd("stubborn-srv")
	var stubbornStderr bytes.Buffer
	stubbornCmd.Stderr = &stubbornStderr
	err = startSessionMCPWrapper(t, stubbornCmd)("oversized frame from SIGTERM-ignoring server")
	if err == nil || !strings.Contains(stubbornStderr.String(), "signal: killed") {
		t.Fatalf("expected SIGKILL escalation, got %v: %s", err, &stubbornStderr)
	}
	require.Contains(t, readTestFile(t, hs.statusPath("stubborn-srv")), "line exceeded 16777216 byte limit")
	requireProcessGone(t, waitForPIDFile(t, stubbornPIDFile, time.Second), "oversized-frame escalation")
}

func TestDispatchSessionMCPFullLifecycleParallelAndCancel(t *testing.T) {
	tmp := t.TempDir()
	alBin := filepath.Join(tmp, "al")
	writeBuiltALBinary(t, alBin)

	testutil.IsolateUserCacheDir(t)

	root := newReservationTestRepo(t, "")
	t.Cleanup(func() { cleanupSessionMCPInvocations(t, root, alBin) })
	fakeBin := filepath.Join(tmp, "fake-bin")
	customBin := filepath.Join(tmp, "custom-bin")
	logsDir := filepath.Join(tmp, "logs")
	require.NoError(t, os.MkdirAll(logsDir, 0o700))

	// Fake session MCP server in customBin (NOT on outer PATH): records its
	// runtime context or sleeps until killed when asked to linger.
	mcpScript := `#!/bin/sh
set -eu
out="$1"
mode="${2:-once}"
printf 'TOKEN=%s CWD=%s PATH=%s ARGS=%s\n' "${WF_TOKEN:-}" "$PWD" "$PATH" "$*" >> "$out"
if [ "$mode" = "linger" ]; then
  printf '%s\n' "$$" > "${out}.pid"
  exec sleep 60
fi
`
	writeTestFile(t, filepath.Join(customBin, "wf-mcp"), mcpScript, 0o700)

	// Fake codex CLI: reports supported version, logs exact -c mcp_servers.*
	// flags, invokes every staged `al __dispatch-session-mcp` command it was
	// passed, and emits valid Codex JSONL events.
	codexScript := `#!/bin/sh
set -eu
if [ "${1:-}" = "--version" ]; then
  echo "codex-cli 0.172.0"
  exit 0
fi
prompt="$(cat)"
args_log="${FAKE_CODEX_LOG_DIR}/args.log"
mcp_cmds=""
is_resume=0
thread_id="thread-e2e-$$"
prev=""
for arg in "$@"; do
  if [ "$prev" = "-c" ]; then
    case "$arg" in
      mcp_servers.*)
        printf '%s\t%s\n' "$prompt" "$arg" >> "$args_log"
        # Extract command and args from:
        # mcp_servers.<name>={command="...",args=["__dispatch-session-mcp","--run-dir","...","--server","..."],...}
        cmd_path="$(printf '%s' "$arg" | sed -n 's/.*command="\([^"]*\)".*/\1/p')"
        run_dir="$(printf '%s' "$arg" | sed -n 's/.*"--run-dir","\([^"]*\)".*/\1/p')"
        srv_name="$(printf '%s' "$arg" | sed -n 's/.*"--server","\([^"]*\)".*/\1/p')"
        spec_path="$(printf '%s' "$arg" | sed -n 's/.*"--spec","\([^"]*\)".*/\1/p')"
        digest="$(printf '%s' "$arg" | sed -n 's/.*"--digest","\([^"]*\)".*/\1/p')"
        if [ -n "$cmd_path" ] && [ -n "$run_dir" ] && [ -n "$srv_name" ] && [ -n "$spec_path" ] && [ -n "$digest" ]; then
          if [ "$prompt" = "hang-mcp" ]; then
            "$cmd_path" __dispatch-session-mcp --run-dir "$run_dir" --server "$srv_name" --spec "$spec_path" --digest "$digest" </dev/null >/dev/null 2>&1 &
          else
            "$cmd_path" __dispatch-session-mcp --run-dir "$run_dir" --server "$srv_name" --spec "$spec_path" --digest "$digest"
          fi
        fi
        ;;
    esac
    prev=""
    continue
  fi
  case "$arg" in
    -c) prev="$arg" ;;
    resume) is_resume=1 ;;
    thread-e2e-*) thread_id="$arg" ;;
  esac
done

printf '{"type":"thread.started","thread_id":"%s"}\n' "$thread_id"
if [ "$prompt" = "fail-once" ]; then
  printf '{"type":"turn.failed","error":{"message":"simulated failure"}}\n'
  exit 1
fi
if [ "$prompt" = "hang-mcp" ]; then
  sleep 60
  exit 0
fi
printf '{"type":"item.completed","item":{"type":"agent_message","text":"ok:%s"}}\n' "$prompt"
printf '{"type":"turn.completed"}\n'
`
	writeTestFile(t, filepath.Join(fakeBin, "codex"), codexScript, 0o700)

	writeMCPConfig := func(name, token, outPath, mode string) string {
		t.Helper()
		servers := map[string]any{}
		for _, id := range []string{"b", "a"} {
			servers["wf-"+id] = map[string]any{
				"command": "wf-mcp",
				"args":    []string{outPath, mode, id},
				"env": map[string]string{
					"PATH":     customBin + ":/usr/bin:/bin",
					"WF_TOKEN": token + "-" + id + "-${LITERAL}",
				},
			}
		}
		data, err := json.Marshal(map[string]any{"mcpServers": servers})
		require.NoError(t, err)
		cfgPath := filepath.Join(tmp, name)
		writeTestFile(t, cfgPath, string(data), 0o600)
		return cfgPath
	}

	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		logs, _ := filepath.Glob(filepath.Join(root, projectpaths.Runs, "*", "provider.stderr"))
		for _, path := range logs {
			data, err := os.ReadFile(path) // #nosec G304 -- test run diagnostic log.
			t.Logf("%s: %q (%v)", path, data, err)
		}
	})
	// runDispatch requires `al dispatch args...` to succeed and returns its result.
	runDispatch := func(args ...string) agentdispatch.Result {
		t.Helper()
		cmd := exec.Command(alBin, append([]string{"dispatch"}, args...)...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"PATH="+fakeBin+":/usr/bin:/bin",
			"AL_NO_NETWORK=1",
			"FAKE_CODEX_LOG_DIR="+logsDir,
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("al dispatch %v: %v: stdout=%s stderr=%s", args, err, &stdout, &stderr)
		}
		var result agentdispatch.Result
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatalf("al dispatch %v wrote invalid JSON %q: %v", args, &stdout, err)
		}
		return result
	}
	start := func(cfgPath, prompt string) string {
		t.Helper()
		started := runDispatch("start", "--agent", "codex", "--mcp-config", cfgPath, "--prompt", prompt)
		require.NotEmpty(t, started.Handle, prompt)
		return started.Handle
	}
	requireTurn := func(handle, prompt, wantState string) {
		t.Helper()
		waited := runDispatch("wait", "--condition", "termination_confirmed", handle)
		if waited.State != wantState || !waited.TerminationConfirmed || waited.ConditionMet == nil || !*waited.ConditionMet {
			t.Fatalf("expected %s+confirmed %s: %#v", wantState, prompt, waited)
		}
	}

	// 1. Start -> Wait -> Continue -> Continue-after-failure -> Continue-after-cancel.
	obsMain := filepath.Join(logsDir, "main.obs")
	handle := start(writeMCPConfig("main.json", "main", obsMain, "once"), "start")
	requireTurn(handle, "start", "completed")

	// Session MCP servers must persist without re-supplying --mcp-config,
	// including after a failed turn and after a cancelled turn.
	for _, turn := range []struct{ prompt, wantState string }{
		{"continue-ok", "completed"},
		{"fail-once", "failed"},
		{"after-fail", "completed"},
	} {
		runDispatch("continue", handle, "--prompt", turn.prompt)
		requireTurn(handle, turn.prompt, turn.wantState)
	}
	runDispatch("continue", handle, "--prompt", "hang-mcp")
	runDispatch("cancel", handle)
	runDispatch("continue", handle, "--prompt", "after-cancel")
	requireTurn(handle, "after-cancel", "completed")

	// Verify deterministic ordering (wf-a before wf-b) and identical specs across invocations.
	perPrompt := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(readTestFile(t, filepath.Join(logsDir, "args.log"))), "\n") {
		if prompt, arg, ok := strings.Cut(line, "\t"); ok {
			perPrompt[prompt] = append(perPrompt[prompt], arg)
		}
	}
	for _, prompt := range []string{"start", "continue-ok", "fail-once", "after-fail", "after-cancel"} {
		got := perPrompt[prompt]
		if len(got) != 2 {
			t.Fatalf("prompt %q received %d mcp_servers flags, want 2: %v", prompt, len(got), got)
		}
		if !strings.HasPrefix(got[0], "mcp_servers.wf-a=") || !strings.HasPrefix(got[1], "mcp_servers.wf-b=") {
			t.Fatalf("prompt %q server order not deterministic (wf-a then wf-b): %v", prompt, got)
		}
	}
	realRoot, _ := filepath.EvalSymlinks(root)
	require.Contains(t, readTestFile(t, obsMain), "TOKEN=main-a-${LITERAL} CWD="+realRoot+" ")

	// 2. Parallel isolation: two concurrent conversations in the same checkout.
	obsParA := filepath.Join(logsDir, "par-a.obs")
	obsParB := filepath.Join(logsDir, "par-b.obs")
	handleA := start(writeMCPConfig("par-a.json", "parA", obsParA, "once"), "parallel-a")
	handleB := start(writeMCPConfig("par-b.json", "parB", obsParB, "once"), "parallel-b")
	requireTurn(handleA, "parallel-a", "completed")
	requireTurn(handleB, "parallel-b", "completed")
	dataA, dataB := readTestFile(t, obsParA), readTestFile(t, obsParB)
	require.Contains(t, dataA, "TOKEN=parA-a-")
	require.NotContains(t, dataA, "parB")
	require.Contains(t, dataB, "TOKEN=parB-a-")
	require.NotContains(t, dataB, "parA")

	// 3. Real Cancel kills lingering session MCP process group before termination_confirmed,
	// and conversation remains continuable afterwards with the same session MCP servers.
	obsCancel := filepath.Join(logsDir, "cancel.obs")
	handleC := start(writeMCPConfig("cancel.json", "cancelTok", obsCancel, "linger"), "hang-mcp")
	mcpPID := waitForPIDFile(t, obsCancel+".pid", 10*time.Second)
	cancelled := runDispatch("cancel", handleC)
	require.True(t, cancelled.TerminationConfirmed, "%#v", cancelled)
	// Session MCP server process group must already be dead when termination_confirmed is reported.
	requireProcessGone(t, -mcpPID, "termination_confirmed")
	// Verify repo working tree has no session MCP servers written to .mcp.json.
	if data, err := os.ReadFile(filepath.Join(root, ".mcp.json")); err == nil && strings.Contains(string(data), "wf-a") { // #nosec G304 -- test repository .mcp.json path.
		t.Fatalf(".mcp.json was polluted with session MCP servers: %s", string(data))
	}
}

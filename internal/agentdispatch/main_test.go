package agentdispatch

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/imagelease"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

// testSessionMCPRuntimeRootEnv is a test-binary-only environment variable used
// by TestMain to propagate the isolated session MCP runtime root to re-execed
// detached test workers. Production code never reads this variable.
const testSessionMCPRuntimeRootEnv = "AL_TEST_SESSION_MCP_RUNTIME_ROOT"

// TestMain makes the test binary a faithful stand-in for `al` and keeps the
// package hermetic. Under `go test`, launchDetachedWorker re-executes this
// binary as the detached worker, so the worker command must run the real
// worker instead of the whole suite. Provider CLIs installed on the developer's
// PATH are hidden so no test reaches a real provider, session MCP runtime state
// is isolated from /tmp/agent-layer-dispatch-<uid>, and the suite fails if any
// worker it launched is still running or any session MCP runtime directory
// leaked when it ends.
func TestMain(m *testing.M) {
	if inheritedRTRoot := strings.TrimSpace(os.Getenv(testSessionMCPRuntimeRootEnv)); inheritedRTRoot != "" {
		sessionMCPRuntimeRootFunc = func() string { return inheritedRTRoot }
	}
	selfLeaseWorkerHelper()
	if len(os.Args) > 1 && os.Args[1] == WorkerCommand {
		os.Exit(runTestWorker(os.Args[2:]))
	}
	detachedLeaseHelper()
	if len(os.Args) > 1 && os.Args[1] == sessionmcp.Subcommand {
		os.Exit(runTestSessionMCP(os.Args[2:]))
	}
	if os.Getenv("AL_TEST_ISOLATED_BRIDGE") == "1" {
		os.Exit(runTestIsolatedBridge(os.Args[1:]))
	}
	_ = os.Unsetenv(clients.EnvDispatchActive)
	_ = os.Unsetenv(clients.EnvDispatchMaxDepth)
	_ = os.Unsetenv(config.EnvBenchmarkWorkspace)
	_ = os.Unsetenv(config.EnvBenchmarkDispatchTargets)
	path, shadowRoot, err := hideProviders(os.Getenv("PATH"))
	if err == nil {
		err = os.Setenv("PATH", path)
	}
	var sessionMCPRTRoot string
	if err == nil {
		sessionMCPRTRoot, err = createIsolatedSessionMCPRuntimeRoot()
		if err == nil {
			sessionMCPRuntimeRootFunc = func() string { return sessionMCPRTRoot }
			err = os.Setenv(testSessionMCPRuntimeRootEnv, sessionMCPRTRoot)
		}
	}
	code := 1
	if err == nil {
		code = m.Run()
	}
	if err == nil {
		err = reapDetachedWorkers(5 * time.Second)
	}
	if err == nil && code == 0 && sessionMCPRTRoot != "" {
		err = verifyNoLeakedSessionMCPRuntimeDirs(sessionMCPRTRoot)
	}
	if sessionMCPRTRoot != "" {
		err = errors.Join(err, os.RemoveAll(sessionMCPRTRoot)) // #nosec G703 -- sessionMCPRTRoot is the temporary directory this TestMain created.
	}
	if shadowRoot != "" {
		err = errors.Join(err, os.RemoveAll(shadowRoot)) // #nosec G703 -- shadowRoot is the temporary directory this TestMain created.
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func createIsolatedSessionMCPRuntimeRoot() (string, error) {
	dir, err := os.MkdirTemp("", "agentdispatch-session-mcp-rt-")
	if err != nil {
		return "", fmt.Errorf("create isolated session MCP runtime root: %w", err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(dir); evalErr == nil && resolved != "" {
		dir = filepath.Clean(resolved)
	}
	if err := fsutil.EnsureOwnedPrivateDir(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("verify isolated session MCP runtime root: %w", err)
	}
	return dir, nil
}

func verifyNoLeakedSessionMCPRuntimeDirs(rtRoot string) error {
	runsDir := filepath.Join(rtRoot, "runs")
	entries, err := os.ReadDir(runsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect isolated session MCP runtime dirs: %w", err)
	}
	if len(entries) == 0 {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return fmt.Errorf("tests leaked %d session MCP runtime directory(ies) under %s: %s; register t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(runDir) })", len(names), runsDir, strings.Join(names, ", "))
}

// runTestWorker mirrors cmd/al's hidden worker command.
func runTestWorker(args []string) int {
	flags := flag.NewFlagSet(WorkerCommand, flag.ContinueOnError)
	root := flags.String("root", "", "")
	runID := flags.String("run", "", "")
	leaseFD := flags.Int("lease-fd", 0, "")
	if err := flags.Parse(args); err != nil || *root == "" || *runID == "" {
		fmt.Fprintln(os.Stderr, "dispatch worker requires --root and --run")
		return 2
	}
	imagelease.AdoptFD(*leaseFD)
	detachedLeaseHelper()
	gate := os.NewFile(3, "dispatch-worker-gate")
	if gate == nil {
		fmt.Fprintln(os.Stderr, "dispatch worker gate is unavailable")
		return 1
	}
	defer func() { _ = gate.Close() }()
	if err := RunWorker(*root, *runID, gate, "dev"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runTestSessionMCP(args []string) int {
	flags := flag.NewFlagSet(sessionmcp.Subcommand, flag.ContinueOnError)
	runDir := flags.String("run-dir", "", "")
	server := flags.String("server", "", "")
	specPath := flags.String("spec", "", "")
	digest := flags.String("digest", "", "")
	verify := flags.Bool("verify-handshake", false, "")
	if err := flags.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if err := RunSessionMCPServerWithOptions(*runDir, *server, *specPath, *digest, *verify); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runTestIsolatedBridge(args []string) int {
	if len(args) == 2 && args[0] == "--mcp-socket" {
		return isolatedbridge.RelayMCPSocket(context.Background(), args[1], os.Stdin, os.Stdout, os.Stderr)
	}
	if len(args) == 2 && args[0] == "--test-mcp-inherited-helper" {
		helper := exec.Command("sleep", "60")
		helper.Stdout = os.Stdout
		helper.Stderr = os.Stderr
		helper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := helper.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := os.WriteFile(args[1], []byte(strconv.Itoa(helper.Process.Pid)), 0o600); err != nil { // #nosec G703 -- test-only helper path passed by isolated_runtime_test.go.
			_ = syscall.Kill(-helper.Process.Pid, syscall.SIGKILL)
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":1,"result":"inherited-ok"}`)
		return 0
	}
	cfg := isolatedbridge.Config{
		HomeDir:         os.Getenv("AL_TEST_BRIDGE_HOME"),
		WorkDir:         os.Getenv("AL_TEST_BRIDGE_WORK"),
		SessionMountDir: os.Getenv("AL_TEST_BRIDGE_SESSION"),
		MCPSocketDir:    os.Getenv("AL_TEST_BRIDGE_MCP"),
		ProxyListenAddr: "127.0.0.1:0",
	}
	return isolatedbridge.Serve(context.Background(), cfg, &isolatedbridge.Stdio{ReadCloser: os.Stdin, WriteCloser: os.Stdout}, os.Stderr)
}

// hideProviders replaces every PATH entry that contains a dispatch provider
// binary with a shadow directory linking everything else in it, so system
// tools that share a directory with a provider stay reachable. Tests install
// stub providers in their own directories instead.
func hideProviders(path string) (string, string, error) {
	providers := map[string]bool{}
	for _, target := range targetRegistry() {
		providers[target.Binary] = true
	}
	shadowRoot := ""
	dirs := filepath.SplitList(path)
	for i, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil || !slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return providers[entry.Name()] }) {
			continue
		}
		if shadowRoot == "" {
			if shadowRoot, err = os.MkdirTemp("", "agentdispatch-path-"); err != nil {
				return "", "", err
			}
		}
		source, err := filepath.Abs(dir)
		if err != nil {
			return "", shadowRoot, err
		}
		shadow := filepath.Join(shadowRoot, strconv.Itoa(i))
		if err := os.Mkdir(shadow, 0o700); err != nil {
			return "", shadowRoot, err
		}
		for _, entry := range entries {
			if !providers[entry.Name()] {
				if err := os.Symlink(filepath.Join(source, entry.Name()), filepath.Join(shadow, entry.Name())); err != nil {
					return "", shadowRoot, err
				}
			}
		}
		dirs[i] = shadow
	}
	return strings.Join(dirs, string(os.PathListSeparator)), shadowRoot, nil
}

// reapDetachedWorkers reports leaks and cleans them up before TestMain removes
// the shadow PATH. Providers have their own process groups, so killing just
// the detached worker's group would leave them running.
func reapDetachedWorkers(grace time.Duration) error {
	err := waitForReleasedChildren(grace)
	if err == nil {
		return nil
	}
	// Enable adoption only during leak cleanup; ordinary tests retain their
	// usual process-parent relationships while the suite runs.
	err = errors.Join(err, enableTestSubreaper())
	children, discoveryErr := remainingTestChildren()
	if discoveryErr != nil {
		return errors.Join(err, discoveryErr)
	}
	// Give real workers a chance to terminate and reap their providers. A
	// stopped or wedged worker may require escalation; Linux adopts its
	// orphaned descendants into this test process so they can also be reaped.
	termErr := signalTestChildren(children, syscall.SIGTERM)
	if waitForReleasedChildren(3*time.Second) == nil {
		return errors.Join(err, termErr)
	}
	killErr := signalTestChildren(children, syscall.SIGKILL)
	return errors.Join(err, termErr, killErr, waitForReleasedChildren(3*time.Second))
}

// waitForReleasedChildren never waits on an individual live child: released
// workers and adopted provider descendants are collected with Wait4(-1).
func waitForReleasedChildren(grace time.Duration) error {
	deadline := time.Now().Add(grace)
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		switch {
		case errors.Is(err, syscall.ECHILD):
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case err != nil:
			return fmt.Errorf("reap dispatch workers: %w", err)
		case pid > 0:
			continue
		case time.Now().After(deadline):
			return errors.New("a child process, such as a detached dispatch worker, outlived the test suite; a test must wait for every process it starts")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type testChildProcess struct {
	pid, parent, group int
	start              string
}

// remainingTestChildren captures the surviving child tree before signalling
// anything. Keep each group leader's identity so escalation cannot kill a
// different process that reused a PID in the meantime.
func remainingTestChildren() ([]testChildProcess, error) {
	cmd := exec.Command("ps", "-axo", "pid=,ppid=,pgid=")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list dispatch worker descendants: %w", err)
	}
	var processes []testChildProcess
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		var process testChildProcess
		if _, err := fmt.Sscanf(line, "%d %d %d", &process.pid, &process.parent, &process.group); err != nil {
			return nil, fmt.Errorf("parse child process %q: %w", line, err)
		}
		if process.pid != cmd.Process.Pid {
			processes = append(processes, process)
		}
	}
	parents := map[int]bool{os.Getpid(): true}
	var children []testChildProcess
	for {
		found := false
		for _, process := range processes {
			if parents[process.parent] && !parents[process.pid] {
				process.start = ownedprocess.StartIdentity(process.pid)
				children = append(children, process)
				parents[process.pid] = true
				found = true
			}
		}
		if !found {
			return children, nil
		}
	}
}

func signalTestChildren(children []testChildProcess, sig syscall.Signal) error {
	groups := map[int]bool{}
	var result error
	for _, child := range children {
		if child.pid == child.group && child.start != "" {
			group := ownedprocess.Group{PID: child.pid, PGID: child.group, Start: child.start}
			result = errors.Join(result, group.Signal(sig))
			groups[child.group] = true
		}
	}
	for _, child := range children {
		// Never signal the suite's own group or a group shared with unrelated
		// processes. Individually terminate children without an owned leader.
		if groups[child.group] || child.start == "" || ownedprocess.StartIdentity(child.pid) != child.start {
			continue
		}
		if err := syscall.Kill(child.pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			result = errors.Join(result, err)
		}
	}
	return result
}

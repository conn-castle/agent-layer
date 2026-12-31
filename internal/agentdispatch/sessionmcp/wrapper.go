package sessionmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcpprocs"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcprelay"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

// HandshakeDir holds each server's startup status under the runtime directory.
const HandshakeDir = "session-mcp-handshake"

const (
	envStripPrefix = "AL_SESSION_MCP_"
	// maxStartupFrameBytes bounds one relayed startup JSON-RPC message.
	maxStartupFrameBytes = 16 * 1024 * 1024
)

type handshakeStatus struct {
	Server               string `json:"server"`
	Nonce                string `json:"nonce,omitempty"`
	PID                  int    `json:"pid,omitempty"`
	ProcessStartIdentity string `json:"process_start_identity,omitempty"`
	ChildPID             int    `json:"child_pid,omitempty"`
	ChildStartIdentity   string `json:"child_start_identity,omitempty"`
	Ready                bool   `json:"ready"`
	Failed               bool   `json:"failed,omitempty"`
	Error                string `json:"error,omitempty"`
}

// RunServer runs the hidden session MCP wrapper, verifying the staged spec
// before registering the process group and executing or relaying the server.
func (root RuntimeRoot) RunServer(runDir, serverName, specPath, digest string, verifyHandshake bool) error {
	return root.runServer(runDir, serverName, specPath, digest, verifyHandshake, syscall.Exec)
}

func (root RuntimeRoot) runServer(runDir, serverName, specPath, digest string, verifyHandshake bool, execServer func(string, []string, []string) error) error {
	if strings.TrimSpace(runDir) == "" || strings.TrimSpace(serverName) == "" || strings.TrimSpace(specPath) == "" || strings.TrimSpace(digest) == "" {
		return exitError(dispatchcontract.ExitUsage, "session MCP wrapper requires --run-dir, --server, --spec, and --digest")
	}
	if err := validateServerName(serverName); err != nil {
		return err
	}
	rtDir, err := root.EnsureDir(runDir)
	if err != nil {
		return err
	}
	var specNonce string
	recordFail := func(err error, safeReason string) error {
		if verifyHandshake {
			_ = writeHandshakeStatus(rtDir, handshakeStatus{
				Server:               serverName,
				Nonce:                specNonce,
				PID:                  os.Getpid(),
				ProcessStartIdentity: ownedprocess.StartIdentity(os.Getpid()),
				Failed:               true,
				Error:                safeReason,
			})
		}
		return err
	}
	var spec invocationSpec
	if err := readPrivateVerifiedJSON(specPath, digest, &spec); err != nil {
		return recordFail(wrapExitError(dispatchcontract.ExitConfig, "read session MCP server specification", err), "failed to read verified session MCP specification")
	}
	specNonce = spec.Nonce
	var target *Server
	for i := range spec.Servers {
		if spec.Servers[i].Name == serverName {
			target = &spec.Servers[i]
			break
		}
	}
	if target == nil {
		return recordFail(exitError(dispatchcontract.ExitConfig, fmt.Sprintf("session MCP server %q not found in run specification", serverName)), "server not found in run specification")
	}
	if err := validateServer(*target); err != nil {
		return recordFail(err, "invalid session MCP server definition")
	}
	if strings.TrimSpace(spec.WorkDir) == "" || !filepath.IsAbs(spec.WorkDir) {
		return recordFail(exitError(dispatchcontract.ExitConfig, fmt.Sprintf("session MCP server %q has invalid working directory %q", serverName, spec.WorkDir)), "invalid session MCP working directory")
	}

	if err := registerProcess(rtDir, serverName); err != nil {
		return recordFail(err, "session MCP wrapper registration rejected")
	}

	baseEnv := spec.BaseEnv
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	execEnv := buildProcessEnv(baseEnv, target.Env)
	if err := os.Chdir(spec.WorkDir); err != nil {
		return recordFail(wrapExitError(dispatchcontract.ExitTargetFailure, fmt.Sprintf("enter session MCP working directory %q", spec.WorkDir), err), "failed to enter working directory")
	}
	resolvedBinary, err := resolveCommand(target.Command, execEnv)
	if err != nil {
		return recordFail(wrapExitError(dispatchcontract.ExitTargetFailure, fmt.Sprintf("resolve session MCP server %q command %q", serverName, target.Command), err), fmt.Sprintf("command %q not executable or not found in PATH", target.Command))
	}
	if verifyHandshake {
		return runWithHandshake(rtDir, serverName, spec.Nonce, resolvedBinary, target.Args, spec.WorkDir, execEnv)
	}
	argv := append([]string{target.Command}, target.Args...)
	if err := execServer(resolvedBinary, argv, execEnv); err != nil {
		return wrapExitError(dispatchcontract.ExitTargetFailure, fmt.Sprintf("exec session MCP server %q (%q)", serverName, resolvedBinary), err)
	}
	return nil
}

func handshakePath(rtDir string, serverName string) string {
	return filepath.Join(rtDir, HandshakeDir, serverName+".json")
}

func writeHandshakeStatus(rtDir string, status handshakeStatus) error {
	path := handshakePath(rtDir, status.Server)
	if err := fsutil.EnsureOwnedPrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	return writeJSON(path, status)
}

func readHandshakeStatus(rtDir string, serverName string) (handshakeStatus, bool, error) {
	path := handshakePath(rtDir, serverName)
	file, err := fsutil.OpenRegularFileNoFollow(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return handshakeStatus{}, false, nil
		}
		return handshakeStatus{}, false, err
	}
	defer func() { _ = file.Close() }()
	var status handshakeStatus
	dec := json.NewDecoder(file)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&status); err != nil {
		return handshakeStatus{}, false, err
	}
	return status, true, nil
}

// HandshakesReady reports whether every named server completed its startup
// handshake for expectedNonce and is still live, along with those pending.
func (root RuntimeRoot) HandshakesReady(runDir string, servers []string, expectedNonce string) (bool, []string, error) {
	if len(servers) == 0 {
		return true, nil, nil
	}
	rtDir, err := root.Dir(runDir)
	if err != nil {
		return false, nil, err
	}
	registered, err := mcpprocs.Snapshot(rtDir)
	if err != nil {
		return false, nil, wrapExitError(dispatchcontract.ExitConfig, err.Error(), err)
	}
	var pending []string
	for _, name := range servers {
		status, ok, err := readHandshakeStatus(rtDir, name)
		if err != nil {
			return false, nil, wrapExitError(dispatchcontract.ExitConfig, fmt.Sprintf("read session MCP handshake status for %q", name), err)
		}
		if !ok {
			pending = append(pending, name)
			continue
		}
		if status.Failed {
			return false, nil, fmt.Errorf("session MCP server %q failed during startup: %s", name, status.Error)
		}
		if expectedNonce != "" && status.Nonce != expectedNonce {
			pending = append(pending, name)
			continue
		}
		if status.PID <= 0 || status.ProcessStartIdentity == "" {
			return false, nil, fmt.Errorf("session MCP server %q handshake status missing process identity", name)
		}
		if err := verifyProcessLive(status.PID, status.ProcessStartIdentity, name, ""); err != nil {
			return false, nil, err
		}
		if status.ChildPID > 0 || status.Ready {
			if status.ChildPID <= 0 || status.ChildStartIdentity == "" {
				return false, nil, fmt.Errorf("session MCP server %q handshake status missing child process identity", name)
			}
			if err := verifyProcessLive(status.ChildPID, status.ChildStartIdentity, name, "child process"); err != nil {
				return false, nil, err
			}
		}
		if !processRegistered(registered, name, status.PID, status.ProcessStartIdentity) {
			pending = append(pending, name)
			continue
		}
		if !status.Ready {
			pending = append(pending, name)
		}
	}
	return len(pending) == 0, pending, nil
}

func verifyProcessLive(pid int, startIdentity, serverName, role string) error {
	state, err := ownedprocess.ObserveIdentity(pid, startIdentity)
	if state == ownedprocess.PIDAlive {
		// The process may have exited while its start identity was read.
		state, err = ownedprocess.ObservePID(pid)
		if state == ownedprocess.PIDAlive {
			return nil
		}
	}
	subject := fmt.Sprintf("session MCP server %q", serverName)
	if role != "" {
		subject += " " + role
	}
	if state == ownedprocess.PIDDead || state == ownedprocess.PIDZombie {
		return fmt.Errorf("%s exited before inference started", subject)
	}
	if err != nil {
		return fmt.Errorf("cannot verify live ownership of %s before inference: %w", subject, err)
	}
	return fmt.Errorf("cannot verify live ownership of %s before inference", subject)
}

func processRegistered(procs []mcpprocs.Process, server string, pid int, startIdentity string) bool {
	for _, proc := range procs {
		if proc.Server == server && proc.PID == pid && proc.ProcessGroupID == pid && proc.ProcessStartIdentity == startIdentity {
			return true
		}
	}
	return false
}

type handshakeReadiness struct {
	rtDir  string
	status handshakeStatus
}

func (r *handshakeReadiness) Ready() {
	r.status.Ready = true
	_ = writeHandshakeStatus(r.rtDir, r.status)
}

func (r *handshakeReadiness) Failed(reason string) {
	r.status.Failed = true
	r.status.Error = reason
	_ = writeHandshakeStatus(r.rtDir, r.status)
}

// runWithHandshake spawns the target stdio MCP server as a
// child in this wrapper's already-isolated process group and transparently
// relays stdin/stdout, recording the first successful startup JSON-RPC
// request/response exchange before switching both streams to raw passthrough.
func runWithHandshake(rtDir, serverName, nonce, resolvedBinary string, args []string, workDir string, env []string) error {
	// Ignore SIGPIPE so writing to a closed stdout pipe returns EPIPE instead
	// of killing the wrapper before it signals and reaps the child server.
	signal.Ignore(syscall.SIGPIPE)
	defer signal.Reset(syscall.SIGPIPE)

	pid := os.Getpid()
	status := handshakeStatus{
		Server:               serverName,
		Nonce:                nonce,
		PID:                  pid,
		ProcessStartIdentity: ownedprocess.StartIdentity(pid),
	}
	// Reset any stale handshake file for this server immediately on startup.
	_ = writeHandshakeStatus(rtDir, status)

	failStartup := func(err error, msg, safeReason string) error {
		status.Failed = true
		status.Error = safeReason
		_ = writeHandshakeStatus(rtDir, status)
		return wrapExitError(dispatchcontract.ExitTargetFailure, msg, err)
	}

	cmd := exec.CommandContext(context.Background(), resolvedBinary, args...) // #nosec G204 -- caller-configured session MCP server executable.
	cmd.Dir = workDir
	cmd.Env = env
	cmd.Stderr = os.Stderr
	childStdin, err := cmd.StdinPipe()
	if err != nil {
		return failStartup(err, fmt.Sprintf("open stdin for session MCP server %q", serverName), "failed to open child stdin pipe")
	}
	childStdoutR, childStdoutW, err := os.Pipe()
	if err != nil {
		return failStartup(err, fmt.Sprintf("open stdout for session MCP server %q", serverName), "failed to open child stdout pipe")
	}
	defer func() { _ = childStdoutR.Close() }()
	cmd.Stdout = childStdoutW
	if err := cmd.Start(); err != nil {
		_ = childStdoutW.Close()
		return failStartup(err, fmt.Sprintf("start session MCP server %q (%q)", serverName, resolvedBinary), "failed to start server process")
	}
	_ = childStdoutW.Close()
	status.ChildPID = cmd.Process.Pid
	status.ChildStartIdentity = ownedprocess.StartIdentity(cmd.Process.Pid)
	_ = writeHandshakeStatus(rtDir, status)

	const childShutdownGrace = 2 * time.Second
	var shutdownOnce sync.Once
	var killTimerMu sync.Mutex
	var killTimer *time.Timer
	var killTimerStopped bool
	stopKillTimer := func() {
		killTimerMu.Lock()
		killTimerStopped = true
		if killTimer != nil {
			killTimer.Stop()
		}
		killTimerMu.Unlock()
	}
	defer stopKillTimer()
	terminateChildBounded := func() {
		shutdownOnce.Do(func() {
			_ = childStdin.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}
			killTimerMu.Lock()
			if !killTimerStopped {
				killTimer = time.AfterFunc(childShutdownGrace, func() {
					if cmd.Process != nil {
						_ = cmd.Process.Signal(syscall.SIGKILL)
					}
					_ = childStdoutR.Close()
				})
			}
			killTimerMu.Unlock()
		})
	}

	// Forward termination signals to the child with bounded SIGKILL escalation
	// so a SIGTERM-ignoring server or descendant cannot hang wrapper exit.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	stopSig := make(chan struct{})
	defer func() {
		signal.Stop(sigCh)
		close(stopSig)
	}()
	go func() {
		select {
		case <-sigCh:
			terminateChildBounded()
		case <-stopSig:
		}
	}()

	relay := mcprelay.New(mcprelay.Config{
		MaxStartupFrameBytes: maxStartupFrameBytes,
		Readiness: &handshakeReadiness{
			rtDir:  rtDir,
			status: status,
		},
		OnAbort: terminateChildBounded,
	})
	relay.Run(mcprelay.Streams{
		ClientIn:  os.Stdin,
		ClientOut: os.Stdout,
		ServerIn:  childStdin,
		ServerOut: childStdoutR,
	})

	// Once relay stops, close our read end rather than waiting for every
	// descendant that inherited the write end to exit.
	_ = childStdoutR.Close()
	waitErr := cmd.Wait()
	stopKillTimer()

	exitReason := "server exited before completing startup handshake"
	if waitErr != nil {
		exitReason = fmt.Sprintf("server exited before completing startup handshake: %v", waitErr)
	}
	relay.FailUnlessReady(exitReason)
	return waitErr
}

func buildProcessEnv(base []string, overrides map[string]string) []string {
	env := BaseEnvironment(base)
	if len(overrides) == 0 {
		return env
	}
	for _, key := range slices.Sorted(maps.Keys(overrides)) {
		env = clients.SetEnv(env, key, overrides[key])
	}
	return env
}

// StripEnvironment removes internal session MCP wrapper variables.
func StripEnvironment(environment []string) []string {
	result := make([]string, 0, len(environment))
	for _, entry := range environment {
		if !strings.HasPrefix(entry, envStripPrefix) {
			result = append(result, entry)
		}
	}
	return result
}

// BaseEnvironment removes both internal wrapper markers and agent API
// key variables (AL_* and provider-native names) so session MCP servers never
// inherit agent billing keys unless explicitly configured in their own env.
func BaseEnvironment(environment []string) []string {
	return config.WithoutAPIKeyEnvVars(StripEnvironment(environment))
}

func resolveCommand(command string, env []string) (string, error) {
	if strings.ContainsRune(command, filepath.Separator) || strings.ContainsRune(command, '/') {
		abs, err := filepath.Abs(command)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", err
		}
		if err := fsutil.RequireExecutable(abs, info); err != nil {
			return "", err
		}
		return abs, nil
	}
	pathEnv, _ := clients.GetEnv(env, "PATH")
	for _, dir := range filepath.SplitList(pathEnv) {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, command)
		info, err := os.Stat(candidate) // #nosec G703 -- PATH lookup for caller-specified session MCP server command.
		if err != nil {
			continue
		}
		if err := fsutil.RequireExecutable(candidate, info); err != nil {
			continue
		}
		return filepath.Abs(candidate)
	}
	return "", fmt.Errorf("executable %q not found in PATH", command)
}

// registerProcess isolates this wrapper in its own process group and
// records it, unless the invocation is already terminating.
func registerProcess(rtDir string, serverName string) error {
	err := mcpprocs.Register(rtDir, func() (mcpprocs.Process, error) {
		pid := os.Getpid()
		if err := syscall.Setpgid(0, 0); err != nil {
			pgid, pgErr := syscall.Getpgid(0)
			if pgErr != nil || pgid != pid {
				return mcpprocs.Process{}, wrapExitError(dispatchcontract.ExitTargetFailure, "isolate session MCP process group", err)
			}
		}
		startIdentity := ownedprocess.StartIdentity(pid)
		if startIdentity == "" {
			return mcpprocs.Process{}, exitError(dispatchcontract.ExitTargetFailure, "capture session MCP process start identity")
		}
		return mcpprocs.Process{
			Server:               serverName,
			PID:                  pid,
			ProcessGroupID:       pid,
			ProcessStartIdentity: startIdentity,
		}, nil
	})
	var isolateErr *dispatchcontract.ExitError
	switch {
	case err == nil || errors.As(err, &isolateErr):
		return err
	case errors.Is(err, mcpprocs.ErrClosed):
		return exitError(dispatchcontract.ExitUnavailable, "dispatch invocation is terminating; refusing to start session MCP server")
	default:
		return wrapExitError(dispatchcontract.ExitConfig, "register session MCP process", err)
	}
}

// CloseAndTerminate fences any new session MCP wrapper starts for runDir and
// terminates every tracked session MCP process group,
// returning non-nil if any tracked group could not be proven stopped.
func (root RuntimeRoot) CloseAndTerminate(runDir string, grace time.Duration) error {
	if runDir == "" {
		return nil
	}
	rtDir, err := root.Dir(runDir)
	if err != nil {
		return err
	}
	procs, err := mcpprocs.Close(rtDir)
	if err != nil {
		return wrapExitError(dispatchcontract.ExitConfig, "close session MCP process list", err)
	}
	var errs []error
	for _, proc := range procs {
		if err := terminateProcess(proc, grace); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func processGroup(proc mcpprocs.Process) (ownedprocess.Group, bool) {
	group := ownedprocess.Group{PID: proc.PID, PGID: proc.ProcessGroupID, Start: proc.ProcessStartIdentity}
	return group, group.Validate() == nil
}

func terminateProcess(proc mcpprocs.Process, grace time.Duration) error {
	group, valid := processGroup(proc)
	if !valid {
		return fmt.Errorf("session MCP server %q has invalid process group ownership identity", proc.Server)
	}
	if group.ProvenDead() {
		return nil
	}
	if err := group.Terminate(grace); err != nil {
		if errors.Is(err, ownedprocess.ErrGroupIdentityMismatch) && group.Reused() {
			return nil
		}
		return fmt.Errorf("terminate session MCP server %q (pgid %d): %w", proc.Server, proc.ProcessGroupID, err)
	}
	if !ownedprocess.GroupDead(proc.ProcessGroupID) && !group.Reused() {
		return fmt.Errorf("session MCP server %q (pgid %d) remained live after termination", proc.Server, proc.ProcessGroupID)
	}
	return nil
}

// Stopped reports whether every tracked session MCP process group for runDir is
// provably dead (or its PID/PGID has been reused by an unrelated process).
// fence also refuses later wrapper starts.
func (root RuntimeRoot) Stopped(runDir string, fence bool) bool {
	if runDir == "" {
		return true
	}
	rtDir, err := root.Dir(runDir)
	if err != nil {
		return false
	}
	procs, err := mcpprocs.TrySnapshot(rtDir, fence)
	if err != nil {
		// A busy or unreadable list cannot prove that the servers stopped.
		return false
	}
	for _, proc := range procs {
		group, valid := processGroup(proc)
		if !valid || !group.ProvenDead() {
			return false
		}
	}
	return true
}

// Package isolatedbridge connects the host and container sides of isolated
// dispatch over a shared yamux session.
package isolatedbridge

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/connectproxy"
)

// Hidden command and mode flag used inside the container.
const (
	Command       = "__dispatch-isolated-bridge"
	mcpSocketFlag = "--mcp-socket"
)

// Container paths provided by the image and the host's mounts.
const (
	BinaryPath   = "/opt/al/bin/al"
	HomeDir      = "/home/agent"
	WorkspaceDir = "/workspace"
	SessionDir   = "/run/al-session"
	mcpDir       = "/run/al-isolated/mcp"
	ConfigDir    = "/run/al-isolated/config"
	// HomeSeedSubdir of the read-only config mount is copied into the
	// ephemeral home, where Docker cannot bind-mount files with writable parents.
	HomeSeedSubdir = "home"
)

// Protocol values and limits that both ends apply.
const (
	streamKindProxy = "proxy"
	streamKindMCP   = "mcp"
	// outputDrained follows the handshake acknowledgement on the control
	// stream once all provider output has been delivered.
	outputDrained    = "output-drained"
	handshakeTimeout = 30 * time.Second
	drainGrace       = 2 * time.Second
)

const (
	isolatedProxyListenAddr      = "127.0.0.1:3128"
	isolatedMuxMaxHandshakeBytes = 1 << 20 // 1 MiB
	isolatedChildKillGrace       = 500 * time.Millisecond
)

// CheckExecutable restricts container entrypoints to the image's al binary.
func CheckExecutable() error {
	// On Linux /proc/self/exe already resolves symlinks.
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe != BinaryPath {
		return fmt.Errorf("isolated commands may only run from %s", BinaryPath)
	}
	return nil
}

// Config locates the container directories the bridge stages.
type Config struct {
	HomeDir         string
	WorkDir         string
	SessionMountDir string
	MCPSocketDir    string
	ProxyListenAddr string
	// HomeSeedDir, when set, must exist; its tree is copied into HomeDir.
	HomeSeedDir string
}

// Handshake is the host's only message on the control stream, which it then
// half-closes.
type Handshake struct {
	CredentialRelPath string   `json:"credential_rel_path,omitempty"`
	CredentialBytes   []byte   `json:"credential_bytes,omitempty"`
	SessionSubdir     string   `json:"session_subdir,omitempty"`
	ProviderPath      string   `json:"provider_path"`
	ProviderArgs      []string `json:"provider_args,omitempty"`
	ExtraEnv          []string `json:"extra_env,omitempty"`
	AllowedMCPServers []string `json:"allowed_mcp_servers,omitempty"`
}

// handshakeAck is the bridge's newline-terminated reply to the Handshake.
type handshakeAck struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// streamHeader is the newline-terminated first line of each stream the bridge
// opens to the host.
type streamHeader struct {
	Kind   string `json:"kind"`
	Server string `json:"server,omitempty"`
}

// Stdio joins the two pipe ends that carry the mux.
type Stdio struct {
	io.ReadCloser
	io.WriteCloser
}

// Close closes both ends.
func (c *Stdio) Close() error {
	return errors.Join(c.ReadCloser.Close(), c.WriteCloser.Close())
}

// newMuxConfig returns the yamux settings both ends use.
func newMuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	// The single provider stream stays half-closed for the entire provider run
	// after prompt delivery; disabling yamux's half-close timeout avoids an RST.
	cfg.StreamCloseTimeout = 0
	cfg.LogOutput = io.Discard
	return cfg
}

// MCPSocketPath is where the bridge listens for one session MCP server.
func MCPSocketPath(mcpDir, serverName string) string {
	sum := sha256.Sum256([]byte(serverName))
	return filepath.Join(mcpDir, fmt.Sprintf("%x.sock", sum[:16]))
}

// MCPArgs selects the stdio relay for one session MCP server.
func MCPArgs(server string) []string {
	return []string{Command, mcpSocketFlag, MCPSocketPath(mcpDir, server)}
}

func validateHandshake(h Handshake) error {
	if !filepath.IsAbs(h.ProviderPath) {
		return errors.New("provider_path must be an absolute path")
	}
	if h.SessionSubdir != "" && (h.SessionSubdir == "." || !fs.ValidPath(h.SessionSubdir)) {
		return fmt.Errorf("invalid session_subdir %q", h.SessionSubdir)
	}
	if h.CredentialRelPath != "" {
		if h.CredentialRelPath == "." || !fs.ValidPath(h.CredentialRelPath) {
			return fmt.Errorf("invalid credential_rel_path %q", h.CredentialRelPath)
		}
		if h.SessionSubdir != "" && (h.CredentialRelPath == h.SessionSubdir || strings.HasPrefix(h.CredentialRelPath, h.SessionSubdir+"/")) {
			return errors.New("credential_rel_path must not reside under session_subdir")
		}
	}
	return nil
}

// Serve runs one provider for the host at the other end of transport.
// The control stream stages the environment before the provider stream
// carries stdin and stdout. The bridge exits with the provider's exit code.
func Serve(ctx context.Context, cfg Config, transport io.ReadWriteCloser, stderr io.Writer) int {
	signal.Ignore(syscall.SIGPIPE)
	if stderr == nil {
		stderr = io.Discard
	}
	session, err := yamux.Server(transport, newMuxConfig())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "start isolated mux server: %v\n", err)
		return 1
	}
	fwdCtx, cancelFwd := context.WithCancel(ctx)
	var listeners []net.Listener
	var wg sync.WaitGroup
	defer func() {
		cancelFwd()
		for _, ln := range listeners {
			_ = ln.Close()
		}
		_ = session.Close()
		wg.Wait()
	}()

	control, err := acceptStreamWithTimeout(ctx, session, handshakeTimeout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "accept isolated control stream: %v\n", err)
		return 1
	}
	_ = control.SetDeadline(time.Now().Add(handshakeTimeout))
	var handshake Handshake
	err = readBridgeHandshake(control, &handshake)
	if err == nil {
		err = stageBridgeHome(cfg, handshake)
	}
	if err == nil {
		listeners, err = listenBridgeForwarders(fwdCtx, cfg, handshake.AllowedMCPServers, session, &wg)
	}
	ack := handshakeAck{OK: err == nil}
	if err != nil {
		ack.Error = err.Error()
	}
	ackErr := json.NewEncoder(control).Encode(ack)
	defer func() { _ = control.Close() }()
	if err := errors.Join(err, ackErr); err != nil {
		_, _ = fmt.Fprintf(stderr, "prepare isolated container environment: %v\n", err)
		return 1
	}

	providerStream, err := acceptStreamWithTimeout(ctx, session, handshakeTimeout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "accept isolated provider stream: %v\n", err)
		return 1
	}

	cmd := exec.CommandContext(context.Background(), handshake.ProviderPath, handshake.ProviderArgs...) // #nosec G204 -- trusted host handshake inside isolated container.
	cmd.Dir = cfg.WorkDir
	cmd.Env = buildIsolatedProviderEnv(cfg.HomeDir, "http://"+listeners[0].Addr().String(), handshake.ExtraEnv)
	if stderr != io.Discard {
		cmd.Stderr = stderr
	}
	cmd.WaitDelay = drainGrace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	child, err := startBridgeChild(cmd, providerStream)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "start isolated provider %s: %v\n", handshake.ProviderPath, err)
		return 1
	}

	pgid := cmd.Process.Pid
	childDone := make(chan struct{})
	watchdogDone := make(chan struct{})
	muxKilled := false
	go func() {
		defer close(watchdogDone)
		select {
		case <-childDone:
			return
		case <-session.CloseChan():
		case <-ctx.Done():
		}
		muxKilled = true
		killIsolatedChildGroup(pgid, childDone)
	}()

	waitErr := cmd.Wait()
	close(childDone)
	<-watchdogDone
	if muxKilled {
		ensureIsolatedGroupDead(pgid)
	}

	exitCode, exited := exitStatus(waitErr)
	// A local mux close also looks like EOF to the host, and Docker reports
	// a numeric status even for a killed child. Confirm a clean drain here.
	if child.drain(session.CloseChan(), pgid) && !muxKilled && exited {
		_ = control.SetWriteDeadline(time.Now().Add(drainGrace))
		if _, err := io.WriteString(control, outputDrained); err != nil {
			_, _ = fmt.Fprintf(stderr, "confirm isolated provider output drain: %v\n", err)
		}
	}
	_ = session.GoAway()
	return exitCode
}

func readBridgeHandshake(control io.Reader, h *Handshake) error {
	data, err := io.ReadAll(io.LimitReader(control, isolatedMuxMaxHandshakeBytes+1))
	if err != nil {
		return fmt.Errorf("read control handshake: %w", err)
	}
	if len(data) > isolatedMuxMaxHandshakeBytes {
		return errors.New("oversized control handshake")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(h); err != nil {
		return fmt.Errorf("decode control handshake: %w", err)
	}
	return validateHandshake(*h)
}

func stageBridgeHome(cfg Config, handshake Handshake) error {
	if cfg.HomeSeedDir != "" {
		if err := os.CopyFS(cfg.HomeDir, os.DirFS(cfg.HomeSeedDir)); err != nil {
			return fmt.Errorf("seed provider home: %w", err)
		}
	}
	if handshake.SessionSubdir != "" {
		linkPath := filepath.Join(cfg.HomeDir, filepath.FromSlash(handshake.SessionSubdir))
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
			return fmt.Errorf("create session symlink parent: %w", err)
		}
		if err := os.RemoveAll(linkPath); err != nil {
			return fmt.Errorf("prepare session symlink target: %w", err)
		}
		if err := os.Symlink(cfg.SessionMountDir, linkPath); err != nil {
			return fmt.Errorf("create session symlink: %w", err)
		}
	}
	if handshake.CredentialRelPath != "" {
		credPath := filepath.Join(cfg.HomeDir, filepath.FromSlash(handshake.CredentialRelPath))
		if err := os.MkdirAll(filepath.Dir(credPath), 0o700); err != nil {
			return fmt.Errorf("create credential parent directory: %w", err)
		}
		if err := os.WriteFile(credPath, handshake.CredentialBytes, 0o600); err != nil {
			return fmt.Errorf("write ephemeral credential: %w", err)
		}
	}
	return nil
}

// Return all opened listeners, even on failure, so the server owns cleanup.
func listenBridgeForwarders(ctx context.Context, cfg Config, servers []string, session *yamux.Session, wg *sync.WaitGroup) ([]net.Listener, error) {
	var lc net.ListenConfig
	addr := cmp.Or(cfg.ProxyListenAddr, isolatedProxyListenAddr)
	proxy, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen on loopback CONNECT proxy %s: %w", addr, err)
	}
	listeners := []net.Listener{proxy}
	wg.Go(func() {
		serveBridgeForwarder(ctx, wg, proxy, session, streamHeader{Kind: streamKindProxy})
	})
	if len(servers) == 0 {
		return listeners, nil
	}
	if err := os.MkdirAll(cfg.MCPSocketDir, 0o700); err != nil {
		return listeners, fmt.Errorf("create isolated MCP socket directory: %w", err)
	}
	seen := make(map[string]bool, len(servers))
	for _, name := range servers {
		if seen[name] {
			continue
		}
		seen[name] = true
		sockPath := MCPSocketPath(cfg.MCPSocketDir, name)
		_ = os.Remove(sockPath)
		ln, err := lc.Listen(ctx, "unix", sockPath)
		if err != nil {
			return listeners, fmt.Errorf("listen on isolated MCP socket for %q: %w", name, err)
		}
		listeners = append(listeners, ln)
		if err := os.Chmod(sockPath, 0o600); err != nil {
			return listeners, fmt.Errorf("chmod isolated MCP socket for %q: %w", name, err)
		}
		wg.Go(func() {
			serveBridgeForwarder(ctx, wg, ln, session, streamHeader{Kind: streamKindMCP, Server: name})
		})
	}
	return listeners, nil
}

func serveBridgeForwarder(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, session *yamux.Session, header streamHeader) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		wg.Go(func() {
			defer func() { _ = conn.Close() }()
			stopConn := context.AfterFunc(ctx, func() {
				_ = conn.SetDeadline(time.Now())
				_ = conn.Close()
			})
			defer stopConn()
			stream, openErr := session.OpenStream()
			if openErr != nil {
				return
			}
			defer func() { _ = stream.Close() }()
			if err := json.NewEncoder(stream).Encode(header); err != nil {
				return
			}
			connectproxy.Relay(conn, stream, 0)
		})
	}
}

func buildIsolatedProviderEnv(homeDir, proxyURL string, extra []string) []string {
	protected := []string{"HOME", "HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy", "NO_PROXY", "no_proxy", "PATH", "TMPDIR"}
	env := make([]string, 0, len(extra)+len(protected))
	for _, entry := range extra {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" || slices.Contains(protected, key) {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"HOME="+homeDir,
		"PATH=/opt/al/bin:/usr/local/bin:/usr/bin:/bin",
		"TMPDIR=/tmp",
		"HTTPS_PROXY="+proxyURL,
		"HTTP_PROXY="+proxyURL,
		"https_proxy="+proxyURL,
		"http_proxy="+proxyURL,
		"NO_PROXY=localhost,127.0.0.1",
		"no_proxy=localhost,127.0.0.1",
	)
}

func killIsolatedChildGroup(pgid int, childDone <-chan struct{}) {
	if pgid <= 0 {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	timer := time.NewTimer(isolatedChildKillGrace)
	defer timer.Stop()
	select {
	case <-childDone:
		return
	case <-timer.C:
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}

// ensureIsolatedGroupDead finishes stopping any descendants still holding pgid
// after the leader process has been reaped.
func ensureIsolatedGroupDead(pgid int) {
	if pgid <= 0 || isolatedGroupDead(pgid) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	deadline := time.Now().Add(isolatedChildKillGrace)
	for time.Now().Before(deadline) {
		if isolatedGroupDead(pgid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func isolatedGroupDead(pgid int) bool {
	return errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH)
}

// exitStatus returns the bridge's exit code for a Wait error and whether the
// process exited on its own rather than by a signal.
func exitStatus(err error) (code int, exited bool) {
	if err == nil {
		return 0, true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.Exited() {
			return exitErr.ExitCode(), true
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), false
		}
	}
	return 1, false
}

// RelayMCPSocket forwards stdio to a Unix socket and propagates half-close.
func RelayMCPSocket(ctx context.Context, socketPath string, stdin io.Reader, stdout, stderr io.Writer) int {
	signal.Ignore(syscall.SIGPIPE)
	if stderr == nil {
		stderr = io.Discard
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "connect isolated MCP socket %s: %v\n", socketPath, err)
		return 1
	}
	defer func() { _ = conn.Close() }()
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancel()

	go func() {
		_, _ = io.Copy(conn, stdin)
		connectproxy.HalfCloseWrite(conn)
	}()
	_, copyErr := io.Copy(stdout, conn)
	if copyErr != nil && ctx.Err() == nil {
		return 1
	}
	return 0
}

func acceptStreamWithTimeout(ctx context.Context, session *yamux.Session, timeout time.Duration) (*yamux.Stream, error) {
	acceptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return session.AcceptStreamWithContext(acceptCtx)
}

// relayMCP runs a host-supplied MCP command over a single mux stream.
func relayMCP(ctx context.Context, stream *yamux.Stream, cmd *exec.Cmd) {
	// Leave cmd.Stderr nil so os/exec attaches os.DevNull directly without a
	// stderr pipe copy goroutine that could block cmd.Wait on inherited fds.
	child, err := startBridgeChild(cmd, stream)
	if err != nil {
		return
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = stream.SetDeadline(time.Now())
		_ = stream.Close()
		_ = child.stdin.Close()
	})
	defer stopCancel()
	_ = cmd.Wait()
	child.drain(ctx.Done(), 0)
}

// Own stdout independently of cmd.Wait so a fast exit cannot truncate a
// response. Descendants may inherit the writer and keep it open after exit.
type bridgeChild struct {
	stream                *yamux.Stream
	stdin                 io.WriteCloser
	stdout                *os.File
	stdoutErr             error
	stdinDone, stdoutDone chan struct{}
}

func startBridgeChild(cmd *exec.Cmd, stream *yamux.Stream) (*bridgeChild, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open stdin: %w", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("open stdout: %w", err)
	}
	cmd.Stdout = w
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		_ = stdin.Close()
		_ = r.Close()
		return nil, err
	}
	child := &bridgeChild{stream: stream, stdin: stdin, stdout: r, stdinDone: make(chan struct{}), stdoutDone: make(chan struct{})}
	go func() {
		defer close(child.stdinDone)
		_, _ = io.Copy(stdin, stream)
		_ = stdin.Close()
	}()
	go func() {
		defer close(child.stdoutDone)
		_, child.stdoutErr = io.Copy(stream, r)
		_ = r.Close()
		_ = stream.Close()
	}()
	return child, nil
}

func (c *bridgeChild) drain(cancelled <-chan struct{}, containerPGID int) bool {
	var drained bool
	select {
	case <-c.stdoutDone:
		drained = c.stdoutErr == nil
	case <-cancelled:
	case <-time.After(drainGrace):
		if containerPGID > 0 {
			_ = syscall.Kill(-containerPGID, syscall.SIGKILL)
		}
	}
	_ = c.stream.SetDeadline(time.Now())
	_ = c.stdout.Close()
	_ = c.stdin.Close()
	<-c.stdoutDone
	<-c.stdinDone
	return drained
}

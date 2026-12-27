package agentdispatch

import (
	"bytes"
	"cmp"
	"context"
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

// IsolatedBridgeCommand is the hidden `al` subcommand invoked inside isolated
// Docker containers as the yamux bridge entrypoint and --mcp-socket relay.
const IsolatedBridgeCommand = "__dispatch-isolated-bridge"

const (
	isolatedBridgeBinaryPath      = "/opt/al/bin/al"
	isolatedContainerHomeDir      = "/home/agent"
	isolatedContainerWorkspaceDir = "/workspace"
	isolatedContainerSessionDir   = "/run/al-session"
	isolatedContainerMCPDir       = "/run/al-isolated/mcp"
	isolatedContainerConfigDir    = "/run/al-isolated/config"
	// isolatedHomeSeedSubdir of the read-only config mount is copied into the
	// ephemeral home, where Docker cannot bind-mount files with writable parents.
	isolatedHomeSeedSubdir         = "home"
	isolatedBridgeMuseMCPAllowFlag = "--muse-mcp-allow"
	isolatedProxyListenAddr        = "127.0.0.1:3128"

	isolatedMuxHandshakeTimeout  = 30 * time.Second
	isolatedMuxHeaderTimeout     = 5 * time.Second
	isolatedMuxMaxHandshakeBytes = 1 << 20 // 1 MiB
	isolatedMuxMaxAckBytes       = 4096
	isolatedMuxMaxHeaderBytes    = 512
	isolatedMuxOutputDrained     = "output-drained"
	isolatedMuxStreamKindProxy   = "proxy"
	isolatedMuxStreamKindMCP     = "mcp"
	isolatedChildKillGrace       = 500 * time.Millisecond
	isolatedStdoutDrainGrace     = 2 * time.Second
)

// isolatedMuxMaxMCPStreams caps concurrent host-side session MCP wrapper
// processes an isolated container may spawn over the mux.
var isolatedMuxMaxMCPStreams = 32

// Transport errors may include the failed write's contents.
type isolatedInputError struct {
	written      int64
	sessionEnded bool
}

func (e *isolatedInputError) Error() string {
	return fmt.Sprintf("isolated provider input transfer failed after %d bytes", e.written)
}

type isolatedBridgeConfig struct {
	HomeDir         string
	WorkDir         string
	SessionMountDir string
	MCPSocketDir    string
	ProxyListenAddr string
	// HomeSeedDir, when set, must exist; its tree is copied into HomeDir.
	HomeSeedDir string
}

type isolatedBridgeHandshake struct {
	CredentialRelPath string   `json:"credential_rel_path,omitempty"`
	CredentialBytes   []byte   `json:"credential_bytes,omitempty"`
	SessionSubdir     string   `json:"session_subdir,omitempty"`
	ProviderPath      string   `json:"provider_path"`
	ProviderArgs      []string `json:"provider_args,omitempty"`
	ExtraEnv          []string `json:"extra_env,omitempty"`
	AllowedMCPServers []string `json:"allowed_mcp_servers,omitempty"`
}

type isolatedBridgeAck struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type isolatedMuxStreamHeader struct {
	Kind   string `json:"kind"`
	Server string `json:"server,omitempty"`
}

type isolatedStdioRWC struct {
	io.ReadCloser
	io.WriteCloser
}

func (c *isolatedStdioRWC) Close() error {
	return errors.Join(c.ReadCloser.Close(), c.WriteCloser.Close())
}

func newIsolatedMuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	// The single provider stream stays half-closed for the entire provider run
	// after prompt delivery; disabling yamux's half-close timeout avoids an RST.
	cfg.StreamCloseTimeout = 0
	cfg.LogOutput = io.Discard
	return cfg
}

func isolatedMCPSocketPath(mcpDir, serverName string) string {
	return filepath.Join(mcpDir, sha256Hex([]byte(serverName))[:32]+".sock")
}

func validateIsolatedBridgeHandshake(h isolatedBridgeHandshake) error {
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

// The control stream stages the environment before the provider stream
// carries stdin and stdout. The bridge exits with the provider's exit code.
func runIsolatedBridgeServer(ctx context.Context, cfg isolatedBridgeConfig, transport io.ReadWriteCloser, stderr io.Writer) int {
	signal.Ignore(syscall.SIGPIPE)
	if stderr == nil {
		stderr = io.Discard
	}
	session, err := yamux.Server(transport, newIsolatedMuxConfig())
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

	control, err := acceptStreamWithTimeout(ctx, session, isolatedMuxHandshakeTimeout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "accept isolated control stream: %v\n", err)
		return 1
	}
	_ = control.SetDeadline(time.Now().Add(isolatedMuxHandshakeTimeout))
	var handshake isolatedBridgeHandshake
	err = readBridgeHandshake(control, &handshake)
	if err == nil {
		err = stageBridgeHome(cfg, handshake)
	}
	if err == nil {
		listeners, err = listenBridgeForwarders(fwdCtx, cfg, handshake.AllowedMCPServers, session, &wg)
	}
	ack := isolatedBridgeAck{OK: err == nil}
	if err != nil {
		ack.Error = err.Error()
	}
	ackErr := json.NewEncoder(control).Encode(ack)
	defer func() { _ = control.Close() }()
	if err := errors.Join(err, ackErr); err != nil {
		_, _ = fmt.Fprintf(stderr, "prepare isolated container environment: %v\n", err)
		return 1
	}

	providerStream, err := acceptStreamWithTimeout(ctx, session, isolatedMuxHandshakeTimeout)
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
	cmd.WaitDelay = isolatedStdoutDrainGrace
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

	// A local mux close also looks like EOF to the host, and Docker reports
	// a numeric status even for a killed child. Confirm a clean drain here.
	if child.drain(session.CloseChan(), pgid) && !muxKilled && providerExitedNormally(waitErr) {
		_ = control.SetWriteDeadline(time.Now().Add(isolatedStdoutDrainGrace))
		if _, err := io.WriteString(control, isolatedMuxOutputDrained); err != nil {
			_, _ = fmt.Fprintf(stderr, "confirm isolated provider output drain: %v\n", err)
		}
	}
	_ = session.GoAway()
	return exitCodeFromWaitError(waitErr)
}

func readBridgeHandshake(control io.Reader, h *isolatedBridgeHandshake) error {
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
	return validateIsolatedBridgeHandshake(*h)
}

func stageBridgeHome(cfg isolatedBridgeConfig, handshake isolatedBridgeHandshake) error {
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
func listenBridgeForwarders(ctx context.Context, cfg isolatedBridgeConfig, servers []string, session *yamux.Session, wg *sync.WaitGroup) ([]net.Listener, error) {
	var lc net.ListenConfig
	addr := cmp.Or(cfg.ProxyListenAddr, isolatedProxyListenAddr)
	proxy, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen on loopback CONNECT proxy %s: %w", addr, err)
	}
	listeners := []net.Listener{proxy}
	wg.Go(func() {
		serveBridgeForwarder(ctx, wg, proxy, session, isolatedMuxStreamHeader{Kind: isolatedMuxStreamKindProxy})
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
		sockPath := isolatedMCPSocketPath(cfg.MCPSocketDir, name)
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
			serveBridgeForwarder(ctx, wg, ln, session, isolatedMuxStreamHeader{Kind: isolatedMuxStreamKindMCP, Server: name})
		})
	}
	return listeners, nil
}

func serveBridgeForwarder(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, session *yamux.Session, header isolatedMuxStreamHeader) {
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
	if pgid <= 0 || providerProcessGroupDead(pgid) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	deadline := time.Now().Add(isolatedChildKillGrace)
	for time.Now().Before(deadline) {
		if providerProcessGroupDead(pgid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func exitCodeFromWaitError(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
	}
	return 1
}

// runIsolatedMCPSocketRelay implements container bridge Mode 2: relays stdio
// to a bridge-managed Unix domain socket with half-close propagation.
func runIsolatedMCPSocketRelay(ctx context.Context, socketPath string, stdin io.Reader, stdout, stderr io.Writer) int {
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

// readMuxHeaderLine reads one newline-delimited header line byte-by-byte so no
// trailing payload bytes are buffered ahead of the caller's stream reader.
func readMuxHeaderLine(r io.Reader, maxBytes int) ([]byte, error) {
	buf := make([]byte, 0, 64)
	var one [1]byte
	for len(buf) < maxBytes {
		n, err := r.Read(one[:])
		if n == 1 {
			if one[0] == '\n' {
				return buf, nil
			}
			buf = append(buf, one[0])
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, errors.New("mux stream header exceeded limit")
}

// isolatedMuxHost owns the host-side yamux client session connected to one
// isolated container's stdio, multiplexing the provider stream, CONNECT proxy
// tunnels, and host-side session MCP servers.
type isolatedMuxHost struct {
	session      *yamux.Session
	cancel       context.CancelFunc
	acpStdinRead *os.File
	inputDone    chan struct{}
	control      *yamux.Stream
	wg           sync.WaitGroup
	closeOnce    sync.Once
}

func startIsolatedMuxHost(
	ctx context.Context,
	transport io.ReadWriteCloser,
	launch *isolatedProviderLaunch,
	prompt []byte,
	providerStdoutWrite io.WriteCloser,
	acpStdinRead *os.File,
	onMuxErr func(error),
) (*isolatedMuxHost, error) {
	muxCtx, cancel := context.WithCancel(ctx)
	session, err := yamux.Client(transport, newIsolatedMuxConfig())
	if err != nil {
		cancel()
		_ = transport.Close()
		return nil, fmt.Errorf("start isolated mux client: %w", err)
	}
	host := &isolatedMuxHost{session: session, cancel: cancel, acpStdinRead: acpStdinRead}
	mcpSem := make(chan struct{}, max(1, isolatedMuxMaxMCPStreams))
	host.wg.Go(func() {
		for {
			stream, err := session.AcceptStream()
			if err != nil {
				return
			}
			host.wg.Go(func() { launch.handleContainerStream(muxCtx, stream, mcpSem) })
		}
	})

	if err := host.performHandshake(launch.Handshake); err != nil {
		host.close()
		host.wg.Wait()
		return nil, err
	}

	providerStream, err := session.OpenStream()
	if err != nil {
		host.close()
		host.wg.Wait()
		return nil, fmt.Errorf("open isolated provider stream: %w", err)
	}

	host.inputDone = make(chan struct{})
	host.wg.Go(func() {
		defer close(host.inputDone)
		defer func() { _ = providerStream.Close() }()
		// Copy handles short writes and treats source EOF as a clean half-close.
		var input io.Reader = bytes.NewReader(prompt)
		if acpStdinRead != nil {
			// Release a pending RPC writer if the stream fails mid-request.
			defer func() { _ = acpStdinRead.Close() }()
			input = acpStdinRead
		}
		n, err := io.Copy(providerStream, input)
		if err == nil || muxCtx.Err() != nil || onMuxErr == nil {
			return
		}
		// Yamux may surface the transport's broken pipe before reporting
		// session shutdown. In either case the peer has stopped reading.
		onMuxErr(&isolatedInputError{
			written: n,
			sessionEnded: errors.Is(err, yamux.ErrStreamClosed) || errors.Is(err, yamux.ErrSessionShutdown) ||
				errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrClosedPipe),
		})
	})

	host.wg.Go(func() {
		defer func() { _ = providerStdoutWrite.Close() }()
		_, copyErr := io.Copy(providerStdoutWrite, providerStream)
		if copyErr != nil && !errors.Is(copyErr, io.EOF) && muxCtx.Err() == nil && onMuxErr != nil {
			onMuxErr(fmt.Errorf("isolated provider stream closed unexpectedly: %w", copyErr))
		}
	})

	return host, nil
}

func (h *isolatedMuxHost) performHandshake(handshake isolatedBridgeHandshake) error {
	control, err := h.session.OpenStream()
	if err != nil {
		return fmt.Errorf("open isolated control stream: %w", err)
	}
	_ = control.SetDeadline(time.Now().Add(isolatedMuxHandshakeTimeout))
	if err := json.NewEncoder(control).Encode(handshake); err != nil {
		_ = control.Close()
		return fmt.Errorf("write isolated control handshake: %w", err)
	}
	// Half-close write side so the bridge's io.ReadAll completes while keeping
	// the read side open for the bridge's acknowledgement.
	if err := control.Close(); err != nil {
		return fmt.Errorf("half-close isolated control stream: %w", err)
	}
	rawAck, err := readMuxHeaderLine(control, isolatedMuxMaxAckBytes)
	if err != nil {
		return fmt.Errorf("read isolated control handshake ack: %w", err)
	}
	var ack isolatedBridgeAck
	if err := json.Unmarshal(rawAck, &ack); err != nil {
		return fmt.Errorf("decode isolated control handshake ack: %w", err)
	}
	if !ack.OK {
		reason := strings.TrimSpace(ack.Error)
		if reason == "" {
			reason = "unknown container setup failure"
		}
		return fmt.Errorf("isolated container bridge setup failed: %s", reason)
	}
	h.control = control
	return nil
}

func (launch *isolatedProviderLaunch) handleContainerStream(ctx context.Context, stream *yamux.Stream, mcpSem chan struct{}) {
	defer func() { _ = stream.Close() }()
	_ = stream.SetReadDeadline(time.Now().Add(isolatedMuxHeaderTimeout))
	line, err := readMuxHeaderLine(stream, isolatedMuxMaxHeaderBytes)
	var hdr isolatedMuxStreamHeader
	if err != nil || json.Unmarshal(line, &hdr) != nil {
		return
	}
	_ = stream.SetReadDeadline(time.Time{})
	switch hdr.Kind {
	case isolatedMuxStreamKindProxy:
		launch.Proxy.ServeConn(ctx, stream)
	case isolatedMuxStreamKindMCP:
		if launch.StagedMCP.Executable != "" && slices.Contains(launch.Handshake.AllowedMCPServers, hdr.Server) {
			select {
			case mcpSem <- struct{}{}:
				defer func() { <-mcpSem }()
				handleMCPStream(ctx, stream, hdr.Server, launch)
			default:
			}
		}
	}
}

func (launch *isolatedProviderLaunch) mcpCommand(serverName string) *exec.Cmd {
	args := sessionMCPWrapperArgsWithSpec(launch.RunDir, serverName, launch.StagedMCP.SpecPath, launch.StagedMCP.Digest, launch.VerifyMCPHandshake)
	cmd := exec.CommandContext(context.Background(), launch.StagedMCP.Executable, args...) // #nosec G204 -- Agent Layer session MCP wrapper executable.
	cmd.Env = launch.HostMCPEnv
	return cmd
}

func handleMCPStream(ctx context.Context, stream *yamux.Stream, serverName string, launch *isolatedProviderLaunch) {
	cmd := launch.mcpCommand(serverName)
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
	case <-time.After(isolatedStdoutDrainGrace):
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

// finish runs after the provider exits and the RPC writer has closed. Unblock
// pending writes and join input reporting before cancelling the remaining work.
// An explicit stop still calls close directly to cancel blocked reads and writes.
func (h *isolatedMuxHost) finish() bool {
	if h == nil {
		return true
	}
	// Missing confirmation rules out a fresh retry, including after a
	// transport failure that truncated the provider's final records.
	_ = h.control.SetReadDeadline(time.Now().Add(isolatedStdoutDrainGrace))
	var receipt [len(isolatedMuxOutputDrained)]byte
	_, err := io.ReadFull(h.control, receipt[:])
	_ = h.session.Close()
	<-h.inputDone
	h.close()
	return err == nil && string(receipt[:]) == isolatedMuxOutputDrained
}

func (h *isolatedMuxHost) close() {
	if h == nil {
		return
	}
	h.closeOnce.Do(func() {
		h.cancel()
		if h.acpStdinRead != nil {
			_ = h.acpStdinRead.Close()
		}
		_ = h.session.Close()
	})
}

package agentdispatch

import (
	"bytes"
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
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"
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
	isolatedProxyListenAddr       = "127.0.0.1:3128"

	isolatedMuxHandshakeTimeout  = 30 * time.Second
	isolatedMuxHeaderTimeout     = 5 * time.Second
	isolatedMuxMaxHandshakeBytes = 1 << 20 // 1 MiB
	isolatedMuxMaxAckBytes       = 4096
	isolatedMuxMaxHeaderBytes    = 512
	isolatedMuxStreamKindProxy   = "proxy"
	isolatedMuxStreamKindMCP     = "mcp"
	isolatedChildKillGrace       = 500 * time.Millisecond
	isolatedStdoutDrainGrace     = 2 * time.Second
)

// isolatedMCPDrainGrace bounds post-exit stdout draining for host-side MCP
// relays (overridable in tests).
var isolatedMCPDrainGrace = isolatedStdoutDrainGrace

type isolatedBridgeConfig struct {
	HomeDir         string
	WorkDir         string
	SessionMountDir string
	MCPSocketDir    string
	ProxyListenAddr string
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
	r         io.ReadCloser
	w         io.WriteCloser
	closeOnce sync.Once
	closeErr  error
}

func (c *isolatedStdioRWC) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *isolatedStdioRWC) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *isolatedStdioRWC) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = errors.Join(c.r.Close(), c.w.Close())
	})
	return c.closeErr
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
	if strings.TrimSpace(h.ProviderPath) == "" || !filepath.IsAbs(h.ProviderPath) {
		return errors.New("provider_path must be an absolute path")
	}
	if h.SessionSubdir != "" && !fs.ValidPath(h.SessionSubdir) {
		return fmt.Errorf("invalid session_subdir %q", h.SessionSubdir)
	}
	if h.CredentialRelPath != "" {
		if !fs.ValidPath(h.CredentialRelPath) {
			return fmt.Errorf("invalid credential_rel_path %q", h.CredentialRelPath)
		}
		if h.SessionSubdir != "" {
			cleanCred := path.Clean(h.CredentialRelPath)
			cleanSub := path.Clean(h.SessionSubdir)
			if cleanCred == cleanSub || strings.HasPrefix(cleanCred, cleanSub+"/") {
				return errors.New("credential_rel_path must not reside under session_subdir")
			}
		}
	}
	return nil
}

// runIsolatedBridgeServer implements container bridge Mode 1: accepts one
// handshake control stream, stages ephemeral credentials and optional session
// symlink, serves loopback CONNECT proxy and MCP Unix socket forwarders,
// accepts one full-duplex provider stream with half-close, kills the child
// process group on mux close or cancellation, and returns the provider's real
// exit code.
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
	defer func() { _ = session.Close() }()

	control, err := acceptStreamWithTimeout(ctx, session, isolatedMuxHandshakeTimeout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "accept isolated control stream: %v\n", err)
		return 1
	}
	_ = control.SetDeadline(time.Now().Add(isolatedMuxHandshakeTimeout))
	rawHandshake, err := io.ReadAll(io.LimitReader(control, isolatedMuxMaxHandshakeBytes+1))
	if err != nil || len(rawHandshake) > isolatedMuxMaxHandshakeBytes {
		writeBridgeAck(control, false, "invalid or oversized control handshake")
		_ = control.Close()
		_, _ = fmt.Fprintf(stderr, "read isolated control handshake: %v\n", err)
		return 1
	}
	var handshake isolatedBridgeHandshake
	dec := json.NewDecoder(bytes.NewReader(rawHandshake))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&handshake); err != nil {
		writeBridgeAck(control, false, "decode control handshake: "+err.Error())
		_ = control.Close()
		_, _ = fmt.Fprintf(stderr, "decode isolated control handshake: %v\n", err)
		return 1
	}
	if err := validateIsolatedBridgeHandshake(handshake); err != nil {
		writeBridgeAck(control, false, err.Error())
		_ = control.Close()
		_, _ = fmt.Fprintf(stderr, "validate isolated control handshake: %v\n", err)
		return 1
	}

	listeners, proxyAddr, listenerWG, setupErr := setupIsolatedBridgeEnvironment(cfg, handshake, session)
	closeListeners := func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}
	defer func() {
		closeListeners()
		_ = session.Close()
		listenerWG.Wait()
	}()
	if setupErr != nil {
		writeBridgeAck(control, false, setupErr.Error())
		_ = control.Close()
		_, _ = fmt.Fprintf(stderr, "prepare isolated container environment: %v\n", setupErr)
		return 1
	}
	writeBridgeAck(control, true, "")
	_ = control.Close()

	providerStream, err := acceptStreamWithTimeout(ctx, session, isolatedMuxHandshakeTimeout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "accept isolated provider stream: %v\n", err)
		return 1
	}

	cmd := exec.CommandContext(context.Background(), handshake.ProviderPath, handshake.ProviderArgs...) // #nosec G204 -- trusted host handshake inside isolated container.
	cmd.Dir = cfg.WorkDir
	cmd.Env = buildIsolatedProviderEnv(cfg.HomeDir, "http://"+proxyAddr, handshake.ExtraEnv)
	if stderr != io.Discard {
		cmd.Stderr = stderr
	}
	cmd.WaitDelay = isolatedStdoutDrainGrace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	childStdin, err := cmd.StdinPipe()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "open isolated provider stdin: %v\n", err)
		return 1
	}
	childStdoutR, childStdoutW, err := os.Pipe()
	if err != nil {
		_ = childStdin.Close()
		_, _ = fmt.Fprintf(stderr, "open isolated provider stdout: %v\n", err)
		return 1
	}
	cmd.Stdout = childStdoutW
	if err := cmd.Start(); err != nil {
		_ = childStdin.Close()
		_ = childStdoutR.Close()
		_ = childStdoutW.Close()
		_, _ = fmt.Fprintf(stderr, "start isolated provider %s: %v\n", handshake.ProviderPath, err)
		return 1
	}
	_ = childStdoutW.Close()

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

	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		_, _ = io.Copy(childStdin, providerStream)
		_ = childStdin.Close()
	}()
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		_, _ = io.Copy(providerStream, childStdoutR)
		_ = childStdoutR.Close()
		_ = providerStream.Close()
	}()

	waitErr := cmd.Wait()
	close(childDone)
	<-watchdogDone
	if muxKilled && !providerProcessGroupDead(pgid) {
		ensureIsolatedGroupDead(pgid)
	}

	select {
	case <-stdoutDone:
	case <-session.CloseChan():
		_ = childStdoutR.Close()
		<-stdoutDone
	case <-time.After(isolatedStdoutDrainGrace):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_ = childStdoutR.Close()
		<-stdoutDone
	}

	closeListeners()
	_ = session.GoAway()
	_ = session.Close()
	<-stdinDone
	listenerWG.Wait()
	return exitCodeFromWaitError(waitErr)
}

func setupIsolatedBridgeEnvironment(cfg isolatedBridgeConfig, handshake isolatedBridgeHandshake, session *yamux.Session) ([]net.Listener, string, *sync.WaitGroup, error) {
	var wg sync.WaitGroup
	if handshake.SessionSubdir != "" {
		linkPath := filepath.Join(cfg.HomeDir, filepath.FromSlash(handshake.SessionSubdir))
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
			return nil, "", &wg, fmt.Errorf("create session symlink parent: %w", err)
		}
		if err := os.RemoveAll(linkPath); err != nil {
			return nil, "", &wg, fmt.Errorf("prepare session symlink target: %w", err)
		}
		if err := os.Symlink(cfg.SessionMountDir, linkPath); err != nil {
			return nil, "", &wg, fmt.Errorf("create session symlink: %w", err)
		}
	}
	if handshake.CredentialRelPath != "" {
		credPath := filepath.Join(cfg.HomeDir, filepath.FromSlash(handshake.CredentialRelPath))
		if err := os.MkdirAll(filepath.Dir(credPath), 0o700); err != nil {
			return nil, "", &wg, fmt.Errorf("create credential parent directory: %w", err)
		}
		if err := os.WriteFile(credPath, handshake.CredentialBytes, 0o600); err != nil {
			return nil, "", &wg, fmt.Errorf("write ephemeral credential: %w", err)
		}
	}

	var listeners []net.Listener
	closeAll := func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}

	proxyAddr := cfg.ProxyListenAddr
	if proxyAddr == "" {
		proxyAddr = isolatedProxyListenAddr
	}
	var lc net.ListenConfig
	proxyLn, err := lc.Listen(context.Background(), "tcp", proxyAddr)
	if err != nil {
		return nil, "", &wg, fmt.Errorf("listen on loopback CONNECT proxy %s: %w", proxyAddr, err)
	}
	listeners = append(listeners, proxyLn)
	wg.Add(1)
	go func() {
		defer wg.Done()
		serveBridgeForwarder(&wg, proxyLn, session, isolatedMuxStreamHeader{Kind: isolatedMuxStreamKindProxy})
	}()

	if len(handshake.AllowedMCPServers) > 0 {
		if err := os.MkdirAll(cfg.MCPSocketDir, 0o700); err != nil {
			closeAll()
			return nil, "", &wg, fmt.Errorf("create isolated MCP socket directory: %w", err)
		}
		seen := make(map[string]struct{}, len(handshake.AllowedMCPServers))
		for _, name := range handshake.AllowedMCPServers {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			sockPath := isolatedMCPSocketPath(cfg.MCPSocketDir, name)
			_ = os.Remove(sockPath)
			unixLn, listenErr := lc.Listen(context.Background(), "unix", sockPath)
			if listenErr != nil {
				closeAll()
				return nil, "", &wg, fmt.Errorf("listen on isolated MCP socket for %q: %w", name, listenErr)
			}
			if chmodErr := os.Chmod(sockPath, 0o600); chmodErr != nil {
				_ = unixLn.Close()
				closeAll()
				return nil, "", &wg, fmt.Errorf("chmod isolated MCP socket for %q: %w", name, chmodErr)
			}
			listeners = append(listeners, unixLn)
			wg.Add(1)
			go func(ln net.Listener, serverName string) {
				defer wg.Done()
				serveBridgeForwarder(&wg, ln, session, isolatedMuxStreamHeader{Kind: isolatedMuxStreamKindMCP, Server: serverName})
			}(unixLn, name)
		}
	}
	return listeners, proxyLn.Addr().String(), &wg, nil
}

func serveBridgeForwarder(wg *sync.WaitGroup, ln net.Listener, session *yamux.Session, header isolatedMuxStreamHeader) {
	headerBytes, err := json.Marshal(header)
	if err != nil {
		return
	}
	headerBytes = append(headerBytes, '\n')
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		wg.Add(1)
		go func(local net.Conn) {
			defer wg.Done()
			defer func() { _ = local.Close() }()
			stream, openErr := session.OpenStream()
			if openErr != nil {
				return
			}
			defer func() { _ = stream.Close() }()
			if _, writeErr := stream.Write(headerBytes); writeErr != nil {
				return
			}
			relayConnsWithIdleTimeout(local, stream, 0)
		}(conn)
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
		halfCloseWrite(conn)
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

func writeBridgeAck(w io.Writer, ok bool, errMsg string) {
	data, err := json.Marshal(isolatedBridgeAck{OK: ok, Error: errMsg})
	if err != nil {
		return
	}
	_, _ = w.Write(append(data, '\n'))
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
	acpStdinRead io.Closer
	wg           sync.WaitGroup
	closeOnce    sync.Once
}

func startIsolatedMuxHost(
	ctx context.Context,
	muxRead io.ReadCloser,
	muxWrite io.WriteCloser,
	launch *isolatedProviderLaunch,
	prompt []byte,
	useACP bool,
	providerStdoutWrite io.WriteCloser,
	acpStdinRead io.ReadCloser,
	onMuxErr func(error),
) (*isolatedMuxHost, error) {
	muxCtx, cancel := context.WithCancel(ctx)
	session, err := yamux.Client(&isolatedStdioRWC{r: muxRead, w: muxWrite}, newIsolatedMuxConfig())
	if err != nil {
		cancel()
		_ = muxRead.Close()
		_ = muxWrite.Close()
		return nil, fmt.Errorf("start isolated mux client: %w", err)
	}
	host := &isolatedMuxHost{session: session, cancel: cancel, acpStdinRead: acpStdinRead}
	proxy := launch.Proxy
	if proxy == nil {
		proxy = newIsolatedConnectProxy(launch.AllowedHost)
	}
	allowedMCP := make(map[string]struct{}, len(launch.Handshake.AllowedMCPServers))
	for _, name := range launch.Handshake.AllowedMCPServers {
		allowedMCP[name] = struct{}{}
	}

	host.wg.Add(1)
	go func() {
		defer host.wg.Done()
		for {
			stream, acceptErr := session.AcceptStream()
			if acceptErr != nil {
				return
			}
			host.wg.Add(1)
			go func(s *yamux.Stream) {
				defer host.wg.Done()
				host.handleContainerStream(muxCtx, s, proxy, allowedMCP, launch)
			}(stream)
		}
	}()

	if err := host.performHandshake(launch.Handshake); err != nil {
		host.close()
		host.wait()
		return nil, err
	}

	providerStream, err := session.OpenStream()
	if err != nil {
		host.close()
		host.wait()
		return nil, fmt.Errorf("open isolated provider stream: %w", err)
	}

	host.wg.Add(1)
	go func() {
		defer host.wg.Done()
		if useACP {
			if acpStdinRead != nil {
				_, _ = io.Copy(providerStream, acpStdinRead)
			}
		} else if len(prompt) > 0 {
			_, _ = providerStream.Write(prompt)
		}
		_ = providerStream.Close()
	}()

	host.wg.Add(1)
	go func() {
		defer host.wg.Done()
		defer func() { _ = providerStdoutWrite.Close() }()
		_, copyErr := io.Copy(providerStdoutWrite, providerStream)
		if copyErr != nil && !errors.Is(copyErr, io.EOF) && muxCtx.Err() == nil && onMuxErr != nil {
			onMuxErr(fmt.Errorf("isolated provider stream closed unexpectedly: %w", copyErr))
		}
	}()

	return host, nil
}

func (h *isolatedMuxHost) performHandshake(handshake isolatedBridgeHandshake) error {
	control, err := h.session.OpenStream()
	if err != nil {
		return fmt.Errorf("open isolated control stream: %w", err)
	}
	_ = control.SetDeadline(time.Now().Add(isolatedMuxHandshakeTimeout))
	payload, err := json.Marshal(handshake)
	if err != nil {
		_ = control.Close()
		return fmt.Errorf("encode isolated control handshake: %w", err)
	}
	if _, err := control.Write(append(payload, '\n')); err != nil {
		_ = control.Close()
		return fmt.Errorf("write isolated control handshake: %w", err)
	}
	// Half-close write side so the bridge's io.ReadAll completes while keeping
	// the read side open for the bridge's acknowledgement.
	if err := control.Close(); err != nil {
		return fmt.Errorf("half-close isolated control stream: %w", err)
	}
	rawAck, err := io.ReadAll(io.LimitReader(control, isolatedMuxMaxAckBytes+1))
	if err != nil {
		return fmt.Errorf("read isolated control handshake ack: %w", err)
	}
	if len(rawAck) == 0 || len(rawAck) > isolatedMuxMaxAckBytes {
		return errors.New("isolated control handshake ack was empty or oversized")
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
	return nil
}

func (h *isolatedMuxHost) handleContainerStream(
	ctx context.Context,
	stream *yamux.Stream,
	proxy *isolatedConnectProxy,
	allowedMCP map[string]struct{},
	launch *isolatedProviderLaunch,
) {
	_ = stream.SetReadDeadline(time.Now().Add(isolatedMuxHeaderTimeout))
	line, err := readMuxHeaderLine(stream, isolatedMuxMaxHeaderBytes)
	if err != nil {
		_ = stream.Close()
		return
	}
	_ = stream.SetReadDeadline(time.Time{})

	var hdr isolatedMuxStreamHeader
	if err := json.Unmarshal(line, &hdr); err != nil {
		_ = stream.Close()
		return
	}
	switch hdr.Kind {
	case isolatedMuxStreamKindProxy:
		proxy.handleConn(ctx, stream)
	case isolatedMuxStreamKindMCP:
		if _, ok := allowedMCP[hdr.Server]; !ok || launch.StagedMCP.Executable == "" {
			_ = stream.Close()
			return
		}
		h.handleMCPStream(ctx, stream, hdr.Server, launch)
	default:
		_ = stream.Close()
	}
}

func (h *isolatedMuxHost) handleMCPStream(ctx context.Context, stream *yamux.Stream, serverName string, launch *isolatedProviderLaunch) {
	defer func() { _ = stream.Close() }()
	args := sessionMCPWrapperArgsWithSpec(launch.RunDir, serverName, launch.StagedMCP.SpecPath, launch.StagedMCP.Digest, launch.VerifyMCPHandshake)
	cmd := exec.CommandContext(context.Background(), launch.StagedMCP.Executable, args...) // #nosec G204 -- Agent Layer session MCP wrapper executable.
	cmd.Env = launch.HostMCPEnv
	// Leave cmd.Stderr nil so os/exec attaches os.DevNull directly without a
	// stderr pipe copy goroutine that could block cmd.Wait on inherited fds.
	cmd.WaitDelay = isolatedMCPDrainGrace
	mcpStdin, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	mcpStdoutR, mcpStdoutW, err := os.Pipe()
	if err != nil {
		_ = mcpStdin.Close()
		return
	}
	cmd.Stdout = mcpStdoutW
	if err := cmd.Start(); err != nil {
		_ = mcpStdin.Close()
		_ = mcpStdoutR.Close()
		_ = mcpStdoutW.Close()
		return
	}
	_ = mcpStdoutW.Close()

	stopCancel := context.AfterFunc(ctx, func() {
		_ = stream.SetDeadline(time.Now())
		_ = stream.Close()
		_ = mcpStdin.Close()
	})
	defer stopCancel()

	var stdinWG sync.WaitGroup
	stdinWG.Add(1)
	go func() {
		defer stdinWG.Done()
		_, _ = io.Copy(mcpStdin, stream)
		_ = mcpStdin.Close()
	}()
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		_, _ = io.Copy(stream, mcpStdoutR)
		_ = mcpStdoutR.Close()
		halfCloseWrite(stream)
	}()

	_ = cmd.Wait()
	drainTimer := time.NewTimer(isolatedMCPDrainGrace)
	select {
	case <-stdoutDone:
	case <-ctx.Done():
		_ = stream.SetWriteDeadline(time.Now())
		_ = mcpStdoutR.Close()
		<-stdoutDone
	case <-drainTimer.C:
		_ = stream.SetWriteDeadline(time.Now())
		_ = mcpStdoutR.Close()
		<-stdoutDone
	}
	drainTimer.Stop()
	_ = mcpStdin.Close()
	_ = stream.SetReadDeadline(time.Now())
	_ = stream.Close()
	stdinWG.Wait()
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

func (h *isolatedMuxHost) wait() {
	if h == nil {
		return
	}
	h.wg.Wait()
}

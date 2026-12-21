//go:build linux

package agentdispatch

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/quota"
)

const (
	isolatedProbeTimeout  = 5 * time.Second
	isolatedSandboxSocket = isolatedSandboxRunDir + "/proxy.sock"
	// The sandbox has its own network namespace, so a fixed loopback port is free.
	isolatedSandboxProxyAddr = "127.0.0.1:3128"
	// A selected login must stay valid at least this long unless the caller says otherwise.
	isolatedDefaultMinRemaining = 2 * time.Minute
	// Conservative Unix socket path ceiling across Unix kernels (Linux sun_path is 108 bytes).
	isolatedMaxSocketPathLen  = 104
	isolatedBridgeFlagNoProxy = "--no-proxy"
)

// isolatedProviderHost is the one first-party inference hostname each supported
// subscription provider may reach on port 443. OAuth token-refresh endpoints
// are excluded so the sandbox cannot spend or rotate host refresh grants.
var isolatedProviderHost = map[string]string{
	AgentClaude:      "api.anthropic.com",
	AgentCodex:       "chatgpt.com",
	AgentAntigravity: "daily-cloudcode-pa.googleapis.com",
	AgentGrok:        "cli-chat-proxy.grok.com",
	AgentMuse:        "api.meta.ai",
}

var isolatedBoundSystemDirs = []string{
	"/usr/bin", "/usr/lib", "/usr/lib64", "/usr/libexec", "/bin", "/lib", "/lib64",
}

// probeIsolatedSandbox reports whether Bubblewrap is installed and allowed to
// create unprivileged sandboxes on this host.
func probeIsolatedSandbox(ctx context.Context, lookPath func(string) (string, error)) CapabilityOption {
	bwrap, err := lookPath("bwrap")
	if err != nil {
		return CapabilityOption{Reason: fmt.Sprintf("Bubblewrap (`bwrap`) is unavailable: %v", err)}
	}
	ctx, cancel := context.WithTimeout(ctx, isolatedProbeTimeout)
	defer cancel()
	// #nosec G204 -- bwrap path came from PATH lookup; fixed non-interactive probe arguments.
	cmd := exec.CommandContext(ctx, bwrap, "--unshare-all", "--ro-bind", "/", "/", "/bin/sh", "-c", "true")
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		return CapabilityOption{Reason: fmt.Sprintf("Bubblewrap (`bwrap`) probe failed: %v: %.200s", err, strings.Join(strings.Fields(string(out)), " "))}
	}
	return CapabilityOption{Supported: true}
}

// validateIsolatedTargetLayout fails before launch when the provider binary
// layout cannot be isolated inside Bubblewrap.
func validateIsolatedTargetLayout(agent, targetPath string) error {
	if _, _, err := resolveIsolatedTarget(agent, targetPath, isInBoundSystemDir); err != nil {
		return exitError(ExitUnavailable, err.Error())
	}
	return nil
}

// runIsolatedLaunch runs the target CLI in the sandbox until it exits or ctx is
// cancelled, then reaps its process group, proxy, and disposable directories.
func runIsolatedLaunch(ctx context.Context, spec isolatedLaunchSpec) error {
	cmd, cleanup, err := prepareIsolatedLaunch(ctx, spec)
	if err != nil {
		return err
	}
	return errors.Join(ownedprocess.Run(ctx, cmd), cleanup())
}

// prepareIsolatedLaunch selects the host subscription login for spec.Login and
// returns an unstarted Bubblewrap command that runs the target CLI with an
// ephemeral or per-conversation home, an empty workspace, that login's
// projected credential mounted read-only from a memory-only descriptor, and
// without the host project, secrets, inherited environment, or any network
// access except CONNECT tunnels to the provider's host on port 443. The caller
// starts the command in a process group it owns and calls cleanup after that
// group is dead; cleanup releases its resources once. Every failure is an
// error: the target never runs on the host.
func prepareIsolatedLaunch(ctx context.Context, spec isolatedLaunchSpec) (cmd *exec.Cmd, cleanup func() error, err error) {
	host, ok := isolatedProviderHost[spec.Login.Agent]
	if !ok {
		return nil, nil, fmt.Errorf("isolated dispatch does not support agent %q", spec.Login.Agent)
	}
	env := []string{"PATH=/usr/bin:/bin", "TMPDIR=/tmp", "HOME=" + isolatedSandboxHome}
	if !spec.Offline {
		proxyURL := "http://" + isolatedSandboxProxyAddr
		env = append(env, "HTTPS_PROXY="+proxyURL, "https_proxy="+proxyURL, "HTTP_PROXY="+proxyURL, "http_proxy="+proxyURL)
	}
	env = append(env, spec.Env...)

	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, nil, fmt.Errorf("isolated dispatch requires Bubblewrap (bwrap): %w", err)
	}
	bridge, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve isolated dispatch bridge executable: %w", err)
	}
	sandboxTarget, hostBind, err := resolveIsolatedTarget(spec.Login.Agent, spec.Path, isInBoundSystemDir)
	if err != nil {
		return nil, nil, err
	}

	// Every acquired resource is released once, in reverse order.
	var releases []func() error
	release := sync.OnceValue(func() error {
		var errs []error
		for _, fn := range slices.Backward(releases) {
			errs = append(errs, fn())
		}
		return errors.Join(errs...)
	})
	defer func() {
		if err != nil {
			err = errors.Join(err, release())
		}
	}()

	var credFiles []*os.File
	var credPath string
	if !spec.Offline {
		login := spec.Login
		if login.MinRemaining == 0 {
			login.MinRemaining = isolatedDefaultMinRemaining
		}
		cred, err := quota.SelectIsolatedCredential(ctx, login)
		if err != nil {
			return nil, nil, err
		}
		credFile, err := newIsolatedMemoryFile(cred.Bytes())
		if err != nil {
			return nil, nil, err
		}
		releases = append(releases, credFile.Close)
		credFiles, credPath = []*os.File{credFile}, isolatedSandboxHome+"/"+cred.RelativePath
	}
	root, socket, err := createIsolatedRuntimeDir()
	if err != nil {
		return nil, nil, err
	}
	releases = append(releases, func() error { return os.RemoveAll(root) })
	etcArgs, err := writeIsolatedEtcFiles(root)
	if err != nil {
		return nil, nil, err
	}

	args := []string{"--unshare-all", "--die-with-parent", "--new-session"}
	for _, path := range append(append([]string(nil), isolatedBoundSystemDirs...),
		"/usr/share/ca-certificates", "/usr/share/pki", "/usr/share/zoneinfo",
		"/etc/ssl/certs", "/etc/ca-certificates", "/etc/pki/tls/certs", "/etc/pki/ca-trust", "/etc/ld.so.cache",
	) {
		args = append(args, "--ro-bind-try", path, path)
	}
	args = append(args, etcArgs...)
	if hostBind != "" {
		args = append(args, "--ro-bind", hostBind, sandboxTarget)
	}
	args = append(args,
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp",
		"--ro-bind", bridge, isolatedSandboxBridge)
	bridgeArgs := []string{isolatedSandboxBridge, IsolatedBridgeCommand}
	if spec.Offline {
		bridgeArgs = append(bridgeArgs, isolatedBridgeFlagNoProxy)
	} else {
		stopProxy, err := startIsolatedConnectProxy(socket, map[string]bool{host: true}, spec.dialContext)
		if err != nil {
			return nil, nil, fmt.Errorf("create isolated dispatch sandbox: %w", err)
		}
		releases = append(releases, stopProxy)
		args = append(args, "--ro-bind", socket, isolatedSandboxSocket)
	}
	for i, mcpBridge := range spec.MCPBridges {
		if err := validateSessionMCPServerName(mcpBridge.ServerName); err != nil {
			return nil, nil, err
		}
		hostSocket := filepath.Join(root, fmt.Sprintf("m%d.sock", i))
		if len(hostSocket) >= isolatedMaxSocketPathLen {
			return nil, nil, fmt.Errorf("isolated MCP bridge socket path %q exceeds Unix socket limit", hostSocket)
		}
		stopBridge, err := startIsolatedMCPBridge(hostSocket, mcpBridge)
		if err != nil {
			return nil, nil, err
		}
		releases = append(releases, stopBridge)
		args = append(args, "--ro-bind", hostSocket, isolatedSandboxMCPSocketPath(mcpBridge.ServerName))
	}
	if spec.PersistHomeDir == "" {
		args = append(args, "--perms", "0700", "--tmpfs", isolatedSandboxHome)
	} else {
		if err := ensureOwnedPrivateDir(spec.PersistHomeDir); err != nil {
			return nil, nil, fmt.Errorf("verify isolated conversation home: %w", err)
		}
		for _, mount := range append([]isolatedMount{{SandboxPath: credPath}}, spec.Mounts...) {
			if err := ensureIsolatedMountSafeInHome(spec.PersistHomeDir, mount.SandboxPath); err != nil {
				return nil, nil, err
			}
		}
		args = append(args, "--bind", spec.PersistHomeDir, isolatedSandboxHome)
	}
	args = append(args, "--perms", "0700", "--tmpfs", isolatedSandboxWorkspace)
	for _, mount := range spec.Mounts {
		args = append(args, "--ro-bind", mount.HostPath, mount.SandboxPath)
	}
	if credPath != "" {
		// ExtraFiles[0] is the child's descriptor 3; Bubblewrap copies the
		// credential from it into a read-only file in the home.
		args = append(args, "--perms", "0600", "--ro-bind-data", "3", credPath)
	}
	args = append(append(args, "--chdir", isolatedSandboxWorkspace, "--"), bridgeArgs...)
	args = append(args, sandboxTarget)
	// #nosec G204 -- bwrap comes from PATH; the dispatch worker supplies the trusted target and arguments.
	cmd = exec.CommandContext(context.Background(), bwrap, append(args, spec.Args...)...)
	cmd.Env = env
	cmd.ExtraFiles = credFiles
	cmd.Stdin, cmd.Stdout, cmd.Stderr = spec.Stdin, spec.Stdout, spec.Stderr
	return cmd, release, nil
}

// ensureIsolatedMountSafeInHome rejects a symlink on any existing component
// of a mount target inside a persisted conversation home, so an earlier turn
// cannot redirect a later turn's read-only mount.
func ensureIsolatedMountSafeInHome(persistHome, sandboxPath string) error {
	rel, ok := strings.CutPrefix(filepath.Clean(sandboxPath), isolatedSandboxHome+"/")
	if !ok {
		return nil
	}
	cur := persistHome
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect isolated home mount path %q: %w", sandboxPath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("isolated conversation home contains symlink at protected mount path %q", sandboxPath)
		}
	}
	return nil
}

func isInBoundSystemDir(path string) bool {
	clean := filepath.Clean(path)
	for _, dir := range isolatedBoundSystemDirs {
		if clean == dir || strings.HasPrefix(clean, dir+"/") {
			return true
		}
	}
	return false
}

func isBoundSystemResolved(path string, isSystemPath func(string) bool) bool {
	if !filepath.IsAbs(path) || !isSystemPath(path) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && isSystemPath(resolved)
}

func isExecutableRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func resolveIsolatedTarget(agent, specPath string, isSystemPath func(string) bool) (sandboxTarget, hostBind string, err error) {
	rawTarget, err := exec.LookPath(specPath)
	if err == nil && !filepath.IsAbs(rawTarget) {
		err = errors.New("path must be absolute or a bare executable name")
	}
	var resolvedTarget string
	if err == nil {
		resolvedTarget, err = filepath.EvalSymlinks(rawTarget)
	}
	if err == nil && !isExecutableRegularFile(resolvedTarget) {
		err = errors.New("target is not an executable regular file")
	}
	if err != nil {
		return "", "", fmt.Errorf("resolve isolated dispatch target executable %q: %w", specPath, err)
	}

	launcherResolved := false
	switch agent {
	case AgentMuse:
		if native, ok := resolveMuseLauncherTarget(resolvedTarget); ok {
			resolvedTarget = native
			launcherResolved = true
		}
	case AgentCodex:
		if native, ok := resolveCodexLauncherTarget(resolvedTarget); ok {
			resolvedTarget = native
			launcherResolved = true
		}
	}

	isELF, err := validateIsolatedTargetBinary(specPath, resolvedTarget, isSystemPath)
	if err != nil {
		return "", "", err
	}

	if !launcherResolved && isSystemPath(rawTarget) && isSystemPath(resolvedTarget) {
		return rawTarget, "", nil
	}
	if !isELF && !launcherResolved && rawTarget != resolvedTarget {
		rawDir, dirErr := filepath.EvalSymlinks(filepath.Dir(rawTarget))
		if dirErr != nil || rawDir != filepath.Dir(resolvedTarget) {
			return "", "", fmt.Errorf("isolated dispatch target %q is a symlinked script (%s) outside bound system directories", specPath, resolvedTarget)
		}
	}
	if isSystemPath(resolvedTarget) {
		return resolvedTarget, "", nil
	}
	return isolatedSandboxRunDir + "/bin/" + filepath.Base(specPath), resolvedTarget, nil
}

// resolveCodexLauncherTarget resolves npm-installed `@openai/codex`'s Node.js
// launcher (`bin/codex.js`) directly to its packaged native Linux musl ELF
// binary so neither Node nor unrelated package files need to enter the sandbox.
func resolveCodexLauncherTarget(launcherPath string) (string, bool) {
	if head, err := readBoundedPrefix(launcherPath, 2); err != nil || string(head) != "#!" {
		return "", false
	}
	var triple, platformPkg string
	switch runtime.GOARCH {
	case "amd64":
		triple, platformPkg = "x86_64-unknown-linux-musl", "codex-linux-x64"
	case "arm64":
		triple, platformPkg = "aarch64-unknown-linux-musl", "codex-linux-arm64"
	default:
		return "", false
	}
	pkgRoot := filepath.Dir(filepath.Dir(launcherPath))
	vendorDirs := []string{
		filepath.Join(pkgRoot, "node_modules", "@openai", platformPkg, "vendor", triple),
		filepath.Join(filepath.Dir(pkgRoot), platformPkg, "vendor", triple),
		filepath.Join(pkgRoot, "vendor", triple),
	}
	for _, vendorDir := range vendorDirs {
		for _, rel := range []string{filepath.Join("codex", "codex"), filepath.Join("bin", "codex")} {
			candidate := filepath.Join(vendorDir, rel)
			resolved, err := filepath.EvalSymlinks(candidate)
			if err != nil || !isExecutableRegularFile(resolved) {
				continue
			}
			if magic, err := readBoundedPrefix(resolved, 4); err == nil && string(magic) == elf.ELFMAG {
				return resolved, true
			}
		}
	}
	return "", false
}

// resolveMuseLauncherTarget resolves Muse's shell launcher script to its
// adjacent native binary (muse-bin-<version> or muse-bin) so only that
// binary enters the sandbox and unrelated siblings stay hidden.
func resolveMuseLauncherTarget(launcherPath string) (string, bool) {
	file, err := os.Open(launcherPath) // #nosec G304 -- launcherPath was resolved from the trusted target.
	if err != nil {
		return "", false
	}
	var head [2]byte
	_, readErr := io.ReadFull(file, head[:])
	_ = file.Close()
	if readErr != nil || string(head[:]) != "#!" {
		return "", false
	}
	dir := filepath.Dir(launcherPath)
	dirReal, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false
	}
	var candidates []string
	if rawVer, err := readBoundedPrefix(filepath.Join(dir, ".muse-version"), 128); err == nil {
		ver := strings.TrimSpace(string(rawVer))
		if ver != "" && !strings.ContainsAny(ver, "/\\") && ver != "." && ver != ".." {
			candidates = append(candidates, filepath.Join(dir, "muse-bin-"+ver))
		}
	}
	candidates = append(candidates, filepath.Join(dir, "muse-bin"))
	for _, candidate := range candidates {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err == nil && filepath.Dir(resolved) == dirReal && isExecutableRegularFile(resolved) {
			return resolved, true
		}
	}
	return "", false
}

func validateIsolatedTargetBinary(specPath, resolvedTarget string, isSystemPath func(string) bool) (isELF bool, err error) {
	file, err := os.Open(resolvedTarget) // #nosec G304 -- resolvedTarget was resolved via LookPath and EvalSymlinks.
	if err != nil {
		return false, fmt.Errorf("open isolated dispatch target %q: %w", specPath, err)
	}
	defer func() { _ = file.Close() }()
	var buf [256]byte
	n, err := io.ReadFull(file, buf[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, fmt.Errorf("read isolated dispatch target %q: %w", specPath, err)
	}
	head := buf[:n]
	if bytes.HasPrefix(head, []byte("\x7fELF")) {
		ef, err := elf.NewFile(file)
		if err != nil {
			return false, fmt.Errorf("parse ELF target %q: %w", specPath, err)
		}
		for _, prog := range ef.Progs {
			if prog.Type != elf.PT_INTERP {
				continue
			}
			raw, err := io.ReadAll(io.LimitReader(prog.Open(), 4096))
			if err != nil {
				return false, fmt.Errorf("read dynamic loader of %q: %w", specPath, err)
			}
			interp := strings.TrimRight(string(raw), "\x00")
			if !isBoundSystemResolved(interp, isSystemPath) {
				return false, fmt.Errorf("isolated dispatch target %q requires dynamic loader %q outside bound system directories", specPath, interp)
			}
		}
		return true, nil
	}
	if !bytes.HasPrefix(head, []byte("#!")) {
		return false, fmt.Errorf("isolated dispatch target %q is neither an ELF executable nor a shebang script", specPath)
	}
	line, _, _ := bytes.Cut(head[2:], []byte("\n"))
	fields := strings.Fields(strings.TrimRight(string(line), "\r \t"))
	if len(fields) == 0 {
		return false, fmt.Errorf("isolated dispatch target %q has an empty shebang", specPath)
	}
	interp := fields[0]
	if interp == "/usr/bin/env" || interp == "/bin/env" {
		cmdName, ok := envShebangCommand(fields[1:])
		if !ok {
			return false, fmt.Errorf("isolated dispatch target %q has an unsupported env shebang", specPath)
		}
		resolved, err := exec.LookPath(cmdName)
		if err != nil {
			return false, fmt.Errorf("isolated dispatch target %q requires interpreter %q: %w", specPath, cmdName, err)
		}
		interp = resolved
	}
	if !isBoundSystemResolved(interp, isSystemPath) {
		return false, fmt.Errorf("isolated dispatch target %q requires interpreter %q outside bound system directories", specPath, interp)
	}
	return false, nil
}

func envShebangCommand(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-i" || arg == "--ignore-environment":
			continue
		case arg == "-S" || arg == "--split-string":
			if i+1 >= len(args) {
				return "", false
			}
			// -S takes the rest as a command string; its first token is the command.
			continue
		case strings.HasPrefix(arg, "-"):
			return "", false
		case strings.Contains(arg, "="):
			continue
		default:
			return arg, true
		}
	}
	return "", false
}

func readBoundedPrefix(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path) // #nosec G304 -- path is built from resolved target directory.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(io.LimitReader(file, limit))
}

func createIsolatedRuntimeDir() (root, socket string, err error) {
	root, err = os.MkdirTemp("", "al-iso-*")
	if err != nil {
		return "", "", fmt.Errorf("create isolated dispatch directory: %w", err)
	}
	socket = filepath.Join(root, "proxy.sock")
	if len(socket) < isolatedMaxSocketPathLen {
		return root, socket, nil
	}
	_ = os.RemoveAll(root)
	// Fallback to /tmp when a deeply nested TMPDIR would exceed sun_path.
	root, err = os.MkdirTemp("/tmp", "al-iso-*")
	if err != nil {
		return "", "", fmt.Errorf("create isolated dispatch directory: %w", err)
	}
	socket = filepath.Join(root, "proxy.sock")
	if len(socket) >= isolatedMaxSocketPathLen {
		return "", "", errors.Join(fmt.Errorf("isolated proxy socket path %q exceeds Unix socket limit", socket), os.RemoveAll(root))
	}
	return root, socket, nil
}

func writeIsolatedEtcFiles(root string) ([]string, error) {
	uid, gid := os.Getuid(), os.Getgid()
	files := []struct {
		name, dest, content string
	}{
		{"passwd", "/etc/passwd", fmt.Sprintf("agent:x:%d:%d::%s:/bin/sh\n", uid, gid, isolatedSandboxHome)},
		{"group", "/etc/group", fmt.Sprintf("agent:x:%d:\n", gid)},
		{"hosts", "/etc/hosts", "127.0.0.1 localhost\n::1 localhost\n"},
		{"nsswitch.conf", "/etc/nsswitch.conf", "passwd: files\ngroup: files\nhosts: files\n"},
	}
	args := make([]string, 0, len(files)*3)
	for _, f := range files {
		hostPath := filepath.Join(root, f.name)
		if err := os.WriteFile(hostPath, []byte(f.content), 0o600); err != nil {
			return nil, fmt.Errorf("write isolated %s: %w", f.dest, err)
		}
		args = append(args, "--ro-bind", hostPath, f.dest)
	}
	return args, nil
}

// startIsolatedMCPBridge listens on a host Unix socket and runs the host
// `al __dispatch-session-mcp` wrapper on each connection from the sandbox, so
// the server's working directory, environment, process-group tracking, and
// handshake proof stay on the host. stop closes the listener and ends every
// wrapper's input.
func startIsolatedMCPBridge(socket string, bridge isolatedMCPBridge) (stop func() error, err error) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		return nil, fmt.Errorf("listen on isolated MCP bridge socket for %q: %w", bridge.ServerName, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { _ = conn.Close() }()
				// The wrapper owns a duplicate of the socket, so only a
				// shutdown, not a close, ends its input.
				stream, ok := conn.(*net.UnixConn)
				if !ok || ctx.Err() != nil {
					return
				}
				defer context.AfterFunc(ctx, func() { _ = stream.CloseRead() })()
				stdio, err := stream.File()
				if err != nil {
					return
				}
				defer func() { _ = stdio.Close() }()
				if ctx.Err() != nil {
					return
				}
				// #nosec G204 -- the executable is the verified Agent Layer binary running __dispatch-session-mcp.
				wrapper := exec.CommandContext(ctx, bridge.Executable, bridge.Args...)
				wrapper.Cancel = func() error { return wrapper.Process.Signal(syscall.SIGTERM) }
				wrapper.WaitDelay = providerTerminationGrace
				wrapper.Stdin, wrapper.Stdout = stdio, stdio
				_ = wrapper.Run()
			}()
		}
	}()
	return func() error {
		cancel()
		closeErr := listener.Close()
		wg.Wait()
		return closeErr
	}, nil
}

// startIsolatedConnectProxy serves HTTP CONNECT on a private Unix socket and
// tunnels only to allowed hosts on port 443. Tunnelled bytes are opaque: TLS is
// neither terminated nor inspected. stop closes the listener and every tunnel.
func startIsolatedConnectProxy(
	socket string,
	allowed map[string]bool,
	dial func(ctx context.Context, network, addr string) (net.Conn, error),
) (stop func() error, err error) {
	if dial == nil {
		dial = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		return nil, fmt.Errorf("listen on isolated proxy socket: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	server := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the CONNECT request target selects the destination.
		host, port, _ := net.SplitHostPort(r.URL.Host)
		host = strings.ToLower(host)
		if r.Method != http.MethodConnect {
			http.Error(w, "only CONNECT is supported", http.StatusMethodNotAllowed)
			return
		}
		if port != "443" || !allowed[host] {
			http.Error(w, "destination is not allowed", http.StatusForbidden)
			return
		}
		// The trailing dot stops DNS search domains from redirecting the lookup.
		upstream, err := dial(r.Context(), "tcp", net.JoinHostPort(host+".", port))
		if err != nil {
			http.Error(w, "destination is unreachable", http.StatusBadGateway)
			return
		}
		defer func() { _ = upstream.Close() }()
		client, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = client.Close() }()
		defer context.AfterFunc(ctx, func() { _, _ = client.Close(), upstream.Close() })()
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err == nil {
			tunnelStreams(client, buffered, upstream)
		}
	})
	go func() { _ = server.Serve(listener) }()
	return func() error {
		cancel()
		return server.Close()
	}, nil
}

// tunnelStreams copies both directions until each side ends. A clean end of one
// direction half-closes the other side; an error closes both.
func tunnelStreams(a net.Conn, fromA io.Reader, b net.Conn) {
	copyHalf := func(dst net.Conn, src io.Reader) {
		if _, err := io.Copy(dst, src); err != nil {
			_, _ = a.Close(), b.Close()
		} else if half, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		copyHalf(b, fromA)
	}()
	copyHalf(a, b)
	<-done
}

// RunIsolatedBridge serves IsolatedBridgeCommand. It relays the sandbox's
// loopback proxy address to the host proxy socket (or bridges one MCP Unix
// socket, evaluates Muse's isolated MCP approval hook, or runs without proxy),
// runs the target CLI on the sandbox's standard streams, and returns its exit
// status. It refuses to run anywhere except at the launcher's bridge mount
// inside the sandbox.
func RunIsolatedBridge(args []string) int {
	exe, err := os.Readlink("/proc/self/exe")
	if err != nil || exe != isolatedSandboxBridge || len(args) == 0 {
		_, _ = fmt.Fprintln(os.Stderr, "isolated dispatch bridge refused to run outside the isolated dispatch sandbox")
		return 1
	}
	if err := closeInheritedFDs(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge failed to close inherited file descriptors: %v\n", err)
		return 1
	}
	switch {
	case args[0] == isolatedBridgeFlagMCPSocket && len(args) == 2:
		return runIsolatedMCPSocketBridge(args[1])
	case args[0] == isolatedBridgeFlagMuseMCPAllow && len(args) == 2:
		if err := musepolicy.AllowMCPServers(strings.Split(args[1], ","), os.Stdin, os.Stdout); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "isolated Muse MCP approval hook failed: %v\n", err)
			return 1
		}
		return 0
	case args[0] == isolatedBridgeFlagNoProxy && len(args) > 1:
		return runIsolatedBridgeTarget(args[1:])
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp4", isolatedSandboxProxyAddr)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge listen failed: %v\n", err)
		return 1
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = client.Close() }()
				upstream, err := (&net.Dialer{}).DialContext(context.Background(), "unix", isolatedSandboxSocket)
				if err != nil {
					return
				}
				defer func() { _ = upstream.Close() }()
				tunnelStreams(client, client, upstream)
			}()
		}
	}()
	return runIsolatedBridgeTarget(args)
}

func runIsolatedBridgeTarget(args []string) int {
	// #nosec G204,G702 -- the host launcher validated and bind-mounted the trusted target CLI.
	cmd := exec.CommandContext(context.Background(), args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	if cmd.ProcessState == nil {
		_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge could not run the target: %v\n", err)
		return 1
	}
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

// runIsolatedMCPSocketBridge relays the CLI's stdio MCP transport to one
// session MCP socket the launcher mounted into the sandbox.
func runIsolatedMCPSocketBridge(socketPath string) int {
	if filepath.Dir(socketPath) != isolatedSandboxMCPDir {
		_, _ = fmt.Fprintf(os.Stderr, "isolated MCP bridge refused socket path %q\n", socketPath)
		return 1
	}
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "unix", socketPath)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "isolated MCP bridge dial failed: %v\n", err)
		return 1
	}
	defer func() { _ = conn.Close() }()
	go func() {
		_, _ = io.Copy(conn, os.Stdin)
		if half, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		}
	}()
	if _, err := io.Copy(os.Stdout, conn); err != nil {
		return 1
	}
	return 0
}

// closeInheritedFDs marks every descriptor beyond the standard streams
// close-on-exec, so no stray host descriptor reaches the sandboxed CLI.
func closeInheritedFDs() error {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if fd, err := strconv.Atoi(entry.Name()); err == nil && fd > 2 {
			unix.CloseOnExec(fd)
		}
	}
	return nil
}

// newIsolatedMemoryFile returns an anonymous in-memory file holding data at
// offset 0, which Bubblewrap --ro-bind-data reads without touching host disk.
func newIsolatedMemoryFile(data []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate("al-iso-auth", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("create isolated credential descriptor: %w", err)
	}
	file := os.NewFile(uintptr(fd), "al-iso-auth")
	if _, err := file.WriteAt(data, 0); err != nil {
		return nil, errors.Join(fmt.Errorf("write isolated credential descriptor: %w", err), file.Close())
	}
	return file, nil
}

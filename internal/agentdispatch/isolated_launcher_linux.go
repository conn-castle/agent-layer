//go:build linux

package agentdispatch

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/json"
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

	"github.com/conn-castle/agent-layer/internal/clients"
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

// probeIsolatedSandbox checks whether Bubblewrap (`bwrap`) is installed and
// permitted to create unprivileged sandboxes on this Linux host.
func probeIsolatedSandbox(ctx context.Context, lookPath func(string) (string, error)) CapabilityOption {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	bwrap, err := lookPath("bwrap")
	if errors.Is(err, exec.ErrDot) {
		return CapabilityOption{Supported: false, Reason: relativeProviderReason("bwrap", bwrap)}
	}
	if err != nil {
		return CapabilityOption{Supported: false, Reason: "Bubblewrap (`bwrap`) not found on PATH"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, isolatedProbeTimeout)
	defer cancel()
	// #nosec G204 -- bwrap path came from PATH lookup; fixed non-interactive probe arguments.
	cmd := exec.CommandContext(probeCtx, bwrap, "--unshare-all", "--ro-bind", "/", "/", "/bin/sh", "-c", "true")
	cmd.WaitDelay = time.Second
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			detail = singleLineMuseText(detail)
			if len(detail) > 200 {
				detail = detail[:200] + "..."
			}
			return CapabilityOption{Supported: false, Reason: fmt.Sprintf("Bubblewrap (`bwrap`) probe failed: %s", detail)}
		}
		return CapabilityOption{Supported: false, Reason: fmt.Sprintf("Bubblewrap (`bwrap`) probe failed: %v", runErr)}
	}
	return CapabilityOption{Supported: true}
}

func validateIsolatedStartPrereqs(agent, targetPath string, lookPath func(string) (string, error)) error {
	if _, ok := isolatedProviderHost[agent]; !ok {
		return exitError(ExitUnavailable, fmt.Sprintf("isolated dispatch does not support agent %q", agent))
	}
	cap := probeIsolatedSandbox(context.Background(), lookPath)
	if !cap.Supported {
		return exitError(ExitUnavailable, cap.Reason)
	}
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

// prepareIsolatedLaunchPlatform selects the host subscription login for spec.Login and
// returns an unstarted Bubblewrap command that runs the target CLI with an
// ephemeral or per-conversation isolated home, an empty workspace, that login's
// projected credential mounted read-only from a memory-only descriptor, and
// without the host project, secrets, inherited environment, or any network
// access except CONNECT tunnels to the provider's host on port 443. The caller
// starts the command in a process group it owns and calls cleanup after that
// group is dead; cleanup releases its resources once. Every failure is an
// error: the target never runs on the host.
func prepareIsolatedLaunchPlatform(ctx context.Context, spec isolatedLaunchSpec) (cmd *exec.Cmd, cleanup func() error, err error) {
	host, ok := isolatedProviderHost[spec.Login.Agent]
	if !ok {
		return nil, nil, fmt.Errorf("isolated dispatch does not support agent %q", spec.Login.Agent)
	}
	env := []string{"PATH=/usr/bin:/bin", "TMPDIR=/tmp", "HOME=" + isolatedSandboxHome}
	if !spec.NoNetwork {
		proxyURL := "http://" + isolatedSandboxProxyAddr
		env = append(env, "HTTPS_PROXY="+proxyURL, "https_proxy="+proxyURL, "HTTP_PROXY="+proxyURL, "http_proxy="+proxyURL)
	}
	env = appendIsolatedExtraEnv(env, spec.Env)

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

	var (
		cred     quota.IsolatedCredential
		credFile *os.File
	)
	if !spec.SkipCredential {
		login := spec.Login
		if login.MinRemaining == 0 {
			login.MinRemaining = isolatedDefaultMinRemaining
		}
		cred, err = quota.SelectIsolatedCredential(ctx, login)
		if err != nil {
			return nil, nil, err
		}
		credFile, err = newIsolatedMemoryFile(cred.Bytes())
		if err != nil {
			return nil, nil, err
		}
	}
	closeCred := func() error {
		if credFile == nil {
			return nil
		}
		return credFile.Close()
	}

	root, socket, err := createIsolatedRuntimeDir()
	if err != nil {
		return nil, nil, errors.Join(err, closeCred())
	}
	etcArgs, err := writeIsolatedEtcFiles(root)
	if err != nil {
		return nil, nil, errors.Join(err, closeCred(), os.RemoveAll(root))
	}

	var stops []func() error
	stopAll := func() error {
		var errs []error
		for i := len(stops) - 1; i >= 0; i-- {
			errs = append(errs, stops[i]())
		}
		return errors.Join(errs...)
	}
	if !spec.NoNetwork {
		stopProxy, proxyErr := startIsolatedConnectProxy(socket, map[string]bool{host: true}, spec.dialContext)
		if proxyErr != nil {
			return nil, nil, errors.Join(fmt.Errorf("create isolated dispatch sandbox: %w", proxyErr), closeCred(), os.RemoveAll(root))
		}
		stops = append(stops, stopProxy)
	}

	var mcpMountArgs []string
	for idx, bridgeSpec := range spec.MCPBridges {
		if err := validateSessionMCPServerName(bridgeSpec.ServerName); err != nil {
			return nil, nil, errors.Join(err, closeCred(), stopAll(), os.RemoveAll(root))
		}
		hostSock := filepath.Join(root, fmt.Sprintf("m%d.sock", idx))
		if len(hostSock) >= isolatedMaxSocketPathLen {
			return nil, nil, errors.Join(fmt.Errorf("isolated MCP bridge socket path %q exceeds Unix socket limit", hostSock), closeCred(), stopAll(), os.RemoveAll(root))
		}
		stopBridge, bridgeErr := startIsolatedMCPBridge(hostSock, bridgeSpec)
		if bridgeErr != nil {
			return nil, nil, errors.Join(bridgeErr, closeCred(), stopAll(), os.RemoveAll(root))
		}
		stops = append(stops, stopBridge)
		mcpMountArgs = append(mcpMountArgs, "--ro-bind", hostSock, isolatedSandboxMCPSocketPath(bridgeSpec.ServerName))
	}

	if spec.PersistHomeDir != "" {
		if err := ensureOwnedPrivateDir(spec.PersistHomeDir); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("verify isolated conversation home: %w", err), closeCred(), stopAll(), os.RemoveAll(root))
		}
		for _, m := range spec.Mounts {
			if err := ensureIsolatedMountSafeInHome(spec.PersistHomeDir, m.SandboxPath); err != nil {
				return nil, nil, errors.Join(err, closeCred(), stopAll(), os.RemoveAll(root))
			}
		}
		if !spec.SkipCredential {
			if err := ensureIsolatedMountSafeInHome(spec.PersistHomeDir, isolatedSandboxHome+"/"+cred.RelativePath); err != nil {
				return nil, nil, errors.Join(err, closeCred(), stopAll(), os.RemoveAll(root))
			}
		}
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
		"--ro-bind", bridge, isolatedSandboxBridge,
	)
	if !spec.NoNetwork {
		args = append(args, "--ro-bind", socket, isolatedSandboxSocket)
	}
	args = append(args, mcpMountArgs...)
	if spec.PersistHomeDir != "" {
		args = append(args, "--bind", spec.PersistHomeDir, isolatedSandboxHome)
	} else {
		args = append(args, "--perms", "0700", "--tmpfs", isolatedSandboxHome)
	}
	args = append(args, "--perms", "0700", "--tmpfs", isolatedSandboxWorkspace)
	for _, m := range spec.Mounts {
		flag := "--ro-bind"
		if m.ReadWrite {
			flag = "--bind"
		}
		args = append(args, flag, m.HostPath, m.SandboxPath)
	}
	if !spec.SkipCredential {
		// ExtraFiles[0] is the child's descriptor 3; Bubblewrap copies the
		// credential from it into a read-only file in the home mount.
		args = append(args, "--perms", "0600", "--ro-bind-data", "3", isolatedSandboxHome+"/"+cred.RelativePath)
	}
	args = append(args, "--chdir", isolatedSandboxWorkspace, "--", isolatedSandboxBridge, IsolatedBridgeCommand)
	if spec.NoNetwork {
		args = append(args, isolatedBridgeFlagNoProxy)
	}
	args = append(args, sandboxTarget)
	// #nosec G204 -- bwrap comes from PATH; the dispatch worker supplies the trusted target and arguments.
	cmd = exec.CommandContext(context.Background(), bwrap, append(args, spec.Args...)...)
	cmd.Env = env
	if credFile != nil {
		cmd.ExtraFiles = []*os.File{credFile}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = spec.Stdin, spec.Stdout, spec.Stderr
	return cmd, sync.OnceValue(func() error {
		return errors.Join(closeCred(), stopAll(), os.RemoveAll(root))
	}), nil
}

func appendIsolatedExtraEnv(base []string, extra []string) []string {
	protected := []string{"PATH", "TMPDIR", "HOME", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"}
	env := base
	for _, entry := range extra {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || key == "" || slices.Contains(protected, key) {
			continue
		}
		env = clients.SetEnv(env, key, val)
	}
	return env
}

// ensureIsolatedMountSafeInHome verifies that no symlink exists along any
// existing component of a mount target inside a persisted conversation home,
// so an earlier turn cannot redirect a subsequent turn's read-only mount.
func ensureIsolatedMountSafeInHome(persistHome, sandboxPath string) error {
	rel, ok := strings.CutPrefix(filepath.Clean(sandboxPath), isolatedSandboxHome+"/")
	if !ok || rel == "" || rel == "." {
		return nil
	}
	cur := persistHome
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid isolated sandbox mount path %q", sandboxPath)
		}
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
	candidates := []string{
		filepath.Join(pkgRoot, "node_modules", "@openai", platformPkg, "vendor", triple, "bin", "codex"),
		filepath.Join(filepath.Dir(pkgRoot), platformPkg, "vendor", triple, "bin", "codex"),
		filepath.Join(pkgRoot, "vendor", triple, "bin", "codex"),
	}
	for _, candidate := range candidates {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err == nil && isExecutableRegularFile(resolved) {
			if raw, readErr := readBoundedPrefix(resolved, 4); readErr == nil && bytes.HasPrefix(raw, []byte("\x7fELF")) {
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

// startIsolatedMCPBridge listens on a host Unix socket and spawns the existing
// host `al __dispatch-session-mcp` wrapper for each connection from the
// sandbox bridge, keeping host working directory, host env, process-group
// tracking, and handshake proofs strictly on the host side.
func startIsolatedMCPBridge(socket string, spec isolatedMCPBridgeSpec) (stop func() error, err error) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		return nil, fmt.Errorf("listen on isolated MCP bridge socket for %q: %w", spec.ServerName, err)
	}
	var (
		mu     sync.Mutex
		conns  = make(map[net.Conn]struct{})
		closed bool
	)
	wrapperArgs := sessionMCPWrapperArgsWithSpec(spec.RunDir, spec.ServerName, spec.SpecPath, spec.Digest, spec.VerifyHandshake)
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				_ = conn.Close()
				return
			}
			conns[conn] = struct{}{}
			mu.Unlock()
			go func() {
				defer func() {
					mu.Lock()
					delete(conns, conn)
					mu.Unlock()
					_ = conn.Close()
				}()
				// #nosec G204 -- spec.Executable is the verified Agent Layer executable running __dispatch-session-mcp.
				child := exec.CommandContext(context.Background(), spec.Executable, wrapperArgs...)
				childStdin, pipeErr := child.StdinPipe()
				if pipeErr != nil {
					return
				}
				childStdout, pipeErr := child.StdoutPipe()
				if pipeErr != nil {
					_ = childStdin.Close()
					return
				}
				child.Stderr = io.Discard
				if startErr := child.Start(); startErr != nil {
					_ = childStdin.Close()
					_ = childStdout.Close()
					return
				}
				inDone := make(chan struct{})
				go func() {
					defer close(inDone)
					_, _ = io.Copy(childStdin, conn)
					_ = childStdin.Close()
				}()
				_, _ = io.Copy(conn, childStdout)
				if half, ok := conn.(interface{ CloseWrite() error }); ok {
					_ = half.CloseWrite()
				}
				_ = child.Wait()
				_ = conn.Close()
				<-inDone
			}()
		}
	}()
	return func() error {
		mu.Lock()
		closed = true
		active := make([]net.Conn, 0, len(conns))
		for c := range conns {
			active = append(active, c)
		}
		mu.Unlock()
		closeErr := listener.Close()
		for _, c := range active {
			_ = c.Close()
		}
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
	switch args[0] {
	case isolatedBridgeFlagMCPSocket:
		if len(args) != 2 {
			_, _ = fmt.Fprintln(os.Stderr, "isolated MCP bridge requires one socket path")
			return 1
		}
		return runIsolatedMCPSocketBridge(args[1])
	case isolatedBridgeFlagMuseMCPAllow:
		if len(args) != 2 {
			_, _ = fmt.Fprintln(os.Stderr, "isolated Muse MCP hook requires server list")
			return 1
		}
		return runIsolatedMuseMCPAllowHook(args[1])
	case isolatedBridgeFlagNoProxy:
		if len(args) < 2 {
			_, _ = fmt.Fprintln(os.Stderr, "isolated dispatch bridge requires a target command")
			return 1
		}
		return runIsolatedBridgeTarget(args[1], args[2:])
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
	return runIsolatedBridgeTarget(args[0], args[1:])
}

func runIsolatedBridgeTarget(target string, targetArgs []string) int {
	// #nosec G204,G702 -- the host launcher validated and bind-mounted the trusted target CLI.
	cmd := exec.CommandContext(context.Background(), target, targetArgs...)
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

func runIsolatedMCPSocketBridge(socketPath string) int {
	clean := filepath.Clean(socketPath)
	if !strings.HasPrefix(clean, isolatedSandboxMCPDir+"/") || strings.Contains(clean, "..") {
		_, _ = fmt.Fprintf(os.Stderr, "isolated MCP bridge refused socket path %q\n", socketPath)
		return 1
	}
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "unix", clean)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "isolated MCP bridge dial failed: %v\n", err)
		return 1
	}
	defer func() { _ = conn.Close() }()
	inDone := make(chan struct{})
	go func() {
		defer close(inDone)
		_, _ = io.Copy(conn, os.Stdin)
		if half, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		}
	}()
	_, outErr := io.Copy(os.Stdout, conn)
	_ = conn.Close()
	<-inDone
	if outErr != nil {
		return 1
	}
	return 0
}

func runIsolatedMuseMCPAllowHook(csvServers string) int {
	var serverIDs []string
	for _, part := range strings.Split(csvServers, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			serverIDs = append(serverIDs, trimmed)
		}
	}
	prefixes, err := musepolicy.MCPPrefixesForIDs(serverIDs)
	if err != nil {
		return 1
	}
	var event struct {
		Event string `json:"hook_event_name"`
		Tool  string `json:"tool_name"`
	}
	dec := json.NewDecoder(os.Stdin)
	if err := dec.Decode(&event); err != nil {
		return 1
	}
	response := map[string]any{}
	if event.Event == musePermRequestHookEvent {
		for _, prefix := range prefixes {
			if strings.HasPrefix(event.Tool, prefix) && len(event.Tool) > len(prefix) {
				tool := strings.TrimPrefix(event.Tool, prefix)
				if !strings.HasPrefix(tool, "_") && !strings.Contains(tool, "__") {
					response = map[string]any{
						"hookSpecificOutput": map[string]any{
							"hookEventName": musePermRequestHookEvent,
							"decision":      map[string]any{"behavior": "allow"},
						},
					}
					break
				}
			}
		}
	}
	if err := json.NewEncoder(os.Stdout).Encode(response); err != nil {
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

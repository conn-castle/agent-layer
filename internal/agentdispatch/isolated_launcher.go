package agentdispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/quota"
)

// IsolatedBridgeCommand is the hidden `al` entrypoint that runs inside the
// Bubblewrap sandbox, where it relays the sandbox's loopback proxy address to
// the host's CONNECT proxy socket and runs the target CLI.
const IsolatedBridgeCommand = "__isolated-dispatch-bridge"

const (
	isolatedSandboxHome         = "/home/agent"
	isolatedSandboxWorkspace    = "/workspace"
	isolatedSandboxRunDir       = "/run/al-isolated"
	isolatedSandboxBridge       = isolatedSandboxRunDir + "/bridge"
	isolatedSandboxSocket       = isolatedSandboxRunDir + "/proxy.sock"
	isolatedDefaultMinRemaining = 2 * time.Minute
	isolatedCredentialMaxBytes  = 64 * 1024
	// The sandbox has its own network namespace, so a fixed loopback port is free.
	isolatedSandboxProxyAddr = "127.0.0.1:3128"
)

type isolatedLaunchSpec struct {
	Agent        string                // Native subscription provider (e.g. AgentClaude, AgentCodex).
	Project      *config.ProjectConfig // Host project used only to locate the selected host login.
	WorkDir      string                // Host working directory used only to locate the selected host login.
	HostEnv      []string              // Host environment used only to locate the selected host login; never enters the sandbox.
	Model        string                // Optional model used during host login validation.
	MinRemaining time.Duration         // Minimum remaining token lifetime; defaults to isolatedDefaultMinRemaining when zero.
	Now          time.Time             // Reference clock for freshness checks; defaults to time.Now() when zero.
	Path         string                // Absolute path or bare name of the trusted native CLI.
	Args         []string              // Arguments for the CLI.
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer

	// dialContext replaces the proxy's upstream dialer in offline tests.
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// isolatedProviderHosts returns the exact first-party inference hostnames each
// supported subscription provider may reach on port 443. OAuth token-refresh
// endpoints are excluded so the sandbox cannot spend or rotate host refresh grants.
func isolatedProviderHosts(agent string) ([]string, bool) {
	switch agent {
	case AgentClaude:
		return []string{"api.anthropic.com"}, true
	case AgentCodex:
		return []string{"chatgpt.com"}, true
	case AgentAntigravity:
		return []string{"daily-cloudcode-pa.googleapis.com"}, true
	case AgentGrok:
		return []string{"cli-chat-proxy.grok.com"}, true
	case AgentMuse:
		return []string{"api.meta.ai"}, true
	default:
		return nil, false
	}
}

func isolatedSandboxCredentialPath(relativePath string) (string, error) {
	if relativePath == "" || strings.ContainsAny(relativePath, "\x00\\") {
		return "", errors.New("isolated dispatch credential path is invalid")
	}
	clean := path.Clean(relativePath)
	if clean != relativePath || clean == "." || clean == ".." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("isolated dispatch credential path %q must be a clean relative path", relativePath)
	}
	return path.Join(isolatedSandboxHome, clean), nil
}

// runIsolatedLaunch runs the target CLI in the authenticated sandbox until it
// exits or ctx is cancelled, then reaps its process group and closes resources once.
func runIsolatedLaunch(ctx context.Context, spec isolatedLaunchSpec) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd, cleanup, err := prepareIsolatedLaunch(ctx, spec)
	if err != nil {
		return err
	}
	return errors.Join(ownedprocess.Run(ctx, cmd), cleanup())
}

// prepareIsolatedLaunch selects the single native subscription login for
// spec.Agent and returns an unstarted Bubblewrap command that runs the trusted
// CLI with a private ephemeral home and workspace, that projected credential
// mounted read-only from a memory-only descriptor, no host project or caller
// environment secrets, and no network access except CONNECT tunnels to the
// provider's exact domain allowlist on port 443. The caller starts the command
// in a process group it owns and calls cleanup after that group is dead.
// cleanup is idempotent and closes all host resources once. Every failure is
// an error: the target never runs on the host.
func prepareIsolatedLaunch(ctx context.Context, spec isolatedLaunchSpec) (cmd *exec.Cmd, cleanup func() error, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if runtime.GOOS != "linux" {
		return nil, nil, fmt.Errorf("isolated dispatch requires Linux Bubblewrap; unsupported on %s", runtime.GOOS)
	}
	hosts, ok := isolatedProviderHosts(spec.Agent)
	if !ok {
		return nil, nil, fmt.Errorf("isolated dispatch does not support agent %q", spec.Agent)
	}
	minRemaining := spec.MinRemaining
	if minRemaining < 0 {
		return nil, nil, fmt.Errorf("isolated dispatch minimum remaining lifetime must be non-negative: %s", minRemaining)
	}
	if minRemaining == 0 {
		minRemaining = isolatedDefaultMinRemaining
	}

	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, nil, fmt.Errorf("isolated dispatch requires Bubblewrap (bwrap): %w", err)
	}
	bridge, err := os.Executable()
	if err == nil {
		bridge, err = filepath.EvalSymlinks(bridge)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("resolve isolated dispatch bridge executable: %w", err)
	}
	target, err := exec.LookPath(spec.Path)
	if err == nil && !filepath.IsAbs(target) {
		err = errors.New("path must be absolute or a bare executable name")
	}
	if err == nil {
		target, err = filepath.EvalSymlinks(target)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("resolve isolated dispatch target executable %q: %w", spec.Path, err)
	}

	cred, err := quota.SelectIsolatedCredential(ctx, quota.IsolatedCredentialRequest{
		Agent:        spec.Agent,
		Project:      spec.Project,
		WorkDir:      spec.WorkDir,
		Env:          spec.HostEnv,
		Model:        spec.Model,
		MinRemaining: minRemaining,
		Now:          spec.Now,
	})
	if err != nil {
		return nil, nil, err
	}
	defer cred.Clear()
	sandboxCredPath, err := isolatedSandboxCredentialPath(cred.RelativePath)
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	payload := cred.Bytes()
	credFD, err := newIsolatedMemoryFile(payload)
	clear(payload)
	if err != nil {
		return nil, nil, err
	}
	root, err := os.MkdirTemp("", "al-iso-*")
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("create isolated dispatch directory: %w", err), credFD.Close())
	}
	allowed := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		allowed[host] = true
	}
	socket := filepath.Join(root, "proxy.sock")
	stopProxy, err := startIsolatedConnectProxy(socket, allowed, spec.dialContext)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("create isolated dispatch sandbox: %w", err), credFD.Close(), os.RemoveAll(root))
	}

	var (
		closeOnce sync.Once
		closeErr  error
	)
	cleanup = func() error {
		closeOnce.Do(func() {
			closeErr = errors.Join(credFD.Close(), stopProxy(), os.RemoveAll(root))
		})
		return closeErr
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, errors.Join(err, cleanup())
	}

	args := []string{"--unshare-all", "--die-with-parent", "--new-session"}
	for _, p := range []string{
		"/usr/bin", "/usr/lib", "/usr/lib64", "/usr/libexec", "/bin", "/lib", "/lib64",
		"/usr/share/ca-certificates", "/usr/share/pki", "/usr/share/zoneinfo",
		"/etc/ssl/certs", "/etc/ca-certificates", "/etc/pki/tls/certs", "/etc/pki/ca-trust", "/etc/ld.so.cache",
	} {
		args = append(args, "--ro-bind-try", p, p)
	}
	sandboxTarget := target
	if dir := filepath.Dir(target); dir != "/usr/bin" && dir != "/bin" {
		// A CLI outside the system directories is mounted alone, without its siblings.
		sandboxTarget = isolatedSandboxRunDir + "/bin/" + filepath.Base(spec.Path)
		args = append(args, "--ro-bind", target, sandboxTarget)
	}
	args = append(args,
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp",
		"--ro-bind", bridge, isolatedSandboxBridge,
		"--ro-bind", socket, isolatedSandboxSocket,
		"--perms", "0700", "--tmpfs", isolatedSandboxHome,
		// ExtraFiles[0] maps to child FD 3; Bubblewrap copies the memory-only
		// projected credential into a read-only file inside the tmpfs home.
		"--perms", "0600", "--ro-bind-data", "3", sandboxCredPath,
		"--perms", "0700", "--tmpfs", isolatedSandboxWorkspace,
		"--chdir", isolatedSandboxWorkspace,
		"--", isolatedSandboxBridge, IsolatedBridgeCommand, sandboxTarget)

	proxyURL := "http://" + isolatedSandboxProxyAddr
	env := []string{
		"PATH=/usr/bin:/bin",
		"TMPDIR=/tmp",
		"LANG=C.UTF-8",
		"HOME=" + isolatedSandboxHome,
		"XDG_CONFIG_HOME=" + isolatedSandboxHome + "/.config",
		"XDG_DATA_HOME=" + isolatedSandboxHome + "/.local/share",
		"XDG_STATE_HOME=" + isolatedSandboxHome + "/.local/state",
		"XDG_CACHE_HOME=" + isolatedSandboxHome + "/.cache",
		"HTTPS_PROXY=" + proxyURL,
		"https_proxy=" + proxyURL,
		"HTTP_PROXY=" + proxyURL,
		"http_proxy=" + proxyURL,
	}
	// #nosec G204 -- bwrap comes from PATH; the dispatch worker supplies the trusted target and arguments.
	cmd = exec.CommandContext(context.Background(), bwrap, append(args, spec.Args...)...)
	cmd.Env = env
	cmd.ExtraFiles = []*os.File{credFD}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = spec.Stdin, spec.Stdout, spec.Stderr
	return cmd, cleanup, nil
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
		if r.Method != http.MethodConnect {
			http.Error(w, "only CONNECT is supported", http.StatusMethodNotAllowed)
			return
		}
		// Only an authority-form CONNECT request target selects the destination.
		host, port, err := net.SplitHostPort(r.RequestURI)
		host = strings.ToLower(host)
		if err != nil || port != "443" || !allowed[host] {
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
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = server.Serve(listener)
	}()
	return func() error {
		cancel()
		err := server.Close()
		<-serveDone
		return err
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
// loopback proxy address to the host proxy socket, runs the target CLI on the
// sandbox's standard streams, and returns its exit status. It refuses to run
// the target anywhere except at the launcher's bridge mount inside the sandbox.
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
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp4", isolatedSandboxProxyAddr)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge listen failed: %v\n", err)
		return 1
	}
	defer func() { _ = listener.Close() }()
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
	// #nosec G204,G702 -- the host launcher validated and bind-mounted the trusted target CLI.
	cmd := exec.CommandContext(context.Background(), args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	if cmd.ProcessState == nil {
		_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge could not run the target: %v\n", err)
		return 1
	}
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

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
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/quota"
)

// IsolatedBridgeCommand is the hidden `al` entrypoint that runs inside the
// Bubblewrap sandbox, where it relays the sandbox's loopback proxy address to
// the host's CONNECT proxy socket and runs the target CLI.
const IsolatedBridgeCommand = "__isolated-dispatch-bridge"

const (
	isolatedSandboxHome      = "/home/agent"
	isolatedSandboxWorkspace = "/workspace"
	isolatedSandboxRunDir    = "/run/al-isolated"
	isolatedSandboxBridge    = isolatedSandboxRunDir + "/bridge"
	isolatedSandboxSocket    = isolatedSandboxRunDir + "/proxy.sock"
	// The sandbox has its own network namespace, so a fixed loopback port is free.
	isolatedSandboxProxyAddr = "127.0.0.1:3128"
	// A selected login must stay valid at least this long unless the caller says otherwise.
	isolatedDefaultMinRemaining = 2 * time.Minute
)

type isolatedLaunchSpec struct {
	// Login selects the host subscription login. Only the credential projected
	// from it enters the sandbox; MinRemaining defaults to isolatedDefaultMinRemaining.
	Login  quota.IsolatedCredentialRequest
	Path   string   // Absolute path or bare name of the trusted CLI.
	Args   []string // Arguments for the CLI.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	// dialContext replaces the proxy's upstream dialer in offline tests.
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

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
// ephemeral home and workspace, that login's projected credential mounted
// read-only from a memory-only descriptor, and without the host project,
// secrets, inherited environment, or any network access except CONNECT tunnels
// to the provider's host on port 443. The caller starts the command in a
// process group it owns and calls cleanup after that group is dead; cleanup
// releases its resources once. Every failure is an error: the target never
// runs on the host.
func prepareIsolatedLaunch(ctx context.Context, spec isolatedLaunchSpec) (cmd *exec.Cmd, cleanup func() error, err error) {
	if runtime.GOOS != "linux" {
		return nil, nil, fmt.Errorf("isolated dispatch requires Linux Bubblewrap; unsupported on %s", runtime.GOOS)
	}
	host, ok := isolatedProviderHost[spec.Login.Agent]
	if !ok {
		return nil, nil, fmt.Errorf("isolated dispatch does not support agent %q", spec.Login.Agent)
	}
	proxyURL := "http://" + isolatedSandboxProxyAddr
	env := []string{"PATH=/usr/bin:/bin", "TMPDIR=/tmp", "HOME=" + isolatedSandboxHome,
		"HTTPS_PROXY=" + proxyURL, "https_proxy=" + proxyURL, "HTTP_PROXY=" + proxyURL, "http_proxy=" + proxyURL}

	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, nil, fmt.Errorf("isolated dispatch requires Bubblewrap (bwrap): %w", err)
	}
	bridge, err := os.Executable()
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
	root, err := os.MkdirTemp("", "al-iso-*")
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("create isolated dispatch directory: %w", err), credFile.Close())
	}
	socket := filepath.Join(root, "proxy.sock")
	stopProxy, err := startIsolatedConnectProxy(socket, map[string]bool{host: true}, spec.dialContext)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("create isolated dispatch sandbox: %w", err), credFile.Close(), os.RemoveAll(root))
	}

	args := []string{"--unshare-all", "--die-with-parent", "--new-session"}
	for _, path := range []string{
		"/usr/bin", "/usr/lib", "/usr/lib64", "/usr/libexec", "/bin", "/lib", "/lib64",
		"/usr/share/ca-certificates", "/usr/share/pki", "/usr/share/zoneinfo",
		"/etc/ssl/certs", "/etc/ca-certificates", "/etc/pki/tls/certs", "/etc/pki/ca-trust", "/etc/ld.so.cache",
	} {
		args = append(args, "--ro-bind-try", path, path)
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
		// ExtraFiles[0] is the child's descriptor 3; Bubblewrap copies the
		// credential from it into a read-only file in the tmpfs home.
		"--perms", "0600", "--ro-bind-data", "3", isolatedSandboxHome+"/"+cred.RelativePath,
		"--perms", "0700", "--tmpfs", isolatedSandboxWorkspace,
		"--chdir", isolatedSandboxWorkspace,
		"--", isolatedSandboxBridge, IsolatedBridgeCommand, sandboxTarget)
	// #nosec G204 -- bwrap comes from PATH; the dispatch worker supplies the trusted target and arguments.
	cmd = exec.CommandContext(context.Background(), bwrap, append(args, spec.Args...)...)
	cmd.Env = env
	cmd.ExtraFiles = []*os.File{credFile}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = spec.Stdin, spec.Stdout, spec.Stderr
	return cmd, sync.OnceValue(func() error {
		return errors.Join(credFile.Close(), stopProxy(), os.RemoveAll(root))
	}), nil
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
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second}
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

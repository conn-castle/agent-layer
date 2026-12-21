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
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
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
)

// isolatedHostname matches an exact lowercase DNS name with at least two labels
// and a TLD that starts with a letter, which excludes IP literals, wildcards,
// ports and paths.
var isolatedHostname = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]([a-z0-9-]*[a-z0-9])?$`)

type isolatedLaunchSpec struct {
	Path         string   // Absolute path or bare name of the trusted CLI.
	Args         []string // Arguments for the CLI.
	Env          []string // The only caller environment Bubblewrap and the CLI receive.
	AllowedHosts []string // Exact hostnames the CLI may reach on port 443.
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer

	// dialContext replaces the proxy's upstream dialer in offline tests.
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// runIsolatedLaunch runs the target CLI in the sandbox until it exits or ctx is
// cancelled, then reaps its process group, proxy, and disposable directories.
func runIsolatedLaunch(ctx context.Context, spec isolatedLaunchSpec) error {
	cmd, cleanup, err := prepareIsolatedLaunch(spec)
	if err != nil {
		return err
	}
	return errors.Join(ownedprocess.Run(ctx, cmd), cleanup())
}

// prepareIsolatedLaunch returns an unstarted Bubblewrap command that runs the
// target CLI with a disposable home and workspace and without the host project,
// secrets, inherited environment, or any network access except CONNECT tunnels
// to AllowedHosts on port 443. The caller starts the command in a process group
// it owns and calls cleanup after that group is dead. Every failure is an
// error: the target never runs on the host.
func prepareIsolatedLaunch(spec isolatedLaunchSpec) (cmd *exec.Cmd, cleanup func() error, err error) {
	if runtime.GOOS != "linux" {
		return nil, nil, fmt.Errorf("isolated dispatch requires Linux Bubblewrap; unsupported on %s", runtime.GOOS)
	}
	allowed := make(map[string]bool, len(spec.AllowedHosts))
	for _, host := range spec.AllowedHosts {
		host = strings.ToLower(host)
		if !isolatedHostname.MatchString(host) {
			return nil, nil, fmt.Errorf("isolated dispatch allowed host %q must be an exact DNS hostname", host)
		}
		allowed[host] = true
	}
	// Go keeps the last duplicate, so the caller may replace PATH and TMPDIR only.
	env := []string{"PATH=/usr/bin:/bin", "TMPDIR=/tmp"}
	for _, entry := range spec.Env {
		key, _, ok := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "", "HOME", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY":
			ok = false
		}
		if !ok {
			return nil, nil, fmt.Errorf("isolated dispatch environment entry %q must be KEY=VALUE and not sandbox-managed", key)
		}
		env = append(env, entry)
	}
	proxyURL := "http://" + isolatedSandboxProxyAddr
	env = append(env, "HOME="+isolatedSandboxHome,
		"HTTPS_PROXY="+proxyURL, "https_proxy="+proxyURL, "HTTP_PROXY="+proxyURL, "http_proxy="+proxyURL)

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

	root, err := os.MkdirTemp("", "al-iso-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create isolated dispatch directory: %w", err)
	}
	home, workspace, socket := filepath.Join(root, "home"), filepath.Join(root, "workspace"), filepath.Join(root, "proxy.sock")
	err = errors.Join(os.Mkdir(home, 0o700), os.Mkdir(workspace, 0o700))
	var stopProxy func() error
	if err == nil {
		stopProxy, err = startIsolatedConnectProxy(socket, allowed, spec.dialContext)
	}
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("create isolated dispatch sandbox: %w", err), os.RemoveAll(root))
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
		"--bind", home, isolatedSandboxHome,
		"--bind", workspace, isolatedSandboxWorkspace,
		"--chdir", isolatedSandboxWorkspace,
		"--", isolatedSandboxBridge, IsolatedBridgeCommand, sandboxTarget)
	// #nosec G204 -- bwrap comes from PATH; the dispatch worker supplies the trusted target and arguments.
	cmd = exec.CommandContext(context.Background(), bwrap, append(args, spec.Args...)...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = spec.Stdin, spec.Stdout, spec.Stderr
	return cmd, func() error { return errors.Join(stopProxy(), os.RemoveAll(root)) }, nil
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

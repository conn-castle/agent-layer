//go:build linux

package agentdispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	isolatedSandboxHome        = "/home/agent"
	isolatedSandboxWorkspace   = "/workspace"
	isolatedSandboxRunDir      = "/run/al-isolated"
	isolatedSandboxProxySocket = isolatedSandboxRunDir + "/proxy.sock"
	isolatedSandboxBridgePath  = isolatedSandboxRunDir + "/bridge"
	isolatedSandboxBinDir      = isolatedSandboxRunDir + "/bin"
	isolatedSandboxPATH        = "/usr/bin:/bin"
	isolatedMaxUnixSocketBytes = 100
)

func runIsolatedLaunch(ctx context.Context, spec isolatedLaunchSpec) error {
	launch, err := prepareIsolatedLaunch(spec)
	if err != nil {
		return err
	}
	wait, err := launch.Start(ctx)
	if err != nil {
		return err
	}
	return wait()
}

func prepareIsolatedLaunch(spec isolatedLaunchSpec) (*isolatedLaunch, error) {
	allowed, err := validateIsolatedLaunchSpec(spec)
	if err != nil {
		return nil, err
	}
	bwrapPath, err := resolveExecutablePath(spec.bwrapPath, "bwrap")
	if err != nil {
		return nil, fmt.Errorf("isolated dispatch requires Bubblewrap (bwrap): %w", err)
	}
	bridgeExe, err := resolveBridgeExecutable()
	if err != nil {
		return nil, fmt.Errorf("resolve isolated dispatch bridge executable: %w", err)
	}
	targetResolved, err := resolveExecutablePath(spec.Path, "")
	if err != nil {
		return nil, fmt.Errorf("resolve isolated dispatch target executable %q: %w", spec.Path, err)
	}

	tempRoot, err := createIsolatedTempRoot()
	if err != nil {
		return nil, err
	}
	cleanupOnError := true
	var (
		proxy    *isolatedConnectProxy
		argsFile *os.File
	)
	defer func() {
		if !cleanupOnError {
			return
		}
		if argsFile != nil {
			_ = argsFile.Close()
		}
		if proxy != nil {
			_ = proxy.Close()
		}
		_ = os.RemoveAll(tempRoot)
	}()

	homeDir := filepath.Join(tempRoot, "home")
	workspaceDir := filepath.Join(tempRoot, "workspace")
	proxyDir := filepath.Join(tempRoot, "proxy")
	for _, dir := range []string{homeDir, workspaceDir, proxyDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create isolated dispatch directory: %w", err)
		}
	}

	socketPath := filepath.Join(proxyDir, "p.sock")
	proxy, err = startIsolatedConnectProxy(socketPath, allowed, spec.dialContext)
	if err != nil {
		return nil, err
	}

	sandboxTarget := targetResolved
	mountTargetFile := needsIndividualTargetMount(targetResolved)
	if mountTargetFile {
		base := filepath.Base(spec.Path)
		if base == "" || base == "." || base == string(filepath.Separator) {
			base = filepath.Base(targetResolved)
		}
		sandboxTarget = filepath.Join(isolatedSandboxBinDir, base)
	}

	bwrapOpts := buildBwrapOptions(homeDir, workspaceDir, bridgeExe, socketPath, targetResolved, sandboxTarget, mountTargetFile, spec.Env)
	argsFile, err = writeUnlinkedBwrapArgs(tempRoot, bwrapOpts)
	if err != nil {
		return nil, err
	}

	cmdArgs := make([]string, 0, 8+len(spec.Args))
	cmdArgs = append(cmdArgs, "--args", "3", "--", isolatedSandboxBridgePath, IsolatedBridgeCommand, isolatedSandboxProxySocket, "--", sandboxTarget)
	cmdArgs = append(cmdArgs, spec.Args...)
	// #nosec G204 -- bwrapPath is resolved from system bwrap; target and arguments are explicitly supplied by the dispatch worker.
	cmd := exec.CommandContext(context.Background(), bwrapPath, cmdArgs...)
	cmd.Env = []string{}
	cmd.Dir = workspaceDir
	cmd.Stdin = spec.Stdin
	cmd.Stdout = spec.Stdout
	cmd.Stderr = spec.Stderr
	cmd.ExtraFiles = []*os.File{argsFile}

	cleanupOnError = false
	ownedArgsFile := argsFile
	ownedProxy := proxy
	return &isolatedLaunch{
		Cmd:          cmd,
		HomeDir:      homeDir,
		WorkspaceDir: workspaceDir,
		releaseArgsFn: func() error {
			return ownedArgsFile.Close()
		},
		closeFn: func() error {
			proxyErr := ownedProxy.Close()
			removeErr := os.RemoveAll(tempRoot)
			return errors.Join(proxyErr, removeErr)
		},
	}, nil
}

func resolveBridgeExecutable() (string, error) {
	exe, err := defaultSessionMCPExecutable()
	if err != nil {
		return "", err
	}
	return resolveExecutablePath(exe, "")
}

func resolveExecutablePath(candidate string, fallbackName string) (string, error) {
	path := candidate
	if path == "" {
		path = fallbackName
	}
	if path == "" {
		return "", errors.New("empty executable path")
	}
	if !filepath.IsAbs(path) {
		looked, err := exec.LookPath(path)
		if err != nil {
			return "", err
		}
		path = looked
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%q is not a regular executable file", resolved)
	}
	return resolved, nil
}

func createIsolatedTempRoot() (string, error) {
	base := os.TempDir()
	// Ensure the Unix socket path under <base>/al-iso-XXXXXXXXXX/proxy/p.sock
	// stays below Linux's 108-byte sun_path limit.
	if len(filepath.Join(base, "al-iso-1234567890", "proxy", "p.sock")) > isolatedMaxUnixSocketBytes {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "al-iso-*")
	if err != nil {
		return "", fmt.Errorf("create isolated dispatch temp directory: %w", err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(dir); evalErr == nil && resolved != "" {
		dir = filepath.Clean(resolved)
	}
	return dir, nil
}

func buildBwrapOptions(
	homeDir string,
	workspaceDir string,
	bridgeExe string,
	socketPath string,
	targetResolved string,
	sandboxTarget string,
	mountTargetFile bool,
	callerEnv []string,
) []string {
	opts := []string{
		"--unshare-all",
		"--die-with-parent",
		"--new-session",
		"--clearenv",
		"--ro-bind", "/usr/bin", "/usr/bin",
		"--ro-bind", "/usr/lib", "/usr/lib",
	}
	for _, usrRoTry := range []string{
		"/usr/lib64",
		"/usr/libexec",
		"/usr/share/ca-certificates",
		"/usr/share/pki",
		"/usr/share/zoneinfo",
	} {
		opts = append(opts, "--ro-bind-try", usrRoTry, usrRoTry)
	}
	for _, sysPath := range []string{"/bin", "/lib", "/lib64"} {
		info, err := os.Lstat(sysPath)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if target, readErr := os.Readlink(sysPath); readErr == nil {
				opts = append(opts, "--symlink", target, sysPath)
			}
		} else if info.IsDir() {
			opts = append(opts, "--ro-bind", sysPath, sysPath)
		}
	}
	for _, roTry := range []string{
		"/etc/ssl/certs",
		"/etc/ca-certificates",
		"/etc/pki/tls/certs",
		"/etc/pki/ca-trust",
		"/etc/ld.so.cache",
	} {
		opts = append(opts, "--ro-bind-try", roTry, roTry)
	}
	opts = append(opts,
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
		"--dir", "/run",
		"--dir", isolatedSandboxRunDir,
		"--ro-bind", bridgeExe, isolatedSandboxBridgePath,
		"--ro-bind", socketPath, isolatedSandboxProxySocket,
	)
	if mountTargetFile {
		opts = append(opts, "--dir", isolatedSandboxBinDir, "--ro-bind", targetResolved, sandboxTarget)
	}
	opts = append(opts,
		"--dir", "/home",
		"--bind", homeDir, isolatedSandboxHome,
		"--bind", workspaceDir, isolatedSandboxWorkspace,
		"--chdir", isolatedSandboxWorkspace,
		"--setenv", "HOME", isolatedSandboxHome,
		"--setenv", "PATH", isolatedSandboxPATH,
		"--setenv", "TMPDIR", "/tmp",
	)
	for _, entry := range callerEnv {
		key, val, _ := strings.Cut(entry, "=")
		opts = append(opts, "--setenv", key, val)
	}
	return opts
}

func writeUnlinkedBwrapArgs(dir string, opts []string) (*os.File, error) {
	file, err := os.CreateTemp(dir, "bwrap-args-*")
	if err != nil {
		return nil, fmt.Errorf("create bwrap args file: %w", err)
	}
	if err := os.Remove(file.Name()); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("unlink bwrap args file: %w", err)
	}
	for _, opt := range opts {
		if _, err := io.WriteString(file, opt); err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("write bwrap args: %w", err)
		}
		if _, err := file.Write([]byte{0}); err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("write bwrap args separator: %w", err)
		}
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("rewind bwrap args file: %w", err)
	}
	return file, nil
}

// RunIsolatedBridge runs inside Bubblewrap to bridge sandbox loopback proxy
// connections to the host-mounted Unix domain socket and execute the target CLI.
func RunIsolatedBridge(args []string) int {
	if len(args) < 3 || args[1] != "--" || args[0] == "" || args[2] == "" {
		_, _ = fmt.Fprintln(os.Stderr, "isolated dispatch bridge requires <proxy-socket> -- <target> [args...]")
		return 2
	}
	proxySocket := args[0]
	targetPath := args[2]
	targetArgs := args[3:]
	if err := verifyIsolatedBridgeEnvironment(proxySocket); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge refused to run outside verified isolation: %v\n", err)
		return 1
	}

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp4", "127.0.0.1:0")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge listen failed: %v\n", err)
		return 1
	}

	ctx, cancel := context.WithCancel(context.Background())
	var tracker connTracker
	closeBridge := func() {
		_ = tracker.closeAll(func() error {
			cancel()
			return listener.Close()
		})
	}

	tracker.wg.Add(1)
	go func() {
		defer tracker.wg.Done()
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		for {
			client, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			tracker.wg.Add(1)
			go func() {
				defer tracker.wg.Done()
				if !tracker.track(client) {
					_ = client.Close()
					return
				}
				defer func() {
					tracker.untrack(client)
					_ = client.Close()
				}()
				upstream, dialErr := dialer.DialContext(ctx, "unix", isolatedSandboxProxySocket)
				if dialErr != nil {
					return
				}
				if !tracker.track(upstream) {
					_ = upstream.Close()
					return
				}
				defer func() {
					tracker.untrack(upstream)
					_ = upstream.Close()
				}()
				tunnelStreams(client, client, upstream)
			}()
		}
	}()

	proxyURL := "http://" + listener.Addr().String()
	// #nosec G204,G702 -- targetPath is the trusted CLI path validated and bind-mounted by the host launcher.
	cmd := exec.CommandContext(context.Background(), targetPath, targetArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = bridgeChildEnv(os.Environ(), proxyURL)

	if err := cmd.Start(); err != nil {
		closeBridge()
		_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge start target failed: %v\n", err)
		return 1
	}

	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	sigDone := make(chan struct{})
	sigExited := make(chan struct{})
	go func() {
		defer close(sigExited)
		for {
			select {
			case sig := <-sigs:
				_ = cmd.Process.Signal(sig)
			case <-sigDone:
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	signal.Stop(sigs)
	close(sigDone)
	<-sigExited
	closeBridge()

	if waitErr == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if status.Exited() {
				return status.ExitStatus()
			}
			if status.Signaled() {
				return 128 + int(status.Signal())
			}
		}
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
	}
	_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge wait failed: %v\n", waitErr)
	return 1
}

func bridgeChildEnv(base []string, proxyURL string) []string {
	out := make([]string, 0, len(base)+6)
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(key) {
		case "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY":
			continue
		}
		out = append(out, entry)
	}
	return append(out,
		"HTTPS_PROXY="+proxyURL,
		"https_proxy="+proxyURL,
		"HTTP_PROXY="+proxyURL,
		"http_proxy="+proxyURL,
		"NO_PROXY=",
		"no_proxy=",
	)
}

// verifyIsolatedBridgeEnvironment confirms that RunIsolatedBridge is executing
// inside the launcher's Bubblewrap sandbox (PID/mount/network namespace, fixed
// sandbox paths, and live host proxy socket) before starting the target CLI.
func verifyIsolatedBridgeEnvironment(proxySocket string) error {
	if proxySocket != isolatedSandboxProxySocket {
		return fmt.Errorf("unexpected proxy socket path %q", proxySocket)
	}
	if os.Getpid() != 2 {
		return fmt.Errorf("expected isolated pid 2 inside Bubblewrap, got %d", os.Getpid())
	}
	exe, err := os.Readlink("/proc/self/exe")
	if err != nil || exe != isolatedSandboxBridgePath {
		return fmt.Errorf("bridge executable %q does not match sandbox mount %q", exe, isolatedSandboxBridgePath)
	}
	cwd, err := os.Getwd()
	if err != nil || cwd != isolatedSandboxWorkspace {
		return fmt.Errorf("working directory %q does not match sandbox workspace %q", cwd, isolatedSandboxWorkspace)
	}
	if home := os.Getenv("HOME"); home != isolatedSandboxHome {
		return fmt.Errorf("HOME %q does not match sandbox home %q", home, isolatedSandboxHome)
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return fmt.Errorf("inspect network namespace: %w", err)
	}
	if len(ifaces) != 1 || ifaces[0].Flags&net.FlagLoopback == 0 {
		return fmt.Errorf("expected loopback-only network namespace, found %d interface(s)", len(ifaces))
	}
	info, err := os.Lstat(isolatedSandboxProxySocket)
	if err != nil {
		return fmt.Errorf("stat proxy socket: %w", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("proxy path %q is not a Unix domain socket", isolatedSandboxProxySocket)
	}
	probe, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(context.Background(), "unix", isolatedSandboxProxySocket)
	if err != nil {
		return fmt.Errorf("connect to host proxy socket: %w", err)
	}
	_ = probe.Close()
	return nil
}

package agentdispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

// IsolatedBridgeCommand is the hidden internal `al` entrypoint executed inside
// Bubblewrap to bridge sandbox loopback proxy traffic to the host-mounted
// CONNECT proxy Unix socket before executing the target CLI.
const IsolatedBridgeCommand = "__isolated-dispatch-bridge"

type isolatedLaunchSpec struct {
	Path         string
	Args         []string
	Env          []string
	AllowedHosts []string
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer

	// Optional overrides for offline tests; nil/empty in production.
	bwrapPath   string
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

type isolatedLaunch struct {
	Cmd          *exec.Cmd
	HomeDir      string
	WorkspaceDir string

	releaseArgsOnce sync.Once
	releaseArgsFn   func() error

	closeOnce sync.Once
	closeErr  error
	closeFn   func() error
}

func (l *isolatedLaunch) releaseArgsFile() error {
	if l == nil || l.releaseArgsFn == nil {
		return nil
	}
	var err error
	l.releaseArgsOnce.Do(func() {
		err = l.releaseArgsFn()
	})
	return err
}

func (l *isolatedLaunch) Close() error {
	if l == nil {
		return nil
	}
	l.closeOnce.Do(func() {
		argsErr := l.releaseArgsFile()
		var closeErr error
		if l.closeFn != nil {
			closeErr = l.closeFn()
		}
		l.closeErr = errors.Join(argsErr, closeErr)
	})
	return l.closeErr
}

// Start launches the prepared isolated Bubblewrap command under ownedprocess
// group ownership. Callers must invoke wait to reap the child process group,
// proxy, and disposable home/workspace directories.
func (l *isolatedLaunch) Start(ctx context.Context) (func() error, error) {
	if l == nil || l.Cmd == nil {
		return nil, errors.New("isolated launch is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitOwned, err := ownedprocess.Start(ctx, l.Cmd)
	if err != nil {
		return nil, errors.Join(err, l.Close())
	}
	_ = l.releaseArgsFile()
	return func() error {
		runErr := waitOwned()
		closeErr := l.Close()
		if closeErr != nil {
			return errors.Join(runErr, closeErr)
		}
		return runErr
	}, nil
}

func validateIsolatedLaunchSpec(spec isolatedLaunchSpec) (map[string]struct{}, error) {
	if spec.Path == "" || strings.ContainsRune(spec.Path, 0) {
		return nil, errors.New("isolated dispatch requires a valid target executable path")
	}
	if strings.ContainsRune(spec.Path, filepath.Separator) && !filepath.IsAbs(spec.Path) {
		return nil, fmt.Errorf("isolated dispatch target path %q must be absolute or a bare executable name", spec.Path)
	}
	for _, arg := range spec.Args {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("isolated dispatch arguments must not contain NUL bytes")
		}
	}
	for _, entry := range spec.Env {
		if strings.ContainsRune(entry, 0) {
			return nil, errors.New("isolated dispatch environment entries must not contain NUL bytes")
		}
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("isolated dispatch environment entry %q must be KEY=VALUE", entry)
		}
		if isReservedIsolatedEnvKey(key) {
			return nil, fmt.Errorf("isolated dispatch environment entry %q cannot override sandbox-managed variable", key)
		}
	}
	allowed, err := normalizeAllowedHosts(spec.AllowedHosts)
	if err != nil {
		return nil, err
	}
	return allowed, nil
}

func isReservedIsolatedEnvKey(key string) bool {
	switch strings.ToUpper(key) {
	case "HOME", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY":
		return true
	default:
		return false
	}
}

// validateAllowedHost validates a single exact HTTPS hostname (no IP literals,
// wildcards, ports, paths, single-label names, or numeric TLDs) and returns
// its canonical lowercase ASCII form.
func validateAllowedHost(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("invalid allowed hostname %q", raw)
	}
	host := strings.ToLower(raw)
	if len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return "", fmt.Errorf("invalid allowed hostname %q", raw)
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return "", fmt.Errorf("allowed hostname %q must be a DNS name, not an IP address", raw)
	}
	if strings.ContainsAny(host, ":/@*?#[\\] \t\r\n") {
		return "", fmt.Errorf("invalid allowed hostname %q", raw)
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return "", fmt.Errorf("allowed hostname %q must be a fully qualified domain name", raw)
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("invalid allowed hostname %q", raw)
		}
		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return "", fmt.Errorf("invalid allowed hostname %q", raw)
			}
		}
	}
	tld := labels[len(labels)-1]
	hasLetter := false
	for i := range len(tld) {
		if tld[i] >= 'a' && tld[i] <= 'z' {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return "", fmt.Errorf("invalid allowed hostname %q", raw)
	}
	return host, nil
}

func normalizeAllowedHosts(hosts []string) (map[string]struct{}, error) {
	allowed := make(map[string]struct{}, len(hosts))
	for _, raw := range hosts {
		host, err := validateAllowedHost(raw)
		if err != nil {
			return nil, err
		}
		allowed[host] = struct{}{}
	}
	return allowed, nil
}

func isPathWithinDir(path string, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func needsIndividualTargetMount(targetResolved string) bool {
	return !isPathWithinDir(targetResolved, "/usr/bin") && !isPathWithinDir(targetResolved, "/bin")
}

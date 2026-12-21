package agentdispatch

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/quota"
)

// IsolatedBridgeCommand is the hidden `al` entrypoint that runs inside the
// Bubblewrap sandbox, where it relays the sandbox's loopback proxy address to
// the host's CONNECT proxy socket, bridges session MCP Unix sockets, approves
// attached Muse session MCP tools, and runs the target CLI.
const IsolatedBridgeCommand = "__isolated-dispatch-bridge"

const (
	isolatedSandboxHome      = "/home/agent"
	isolatedSandboxWorkspace = "/workspace"
	isolatedSandboxRunDir    = "/run/al-isolated"
	isolatedSandboxBridge    = isolatedSandboxRunDir + "/bridge"
	isolatedSandboxMCPDir    = isolatedSandboxRunDir + "/mcp"
	// Isolated dispatch turns cannot refresh OAuth tokens inside the sandbox;
	// align minimum remaining lifetime with the CLI dispatch wait window.
	isolatedDispatchMinRemaining = dispatchWaitTimeout

	isolatedBridgeFlagMCPSocket    = "--mcp-socket"
	isolatedBridgeFlagMuseMCPAllow = "--muse-mcp-allow"
)

// prepareIsolatedLaunch prepares an isolated sandbox command using the current
// platform's implementation (Linux Bubblewrap, or fail-closed error elsewhere).
var prepareIsolatedLaunch func(context.Context, isolatedLaunchSpec) (*exec.Cmd, func() error, error) = prepareIsolatedLaunchPlatform

// isolatedMount describes one host path mounted into the isolated sandbox.
type isolatedMount struct {
	HostPath    string
	SandboxPath string
	ReadWrite   bool
}

// isolatedMCPBridgeSpec binds one host-side `al __dispatch-session-mcp` wrapper
// to a per-server Unix socket exposed inside the isolated sandbox.
type isolatedMCPBridgeSpec struct {
	ServerName      string
	RunDir          string
	Executable      string
	SpecPath        string
	Digest          string
	VerifyHandshake bool
}

type isolatedLaunchSpec struct {
	// Login selects the host subscription login. Only the credential projected
	// from it enters the sandbox. A zero MinRemaining uses
	// isolatedDefaultMinRemaining; negative values fail closed.
	Login          quota.IsolatedCredentialRequest
	SkipCredential bool // True for local-only helpers like `muse serve` that need no provider auth.
	NoNetwork      bool // True for local-only helpers like `muse serve` (no CONNECT proxy).
	Path           string
	Args           []string
	Env            []string // Extra non-secret sandbox env vars; never inherits host env.
	PersistHomeDir string   // Optional private 0700 host dir bound RW at /home/agent (otherwise tmpfs).
	Mounts         []isolatedMount
	MCPBridges     []isolatedMCPBridgeSpec
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer

	// dialContext replaces the proxy's upstream dialer in offline tests.
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

func normalizeSandboxMode(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	switch trimmed {
	case "", SandboxHost:
		return SandboxHost, nil
	case SandboxIsolated:
		return SandboxIsolated, nil
	default:
		return "", exitError(ExitUsage, fmt.Sprintf("invalid --sandbox %q (supported: host, isolated)", raw))
	}
}

func validatePersistedSandbox(raw string) error {
	switch raw {
	case "", SandboxHost, SandboxIsolated:
		return nil
	default:
		return fmt.Errorf("unrecognized sandbox mode %q", raw)
	}
}

func effectiveSandbox(raw string) string {
	if raw == SandboxIsolated {
		return SandboxIsolated
	}
	return SandboxHost
}

func persistedSandbox(mode string) string {
	if mode == SandboxIsolated {
		return SandboxIsolated
	}
	return ""
}

// isolatedNeedsPersistHome reports whether an isolated conversation keeps a
// private per-conversation home directory across turns so `continue` can resume.
// Codex isolatedDynamicTools requires ephemeral: true and never persists rollouts.
func isolatedNeedsPersistHome(agent string) bool {
	return agent != AgentCodex
}

// isolatedHomeDurableStoreDir returns an out-of-workspace, owner-verified
// directory holding per-conversation isolated sandbox homes, cleaned up under
// session retention pruning.
func isolatedHomeDurableStoreDir(root string) (string, error) {
	var base string
	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		candidate := filepath.Join(cacheDir, "agent-layer", "dispatch-isolated-homes")
		if !pathWithinDir(candidate, root) {
			base = candidate
		}
	}
	if base == "" {
		base = filepath.Join(canonicalTempDir(), fmt.Sprintf("agent-layer-isolated-homes-%d", os.Getuid()))
	}
	if pathWithinDir(base, root) {
		return "", exitError(ExitConfig, "private isolated home store resolves inside repository workspace")
	}
	if err := ensureOwnedPrivateDir(base); err != nil {
		return "", wrapExitError(ExitConfig, "prepare private isolated home store", err)
	}
	if pathWithinDir(base, root) {
		return "", exitError(ExitConfig, "private isolated home store resolved inside repository workspace")
	}
	return base, nil
}

func ensurePrivateIsolatedHome(root string, homeID string) (string, error) {
	if err := parseUUID(homeID); err != nil {
		return "", exitError(ExitConfig, fmt.Sprintf("invalid isolated home identifier %q", homeID))
	}
	base, err := isolatedHomeDurableStoreDir(root)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, homeID)
	if err := ensureOwnedPrivateDir(dir); err != nil {
		return "", wrapExitError(ExitConfig, "prepare private isolated conversation home", err)
	}
	return dir, nil
}

func removePrivateIsolatedHome(root string, homeID string) error {
	if strings.TrimSpace(homeID) == "" {
		return nil
	}
	if err := parseUUID(homeID); err != nil {
		return exitError(ExitConfig, fmt.Sprintf("invalid isolated home identifier %q", homeID))
	}
	base, err := isolatedHomeDurableStoreDir(root)
	if err != nil {
		return err
	}
	dir := filepath.Join(base, homeID)
	if err := removeOverlayDir(dir); err != nil {
		return wrapExitError(ExitConfig, "remove private isolated conversation home", err)
	}
	return nil
}

func isolatedSandboxMCPSocketPath(serverName string) string {
	return isolatedSandboxMCPDir + "/" + serverName + ".sock"
}

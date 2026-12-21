package agentdispatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/quota"
)

// IsolatedBridgeCommand is the hidden `al` entrypoint that runs inside the
// Bubblewrap sandbox, where it relays the sandbox's loopback proxy address to
// the host's CONNECT proxy socket and runs the target CLI, relays one session
// MCP socket, or answers Muse's session MCP approval hook.
const IsolatedBridgeCommand = "__isolated-dispatch-bridge"

const (
	isolatedSandboxHome      = "/home/agent"
	isolatedSandboxWorkspace = "/workspace"
	isolatedSandboxRunDir    = "/run/al-isolated"
	isolatedSandboxBridge    = isolatedSandboxRunDir + "/bridge"
	isolatedSandboxMCPDir    = isolatedSandboxRunDir + "/mcp"
	isolatedHomesSubdir      = "isolated-homes"
	// The sandbox cannot refresh OAuth tokens, so the login must outlive the
	// CLI dispatch wait window.
	isolatedDispatchMinRemaining = dispatchWaitTimeout

	isolatedBridgeFlagMCPSocket    = "--mcp-socket"
	isolatedBridgeFlagMuseMCPAllow = "--muse-mcp-allow"
)

// isolatedMount binds one host path read-only into the sandbox.
type isolatedMount struct {
	HostPath    string
	SandboxPath string
}

// isolatedMCPBridge exposes one session MCP server inside the sandbox as a Unix
// socket served by the host `al __dispatch-session-mcp` wrapper, so its working
// directory, environment, process tracking, and handshake proof stay on the host.
type isolatedMCPBridge struct {
	ServerName string
	Executable string
	Args       []string
}

type isolatedLaunchSpec struct {
	// Login selects the host subscription login. Only the credential projected
	// from it enters the sandbox. A zero MinRemaining uses
	// isolatedDefaultMinRemaining; negative values fail closed.
	Login          quota.IsolatedCredentialRequest
	Offline        bool     // Local-only helper such as `muse serve`: no credential and no proxy.
	Path           string   // Absolute path or bare name of the trusted CLI.
	Args           []string // Arguments for the CLI.
	Env            []string // Extra non-secret sandbox variables; the host environment is never inherited.
	PersistHomeDir string   // Private host directory bound at the sandbox home; empty uses a tmpfs.
	Mounts         []isolatedMount
	MCPBridges     []isolatedMCPBridge
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer

	// dialContext replaces the proxy's upstream dialer in offline tests.
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// parseSandboxMode maps a requested sandbox to its persisted form: empty for
// the default host mode, SandboxIsolated otherwise.
func parseSandboxMode(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case "", SandboxHost:
		return "", nil
	case SandboxIsolated:
		return SandboxIsolated, nil
	}
	return "", exitError(ExitUsage, fmt.Sprintf("invalid --sandbox %q (supported: host, isolated)", raw))
}

// isolatedNeedsPersistHome reports whether an isolated conversation keeps a
// private home across turns so `continue` can resume. Isolated Codex threads
// are ephemeral and never persist.
func isolatedNeedsPersistHome(agent string) bool {
	return agent != AgentCodex
}

// setSandbox records the conversation's sandbox and, for an isolated provider
// that can resume, the private home its later turns reuse.
func (s *Session) setSandbox(root, workspaceRoot, sandbox, agent string) error {
	s.Sandbox = sandbox
	if sandbox != SandboxIsolated || !isolatedNeedsPersistHome(agent) {
		return nil
	}
	if s.IsolatedHomeID == "" {
		homeID, err := newUUID()
		if err != nil {
			return wrapExitError(ExitTargetFailure, "allocate isolated home identifier", err)
		}
		s.IsolatedHomeID = homeID
	}
	if s.IsolatedHomeDir == "" {
		homeDir, err := privateIsolatedHomeDirForRoots(root, workspaceRoot, s.IsolatedHomeID)
		if err != nil {
			return err
		}
		s.IsolatedHomeDir = homeDir
	}
	return nil
}

// privateIsolatedHomeDirForRoots returns a conversation's isolated home, kept
// beside its session MCP definitions in the owner-verified store outside both
// the config root and the active workspace root.
func privateIsolatedHomeDirForRoots(root, workspaceRoot, homeID string) (string, error) {
	if err := parseUUID(homeID); err != nil {
		return "", exitError(ExitConfig, fmt.Sprintf("invalid isolated home identifier %q", homeID))
	}
	base, err := sessionMCPDurableStoreDirForRoots(root, workspaceRoot)
	if err != nil {
		return "", err
	}
	canonicalBase, err := resolvePathThroughExistingAncestors(base)
	if err != nil {
		return "", wrapExitError(ExitConfig, "resolve isolated conversation home store", err)
	}
	homeDir := filepath.Join(canonicalBase, isolatedHomesSubdir, homeID)
	if pathWithinAnyRoot(homeDir, root, workspaceRoot) {
		return "", exitError(ExitConfig, "isolated conversation home resolves inside repository workspace")
	}
	return homeDir, nil
}

func validStoredIsolatedHomeDir(dir, homeID string) bool {
	clean := filepath.Clean(dir)
	return filepath.IsAbs(clean) &&
		filepath.Base(clean) == homeID &&
		filepath.Base(filepath.Dir(clean)) == isolatedHomesSubdir
}

// resolvePrivateIsolatedHomeDir returns the conversation's persisted isolated
// home path when recorded (so XDG_CACHE_HOME changes across invocations or
// pruning still locate the same home), validating it stays outside both root
// and workspaceRoot. Older mappings without storedDir fall back to deriving it.
func resolvePrivateIsolatedHomeDir(root, workspaceRoot, homeID, storedDir string) (string, error) {
	if err := parseUUID(homeID); err != nil {
		return "", exitError(ExitConfig, fmt.Sprintf("invalid isolated home identifier %q", homeID))
	}
	if strings.TrimSpace(storedDir) == "" {
		return privateIsolatedHomeDirForRoots(root, workspaceRoot, homeID)
	}
	clean := filepath.Clean(storedDir)
	if !validStoredIsolatedHomeDir(clean, homeID) {
		return "", exitError(ExitConfig, fmt.Sprintf("invalid isolated home directory %q", storedDir))
	}
	if pathWithinAnyRoot(clean, root, workspaceRoot) {
		return "", exitError(ExitConfig, fmt.Sprintf("isolated conversation home %q resolves inside repository workspace", storedDir))
	}
	return clean, nil
}

// isolatedSandboxMCPSocketPath returns a fixed-length Unix socket path inside
// the sandbox so valid 128-character server names never exceed Linux's 108-byte
// sun_path limit.
func isolatedSandboxMCPSocketPath(serverName string) string {
	sum := sha256.Sum256([]byte(serverName))
	return isolatedSandboxMCPDir + "/" + hex.EncodeToString(sum[:8]) + ".sock"
}

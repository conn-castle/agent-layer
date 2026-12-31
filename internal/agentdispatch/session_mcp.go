package agentdispatch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
)

// sessionMCPRuntimeRootFunc resolves the per-user private runtime root.
// Production always uses canonical /tmp independent of TMPDIR. Only TestMain
// replaces it, once before any test runs, to keep the suite hermetic.
var sessionMCPRuntimeRootFunc = defaultSessionMCPRuntimeRoot

// sessionMCPRuntimeRoot returns the per-user private runtime root under
// canonical /tmp, independent of caller or provider TMPDIR overrides.
// Per-invocation wrapper runtime state lives under /tmp rather than the
// workspace or ~/.cache so read-only provider sandboxes (such as Grok's
// GROK_SANDBOX=read-only, which allows /tmp writes while blocking repo and
// ~/.cache writes) can still execute the wrapper and record PID/PGID
// ownership and MCP handshake proofs consistently across Start, wrapper,
// Wait, Inspect, and Cancel processes.
func sessionMCPRuntimeRoot() string {
	return sessionMCPRuntimeRootFunc()
}

func defaultSessionMCPRuntimeRoot() string {
	return filepath.Join(fsutil.CanonicalTempDir(), fmt.Sprintf("agent-layer-dispatch-%d", os.Getuid()))
}

// sessionMCPRuntimeDirPath computes the private per-run directory path without
// creating any directories.
func sessionMCPRuntimeDirPath(runDir string) (string, error) {
	canonicalRunDir, err := fsutil.ResolveThroughExistingAncestors(runDir)
	if err != nil {
		return "", wrapExitError(ExitConfig, "resolve dispatch run directory", err)
	}
	return filepath.Join(sessionMCPRuntimeRoot(), "runs", privateStoreKey(canonicalRunDir)), nil
}

// ensureSessionMCPRuntimeDir creates and owner-verifies the private per-run
// directory hierarchy for runDir.
func ensureSessionMCPRuntimeDir(runDir string) (string, error) {
	rtDir, err := sessionMCPRuntimeDirPath(runDir)
	if err != nil {
		return "", err
	}
	if fsutil.MayBeWithin(rtDir, runDir) {
		return "", exitError(ExitConfig, "private session MCP runtime dir resolves inside dispatch run directory")
	}
	rtRoot := sessionMCPRuntimeRoot()
	runsDir := filepath.Join(rtRoot, "runs")
	for _, dir := range []string{rtRoot, runsDir, rtDir} {
		if err := fsutil.EnsureOwnedPrivateDir(dir); err != nil {
			return "", wrapExitError(ExitConfig, "prepare private session MCP runtime dir", err)
		}
	}
	if fsutil.MayBeWithin(rtDir, runDir) {
		return "", exitError(ExitConfig, "private session MCP runtime dir resolved inside dispatch run directory")
	}
	return rtDir, nil
}

func privateStoreKey(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// validateSessionMCPServersForProject checks target's session MCP capability
// before the servers themselves.
func validateSessionMCPServersForProject(project *config.ProjectConfig, target targetMeta, servers []SessionMCPServer) error {
	if len(servers) > 0 && !target.SessionMCPServersSupported {
		reason := target.SessionMCPServersReason
		if reason == "" {
			reason = "provider does not support isolated session-scoped MCP servers"
		}
		return exitError(ExitUsage, fmt.Sprintf("%s does not support session-scoped MCP servers: %s", target.Name, reason))
	}
	return sessionmcp.ValidateForProject(project, target.Name, servers)
}

// stageSessionMCPSpec stages servers in runDir's private runtime directory.
func stageSessionMCPSpec(runDir string, workDir string, baseEnv []string, servers []SessionMCPServer) (sessionmcp.Staged, error) {
	rtDir, err := ensureSessionMCPRuntimeDir(runDir)
	if err != nil {
		return sessionmcp.Staged{}, err
	}
	return sessionmcp.Stage(rtDir, workDir, baseEnv, servers)
}

// RunSessionMCPServerWithOptions runs the hidden `al __dispatch-session-mcp`
// wrapper for one server staged by the invocation in runDir.
func RunSessionMCPServerWithOptions(runDir string, serverName string, specPath string, digest string, verifyHandshake bool) error {
	if strings.TrimSpace(runDir) == "" || strings.TrimSpace(serverName) == "" || strings.TrimSpace(specPath) == "" || strings.TrimSpace(digest) == "" {
		return exitError(ExitUsage, "session MCP wrapper requires --run-dir, --server, --spec, and --digest")
	}
	if err := sessionmcp.ValidateServerName(serverName); err != nil {
		return err
	}
	rtDir, err := ensureSessionMCPRuntimeDir(runDir)
	if err != nil {
		return err
	}
	return sessionmcp.RunServer(rtDir, serverName, specPath, digest, verifyHandshake)
}

func checkSessionMCPHandshakesReady(runDir string, servers []string, expectedNonce string) (bool, []string, error) {
	if len(servers) == 0 {
		return true, nil, nil
	}
	rtDir, err := sessionMCPRuntimeDirPath(runDir)
	if err != nil {
		return false, nil, err
	}
	return sessionmcp.HandshakesReady(rtDir, servers, expectedNonce)
}

// closeAndTerminateSessionMCPProcesses fences any new session MCP wrapper
// starts for runDir and terminates every tracked session MCP process group,
// returning non-nil if any tracked group could not be proven stopped.
func closeAndTerminateSessionMCPProcesses(runDir string, grace time.Duration) error {
	if runDir == "" {
		return nil
	}
	rtDir, err := sessionMCPRuntimeDirPath(runDir)
	if err != nil {
		return err
	}
	return sessionmcp.CloseAndTerminate(rtDir, grace)
}

// sessionMCPProcessesStopped reports whether every tracked session MCP process
// group for runDir is provably dead (or its PID/PGID has been reused by an
// unrelated process).
func sessionMCPProcessesStopped(runDir string) bool {
	return trySessionMCPProcessesStoppedAndFenced(runDir, false)
}

func trySessionMCPProcessesStoppedAndFenced(runDir string, fence bool) bool {
	if runDir == "" {
		return true
	}
	rtDir, err := sessionMCPRuntimeDirPath(runDir)
	return err == nil && sessionmcp.Stopped(rtDir, fence)
}

// withRunLockIfDirExists serializes private session MCP runtime cleanup with
// run-record termination confirmation (which holds withRunLock while checking
// session-mcp-procs.json), preventing concurrent os.RemoveAll vs flock races
// (ENOTEMPTY on macOS APFS) when Cancel and the worker finalize concurrently.
func withRunLockIfDirExists(runDir string, fn func() error) error {
	info, err := os.Stat(runDir)
	if err != nil || !info.IsDir() {
		return fn()
	}
	return withRunLock(runDir, fn)
}

// removeSessionMCPArtifacts removes private staged session MCP specs and
// launch configs containing caller environment variables once the invocation is
// no longer launching, while preserving process tracking files until
// termination is confirmed.
func removeSessionMCPArtifacts(runDir string) error {
	if runDir == "" {
		return nil
	}
	rtDir, err := sessionMCPRuntimeDirPath(runDir)
	if err != nil {
		return err
	}
	return withRunLockIfDirExists(runDir, func() error {
		if _, statErr := os.Stat(rtDir); errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}
		var errs []error
		for _, name := range []string{sessionmcp.SpecFile, sessionmcp.ClaudeConfigFile, sessionSkillsClaudeFile} {
			path := filepath.Join(rtDir, name)
			if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				errs = append(errs, wrapExitError(ExitConfig, fmt.Sprintf("remove staged session artifact %s", path), rmErr))
			}
		}
		for _, subDir := range []string{sessionmcp.HandshakeDir, isolatedConfigSubdir} {
			if rmErr := removeOverlayDir(filepath.Join(rtDir, subDir)); rmErr != nil {
				errs = append(errs, wrapExitError(ExitConfig, fmt.Sprintf("remove session runtime directory %s", subDir), rmErr))
			}
		}
		return errors.Join(errs...)
	})
}

// removeSessionMCPRuntimeDir removes the entire private per-run session MCP
// runtime directory once termination is durably confirmed or during retention
// pruning.
func removeSessionMCPRuntimeDir(runDir string) error {
	if runDir == "" {
		return nil
	}
	rtDir, err := sessionMCPRuntimeDirPath(runDir)
	if err != nil {
		return err
	}
	return withRunLockIfDirExists(runDir, func() error {
		if err := removeOverlayDir(rtDir); err != nil {
			return wrapExitError(ExitConfig, "remove session MCP runtime directory", err)
		}
		return nil
	})
}

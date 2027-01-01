package agentdispatch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/internal/sessionruntime"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"
	"github.com/conn-castle/agent-layer/internal/config"
)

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

// RunSessionMCPServerWithOptions runs the hidden `al __dispatch-session-mcp`
// wrapper for one server staged by the invocation in runDir.
func RunSessionMCPServerWithOptions(runDir string, serverName string, specPath string, digest string, verifyHandshake bool) error {
	return sessionruntime.Root.RunServer(runDir, serverName, specPath, digest, verifyHandshake)
}

// withRunLockIfDirExists serializes private session MCP runtime cleanup with
// run-record termination confirmation (which holds withRunLock while checking
// session-mcp-procs.json), preventing concurrent os.RemoveAll vs flock races
// (ENOTEMPTY on macOS APFS) when Cancel and the worker finalize concurrently.
// Retention may already have removed the run; its runtime still needs cleanup.
func withRunLockIfDirExists(runDir string, fn func() error) error {
	err := withRunLock(runDir, fn)
	if errors.Is(err, errDispatchRunNotFound) {
		return fn()
	}
	return err
}

// removeSessionMCPArtifacts removes private staged session MCP specs and
// launch configs containing caller environment variables once the invocation is
// no longer launching, while preserving process tracking files until
// termination is confirmed.
func removeSessionMCPArtifacts(runDir string) error {
	if runDir == "" {
		return nil
	}
	rtDir, err := sessionruntime.Root.Dir(runDir)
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
	rtDir, err := sessionruntime.Root.Dir(runDir)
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

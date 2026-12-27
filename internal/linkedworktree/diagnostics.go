package linkedworktree

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/gitrepo"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

type osFS struct{}

func (osFS) Lstat(name string) (os.FileInfo, error)     { return os.Lstat(name) }
func (osFS) Stat(name string) (os.FileInfo, error)      { return os.Stat(name) }
func (osFS) Readlink(name string) (string, error)       { return os.Readlink(name) }
func (osFS) ReadDir(name string) ([]os.DirEntry, error) { return os.ReadDir(name) }

// InspectWarnings checks read-only linked-worktree health
// conditions for al doctor: every working/cache entry `al sync` would refuse to
// overwrite (non-empty local directories, unmanaged files, and dangling or
// misdirected symlinks) and missing ignore coverage for shared storage.
func InspectWarnings(configRoot, workspaceRoot string) []warnings.Warning {
	if !IsLinked(configRoot, workspaceRoot) {
		return nil
	}
	fsys := osFS{}
	conflict := func(relPath, message, fix string) warnings.Warning {
		return warnings.Warning{
			Code: warnings.CodeLinkedWorktreeSharedStorageConflict, Subject: relPath,
			Message: message, Fix: fix,
			Source: warnings.SourceInternal, Severity: warnings.SeverityWarning,
		}
	}
	var out []warnings.Warning
	var emptyDirs []string
	wsAgentLayer := filepath.Join(workspaceRoot, ".agent-layer")
	_, wsExists, wsErr := fsutil.InspectRealDirectory(fsys.Lstat, wsAgentLayer)
	wsValid := wsErr == nil
	if !wsValid {
		if wsExists {
			out = append(out, conflict(".agent-layer", fmt.Sprintf(messages.WarningsLinkedWorktreeAgentLayerInvalidFmt, wsAgentLayer), messages.WarningsLinkedWorktreeSharedStorageReplaceFix))
		} else {
			out = append(out, conflict(".agent-layer", fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageUnreadableFmt, wsAgentLayer, wsErr), messages.WarningsLinkedWorktreeSharedStorageUnreadableFix))
		}
	}
	for _, relPath := range SharedDirs {
		linkPath := filepath.Join(workspaceRoot, filepath.FromSlash(relPath))
		mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
		mainInfo, mainExists, mainErr := fsutil.InspectRealDirectory(fsys.Lstat, mainDir)
		if mainErr != nil {
			if mainExists {
				out = append(out, conflict(relPath, fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageMainInvalidFmt, mainDir), messages.WarningsLinkedWorktreeSharedStorageMainInvalidFix))
			} else {
				out = append(out, conflict(relPath, fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageUnreadableFmt, mainDir, mainErr), messages.WarningsLinkedWorktreeSharedStorageUnreadableFix))
			}
			continue
		}
		if !wsValid {
			continue
		}
		state, err := ClassifySharedEntry(fsys, linkPath, mainDir, mainInfo)
		if err != nil {
			out = append(out, conflict(relPath, fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageUnreadableFmt, linkPath, err), messages.WarningsLinkedWorktreeSharedStorageUnreadableFix))
			continue
		}
		if message, fix, ok := state.Conflict(linkPath, mainDir); ok {
			out = append(out, conflict(relPath, message, fix))
		}
		if state == SharedEntryEmptyDir {
			emptyDirs = append(emptyDirs, relPath)
		}
	}
	if w := GitignoreWarning(configRoot, workspaceRoot, emptyDirs...); w != nil {
		out = append(out, *w)
	}
	return out
}

// GitignoreWarning reports when workspaceRoot's effective ignore rules do not
// cover the shared-storage links. emptyDirs names existing empty directories
// whose rules must also match the link that will replace them.
func GitignoreWarning(configRoot, workspaceRoot string, emptyDirs ...string) *warnings.Warning {
	runner, err := gitrepo.NewRunner(nil)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ignored, err := runner.IgnoredWorktreePaths(ctx, workspaceRoot, SharedDirs)
	if err != nil {
		return nil
	}
	if ignored {
		for _, path := range emptyDirs {
			pattern, err := runner.WorktreeIgnorePattern(ctx, workspaceRoot, path)
			if err == nil && strings.HasSuffix(pattern, "/") {
				// An ignored parent covers the future link as well. A rule
				// that only matches the storage directory cannot confirm that.
				pattern, err = runner.WorktreeIgnorePattern(ctx, workspaceRoot, filepath.Dir(path))
			}
			if err != nil || pattern == "" {
				ignored = false
				break
			}
		}
	}
	if ignored {
		return nil
	}
	return &warnings.Warning{
		Code: warnings.CodeLinkedWorktreeGitignoreOutdated, Subject: ".gitignore",
		Message: fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFmt, workspaceRoot),
		Fix:     fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFixFmt, configRoot),
		Source:  warnings.SourceInternal, Severity: warnings.SeverityWarning,
	}
}

// AntigravityHTTPMCPWarnings reports any enabled Antigravity HTTP MCP
// servers that reference ${AL_REPO_ROOT} when running in a linked Git worktree,
// since Antigravity's shared .agy/mcp_config.json cannot vary HTTP URLs or
// headers per worktree.
func AntigravityHTTPMCPWarnings(project *config.ProjectConfig) []warnings.Warning {
	if project == nil || !project.IsLinkedWorktree() || !config.IsAgentEnabled(project.Config.Agents.Antigravity.Enabled) {
		return nil
	}
	var out []warnings.Warning
	for _, server := range project.Config.MCP.Servers {
		if !server.EnabledOnHost() || !server.AppliesToClient(projection.ClientAntigravity) {
			continue
		}
		if server.Transport != config.TransportHTTP || !projection.ServerReferencesRepoRoot(server) {
			continue
		}
		out = append(out, warnings.Warning{
			Code:     warnings.CodeLinkedWorktreeAntigravityHTTPMCP,
			Subject:  server.ID,
			Message:  fmt.Sprintf(messages.WarningsLinkedWorktreeAntigravityHTTPMCPFmt, server.ID),
			Fix:      messages.WarningsLinkedWorktreeAntigravityHTTPMCPFix,
			Source:   warnings.SourceInternal,
			Severity: warnings.SeverityWarning,
		})
	}
	return out
}

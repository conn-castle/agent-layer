// Package linkedworktree provides read-only diagnostics shared by doctor and sync.
package linkedworktree

import (
	"context"
	"errors"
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
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

// FS provides the filesystem reads needed to inspect shared storage.
type FS interface {
	Lstat(name string) (os.FileInfo, error)
	Stat(name string) (os.FileInfo, error)
	Readlink(name string) (string, error)
	ReadDir(name string) ([]os.DirEntry, error)
}

type osFS struct{}

func (osFS) Lstat(name string) (os.FileInfo, error)     { return os.Lstat(name) }
func (osFS) Stat(name string) (os.FileInfo, error)      { return os.Stat(name) }
func (osFS) Readlink(name string) (string, error)       { return os.Readlink(name) }
func (osFS) ReadDir(name string) ([]os.DirEntry, error) { return os.ReadDir(name) }

// SharedDirs returns the project-relative directories shared with the main checkout.
func SharedDirs() []string {
	return []string{projectpaths.Working, projectpaths.Cache}
}

// IsLinked reports whether workspaceRoot is a checkout other than configRoot.
func IsLinked(configRoot, workspaceRoot string) bool {
	return configRoot != "" && workspaceRoot != "" && filepath.Clean(configRoot) != filepath.Clean(workspaceRoot)
}

// EntryState describes how sync can handle a shared storage path.
type EntryState int

// Safe shared storage states.
const (
	Missing  EntryState = iota // Sync can create the link.
	Linked                     // Already points to main.
	EmptyDir                   // Sync can replace this directory.
)

// Conflict describes an entry sync refuses to overwrite.
type Conflict struct {
	Message, Fix string
}

func (c *Conflict) Error() string { return c.Message + " " + c.Fix }

// InspectEntry reports a Conflict for unsafe entries. Only preflight and
// doctor may set allowMissingMain, because sync creates mainDir after them.
func InspectEntry(fsys FS, linkPath, mainDir string, allowMissingMain bool) (EntryState, error) {
	info, err := fsys.Lstat(linkPath)
	if errors.Is(err, os.ErrNotExist) {
		return Missing, nil
	}
	if err != nil {
		return Missing, fmt.Errorf("inspect linked worktree shared storage %s: %w", linkPath, err)
	}
	conflict := func(format, fix string) error {
		return &Conflict{fmt.Sprintf(format, linkPath, mainDir), fix}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if sharedLinkTargetsMain(fsys, linkPath, mainDir, allowMissingMain) {
			return Linked, nil
		}
		return Missing, conflict(messages.WarningsLinkedWorktreeSharedStorageSymlinkFmt, messages.WarningsLinkedWorktreeSharedStorageReplaceFix)
	}
	if !info.IsDir() {
		return Missing, conflict(messages.WarningsLinkedWorktreeSharedStorageFileFmt, messages.WarningsLinkedWorktreeSharedStorageReplaceFix)
	}
	entries, err := fsys.ReadDir(linkPath)
	if err != nil {
		return Missing, fmt.Errorf("read linked worktree directory %s: %w", linkPath, err)
	}
	if len(entries) > 0 {
		return Missing, conflict(messages.WarningsLinkedWorktreeSharedStorageConflictFmt, messages.WarningsLinkedWorktreeSharedStorageConflictFix)
	}
	return EmptyDir, nil
}

func sharedLinkTargetsMain(fsys FS, linkPath, mainDir string, allowMissingMain bool) bool {
	// Inspect mainDir here rather than trusting the caller's earlier look, so a
	// symlink that has since replaced it is refused before sync writes.
	mainInfo, mainExists, err := fsutil.InspectRealDirectory(fsys.Lstat, mainDir)
	if err != nil {
		return false
	}
	if mainExists {
		targetInfo, statErr := fsys.Stat(linkPath)
		return statErr == nil && os.SameFile(targetInfo, mainInfo)
	}
	if !allowMissingMain {
		return false
	}
	target, err := fsys.Readlink(linkPath)
	if err != nil || target == "" {
		return false
	}
	if !filepath.IsAbs(target) {
		// Cleaning a path like missing/../cache could turn a broken link into a match.
		target = strings.TrimRight(filepath.Dir(linkPath), string(os.PathSeparator)) + string(os.PathSeparator) + target
	}
	return providerhome.SamePath(target, mainDir)
}

func warning(code, subject, message, fix string) warnings.Warning {
	return warnings.Warning{
		Code: code, Subject: subject, Message: message, Fix: fix,
		Source: warnings.SourceInternal, Severity: warnings.SeverityWarning,
	}
}

// InspectWarnings reports shared storage conflicts and missing ignore coverage.
func InspectWarnings(configRoot, workspaceRoot string) []warnings.Warning {
	if !IsLinked(configRoot, workspaceRoot) {
		return nil
	}
	var out []warnings.Warning
	var emptyDirs []string
	conflict := func(subject, message, fix string) {
		out = append(out, warning(warnings.CodeLinkedWorktreeSharedStorageConflict, subject, message, fix))
	}
	unreadable := func(subject, path string, err error) {
		conflict(subject, fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageUnreadableFmt, path, err), messages.WarningsLinkedWorktreeSharedStorageUnreadableFix)
	}
	inspectDir := func(subject, path, invalid, fix string) (bool, error) {
		_, exists, err := fsutil.InspectRealDirectory(os.Lstat, path)
		if err != nil {
			if exists {
				conflict(subject, fmt.Sprintf(invalid, path), fix)
			} else {
				unreadable(subject, path, err)
			}
		}
		return exists, err
	}

	parentExists, parentErr := inspectDir(".agent-layer", filepath.Join(workspaceRoot, ".agent-layer"),
		messages.WarningsLinkedWorktreeAgentLayerInvalidFmt, messages.WarningsLinkedWorktreeSharedStorageReplaceFix)
	for _, rel := range SharedDirs() {
		mainDir := filepath.Join(configRoot, rel)
		_, err := inspectDir(rel, mainDir,
			messages.WarningsLinkedWorktreeSharedStorageMainInvalidFmt, messages.WarningsLinkedWorktreeSharedStorageMainInvalidFix)
		if err != nil || parentErr != nil || !parentExists {
			continue
		}
		link := filepath.Join(workspaceRoot, rel)
		state, err := InspectEntry(osFS{}, link, mainDir, true)
		if c, ok := errors.AsType[*Conflict](err); ok {
			conflict(rel, c.Message, c.Fix)
		} else if err != nil {
			unreadable(rel, link, err)
		} else if state == EmptyDir {
			emptyDirs = append(emptyDirs, rel)
		}
	}
	if w := GitignoreWarning(configRoot, workspaceRoot, emptyDirs...); w != nil {
		out = append(out, *w)
	}
	return out
}

// IgnoredPaths checks Git's effective rules for sync outputs. Empty directories
// must also be ignored after sync replaces them with symlinks.
func IgnoredPaths(ctx context.Context, workspaceRoot string, paths []string, emptyDirs ...string) (bool, error) {
	runner, err := gitrepo.NewRunner(nil)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ignored, err := runner.IgnoredWorktreePaths(ctx, workspaceRoot, paths)
	if err != nil || !ignored {
		return false, err
	}
	for _, path := range emptyDirs {
		pattern, err := runner.WorktreeIgnorePattern(ctx, workspaceRoot, path)
		if err == nil && strings.HasSuffix(pattern, "/") {
			// A directory-only rule suffices only if the parent is ignored.
			pattern, err = runner.WorktreeIgnorePattern(ctx, workspaceRoot, filepath.Dir(path))
		}
		if err != nil || pattern == "" {
			// Unconfirmed coverage counts as missing so the warning still appears.
			return false, nil
		}
	}
	return true, nil
}

// GitignoreWarning reports missing ignore coverage for shared storage links.
func GitignoreWarning(configRoot, workspaceRoot string, emptyDirs ...string) *warnings.Warning {
	ignored, err := IgnoredPaths(context.Background(), workspaceRoot, SharedDirs(), emptyDirs...)
	if err != nil || ignored {
		return nil
	}
	w := warning(warnings.CodeLinkedWorktreeGitignoreOutdated, ".gitignore",
		fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFmt, workspaceRoot),
		fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFixFmt, configRoot))
	return &w
}

// AntigravityHTTPMCPWarnings flags per-worktree URLs and headers in
// Antigravity's shared MCP config.
func AntigravityHTTPMCPWarnings(project *config.ProjectConfig) []warnings.Warning {
	if !project.IsLinkedWorktree() || !config.IsAgentEnabled(project.Config.Agents.Antigravity.Enabled) {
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
		out = append(out, warning(warnings.CodeLinkedWorktreeAntigravityHTTPMCP, server.ID,
			fmt.Sprintf(messages.WarningsLinkedWorktreeAntigravityHTTPMCPFmt, server.ID),
			messages.WarningsLinkedWorktreeAntigravityHTTPMCPFix))
	}
	return out
}

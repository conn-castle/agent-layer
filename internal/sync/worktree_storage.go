package sync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

var linkedWorktreeSharedDirs = []string{
	projectpaths.Working,
	projectpaths.Cache,
}

// syncLinkedWorktreeSharedStorage ensures <workspaceRoot>/.agent-layer/working
// and <workspaceRoot>/.agent-layer/cache symlink to the validated real
// directories in <configRoot>/.agent-layer/. Pre-existing non-empty real
// directories, unmanaged symlinks, and regular files are preserved untouched
// and fail loudly with an actionable conflict so neither quiet launches nor
// dispatch proceed without shared storage.
func syncLinkedWorktreeSharedStorage(sys System, configRoot, workspaceRoot string) error {
	mainAgentLayer := filepath.Join(configRoot, ".agent-layer")
	mainALInfo, err := sys.Lstat(mainAgentLayer)
	if err != nil {
		return fmt.Errorf("inspect main checkout .agent-layer %s: %w", mainAgentLayer, err)
	}
	if mainALInfo.Mode()&os.ModeSymlink != 0 || !mainALInfo.IsDir() {
		return fmt.Errorf("main checkout %s must be a real directory, not a symlink or file", mainAgentLayer)
	}

	wtAgentLayer := filepath.Join(workspaceRoot, ".agent-layer")
	if err := ensureRealDirectory(sys, wtAgentLayer); err != nil {
		return fmt.Errorf("prepare worktree .agent-layer %s: %w", wtAgentLayer, err)
	}

	for _, relPath := range linkedWorktreeSharedDirs {
		mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
		if err := ensureRealDirectory(sys, mainDir); err != nil {
			return fmt.Errorf("prepare main shared storage %s: %w", mainDir, err)
		}
		canonicalTarget, err := filepath.EvalSymlinks(mainDir)
		if err != nil {
			return fmt.Errorf("resolve main shared storage %s: %w", mainDir, err)
		}
		canonicalTarget = filepath.Clean(canonicalTarget)
		mainInfo, err := sys.Stat(canonicalTarget)
		if err != nil || !mainInfo.IsDir() {
			return fmt.Errorf("main shared storage %s is not an accessible directory", canonicalTarget)
		}

		linkPath := filepath.Join(workspaceRoot, filepath.FromSlash(relPath))
		if err := publishLinkedWorktreeSharedLink(sys, linkPath, canonicalTarget, mainInfo); err != nil {
			return err
		}
	}
	return nil
}

func ensureRealDirectory(sys System, dir string) error {
	info, err := sys.Lstat(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		if err := sys.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		info, err = sys.Lstat(dir)
		if err != nil {
			return err
		}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s must be a real directory, not a symlink or file", dir)
	}
	return nil
}

func publishLinkedWorktreeSharedLink(sys System, linkPath, canonicalTarget string, mainInfo os.FileInfo) error {
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		info, err := sys.Lstat(linkPath)
		if err != nil {
			if !os.IsNotExist(err) {
				return fmt.Errorf("inspect linked worktree shared storage %s: %w", linkPath, err)
			}
			if symlinkErr := sys.Symlink(canonicalTarget, linkPath); symlinkErr != nil {
				if errors.Is(symlinkErr, os.ErrExist) {
					continue
				}
				return fmt.Errorf("link %s -> %s: %w", linkPath, canonicalTarget, symlinkErr)
			}
			return nil
		}

		if info.Mode()&os.ModeSymlink != 0 {
			targetInfo, statErr := sys.Stat(linkPath)
			if statErr == nil && os.SameFile(targetInfo, mainInfo) {
				return nil
			}
			return fmt.Errorf("refusing to overwrite unmanaged or dangling symlink at %s (expected target %s)", linkPath, canonicalTarget)
		}

		if info.IsDir() {
			entries, readErr := sys.ReadDir(linkPath)
			if readErr != nil {
				return fmt.Errorf("read linked worktree directory %s: %w", linkPath, readErr)
			}
			if len(entries) > 0 {
				return linkedWorktreeSharedStorageConflictError(linkPath, canonicalTarget)
			}
			if removeErr := sys.Remove(linkPath); removeErr != nil {
				if os.IsNotExist(removeErr) {
					continue
				}
				// Directory may have become non-empty concurrently; re-check before failing.
				if reEntries, reErr := sys.ReadDir(linkPath); reErr == nil && len(reEntries) > 0 {
					return linkedWorktreeSharedStorageConflictError(linkPath, canonicalTarget)
				}
				return fmt.Errorf("remove empty directory %s before linking shared storage: %w", linkPath, removeErr)
			}
			if symlinkErr := sys.Symlink(canonicalTarget, linkPath); symlinkErr != nil {
				if errors.Is(symlinkErr, os.ErrExist) {
					continue
				}
				return fmt.Errorf("link %s -> %s: %w", linkPath, canonicalTarget, symlinkErr)
			}
			return nil
		}

		return fmt.Errorf("refusing to overwrite unmanaged file at %s (expected shared storage link to %s)", linkPath, canonicalTarget)
	}
	return fmt.Errorf("could not publish shared storage link at %s after concurrent modifications", linkPath)
}

func linkedWorktreeSharedStorageConflictError(linkPath, mainTarget string) error {
	return fmt.Errorf("%s %s", fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageConflictFmt, linkPath, mainTarget), messages.WarningsLinkedWorktreeSharedStorageConflictFix)
}

func linkedWorktreeSharedStorageConflictWarning(relPath, linkPath, mainTarget string) warnings.Warning {
	return warnings.Warning{
		Code:     warnings.CodeLinkedWorktreeSharedStorageConflict,
		Subject:  relPath,
		Message:  fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageConflictFmt, linkPath, mainTarget),
		Fix:      messages.WarningsLinkedWorktreeSharedStorageConflictFix,
		Source:   warnings.SourceInternal,
		Severity: warnings.SeverityWarning,
	}
}

func linkedWorktreeGitignoreOutdatedWarning(configRoot string) warnings.Warning {
	return warnings.Warning{
		Code:     warnings.CodeLinkedWorktreeGitignoreOutdated,
		Subject:  ".agent-layer/gitignore.block",
		Message:  fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFmt, configRoot),
		Fix:      fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFixFmt, configRoot),
		Source:   warnings.SourceInternal,
		Severity: warnings.SeverityWarning,
	}
}

// LinkedWorktreeGitignoreCoversSharedStorage reports whether the active
// gitignore rules ignore symlinked .agent-layer/working and .agent-layer/cache
// entries in a linked worktree.
func LinkedWorktreeGitignoreCoversSharedStorage(block string, worktreeInnerGitignore []byte) bool {
	hasBlockPattern := func(pattern string) bool {
		return hasActiveGitignoreLine(block, pattern)
	}
	if hasBlockPattern("/.agent-layer/") {
		return true
	}
	if hasBlockPattern("/.agent-layer/working") && hasBlockPattern("/.agent-layer/cache") {
		return true
	}
	if len(worktreeInnerGitignore) > 0 {
		inner := string(worktreeInnerGitignore)
		workingCovered := hasActiveGitignoreLine(inner, "/working") || hasActiveGitignoreLine(inner, "working")
		cacheCovered := hasActiveGitignoreLine(inner, "/cache") || hasActiveGitignoreLine(inner, "cache")
		if workingCovered && cacheCovered {
			return true
		}
	}
	return false
}

func hasActiveGitignoreLine(content string, pattern string) bool {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if trimmed == pattern {
			return true
		}
	}
	return false
}

// InspectLinkedWorktreeWarnings checks read-only linked-worktree health
// conditions (non-empty local working/cache directories and pre-upgrade
// gitignore rules in main) for al doctor.
func InspectLinkedWorktreeWarnings(configRoot, workspaceRoot string) []warnings.Warning {
	if configRoot == "" || workspaceRoot == "" || filepath.Clean(configRoot) == filepath.Clean(workspaceRoot) {
		return nil
	}
	var out []warnings.Warning
	for _, relPath := range linkedWorktreeSharedDirs {
		linkPath := filepath.Join(workspaceRoot, filepath.FromSlash(relPath))
		info, err := os.Lstat(linkPath)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		entries, err := os.ReadDir(linkPath)
		if err == nil && len(entries) > 0 {
			mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
			out = append(out, linkedWorktreeSharedStorageConflictWarning(relPath, linkPath, mainDir))
		}
	}

	blockPath := filepath.Join(configRoot, ".agent-layer", "gitignore.block")
	if blockBytes, err := os.ReadFile(blockPath); err == nil { // #nosec G304 -- configRoot is the resolved project config root.
		innerBytes, _ := os.ReadFile(filepath.Join(workspaceRoot, ".agent-layer", ".gitignore")) // #nosec G304 -- workspaceRoot is the resolved project workspace root.
		if !LinkedWorktreeGitignoreCoversSharedStorage(string(blockBytes), innerBytes) {
			out = append(out, linkedWorktreeGitignoreOutdatedWarning(configRoot))
		}
	}
	return out
}

// EnsureWorkspacePathContained verifies that targetPath lies strictly inside
// workspaceRoot and does not traverse any symlink or non-directory ancestor
// between workspaceRoot and targetPath. When allowLeafSymlink is false, a
// symlink at targetPath itself is also rejected.
func EnsureWorkspacePathContained(sys System, workspaceRoot, targetPath string, allowLeafSymlink bool) error {
	return ensureWorkspacePathContained(sys, workspaceRoot, targetPath, allowLeafSymlink)
}

func ensureWorkspacePathContained(sys System, workspaceRoot, targetPath string, allowLeafSymlink bool) error {
	root := filepath.Clean(workspaceRoot)
	target := filepath.Clean(targetPath)
	if !strings.HasPrefix(target, root+string(os.PathSeparator)) {
		return fmt.Errorf("workspace output path %s is outside workspace %s", target, root)
	}
	for dir := filepath.Dir(target); dir != root; dir = filepath.Dir(dir) {
		info, err := sys.Lstat(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf(messages.InstallFailedStatFmt, dir, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("refusing to write or clean %s: parent %s is a symlink or not a directory", target, dir)
		}
	}
	if !allowLeafSymlink {
		info, err := sys.Lstat(target)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf(messages.InstallFailedStatFmt, target, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write or clean %s: path is a symlink", target)
		}
	}
	return nil
}

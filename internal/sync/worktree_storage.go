package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

var linkedWorktreeSharedDirs = []string{projectpaths.Working, projectpaths.Cache}

// syncLinkedWorktreeSharedStorage links <workspaceRoot>/.agent-layer/working
// and <workspaceRoot>/.agent-layer/cache to main's directories, refusing to
// overwrite non-empty local directories or unexpected files/symlinks.
func syncLinkedWorktreeSharedStorage(sys System, configRoot, workspaceRoot string) error {
	if _, err := ensureRealDirectory(sys, filepath.Join(workspaceRoot, ".agent-layer")); err != nil {
		return fmt.Errorf("prepare worktree .agent-layer: %w", err)
	}
	for _, relPath := range linkedWorktreeSharedDirs {
		mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
		mainInfo, err := ensureRealDirectory(sys, mainDir)
		if err != nil {
			return fmt.Errorf("prepare main shared storage %s: %w", mainDir, err)
		}
		canonicalTarget, err := filepath.EvalSymlinks(mainDir)
		if err != nil {
			return fmt.Errorf("resolve main shared storage %s: %w", mainDir, err)
		}
		if err := publishLinkedWorktreeSharedLink(sys, filepath.Join(workspaceRoot, filepath.FromSlash(relPath)), filepath.Clean(canonicalTarget), mainInfo); err != nil {
			return err
		}
	}
	return nil
}

func ensureRealDirectory(sys System, dir string) (os.FileInfo, error) {
	info, err := sys.Lstat(dir)
	if os.IsNotExist(err) {
		if mkErr := sys.MkdirAll(dir, 0o755); mkErr != nil {
			return nil, mkErr
		}
		info, err = sys.Lstat(dir)
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("%s must be a real directory, not a symlink or file", dir)
	}
	return info, nil
}

func publishLinkedWorktreeSharedLink(sys System, linkPath, canonicalTarget string, mainInfo os.FileInfo) error {
	info, err := sys.Lstat(linkPath)
	if os.IsNotExist(err) {
		return sys.Symlink(canonicalTarget, linkPath)
	}
	if err != nil {
		return fmt.Errorf("inspect linked worktree shared storage %s: %w", linkPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if targetInfo, statErr := sys.Stat(linkPath); statErr == nil && os.SameFile(targetInfo, mainInfo) {
			return nil
		}
		return fmt.Errorf("refusing to overwrite unmanaged or dangling symlink at %s (expected target %s)", linkPath, canonicalTarget)
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing to overwrite unmanaged file at %s (expected shared storage link to %s)", linkPath, canonicalTarget)
	}
	entries, err := sys.ReadDir(linkPath)
	if err != nil {
		return fmt.Errorf("read linked worktree directory %s: %w", linkPath, err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s %s", fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageConflictFmt, linkPath, canonicalTarget), messages.WarningsLinkedWorktreeSharedStorageConflictFix)
	}
	if err := sys.Remove(linkPath); err != nil {
		return fmt.Errorf("remove empty directory %s before linking shared storage: %w", linkPath, err)
	}
	return sys.Symlink(canonicalTarget, linkPath)
}

func linkedWorktreeGitignoreOutdatedWarning(configRoot string) warnings.Warning {
	return warnings.Warning{
		Code: warnings.CodeLinkedWorktreeGitignoreOutdated, Subject: ".agent-layer/gitignore.block",
		Message: fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFmt, configRoot),
		Fix:     fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFixFmt, configRoot),
		Source:  warnings.SourceInternal, Severity: warnings.SeverityWarning,
	}
}

// LinkedWorktreeGitignoreCoversSharedStorage reports whether the active
// gitignore rules ignore symlinked .agent-layer/working and .agent-layer/cache
// entries in a linked worktree.
func LinkedWorktreeGitignoreCoversSharedStorage(block string, worktreeInnerGitignore []byte) bool {
	if hasActiveGitignoreLine(block, "/.agent-layer/") ||
		(hasActiveGitignoreLine(block, "/.agent-layer/working") && hasActiveGitignoreLine(block, "/.agent-layer/cache")) {
		return true
	}
	inner := string(worktreeInnerGitignore)
	return (hasActiveGitignoreLine(inner, "/working") || hasActiveGitignoreLine(inner, "working")) &&
		(hasActiveGitignoreLine(inner, "/cache") || hasActiveGitignoreLine(inner, "cache"))
}

func hasActiveGitignoreLine(content, pattern string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == pattern {
			return true
		}
	}
	return false
}

// InspectLinkedWorktreeWarnings checks read-only linked-worktree health
// conditions (non-empty local working/cache directories and outdated gitignore
// rules in main) for al doctor.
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
		if entries, err := os.ReadDir(linkPath); err == nil && len(entries) > 0 {
			mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
			out = append(out, warnings.Warning{
				Code: warnings.CodeLinkedWorktreeSharedStorageConflict, Subject: relPath,
				Message: fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageConflictFmt, linkPath, mainDir),
				Fix:     messages.WarningsLinkedWorktreeSharedStorageConflictFix,
				Source:  warnings.SourceInternal, Severity: warnings.SeverityWarning,
			})
		}
	}
	if blockBytes, err := os.ReadFile(filepath.Join(configRoot, ".agent-layer", "gitignore.block")); err == nil { // #nosec G304 -- configRoot is resolved project config root.
		innerBytes, _ := os.ReadFile(filepath.Join(workspaceRoot, ".agent-layer", ".gitignore")) // #nosec G304 -- workspaceRoot is resolved project workspace root.
		if !LinkedWorktreeGitignoreCoversSharedStorage(string(blockBytes), innerBytes) {
			out = append(out, linkedWorktreeGitignoreOutdatedWarning(configRoot))
		}
	}
	return out
}

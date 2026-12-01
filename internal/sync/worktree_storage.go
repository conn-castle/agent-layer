package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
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

func inspectRealDirectory(sys System, dir string) (os.FileInfo, bool, error) {
	info, err := sys.Lstat(dir)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, true, fmt.Errorf("%s must be a real directory, not a symlink or file", dir)
	}
	return info, true, nil
}

func ensureRealDirectory(sys System, dir string) (os.FileInfo, error) {
	info, exists, err := inspectRealDirectory(sys, dir)
	if err != nil {
		return nil, err
	}
	if exists {
		return info, nil
	}
	if mkErr := sys.MkdirAll(dir, 0o755); mkErr != nil {
		return nil, mkErr
	}
	info, _, err = inspectRealDirectory(sys, dir)
	return info, err
}

// sharedStorageState classifies what occupies a linked worktree's
// .agent-layer/working or .agent-layer/cache path.
type sharedStorageState int

const (
	sharedStorageMissing        sharedStorageState = iota // nothing there; sync creates the link
	sharedStorageLinked                                   // symlink that resolves to main's directory
	sharedStorageEmptyDir                                 // empty real directory; sync replaces it with the link
	sharedStorageForeignSymlink                           // dangling symlink, or one that points elsewhere
	sharedStorageFile                                     // regular or other non-directory file
	sharedStorageNonEmptyDir                              // real directory holding local files
)

// classifyLinkedWorktreeSharedEntry is the single definition of which entries
// `al sync` accepts, replaces, or refuses, so `al doctor` reports exactly the
// conflicts sync fails closed on. pointsAtMain is consulted only for symlinks.
func classifyLinkedWorktreeSharedEntry(sys System, linkPath string, pointsAtMain func() bool) (sharedStorageState, error) {
	info, err := sys.Lstat(linkPath)
	if os.IsNotExist(err) {
		return sharedStorageMissing, nil
	}
	if err != nil {
		return sharedStorageMissing, fmt.Errorf("inspect linked worktree shared storage %s: %w", linkPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if pointsAtMain() {
			return sharedStorageLinked, nil
		}
		return sharedStorageForeignSymlink, nil
	}
	if !info.IsDir() {
		return sharedStorageFile, nil
	}
	entries, err := sys.ReadDir(linkPath)
	if err != nil {
		return sharedStorageMissing, fmt.Errorf("read linked worktree directory %s: %w", linkPath, err)
	}
	if len(entries) > 0 {
		return sharedStorageNonEmptyDir, nil
	}
	return sharedStorageEmptyDir, nil
}

// sharedStorageConflict returns the message and remediation for a state sync
// refuses to overwrite, and ok=false for states sync accepts or repairs.
func sharedStorageConflict(state sharedStorageState, linkPath, mainDir string) (message, fix string, ok bool) {
	switch state {
	case sharedStorageNonEmptyDir:
		return fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageConflictFmt, linkPath, mainDir), messages.WarningsLinkedWorktreeSharedStorageConflictFix, true
	case sharedStorageForeignSymlink:
		return fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageSymlinkFmt, linkPath, mainDir), messages.WarningsLinkedWorktreeSharedStorageReplaceFix, true
	case sharedStorageFile:
		return fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageFileFmt, linkPath, mainDir), messages.WarningsLinkedWorktreeSharedStorageReplaceFix, true
	default:
		return "", "", false
	}
}

func publishLinkedWorktreeSharedLink(sys System, linkPath, canonicalTarget string, mainInfo os.FileInfo) error {
	state, err := classifyLinkedWorktreeSharedEntry(sys, linkPath, func() bool {
		targetInfo, statErr := sys.Stat(linkPath)
		return statErr == nil && os.SameFile(targetInfo, mainInfo)
	})
	if err != nil {
		return err
	}
	if message, fix, conflict := sharedStorageConflict(state, linkPath, canonicalTarget); conflict {
		return fmt.Errorf("%s %s", message, fix)
	}
	switch state {
	case sharedStorageLinked:
		return nil
	case sharedStorageEmptyDir:
		if err := sys.Remove(linkPath); err != nil {
			return fmt.Errorf("remove empty directory %s before linking shared storage: %w", linkPath, err)
		}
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
// conditions for al doctor: every working/cache entry `al sync` would refuse to
// overwrite (non-empty local directories, unmanaged files, and dangling or
// misdirected symlinks) and outdated gitignore rules in main.
func InspectLinkedWorktreeWarnings(configRoot, workspaceRoot string) []warnings.Warning {
	if configRoot == "" || workspaceRoot == "" || filepath.Clean(configRoot) == filepath.Clean(workspaceRoot) {
		return nil
	}
	sys := RealSystem{}
	conflict := func(relPath, message, fix string) warnings.Warning {
		return warnings.Warning{
			Code: warnings.CodeLinkedWorktreeSharedStorageConflict, Subject: relPath,
			Message: message, Fix: fix,
			Source: warnings.SourceInternal, Severity: warnings.SeverityWarning,
		}
	}
	var out []warnings.Warning
	wsAgentLayer := filepath.Join(workspaceRoot, ".agent-layer")
	_, wsExists, wsErr := inspectRealDirectory(sys, wsAgentLayer)
	wsValid := wsErr == nil
	if !wsValid {
		if wsExists {
			out = append(out, conflict(".agent-layer", fmt.Sprintf(messages.WarningsLinkedWorktreeAgentLayerInvalidFmt, wsAgentLayer), messages.WarningsLinkedWorktreeSharedStorageReplaceFix))
		} else {
			out = append(out, conflict(".agent-layer", fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageUnreadableFmt, wsAgentLayer, wsErr), messages.WarningsLinkedWorktreeSharedStorageUnreadableFix))
		}
	}
	for _, relPath := range linkedWorktreeSharedDirs {
		linkPath := filepath.Join(workspaceRoot, filepath.FromSlash(relPath))
		mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
		if _, mainExists, mainErr := inspectRealDirectory(sys, mainDir); mainErr != nil {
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
		state, err := classifyLinkedWorktreeSharedEntry(sys, linkPath, func() bool {
			return linkedWorktreeSharedLinkTargetsMain(sys, linkPath, mainDir)
		})
		if err != nil {
			out = append(out, conflict(relPath, fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageUnreadableFmt, linkPath, err), messages.WarningsLinkedWorktreeSharedStorageUnreadableFix))
			continue
		}
		if message, fix, ok := sharedStorageConflict(state, linkPath, mainDir); ok {
			out = append(out, conflict(relPath, message, fix))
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

// linkedWorktreeSharedLinkTargetsMain reports whether the symlink at linkPath
// is the link `al sync` manages. Sync requires mainDir to be a real directory
// (rejecting symlinks and non-directories) and creates it when missing, so a
// link targeting a missing mainDir is accepted while a symlink or non-directory
// at mainDir is rejected.
func linkedWorktreeSharedLinkTargetsMain(sys System, linkPath, mainDir string) bool {
	mainInfo, mainExists, err := inspectRealDirectory(sys, mainDir)
	if err != nil {
		return false
	}
	if mainExists {
		targetInfo, statErr := sys.Stat(linkPath)
		return statErr == nil && os.SameFile(targetInfo, mainInfo)
	}
	target, err := sys.Readlink(linkPath)
	if err != nil || target == "" {
		return false
	}
	if !filepath.IsAbs(target) {
		target = strings.TrimRight(filepath.Dir(linkPath), string(os.PathSeparator)) + string(os.PathSeparator) + target
	}
	return providerhome.SamePath(target, mainDir)
}

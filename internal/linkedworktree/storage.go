// Package linkedworktree holds the read-only checks for linked Git worktrees.
// Sync and doctor share them; nothing here writes to either checkout.
package linkedworktree

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// FS is the read-only filesystem access the shared-storage checks need. Sync
// passes its own System so tests can inject failures.
type FS interface {
	Lstat(name string) (os.FileInfo, error)
	Stat(name string) (os.FileInfo, error)
	Readlink(name string) (string, error)
	ReadDir(name string) ([]os.DirEntry, error)
}

// SharedDirs lists the .agent-layer directories a linked worktree shares with
// the main checkout, relative to either checkout's root.
var SharedDirs = []string{projectpaths.Working, projectpaths.Cache}

// IsLinked reports whether workspaceRoot is a checkout other than configRoot.
func IsLinked(configRoot, workspaceRoot string) bool {
	return configRoot != "" && workspaceRoot != "" && filepath.Clean(configRoot) != filepath.Clean(workspaceRoot)
}

// SharedEntryState classifies what occupies a linked worktree's
// .agent-layer/working or .agent-layer/cache path.
type SharedEntryState int

// States of a shared-storage entry.
const (
	SharedEntryMissing        SharedEntryState = iota // nothing there; sync creates the link
	SharedEntryLinked                                 // symlink that resolves to main's directory
	SharedEntryEmptyDir                               // empty real directory; sync replaces it with the link
	SharedEntryForeignSymlink                         // dangling symlink, or one that points elsewhere
	SharedEntryFile                                   // regular or other non-directory file
	SharedEntryNonEmptyDir                            // real directory holding local files
)

// ClassifySharedEntry is the single definition of which entries
// `al sync` accepts, replaces, or refuses, so `al doctor` reports exactly the
// conflicts sync fails closed on. mainDir is the main checkout's directory that
// a symlink at linkPath must resolve to.
func ClassifySharedEntry(fsys FS, linkPath, mainDir string) (SharedEntryState, error) {
	info, err := fsys.Lstat(linkPath)
	if errors.Is(err, os.ErrNotExist) {
		return SharedEntryMissing, nil
	}
	if err != nil {
		return SharedEntryMissing, fmt.Errorf("inspect linked worktree shared storage %s: %w", linkPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if sharedLinkTargetsMain(fsys, linkPath, mainDir) {
			return SharedEntryLinked, nil
		}
		return SharedEntryForeignSymlink, nil
	}
	if !info.IsDir() {
		return SharedEntryFile, nil
	}
	entries, err := fsys.ReadDir(linkPath)
	if err != nil {
		return SharedEntryMissing, fmt.Errorf("read linked worktree directory %s: %w", linkPath, err)
	}
	if len(entries) > 0 {
		return SharedEntryNonEmptyDir, nil
	}
	return SharedEntryEmptyDir, nil
}

// Conflict returns the message and remediation for a state sync
// refuses to overwrite, and ok=false for states sync accepts or repairs.
func (state SharedEntryState) Conflict(linkPath, mainDir string) (message, fix string, ok bool) {
	switch state {
	case SharedEntryNonEmptyDir:
		return fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageConflictFmt, linkPath, mainDir), messages.WarningsLinkedWorktreeSharedStorageConflictFix, true
	case SharedEntryForeignSymlink:
		return fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageSymlinkFmt, linkPath, mainDir), messages.WarningsLinkedWorktreeSharedStorageReplaceFix, true
	case SharedEntryFile:
		return fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageFileFmt, linkPath, mainDir), messages.WarningsLinkedWorktreeSharedStorageReplaceFix, true
	default:
		return "", "", false
	}
}

// sharedLinkTargetsMain reports whether the symlink at linkPath
// is the link `al sync` manages. Sync requires mainDir to be a real directory
// (rejecting symlinks and non-directories) and creates it when missing, so a
// link targeting a missing mainDir is accepted while a symlink or non-directory
// at mainDir is rejected.
func sharedLinkTargetsMain(fsys FS, linkPath, mainDir string) bool {
	mainInfo, mainExists, err := fsutil.InspectRealDirectory(fsys.Lstat, mainDir)
	if err != nil {
		return false
	}
	if mainExists {
		targetInfo, statErr := fsys.Stat(linkPath)
		return statErr == nil && os.SameFile(targetInfo, mainInfo)
	}
	target, err := fsys.Readlink(linkPath)
	if err != nil || target == "" {
		return false
	}
	if !filepath.IsAbs(target) {
		target = strings.TrimRight(filepath.Dir(linkPath), string(os.PathSeparator)) + string(os.PathSeparator) + target
	}
	return providerhome.SamePath(target, mainDir)
}

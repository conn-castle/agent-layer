// Package worktreestate inspects how far Agent Layer has synced a linked Git
// worktree. It only reads the filesystem, so sync, which creates that state,
// and read-only checks can share one determination.
package worktreestate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

// FS is the read-only filesystem surface these inspections need.
type FS interface {
	Lstat(name string) (os.FileInfo, error)
	Stat(name string) (os.FileInfo, error)
	ReadDir(name string) ([]os.DirEntry, error)
}

// OSFS reads through the real filesystem.
type OSFS struct{}

// Lstat returns file information without following symlinks.
func (OSFS) Lstat(name string) (os.FileInfo, error) { return os.Lstat(name) }

// Stat returns file information, following symlinks.
func (OSFS) Stat(name string) (os.FileInfo, error) { return os.Stat(name) }

// ReadDir lists a directory's entries.
func (OSFS) ReadDir(name string) ([]os.DirEntry, error) { return os.ReadDir(name) }

// SharedDirs lists the storage directories a linked worktree shares with main.
var SharedDirs = []string{projectpaths.Working, projectpaths.Cache}

// IsLinked reports whether workspaceRoot is a separate checkout from configRoot.
func IsLinked(configRoot, workspaceRoot string) bool {
	return configRoot != "" && workspaceRoot != "" && filepath.Clean(configRoot) != filepath.Clean(workspaceRoot)
}

// IsSynced reports whether workspaceRoot (a linked Git worktree of configRoot)
// has already completed an initial sync.
//
// Because sync links shared storage last in a linked worktree, having both working/ and cache/ symlinks resolve to configRoot's real
// directories alongside a regular AGENTS.md proves a completed sync without
// maintaining extra state or parsing AGENTS.md contents.
func IsSynced(fsys FS, configRoot, workspaceRoot string) (bool, error) {
	if !IsLinked(configRoot, workspaceRoot) {
		return false, nil
	}
	wsAgentLayer := filepath.Join(workspaceRoot, ".agent-layer")
	_, wsExists, wsErr := InspectRealDirectory(fsys, wsAgentLayer)
	if wsErr != nil {
		if wsExists {
			return false, nil
		}
		return false, wsErr
	}
	if !wsExists {
		return false, nil
	}
	for _, relPath := range SharedDirs {
		mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
		mainInfo, mainExists, mainErr := InspectRealDirectory(fsys, mainDir)
		if mainErr != nil {
			if mainExists {
				return false, nil
			}
			return false, mainErr
		}
		if !mainExists {
			return false, nil
		}
		linkPath := filepath.Join(workspaceRoot, filepath.FromSlash(relPath))
		state, err := ClassifySharedEntry(fsys, linkPath, func() bool {
			targetInfo, statErr := fsys.Stat(linkPath)
			return statErr == nil && os.SameFile(targetInfo, mainInfo)
		})
		if err != nil {
			return false, err
		}
		if state != SharedEntryLinked {
			return false, nil
		}
	}
	agentsPath := filepath.Join(workspaceRoot, "AGENTS.md")
	agentsInfo, err := fsys.Lstat(agentsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("inspect linked worktree instructions %s: %w", agentsPath, err)
	}
	return agentsInfo.Mode().IsRegular(), nil
}

// InspectRealDirectory returns dir's file information and whether dir exists.
// An existing symlink or non-directory is an error.
func InspectRealDirectory(fsys FS, dir string) (os.FileInfo, bool, error) {
	info, err := fsys.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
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

// SharedEntryState classifies what occupies a linked worktree's
// .agent-layer/working or .agent-layer/cache path.
type SharedEntryState int

// States ClassifySharedEntry reports.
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
// conflicts sync fails closed on. pointsAtMain is consulted only for symlinks.
func ClassifySharedEntry(fsys FS, linkPath string, pointsAtMain func() bool) (SharedEntryState, error) {
	info, err := fsys.Lstat(linkPath)
	if errors.Is(err, os.ErrNotExist) {
		return SharedEntryMissing, nil
	}
	if err != nil {
		return SharedEntryMissing, fmt.Errorf("inspect linked worktree shared storage %s: %w", linkPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if pointsAtMain() {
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

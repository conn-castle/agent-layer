package sync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// linkPolicy says how requireContainedPath treats symlinks below its root.
type linkPolicy bool

const (
	rejectLinks        linkPolicy = false
	allowInternalLinks linkPolicy = true
)

var errPathOutside = errors.New("path is outside its allowed directory")

// pathConflictError names a symlink or non-directory parent on a path that
// Agent Layer must own outright.
type pathConflictError struct{ path string }

func (e *pathConflictError) Error() string {
	return "path conflicts with an unmanaged link or file type: " + e.path
}

// requireContainedPath permits missing components. With rejectLinks, path
// names a directory and each component below root must be a real directory.
// With allowInternalLinks, the resolved file or directory must stay in root.
func requireContainedPath(sys system, root, path string, links linkPolicy) error {
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return errPathOutside
	}
	if links == allowInternalLinks {
		realRoot, err := fsutil.ResolveThroughExistingAncestors(root)
		if err != nil {
			return err
		}
		resolved, err := fsutil.ResolveThroughExistingAncestors(path)
		if err != nil {
			return err
		}
		if !alenv.PathWithin(realRoot, resolved) {
			return errPathOutside
		}
		return nil
	}
	if rel == "." {
		return nil
	}
	// Check each parent before anything beneath it, so no lookup follows a link.
	current := root
	for component := range strings.SplitSeq(rel, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := sys.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf(messages.InstallFailedStatFmt, current, err)
		}
		if !info.IsDir() {
			return &pathConflictError{path: current}
		}
	}
	return nil
}

// requireRealParents rejects a target reached through anything but real
// directories below root, naming the conflicting parent with conflictFmt.
// Missing parents are permitted. Callers inspect the target itself.
func requireRealParents(sys system, root, target, conflictFmt string) error {
	err := requireContainedPath(sys, root, filepath.Dir(target), rejectLinks)
	if conflict, ok := errors.AsType[*pathConflictError](err); ok {
		return fmt.Errorf(conflictFmt, conflict.path)
	}
	return err
}

// regularFileExists reports whether path is a regular file, without following
// links. Any other existing entry fails with conflictFmt.
func regularFileExists(sys system, path, conflictFmt string) (bool, error) {
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf(conflictFmt, path)
	}
	return true, nil
}

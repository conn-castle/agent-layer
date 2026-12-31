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

// requireContainedPath checks that using path cannot leave root. Missing
// components are allowed. rejectLinks requires every existing parent below root
// to be a real directory and path itself not to be a symlink, returning a
// *pathConflictError otherwise. allowInternalLinks follows symlinks and
// requires the result to stay in root. Escapes match errPathOutside.
func requireContainedPath(sys system, root, path string, links linkPolicy) error {
	root, path = filepath.Clean(root), filepath.Clean(path)
	if !alenv.PathWithin(root, path) {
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
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return err
	}
	// Check each parent before anything beneath it, so no lookup follows a link.
	current := root
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := sys.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf(messages.InstallFailedStatFmt, current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || (current != path && !info.IsDir()) {
			return &pathConflictError{path: current}
		}
	}
	return nil
}

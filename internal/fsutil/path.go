package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CanonicalTempDir returns /tmp with symlinks resolved. It ignores TMPDIR so
// that processes with different environments agree on the same directory.
func CanonicalTempDir() string {
	if resolved, err := filepath.EvalSymlinks("/tmp"); err == nil && resolved != "" {
		return resolved
	}
	return "/tmp"
}

// ResolveThroughExistingAncestors makes path absolute and resolves existing
// components, preserving any missing suffix and rejecting dangling links.
func ResolveThroughExistingAncestors(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cur := abs
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(resolved, strings.TrimPrefix(abs, cur)), nil
		}
		parent := filepath.Dir(cur)
		if !errors.Is(err, fs.ErrNotExist) || parent == cur {
			return "", err
		}
		if info, err := os.Lstat(cur); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("dangling symlink %q", cur)
		}
		cur = parent
	}
}

// ResolvePaddedPath returns path verbatim when an entry with that exact name
// exists, and otherwise returns it with surrounding whitespace trimmed. POSIX
// names may legally begin or end with whitespace, so an existing literal entry
// always wins over the trimmed spelling; padding is only treated as accidental
// when nothing exists at the literal path. Lstat is used so a literal symlink,
// even a dangling one, is still the selected entry rather than a sibling. Any
// failure other than nonexistence also keeps the literal path, so the caller
// reports that failure instead of silently using a different entry.
func ResolvePaddedPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == path {
		return path
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return path
	}
	return trimmed
}

// MayBeWithin reports whether candidate resolves to root or a path inside it.
// It guards private files against landing in root, so an empty or unresolvable
// path also reports true.
func MayBeWithin(candidate string, root string) bool {
	if strings.TrimSpace(candidate) == "" || strings.TrimSpace(root) == "" {
		return true
	}
	resolvedCand, err := ResolveThroughExistingAncestors(candidate)
	if err != nil {
		return true
	}
	resolvedRoot, err := ResolveThroughExistingAncestors(root)
	if err != nil {
		return true
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedCand)
	if err != nil {
		return true
	}
	return filepath.IsLocal(rel)
}

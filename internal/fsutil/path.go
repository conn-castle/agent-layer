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
		return filepath.Clean(resolved)
	}
	return "/tmp"
}

// ResolveThroughExistingAncestors makes path absolute and resolves symlinks in
// its deepest existing ancestor, then appends the components that do not exist
// yet. A dangling symlink fails because its eventual target is unknown.
func ResolveThroughExistingAncestors(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cur := filepath.Clean(abs)
	var missing []string
	for {
		resolved, evalErr := filepath.EvalSymlinks(cur)
		if evalErr == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(evalErr, fs.ErrNotExist) {
			return "", evalErr
		}
		if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("dangling symlink %q", cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", evalErr
		}
		missing = append(missing, filepath.Base(cur))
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

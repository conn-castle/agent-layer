// Package providerhome resolves provider home directories (CODEX_HOME and
// similar) and applies them to child environments the same way for launchers and
// for credential and read-only checks that must agree with them. It depends only
// on the alenv and messages leaves, so both the client launchers and sync can
// import it.
package providerhome

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// SamePath compares existing filesystem objects by identity. For missing leaves,
// it also recognizes identical leaf names under physically equivalent parents.
// Case-only aliases require an existing object; names are never case-folded.
func SamePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ai, ae := os.Stat(a)
	bi, be := os.Stat(b)
	if ae == nil && be == nil {
		return os.SameFile(ai, bi)
	}
	a, b = ResolvePath(a), ResolvePath(b)
	if a == b {
		return true
	}
	// EvalSymlinks need not normalize the spelling of an existing case alias.
	// Compare parent objects when the leaf spelling is identical and missing.
	ap, an := splitMissingLeaf(a)
	bp, bn := splitMissingLeaf(b)
	if an != bn || !os.IsNotExist(ae) || !os.IsNotExist(be) {
		return false
	}
	ai, ae = os.Stat(ap)
	bi, be = os.Stat(bp)
	return ae == nil && be == nil && os.SameFile(ai, bi)
}

// splitMissingLeaf ignores trailing dots and separators for missing-home
// identity checks. Unresolved parent traversals must retain their meaning.
func splitMissingLeaf(path string) (parent, leaf string) {
	for {
		parent, leaf = filepath.Split(strings.TrimRight(path, string(os.PathSeparator)))
		if leaf != "." {
			return parent, leaf
		}
		path = parent
	}
}

// ResolvePath makes a path absolute without cleaning away symlink/.. pairs.
// Resolve existing components physically, including parents of missing leaves.
// If resolution fails, retain the unresolved suffix for the kernel to interpret.
func ResolvePath(path string) string {
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return path
		}
		path = cwd + string(os.PathSeparator) + path
	}
	return resolvePhysical(path)
}

func resolvePhysical(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	trimmed := strings.TrimRight(path, string(os.PathSeparator))
	parent, leaf := filepath.Split(trimmed)
	if leaf == "" || parent == "" {
		return path
	}
	resolvedParent := resolvePhysical(parent)
	// Concatenation, rather than Join, preserves unresolved components before .. .
	return strings.TrimRight(resolvedParent, string(os.PathSeparator)) + string(os.PathSeparator) + leaf
}

// ResolveHome resolves relative provider homes from the caller's working
// directory. Absolute user overrides retain their spelling.
func ResolveHome(current string) string {
	if current == "" || filepath.IsAbs(current) {
		return current
	}
	return ResolvePath(current)
}

// projectShorthand recognizes bare home names at the workspace root or in
// subdirectories without a caller-local home. Never clean away .. components.
func projectShorthand(current, name string, atWorkspace bool) bool {
	if filepath.IsAbs(current) {
		return false
	}
	want := shorthandParts(name)
	if len(want) == 0 || !slices.Equal(shorthandParts(current), want) {
		return false
	}
	if atWorkspace {
		return true
	}
	// Inspect the bare entry without following it. A trailing dot would
	// traverse a dangling symlink and report it absent.
	_, err := os.Lstat(filepath.FromSlash(name))
	return os.IsNotExist(err)
}

func shorthandParts(path string) []string {
	var parts []string
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == rune(os.PathSeparator) }) {
		if part == "." {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

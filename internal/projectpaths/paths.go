// Package projectpaths defines the local storage layout for Agent Layer projects.
package projectpaths

//go:generate go run -tags tools ../tools/projectlayout -root ../..

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// Project-relative storage directories.
const (
	Working    = ".agent-layer/working"
	Cache      = ".agent-layer/cache"
	Worktrees  = ".agent-layer/worktrees"
	Runs       = ".agent-layer/state/runs"
	LegacyTmp  = ".agent-layer/tmp"
	LegacyRuns = LegacyTmp + "/runs"
)

// Contains reports whether a path equals or descends from the specified directory.
func Contains(dir, path string) bool {
	dir = filepath.Clean(dir)
	path = filepath.Clean(path)
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// CheckRepoGitignore reports whether the hand-maintained .agent-layer/.gitignore
// template agrees with the storage layout. Working and Cache must appear without
// a trailing slash so Git ignores both directories and linked-worktree symlinks;
// Worktrees must appear as a directory pattern; Runs must be covered by a parent
// directory pattern without a redundant entry; and generator markers must be absent.
func CheckRepoGitignore(content string) error {
	const prefix = ".agent-layer/"
	lines := make(map[string]struct{})
	for _, line := range strings.Split(content, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines[line] = struct{}{}
		}
	}
	runsRel := strings.TrimPrefix(Runs, prefix)
	for _, forbidden := range []string{
		"# BEGIN GENERATED PATHS",
		"# END GENERATED PATHS",
		runsRel,
		runsRel + "/",
		"/" + runsRel,
		"/" + runsRel + "/",
	} {
		if _, ok := lines[forbidden]; ok {
			return fmt.Errorf("unexpected %q", forbidden)
		}
	}
	for _, required := range []string{
		"/" + strings.TrimPrefix(Working, prefix),
		"/" + strings.TrimPrefix(Cache, prefix),
		"/" + strings.TrimPrefix(Worktrees, prefix) + "/",
	} {
		if _, ok := lines[required]; !ok {
			return fmt.Errorf("missing %q", required)
		}
	}
	for dir := path.Dir(runsRel); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if _, ok := lines[dir+"/"]; ok {
			return nil
		}
		if _, ok := lines["/"+dir+"/"]; ok {
			return nil
		}
	}
	return fmt.Errorf("missing parent directory pattern covering %s", Runs)
}

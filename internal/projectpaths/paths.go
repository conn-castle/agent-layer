// Package projectpaths defines the local storage layout for Agent Layer projects.
package projectpaths

//go:generate go run -tags tools ../tools/projectlayout -root ../..

import (
	"fmt"
	"io/fs"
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
// a trailing slash so Git ignores both directories and linked-worktree symlinks.
// Worktrees must appear as a directory pattern. Runs must stay ignored through a
// parent directory pattern rather than its own entry, and the template must not
// contain generator markers.
func CheckRepoGitignore(content string) error {
	lines := repoGitignoreLines(content)
	for _, marker := range [...]string{"# BEGIN GENERATED PATHS", "# END GENERATED PATHS"} {
		if _, ok := lines[marker]; ok {
			return fmt.Errorf("contains generator marker %q", marker)
		}
	}
	patterns, err := repoGitignorePatterns()
	if err != nil {
		return err
	}
	for _, pattern := range patterns {
		if _, ok := lines[pattern]; !ok {
			return fmt.Errorf("missing %q", pattern)
		}
	}
	runsRel, err := repoRelative(Runs)
	if err != nil {
		return err
	}
	for _, pattern := range []string{"/" + runsRel, "/" + runsRel + "/"} {
		if _, ok := lines[pattern]; ok {
			return fmt.Errorf("lists redundant %q; a parent directory pattern already ignores %s", pattern, Runs)
		}
	}
	if !repoGitignoreParentCovers(lines, runsRel) {
		return fmt.Errorf("does not ignore %s through a parent directory pattern", Runs)
	}
	return nil
}

func repoGitignorePatterns() ([]string, error) {
	specs := []struct {
		path         string
		matchSymlink bool
	}{
		{Working, true},
		{Cache, true},
		{Worktrees, false},
	}
	patterns := make([]string, 0, len(specs))
	for _, spec := range specs {
		rel, err := repoRelative(spec.path)
		if err != nil {
			return nil, err
		}
		pattern := "/" + rel
		if !spec.matchSymlink {
			pattern += "/"
		}
		patterns = append(patterns, pattern)
	}
	return patterns, nil
}

func repoRelative(projectPath string) (string, error) {
	rel, ok := strings.CutPrefix(projectPath, ".agent-layer/")
	if !ok || rel == "" || rel == "." || !fs.ValidPath(rel) {
		return "", fmt.Errorf("project directory %q must be a portable path under .agent-layer", projectPath)
	}
	return rel, nil
}

func repoGitignoreLines(content string) map[string]struct{} {
	lines := make(map[string]struct{})
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines[line] = struct{}{}
	}
	return lines
}

func repoGitignoreParentCovers(lines map[string]struct{}, rel string) bool {
	for pattern := range lines {
		if strings.HasPrefix(pattern, "#") || strings.ContainsAny(pattern, "*?[") {
			continue
		}
		body := strings.TrimPrefix(pattern, "/")
		if !strings.HasSuffix(body, "/") {
			continue
		}
		dir := strings.TrimSuffix(body, "/")
		if dir != "" && dir != rel && strings.HasPrefix(rel, dir+"/") {
			return true
		}
	}
	return false
}

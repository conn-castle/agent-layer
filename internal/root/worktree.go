package root

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// ProjectRoots describes the resolved configuration root (main checkout) and
// workspace root (active checkout, which is the linked worktree when linked).
type ProjectRoots struct {
	ConfigRoot        string // Main checkout (or matching monorepo subdir in main)
	WorkspaceRoot     string // Active checkout (or matching monorepo subdir in worktree; == ConfigRoot if standalone)
	LinkedWorktree    bool   // True when start is inside a linked Git worktree of a non-bare main checkout
	HasWorktreeConfig bool   // True if WorkspaceRoot/.agent-layer/config.toml exists (inactive branch copy)
	WorktreeRoot      string // Canonical linked worktree Git root (empty if standalone)
}

// FormatLinkedWorktreeNotice formats the short one-line linked-worktree notice
// printed on al sync, al doctor, and agent launches (unless quiet).
func FormatLinkedWorktreeNotice(roots ProjectRoots) string {
	if !roots.LinkedWorktree {
		return ""
	}
	if roots.HasWorktreeConfig {
		return fmt.Sprintf(messages.LinkedWorktreeNoticeWithConfigFmt, roots.ConfigRoot)
	}
	return fmt.Sprintf(messages.LinkedWorktreeNoticeFmt, roots.ConfigRoot)
}

type worktreeBoundary struct {
	linked, bare                bool
	worktreeRoot, mainRoot, cur string
}

type worktreeEntry struct {
	path                   string
	bare, locked, prunable bool
}

// FindProjectRoots resolves Agent Layer's configuration root and workspace root
// from start. Linked Git worktrees are detected via git (ignoring inherited Git
// discovery environment variables).
func FindProjectRoots(start string) (ProjectRoots, bool, error) {
	logical, physical, err := resolveStartPaths(start)
	if err != nil {
		return ProjectRoots{}, false, err
	}
	var fallback ProjectRoots
	var fallbackFound, sawBare bool
	for _, candidate := range distinctStartPaths(logical, physical) {
		roots, found, bare, _, err := walkProjectRoots(start, candidate, physical)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		if roots.LinkedWorktree {
			return roots, found, nil
		}
		if bare {
			if !sawBare {
				sawBare, fallback, fallbackFound = true, roots, found
			}
		} else if found && !sawBare && !fallbackFound {
			fallback, fallbackFound = roots, true
		}
	}
	return fallback, fallbackFound, nil
}

// DetectLinkedWorktree reports whether start lies inside a linked Git worktree
// of a non-bare main checkout, even when main does not yet have .agent-layer/.
func DetectLinkedWorktree(start string) (ProjectRoots, bool, error) {
	logical, physical, err := resolveStartPaths(start)
	if err != nil {
		return ProjectRoots{}, false, err
	}
	for _, candidate := range distinctStartPaths(logical, physical) {
		roots, _, _, _, err := walkProjectRoots(start, candidate, physical)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		if roots.LinkedWorktree {
			return roots, true, nil
		}
	}
	return ProjectRoots{}, false, nil
}

// HasLiveLinkedWorktrees reports whether the Git repository containing dir
// currently has at least one live linked Git worktree on disk.
func HasLiveLinkedWorktrees(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	_, physical, err := resolveStartPaths(dir)
	if err != nil {
		return false
	}
	entries, err := listWorktrees(physical)
	if err != nil || len(entries) < 2 {
		return false
	}
	for _, e := range entries[1:] {
		if e.prunable || e.bare || !filepath.IsAbs(e.path) {
			continue
		}
		if info, err := os.Stat(e.path); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

// LiveWorktreeRoots returns the main Git root and the roots of verified linked
// checkouts plus locked registrations with temporarily absent checkouts.
// A directory without Git metadata returns an empty main root and no worktrees.
// A bare repository or an unavailable listing returns an error.
func LiveWorktreeRoots(dir string) (string, []string, error) {
	_, physical, err := resolveStartPaths(dir)
	if err != nil {
		return "", nil, err
	}
	entries, err := listWorktrees(physical)
	if err != nil {
		_, found, probeErr := FindGitRoot(physical)
		if probeErr == nil && !found {
			return "", nil, nil
		}
		return "", nil, errors.Join(err, probeErr)
	}
	if len(entries) == 0 || !filepath.IsAbs(entries[0].path) || entries[0].bare {
		return "", nil, fmt.Errorf("unable to determine main Git worktree for %s", dir)
	}
	mainRoot := canonicalPath(physical, entries[0].path)
	if len(entries) == 1 {
		return mainRoot, nil, nil
	}
	commonDir, err := gitOutput(physical, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", nil, err
	}
	commonDir = trimGitLine(commonDir)
	if commonDir == "" {
		return "", nil, fmt.Errorf("unable to determine common Git directory for %s", dir)
	}
	registry := filepath.Join(canonicalPath(physical, commonDir), "worktrees")
	var roots []string
	for _, e := range entries[1:] {
		if e.prunable || e.bare {
			continue
		}
		if !filepath.IsAbs(e.path) {
			return "", nil, fmt.Errorf("unexpected Git worktree path %q in %s", e.path, dir)
		}
		info, err := os.Stat(e.path)
		if errors.Is(err, os.ErrNotExist) {
			if e.locked {
				// A dangling symlink occupies the path even though Stat cannot
				// follow it. Only a missing path can keep an offline grant.
				_, pathErr := os.Lstat(e.path)
				if errors.Is(pathErr, os.ErrNotExist) {
					roots = append(roots, filepath.Clean(e.path))
				} else if pathErr != nil {
					return "", nil, fmt.Errorf("inspect Git worktree %s: %w", e.path, pathErr)
				}
			}
			continue
		}
		if err != nil {
			return "", nil, fmt.Errorf("inspect Git worktree %s: %w", e.path, err)
		}
		if !info.IsDir() {
			continue
		}
		root, err := filepath.EvalSymlinks(e.path)
		if err != nil {
			return "", nil, fmt.Errorf("resolve Git worktree %s: %w", e.path, err)
		}
		valid, err := hasRegisteredGitFile(root, registry)
		if err != nil {
			return "", nil, fmt.Errorf("verify Git worktree %s: %w", root, err)
		}
		if valid {
			roots = append(roots, root)
		}
	}
	return mainRoot, roots, nil
}

// hasRegisteredGitFile verifies both directions of Git's worktree link. Git
// can list a registration even when another checkout occupies its old path.
func hasRegisteredGitFile(root, registry string) (bool, error) {
	gitFile := filepath.Join(root, gitDir)
	info, err := os.Lstat(gitFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		info, err = os.Stat(gitFile)
		if err != nil {
			return false, err
		}
	}
	// Git rejects gitfiles larger than 1 MiB.
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return false, nil
	}
	gitfile, err := os.ReadFile(gitFile) // #nosec G304 -- read the regular Git marker of a listed worktree.
	if err != nil {
		return false, err
	}
	adminPath, ok := strings.CutPrefix(strings.TrimRight(string(gitfile), "\r\n"), "gitdir: ")
	if !ok || adminPath == "" || strings.ContainsRune(adminPath, 0) {
		return false, nil
	}
	if !filepath.IsAbs(adminPath) {
		adminPath = root + string(filepath.Separator) + adminPath
	}
	adminDir, err := filepath.EvalSymlinks(adminPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !providerhome.SamePath(filepath.Dir(adminDir), registry) {
		return false, nil
	}
	registered, err := os.OpenRoot(registry)
	if err != nil {
		return false, err
	}
	defer func() { _ = registered.Close() }()
	backlink, err := registered.ReadFile(filepath.Join(filepath.Base(adminDir), "gitdir"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	target := trimGitLine(string(backlink))
	if !filepath.IsAbs(target) {
		target = filepath.Join(adminDir, target)
	}
	if filepath.Base(target) != gitDir || !providerhome.SamePath(filepath.Dir(target), root) {
		return false, nil
	}
	// A structurally valid registration still needs Git validation. Its
	// failure does not establish that the checkout is stale.
	_, err = gitOutput(root, "rev-parse", "--resolve-git-dir", gitDir)
	return err == nil, err
}

// IsLiveLinkedWorktreeRoot reports whether dir is either the Git root of a live
// non-bare linked worktree or a live linked-worktree monorepo project root.
func IsLiveLinkedWorktreeRoot(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	_, physical, err := resolveStartPaths(dir)
	if err != nil {
		return false
	}
	roots, isLinked, err := DetectLinkedWorktree(physical)
	if err != nil || !isLinked {
		return false
	}
	return filepath.Clean(roots.WorktreeRoot) == filepath.Clean(physical) ||
		filepath.Clean(roots.WorkspaceRoot) == filepath.Clean(physical)
}

func findBareWorktreeRepoRoot(starts []string, physical string) (string, bool) {
	for _, candidate := range starts {
		roots, found, bare, bareRoot, err := walkProjectRoots(candidate, candidate, physical)
		if err == nil && bare {
			if found {
				return roots.ConfigRoot, true
			}
			return bareRoot, true
		}
	}
	return "", false
}

func walkProjectRoots(origStart, candidate, physical string) (ProjectRoots, bool, bool, string, error) {
	firstAL := ""
	standalone := func(dir string, bare bool, bareRoot string) (ProjectRoots, bool, bool, string, error) {
		resolved, err := resolveFoundRoot(origStart, dir)
		return ProjectRoots{ConfigRoot: resolved, WorkspaceRoot: resolved}, err == nil, bare, bareRoot, err
	}
	for dir := candidate; ; dir = filepath.Dir(dir) {
		gitPath := filepath.Join(dir, gitDir)
		info, err := os.Stat(gitPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return ProjectRoots{}, false, false, "", fmt.Errorf(messages.RootCheckPathFmt, gitPath, err)
		}
		var b worktreeBoundary
		if err == nil && info.Mode().IsRegular() {
			var cerr error
			if b, cerr = classifyGitFile(dir, candidate, physical); cerr != nil {
				return ProjectRoots{}, false, false, "", cerr
			}
			if b.linked {
				roots, found, rerr := resolveLinkedProjectRoots(b)
				return roots, found, false, "", rerr
			}
		}
		if firstAL == "" {
			if ok, aerr := checkAgentLayerDir(dir); aerr != nil {
				return ProjectRoots{}, false, b.bare, b.worktreeRoot, aerr
			} else if ok {
				firstAL = dir
			}
		}
		if b.bare {
			if firstAL == "" {
				return ProjectRoots{}, false, true, b.worktreeRoot, nil
			}
			return standalone(firstAL, true, b.worktreeRoot)
		}
		if err == nil && firstAL != "" {
			return standalone(firstAL, false, "")
		}
		if filepath.Dir(dir) == dir {
			if firstAL != "" {
				return standalone(firstAL, false, "")
			}
			return ProjectRoots{}, false, false, "", nil
		}
	}
}

func classifyGitFile(dir, candidate, physical string) (worktreeBoundary, error) {
	gitPath := filepath.Join(dir, gitDir)
	// One rev-parse per path: a combined, newline-separated listing cannot be
	// split reliably when a checkout path itself contains a newline.
	var paths [3]string
	for i, flag := range []string{"--show-toplevel", "--git-dir", "--git-common-dir"} {
		out, err := gitOutput(dir, "rev-parse", flag)
		if err != nil {
			return worktreeBoundary{}, fmt.Errorf("invalid linked Git worktree metadata at %s: %w", gitPath, err)
		}
		if paths[i] = trimGitLine(out); paths[i] == "" {
			return worktreeBoundary{}, fmt.Errorf("unexpected git rev-parse %s output for %s", flag, gitPath)
		}
	}
	worktreeRoot := canonicalPath(dir, paths[0])
	if canonicalPath(dir, paths[1]) == canonicalPath(dir, paths[2]) {
		return worktreeBoundary{}, nil
	}
	entries, err := listWorktrees(dir)
	if err != nil {
		return worktreeBoundary{}, fmt.Errorf("inspect Git worktrees for %s: %w", gitPath, err)
	}
	if len(entries) == 0 || entries[0].path == "" {
		return worktreeBoundary{}, fmt.Errorf("unable to determine main Git worktree for %s", gitPath)
	}
	if entries[0].bare {
		return worktreeBoundary{bare: true, worktreeRoot: worktreeRoot}, nil
	}
	cur := worktreeRoot
	if pathWithinBoundary(worktreeRoot, physical) {
		cur = physical
	} else if resolved, rerr := filepath.EvalSymlinks(candidate); rerr == nil && pathWithinBoundary(worktreeRoot, resolved) {
		cur = resolved
	}
	return worktreeBoundary{linked: true, worktreeRoot: worktreeRoot, mainRoot: canonicalPath(dir, entries[0].path), cur: cur}, nil
}

func resolveLinkedProjectRoots(b worktreeBoundary) (ProjectRoots, bool, error) {
	cur := b.cur
	if !pathWithinBoundary(b.worktreeRoot, cur) {
		cur = b.worktreeRoot
	}
	result := func(cfgRoot, wsRoot string) ProjectRoots {
		info, err := os.Stat(filepath.Join(wsRoot, agentLayerDir, "config.toml"))
		return ProjectRoots{ConfigRoot: cfgRoot, WorkspaceRoot: wsRoot, LinkedWorktree: true, HasWorktreeConfig: err == nil && info.Mode().IsRegular(), WorktreeRoot: b.worktreeRoot}
	}
	for {
		rel, err := filepath.Rel(b.worktreeRoot, cur)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		cfgCandidate := b.mainRoot
		if rel != "." {
			cfgCandidate = filepath.Join(b.mainRoot, rel)
		}
		if ok, err := checkAgentLayerDir(cfgCandidate); err != nil {
			return ProjectRoots{}, false, err
		} else if ok {
			return result(cfgCandidate, cur), true, nil
		}
		if cur == b.worktreeRoot || filepath.Dir(cur) == cur {
			return result(b.mainRoot, b.worktreeRoot), false, nil
		}
		cur = filepath.Dir(cur)
	}
}

func checkAgentLayerDir(dir string) (bool, error) {
	candidate := filepath.Join(dir, agentLayerDir)
	info, err := os.Stat(candidate)
	if err == nil {
		if !info.IsDir() {
			return false, fmt.Errorf(messages.RootPathNotDirFmt, candidate)
		}
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf(messages.RootCheckPathFmt, candidate, err)
}

// gitUsageExitCode is the status git exits with when it rejects its arguments.
const gitUsageExitCode = 129

// listWorktrees lists the repository's worktrees, main worktree first. It asks
// git for NUL-terminated records so paths are read verbatim, including ones
// with leading or trailing whitespace or embedded newlines. Git older than 2.36
// rejects -z; those versions fall back to the line-based listing, which cannot
// represent a path containing a newline.
func listWorktrees(dir string) ([]worktreeEntry, error) {
	out, err := gitOutput(dir, "worktree", "list", "--porcelain", "-z")
	separator := "\x00"
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == gitUsageExitCode {
		out, err = gitOutput(dir, "worktree", "list", "--porcelain")
		separator = "\n"
		if runtime.GOOS == "windows" {
			out = strings.ReplaceAll(out, "\r\n", "\n")
		}
	}
	if err != nil {
		return nil, err
	}
	return parseWorktreeList(out, separator), nil
}

// parseWorktreeList parses `git worktree list --porcelain` output whose
// attribute lines end in separator and whose records end in an empty line.
func parseWorktreeList(out, separator string) []worktreeEntry {
	var entries []worktreeEntry
	var e worktreeEntry
	inRecord := false
	flush := func() {
		if inRecord {
			entries = append(entries, e)
		}
		e, inRecord = worktreeEntry{}, false
	}
	for _, line := range strings.Split(out, separator) {
		if line == "" {
			flush()
			continue
		}
		inRecord = true
		switch {
		case strings.HasPrefix(line, "worktree "):
			e.path = strings.TrimPrefix(line, "worktree ")
		case line == "bare":
			e.bare = true
		case line == "locked" || strings.HasPrefix(line, "locked "):
			e.locked = true
		case line == "prunable" || strings.HasPrefix(line, "prunable "):
			e.prunable = true
		}
	}
	flush()
	return entries
}

// trimGitLine removes only the line terminator git appends to a path it
// prints, so paths with leading or trailing whitespace survive verbatim.
func trimGitLine(out string) string {
	out = strings.TrimSuffix(out, "\n")
	if runtime.GOOS == "windows" {
		out = strings.TrimSuffix(out, "\r")
	}
	return out
}

func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- fixed git subcommands on resolved directory.
	cmd.Env = gitenv.WithoutDiscovery()
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return string(out), nil
}

// canonicalPath resolves a path printed by git against base. The path is used
// verbatim: Git paths may legitimately begin or end with whitespace.
func canonicalPath(base, path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	cleaned := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

func pathWithinBoundary(boundary, path string) bool {
	if boundary == "" || path == "" {
		return false
	}
	rel, err := filepath.Rel(boundary, path)
	return err == nil && (rel == "." || (!filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

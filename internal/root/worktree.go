package root

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
)

const (
	gitFilePrefix         = "gitdir:"
	maxGitMetadataBytes   = 64 * 1024
	maxGitConfigBytes     = 1024 * 1024
	worktreesDirName      = "worktrees"
	worktreeCommonFile    = "commondir"
	worktreeBackPtrFile   = "gitdir"
	gitHeadFileName       = "HEAD"
	gitConfigFileName     = "config"
	gitWorktreeConfigName = "config.worktree"
	agentLayerConfigFile  = "config.toml"
)

// WorktreeIdentity fingerprints one specific linked Git worktree instance so
// callers can detect removal and recreation at the same filesystem path while
// remaining stable across in-place `git worktree repair` metadata rewrites.
type WorktreeIdentity struct {
	AdminDir         string `json:"admin_dir"`
	RootNode         string `json:"root_node,omitempty"`
	AdminDirNode     string `json:"admin_dir_node,omitempty"`
	CommonDirNode    string `json:"commondir_node,omitempty"`
	CommonDirMtimeNS int64  `json:"commondir_mtime_ns"`
}

// SameInstance reports whether id and other identify the same live linked Git
// worktree instance.
func (id WorktreeIdentity) SameInstance(other WorktreeIdentity) bool {
	if id.AdminDir == "" || other.AdminDir == "" {
		return false
	}
	return id.AdminDir == other.AdminDir &&
		id.RootNode == other.RootNode &&
		id.AdminDirNode == other.AdminDirNode &&
		id.CommonDirNode == other.CommonDirNode &&
		id.CommonDirMtimeNS == other.CommonDirMtimeNS
}

// ProjectRoots describes the resolved configuration root (main checkout) and
// workspace root (active checkout, which is the linked worktree when linked).
type ProjectRoots struct {
	ConfigRoot        string           // Main checkout (or matching monorepo subdir in main)
	WorkspaceRoot     string           // Active checkout (or matching monorepo subdir in worktree; == ConfigRoot if standalone)
	LinkedWorktree    bool             // True when start is inside a linked Git worktree of a non-bare main checkout
	HasWorktreeConfig bool             // True if WorkspaceRoot/.agent-layer/config.toml exists (inactive branch copy)
	WorktreeRoot      string           // Canonical linked worktree Git root (empty if standalone)
	WorktreeIdentity  WorktreeIdentity // Non-zero when LinkedWorktree is true
}

type linkedWorktreeMatch struct {
	worktreeRoot string
	mainRoot     string
	identity     WorktreeIdentity
	startInWT    string
}

type gitBoundaryKind int

const (
	gitBoundaryNone gitBoundaryKind = iota
	gitBoundaryOrdinaryDir
	gitBoundaryLinkedWorktree
	gitBoundaryBareWorktree
)

type gitBoundaryMatch struct {
	kind         gitBoundaryKind
	boundaryRoot string
	linked       linkedWorktreeMatch
}

// FindProjectRoots resolves Agent Layer's configuration root and workspace root
// from start using filesystem metadata only (never invoking git or reading
// GIT_DIR/GIT_WORK_TREE/GIT_COMMON_DIR).
func FindProjectRoots(start string) (ProjectRoots, bool, error) {
	logical, physical, err := resolveStartPaths(start)
	if err != nil {
		return ProjectRoots{}, false, err
	}
	starts := distinctStartPaths(logical, physical)

	// Step 1: Check linked-worktree and bare-repo worktree boundaries across
	// all start candidates before ordinary lookup, so a logical symlink into a
	// linked worktree or bare-repo worktree is not shadowed by an outer
	// checkout. Initialized submodules and separate-git-dir checkouts are
	// classified as ordinary non-linked checkouts and keep Step 2's unbounded
	// walk so submodules without their own .agent-layer/ inherit their
	// enclosing repository.
	var bareBoundary *gitBoundaryMatch
	for _, candidate := range starts {
		boundary, err := detectGitBoundaryFromCandidate(candidate, physical)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		switch boundary.kind {
		case gitBoundaryLinkedWorktree:
			return resolveLinkedProjectRoots(boundary.linked)
		case gitBoundaryBareWorktree:
			if bareBoundary == nil {
				b := boundary
				bareBoundary = &b
			}
		}
	}
	if bareBoundary != nil {
		return findBoundedStandaloneProjectRoots(bareBoundary.boundaryRoot, physical)
	}

	// Step 2: Ordinary / standalone lookup preserving existing unbounded walk
	// for ordinary checkouts and nested plain clones, while mapping any
	// enclosing live linked worktree to its main-checkout config root instead
	// of activating a branch copy or escaping to main as WorkspaceRoot.
	for _, candidate := range starts {
		roots, found, err := findOrdinaryOrEnclosingLinkedRoots(start, candidate, physical)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		if found || roots.LinkedWorktree {
			return roots, found, nil
		}
	}
	return ProjectRoots{}, false, nil
}

// HasLiveLinkedWorktrees reports whether the Git repository containing dir
// currently has at least one live linked Git worktree on disk (using pure
// filesystem metadata, never invoking git).
func HasLiveLinkedWorktrees(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	_, physical, err := resolveStartPaths(dir)
	if err != nil {
		return false
	}
	commonDir, ok := findCommonGitDirForCheck(physical)
	if !ok {
		return false
	}
	worktreesDir := filepath.Join(commonDir, worktreesDirName)
	entries, err := os.ReadDir(worktreesDir)
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		adminDir := filepath.Join(worktreesDir, entry.Name())
		if err := validateGitHeadFile(filepath.Join(adminDir, gitHeadFileName)); err != nil {
			continue
		}
		rawBackPtr, err := readSingleLineMetadataFile(filepath.Join(adminDir, worktreeBackPtrFile))
		if err != nil {
			continue
		}
		backPtrPath := rawBackPtr
		if !filepath.IsAbs(backPtrPath) {
			backPtrPath = filepath.Join(adminDir, backPtrPath)
		}
		if _, err := os.Stat(filepath.Clean(backPtrPath)); err == nil {
			return true
		}
	}
	return false
}

func findCommonGitDirForCheck(start string) (string, bool) {
	dir := start
	for {
		gitPath := filepath.Join(dir, gitDir)
		info, err := os.Stat(gitPath)
		if err == nil {
			if info.IsDir() {
				return gitPath, true
			}
			if info.Mode().IsRegular() {
				target, rerr := readGitFileTarget(gitPath)
				if rerr != nil {
					return "", false
				}
				gitDirPath := target
				if !filepath.IsAbs(gitDirPath) {
					gitDirPath = filepath.Join(dir, gitDirPath)
				}
				gitDirPath = filepath.Clean(gitDirPath)
				if rawCommon, cerr := readSingleLineMetadataFile(filepath.Join(gitDirPath, worktreeCommonFile)); cerr == nil {
					commonPath := rawCommon
					if !filepath.IsAbs(commonPath) {
						commonPath = filepath.Join(gitDirPath, commonPath)
					}
					return filepath.Clean(commonPath), true
				}
				return gitDirPath, true
			}
			return "", false
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func findBoundedStandaloneProjectRoots(boundaryRoot string, physicalStart string) (ProjectRoots, bool, error) {
	foundDir, found, err := findAgentLayerRootBounded(physicalStart, boundaryRoot)
	if err != nil || !found {
		return ProjectRoots{}, false, err
	}
	return ProjectRoots{
		ConfigRoot:    foundDir,
		WorkspaceRoot: foundDir,
	}, true, nil
}

func findAgentLayerRootBounded(start string, boundaryRoot string) (string, bool, error) {
	cur := start
	if cur == "" || !pathWithinBoundary(boundaryRoot, cur) {
		cur = boundaryRoot
	}
	for {
		candidate := filepath.Join(cur, agentLayerDir)
		info, err := os.Stat(candidate)
		if err == nil {
			if !info.IsDir() {
				return "", false, fmt.Errorf(messages.RootPathNotDirFmt, candidate)
			}
			resolved, rerr := filepath.EvalSymlinks(cur)
			if rerr != nil {
				return "", false, fmt.Errorf(messages.RootResolvePathFmt, cur, rerr)
			}
			return filepath.Clean(resolved), true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", false, fmt.Errorf(messages.RootCheckPathFmt, candidate, err)
		}
		if sameCanonicalPath(cur, boundaryRoot) {
			return "", false, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false, nil
		}
		cur = parent
	}
}

func findOrdinaryOrEnclosingLinkedRoots(origStart string, candidate string, physicalStart string) (ProjectRoots, bool, error) {
	dir := candidate
	for {
		// Check whether this ancestor directory is itself a linked Git worktree
		// BEFORE accepting an .agent-layer/ at this directory or walking past
		// it into an outer main checkout.
		match, isLinked, linkErr := inspectLinkedWorktreeAtDir(dir, physicalStart)
		if linkErr != nil {
			return ProjectRoots{}, false, linkErr
		}
		if isLinked {
			return resolveLinkedProjectRoots(match)
		}

		agentLayerPath := filepath.Join(dir, agentLayerDir)
		info, err := os.Stat(agentLayerPath)
		if err == nil {
			if !info.IsDir() {
				return ProjectRoots{}, false, fmt.Errorf(messages.RootPathNotDirFmt, agentLayerPath)
			}
			resolved, rerr := resolveFoundRoot(origStart, dir)
			if rerr != nil {
				return ProjectRoots{}, false, rerr
			}
			return ProjectRoots{
				ConfigRoot:    resolved,
				WorkspaceRoot: resolved,
			}, true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return ProjectRoots{}, false, fmt.Errorf(messages.RootCheckPathFmt, agentLayerPath, err)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return ProjectRoots{}, false, nil
		}
		dir = parent
	}
}

func inspectLinkedWorktreeAtDir(dir string, physicalStart string) (linkedWorktreeMatch, bool, error) {
	gitPath := filepath.Join(dir, gitDir)
	linfo, lerr := os.Lstat(gitPath)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return linkedWorktreeMatch{}, false, nil
		}
		return linkedWorktreeMatch{}, false, fmt.Errorf(messages.RootCheckPathFmt, gitPath, lerr)
	}
	info := linfo
	if linfo.Mode()&os.ModeSymlink != 0 {
		var serr error
		info, serr = os.Stat(gitPath)
		if serr != nil {
			return linkedWorktreeMatch{}, false, fmt.Errorf(messages.RootCheckPathFmt, gitPath, serr)
		}
	}
	if !info.Mode().IsRegular() {
		return linkedWorktreeMatch{}, false, nil
	}
	boundary, err := inspectGitFile(dir, gitPath)
	if err != nil || boundary.kind != gitBoundaryLinkedWorktree {
		return linkedWorktreeMatch{}, false, err
	}
	match := boundary.linked
	match.startInWT = computeStartInWorktree(match.worktreeRoot, dir, physicalStart)
	return match, true, nil
}

// DetectLinkedWorktree reports whether start lies inside a linked Git worktree
// of a non-bare main checkout, even when the main checkout does not yet have an
// .agent-layer/ directory. Malformed, unreadable, dangling, or ambiguous
// linked-worktree metadata fails closed with a non-nil error.
func DetectLinkedWorktree(start string) (ProjectRoots, bool, error) {
	logical, physical, err := resolveStartPaths(start)
	if err != nil {
		return ProjectRoots{}, false, err
	}
	for _, candidate := range distinctStartPaths(logical, physical) {
		boundary, err := detectGitBoundaryFromCandidate(candidate, physical)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		if boundary.kind == gitBoundaryLinkedWorktree {
			roots, _, err := resolveLinkedProjectRoots(boundary.linked)
			if err != nil {
				return ProjectRoots{}, false, err
			}
			return roots, true, nil
		}
	}
	return ProjectRoots{}, false, nil
}

// detectBareWorktreeBoundary returns the canonical checkout root when start
// lies inside a recognized bare-repo worktree, without failing on broken
// metadata so FindRepoRoot retains existing fallback behavior elsewhere.
func detectBareWorktreeBoundary(starts []string, physicalStart string) (string, bool) {
	for _, candidate := range starts {
		boundary, err := detectGitBoundaryFromCandidate(candidate, physicalStart)
		if err != nil {
			continue
		}
		if boundary.kind == gitBoundaryBareWorktree {
			return boundary.boundaryRoot, true
		}
	}
	return "", false
}

// IsLiveLinkedWorktreeRoot reports whether dir is either the Git root of a live
// non-bare linked worktree or a live linked-worktree monorepo project root
// whose corresponding .agent-layer/ exists in main.
func IsLiveLinkedWorktreeRoot(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	logical, physical, err := resolveStartPaths(dir)
	if err != nil {
		return false
	}
	// Direct worktree root check: dir/.git is a live non-bare linked-worktree gitfile.
	for _, candidate := range distinctStartPaths(logical, physical) {
		gitPath := filepath.Join(candidate, gitDir)
		info, lerr := os.Lstat(gitPath)
		if lerr != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			info, lerr = os.Stat(gitPath)
			if lerr != nil {
				continue
			}
		}
		if !info.Mode().IsRegular() {
			continue
		}
		boundary, err := inspectGitFile(candidate, gitPath)
		if err == nil && boundary.kind == gitBoundaryLinkedWorktree && sameCanonicalPath(boundary.linked.worktreeRoot, physical) {
			return true
		}
	}
	// Monorepo subdirectory project root inside a live linked worktree.
	roots, found, err := FindProjectRoots(physical)
	return err == nil && found && roots.LinkedWorktree && sameCanonicalPath(roots.WorkspaceRoot, physical)
}

func resolveLinkedProjectRoots(match linkedWorktreeMatch) (ProjectRoots, bool, error) {
	// Walk from the start directory inside the worktree up to the worktree root
	// so monorepo subdirectory projects (<main>/<rel>/.agent-layer) resolve to
	// ConfigRoot=<main>/<rel> and WorkspaceRoot=<wt>/<rel>.
	cur := match.startInWT
	if cur == "" || !pathWithinBoundary(match.worktreeRoot, cur) {
		cur = match.worktreeRoot
	}
	for {
		rel, err := filepath.Rel(match.worktreeRoot, cur)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		configCandidate := match.mainRoot
		if rel != "." {
			configCandidate = filepath.Join(match.mainRoot, rel)
		}
		agentLayerPath := filepath.Join(configCandidate, agentLayerDir)
		info, statErr := os.Stat(agentLayerPath)
		if statErr == nil {
			if !info.IsDir() {
				return ProjectRoots{}, false, fmt.Errorf(messages.RootPathNotDirFmt, agentLayerPath)
			}
			return ProjectRoots{
				ConfigRoot:        configCandidate,
				WorkspaceRoot:     cur,
				LinkedWorktree:    true,
				HasWorktreeConfig: hasRegularFile(filepath.Join(cur, agentLayerDir, agentLayerConfigFile)),
				WorktreeRoot:      match.worktreeRoot,
				WorktreeIdentity:  match.identity,
			}, true, nil
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return ProjectRoots{}, false, fmt.Errorf(messages.RootCheckPathFmt, agentLayerPath, statErr)
		}
		if cur == match.worktreeRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ProjectRoots{
		ConfigRoot:        match.mainRoot,
		WorkspaceRoot:     match.worktreeRoot,
		LinkedWorktree:    true,
		HasWorktreeConfig: hasRegularFile(filepath.Join(match.worktreeRoot, agentLayerDir, agentLayerConfigFile)),
		WorktreeRoot:      match.worktreeRoot,
		WorktreeIdentity:  match.identity,
	}, false, nil
}

func computeStartInWorktree(worktreeRoot, candidate, physicalStart string) string {
	if pathWithinBoundary(worktreeRoot, physicalStart) {
		return physicalStart
	}
	if resolvedCand, rerr := filepath.EvalSymlinks(candidate); rerr == nil && pathWithinBoundary(worktreeRoot, resolvedCand) {
		return resolvedCand
	}
	return worktreeRoot
}

func detectGitBoundaryFromCandidate(candidate string, physicalStart string) (gitBoundaryMatch, error) {
	dir := candidate
	for {
		gitPath := filepath.Join(dir, gitDir)
		linfo, lerr := os.Lstat(gitPath)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				parent := filepath.Dir(dir)
				if parent == dir {
					return gitBoundaryMatch{}, nil
				}
				dir = parent
				continue
			}
			return gitBoundaryMatch{}, fmt.Errorf(messages.RootCheckPathFmt, gitPath, lerr)
		}

		info := linfo
		if linfo.Mode()&os.ModeSymlink != 0 {
			var serr error
			info, serr = os.Stat(gitPath)
			if serr != nil {
				// A dangling or looping .git symlink cannot be classified safely.
				return gitBoundaryMatch{}, fmt.Errorf(messages.RootCheckPathFmt, gitPath, serr)
			}
		}

		if info.IsDir() {
			// Ordinary checkout boundary (or nested plain clone).
			return gitBoundaryMatch{kind: gitBoundaryOrdinaryDir, boundaryRoot: dir}, nil
		}
		if !info.Mode().IsRegular() {
			return gitBoundaryMatch{}, fmt.Errorf(messages.RootPathNotDirOrFileFmt, gitPath)
		}

		boundary, err := inspectGitFile(dir, gitPath)
		if err != nil {
			return gitBoundaryMatch{}, err
		}
		switch boundary.kind {
		case gitBoundaryLinkedWorktree:
			boundary.linked.startInWT = computeStartInWorktree(boundary.linked.worktreeRoot, candidate, physicalStart)
			return boundary, nil
		case gitBoundaryBareWorktree, gitBoundaryOrdinaryDir:
			return boundary, nil
		default:
			// Broken or non-worktree gitfile whose target does not exist (such
			// as a dangling nested submodule gitfile): continue walking upward
			// so it neither fails closed nor bricks the enclosing checkout.
			parent := filepath.Dir(dir)
			if parent == dir {
				return gitBoundaryMatch{}, nil
			}
			dir = parent
		}
	}
}

func inspectGitFile(dir string, gitFilePath string) (gitBoundaryMatch, error) {
	rawTarget, err := readGitFileTarget(gitFilePath)
	if err != nil {
		return gitBoundaryMatch{}, err
	}
	gitDirPath := rawTarget
	if !filepath.IsAbs(gitDirPath) {
		gitDirPath = filepath.Join(dir, gitDirPath)
	}
	gitDirPath = filepath.Clean(gitDirPath)

	// Submodule gitfiles point under .../modules/<name> (even inside a linked
	// worktree: .../.git/worktrees/<wt>/modules/<name>), and ordinary
	// --separate-git-dir checkouts may happen to live under a directory named
	// "worktrees". Only treat a missing/dangling target as claiming a linked
	// worktree when its grandparent is a verified Git common directory or a
	// missing standard .git / *.git common directory.
	lexicallyClaimsWorktree := parentClaimsLinkedWorktree(gitDirPath)

	linfo, lerr := os.Lstat(gitDirPath)
	if lerr != nil {
		if lexicallyClaimsWorktree {
			return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: gitdir %s is inaccessible: %w", gitFilePath, gitDirPath, lerr)
		}
		return gitBoundaryMatch{}, nil
	}
	info := linfo
	if linfo.Mode()&os.ModeSymlink != 0 {
		var serr error
		info, serr = os.Stat(gitDirPath)
		if serr != nil {
			if lexicallyClaimsWorktree {
				return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: gitdir %s is dangling or unreadable: %w", gitFilePath, gitDirPath, serr)
			}
			return gitBoundaryMatch{}, nil
		}
	}
	if !info.IsDir() {
		if lexicallyClaimsWorktree {
			return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: gitdir %s is not a directory", gitFilePath, gitDirPath)
		}
		return gitBoundaryMatch{}, nil
	}

	realGitDir, err := filepath.EvalSymlinks(gitDirPath)
	if err != nil {
		if lexicallyClaimsWorktree {
			return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: resolve gitdir %s: %w", gitFilePath, gitDirPath, err)
		}
		return gitBoundaryMatch{}, nil
	}
	realGitDir = filepath.Clean(realGitDir)

	commonMetaPath := filepath.Join(realGitDir, worktreeCommonFile)
	backPtrMetaPath := filepath.Join(realGitDir, worktreeBackPtrFile)

	_, commonLErr := os.Lstat(commonMetaPath)
	if commonLErr != nil && !errors.Is(commonLErr, os.ErrNotExist) {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: inspect %s: %w", gitFilePath, commonMetaPath, commonLErr)
	}
	_, backPtrLErr := os.Lstat(backPtrMetaPath)
	if backPtrLErr != nil && !errors.Is(backPtrLErr, os.ErrNotExist) {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: inspect %s: %w", gitFilePath, backPtrMetaPath, backPtrLErr)
	}

	claimsLinkedWorktree := commonLErr == nil || backPtrLErr == nil || parentClaimsLinkedWorktree(realGitDir)
	if !claimsLinkedWorktree {
		// Recognized non-linked checkout with a live gitfile (initialized
		// submodule or --separate-git-dir checkout). Stop Step 1 here so it is
		// not mistaken for a linked worktree, while letting Step 2 preserve
		// ordinary unbounded .agent-layer/ inheritance when the checkout has no
		// .agent-layer/ of its own.
		realDir, rerr := filepath.EvalSymlinks(dir)
		if rerr != nil {
			return gitBoundaryMatch{}, fmt.Errorf(messages.RootResolvePathFmt, dir, rerr)
		}
		return gitBoundaryMatch{
			kind:         gitBoundaryOrdinaryDir,
			boundaryRoot: filepath.Clean(realDir),
		}, nil
	}

	// From this point on, the gitfile claims linked-worktree metadata; fail closed on every violation.
	if commonLErr != nil {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: missing %s", gitFilePath, commonMetaPath)
	}
	if backPtrLErr != nil {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: missing %s", gitFilePath, backPtrMetaPath)
	}
	if err := validateGitHeadFile(filepath.Join(realGitDir, gitHeadFileName)); err != nil {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: %w", gitFilePath, err)
	}

	rawCommonDir, err := readSingleLineMetadataFile(commonMetaPath)
	if err != nil {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: %w", gitFilePath, err)
	}
	commonDirPath := rawCommonDir
	if !filepath.IsAbs(commonDirPath) {
		commonDirPath = filepath.Join(realGitDir, commonDirPath)
	}
	commonDirPath = filepath.Clean(commonDirPath)
	commonStat, err := os.Stat(commonDirPath)
	if err != nil || !commonStat.IsDir() {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: commondir %s is not a readable directory", gitFilePath, commonDirPath)
	}
	realCommonDir, err := filepath.EvalSymlinks(commonDirPath)
	if err != nil {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: resolve commondir %s: %w", gitFilePath, commonDirPath, err)
	}
	realCommonDir = filepath.Clean(realCommonDir)

	// Prove the admin directory belongs to the common directory it names.
	expectedWorktreesDir := filepath.Join(realCommonDir, worktreesDirName)
	wtDirInfo, err := os.Stat(expectedWorktreesDir)
	if err != nil || !wtDirInfo.IsDir() {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: %s is missing a worktrees directory", gitFilePath, realCommonDir)
	}
	adminParentInfo, err := os.Stat(filepath.Dir(realGitDir))
	if err != nil || !os.SameFile(adminParentInfo, wtDirInfo) {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: admin directory %s is not owned by common directory %s", gitFilePath, realGitDir, realCommonDir)
	}

	// Validate the gitdir back-pointer matches this checkout's .git file.
	rawBackPtr, err := readSingleLineMetadataFile(backPtrMetaPath)
	if err != nil {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: %w", gitFilePath, err)
	}
	backPtrPath := rawBackPtr
	if !filepath.IsAbs(backPtrPath) {
		backPtrPath = filepath.Join(realGitDir, backPtrPath)
	}
	backPtrPath = filepath.Clean(backPtrPath)
	backPtrStat, err := os.Stat(backPtrPath)
	if err != nil {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: back-pointer %s is inaccessible: %w", gitFilePath, backPtrPath, err)
	}
	gitFileStat, err := os.Stat(gitFilePath)
	if err != nil || !os.SameFile(backPtrStat, gitFileStat) {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: back-pointer %s does not match checkout .git file", gitFilePath, backPtrPath)
	}

	// Parse <realCommonDir>/config (and <realCommonDir>/config.worktree when
	// extensions.worktreeConfig is enabled) for [core] bare and worktree.
	coreCfg, err := readGitCoreConfig(realCommonDir)
	if err != nil {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: %w", gitFilePath, err)
	}

	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return gitBoundaryMatch{}, fmt.Errorf(messages.RootResolvePathFmt, dir, err)
	}
	realDir = filepath.Clean(realDir)

	if coreCfg.bare {
		// Bare-repo worktree: recognized standalone checkout boundary so it
		// stays standalone even when nested under another initialized checkout.
		return gitBoundaryMatch{
			kind:         gitBoundaryBareWorktree,
			boundaryRoot: realDir,
		}, nil
	}

	realMainRoot, err := resolveMainCheckoutRoot(gitFilePath, realCommonDir, coreCfg.worktree)
	if err != nil {
		return gitBoundaryMatch{}, err
	}
	if sameCanonicalPath(realMainRoot, realDir) {
		return gitBoundaryMatch{}, fmt.Errorf("invalid linked Git worktree metadata at %s: worktree root matches main checkout %s", gitFilePath, realMainRoot)
	}

	identity, err := captureWorktreeIdentity(realDir, realGitDir, commonMetaPath)
	if err != nil {
		return gitBoundaryMatch{}, fmt.Errorf("capture linked Git worktree identity at %s: %w", gitFilePath, err)
	}

	return gitBoundaryMatch{
		kind:         gitBoundaryLinkedWorktree,
		boundaryRoot: realDir,
		linked: linkedWorktreeMatch{
			worktreeRoot: realDir,
			mainRoot:     realMainRoot,
			identity:     identity,
		},
	}, nil
}

func resolveMainCheckoutRoot(gitFilePath string, realCommonDir string, coreWorktree string) (string, error) {
	if coreWorktree != "" {
		mainPath := coreWorktree
		if !filepath.IsAbs(mainPath) {
			mainPath = filepath.Join(realCommonDir, mainPath)
		}
		mainPath = filepath.Clean(mainPath)
		info, err := os.Stat(mainPath)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("invalid linked Git worktree metadata at %s: core.worktree %s is not a readable directory", gitFilePath, mainPath)
		}
		realMainRoot, err := filepath.EvalSymlinks(mainPath)
		if err != nil {
			return "", fmt.Errorf("invalid linked Git worktree metadata at %s: resolve core.worktree %s: %w", gitFilePath, mainPath, err)
		}
		realMainRoot = filepath.Clean(realMainRoot)
		if err := verifyMainReverseMapping(gitFilePath, realMainRoot, realCommonDir); err != nil {
			return "", err
		}
		return realMainRoot, nil
	}

	if filepath.Base(realCommonDir) != gitDir {
		return "", fmt.Errorf("ambiguous linked Git worktree metadata at %s: separate common git directory %s does not set core.worktree; configure core.worktree or use a standard main checkout", gitFilePath, realCommonDir)
	}

	// realCommonDir is already canonicalized and verified to be a directory
	// named ".git" with bare=false and no core.worktree. Git's own worktree
	// metadata stores no separate reverse pointer in that layout and treats
	// filepath.Dir(realCommonDir) as the main checkout.
	candidateMain := filepath.Dir(realCommonDir)
	realMainRoot, err := filepath.EvalSymlinks(candidateMain)
	if err != nil {
		return "", fmt.Errorf("invalid linked Git worktree metadata at %s: resolve main checkout %s: %w", gitFilePath, candidateMain, err)
	}
	return filepath.Clean(realMainRoot), nil
}

func verifyMainReverseMapping(gitFilePath string, realMainRoot string, realCommonDir string) error {
	mainGitPath := filepath.Join(realMainRoot, gitDir)
	linfo, err := os.Lstat(mainGitPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("invalid linked Git worktree metadata at %s: inspect main %s: %w", gitFilePath, mainGitPath, err)
	}
	info := linfo
	if linfo.Mode()&os.ModeSymlink != 0 {
		info, err = os.Stat(mainGitPath)
		if err != nil {
			return fmt.Errorf("invalid linked Git worktree metadata at %s: main %s is dangling or unreadable: %w", gitFilePath, mainGitPath, err)
		}
	}
	commonStat, err := os.Stat(realCommonDir)
	if err != nil {
		return fmt.Errorf("invalid linked Git worktree metadata at %s: stat common dir %s: %w", gitFilePath, realCommonDir, err)
	}
	if info.IsDir() {
		if !os.SameFile(info, commonStat) {
			return fmt.Errorf("invalid linked Git worktree metadata at %s: main %s does not match common directory %s", gitFilePath, mainGitPath, realCommonDir)
		}
		return nil
	}
	if info.Mode().IsRegular() {
		target, err := readGitFileTarget(mainGitPath)
		if err != nil {
			return fmt.Errorf("invalid linked Git worktree metadata at %s: main %s: %w", gitFilePath, mainGitPath, err)
		}
		resolved := target
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(realMainRoot, resolved)
		}
		resolved = filepath.Clean(resolved)
		targetStat, err := os.Stat(resolved)
		if err != nil || !os.SameFile(targetStat, commonStat) {
			return fmt.Errorf("invalid linked Git worktree metadata at %s: main %s points to %s instead of %s", gitFilePath, mainGitPath, resolved, realCommonDir)
		}
		return nil
	}
	return fmt.Errorf("invalid linked Git worktree metadata at %s: main %s is neither directory nor regular file", gitFilePath, mainGitPath)
}

func captureWorktreeIdentity(realWorktreeRoot, realGitDir, commonMetaPath string) (WorktreeIdentity, error) {
	rootInfo, err := os.Lstat(realWorktreeRoot)
	if err != nil {
		return WorktreeIdentity{}, err
	}
	adminDirInfo, err := os.Lstat(realGitDir)
	if err != nil {
		return WorktreeIdentity{}, err
	}
	commonInfo, err := os.Stat(commonMetaPath)
	if err != nil {
		return WorktreeIdentity{}, err
	}
	return WorktreeIdentity{
		AdminDir:         realGitDir,
		RootNode:         fileNodeIdentity(rootInfo),
		AdminDirNode:     fileNodeIdentity(adminDirInfo),
		CommonDirNode:    fileNodeIdentity(commonInfo),
		CommonDirMtimeNS: commonInfo.ModTime().UnixNano(),
	}, nil
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		info, serr := os.Stat(path)
		if serr != nil {
			return nil, serr
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", path)
		}
	} else if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	file, err := os.Open(path) // #nosec G304 -- Git metadata inspection path discovered from filesystem walk.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds maximum metadata size (%d bytes)", path, maxBytes)
	}
	return data, nil
}

func readGitFileTarget(gitFilePath string) (string, error) {
	data, err := readBoundedRegularFile(gitFilePath, maxGitMetadataBytes)
	if err != nil {
		return "", fmt.Errorf("read gitfile %s: %w", gitFilePath, err)
	}
	line, err := parseSingleMetadataLine(gitFilePath, data)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(line, gitFilePrefix) {
		return "", fmt.Errorf("malformed gitfile %s: missing %q prefix", gitFilePath, gitFilePrefix)
	}
	target := strings.Trim(strings.TrimPrefix(line, gitFilePrefix), " \t")
	if target == "" {
		return "", fmt.Errorf("malformed gitfile %s: empty gitdir target", gitFilePath)
	}
	return target, nil
}

func readSingleLineMetadataFile(path string) (string, error) {
	data, err := readBoundedRegularFile(path, maxGitMetadataBytes)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	line, err := parseSingleMetadataLine(path, data)
	if err != nil {
		return "", err
	}
	value := strings.Trim(line, " \t")
	if value == "" {
		return "", fmt.Errorf("malformed Git metadata %s: empty value", path)
	}
	return value, nil
}

func parseSingleMetadataLine(path string, data []byte) (string, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("malformed Git metadata %s: contains NUL byte", path)
	}
	text := string(data)
	text = strings.TrimSuffix(text, "\n")
	text = strings.TrimSuffix(text, "\r")
	if strings.ContainsAny(text, "\r\n") {
		return "", fmt.Errorf("malformed Git metadata %s: must be a single line", path)
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("malformed Git metadata %s: empty file", path)
	}
	return text, nil
}

type gitCoreConfig struct {
	bare           bool
	worktree       string
	worktreeConfig bool
}

func parentClaimsLinkedWorktree(gitDirPath string) bool {
	parent := filepath.Dir(gitDirPath)
	if filepath.Base(parent) != worktreesDirName {
		return false
	}
	grandparent := filepath.Dir(parent)
	if grandparent == parent {
		return false
	}
	if looksLikeGitCommonDir(grandparent) {
		return true
	}
	// When the common directory itself no longer exists (e.g., a dangling
	// gitfile pointing at /nonexistent/repo/.git/worktrees/wt1), treat
	// standard .git / *.git common-dir naming as claiming a linked worktree.
	if _, err := os.Stat(grandparent); errors.Is(err, os.ErrNotExist) {
		base := filepath.Base(grandparent)
		return base == gitDir || strings.HasSuffix(base, gitDir)
	}
	return false
}

func looksLikeGitCommonDir(dir string) bool {
	hits := 0
	if _, err := os.Lstat(filepath.Join(dir, gitHeadFileName)); err == nil {
		hits++
	}
	if _, err := os.Lstat(filepath.Join(dir, gitConfigFileName)); err == nil {
		hits++
	}
	if info, err := os.Stat(filepath.Join(dir, "objects")); err == nil && info.IsDir() {
		hits++
	}
	return hits >= 2
}

func validateGitHeadFile(headPath string) error {
	value, err := readSingleLineMetadataFile(headPath)
	if err != nil {
		return fmt.Errorf("invalid admin HEAD: %w", err)
	}
	if strings.HasPrefix(value, "ref:") {
		ref := strings.TrimLeft(strings.TrimPrefix(value, "ref:"), " \t")
		if !strings.HasPrefix(ref, "refs/") || len(ref) == len("refs/") {
			return fmt.Errorf("malformed admin HEAD %s: symbolic ref must target a path under refs/", headPath)
		}
		for i := 0; i < len(ref); i++ {
			if ref[i] <= 0x20 || ref[i] == 0x7f {
				return fmt.Errorf("malformed admin HEAD %s: invalid character in symbolic ref", headPath)
			}
		}
		return nil
	}
	if isGitObjectID(value) {
		return nil
	}
	return fmt.Errorf("malformed admin HEAD %s: expected symbolic ref or 40/64-char hex object ID", headPath)
}

func isGitObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		isHex := (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func readGitCoreConfig(commonDir string) (gitCoreConfig, error) {
	configPath := filepath.Join(commonDir, gitConfigFileName)
	data, err := readBoundedRegularFile(configPath, maxGitConfigBytes)
	if err != nil {
		return gitCoreConfig{}, fmt.Errorf("read Git config %s: %w", configPath, err)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return gitCoreConfig{}, fmt.Errorf("malformed Git config %s: contains NUL byte", configPath)
	}
	var out gitCoreConfig
	if err := parseGitCoreConfigInto(configPath, string(data), true, &out); err != nil {
		return gitCoreConfig{}, err
	}
	if !out.worktreeConfig {
		return out, nil
	}
	wtConfigPath := filepath.Join(commonDir, gitWorktreeConfigName)
	if _, err := os.Lstat(wtConfigPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return gitCoreConfig{}, fmt.Errorf("inspect Git worktree config %s: %w", wtConfigPath, err)
	}
	wtData, err := readBoundedRegularFile(wtConfigPath, maxGitConfigBytes)
	if err != nil {
		return gitCoreConfig{}, fmt.Errorf("read Git worktree config %s: %w", wtConfigPath, err)
	}
	if bytes.IndexByte(wtData, 0) >= 0 {
		return gitCoreConfig{}, fmt.Errorf("malformed Git worktree config %s: contains NUL byte", wtConfigPath)
	}
	if err := parseGitCoreConfigInto(wtConfigPath, string(wtData), false, &out); err != nil {
		return gitCoreConfig{}, err
	}
	return out, nil
}

func parseGitCoreConfigInto(configPath string, content string, readExtensions bool, out *gitCoreConfig) error {
	section := ""
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		// Handle Git INI backslash line continuations.
		for strings.HasSuffix(line, `\`) && i+1 < len(lines) && !hasOddTrailingBackslashesEvenCheck(line) {
			line = strings.TrimSuffix(line, `\`) + lines[i+1]
			i++
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			headerEnd := strings.IndexByte(trimmed, ']')
			if headerEnd < 0 {
				return fmt.Errorf("malformed Git config %s: unterminated section header", configPath)
			}
			header := strings.TrimSpace(trimmed[1:headerEnd])
			// Ignore subsections such as [core "foo"]; only plain [core] and
			// [extensions] apply.
			switch {
			case strings.EqualFold(header, "core"):
				section = "core"
			case readExtensions && strings.EqualFold(header, "extensions"):
				section = "extensions"
			default:
				section = ""
			}
			rest := strings.TrimSpace(trimmed[headerEnd+1:])
			if rest == "" || strings.HasPrefix(rest, "#") || strings.HasPrefix(rest, ";") {
				continue
			}
			// Git allows a key=value on the same line immediately after [section].
			trimmed = rest
		}
		if section == "" {
			continue
		}
		key, rawVal, hasEq := strings.Cut(trimmed, "=")
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if section == "extensions" {
			if strings.EqualFold(key, "worktreeconfig") {
				if !hasEq {
					out.worktreeConfig = true
					continue
				}
				val, err := parseGitConfigValue(rawVal)
				if err != nil {
					return fmt.Errorf("malformed Git config %s extensions.worktreeConfig: %w", configPath, err)
				}
				b, err := parseGitBool(val)
				if err != nil {
					return fmt.Errorf("malformed Git config %s extensions.worktreeConfig: %w", configPath, err)
				}
				out.worktreeConfig = b
			}
			continue
		}
		switch strings.ToLower(key) {
		case "bare":
			if !hasEq {
				// Git treats a bare key with no '=' as boolean true.
				out.bare = true
				continue
			}
			val, err := parseGitConfigValue(rawVal)
			if err != nil {
				return fmt.Errorf("malformed Git config %s core.bare: %w", configPath, err)
			}
			b, err := parseGitBool(val)
			if err != nil {
				return fmt.Errorf("malformed Git config %s core.bare: %w", configPath, err)
			}
			out.bare = b
		case "worktree":
			if !hasEq {
				return fmt.Errorf("malformed Git config %s: core.worktree requires a value", configPath)
			}
			val, err := parseGitConfigValue(rawVal)
			if err != nil {
				return fmt.Errorf("malformed Git config %s core.worktree: %w", configPath, err)
			}
			out.worktree = val
		}
	}
	return nil
}

func hasOddTrailingBackslashesEvenCheck(line string) bool {
	count := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		count++
	}
	return count%2 == 0
}

func parseGitConfigValue(raw string) (string, error) {
	var b strings.Builder
	inQuote := false
	i := 0
	for i < len(raw) {
		ch := raw[i]
		if !inQuote && (ch == '#' || ch == ';') {
			break
		}
		if ch == '"' {
			inQuote = !inQuote
			i++
			continue
		}
		if ch == '\\' {
			if i+1 >= len(raw) {
				return "", errors.New("trailing escape")
			}
			i++
			switch raw[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'b':
				b.WriteByte('\b')
			case '\\', '"':
				b.WriteByte(raw[i])
			default:
				return "", fmt.Errorf("unsupported escape \\%c", raw[i])
			}
			i++
			continue
		}
		b.WriteByte(ch)
		i++
	}
	if inQuote {
		return "", errors.New("unterminated quote")
	}
	return strings.TrimSpace(b.String()), nil
}

func parseGitBool(val string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "true", "yes", "on", "1":
		return true, nil
	case "false", "no", "off", "0", "":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", val)
	}
}

func hasRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func sameCanonicalPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func pathWithinBoundary(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

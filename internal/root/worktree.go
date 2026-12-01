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
	gitFilePrefix        = "gitdir:"
	maxGitMetadataBytes  = 64 * 1024
	maxGitConfigBytes    = 1024 * 1024
	worktreesDirName     = "worktrees"
	worktreeCommonFile   = "commondir"
	worktreeBackPtrFile  = "gitdir"
	gitConfigFileName    = "config"
	agentLayerConfigFile = "config.toml"
)

// WorktreeIdentity fingerprints one specific linked Git worktree instance so
// callers can detect removal and recreation at the same filesystem path.
type WorktreeIdentity struct {
	AdminDir         string `json:"admin_dir"`
	RootNode         string `json:"root_node,omitempty"`
	GitFileNode      string `json:"git_file_node,omitempty"`
	GitFileMtimeNS   int64  `json:"git_file_mtime_ns"`
	AdminDirNode     string `json:"admin_dir_node,omitempty"`
	CommonDirMtimeNS int64  `json:"commondir_mtime_ns"`
	BackPtrMtimeNS   int64  `json:"backptr_mtime_ns"`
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

// FindProjectRoots resolves Agent Layer's configuration root and workspace root
// from start using filesystem metadata only (never invoking git or reading
// GIT_DIR/GIT_WORK_TREE/GIT_COMMON_DIR).
func FindProjectRoots(start string) (ProjectRoots, bool, error) {
	logical, physical, err := resolveStartPaths(start)
	if err != nil {
		return ProjectRoots{}, false, err
	}
	starts := distinctStartPaths(logical, physical)

	// Step 1: Check linked-worktree boundaries across all start candidates
	// before applying the ordinary unbounded .agent-layer/ lookup, so a logical
	// symlink into a linked worktree is not shadowed by an ordinary ancestor.
	for _, candidate := range starts {
		match, isLinked, err := detectLinkedWorktreeFromCandidate(candidate, physical)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		if isLinked {
			return resolveLinkedProjectRoots(match)
		}
	}

	// Step 2: Ordinary / standalone lookup preserving exact existing unbounded walk.
	for _, candidate := range starts {
		foundDir, found, err := findAgentLayerRoot(candidate)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		if !found {
			continue
		}
		resolved, err := resolveFoundRoot(start, foundDir)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		// Never mistake a linked worktree's inactive branch .agent-layer/ for a
		// standalone checkout (for example when walking out of an uninitialized
		// submodule living inside a linked worktree).
		if _, insideLinked, linkErr := detectLinkedWorktreeFromCandidate(resolved, resolved); linkErr != nil {
			return ProjectRoots{}, false, linkErr
		} else if insideLinked {
			continue
		}
		return ProjectRoots{
			ConfigRoot:    resolved,
			WorkspaceRoot: resolved,
		}, true, nil
	}
	return ProjectRoots{}, false, nil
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
		match, isLinked, err := detectLinkedWorktreeFromCandidate(candidate, physical)
		if err != nil {
			return ProjectRoots{}, false, err
		}
		if isLinked {
			roots, _, err := resolveLinkedProjectRoots(match)
			if err != nil {
				return ProjectRoots{}, false, err
			}
			return roots, true, nil
		}
	}
	return ProjectRoots{}, false, nil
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
		match, isLinked, err := inspectGitFile(candidate, gitPath)
		if err == nil && isLinked && sameCanonicalPath(match.worktreeRoot, physical) {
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

func detectLinkedWorktreeFromCandidate(candidate string, physicalStart string) (linkedWorktreeMatch, bool, error) {
	dir := candidate
	for {
		gitPath := filepath.Join(dir, gitDir)
		linfo, lerr := os.Lstat(gitPath)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				parent := filepath.Dir(dir)
				if parent == dir {
					return linkedWorktreeMatch{}, false, nil
				}
				dir = parent
				continue
			}
			return linkedWorktreeMatch{}, false, fmt.Errorf(messages.RootCheckPathFmt, gitPath, lerr)
		}

		info := linfo
		if linfo.Mode()&os.ModeSymlink != 0 {
			var serr error
			info, serr = os.Stat(gitPath)
			if serr != nil {
				// A dangling or looping .git symlink cannot be classified safely.
				return linkedWorktreeMatch{}, false, fmt.Errorf(messages.RootCheckPathFmt, gitPath, serr)
			}
		}

		if info.IsDir() {
			// Ordinary checkout boundary.
			return linkedWorktreeMatch{}, false, nil
		}
		if !info.Mode().IsRegular() {
			return linkedWorktreeMatch{}, false, fmt.Errorf(messages.RootPathNotDirOrFileFmt, gitPath)
		}

		match, isLinked, err := inspectGitFile(dir, gitPath)
		if err != nil || !isLinked {
			return linkedWorktreeMatch{}, false, err
		}
		startInWT := physicalStart
		if !pathWithinBoundary(match.worktreeRoot, startInWT) {
			if resolvedCand, rerr := filepath.EvalSymlinks(candidate); rerr == nil && pathWithinBoundary(match.worktreeRoot, resolvedCand) {
				startInWT = resolvedCand
			} else {
				startInWT = match.worktreeRoot
			}
		}
		match.startInWT = startInWT
		return match, true, nil
	}
}

func inspectGitFile(dir string, gitFilePath string) (linkedWorktreeMatch, bool, error) {
	rawTarget, err := readGitFileTarget(gitFilePath)
	if err != nil {
		return linkedWorktreeMatch{}, false, err
	}
	gitDirPath := rawTarget
	if !filepath.IsAbs(gitDirPath) {
		gitDirPath = filepath.Join(dir, gitDirPath)
	}
	gitDirPath = filepath.Clean(gitDirPath)

	// Submodule gitfiles point under .../modules/<name> (even inside a linked
	// worktree: .../.git/worktrees/<wt>/modules/<name>), never directly under
	// .../worktrees/<name>.
	lexicallyClaimsWorktree := filepath.Base(filepath.Dir(gitDirPath)) == worktreesDirName

	linfo, lerr := os.Lstat(gitDirPath)
	if lerr != nil {
		if lexicallyClaimsWorktree {
			return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: gitdir %s is inaccessible: %w", gitFilePath, gitDirPath, lerr)
		}
		return linkedWorktreeMatch{}, false, nil
	}
	info := linfo
	if linfo.Mode()&os.ModeSymlink != 0 {
		var serr error
		info, serr = os.Stat(gitDirPath)
		if serr != nil {
			if lexicallyClaimsWorktree {
				return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: gitdir %s is dangling or unreadable: %w", gitFilePath, gitDirPath, serr)
			}
			return linkedWorktreeMatch{}, false, nil
		}
	}
	if !info.IsDir() {
		if lexicallyClaimsWorktree {
			return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: gitdir %s is not a directory", gitFilePath, gitDirPath)
		}
		return linkedWorktreeMatch{}, false, nil
	}

	realGitDir, err := filepath.EvalSymlinks(gitDirPath)
	if err != nil {
		if lexicallyClaimsWorktree {
			return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: resolve gitdir %s: %w", gitFilePath, gitDirPath, err)
		}
		return linkedWorktreeMatch{}, false, nil
	}
	realGitDir = filepath.Clean(realGitDir)

	commonMetaPath := filepath.Join(realGitDir, worktreeCommonFile)
	backPtrMetaPath := filepath.Join(realGitDir, worktreeBackPtrFile)

	commonLInfo, commonLErr := os.Lstat(commonMetaPath)
	if commonLErr != nil && !errors.Is(commonLErr, os.ErrNotExist) {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: inspect %s: %w", gitFilePath, commonMetaPath, commonLErr)
	}
	backPtrLInfo, backPtrLErr := os.Lstat(backPtrMetaPath)
	if backPtrLErr != nil && !errors.Is(backPtrLErr, os.ErrNotExist) {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: inspect %s: %w", gitFilePath, backPtrMetaPath, backPtrLErr)
	}

	claimsLinkedWorktree := commonLErr == nil || backPtrLErr == nil || filepath.Base(filepath.Dir(realGitDir)) == worktreesDirName
	if !claimsLinkedWorktree {
		// Standalone checkout with a gitfile (initialized submodule or --separate-git-dir main checkout).
		return linkedWorktreeMatch{}, false, nil
	}

	// From this point on, the gitfile claims linked-worktree metadata; fail closed on every violation.
	if commonLErr != nil {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: missing %s", gitFilePath, commonMetaPath)
	}
	if backPtrLErr != nil {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: missing %s", gitFilePath, backPtrMetaPath)
	}

	rawCommonDir, err := readSingleLineMetadataFile(commonMetaPath)
	if err != nil {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: %w", gitFilePath, err)
	}
	commonDirPath := rawCommonDir
	if !filepath.IsAbs(commonDirPath) {
		commonDirPath = filepath.Join(realGitDir, commonDirPath)
	}
	commonDirPath = filepath.Clean(commonDirPath)
	commonStat, err := os.Stat(commonDirPath)
	if err != nil || !commonStat.IsDir() {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: commondir %s is not a readable directory", gitFilePath, commonDirPath)
	}
	realCommonDir, err := filepath.EvalSymlinks(commonDirPath)
	if err != nil {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: resolve commondir %s: %w", gitFilePath, commonDirPath, err)
	}
	realCommonDir = filepath.Clean(realCommonDir)

	// Prove the admin directory belongs to the common directory it names.
	expectedWorktreesDir := filepath.Join(realCommonDir, worktreesDirName)
	wtDirInfo, err := os.Stat(expectedWorktreesDir)
	if err != nil || !wtDirInfo.IsDir() {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: %s is missing a worktrees directory", gitFilePath, realCommonDir)
	}
	adminParentInfo, err := os.Stat(filepath.Dir(realGitDir))
	if err != nil || !os.SameFile(adminParentInfo, wtDirInfo) {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: admin directory %s is not owned by common directory %s", gitFilePath, realGitDir, realCommonDir)
	}

	// Validate the gitdir back-pointer matches this checkout's .git file.
	rawBackPtr, err := readSingleLineMetadataFile(backPtrMetaPath)
	if err != nil {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: %w", gitFilePath, err)
	}
	backPtrPath := rawBackPtr
	if !filepath.IsAbs(backPtrPath) {
		backPtrPath = filepath.Join(realGitDir, backPtrPath)
	}
	backPtrPath = filepath.Clean(backPtrPath)
	backPtrStat, err := os.Stat(backPtrPath)
	if err != nil {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: back-pointer %s is inaccessible: %w", gitFilePath, backPtrPath, err)
	}
	gitFileStat, err := os.Stat(gitFilePath)
	if err != nil || !os.SameFile(backPtrStat, gitFileStat) {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: back-pointer %s does not match checkout .git file", gitFilePath, backPtrPath)
	}

	// Parse <realCommonDir>/config for [core] bare and worktree.
	configPath := filepath.Join(realCommonDir, gitConfigFileName)
	coreCfg, err := readGitCoreConfig(configPath)
	if err != nil {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: %w", gitFilePath, err)
	}
	if coreCfg.bare {
		// Bare-repo worktree: behaves as a standalone checkout.
		return linkedWorktreeMatch{}, false, nil
	}

	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return linkedWorktreeMatch{}, false, fmt.Errorf(messages.RootResolvePathFmt, dir, err)
	}
	realDir = filepath.Clean(realDir)

	realMainRoot, err := resolveMainCheckoutRoot(gitFilePath, realCommonDir, coreCfg.worktree)
	if err != nil {
		return linkedWorktreeMatch{}, false, err
	}
	if sameCanonicalPath(realMainRoot, realDir) {
		return linkedWorktreeMatch{}, false, fmt.Errorf("invalid linked Git worktree metadata at %s: worktree root matches main checkout %s", gitFilePath, realMainRoot)
	}

	identity, err := captureWorktreeIdentity(realDir, gitFilePath, realGitDir, commonLInfo, backPtrLInfo)
	if err != nil {
		return linkedWorktreeMatch{}, false, fmt.Errorf("capture linked Git worktree identity at %s: %w", gitFilePath, err)
	}

	return linkedWorktreeMatch{
		worktreeRoot: realDir,
		mainRoot:     realMainRoot,
		identity:     identity,
	}, true, nil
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

	candidateMain := filepath.Dir(realCommonDir)
	mainGitPath := filepath.Join(candidateMain, gitDir)
	mainGitLInfo, err := os.Lstat(mainGitPath)
	if err != nil {
		return "", fmt.Errorf("invalid linked Git worktree metadata at %s: inspect main %s: %w", gitFilePath, mainGitPath, err)
	}
	if mainGitLInfo.Mode()&os.ModeSymlink != 0 || !mainGitLInfo.IsDir() {
		return "", fmt.Errorf("invalid linked Git worktree metadata at %s: main %s must be a real directory", gitFilePath, mainGitPath)
	}
	commonStat, err := os.Stat(realCommonDir)
	if err != nil || !os.SameFile(mainGitLInfo, commonStat) {
		return "", fmt.Errorf("invalid linked Git worktree metadata at %s: main %s does not match common directory %s", gitFilePath, mainGitPath, realCommonDir)
	}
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

func captureWorktreeIdentity(realWorktreeRoot, gitFilePath, realGitDir string, commonLInfo, backPtrLInfo os.FileInfo) (WorktreeIdentity, error) {
	rootInfo, err := os.Lstat(realWorktreeRoot)
	if err != nil {
		return WorktreeIdentity{}, err
	}
	gitFileInfo, err := os.Lstat(gitFilePath)
	if err != nil {
		return WorktreeIdentity{}, err
	}
	adminDirInfo, err := os.Lstat(realGitDir)
	if err != nil {
		return WorktreeIdentity{}, err
	}
	return WorktreeIdentity{
		AdminDir:         realGitDir,
		RootNode:         fileNodeIdentity(rootInfo),
		GitFileNode:      fileNodeIdentity(gitFileInfo),
		GitFileMtimeNS:   gitFileInfo.ModTime().UnixNano(),
		AdminDirNode:     fileNodeIdentity(adminDirInfo),
		CommonDirMtimeNS: commonLInfo.ModTime().UnixNano(),
		BackPtrMtimeNS:   backPtrLInfo.ModTime().UnixNano(),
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
	bare     bool
	worktree string
}

func readGitCoreConfig(configPath string) (gitCoreConfig, error) {
	data, err := readBoundedRegularFile(configPath, maxGitConfigBytes)
	if err != nil {
		return gitCoreConfig{}, fmt.Errorf("read Git config %s: %w", configPath, err)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return gitCoreConfig{}, fmt.Errorf("malformed Git config %s: contains NUL byte", configPath)
	}
	return parseGitCoreConfig(configPath, string(data))
}

func parseGitCoreConfig(configPath string, content string) (gitCoreConfig, error) {
	var out gitCoreConfig
	inCore := false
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
				return gitCoreConfig{}, fmt.Errorf("malformed Git config %s: unterminated section header", configPath)
			}
			header := strings.TrimSpace(trimmed[1:headerEnd])
			// Ignore subsections such as [core "foo"]; only plain [core] applies.
			inCore = strings.EqualFold(header, "core")
			rest := strings.TrimSpace(trimmed[headerEnd+1:])
			if rest == "" || strings.HasPrefix(rest, "#") || strings.HasPrefix(rest, ";") {
				continue
			}
			// Git allows a key=value on the same line immediately after [section].
			trimmed = rest
		}
		if !inCore {
			continue
		}
		key, rawVal, hasEq := strings.Cut(trimmed, "=")
		key = strings.TrimSpace(key)
		if key == "" {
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
				return gitCoreConfig{}, fmt.Errorf("malformed Git config %s core.bare: %w", configPath, err)
			}
			b, err := parseGitBool(val)
			if err != nil {
				return gitCoreConfig{}, fmt.Errorf("malformed Git config %s core.bare: %w", configPath, err)
			}
			out.bare = b
		case "worktree":
			if !hasEq {
				return gitCoreConfig{}, fmt.Errorf("malformed Git config %s: core.worktree requires a value", configPath)
			}
			val, err := parseGitConfigValue(rawVal)
			if err != nil {
				return gitCoreConfig{}, fmt.Errorf("malformed Git config %s core.worktree: %w", configPath, err)
			}
			out.worktree = val
		}
	}
	return out, nil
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

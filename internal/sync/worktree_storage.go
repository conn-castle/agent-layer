package sync

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitrepo"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

var linkedWorktreeSharedDirs = []string{projectpaths.Working, projectpaths.Cache}

func isLinkedWorktreeRoots(configRoot, workspaceRoot string) bool {
	return configRoot != "" && workspaceRoot != "" && filepath.Clean(configRoot) != filepath.Clean(workspaceRoot)
}

// preflightLinkedWorktreeSharedStorage verifies that linked-worktree shared
// storage paths have no conflicts before sync writes any workspace files.
// It returns the empty directories sync can replace with symlinks.
func preflightLinkedWorktreeSharedStorage(sys System, configRoot, workspaceRoot string) ([]string, error) {
	wsAgentLayer := filepath.Join(workspaceRoot, ".agent-layer")
	_, wsExists, wsErr := inspectRealDirectory(sys, wsAgentLayer)
	if wsErr != nil {
		return nil, fmt.Errorf("prepare worktree .agent-layer: %w", wsErr)
	}
	var emptyDirs []string
	for _, relPath := range linkedWorktreeSharedDirs {
		mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
		if _, _, mainErr := inspectRealDirectory(sys, mainDir); mainErr != nil {
			return nil, fmt.Errorf("prepare main shared storage %s: %w", mainDir, mainErr)
		}
		if !wsExists {
			continue
		}
		linkPath := filepath.Join(workspaceRoot, filepath.FromSlash(relPath))
		state, err := classifyLinkedWorktreeSharedEntry(sys, linkPath, func() bool {
			return linkedWorktreeSharedLinkTargetsMain(sys, linkPath, mainDir)
		})
		if err != nil {
			return nil, err
		}
		if message, fix, conflict := sharedStorageConflict(state, linkPath, mainDir); conflict {
			return nil, fmt.Errorf("%s %s", message, fix)
		}
		if state == sharedStorageEmptyDir {
			emptyDirs = append(emptyDirs, linkPath)
		}
	}
	return emptyDirs, nil
}

// IsLinkedWorktreeSynced checks initial sync completion without taking a lock
// or writing to either checkout.
func IsLinkedWorktreeSynced(configRoot, workspaceRoot string) (bool, error) {
	return isLinkedWorktreeSynced(RealSystem{}, configRoot, workspaceRoot)
}

// isLinkedWorktreeSynced reports whether workspaceRoot (a linked Git worktree
// of configRoot) has already completed an initial sync.
//
// Because syncLinkedWorktreeSharedStorage runs last in linked-worktree sync,
// having both working/ and cache/ symlinks resolve to configRoot's real
// directories alongside a regular AGENTS.md proves a completed sync without
// maintaining extra state or parsing AGENTS.md contents.
func isLinkedWorktreeSynced(sys System, configRoot, workspaceRoot string) (bool, error) {
	if sys == nil {
		return false, fmt.Errorf(messages.SyncSystemRequired)
	}
	if !isLinkedWorktreeRoots(configRoot, workspaceRoot) {
		return false, nil
	}
	wsAgentLayer := filepath.Join(workspaceRoot, ".agent-layer")
	_, wsExists, wsErr := inspectRealDirectory(sys, wsAgentLayer)
	if wsErr != nil {
		if wsExists {
			return false, nil
		}
		return false, wsErr
	}
	if !wsExists {
		return false, nil
	}
	for _, relPath := range linkedWorktreeSharedDirs {
		mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
		mainInfo, mainExists, mainErr := inspectRealDirectory(sys, mainDir)
		if mainErr != nil {
			if mainExists {
				return false, nil
			}
			return false, mainErr
		}
		if !mainExists {
			return false, nil
		}
		linkPath := filepath.Join(workspaceRoot, filepath.FromSlash(relPath))
		state, err := classifyLinkedWorktreeSharedEntry(sys, linkPath, func() bool {
			targetInfo, statErr := sys.Stat(linkPath)
			return statErr == nil && os.SameFile(targetInfo, mainInfo)
		})
		if err != nil {
			return false, err
		}
		if state != sharedStorageLinked {
			return false, nil
		}
	}
	agentsPath := filepath.Join(workspaceRoot, "AGENTS.md")
	agentsInfo, err := sys.Lstat(agentsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("inspect linked worktree instructions %s: %w", agentsPath, err)
	}
	return agentsInfo.Mode().IsRegular(), nil
}

var linkedWorktreeSyncInputFiles = []string{
	"config.toml",
	"commands.allow",
	"gitignore.block",
	"al.version",
	".env",
	"claude-statusline.sh",
	"statusline.sh",
	"codex-statusline.toml",
}

func linkedWorktreeSyncStampPath(configRoot, workspaceRoot string) string {
	canonical := filepath.Clean(workspaceRoot)
	if resolved, err := filepath.EvalSymlinks(canonical); err == nil {
		canonical = filepath.Clean(resolved)
	} else if abs, err := filepath.Abs(canonical); err == nil {
		canonical = filepath.Clean(abs)
	}
	sum := sha256.Sum256([]byte(canonical))
	return filepath.Join(configRoot, ".agent-layer", "state", "worktree-sync", hex.EncodeToString(sum[:])+".sha256")
}

func writeHashField(h hash.Hash, data []byte) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(data)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(data)
}

type linkedWorktreeSyncStamp struct {
	project   string
	user      string
	userKnown bool
}

func linkedWorktreeSyncFingerprint(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) (linkedWorktreeSyncStamp, error) {
	h := sha256.New()
	for _, name := range linkedWorktreeSyncInputFiles {
		writeHashField(h, []byte("file:"+name))
		path := filepath.Join(configRoot, ".agent-layer", name)
		data, err := readRegularFile(sys, path)
		if errors.Is(err, os.ErrNotExist) {
			writeHashField(h, []byte("missing"))
			continue
		}
		if err != nil {
			return linkedWorktreeSyncStamp{}, fmt.Errorf(messages.SyncReadFailedFmt, path, err)
		}
		writeHashField(h, []byte("present"))
		writeHashField(h, data)
	}
	for _, instr := range project.Instructions {
		if instr.Scope == config.ScopeUser {
			continue
		}
		writeHashField(h, []byte("instr:"+instr.Name))
		writeHashField(h, []byte(instr.Content))
	}
	skills := make([]config.Skill, 0, len(project.Skills))
	for _, skill := range project.Skills {
		if skill.Scope == config.ScopeUser {
			continue
		}
		skills = append(skills, skill)
	}
	sort.Slice(skills, func(i, j int) bool { return skills[i].Name < skills[j].Name })
	for _, skill := range skills {
		writeHashField(h, []byte("skill:"+skill.Name))
		writeHashField(h, []byte(skill.Tree.Hash()))
	}
	writeHashField(h, []byte("dev:"+versiondispatch.DevelopmentExecutableForRoots(configRoot, workspaceRoot)))
	herdrDev, err := canonicalHerdRDevelopmentExecutable(configRoot, workspaceRoot)
	if err != nil {
		return linkedWorktreeSyncStamp{}, err
	}
	writeHashField(h, []byte("herdr-dev:"+herdrDev))
	return linkedWorktreeSyncStamp{
		project: hex.EncodeToString(h.Sum(nil)),
		user:    linkedWorktreeUserSyncFingerprint(project),
	}, nil
}

// linkedWorktreeUserSyncFingerprint hashes the effective user-scoped
// instructions and skills composed into project. Returns "" when User Config
// contributes no effective items so legacy single-hash stamps stay quiet when
// User Config is inactive and auto-refresh once User Config contributes items.
func linkedWorktreeUserSyncFingerprint(project *config.ProjectConfig) string {
	if project == nil {
		return ""
	}
	var userInstructions []config.InstructionFile
	for _, instr := range project.Instructions {
		if instr.Scope == config.ScopeUser {
			userInstructions = append(userInstructions, instr)
		}
	}
	var userSkills []config.Skill
	for _, skill := range project.Skills {
		if skill.Scope == config.ScopeUser {
			userSkills = append(userSkills, skill)
		}
	}
	if len(userInstructions) == 0 && len(userSkills) == 0 {
		return ""
	}
	h := sha256.New()
	for _, instr := range userInstructions {
		writeHashField(h, []byte("user-instr:"+instr.Name))
		writeHashField(h, []byte(instr.Content))
	}
	sort.Slice(userSkills, func(i, j int) bool { return userSkills[i].Name < userSkills[j].Name })
	for _, skill := range userSkills {
		writeHashField(h, []byte("user-skill:"+skill.Name))
		writeHashField(h, []byte(skill.Tree.Hash()))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func parseLinkedWorktreeSyncStamp(raw []byte) linkedWorktreeSyncStamp {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return linkedWorktreeSyncStamp{}
	}
	if !strings.Contains(text, "=") {
		if !isSHA256Hex(text) {
			return linkedWorktreeSyncStamp{}
		}
		// Backward compatibility with legacy single-hash project stamps written
		// before machine-level User Config existed (prior user state was empty).
		return linkedWorktreeSyncStamp{project: text, userKnown: true}
	}
	var stamp linkedWorktreeSyncStamp
	for _, line := range strings.Split(text, "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "project":
			stamp.project = val
		case "user":
			if val != "" && !isSHA256Hex(val) {
				return linkedWorktreeSyncStamp{}
			}
			stamp.user = val
			stamp.userKnown = true
		}
	}
	return stamp
}

func isSHA256Hex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func readLinkedWorktreeSyncStamp(sys System, configRoot, workspaceRoot string) (linkedWorktreeSyncStamp, bool, error) {
	raw, err := readRegularFile(sys, linkedWorktreeSyncStampPath(configRoot, workspaceRoot))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return linkedWorktreeSyncStamp{}, false, nil
		}
		return linkedWorktreeSyncStamp{}, false, err
	}
	return parseLinkedWorktreeSyncStamp(raw), true, nil
}

func writeLinkedWorktreeSyncStamp(sys System, configRoot, workspaceRoot string, stamp linkedWorktreeSyncStamp) error {
	stampPath := linkedWorktreeSyncStampPath(configRoot, workspaceRoot)
	if err := sys.MkdirAll(filepath.Dir(stampPath), 0o750); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, filepath.Dir(stampPath), err)
	}
	content := fmt.Sprintf("project=%s\nuser=%s\n", stamp.project, stamp.user)
	if err := sys.WriteFileAtomic(stampPath, []byte(content), 0o600); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, stampPath, err)
	}
	return nil
}

// invalidateLinkedWorktreeSyncStamp removes any readable sync stamp before
// generated files in workspaceRoot are modified so a partial or interrupted
// sync/refresh cannot leave a stale stamp trusting partially written outputs.
func invalidateLinkedWorktreeSyncStamp(sys System, configRoot, workspaceRoot string) error {
	stampPath := linkedWorktreeSyncStampPath(configRoot, workspaceRoot)
	info, err := sys.Lstat(stampPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect linked worktree sync stamp %s before sync: %w", stampPath, err)
	}
	if info.IsDir() {
		// A directory already fails readLinkedWorktreeSyncStamp and forces reconciliation.
		return nil
	}
	if err := sys.Remove(stampPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("invalidate linked worktree sync stamp %s before sync: %w", stampPath, err)
	}
	return nil
}

func linkedWorktreeSyncStampWarning(configRoot string, err error) warnings.Warning {
	return warnings.Warning{
		Code:     warnings.CodeLinkedWorktreeSyncStale,
		Subject:  ".agent-layer",
		Message:  fmt.Sprintf("could not record linked worktree sync stamp for %s: %v", configRoot, err),
		Fix:      messages.WarningsLinkedWorktreeSyncStaleFix,
		Source:   warnings.SourceInternal,
		Severity: warnings.SeverityWarning,
	}
}

func checkLinkedWorktreeSyncStale(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) *warnings.Warning {
	current, err := linkedWorktreeSyncFingerprint(sys, configRoot, workspaceRoot, project)
	if err == nil {
		if recorded, ok, readErr := readLinkedWorktreeSyncStamp(sys, configRoot, workspaceRoot); readErr == nil && ok &&
			recorded.project != "" && recorded.project == current.project && recorded.userKnown && recorded.user == current.user {
			return nil
		}
	}
	return &warnings.Warning{
		Code:     warnings.CodeLinkedWorktreeSyncStale,
		Subject:  ".agent-layer",
		Message:  fmt.Sprintf(messages.WarningsLinkedWorktreeSyncStaleFmt, configRoot),
		Fix:      messages.WarningsLinkedWorktreeSyncStaleFix,
		Source:   warnings.SourceInternal,
		Severity: warnings.SeverityWarning,
	}
}

func checkLinkedWorktreeGitignoreOutdated(configRoot, workspaceRoot string, emptyDirs ...string) *warnings.Warning {
	runner, err := gitrepo.NewRunner(nil)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ignored, err := runner.IgnoredWorktreePaths(ctx, workspaceRoot, linkedWorktreeSharedDirs)
	if err != nil {
		return nil
	}
	if ignored {
		for _, path := range emptyDirs {
			pattern, err := runner.WorktreeIgnorePattern(ctx, workspaceRoot, path)
			if err == nil && strings.HasSuffix(pattern, "/") {
				// An ignored parent covers the future link as well. A rule
				// that only matches the storage directory cannot confirm that.
				pattern, err = runner.WorktreeIgnorePattern(ctx, workspaceRoot, filepath.Dir(path))
			}
			if err != nil || pattern == "" {
				ignored = false
				break
			}
		}
	}
	if ignored {
		return nil
	}
	return &warnings.Warning{
		Code: warnings.CodeLinkedWorktreeGitignoreOutdated, Subject: ".gitignore",
		Message: fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFmt, workspaceRoot),
		Fix:     fmt.Sprintf(messages.WarningsLinkedWorktreeGitignoreOutdatedFixFmt, configRoot),
		Source:  warnings.SourceInternal, Severity: warnings.SeverityWarning,
	}
}

// syncLinkedWorktreeSharedStorage links <workspaceRoot>/.agent-layer/working
// and <workspaceRoot>/.agent-layer/cache to main's directories, refusing to
// overwrite non-empty local directories or unexpected files/symlinks.
func syncLinkedWorktreeSharedStorage(sys System, configRoot, workspaceRoot string) error {
	if _, err := ensureRealDirectory(sys, filepath.Join(workspaceRoot, ".agent-layer")); err != nil {
		return fmt.Errorf("prepare worktree .agent-layer: %w", err)
	}
	for _, relPath := range linkedWorktreeSharedDirs {
		mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
		mainInfo, err := ensureRealDirectory(sys, mainDir)
		if err != nil {
			return fmt.Errorf("prepare main shared storage %s: %w", mainDir, err)
		}
		canonicalTarget, err := filepath.EvalSymlinks(mainDir)
		if err != nil {
			return fmt.Errorf("resolve main shared storage %s: %w", mainDir, err)
		}
		if err := publishLinkedWorktreeSharedLink(sys, filepath.Join(workspaceRoot, filepath.FromSlash(relPath)), filepath.Clean(canonicalTarget), mainInfo); err != nil {
			return err
		}
	}
	return nil
}

func inspectRealDirectory(sys System, dir string) (os.FileInfo, bool, error) {
	info, err := sys.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, true, fmt.Errorf("%s must be a real directory, not a symlink or file", dir)
	}
	return info, true, nil
}

func ensureRealDirectory(sys System, dir string) (os.FileInfo, error) {
	info, exists, err := inspectRealDirectory(sys, dir)
	if err != nil {
		return nil, err
	}
	if exists {
		return info, nil
	}
	if mkErr := sys.MkdirAll(dir, 0o755); mkErr != nil {
		return nil, mkErr
	}
	info, _, err = inspectRealDirectory(sys, dir)
	return info, err
}

// sharedStorageState classifies what occupies a linked worktree's
// .agent-layer/working or .agent-layer/cache path.
type sharedStorageState int

const (
	sharedStorageMissing        sharedStorageState = iota // nothing there; sync creates the link
	sharedStorageLinked                                   // symlink that resolves to main's directory
	sharedStorageEmptyDir                                 // empty real directory; sync replaces it with the link
	sharedStorageForeignSymlink                           // dangling symlink, or one that points elsewhere
	sharedStorageFile                                     // regular or other non-directory file
	sharedStorageNonEmptyDir                              // real directory holding local files
)

// classifyLinkedWorktreeSharedEntry is the single definition of which entries
// `al sync` accepts, replaces, or refuses, so `al doctor` reports exactly the
// conflicts sync fails closed on. pointsAtMain is consulted only for symlinks.
func classifyLinkedWorktreeSharedEntry(sys System, linkPath string, pointsAtMain func() bool) (sharedStorageState, error) {
	info, err := sys.Lstat(linkPath)
	if errors.Is(err, os.ErrNotExist) {
		return sharedStorageMissing, nil
	}
	if err != nil {
		return sharedStorageMissing, fmt.Errorf("inspect linked worktree shared storage %s: %w", linkPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if pointsAtMain() {
			return sharedStorageLinked, nil
		}
		return sharedStorageForeignSymlink, nil
	}
	if !info.IsDir() {
		return sharedStorageFile, nil
	}
	entries, err := sys.ReadDir(linkPath)
	if err != nil {
		return sharedStorageMissing, fmt.Errorf("read linked worktree directory %s: %w", linkPath, err)
	}
	if len(entries) > 0 {
		return sharedStorageNonEmptyDir, nil
	}
	return sharedStorageEmptyDir, nil
}

// sharedStorageConflict returns the message and remediation for a state sync
// refuses to overwrite, and ok=false for states sync accepts or repairs.
func sharedStorageConflict(state sharedStorageState, linkPath, mainDir string) (message, fix string, ok bool) {
	switch state {
	case sharedStorageNonEmptyDir:
		return fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageConflictFmt, linkPath, mainDir), messages.WarningsLinkedWorktreeSharedStorageConflictFix, true
	case sharedStorageForeignSymlink:
		return fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageSymlinkFmt, linkPath, mainDir), messages.WarningsLinkedWorktreeSharedStorageReplaceFix, true
	case sharedStorageFile:
		return fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageFileFmt, linkPath, mainDir), messages.WarningsLinkedWorktreeSharedStorageReplaceFix, true
	default:
		return "", "", false
	}
}

func publishLinkedWorktreeSharedLink(sys System, linkPath, canonicalTarget string, mainInfo os.FileInfo) error {
	state, err := classifyLinkedWorktreeSharedEntry(sys, linkPath, func() bool {
		targetInfo, statErr := sys.Stat(linkPath)
		return statErr == nil && os.SameFile(targetInfo, mainInfo)
	})
	if err != nil {
		return err
	}
	if message, fix, conflict := sharedStorageConflict(state, linkPath, canonicalTarget); conflict {
		return fmt.Errorf("%s %s", message, fix)
	}
	switch state {
	case sharedStorageLinked:
		return nil
	case sharedStorageEmptyDir:
		if err := removeEmptySharedStorageDir(sys, linkPath); err != nil {
			return err
		}
	}
	return sys.Symlink(canonicalTarget, linkPath)
}

func removeEmptySharedStorageDir(sys System, path string) error {
	_, exists, err := inspectRealDirectory(sys, path)
	if err != nil || !exists {
		return err
	}
	if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove empty directory %s before linking shared storage: %w", path, err)
	}
	return nil
}

// InspectLinkedWorktreeWarnings checks read-only linked-worktree health
// conditions for al doctor: every working/cache entry `al sync` would refuse to
// overwrite (non-empty local directories, unmanaged files, and dangling or
// misdirected symlinks) and missing ignore coverage for shared storage.
func InspectLinkedWorktreeWarnings(configRoot, workspaceRoot string) []warnings.Warning {
	if !isLinkedWorktreeRoots(configRoot, workspaceRoot) {
		return nil
	}
	sys := RealSystem{}
	conflict := func(relPath, message, fix string) warnings.Warning {
		return warnings.Warning{
			Code: warnings.CodeLinkedWorktreeSharedStorageConflict, Subject: relPath,
			Message: message, Fix: fix,
			Source: warnings.SourceInternal, Severity: warnings.SeverityWarning,
		}
	}
	var out []warnings.Warning
	var emptyDirs []string
	wsAgentLayer := filepath.Join(workspaceRoot, ".agent-layer")
	_, wsExists, wsErr := inspectRealDirectory(sys, wsAgentLayer)
	wsValid := wsErr == nil
	if !wsValid {
		if wsExists {
			out = append(out, conflict(".agent-layer", fmt.Sprintf(messages.WarningsLinkedWorktreeAgentLayerInvalidFmt, wsAgentLayer), messages.WarningsLinkedWorktreeSharedStorageReplaceFix))
		} else {
			out = append(out, conflict(".agent-layer", fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageUnreadableFmt, wsAgentLayer, wsErr), messages.WarningsLinkedWorktreeSharedStorageUnreadableFix))
		}
	}
	for _, relPath := range linkedWorktreeSharedDirs {
		linkPath := filepath.Join(workspaceRoot, filepath.FromSlash(relPath))
		mainDir := filepath.Join(configRoot, filepath.FromSlash(relPath))
		if _, mainExists, mainErr := inspectRealDirectory(sys, mainDir); mainErr != nil {
			if mainExists {
				out = append(out, conflict(relPath, fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageMainInvalidFmt, mainDir), messages.WarningsLinkedWorktreeSharedStorageMainInvalidFix))
			} else {
				out = append(out, conflict(relPath, fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageUnreadableFmt, mainDir, mainErr), messages.WarningsLinkedWorktreeSharedStorageUnreadableFix))
			}
			continue
		}
		if !wsValid {
			continue
		}
		state, err := classifyLinkedWorktreeSharedEntry(sys, linkPath, func() bool {
			return linkedWorktreeSharedLinkTargetsMain(sys, linkPath, mainDir)
		})
		if err != nil {
			out = append(out, conflict(relPath, fmt.Sprintf(messages.WarningsLinkedWorktreeSharedStorageUnreadableFmt, linkPath, err), messages.WarningsLinkedWorktreeSharedStorageUnreadableFix))
			continue
		}
		if message, fix, ok := sharedStorageConflict(state, linkPath, mainDir); ok {
			out = append(out, conflict(relPath, message, fix))
		}
		if state == sharedStorageEmptyDir {
			emptyDirs = append(emptyDirs, relPath)
		}
	}
	if w := checkLinkedWorktreeGitignoreOutdated(configRoot, workspaceRoot, emptyDirs...); w != nil {
		out = append(out, *w)
	}
	return out
}

// linkedWorktreeSharedLinkTargetsMain reports whether the symlink at linkPath
// is the link `al sync` manages. Sync requires mainDir to be a real directory
// (rejecting symlinks and non-directories) and creates it when missing, so a
// link targeting a missing mainDir is accepted while a symlink or non-directory
// at mainDir is rejected.
func linkedWorktreeSharedLinkTargetsMain(sys System, linkPath, mainDir string) bool {
	mainInfo, mainExists, err := inspectRealDirectory(sys, mainDir)
	if err != nil {
		return false
	}
	if mainExists {
		targetInfo, statErr := sys.Stat(linkPath)
		return statErr == nil && os.SameFile(targetInfo, mainInfo)
	}
	target, err := sys.Readlink(linkPath)
	if err != nil || target == "" {
		return false
	}
	if !filepath.IsAbs(target) {
		target = strings.TrimRight(filepath.Dir(linkPath), string(os.PathSeparator)) + string(os.PathSeparator) + target
	}
	return providerhome.SamePath(target, mainDir)
}

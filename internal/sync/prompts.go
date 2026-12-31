package sync

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/skilltree"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

const (
	projectionStageSuffix   = ".al-stage"
	projectionDiscardSuffix = ".al-discard"
)

type sharedSkillFS struct{ *os.Root }

func (s sharedSkillFS) ReadDir(name string) ([]os.DirEntry, error) {
	return fs.ReadDir(s.FS(), name)
}

// The whole stage is published by rename. Create each new file exclusively
// so an existing link or hard link cannot redirect a write.
func (s sharedSkillFS) WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	f, err := s.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// Pin the directory inspected by Lstat for the entire operation, including
// any rollback after publishing Claude links. Cleanup never creates .agents.
func withSharedSkills(sys system, workspace string, create bool, run func(skillFS, string) error) error {
	path := filepath.Join(workspace, projection.SharedSkillsDir)
	parent := filepath.Dir(path)
	var info os.FileInfo
	var err error
	if create {
		info, err = ensureRealDirectory(sys, parent)
	} else {
		info, _, err = fsutil.InspectRealDirectory(sys.Lstat, parent)
	}
	if err != nil {
		return fmt.Errorf("prepare %s: %w", path, err)
	}
	if !create && info == nil {
		return nil
	}
	base, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer func() { _ = base.Close() }()
	dir, err := base.OpenRoot(filepath.Dir(projection.SharedSkillsDir))
	if err != nil {
		return fmt.Errorf("open %s: %w", parent, err)
	}
	defer func() { _ = dir.Close() }()
	check := func(current os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info == nil || !os.SameFile(info, current) {
			return fmt.Errorf("shared skill directory %s changed during sync", parent)
		}
		return nil
	}
	if err := check(dir.Stat(".")); err != nil {
		return err
	}
	if err := run(sharedSkillFS{dir}, filepath.Base(path)); err != nil {
		return fmt.Errorf("sync %s: %w", parent, err)
	}
	return check(sys.Lstat(parent))
}

// WriteAgentSkills replaces the exclusively owned .agents/skills projection
// with the complete canonical skill snapshot. Like every shared-skill writer,
// it rejects a .agents symlink so staging and cleanup stay in the workspace.
func WriteAgentSkills(root string, skills []config.Skill) error {
	return writeAgentSkills(realSystem{}, root, skills)
}

func writeAgentSkills(sys system, root string, skills []config.Skill) error {
	return withSharedSkills(sys, root, true, func(shared skillFS, live string) error {
		return writeSkillRoot(shared, live, skills, "", false)
	})
}

// WriteClaudeSkills replaces the exclusively owned .claude/skills projection
// with the complete canonical skill snapshot.
func WriteClaudeSkills(root string, skills []config.Skill) error {
	return writeClaudeSkills(realSystem{}, root, skills)
}

func writeClaudeSkills(sys system, root string, skills []config.Skill) error {
	return writeSkillRoot(sys, filepath.Join(root, projection.ClaudeSkillsDir), skills, "", false)
}

func writeClaudeSkillLinksWithDiscard(sys system, root string, skills []config.Skill, retainPrevious bool) error {
	claudeDir := filepath.Join(root, ".claude")
	linkRoot := filepath.Join("..", "..", projection.SharedSkillsDir)
	info, err := sys.Lstat(claudeDir)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("inspect Claude skill directory %s: %w", claudeDir, err)
	}
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		// A relocated .claude directory changes the base of relative links.
		linkRoot, err = filepath.Abs(filepath.Join(root, projection.SharedSkillsDir))
		if err != nil {
			return fmt.Errorf("resolve shared skill directory: %w", err)
		}
	}
	return writeSkillRoot(sys, filepath.Join(root, projection.ClaudeSkillsDir), skills, linkRoot, retainPrevious)
}

// writeLinkedSkillRoots retains the old shared root while Claude links are
// replaced, so a failed Claude write can restore their previous targets.
func writeLinkedSkillRoots(sys system, root string, skills []config.Skill) error {
	return withSharedSkills(sys, root, true, func(shared skillFS, sharedRoot string) error {
		return publishLinkedSkillRoots(sys, root, shared, sharedRoot, skills)
	})
}

func publishLinkedSkillRoots(sys system, root string, shared skillFS, sharedRoot string, skills []config.Skill) error {
	sharedChanged, err := publishSkillRoot(shared, sharedRoot, skills, "", true)
	if err != nil {
		return err
	}
	if err := writeClaudeSkillLinksWithDiscard(sys, root, skills, true); err != nil {
		if sharedChanged {
			if restoreErr := restoreSkillRoot(shared, sharedRoot); restoreErr != nil {
				return errors.Join(err, restoreErr)
			}
		}
		return err
	}
	if err := shared.RemoveAll(sharedRoot + projectionDiscardSuffix); err != nil {
		return fmt.Errorf(messages.SyncRemoveFailedFmt, sharedRoot+projectionDiscardSuffix, err)
	}
	claudeRoot := filepath.Join(root, projection.ClaudeSkillsDir)
	if err := sys.RemoveAll(claudeRoot + projectionDiscardSuffix); err != nil {
		return fmt.Errorf(messages.SyncRemoveFailedFmt, claudeRoot+projectionDiscardSuffix, err)
	}
	return nil
}

func restoreSkillRoot(sys skillFS, liveRoot string) error {
	discardRoot := liveRoot + projectionDiscardSuffix
	_, err := sys.Lstat(discardRoot)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(messages.SyncReadFailedFmt, discardRoot, err)
	}
	if os.IsNotExist(err) {
		if err := sys.RemoveAll(liveRoot); err != nil {
			return fmt.Errorf(messages.SyncRemoveFailedFmt, liveRoot, err)
		}
		return nil
	}

	stageRoot := liveRoot + projectionStageSuffix
	if err := sys.Rename(liveRoot, stageRoot); err != nil {
		return fmt.Errorf(messages.SyncRenameFailedFmt, liveRoot, stageRoot, err)
	}
	if err := sys.Rename(discardRoot, liveRoot); err != nil {
		restoreErr := fmt.Errorf("restore skill root %s: %w", liveRoot, err)
		if replaceErr := sys.Rename(stageRoot, liveRoot); replaceErr != nil {
			return errors.Join(restoreErr, fmt.Errorf("recover published skill root %s: %w", liveRoot, replaceErr))
		}
		return restoreErr
	}
	if err := sys.RemoveAll(stageRoot); err != nil {
		return fmt.Errorf(messages.SyncRemoveFailedFmt, stageRoot, err)
	}
	return nil
}

// writeSkillRoot builds a complete sibling staging tree before it touches the
// live root. A failed publish restores the previous root so existing Claude links
// remain usable. Retry rebuilds disposable staging and discard directories.
func writeSkillRoot(sys skillFS, liveRoot string, skills []config.Skill, linkRoot string, retainPrevious bool) error {
	_, err := publishSkillRoot(sys, liveRoot, skills, linkRoot, retainPrevious)
	return err
}

func publishSkillRoot(sys skillFS, liveRoot string, skills []config.Skill, linkRoot string, retainPrevious bool) (bool, error) {
	validated, err := validateProjectionSkills(skills)
	if err != nil {
		return false, err
	}

	stageRoot := liveRoot + projectionStageSuffix
	discardRoot := liveRoot + projectionDiscardSuffix
	for _, scratch := range []string{stageRoot, discardRoot} {
		if err := sys.RemoveAll(scratch); err != nil {
			return false, fmt.Errorf(messages.SyncRemoveFailedFmt, scratch, err)
		}
	}
	matches, err := skillRootMatches(sys, liveRoot, validated, linkRoot)
	if err != nil {
		return false, err
	}
	if matches {
		return false, nil
	}
	if err := createSkillDirectory(sys, stageRoot); err != nil {
		return false, err
	}
	for _, skill := range validated {
		dest := filepath.Join(stageRoot, skill.Name)
		var err error
		if linkRoot != "" {
			target := filepath.Join(linkRoot, skill.Name)
			if err = sys.Symlink(target, dest); err != nil {
				err = fmt.Errorf("link Claude skill %s to %s: %w", dest, target, err)
			}
		} else {
			err = materializeSkillTree(sys, dest, skill.Tree)
		}
		if err != nil {
			_ = sys.RemoveAll(stageRoot)
			return false, err
		}
	}

	hadLiveRoot := false
	if _, statErr := sys.Lstat(liveRoot); statErr == nil {
		if err := sys.Rename(liveRoot, discardRoot); err != nil {
			_ = sys.RemoveAll(stageRoot)
			return false, fmt.Errorf(messages.SyncRenameFailedFmt, liveRoot, discardRoot, err)
		}
		hadLiveRoot = true
	} else if !os.IsNotExist(statErr) {
		_ = sys.RemoveAll(stageRoot)
		return false, fmt.Errorf(messages.SyncReadFailedFmt, liveRoot, statErr)
	}
	if err := sys.Rename(stageRoot, liveRoot); err != nil {
		publishErr := fmt.Errorf(messages.SyncRenameFailedFmt, stageRoot, liveRoot, err)
		if hadLiveRoot {
			if restoreErr := sys.Rename(discardRoot, liveRoot); restoreErr != nil {
				return false, errors.Join(publishErr, fmt.Errorf("restore skill root %s: %w", liveRoot, restoreErr))
			}
		}
		return false, publishErr
	}
	if !retainPrevious {
		if err := sys.RemoveAll(discardRoot); err != nil {
			return false, fmt.Errorf(messages.SyncRemoveFailedFmt, discardRoot, err)
		}
	}
	return true, nil
}

func validateProjectionSkills(skills []config.Skill) ([]config.Skill, error) {
	validated := append([]config.Skill(nil), skills...)
	seen := make(map[string]string, len(validated))
	for i := range validated {
		source := filepath.ToSlash(validated[i].SourceDir)
		if source == "" {
			source = validated[i].Name
		}
		info, err := skilltree.ValidateSkill(validated[i].Tree, source)
		if err != nil {
			return nil, err
		}
		key := skilltree.NormalizeName(info.Name)
		if previous, exists := seen[key]; exists {
			return nil, fmt.Errorf(messages.SyncSkillTierCollisionFmt, info.Name, previous, source)
		}
		seen[key] = source
		validated[i].Name = info.Name
	}
	sort.Slice(validated, func(i, j int) bool { return validated[i].Name < validated[j].Name })
	return validated, nil
}

// Git tracks the individual files in a skill tree or the link to the whole skill.
func skillProjectionPaths(root string, skills []config.Skill, linked bool) []string {
	var paths []string
	for _, skill := range skills {
		dest := filepath.Join(root, skill.Name)
		if linked {
			paths = append(paths, dest)
			continue
		}
		for _, path := range skill.Tree.Paths() {
			paths = append(paths, filepath.Join(dest, path))
		}
	}
	return paths
}

func createSkillDirectory(sys skillFS, dir string) error {
	if err := sys.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, dir, err)
	}
	if err := sys.Chmod(dir, 0o755); err != nil {
		return fmt.Errorf(messages.FsutilSetPermissionsFmt, dir, err)
	}
	return nil
}

func materializeSkillTree(sys skillFS, dir string, tree skilltree.Tree) error {
	files := tree.Files()
	dirs := map[string]struct{}{dir: {}}
	for _, file := range files {
		if err := skilltree.ValidateRelativePath(file.Path); err != nil {
			return err
		}
		for parent := filepath.Dir(filepath.Join(dir, filepath.FromSlash(file.Path))); parent != dir; parent = filepath.Dir(parent) {
			dirs[parent] = struct{}{}
		}
	}
	sortedDirs := slices.Sorted(maps.Keys(dirs))
	for _, path := range sortedDirs {
		if err := createSkillDirectory(sys, path); err != nil {
			return err
		}
	}
	for _, file := range files {
		target := filepath.Join(dir, filepath.FromSlash(file.Path))
		if err := sys.WriteFileAtomic(target, file.Data, file.FileMode()); err != nil {
			return fmt.Errorf(messages.SyncWriteFileFailedFmt, target, err)
		}
	}
	return nil
}

// cleanSharedAgentSkills removes every disposable shared-skill projection path.
func cleanSharedAgentSkills(sys system, root string) error {
	return withSharedSkills(sys, root, false, removeSkillRoot)
}

// cleanClaudeSkills removes every disposable Claude skill projection path.
func cleanClaudeSkills(sys system, root string) error {
	return removeSkillRoot(sys, filepath.Join(root, projection.ClaudeSkillsDir))
}

func removeSkillRoot(sys skillFS, liveRoot string) error {
	for _, target := range []string{liveRoot, liveRoot + projectionStageSuffix, liveRoot + projectionDiscardSuffix} {
		if err := sys.RemoveAll(target); err != nil {
			return fmt.Errorf(messages.SyncRemoveFailedFmt, target, err)
		}
	}
	return nil
}

// cleanLegacySkillOutputs removes retired projections while preserving native
// client entries. Shared native roots are never removed recursively: a client
// may install its cache after our directory snapshot.
func cleanLegacySkillOutputs(root string) ([]warnings.Warning, error) {
	workspace, err := os.Open(root) // #nosec G304 -- trusted workspace root. All descendants are opened relative to this descriptor.
	if err != nil {
		return nil, err
	}
	defer func() { _ = workspace.Close() }()
	var skipped []warnings.Warning
	for _, legacy := range config.LegacySkillProjections {
		path := filepath.Join(root, legacy.Parent, legacy.Name)
		parent, err := fsutil.OpenDirAt(workspace, legacy.Parent)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if fsutil.IsNoFollowTypeError(err) {
			skipped = append(skipped, warnings.Warning{
				Code:     warnings.CodeLegacySkillCleanupSkipped,
				Subject:  path,
				Message:  fmt.Sprintf(messages.WarningsLegacySkillCleanupSkippedFmt, filepath.Dir(path)),
				Fix:      messages.WarningsLegacySkillCleanupSkippedFix,
				Source:   warnings.SourceInternal,
				Severity: warnings.SeverityWarning,
			})
			continue
		}
		if err != nil {
			return nil, err
		}
		err = cleanLegacySkillOutput(parent, legacy.Name, legacy.PreservedEntries)
		_ = parent.Close()
		if err != nil {
			return nil, fmt.Errorf(messages.SyncRemoveFailedFmt, path, err)
		}
	}
	return skipped, nil
}

// Only resolve one name relative to an open directory at a time. A replacement
// link can be unlinked, but cannot redirect traversal or removal.
func cleanLegacySkillOutput(parent *os.File, name string, preserved []string) error {
	dir, err := fsutil.OpenDirAt(parent, name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case fsutil.IsNoFollowTypeError(err):
		return unlinkLegacyEntry(parent, name, 0)
	case err != nil:
		return err
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	if err := cleanLegacyChildren(dir, names, preserved); err != nil {
		return err
	}
	if len(preserved) > 0 {
		return nil // Keep the shared root even if the native cache appeared after enumeration.
	}
	return unlinkLegacyEntry(parent, name, unix.AT_REMOVEDIR)
}

func cleanLegacyChildren(dir *os.File, names, preserved []string) error {
	for _, child := range names {
		if slices.Contains(preserved, child) {
			continue
		}
		if err := cleanLegacySkillOutput(dir, child, nil); err != nil {
			return err
		}
	}
	return nil
}

func unlinkLegacyEntry(parent *os.File, name string, flags int) error {
	err := unix.Unlinkat(int(parent.Fd()), name, flags) //nolint:gosec // File descriptors fit in int on Unix.
	runtime.KeepAlive(parent)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return &os.PathError{Op: "unlinkat", Path: filepath.Join(parent.Name(), name), Err: err}
	}
	return nil
}

// skillRootMatches compares the entire owned projection, including extra entries,
// modes and link targets. Lstat prevents accepting links in a materialized tree.
func skillRootMatches(sys skillFS, root string, skills []config.Skill, linkRoot string) (bool, error) {
	type entry struct {
		mode os.FileMode
		data []byte
		link string
	}
	want := map[string]entry{".": {mode: os.ModeDir | 0o755}}
	for _, skill := range skills {
		if linkRoot != "" {
			want[skill.Name] = entry{mode: os.ModeSymlink, link: filepath.Join(linkRoot, skill.Name)}
			continue
		}
		want[skill.Name] = entry{mode: os.ModeDir | 0o755}
		for _, file := range skill.Tree.Files() {
			rel := filepath.Join(skill.Name, filepath.FromSlash(file.Path))
			want[rel] = entry{mode: file.FileMode(), data: file.Data}
			for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
				want[dir] = entry{mode: os.ModeDir | 0o755}
			}
		}
	}
	var matches func(string) (bool, error)
	matches = func(rel string) (bool, error) {
		expected, exists := want[rel]
		if !exists {
			return false, nil
		}
		path := filepath.Join(root, rel)
		info, err := sys.Lstat(path)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf(messages.SyncReadFailedFmt, path, err)
		}
		if info.Mode().Type() != expected.mode.Type() ||
			(expected.link == "" && info.Mode() != expected.mode) {
			return false, nil
		}
		delete(want, rel)
		switch {
		case expected.link != "":
			link, err := sys.Readlink(path)
			if err != nil {
				return false, fmt.Errorf(messages.SyncReadFailedFmt, path, err)
			}
			return link == expected.link, nil
		case info.IsDir():
			entries, err := sys.ReadDir(path)
			if err != nil {
				return false, fmt.Errorf(messages.SyncReadFailedFmt, path, err)
			}
			for _, child := range entries {
				if equal, err := matches(filepath.Join(rel, child.Name())); !equal || err != nil {
					return false, err
				}
			}
			return true, nil
		default:
			data, err := sys.ReadFile(path)
			if err != nil {
				return false, fmt.Errorf(messages.SyncReadFailedFmt, path, err)
			}
			return bytes.Equal(data, expected.data), nil
		}
	}
	equal, err := matches(".")
	return equal && len(want) == 0, err
}

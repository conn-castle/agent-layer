package sync

import (
	"bytes"
	"errors"
	"fmt"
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

// WriteAgentSkills replaces the exclusively owned .agents/skills projection
// with the complete canonical skill snapshot.
func WriteAgentSkills(sys System, root string, skills []config.Skill) error {
	_, err := sharedSkillRoot(sys, root).publish(skills, "", false)
	return err
}

// WriteClaudeSkills replaces the exclusively owned .claude/skills projection
// with the complete canonical skill snapshot.
func WriteClaudeSkills(sys System, root string, skills []config.Skill) error {
	_, err := claudeSkillRoot(sys, root).publish(skills, "", false)
	return err
}

// Keep the parent policy with the projection through staging, publication,
// and rollback. Only Claude supports a user-relocated parent directory.
type skillRoot struct {
	sys            System
	workspace, rel string
}

func sharedSkillRoot(sys System, workspace string) skillRoot {
	return skillRoot{sys, workspace, projection.SharedSkillsDir}
}

func claudeSkillRoot(sys System, workspace string) skillRoot {
	return skillRoot{sys, workspace, projection.ClaudeSkillsDir}
}

func (r skillRoot) path() string {
	return filepath.Join(r.workspace, r.rel)
}

func (r skillRoot) checkParent() error {
	if r.rel == projection.ClaudeSkillsDir {
		return nil
	}
	return preflightOutputParent(r.sys, r.workspace, r.rel)
}

// Recheck before each destructive operation, including after Claude writes
// and on error paths where the original parent may no longer be in place.
func (r skillRoot) remove(paths ...string) error {
	for _, path := range paths {
		if err := r.checkParent(); err != nil {
			return err
		}
		if err := r.sys.RemoveAll(path); err != nil {
			return fmt.Errorf(messages.SyncRemoveFailedFmt, path, err)
		}
	}
	return nil
}

func (r skillRoot) rename(from, to string) error {
	if err := r.checkParent(); err != nil {
		return err
	}
	return r.sys.Rename(from, to)
}

func writeClaudeSkillLinksWithDiscard(sys System, root string, skills []config.Skill, retainPrevious bool) error {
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
	_, err = claudeSkillRoot(sys, root).publish(skills, linkRoot, retainPrevious)
	return err
}

// writeLinkedSkillRoots retains the old shared root while Claude links are
// replaced, so a failed Claude write can restore their previous targets.
func writeLinkedSkillRoots(sys System, root string, skills []config.Skill) error {
	shared := sharedSkillRoot(sys, root)
	sharedChanged, err := shared.publish(skills, "", true)
	if err != nil {
		return err
	}
	if err := writeClaudeSkillLinksWithDiscard(sys, root, skills, true); err != nil {
		if sharedChanged {
			if restoreErr := shared.restore(); restoreErr != nil {
				return errors.Join(err, restoreErr)
			}
		}
		return err
	}
	if err := shared.remove(shared.path() + projectionDiscardSuffix); err != nil {
		return err
	}
	claude := claudeSkillRoot(sys, root)
	return claude.remove(claude.path() + projectionDiscardSuffix)
}

func (r skillRoot) restore() error {
	if err := r.checkParent(); err != nil {
		return err
	}
	liveRoot := r.path()
	discardRoot := liveRoot + projectionDiscardSuffix
	_, err := r.sys.Lstat(discardRoot)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(messages.SyncReadFailedFmt, discardRoot, err)
	}
	if os.IsNotExist(err) {
		return r.remove(liveRoot)
	}

	stageRoot := liveRoot + projectionStageSuffix
	if err := r.rename(liveRoot, stageRoot); err != nil {
		return fmt.Errorf(messages.SyncRenameFailedFmt, liveRoot, stageRoot, err)
	}
	if err := r.rename(discardRoot, liveRoot); err != nil {
		restoreErr := fmt.Errorf("restore skill root %s: %w", liveRoot, err)
		if replaceErr := r.rename(stageRoot, liveRoot); replaceErr != nil {
			return errors.Join(restoreErr, fmt.Errorf("recover published skill root %s: %w", liveRoot, replaceErr))
		}
		return restoreErr
	}
	return r.remove(stageRoot)
}

// publish builds a complete sibling staging tree before it touches the live
// root. A failed publish restores the previous root so existing Claude links
// remain usable. Retry rebuilds disposable staging and discard directories.
func (r skillRoot) publish(skills []config.Skill, linkRoot string, retainPrevious bool) (bool, error) {
	validated, err := validateProjectionSkills(skills)
	if err != nil {
		return false, err
	}

	sys, liveRoot := r.sys, r.path()
	stageRoot := liveRoot + projectionStageSuffix
	discardRoot := liveRoot + projectionDiscardSuffix
	if err := r.remove(stageRoot, discardRoot); err != nil {
		return false, err
	}
	matches, err := skillRootMatches(sys, liveRoot, validated, linkRoot)
	if err != nil {
		return false, err
	}
	if matches {
		return false, nil
	}
	if r.rel == projection.SharedSkillsDir {
		if _, err := ensureRealDirectory(sys, filepath.Dir(liveRoot)); err != nil {
			return false, fmt.Errorf("prepare %s: %w", r.rel, err)
		}
	}
	if err := r.createDirectory(stageRoot); err != nil {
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
			err = r.materialize(dest, skill.Tree)
		}
		if err != nil {
			return false, errors.Join(err, r.remove(stageRoot))
		}
	}

	hadLiveRoot := false
	if _, statErr := sys.Lstat(liveRoot); statErr == nil {
		if err := r.rename(liveRoot, discardRoot); err != nil {
			return false, errors.Join(fmt.Errorf(messages.SyncRenameFailedFmt, liveRoot, discardRoot, err), r.remove(stageRoot))
		}
		hadLiveRoot = true
	} else if !os.IsNotExist(statErr) {
		return false, errors.Join(fmt.Errorf(messages.SyncReadFailedFmt, liveRoot, statErr), r.remove(stageRoot))
	}
	if err := r.rename(stageRoot, liveRoot); err != nil {
		publishErr := fmt.Errorf(messages.SyncRenameFailedFmt, stageRoot, liveRoot, err)
		if hadLiveRoot {
			if restoreErr := r.rename(discardRoot, liveRoot); restoreErr != nil {
				return false, errors.Join(publishErr, fmt.Errorf("restore skill root %s: %w", liveRoot, restoreErr))
			}
		}
		return false, publishErr
	}
	if !retainPrevious {
		if err := r.remove(discardRoot); err != nil {
			return false, err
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

func (r skillRoot) createDirectory(dir string) error {
	if err := r.checkParent(); err != nil {
		return err
	}
	if err := r.sys.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, dir, err)
	}
	if err := r.checkParent(); err != nil {
		return err
	}
	if err := r.sys.Chmod(dir, 0o755); err != nil {
		return fmt.Errorf(messages.FsutilSetPermissionsFmt, dir, err)
	}
	return nil
}

func (r skillRoot) materialize(dir string, tree skilltree.Tree) error {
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
		if err := r.createDirectory(path); err != nil {
			return err
		}
	}
	for _, file := range files {
		target := filepath.Join(dir, filepath.FromSlash(file.Path))
		if err := r.checkParent(); err != nil {
			return err
		}
		if err := r.sys.WriteFileAtomic(target, file.Data, file.FileMode()); err != nil {
			return fmt.Errorf(messages.SyncWriteFileFailedFmt, target, err)
		}
	}
	return nil
}

// cleanSharedAgentSkills removes every disposable shared-skill projection path.
func cleanSharedAgentSkills(sys System, root string) error {
	return sharedSkillRoot(sys, root).clean()
}

// cleanClaudeSkills removes every disposable Claude skill projection path.
func cleanClaudeSkills(sys System, root string) error {
	return claudeSkillRoot(sys, root).clean()
}

func (r skillRoot) clean() error {
	live := r.path()
	return r.remove(live, live+projectionStageSuffix, live+projectionDiscardSuffix)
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
func skillRootMatches(sys System, root string, skills []config.Skill, linkRoot string) (bool, error) {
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

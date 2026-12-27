package sync

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/conn-castle/agent-layer/internal/config"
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
	return writeSkillRoot(sys, filepath.Join(root, projection.SharedSkillsDir), skills, "", false)
}

// WriteClaudeSkills replaces the exclusively owned .claude/skills projection
// with the complete canonical skill snapshot.
func WriteClaudeSkills(sys System, root string, skills []config.Skill) error {
	return writeSkillRoot(sys, filepath.Join(root, projection.ClaudeSkillsDir), skills, "", false)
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
	return writeSkillRoot(sys, filepath.Join(root, projection.ClaudeSkillsDir), skills, linkRoot, retainPrevious)
}

// writeLinkedSkillRoots retains the old shared root while Claude links are
// replaced, so a failed Claude write can restore their previous targets.
func writeLinkedSkillRoots(sys System, root string, skills []config.Skill) error {
	sharedRoot := filepath.Join(root, projection.SharedSkillsDir)
	sharedChanged, err := publishSkillRoot(sys, sharedRoot, skills, "", true)
	if err != nil {
		return err
	}
	if err := writeClaudeSkillLinksWithDiscard(sys, root, skills, true); err != nil {
		if sharedChanged {
			if restoreErr := restoreSkillRoot(sys, sharedRoot); restoreErr != nil {
				return errors.Join(err, restoreErr)
			}
		}
		return err
	}
	if err := sys.RemoveAll(sharedRoot + projectionDiscardSuffix); err != nil {
		return fmt.Errorf(messages.SyncRemoveFailedFmt, sharedRoot+projectionDiscardSuffix, err)
	}
	claudeRoot := filepath.Join(root, projection.ClaudeSkillsDir)
	if err := sys.RemoveAll(claudeRoot + projectionDiscardSuffix); err != nil {
		return fmt.Errorf(messages.SyncRemoveFailedFmt, claudeRoot+projectionDiscardSuffix, err)
	}
	return nil
}

func restoreSkillRoot(sys System, liveRoot string) error {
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
func writeSkillRoot(sys System, liveRoot string, skills []config.Skill, linkRoot string, retainPrevious bool) error {
	_, err := publishSkillRoot(sys, liveRoot, skills, linkRoot, retainPrevious)
	return err
}

func publishSkillRoot(sys System, liveRoot string, skills []config.Skill, linkRoot string, retainPrevious bool) (bool, error) {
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

func createSkillDirectory(sys System, dir string) error {
	if err := sys.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, dir, err)
	}
	if err := sys.Chmod(dir, 0o755); err != nil {
		return fmt.Errorf(messages.FsutilSetPermissionsFmt, dir, err)
	}
	return nil
}

func materializeSkillTree(sys System, dir string, tree skilltree.Tree) error {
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
func cleanSharedAgentSkills(sys System, root string) error {
	return removeSkillRoot(sys, filepath.Join(root, projection.SharedSkillsDir))
}

// cleanClaudeSkills removes every disposable Claude skill projection path.
func cleanClaudeSkills(sys System, root string) error {
	return removeSkillRoot(sys, filepath.Join(root, projection.ClaudeSkillsDir))
}

func removeSkillRoot(sys System, liveRoot string) error {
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
func cleanLegacySkillOutputs(sys System, root string) ([]warnings.Warning, error) {
	var skipped []warnings.Warning
	for _, legacy := range config.LegacySkillProjections {
		rel := filepath.Join(legacy.Dir...)
		path := filepath.Join(root, rel)
		_, blocked, err := projection.InspectArtifact(root, rel, sys.Lstat)
		if err != nil {
			return nil, err
		}
		if blocked != "" {
			skipped = append(skipped, warnings.Warning{
				Code:     warnings.CodeLegacySkillCleanupSkipped,
				Subject:  path,
				Message:  fmt.Sprintf(messages.WarningsLegacySkillCleanupSkippedFmt, blocked),
				Fix:      messages.WarningsLegacySkillCleanupSkippedFix,
				Source:   warnings.SourceInternal,
				Severity: warnings.SeverityWarning,
			})
			continue
		}
		if err := cleanLegacySkillOutput(sys, path, legacy.PreservedEntries); err != nil {
			return nil, fmt.Errorf(messages.SyncRemoveFailedFmt, path, err)
		}
	}
	return skipped, nil
}

func cleanLegacySkillOutput(sys System, path string, preserved []string) error {
	if len(preserved) == 0 {
		return sys.RemoveAll(path)
	}
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return sys.Remove(path) // Remove a link/file without touching its target.
	}
	entries, err := sys.ReadDir(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if slices.Contains(preserved, entry.Name()) {
			continue
		}
		if err := sys.RemoveAll(filepath.Join(path, entry.Name())); err != nil {
			return err
		}
	}
	// Keep the shared root even when empty; native cache creation can overlap
	// cleanup and its .system namespace must never be removed by Agent Layer.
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

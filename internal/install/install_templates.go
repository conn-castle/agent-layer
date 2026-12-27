package install

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// templateGitignoreBlock is the template name for the gitignore managed block.
const templateGitignoreBlock = "gitignore.block"

// seedFileMissing treats a dangling symlink as an existing user-owned file.
func (inst *installer) seedFileMissing(path string) (bool, error) {
	_, err := inst.sys.Lstat(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return err != nil, nil
	}
	return false, fmt.Errorf(messages.InstallFailedStatFmt, path, err)
}

// seedExistingMemoryTemplates restores internal templates for a checkout with
// tracked legacy documents. Init never creates or modifies the documents.
func (inst *installer) seedExistingMemoryTemplates() error {
	found, err := inst.discovery.memoryEvidenceOnDisk()
	if err != nil || !found {
		return err
	}
	for _, dir := range inst.discovery.managedMemoryTemplateDirs() {
		if err := inst.writeTemplateDirCached(dir); err != nil {
			return err
		}
	}
	return nil
}

// listManagedDiffs returns relative paths for managed files that differ from templates.
func (inst *installer) listManagedDiffs() ([]string, error) {
	diffs := make(map[string]struct{})
	if err := inst.appendTemplateFileDiffs(diffs, inst.discovery.managedTemplateFiles()); err != nil {
		return nil, err
	}
	dirs, err := inst.discovery.activeManagedTemplateDirs()
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		if err := inst.appendTemplateDirDiffs(diffs, dir); err != nil {
			return nil, err
		}
	}
	paths := slices.Sorted(maps.Keys(diffs))
	templatePathByRel, err := inst.discovery.managedTemplatePathByRel()
	if err != nil {
		return nil, err
	}
	if err := inst.checkDiffEvidence(paths, templatePathByRel); err != nil {
		return nil, err
	}
	return paths, nil
}

// listMemoryDiffs returns relative paths for memory files that differ from templates.
func (inst *installer) listMemoryDiffs() ([]string, error) {
	diffs := make(map[string]struct{})
	dirs, err := inst.discovery.activeMemoryTemplateDirs()
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		if err := inst.appendTemplateDirDiffs(diffs, dir); err != nil {
			return nil, err
		}
	}
	paths := slices.Sorted(maps.Keys(diffs))
	templatePathByRel, err := inst.discovery.memoryTemplatePathByRel()
	if err != nil {
		return nil, err
	}
	if err := inst.checkDiffEvidence(paths, templatePathByRel); err != nil {
		return nil, err
	}
	return paths, nil
}

// checkDiffEvidence validates the recorded evidence for each differing path
// that has a template mapping, in sorted order.
func (inst *installer) checkDiffEvidence(paths []string, templatePathByRel map[string]string) error {
	for _, path := range paths {
		relPath := normalizeRelPath(path)
		if templatePath := templatePathByRel[relPath]; templatePath != "" {
			if err := inst.checkTemplateDiffEvidence(relPath, templatePath); err != nil {
				return err
			}
		}
	}
	return nil
}

// appendTemplateFileDiffs adds relative paths for files that differ from templates.
func (inst *installer) appendTemplateFileDiffs(diffs map[string]struct{}, files []templateFile) error {
	sys := inst.sys
	for _, file := range files {
		info, err := sys.Stat(file.path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf(messages.InstallFailedStatFmt, file.path, err)
		}
		matches, err := inst.matchTemplate(file.path, file.template, info)
		if err != nil {
			return err
		}
		if !matches {
			diffs[normalizeRelPath(inst.relativePath(file.path))] = struct{}{}
		}
	}
	return nil
}

// appendTemplateDirDiffs adds relative paths for directory template diffs.
func (inst *installer) appendTemplateDirDiffs(diffs map[string]struct{}, dir templateDir) error {
	entries, err := inst.discovery.templateDirEntries(dir)
	if err != nil {
		return err
	}
	sys := inst.sys
	for _, entry := range entries {
		relPath := normalizeRelPath(inst.relativePath(entry.destPath))
		info, err := sys.Stat(entry.destPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf(messages.InstallFailedStatFmt, entry.destPath, err)
		}
		if _, ok := sectionAwareMarkerForPath(relPath); ok {
			matches, matchErr := inst.sectionAwareTemplateMatch(relPath, entry.destPath, entry.templatePath)
			if matchErr != nil {
				return matchErr
			}
			if matches {
				continue
			}
			// If the marker is missing or malformed, the write path will fail loudly.
			diffs[relPath] = struct{}{}
			continue
		}
		matches, err := inst.matchTemplate(entry.destPath, entry.templatePath, info)
		if err != nil {
			return err
		}
		if !matches {
			diffs[relPath] = struct{}{}
		}
	}
	return nil
}

func (inst *installer) writeTemplateDirCached(dir templateDir) error {
	entries, err := inst.discovery.templateDirEntries(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		relPath := normalizeRelPath(inst.relativePath(entry.destPath))
		if marker, ok := sectionAwareMarkerForPath(relPath); ok {
			if err := inst.writeSectionAwareTemplateFile(entry.destPath, entry.templatePath, entry.perm, relPath, marker); err != nil {
				return err
			}
			continue
		}
		if err := inst.writeTemplateFile(entry.destPath, entry.templatePath, entry.perm, inst.shouldOverwrite, inst.recordDiff); err != nil {
			return err
		}
	}
	return nil
}

func (inst *installer) writeSectionAwareTemplateFile(path string, templatePath string, perm fs.FileMode, relPath string, marker string) error {
	_, err := inst.sys.Stat(path)
	if err == nil {
		localBytes, readErr := inst.sys.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf(messages.InstallFailedReadFmt, path, readErr)
		}
		templateBytes, templateErr := templates.Read(templatePath)
		if templateErr != nil {
			return fmt.Errorf(messages.InstallFailedReadTemplateFmt, templatePath, templateErr)
		}

		localManaged, localUser, splitErr := splitSectionAwareContent(relPath, marker, localBytes)
		if splitErr != nil {
			return splitErr
		}
		templateManaged, _, templateSplitErr := splitSectionAwareContent(relPath, marker, templateBytes)
		if templateSplitErr != nil {
			return templateSplitErr
		}

		if normalizeTemplateContent(localManaged) == normalizeTemplateContent(templateManaged) {
			return nil
		}

		overwrite, overwriteErr := inst.shouldOverwrite(path)
		if overwriteErr != nil {
			return overwriteErr
		}
		if !overwrite {
			inst.recordDiff(path)
			return nil
		}

		merged := []byte(templateManaged + localUser)
		if err := inst.sys.WriteFileAtomic(path, merged, perm); err != nil {
			return fmt.Errorf(messages.InstallFailedWriteFmt, path, err)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	return inst.writeTemplateFile(path, templatePath, perm, inst.shouldOverwrite, inst.recordDiff)
}

func normalizeRelPath(path string) string {
	return strings.ReplaceAll(filepath.ToSlash(path), "\\", "/")
}

func (inst *installer) matchTemplate(path string, templatePath string, info fs.FileInfo) (bool, error) {
	key := inst.matchCacheKey(path, templatePath)
	if cached, ok := inst.templateMatchCache[key]; ok && cached.size == info.Size() && cached.modTime == info.ModTime().UnixNano() {
		return cached.matches, nil
	}
	matches, err := fileMatchesTemplate(inst.sys, path, templatePath)
	if err != nil {
		return false, err
	}
	if inst.templateMatchCache == nil {
		inst.templateMatchCache = make(map[string]matchCacheEntry)
	}
	inst.templateMatchCache[key] = matchCacheEntry{
		matches: matches,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
	}
	return matches, nil
}

func (inst *installer) matchCacheKey(path string, templatePath string) string {
	return path + "\n" + templatePath
}

// writeTemplateFile writes templatePath to path when the file is missing. An
// existing file that differs from the template is overwritten only when
// shouldOverwrite approves; otherwise it is reported to recordDiff.
func (inst *installer) writeTemplateFile(path string, templatePath string, perm fs.FileMode, shouldOverwrite promptOverwriteFunc, recordDiff func(string)) error {
	info, err := inst.sys.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	// An overwritten gitignore.block keeps the existing file's tracking choices.
	mergeTracking := false
	if err == nil {
		matches, err := inst.matchTemplate(path, templatePath, info)
		if err != nil {
			return err
		}
		if matches {
			return nil
		}
		overwrite := false
		if shouldOverwrite != nil {
			overwrite, err = shouldOverwrite(path)
			if err != nil {
				return err
			}
		}
		if !overwrite {
			if recordDiff != nil {
				recordDiff(path)
			}
			return nil
		}
		mergeTracking = templatePath == templateGitignoreBlock
	}

	var data []byte
	if mergeTracking {
		existing, readErr := inst.sys.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf(messages.InstallFailedReadFmt, path, readErr)
		}
		data, err = templateTarget(path, templatePath, existing)
		if err != nil {
			return err
		}
	} else {
		data, err = templates.Read(templatePath)
		if err != nil {
			return fmt.Errorf(messages.InstallFailedReadTemplateFmt, templatePath, err)
		}
	}
	if err := inst.sys.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf(messages.InstallFailedCreateDirForFmt, path, err)
	}
	if err := inst.sys.WriteFileAtomic(path, data, perm); err != nil {
		return fmt.Errorf(messages.InstallFailedWriteFmt, path, err)
	}
	// Replacement may preserve size and mtime, so discard the pre-write match.
	delete(inst.templateMatchCache, inst.matchCacheKey(path, templatePath))
	return nil
}

func fileMatchesTemplate(sys System, path string, templatePath string) (bool, error) {
	existing, err := sys.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf(messages.InstallFailedReadFmt, path, err)
	}
	target, err := templateTarget(path, templatePath, existing)
	if err != nil {
		return false, err
	}
	return normalizeTemplateContent(string(existing)) == normalizeTemplateContent(string(target)), nil
}

// templateTarget returns the template content an existing file at path is
// compared against and overwritten with. gitignore.block keeps the existing
// file's tracking choices.
func templateTarget(path string, templatePath string, existing []byte) ([]byte, error) {
	template, err := templates.Read(templatePath)
	if err != nil {
		return nil, fmt.Errorf(messages.InstallFailedReadTemplateFmt, templatePath, err)
	}
	if templatePath == templateGitignoreBlock {
		merged, mergeErr := mergeGitignoreBlockTemplate(existing, template)
		if mergeErr != nil {
			return nil, fmt.Errorf(messages.InstallGitignoreMergeTrackingFmt, path, mergeErr)
		}
		return merged, nil
	}
	return template, nil
}

func normalizeTemplateContent(content string) string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")
	return strings.TrimRight(content, "\n") + "\n"
}

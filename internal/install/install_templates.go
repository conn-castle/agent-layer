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

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// templateGitignoreBlock is the template name for the gitignore managed block.
const templateGitignoreBlock = "gitignore.block"

// templateDiscovery caches embedded directory entries for one operation.
// Recheck the project layout on each query because migrations can change it.
type templateDiscovery struct {
	root    string
	stat    func(string) (fs.FileInfo, error)
	entries map[templateDir][]templateEntry
}

func (inst *installer) templates() *templateDiscovery {
	if inst.discovery == nil {
		inst.discovery = &templateDiscovery{
			root:    inst.root,
			stat:    inst.sys.Stat,
			entries: make(map[templateDir][]templateEntry),
		}
	}
	return inst.discovery
}

// managedTemplateFiles lists template-managed files under .agent-layer.
// These files are considered part of the upgradeable template surface area:
// they appear in `al upgrade plan`, are eligible for overwrite prompts, and are
// captured in managed baseline evidence.
func (d *templateDiscovery) managedTemplateFiles() []templateFile {
	root := d.root
	return []templateFile{
		{filepath.Join(root, ".agent-layer", templateGitignoreBlock), templateGitignoreBlock, 0o644},
	}
}

// userOwnedSeedFiles lists user-owned files under .agent-layer that are seeded
// only when missing.
func (d *templateDiscovery) userOwnedSeedFiles() []templateFile {
	root := d.root
	return []templateFile{
		{filepath.Join(root, ".agent-layer", configFileName), configFileName, 0o644},
		{filepath.Join(root, ".agent-layer", ".env"), "env", 0o600},
		{filepath.Join(root, ".agent-layer", commandsAllowName), commandsAllowName, 0o644},
	}
}

// seedFileMissing treats a dangling symlink as an existing user-owned file.
func (inst *installer) seedFileMissing(path string) (bool, error) {
	_, err := inst.sys.Lstat(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return err != nil, nil
	}
	return false, fmt.Errorf(messages.InstallFailedStatFmt, path, err)
}

// agentOnlyFiles lists agent-owned files under .agent-layer that are safe to
// overwrite unconditionally and should not be surfaced as upgrade actions.
func (d *templateDiscovery) agentOnlyFiles() []templateFile {
	root := d.root
	return []templateFile{
		{filepath.Join(root, ".agent-layer", ".gitignore"), "agent-layer.gitignore", 0o644},
	}
}

// knownTemplateFiles returns all template-related file paths that should be
// treated as known (never "unknown") within .agent-layer.
func (d *templateDiscovery) knownTemplateFiles() []templateFile {
	return slices.Concat(
		d.managedTemplateFiles(), d.userOwnedSeedFiles(),
		d.userOwnedStatuslineSourceFiles(), d.agentOnlyFiles(),
	)
}

func (d *templateDiscovery) userOwnedStatuslineSourceFiles() []templateFile {
	root := d.root
	sources := StatuslineSourceTemplates()
	out := make([]templateFile, 0, len(sources)+1)
	for _, source := range sources {
		out = append(out, templateFile{
			filepath.Join(root, filepath.FromSlash(source.RelPath)),
			source.TemplatePath,
			source.Perm,
		})
		if source.LegacyRelPath != "" {
			out = append(out, templateFile{
				filepath.Join(root, filepath.FromSlash(source.LegacyRelPath)),
				source.TemplatePath,
				source.Perm,
			})
		}
	}
	return out
}

// managedTemplateDirs lists the memory template directories under .agent-layer.
// Existing files in them count as memory evidence, and they are written only
// when such evidence exists, so directories unrelated to memory do not belong here.
func (d *templateDiscovery) managedTemplateDirs() []templateDir {
	root := d.root
	return []templateDir{
		{docsAgentLayerDir, filepath.Join(root, ".agent-layer", "templates", "docs")},
	}
}

// memoryTemplateDirs lists template-managed memory directories under docs/agent-layer.
func (d *templateDiscovery) memoryTemplateDirs() []templateDir {
	root := d.root
	return []templateDir{
		{docsAgentLayerDir, filepath.Join(root, "docs", "agent-layer")},
	}
}

// activeManagedTemplateDirs returns .agent-layer template dirs that should
// participate in install, upgrade, diff, and baseline operations for the current
// on-disk layout.
func (d *templateDiscovery) activeManagedTemplateDirs() ([]templateDir, error) {
	dirs := []templateDir{}
	if hasMemory, err := d.memoryEvidenceOnDisk(); err != nil {
		return nil, err
	} else if hasMemory {
		dirs = d.managedTemplateDirs()
	}
	catalogDirs, err := d.installedCatalogSkillTemplateDirs()
	if err != nil {
		return nil, err
	}
	return append(dirs, catalogDirs...), nil
}

// activeMemoryTemplateDirs returns memory template dirs that should participate
// in install, upgrade, diff, and baseline operations for the current on-disk
// layout.
func (d *templateDiscovery) activeMemoryTemplateDirs() ([]templateDir, error) {
	hasMemory, err := d.memoryEvidenceOnDisk()
	if err != nil || !hasMemory {
		return nil, err
	}
	return d.memoryTemplateDirs(), nil
}

// activeAllTemplateDirs returns all template dirs that should participate in
// install, upgrade, diff, and baseline operations for the current on-disk layout.
func (d *templateDiscovery) activeAllTemplateDirs() ([]templateDir, error) {
	managed, err := d.activeManagedTemplateDirs()
	if err != nil {
		return nil, err
	}
	memory, err := d.activeMemoryTemplateDirs()
	if err != nil {
		return nil, err
	}
	return slices.Concat(managed, memory), nil
}

// seedExistingMemoryTemplates restores internal templates for a checkout with
// tracked legacy documents. Init never creates or modifies the documents.
func (inst *installer) seedExistingMemoryTemplates() error {
	d := inst.templates()
	found, err := d.memoryEvidenceOnDisk()
	if err != nil || !found {
		return err
	}
	for _, dir := range d.managedTemplateDirs() {
		if err := inst.writeTemplateDirCached(dir); err != nil {
			return err
		}
	}
	return nil
}

// memoryEvidenceOnDisk identifies memory layouts seeded by historical versions.
func (d *templateDiscovery) memoryEvidenceOnDisk() (bool, error) {
	for _, dir := range slices.Concat(d.managedTemplateDirs(), d.memoryTemplateDirs()) {
		found, err := d.anyExistingTemplateDirFile(dir)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// anyExistingTemplateDirFile reports whether any embedded file for dir already
// exists at its destination.
func (d *templateDiscovery) anyExistingTemplateDirFile(dir templateDir) (bool, error) {
	entries, err := d.templateDirEntries(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if _, statErr := d.stat(entry.destPath); statErr == nil {
			return true, nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return false, fmt.Errorf(messages.InstallFailedStatFmt, entry.destPath, statErr)
		}
	}
	return false, nil
}

func (d *templateDiscovery) catalogSkillTemplateDirs() ([]templateDir, error) {
	ids := make(map[string]struct{})
	if err := templates.Walk("skills-catalog", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, "skills-catalog/")
		if rel == path {
			return fmt.Errorf(messages.InstallUnexpectedTemplatePathFmt, path)
		}
		parts := strings.SplitN(rel, "/", 2)
		if len(parts) != 2 || parts[0] == "" {
			return fmt.Errorf(messages.InstallUnexpectedTemplatePathFmt, path)
		}
		ids[parts[0]] = struct{}{}
		return nil
	}); err != nil {
		return nil, err
	}

	sortedIDs := slices.Sorted(maps.Keys(ids))
	out := make([]templateDir, 0, len(sortedIDs))
	for _, id := range sortedIDs {
		out = append(out, d.catalogSkillTemplateDir(id))
	}
	return out, nil
}

func (d *templateDiscovery) catalogSkillTemplateDir(id string) templateDir {
	return templateDir{
		templateRoot: "skills-catalog/" + id,
		destRoot:     filepath.Join(d.root, ".agent-layer", "skills", id),
	}
}

// CatalogSkillHasMissingFiles reports whether any embedded file of catalog
// skill id is absent under root's .agent-layer/skills/<id>/.
func CatalogSkillHasMissingFiles(root, id string, sys System) (bool, error) {
	found := false
	err := (&installer{root: root, sys: sys}).forEachMissingCatalogSkillFile(id, func(templateEntry) error {
		found = true
		return nil
	})
	return found, err
}

// SeedCatalogSkill writes the absent embedded files of catalog skill id under
// root's .agent-layer/skills/<id>/, leaving existing files untouched.
func SeedCatalogSkill(root, id string, sys System) error {
	inst := &installer{root: root, sys: sys}
	return inst.forEachMissingCatalogSkillFile(id, func(entry templateEntry) error {
		return inst.copyTemplateFile(entry.destPath, entry.templatePath, 0o600, 0o750)
	})
}

// forEachMissingCatalogSkillFile checks each file immediately before visiting
// it, so seeding keeps a file that appears while earlier ones are written.
func (inst *installer) forEachMissingCatalogSkillFile(id string, visit func(templateEntry) error) error {
	if !templates.IsSafeCLISkillCatalogID(id) {
		return fmt.Errorf(messages.InstallInvalidCatalogSkillIDFmt, id)
	}
	d := inst.templates()
	entries, err := d.templateDirEntries(d.catalogSkillTemplateDir(id))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := inst.sys.Stat(entry.destPath)
		if errors.Is(err, os.ErrNotExist) {
			if err := visit(entry); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return fmt.Errorf(messages.InstallFailedStatFmt, entry.destPath, err)
		}
		if err := fsutil.RequireRegularFile(info, entry.destPath); err != nil {
			return err
		}
	}
	return nil
}

// installedCatalogSkillTemplateDirs filters retained catalog trees to installed skills.
func (d *templateDiscovery) installedCatalogSkillTemplateDirs() ([]templateDir, error) {
	dirs, err := d.catalogSkillTemplateDirs()
	if err != nil {
		return nil, err
	}
	out := make([]templateDir, 0, len(dirs))
	for _, dir := range dirs {
		info, err := d.stat(dir.destRoot)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf(messages.InstallFailedStatFmt, dir.destRoot, err)
		}
		if info.IsDir() {
			out = append(out, dir)
		}
	}
	return out, nil
}

// ungatedTemplatePathByRel includes destinations that migrations may activate.
func (d *templateDiscovery) ungatedTemplatePathByRel() (map[string]string, error) {
	skillDirs, err := d.catalogSkillTemplateDirs()
	if err != nil {
		return nil, err
	}
	dirs := slices.Concat(d.managedTemplateDirs(), skillDirs, d.memoryTemplateDirs())
	return d.templatePathByRel(dirs, true)
}

// listManagedDiffs returns relative paths for managed files that differ from templates.
func (inst *installer) listManagedDiffs() ([]string, error) {
	d := inst.templates()
	return inst.listTemplateDiffs(d.managedTemplateFiles(), d.activeManagedTemplateDirs, d.managedTemplatePathByRel)
}

// listMemoryDiffs returns relative paths for memory files that differ from templates.
func (inst *installer) listMemoryDiffs() ([]string, error) {
	d := inst.templates()
	return inst.listTemplateDiffs(nil, d.activeMemoryTemplateDirs, d.memoryTemplatePathByRel)
}

// listTemplateDiffs returns the sorted relative paths under files and dirs that
// differ from their templates, after validating each path's recorded evidence.
func (inst *installer) listTemplateDiffs(files []templateFile, listDirs func() ([]templateDir, error), templatePaths func() (map[string]string, error)) ([]string, error) {
	diffs := make(map[string]struct{})
	if err := inst.appendTemplateFileDiffs(diffs, files); err != nil {
		return nil, err
	}
	dirs, err := listDirs()
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		if err := inst.appendTemplateDirDiffs(diffs, dir); err != nil {
			return nil, err
		}
	}
	paths := slices.Sorted(maps.Keys(diffs))
	templatePathByRel, err := templatePaths()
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
	entries, err := inst.templates().templateDirEntries(dir)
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

func (d *templateDiscovery) managedTemplatePathByRel() (map[string]string, error) {
	catalogDirs, err := d.installedCatalogSkillTemplateDirs()
	if err != nil {
		return nil, err
	}
	return d.templatePathByRel(append(d.managedTemplateDirs(), catalogDirs...), true)
}

func (d *templateDiscovery) memoryTemplatePathByRel() (map[string]string, error) {
	return d.templatePathByRel(d.memoryTemplateDirs(), false)
}

func (d *templateDiscovery) templatePathByRel(dirs []templateDir, includeManagedFiles bool) (map[string]string, error) {
	m := make(map[string]string)
	if includeManagedFiles {
		for _, file := range d.managedTemplateFiles() {
			rel := normalizeRelPath(relativePath(d.root, file.path))
			m[rel] = file.template
		}
	}
	for _, dir := range dirs {
		entries, err := d.templateDirEntries(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			rel := normalizeRelPath(relativePath(d.root, entry.destPath))
			m[rel] = entry.templatePath
		}
	}
	return m, nil
}

func (inst *installer) writeTemplateDirCached(dir templateDir) error {
	entries, err := inst.templates().templateDirEntries(dir)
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

func (d *templateDiscovery) templateDirEntries(dir templateDir) ([]templateEntry, error) {
	if cached, ok := d.entries[dir]; ok {
		return cached, nil
	}
	entries := []templateEntry{}
	err := templates.Walk(dir.templateRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, dir.templateRoot+"/")
		if rel == path {
			if path != dir.templateRoot {
				return fmt.Errorf(messages.InstallUnexpectedTemplatePathFmt, path)
			}
			rel = filepath.Base(path)
		}
		destPath := filepath.Join(dir.destRoot, rel)
		entries = append(entries, templateEntry{
			templatePath: path,
			destPath:     destPath,
			perm:         0o644,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.entries[dir] = entries
	return entries, nil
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

	if mergeTracking {
		existing, readErr := inst.sys.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf(messages.InstallFailedReadFmt, path, readErr)
		}
		data, err := templateTarget(path, templatePath, existing)
		if err != nil {
			return err
		}
		if err := writeFileWithParents(inst.sys, path, data, perm, 0o755); err != nil {
			return err
		}
	} else if err := inst.copyTemplateFile(path, templatePath, perm, 0o755); err != nil {
		return err
	}
	// Replacement may preserve size and mtime, so discard the pre-write match.
	delete(inst.templateMatchCache, inst.matchCacheKey(path, templatePath))
	return nil
}

func (inst *installer) copyTemplateFile(path, templatePath string, perm, dirPerm fs.FileMode) error {
	data, err := templates.Read(templatePath)
	if err != nil {
		return fmt.Errorf(messages.InstallFailedReadTemplateFmt, templatePath, err)
	}
	return writeFileWithParents(inst.sys, path, data, perm, dirPerm)
}

// writeFileWithParents atomically writes path, creating missing parent
// directories with dirPerm.
func writeFileWithParents(sys System, path string, data []byte, perm, dirPerm fs.FileMode) error {
	if err := sys.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		return fmt.Errorf(messages.InstallFailedCreateDirForFmt, path, err)
	}
	if err := sys.WriteFileAtomic(path, data, perm); err != nil {
		return fmt.Errorf(messages.InstallFailedWriteFmt, path, err)
	}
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

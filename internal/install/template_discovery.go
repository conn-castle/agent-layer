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

type templateFile struct {
	path     string
	template string
	perm     fs.FileMode
}

type templateEntry struct {
	templatePath string
	destPath     string
	perm         fs.FileMode
}

type templateDir struct {
	templateRoot string
	destRoot     string
}

// templateDiscoverySystem is the read-only access needed to find which
// templates apply to a project.
type templateDiscoverySystem interface {
	Stat(name string) (os.FileInfo, error)
}

// templateDiscovery lists embedded templates with their project destinations
// and selects those active for the on-disk layout. Create one per operation:
// it caches embedded directory entries, but always rechecks the project layout,
// which migrations can change mid-operation.
type templateDiscovery struct {
	root    string
	sys     templateDiscoverySystem
	entries map[string][]templateEntry
}

func newTemplateDiscovery(root string, sys templateDiscoverySystem) *templateDiscovery {
	return &templateDiscovery{root: root, sys: sys, entries: make(map[string][]templateEntry)}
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
	out := make([]templateFile, 0, len(d.managedTemplateFiles())+len(d.userOwnedSeedFiles())+len(d.userOwnedStatuslineSourceFiles())+len(d.agentOnlyFiles()))
	out = append(out, d.managedTemplateFiles()...)
	out = append(out, d.userOwnedSeedFiles()...)
	out = append(out, d.userOwnedStatuslineSourceFiles()...)
	out = append(out, d.agentOnlyFiles()...)
	return out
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

// managedTemplateDirs lists template-managed directories under .agent-layer.
func (d *templateDiscovery) managedTemplateDirs() []templateDir {
	root := d.root
	return []templateDir{
		{docsAgentLayerDir, filepath.Join(root, ".agent-layer", "templates", "docs")},
	}
}

func (d *templateDiscovery) managedMemoryTemplateDirs() []templateDir {
	return []templateDir{{
		templateRoot: docsAgentLayerDir,
		destRoot:     filepath.Join(d.root, ".agent-layer", "templates", "docs"),
	}}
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
		dirs = append(dirs, d.managedMemoryTemplateDirs()...)
	}
	catalogDirs, err := d.installedCatalogSkillTemplateDirs()
	if err != nil {
		return nil, err
	}
	dirs = append(dirs, catalogDirs...)
	return dirs, nil
}

// activeMemoryTemplateDirs returns memory template dirs that should participate
// in install, upgrade, diff, and baseline operations for the current on-disk
// layout.
func (d *templateDiscovery) activeMemoryTemplateDirs() ([]templateDir, error) {
	hasMemory, err := d.memoryEvidenceOnDisk()
	if err != nil {
		return nil, err
	}
	if hasMemory {
		return d.memoryTemplateDirs(), nil
	}
	return nil, nil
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
	dirs := make([]templateDir, 0, len(managed)+len(memory))
	dirs = append(dirs, managed...)
	dirs = append(dirs, memory...)
	return dirs, nil
}

// memoryEvidenceOnDisk identifies memory layouts seeded by historical versions.
func (d *templateDiscovery) memoryEvidenceOnDisk() (bool, error) {
	for _, dir := range d.managedMemoryTemplateDirs() {
		found, err := d.anyExistingTemplateDirFile(dir)
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
	}
	for _, dir := range d.memoryTemplateDirs() {
		found, err := d.anyExistingTemplateDirFile(dir)
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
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
		if _, statErr := d.sys.Stat(entry.destPath); statErr == nil {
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
		destRoot := filepath.Join(d.root, ".agent-layer", "skills", id)
		out = append(out, templateDir{
			templateRoot: "skills-catalog/" + id,
			destRoot:     destRoot,
		})
	}
	return out, nil
}

// installedCatalogSkillTemplateDirs filters retained catalog trees to installed skills.
func (d *templateDiscovery) installedCatalogSkillTemplateDirs() ([]templateDir, error) {
	dirs, err := d.catalogSkillTemplateDirs()
	if err != nil {
		return nil, err
	}
	out := make([]templateDir, 0, len(dirs))
	for _, dir := range dirs {
		info, err := d.sys.Stat(dir.destRoot)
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
	dirs := d.managedMemoryTemplateDirs()
	skillDirs, err := d.catalogSkillTemplateDirs()
	if err != nil {
		return nil, err
	}
	dirs = append(dirs, skillDirs...)
	dirs = append(dirs, d.memoryTemplateDirs()...)
	return d.templatePathByRel(dirs, true)
}

func (d *templateDiscovery) managedTemplatePathByRel() (map[string]string, error) {
	dirs := d.managedTemplateDirs()
	catalogDirs, err := d.installedCatalogSkillTemplateDirs()
	if err != nil {
		return nil, err
	}
	dirs = append(dirs, catalogDirs...)
	return d.templatePathByRel(dirs, true)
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

func (d *templateDiscovery) templateDirEntries(dir templateDir) ([]templateEntry, error) {
	key := dir.templateRoot + "|" + dir.destRoot
	if cached, ok := d.entries[key]; ok {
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
	d.entries[key] = entries
	return entries, nil
}

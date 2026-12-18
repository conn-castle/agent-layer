package wizard

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// cliSkillsCatalogTemplateRoot is the embedded directory holding catalog skill
// template trees. Each <id>/ subdirectory mirrors the structure that should
// land under .agent-layer/skills/<id>/.
const cliSkillsCatalogTemplateRoot = "skills-catalog"

// skillsChangeSet lists embedded skill directory changes for preview and apply.
type skillsChangeSet struct {
	// catalogSkillsToAdd holds catalog ids that are selected but missing on disk.
	catalogSkillsToAdd []string
	// catalogSkillsToRepair holds selected catalog ids whose directory exists but
	// one or more embedded files are missing.
	catalogSkillsToRepair []string
	// catalogSkillsToRemove holds catalog directory ids that are deselected but
	// exist on disk.
	catalogSkillsToRemove []string
}

// computeSkillsChangeSet sorts changes for a deterministic preview.
func computeSkillsChangeSet(root string, choices *Choices) (skillsChangeSet, error) {
	var out skillsChangeSet

	for _, entry := range choices.CLISkillsCatalog {
		selected := choices.EnabledCLISkills[entry.ID]
		exists := catalogSkillExistsOnDisk(root, entry.ID)
		managed := catalogSkillIsManagedOnDisk(root, entry)
		missingFiles := false
		if selected && exists && !managed {
			return skillsChangeSet{}, fmt.Errorf(
				"cannot install catalog skill %s: .agent-layer/skills/%s/ already exists and is not catalog-managed; remove or rename it first",
				entry.ID,
				entry.ID,
			)
		}
		if selected && managed {
			var err error
			missingFiles, err = templateDirHasMissingFiles(
				cliSkillsCatalogTemplateRoot+"/"+entry.ID,
				filepath.Join(root, ".agent-layer", "skills", entry.ID),
			)
			if err != nil {
				return skillsChangeSet{}, err
			}
		}
		switch {
		case selected && !exists:
			out.catalogSkillsToAdd = append(out.catalogSkillsToAdd, entry.ID)
		case selected && managed && missingFiles:
			out.catalogSkillsToRepair = append(out.catalogSkillsToRepair, entry.ID)
		case !selected && managed:
			out.catalogSkillsToRemove = append(out.catalogSkillsToRemove, entry.ID)
		}
	}

	sort.Strings(out.catalogSkillsToAdd)
	sort.Strings(out.catalogSkillsToRepair)
	sort.Strings(out.catalogSkillsToRemove)
	return out, nil
}

func applySkillsChanges(root string, changes skillsChangeSet) error {
	for _, id := range changes.catalogSkillsToAdd {
		if err := copySkillDirToDisk(root, cliSkillsCatalogTemplateRoot+"/"+id, id); err != nil {
			return fmt.Errorf("add catalog skill %s: %w", id, err)
		}
	}
	for _, id := range changes.catalogSkillsToRepair {
		if err := copySkillDirMissingFiles(root, cliSkillsCatalogTemplateRoot+"/"+id, id); err != nil {
			return fmt.Errorf("repair catalog skill %s: %w", id, err)
		}
	}
	for _, id := range changes.catalogSkillsToRemove {
		dir := filepath.Join(root, ".agent-layer", "skills", id)
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove catalog skill %s: %w", id, err)
		}
	}
	return nil
}

// copySkillDirToDisk copies the embedded template directory for destID to
// .agent-layer/skills/<destID>/. Errors when the embedded directory is missing.
func copySkillDirToDisk(root string, templateRoot string, destID string) error {
	if !templates.IsSafeCLISkillCatalogID(destID) {
		return fmt.Errorf("invalid catalog skill id %q", destID)
	}
	destRoot := filepath.Join(root, ".agent-layer", "skills", destID)
	wrote := false
	err := templates.Walk(templateRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, templateRoot+"/")
		data, readErr := templates.Read(path)
		if readErr != nil {
			return readErr
		}
		destPath := filepath.Join(destRoot, rel)
		if mkErr := os.MkdirAll(filepath.Dir(destPath), 0o750); mkErr != nil {
			return mkErr
		}
		if writeErr := fsutil.WriteFileAtomic(destPath, data, 0o600); writeErr != nil {
			return writeErr
		}
		wrote = true
		return nil
	})
	if err != nil {
		return err
	}
	if !wrote {
		return fmt.Errorf("catalog skill %q has no embedded files", destID)
	}
	return nil
}

// copySkillDirMissingFiles copies only absent embedded files for destID into
// .agent-layer/skills/<destID>/, preserving any existing skill files.
func copySkillDirMissingFiles(root string, templateRoot string, destID string) error {
	if !templates.IsSafeCLISkillCatalogID(destID) {
		return fmt.Errorf("invalid catalog skill id %q", destID)
	}
	return copyTemplateDirMissing(
		templateRoot,
		filepath.Join(root, ".agent-layer", "skills", destID),
	)
}

// copyTemplateDirMissing copies missing files from an embedded template
// directory to destRoot without overwriting existing files.
func copyTemplateDirMissing(templateRoot string, destRoot string) error {
	wroteOrSkipped := false
	err := templates.Walk(templateRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, templateRoot+"/")
		if rel == path {
			return fmt.Errorf("unexpected template path %s", path)
		}
		destPath := filepath.Join(destRoot, rel)
		exists, statErr := regularFileExists(destPath)
		if statErr != nil {
			return statErr
		}
		if exists {
			wroteOrSkipped = true
			return nil
		}
		data, readErr := templates.Read(path)
		if readErr != nil {
			return readErr
		}
		if mkErr := os.MkdirAll(filepath.Dir(destPath), 0o750); mkErr != nil {
			return mkErr
		}
		if writeErr := fsutil.WriteFileAtomic(destPath, data, 0o600); writeErr != nil {
			return writeErr
		}
		wroteOrSkipped = true
		return nil
	})
	if err != nil {
		return err
	}
	if !wroteOrSkipped {
		return fmt.Errorf("template directory %q has no embedded files", templateRoot)
	}
	return nil
}

func regularFileExists(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s exists but is not a regular file", path)
	}
	return true, nil
}

// templateDirHasMissingFiles reports whether any embedded file in templateRoot
// is absent under destRoot.
func templateDirHasMissingFiles(templateRoot string, destRoot string) (bool, error) {
	found := false
	missing := false
	err := templates.Walk(templateRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		found = true
		rel := strings.TrimPrefix(path, templateRoot+"/")
		if rel == path {
			return fmt.Errorf("unexpected template path %s", path)
		}
		destPath := filepath.Join(destRoot, rel)
		exists, statErr := regularFileExists(destPath)
		if statErr != nil {
			return statErr
		}
		if exists {
			return nil
		}
		missing = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if !found {
		return false, fmt.Errorf("template directory %q has no embedded files", templateRoot)
	}
	return missing, nil
}

// buildSkillsPreview returns a directory-summary preview for the rewrite
// preview's Skills section. Returns empty string when no skill changes are
// scheduled.
func buildSkillsPreview(changes skillsChangeSet) string {
	lineCapacity := len(changes.catalogSkillsToAdd) +
		len(changes.catalogSkillsToRepair) +
		len(changes.catalogSkillsToRemove)
	lines := make([]string, 0, lineCapacity)
	for _, id := range changes.catalogSkillsToAdd {
		lines = append(lines, fmt.Sprintf("  + .agent-layer/skills/%s/", id))
	}
	for _, id := range changes.catalogSkillsToRepair {
		lines = append(lines, fmt.Sprintf("  + .agent-layer/skills/%s/  (missing catalog skill files)", id))
	}
	for _, id := range changes.catalogSkillsToRemove {
		lines = append(lines, fmt.Sprintf("  - .agent-layer/skills/%s/", id))
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(append([]string{"Embedded skill changes:"}, lines...), "\n")
}

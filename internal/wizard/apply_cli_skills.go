package wizard

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/conn-castle/agent-layer/internal/install"
)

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
func (r *runner) computeSkillsChangeSet(root string, choices *Choices) (skillsChangeSet, error) {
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
			missingFiles, err = install.CatalogSkillHasMissingFiles(root, entry.ID, r.sys)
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

func (r *runner) applySkillsChanges(root string, changes skillsChangeSet) error {
	for _, id := range changes.catalogSkillsToAdd {
		if err := install.SeedCatalogSkill(root, id, r.sys); err != nil {
			return fmt.Errorf("add catalog skill %s: %w", id, err)
		}
	}
	for _, id := range changes.catalogSkillsToRepair {
		if err := install.SeedCatalogSkill(root, id, r.sys); err != nil {
			return fmt.Errorf("repair catalog skill %s: %w", id, err)
		}
	}
	for _, id := range changes.catalogSkillsToRemove {
		dir := filepath.Join(root, ".agent-layer", "skills", id)
		if err := r.sys.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove catalog skill %s: %w", id, err)
		}
	}
	return nil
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

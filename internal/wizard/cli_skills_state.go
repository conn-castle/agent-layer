package wizard

import (
	"bytes"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/templates"
)

// catalogSkillExistsOnDisk reports whether a CLI catalog skill directory is
// present at .agent-layer/skills/<id>/. It is used both for default-from-state
// in initializeChoices and for the apply path's add/remove diff.
func catalogSkillExistsOnDisk(root string, id string) bool {
	if root == "" || !templates.IsSafeCLISkillCatalogID(id) {
		return false
	}
	dir := filepath.Join(root, ".agent-layer", "skills", id)
	info, err := os.Stat(dir)
	if err != nil {
		return false
	}
	return info.IsDir()
}

// catalogSkillIsManagedOnDisk reports whether the directory at a catalog
// embedded entry's path is safe for the wizard to claim and remove. Entries without an ownership marker
// retain the legacy directory-presence behavior. Marked entries must contain
// their marker in SKILL.md so a user-authored same-name skill is not mistaken
// for catalog-installed content.
func catalogSkillIsManagedOnDisk(root string, entry templates.CLISkillCatalogEntry) bool {
	if !catalogSkillExistsOnDisk(root, entry.ID) {
		return false
	}
	if entry.OwnershipMarker == "" {
		return true
	}
	data, err := os.ReadFile(filepath.Join(root, ".agent-layer", "skills", entry.ID, "SKILL.md")) // #nosec G304 -- root is the project root and entry.ID is a validated catalog id.
	if err != nil {
		return false
	}
	return bytes.Contains(data, []byte(entry.OwnershipMarker))
}

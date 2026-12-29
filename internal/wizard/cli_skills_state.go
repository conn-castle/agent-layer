package wizard

import (
	"bytes"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/install"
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
// entry's path is safe for the wizard to claim and remove. SKILL.md must contain
// the entry's ownership marker, or the whole directory must equal a published
// release, which recognizes installs that predate the marker. Anything else,
// including content that cannot be read, is treated as user-owned.
func catalogSkillIsManagedOnDisk(root string, entry templates.CLISkillCatalogEntry) bool {
	if !catalogSkillExistsOnDisk(root, entry.ID) {
		return false
	}
	data, err := fsutil.ReadRegularFile(filepath.Join(root, ".agent-layer", "skills", entry.ID, "SKILL.md"))
	if err != nil {
		return false
	}
	if entry.OwnershipMarker != "" && bytes.Contains(data, []byte(entry.OwnershipMarker)) {
		return true
	}
	pristine, err := install.IsPristineShippedSkill(root, entry.ID, install.RealSystem{})
	return err == nil && pristine
}

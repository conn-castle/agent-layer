package install

import (
	"errors"
	"fmt"
	"os"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// CatalogSkillHasMissingFiles reports whether any embedded file of catalog
// skill id is absent under root's .agent-layer/skills/<id>/.
func CatalogSkillHasMissingFiles(root, id string, sys System) (bool, error) {
	missing, err := (&installer{root: root, sys: sys}).missingCatalogSkillFiles(id)
	return len(missing) > 0, err
}

// SeedCatalogSkill writes the absent embedded files of catalog skill id under
// root's .agent-layer/skills/<id>/, leaving existing files untouched.
func SeedCatalogSkill(root, id string, sys System) error {
	inst := &installer{root: root, sys: sys}
	missing, err := inst.missingCatalogSkillFiles(id)
	if err != nil {
		return err
	}
	for _, entry := range missing {
		data, err := templates.Read(entry.templatePath)
		if err != nil {
			return fmt.Errorf(messages.InstallFailedReadTemplateFmt, entry.templatePath, err)
		}
		if err := inst.writeFileWithParents(entry.destPath, data, 0o600, 0o750); err != nil {
			return err
		}
	}
	return nil
}

func (inst *installer) missingCatalogSkillFiles(id string) ([]templateEntry, error) {
	if !templates.IsSafeCLISkillCatalogID(id) {
		return nil, fmt.Errorf(messages.InstallInvalidCatalogSkillIDFmt, id)
	}
	d := inst.templates()
	entries, err := d.templateDirEntries(d.catalogSkillTemplateDir(id))
	if err != nil {
		return nil, err
	}
	var missing []templateEntry
	for _, entry := range entries {
		info, err := inst.sys.Stat(entry.destPath)
		if errors.Is(err, os.ErrNotExist) {
			missing = append(missing, entry)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf(messages.InstallFailedStatFmt, entry.destPath, err)
		}
		if err := fsutil.RequireRegularFile(info, entry.destPath); err != nil {
			return nil, err
		}
	}
	return missing, nil
}

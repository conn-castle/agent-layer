package skillimport

import (
	"errors"
	"fmt"
	"path"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// CatalogMember describes offline evidence for one exact catalog path.
// Configured missing content remains the responsibility of ordinary import commands.
type CatalogMember struct {
	Name     string
	Imported bool
	// Local reports ordinary user content occupying the catalog name.
	Local      bool
	Configured bool
	Problem    string
}

const catalogManualBlockMessage = "the default-policy import block is manually managed; upgrade cannot convert these skills; use al skills add/remove/pull explicitly with the existing policy"

// requireCatalogPolicy is called on freshly recovered state under the project lock.
func requireCatalogPolicy(st *state) error {
	if !config.CatalogBlockEditable(st.cfg, templates.GeneralSkillsRepository) {
		return errors.New(catalogManualBlockMessage)
	}
	return nil
}

func catalogMember(st *state, repository, selector string) CatalogMember {
	name := path.Base(selector)
	member := CatalogMember{Name: name}
	_, localPresent := st.userSkills[collisionName(name)]
	member.Local = localPresent
	for _, block := range st.cfg.Skills.Imports {
		if config.NormalizeSkillRepository(block.Repository) != config.NormalizeSkillRepository(repository) {
			continue
		}
		if _, selected := selectingPositiveSelector(block, selector); selected {
			member.Configured = true
		}
	}
	if member.Local && member.Configured {
		member.Problem = fmt.Sprintf(messages.CatalogLocalConflictFmt, name)
	}
	for _, locked := range st.lock.Skills {
		if collisionName(locked.Name) != collisionName(name) {
			continue
		}
		if locked.Name != name || config.NormalizeSkillRepository(locked.Repository) != config.NormalizeSkillRepository(repository) || locked.SelectedPath != selector {
			member.Problem = "another locked source owns " + name + "; preserve it and reconcile explicitly with al skills commands"
			observed := st.skill(locked.Name)
			if observed.Err != nil {
				member.Problem = observed.Err.Error()
			}
			continue
		}
		observed := st.skill(name)
		member.Imported = observed.Present && observed.Err == nil && member.Configured
		if !member.Configured {
			member.Problem = "locked source has no matching configured selection; repair ownership with al skills commands"
		}
		if observed.Err != nil {
			member.Problem = observed.Err.Error()
		}
	}
	for candidate := range st.local {
		if collisionName(candidate) != collisionName(name) {
			continue
		}
		_, owned := st.lock.Entry(candidate)
		if !owned {
			member.Problem = "unowned imported node " + candidate + "; resolve it explicitly before importing"
		}
		if candidate != name {
			member.Problem = "case variant imported name conflicts with " + name
		}
	}
	if localPresent && (member.Imported || st.skill(name).Present) {
		member.Problem = "both local and imported tiers occupy " + name + "; preserve and resolve both copies explicitly"
	}
	return member
}

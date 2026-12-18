package templates

import "slices"

// GeneralSkillsRepository identifies the historical source for upgrade conversion and downgrade protection.
const GeneralSkillsRepository = "https://github.com/nicholasjconn/skills.git"

// RetiredSkillNames identifies protected legacy local slots; it contains no content.
var RetiredSkillNames = []string{"implement", "ship-pr", "auto-skill-loop", "audit-documentation", "audit-memory", "audit-tests", "interface-audit", "find-docs", "playwright", "tavily-web"}

// IsRetiredSkill reports names whose former bundled local slot must be preserved.
func IsRetiredSkill(name string) bool {
	return slices.Contains(RetiredSkillNames, name)
}

// LegacySkillSelectors maps former bundled names to their historical Git paths.
func LegacySkillSelectors() map[string]string {
	selectors := make(map[string]string)
	for _, name := range RetiredSkillNames {
		group := "development"
		switch name {
		case "find-docs", "playwright", "tavily-web":
			group = "tools"
		}
		selectors[name] = "skills/" + group + "/" + name
	}
	return selectors
}

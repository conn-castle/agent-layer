package templates

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/messages"
)

const cliSkillsCatalogPath = "cli-skills-catalog.toml"

// CLISkillCatalogEntry describes one CLI skill catalog option.
type CLISkillCatalogEntry struct {
	ID              string
	Name            string
	OwnershipMarker string `toml:"ownership_marker"`
}

var cliSkillCatalogIDPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

// IsSafeCLISkillCatalogID returns true for single-segment catalog ids that can
// be used as .agent-layer/skills/<id>/ directory names.
func IsSafeCLISkillCatalogID(id string) bool {
	return cliSkillCatalogIDPattern.MatchString(id) && !strings.Contains(id, "/") && !strings.Contains(id, `\`)
}

// LoadCLISkillCatalog parses the embedded cli-skills-catalog.toml file into typed
// catalog entries. Errors loudly when the catalog is missing, malformed, contains
// no entries, or contains an entry with an invalid or duplicate id or name.
func LoadCLISkillCatalog() ([]CLISkillCatalogEntry, error) {
	data, err := Read(cliSkillsCatalogPath)
	if err != nil {
		return nil, fmt.Errorf(messages.TemplatesLoadCLISkillsCatalogFailedFmt, err)
	}
	return ParseCLISkillCatalog(data, Read)
}

// ParseCLISkillCatalog validates embedded trees.
// The release generator supplies its filesystem reader to share runtime validation.
func ParseCLISkillCatalog(data []byte, read func(string) ([]byte, error)) ([]CLISkillCatalogEntry, error) {
	var doc struct {
		CLISkills []CLISkillCatalogEntry `toml:"cli_skills"`
	}
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&doc); err != nil {
		return nil, fmt.Errorf(messages.TemplatesLoadCLISkillsCatalogFailedFmt, err)
	}
	if len(doc.CLISkills) == 0 {
		return nil, fmt.Errorf(messages.TemplatesCatalogNoCLISkills)
	}
	seen := make(map[string]struct{}, len(doc.CLISkills))
	seenNames := make(map[string]struct{}, len(doc.CLISkills))
	for idx, entry := range doc.CLISkills {
		if entry.ID == "" {
			return nil, fmt.Errorf(messages.TemplatesCLISkillCatalogEntryMissingIDFmt, idx)
		}
		if !IsSafeCLISkillCatalogID(entry.ID) {
			return nil, fmt.Errorf(messages.TemplatesCLISkillCatalogEntryInvalidIDFmt, idx, entry.ID)
		}
		if _, ok := seen[entry.ID]; ok {
			return nil, fmt.Errorf(messages.TemplatesCLISkillCatalogEntryDuplicateIDFmt, idx, entry.ID)
		}
		seen[entry.ID] = struct{}{}
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			return nil, fmt.Errorf(messages.TemplatesCLISkillCatalogEntryMissingNameFmt, entry.ID)
		}
		if _, ok := seenNames[name]; ok {
			return nil, fmt.Errorf(messages.TemplatesCLISkillCatalogEntryDuplicateNameFmt, idx, name)
		}
		seenNames[name] = struct{}{}
	}
	for _, entry := range doc.CLISkills {
		if _, err := read("skills-catalog/" + entry.ID + "/SKILL.md"); err != nil {
			return nil, fmt.Errorf("catalog %s embedded skill: %w", entry.ID, err)
		}
	}
	return doc.CLISkills, nil
}

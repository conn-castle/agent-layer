package templates

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadCLISkillCatalog_EmbeddedHasExpectedEntries(t *testing.T) {
	entries, err := LoadCLISkillCatalog()
	require.NoError(t, err)
	var ids []string
	for _, entry := range entries {
		ids = append(ids, entry.ID)
		skill, err := Read("skills-catalog/" + entry.ID + "/SKILL.md")
		require.NoError(t, err)
		require.NotEmpty(t, entry.OwnershipMarker, entry.ID)
		assert.Contains(t, string(skill), entry.OwnershipMarker)
	}
	assert.ElementsMatch(t, []string{"dispatch-agent", "benchmark", "skill-sync", "instruction-sync"}, ids)
}

func TestLoadCLISkillCatalog_ReadError(t *testing.T) {
	original := ReadFunc
	ReadFunc = func(string) ([]byte, error) {
		return nil, errors.New("mock read failure")
	}
	t.Cleanup(func() { ReadFunc = original })

	_, err := LoadCLISkillCatalog()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cli-skills-catalog.toml")
}

func TestCatalogRejectsInvalidRows(t *testing.T) {
	for _, tc := range []struct {
		name, catalog, problem string
	}{
		{"empty", "# empty\n", "no entries"},
		{"missing id", "[[cli_skills]]\nname=\"X\"\n", "id"},
		{"missing name", "[[cli_skills]]\nid=\"x\"\n", "name"},
		{"invalid id", "[[cli_skills]]\nid=\"../escape\"\nname=\"Escape\"\n", "invalid id"},
		{"duplicate id", "[[cli_skills]]\nid=\"x\"\nname=\"X\"\n[[cli_skills]]\nid=\"x\"\nname=\"Other\"\n", "duplicates id"},
		{"duplicate name", "[[cli_skills]]\nid=\"x\"\nname=\"X\"\n[[cli_skills]]\nid=\"y\"\nname=\" X \"\n", "duplicates name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCLISkillCatalog([]byte(tc.catalog), Read)
			require.ErrorContains(t, err, tc.problem)
		})
	}
}

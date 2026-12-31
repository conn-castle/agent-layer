package wizard

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestComputeSkillsChangeSet_CatalogAddAndRemove(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, install.SeedCatalogSkill(root, "dispatch-agent", install.RealSystem{}))
	catalog, err := templates.LoadCLISkillCatalog()
	require.NoError(t, err)
	choices := NewChoices()
	choices.CLISkillsCatalog = catalog
	choices.EnabledCLISkills["dispatch-agent"] = false // existing → remove
	choices.EnabledCLISkills["skill-sync"] = true      // missing → add

	cs, err := newRunner().computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Equal(t, []string{"skill-sync"}, cs.catalogSkillsToAdd)
	assert.Equal(t, []string{"dispatch-agent"}, cs.catalogSkillsToRemove)
	assert.NotEmpty(t, buildSkillsPreview(cs))
}

func TestComputeSkillsChangeSet_CatalogRepairMissingFiles(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, ".agent-layer", "skills", "benchmark")
	require.NoError(t, os.MkdirAll(skillDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("<!-- catalog -->\ncustom skill text"), 0o600))

	choices := NewChoices()
	choices.CLISkillsCatalog = []templates.CLISkillCatalogEntry{{ID: "benchmark", OwnershipMarker: "<!-- catalog -->"}}
	choices.EnabledCLISkills["benchmark"] = true

	cs, err := newRunner().computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Empty(t, cs.catalogSkillsToAdd)
	assert.Equal(t, []string{"benchmark"}, cs.catalogSkillsToRepair)
	assert.Empty(t, cs.catalogSkillsToRemove)
}

func TestComputeSkillsChangeSet_CatalogRemoveIgnoresMalformedMissingFiles(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, ".agent-layer", "skills", "benchmark")
	require.NoError(t, os.MkdirAll(skillDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("<!-- catalog -->"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "references"), []byte("file blocks embedded reference dir"), 0o600))

	choices := NewChoices()
	choices.CLISkillsCatalog = []templates.CLISkillCatalogEntry{{ID: "benchmark", OwnershipMarker: "<!-- catalog -->"}}

	cs, err := newRunner().computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Empty(t, cs.catalogSkillsToAdd)
	assert.Empty(t, cs.catalogSkillsToRepair)
	assert.Equal(t, []string{"benchmark"}, cs.catalogSkillsToRemove)
}

func TestComputeSkillsChangeSet_PreservesUserOwnedCatalogPath(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, ".agent-layer", "skills", "skill-sync")
	require.NoError(t, os.MkdirAll(skillDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# User-owned skill\n"), 0o600))
	entry := templates.CLISkillCatalogEntry{
		ID:              "skill-sync",
		Name:            "Agent Layer skill sync",
		OwnershipMarker: "<!-- agent-layer-catalog-skill: skill-sync -->",
	}

	choices := NewChoices()
	choices.CLISkillsCatalog = []templates.CLISkillCatalogEntry{entry}
	computeSkillsChangeSet := newRunner().computeSkillsChangeSet
	changes, err := computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Empty(t, changes.catalogSkillsToRemove)

	choices.EnabledCLISkills[entry.ID] = true
	_, err = computeSkillsChangeSet(root, choices)
	require.ErrorContains(t, err, "already exists and is not catalog-managed")
	assert.FileExists(t, filepath.Join(skillDir, "SKILL.md"))

	template, err := templates.Read("skills-catalog/skill-sync/SKILL.md")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), template, 0o600))
	choices.EnabledCLISkills[entry.ID] = false
	changes, err = computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Equal(t, []string{"skill-sync"}, changes.catalogSkillsToRemove)
}

func TestComputeSkillsChangeSet_NoChanges(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills"), 0o750))
	choices := NewChoices()
	choices.CLISkillsCatalog = []templates.CLISkillCatalogEntry{{ID: "dispatch-agent", Name: "Dispatch"}}
	choices.EnabledCLISkills["dispatch-agent"] = false

	cs, err := newRunner().computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Empty(t, buildSkillsPreview(cs))
}

func TestApplySkillsChanges_CatalogAddCopiesEmbeddedFiles(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills"), 0o750))

	changes := skillsChangeSet{catalogSkillsToAdd: []string{"benchmark"}}
	require.NoError(t, newRunner().applySkillsChanges(root, changes))

	assertTemplateWritten(t, root, ".agent-layer/skills/benchmark/SKILL.md", "skills-catalog/benchmark/SKILL.md", 0o600)
}

func TestApplySkillsChanges_CatalogRepairCopiesOnlyMissingFiles(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, ".agent-layer", "skills", "benchmark")
	require.NoError(t, os.MkdirAll(skillDir, 0o750))
	skillPath := filepath.Join(skillDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillPath, []byte("custom skill text"), 0o600))

	r := newRunner()
	changes := skillsChangeSet{catalogSkillsToRepair: []string{"benchmark"}}
	require.NoError(t, r.applySkillsChanges(root, changes))
	missing, err := install.CatalogSkillHasMissingFiles(root, "benchmark", r.sys)
	require.NoError(t, err)
	assert.False(t, missing)
	require.NoError(t, r.applySkillsChanges(root, changes))

	data, err := os.ReadFile(skillPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	require.NoError(t, err)
	assert.Equal(t, "custom skill text", string(data))
	assertTemplateWritten(t, root, ".agent-layer/skills/benchmark/references/results-and-artifacts.md", "skills-catalog/benchmark/references/results-and-artifacts.md", 0o600)
}

func TestApplySkillsChanges_CatalogRepairKeepsFileCreatedDuringRepair(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, ".agent-layer", "skills", "benchmark")
	later := filepath.Join(skillDir, "references", "results-and-artifacts.md")
	r := runnerWithWriteHook(func(path string, _ []byte) error {
		if path != filepath.Join(skillDir, "SKILL.md") {
			return nil
		}
		return errors.Join(os.MkdirAll(filepath.Dir(later), 0o700), os.WriteFile(later, []byte("user text"), 0o600))
	})
	require.NoError(t, r.applySkillsChanges(root, skillsChangeSet{catalogSkillsToRepair: []string{"benchmark"}}))

	data, err := os.ReadFile(later) // #nosec G304 -- path is constructed from test-controlled inputs.
	require.NoError(t, err)
	assert.Equal(t, "user text", string(data))
}

func TestApplySkillsChanges_CatalogRemove(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-layer", "skills", "dispatch-agent")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("x"), 0o600))

	changes := skillsChangeSet{catalogSkillsToRemove: []string{"dispatch-agent"}}
	require.NoError(t, newRunner().applySkillsChanges(root, changes))

	_, err := os.Stat(dir)
	assert.True(t, os.IsNotExist(err))
}

func TestApplySkillsChanges_AddCatalogErrorIncludesSkill(t *testing.T) {
	err := newRunner().applySkillsChanges(t.TempDir(), skillsChangeSet{catalogSkillsToAdd: []string{"../bad"}})
	require.ErrorContains(t, err, "add catalog skill ../bad")
	require.ErrorContains(t, err, `invalid catalog skill id "../bad"`)
}

func TestApplySkillsChanges_ErrorBranches(t *testing.T) {
	root := t.TempDir()
	require.ErrorIs(t, install.SeedCatalogSkill(root, "missing-skill", install.RealSystem{}), os.ErrNotExist)
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "benchmark", "SKILL.md"), 0o700))
	require.ErrorIs(t, install.SeedCatalogSkill(root, "benchmark", install.RealSystem{}), fsutil.ErrNotRegularFile)

	t.Run("add retained catalog skill blocked by parent file", func(t *testing.T) {
		root := t.TempDir()
		blocker := filepath.Join(root, ".agent-layer", "skills")
		require.NoError(t, os.MkdirAll(filepath.Dir(blocker), 0o750))
		require.NoError(t, os.WriteFile(blocker, []byte("file blocks catalog install"), 0o600))

		err := newRunner().applySkillsChanges(root, skillsChangeSet{
			catalogSkillsToAdd: []string{"dispatch-agent"},
		})
		require.ErrorContains(t, err, "add catalog skill dispatch-agent")
	})
}

func TestBuildSkillsPreview(t *testing.T) {
	t.Run("empty change set returns empty string", func(t *testing.T) {
		assert.Equal(t, "", buildSkillsPreview(skillsChangeSet{}))
	})

	t.Run("renders catalog changes as a directory summary", func(t *testing.T) {
		preview := buildSkillsPreview(skillsChangeSet{
			catalogSkillsToAdd:    []string{"skill-sync"},
			catalogSkillsToRepair: []string{"benchmark"},
			catalogSkillsToRemove: []string{"dispatch-agent"},
		})
		assert.Contains(t, preview, "+ .agent-layer/skills/skill-sync/")
		assert.Contains(t, preview, "+ .agent-layer/skills/benchmark/  (missing catalog skill files)")
		assert.Contains(t, preview, "- .agent-layer/skills/dispatch-agent/")
	})
}

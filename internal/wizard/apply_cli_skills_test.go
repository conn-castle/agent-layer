package wizard

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/templates"
)

const benchmarkMarker = "<!-- agent-layer-catalog-skill: benchmark -->"

func TestComputeSkillsChangeSet_CatalogAddAndRemove(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, copySkillDirToDisk(root, cliSkillsCatalogTemplateRoot+"/dispatch-agent", "dispatch-agent"))
	choices := NewChoices()
	choices.CLISkillsCatalog = []templates.CLISkillCatalogEntry{
		{ID: "dispatch-agent", Name: "Dispatch", OwnershipMarker: "<!-- agent-layer-catalog-skill: dispatch-agent -->"},
		{ID: "skill-sync", Name: "Skill sync"},
	}
	choices.EnabledCLISkills["dispatch-agent"] = false // existing → remove
	choices.EnabledCLISkills["skill-sync"] = true      // missing → add

	cs, err := computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Equal(t, []string{"skill-sync"}, cs.catalogSkillsToAdd)
	assert.Equal(t, []string{"dispatch-agent"}, cs.catalogSkillsToRemove)
	assert.NotEmpty(t, buildSkillsPreview(cs))
}

func TestComputeSkillsChangeSet_CatalogRepairMissingFiles(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, ".agent-layer", "skills", "benchmark")
	require.NoError(t, os.MkdirAll(skillDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(benchmarkMarker+"\ncustom skill text"), 0o600))

	choices := NewChoices()
	choices.CLISkillsCatalog = []templates.CLISkillCatalogEntry{{ID: "benchmark", Name: "Benchmark", OwnershipMarker: benchmarkMarker}}
	choices.EnabledCLISkills["benchmark"] = true

	cs, err := computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Empty(t, cs.catalogSkillsToAdd)
	assert.Equal(t, []string{"benchmark"}, cs.catalogSkillsToRepair)
	assert.Empty(t, cs.catalogSkillsToRemove)
}

func TestComputeSkillsChangeSet_CatalogRemoveIgnoresMalformedMissingFiles(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, ".agent-layer", "skills", "benchmark")
	require.NoError(t, os.MkdirAll(skillDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(benchmarkMarker), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "references"), []byte("file blocks embedded reference dir"), 0o600))

	choices := NewChoices()
	choices.CLISkillsCatalog = []templates.CLISkillCatalogEntry{{ID: "benchmark", Name: "Benchmark", OwnershipMarker: benchmarkMarker}}

	cs, err := computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Empty(t, cs.catalogSkillsToAdd)
	assert.Empty(t, cs.catalogSkillsToRepair)
	assert.Equal(t, []string{"benchmark"}, cs.catalogSkillsToRemove)
}

func TestComputeSkillsChangeSet_PreservesUserOwnedCatalogPath(t *testing.T) {
	catalog, err := templates.LoadCLISkillCatalog()
	require.NoError(t, err)
	for _, entry := range catalog {
		t.Run(entry.ID, func(t *testing.T) {
			root := t.TempDir()
			skillPath := filepath.Join(root, ".agent-layer", "skills", entry.ID, "SKILL.md")
			require.NoError(t, os.MkdirAll(filepath.Dir(skillPath), 0o750))
			require.NoError(t, os.WriteFile(skillPath, []byte("# User-owned skill\n"), 0o600))

			choices := NewChoices()
			choices.CLISkillsCatalog = []templates.CLISkillCatalogEntry{entry}
			changes, err := computeSkillsChangeSet(root, choices)
			require.NoError(t, err)
			assert.Empty(t, changes.catalogSkillsToRemove)

			choices.EnabledCLISkills[entry.ID] = true
			_, err = computeSkillsChangeSet(root, choices)
			require.ErrorContains(t, err, "already exists and is not catalog-managed")

			template, err := templates.Read("skills-catalog/" + entry.ID + "/SKILL.md")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(skillPath, template, 0o600))
			choices.EnabledCLISkills[entry.ID] = false
			changes, err = computeSkillsChangeSet(root, choices)
			require.NoError(t, err)
			assert.Equal(t, []string{entry.ID}, changes.catalogSkillsToRemove)
		})
	}
}

func TestComputeSkillsChangeSet_NoChanges(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills"), 0o750))
	choices := NewChoices()
	choices.CLISkillsCatalog = []templates.CLISkillCatalogEntry{{ID: "dispatch-agent", Name: "Dispatch"}}
	choices.EnabledCLISkills["dispatch-agent"] = false

	cs, err := computeSkillsChangeSet(root, choices)
	require.NoError(t, err)
	assert.Empty(t, buildSkillsPreview(cs))
}

func TestApplySkillsChanges_CatalogAddCopiesEmbeddedFiles(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills"), 0o750))

	changes := skillsChangeSet{catalogSkillsToAdd: []string{"benchmark"}}
	require.NoError(t, applySkillsChanges(root, changes))

	skillPath := filepath.Join(root, ".agent-layer", "skills", "benchmark", "SKILL.md")
	info, err := os.Stat(skillPath)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(0), "SKILL.md should have content from embedded catalog")
	data, err := os.ReadFile(skillPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	require.NoError(t, err)
	assert.Contains(t, string(data), "\nname: benchmark\n")
	assert.Contains(t, string(data), "al benchmark")
}

func TestApplySkillsChanges_CatalogRepairCopiesOnlyMissingFiles(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, ".agent-layer", "skills", "benchmark")
	require.NoError(t, os.MkdirAll(skillDir, 0o750))
	skillPath := filepath.Join(skillDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillPath, []byte("custom skill text"), 0o600))

	changes := skillsChangeSet{catalogSkillsToRepair: []string{"benchmark"}}
	require.NoError(t, applySkillsChanges(root, changes))

	data, err := os.ReadFile(skillPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	require.NoError(t, err)
	assert.Equal(t, "custom skill text", string(data))
	assert.FileExists(t, filepath.Join(skillDir, "references", "results-and-artifacts.md"))
}

func TestCopySkillDirToDiskErrorBranches(t *testing.T) {
	root := t.TempDir()

	err := copySkillDirToDisk(root, cliSkillsCatalogTemplateRoot+"/../bad", "../bad")
	require.ErrorContains(t, err, `invalid catalog skill id "../bad"`)

	err = copySkillDirToDisk(root, cliSkillsCatalogTemplateRoot+"/missing-skill", "missing-skill")
	require.Error(t, err)

	rootFile := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(rootFile, []byte("x"), 0o600))
	err = copySkillDirToDisk(rootFile, cliSkillsCatalogTemplateRoot+"/dispatch-agent", "dispatch-agent")
	require.Error(t, err)

	blockedRoot := t.TempDir()
	blockedSkillFile := filepath.Join(blockedRoot, ".agent-layer", "skills", "dispatch-agent", "SKILL.md")
	require.NoError(t, os.MkdirAll(blockedSkillFile, 0o750))
	err = copySkillDirToDisk(blockedRoot, cliSkillsCatalogTemplateRoot+"/dispatch-agent", "dispatch-agent")
	require.Error(t, err)
}

func TestApplySkillsChanges_CatalogRemove(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-layer", "skills", "dispatch-agent")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("x"), 0o600))

	changes := skillsChangeSet{catalogSkillsToRemove: []string{"dispatch-agent"}}
	require.NoError(t, applySkillsChanges(root, changes))

	_, err := os.Stat(dir)
	assert.True(t, os.IsNotExist(err))
}

func TestApplySkillsChanges_AddCatalogErrorIncludesSkill(t *testing.T) {
	err := applySkillsChanges(t.TempDir(), skillsChangeSet{catalogSkillsToAdd: []string{"../bad"}})
	require.ErrorContains(t, err, "add catalog skill ../bad")
}

func TestApplySkillsChanges_ErrorBranches(t *testing.T) {
	t.Run("add retained catalog skill blocked by parent file", func(t *testing.T) {
		root := t.TempDir()
		blocker := filepath.Join(root, ".agent-layer", "skills")
		require.NoError(t, os.MkdirAll(filepath.Dir(blocker), 0o750))
		require.NoError(t, os.WriteFile(blocker, []byte("file blocks catalog install"), 0o600))

		err := applySkillsChanges(root, skillsChangeSet{
			catalogSkillsToAdd: []string{"dispatch-agent"},
		})
		require.ErrorContains(t, err, "add catalog skill dispatch-agent")
	})

}

func TestCopyTemplateDirMissingSkipsExistingFiles(t *testing.T) {
	dest := t.TempDir()
	existing := filepath.Join(dest, "SKILL.md")
	require.NoError(t, os.WriteFile(existing, []byte("custom rules"), 0o600))

	require.NoError(t, copyTemplateDirMissing("skills-catalog/benchmark", dest))

	data, err := os.ReadFile(existing) // #nosec G304 -- path is constructed from test-controlled inputs.
	require.NoError(t, err)
	assert.Equal(t, "custom rules", string(data))
	assert.FileExists(t, filepath.Join(dest, "references", "results-and-artifacts.md"))
}

func TestCopyTemplateDirMissingMissingTemplateErrors(t *testing.T) {
	err := copyTemplateDirMissing("missing-template-dir", t.TempDir())
	require.Error(t, err)
}

func TestCopyTemplateDirMissingDestinationParentError(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(dest, []byte("x"), 0o600))

	err := copyTemplateDirMissing("skills-catalog/benchmark", dest)
	require.Error(t, err)
}

func TestCopyTemplateDirMissingErrorsWhenTemplateFilePathIsDirectory(t *testing.T) {
	dest := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dest, "SKILL.md"), 0o750))

	err := copyTemplateDirMissing("skills-catalog/benchmark", dest)
	require.ErrorContains(t, err, "exists but is not a regular file")
}

func TestTemplateDirHasMissingFiles(t *testing.T) {
	dest := t.TempDir()

	missing, err := templateDirHasMissingFiles("skills-catalog/benchmark", dest)
	require.NoError(t, err)
	assert.True(t, missing)

	require.NoError(t, copyTemplateDirMissing("skills-catalog/benchmark", dest))
	missing, err = templateDirHasMissingFiles("skills-catalog/benchmark", dest)
	require.NoError(t, err)
	assert.False(t, missing)

	_, err = templateDirHasMissingFiles("missing-template-dir", dest)
	require.Error(t, err)
}

func TestTemplateDirHasMissingFilesErrorsWhenTemplateFilePathIsDirectory(t *testing.T) {
	dest := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dest, "SKILL.md"), 0o750))

	_, err := templateDirHasMissingFiles("skills-catalog/benchmark", dest)
	require.ErrorContains(t, err, "exists but is not a regular file")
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

package wizard

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestCatalogSkillExistsOnDisk(t *testing.T) {
	root := t.TempDir()
	require.False(t, catalogSkillExistsOnDisk(root, "tavily-web"))

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "tavily-web"), 0o750))
	require.True(t, catalogSkillExistsOnDisk(root, "tavily-web"))

	assert.False(t, catalogSkillExistsOnDisk("", "tavily-web"), "empty root returns false")
	assert.False(t, catalogSkillExistsOnDisk(root, ""), "empty id returns false")
}

func TestCatalogSkillIsManagedOnDiskRequiresConfiguredOwnershipMarker(t *testing.T) {
	root := t.TempDir()
	entry := templates.CLISkillCatalogEntry{
		ID:              "skill-sync",
		Name:            "Agent Layer skill sync",
		OwnershipMarker: "<!-- agent-layer-catalog-skill: skill-sync -->",
	}
	skillDir := filepath.Join(root, ".agent-layer", "skills", entry.ID)
	require.NoError(t, os.MkdirAll(skillDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# User skill\n"), 0o600))

	assert.False(t, catalogSkillIsManagedOnDisk(root, entry), "same-name user skill is not catalog-managed")

	template, err := templates.Read("skills-catalog/skill-sync/SKILL.md")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), template, 0o600))
	assert.True(t, catalogSkillIsManagedOnDisk(root, entry), "catalog template carries its ownership marker")
}

func TestAgentLayerDiskEvidenceTreatsStatErrorsAsPresent(t *testing.T) {
	t.Run("live memory stat error", func(t *testing.T) {
		root := t.TempDir()
		blocker := filepath.Join(root, "docs", "agent-layer")
		require.NoError(t, os.MkdirAll(filepath.Dir(blocker), 0o750))
		require.NoError(t, os.WriteFile(blocker, []byte("file blocks memory dir"), 0o600))

		assert.True(t, hasAnyMemoryFile(root))
	})

	t.Run("template memory stat error", func(t *testing.T) {
		root := t.TempDir()
		blocker := filepath.Join(root, ".agent-layer", "templates", "docs")
		require.NoError(t, os.MkdirAll(filepath.Dir(blocker), 0o750))
		require.NoError(t, os.WriteFile(blocker, []byte("file blocks template memory dir"), 0o600))

		assert.True(t, hasAnyTemplateMemoryFile(root))
	})

	t.Run("standard instruction stat error", func(t *testing.T) {
		root := t.TempDir()
		blocker := filepath.Join(root, ".agent-layer", "instructions")
		require.NoError(t, os.MkdirAll(filepath.Dir(blocker), 0o750))
		require.NoError(t, os.WriteFile(blocker, []byte("file blocks instruction dir"), 0o600))

		assert.True(t, hasAnyStandardInstructionFile(root))
	})
}

func TestDetectInstructionEvidenceFromDisk(t *testing.T) {
	t.Run("returns false on empty layout", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills"), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "docs", "agent-layer"), 0o750))
		assert.False(t, detectInstructionEvidenceFromDisk(root))
	})

	t.Run("returns false when only a development skill directory exists", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "implement"), 0o750))
		assert.False(t, detectInstructionEvidenceFromDisk(root))
	})

	t.Run("returns false when only catalog skill directories exist", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "tavily-web"), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "dispatch-agent"), 0o750))
		assert.False(t, detectInstructionEvidenceFromDisk(root))
	})

	t.Run("returns false when only custom skill directories exist", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "custom-user-skill"), 0o750))
		assert.False(t, detectInstructionEvidenceFromDisk(root))
	})

	t.Run("returns true when a memory file exists", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "docs", "agent-layer"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, "docs", "agent-layer", "ISSUES.md"), []byte("x"), 0o600))
		assert.True(t, detectInstructionEvidenceFromDisk(root))
	})

	t.Run("returns true when a memory template exists", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "templates", "docs"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "templates", "docs", "ISSUES.md"), []byte("x"), 0o600))
		assert.True(t, detectInstructionEvidenceFromDisk(root))
	})

	t.Run("offers instruction imports with customized standard filenames", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "instructions"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "instructions", "00_rules.md"), []byte("x"), 0o600))
		assert.True(t, detectInstructionEvidenceFromDisk(root))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(`[[instructions.imports]]
repository = "local-repo"
selectors = ["instructions/memory.md"]
order = 10
`), 0o600))
		assert.True(t, detectInstructionEvidenceFromDisk(root), "configured local sources suppress import offers")
	})

	t.Run("offers adoption when managed instruction file exists", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "instructions"), 0o750))
		rulesTemplate := []byte("legacy rules fixture\n")
		require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "instructions", "00_rules.md"), rulesTemplate, 0o600))
		assert.True(t, detectInstructionEvidenceFromDisk(root))
	})

	t.Run("offers adoption when edited managed instruction exists", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "instructions"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "instructions", "00_rules.md"), []byte("custom rules"), 0o600))
		assert.True(t, detectInstructionEvidenceFromDisk(root))
	})

	t.Run("returns true on instruction read errors", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "instructions", "00_rules.md"), 0o750))
		assert.True(t, detectInstructionEvidenceFromDisk(root))
	})

	t.Run("returns true for empty root", func(t *testing.T) {
		assert.True(t, detectInstructionEvidenceFromDisk(""))
	})
}

func TestWizardRecognizesUserConfigInstructionsAndSkills(t *testing.T) {
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte(`
[[instructions.local]]
selectors = ["rules.md"]
order = 0
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "instructions", "rules.md"), []byte("# User rules\n"), 0o600))
	for _, skillName := range []string{"playwright", "dispatch-agent"} {
		dir := filepath.Join(userDir, "skills", skillName)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+skillName+"\ndescription: User skill.\n---\nbody\n"), 0o600))
	}

	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")

	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
	tplCfg, err := templates.Read("config.toml")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), tplCfg, 0o600))

	cfg, err := config.LoadTemplateConfig()
	require.NoError(t, err)
	choices, err := initializeChoicesWithCatalog(t.Context(), &config.ProjectConfig{Config: *cfg, Root: root}, true)
	require.NoError(t, err)

	// Fresh setup defaults do not push rules/memory into Project Config when User Config provides rules.md.
	applyFreshSetupDefaults(choices)
	assert.Equal(t, InstructionSetNone, choices.InstructionSet)
	assert.Equal(t, []string{"rules.md"}, choices.UserConfigInstructions)

	// Catalog skills provided by User Config stay unchecked for Project Config and surface provenance in CLISkillStatus.
	assert.False(t, choices.InitialCLISkills["playwright"])
	assert.False(t, choices.InitialCLISkills["dispatch-agent"])
	assert.Contains(t, choices.CLISkillStatus, "user config 1/1")
	assert.Contains(t, choices.CLISkillStatus, "provided by User Config")

	// Choosing RulesAndMemory still skips importing rules.md (already in User Config) while planning memory.md.
	choices.InstructionSet = InstructionSetRulesAndMemory
	choices.InstructionSetTouched = true
	changes, err := computeSkillsChangeSet(t.Context(), root, choices)
	require.NoError(t, err)
	assert.Equal(t, []string{".agent-layer/instructions-imported/memory.md"}, changes.instructionImports)
	assert.NotEmpty(t, changes.memoryFilesToCreate)

	// PatchConfig preserves [user_config] in project config.toml.
	withUserConfig := string(tplCfg) + "\n[user_config]\nexclude_skills = [\"playwright\"]\n"
	patched, err := PatchConfig(withUserConfig, choices)
	require.NoError(t, err)
	assert.Contains(t, patched, "[user_config]")
	assert.Contains(t, patched, `exclude_skills = ["playwright"]`)

	// Partially user-supplied remote bundle: User Config supplies ship-pr.
	shipPRDir := filepath.Join(userDir, "skills", "ship-pr")
	require.NoError(t, os.MkdirAll(shipPRDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(shipPRDir, "SKILL.md"), []byte("---\nname: ship-pr\ndescription: User ship-pr.\n---\nbody\n"), 0o600))

	// Case 1: Newly selecting development-skills skips user-provided ship-pr and
	// plans imports only for genuinely missing bundle members.
	choices, err = initializeChoicesWithCatalog(t.Context(), &config.ProjectConfig{Config: *cfg, Root: root}, true)
	require.NoError(t, err)
	assert.False(t, choices.InitialCLISkills["development-skills"])
	assert.Contains(t, choices.CLISkillStatus, "user config 1/")
	choices.EnabledCLISkills["development-skills"] = true
	changes, err = computeSkillsChangeSet(t.Context(), root, choices)
	require.NoError(t, err)
	assert.NotContains(t, changes.importSelectors, "skills/development/ship-pr")
	assert.Contains(t, changes.importSelectors, "skills/development/implement")
	assert.Contains(t, changes.importPreview, "ship-pr is already provided by User Config; skipping project import")

	// Case 2: Project already imports implement and User Config supplies ship-pr;
	// leaving development-skills checked must not recommend adding ship-pr.
	partialCfg := string(tplCfg) + "\n[[skills.imports]]\nrepository = \"" + templates.GeneralSkillsRepository + "\"\nselectors = [\"skills/development/implement\"]\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(partialCfg), 0o600))
	implDir := filepath.Join(root, ".agent-layer", "skills-imported", "implement")
	require.NoError(t, os.MkdirAll(implDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(implDir, "SKILL.md"), []byte("---\nname: implement\ndescription: Imported implement.\n---\nbody\n"), 0o600))
	lockJSON := `{"version":1,"skills":[{"name":"implement","repository":"` + templates.GeneralSkillsRepository + `","selector":"skills/development/implement","selected_path":"skills/development/implement","resolved_ref":"main","ref_kind":"branch","tracking":"tracked","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","tree_hash":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "skills.lock.json"), []byte(lockJSON), 0o600))

	parsedPartial, err := config.ParseConfig([]byte(partialCfg), "config.toml")
	require.NoError(t, err)
	choices, err = initializeChoicesWithCatalog(t.Context(), &config.ProjectConfig{Config: *parsedPartial, Root: root}, true)
	require.NoError(t, err)
	assert.True(t, choices.InitialCLISkills["development-skills"])
	changes, err = computeSkillsChangeSet(t.Context(), root, choices)
	require.NoError(t, err)
	for _, line := range changes.importPreview {
		assert.NotContains(t, line, "Missing bundle member ship-pr")
	}
	assert.Empty(t, changes.importSelectors)

	// Invalid User Config (disallowed [mcp] section) must fail loudly before planning or applying.
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[mcp]\n"), 0o600))
	_, err = initializeChoicesWithCatalog(t.Context(), &config.ProjectConfig{Config: *cfg, Root: root}, true)
	require.ErrorIs(t, err, config.ErrConfigValidation)
	require.ErrorContains(t, err, "[mcp]")
}

package wizard

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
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
	writeSkill := func(base, name string) {
		t.Helper()
		dir := filepath.Join(base, name)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: d.\n---\nbody\n"), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[[instructions.local]]\nselectors = [\"rules.md\"]\norder = 0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "instructions", "rules.md"), []byte("# User rules\n"), 0o600))
	for _, n := range []string{"playwright", "dispatch-agent", "ship-pr"} {
		writeSkill(filepath.Join(userDir, "skills"), n)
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
	// Only rules.md in User Config keeps RulesAndMemory so memory.md and docs/agent-layer still install.
	applyFreshSetupDefaults(choices)
	assert.Equal(t, InstructionSetRulesAndMemory, choices.InstructionSet)
	assert.Equal(t, []string{"rules.md"}, choices.UserConfigInstructions)
	assert.False(t, choices.InitialCLISkills["playwright"])
	assert.False(t, choices.InitialCLISkills["dispatch-agent"])
	assert.Contains(t, choices.CLISkillStatus, "user config 1/1")
	assert.Contains(t, choices.CLISkillStatus, "provided by User Config")

	// ScriptedUI matches full WizardInstructionSetTitle even with the User Config suffix.
	scripted := &ScriptedUI{used: map[string]struct{}{}, answers: scriptedAnswers{Select: map[string]string{messages.WizardInstructionSetTitle: messages.WizardInstructionSetNone}}}
	require.NoError(t, promptInstructionSet(scripted, choices))
	assert.Equal(t, InstructionSetNone, choices.InstructionSet)

	// Project-defined rules.md shadows User Config rules.md in wizard state.
	shadowedChoices, err := initializeChoicesWithCatalog(t.Context(), &config.ProjectConfig{
		Config: *cfg, Root: root,
		Instructions: []config.InstructionFile{{Name: "rules.md", SourcePath: filepath.Join(root, ".agent-layer", "instructions", "rules.md"), Scope: config.ScopeProject}},
	}, false)
	require.NoError(t, err)
	assert.Empty(t, shadowedChoices.UserConfigInstructions)

	// Both rules.md and memory.md in User Config defaults fresh setup to None.
	bothChoices := NewChoices()
	bothChoices.UserConfigInstructions = []string{"rules.md", "memory.md"}
	applyFreshSetupDefaults(bothChoices)
	assert.Equal(t, InstructionSetNone, bothChoices.InstructionSet)

	// RulesAndMemory skips user-provided rules.md; selecting development-skills skips user-provided ship-pr.
	choices.InstructionSet, choices.InstructionSetTouched = InstructionSetRulesAndMemory, true
	choices.EnabledCLISkills["development-skills"] = true
	changes, err := computeSkillsChangeSet(t.Context(), root, choices)
	require.NoError(t, err)
	assert.Equal(t, []string{".agent-layer/instructions-imported/memory.md"}, changes.instructionImports)
	assert.NotContains(t, changes.importSelectors, "skills/development/ship-pr")
	assert.Contains(t, changes.importSelectors, "skills/development/implement")
	assert.Contains(t, changes.importPreview, "ship-pr is already provided by User Config; skipping project import")

	patched, err := PatchConfig(string(tplCfg)+"\n[user_config]\nexclude_skills = [\"playwright\"]\n", choices)
	require.NoError(t, err)
	assert.Contains(t, patched, `exclude_skills = ["playwright"]`)

	// Leaving a partially imported bundle checked does not recommend adding user-provided ship-pr.
	partialCfg := string(tplCfg) + "\n[[skills.imports]]\nrepository = \"" + templates.GeneralSkillsRepository + "\"\nselectors = [\"skills/development/implement\"]\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(partialCfg), 0o600))
	writeSkill(filepath.Join(root, ".agent-layer", "skills-imported"), "implement")
	lockJSON := `{"version":1,"skills":[{"name":"implement","repository":"` + templates.GeneralSkillsRepository + `","selector":"skills/development/implement","selected_path":"skills/development/implement","resolved_ref":"main","ref_kind":"branch","tracking":"tracked","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","tree_hash":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "skills.lock.json"), []byte(lockJSON), 0o600))
	parsedPartial, err := config.ParseConfig([]byte(partialCfg), "config.toml")
	require.NoError(t, err)
	choices, err = initializeChoicesWithCatalog(t.Context(), &config.ProjectConfig{Config: *parsedPartial, Root: root}, true)
	require.NoError(t, err)
	assert.True(t, choices.InitialCLISkills["development-skills"])
	changes, err = computeSkillsChangeSet(t.Context(), root, choices)
	require.NoError(t, err)
	assert.Empty(t, changes.importSelectors)
	for _, line := range changes.importPreview {
		assert.NotContains(t, line, "Missing bundle member ship-pr")
	}

	// Disallowed User Config section fails before planning or writes.
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[mcp]\n"), 0o600))
	_, err = initializeChoicesWithCatalog(t.Context(), &config.ProjectConfig{Config: *cfg, Root: root}, true)
	require.ErrorIs(t, err, config.ErrConfigValidation)
}

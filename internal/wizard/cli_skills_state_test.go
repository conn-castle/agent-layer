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
	require.False(t, catalogSkillExistsOnDisk(root, "benchmark"))

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "benchmark"), 0o750))
	require.True(t, catalogSkillExistsOnDisk(root, "benchmark"))

	assert.False(t, catalogSkillExistsOnDisk("", "benchmark"), "empty root returns false")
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

func TestWizardRecognizesUserConfigSkills(t *testing.T) {
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	writeSkill := func(base, name string) {
		t.Helper()
		dir := filepath.Join(base, name)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: d.\n---\nbody\n"), 0o600))
	}
	writeSkill(filepath.Join(userDir, "skills"), "dispatch-agent")
	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")

	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
	tplCfg, err := templates.Read("config.toml")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), tplCfg, 0o600))
	cfg, err := config.LoadTemplateConfig()
	require.NoError(t, err)

	choices, err := initializeChoicesWithCatalog(t.Context(), &config.ProjectConfig{Config: *cfg, Root: root})
	require.NoError(t, err)
	assert.False(t, choices.EnabledCLISkills["dispatch-agent"])
	assert.Contains(t, choices.CLISkillStatus, "provided by User Config")
}

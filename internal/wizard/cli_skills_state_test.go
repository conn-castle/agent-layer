package wizard

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestCatalogSkillExistsOnDisk(t *testing.T) {
	root := t.TempDir()
	require.False(t, catalogSkillExistsOnDisk(root, "benchmark"))

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "benchmark"), 0o750))
	require.True(t, catalogSkillExistsOnDisk(root, "benchmark"))

	assert.False(t, catalogSkillExistsOnDisk("", "benchmark"), "empty root returns false")
	assert.False(t, catalogSkillExistsOnDisk(root, ""), "empty id returns false")
}

func TestCatalogSkillIsManagedOnDisk(t *testing.T) {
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
	assert.False(t, catalogSkillIsManagedOnDisk(root, templates.CLISkillCatalogEntry{ID: entry.ID}), "a name alone cannot establish ownership")

	template, err := templates.Read("skills-catalog/skill-sync/SKILL.md")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), template, 0o600))
	assert.True(t, catalogSkillIsManagedOnDisk(root, entry), "catalog template carries its ownership marker")

	legacy := templates.CLISkillCatalogEntry{ID: "ship-pr", OwnershipMarker: "<!-- catalog -->"}
	dir := testutil.WriteTransitionSkill(t, root, legacy.ID)
	assert.True(t, catalogSkillIsManagedOnDisk(root, legacy), "unmodified pre-marker release")
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "references")))
	assert.True(t, catalogSkillIsManagedOnDisk(root, legacy), "incomplete pre-marker release stays repairable")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.md"), []byte("mine"), 0o600))
	assert.False(t, catalogSkillIsManagedOnDisk(root, legacy), "extra user file prevents removal")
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
	writeSkill(filepath.Join(userDir, "skills"), "skill-sync")
	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")

	root := t.TempDir()
	setupRepo(t, root)
	skills := filepath.Join(root, ".agent-layer", "skills")
	writeSkill(skills, "dispatch-agent")
	writeSkill(skills, "benchmark")
	before := snapshotFiles(t, skills)
	path := filepath.Join(root, ".agent-layer", "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("user_config = { exclude_skills = [\"other\"] }\n"+basicAgentConfig()), 0o600))
	for _, enable := range []bool{false, true} {
		ui := &MockUI{
			ConfirmFunc: func(title string, value *bool) error {
				if title == messages.WizardUserConfigPrompt {
					require.Equal(t, !enable, *value)
					*value = enable
				}
				return nil
			},
			MultiSelectFunc: func(title string, _ []string, selected *[]string) error {
				if strings.HasPrefix(title, messages.WizardEnableCLISkillsTitle) {
					assert.Equal(t, enable, strings.Contains(title, "provided by User Config"))
					assert.Empty(t, *selected)
					*selected = nil
				}
				return nil
			},
		}
		require.NoError(t, Run(root, ui, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, ""))
		assert.Equal(t, before, snapshotFiles(t, skills))
		cfg, err := config.LoadConfigLenient(path)
		require.NoError(t, err)
		require.Equal(t, enable, config.UserConfigEnabled(*cfg))
		assert.Equal(t, []string{"other"}, cfg.UserConfig.ExcludeSkills)
	}

	// A User Config that cannot load shows why and returns to the toggle.
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[unsupported]\n"), 0o600))
	var reason string
	ui := &MockUI{
		NoteFunc: func(title, body string) error {
			if title == messages.WizardUserConfigLoadFailedTitle {
				reason = body
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardUserConfigPrompt {
				*value = reason == ""
			}
			return nil
		},
	}
	require.NoError(t, Run(root, ui, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, ""))
	assert.Contains(t, reason, "unsupported")
}

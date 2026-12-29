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
)

func TestCatalogSkillExistsOnDisk(t *testing.T) {
	root := t.TempDir()
	require.False(t, catalogSkillExistsOnDisk(root, "benchmark"))

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "benchmark"), 0o750))
	require.True(t, catalogSkillExistsOnDisk(root, "benchmark"))

	assert.False(t, catalogSkillExistsOnDisk("", "benchmark"), "empty root returns false")
	assert.False(t, catalogSkillExistsOnDisk(root, ""), "empty id returns false")
}

func TestCatalogSkillIsManagedOnDiskRecognizesPreMarkerInstall(t *testing.T) {
	shipped, err := os.ReadFile("testdata/dispatch-agent-v0.16.0.md")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, body, extraFile string
		want                  bool
	}{
		{name: "unmodified release", body: string(shipped), want: true},
		{name: "edited release", body: string(shipped) + "\nMy own step.\n"},
		{name: "release plus user file", body: string(shipped), extraFile: "notes.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, ".agent-layer", "skills", "dispatch-agent")
			require.NoError(t, os.MkdirAll(dir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(tc.body), 0o600))
			if tc.extraFile != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, tc.extraFile), []byte("mine"), 0o600))
			}
			// An entry without a marker must not claim a directory by presence alone.
			for _, marker := range []string{"", "<!-- agent-layer-catalog-skill: dispatch-agent -->"} {
				entry := templates.CLISkillCatalogEntry{ID: "dispatch-agent", OwnershipMarker: marker}
				assert.Equal(t, tc.want, catalogSkillIsManagedOnDisk(root, entry))
			}
		})
	}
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
	setupRepo(t, root)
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
				}
				return nil
			},
		}
		require.NoError(t, Run(root, ui, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, ""))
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

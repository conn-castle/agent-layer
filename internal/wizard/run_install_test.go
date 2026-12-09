package wizard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestRun_NotInstalled_UserCancels(t *testing.T) {
	root := t.TempDir()

	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardInstallPrompt {
				*value = false
				return nil
			}
			return nil
		},
	}

	mockSync := func(_ context.Context, root string) (*alsync.Result, error) { return &alsync.Result{}, nil }

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)
	// Should return nil (Exit without changes)

	// Config should not exist
	_, err = os.Stat(filepath.Join(root, ".agent-layer", "config.toml"))
	assert.True(t, os.IsNotExist(err))
}

func TestRun_Install(t *testing.T) {
	root := t.TempDir()

	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardInstallPrompt {
				*value = true
				return nil
			}
			// Fallback for apply
			if title == messages.WizardApplyChangesPrompt {
				*value = false // Stop after install for this test
				return nil
			}
			return nil
		},
		SelectFunc:      func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error { return nil },
		NoteFunc:        func(title, body string) error { return nil },
	}

	mockSync := func(_ context.Context, root string) (*alsync.Result, error) { return &alsync.Result{}, nil }

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)

	// Verify install ran (config exists)
	_, err = os.Stat(filepath.Join(root, ".agent-layer", "config.toml"))
	assert.NoError(t, err)
}

func TestRun_ConfirmError_Install(t *testing.T) {
	root := t.TempDir()

	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			return errors.New("confirm error")
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "confirm error")
}

func TestRun_InstallFailure(t *testing.T) {
	root := t.TempDir()
	// Create a file where install expects to create the docs/agent-layer
	// directory so the repo still looks like a fresh install target.
	require.NoError(t, os.WriteFile(filepath.Join(root, "docs"), []byte("blocker"), 0o600))

	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			*value = true // Confirm install
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "install failed")
}

func TestRun_PartialInstallMissingConfigRequiresUpgrade(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))

	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardInstallPrompt {
				return errors.New("unexpected install prompt")
			}
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), "unexpected install prompt")
	assert.Contains(t, err.Error(), "partially initialized")
	assert.Contains(t, err.Error(), "al upgrade")
}

func TestRun_ConfigLoadFailure(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	// Write invalid TOML that will fail to parse
	invalidConfig := `[approvals
mode = "none"`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(invalidConfig), 0600))

	ui := &MockUI{
		NoteFunc:        func(title, body string) error { return nil },
		SelectFunc:      func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error { return nil },
		ConfirmFunc: func(title string, value *bool) error {
			*value = true
			return nil
		},
	}

	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to load config")
}

func TestRun_ConfigLoadFailureAfterInstall(t *testing.T) {
	testutil.CatalogGitFixture(t)
	root := t.TempDir()
	// Do NOT call setupRepo - let install run

	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			*value = true // Confirm install and apply
			return nil
		},
	}

	// Stub loadProjectConfigFunc to return a validation error after install succeeds
	// (simulates a config with missing required fields from a newer version).
	// Must wrap ErrConfigValidation so the narrowed lenient fallback triggers.
	orig := loadProjectConfigFunc
	loadProjectConfigFunc = func(root string) (*config.ProjectConfig, error) {
		return nil, fmt.Errorf("%w: injected config load error", config.ErrConfigValidation)
	}
	t.Cleanup(func() { loadProjectConfigFunc = orig })

	// With lenient fallback, the wizard should proceed through the flow
	// (lenient loading reads the installed config without validation).
	err := Run(root, ui, func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	assert.NoError(t, err)
}

func TestRun_ScriptedUnusedAnswersDoNotWrite(t *testing.T) {
	for _, installed := range []bool{false, true} {
		t.Run(fmt.Sprintf("installed=%v", installed), func(t *testing.T) {
			root := t.TempDir()
			configPath := filepath.Join(root, ".agent-layer", "config.toml")
			if installed {
				setupRepo(t, root)
				require.NoError(t, os.WriteFile(configPath, []byte(basicAgentConfig()), 0o600))
			}
			label, _ := approvalModeLabelForValue(config.ApprovalModeAll)
			ui := &ScriptedUI{used: map[string]struct{}{}, answers: scriptedAnswers{
				Select: map[string]string{messages.WizardInstructionSetTitle: instructionSetLabels()[0], messages.WizardApprovalModeTitle: label,
					messages.WizardClaudeModelTitle: "unused-with-claude-disabled"},
				MultiSelect: map[string][]string{
					messages.WizardEnableAgentsTitle: {}, messages.WizardGitTrackingTitle: {},
					messages.WizardEnableCLISkillsTitle: {}, messages.WizardEnableDefaultMCPServersTitle: {},
				},
				Confirm: map[string]bool{messages.WizardStatuslinePrompt: false, messages.WizardEnableWarningsPrompt: false, messages.WizardApplyChangesPrompt: true},
			}}
			if !installed {
				ui.answers.Confirm[messages.WizardInstallPrompt] = true
				ui.answers.Select[messages.WizardInstructionSetTitle] = instructionSetLabels()[0]
			}
			var out bytes.Buffer
			err := RunWithWriter(context.Background(), root, ui, func(context.Context, string) (*alsync.Result, error) {
				t.Fatal("sync ran before answer validation")
				return nil, nil
			}, "0.0.0", &out)
			require.ErrorContains(t, err, "unused prompt(s): [select: "+messages.WizardClaudeModelTitle+"]")
			require.NotContains(t, out.String(), messages.WizardInstallComplete)
			require.NotContains(t, out.String(), messages.WizardCompleted)
			if installed {
				data, err := os.ReadFile(configPath)
				require.NoError(t, err)
				require.Equal(t, basicAgentConfig(), string(data))
				require.NoFileExists(t, filepath.Join(root, ".agent-layer", "sync.lock"))
				require.NoDirExists(t, filepath.Join(root, ".agent-layer", "state"))
			} else {
				entries, err := os.ReadDir(root)
				require.NoError(t, err)
				require.Empty(t, entries)
			}
		})
	}
}

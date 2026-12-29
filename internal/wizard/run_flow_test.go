package wizard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

func TestRun_HappyPath(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	t.Setenv("AL_NO_NETWORK", "")
	original := discoverModelsFunc
	t.Cleanup(func() { discoverModelsFunc = original })
	discoverModelsFunc = func(agent string, req agentoptions.DiscoveryRequest) ([]string, error) {
		if agent == AgentCopilotCLI {
			return nil, errors.New("missing CLI")
		}
		assert.Equal(t, AgentAntigravity, agent)
		assert.True(t, req.ConfigValues)
		assert.NotNil(t, req.Cleanup)
		return []string{"First Model", "Second Model"}, nil
	}
	initialConfig := strings.Replace(basicAgentConfig(), "[agents.antigravity]", "[agents.antigravity]\nmodel = \"private-alias\"", 1)
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(initialConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	var failureNote string
	ui := &MockUI{
		NoteFunc: func(title, body string) error {
			if title == fmt.Sprintf(messages.WizardDiscoveryFailureFmt, messages.WizardCopilotCLIModelTitle) {
				failureNote = body
			}
			return nil
		},
		SelectFunc: func(title string, options []string, current *string) error {
			switch title {
			case messages.WizardAntigravityModelTitle:
				require.Equal(t, "private-alias", *current)
				require.Equal(t, []string{messages.WizardLeaveBlankOption, "private-alias", "First Model", "Second Model", messages.WizardCustomOption}, options)
				*current = "Second Model"
			case messages.WizardCopilotCLIModelTitle:
				require.Equal(t, []string{messages.WizardLeaveBlankOption, messages.WizardCustomOption}, options)
			case messages.WizardApprovalModeTitle:
				label, ok := approvalModeLabelForValue(config.ApprovalModeAll)
				require.True(t, ok)
				*current = label
			}
			return nil
		},
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == "Enable Agents" {
				*selected = []string{AgentAntigravity, AgentCopilotCLI}
			}
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{}
			}
			return nil
		},
	}

	syncCalled := false
	mockSync := func(_ context.Context, r string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)
	assert.True(t, syncCalled)

	// Reparse the produced config and assert the enablement is attached to
	// the antigravity block (F-C-17). The previous substring assertion would
	// have passed even if `enabled = true` appeared in another block, since
	// proximity to `[agents.antigravity]` was not verified.
	cfgPath := filepath.Join(configDir, "config.toml")
	data, readErr := os.ReadFile(cfgPath) // #nosec G304 -- test-owned path.
	require.NoError(t, readErr)
	assert.Contains(t, string(data), `mode = "all"`)
	parsed, err := config.ParseConfig(data, cfgPath)
	require.NoError(t, err)
	require.NotNil(t, parsed.Agents.Antigravity.Enabled, "antigravity enabled must be set")
	assert.True(t, *parsed.Agents.Antigravity.Enabled, "antigravity must be enabled")
	assert.Equal(t, "Second Model", parsed.Agents.Antigravity.Model)
	assert.Contains(t, failureNote, "missing CLI")
	assert.Nil(t, parsed.UserConfig.Enabled)
}

func TestRun_SlimSeedDoesNotPromptToRestoreMissingCatalogDefaults(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	initialConfig := `[approvals]
mode = "none"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
[mcp]
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(initialConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc: func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error {
			return nil
		},
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			require.NotContains(t, title, "Default MCP server entries are missing")
			if title == messages.WizardApplyChangesPrompt {
				*value = true
			}
			return nil
		},
	}

	err := Run(root, ui, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
	require.NoError(t, err)

	data, readErr := os.ReadFile(filepath.Join(configDir, "config.toml"))
	require.NoError(t, readErr)
	assert.NotContains(t, string(data), "[[mcp.servers]]")
}

func TestRun_CLISkillCatalogSelectionCopiesAndRemovesSkill(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	validConfig := `[approvals]
mode = "none"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
[mcp]
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0o600))

	runWithCLISkills := func(selectedSkills []string) {
		ui := &MockUI{
			NoteFunc:   func(title, body string) error { return nil },
			SelectFunc: func(title string, options []string, current *string) error { return nil },
			MultiSelectFunc: func(title string, options []string, selected *[]string) error {
				title, _, _ = strings.Cut(title, cliSkillsStatusHeading)
				switch title {
				case messages.WizardEnableAgentsTitle:
					*selected = []string{}
				case messages.WizardEnableCLISkillsTitle:
					*selected = selectedSkills
				case messages.WizardEnableDefaultMCPServersTitle:
					*selected = []string{}
				}
				return nil
			},
			ConfirmFunc: func(title string, value *bool) error {
				if title == messages.WizardApplyChangesPrompt {
					*value = true
				}
				return nil
			},
		}
		err := Run(root, ui, func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }, "")
		require.NoError(t, err)
	}

	skillPath := filepath.Join(root, ".agent-layer", "skills", "benchmark", "SKILL.md")
	runWithCLISkills([]string{"Agent Layer benchmark"})
	info, err := os.Stat(skillPath)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(0))

	runWithCLISkills([]string{})
	_, err = os.Stat(skillPath)
	assert.True(t, os.IsNotExist(err), "deselecting the catalog skill removes the installed directory")

	for _, id := range []string{"benchmark", "dispatch-agent"} {
		userSkill := filepath.Join(root, ".agent-layer", "skills", id, "SKILL.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(userSkill), 0o750))
		content := "---\nname: " + id + "\ndescription: Mine.\n---\nBody.\n"
		require.NoError(t, os.WriteFile(userSkill, []byte(content), 0o600))
		runWithCLISkills([]string{})
		data, err := os.ReadFile(userSkill) // #nosec G304 -- test-owned path.
		require.NoError(t, err, "deselecting must keep the user's %s directory", id)
		assert.Equal(t, content, string(data))
	}
}

func TestRun_ApplyCancel(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	validConfig := `[approvals]
mode = "none"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc:        func(title, body string) error { return nil },
		SelectFunc:      func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error { return nil },
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardApplyChangesPrompt {
				*value = false
			}
			return nil
		},
	}

	syncCalled := false
	mockSync := func(_ context.Context, r string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)
	assert.False(t, syncCalled)
}

func TestRun_SyncError(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	validConfig := `[approvals]
mode = "none"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc:        func(title, body string) error { return nil },
		SelectFunc:      func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error { return nil },
		ConfirmFunc: func(title string, value *bool) error {
			*value = true
			return nil
		},
	}

	mockSync := func(_ context.Context, r string) (*alsync.Result, error) {
		return nil, errors.New("sync failed")
	}

	err := Run(root, ui, mockSync, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "sync failed")
}

func TestRun_AddMissingDefaultViaMultiSelect(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	// context7 exists but is disabled; the other defaults (including fetch) are
	// absent. The wizard no longer shows a blocking "restore missing defaults?"
	// prompt — missing defaults are simply unselected options the user can opt into.
	initialConfig := `[approvals]
mode = "all"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false

[[mcp.servers]]
id = "context7"
enabled = false
transport = "stdio"
command = "npx"
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(initialConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	restorePromptShown := false
	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			if strings.Contains(title, "missing from config.toml") {
				restorePromptShown = true
			}
			*value = true
			return nil
		},
		SelectFunc: func(title string, options []string, current *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			// Select the absent default "fetch" (added from catalog) and leave
			// context7 unselected (kept, disabled in place — never deleted).
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{"fetch"}
			}
			return nil
		},
		NoteFunc: func(title, body string) error { return nil },
	}

	mockSync := func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)
	assert.False(t, restorePromptShown, "wizard must not show a blocking restore-missing-defaults prompt")

	data, _ := os.ReadFile(filepath.Join(configDir, "config.toml"))
	// Selected missing default is added from the catalog and enabled.
	assert.Contains(t, string(data), `id = "fetch"`)
	assert.True(t, mcpServerEnabled(t, string(data), "fetch"))
	// Existing unselected default is kept (not deleted) and disabled in place.
	assert.Contains(t, string(data), `id = "context7"`)
	assert.False(t, mcpServerEnabled(t, string(data), "context7"))
}

func TestRun_ClaudeLocalConfigDir(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	initialConfig := `[approvals]
mode = "all"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = true
# local_config_dir = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(initialConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc: func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error {
			if title == "Approval Mode" {
				label, ok := approvalModeLabelForValue(config.ApprovalModeAll)
				require.True(t, ok)
				*current = label
			}
			return nil
		},
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == "Enable Agents" {
				*selected = []string{"claude"}
			}
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardClaudeLocalConfigDirPrompt {
				*value = true
			}
			if title == messages.WizardApplyChangesPrompt {
				*value = true
			}
			return nil
		},
	}

	mockSync := func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)

	data, _ := os.ReadFile(filepath.Join(configDir, "config.toml"))
	assert.Contains(t, string(data), "local_config_dir = true")
}

func TestRun_ClaudeVSCodeOnlyLocalConfigDir(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	initialConfig := `[approvals]
mode = "all"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
# local_config_dir = false
[agents.claude_vscode]
enabled = true
[agents.codex]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(initialConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc: func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error {
			if title == "Approval Mode" {
				label, ok := approvalModeLabelForValue(config.ApprovalModeAll)
				require.True(t, ok)
				*current = label
			}
			return nil
		},
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == "Enable Agents" {
				*selected = []string{"claude_vscode"}
			}
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardClaudeLocalConfigDirPrompt {
				*value = true
			}
			if title == messages.WizardApplyChangesPrompt {
				*value = true
			}
			return nil
		},
	}

	mockSync := func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)

	data, _ := os.ReadFile(filepath.Join(configDir, "config.toml"))
	assert.Contains(t, string(data), "local_config_dir = true")
}

func TestRun_CodexLocalConfigDir(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	initialConfig := `[approvals]
mode = "all"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = true
# local_config_dir = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(initialConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	ui := &MockUI{
		NoteFunc: func(title, body string) error { return nil },
		SelectFunc: func(title string, options []string, current *string) error {
			if title == messages.WizardApprovalModeTitle {
				label, ok := approvalModeLabelForValue(config.ApprovalModeAll)
				require.True(t, ok)
				*current = label
			}
			return nil
		},
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == messages.WizardEnableAgentsTitle {
				*selected = []string{AgentCodex}
			}
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardCodexLocalConfigDirPrompt {
				*value = true
			}
			if title == messages.WizardApplyChangesPrompt {
				*value = true
			}
			return nil
		},
	}

	mockSync := func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)

	data, _ := os.ReadFile(filepath.Join(configDir, "config.toml"))
	assert.Contains(t, string(data), "local_config_dir = true")
}

// TestRun_CodexVSCodeOnlyConfiguresSharedRuntimeFeatures drives the full wizard
// with only the Codex VS Code extension (agents.vscode) enabled. The extension
// must configure its shared CODEX_HOME and runtime feature settings through
// agents.codex, without surfacing the CLI-only terminal statusline.
func TestRun_CodexVSCodeOnlyConfiguresSharedRuntimeFeatures(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configDir := filepath.Join(root, ".agent-layer")

	initialConfig := `[approvals]
mode = "all"
[agents.antigravity]
enabled = false
[agents.claude]
enabled = false
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = false
# local_config_dir = false
[agents.vscode]
enabled = true
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(initialConfig), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600))

	sawCodexLocalConfigDirPrompt := false
	sawCodexRuntimeFeaturesPrompt := false
	var summaryBody string
	ui := &MockUI{
		NoteFunc: func(title, body string) error {
			if title == messages.WizardSummaryTitle {
				summaryBody = body
			}
			return nil
		},
		SelectFunc: func(title string, options []string, current *string) error {
			if title == messages.WizardApprovalModeTitle {
				label, ok := approvalModeLabelForValue(config.ApprovalModeAll)
				require.True(t, ok)
				*current = label
			}
			return nil
		},
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == messages.WizardEnableAgentsTitle {
				*selected = []string{AgentVSCode}
			}
			if title == messages.WizardCodexRuntimeFeaturesTitle {
				sawCodexRuntimeFeaturesPrompt = true
				assert.ElementsMatch(t, []string{
					messages.WizardCodexFeatureAppsLabel,
					messages.WizardCodexFeaturePluginsLabel,
					messages.WizardCodexFeatureBrowserLabel,
				}, options)
				*selected = []string{messages.WizardCodexFeatureAppsLabel}
			}
			if title == messages.WizardEnableDefaultMCPServersTitle {
				*selected = []string{}
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardCodexLocalConfigDirPrompt {
				sawCodexLocalConfigDirPrompt = true
				*value = true
			}
			if title == messages.WizardApplyChangesPrompt {
				*value = true
			}
			return nil
		},
	}

	mockSync := func(_ context.Context, r string) (*alsync.Result, error) { return &alsync.Result{}, nil }

	err := Run(root, ui, mockSync, "")
	require.NoError(t, err)

	assert.True(t, sawCodexLocalConfigDirPrompt, "enabling only the Codex VS Code extension must still prompt for local_config_dir")
	assert.True(t, sawCodexRuntimeFeaturesPrompt, "VS Code-only repos must be offered the shared Codex runtime feature toggles")

	// The pre-apply confirmation summary the user reviews must report the enabled
	// setting even though the Codex CLI is off, because local_config_dir = true
	// is written for the VS Code extension below.
	assert.Contains(t, summaryBody, messages.WizardSummaryCodexLocalConfigDir,
		"VS Code-only Codex local home must be shown in the confirmation summary")
	assert.Contains(t, summaryBody, messages.WizardSummaryCodexAppsEnabled)
	assert.Contains(t, summaryBody, messages.WizardSummaryCodexPluginsDisabled)
	assert.Contains(t, summaryBody, messages.WizardSummaryCodexBrowserDisabled)

	data, _ := os.ReadFile(filepath.Join(configDir, "config.toml"))
	assert.Contains(t, string(data), "local_config_dir = true")
	assert.Contains(t, string(data), "apps = true")
	assert.Contains(t, string(data), "plugins = false")
	assert.Contains(t, string(data), "browser_use = false")
	codexBlock, exists := tomlpatch.ParseDocument(string(data)).Sections[codexSection]
	require.True(t, exists)
	assert.False(t, tomlpatch.HasActiveKey(codexBlock.Lines, "statusline"))
}

// TestPromptModels_FeatureTogglesPreSelectAndRoundTrip proves the checkbox->
// disable inversion at the prompt boundary: a mixed enabled/disabled config
// pre-checks exactly the enabled features, and a no-edit re-run (the user leaves
// the pre-selection untouched) leaves every disable-sense field unchanged. It
// must fail if the inversion is wrong in either direction.
func TestPromptModels_FeatureTogglesPreSelectAndRoundTrip(t *testing.T) {
	choices := NewChoices()
	choices.EnabledAgents[AgentClaude] = true
	choices.EnabledAgents[AgentCodex] = true
	choices.EnabledAgents[AgentVSCode] = true

	// Mixed starting state: IDE reading and connectors disabled (so unchecked);
	// memory and AskUserQuestion enabled (so checked). Apps enabled (checked);
	// plugins enabled (checked); browser disabled (unchecked).
	choices.ClaudeDisableIDEReading = true
	choices.ClaudeDisableMemory = false
	choices.ClaudeDisableConnectors = true
	choices.ClaudeDisableQuestionTool = false
	choices.CodexApps = true
	choices.CodexPlugins = true
	choices.CodexDisableBrowser = true

	// Capture the labels pre-selected for each group, then echo them back
	// unchanged (a no-edit re-run).
	preSelected := map[string][]string{}
	featureOptions := map[string][]string{}
	ui := &MockUI{
		SelectFunc: func(string, []string, *string) error { return nil },
		MultiSelectFunc: func(title string, options []string, selected *[]string) error {
			if title == messages.WizardClaudeFeaturesTitle || title == messages.WizardCodexFeaturesTitle {
				captured := make([]string, len(*selected))
				copy(captured, *selected)
				preSelected[title] = captured
				featureOptions[title] = append([]string(nil), options...)
			}
			return nil // leave *selected untouched = no edits
		},
	}

	if err := promptModels(ui, choices); err != nil {
		t.Fatalf("promptModels error: %v", err)
	}

	// Pre-selection contains exactly the enabled features (inverted from the
	// disable-sense fields).
	assert.ElementsMatch(t,
		[]string{messages.WizardClaudeFeatureMemoryLabel, messages.WizardClaudeFeatureQuestionToolLabel},
		preSelected[messages.WizardClaudeFeaturesTitle],
		"only enabled Claude features should be pre-checked")
	assert.ElementsMatch(t,
		[]string{messages.WizardCodexFeatureAppsLabel, messages.WizardCodexFeaturePluginsLabel},
		preSelected[messages.WizardCodexFeaturesTitle],
		"only enabled Codex features should be pre-checked")
	assert.ElementsMatch(t, []string{
		messages.WizardCodexFeatureAppsLabel,
		messages.WizardCodexFeaturePluginsLabel,
		messages.WizardCodexFeatureBrowserLabel,
	}, featureOptions[messages.WizardCodexFeaturesTitle],
		"combined Codex CLI and VS Code selections must retain the full CLI feature prompt")

	// Round-trip: echoing the pre-selection back unchanged leaves every
	// disable-sense field at its original value.
	assert.True(t, choices.ClaudeDisableIDEReading)
	assert.False(t, choices.ClaudeDisableMemory)
	assert.True(t, choices.ClaudeDisableConnectors)
	assert.False(t, choices.ClaudeDisableQuestionTool)
	assert.True(t, choices.CodexApps)
	assert.True(t, choices.CodexPlugins)
	assert.True(t, choices.CodexDisableBrowser)

	// All toggles are marked touched after the prompt.
	assert.True(t, choices.ClaudeDisableIDEReadingTouched)
	assert.True(t, choices.ClaudeDisableMemoryTouched)
	assert.True(t, choices.ClaudeDisableConnectorsTouched)
	assert.True(t, choices.ClaudeDisableQuestionToolTouched)
	assert.True(t, choices.CodexAppsTouched)
	assert.True(t, choices.CodexPluginsTouched)
	assert.True(t, choices.CodexDisableBrowserTouched)
}

// TestPromptModels_CodexDisabledRendersNoCodexMultiSelect confirms that when
// Codex is not enabled, the Codex feature multi-select never renders and the
// Codex disable-sense fields stay untouched.
func TestPromptModels_CodexDisabledRendersNoCodexMultiSelect(t *testing.T) {
	choices := NewChoices()
	choices.EnabledAgents[AgentClaude] = true // Claude on, Codex off

	var sawCodexFeatures bool
	ui := &MockUI{
		SelectFunc:  func(string, []string, *string) error { return nil },
		ConfirmFunc: func(string, *bool) error { return nil },
		MultiSelectFunc: func(title string, _ []string, _ *[]string) error {
			if title == messages.WizardCodexFeaturesTitle {
				sawCodexFeatures = true
			}
			return nil
		},
	}

	if err := promptModels(ui, choices); err != nil {
		t.Fatalf("promptModels error: %v", err)
	}

	assert.False(t, sawCodexFeatures, "Codex feature multi-select must not render when Codex is disabled")
	assert.False(t, choices.CodexAppsTouched)
	assert.False(t, choices.CodexDisableBrowserTouched)
}

// TestPromptModels_VSCodeOnlyPromptsCodexRuntimeFeatures pins the split prompt
// gates: VS Code-only uses the shared runtime feature prompt but cannot select
// the CLI-only Codex statusline, model, or reasoning settings.
func TestPromptModels_VSCodeOnlyPromptsCodexRuntimeFeatures(t *testing.T) {
	choices := NewChoices()
	choices.EnabledAgents[AgentVSCode] = true // Codex VS Code extension only; CLI off

	var sawCodexLocalConfigDirPrompt bool
	var sawCodexModel, sawCodexReasoning, sawCodexFeatures bool
	ui := &MockUI{
		SelectFunc: func(title string, _ []string, _ *string) error {
			switch title {
			case messages.WizardCodexModelTitle:
				sawCodexModel = true
			case messages.WizardCodexReasoningEffortTitle:
				sawCodexReasoning = true
			}
			return nil
		},
		MultiSelectFunc: func(title string, options []string, _ *[]string) error {
			if title == messages.WizardCodexRuntimeFeaturesTitle {
				sawCodexFeatures = true
				assert.ElementsMatch(t, []string{
					messages.WizardCodexFeatureAppsLabel,
					messages.WizardCodexFeaturePluginsLabel,
					messages.WizardCodexFeatureBrowserLabel,
				}, options)
			}
			return nil
		},
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardCodexLocalConfigDirPrompt {
				sawCodexLocalConfigDirPrompt = true
				*value = true
			}
			return nil
		},
	}

	if err := promptModels(ui, choices); err != nil {
		t.Fatalf("promptModels error: %v", err)
	}

	assert.True(t, sawCodexLocalConfigDirPrompt, "VS Code-only repos must be offered the Codex local_config_dir confirm")
	assert.True(t, choices.CodexLocalConfigDir, "confirming the prompt must record the choice")
	assert.True(t, choices.CodexLocalConfigDirTouched, "confirming the prompt must mark the choice touched")

	assert.False(t, sawCodexModel, "Codex model prompt is CLI-gated and must not render for VS Code-only repos")
	assert.False(t, sawCodexReasoning, "Codex reasoning prompt is CLI-gated and must not render for VS Code-only repos")
	assert.True(t, sawCodexFeatures, "shared Codex runtime feature toggles must render for VS Code-only repos")
	assert.False(t, choices.AgentModels[AgentCodex].ModelTouched)
	assert.False(t, choices.AgentModels[AgentCodex].ReasoningTouched)
	assert.True(t, choices.CodexAppsTouched)
	assert.True(t, choices.CodexPluginsTouched)
	assert.True(t, choices.CodexDisableBrowserTouched)
}

func TestWizardUnifiedStatuslinePreviewAndApply(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	cfg := strings.NewReplacer(
		"[agents.grok]\nenabled = false", "[agents.grok]\nenabled = true",
		"[agents.claude]\nenabled = false", "[agents.claude]\nenabled = true\nstatusline = true",
		"[agents.codex]\nenabled = false", "[agents.codex]\nenabled = true\nstatusline = false",
	).Replace(basicAgentConfig()) + "\n[agents.muse]\nenabled = true\nstatusline = false\n"
	require.NoError(t, os.WriteFile(configPath, []byte(cfg), 0o600))
	sh := filepath.Join(root, ".agent-layer", "claude-statusline.sh")
	toml := filepath.Join(root, ".agent-layer", "codex-statusline.toml")

	prompts := 0
	var summary, preview string
	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			switch title {
			case messages.WizardStatuslinePrompt:
				prompts++
				assert.False(t, *value)
				*value = true
			case messages.WizardApplyChangesPrompt:
				require.NoFileExists(t, sh)
				require.NoFileExists(t, toml)
				*value = true
			}
			return nil
		},
		NoteFunc: func(title, body string) error {
			switch title {
			case messages.WizardSummaryTitle:
				summary = body
			case messages.WizardRewritePreviewTitle:
				preview = body
			}
			return nil
		},
	}
	runSync := func(context.Context, string) (*alsync.Result, error) {
		require.FileExists(t, sh)
		require.NoFileExists(t, toml)
		return &alsync.Result{}, nil
	}
	require.NoError(t, Run(root, ui, runSync, ""))
	assert.Equal(t, 1, prompts)
	assert.Contains(t, summary, "Custom status bars: enabled")
	assert.Contains(t, summary, "[agents.codex] statusline = false takes precedence")
	assert.Contains(t, summary, "[agents.muse] statusline = false takes precedence")
	assert.NotContains(t, summary, "[agents.claude]")
	assert.Contains(t, preview, "[statusline]")
	assert.Contains(t, preview, "+enabled = true")
	assert.Contains(t, preview, "+ .agent-layer/claude-statusline.sh")
	assert.NotContains(t, preview, "+ .agent-layer/codex-statusline.toml")
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	parsed, err := config.ParseConfig(data, configPath)
	require.NoError(t, err)
	assert.True(t, parsed.StatuslineEnabled(parsed.Agents.Grok.Statusline))
	require.NotNil(t, parsed.Agents.Claude.Statusline)
	assert.True(t, *parsed.Agents.Claude.Statusline)
	require.NotNil(t, parsed.Agents.Codex.Statusline)
	assert.False(t, parsed.StatuslineEnabled(parsed.Agents.Codex.Statusline))
	assert.False(t, parsed.StatuslineEnabled(parsed.Agents.Muse.Statusline))
}

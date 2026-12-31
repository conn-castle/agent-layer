package wizard

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	initialConfig := strings.Replace(basicAgentConfig(), "[agents.antigravity]", "[agents.antigravity]\nmodel = \"private-alias\"", 1)
	root := setupRunRepo(t, initialConfig, "")

	t.Setenv("AL_NO_NETWORK", "")
	r := newRunner()
	r.discoverModels = func(agent string, req agentoptions.DiscoveryRequest) ([]string, error) {
		if agent == AgentCopilotCLI {
			return nil, errors.New("missing CLI")
		}
		assert.Equal(t, AgentAntigravity, agent)
		assert.True(t, req.ConfigValues)
		assert.NotNil(t, req.Cleanup)
		return []string{"First Model", "Second Model"}, nil
	}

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
		MultiSelectFunc: selectByTitle(map[string][]string{
			messages.WizardEnableAgentsTitle:            {AgentAntigravity, AgentCopilotCLI},
			messages.WizardEnableDefaultMCPServersTitle: {},
		}),
	}

	syncCalled := false
	mockSync := func(_ context.Context, r string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}

	err := r.runWithWriter(context.Background(), root, ui, mockSync, "", io.Discard, false)
	require.NoError(t, err)
	assert.True(t, syncCalled)

	// Reparse the produced config and assert the enablement is attached to
	// the antigravity block (F-C-17). The previous substring assertion would
	// have passed even if `enabled = true` appeared in another block, since
	// proximity to `[agents.antigravity]` was not verified.
	data := readRepoFile(t, root, "config.toml")
	assert.Contains(t, data, `mode = "all"`)
	parsed, err := config.ParseConfig([]byte(data), "config.toml")
	require.NoError(t, err)
	require.NotNil(t, parsed.Agents.Antigravity.Enabled, "antigravity enabled must be set")
	assert.True(t, *parsed.Agents.Antigravity.Enabled, "antigravity must be enabled")
	assert.Equal(t, "Second Model", parsed.Agents.Antigravity.Model)
	assert.Contains(t, failureNote, "missing CLI")
	assert.Nil(t, parsed.UserConfig.Enabled)
}

func TestRun_SlimSeedDoesNotPromptToRestoreMissingCatalogDefaults(t *testing.T) {
	root := setupRunRepo(t, basicAgentConfig()+"[mcp]\n", "")
	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			require.NotContains(t, title, "Default MCP server entries are missing")
			return acceptOnly(messages.WizardApplyChangesPrompt)(title, value)
		},
	}

	require.NoError(t, Run(root, ui, syncOK, ""))
	assert.NotContains(t, readRepoFile(t, root, "config.toml"), "[[mcp.servers]]")
}

func TestRun_CLISkillCatalogSelectionCopiesAndRemovesSkill(t *testing.T) {
	root := setupRunRepo(t, basicAgentConfig()+"[mcp]\n", "")
	runWithCLISkills := func(selectedSkills []string) {
		ui := &MockUI{
			MultiSelectFunc: selectByTitle(map[string][]string{
				messages.WizardEnableAgentsTitle:            {},
				messages.WizardEnableCLISkillsTitle:         selectedSkills,
				messages.WizardEnableDefaultMCPServersTitle: {},
			}),
			ConfirmFunc: acceptOnly(messages.WizardApplyChangesPrompt),
		}
		require.NoError(t, Run(root, ui, syncOK, ""))
	}

	skillPath := filepath.Join(root, ".agent-layer", "skills", "benchmark", "SKILL.md")
	runWithCLISkills([]string{"Agent Layer benchmark"})
	info, err := os.Stat(skillPath)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(0))

	runWithCLISkills([]string{})
	_, err = os.Stat(skillPath)
	assert.True(t, os.IsNotExist(err), "deselecting the catalog skill removes the installed directory")
}

func TestRun_ApplyCancel(t *testing.T) {
	root := setupRunRepo(t, basicAgentConfig(), "")
	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			if title == messages.WizardApplyChangesPrompt {
				*value = false
			}
			return nil
		},
	}

	syncCalled := false
	mockSync := func(context.Context, string) (*alsync.Result, error) {
		syncCalled = true
		return &alsync.Result{}, nil
	}

	require.NoError(t, Run(root, ui, mockSync, ""))
	assert.False(t, syncCalled)
}

func TestRun_SyncError(t *testing.T) {
	root := setupRunRepo(t, basicAgentConfig(), "")
	mockSync := func(context.Context, string) (*alsync.Result, error) {
		return nil, errors.New("sync failed")
	}

	err := Run(root, &MockUI{ConfirmFunc: acceptAll}, mockSync, "")
	require.ErrorContains(t, err, "sync failed")
}

func TestRun_AddMissingDefaultViaMultiSelect(t *testing.T) {
	// context7 exists but is disabled; the other defaults (including fetch) are
	// absent. The wizard no longer shows a blocking "restore missing defaults?"
	// prompt — missing defaults are simply unselected options the user can opt into.
	root := setupRunRepo(t, approveAllConfig()+`
[[mcp.servers]]
id = "context7"
enabled = false
transport = "stdio"
command = "npx"
`, "")

	restorePromptShown := false
	ui := &MockUI{
		ConfirmFunc: func(title string, value *bool) error {
			if strings.Contains(title, "missing from config.toml") {
				restorePromptShown = true
			}
			*value = true
			return nil
		},
		// Select the absent default "fetch" (added from catalog) and leave
		// context7 unselected (kept, disabled in place — never deleted).
		MultiSelectFunc: selectByTitle(map[string][]string{messages.WizardEnableDefaultMCPServersTitle: {"fetch"}}),
	}

	require.NoError(t, Run(root, ui, syncOK, ""))
	assert.False(t, restorePromptShown, "wizard must not show a blocking restore-missing-defaults prompt")

	data := readRepoFile(t, root, "config.toml")
	// Selected missing default is added from the catalog and enabled.
	assert.True(t, mcpServerEnabled(t, data, "fetch"))
	// Existing unselected default is kept (not deleted) and disabled in place.
	assert.False(t, mcpServerEnabled(t, data, "context7"))
}

// approveAllConfig is basicAgentConfig with the "all" approval mode.
func approveAllConfig() string {
	return strings.Replace(basicAgentConfig(), `mode = "none"`, `mode = "all"`, 1)
}

// localConfigDirConfig enables agent and adds a commented local_config_dir to
// the table of owner, the agent whose settings hold it.
func localConfigDirConfig(agent string, owner string) string {
	ownerTable := "[agents." + owner + "]\nenabled = false\n"
	agentTable := "[agents." + agent + "]\nenabled = "
	content := strings.Replace(approveAllConfig(), ownerTable, ownerTable+"# local_config_dir = false\n", 1)
	return strings.Replace(content, agentTable+"false", agentTable+"true", 1)
}

func selectApprovalAll(t *testing.T) func(string, []string, *string) error {
	return func(title string, _ []string, current *string) error {
		if title == messages.WizardApprovalModeTitle {
			label, ok := approvalModeLabelForValue(config.ApprovalModeAll)
			require.True(t, ok)
			*current = label
		}
		return nil
	}
}

func TestRun_LocalConfigDir(t *testing.T) {
	for _, tc := range []struct{ agent, owner, prompt string }{
		{AgentClaude, AgentClaude, messages.WizardClaudeLocalConfigDirPrompt},
		{AgentClaudeVSCode, AgentClaude, messages.WizardClaudeLocalConfigDirPrompt},
		{AgentCodex, AgentCodex, messages.WizardCodexLocalConfigDirPrompt},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			root := setupRunRepo(t, localConfigDirConfig(tc.agent, tc.owner), "")
			ui := &MockUI{
				SelectFunc: selectApprovalAll(t),
				MultiSelectFunc: selectByTitle(map[string][]string{
					messages.WizardEnableAgentsTitle:            {tc.agent},
					messages.WizardEnableDefaultMCPServersTitle: {},
				}),
				ConfirmFunc: acceptOnly(tc.prompt, messages.WizardApplyChangesPrompt),
			}

			require.NoError(t, Run(root, ui, syncOK, ""))
			assert.Contains(t, readRepoFile(t, root, "config.toml"), "local_config_dir = true")
		})
	}
}

// TestRun_CodexVSCodeOnlyConfiguresSharedRuntimeFeatures drives the full wizard
// with only the Codex VS Code extension (agents.vscode) enabled. The extension
// must configure its shared CODEX_HOME and runtime feature settings through
// agents.codex, without surfacing the CLI-only terminal statusline.
func TestRun_CodexVSCodeOnlyConfiguresSharedRuntimeFeatures(t *testing.T) {
	root := setupRunRepo(t, localConfigDirConfig(AgentVSCode, AgentCodex), "")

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
		SelectFunc: selectApprovalAll(t),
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

	require.NoError(t, Run(root, ui, syncOK, ""))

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

	data := readRepoFile(t, root, "config.toml")
	assert.Contains(t, data, "local_config_dir = true")
	assert.Contains(t, data, "apps = true")
	assert.Contains(t, data, "plugins = false")
	assert.Contains(t, data, "browser_use = false")
	assert.False(t, tomlpatch.HasActiveKey(sectionLines(t, data, codexSection), "statusline"))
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

	require.NoError(t, promptModels(ui, choices))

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
		MultiSelectFunc: func(title string, _ []string, _ *[]string) error {
			if title == messages.WizardCodexFeaturesTitle {
				sawCodexFeatures = true
			}
			return nil
		},
	}

	require.NoError(t, promptModels(ui, choices))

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

	require.NoError(t, promptModels(ui, choices))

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
	cfg := strings.NewReplacer(
		"[agents.grok]\nenabled = false", "[agents.grok]\nenabled = true",
		"[agents.claude]\nenabled = false", "[agents.claude]\nenabled = true\nstatusline = true",
		"[agents.codex]\nenabled = false", "[agents.codex]\nenabled = true\nstatusline = false",
	).Replace(basicAgentConfig()) + "\n[agents.muse]\nenabled = true\nstatusline = false\n"
	root := setupRunRepo(t, cfg, "")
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
	parsed, err := config.ParseConfig([]byte(readRepoFile(t, root, "config.toml")), "config.toml")
	require.NoError(t, err)
	assert.True(t, parsed.StatuslineEnabled(parsed.Agents.Grok.Statusline))
	require.NotNil(t, parsed.Agents.Claude.Statusline)
	assert.True(t, *parsed.Agents.Claude.Statusline)
	require.NotNil(t, parsed.Agents.Codex.Statusline)
	assert.False(t, parsed.StatuslineEnabled(parsed.Agents.Codex.Statusline))
	assert.False(t, parsed.StatuslineEnabled(parsed.Agents.Muse.Statusline))
}

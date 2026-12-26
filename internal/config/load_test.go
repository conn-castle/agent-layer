package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestLoadProjectConfig(t *testing.T) {
	root := t.TempDir()
	paths := DefaultPaths(root)

	if err := os.MkdirAll(paths.InstructionsDir, 0o700); err != nil {
		t.Fatalf("mkdir instructions: %v", err)
	}
	if err := os.MkdirAll(paths.SkillsDir, 0o700); err != nil {
		t.Fatalf("mkdir skills: %v", err)
	}

	config := `
[[instructions.local]]
selectors = ["00_rules.md"]
order = 0

[approvals]
mode = "all"

[agents.antigravity]
enabled = true

[agents.claude]
enabled = true

[agents.claude_vscode]
enabled = true

[agents.codex]
enabled = true

[agents.vscode]
enabled = true

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false
`
	if err := os.WriteFile(paths.ConfigPath, []byte(config), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(paths.EnvPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.InstructionsDir, "00_rules.md"), []byte("base"), 0o600); err != nil {
		t.Fatalf("write instructions: %v", err)
	}
	cmdContent := `---
name: hello
description: test command
---

Do it.`
	helloDir := filepath.Join(paths.SkillsDir, "hello")
	if err := os.MkdirAll(helloDir, 0o700); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(helloDir, "SKILL.md"), []byte(cmdContent), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}
	if err := os.WriteFile(paths.CommandsAllow, []byte("git status"), 0o600); err != nil {
		t.Fatalf("write commands allow: %v", err)
	}

	project, err := LoadProjectConfig(root)
	if err != nil {
		t.Fatalf("LoadProjectConfig error: %v", err)
	}
	if project.Root != root {
		t.Fatalf("expected root %s, got %s", root, project.Root)
	}
	if len(project.Instructions) != 1 {
		t.Fatalf("expected 1 instruction, got %d", len(project.Instructions))
	}
	if len(project.Skills) != 1 {
		t.Fatalf("expected 1 skill, got %d", len(project.Skills))
	}
	if len(project.CommandsAllow) != 1 || project.CommandsAllow[0] != "git status" {
		t.Fatalf("unexpected commands allow: %v", project.CommandsAllow)
	}
	if project.Config.Agents.Muse.Enabled != nil {
		t.Fatal("config without [agents.muse] must load with Muse disabled")
	}
}

func TestLoadProjectConfigMissingConfig(t *testing.T) {
	_, err := LoadProjectConfig(t.TempDir())
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "missing config file") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadProjectConfigMissingEnv(t *testing.T) {
	root := t.TempDir()
	paths := DefaultPaths(root)

	if err := os.MkdirAll(paths.InstructionsDir, 0o700); err != nil {
		t.Fatalf("mkdir instructions: %v", err)
	}
	if err := os.MkdirAll(paths.SkillsDir, 0o700); err != nil {
		t.Fatalf("mkdir skills: %v", err)
	}
	config := `
[[instructions.local]]
selectors = ["00_rules.md"]
order = 0

[approvals]
mode = "all"

[agents.antigravity]
enabled = true

[agents.claude]
enabled = true

[agents.claude_vscode]
enabled = true

[agents.codex]
enabled = true

[agents.vscode]
enabled = true

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false
`
	if err := os.WriteFile(paths.ConfigPath, []byte(config), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.InstructionsDir, "00_rules.md"), []byte("base"), 0o600); err != nil {
		t.Fatalf("write instructions: %v", err)
	}
	cmdContent := `---
name: hello
description: test command
---

Do it.`
	helloDir := filepath.Join(paths.SkillsDir, "hello")
	if err := os.MkdirAll(helloDir, 0o700); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(helloDir, "SKILL.md"), []byte(cmdContent), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}
	if err := os.WriteFile(paths.CommandsAllow, []byte("git status"), 0o600); err != nil {
		t.Fatalf("write commands allow: %v", err)
	}

	project, err := LoadProjectConfig(root)
	if err != nil {
		t.Fatalf("LoadProjectConfig error: %v", err)
	}
	if len(project.Env) != 1 || project.Env[BuiltinRepoRootEnvVar] != root {
		t.Fatalf("expected only built-in env, got %#v", project.Env)
	}
}

func TestLoadProjectConfigMissingInstructions(t *testing.T) {
	root := t.TempDir()
	paths := DefaultPaths(root)

	if err := os.MkdirAll(paths.SkillsDir, 0o700); err != nil {
		t.Fatalf("mkdir skills: %v", err)
	}
	config := `
[[instructions.local]]
selectors = ["00_rules.md"]
order = 0

[approvals]
mode = "all"

[agents.antigravity]
enabled = true

[agents.claude]
enabled = true

[agents.claude_vscode]
enabled = true

[agents.codex]
enabled = true

[agents.vscode]
enabled = true

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false
`
	if err := os.WriteFile(paths.ConfigPath, []byte(config), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(paths.EnvPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	cmdContent := `---
name: hello
description: test command
---

Do it.`
	if err := os.WriteFile(filepath.Join(paths.SkillsDir, "hello.md"), []byte(cmdContent), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}
	if err := os.WriteFile(paths.CommandsAllow, []byte("git status"), 0o600); err != nil {
		t.Fatalf("write commands allow: %v", err)
	}

	_, err := LoadProjectConfig(root)
	if err == nil || !strings.Contains(err.Error(), "missing instructions file") {
		t.Fatalf("expected missing instructions error, got %v", err)
	}
}

func TestLoadProjectConfigMissingSkills(t *testing.T) {
	root := t.TempDir()
	paths := DefaultPaths(root)

	if err := os.MkdirAll(paths.InstructionsDir, 0o700); err != nil {
		t.Fatalf("mkdir instructions: %v", err)
	}
	config := `
[[instructions.local]]
selectors = ["00_rules.md"]
order = 0

[approvals]
mode = "all"

[agents.antigravity]
enabled = true

[agents.claude]
enabled = true

[agents.claude_vscode]
enabled = true

[agents.codex]
enabled = true

[agents.vscode]
enabled = true

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false
`
	if err := os.WriteFile(paths.ConfigPath, []byte(config), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(paths.EnvPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.InstructionsDir, "00_rules.md"), []byte("base"), 0o600); err != nil {
		t.Fatalf("write instructions: %v", err)
	}
	if err := os.WriteFile(paths.CommandsAllow, []byte("git status"), 0o600); err != nil {
		t.Fatalf("write commands allow: %v", err)
	}

	_, err := LoadProjectConfig(root)
	if err == nil || !strings.Contains(err.Error(), "missing skills directory") {
		t.Fatalf("expected missing skills error, got %v", err)
	}
}

func TestLoadProjectConfigMissingCommandsAllow(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		required bool
	}{
		{mode: ApprovalModeAll, required: true},
		{mode: ApprovalModeCommands, required: true},
		{mode: ApprovalModeMCP},
		{mode: ApprovalModeNone},
		{mode: ApprovalModeYOLO},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			root := t.TempDir()
			paths := DefaultPaths(root)
			require.NoError(t, os.MkdirAll(paths.InstructionsDir, 0o700))
			require.NoError(t, os.MkdirAll(paths.SkillsDir, 0o700))
			config, err := templates.Read("config.toml")
			require.NoError(t, err)
			configText := strings.Replace(string(config), `mode = "all"`, `mode = "`+tc.mode+`"`, 1)
			require.NoError(t, os.WriteFile(paths.ConfigPath, []byte(configText), 0o600))

			project, err := LoadProjectConfig(root)
			if tc.required {
				require.ErrorIs(t, err, os.ErrNotExist)
				require.ErrorContains(t, err, "missing commands allowlist")
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.mode, project.Config.Approvals.Mode)
				require.Empty(t, project.CommandsAllow)
			}
		})
	}
}

func TestLoadTemplateConfig(t *testing.T) {
	cfg, err := LoadTemplateConfig()
	if err != nil {
		t.Fatalf("LoadTemplateConfig error: %v", err)
	}
	if cfg == nil {
		t.Fatalf("expected config, got nil")
	}
	// The slim install seed deliberately ships no [[mcp.servers]] entries — those
	// live in the wizard-only mcp-catalog.toml. Verify the seed parses cleanly and
	// retains other top-level sections.
	if len(cfg.MCP.Servers) != 0 {
		t.Fatalf("expected slim seed to ship zero MCP servers, got %d", len(cfg.MCP.Servers))
	}
	if cfg.Approvals.Mode == "" {
		t.Fatalf("expected approvals.mode to be present in template config")
	}
	if cfg.Notifications.Chime == nil || *cfg.Notifications.Chime {
		t.Fatalf("expected template notifications.chime=false, got %#v", cfg.Notifications.Chime)
	}
	// AskUserQuestion is allowed by default now: the shipped template sets no
	// disable_question_tool flag and carries no permissions.deny. The opt-in
	// `al wizard` toggle sets disable_question_tool = true, after which sync
	// injects the deny plus a PreToolUse hook.
	if cfg.Agents.Claude.DisableQuestionTool != nil {
		t.Fatalf("expected template to leave disable_question_tool unset, got %v", *cfg.Agents.Claude.DisableQuestionTool)
	}
	if permissions, ok := cfg.Agents.Claude.AgentSpecific["permissions"].(map[string]any); ok {
		if stringSliceValueContains(permissions["deny"], "AskUserQuestion") {
			t.Fatalf("expected template not to deny AskUserQuestion by default, got %v", permissions["deny"])
		}
	}
	// A default PreToolUse matcher would also block the tool, so assert the
	// template ships none (the deny check alone would miss a hook-only block).
	if hooks, ok := cfg.Agents.Claude.AgentSpecific["hooks"].(map[string]any); ok {
		if pre, ok := hooks["PreToolUse"].([]any); ok {
			for _, entry := range pre {
				if m, ok := entry.(map[string]any); ok && m["matcher"] == "AskUserQuestion" {
					t.Fatalf("expected template not to block AskUserQuestion via PreToolUse hook")
				}
			}
		}
	}
}

func stringSliceValueContains(value any, want string) bool {
	switch values := value.(type) {
	case []string:
		return slices.Contains(values, want)
	case []any:
		return slices.Contains(values, any(want))
	}
	return false
}

func TestParseConfigLenient_ValidTOMLMissingRequiredFields(t *testing.T) {
	// A pre-v0.8.1 config missing [agents.claude_vscode] should succeed
	// with lenient parsing even though strict ParseConfig would reject it.
	toml := `
[approvals]
mode = "all"

[agents.antigravity]
enabled = true

[agents.claude]
enabled = true

[agents.codex]
enabled = true

[agents.vscode]
enabled = true

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false
`
	cfg, err := ParseConfigLenient([]byte(toml), "test")
	if err != nil {
		t.Fatalf("expected lenient parse to succeed, got: %v", err)
	}
	if cfg.Agents.ClaudeVSCode.Enabled != nil {
		t.Fatal("expected claude_vscode.enabled to be nil (missing from config)")
	}
	// Strict parse should fail on the same input.
	_, strictErr := ParseConfig([]byte(toml), "test")
	if strictErr == nil {
		t.Fatal("expected strict ParseConfig to fail for missing claude_vscode.enabled")
	}
}

func TestParseConfigLenient_InvalidTOMLSyntax(t *testing.T) {
	_, err := ParseConfigLenient([]byte("invalid toml [[["), "test")
	if err == nil {
		t.Fatal("expected error for invalid TOML syntax")
	}
	if !strings.Contains(err.Error(), "invalid config") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigLenient(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")

	// Write a config missing required fields.
	toml := `
[approvals]
mode = "all"

[agents.antigravity]
enabled = true
`
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := LoadConfigLenient(path)
	if err != nil {
		t.Fatalf("expected lenient load to succeed, got: %v", err)
	}
	if cfg.Approvals.Mode != ApprovalModeAll {
		t.Fatalf("expected approvals.mode = %s, got %q", ApprovalModeAll, cfg.Approvals.Mode)
	}
}

func TestLoadConfigLenient_MissingFile(t *testing.T) {
	_, err := LoadConfigLenient("/nonexistent/config.toml")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !strings.Contains(err.Error(), "missing config file") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseConfig_ValidationErrorIncludesGuidance(t *testing.T) {
	// A config missing required fields should produce an error with guidance text.
	toml := `
[approvals]
mode = "all"
`
	_, err := ParseConfig([]byte(toml), "test")
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "al wizard") || !strings.Contains(err.Error(), "al doctor") {
		t.Fatalf("expected error to contain guidance about wizard/doctor, got: %v", err)
	}
	if !errors.Is(err, ErrConfigValidation) {
		t.Fatalf("expected error to wrap ErrConfigValidation, got: %v", err)
	}
}

func TestParseConfigRejectsMuseSharedServerExcludedFromVSCode(t *testing.T) {
	data := `
[approvals]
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
enabled = true
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
[agents.muse]
enabled = true

[[mcp.servers]]
id = "private-server"
enabled = true
clients = ["muse"]
transport = "http"
url = "https://example.com"
headers = { Authorization = "secret-value" }
`

	_, err := ParseConfig([]byte(data), "test config.toml")
	if err == nil {
		t.Fatal("expected shared MCP validation error")
	}
	if !errors.Is(err, ErrConfigValidation) {
		t.Fatalf("shared MCP error should match ErrConfigValidation, got: %v", err)
	}
	if !strings.Contains(err.Error(), "private-server") || !strings.Contains(err.Error(), "VS Code imports root .mcp.json") {
		t.Fatalf("shared MCP error is not actionable: %v", err)
	}
	if strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("shared MCP error disclosed a secret: %v", err)
	}
}

func TestParseConfig_RejectsUnknownKeys(t *testing.T) {
	// agents.claude_vscode uses EnableOnlyConfig (no Model field),
	// so "model" is an unknown key that strict decode must reject.
	data := `
[approvals]
mode = "all"
[agents.antigravity]
enabled = true
[agents.claude]
enabled = true
[agents.claude_vscode]
enabled = true
model = "some-model"
[agents.codex]
enabled = true
[agents.vscode]
enabled = true
[agents.copilot_cli]
enabled = true
[agents.grok]
enabled = true
`
	_, err := ParseConfig([]byte(data), "test")
	if err == nil {
		t.Fatal("expected error for unknown key agents.claude_vscode.model")
	}
	if !strings.Contains(err.Error(), "unrecognized") {
		t.Fatalf("expected unrecognized key error, got: %v", err)
	}
	// Must be a validation error so wizard/doctor lenient fallback triggers.
	if !errors.Is(err, ErrConfigValidation) {
		t.Fatalf("unrecognized key error should match ErrConfigValidation, got: %v", err)
	}
	// Must include repair guidance.
	if !strings.Contains(err.Error(), "al wizard") || !strings.Contains(err.Error(), "al doctor") {
		t.Fatalf("expected error to contain guidance about wizard/doctor, got: %v", err)
	}
}

func TestParseConfig_LegacyGeminiPointsToUpgrade(t *testing.T) {
	data := `
[approvals]
mode = "all"
[agents.gemini]
enabled = true
[agents.claude]
enabled = true
[agents.claude_vscode]
enabled = true
[agents.codex]
enabled = true
[agents.vscode]
enabled = true
[agents.copilot_cli]
enabled = true
[agents.grok]
enabled = true
`
	_, err := ParseConfig([]byte(data), "test")
	if err == nil {
		t.Fatal("expected error for legacy agents.gemini")
	}
	// Assert the legacy-Gemini specific marker, not just "al upgrade" guidance
	// (the generic ConfigValidationGuidance message also contains "al wizard"
	// and could mention agents.antigravity via suggestRename, masking a
	// regression that removes the legacy-Gemini detection path).
	if !strings.Contains(err.Error(), "agents.gemini is no longer converted") {
		t.Fatalf("expected legacy-Gemini specific marker in error, got: %v", err)
	}
	if !errors.Is(err, ErrConfigValidation) {
		t.Fatalf("legacy Gemini error should match ErrConfigValidation, got: %v", err)
	}
	// Must also match ErrConfigNeedsUpgrade so repair tools (the wizard) redirect
	// to `al upgrade` instead of attempting an in-place fix that dead-ends at sync.
	if !errors.Is(err, ErrConfigNeedsUpgrade) {
		t.Fatalf("legacy Gemini error should match ErrConfigNeedsUpgrade, got: %v", err)
	}
}

func TestParseConfig_AntigravityAgentSpecificModelPointsToUpgrade(t *testing.T) {
	data := `
[approvals]
mode = "all"
[agents.antigravity]
enabled = true
[agents.antigravity.agent_specific]
model = "Gemini 3.5 Flash (High)"
[agents.claude]
enabled = true
[agents.claude_vscode]
enabled = true
[agents.codex]
enabled = true
[agents.vscode]
enabled = true
[agents.copilot_cli]
enabled = true
[agents.grok]
enabled = true
`
	for _, scenario := range []struct {
		name string
		data string
	}{
		{"all enabled fields present", data},
		{"antigravity enabled omitted", strings.Replace(data, "[agents.antigravity]\nenabled = true", "[agents.antigravity]", 1)},
		{"all enabled fields omitted", strings.ReplaceAll(data, "enabled = true", "")},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(scenario.data), "test")
			if err == nil {
				t.Fatal("expected error for legacy agents.antigravity.agent_specific.model")
			}
			if !strings.Contains(err.Error(), "agents.antigravity.agent_specific.model is not supported") {
				t.Fatalf("expected Antigravity agent_specific model marker in error, got: %v", err)
			}
			if !errors.Is(err, ErrConfigValidation) {
				t.Fatalf("legacy Antigravity model error should match ErrConfigValidation, got: %v", err)
			}
			if !errors.Is(err, ErrConfigNeedsUpgrade) {
				t.Fatalf("legacy Antigravity model error should match ErrConfigNeedsUpgrade, got: %v", err)
			}
			if strings.Contains(err.Error(), messages.ConfigValidationGuidance) {
				t.Fatalf("legacy Antigravity model error should not route to wizard guidance, got: %v", err)
			}
		})
	}
}

func TestParseConfig_LegacyDispatchDefaultsPointToUpgrade(t *testing.T) {
	data := []byte(`
[approvals]
mode = "all"
[agents.antigravity]
enabled = true
[agents.antigravity.dispatch]
default_agent = "codex"
[agents.claude]
enabled = true
[agents.claude.dispatch]
default_agent = "codex"
[agents.claude_vscode]
enabled = true
[agents.codex]
enabled = true
[agents.codex.dispatch]
default_agent = "claude"
[agents.vscode]
enabled = true
[agents.copilot_cli]
enabled = true
[agents.grok]
enabled = true
`)
	_, err := ParseConfig(data, "test")
	if err == nil {
		t.Fatal("expected error for legacy dispatch defaults")
	}
	if !strings.Contains(err.Error(), "dispatch.default_agent is no longer supported") {
		t.Fatalf("expected legacy dispatch marker in error, got: %v", err)
	}
	if !errors.Is(err, ErrConfigValidation) || !errors.Is(err, ErrConfigNeedsUpgrade) {
		t.Fatalf("legacy dispatch error must require upgrade, got: %v", err)
	}
	if strings.Contains(err.Error(), messages.ConfigValidationGuidance) {
		t.Fatalf("legacy dispatch error should not route to wizard guidance, got: %v", err)
	}
}

func TestHasLegacyDispatchConfig(t *testing.T) {
	data := []byte(`
[agents.codex]
enabled = true
[agents.codex.dispatch]
default_agent = "claude"
`)
	if !HasLegacyDispatchConfig(data) {
		t.Fatal("expected retired dispatch table to be detected")
	}
	if HasLegacyDispatchConfig([]byte("# [agents.codex.dispatch]\n[agents.codex]\nenabled = true\n")) {
		t.Fatal("commented dispatch table must not be detected")
	}
}

func TestHasLegacyGeminiConfig_TabIndentedHeader(t *testing.T) {
	// Tab-indented TOML headers are valid; the previous space-strip helper
	// missed them and skipped the legacy-Gemini diagnostic. The map-based
	// helper relies on the TOML parser, which handles tabs natively.
	data := []byte("\t[agents.gemini]\n\tenabled = true\n")
	if !HasLegacyGeminiConfig(data) {
		t.Fatal("expected HasLegacyGeminiConfig to detect tab-indented [agents.gemini]")
	}
}

func TestHasLegacyGeminiConfig_CommentLineDoesNotFalsePositive(t *testing.T) {
	// A comment line mentioning [agents.gemini] is not a real table — the
	// substring-based helper used to false-positive here.
	data := []byte("# legacy: [agents.gemini] removed in 0.10.2\n[agents.antigravity]\nenabled = true\n")
	if HasLegacyGeminiConfig(data) {
		t.Fatal("expected comment mentioning [agents.gemini] to not be detected as a real table")
	}
}

func TestIsRetiredConfigKeyPath(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"agents.gemini", true},
		{"agents.gemini.enabled", true},
		{`agents.gemini["legacy-key"]`, true},
		{"agents.claude-vscode", true},
		{`agents["claude-vscode"]`, true},
		{`agents["claude-vscode"].enabled`, true},
		{"agents.antigravity.dispatch", true},
		{"agents.claude.dispatch.default_agent", true},
		{"agents.codex.dispatch", true},
		{"agents.gemini_extra", false},
		{"agents.antigravity", false},
		{"agents.vscode.model", false},
	} {
		if got := IsRetiredConfigKeyPath(tc.path); got != tc.want {
			t.Fatalf("IsRetiredConfigKeyPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestParseConfig_AllowsCustomAgentConfig(t *testing.T) {
	data := `
[approvals]
mode = "all"
[agents.antigravity]
enabled = true
[agents.antigravity.agent_specific]
permissions.deny = ["command(rm:*)"]
[agents.antigravity.agent_specific.features]
example_feature = true
[agents.claude]
enabled = true
[agents.claude.agent_specific]
features.example_feature = true
[agents.claude_vscode]
enabled = true
[agents.codex]
enabled = true
[agents.codex.agent_specific]
features.prevent_idle_sleep = true
[agents.vscode]
enabled = true
[agents.copilot_cli]
enabled = true
[agents.grok]
enabled = true
	`
	cfg, err := ParseConfig([]byte(data), "test")
	if err != nil {
		t.Fatalf("expected agent-specific config to parse, got: %v", err)
	}
	features, ok := cfg.Agents.Antigravity.AgentSpecific["features"].(map[string]any)
	if !ok {
		t.Fatalf("expected antigravity agent-specific features map, got %#v", cfg.Agents.Antigravity.AgentSpecific["features"])
	}
	if value, ok := features["example_feature"].(bool); !ok || !value {
		t.Fatalf("expected antigravity features.example_feature=true, got %#v", features["example_feature"])
	}
	permissions, ok := cfg.Agents.Antigravity.AgentSpecific["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("expected antigravity agent-specific permissions map, got %#v", cfg.Agents.Antigravity.AgentSpecific["permissions"])
	}
	if !stringSliceValueContains(permissions["deny"], "command(rm:*)") {
		t.Fatalf("expected antigravity permissions.deny to include command(rm:*), got %#v", permissions["deny"])
	}
}

func TestParseConfig_TOMLSyntaxErrorIsNotValidationError(t *testing.T) {
	_, err := ParseConfig([]byte(`{{{`), "test")
	if err == nil {
		t.Fatal("expected TOML syntax error")
	}
	if errors.Is(err, ErrConfigValidation) {
		t.Fatalf("TOML syntax error should not match ErrConfigValidation, got: %v", err)
	}
}

func TestUserConfigDirAndParsing(t *testing.T) {
	for _, tc := range []struct {
		name, xdg, home, want string
		homeErr               error
	}{
		{"default ~/.config/agent-layer", "", "/home/alice", filepath.Join("/home/alice", ".config", "agent-layer"), nil},
		{"absolute XDG_CONFIG_HOME", "/custom/xdg", "/home/alice", filepath.Join("/custom/xdg", "agent-layer"), nil},
		{"relative XDG ignored", "relative/config", "/home/alice", filepath.Join("/home/alice", ".config", "agent-layer"), nil},
		{"dot-relative XDG ignored", "./cfg", "/home/alice", filepath.Join("/home/alice", ".config", "agent-layer"), nil},
		{"missing home errors", "", "", "", errors.New("no home")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := UserConfigDirFromEnv(
				func(k string) string {
					if k == EnvXDGConfigHome {
						return tc.xdg
					}
					return ""
				},
				func() (string, error) { return tc.home, tc.homeErr },
			)
			if tc.homeErr != nil {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("UserConfigDirFromEnv() = (%q, %v), want (%q, nil)", got, err, tc.want)
			}
		})
	}

	for _, tc := range []struct{ name, toml, wantErr string }{
		{"valid instructions and skills", "[[instructions.local]]\nselectors = [\"personal.md\"]\norder = 0\n[[skills.imports]]\nrepository = \"https://example.test/skills.git\"\nselectors = [\"skills/playwright\"]\n", ""},
		{"mcp", "[mcp]\n", "[mcp]"},
		{"agents", "[agents.claude]\nenabled = true\n", "[agents]"},
		{"approvals", "[approvals]\nmode = \"all\"\n", "[approvals]"},
		{"dispatch", "[dispatch]\nmax_depth = 2\n", "[dispatch]"},
		{"warnings", "[warnings]\nnoise_mode = \"quiet\"\n", "[warnings]"},
		{"statusline", "[statusline]\nenabled = true\n", "[statusline]"},
		{"notifications", "[notifications]\nchime = true\n", "[notifications]"},
		{"hooks", "[hooks]\nenabled = true\n", "[hooks]"},
		{"user_config", "[user_config]\nenabled = false\n", "[user_config]"},
		{"unknown key", "[skills]\nextra = true\n", "unrecognized keys"},
	} {
		t.Run("parse/"+tc.name, func(t *testing.T) {
			_, err := ParseUserConfig([]byte(tc.toml), "user-config.toml")
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrConfigValidation) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ParseUserConfig err = %v, want ErrConfigValidation containing %q", err, tc.wantErr)
			}
		})
	}

	userDir := filepath.Join(t.TempDir(), "agent-layer")
	if exists, err := UserConfigExists(userDir); err != nil || exists {
		t.Fatalf("missing user config = (%v, %v)", exists, err)
	}
	if err := InitUserConfig(userDir); err != nil {
		t.Fatalf("InitUserConfig: %v", err)
	}
	if err := InitUserConfig(userDir); err == nil || !strings.Contains(err.Error(), "already initialized") {
		t.Fatalf("second InitUserConfig = %v", err)
	}
	if loaded, err := LoadUserConfig(userDir); err != nil || len(loaded.Instructions) != 0 || len(loaded.Skills) != 0 {
		t.Fatalf("LoadUserConfig = (%+v, %v)", loaded, err)
	}

	// Symlinked User Config directory works; trailing slashes and broken symlinks are handled accurately.
	linkDir := filepath.Join(t.TempDir(), "linked-agent-layer")
	require.NoError(t, os.Symlink(userDir, linkDir))
	exists, err := UserConfigExists(linkDir + string(filepath.Separator))
	require.NoError(t, err)
	require.True(t, exists)
	_, err = LoadUserConfig(linkDir)
	require.NoError(t, err)
	brokenLink := filepath.Join(t.TempDir(), "broken-agent-layer")
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing"), brokenLink))
	_, err = UserConfigExists(brokenLink + string(filepath.Separator))
	require.ErrorContains(t, err, "broken symlink")

	// Concurrent InitUserConfig calls serialize under the user lock so exactly one succeeds.
	raceDir := filepath.Join(t.TempDir(), "race-agent-layer")
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- InitUserConfig(raceDir)
		}()
	}
	wg.Wait()
	close(errs)
	succeeded := 0
	for initErr := range errs {
		if initErr == nil {
			succeeded++
		} else {
			require.ErrorContains(t, initErr, "already initialized")
		}
	}
	require.Equal(t, 1, succeeded)
}

func TestComposeUserConfig(t *testing.T) {
	f := false
	user := &LoadedUserConfig{
		Instructions: []InstructionFile{
			{Name: "rules.md", Content: "u-rules", SourcePath: "/u/instructions/rules.md", Scope: ScopeUser},
			{Name: "personal.md", Content: "u-pers", SourcePath: "/u/instructions/personal.md", Scope: ScopeUser},
			{Name: "excluded.md", Content: "u-excl", SourcePath: "/u/instructions/excluded.md", Scope: ScopeUser},
		},
		Skills: []Skill{
			{Name: "playwright", SourceDir: "/u/skills/playwright", Scope: ScopeUser},
			{Name: "shared", SourceDir: "/u/skills/shared", Scope: ScopeUser},
			{Name: "drop-me", SourceDir: "/u/skills/drop-me", Scope: ScopeUser},
		},
	}
	for _, tc := range []struct {
		name              string
		uc                UserConfigSettings
		disabledEnv       bool
		wantInstr, wantSk []string
		wantShadowed      bool
	}{
		{
			name: "composed with project-wins collisions and excludes",
			uc: UserConfigSettings{
				ExcludeInstructions: []string{"excluded.md", "typo-inst.md"},
				ExcludeSkills:       []string{"drop-me", "typo-skill"},
			},
			wantInstr:    []string{"personal.md:user", "Rules.md:project", "conventions.md:project"},
			wantSk:       []string{"playwright:user", "repo-only:project", "shared:project"},
			wantShadowed: true,
		},
		{"project opt-out", UserConfigSettings{Enabled: &f}, false, []string{"Rules.md:project", "conventions.md:project"}, []string{"shared:project", "repo-only:project"}, false},
		{"env disabled", UserConfigSettings{}, true, []string{"Rules.md:project", "conventions.md:project"}, []string{"shared:project", "repo-only:project"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proj := &ProjectConfig{
				Config: Config{UserConfig: tc.uc},
				Instructions: []InstructionFile{
					{Name: "Rules.md", SourcePath: "/p/instructions/Rules.md", Scope: ScopeProject},
					{Name: "conventions.md", SourcePath: "/p/instructions/conventions.md", Scope: ScopeProject},
				},
				Skills: []Skill{
					{Name: "shared", SourceDir: "/p/skills/shared", Scope: ScopeProject},
					{Name: "repo-only", SourceDir: "/p/skills/repo-only", Scope: ScopeProject},
				},
			}
			ComposeUserConfig(proj, user, "/u", tc.disabledEnv)
			gotInstr := make([]string, len(proj.Instructions))
			for i, inst := range proj.Instructions {
				gotInstr[i] = inst.Name + ":" + string(inst.Scope)
			}
			gotSk := make([]string, len(proj.Skills))
			for i, sk := range proj.Skills {
				gotSk[i] = sk.Name + ":" + string(sk.Scope)
			}
			if !slices.Equal(gotInstr, tc.wantInstr) || !slices.Equal(gotSk, tc.wantSk) {
				t.Fatalf("got instr=%v skills=%v, want %v %v", gotInstr, gotSk, tc.wantInstr, tc.wantSk)
			}
			if tc.wantShadowed {
				if len(proj.UserConfig.ShadowedInstructions) != 1 || proj.UserConfig.ShadowedInstructions[0].ProjectSource != "/p/instructions/Rules.md" ||
					len(proj.UserConfig.ShadowedSkills) != 1 || proj.UserConfig.ShadowedSkills[0].ProjectSource != "/p/skills/shared" ||
					!slices.Equal(proj.UserConfig.UnmatchedExcludeInstructions, []string{"typo-inst.md"}) ||
					!slices.Equal(proj.UserConfig.UnmatchedExcludeSkills, []string{"typo-skill"}) {
					t.Fatalf("unexpected report: %+v", proj.UserConfig)
				}
			} else if proj.UserConfig.Active {
				t.Fatalf("expected inactive UserConfig, got %+v", proj.UserConfig)
			}
		})
	}
}

func TestLoadAndComposeUserConfig_ReadOnlyAndDiagnostics(t *testing.T) {
	xdg := t.TempDir()
	userDir := filepath.Join(xdg, "agent-layer")
	require.NoError(t, os.MkdirAll(filepath.Join(userDir, "instructions"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[[instructions.local]]\nselectors = [\"u.md\"]\norder = 0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "instructions", "u.md"), []byte("user\n"), 0o600))
	env := []string{EnvXDGConfigHome + "=" + xdg, EnvNoUserConfig + "="}

	// Read-only load composes without creating sync.lock.
	proj := &ProjectConfig{}
	require.NoError(t, LoadAndComposeUserConfig(t.Context(), proj, UserConfigLoadOptions{ReadOnly: true, Env: env}))
	require.True(t, proj.UserConfig.Active)
	require.NoFileExists(t, filepath.Join(userDir, "sync.lock"))

	// Pending staging returns typed UserConfigPendingStagingError.
	staging := filepath.Join(userDir, "skills-imported", ".staging")
	require.NoError(t, os.MkdirAll(staging, 0o700))
	var pendingErr *UserConfigPendingStagingError
	err := LoadAndComposeUserConfig(t.Context(), &ProjectConfig{}, UserConfigLoadOptions{ReadOnly: true, Env: env})
	require.ErrorAs(t, err, &pendingErr)
	require.Equal(t, staging, pendingErr.StagingDir)
	require.NoFileExists(t, filepath.Join(userDir, "sync.lock"))
	require.NoError(t, os.RemoveAll(staging))

	// FailOnDirError returns typed UserConfigPathError when HOME/XDG are unset.
	var pathErr *UserConfigPathError
	err = LoadAndComposeUserConfig(t.Context(), &ProjectConfig{}, UserConfigLoadOptions{
		ReadOnly: true, Env: []string{"HOME=", EnvXDGConfigHome + "=", EnvNoUserConfig + "="}, FailOnDirError: true,
	})
	require.ErrorAs(t, err, &pathErr)
	require.True(t, pathErr.UnresolvedDir)

	// Canceled context fails without mutating disk.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, LoadAndComposeUserConfig(ctx, &ProjectConfig{}, UserConfigLoadOptions{ReadOnly: true, Env: env}), context.Canceled)
}

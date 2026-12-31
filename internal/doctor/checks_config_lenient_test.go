package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// Keep [agents.vscode] last because the unknown-key and mixed-key guidance tests
// append unsupported keys directly to that table.
const fallbackConfig = `
[approvals]
mode = "all"

[agents.antigravity]
enabled = true
[agents.claude]
enabled = true
[agents.codex]
enabled = false
[agents.vscode]
enabled = true
`

const fallbackCopilot = `[agents.copilot_cli]
enabled = false
`

// Omitting agents.claude_vscode forces strict validation to fail.
const missingClaudeVSCode = fallbackConfig + fallbackCopilot

func writeFallbackFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, ".agent-layer", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newFallbackConfigRoot(t *testing.T, toml string) string {
	t.Helper()
	root := t.TempDir()
	writeFallbackFile(t, root, "config.toml", toml)
	return root
}

// A nil env omits .env. An empty string creates an empty file.
func newFallbackProject(t *testing.T, toml string, env *string) string {
	t.Helper()
	root := newFallbackConfigRoot(t, toml)
	writeFallbackFile(t, root, "instructions/00_rules.md", "# Base")
	writeFallbackFile(t, root, "commands.allow", "")
	if env != nil {
		writeFallbackFile(t, root, ".env", *env)
	}
	if err := os.MkdirAll(filepath.Join(root, ".agent-layer", "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestCheckConfig_LenientFallback(t *testing.T) {
	root := newFallbackProject(t, missingClaudeVSCode, new("AL_TEST_TOKEN=loaded\n"))

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config
	if load.InstructionsErr == nil {
		t.Fatalf("expected InstructionsErr!=nil, got %+v", load)
	}

	// Should report a FAIL result for the validation error.
	result := requireResultByCheckName(t, results, messages.DoctorCheckNameConfig)
	if result.Status != StatusFail {
		t.Fatalf("expected FAIL status, got %s", result.Status)
	}
	if !strings.Contains(result.Message, "claude_vscode") {
		t.Fatalf("expected validation error about claude_vscode, got: %s", result.Message)
	}
	if result.Recommendation != messages.DoctorConfigLoadLenientRecommend {
		t.Fatalf("expected lenient recommendation, got: %s", result.Recommendation)
	}

	// Should still return a usable config from lenient loading.
	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}
	if cfg.Config.Approvals.Mode != config.ApprovalModeAll {
		t.Fatalf("expected approvals.mode = %s, got %q", config.ApprovalModeAll, cfg.Config.Approvals.Mode)
	}

	// Env should be loaded so downstream secret checks work correctly.
	if cfg.Env == nil {
		t.Fatal("expected .env to be loaded in lenient fallback")
	}
	if cfg.Env["AL_TEST_TOKEN"] != "loaded" {
		t.Fatalf("expected AL_TEST_TOKEN=loaded, got %q", cfg.Env["AL_TEST_TOKEN"])
	}

	// Downstream checks should work with the lenient config.
	agentResults := CheckAgents(context.Background(), cfg)
	if len(agentResults) == 0 {
		t.Fatal("expected agent results from lenient config")
	}
}

func TestCheckConfig_LenientFallback_UnknownKeysGuidance(t *testing.T) {
	toml := fallbackConfig + `model = "vscode-model-not-supported"
reasoning_effort = "nope"
[agents.claude_vscode]
enabled = true
` + fallbackCopilot
	root := newFallbackProject(t, toml, new(""))

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config
	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	details, detailsErr := configUnknownKeys(configPath)
	if detailsErr != nil {
		t.Fatalf("expected unknown-key details, got error: %v", detailsErr)
	}
	var sawModel, sawReasoning bool
	for _, detail := range details {
		if detail.Path == "agents.vscode.model" {
			sawModel = true
		}
		if detail.Path == "agents.vscode.reasoning_effort" {
			sawReasoning = true
		}
	}
	if !sawModel || !sawReasoning {
		t.Fatalf("expected unknown-key details for model+reasoning, got: %#v", details)
	}
	result := requireResultByCheckName(t, results, messages.DoctorCheckNameConfig)
	if result.CheckName != messages.DoctorCheckNameConfig {
		t.Fatalf("expected Config check name, got %s", result.CheckName)
	}
	if result.Status != StatusFail {
		t.Fatalf("expected FAIL status, got %s", result.Status)
	}
	if !strings.Contains(result.Message, "Failed to load configuration:") {
		t.Fatalf("expected load failure prefix, got: %s", result.Message)
	}
	if !strings.Contains(result.Message, "unrecognized config keys") {
		t.Fatalf("expected unrecognized keys message, got: %s", result.Message)
	}
	expectedSummary := summarizeUnknownKeys(details)
	if !strings.Contains(result.Message, expectedSummary) {
		t.Fatalf("expected unknown-key summary %q in message, got: %s", expectedSummary, result.Message)
	}
	expectedRecommendation := formatUnknownKeyRecommendation(relPathForDoctor(root, configPath), details)
	if result.Recommendation != expectedRecommendation {
		t.Fatalf("unexpected recommendation:\n--- got ---\n%s\n--- want ---\n%s", result.Recommendation, expectedRecommendation)
	}
}

func TestCheckConfig_LenientFallback_LegacyClaudeVSCodeAliasNeedsUpgrade(t *testing.T) {
	toml := missingClaudeVSCode + `[agents.claude-vscode]
enabled = true
model = "legacy-key-not-supported"
`
	root := newFallbackProject(t, toml, new(""))

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config
	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}
	result := requireResultByCheckName(t, results, messages.DoctorCheckNameConfig)
	if result.Status != StatusFail {
		t.Fatalf("expected FAIL status, got %s", result.Status)
	}
	if !strings.Contains(result.Message, `unrecognized config keys: agents["claude-vscode"]`) {
		t.Fatalf("expected unknown key summary in message, got: %s", result.Message)
	}
	if !strings.Contains(result.Recommendation, messages.TransitionRecoveryGuidance) {
		t.Fatalf("expected v1.0.0 recovery guidance for the legacy alias, got: %s", result.Recommendation)
	}
}

func TestCheckConfig_LenientFallback_NeedsUpgradeRecommendsUpgradeOnly(t *testing.T) {
	toml := fallbackConfig + `[agents.gemini]
enabled = true
`
	root := newFallbackProject(t, toml, new(""))

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config
	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}
	result := requireResultByCheckName(t, results, messages.DoctorCheckNameConfig)
	if result.Status != StatusFail {
		t.Fatalf("expected FAIL status, got %s", result.Status)
	}
	if !strings.Contains(result.Message, "unrecognized config keys: agents.gemini") {
		t.Fatalf("expected legacy key summary in message, got: %s", result.Message)
	}
	if !strings.Contains(result.Recommendation, messages.TransitionRecoveryGuidance) {
		t.Fatalf("expected upgrade recommendation, got: %s", result.Recommendation)
	}
	if strings.Contains(result.Recommendation, "Run `al wizard`") {
		t.Fatalf("must not recommend wizard for migration-only config, got: %s", result.Recommendation)
	}
}

func TestCheckConfig_LenientFallback_MixedNeedsUpgradeKeepsUnknownKeyGuidance(t *testing.T) {
	toml := fallbackConfig + `model = "not-supported"
[agents.gemini]
enabled = true
`
	root := newFallbackProject(t, toml, new(""))

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config
	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}
	result := requireResultByCheckName(t, results, messages.DoctorCheckNameConfig)
	if result.Status != StatusFail {
		t.Fatalf("expected FAIL status, got %s", result.Status)
	}
	for _, want := range []string{"agents.gemini", "agents.vscode.model"} {
		if !strings.Contains(result.Message, want) {
			t.Fatalf("expected %q in message, got: %s", want, result.Message)
		}
	}
	if !strings.Contains(result.Recommendation, "run `al upgrade`") {
		t.Fatalf("expected upgrade guidance for legacy key, got: %s", result.Recommendation)
	}
	if !strings.Contains(result.Recommendation, "Run `al wizard`") {
		t.Fatalf("expected wizard guidance for non-migration unknown key, got: %s", result.Recommendation)
	}
}

func TestConfigUnknownKeyNeedsUpgrade(t *testing.T) {
	for _, path := range []string{
		"agents.gemini",
		"agents.gemini.enabled",
		"agents.claude-vscode",
		`agents["claude-vscode"]`,
		`agents["claude-vscode"].enabled`,
		"agents.antigravity.dispatch",
		"agents.claude.dispatch.default_agent",
		"agents.codex.dispatch",
		`agents.gemini["legacy-key"]`,
	} {
		if !allConfigUnknownKeysNeedUpgrade([]configUnknownKeyDetail{{Path: path}}) {
			t.Fatalf("allConfigUnknownKeysNeedUpgrade(%q) = false, want true", path)
		}
	}

	for _, path := range []string{
		"agents.gemini_extra",
		"agents.antigravity",
		"agents.vscode.model",
	} {
		if allConfigUnknownKeysNeedUpgrade([]configUnknownKeyDetail{{Path: path}}) {
			t.Fatalf("allConfigUnknownKeysNeedUpgrade(%q) = true, want false", path)
		}
	}
}

func TestCheckConfig_LenientFallback_LoadsSkillsForDoctor(t *testing.T) {
	root := newFallbackProject(t, missingClaudeVSCode, new(""))
	writeFallbackFile(t, root, "skills/alpha/SKILL.md", `---
name: alpha
description: test
---
Body.
`)

	_, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config
	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}
	if len(cfg.Skills) != 1 {
		t.Fatalf("expected 1 loaded skill, got %d", len(cfg.Skills))
	}

	skillResults := CheckSkills(cfg)
	if len(skillResults) != 1 {
		t.Fatalf("expected 1 skill result, got %d: %#v", len(skillResults), skillResults)
	}
	if skillResults[0].Message == messages.DoctorSkillsNoneConfigured {
		t.Fatalf("unexpected no-skills message while skill files exist: %#v", skillResults)
	}
}

func TestCheckConfig_LenientFallback_MissingSkillsDir_DoesNotAddSkillsFailure(t *testing.T) {
	root := newFallbackConfigRoot(t, missingClaudeVSCode)

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config
	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}
	for _, result := range results {
		if result.CheckName == messages.DoctorCheckNameSkills {
			t.Fatalf("did not expect skills failure for missing skills directory: %#v", results)
		}
	}
	configResult := requireResultByCheckName(t, results, messages.DoctorCheckNameConfig)
	if configResult.Status != StatusFail {
		t.Fatalf("expected config fail result, got %#v", results)
	}

	skillResults := CheckSkills(cfg)
	if len(skillResults) != 1 || skillResults[0].Message != messages.DoctorSkillsNoneConfigured {
		t.Fatalf("expected no-skills configured result, got %#v", skillResults)
	}
}

func TestCheckConfig_LenientFallback_SkillsPathIsFile_ReportsLoadFailure(t *testing.T) {
	root := newFallbackConfigRoot(t, missingClaudeVSCode)
	writeFallbackFile(t, root, "skills", "not-a-directory")

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config
	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}

	var foundSkillsLoadFailure bool
	for _, result := range results {
		if result.CheckName != messages.DoctorCheckNameSkills {
			continue
		}
		foundSkillsLoadFailure = true
		if !strings.Contains(result.Message, "Failed to load skills from .agent-layer/skills") {
			t.Fatalf("unexpected skills load failure message: %q", result.Message)
		}
		if strings.Contains(result.Message, "Failed to validate skill") {
			t.Fatalf("unexpected per-skill validation wording for directory load failure: %q", result.Message)
		}
	}
	if !foundSkillsLoadFailure {
		t.Fatalf("expected skills load failure result, got %#v", results)
	}
}

func TestCheckConfig_LenientFallback_InvalidSkillFile_ReportsLoadFailure(t *testing.T) {
	root := newFallbackProject(t, missingClaudeVSCode, new(""))
	// Malformed YAML frontmatter should make LoadSkills fail.
	writeFallbackFile(t, root, "skills/broken/SKILL.md", "---\nname: [\n---\nBody.\n")

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config
	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}

	skillsResult := requireResultByCheckName(t, results, messages.DoctorCheckNameSkills)
	if skillsResult.Status != StatusFail {
		t.Fatalf("expected skills FAIL status, got %s", skillsResult.Status)
	}
	if !strings.Contains(skillsResult.Message, "Failed to load skills from .agent-layer/skills") {
		t.Fatalf("unexpected skills load failure message: %q", skillsResult.Message)
	}
	if skillsResult.Recommendation != messages.DoctorSkillValidationRecommend {
		t.Fatalf("expected skills recommendation %q, got %q", messages.DoctorSkillValidationRecommend, skillsResult.Recommendation)
	}
}

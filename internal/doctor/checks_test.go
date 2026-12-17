package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

func TestCheckStructure(t *testing.T) {
	tmpDir := t.TempDir()

	// Test missing directories
	results := CheckStructure(tmpDir)
	var sawRequiredFail bool
	for _, r := range results {
		switch r.Message {
		case fmt.Sprintf(messages.DoctorMissingRequiredDirFmt, ".agent-layer"):
			sawRequiredFail = true
			if r.Status != StatusFail {
				t.Fatalf("expected .agent-layer to fail when missing, got %s", r.Status)
			}
			if r.Recommendation != messages.DoctorMissingRequiredDirRecommend {
				t.Fatalf("unexpected required-dir recommendation: %q", r.Recommendation)
			}
		case fmt.Sprintf(messages.DoctorMissingOptionalDirFmt, "docs/agent-layer"):
			t.Fatalf("missing optional docs dir should be quiet, got %s", r.Status)
		}
	}
	if !sawRequiredFail {
		t.Fatal("expected missing .agent-layer failure")
	}

	// Test exists but not directory
	if err := os.WriteFile(filepath.Join(tmpDir, ".agent-layer"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	results = CheckStructure(tmpDir)
	fileFail := false
	for _, r := range results {
		if r.Message == ".agent-layer exists but is not a directory" {
			fileFail = true
			if r.Status != StatusFail {
				t.Errorf("Expected fail status for file, got %s", r.Status)
			}
		}
	}
	if !fileFail {
		t.Error("Expected failure for file blocking directory")
	}
	_ = os.Remove(filepath.Join(tmpDir, ".agent-layer"))

	// Test optional docs directory warning does not block a valid repo structure.
	if err := os.Mkdir(filepath.Join(tmpDir, ".agent-layer"), 0700); err != nil {
		t.Fatal(err)
	}
	results = CheckStructure(tmpDir)
	for _, r := range results {
		if r.Message == fmt.Sprintf(messages.DoctorMissingOptionalDirFmt, "docs/agent-layer") {
			t.Fatalf("missing optional docs dir should be quiet, got %s", r.Status)
		}
	}

	if err := os.MkdirAll(filepath.Join(tmpDir, ".agent-layer", "instructions"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".agent-layer", "instructions", "02_memory.md"), []byte("Read docs/agent-layer/COMMANDS.md before running checks."), 0600); err != nil {
		t.Fatal(err)
	}
	results = CheckStructure(tmpDir)
	sawReferencedDocsWarn := false
	for _, r := range results {
		if r.Message == fmt.Sprintf(messages.DoctorMissingOptionalDirFmt, "docs/agent-layer") {
			sawReferencedDocsWarn = true
			if r.Status != StatusWarn {
				t.Fatalf("expected warning for missing referenced docs dir, got %s", r.Status)
			}
			wantRecommendation := fmt.Sprintf(messages.DoctorMissingOptionalDirRecommend, "docs/agent-layer")
			if r.Recommendation != wantRecommendation {
				t.Fatalf("unexpected referenced-docs recommendation: %q", r.Recommendation)
			}
		}
	}
	if !sawReferencedDocsWarn {
		t.Fatal("expected missing docs warning when instructions reference docs/agent-layer")
	}

	if err := os.RemoveAll(filepath.Join(tmpDir, ".agent-layer")); err != nil {
		t.Fatal(err)
	}

	// Test existing directories
	if err := os.Mkdir(filepath.Join(tmpDir, ".agent-layer"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmpDir, "docs/agent-layer"), 0700); err != nil {
		t.Fatal(err)
	}
	results = CheckStructure(tmpDir)
	for _, r := range results {
		if r.Status != StatusOK {
			t.Errorf("Expected OK status for existing directory %s, got %s", r.CheckName, r.Status)
		}
	}
}

func TestCheckSecretsUsesRequiredEnvVars(t *testing.T) {
	t.Setenv("HEADER_TOKEN", "present")

	enabled := true
	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{Claude: config.ClaudeConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:      "demo",
						Enabled: &enabled,
						URL:     "https://example.com/${URL_TOKEN}",
						Command: "run-${CMD_TOKEN}",
						Args:    []string{"--token", "${ARG_TOKEN}"},
						Headers: map[string]string{"Authorization": "Bearer ${HEADER_TOKEN}"},
						Env:     map[string]string{"API_KEY": "${ENV_TOKEN}"},
					},
				},
			},
		},
		Env: map[string]string{
			"ARG_TOKEN": "set",
		},
	}

	results := CheckSecrets(cfg)
	expected := map[string]Status{
		fmt.Sprintf(messages.DoctorMissingSecretFmt, "URL_TOKEN"):      StatusFail,
		fmt.Sprintf(messages.DoctorMissingSecretFmt, "CMD_TOKEN"):      StatusFail,
		fmt.Sprintf(messages.DoctorMissingSecretFmt, "ENV_TOKEN"):      StatusFail,
		fmt.Sprintf(messages.DoctorSecretFoundEnvFileFmt, "ARG_TOKEN"): StatusOK,
		fmt.Sprintf(messages.DoctorSecretFoundEnvFmt, "HEADER_TOKEN"):  StatusOK,
	}

	for msg, status := range expected {
		found := false
		for _, result := range results {
			if result.Message != msg {
				continue
			}
			if result.Status != status {
				t.Fatalf("expected %q status %s, got %s", msg, status, result.Status)
			}
			found = true
			break
		}
		if !found {
			t.Fatalf("expected result message %q", msg)
		}
	}
}

func TestCheckSecretsSkipsDisabledServers(t *testing.T) {
	enabled := true
	disabled := false

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{Claude: config.ClaudeConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:      "enabled-server",
						Enabled: &enabled,
						URL:     "https://example.com/${ENABLED_TOKEN}",
					},
					{
						ID:      "disabled-client-server",
						Enabled: &enabled,
						Clients: []string{"codex"},
						URL:     "https://example.com/${DISABLED_CLIENT_TOKEN}",
					},
					{
						ID:      "disabled-server",
						Enabled: &disabled,
						URL:     "https://example.com/${DISABLED_TOKEN}",
					},
					{
						ID:  "nil-enabled-server",
						URL: "https://example.com/${NIL_TOKEN}",
					},
				},
			},
		},
		Env: map[string]string{},
	}

	results := CheckSecrets(cfg)

	// Only the secret of the enabled server an enabled client receives should appear.
	if len(results) != 1 {
		t.Fatalf("expected 1 result for the single received server, got %d: %v", len(results), results)
	}
	wantMsg := fmt.Sprintf(messages.DoctorMissingSecretFmt, "ENABLED_TOKEN")
	if results[0].Message != wantMsg {
		t.Fatalf("expected %q, got %q", wantMsg, results[0].Message)
	}
	if results[0].Status != StatusFail {
		t.Fatalf("expected fail status, got %s", results[0].Status)
	}
}

func TestCheckConfig(t *testing.T) {
	tmpDir := t.TempDir()

	// Missing config
	results, cfg := CheckConfig(tmpDir)
	if cfg != nil {
		t.Error("Expected nil config for missing file")
	}
	if len(results) != 1 || results[0].Status != StatusFail {
		t.Error("Expected failure for missing config")
	}

	// Invalid config
	configDir := filepath.Join(tmpDir, ".agent-layer")
	if err := os.Mkdir(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	results, cfg = CheckConfig(tmpDir)
	if cfg != nil {
		t.Error("Expected nil config for invalid file")
	}
	if len(results) != 1 || results[0].Status != StatusFail {
		t.Error("Expected failure for invalid config")
	}

	// Valid config
	validConfig := `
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
enabled = false
[agents.vscode]
enabled = true
[agents.copilot_cli]
enabled = false
[agents.grok]
enabled = false
`
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(validConfig), 0600); err != nil {
		t.Fatal(err)
	}
	// Create minimal valid setup
	if err := os.WriteFile(filepath.Join(configDir, ".env"), []byte(""), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(configDir, "instructions"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "instructions", "00_rules.md"), []byte("# Base"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(configDir, "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "commands.allow"), []byte(""), 0600); err != nil {
		t.Fatal(err)
	}

	results, cfg = CheckConfig(tmpDir)
	if cfg == nil {
		t.Error("Expected valid config")
	}
	if len(results) != 1 || results[0].Status != StatusOK {
		t.Errorf("Expected success for valid config, got %v", results)
	}
}

func TestCheckFlatFormatSkills_DetectsStaleFiles(t *testing.T) {
	root := t.TempDir()
	skillsDir := filepath.Join(root, ".agent-layer", "skills")
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Create a flat-format skill file
	if err := os.WriteFile(filepath.Join(skillsDir, "my-skill.md"), []byte("# test"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Create a directory-format skill (should be ignored)
	if err := os.MkdirAll(filepath.Join(skillsDir, "good-skill"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "good-skill", "SKILL.md"), []byte("# ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	results := CheckFlatFormatSkills(root)
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d: %v", len(results), results)
	}
	if results[0].Status != StatusFail {
		t.Errorf("expected FAIL status, got %s", results[0].Status)
	}
	if results[0].CheckName != messages.DoctorCheckNameFlatSkills {
		t.Errorf("expected check name %q, got %q", messages.DoctorCheckNameFlatSkills, results[0].CheckName)
	}
	if !strings.Contains(results[0].Message, "my-skill.md") {
		t.Errorf("expected message to mention my-skill.md, got %q", results[0].Message)
	}
	if results[0].Recommendation != messages.DoctorSkillFlatFormatRecommend {
		t.Errorf("expected recommendation %q, got %q", messages.DoctorSkillFlatFormatRecommend, results[0].Recommendation)
	}
}

func TestCheckFlatFormatSkills_CleanDirectory(t *testing.T) {
	root := t.TempDir()
	skillsDir := filepath.Join(root, ".agent-layer", "skills")
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Only directory-format skills
	if err := os.MkdirAll(filepath.Join(skillsDir, "my-skill"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "my-skill", "SKILL.md"), []byte("# ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	results := CheckFlatFormatSkills(root)
	if len(results) != 0 {
		t.Fatalf("expected 0 results for clean directory, got %d: %v", len(results), results)
	}
}

func TestCheckFlatFormatSkills_MissingSkillsDir(t *testing.T) {
	root := t.TempDir()
	results := CheckFlatFormatSkills(root)
	if len(results) != 0 {
		t.Fatalf("expected 0 results for missing skills dir, got %d", len(results))
	}
}

func TestCheckFlatFormatSkills_SkillsPathNotDirectory(t *testing.T) {
	root := t.TempDir()
	agentLayerDir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(agentLayerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentLayerDir, "skills"), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}

	results := CheckFlatFormatSkills(root)
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d: %v", len(results), results)
	}
	if results[0].Status != StatusFail {
		t.Fatalf("expected FAIL, got %s", results[0].Status)
	}
	if results[0].CheckName != messages.DoctorCheckNameFlatSkills {
		t.Fatalf("expected check name %q, got %q", messages.DoctorCheckNameFlatSkills, results[0].CheckName)
	}
	if !strings.Contains(results[0].Message, ".agent-layer/skills exists but is not a directory") {
		t.Fatalf("unexpected message: %q", results[0].Message)
	}
	if results[0].Recommendation != messages.DoctorPathNotDirRecommend {
		t.Fatalf("expected recommendation %q, got %q", messages.DoctorPathNotDirRecommend, results[0].Recommendation)
	}
}

func TestCheckUserConfig(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	makeProjectCfg := func(root string, uc config.UserConfigSettings) *config.ProjectConfig {
		return &config.ProjectConfig{
			Root: root,
			Config: config.Config{
				UserConfig: uc,
			},
			Instructions: []config.InstructionFile{
				{Name: "shared.md", Content: "proj", SourcePath: filepath.Join(root, ".agent-layer", "instructions", "shared.md"), Scope: config.ScopeProject},
			},
			Skills: []config.Skill{
				{Name: "shared-skill", SourceDir: filepath.Join(root, ".agent-layer", "skills", "shared-skill"), Scope: config.ScopeProject},
			},
		}
	}
	seedUserDir := func(t *testing.T, xdgRoot string) string {
		t.Helper()
		userDir := filepath.Join(xdgRoot, "agent-layer")
		if err := config.InitUserConfig(userDir); err != nil {
			t.Fatalf("InitUserConfig: %v", err)
		}
		if err := os.WriteFile(filepath.Join(userDir, "config.toml"), []byte(`
[[instructions.local]]
selectors = ["personal.md"]
order = 0
[[instructions.local]]
selectors = ["shared.md"]
order = 10
`), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"personal.md", "shared.md"} {
			if err := os.WriteFile(filepath.Join(userDir, "instructions", name), []byte("body\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"playwright", "shared-skill"} {
			dir := filepath.Join(userDir, "skills", name)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: desc.\n---\nbody\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return userDir
	}

	t.Run("active with composed, shadowed, and unmatched exclusions", func(t *testing.T) {
		xdgRoot := t.TempDir()
		userDir := seedUserDir(t, xdgRoot)
		t.Setenv(config.EnvXDGConfigHome, xdgRoot)
		t.Setenv(config.EnvNoUserConfig, "")

		proj := makeProjectCfg(t.TempDir(), config.UserConfigSettings{
			ExcludeInstructions: []string{"typo-inst.md"},
			ExcludeSkills:       []string{"typo-skill"},
		})
		results := CheckUserConfig(proj)
		joined := make([]string, 0, len(results))
		warns := 0
		for _, r := range results {
			if r.Status == StatusFail {
				t.Fatalf("unexpected FAIL: %+v", r)
			}
			if r.Status == StatusWarn {
				warns++
			}
			joined = append(joined, r.Message)
		}
		allText := strings.Join(joined, "\n")
		for _, want := range []string{
			userDir,
			"personal.md",
			"playwright",
			`User instruction "shared.md" is shadowed by Project Config`,
			".agent-layer/instructions/shared.md",
			`User skill "shared-skill" is shadowed by Project Config`,
			".agent-layer/skills/shared-skill",
			"typo-inst.md",
			"typo-skill",
		} {
			if !strings.Contains(allText, want) {
				t.Fatalf("doctor output missing %q:\n%s", want, allText)
			}
		}
		if warns != 2 {
			t.Fatalf("expected 2 WARN results for unmatched excludes, got %d:\n%s", warns, allText)
		}
	})

	t.Run("project opt-out and env disablement and missing user config", func(t *testing.T) {
		xdgRoot := t.TempDir()
		t.Setenv(config.EnvXDGConfigHome, xdgRoot)

		t.Setenv(config.EnvNoUserConfig, "1")
		res := CheckUserConfig(makeProjectCfg(t.TempDir(), config.UserConfigSettings{}))
		if len(res) != 1 || res[0].Status != StatusOK || !strings.Contains(res[0].Message, config.EnvNoUserConfig) {
			t.Fatalf("env disabled = %+v", res)
		}

		t.Setenv(config.EnvNoUserConfig, "")
		res = CheckUserConfig(makeProjectCfg(t.TempDir(), config.UserConfigSettings{Enabled: boolPtr(false)}))
		if len(res) != 1 || res[0].Status != StatusOK || !strings.Contains(res[0].Message, "enabled = false") {
			t.Fatalf("project opted out = %+v", res)
		}

		res = CheckUserConfig(makeProjectCfg(t.TempDir(), config.UserConfigSettings{}))
		if len(res) != 1 || res[0].Status != StatusOK || !strings.Contains(res[0].Message, "Not configured") {
			t.Fatalf("missing user config = %+v", res)
		}
	})

	t.Run("invalid section and pending staging fail loudly without mutating disk", func(t *testing.T) {
		xdgRoot := t.TempDir()
		userDir := filepath.Join(xdgRoot, "agent-layer")
		if err := config.InitUserConfig(userDir); err != nil {
			t.Fatal(err)
		}
		t.Setenv(config.EnvXDGConfigHome, xdgRoot)
		t.Setenv(config.EnvNoUserConfig, "")

		if err := os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[mcp]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := CheckUserConfig(makeProjectCfg(t.TempDir(), config.UserConfigSettings{}))
		if len(res) != 1 || res[0].Status != StatusFail || !strings.Contains(res[0].Message, "[mcp]") {
			t.Fatalf("expected FAIL for disallowed [mcp], got %+v", res)
		}

		if err := os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[skills]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		staging := filepath.Join(userDir, "skills-imported", ".staging")
		if err := os.MkdirAll(staging, 0o700); err != nil {
			t.Fatal(err)
		}
		res = CheckUserConfig(makeProjectCfg(t.TempDir(), config.UserConfigSettings{}))
		if len(res) != 1 || res[0].Status != StatusFail || !strings.Contains(res[0].Message, "Unfinished User Config import") {
			t.Fatalf("expected FAIL for pending staging, got %+v", res)
		}
		if _, err := os.Stat(staging); err != nil {
			t.Fatalf("doctor must not mutate pending staging directory: %v", err)
		}
	})
}

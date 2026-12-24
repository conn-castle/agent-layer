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
		if r.Message == fmt.Sprintf(messages.DoctorMissingRequiredDirFmt, ".agent-layer") {
			sawRequiredFail = true
			if r.Status != StatusFail {
				t.Fatalf("expected .agent-layer to fail when missing, got %s", r.Status)
			}
			if r.Recommendation != messages.DoctorMissingRequiredDirRecommend {
				t.Fatalf("unexpected required-dir recommendation: %q", r.Recommendation)
			}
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

	// Test existing directories
	if err := os.Mkdir(filepath.Join(tmpDir, ".agent-layer"), 0700); err != nil {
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

func TestCheckSecretsAPIKeyAgents(t *testing.T) {
	enabled, disabled := true, false
	t.Setenv(config.EnvClaudeAPIKey, "sk-claude-secret")
	t.Setenv(config.EnvCodexAPIKey, "   ") // whitespace-only overrides .env and fails
	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude:      config.ClaudeConfig{Enabled: &enabled, AuthMethod: config.AuthMethodAPIKey},
				Codex:       config.CodexConfig{Enabled: &enabled, AuthMethod: config.AuthMethodAPIKey},
				Grok:        config.GrokConfig{Enabled: &enabled, AuthMethod: config.AuthMethodAPIKey},
				Muse:        config.MuseConfig{Enabled: &enabled, AuthMethod: config.AuthMethodAPIKey},
				Antigravity: config.AntigravityConfig{Enabled: &disabled, AuthMethod: config.AuthMethodAPIKey},
			},
		},
		Env: map[string]string{
			config.EnvCodexAPIKey: "sk-codex-dotenv",
			config.EnvGrokAPIKey:  "sk-grok-dotenv",
		},
	}
	results := CheckSecrets(cfg)
	got := make(map[string]Status, len(results))
	for _, r := range results {
		if strings.Contains(r.Message, "sk-") || strings.Contains(r.Recommendation, "sk-") {
			t.Fatalf("doctor leaked secret value: %+v", r)
		}
		got[r.Message] = r.Status
	}
	want := map[string]Status{
		fmt.Sprintf(messages.DoctorSecretFoundEnvFmt, config.EnvClaudeAPIKey):   StatusOK,
		fmt.Sprintf(messages.DoctorMissingSecretFmt, config.EnvCodexAPIKey):     StatusFail,
		fmt.Sprintf(messages.DoctorSecretFoundEnvFileFmt, config.EnvGrokAPIKey): StatusOK,
		fmt.Sprintf(messages.DoctorMissingSecretFmt, config.EnvMuseAPIKey):      StatusFail,
	}
	if len(got) != len(want) {
		t.Fatalf("got %d results %#v, want %d %#v", len(got), got, len(want), want)
	}
	for msg, status := range want {
		if got[msg] != status {
			t.Fatalf("result %q = %s, want %s", msg, got[msg], status)
		}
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
	f := false
	makeProj := func(uc config.UserConfigSettings) *config.ProjectConfig {
		root := t.TempDir()
		return &config.ProjectConfig{
			Root:         root,
			Config:       config.Config{UserConfig: uc},
			Instructions: []config.InstructionFile{{Name: "shared.md", SourcePath: filepath.Join(root, ".agent-layer", "instructions", "shared.md"), Scope: config.ScopeProject}},
			Skills:       []config.Skill{{Name: "shared-skill", SourceDir: filepath.Join(root, ".agent-layer", "skills", "shared-skill"), Scope: config.ScopeProject}},
		}
	}
	seedActive := func(t *testing.T) (string, string) {
		t.Helper()
		xdg := t.TempDir()
		userDir := filepath.Join(xdg, "agent-layer")
		if err := config.InitUserConfig(userDir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[[instructions.local]]\nselectors = [\"personal.md\"]\norder = 0\n[[instructions.local]]\nselectors = [\"shared.md\"]\norder = 10\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, n := range []string{"personal.md", "shared.md"} {
			if err := os.WriteFile(filepath.Join(userDir, "instructions", n), []byte("body\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, n := range []string{"playwright", "shared-skill"} {
			dir := filepath.Join(userDir, "skills", n)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+n+"\ndescription: d.\n---\nbody\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return xdg, userDir
	}

	activeXDG, activeDir := seedActive(t)
	symlinkXDG := t.TempDir()
	symlinkDir := filepath.Join(symlinkXDG, "agent-layer")
	if err := os.Symlink(activeDir, symlinkDir); err != nil {
		t.Fatal(err)
	}
	brokenXDG := t.TempDir()
	brokenDir := filepath.Join(brokenXDG, "agent-layer")
	if err := config.InitUserConfig(brokenDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "config.toml"), []byte("[mcp]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stagingXDG := t.TempDir()
	stagingDir := filepath.Join(stagingXDG, "agent-layer")
	if err := config.InitUserConfig(stagingDir); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(stagingDir, "skills-imported", ".staging")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, xdg, noUser, benchWS string
		uc                         config.UserConfigSettings
		wantStatus                 Status
		wantWarns                  int
		wantSubstrs                []string
	}{
		{
			name: "active with shadowed and unmatched excludes", xdg: activeXDG,
			uc:         config.UserConfigSettings{ExcludeInstructions: []string{"typo-inst.md"}, ExcludeSkills: []string{"typo-skill"}},
			wantStatus: StatusOK, wantWarns: 2,
			wantSubstrs: []string{activeDir, "personal.md", "playwright", `User instruction "shared.md" is shadowed`, ".agent-layer/instructions/shared.md", `User skill "shared-skill" is shadowed`, ".agent-layer/skills/shared-skill", "typo-inst.md", "typo-skill"},
		},
		{"symlinked user config dir", symlinkXDG, "", "", config.UserConfigSettings{}, StatusOK, 0, []string{symlinkDir, "personal.md", "playwright"}},
		{"env disabled", activeXDG, "1", "", config.UserConfigSettings{}, StatusOK, 0, []string{config.EnvNoUserConfig}},
		{"benchmark disabled", activeXDG, "", "/bench-ws", config.UserConfigSettings{}, StatusOK, 0, []string{"benchmark isolation"}},
		{"project opt-out", activeXDG, "", "", config.UserConfigSettings{Enabled: &f}, StatusOK, 0, []string{"enabled = false"}},
		{"not configured", t.TempDir(), "", "", config.UserConfigSettings{}, StatusOK, 0, []string{"Not configured"}},
		{"disallowed section", brokenXDG, "", "", config.UserConfigSettings{}, StatusFail, 0, []string{"[mcp]"}},
		{"pending staging read-only", stagingXDG, "", "", config.UserConfigSettings{}, StatusFail, 0, []string{"Unfinished User Config import"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvXDGConfigHome, tc.xdg)
			t.Setenv(config.EnvNoUserConfig, tc.noUser)
			t.Setenv(config.EnvBenchmarkWorkspace, tc.benchWS)
			results := CheckUserConfig(makeProj(tc.uc))
			var msgs []string
			warns := 0
			for _, r := range results {
				if r.Status == StatusWarn {
					warns++
				} else if r.Status != tc.wantStatus {
					t.Fatalf("unexpected status %v in %+v", r.Status, results)
				}
				msgs = append(msgs, r.Message)
			}
			all := strings.Join(msgs, "\n")
			if warns != tc.wantWarns {
				t.Fatalf("warns = %d, want %d:\n%s", warns, tc.wantWarns, all)
			}
			for _, want := range tc.wantSubstrs {
				if !strings.Contains(all, want) {
					t.Fatalf("missing %q in:\n%s", want, all)
				}
			}
		})
	}
	if _, err := os.Stat(staging); err != nil {
		t.Fatalf("doctor must not mutate pending staging directory: %v", err)
	}
}

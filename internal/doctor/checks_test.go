package doctor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/linkedworktree"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/testutil"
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

// Doctor must fail on exactly the working/cache entries sync refuses, repeat
// sync's explanation, and change neither checkout.
func TestLinkedWorktreeChecksMatchSyncWithoutWriting(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	base := t.TempDir()
	main := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	require.NoError(t, install.Run(main, install.Options{System: install.RealSystem{}}))
	testutil.RunGit(t, main, "add", ".gitignore")
	testutil.RunGit(t, main, "commit", "--quiet", "-m", "init")
	configPath := filepath.Join(main, ".agent-layer", "config.toml")
	configData := `[approvals]
mode = "all"
[[mcp.servers]]
id = "repo-http"
enabled = true
transport = "http"
url = "https://example.test/${AL_REPO_ROOT}"
`
	for _, agent := range []string{"antigravity", "claude", "claude_vscode", "codex", "copilot_cli", "grok", "muse", "vscode"} {
		configData += fmt.Sprintf("[agents.%s]\nenabled = %t\n", agent, agent == "antigravity")
	}
	require.NoError(t, os.WriteFile(configPath, []byte(configData), 0o600))

	for i, tc := range []struct {
		name     string
		occupy   func(path string) error
		unignore bool
		want     []Status
	}{
		{name: "missing", occupy: func(string) error { return nil }, want: []Status{StatusOK}},
		{name: "empty directory", occupy: func(p string) error { return os.Mkdir(p, 0o750) }, want: []Status{StatusOK}},
		{name: "local files", occupy: func(p string) error { return os.MkdirAll(filepath.Join(p, "local"), 0o750) }, want: []Status{StatusOK, StatusFail}},
		{name: "file", occupy: func(p string) error { return os.WriteFile(p, nil, 0o600) }, want: []Status{StatusOK, StatusFail}},
		{name: "foreign symlink", occupy: func(p string) error { return os.Symlink(base, p) }, want: []Status{StatusOK, StatusFail}},
		{name: "not ignored", occupy: func(string) error { return nil }, unignore: true, want: []Status{StatusOK, StatusWarn}},
	} {
		for _, dir := range linkedworktree.SharedDirs {
			t.Run(tc.name+"/"+filepath.Base(dir), func(t *testing.T) {
				name := fmt.Sprintf("wt-%d-%s", i, filepath.Base(dir))
				wt := testutil.AddWorktree(t, main, filepath.Join(base, name), name)
				entry := filepath.Join(wt, filepath.FromSlash(dir))
				require.NoError(t, os.MkdirAll(filepath.Dir(entry), 0o750))
				require.NoError(t, tc.occupy(entry))
				if tc.unignore {
					require.NoError(t, os.WriteFile(filepath.Join(wt, ".gitignore"), nil, 0o600))
				}

				before := testutil.SnapshotEvidence(t, main, wt)
				results := CheckStructureForWorkspace(main, wt)
				configResults, _ := CheckConfigForWorkspace(main, wt)
				require.Equal(t, before, testutil.SnapshotEvidence(t, main, wt))

				var got []Status
				for _, r := range results {
					got = append(got, r.Status)
				}
				require.Equal(t, tc.want, got)
				require.Contains(t, configResults, Result{
					Status: StatusWarn, CheckName: messages.DoctorCheckNameConfig,
					Message:        fmt.Sprintf(messages.WarningsLinkedWorktreeAntigravityHTTPMCPFmt, "repo-http"),
					Recommendation: messages.WarningsLinkedWorktreeAntigravityHTTPMCPFix,
				})

				_, err := alsync.RunForWorkspaceContext(t.Context(), main, wt)
				if last := results[len(results)-1]; last.Status == StatusFail {
					require.EqualError(t, err, last.Message+" "+last.Recommendation)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

func TestCheckSecretsUsesRequiredEnvVars(t *testing.T) {
	t.Setenv("HEADER_TOKEN", "present")
	t.Setenv("AL_CLAUDE_API_KEY", "sk-claude-secret")
	t.Setenv("AL_CODEX_API_KEY", "  ")
	t.Setenv("AL_GROK_API_KEY", "")
	t.Setenv("AL_MUSE_API_KEY", "")

	enabled := true
	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude:      config.ClaudeConfig{Enabled: &enabled, AuthMethod: new("api_key")},
				Codex:       config.CodexConfig{Enabled: &enabled, AuthMethod: new("api_key")},
				Grok:        config.GrokConfig{Enabled: &enabled, AuthMethod: new("api_key")},
				Muse:        config.MuseConfig{Enabled: &enabled, AuthMethod: new("api_key")},
				Antigravity: config.AntigravityConfig{Enabled: new(false), AuthMethod: new("api_key")},
			},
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
			"ARG_TOKEN":        "set",
			"AL_CODEX_API_KEY": "sk-shadowed", "AL_GROK_API_KEY": "sk-dotenv",
		},
	}

	results := CheckSecrets(cfg)
	expected := map[string]Status{
		fmt.Sprintf(messages.DoctorSecretFoundEnvFmt, "AL_CLAUDE_API_KEY"):   StatusOK,
		fmt.Sprintf(messages.DoctorMissingSecretFmt, "AL_CODEX_API_KEY"):     StatusFail,
		fmt.Sprintf(messages.DoctorSecretFoundEnvFileFmt, "AL_GROK_API_KEY"): StatusOK,
		fmt.Sprintf(messages.DoctorMissingSecretFmt, "AL_MUSE_API_KEY"):      StatusFail,
		fmt.Sprintf(messages.DoctorMissingSecretFmt, "URL_TOKEN"):            StatusFail,
		fmt.Sprintf(messages.DoctorMissingSecretFmt, "CMD_TOKEN"):            StatusFail,
		fmt.Sprintf(messages.DoctorMissingSecretFmt, "ENV_TOKEN"):            StatusFail,
		fmt.Sprintf(messages.DoctorSecretFoundEnvFileFmt, "ARG_TOKEN"):       StatusOK,
		fmt.Sprintf(messages.DoctorSecretFoundEnvFmt, "HEADER_TOKEN"):        StatusOK,
	}

	if len(results) != len(expected) || strings.Contains(fmt.Sprint(results), "sk-") {
		t.Fatalf("unexpected secrets report: %+v", results)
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
	results, load := CheckConfigForWorkspace(tmpDir, tmpDir)
	require.Empty(t, load)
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
	results, load = CheckConfigForWorkspace(tmpDir, tmpDir)
	if load.Config != nil {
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

	results, load = CheckConfigForWorkspace(tmpDir, tmpDir)
	require.NotNil(t, load.Config)
	require.True(t, load.EnvAvailable)
	require.True(t, load.SkillsAvailable)
	require.NoError(t, load.InstructionsErr)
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
		if err := os.MkdirAll(filepath.Join(userDir, "instructions"), 0o700); err != nil {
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
	if err := os.MkdirAll(brokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "config.toml"), []byte("[mcp]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stagingXDG := t.TempDir()
	stagingDir := filepath.Join(stagingXDG, "agent-layer")
	require.NoError(t, os.MkdirAll(stagingDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stagingDir, "config.toml"), nil, 0o600))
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
		{"pending staging read-only", stagingXDG, "", "", config.UserConfigSettings{}, StatusFail, 0, []string{"Unfinished User Config import", "--user-config"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvXDGConfigHome, tc.xdg)
			t.Setenv(config.EnvNoUserConfig, tc.noUser)
			t.Setenv(config.EnvBenchmarkWorkspace, tc.benchWS)
			results, userErr := CheckUserConfig(t.Context(), makeProj(tc.uc))
			require.Equal(t, tc.wantStatus == StatusFail, userErr != nil)
			require.NoFileExists(t, projectlock.DirPath(filepath.Join(tc.xdg, "agent-layer")))
			var msgs []string
			warns := 0
			for _, r := range results {
				if r.Status == StatusWarn {
					warns++
				} else if r.Status != tc.wantStatus {
					t.Fatalf("unexpected status %v in %+v", r.Status, results)
				}
				msgs = append(msgs, r.Message, r.Recommendation)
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
	require.DirExists(t, staging)
	t.Setenv(config.EnvNoUserConfig, "")
	t.Setenv("HOME", "")
	t.Setenv(config.EnvXDGConfigHome, "")
	results, err := CheckUserConfig(t.Context(), &config.ProjectConfig{})
	require.NoError(t, err) // Missing HOME does not prevent project-only sizing.
	require.Equal(t, StatusFail, results[0].Status)
	require.Contains(t, results[0].Recommendation, "XDG_CONFIG_HOME")

	t.Setenv(config.EnvXDGConfigHome, activeXDG)
	// A directory at sync.lock must fail doctor without modifying the directory.
	lockDir := projectlock.DirPath(activeDir)
	lockMarker := filepath.Join(lockDir, "keep")
	require.NoError(t, os.Mkdir(lockDir, 0o700))
	require.NoError(t, os.WriteFile(lockMarker, []byte("ok"), 0o600))
	results, err = CheckUserConfig(t.Context(), makeProj(config.UserConfigSettings{}))
	require.Error(t, err)
	require.Len(t, results, 1)
	require.Equal(t, StatusFail, results[0].Status)
	require.FileExists(t, lockMarker)
	require.NoError(t, os.RemoveAll(lockDir))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = CheckUserConfig(ctx, &config.ProjectConfig{})
	require.ErrorIs(t, err, context.Canceled)
	require.NoFileExists(t, projectlock.DirPath(activeDir))
	require.NoError(t, projectlock.WithDirContext(t.Context(), projectlock.RealSystem{}, activeDir, func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		results, err := CheckUserConfig(ctx, makeProj(config.UserConfigSettings{}))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Empty(t, results)
		return nil
	}))
}

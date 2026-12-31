package install

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// injectMCPCatalogIntoSeed appends the wizard MCP catalog blocks into a seeded
// .agent-layer/config.toml. The slim install seed deliberately ships zero
// [[mcp.servers]] blocks; readiness tests that need to mutate specific server
// blocks (context7, playwright, etc.) call this helper after Run() to
// recreate the legacy "all defaults present, disabled" shape they were written for.
func injectMCPCatalogIntoSeed(t *testing.T, root string) {
	t.Helper()
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	existing, err := os.ReadFile(configPath) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read seeded config: %v", err)
	}
	catalog, err := templates.Read("mcp-catalog.toml")
	if err != nil {
		t.Fatalf("read mcp-catalog.toml: %v", err)
	}
	combined := strings.TrimRight(string(existing), "\n") + "\n\n" + string(catalog)
	if err := os.WriteFile(configPath, []byte(combined), 0o600); err != nil { // #nosec G703 -- configPath is rooted in the test's temporary repository.
		t.Fatalf("write seeded config with catalog: %v", err)
	}
}

// playwrightCatalogPackage extracts the pinned Playwright package token from
// the injected MCP catalog config used by readiness tests.
func playwrightCatalogPackage(t *testing.T, catalogConfig string) string {
	t.Helper()
	const prefix = "@playwright/mcp@"
	start := strings.Index(catalogConfig, prefix)
	if start < 0 {
		t.Fatalf("catalog config is missing %s package token", prefix)
	}
	token := catalogConfig[start:]
	end := strings.Index(token, "\"")
	if end < 0 {
		t.Fatalf("catalog config has unterminated %s package token", prefix)
	}
	return token[:end]
}

// floatingPackageToken rewrites a pinned package token to its latest-version
// form while preserving the package name.
func floatingPackageToken(t *testing.T, packageToken string) string {
	t.Helper()
	versionStart := strings.LastIndex(packageToken, "@")
	if versionStart <= 0 || versionStart == len(packageToken)-1 {
		t.Fatalf("package token %q does not include a pinned version", packageToken)
	}
	return packageToken[:versionStart+1] + "latest"
}

func TestNewReadinessCheck_TextForEachID(t *testing.T) {
	// Assert each ID maps to its SPECIFIC summary/action constant. A bare
	// non-empty check would pass even if two entries were swapped.
	cases := []struct {
		id          string
		wantSummary string
		wantAction  string
	}{
		{readinessCheckUnrecognizedConfigKeys, messages.UpgradeReadinessUnrecognizedKeys, messages.UpgradeReadinessActionUnrecognizedKeys},
		{readinessCheckUnresolvedPlaceholders, messages.UpgradeReadinessUnresolvedPlaceholder, messages.UpgradeReadinessActionUnresolvedPlaceholder},
		{readinessCheckProcessEnvOverridesDotenv, messages.UpgradeReadinessProcessEnvOverrides, messages.UpgradeReadinessActionProcessEnvOverrides},
		{readinessCheckIgnoredEmptyDotenvAssignments, messages.UpgradeReadinessEmptyDotenv, messages.UpgradeReadinessActionEmptyDotenv},
		{readinessCheckPathExpansionAnomalies, messages.UpgradeReadinessPathExpansion, messages.UpgradeReadinessActionPathExpansion},
		{readinessCheckVSCodeNoSyncStaleOutput, messages.UpgradeReadinessVSCodeStale, messages.UpgradeReadinessActionVSCodeStale},
		{readinessCheckFloatingDependencies, messages.UpgradeReadinessFloatingDeps, messages.UpgradeReadinessActionFloatingDeps},
		{readinessCheckDisabledArtifacts, messages.UpgradeReadinessStaleDisabledAgents, messages.UpgradeReadinessActionStaleDisabledAgents},
		{readinessCheckMissingRequiredConfigFields, messages.UpgradeReadinessMissingRequiredFields, messages.UpgradeReadinessActionMissingRequiredFields},
	}
	if len(cases) != len(readinessCheckText) {
		t.Fatalf("readinessCheckText has %d entries, test covers %d", len(readinessCheckText), len(cases))
	}
	for _, tc := range cases {
		check := newReadinessCheck(tc.id, []string{"b", "a"})
		if check == nil {
			t.Fatalf("newReadinessCheck(%q) = nil, want check", tc.id)
		}
		if check.ID != tc.id || check.Summary != tc.wantSummary || check.Action != tc.wantAction {
			t.Fatalf("newReadinessCheck(%q) = %+v, want summary %q action %q", tc.id, *check, tc.wantSummary, tc.wantAction)
		}
		if !reflect.DeepEqual(check.Details, []string{"a", "b"}) {
			t.Fatalf("newReadinessCheck(%q) details = %v, want sorted [a b]", tc.id, check.Details)
		}
	}
}

func TestBuildUpgradeReadinessChecks_MissingConfig(t *testing.T) {
	root := t.TempDir()
	inst := readinessProject{root, RealSystem{}}
	checks, err := buildUpgradeReadinessChecks(inst)
	if err != nil {
		t.Fatalf("buildUpgradeReadinessChecks: %v", err)
	}
	want := []UpgradeReadinessCheck{{
		ID:      readinessCheckUnrecognizedConfigKeys,
		Summary: messages.UpgradeReadinessUnrecognizedKeys,
		Action:  messages.UpgradeReadinessActionUnrecognizedKeys,
		Details: []string{".agent-layer/config.toml"},
	}}
	if !reflect.DeepEqual(checks, want) {
		t.Fatalf("checks = %+v, want %+v", checks, want)
	}
}

// enableCatalogServer turns on one MCP server that the injected catalog ships disabled.
func enableCatalogServer(t *testing.T, cfg, id string) string {
	t.Helper()
	updated := strings.Replace(cfg, fmt.Sprintf("id = %q\nenabled = false", id), fmt.Sprintf("id = %q\nenabled = true", id), 1)
	require.NotEqual(t, cfg, updated, "failed to enable %s in test config", id)
	return updated
}

// TestBuildUpgradeReadinessChecks_SeededRepo mutates a freshly seeded repository
// and requires the matching readiness check to report the problem.
func TestBuildUpgradeReadinessChecks_SeededRepo(t *testing.T) {
	const contextKey = "AL_CONTEXT7_API_KEY"
	enableContext7 := func(t *testing.T, cfg string) string { return enableCatalogServer(t, cfg, "context7") }
	contextKeyFromProcess := func(dotenv string) func(*testing.T, string, *faultSystem) {
		return func(t *testing.T, root string, sys *faultSystem) {
			writeTransitionFile(t, root, ".agent-layer/.env", []byte(dotenv))
			processValue := "from-process"
			sys.lookupEnvs[contextKey] = &processValue
		}
	}
	for _, tc := range []struct {
		name       string
		catalog    bool // inject the MCP catalog before editConfig
		editConfig func(t *testing.T, cfg string) string
		setup      func(t *testing.T, root string, sys *faultSystem)
		checkID    string
		want       string
		notWant    string
	}{
		{
			name:       "UnrecognizedConfigKeys",
			editConfig: func(_ *testing.T, cfg string) string { return cfg + "\n[unknown_section]\nvalue = true\n" },
			checkID:    readinessCheckUnrecognizedConfigKeys,
		},
		{
			name: "VSCodeNoSyncStaleByMTime",
			setup: func(t *testing.T, root string, _ *faultSystem) {
				base := time.Now().Add(-2 * time.Hour)
				for rel, content := range map[string]string{
					".vscode/mcp.json":                "{}\n",
					".vscode/settings.json":           "{\n  // >>> agent-layer\n  // managed\n  // <<< agent-layer\n}\n",
					".vscode/prompts/alpha.prompt.md": "---\nname: alpha\n---\n<!--\n  GENERATED FILE\n-->\n",
				} {
					writeTransitionFile(t, root, rel, []byte(content))
					require.NoError(t, os.Chtimes(filepath.Join(root, filepath.FromSlash(rel)), base, base))
				}
				configTime := base.Add(90 * time.Minute)
				require.NoError(t, os.Chtimes(filepath.Join(root, ".agent-layer", "config.toml"), configTime, configTime))
			},
			checkID: readinessCheckVSCodeNoSyncStaleOutput,
			want:    "config.toml is newer than generated VS Code outputs",
		},
		{
			name:    "FloatingDependenciesEnabledOnly",
			catalog: true,
			editConfig: func(t *testing.T, cfg string) string {
				pinned := playwrightCatalogPackage(t, cfg)
				return strings.Replace(enableCatalogServer(t, cfg, "playwright"), pinned, floatingPackageToken(t, pinned), 1)
			},
			checkID: readinessCheckFloatingDependencies,
			want:    "@playwright/mcp@latest",
		},
		{
			name: "DisabledAgentArtifacts",
			editConfig: func(t *testing.T, cfg string) string {
				const disabled = "[agents.antigravity]\nenabled = false"
				cfg = strings.Replace(cfg, "[agents.antigravity]\nenabled = true", disabled, 1)
				require.Contains(t, cfg, disabled)
				return cfg
			},
			setup: func(t *testing.T, root string, _ *faultSystem) {
				writeTransitionFile(t, root, ".agy/antigravity-cli/settings.json", []byte("{\"permissions\":{\"allow\":[\"command(git)\"]}}\n"))
				writeTransitionFile(t, root, ".agy/antigravity-cli/mcp_config.json", []byte("{\"mcpServers\":{}}\n"))
			},
			checkID: readinessCheckDisabledArtifacts,
			want:    ".agy/antigravity-cli/mcp_config.json",
			// Shared Antigravity settings must not be reported as disposable.
			notWant: ".agy/antigravity-cli/settings.json",
		},
		{
			name:       "UnresolvedConfigPlaceholders",
			catalog:    true,
			editConfig: enableContext7,
			setup:      func(t *testing.T, _ string, _ *faultSystem) { t.Setenv(contextKey, "") },
			checkID:    readinessCheckUnresolvedPlaceholders,
			want:       contextKey,
		},
		{
			name:       "ProcessEnvOverridesDotenv_UsesSystemLookupEnv",
			catalog:    true,
			editConfig: enableContext7,
			setup:      contextKeyFromProcess(contextKey + "=from-file\n"),
			checkID:    readinessCheckProcessEnvOverridesDotenv,
			want:       contextKey,
		},
		{
			name:       "IgnoredEmptyDotenvAssignments_UsesSystemLookupEnv",
			catalog:    true,
			editConfig: enableContext7,
			setup:      contextKeyFromProcess(contextKey + "=\n"),
			checkID:    readinessCheckIgnoredEmptyDotenvAssignments,
			want:       contextKey,
		},
		{
			// The slim seed ships no MCP servers, so append a hand-authored stdio
			// server whose ${AL_REPO_ROOT}-relative path does not exist.
			name: "PathExpansionAnomalies",
			editConfig: func(_ *testing.T, cfg string) string {
				return cfg + `
[[mcp.servers]]
id = "repo-fs"
enabled = true
transport = "stdio"
command = "npx"
args = ["-y", "@modelcontextprotocol/server-filesystem@2026.1.14", "${AL_REPO_ROOT}/missing-readiness-dir"]
`
			},
			checkID: readinessCheckPathExpansionAnomalies,
			want:    "missing path",
		},
		{
			// Valid TOML that omits a required field (claude_vscode).
			name: "MissingRequiredConfigFields",
			editConfig: func(*testing.T, string) string {
				return `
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
[agents.copilot_cli]
enabled = false
`
			},
			checkID: readinessCheckMissingRequiredConfigFields,
			want:    "claude_vscode",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, Run(root, Options{System: RealSystem{}}))
			if tc.catalog {
				injectMCPCatalogIntoSeed(t, root)
			}
			if tc.editConfig != nil {
				cfg, err := os.ReadFile(filepath.Join(root, ".agent-layer", "config.toml")) // #nosec G304 -- path is constructed from test-controlled inputs.
				require.NoError(t, err)
				writeTransitionFile(t, root, ".agent-layer/config.toml", []byte(tc.editConfig(t, string(cfg))))
			}
			sys := newFaultSystem(RealSystem{})
			if tc.setup != nil {
				tc.setup(t, root, sys)
			}

			checks, err := buildUpgradeReadinessChecks(readinessProject{root, sys})
			require.NoError(t, err)
			check := findReadinessCheckByID(checks, tc.checkID)
			require.NotNil(t, check, "expected %s check", tc.checkID)
			details := strings.Join(check.Details, "\n")
			require.Contains(t, details, tc.want)
			if tc.notWant != "" {
				require.NotContains(t, details, tc.notWant)
			}
		})
	}
}

func TestBuildUpgradePlan_Readiness(t *testing.T) {
	root := t.TempDir()
	writeTransitionFile(t, root, ".agent-layer/config.toml", []byte(`unknown = true
agents.claude.enabled = false
mcp.servers = [{id = "sample", enabled = true, transport = "stdio", command = "${AL_REPO_ROOT}/missing", args = ["tool@latest"]}]`))
	writeTransitionFile(t, root, ".claude/skills/alpha/SKILL.md", []byte("skill"))
	writeTransitionFile(t, root, ".codex/skills/old/SKILL.md", []byte("GENERATED FILE"))
	writeTransitionFile(t, root, ".vscode/prompts/old.prompt.md", []byte("GENERATED FILE"))
	writeTransitionFile(t, root, ".vscode/prompts/manual.prompt.md", []byte("manual"))

	sys := newFaultSystem(RealSystem{})
	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{System: sys})
	require.NoError(t, err)
	want := [][]string{
		{"floating_external_dependency_specs", `mcp.servers[0] id="sample" args[0]="tool@latest"`},
		{"missing_required_config_fields", ".agent-layer/config.toml: approvals.mode must be one of all, mcp, commands, none, yolo"},
		{"path_expansion_anomalies", fmt.Sprintf(`mcp.servers[0] id="sample" command expands to missing path %q`, filepath.Join(root, "missing"))},
		{"stale_disabled_agent_artifacts", "claude: .claude/skills", "legacy-skills: .codex/skills/old/SKILL.md", "legacy-skills: .vscode/prompts/old.prompt.md"},
		{"unrecognized_config_keys", "strict mode: fields in the document are missing in the target struct"},
	}
	require.Len(t, plan.ReadinessChecks, len(want))
	for i, check := range plan.ReadinessChecks {
		require.Equal(t, want[i][0], check.ID)
		require.Equal(t, want[i][1:], check.Details)
	}

	artifact := filepath.Join(root, ".claude", "skills")
	sys.lstatErrs[artifact] = os.ErrPermission
	_, err = BuildUpgradePlan(root, UpgradePlanOptions{System: sys})
	require.ErrorIs(t, err, os.ErrPermission)
	require.EqualError(t, err, "readiness check failed to lstat "+artifact+": permission denied")
}

func findReadinessCheckByID(checks []UpgradeReadinessCheck, id string) *UpgradeReadinessCheck {
	for _, check := range checks {
		if check.ID == id {
			c := check
			return &c
		}
	}
	return nil
}

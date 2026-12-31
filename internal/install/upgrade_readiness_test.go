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

func seedReadinessRepo(t *testing.T) (root, cfg string) {
	t.Helper()
	root = t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}}))
	data, err := os.ReadFile(filepath.Join(root, configRelPath)) // #nosec G304 -- seeded test repository.
	require.NoError(t, err)
	return root, string(data)
}

// The slim install seed ships no MCP servers. Add the wizard catalog and enable one.
func enableCatalogServer(t *testing.T, cfg, id string) string {
	t.Helper()
	catalog, err := templates.Read("mcp-catalog.toml")
	require.NoError(t, err)
	cfg = strings.TrimRight(cfg, "\n") + "\n\n" + string(catalog)
	prefix := fmt.Sprintf("id = %q\nenabled = ", id)
	updated := strings.Replace(cfg, prefix+"false", prefix+"true", 1)
	require.NotEqual(t, cfg, updated, "failed to enable %s in test config", id)
	return updated
}

func requireReadinessDetails(t *testing.T, root string, sys readinessSystem, id string) string {
	t.Helper()
	checks, err := buildUpgradeReadinessChecks(readinessProject{root, sys})
	require.NoError(t, err)
	check := findReadinessCheckByID(checks, id)
	require.NotNil(t, check, "expected %s check", id)
	return strings.Join(check.Details, "\n")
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

func TestBuildUpgradeReadinessChecks_Config(t *testing.T) {
	const missingPathServer = `
[[mcp.servers]]
id = "repo-fs"
enabled = true
transport = "stdio"
command = "npx"
args = ["-y", "@modelcontextprotocol/server-filesystem@2026.1.14", "${AL_REPO_ROOT}/missing-readiness-dir"]
`
	// Valid TOML with the required claude_vscode field omitted.
	const partialConfig = `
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
	for _, tc := range []struct {
		name, checkID, want string
		edit                func(string) string
	}{
		{"UnrecognizedConfigKeys", readinessCheckUnrecognizedConfigKeys, "", func(cfg string) string { return cfg + "\n[unknown_section]\nvalue = true\n" }},
		{"PathExpansionAnomalies", readinessCheckPathExpansionAnomalies, "missing path", func(cfg string) string { return cfg + missingPathServer }},
		{"MissingRequiredConfigFields", readinessCheckMissingRequiredConfigFields, "claude_vscode", func(string) string { return partialConfig }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, cfg := seedReadinessRepo(t)
			writeTransitionFile(t, root, configRelPath, []byte(tc.edit(cfg)))
			details := requireReadinessDetails(t, root, RealSystem{}, tc.checkID)
			if tc.want != "" {
				require.Contains(t, details, tc.want)
			}
		})
	}
}

func TestBuildUpgradeReadinessChecks_VSCodeNoSyncStaleByMTime(t *testing.T) {
	root, _ := seedReadinessRepo(t)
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
	require.NoError(t, os.Chtimes(filepath.Join(root, configRelPath), configTime, configTime))
	details := requireReadinessDetails(t, root, RealSystem{}, readinessCheckVSCodeNoSyncStaleOutput)
	require.Contains(t, details, "config.toml is newer than generated VS Code outputs")
}

func TestBuildUpgradeReadinessChecks_FloatingDependenciesEnabledOnly(t *testing.T) {
	root, cfg := seedReadinessRepo(t)
	cfg = enableCatalogServer(t, cfg, "playwright")
	pinned := playwrightCatalogPackage(t, cfg)
	floating := floatingPackageToken(t, pinned)
	cfg = strings.Replace(cfg, pinned, floating, 1)
	require.Contains(t, cfg, floating)
	writeTransitionFile(t, root, configRelPath, []byte(cfg))

	details := requireReadinessDetails(t, root, RealSystem{}, readinessCheckFloatingDependencies)
	require.Contains(t, details, floating)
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

func TestBuildUpgradeReadinessChecks_DisabledAgentArtifacts(t *testing.T) {
	root, cfg := seedReadinessRepo(t)
	const disabled = "[agents.antigravity]\nenabled = false"
	cfg = strings.Replace(cfg, "[agents.antigravity]\nenabled = true", disabled, 1)
	require.Contains(t, cfg, disabled)
	writeTransitionFile(t, root, configRelPath, []byte(cfg))
	writeTransitionFile(t, root, ".agy/antigravity-cli/settings.json", []byte("{\"permissions\":{\"allow\":[\"command(git)\"]}}\n"))
	writeTransitionFile(t, root, ".agy/antigravity-cli/mcp_config.json", []byte("{\"mcpServers\":{}}\n"))

	details := requireReadinessDetails(t, root, RealSystem{}, readinessCheckDisabledArtifacts)
	require.NotContains(t, details, ".agy/antigravity-cli/settings.json")
	require.Contains(t, details, ".agy/antigravity-cli/mcp_config.json")
}

func TestBuildUpgradeReadinessChecks_Environment(t *testing.T) {
	const key = "AL_CONTEXT7_API_KEY"
	for _, tc := range []struct {
		name, checkID, dotenv string
	}{
		{"UnresolvedConfigPlaceholders", readinessCheckUnresolvedPlaceholders, ""},
		{"ProcessEnvOverridesDotenv_UsesSystemLookupEnv", readinessCheckProcessEnvOverridesDotenv, key + "=from-file\n"},
		{"IgnoredEmptyDotenvAssignments_UsesSystemLookupEnv", readinessCheckIgnoredEmptyDotenvAssignments, key + "=\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, cfg := seedReadinessRepo(t)
			cfg = enableCatalogServer(t, cfg, "context7")
			writeTransitionFile(t, root, configRelPath, []byte(cfg))

			sys := newFaultSystem(RealSystem{})
			if tc.dotenv == "" {
				t.Setenv(key, "")
			} else {
				writeTransitionFile(t, root, ".agent-layer/.env", []byte(tc.dotenv))
				value := "from-process"
				sys.lookupEnvs[key] = &value
			}
			require.Contains(t, requireReadinessDetails(t, root, sys, tc.checkID), key)
		})
	}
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

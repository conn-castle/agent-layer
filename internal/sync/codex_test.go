package sync

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func TestSplitCodexHeaders(t *testing.T) {
	headers := map[string]string{
		"Authorization": "Bearer ${TOKEN}",
		"X-Api-Key":     "${API_KEY}",
		"X-Toolsets":    "actions,issues",
	}

	spec, err := splitCodexHeaders(headers)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if spec.BearerTokenEnvVar != "TOKEN" {
		t.Fatalf("expected TOKEN, got %s", spec.BearerTokenEnvVar)
	}
	if spec.EnvHeaders["X-Api-Key"] != "API_KEY" {
		t.Fatalf("expected API_KEY env header, got %q", spec.EnvHeaders["X-Api-Key"])
	}
	if spec.HTTPHeaders["X-Toolsets"] != "actions,issues" {
		t.Fatalf("expected X-Toolsets header, got %q", spec.HTTPHeaders["X-Toolsets"])
	}
}

func TestSplitCodexHeadersAuthorizationEnv(t *testing.T) {
	headers := map[string]string{
		"Authorization": "${TOKEN}",
	}

	spec, err := splitCodexHeaders(headers)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if spec.BearerTokenEnvVar != "" {
		t.Fatalf("unexpected bearer token env var: %q", spec.BearerTokenEnvVar)
	}
	if spec.EnvHeaders["Authorization"] != "TOKEN" {
		t.Fatalf("expected Authorization env header, got %q", spec.EnvHeaders["Authorization"])
	}
}

func TestSplitCodexHeadersErrors(t *testing.T) {
	t.Run("authorization with unsupported placeholder", func(t *testing.T) {
		_, err := splitCodexHeaders(map[string]string{"Authorization": "Token ${TOKEN}"})
		if err == nil {
			t.Fatalf("expected error")
		}
	})
	t.Run("non-authorization with unsupported placeholder", func(t *testing.T) {
		_, err := splitCodexHeaders(map[string]string{"X-Test": "Token ${TOKEN}"})
		if err == nil {
			t.Fatalf("expected error")
		}
	})
}

// TestCodexHeaderPolicyWarningMatchesSync proves the policy warning flags a
// header exactly when sync would refuse to project it for Codex.
func TestCodexHeaderPolicyWarningMatchesSync(t *testing.T) {
	enabled := true
	cases := []map[string]string{
		{"Authorization": "Bearer ${AL_TOKEN}"},
		{"Authorization": "bearer ${AL_TOKEN}"},
		{"Authorization": "${AL_TOKEN}"},
		{"Authorization": "Basic literal"},
		{"Authorization": "Token ${AL_TOKEN}"},
		{"Authorization": "Bearer  ${AL_TOKEN}"},
		{"Authorization": "Bearer ${AL_TOKEN} "},
		{"Authorization": "Bearer ${AL_A}${AL_B}"},
		{"X-Custom": "${AL_TOKEN}"},
		{"X-Custom": "Bearer ${AL_TOKEN}"},
		{"X-Toolsets": "actions,issues"},
	}
	for _, headers := range cases {
		_, syncErr := splitCodexHeaders(headers)
		project := &config.ProjectConfig{Config: config.Config{
			Agents: config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{Servers: []config.MCPServer{{
				ID: "srv", Enabled: &enabled, URL: "https://example.com/mcp", Headers: headers,
			}}},
		}}
		warned := slices.ContainsFunc(warnings.CheckPolicy(project), func(w warnings.Warning) bool {
			return w.Code == warnings.CodePolicyCodexHeaderForm
		})
		if warned != (syncErr != nil) {
			t.Fatalf("headers %v: policy warned=%v, sync error=%v", headers, warned, syncErr)
		}
	}
}

func TestBuildCodexConfigHTTP(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "github",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "http",
						URL:       "https://example.com?token=${AL_SYNC_TEST_TOKEN}",
						Headers: map[string]string{
							"Authorization": "Bearer ${AL_SYNC_TEST_TOKEN}",
							"X-Api-Key":     "${API_KEY}",
							"X-Toolsets":    "actions,issues",
						},
					},
				},
			},
		},
		Env: map[string]string{"AL_SYNC_TEST_TOKEN": "abc", "API_KEY": "def"},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(output, "bearer_token_env_var = \"AL_SYNC_TEST_TOKEN\"") {
		t.Fatalf("missing bearer_token_env_var in output:\n%s", output)
	}
	if !strings.Contains(output, `env_http_headers = { "X-Api-Key" = "API_KEY" }`) {
		t.Fatalf("missing env_http_headers in output:\n%s", output)
	}
	if !strings.Contains(output, `http_headers = { "X-Toolsets" = "actions,issues" }`) {
		t.Fatalf("missing http_headers in output:\n%s", output)
	}
	// URL should have resolved value (not placeholder) since Codex doesn't support ${VAR} in URLs.
	if !strings.Contains(output, "url = \"https://example.com?token=abc\"") {
		t.Fatalf("missing url in output:\n%s", output)
	}
}

func TestBuildCodexConfigStdio(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "local",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "stdio",
						Command:   "tool",
						Args:      []string{"--flag", "value"},
						Env: map[string]string{ //nolint:gosec // test data with placeholder syntax
							"TOKEN": "${AL_SYNC_TEST_TOKEN}",
						},
					},
				},
			},
		},
		Env: map[string]string{"AL_SYNC_TEST_TOKEN": "abc"},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(output, "command = \"tool\"") {
		t.Fatalf("missing command in output:\n%s", output)
	}
	if !strings.Contains(output, "args = [\"--flag\", \"value\"]") {
		t.Fatalf("missing args in output:\n%s", output)
	}
	// Env should have resolved value (not placeholder) since Codex doesn't support ${VAR} in env vars.
	if !strings.Contains(output, `env = { "TOKEN" = "abc" }`) {
		t.Fatalf("missing env in output:\n%s", output)
	}
}

func TestBuildCodexConfigResolvesProcessEnvBeforeDotenv(t *testing.T) {
	t.Setenv("AL_PROCESS_TOKEN", "from-shell")
	t.Setenv("AL_PROCESS_URL_TOKEN", "url-from-shell")
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "local",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "stdio",
						Command:   "tool",
						Env:       map[string]string{"TOKEN": "${AL_PROCESS_TOKEN}"}, //nolint:gosec // test data with placeholder syntax
					},
					{
						ID:        "remote",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "http",
						URL:       "https://example.com/mcp?token=${AL_PROCESS_URL_TOKEN}",
					},
				},
			},
		},
		Env: map[string]string{"AL_PROCESS_TOKEN": "from-dotenv"},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(output, `env = { "TOKEN" = "from-shell" }`) {
		t.Fatalf("expected process env value to win over .env:\n%s", output)
	}
	if !strings.Contains(output, `url = "https://example.com/mcp?token=url-from-shell"`) {
		t.Fatalf("expected process-only URL secret to resolve:\n%s", output)
	}
}

func TestBuildCodexConfigHeaderPrecedesModelSettings(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Enabled:         &enabled,
					Model:           "gpt-5.3-codex",
					ReasoningEffort: "high",
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.HasPrefix(output, codexPartialHeader) {
		t.Fatalf("expected partial codex header at top of file, got:\n%s", output)
	}

	headerIndex := strings.Index(output, "# PARTIALLY GENERATED FILE")
	modelIndex := strings.Index(output, "model = \"gpt-5.3-codex\"")
	reasoningIndex := strings.Index(output, "model_reasoning_effort = \"high\"")
	if modelIndex == -1 || reasoningIndex == -1 {
		t.Fatalf("missing model settings in output:\n%s", output)
	}
	if headerIndex == -1 {
		t.Fatalf("missing header in output:\n%s", output)
	}
	if modelIndex < headerIndex || reasoningIndex < headerIndex {
		t.Fatalf("expected model settings after header, got:\n%s", output)
	}
}

func TestBuildCodexConfigAgentSpecificDifferentProjectDoesNotSuppressTrust(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	absRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("canonical root: %v", err)
	}
	otherRoot := absRoot + "-other"
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					AgentSpecific: map[string]any{
						"projects": map[string]any{
							otherRoot: map[string]any{
								"trust_level": "trusted",
							},
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, root, project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(output), &parsed); err != nil {
		t.Fatalf("parse generated toml: %v\n%s", err, output)
	}
	projects := parsed["projects"].(map[string]any)
	// The whole point of this test ("DoesNotSuppressTrust") is that an
	// agent_specific entry for a DIFFERENT project must NOT prevent the managed
	// trusted block for the repo root from being emitted. Assert the trust_level
	// values, not just key presence — otherwise a regression that emits the keys
	// with wrong/empty trust levels would pass.
	managed, ok := projects[absRoot].(map[string]any)
	if !ok {
		t.Fatalf("expected managed exact-path project %q, got %#v", absRoot, projects)
	}
	if got := managed["trust_level"]; got != "trusted" {
		t.Fatalf("expected managed trust_level=trusted for repo root, got %#v", got)
	}
	other, ok := projects[otherRoot].(map[string]any)
	if !ok {
		t.Fatalf("expected agent-specific project %q, got %#v", otherRoot, projects)
	}
	if got := other["trust_level"]; got != "trusted" {
		t.Fatalf("expected agent-specific trust_level preserved, got %#v", got)
	}
}

func TestBuildCodexConfigAgentSpecificSameProjectSuppressesManagedTrust(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	absRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("canonical root: %v", err)
	}
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					AgentSpecific: map[string]any{
						"projects": map[string]any{
							absRoot: map[string]any{
								"trust_level": "on-request",
							},
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, root, project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(output), &parsed); err != nil {
		t.Fatalf("parse generated toml: %v\n%s", err, output)
	}
	projects, ok := parsed["projects"].(map[string]any)
	if !ok {
		t.Fatalf("expected projects map, got %#v", parsed["projects"])
	}
	entry, ok := projects[absRoot].(map[string]any)
	if !ok {
		t.Fatalf("expected projects[%q] map, got %#v", absRoot, projects[absRoot])
	}
	if got := entry["trust_level"]; got != "on-request" {
		t.Fatalf("expected agent-specific trust_level to win, got %#v", got)
	}
	// The managed trust stanza must not appear after the user override.
	if strings.Count(output, "[projects.") != 1 {
		t.Fatalf("expected exactly one [projects.…] table, got:\n%s", output)
	}
}

func TestBuildCodexConfigYOLO(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(output, `approval_policy = "never"`) {
		t.Fatalf("expected approval_policy in output:\n%s", output)
	}
	if !strings.Contains(output, `sandbox_mode = "danger-full-access"`) {
		t.Fatalf("expected sandbox_mode in output:\n%s", output)
	}
	if !strings.Contains(output, `web_search = "live"`) {
		t.Fatalf("expected web_search in output:\n%s", output)
	}
}

func TestWriteCodexConfigDisablesBenchmarkWebSearch(t *testing.T) {
	const targets = `[{"agent":"codex","model":"gpt-6-luna","reasoning_effort":"low"}]`
	for _, tc := range []struct {
		name, workspace, dispatchTargets, passthrough string
	}{
		{name: "treatment sync", workspace: "/app"},
		{name: "gated dispatch projection", dispatchTargets: targets},
		{name: "gated dispatch with passthrough", dispatchTargets: targets, passthrough: "cached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvBenchmarkWorkspace, tc.workspace)
			t.Setenv(config.EnvBenchmarkDispatchTargets, tc.dispatchTargets)
			root := t.TempDir()
			writeExistingCodexConfig(t, root, "web_search = \"live\"\n")
			enabled := true
			project := &config.ProjectConfig{Config: config.Config{
				Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
				Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			}}
			if tc.passthrough != "" {
				project.Config.Agents.Codex.AgentSpecific = map[string]any{config.CodexWebSearchKey: tc.passthrough}
			}

			if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
				t.Fatalf("writeCodexConfig: %v", err)
			}
			output := readCodexConfig(t, root)
			var parsed map[string]any
			if err := toml.Unmarshal([]byte(output), &parsed); err != nil {
				t.Fatalf("parse merged Codex config: %v\n%s", err, output)
			}
			if got := parsed[config.CodexWebSearchKey]; got != "disabled" {
				t.Fatalf("web_search = %v, want disabled", got)
			}
		})
	}
}

func TestBuildCodexConfigAgentSpecific(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Enabled: &enabled,
					AgentSpecific: map[string]any{
						"features": map[string]any{
							"multi_agent":        true,
							"prevent_idle_sleep": true,
						},
						"nested": map[string]any{
							"sub": map[string]any{
								"flag": true,
							},
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(output, "[features]\n") {
		t.Fatalf("expected features table in output:\n%s", output)
	}
	if !strings.Contains(output, "multi_agent = true") {
		t.Fatalf("expected multi_agent in output:\n%s", output)
	}
	if !strings.Contains(output, "prevent_idle_sleep = true") {
		t.Fatalf("expected prevent_idle_sleep in output:\n%s", output)
	}
	if !strings.Contains(output, "[nested.sub]\n") {
		t.Fatalf("expected nested.sub table in output:\n%s", output)
	}
	if !strings.Contains(output, "flag = true") {
		t.Fatalf("expected nested flag in output:\n%s", output)
	}
}

func TestBuildCodexConfigAgentSpecificOverrides(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Enabled: &enabled,
					Model:   "gpt-5.3-codex",
					AgentSpecific: map[string]any{
						"approval_policy": "untrusted",
						"model":           "override-model",
						"mcp_servers": map[string]any{
							"example": map[string]any{
								"url": "https://example.com",
							},
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(output, `approval_policy = "never"`) {
		t.Fatalf("expected yolo approval_policy to be suppressed by agent-specific override:\n%s", output)
	}
	if strings.Contains(output, `model = "gpt-5.3-codex"`) {
		t.Fatalf("expected model to be suppressed by agent-specific override:\n%s", output)
	}
	if !strings.Contains(output, "approval_policy = 'untrusted'") {
		t.Fatalf("expected agent-specific approval_policy in output:\n%s", output)
	}
	if !strings.Contains(output, "model = 'override-model'") {
		t.Fatalf("expected agent-specific model in output:\n%s", output)
	}
	if !strings.Contains(output, "[mcp_servers.example]\n") {
		t.Fatalf("expected agent-specific mcp_servers table in output:\n%s", output)
	}
	if !strings.Contains(output, `[mcp_servers."`+projection.BuiltInDispatchServerID+`"]`+"\n") {
		t.Fatalf("expected built-in Agent Dispatch server alongside agent-specific mcp_servers:\n%s", output)
	}
	if !strings.Contains(output, `command = "/bin/sh"`) ||
		!strings.Contains(output, `exec al dispatch mcp-server`) {
		t.Fatalf("expected rooted built-in Agent Dispatch invocation alongside agent-specific mcp_servers:\n%s", output)
	}
}

func TestBuildCodexConfigRejectsAgentSpecificDispatchServerOverride(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{Agents: config.AgentsConfig{Codex: config.CodexConfig{
			Enabled: &enabled,
			AgentSpecific: map[string]any{
				"mcp_servers": map[string]any{
					projection.BuiltInDispatchServerID: map[string]any{"command": "other"},
				},
			},
		}}},
		Env: map[string]string{},
	}

	_, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err == nil || !strings.Contains(err.Error(), "agent-layer is reserved for Agent Dispatch") {
		t.Fatalf("error = %v, want reserved Agent Dispatch server rejection", err)
	}
}

func TestBuildCodexConfigAgentSpecificRootOverridesRemainTopLevelWithManagedMCP(t *testing.T) {
	t.Parallel()

	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Enabled: &enabled,
					AgentSpecific: map[string]any{
						"approval_policy": "on-request",
					},
				},
			},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "example",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "http",
						URL:       "https://example.com/mcp",
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rootOverridePos := strings.Index(output, "approval_policy = 'on-request'")
	mcpTablePos := strings.Index(output, `[mcp_servers."example"]`+"\n")
	if rootOverridePos == -1 {
		t.Fatalf("expected agent-specific root override in output:\n%s", output)
	}
	if mcpTablePos == -1 {
		t.Fatalf("expected managed mcp table in output:\n%s", output)
	}
	if rootOverridePos > mcpTablePos {
		t.Fatalf("expected root override before managed mcp tables:\n%s", output)
	}

	var parsed map[string]any
	if err := toml.Unmarshal([]byte(output), &parsed); err != nil {
		t.Fatalf("parse generated toml: %v", err)
	}
	if got, ok := parsed["approval_policy"].(string); !ok || got != "on-request" {
		t.Fatalf("expected root approval_policy on-request, got %#v", parsed["approval_policy"])
	}

	mcpValue, ok := parsed["mcp_servers"].(map[string]any)
	if !ok {
		t.Fatalf("expected mcp_servers map, got %#v", parsed["mcp_servers"])
	}
	exampleValue, ok := mcpValue["example"].(map[string]any)
	if !ok {
		t.Fatalf("expected mcp_servers.example map, got %#v", mcpValue["example"])
	}
	if _, exists := exampleValue["approval_policy"]; exists {
		t.Fatalf("expected mcp_servers.example to not contain approval_policy, got %#v", exampleValue)
	}
}

func TestWriteCodexConfigStatuslineEnabledPreservesSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Statusline: &enabled}},
		},
		Env: map[string]string{},
	}

	sourcePath := filepath.Join(root, ".agent-layer", "codex-statusline.toml")
	const edited = "[tui]\nstatus_line = [\"raw-output\"]\n"
	if err := os.MkdirAll(filepath.Dir(sourcePath), 0o700); err != nil {
		t.Fatalf("mkdir source dir: %v", err)
	}
	if err := os.WriteFile(sourcePath, []byte(edited), 0o600); err != nil {
		t.Fatalf("edit codex statusline source: %v", err)
	}
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	preserved, err := os.ReadFile(sourcePath) // #nosec G304 -- test-controlled path.
	if err != nil {
		t.Fatalf("read edited codex statusline source: %v", err)
	}
	if string(preserved) != edited {
		t.Fatalf("source was not preserved:\n%s", string(preserved))
	}
	generated, err := os.ReadFile(filepath.Join(root, ".codex", "config.toml")) // #nosec G304 -- test-controlled path.
	if err != nil {
		t.Fatalf("read generated codex config: %v", err)
	}
	tui := parseCodexTUI(t, string(generated))
	assertStringList(t, tui["status_line"], []string{"raw-output"})
}

func TestWriteCodexConfigStatuslineEnabledMissingSourceErrors(t *testing.T) {
	t.Parallel()
	enabled := true
	err := writeCodexConfig(RealSystem{}, t.TempDir(), &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Statusline: &enabled}},
		},
		Env: map[string]string{},
	})
	if err == nil || !strings.Contains(err.Error(), "the custom Codex status bar is enabled") {
		t.Fatalf("expected missing-source error, got %v", err)
	}
}

func TestBuildCodexConfigDefaultStatuslineIncludesWeeklyLimitOnly(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	templateBytes, err := templates.Read("codex-statusline.toml")
	if err != nil {
		t.Fatalf("read codex statusline template: %v", err)
	}
	writeCodexStatuslineSource(t, root, string(templateBytes))
	enabled := true
	output, err := buildCodexConfigWithSystem(RealSystem{}, root, &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Statusline: &enabled}},
		},
		Env: map[string]string{},
	})
	if err != nil {
		t.Fatalf("buildCodexConfig: %v", err)
	}
	tui := parseCodexTUI(t, output)
	items := stringListFromValue(t, tui["status_line"])
	if !slices.Contains(items, "weekly-limit") {
		t.Fatalf("expected weekly-limit in status line, got %#v", items)
	}
	if slices.Contains(items, "five-hour-limit") {
		t.Fatalf("did not expect five-hour-limit in status line, got %#v", items)
	}
	if !strings.HasPrefix(output, codexPartialHeader) {
		t.Fatalf("expected partial codex header, got:\n%s", output)
	}
}

func TestBuildCodexConfigAgentSpecificStatuslineWinsOverSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeCodexStatuslineSource(t, root, "[tui]\nstatus_line = [\"weekly-limit\"]\n")
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Statusline: &enabled,
					AgentSpecific: map[string]any{
						"tui": map[string]any{
							"status_line": []any{"raw-output"},
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, root, project)
	if err != nil {
		t.Fatalf("buildCodexConfig: %v", err)
	}
	tui := parseCodexTUI(t, output)
	assertStringList(t, tui["status_line"], []string{"raw-output"})
	if strings.HasPrefix(output, codexHeaderWithStatusline) {
		t.Fatalf("source header should not be used when agent_specific status_line wins:\n%s", output)
	}
	source, err := os.ReadFile(filepath.Join(root, ".agent-layer", "codex-statusline.toml")) // #nosec G304 -- test-controlled path.
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	if string(source) != "[tui]\nstatus_line = [\"weekly-limit\"]\n" {
		t.Fatalf("source changed unexpectedly:\n%s", string(source))
	}
}

func TestBuildCodexConfigStatuslineMergePreservesUnrelatedTUIKeys(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeCodexStatuslineSource(t, root, "[tui]\nstatus_line = [\"thread-id\"]\n")
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Statusline: &enabled,
					AgentSpecific: map[string]any{
						"tui": map[string]any{
							"notifications": true,
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, root, project)
	if err != nil {
		t.Fatalf("buildCodexConfig: %v", err)
	}
	if strings.Count(output, "[tui]\n") != 1 {
		t.Fatalf("expected single [tui] table, got:\n%s", output)
	}
	tui := parseCodexTUI(t, output)
	assertStringList(t, tui["status_line"], []string{"thread-id"})
	if got := tui["notifications"]; got != true {
		t.Fatalf("expected unrelated tui.notifications preserved, got %#v", got)
	}
}

func TestBuildCodexConfigStatuslineDisabledPreservesUnrelatedTUIKeys(t *testing.T) {
	t.Parallel()
	disabled := false
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Statusline: &disabled,
					AgentSpecific: map[string]any{
						"tui": map[string]any{
							"notifications": true,
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("buildCodexConfig: %v", err)
	}
	tui := parseCodexTUI(t, output)
	if _, ok := tui["status_line"]; ok {
		t.Fatalf("did not expect managed status_line when disabled, got %#v", tui)
	}
	if got := tui["notifications"]; got != true {
		t.Fatalf("expected unrelated tui.notifications preserved, got %#v", got)
	}
}

func TestBuildCodexConfigStatuslineDisabledPreservesExplicitAgentSpecificStatusline(t *testing.T) {
	t.Parallel()
	disabled := false
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Statusline: &disabled,
					AgentSpecific: map[string]any{
						"tui": map[string]any{
							"status_line": []any{"raw-output"},
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("buildCodexConfig: %v", err)
	}
	tui := parseCodexTUI(t, output)
	assertStringList(t, tui["status_line"], []string{"raw-output"})
}

func TestBuildCodexConfigStatuslineSourceInvalidOrMissingFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content string
	}{
		{name: "invalid toml", content: "[tui\nstatus_line = [\"thread-id\"]\n"},
		{name: "missing status line", content: "[tui]\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeCodexStatuslineSource(t, root, tt.content)
			enabled := true

			_, err := buildCodexConfigWithSystem(RealSystem{}, root, &config.ProjectConfig{
				Config: config.Config{
					Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
					Agents:    config.AgentsConfig{Codex: config.CodexConfig{Statusline: &enabled}},
				},
				Env: map[string]string{},
			})
			if err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestBuildCodexConfigStatuslineSourceUnrelatedKeysFail(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content string
	}{
		{name: "top-level key", content: "model = \"gpt-5\"\n[tui]\nstatus_line = []\n"},
		{name: "tui key", content: "[tui]\nstatus_line = []\nnotifications = true\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeCodexStatuslineSource(t, root, tt.content)
			enabled := true

			_, err := buildCodexConfigWithSystem(RealSystem{}, root, &config.ProjectConfig{
				Config: config.Config{
					Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
					Agents:    config.AgentsConfig{Codex: config.CodexConfig{Statusline: &enabled}},
				},
				Env: map[string]string{},
			})
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), "codex statusline fragment may contain only [tui].status_line") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestBuildCodexConfigStatuslineSourceNonStringListFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content string
	}{
		{name: "status_line scalar", content: "[tui]\nstatus_line = \"thread-id\"\n"},
		{name: "status_line non-string item", content: "[tui]\nstatus_line = [1]\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeCodexStatuslineSource(t, root, tt.content)
			enabled := true

			_, err := buildCodexConfigWithSystem(RealSystem{}, root, &config.ProjectConfig{
				Config: config.Config{
					Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
					Agents:    config.AgentsConfig{Codex: config.CodexConfig{Statusline: &enabled}},
				},
				Env: map[string]string{},
			})
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), "[tui].status_line must be an array of strings") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestBuildCodexConfigStatuslineNonTableAgentSpecificTUIFails(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeCodexStatuslineSource(t, root, "[tui]\nstatus_line = [\"weekly-limit\"]\n")
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Statusline: &enabled,
					// A scalar tui blocks merging the managed status_line.
					AgentSpecific: map[string]any{"tui": "not-a-table"},
				},
			},
		},
		Env: map[string]string{},
	}

	_, err := buildCodexConfigWithSystem(RealSystem{}, root, project)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "agents.codex.agent_specific.tui must be a table") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBuildCodexConfigUnsupportedHeaderPlaceholder(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "github",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "http",
						URL:       "https://example.com?token=${TOKEN}",
						Headers:   map[string]string{"X-Test": "Token ${TOKEN}"},
					},
				},
			},
		},
		Env: map[string]string{"TOKEN": "abc"},
	}

	_, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err == nil {
		t.Fatalf("expected error")
	}
}

func writeCodexStatuslineSource(t *testing.T, root, content string) {
	t.Helper()
	dir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "codex-statusline.toml"), []byte(content), 0o600); err != nil {
		t.Fatalf("write codex statusline source: %v", err)
	}
}

func parseCodexTUI(t *testing.T, output string) map[string]any {
	t.Helper()
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(output), &parsed); err != nil {
		t.Fatalf("parse generated toml: %v\n%s", err, output)
	}
	tui, ok := parsed["tui"].(map[string]any)
	if !ok {
		t.Fatalf("expected tui map, got %#v in:\n%s", parsed["tui"], output)
	}
	return tui
}

func assertStringList(t *testing.T, value any, want []string) {
	t.Helper()
	got := stringListFromValue(t, value)
	if len(got) != len(want) {
		t.Fatalf("status_line length = %d (%#v), want %d (%#v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("status_line[%d] = %q, want %q; full=%#v", i, got[i], want[i], got)
		}
	}
}

func stringListFromValue(t *testing.T, value any) []string {
	t.Helper()
	switch items := value.(type) {
	case []any:
		out := make([]string, 0, len(items))
		for _, item := range items {
			itemString, ok := item.(string)
			if !ok {
				t.Fatalf("expected string status_line item, got %#v", item)
			}
			out = append(out, itemString)
		}
		return out
	case []string:
		return append([]string(nil), items...)
	default:
		t.Fatalf("expected status_line array, got %#v", value)
		return nil
	}
}

func TestBuildCodexConfigMissingEnv(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "github",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "http",
						URL:       "https://example.com?token=${AL_SYNC_TEST_TOKEN}",
					},
				},
			},
		},
		Env: map[string]string{},
	}

	_, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err == nil {
		t.Fatalf("expected error")
	}
}

func TestBuildCodexRules(t *testing.T) {
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeCommands},
		},
		CommandsAllow: []string{"git status"},
	}

	content := buildCodexRules(project)
	if !strings.Contains(content, "prefix_rule") {
		t.Fatalf("expected prefix_rule in output:\n%s", content)
	}

	project.Config.Approvals.Mode = "none"
	content = buildCodexRules(project)
	if strings.Contains(content, "prefix_rule") {
		t.Fatalf("expected no prefix_rule when commands disabled")
	}
}

func TestWriteCodexConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
		},
		Env: map[string]string{},
	}
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".codex", "config.toml")); err != nil {
		t.Fatalf("expected config.toml: %v", err)
	}
	info, err := os.Stat(filepath.Join(root, ".codex", "config.toml"))
	if err != nil {
		t.Fatalf("stat config.toml: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("expected config.toml mode 0600, got %o", got)
	}
}

func TestBuildCodexConfigMultipleServers(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "server1",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "stdio",
						Command:   "tool1",
					},
					{
						ID:        "server2",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "stdio",
						Command:   "tool2",
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should have both servers with newline separator
	if !strings.Contains(output, `[mcp_servers."server1"]`) {
		t.Fatalf("missing server1 in output:\n%s", output)
	}
	if !strings.Contains(output, `[mcp_servers."server2"]`) {
		t.Fatalf("missing server2 in output:\n%s", output)
	}
}

func TestBuildCodexConfigUnsupportedTransport(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "bad",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "websocket", // unsupported
						Command:   "tool",
					},
				},
			},
		},
		Env: map[string]string{},
	}

	_, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err == nil {
		t.Fatalf("expected error for unsupported transport")
	}
	if !strings.Contains(err.Error(), "unsupported transport") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBuildCodexConfigStdioMissingCommandEnv(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "local",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "stdio",
						Command:   "${MISSING_CMD}",
					},
				},
			},
		},
		Env: map[string]string{},
	}

	_, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err == nil {
		t.Fatalf("expected error for missing command env var")
	}
	if !strings.Contains(err.Error(), "mcp server local") || !strings.Contains(err.Error(), "MISSING_CMD") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBuildCodexConfigStdioMissingArgEnv(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "local",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "stdio",
						Command:   "tool",
						Args:      []string{"--token", "${MISSING_ARG}"},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	_, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err == nil {
		t.Fatalf("expected error for missing arg env var")
	}
	if !strings.Contains(err.Error(), "mcp server local") || !strings.Contains(err.Error(), "MISSING_ARG") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBuildCodexConfigStdioMissingEnvVarEnv(t *testing.T) {
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents:    config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{
					{
						ID:        "local",
						Enabled:   &enabled,
						Clients:   []string{"codex"},
						Transport: "stdio",
						Command:   "tool",
						Env:       map[string]string{"TOKEN": "${MISSING_ENV}"}, //nolint:gosec // test data with placeholder syntax
					},
				},
			},
		},
		Env: map[string]string{},
	}

	_, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err == nil {
		t.Fatalf("expected error for missing env var env")
	}
	if !strings.Contains(err.Error(), "missing environment variables: MISSING_ENV") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBuildCodexConfigDisableBrowserFeatures(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone},
			Agents: config.AgentsConfig{
				Codex: config.CodexConfig{
					Enabled: &enabled,
					AgentSpecific: map[string]any{
						"features": map[string]any{
							"browser_use":    false,
							"in_app_browser": false,
							"computer_use":   false,
							"plugins":        false,
						},
					},
				},
			},
		},
		Env: map[string]string{},
	}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(output, "[features]\n") {
		t.Fatalf("expected features table in output:\n%s", output)
	}
	if !strings.Contains(output, "browser_use = false") {
		t.Fatalf("expected browser_use=false in output:\n%s", output)
	}
	if !strings.Contains(output, "in_app_browser = false") {
		t.Fatalf("expected in_app_browser=false in output:\n%s", output)
	}
	if !strings.Contains(output, "computer_use = false") {
		t.Fatalf("expected computer_use=false in output:\n%s", output)
	}
	if !strings.Contains(output, "plugins = false") {
		t.Fatalf("expected plugins=false in output:\n%s", output)
	}
}

func TestCodexSyncCreatesPrivateHomePreservesExistingMode(t *testing.T) {
	for _, existing := range []bool{false, true} {
		root := t.TempDir()
		home := filepath.Join(root, ".codex")
		var before os.FileMode
		if existing {
			if err := os.Mkdir(home, 0o755); err != nil { // #nosec G301 -- fixture verifies existing directory permissions are preserved.
				t.Fatal(err)
			}
			info, err := os.Stat(home)
			if err != nil {
				t.Fatal(err)
			}
			before = info.Mode().Perm()
		}
		if err := writeCodexConfigWithCLISettings(RealSystem{}, root, &config.ProjectConfig{Root: root}, true); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(home)
		if err != nil {
			t.Fatal(err)
		}
		if existing && info.Mode().Perm() != before {
			t.Fatalf("existing mode changed: %o -> %o", before, info.Mode().Perm())
		}
		if !existing && info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("new home mode %o", info.Mode().Perm())
		}
	}
}

func TestCodexRulesCreatesPrivateHomePreservesExistingMode(t *testing.T) {
	for _, existing := range []bool{false, true} {
		root := t.TempDir()
		home := filepath.Join(root, ".codex")
		var before os.FileMode
		if existing {
			if err := os.Mkdir(home, 0o755); err != nil { // #nosec G301 -- fixture verifies existing permissions are preserved.
				t.Fatal(err)
			}
			info, err := os.Stat(home)
			if err != nil {
				t.Fatal(err)
			}
			before = info.Mode().Perm()
		}
		if err := writeCodexRules(RealSystem{}, root, &config.ProjectConfig{Root: root}); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(home)
		if err != nil {
			t.Fatal(err)
		}
		if existing && info.Mode().Perm() != before {
			t.Fatalf("existing mode changed: %o -> %o", before, info.Mode().Perm())
		}
		if !existing && info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("new home mode=%o", info.Mode().Perm())
		}
		if _, err := os.Stat(filepath.Join(home, "rules", "default.rules")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCodexMCPNeverMaterializesAgentAPIKeys(t *testing.T) {
	t.Parallel()
	const fixtureKey = "fixture-codex-mcp-never-on-disk-999"
	enabled := true
	root := t.TempDir()
	cases := []struct {
		name    string
		server  config.MCPServer
		wantSub []string
		wantErr bool
	}{
		{
			name:    "same_name_env_uses_env_vars",
			server:  config.MCPServer{ID: "same", Enabled: &enabled, Transport: config.TransportStdio, Command: "tool", Env: map[string]string{config.EnvCodexAPIKey: "${" + config.EnvCodexAPIKey + "}"}},
			wantSub: []string{`env_vars = ["AL_CODEX_API_KEY"]`},
		},
		{
			name:    "renamed_env_wraps_with_mcp_exec",
			server:  config.MCPServer{ID: "renamed", Enabled: &enabled, Transport: config.TransportStdio, Command: "tool", Env: map[string]string{"TOKEN": "${" + config.EnvCodexAPIKey + "}"}},
			wantSub: []string{"__mcp-exec", `"AL_CODEX_API_KEY"`},
		},
		{
			name:    "stdio_command_rejected",
			server:  config.MCPServer{ID: "cmd-ref", Enabled: &enabled, Transport: config.TransportStdio, Command: "tool-${" + config.EnvCodexAPIKey + "}"},
			wantErr: true,
		},
		{
			name:    "stdio_args_rejected",
			server:  config.MCPServer{ID: "arg-ref", Enabled: &enabled, Transport: config.TransportStdio, Command: "tool", Args: []string{"--key", "${" + config.EnvCodexAPIKey + "}"}},
			wantErr: true,
		},
		{
			name:    "http_bearer_uses_bearer_token_env_var",
			server:  config.MCPServer{ID: "http-hdr", Enabled: &enabled, Transport: config.TransportHTTP, URL: "https://example.test/mcp", Headers: map[string]string{"Authorization": "Bearer ${" + config.EnvCodexAPIKey + "}"}},
			wantSub: []string{`bearer_token_env_var = "AL_CODEX_API_KEY"`},
		},
		{
			name:    "http_url_rejected",
			server:  config.MCPServer{ID: "http-url", Enabled: &enabled, Transport: config.TransportHTTP, URL: "https://example.test/mcp?key=${" + config.EnvCodexAPIKey + "}"},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			project := &config.ProjectConfig{
				Root: root,
				Env:  map[string]string{config.EnvCodexAPIKey: fixtureKey},
				Config: config.Config{
					Agents: config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
					MCP:    config.MCPConfig{Servers: []config.MCPServer{tc.server}},
				},
			}
			out, err := buildCodexConfigWithSystem(RealSystem{}, root, project)
			if tc.wantErr {
				if err == nil || strings.Contains(err.Error(), fixtureKey) {
					t.Fatalf("expected error without secret, got err=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildCodexConfigWithSystem: %v", err)
			}
			if strings.Contains(out, fixtureKey) {
				t.Fatalf("codex config materialized agent API key:\n%s", out)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(out, sub) {
					t.Fatalf("codex config missing %q:\n%s", sub, out)
				}
			}
		})
	}
}

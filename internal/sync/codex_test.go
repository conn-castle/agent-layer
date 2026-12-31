package sync

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

// codexProject returns a project whose servers are enabled for Codex only.
func codexProject(mode string, codex config.CodexConfig, servers ...config.MCPServer) *config.ProjectConfig {
	for i := range servers {
		servers[i].Enabled = new(true)
		servers[i].Clients = []string{"codex"}
	}
	return &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: mode},
			Agents:    config.AgentsConfig{Codex: codex},
			MCP:       config.MCPConfig{Servers: servers},
		},
		Env: map[string]string{"AL_SYNC_TEST_TOKEN": "abc", "API_KEY": "def"},
	}
}

func TestSplitCodexHeaders(t *testing.T) {
	for name, tc := range map[string]struct {
		headers map[string]string
		want    codexHeaderSpec
		wantErr bool
	}{
		"mixed": {
			headers: map[string]string{"Authorization": "Bearer ${TOKEN}", "X-Api-Key": "${API_KEY}", "X-Toolsets": "actions,issues"},
			want: codexHeaderSpec{
				BearerTokenEnvVar: "TOKEN",
				EnvHeaders:        map[string]string{"X-Api-Key": "API_KEY"},
				HTTPHeaders:       map[string]string{"X-Toolsets": "actions,issues"},
			},
		},
		"authorization env": {
			headers: map[string]string{"Authorization": "${TOKEN}"},
			want:    codexHeaderSpec{EnvHeaders: map[string]string{"Authorization": "TOKEN"}},
		},
		"authorization with unsupported placeholder":     {headers: map[string]string{"Authorization": "Token ${TOKEN}"}, wantErr: true},
		"non-authorization with unsupported placeholder": {headers: map[string]string{"X-Test": "Token ${TOKEN}"}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			spec, err := splitCodexHeaders(tc.headers)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, spec)
		})
	}
}

// TestCodexHeaderPolicyWarningMatchesSync proves the policy warning flags a
// header exactly when sync would refuse to project it for Codex.
func TestCodexHeaderPolicyWarningMatchesSync(t *testing.T) {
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
		project := codexProject("", config.CodexConfig{Enabled: new(true)}, config.MCPServer{ID: "srv", URL: "https://example.com/mcp", Headers: headers})
		warned := slices.ContainsFunc(warnings.CheckPolicy(project), func(w warnings.Warning) bool {
			return w.Code == warnings.CodePolicyCodexHeaderForm
		})
		if warned != (syncErr != nil) {
			t.Fatalf("headers %v: policy warned=%v, sync error=%v", headers, warned, syncErr)
		}
	}
}

func TestBuildCodexConfig(t *testing.T) {
	t.Parallel()
	const none, all, yolo = config.ApprovalModeNone, config.ApprovalModeAll, config.ApprovalModeYOLO
	enabled := config.CodexConfig{Enabled: new(true)}
	withAgentSpecific := func(agentSpecific map[string]any) config.CodexConfig {
		return config.CodexConfig{Enabled: new(true), Model: "gpt-5.3-codex", AgentSpecific: agentSpecific}
	}
	for _, tc := range []struct {
		name    string
		project *config.ProjectConfig
		want    []string
		absent  []string
	}{
		{
			name: "http",
			project: codexProject(all, enabled, config.MCPServer{
				ID: "github", Transport: "http", URL: "https://example.com?token=${AL_SYNC_TEST_TOKEN}",
				Headers: map[string]string{
					"Authorization": "Bearer ${AL_SYNC_TEST_TOKEN}",
					"X-Api-Key":     "${API_KEY}",
					"X-Toolsets":    "actions,issues",
				},
			}),
			want: []string{
				`bearer_token_env_var = "AL_SYNC_TEST_TOKEN"`,
				`env_http_headers = { "X-Api-Key" = "API_KEY" }`,
				`http_headers = { "X-Toolsets" = "actions,issues" }`,
				// Codex does not expand ${VAR} in URLs.
				`url = "https://example.com?token=abc"`,
			},
		},
		{
			name: "stdio",
			project: codexProject(all, enabled, config.MCPServer{
				ID: "local", Transport: "stdio", Command: "tool", Args: []string{"--flag", "value"},
				Env: map[string]string{"TOKEN": "${AL_SYNC_TEST_TOKEN}"}, //nolint:gosec // test data with placeholder syntax
			}),
			// Codex does not expand ${VAR} in env values.
			want: []string{`command = "tool"`, `args = ["--flag", "value"]`, `env = { "TOKEN" = "abc" }`},
		},
		{
			name: "multiple servers",
			project: codexProject(all, enabled,
				config.MCPServer{ID: "server1", Transport: "stdio", Command: "tool1"},
				config.MCPServer{ID: "server2", Transport: "stdio", Command: "tool2"}),
			want: []string{`[mcp_servers."server1"]`, `[mcp_servers."server2"]`},
		},
		{
			name:    "model settings",
			project: codexProject(none, config.CodexConfig{Enabled: new(true), Model: "gpt-5.3-codex", ReasoningEffort: "high"}),
			want:    []string{`model = "gpt-5.3-codex"`, `model_reasoning_effort = "high"`},
		},
		{
			name:    "yolo",
			project: codexProject(yolo, enabled),
			want:    []string{`approval_policy = "never"`, `sandbox_mode = "danger-full-access"`, `web_search = "live"`},
		},
		{
			name: "agent_specific tables",
			project: codexProject(none, withAgentSpecific(map[string]any{
				"features": map[string]any{"multi_agent": true, "prevent_idle_sleep": true},
				"nested":   map[string]any{"sub": map[string]any{"flag": true}},
			})),
			want: []string{"[features]\n", "multi_agent = true", "prevent_idle_sleep = true", "[nested.sub]\n", "flag = true"},
		},
		{
			name: "agent_specific disables browser features",
			project: codexProject(none, withAgentSpecific(map[string]any{
				"features": map[string]any{"browser_use": false, "in_app_browser": false, "computer_use": false, "plugins": false},
			})),
			want: []string{"[features]\n", "browser_use = false", "in_app_browser = false", "computer_use = false", "plugins = false"},
		},
		{
			name: "agent_specific overrides",
			project: codexProject(yolo, withAgentSpecific(map[string]any{
				"approval_policy": "untrusted",
				"model":           "override-model",
				"mcp_servers":     map[string]any{"example": map[string]any{"url": "https://example.com"}},
			})),
			want: []string{
				"approval_policy = 'untrusted'",
				"model = 'override-model'",
				"[mcp_servers.example]\n",
				`[mcp_servers."` + projection.BuiltInDispatchServerID + `"]` + "\n",
				`command = "/bin/sh"`,
				`exec al dispatch mcp-server`,
			},
			absent: []string{`approval_policy = "never"`, `model = "gpt-5.3-codex"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), tc.project)
			require.NoError(t, err)
			// The header stays first, ahead of every managed setting.
			require.True(t, strings.HasPrefix(output, codexPartialHeader), output)
			body := strings.TrimPrefix(output, codexPartialHeader)
			for _, want := range tc.want {
				require.Contains(t, body, want)
			}
			for _, absent := range tc.absent {
				require.NotContains(t, body, absent)
			}
		})
	}
}

func TestBuildCodexConfigErrors(t *testing.T) {
	t.Parallel()
	const weeklyLimit = "[tui]\nstatus_line = [\"weekly-limit\"]\n"
	server := func(server config.MCPServer) *config.ProjectConfig {
		return codexProject(config.ApprovalModeAll, config.CodexConfig{Enabled: new(true)}, server)
	}
	statusline := func(agentSpecific map[string]any) *config.ProjectConfig {
		return codexProject(config.ApprovalModeNone, config.CodexConfig{Statusline: new(true), AgentSpecific: agentSpecific})
	}
	const onlyStatusline = "codex statusline fragment may contain only [tui].status_line"
	const stringArray = "[tui].status_line must be an array of strings"
	for _, tc := range []struct {
		name    string
		project *config.ProjectConfig
		source  string
		want    []string
	}{
		{
			name:    "unsupported header placeholder",
			project: server(config.MCPServer{ID: "github", Transport: "http", URL: "https://example.com", Headers: map[string]string{"X-Test": "Token ${AL_SYNC_TEST_TOKEN}"}}),
			want:    []string{"X-Test"},
		},
		{
			name:    "missing URL env",
			project: server(config.MCPServer{ID: "github", Transport: "http", URL: "https://example.com?token=${MISSING_TOKEN}"}),
			want:    []string{"MISSING_TOKEN"},
		},
		{
			name:    "unsupported transport",
			project: server(config.MCPServer{ID: "bad", Transport: "websocket", Command: "tool"}),
			want:    []string{"unsupported transport"},
		},
		{
			name:    "missing command env",
			project: server(config.MCPServer{ID: "local", Transport: "stdio", Command: "${MISSING_CMD}"}),
			want:    []string{"mcp server local", "MISSING_CMD"},
		},
		{
			name:    "missing arg env",
			project: server(config.MCPServer{ID: "local", Transport: "stdio", Command: "tool", Args: []string{"--token", "${MISSING_ARG}"}}),
			want:    []string{"mcp server local", "MISSING_ARG"},
		},
		{
			name:    "missing env value",
			project: server(config.MCPServer{ID: "local", Transport: "stdio", Command: "tool", Env: map[string]string{"TOKEN": "${MISSING_ENV}"}}), //nolint:gosec // test data with placeholder syntax
			want:    []string{"missing environment variables: MISSING_ENV"},
		},
		{
			name: "reserved dispatch server override",
			project: codexProject("", config.CodexConfig{Enabled: new(true), AgentSpecific: map[string]any{
				"mcp_servers": map[string]any{projection.BuiltInDispatchServerID: map[string]any{"command": "other"}},
			}}),
			want: []string{"agent-layer is reserved for Agent Dispatch"},
		},
		{name: "statusline source missing", project: statusline(nil), want: []string{"the custom Codex status bar is enabled"}},
		{name: "statusline source invalid toml", project: statusline(nil), source: "[tui\nstatus_line = [\"thread-id\"]\n", want: []string{"codex-statusline.toml"}},
		{name: "statusline source without status_line", project: statusline(nil), source: "[tui]\n", want: []string{"status_line"}},
		{name: "statusline source top-level key", project: statusline(nil), source: "model = \"gpt-5\"\n[tui]\nstatus_line = []\n", want: []string{onlyStatusline}},
		{name: "statusline source tui key", project: statusline(nil), source: "[tui]\nstatus_line = []\nnotifications = true\n", want: []string{onlyStatusline}},
		{name: "statusline source scalar", project: statusline(nil), source: "[tui]\nstatus_line = \"thread-id\"\n", want: []string{stringArray}},
		{name: "statusline source non-string item", project: statusline(nil), source: "[tui]\nstatus_line = [1]\n", want: []string{stringArray}},
		{
			// A scalar tui blocks merging the managed status_line.
			name:    "agent_specific tui scalar",
			project: statusline(map[string]any{"tui": "not-a-table"}),
			source:  weeklyLimit,
			want:    []string{"agents.codex.agent_specific.tui must be a table"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if tc.source != "" {
				writeCodexStatuslineSource(t, root, tc.source)
			}
			err := writeCodexConfig(RealSystem{}, root, tc.project)
			for _, want := range tc.want {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

func TestBuildCodexConfigResolvesProcessEnvBeforeDotenv(t *testing.T) {
	t.Setenv("AL_PROCESS_TOKEN", "from-shell")
	t.Setenv("AL_PROCESS_URL_TOKEN", "url-from-shell")
	project := codexProject(config.ApprovalModeAll, config.CodexConfig{Enabled: new(true)},
		config.MCPServer{ID: "local", Transport: "stdio", Command: "tool", Env: map[string]string{"TOKEN": "${AL_PROCESS_TOKEN}"}}, //nolint:gosec // test data with placeholder syntax
		config.MCPServer{ID: "remote", Transport: "http", URL: "https://example.com/mcp?token=${AL_PROCESS_URL_TOKEN}"},
	)
	project.Env = map[string]string{"AL_PROCESS_TOKEN": "from-dotenv"}

	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), project)
	require.NoError(t, err)
	require.Contains(t, output, `env = { "TOKEN" = "from-shell" }`)
	require.Contains(t, output, `url = "https://example.com/mcp?token=url-from-shell"`)
}

// Only an agent_specific entry for this exact project replaces managed trust.
func TestBuildCodexConfigAgentSpecificProjectTrust(t *testing.T) {
	for name, tc := range map[string]struct {
		suffix, level string
		want          func(root string) map[string]any
	}{
		"different project": {suffix: "-other", level: "trusted", want: func(root string) map[string]any {
			return map[string]any{
				root:            map[string]any{"trust_level": "trusted"},
				root + "-other": map[string]any{"trust_level": "trusted"},
			}
		}},
		"same project": {level: "on-request", want: func(root string) map[string]any {
			return map[string]any{root: map[string]any{"trust_level": "on-request"}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "repo")
			require.NoError(t, os.Mkdir(root, 0o700))
			absRoot, err := filepath.EvalSymlinks(root)
			require.NoError(t, err)
			project := codexProject(config.ApprovalModeNone, config.CodexConfig{AgentSpecific: map[string]any{
				"projects": map[string]any{absRoot + tc.suffix: map[string]any{"trust_level": tc.level}},
			}})
			output, err := buildCodexConfigWithSystem(RealSystem{}, root, project)
			require.NoError(t, err)
			require.Equal(t, tc.want(absRoot), parseCodexConfig(t, output)["projects"])
			require.Equal(t, len(tc.want(absRoot)), strings.Count(output, "[projects."), output)
		})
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
			project := codexProject(config.ApprovalModeYOLO, config.CodexConfig{Enabled: new(true)})
			if tc.passthrough != "" {
				project.Config.Agents.Codex.AgentSpecific = map[string]any{config.CodexWebSearchKey: tc.passthrough}
			}

			require.NoError(t, writeCodexConfig(RealSystem{}, root, project))
			require.Equal(t, "disabled", parseCodexConfig(t, readCodexConfig(t, root))[config.CodexWebSearchKey])
		})
	}
}

func TestBuildCodexConfigAgentSpecificRootOverridesRemainTopLevelWithManagedMCP(t *testing.T) {
	t.Parallel()
	output, err := buildCodexConfigWithSystem(RealSystem{}, t.TempDir(), codexProject(
		config.ApprovalModeYOLO,
		config.CodexConfig{Enabled: new(true), AgentSpecific: map[string]any{"approval_policy": "on-request"}},
		config.MCPServer{ID: "example", Transport: "http", URL: "https://example.com/mcp"},
	))
	require.NoError(t, err)
	parsed := parseCodexConfig(t, output)
	require.Equal(t, "on-request", parsed["approval_policy"])
	servers := parsed["mcp_servers"].(map[string]any)
	require.Contains(t, servers, "example")
	require.NotContains(t, servers["example"], "approval_policy")
}

func TestWriteCodexConfigStatusline(t *testing.T) {
	t.Parallel()
	template, err := templates.Read("codex-statusline.toml")
	require.NoError(t, err)
	templateTUI := parseCodexConfig(t, string(template))["tui"].(map[string]any)
	require.Contains(t, templateTUI["status_line"], "weekly-limit")
	require.NotContains(t, templateTUI["status_line"], "five-hour-limit")
	rawOutput := map[string]any{"status_line": []any{"raw-output"}}
	notifications := map[string]any{"notifications": true}
	for _, tc := range []struct {
		name          string
		enabled       bool
		source        string
		agentSpecific map[string]any
		want          map[string]any
	}{
		{name: "source", enabled: true, source: "[tui]\nstatus_line = [\"raw-output\"]\n", want: rawOutput},
		{name: "default template", enabled: true, source: string(template), want: templateTUI},
		{name: "agent_specific wins over source", enabled: true, source: "[tui]\nstatus_line = [\"weekly-limit\"]\n", agentSpecific: rawOutput, want: rawOutput},
		{
			name: "merge preserves unrelated tui keys", enabled: true, source: "[tui]\nstatus_line = [\"thread-id\"]\n",
			agentSpecific: notifications, want: map[string]any{"status_line": []any{"thread-id"}, "notifications": true},
		},
		{name: "disabled preserves unrelated tui keys", agentSpecific: notifications, want: notifications},
		{name: "disabled preserves agent_specific status_line", agentSpecific: rawOutput, want: rawOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			codex := config.CodexConfig{Statusline: &tc.enabled}
			if tc.agentSpecific != nil {
				codex.AgentSpecific = map[string]any{"tui": tc.agentSpecific}
			}
			if tc.source != "" {
				writeCodexStatuslineSource(t, root, tc.source)
			}
			require.NoError(t, writeCodexConfig(RealSystem{}, root, codexProject(config.ApprovalModeNone, codex)))

			output := readCodexConfig(t, root)
			require.True(t, strings.HasPrefix(output, codexPartialHeader), output)
			require.Equal(t, tc.want, parseCodexConfig(t, output)["tui"])
			if tc.source != "" {
				require.Equal(t, tc.source, readFileForTest(t, filepath.Join(root, ".agent-layer", "codex-statusline.toml")))
			}
		})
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

func TestBuildCodexRules(t *testing.T) {
	project := codexProject(config.ApprovalModeCommands, config.CodexConfig{})
	project.CommandsAllow = []string{"git status"}
	require.Contains(t, buildCodexRules(project), "prefix_rule")

	project.Config.Approvals.Mode = config.ApprovalModeNone
	require.NotContains(t, buildCodexRules(project), "prefix_rule")
}

func TestWriteCodexConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, writeCodexConfig(RealSystem{}, root, codexProject(config.ApprovalModeNone, config.CodexConfig{})))
	info, err := os.Stat(filepath.Join(root, ".codex", "config.toml"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestCodexWritersCreatePrivateHomePreserveExistingMode(t *testing.T) {
	for _, tc := range []struct {
		output string
		write  func(system, string, *config.ProjectConfig) error
	}{
		{"config.toml", writeCodexConfig},
		{filepath.Join("rules", "default.rules"), writeCodexRules},
	} {
		for _, existing := range []bool{false, true} {
			root := t.TempDir()
			home := filepath.Join(root, ".codex")
			var before os.FileMode
			if existing {
				require.NoError(t, os.Mkdir(home, 0o755)) // #nosec G301 -- fixture verifies existing directory permissions are preserved.
				info, err := os.Stat(home)
				require.NoError(t, err)
				before = info.Mode().Perm()
			}
			require.NoError(t, tc.write(RealSystem{}, root, &config.ProjectConfig{Root: root}))
			info, err := os.Stat(home)
			require.NoError(t, err)
			if existing {
				require.Equal(t, before, info.Mode().Perm(), tc.output)
			} else {
				require.Zero(t, info.Mode().Perm()&0o077, tc.output)
			}
			require.FileExists(t, filepath.Join(home, tc.output))
		}
	}
}

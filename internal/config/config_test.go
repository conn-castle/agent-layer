package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// parseConfigFile reads and parses a config.toml at path, mirroring the
// production read+parse path (LoadConfigFS -> ParseConfig) used by callers.
func parseConfigFile(t *testing.T, path string) (*Config, error) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-controlled path under t.TempDir().
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	return ParseConfig(data, path)
}

func TestLoadConfigValid(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	content := `
[approvals]
mode = "all"

[dispatch]
max_depth = 2

[notifications]
chime = true

[agents.antigravity]
enabled = true

[agents.claude]
enabled = true

[agents.claude_vscode]
enabled = true

[agents.codex]
enabled = true
model = "gpt-5.3-codex"
reasoning_effort = "high"
local_config_dir = true

[agents.vscode]
enabled = true

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false

[mcp]
[[mcp.servers]]
id = "local"
enabled = false
transport = "stdio"
command = "tool"

[[mcp.servers]]
id = "oauth"
enabled = true
transport = "http"
url = "https://example.com/mcp"
auth = "oauth"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := parseConfigFile(t, path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Approvals.Mode != ApprovalModeAll {
		t.Fatalf("unexpected approvals mode: %s", cfg.Approvals.Mode)
	}
	if cfg.Agents.Antigravity.Enabled == nil || !*cfg.Agents.Antigravity.Enabled {
		t.Fatalf("expected antigravity enabled")
	}
	if cfg.Agents.Codex.LocalConfigDir == nil || !*cfg.Agents.Codex.LocalConfigDir {
		t.Fatalf("expected codex local_config_dir true")
	}
	if cfg.Dispatch.MaxDepth == nil || *cfg.Dispatch.MaxDepth != 2 {
		t.Fatalf("unexpected dispatch max_depth: %#v", cfg.Dispatch.MaxDepth)
	}
	if got := DispatchMaxDepth(*cfg); got != 2 {
		t.Fatalf("DispatchMaxDepth = %d, want 2", got)
	}
	if !NotificationsChimeEnabled(*cfg) {
		t.Fatal("expected notifications chime to be enabled")
	}
	if len(cfg.MCP.Servers) != 2 || cfg.MCP.Servers[1].Auth != MCPAuthOAuth {
		t.Fatalf("expected OAuth MCP auth mode to load, got %#v", cfg.MCP.Servers)
	}
}

func TestDispatchMaxDepthDefaultsToThree(t *testing.T) {
	if got := DispatchMaxDepth(Config{}); got != DefaultDispatchMaxDepth {
		t.Fatalf("DispatchMaxDepth = %d, want %d", got, DefaultDispatchMaxDepth)
	}
}

func TestNotificationsChimeEnabledDefaultsDisabled(t *testing.T) {
	if NotificationsChimeEnabled(Config{}) {
		t.Fatal("expected absent notifications.chime to be disabled")
	}
	disabled := false
	if NotificationsChimeEnabled(Config{Notifications: NotificationsConfig{Chime: &disabled}}) {
		t.Fatal("expected notifications.chime=false to be disabled")
	}
}

func TestSubstituteEnvVars(t *testing.T) {
	env := map[string]string{
		"TOKEN": "abc",
	}
	value, err := SubstituteEnvVars("Bearer ${TOKEN}", env)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if value != "Bearer abc" {
		t.Fatalf("unexpected value: %s", value)
	}

	value, err = SubstituteEnvVarsWith("Bearer ${TOKEN}", env, func(name string, _ string) string {
		return fmt.Sprintf("<%s>", name)
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if value != "Bearer <TOKEN>" {
		t.Fatalf("unexpected value: %s", value)
	}

	_, err = SubstituteEnvVars("${MISSING}", env)
	if err == nil {
		t.Fatalf("expected error")
	}
}

func TestSubstituteEnvVars_EmptyValueReturnsMissingError(t *testing.T) {
	env := map[string]string{
		"TOKEN": "",
	}
	_, err := SubstituteEnvVars("Bearer ${TOKEN}", env)
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "TOKEN") {
		t.Fatalf("expected TOKEN in error, got %v", err)
	}
}

func TestPlaceholderEnvPrefersNonEmptyProcessValues(t *testing.T) {
	t.Setenv("AL_SHELL_ONLY", "shell-only")
	t.Setenv("AL_BOTH", "from-shell")
	t.Setenv("AL_EMPTY_IN_SHELL", "")
	t.Setenv(BuiltinRepoRootEnvVar, "/shell/root")
	project := &ProjectConfig{Env: WithBuiltInEnv(map[string]string{
		"AL_BOTH":           "from-dotenv",
		"AL_EMPTY_IN_SHELL": "dotenv-fallback",
	}, "/repo")}

	env := project.PlaceholderEnv()

	want := map[string]string{
		"AL_SHELL_ONLY":       "shell-only",
		"AL_BOTH":             "from-shell",
		"AL_EMPTY_IN_SHELL":   "dotenv-fallback",
		BuiltinRepoRootEnvVar: "/repo",
	}
	for key, value := range want {
		if env[key] != value {
			t.Fatalf("%s = %q, want %q", key, env[key], value)
		}
	}
	if project.Env["AL_BOTH"] != "from-dotenv" || project.Env["AL_SHELL_ONLY"] != "" {
		t.Fatalf("project env was modified: %v", project.Env)
	}
}

func TestResolvePlaceholderEnv(t *testing.T) {
	proc := map[string]string{"AL_TOKEN": "from-process", "AL_FALLBACK": ""}
	lookup := func(key string) (string, bool) { v, ok := proc[key]; return v, ok }
	dotenv := map[string]string{"AL_TOKEN": "from-file", "AL_FALLBACK": "from-file", "AL_MISSING": ""}

	if _, ok := ResolvePlaceholderValue(BuiltinRepoRootEnvVar, dotenv, "", lookup); ok {
		t.Fatal("expected empty repoRoot to leave AL_REPO_ROOT unresolved")
	}
	resolved := ResolvePlaceholderEnv([]string{BuiltinRepoRootEnvVar, "AL_TOKEN", "AL_FALLBACK", "AL_MISSING"}, dotenv, "/repo", lookup)
	want := map[string]string{BuiltinRepoRootEnvVar: "/repo", "AL_TOKEN": "from-process", "AL_FALLBACK": "from-file"}
	if len(resolved) != len(want) {
		t.Fatalf("resolved = %#v, want %#v", resolved, want)
	}
	for k, v := range want {
		if resolved[k] != v {
			t.Fatalf("resolved[%q] = %q, want %q", k, resolved[k], v)
		}
	}
}

func TestLoadConfigStdioWithDottedHeaders(t *testing.T) {
	// Regression: configs with dotted-key headers (headers.Foo = "bar") on
	// stdio servers must load successfully. Validate() strips the headers
	// at struct level regardless of TOML syntax.
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	content := `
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

[mcp]
[[mcp.servers]]
id = "custom"
enabled = true
transport = "stdio"
command = "npx"
args = ["-y", "some-package"]
headers.Authorization = "Bearer token"
headers."X-Custom" = "value"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := parseConfigFile(t, path)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if len(cfg.MCP.Servers) != 1 {
		t.Fatalf("expected 1 server, got %d", len(cfg.MCP.Servers))
	}
	if cfg.MCP.Servers[0].Headers != nil {
		t.Errorf("expected headers to be nil after sanitization, got %v", cfg.MCP.Servers[0].Headers)
	}
	if cfg.MCP.Servers[0].Command != "npx" {
		t.Errorf("expected command to be preserved, got %q", cfg.MCP.Servers[0].Command)
	}
}

func TestLoadConfigHTTPWithDottedEnv(t *testing.T) {
	// Regression: configs with dotted-key env (env.TOKEN = "val") on
	// HTTP servers must load successfully.
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	content := `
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

[mcp]
[[mcp.servers]]
id = "custom"
enabled = true
transport = "http"
url = "https://api.example.com"
env.TOKEN = "secret"
command = "leftover"
args = ["--old"]
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := parseConfigFile(t, path)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	srv := cfg.MCP.Servers[0]
	if srv.Env != nil {
		t.Errorf("expected env to be nil after sanitization, got %v", srv.Env)
	}
	if srv.Command != "" {
		t.Errorf("expected command to be empty after sanitization, got %q", srv.Command)
	}
	if srv.Args != nil {
		t.Errorf("expected args to be nil after sanitization, got %v", srv.Args)
	}
	if srv.URL != "https://api.example.com" {
		t.Errorf("expected url to be preserved, got %q", srv.URL)
	}
}

func TestLoadConfigInvalidToml(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	content := `
[approvals
mode = "all"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := parseConfigFile(t, path)
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "invalid config") {
		t.Fatalf("expected invalid config error, got: %v", err)
	}
}

package sync

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestBuildAntigravitySettingsPermissions(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			MCP: config.MCPConfig{Servers: []config.MCPServer{
				{ID: "zeta", Enabled: &enabled, Transport: config.TransportHTTP, URL: "https://z.example", Clients: []string{projection.ClientAntigravity}},
				{ID: "alpha", Enabled: &enabled, Transport: config.TransportHTTP, URL: "https://a.example", Clients: []string{projection.ClientAntigravity}},
			}},
		},
		CommandsAllow: []string{"git status"},
	}

	settings := buildAntigravitySettings(project)
	permissions, ok := settings["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("expected permissions map, got %#v", settings["permissions"])
	}
	allow := permissions["allow"].([]string)
	want := []string{"command(git status)", "mcp(alpha/)", "mcp(zeta/)"}
	if strings.Join(allow, "\n") != strings.Join(want, "\n") {
		t.Fatalf("allow = %#v, want %#v", allow, want)
	}
}

func TestBuildAntigravitySettingsAgentSpecificMerges(t *testing.T) {
	t.Parallel()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			Agents: config.AgentsConfig{
				Antigravity: config.AntigravityConfig{
					Enabled: &enabled,
					AgentSpecific: map[string]any{
						"features": map[string]any{
							"example_feature": true,
						},
						"permissions": map[string]any{
							"deny": []string{"command(rm -rf /)"},
						},
					},
				},
			},
		},
		CommandsAllow: []string{"git status"},
	}

	settings := buildAntigravitySettings(project)
	features, ok := settings["features"].(map[string]any)
	if !ok {
		t.Fatalf("expected features map from agent_specific, got %#v", settings["features"])
	}
	if value, ok := features["example_feature"].(bool); !ok || !value {
		t.Fatalf("expected features.example_feature=true, got %v", features["example_feature"])
	}
	permissions, ok := settings["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("expected permissions map, got %#v", settings["permissions"])
	}
	// Managed allow must survive when agent_specific only touches deny.
	if allow, ok := permissions["allow"].([]string); !ok || len(allow) == 0 {
		t.Fatalf("expected managed permissions.allow to survive deep merge, got %#v", permissions["allow"])
	}
	deny, ok := permissions["deny"].([]string)
	if !ok || len(deny) != 1 || deny[0] != "command(rm -rf /)" {
		t.Fatalf("expected agent_specific permissions.deny, got %#v", permissions["deny"])
	}
}

func TestBuildAntigravitySettingsModel(t *testing.T) {
	t.Parallel()
	project := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Antigravity: config.AntigravityConfig{
					Model: "Gemini 3.1 Pro (High)",
				},
			},
		},
	}

	settings := buildAntigravitySettings(project)
	if settings["model"] != "Gemini 3.1 Pro (High)" {
		t.Fatalf("model = %#v, want Gemini 3.1 Pro (High)", settings["model"])
	}
}

func TestBuildAntigravityMCPConfig(t *testing.T) {
	t.Parallel()
	enabled := true
	disabled := false
	project := &config.ProjectConfig{
		Env: map[string]string{
			config.BuiltinRepoRootEnvVar: "/repo",
			"AL_TOKEN":                   "token-value",
		},
		Config: config.Config{
			MCP: config.MCPConfig{Servers: []config.MCPServer{
				{
					ID:        "remote",
					Enabled:   &enabled,
					Clients:   []string{projection.ClientAntigravity},
					Transport: config.TransportHTTP,
					URL:       "https://mcp.example.com/${AL_TOKEN}",
					Headers:   map[string]string{"Authorization": "Bearer ${AL_TOKEN}"},
				},
				{
					ID:        "stdio",
					Enabled:   &enabled,
					Clients:   []string{projection.ClientAntigravity},
					Transport: config.TransportStdio,
					Command:   "./bin/server",
					Args:      []string{"--token", "${AL_TOKEN}"},
					Env:       map[string]string{"TOKEN": "${AL_TOKEN}"}, //nolint:gosec // test data with placeholder syntax
				},
				{
					ID:        "disabled",
					Enabled:   &disabled,
					Clients:   []string{projection.ClientAntigravity},
					Transport: config.TransportHTTP,
					URL:       "https://disabled.example.com",
				},
			}},
		},
	}

	cfg, err := buildAntigravityMCPConfig(project, projection.DispatchLauncherOptions{})
	if err != nil {
		t.Fatalf("buildAntigravityMCPConfig error: %v", err)
	}
	if _, ok := cfg.Servers["disabled"]; ok {
		t.Fatal("disabled server should not be projected")
	}
	if got := cfg.Servers["remote"].ServerURL; got != "https://mcp.example.com/${AL_TOKEN}" {
		t.Fatalf("remote serverUrl = %q", got)
	}
	if got := cfg.Servers["remote"].Headers["Authorization"]; got != "Bearer ${AL_TOKEN}" {
		t.Fatalf("remote auth header = %q", got)
	}
	if got := cfg.Servers["stdio"].Command; got != "./bin/server" {
		t.Fatalf("stdio command = %q", got)
	}
	if got := cfg.Servers["stdio"].Args[1]; got != "${AL_TOKEN}" {
		t.Fatalf("stdio arg env placeholder = %q", got)
	}
	if got := cfg.Servers["stdio"].Env["TOKEN"]; got != "${AL_TOKEN}" {
		t.Fatalf("stdio env placeholder = %q", got)
	}
}

func TestWriteAntigravityOutputs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
			MCP: config.MCPConfig{Servers: []config.MCPServer{
				{ID: "example", Enabled: &enabled, Transport: config.TransportHTTP, URL: "https://example.com", Clients: []string{projection.ClientAntigravity}},
			}},
		},
		CommandsAllow: []string{"git status"},
	}

	if err := writeAntigravitySettings(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeAntigravitySettings error: %v", err)
	}
	if err := writeAntigravityMCPConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeAntigravityMCPConfig error: %v", err)
	}

	// Existence checks alone (the old test) would still pass if the writers
	// produced empty `{}` files. Assert at least one content-level invariant
	// per file so a regression that breaks the projection but keeps the
	// writers intact still fails the test.
	settings := readFileForTest(t, filepath.Join(root, ".agy", "antigravity-cli", "settings.json"))
	if !strings.Contains(settings, `"command(git status)"`) {
		t.Fatalf("expected allow-list entry in settings.json, got:\n%s", settings)
	}
	if !strings.Contains(settings, `"mcp(example/)"`) {
		t.Fatalf("expected mcp entry in settings.json, got:\n%s", settings)
	}

	mcp := readFileForTest(t, filepath.Join(root, ".agy", "antigravity-cli", "mcp_config.json"))
	if !strings.Contains(mcp, `"mcpServers"`) {
		t.Fatalf("expected mcpServers key in mcp_config.json, got:\n%s", mcp)
	}
	if !strings.Contains(mcp, `"example"`) {
		t.Fatalf("expected example server id keyed in mcp_config.json, got:\n%s", mcp)
	}
}

func TestWriteAntigravitySettingsPreservesNativeStateAndRefreshesManagedPaths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	seed := `{"model":"old","permissions":{"allow":["old"],"nativeDeny":["keep"]},"trust":{"approved":true,"counter":900719925474099312345},"features":{"native":true}}`
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	project := &config.ProjectConfig{Config: config.Config{
		Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll},
		Agents: config.AgentsConfig{Antigravity: config.AntigravityConfig{
			Model: "new", AgentSpecific: map[string]any{"features": map[string]any{"managed": "first"}},
		}},
	}, CommandsAllow: []string{"git status"}}
	if err := writeAntigravitySettings(RealSystem{}, root, project); err != nil {
		t.Fatal(err)
	}
	project.Config.Agents.Antigravity.Model = "newer"
	project.Config.Agents.Antigravity.AgentSpecific = map[string]any{"features": map[string]any{"managed": "second"}}
	if err := writeAntigravitySettings(RealSystem{}, root, project); err != nil {
		t.Fatal(err)
	}
	got := readFileForTest(t, path)
	for _, want := range []string{`"model": "newer"`, `"command(git status)"`, `"approved": true`, `900719925474099312345`, `"native": true`, `"managed": "second"`, `"nativeDeny"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("settings missing %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"old"`) {
		t.Fatalf("stale managed model/permissions.allow value was not refreshed:\n%s", got)
	}
}

func TestWriteAntigravitySettingsKeepsNativeValuesButOwnsAllow(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	// settings.json is owned by Antigravity and the user. When Agent Layer
	// config produces no model, it must not delete the native model or other
	// native values; permissions.allow is always managed (#475).
	seed := []byte(`{"model":"native-model","permissions":{"allow":["native-allow"],"deny":["native"]},"trust":true}`)
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAntigravitySettings(RealSystem{}, root, &config.ProjectConfig{}); err != nil {
		t.Fatal(err)
	}
	got := readFileForTest(t, path)
	for _, want := range []string{`"native-model"`, `"deny"`, `"native"`, `"trust"`, `"allow": []`} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %s in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "native-allow") {
		t.Fatalf("empty approval result kept a stale allow grant:\n%s", got)
	}
}

// TestWriteAntigravitySettingsClearsGrantsWhenApprovalsBecomeEmpty reproduces
// #475: narrowing approvals to none, or to an empty commands.allow, must
// remove grants projected earlier instead of leaving them in effect.
func TestWriteAntigravitySettingsClearsGrantsWhenApprovalsBecomeEmpty(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		project config.ProjectConfig
	}{
		{"mode none", config.ProjectConfig{Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone}}, CommandsAllow: []string{"git status"}}},
		{"empty commands.allow", config.ProjectConfig{Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeCommands}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
			granted := &config.ProjectConfig{Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeCommands}}, CommandsAllow: []string{"git status"}}
			if err := writeAntigravitySettings(RealSystem{}, root, granted); err != nil {
				t.Fatal(err)
			}
			if got := readFileForTest(t, path); !strings.Contains(got, `"command(git status)"`) {
				t.Fatalf("expected the commands grant first:\n%s", got)
			}
			for range 2 {
				if err := writeAntigravitySettings(RealSystem{}, root, &tc.project); err != nil {
					t.Fatal(err)
				}
			}
			var settings struct {
				Permissions struct {
					Allow []string `json:"allow"`
				} `json:"permissions"`
			}
			if err := json.Unmarshal([]byte(readFileForTest(t, path)), &settings); err != nil {
				t.Fatal(err)
			}
			if settings.Permissions.Allow == nil || len(settings.Permissions.Allow) != 0 {
				t.Fatalf("permissions.allow = %#v, want []", settings.Permissions.Allow)
			}
		})
	}
}

func TestWriteAntigravitySettingsMarshalError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := &config.ProjectConfig{}
	project.Config.Agents.Antigravity.AgentSpecific = map[string]any{"limit": math.NaN()}
	require.ErrorContains(t, writeAntigravitySettings(RealSystem{}, root, project), "failed to marshal antigravity settings")
	require.NoDirExists(t, filepath.Join(root, ".agy", "antigravity-cli"))
}

func TestWriteAntigravitySettingsRejectsInvalidStateBeforeWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, seed string }{
		{"malformed", `{"trust":`},
		{"non-object", `[]`},
		{"null", `null`},
		{"trailing", `{} {}`},
		{"shape-conflict", `{"permissions":"native"}`},
		{"permissions-null", `{"permissions":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(root, ".agy"), 0o755); err != nil { // #nosec G302 -- fixture verifies failed sync still tightens the home.
				t.Fatal(err)
			}
			before := []byte(tc.seed)
			if err := os.WriteFile(path, before, 0o600); err != nil {
				t.Fatal(err)
			}
			// buildAntigravitySettings always emits permissions.allow, so even
			// approvals mode none writes the shape-conflict path (#475).
			project := &config.ProjectConfig{Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeNone}}}
			if err := writeAntigravitySettings(RealSystem{}, root, project); err == nil {
				t.Fatal("expected error")
			}
			assertAgyMode(t, root)
			after, err := os.ReadFile(path) // #nosec G304 -- test-owned path.
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, before) {
				t.Fatalf("file changed on failure: %q", after)
			}
		})
	}
}

func TestWriteAntigravitySettingsRejectsSymlinkAndNonRegularTarget(t *testing.T) {
	t.Parallel()
	t.Run("symlink", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, "native.json")
		before := []byte(`{"trust":true}`)
		if err := os.WriteFile(target, before, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		err := writeAntigravitySettings(RealSystem{}, root, &config.ProjectConfig{})
		if err == nil || !strings.Contains(err.Error(), "must be a regular file") {
			t.Fatalf("expected regular-file guard error, got %v", err)
		}
		after, err := os.ReadFile(target) // #nosec G304 -- test-owned path.
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, before) {
			t.Fatal("symlink target changed")
		}
	})
	t.Run("directory", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		err := writeAntigravitySettings(RealSystem{}, root, &config.ProjectConfig{})
		if err == nil || !strings.Contains(err.Error(), "must be a regular file") {
			t.Fatalf("expected regular-file guard error, got %v", err)
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			t.Fatalf("target changed: %v", err)
		}
	})
}

func TestWriteAntigravitySettingsReadErrorDoesNotWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, ".agy"), 0o755); err != nil { // #nosec G302 -- fixture verifies failed sync still tightens the home.
		t.Fatal(err)
	}
	before := []byte(`{"trust":true}`)
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	wrote := false
	sys := &MockSystem{
		ReadFileFunc: func(string) ([]byte, error) {
			return nil, errors.New("permission denied")
		},
		WriteFileAtomicFunc: func(string, []byte, os.FileMode) error {
			wrote = true
			return nil
		},
	}
	if err := writeAntigravitySettings(sys, root, &config.ProjectConfig{}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected read error, got %v", err)
	}
	assertAgyMode(t, root)
	if wrote {
		t.Fatal("write attempted after read failure")
	}
	after, err := os.ReadFile(path) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("file changed on read failure: %q", after)
	}
}

func TestWriteAntigravitySettingsRejectsManagedLeafShapeConflict(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	// Native model is an object, but Agent Layer overlays a scalar model.
	// Overlaying a scalar onto an object is an incompatible shape and must fail
	// loud rather than silently reshape native state.
	before := []byte(`{"model":{"native":true}}`)
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	project := &config.ProjectConfig{Config: config.Config{Agents: config.AgentsConfig{Antigravity: config.AntigravityConfig{Model: "gemini"}}}}
	err := writeAntigravitySettings(RealSystem{}, root, project)
	if err == nil || !strings.Contains(err.Error(), "incompatible existing shape") {
		t.Fatalf("expected shape conflict error, got %v", err)
	}
	after, err := os.ReadFile(path) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("file changed on shape conflict: %q", after)
	}
}

func TestWriteAntigravitySettingsTreatsEmptyFileAsFresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, seed string }{
		{"empty", ""},
		{"whitespace", "  \n\t "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.seed), 0o600); err != nil {
				t.Fatal(err)
			}
			project := &config.ProjectConfig{Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll}}, CommandsAllow: []string{"git status"}}
			if err := writeAntigravitySettings(RealSystem{}, root, project); err != nil {
				t.Fatalf("empty file should be treated as fresh, got %v", err)
			}
			got := readFileForTest(t, path)
			if !strings.Contains(got, `"command(git status)"`) {
				t.Fatalf("expected managed content written over empty file, got:\n%s", got)
			}
		})
	}
}

func TestWriteAntigravitySettingsPreservesUnmanagedNonObjectValue(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	// Native ui is a non-object value at a path Agent Layer does not target,
	// so the merge must not inspect or reject it.
	seed := []byte(`{"ui":null,"trust":true}`)
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAntigravitySettings(RealSystem{}, root, &config.ProjectConfig{}); err != nil {
		t.Fatalf("unmanaged non-object native value must not error, got %v", err)
	}
	got := readFileForTest(t, path)
	for _, want := range []string{`"ui": null`, `"trust": true`} {
		if !strings.Contains(got, want) {
			t.Fatalf("native value %s not preserved:\n%s", want, got)
		}
	}
}

func TestWriteAntigravitySettingsPreservesFileMode(t *testing.T) {
	t.Parallel()
	t.Run("preserves existing mode", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"trust":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeAntigravitySettings(RealSystem{}, root, &config.ProjectConfig{}); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("existing 0600 mode widened to %o", perm)
		}
	})
	t.Run("new file is owner-only", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
		project := &config.ProjectConfig{Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeAll}}, CommandsAllow: []string{"git status"}}
		if err := writeAntigravitySettings(RealSystem{}, root, project); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("new settings.json mode = %o, want 0600", perm)
		}
	})
}

func TestWriteAntigravityMCPConfigUpdatesMigratedSymlinkTarget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	legacyPath := filepath.Join(root, ".agy", "antigravity-cli", "mcp_config.json")
	migratedPath := filepath.Join(root, ".agy", "config", "mcp_config.json")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatalf("mkdir legacy dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(migratedPath), 0o700); err != nil {
		t.Fatalf("mkdir migrated dir: %v", err)
	}
	if err := os.WriteFile(migratedPath, []byte(`{"mcpServers":{"old":{}}}`), 0o600); err != nil {
		t.Fatalf("seed migrated config: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "config", "mcp_config.json"), legacyPath); err != nil {
		t.Fatalf("seed migrated symlink: %v", err)
	}

	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			MCP: config.MCPConfig{Servers: []config.MCPServer{
				{ID: "updated", Enabled: &enabled, Transport: config.TransportHTTP, URL: "https://updated.example", Clients: []string{projection.ClientAntigravity}},
			}},
		},
	}

	if err := writeAntigravityMCPConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeAntigravityMCPConfig error: %v", err)
	}

	linkInfo, err := os.Lstat(legacyPath)
	if err != nil {
		t.Fatalf("lstat legacy symlink: %v", err)
	}
	if linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatal("legacy mcp_config.json should remain a symlink")
	}
	migrated := readFileForTest(t, migratedPath)
	if !strings.Contains(migrated, `"updated"`) {
		t.Fatalf("expected migrated target to be updated, got:\n%s", migrated)
	}
	if strings.Contains(migrated, `"old"`) {
		t.Fatalf("expected old migrated target contents to be replaced, got:\n%s", migrated)
	}
}

func TestWriteAntigravityMCPConfigRejectsEscapedMigratedSymlinkParent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	legacyPath := filepath.Join(root, ".agy", "antigravity-cli", "mcp_config.json")
	configPath := filepath.Join(root, ".agy", "config")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatalf("mkdir legacy dir: %v", err)
	}
	if err := os.Symlink(outside, configPath); err != nil {
		t.Fatalf("seed escaped config symlink: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "mcp_config.json"), []byte(`{"mcpServers":{"old":{}}}`), 0o600); err != nil {
		t.Fatalf("seed outside config: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "config", "mcp_config.json"), legacyPath); err != nil {
		t.Fatalf("seed legacy symlink: %v", err)
	}

	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			MCP: config.MCPConfig{Servers: []config.MCPServer{
				{ID: "updated", Enabled: &enabled, Transport: config.TransportHTTP, URL: "https://updated.example", Clients: []string{projection.ClientAntigravity}},
			}},
		},
	}

	err := writeAntigravityMCPConfig(RealSystem{}, root, project)
	if err == nil || !strings.Contains(err.Error(), "resolves outside .agy") {
		t.Fatalf("expected escaped symlink parent error, got %v", err)
	}
	outsideContent := readFileForTest(t, filepath.Join(outside, "mcp_config.json"))
	if strings.Contains(outsideContent, `"updated"`) {
		t.Fatalf("outside config must not be updated, got:\n%s", outsideContent)
	}
}

func TestWriteAntigravityMCPConfigChecksMissingMigratedSymlinkParent(t *testing.T) {
	t.Parallel()
	root, outside := t.TempDir(), t.TempDir()
	legacyPath := filepath.Join(root, projection.AntigravityMCPConfigPath)
	configPath := filepath.Join(root, ".agy", "config")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o700))
	require.NoError(t, os.Symlink(filepath.Join("..", "config", "new", "mcp_config.json"), legacyPath))

	require.NoError(t, os.Symlink(outside, configPath))
	err := writeAntigravityMCPConfig(RealSystem{}, root, &config.ProjectConfig{})
	require.ErrorContains(t, err, "resolves outside .agy")
	require.NoDirExists(t, filepath.Join(outside, "new"))

	require.NoError(t, os.Remove(configPath))
	require.NoError(t, writeAntigravityMCPConfig(RealSystem{}, root, &config.ProjectConfig{}))
	require.FileExists(t, filepath.Join(configPath, "new", "mcp_config.json"))
}

func TestWriteAntigravityMCPConfigRejectsEscapedDirectMigratedParent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	configPath := filepath.Join(root, ".agy", "config")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatalf("mkdir .agy: %v", err)
	}
	if err := os.Symlink(outside, configPath); err != nil {
		t.Fatalf("seed escaped config symlink: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "mcp_config.json"), []byte(`{"mcpServers":{"old":{}}}`), 0o600); err != nil {
		t.Fatalf("seed outside config: %v", err)
	}

	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			MCP: config.MCPConfig{Servers: []config.MCPServer{
				{ID: "updated", Enabled: &enabled, Transport: config.TransportHTTP, URL: "https://updated.example", Clients: []string{projection.ClientAntigravity}},
			}},
		},
	}

	err := writeAntigravityMCPConfig(RealSystem{}, root, project)
	if err == nil || !strings.Contains(err.Error(), "resolves outside .agy") {
		t.Fatalf("expected escaped migrated parent error, got %v", err)
	}
	outsideContent := readFileForTest(t, filepath.Join(outside, "mcp_config.json"))
	if strings.Contains(outsideContent, `"updated"`) {
		t.Fatalf("outside config must not be updated, got:\n%s", outsideContent)
	}
}

func TestWriteAntigravityOutputsKeepAgyOwnerOnly(t *testing.T) {
	t.Parallel()
	writers := map[string]func(system, string, *config.ProjectConfig) error{
		"settings":   writeAntigravitySettings,
		"mcp config": writeAntigravityMCPConfig,
	}
	for name, write := range writers {
		t.Run(name+" creates owner-only home", func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if err := write(RealSystem{}, root, &config.ProjectConfig{}); err != nil {
				t.Fatalf("write: %v", err)
			}
			assertAgyMode(t, root)
		})
		t.Run(name+" tightens existing home", func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			agy := filepath.Join(root, ".agy")
			if err := os.Mkdir(agy, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(agy, 0o755); err != nil { // #nosec G302 -- fixture starts too open so production can tighten it.
				t.Fatal(err)
			}
			native := filepath.Join(agy, "antigravity-oauth-token")
			if err := os.WriteFile(native, []byte("token"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := write(RealSystem{}, root, &config.ProjectConfig{}); err != nil {
				t.Fatalf("write: %v", err)
			}
			assertAgyMode(t, root)
			if got := readFileForTest(t, native); got != "token" {
				t.Fatalf("native agy state changed: %q", got)
			}
		})
	}
}

func assertAgyMode(t *testing.T, root string) {
	t.Helper()
	info, err := os.Lstat(filepath.Join(root, ".agy"))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf(".agy mode = %04o, want 0700", got)
	}
}

func TestWriteAntigravitySettingsRejectsEscapedAgyRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, ".agy")); err != nil {
		t.Fatalf("seed escaped .agy symlink: %v", err)
	}
	project := &config.ProjectConfig{Config: config.Config{}}

	err := writeAntigravitySettings(RealSystem{}, root, project)
	if err == nil || !strings.Contains(err.Error(), "must not be a symlink") {
		t.Fatalf("expected escaped .agy error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "antigravity-cli", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("outside settings must not be written, stat err = %v", err)
	}
}

func TestCleanAntigravityOutputsRemovesMigratedMCPConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	paths := []string{
		filepath.Join(root, ".agy", "antigravity-cli", "settings.json"),
		filepath.Join(root, ".agy", "config", "mcp_config.json"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", path, err)
		}
	}
	legacyPath := filepath.Join(root, ".agy", "antigravity-cli", "mcp_config.json")
	if err := os.Symlink(filepath.Join("..", "config", "mcp_config.json"), legacyPath); err != nil {
		t.Fatalf("seed legacy symlink: %v", err)
	}

	if err := cleanAntigravityOutputs(RealSystem{}, root); err != nil {
		t.Fatalf("cleanAntigravityOutputs: %v", err)
	}
	if _, err := os.Lstat(paths[0]); err != nil {
		t.Fatalf("expected shared settings preserved, lstat err = %v", err)
	}
	for _, path := range []string{paths[1], legacyPath} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed, lstat err = %v", path, err)
		}
	}
}

func TestCleanAntigravityOutputsRejectsEscapedMigratedParent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	configPath := filepath.Join(root, ".agy", "config")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatalf("mkdir .agy: %v", err)
	}
	if err := os.Symlink(outside, configPath); err != nil {
		t.Fatalf("seed escaped config symlink: %v", err)
	}
	outsideConfig := filepath.Join(outside, "mcp_config.json")
	if err := os.WriteFile(outsideConfig, []byte("{}"), 0o600); err != nil {
		t.Fatalf("seed outside config: %v", err)
	}

	err := cleanAntigravityOutputs(RealSystem{}, root)
	if err == nil || !strings.Contains(err.Error(), "resolves outside .agy") {
		t.Fatalf("expected escaped cleanup error, got %v", err)
	}
	if _, err := os.Stat(outsideConfig); err != nil {
		t.Fatalf("outside config must survive cleanup: %v", err)
	}
}

func seedAntigravityChimePlugin(t *testing.T, root string, files []antigravityChimePluginFile) string {
	t.Helper()
	dir := antigravityChimePluginDir(root)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for _, file := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file.name), file.data, 0o600))
	}
	return dir
}

func TestWriteAntigravityChimePluginWritesManagedFiles(t *testing.T) {
	t.Parallel()
	for name, existing := range map[string][]antigravityChimePluginFile{
		"fresh":  nil,
		"legacy": legacyAntigravityChimePluginFiles(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if existing != nil {
				seedAntigravityChimePlugin(t, root, existing)
			}
			require.NoError(t, writeAntigravityChimePlugin(RealSystem{}, root, chimeProject(true)))
			dir := antigravityChimePluginDir(root)
			require.JSONEq(t, `{"name":"agent-layer-chime"}`, readFileForTest(t, filepath.Join(dir, "plugin.json")))
			hooks := readFileForTest(t, filepath.Join(dir, "hooks.json"))
			require.NotContains(t, hooks, "/usr/bin/afplay")
			require.Contains(t, hooks, "al hook chime antigravity")
			require.Contains(t, hooks, agentLayerChimeMarker)
			require.Contains(t, hooks, `\"decision\":\"allow\"`)
			var hooksConfig any
			require.NoError(t, json.Unmarshal([]byte(hooks), &hooksConfig))
			require.Equal(t, map[string]any{"agent-layer-chime": map[string]any{
				"enabled": true,
				"Stop": []any{map[string]any{
					"type": "command", "command": chime.AntigravityHookCommand, "timeout": float64(5),
				}},
			}}, hooksConfig)
		})
	}
}

func TestCleanAntigravityChimePluginRemovesOnlyManagedPlugin(t *testing.T) {
	t.Parallel()
	disable := func(sys system, root string) error {
		return writeAntigravityChimePlugin(sys, root, chimeProject(false))
	}
	for name, tc := range map[string]struct {
		files []antigravityChimePluginFile
		clean func(system, string) error
	}{
		"current":        {antigravityChimePluginFiles(), cleanAntigravityChimePlugin},
		"legacy":         {legacyAntigravityChimePluginFiles(), cleanAntigravityChimePlugin},
		"chime disabled": {antigravityChimePluginFiles(), disable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			userPlugin := filepath.Join(root, ".agents", "plugins", "user-plugin", "plugin.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(userPlugin), 0o700))
			require.NoError(t, os.WriteFile(userPlugin, []byte(`{"name":"user-plugin"}`), 0o600))
			before := testutil.SnapshotEvidence(t, root)
			seedAntigravityChimePlugin(t, root, tc.files)

			require.NoError(t, tc.clean(RealSystem{}, root))
			require.Equal(t, before, testutil.SnapshotEvidence(t, root))
		})
	}
}

func TestCleanAntigravityChimePluginNoopWhenMissing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, cleanAntigravityChimePlugin(RealSystem{}, root))
	require.NoDirExists(t, filepath.Join(root, ".agents"))
}

// Writing and cleaning must both refuse a plugin path that Agent Layer cannot
// prove it owns, leaving the checkout and any linked target unchanged.
func TestAntigravityChimePluginConflictsPreserveState(t *testing.T) {
	t.Parallel()
	const conflict = "already exists and is not the Agent Layer-managed chime plugin"
	pluginDir := antigravityChimePluginDir("")
	managed := antigravityChimePluginFiles()
	for _, tc := range []struct {
		name       string
		seed       func(t *testing.T, root, outside string)
		lstatErr   string // Root-relative path whose Lstat fails.
		readDirErr bool
		wantErr    string
	}{
		{name: "linked .agents without plugin", wantErr: conflict, seed: func(t *testing.T, root, outside string) {
			require.NoError(t, os.Symlink(outside, filepath.Join(root, ".agents")))
		}},
		{name: "linked .agents with managed plugin", wantErr: conflict, seed: func(t *testing.T, root, outside string) {
			seedAntigravityChimePlugin(t, outside, managed)
			require.NoError(t, os.Symlink(filepath.Join(outside, ".agents"), filepath.Join(root, ".agents")))
		}},
		{name: "user-owned plugin", wantErr: conflict, seed: func(t *testing.T, root, _ string) {
			seedAntigravityChimePlugin(t, root, []antigravityChimePluginFile{{name: "plugin.json", data: []byte(`{"name":"mine"}`)}})
		}},
		{name: "extra file", wantErr: conflict, seed: func(t *testing.T, root, _ string) {
			dir := seedAntigravityChimePlugin(t, root, managed)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("user data"), 0o600))
		}},
		{name: "incomplete plugin", wantErr: conflict, seed: func(t *testing.T, root, _ string) {
			seedAntigravityChimePlugin(t, root, nil)
		}},
		{name: "non-directory plugin", wantErr: conflict, seed: func(t *testing.T, root, _ string) {
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "plugins"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, pluginDir), []byte("not a plugin directory"), 0o600))
		}},
		{name: "linked plugin", wantErr: conflict, seed: func(t *testing.T, root, outside string) {
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "plugins"), 0o700))
			require.NoError(t, os.Symlink(outside, filepath.Join(root, pluginDir)))
		}},
		{name: "linked managed manifests", wantErr: conflict, seed: func(t *testing.T, root, outside string) {
			dir := seedAntigravityChimePlugin(t, root, nil)
			for _, file := range managed {
				target := filepath.Join(outside, file.name)
				require.NoError(t, os.WriteFile(target, file.data, 0o600))
				require.NoError(t, os.Symlink(target, filepath.Join(dir, file.name)))
			}
		}},
		{name: "plugin stat error", lstatErr: pluginDir, wantErr: "stat denied"},
		{name: "parent stat error", lstatErr: ".agents", wantErr: "stat denied"},
		{name: "plugin read error", readDirErr: true, wantErr: "readdir denied", seed: func(t *testing.T, root, _ string) {
			seedAntigravityChimePlugin(t, root, managed)
		}},
	} {
		for action, run := range map[string]func(system, string) error{
			"write": func(sys system, root string) error { return writeAntigravityChimePlugin(sys, root, chimeProject(true)) },
			"clean": cleanAntigravityChimePlugin,
		} {
			t.Run(tc.name+"/"+action, func(t *testing.T) {
				t.Parallel()
				root, outside := t.TempDir(), t.TempDir()
				if tc.seed != nil {
					tc.seed(t, root, outside)
				}
				sys := &MockSystem{}
				if tc.lstatErr != "" {
					sys.LstatFunc = func(name string) (os.FileInfo, error) {
						if name == filepath.Join(root, tc.lstatErr) {
							return nil, errors.New("stat denied")
						}
						return os.Lstat(name)
					}
				}
				if tc.readDirErr {
					sys.ReadDirFunc = func(string) ([]os.DirEntry, error) { return nil, errors.New("readdir denied") }
				}
				before := testutil.SnapshotEvidence(t, root, outside)
				require.ErrorContains(t, run(sys, root), tc.wantErr)
				require.Equal(t, before, testutil.SnapshotEvidence(t, root, outside))
			})
		}
	}
}

func TestRequireContainedPathRootBoundary(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, links := range []linkPolicy{rejectLinks, allowInternalLinks} {
		if err := requireContainedPath(RealSystem{}, root, root+"-other", links); !errors.Is(err, errPathOutside) {
			t.Fatalf("expected sibling prefix containment error, got %v", err)
		}
	}
	link := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if err := requireContainedPath(RealSystem{}, link, link, rejectLinks); err != nil {
		t.Fatalf("a linked root is not below itself: %v", err)
	}
}

func TestWriteAntigravityChimePluginWriteFailureRollsBackFreshPlugin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		file    string
		written bool // Whether the failing write still leaves its file behind.
	}{
		{file: "plugin.json"},
		{file: "hooks.json", written: true},
	} {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeErr := errors.New("write denied")
			sys := &MockSystem{WriteFileAtomicFunc: func(filename string, data []byte, perm os.FileMode) error {
				if filepath.Base(filename) != tc.file {
					return RealSystem{}.WriteFileAtomic(filename, data, perm)
				}
				if tc.written {
					require.NoError(t, RealSystem{}.WriteFileAtomic(filename, data, perm))
				}
				return writeErr
			}}

			err := writeAntigravityChimePlugin(sys, root, chimeProject(true))
			require.ErrorIs(t, err, writeErr)
			require.ErrorContains(t, err, "write denied")
			require.ErrorContains(t, err, filepath.Join("agent-layer-chime", tc.file))
			require.NoDirExists(t, antigravityChimePluginDir(root))
			require.NoError(t, writeAntigravityChimePlugin(RealSystem{}, root, chimeProject(true)))
		})
	}
}

func TestAntigravityChimePluginValidateWhenAgyAvailable(t *testing.T) {
	t.Parallel()
	agy, err := exec.LookPath("agy")
	if err != nil {
		t.Skip("agy not available on PATH")
	}
	root := t.TempDir()
	require.NoError(t, writeAntigravityChimePlugin(RealSystem{}, root, chimeProject(true)))
	out, err := exec.Command(agy, "plugin", "validate", antigravityChimePluginDir(root)).CombinedOutput()
	require.NoError(t, err, string(out))
}

func readFileForTest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

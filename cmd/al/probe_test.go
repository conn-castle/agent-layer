package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/probe"
	"github.com/conn-castle/agent-layer/internal/probe/antigravity"
	probegrok "github.com/conn-castle/agent-layer/internal/probe/grok"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

// TestProbeAntigravityCommandHonorsTmpRoot exercises the path-construction
// working directory and asserts the public JSON shape of the probe
// result. The previous test only round-tripped two bool fields through the
// encoder — it would have passed even if the stable JSON keys were renamed.
func TestProbeAntigravityCommandHonorsTmpRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	originalGetwd := getwd
	getwd = func() (string, error) { return root, nil }
	t.Cleanup(func() { getwd = originalGetwd })

	originalProbe := runAntigravityProbe
	runAntigravityProbe = func(ctx context.Context, tmpRoot string, _ probe.Auth) (*antigravity.Result, error) {
		if !strings.HasSuffix(tmpRoot, projectpaths.Working) {
			t.Fatalf("tmp root = %q, want %q", tmpRoot, projectpaths.Working)
		}
		return &antigravity.Result{
			AgyVersion:   "1.0.0",
			ProbedAt:     time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC),
			ProbeDir:     tmpRoot + "/probe-antigravity-test",
			WorkspaceDir: tmpRoot + "/probe-antigravity-test/workspace",
			AgyConfigDir: tmpRoot + "/probe-antigravity-test/agycfg",
			ExitCode:     0,
			Capabilities: antigravity.CapabilityMatrix{
				PermissionsLoaded: true,
				MCPConfigMigrated: true,
			},
		}, nil
	}
	t.Cleanup(func() { runAntigravityProbe = originalProbe })

	cmd := newProbeAntigravityCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("probe command: %v", err)
	}

	// Wire-format assertion: every documented top-level JSON key appears so a
	// future field rename is caught. Per F-D-7, the agy-config dir is keyed
	// as `agy_config_dir` (the legacy `gemini_dir` name is intentionally not
	// part of the public contract).
	rendered := out.String()
	for _, key := range []string{
		`"agy_version"`, `"probed_at"`, `"probe_dir"`, `"workspace_dir"`,
		`"agy_config_dir"`, `"exit_code"`, `"wall_clock_seconds"`,
		`"capabilities"`,
	} {
		if !strings.Contains(rendered, key) {
			t.Fatalf("expected JSON key %s in output, got:\n%s", key, rendered)
		}
	}
	// The legacy field name must NOT appear in the public JSON contract.
	if strings.Contains(rendered, `"gemini_dir"`) {
		t.Fatalf("legacy gemini_dir field must not appear in probe JSON output:\n%s", rendered)
	}
	// Confirm the document is still valid JSON shaped as Result so any
	// schema-level breakage (e.g., key removed at the struct level) is
	// caught alongside the wire-format check.
	var result antigravity.Result
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode probe JSON: %v\n%s", err, rendered)
	}
	if result.AgyConfigDir == "" {
		t.Fatalf("expected AgyConfigDir set in decoded result, got: %+v", result)
	}
}

// TestProbeAntigravityCommandSurfacesValidationFailure preserves JSON when
// capability validation fails despite the provider exiting successfully.
func TestProbeAntigravityCommandSurfacesValidationFailure(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	originalGetwd := getwd
	getwd = func() (string, error) { return root, nil }
	t.Cleanup(func() { getwd = originalGetwd })

	originalProbe := runAntigravityProbe
	runAntigravityProbe = func(ctx context.Context, tmpRoot string, _ probe.Auth) (*antigravity.Result, error) {
		return &antigravity.Result{
			AgyVersion: "1.0.0",
			ProbedAt:   time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC),
			ExitCode:   0,
			Error:      "agy refused the probe",
		}, nil
	}
	t.Cleanup(func() { runAntigravityProbe = originalProbe })

	cmd := newProbeAntigravityCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := cmd.RunE(cmd, nil)
	if err == nil {
		t.Fatal("expected validation failure to surface as CLI error")
	}
	if strings.Contains(err.Error(), "non-zero") {
		t.Fatalf("exit-zero validation diagnostic: %v", err)
	}
	if !strings.Contains(err.Error(), "agy refused") {
		t.Fatalf("expected error to include probe Error string, got: %v", err)
	}
	if !strings.Contains(out.String(), `"exit_code": 0`) {
		t.Fatalf("expected JSON still written to stdout, got:\n%s", out.String())
	}
	// F-A2-9: assert the JSON `error` field made it to stdout (not just the
	// CLI error path).
	if !strings.Contains(out.String(), `"error": "agy refused the probe"`) {
		t.Fatalf("expected JSON error field on stdout, got:\n%s", out.String())
	}
	// Round 2 F-B2-10: confirm the JSON is well-formed and the error field
	// round-trips through json.Encoder so callers piping into jq can rely on
	// the forensic payload on the failure path.
	var result antigravity.Result
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode validation-failure JSON: %v\n%s", err, out.String())
	}
	if result.ExitCode != 0 || result.Error != "agy refused the probe" {
		t.Fatalf("validation-failure JSON round-trip mismatch: %+v", result)
	}
}

// TestProbeCommandWiresAntigravitySubcommand asserts the subcommand is
// actually attached (not just that the word "agy" appears in help text). A
// help-substring test would still pass if AddCommand were removed — the
// parent Short already contains "Antigravity".
func TestProbeCommandWiresAntigravitySubcommand(t *testing.T) {
	cmd := newProbeCmd()
	found := false
	for _, sub := range cmd.Commands() {
		if sub.Name() == "agy" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected probe command to register an agy subcommand")
	}
}

func TestProbeCommandWiresGrokSubcommand(t *testing.T) {
	cmd := newProbeCmd()
	found := false
	for _, sub := range cmd.Commands() {
		if sub.Name() == "grok" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected probe command to register a grok subcommand")
	}
}

func TestProbeGrokCommandHonorsTmpRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	originalGetwd := getwd
	getwd = func() (string, error) { return root, nil }
	t.Cleanup(func() { getwd = originalGetwd })

	originalProbe := runGrokProbe
	runGrokProbe = func(ctx context.Context, tmpRoot string, _ string, _ probe.Auth) (*probegrok.Result, error) {
		if !strings.HasSuffix(tmpRoot, projectpaths.Working) {
			t.Fatalf("tmp root = %q, want %q", tmpRoot, projectpaths.Working)
		}
		return &probegrok.Result{
			GrokVersion:  "grok 1.0.5",
			ProbedAt:     time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC),
			ProbeDir:     tmpRoot + "/probe-grok-test",
			WorkspaceDir: tmpRoot + "/probe-grok-test/workspace",
			GrokHomeDir:  tmpRoot + "/probe-grok-test/grok-home",
			ExitCode:     0,
			Capabilities: probegrok.CapabilityMatrix{StreamingJSONUsed: true},
		}, nil
	}
	t.Cleanup(func() { runGrokProbe = originalProbe })

	cmd := newProbeGrokCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("probe command: %v", err)
	}
	rendered := out.String()
	for _, key := range []string{
		`"grok_version"`, `"probed_at"`, `"probe_dir"`, `"workspace_dir"`,
		`"grok_home_dir"`, `"exit_code"`, `"capabilities"`,
	} {
		if !strings.Contains(rendered, key) {
			t.Fatalf("expected JSON key %s in output, got:\n%s", key, rendered)
		}
	}
}

func TestProbeCommandsHonorProjectAuthMethod(t *testing.T) {
	root := t.TempDir()
	writeTestRepo(t, root)
	paths := config.DefaultPaths(root)
	data, err := os.ReadFile(paths.ConfigPath)
	require.NoError(t, err)
	for _, agent := range []string{"antigravity", "grok"} {
		header := "[agents." + agent + "]"
		data = bytes.Replace(data, []byte(header), []byte(header+"\nauth_method = 'api_key'"), 1)
	}
	require.NoError(t, os.WriteFile(paths.ConfigPath, data, 0o600)) // #nosec G703 -- test-owned project config.
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".grok-config"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".grok-config", "auth.json"), []byte(`{"token":"sub"}`), 0o600))
	t.Chdir(root)
	agy, grok := runAntigravityProbe, runGrokProbe
	t.Cleanup(func() { runAntigravityProbe, runGrokProbe = agy, grok })
	var received []string
	runAntigravityProbe = func(_ context.Context, _ string, auth probe.Auth) (*antigravity.Result, error) {
		received = append(received, auth.APIKey)
		return &antigravity.Result{}, nil
	}
	runGrokProbe = func(_ context.Context, _, home string, auth probe.Auth) (*probegrok.Result, error) {
		require.Empty(t, home)
		received = append(received, auth.APIKey)
		return &probegrok.Result{}, nil
	}
	for _, key := range []string{"AL_ANTIGRAVITY_API_KEY", "AL_GROK_API_KEY"} {
		t.Setenv(key, "")
	}
	agyCmd, grokCmd := newProbeAntigravityCmd(), newProbeGrokCmd()
	agyCmd.SetOut(io.Discard)
	grokCmd.SetOut(io.Discard)
	require.ErrorContains(t, agyCmd.RunE(agyCmd, nil), "AL_ANTIGRAVITY_API_KEY")
	require.ErrorContains(t, grokCmd.RunE(grokCmd, nil), "AL_GROK_API_KEY")
	require.Empty(t, received)
	t.Setenv("AL_ANTIGRAVITY_API_KEY", "fixture-agy")
	require.NoError(t, os.WriteFile(paths.EnvPath, []byte("AL_GROK_API_KEY=fixture-grok\n"), 0o600))
	require.NoError(t, agyCmd.RunE(agyCmd, nil))
	require.NoError(t, grokCmd.RunE(grokCmd, nil))
	require.Equal(t, []string{"fixture-agy", "fixture-grok"}, received)

	// Subscription probes still run despite unrelated config validation errors or a malformed .env.
	require.NoError(t, os.WriteFile(paths.ConfigPath, []byte("[agents.grok]\nenabled = true\n[[mcp.servers]]\nid = \"bad\"\n"), 0o600))
	require.NoError(t, os.WriteFile(paths.EnvPath, []byte("BAD LINE\n"), 0o600))
	runGrokProbe = func(_ context.Context, _, _ string, auth probe.Auth) (*probegrok.Result, error) {
		require.Empty(t, auth.APIKey)
		return &probegrok.Result{}, nil
	}
	require.NoError(t, grokCmd.RunE(grokCmd, nil))
	// Invalid auth_method or malformed .env in api_key mode still fails closed.
	require.NoError(t, os.WriteFile(paths.ConfigPath, []byte("[agents.grok]\nauth_method = \"api_key\"\n"), 0o600))
	require.Error(t, grokCmd.RunE(grokCmd, nil))
	require.NoError(t, os.WriteFile(paths.ConfigPath, []byte("[agents.grok]\nauth_method = \"invalid\"\n"), 0o600))
	require.ErrorContains(t, grokCmd.RunE(grokCmd, nil), "agents.grok.auth_method")
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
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
	runAntigravityProbe = func(ctx context.Context, tmpRoot string, _ antigravity.Options) (*antigravity.Result, error) {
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
	runAntigravityProbe = func(ctx context.Context, tmpRoot string, _ antigravity.Options) (*antigravity.Result, error) {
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
	runGrokProbe = func(ctx context.Context, tmpRoot string, _ string, _ probegrok.Options) (*probegrok.Result, error) {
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
	alDir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(alDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgTOML := "[approvals]\nmode = \"all\"\n" +
		"[agents.antigravity]\nenabled = true\nauth_method = \"api_key\"\n" +
		"[agents.claude]\nenabled = false\n[agents.claude_vscode]\nenabled = false\n" +
		"[agents.codex]\nenabled = false\n[agents.vscode]\nenabled = false\n" +
		"[agents.copilot_cli]\nenabled = false\n" +
		"[agents.grok]\nenabled = true\nauth_method = \"api_key\"\n[agents.muse]\nenabled = false\n"
	if err := os.WriteFile(filepath.Join(alDir, "config.toml"), []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed a stored Grok subscription auth.json to verify api_key mode never uses it.
	if err := os.MkdirAll(filepath.Join(root, ".grok-config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".grok-config", "auth.json"), []byte(`{"token":"sub"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	originalGetwd := getwd
	getwd = func() (string, error) { return root, nil }
	t.Cleanup(func() { getwd = originalGetwd })

	origAgy, origGrok := runAntigravityProbe, runGrokProbe
	t.Cleanup(func() { runAntigravityProbe, runGrokProbe = origAgy, origGrok })

	t.Setenv(config.EnvAntigravityAPIKey, "")
	t.Setenv(config.EnvGrokAPIKey, "")
	runAntigravityProbe = func(context.Context, string, antigravity.Options) (*antigravity.Result, error) {
		t.Fatal("antigravity probe launched despite missing key")
		return nil, nil
	}
	runGrokProbe = func(context.Context, string, string, probegrok.Options) (*probegrok.Result, error) {
		t.Fatal("grok probe launched despite missing key")
		return nil, nil
	}
	if err := newProbeAntigravityCmd().RunE(newProbeAntigravityCmd(), nil); err == nil || !strings.Contains(err.Error(), config.EnvAntigravityAPIKey) {
		t.Fatalf("missing antigravity key error = %v", err)
	}
	if err := newProbeGrokCmd().RunE(newProbeGrokCmd(), nil); err == nil || !strings.Contains(err.Error(), config.EnvGrokAPIKey) {
		t.Fatalf("missing grok key error = %v", err)
	}

	const agyKey, grokKey = "fixture-probe-agy-key", "fixture-probe-grok-key"
	t.Setenv(config.EnvAntigravityAPIKey, agyKey)
	t.Setenv(config.EnvGrokAPIKey, grokKey)
	var gotAgyOpts antigravity.Options
	var gotGrokAuthHome string
	var gotGrokOpts probegrok.Options
	runAntigravityProbe = func(_ context.Context, _ string, opts antigravity.Options) (*antigravity.Result, error) {
		gotAgyOpts = opts
		return &antigravity.Result{ExitCode: 0}, nil
	}
	runGrokProbe = func(_ context.Context, _ string, authHome string, opts probegrok.Options) (*probegrok.Result, error) {
		gotGrokAuthHome, gotGrokOpts = authHome, opts
		return &probegrok.Result{ExitCode: 0}, nil
	}
	var out bytes.Buffer
	agyCmd := newProbeAntigravityCmd()
	agyCmd.SetOut(&out)
	if err := agyCmd.RunE(agyCmd, nil); err != nil || gotAgyOpts.APIKey != agyKey {
		t.Fatalf("agy probe api_key = (%+v, %v)", gotAgyOpts, err)
	}
	out.Reset()
	grokCmd := newProbeGrokCmd()
	grokCmd.SetOut(&out)
	if err := grokCmd.RunE(grokCmd, nil); err != nil || gotGrokAuthHome != "" || gotGrokOpts.APIKey != grokKey {
		t.Fatalf("grok probe api_key = (authHome=%q, opts=%+v, err=%v)", gotGrokAuthHome, gotGrokOpts, err)
	}
}

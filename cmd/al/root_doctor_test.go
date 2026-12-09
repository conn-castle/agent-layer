package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentoptions"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/doctor"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func stubUpdateCheck(t *testing.T, result update.CheckResult, err error) *int {
	t.Helper()

	orig := checkForUpdate
	calls := 0
	checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		calls++
		return result, err
	}
	t.Cleanup(func() { checkForUpdate = orig })
	return &calls
}

// stubNoMCPServerWarnings keeps doctor hermetic: fixtures enable the built-in
// Agent Dispatch MCP server, whose real discovery would start the host's
// `al dispatch mcp-server`.
func stubNoMCPServerWarnings(t *testing.T) {
	t.Helper()
	orig := checkMCPServers
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return nil, warnings.MCPSummary{}, nil
	}
	t.Cleanup(func() { checkMCPServers = orig })
}

func TestDoctorCommand(t *testing.T) {
	root := t.TempDir()
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)
	stubNoMCPServerWarnings(t)

	// Test failure (no repo)
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		err := cmd.RunE(cmd, nil)
		if err == nil {
			t.Fatal("expected doctor failure in empty dir")
		}
	})

	// Test success
	writeDoctorTestRepo(t, root)
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		// Capture output? doctor prints to stdout.
		// We just care about return code for now.
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("doctor failed in valid repo: %v", err)
		}
	})
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

// Use real discovery for user servers while keeping the built-in local to the test.
type doctorUserMCPConnector struct{}

func (doctorUserMCPConnector) ConnectAndDiscover(ctx context.Context, server projection.ResolvedMCPServer) warnings.DiscoveryResult {
	if server.ID == projection.BuiltInDispatchServerID {
		return warnings.DiscoveryResult{ServerID: server.ID}
	}
	return (&warnings.RealConnector{}).ConnectAndDiscover(ctx, server)
}

func TestDoctorCommandSkipsMCPServersExcludedByOS(t *testing.T) {
	root := t.TempDir()
	writeTestRepo(t, root)
	stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)
	origModels, origMCP := checkModels, checkMCPServers
	t.Cleanup(func() { checkModels, checkMCPServers = origModels, origMCP })
	checkModels = func(*config.ProjectConfig, agentoptions.DiscoveryRequest, func(doctor.Result)) []doctor.Result {
		return nil
	}
	checkMCPServers = func(ctx context.Context, cfg *config.ProjectConfig, _ warnings.Connector, status warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return warnings.CheckMCPServers(ctx, cfg, doctorUserMCPConnector{}, status)
	}
	otherOS := "darwin"
	hostOS := "linux"
	if runtime.GOOS == "darwin" {
		otherOS = "linux"
		hostOS = "macOS (darwin)"
	}
	const excluded = `
[[mcp.servers]]
id = "foreign-os-server"
enabled = true
os = [%q]
transport = "http"
url = "http://127.0.0.1:1/mcp"
headers = { Authorization = "Bearer ${AL_OS_FILTER_TEST_SECRET}" }

[[mcp.servers]]
id = "copilot-only"
enabled = true
clients = ["copilot"]
os = [%q]
transport = "stdio"
command = "unused"
`
	t.Setenv("AL_OS_FILTER_TEST_SECRET", "")
	configPath := config.DefaultPaths(root).ConfigPath
	base, err := os.ReadFile(configPath) // #nosec G304 -- test-owned path.
	require.NoError(t, err)
	configText := strings.ReplaceAll(string(base), "enabled = true", "enabled = false")
	configText = strings.Replace(configText, "[agents.codex]\nenabled = false", "[agents.codex]\nenabled = true", 1)
	configText += fmt.Sprintf(excluded, otherOS, otherOS)
	require.NoError(t, os.WriteFile(configPath, []byte(configText+"\n[warnings]\nmcp_server_threshold = 1\n"), 0o600)) // #nosec G703 -- test-owned path.
	out, _, err := runCLICmd(t, root, "doctor")
	require.NoError(t, err, "%s", out)
	skip := "foreign-os-server: skipped on " + hostOS
	require.Contains(t, out, skip)
	require.Equal(t, 1, strings.Count(out, "foreign-os-server"), "%s", out)
	require.NotContains(t, out, "copilot-only")
	require.NotContains(t, out, "AL_OS_FILTER_TEST_SECRET")
	const checkHeader = "Checking MCP servers (1 enabled)"
	const checkDoneLine = "\n" + messages.DoctorMCPCheckDone + "\n"
	require.Contains(t, out, checkHeader)
	require.Contains(t, out, checkDoneLine)
	require.Greater(t, strings.Index(out, skip), strings.Index(out, checkHeader), "%s", out)
	require.Less(t, strings.Index(out, skip), strings.Index(out, checkDoneLine), "%s", out)
	quietOut, _, err := runCLICmd(t, root, "--quiet", "doctor")
	require.NoError(t, err, "%s", quietOut)
	require.NotContains(t, quietOut, "foreign-os-server")

	const missing = `
[[mcp.servers]]
id = "applicable-server"
enabled = true
os = [%q]
transport = "stdio"
command = %q

[warnings]
mcp_server_threshold = 2
`
	missingCommand := filepath.Join(root, "missing-mcp-command")
	require.NoError(t, os.WriteFile(configPath, []byte(configText+fmt.Sprintf(missing, runtime.GOOS, missingCommand)), 0o600)) // #nosec G703 -- test-owned path.
	out, _, err = runCLICmd(t, root, "doctor")
	require.ErrorContains(t, err, messages.DoctorFailureError)
	require.Contains(t, out, "applicable-server: error")
	require.Contains(t, out, "missing-mcp-command")
	require.Contains(t, out, warnings.CodeMCPServerUnreachable)

	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return nil, warnings.MCPSummary{}, errors.New("test discovery failure")
	}
	out, _, err = runCLICmd(t, root, "doctor")
	require.ErrorContains(t, err, messages.DoctorFailureError)
	require.Contains(t, out, "test discovery failure")
	require.NotContains(t, out, "foreign-os-server")
}

func TestDoctorCommand_MissingOptionalDocsDirIsQuiet(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepo(t, root)
	if err := os.RemoveAll(filepath.Join(root, "docs", "agent-layer")); err != nil {
		t.Fatalf("remove optional docs dir: %v", err)
	}
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)

	origInstructions := checkInstructions
	origMCP := checkMCPServers
	origPolicy := checkPolicy
	t.Cleanup(func() {
		checkInstructions = origInstructions
		checkMCPServers = origMCP
		checkPolicy = origPolicy
	})
	checkInstructions = func(string, *int) ([]warnings.Warning, error) { return nil, nil }
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return nil, warnings.MCPSummary{}, nil
	}
	checkPolicy = func(*config.ProjectConfig) []warnings.Warning { return nil }

	var out bytes.Buffer
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		cmd.SetOut(&out)
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("doctor failed with only optional docs dir missing: %v", err)
		}
	})

	output := out.String()
	if strings.Contains(output, fmt.Sprintf(messages.DoctorMissingOptionalDirFmt, "docs/agent-layer")) {
		t.Fatalf("missing optional docs dir should be quiet, got:\n%s", output)
	}
	if strings.Contains(output, fmt.Sprintf(messages.DoctorMissingRequiredDirFmt, "docs/agent-layer")) {
		t.Fatalf("expected docs/agent-layer to stop being described as required, got:\n%s", output)
	}
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_UpdateSkippedNoNetwork(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepo(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "2.0.0", Outdated: true}, nil)

	origInstructions := checkInstructions
	origMCP := checkMCPServers
	t.Cleanup(func() {
		checkInstructions = origInstructions
		checkMCPServers = origMCP
	})
	checkInstructions = func(string, *int) ([]warnings.Warning, error) { return nil, nil }
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return nil, warnings.MCPSummary{}, nil
	}

	t.Setenv(versiondispatch.EnvNoNetwork, "1")
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("doctor failed when updates are skipped: %v", err)
		}
	})
	if *calls != 0 {
		t.Fatalf("expected update check to be skipped, got %d calls", *calls)
	}
}

func TestDoctorCommand_UpdateCheckError(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepo(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{}, errors.New("update failed"))

	origInstructions := checkInstructions
	origMCP := checkMCPServers
	t.Cleanup(func() {
		checkInstructions = origInstructions
		checkMCPServers = origMCP
	})
	checkInstructions = func(string, *int) ([]warnings.Warning, error) { return nil, nil }
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return nil, warnings.MCPSummary{}, nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("doctor failed on update check error: %v", err)
		}
	})
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_UpdateCheckRateLimitedIsMinimized(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepo(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{}, &update.RateLimitError{StatusCode: 429, Status: "429 Too Many Requests"})

	origInstructions := checkInstructions
	origMCP := checkMCPServers
	t.Cleanup(func() {
		checkInstructions = origInstructions
		checkMCPServers = origMCP
	})
	checkInstructions = func(string, *int) ([]warnings.Warning, error) { return nil, nil }
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return nil, warnings.MCPSummary{}, nil
	}

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = w.Close()
		_ = r.Close()
		os.Stdout = origStdout
	})
	os.Stdout = w

	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("doctor failed on rate limit: %v", err)
		}
	})

	_ = w.Close()
	outBytes, readErr := io.ReadAll(r)
	if readErr != nil {
		t.Fatalf("read stdout: %v", readErr)
	}
	output := string(outBytes)
	if !strings.Contains(output, messages.DoctorUpdateRateLimited) {
		t.Fatalf("expected rate-limit message in output, got:\n%s", output)
	}
	if strings.Contains(output, messages.DoctorUpdateFailedRecommend) {
		t.Fatalf("expected no network-failure recommendation block on rate limit, got:\n%s", output)
	}
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_UpdateCheckDevBuild(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepo(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{
		Current:      "1.0.0-dev",
		Latest:       "1.0.0",
		CurrentIsDev: true,
	}, nil)

	origInstructions := checkInstructions
	origMCP := checkMCPServers
	t.Cleanup(func() {
		checkInstructions = origInstructions
		checkMCPServers = origMCP
	})
	checkInstructions = func(string, *int) ([]warnings.Warning, error) { return nil, nil }
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return nil, warnings.MCPSummary{}, nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("doctor failed on dev build: %v", err)
		}
	})
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_ConfigErrorSkipsWarningSystem(t *testing.T) {
	root := t.TempDir()
	writeTestRepoInvalidConfig(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)

	origInstructions := checkInstructions
	origMCP := checkMCPServers
	calledInstructions := false
	calledMCP := false
	t.Cleanup(func() {
		checkInstructions = origInstructions
		checkMCPServers = origMCP
	})
	checkInstructions = func(string, *int) ([]warnings.Warning, error) {
		calledInstructions = true
		return nil, nil
	}
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		calledMCP = true
		return nil, warnings.MCPSummary{}, nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		if err := cmd.RunE(cmd, nil); err == nil {
			t.Fatal("expected doctor error for invalid config")
		}
	})
	if calledInstructions || calledMCP {
		t.Fatal("expected warning checks to be skipped when config is invalid")
	}
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_WithWarnings(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepoWithWarnings(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "2.0.0", Outdated: true}, nil)
	stubNoMCPServerWarnings(t)
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		err := cmd.RunE(cmd, nil)
		// Doctor should fail when warnings exist
		if err == nil {
			t.Fatal("expected doctor to fail when warnings exist")
		}
		if !strings.Contains(err.Error(), "doctor checks failed") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_QuietNoiseModeStillShowsWarnings(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepoWithWarnings(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "2.0.0", Outdated: true}, nil)
	stubNoMCPServerWarnings(t)

	configToml := `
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
enabled = true

[agents.vscode]
enabled = true

[agents.copilot_cli]
enabled = true

[agents.grok]
enabled = true

[warnings]
noise_mode = "quiet"
instruction_token_threshold = 1
`
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(configToml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var out bytes.Buffer
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		cmd.SetOut(&out)
		err := cmd.RunE(cmd, nil)
		if err == nil {
			t.Fatal("expected doctor to fail when warnings exist")
		}
	})
	if !strings.Contains(out.String(), "WARNING INSTRUCTIONS_TOO_LARGE") {
		t.Fatalf("expected instructions warning output, got:\n%s", out.String())
	}
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_QuietFlagSuppressesWarningNotifications(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepoWithWarnings(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "2.0.0", Outdated: true}, nil)
	stubNoMCPServerWarnings(t)

	skillDir := filepath.Join(root, ".agent-layer", "skills", "alpha")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	skillContent := `---
name: alpha
description: test
---
Body.
`
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillContent), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	var out bytes.Buffer
	testutil.WithWorkingDir(t, root, func() {
		cmd := newRootCmd()
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--quiet", "doctor"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("doctor --quiet failed: %v\noutput:\n%s", err, out.String())
		}
	})

	output := out.String()
	if strings.Contains(output, "[WARN]") {
		t.Fatalf("expected --quiet to suppress warning results, got:\n%s", output)
	}
	if strings.Contains(output, "WARNING INSTRUCTIONS_TOO_LARGE") {
		t.Fatalf("expected --quiet to suppress warning-system output, got:\n%s", output)
	}
	if strings.Contains(output, messages.DoctorWarningSystemHeader) {
		t.Fatalf("expected --quiet to suppress warning-system header, got:\n%s", output)
	}
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_QuietFlagPreservesFailures(t *testing.T) {
	root := t.TempDir()
	writeTestRepoInvalidConfig(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)

	var out bytes.Buffer
	var execErr error
	testutil.WithWorkingDir(t, root, func() {
		cmd := newRootCmd()
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--quiet", "doctor"})
		execErr = cmd.Execute()
	})

	if execErr == nil {
		t.Fatalf("expected --quiet doctor to return non-nil error on FAIL; output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), messages.DoctorStatusFailLabel) {
		t.Fatalf("expected --quiet to preserve %q in output, got:\n%s", messages.DoctorStatusFailLabel, out.String())
	}
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_InstructionsError(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepo(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)

	origInstructions := checkInstructions
	origMCP := checkMCPServers
	t.Cleanup(func() {
		checkInstructions = origInstructions
		checkMCPServers = origMCP
	})

	checkInstructions = func(string, *int) ([]warnings.Warning, error) {
		return nil, errors.New("instructions failed")
	}
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return nil, warnings.MCPSummary{}, nil
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		err := cmd.RunE(cmd, nil)
		if err == nil {
			t.Fatal("expected doctor error")
		}
	})
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestDoctorCommand_MCPError(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepo(t, root)
	calls := stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)

	origInstructions := checkInstructions
	origMCP := checkMCPServers
	t.Cleanup(func() {
		checkInstructions = origInstructions
		checkMCPServers = origMCP
	})

	checkInstructions = func(string, *int) ([]warnings.Warning, error) {
		return nil, nil
	}
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		return nil, warnings.MCPSummary{}, errors.New("mcp failed")
	}

	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		err := cmd.RunE(cmd, nil)
		if err == nil {
			t.Fatal("expected doctor error")
		}
	})
	if *calls == 0 {
		t.Fatal("expected update check to run")
	}
}

func TestPrintResult_AllStatuses(t *testing.T) {
	cases := []struct {
		name      string
		result    doctor.Result
		wantLabel string
	}{
		{
			name:      "ok",
			result:    doctor.Result{Status: doctor.StatusOK, CheckName: "test-ok", Message: "OK message"},
			wantLabel: messages.DoctorStatusOKLabel,
		},
		{
			name:      "warn",
			result:    doctor.Result{Status: doctor.StatusWarn, CheckName: "test-warn", Message: "Warning message", Recommendation: "Fix it"},
			wantLabel: messages.DoctorStatusWarnLabel,
		},
		{
			name:      "fail",
			result:    doctor.Result{Status: doctor.StatusFail, CheckName: "test-fail", Message: "Fail message"},
			wantLabel: messages.DoctorStatusFailLabel,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			printResult(&out, tc.result)
			got := out.String()
			// The status label must match the result's status (catches a label
			// swapped between the switch arms).
			if !strings.Contains(got, tc.wantLabel) {
				t.Fatalf("output %q missing status label %q", got, tc.wantLabel)
			}
			// CheckName and Message must both be rendered on the result line.
			if !strings.Contains(got, tc.result.CheckName) {
				t.Fatalf("output %q missing check name %q", got, tc.result.CheckName)
			}
			if !strings.Contains(got, tc.result.Message) {
				t.Fatalf("output %q missing message %q", got, tc.result.Message)
			}
			// The recommendation block renders only when a recommendation is set.
			hasRecommendation := strings.Contains(got, messages.DoctorRecommendationPrefix)
			if (tc.result.Recommendation != "") != hasRecommendation {
				t.Fatalf("recommendation rendering mismatch for %q: recommendation=%q rendered=%v\noutput:\n%s",
					tc.name, tc.result.Recommendation, hasRecommendation, got)
			}
		})
	}
}

func TestPrintRecommendation_MultiLineIndent(t *testing.T) {
	var out bytes.Buffer
	printRecommendation(&out, "Line one\nLine two\n\nLine four")
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	expected := []string{
		messages.DoctorRecommendationPrefix + "Line one",
		messages.DoctorRecommendationIndent + "Line two",
		messages.DoctorRecommendationIndent,
		messages.DoctorRecommendationIndent + "Line four",
	}
	if len(lines) != len(expected) {
		t.Fatalf("unexpected line count: got %d, want %d\noutput:\n%s", len(lines), len(expected), out.String())
	}
	for i, want := range expected {
		if lines[i] != want {
			t.Fatalf("line %d mismatch: got %q, want %q", i, lines[i], want)
		}
	}
}

func TestDoctorCommand_FlatSkillsDetectedEvenWhenConfigFails(t *testing.T) {
	root := t.TempDir()
	// Set up a repo with invalid config (cfg will be nil) and flat-format skills.
	writeTestRepoInvalidConfig(t, root)
	stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)

	// Add a flat-format skill file.
	skillsDir := filepath.Join(root, ".agent-layer", "skills")
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatalf("mkdir skills: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "my-skill.md"), []byte("# test"), 0o600); err != nil {
		t.Fatalf("write flat skill: %v", err)
	}

	var out bytes.Buffer
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		cmd.SetOut(&out)
		err := cmd.RunE(cmd, nil)
		if err == nil {
			t.Fatal("expected doctor to fail")
		}
	})

	output := out.String()
	// The FlatSkills check must appear even though config loading failed.
	if !strings.Contains(output, messages.DoctorCheckNameFlatSkills) {
		t.Fatalf("expected FlatSkills check in output when config fails, got:\n%s", output)
	}
	if !strings.Contains(output, "my-skill.md") {
		t.Fatalf("expected flat skill filename in output, got:\n%s", output)
	}
}

// writeTestRepoLenientConfig writes a repo whose config fails STRICT validation
// (an unknown key) but still parses leniently, so doctor's lenient fallback runs
// and the orchestrator's CheckSecrets/CheckSkills calls execute against the
// partial config.
func writeTestRepoLenientConfig(t *testing.T, root string) {
	t.Helper()
	configDir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs", "agent-layer"), 0o700); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(configDir, "instructions"), 0o700); err != nil {
		t.Fatalf("mkdir instructions: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "instructions", "00_rules.md"), []byte("# Base"), 0o600); err != nil {
		t.Fatalf("write rules: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "commands.allow"), []byte(""), 0o600); err != nil {
		t.Fatalf("write commands.allow: %v", err)
	}
	// `definitely_unknown_key` fails strict decoding but parses leniently.
	configToml := `
definitely_unknown_key = true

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
`
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(configToml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestDoctorCommand_MalformedSkill_NoContradictorySkillsOK(t *testing.T) {
	root := t.TempDir()
	writeTestRepoLenientConfig(t, root)
	stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)
	stubNoMCPServerWarnings(t)

	// A directory-format skill whose SKILL.md fails to load, so CheckConfig's
	// lenient fallback emits a Skills FAIL and leaves cfg.Skills empty.
	skillDir := filepath.Join(root, ".agent-layer", "skills", "broken")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("no frontmatter here"), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	var out bytes.Buffer
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		cmd.SetOut(&out)
		if err := cmd.RunE(cmd, nil); err == nil {
			t.Fatal("expected doctor to fail")
		}
	})

	output := out.String()
	// The Skills load failure must be reported.
	if !strings.Contains(output, "Failed to load skills") {
		t.Fatalf("expected Skills load failure, got:\n%s", output)
	}
	// The contradictory "No skills configured" OK line must NOT appear.
	if strings.Contains(output, messages.DoctorSkillsNoneConfigured) {
		t.Fatalf("did not expect contradictory %q line, got:\n%s", messages.DoctorSkillsNoneConfigured, output)
	}
}

func TestDoctorCommand_MalformedEnv_NoMissingSecretCascade(t *testing.T) {
	root := t.TempDir()
	writeTestRepoLenientConfig(t, root)
	if err := os.MkdirAll(filepath.Join(root, ".agent-layer", "skills"), 0o700); err != nil {
		t.Fatalf("mkdir skills: %v", err)
	}
	stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)
	stubNoMCPServerWarnings(t)

	// A malformed .env (line without `=`).
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", ".env"), []byte("AL_NO_EQUALS_HERE\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	var out bytes.Buffer
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		cmd.SetOut(&out)
		if err := cmd.RunE(cmd, nil); err == nil {
			t.Fatal("expected doctor to fail")
		}
	})

	output := out.String()
	// The .env parse failure must be surfaced with an actionable next step.
	if !strings.Contains(output, "Could not read .agent-layer/.env") {
		t.Fatalf("expected .env unreadable diagnostic, got:\n%s", output)
	}
	if !strings.Contains(output, messages.DoctorEnvFileUnreadableRecommend) {
		t.Fatalf("expected actionable recommendation, got:\n%s", output)
	}
	// The misleading "Missing secret" cascade must NOT be layered on top.
	if strings.Contains(output, "Missing secret") {
		t.Fatalf("did not expect misleading Missing secret cascade, got:\n%s", output)
	}
}

func TestDoctorMCPDiscoveryOutputWithZeroEnabledServers(t *testing.T) {
	const header = "⏳ Checking MCP servers (0 enabled)"
	hostOS := "linux"
	if runtime.GOOS == "darwin" {
		hostOS = "macOS (darwin)"
	}
	for _, test := range []struct {
		name    string
		skipped []config.MCPServer
		want    string
	}{
		{name: "no skips", want: header + " done\n"},
		{
			name:    "OS-excluded server",
			skipped: []config.MCPServer{{ID: "foreign-os-server"}},
			want:    header + "\n  - foreign-os-server: skipped on " + hostOS + " (excluded by os filter)\n done\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			reporter, stop := startMCPDiscoveryReporter(nil, &output)
			require.Nil(t, reporter)
			stop()
			finishMCPDiscovery(&output, 0, test.skipped)
			require.Equal(t, test.want, output.String())
		})
	}
}

func TestRenderSizeSummary(t *testing.T) {
	intp := func(v int) *int { return &v }

	t.Run("values against thresholds", func(t *testing.T) {
		var out bytes.Buffer
		w := config.WarningsConfig{
			InstructionTokenThreshold:     intp(10000),
			MCPServerThreshold:            intp(15),
			MCPToolsTotalThreshold:        intp(60),
			MCPSchemaTokensTotalThreshold: intp(30000),
		}
		mcp := warnings.MCPSummary{Available: true, EnabledServers: 4, ReachableServers: 4, TotalTools: 38, TotalSchemaTokens: 18400}
		renderSizeSummary(&out, w, 3240, "AGENTS.md", nil, 1820, true, mcp)
		s := out.String()
		for _, want := range []string{
			"📊 Context size summary",
			"Instructions (AGENTS.md): 3240 / 10000 tokens",
			"Skills (always-loaded descriptions): 1820 / 4000 tokens",
			"MCP servers enabled: 4 / 15",
			"MCP tools (total): 38 / 60",
			"MCP tool schemas (total): 18400 / 30000 tokens",
			"Total always-loaded (estimated): ~23460 tokens",
		} {
			if !strings.Contains(s, want) {
				t.Fatalf("expected %q in summary, got:\n%s", want, s)
			}
		}
		if strings.Contains(s, "no limit set") {
			t.Fatalf("did not expect no-limit text, got:\n%s", s)
		}
		if strings.Contains(s, "unreachable") {
			t.Fatalf("did not expect partial note when all reachable, got:\n%s", s)
		}
	})

	t.Run("nil thresholds show no limit set", func(t *testing.T) {
		var out bytes.Buffer
		mcp := warnings.MCPSummary{Available: true, EnabledServers: 2, ReachableServers: 2, TotalTools: 5, TotalSchemaTokens: 1000}
		renderSizeSummary(&out, config.WarningsConfig{}, 100, "AGENTS.md", nil, 12, true, mcp)
		s := out.String()
		for _, want := range []string{
			"Instructions (AGENTS.md): 100 tokens (no limit set)",
			"Skills (always-loaded descriptions): 12 / 4000 tokens",
			"MCP servers enabled: 2 (no limit set)",
			"MCP tools (total): 5 (no limit set)",
			"MCP tool schemas (total): 1000 tokens (no limit set)",
			"Total always-loaded (estimated): ~1112 tokens",
		} {
			if !strings.Contains(s, want) {
				t.Fatalf("expected %q, got:\n%s", want, s)
			}
		}
	})

	t.Run("instruction measure error is surfaced", func(t *testing.T) {
		var out bytes.Buffer
		renderSizeSummary(&out, config.WarningsConfig{}, 0, "", errors.New("boom"), 0, true, warnings.MCPSummary{Available: true})
		s := out.String()
		if !strings.Contains(s, "Instructions: size unavailable (boom)") {
			t.Fatalf("expected instruction error surfaced, got:\n%s", s)
		}
		if !strings.Contains(s, "Total always-loaded (estimated): ~0 tokens (excludes instructions)") {
			t.Fatalf("expected total to exclude instructions, got:\n%s", s)
		}
	})

	t.Run("mcp unavailable hides totals", func(t *testing.T) {
		var out bytes.Buffer
		renderSizeSummary(&out, config.WarningsConfig{}, 100, "AGENTS.md", nil, 0, true, warnings.MCPSummary{Available: false})
		s := out.String()
		if !strings.Contains(s, "MCP servers: size unavailable") {
			t.Fatalf("expected mcp unavailable, got:\n%s", s)
		}
		if strings.Contains(s, "MCP servers enabled:") {
			t.Fatalf("did not expect enabled-servers line when unavailable, got:\n%s", s)
		}
		if !strings.Contains(s, "Total always-loaded (estimated): ~100 tokens (excludes MCP tool schemas)") {
			t.Fatalf("expected total to exclude MCP tool schemas and still print, got:\n%s", s)
		}
	})

	t.Run("partial note when some servers unreachable", func(t *testing.T) {
		var out bytes.Buffer
		mcp := warnings.MCPSummary{Available: true, EnabledServers: 3, ReachableServers: 1, TotalTools: 2, TotalSchemaTokens: 500}
		renderSizeSummary(&out, config.WarningsConfig{}, 0, "AGENTS.md", nil, 0, true, mcp)
		if !strings.Contains(out.String(), "2 of 3 enabled MCP server(s) unreachable") {
			t.Fatalf("expected partial note, got:\n%s", out.String())
		}
	})

	t.Run("partial note when some servers use oauth", func(t *testing.T) {
		var out bytes.Buffer
		mcp := warnings.MCPSummary{Available: true, EnabledServers: 2, ReachableServers: 1, OAuthUnvalidatedServers: 1, TotalTools: 5, TotalSchemaTokens: 1000}
		renderSizeSummary(&out, config.WarningsConfig{}, 0, "AGENTS.md", nil, 0, true, mcp)
		if !strings.Contains(out.String(), "1 of 2 enabled MCP server(s) use OAuth (not validated by doctor); tool and schema totals exclude them.") {
			t.Fatalf("expected oauth partial note, got:\n%s", out.String())
		}
		if strings.Contains(out.String(), "unreachable") {
			t.Fatalf("did not expect unreachable note when reachable, got:\n%s", out.String())
		}
	})

	t.Run("oauth servers are not double-counted as unreachable", func(t *testing.T) {
		var out bytes.Buffer
		mcp := warnings.MCPSummary{Available: true, EnabledServers: 3, ReachableServers: 1, OAuthUnvalidatedServers: 1}
		renderSizeSummary(&out, config.WarningsConfig{}, 0, "AGENTS.md", nil, 0, true, mcp)
		if !strings.Contains(out.String(), "1 of 3 enabled MCP server(s) unreachable") {
			t.Fatalf("expected one unreachable server, got:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "1 of 3 enabled MCP server(s) use OAuth") {
			t.Fatalf("expected one OAuth server, got:\n%s", out.String())
		}
	})

	t.Run("skills unavailable excluded from total and named", func(t *testing.T) {
		var out bytes.Buffer
		mcp := warnings.MCPSummary{Available: true, EnabledServers: 1, ReachableServers: 1, TotalTools: 2, TotalSchemaTokens: 300}
		// skillTokens is non-zero but must NOT be counted because skills are unavailable.
		renderSizeSummary(&out, config.WarningsConfig{}, 100, "AGENTS.md", nil, 999, false, mcp)
		s := out.String()
		if !strings.Contains(s, "Skills: size unavailable") {
			t.Fatalf("expected skills unavailable line, got:\n%s", s)
		}
		if strings.Contains(s, "Skills (always-loaded descriptions):") {
			t.Fatalf("did not expect skills token line when unavailable, got:\n%s", s)
		}
		// Total excludes the 999 skill tokens: 100 (instructions) + 300 (MCP schema) = 400.
		if !strings.Contains(s, "Total always-loaded (estimated): ~400 tokens (excludes skills)") {
			t.Fatalf("expected total to exclude skills, got:\n%s", s)
		}
	})
}

func TestDoctorCommand_SizeSummaryAlwaysPrinted(t *testing.T) {
	for _, quiet := range []bool{false, true} {
		name := "default"
		if quiet {
			name = "quiet"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeDoctorTestRepo(t, root)
			stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)

			origInstructions := checkInstructions
			origMeasure := measureInstructions
			origMCP := checkMCPServers
			origPolicy := checkPolicy
			t.Cleanup(func() {
				checkInstructions = origInstructions
				measureInstructions = origMeasure
				checkMCPServers = origMCP
				checkPolicy = origPolicy
			})
			checkInstructions = func(string, *int) ([]warnings.Warning, error) { return nil, nil }
			measureInstructions = func(string) (int, string, error) { return 1234, "AGENTS.md", nil }
			checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
				return nil, warnings.MCPSummary{Available: true, EnabledServers: 3, ReachableServers: 3, TotalTools: 7, TotalSchemaTokens: 4200}, nil
			}
			checkPolicy = func(*config.ProjectConfig) []warnings.Warning { return nil }

			var out bytes.Buffer
			testutil.WithWorkingDir(t, root, func() {
				cmd := newRootCmd()
				cmd.SetOut(&out)
				if quiet {
					cmd.SetArgs([]string{"--quiet", "doctor"})
				} else {
					cmd.SetArgs([]string{"doctor"})
				}
				if err := cmd.Execute(); err != nil {
					t.Fatalf("doctor command failed (quiet=%v): %v\noutput:\n%s", quiet, err, out.String())
				}
			})

			s := out.String()
			for _, want := range []string{
				messages.DoctorSizeSummaryHeader,
				"Instructions (AGENTS.md): 1234",
				"MCP servers enabled: 3",
				"MCP tools (total): 7",
				"MCP tool schemas (total): 4200",
			} {
				if !strings.Contains(s, want) {
					t.Fatalf("expected %q in doctor output (quiet=%v), got:\n%s", want, quiet, s)
				}
			}
		})
	}
}

type doctorProgressWriter struct{ lines chan string }

func (w doctorProgressWriter) Write(data []byte) (int, error) {
	w.lines <- string(data)
	return len(data), nil
}

func TestDoctorPrintsCompletedChecksWhileModelsAndUpdatesArePending(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepo(t, root)
	t.Setenv(versiondispatch.EnvNoNetwork, "")
	path := config.DefaultPaths(root).ConfigPath
	data, err := os.ReadFile(path) // #nosec G304 -- test repo.
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.Replace(string(data), "[agents.grok]\nenabled = true", "[agents.grok]\nenabled = true\nmodel = \"test-model\"", 1))
	if err := os.WriteFile(path, data, 0o600); err != nil { // #nosec G703 -- path belongs to the test repository.
		t.Fatal(err)
	}
	stubNoMCPServerWarnings(t)
	origModels, origUpdate := checkModels, checkForUpdate
	t.Cleanup(func() { checkModels, checkForUpdate = origModels, origUpdate })
	releaseModels, releaseUpdate := make(chan struct{}), make(chan struct{})
	checkModels = func(_ *config.ProjectConfig, _ agentoptions.DiscoveryRequest, report func(doctor.Result)) []doctor.Result {
		report(doctor.Result{CheckName: "claude models", Status: doctor.StatusOK, Message: "completed harness"})
		<-releaseModels
		report(doctor.Result{CheckName: "grok models", Status: doctor.StatusOK, Message: "completed grok"})
		return nil
	}
	checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		<-releaseUpdate
		return update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil
	}
	testutil.WithWorkingDir(t, root, func() {
		lines := make(chan string, 1000)
		cmd := newDoctorCmd()
		cmd.SetOut(doctorProgressWriter{lines: lines})
		done := make(chan error, 1)
		go func() { done <- cmd.RunE(cmd, nil) }()
		releasedModels, releasedUpdate := false, false
		defer func() {
			if !releasedModels {
				close(releaseModels)
			}
			if !releasedUpdate {
				close(releaseUpdate)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("doctor did not finish")
			}
		}()
		waitFor := func(want string) {
			t.Helper()
			deadline := time.After(5 * time.Second)
			for {
				select {
				case line := <-lines:
					if strings.Contains(line, want) {
						return
					}
				case <-deadline:
					t.Fatalf("doctor did not print %q before pending checks completed", want)
				}
			}
		}
		waitFor("Skills")
		waitFor("completed harness")
		waitFor("Waiting for harness models: grok")
		close(releaseUpdate)
		releasedUpdate = true
		waitFor(messages.DoctorCheckNameUpdate)
		close(releaseModels)
		releasedModels = true
		waitFor("completed grok")
	})
}

func TestDoctorInterruptStopsVersionCheckAndSkipsLaterWork(t *testing.T) {
	root := t.TempDir()
	writeDoctorTestRepo(t, root)
	stubUpdateCheck(t, update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil)
	origModels, origMCP := checkModels, checkMCPServers
	t.Cleanup(func() { checkModels, checkMCPServers = origModels, origMCP })
	checkModels = func(*config.ProjectConfig, agentoptions.DiscoveryRequest, func(doctor.Result)) []doctor.Result {
		return nil
	}
	checkMCPServers = func(context.Context, *config.ProjectConfig, warnings.Connector, warnings.MCPDiscoveryStatusFunc) ([]warnings.Warning, warnings.MCPSummary, error) {
		t.Error("MCP discovery started after cancellation")
		return nil, warnings.MCPSummary{}, nil
	}
	// agy is checked first and hangs; grok would run next if cancellation were ignored.
	binDir := t.TempDir()
	started, later := filepath.Join(binDir, "agy-started"), filepath.Join(binDir, "grok-started")
	for name, script := range map[string]string{
		"agy":  "#!/bin/sh\n: > \"" + started + "\"\nexec /bin/sleep 30\n",
		"grok": "#!/bin/sh\n: > \"" + later + "\"\necho grok 1.0.0\n",
	} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o700); err != nil { // #nosec G306 -- test writes an executable shell stub (PATH-shadowed) for doctor subprocess checks.
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	testutil.WithWorkingDir(t, root, func() {
		cmd := newDoctorCmd()
		cmd.SetOut(io.Discard)
		cmd.SetContext(ctx)
		startedAt := time.Now()
		if err := cmd.RunE(cmd, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("doctor error = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(startedAt); elapsed > 4*time.Second {
			t.Fatalf("doctor took %s to return after interrupt", elapsed)
		}
	})
	if _, err := os.Stat(later); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("grok version check ran after cancellation: %v", err)
	}
}

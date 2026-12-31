package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/clients/muse"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/skillvalidator"
)

func TestCheckConfig_LenientFallback_InjectsBuiltInEnv_NoEnvFile(t *testing.T) {
	root := newFallbackProject(t, fallbackConfig, nil)

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config

	configResult := requireResultByCheckName(t, results, messages.DoctorCheckNameConfig)
	if configResult.Status != StatusFail {
		t.Fatalf("expected config FAIL result, got %v", results)
	}
	if cfg == nil || !load.EnvAvailable {
		t.Fatalf("expected a lenient config with usable env, got %+v", load)
	}

	// AL_REPO_ROOT must still be injected even when .env is missing.
	got := cfg.Env[config.BuiltinRepoRootEnvVar]
	if got != root {
		t.Fatalf("expected %s=%q even without .env file, got %q", config.BuiltinRepoRootEnvVar, root, got)
	}
}

func TestCheckConfig_LenientFallback_MalformedEnv_ReportsSecretsFailure(t *testing.T) {
	root := newFallbackProject(t, fallbackConfig, new("AL_BROKEN_LINE_NO_EQUALS\n"))

	results, load := CheckConfigForWorkspace(root, root)
	cfg := load.Config

	secretsResult := requireResultByCheckName(t, results, messages.DoctorCheckNameSecrets)
	if secretsResult.Status != StatusFail {
		t.Fatalf("expected Secrets FAIL for malformed .env, got %v", secretsResult)
	}
	if load.EnvAvailable {
		t.Fatalf("expected EnvAvailable=false for malformed .env, got %+v", load)
	}
	if secretsResult.Recommendation != messages.DoctorEnvFileUnreadableRecommend {
		t.Fatalf("expected actionable recommendation, got %q", secretsResult.Recommendation)
	}

	if cfg == nil {
		t.Fatal("expected non-nil config from lenient fallback")
	}
	// AL_REPO_ROOT must still be injected so downstream MCP resolution does not
	// produce false positives even when .env failed to parse.
	if got := cfg.Env[config.BuiltinRepoRootEnvVar]; got != root {
		t.Fatalf("expected %s=%q even with malformed .env, got %q", config.BuiltinRepoRootEnvVar, root, got)
	}
}

func TestCheckSecretsNoRequired(t *testing.T) {
	// Config with no MCP servers = no required secrets
	cfg := &config.ProjectConfig{
		Config: config.Config{
			MCP: config.MCPConfig{
				Servers: []config.MCPServer{},
			},
		},
		Env: map[string]string{},
	}

	results := CheckSecrets(cfg)
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Status != StatusOK {
		t.Errorf("expected OK status, got %s", results[0].Status)
	}
	if results[0].Message != messages.DoctorNoRequiredSecrets {
		t.Errorf("unexpected message: %s", results[0].Message)
	}
}

// stubCLI replaces the binary lookup and command runner for the test.
func stubCLI(t *testing.T, lookPath func(string) (string, error), output func(context.Context, string, ...string) ([]byte, error)) {
	t.Helper()
	originalLookPath, originalCommandOutput := lookPathFunc, commandOutputFunc
	t.Cleanup(func() { lookPathFunc, commandOutputFunc = originalLookPath, originalCommandOutput })
	lookPathFunc, commandOutputFunc = lookPath, output
}

func foundInTestBin(file string) (string, error) { return "/test/bin/" + file, nil }

// stubCLIVersion makes every binary resolvable and report the given --version result.
func stubCLIVersion(t *testing.T, output string, err error) {
	t.Helper()
	stubCLI(t, foundInTestBin, func(context.Context, string, ...string) ([]byte, error) { return []byte(output), err })
}

func requireSingleResult(t *testing.T, results []Result, status Status) Result {
	t.Helper()
	if len(results) != 1 || results[0].Status != status {
		t.Fatalf("results = %#v, want one with status %s", results, status)
	}
	return results[0]
}

func TestCheckAgents(t *testing.T) {
	// Match the real `agy --version` output shape so the tightened
	// agyVersionRE (anchored on `^agy <version>`) finds the version.
	stubCLIVersion(t, "agy 1.0.0\n", nil)
	cfg := &config.ProjectConfig{Config: config.Config{Agents: config.AgentsConfig{
		Antigravity:  config.AntigravityConfig{Enabled: new(true)},
		Claude:       config.ClaudeConfig{Enabled: new(false)},
		ClaudeVSCode: config.EnableOnlyConfig{Enabled: new(false)},
		Codex:        config.CodexConfig{Enabled: nil},
		VSCode:       config.EnableOnlyConfig{Enabled: new(true)},
		CopilotCLI:   config.AgentConfig{Enabled: new(false)},
	}}}

	statusMap := make(map[string]Status)
	for _, r := range CheckAgents(context.Background(), cfg) {
		statusMap[r.Message] = r.Status
	}
	// Disabled and unset agents are informational, not a problem.
	for _, message := range []string{
		"Agent enabled: Antigravity",
		"Agent disabled: Claude",
		"Agent disabled: Codex",
		"Agent disabled: CopilotCLI",
		"Antigravity version OK: 1.0.0",
	} {
		if statusMap[message] != StatusOK {
			t.Errorf("%q status = %q, want %s", message, statusMap[message], StatusOK)
		}
	}
}

func TestCommandOutputWithTimeoutStopsOwnedProcesses(t *testing.T) {
	// The leader records its child, which retains output after the leader is done.
	writeScript := func(t *testing.T, leaderTail string) (string, string) {
		t.Helper()
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "child")
		scriptPath := filepath.Join(dir, "version.sh")
		script := "#!/bin/sh\ntrap '' TERM\n/bin/sleep 30 &\necho $! > \"" + pidFile + "\"\necho agy 1.0.0\n" + leaderTail
		if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(scriptPath, 0o700); err != nil { // #nosec G302 -- test needs an executable shell stub for subprocess cleanup coverage.
			t.Fatal(err)
		}
		return scriptPath, pidFile
	}
	assertChildStopped := func(t *testing.T, pidFile string) {
		t.Helper()
		data, err := os.ReadFile(pidFile) // #nosec G304 -- owned fixture PID path.
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 0 {
			t.Fatalf("child pid = %q: %v", data, err)
		}
		state, psErr := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output() // #nosec G204 -- test-owned PID.
		var exit *exec.ExitError
		if (psErr != nil && (!errors.As(psErr, &exit) || exit.ExitCode() != 1)) || (psErr == nil && !strings.HasPrefix(strings.TrimSpace(string(state)), "Z")) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d still running after return: state=%q ps=%v", pid, state, psErr)
		}
	}

	t.Run("leader exits", func(t *testing.T) {
		scriptPath, pidFile := writeScript(t, "")
		startedAt := time.Now()
		output, err := commandOutputWithTimeout(context.Background(), 5*time.Second, scriptPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(output) != "agy 1.0.0\n" {
			t.Fatalf("output = %q", output)
		}
		if elapsed := time.Since(startedAt); elapsed > 3*time.Second {
			t.Fatalf("command took too long: %s", elapsed)
		}
		assertChildStopped(t, pidFile)
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		scriptPath, pidFile := writeScript(t, "/bin/sleep 30\n")
		startedAt := time.Now()
		_, err := commandOutputWithTimeout(context.Background(), 200*time.Millisecond, scriptPath)
		if !errors.Is(err, context.DeadlineExceeded) || err.Error() != "command timed out after 200ms: context deadline exceeded" {
			t.Fatalf("expected classified deadline error, got: %v", err)
		}
		if elapsed := time.Since(startedAt); elapsed > 3*time.Second {
			t.Fatalf("command timeout took too long: %s", elapsed)
		}
		assertChildStopped(t, pidFile)
	})

	t.Run("caller cancelled", func(t *testing.T) {
		scriptPath, pidFile := writeScript(t, "/bin/sleep 30\n")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if data, err := os.ReadFile(pidFile); err == nil && len(data) > 0 { // #nosec G304 -- owned fixture PID path.
					cancel()
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		startedAt := time.Now()
		_, err := commandOutputWithTimeout(ctx, 5*time.Second, scriptPath)
		if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected cancellation error, got: %v", err)
		}
		if elapsed := time.Since(startedAt); elapsed > 3*time.Second {
			t.Fatalf("cancellation took too long: %s", elapsed)
		}
		assertChildStopped(t, pidFile)
	})
}

func TestCheckAgentsCancellationSkipsLaterVersionChecks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls []string
	stubCLI(t, foundInTestBin, func(ctx context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name)
		cancel()
		return nil, ctx.Err()
	})
	cfg := &config.ProjectConfig{Config: config.Config{Agents: config.AgentsConfig{
		Antigravity: config.AntigravityConfig{Enabled: new(true)},
		Grok:        config.GrokConfig{Enabled: new(true)},
		Muse:        config.MuseConfig{Enabled: new(true)},
	}}}

	results := CheckAgents(ctx, cfg)
	if len(calls) != 1 || calls[0] != "/test/bin/agy" {
		t.Fatalf("version calls = %v, want only agy", calls)
	}
	for _, r := range results {
		if strings.Contains(r.Message, "version") || strings.Contains(r.Message, context.Canceled.Error()) {
			t.Fatalf("cancelled check reported a binary result: %#v", r)
		}
	}
}

// binaryCase is one --version outcome and the single result it must produce.
type binaryCase struct {
	name          string
	output        string
	outputErr     error
	status        Status
	message       string // Exact message, when set.
	contains      string
	omits         string
	recommendHint string
}

// runBinaryCases checks the missing-binary result and each --version outcome.
func runBinaryCases(t *testing.T, check func(context.Context) []Result, missing binaryCase, cases []binaryCase) {
	t.Helper()
	verify := func(t *testing.T, tc binaryCase) {
		t.Helper()
		result := requireSingleResult(t, check(context.Background()), tc.status)
		if (tc.message != "" && result.Message != tc.message) || !strings.Contains(result.Message, tc.contains) ||
			(tc.omits != "" && strings.Contains(result.Message, tc.omits)) || !strings.Contains(result.Recommendation, tc.recommendHint) {
			t.Fatalf("unexpected result: %#v", result)
		}
	}
	t.Run("missing", func(t *testing.T) {
		stubCLI(t, func(string) (string, error) { return "", os.ErrNotExist }, nil)
		verify(t, missing)
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubCLIVersion(t, tc.output, tc.outputErr)
			verify(t, tc)
		})
	}
}

func TestCheckAntigravityBinary(t *testing.T) {
	const unparseable = "Could not parse Antigravity version"
	runBinaryCases(t, CheckAntigravityBinary, binaryCase{status: StatusFail, message: messages.DoctorAntigravityNotFound}, []binaryCase{
		{name: "too old", output: "agy 0.9.9\n", status: StatusFail, contains: "below required"},
		{name: "ok", output: "agy 1.0.1\n", status: StatusOK, message: "Antigravity version OK: 1.0.1"},
		{name: "ok at boundary 1.0.0", output: "agy 1.0.0\n", status: StatusOK},
		{name: "ok at large major", output: "agy 12.0.0\n", status: StatusOK},
		// Antigravity 1.0.x's `agy --version` prints just the bare triple with no
		// `agy` prefix. The parser must accept it.
		{name: "ok with bare version output", output: "1.0.2\n", status: StatusOK, message: "Antigravity version OK: 1.0.2"},
		{name: "ok with bare v-prefixed version output", output: "v1.0.2\n", status: StatusOK, message: "Antigravity version OK: 1.0.2"},
		{name: "too old with bare version output", output: "0.9.9\n", status: StatusFail, contains: "below required"},
		// The bare-version path only accepts output whose ENTIRE trimmed content
		// is a version triple, so trailing content must not be silently accepted.
		{name: "rejects bare version with trailing content", output: "1.0.2 (build 99)\n", status: StatusFail, contains: unparseable},
		{name: "version command failed", output: "agy", outputErr: errors.New("boom"), status: StatusFail, contains: "Failed to read Antigravity version", recommendHint: "agy"},
		{name: "unparseable version output", output: "agy custom-build\n", status: StatusFail, contains: unparseable, omits: "agy custom-build"},
		// Locks in current behavior: a calendar version after `agy` is treated as a
		// real semver (2026 > 1). A future tightening should be a conscious choice.
		{name: "calendar version after agy keyword is accepted", output: "agy 2026.05.21\n", status: StatusOK},
		// `build` sits between `agy` and the digits, so this must be unparseable
		// rather than "below required": a build timestamp is not a version.
		{name: "rejects dotted-numeric build noise without version keyword", output: "agy build 2026.05.21\n", status: StatusFail, contains: unparseable},
	})
}

// Every Grok binary problem is a warning, never a failure.
func TestCheckGrokBinary(t *testing.T) {
	runBinaryCases(t, CheckGrokBinary, binaryCase{status: StatusWarn, message: messages.DoctorGrokNotFound}, []binaryCase{
		{name: "too old", output: "grok 1.0.2 (deadbeef) [stable]\n", status: StatusWarn, contains: "below tested"},
		{name: "version command failure", outputErr: errors.New("version failed"), status: StatusWarn, contains: "Failed to read Grok version"},
		{name: "unparseable version", output: "grok development build sentinel-raw-output", status: StatusWarn, contains: "Could not parse", omits: "sentinel-raw-output"},
		{name: "ok at tested pin", output: "grok " + grok.SupportedVersion + " (deadbeef) [stable]\n", status: StatusOK, message: "Grok version OK: " + grok.SupportedVersion},
	})
}

func TestVersionProbeStripsBillingEnvVars(t *testing.T) {
	const fixtureKey = "fixture-doctor-probe-key-123"
	t.Setenv("AL_ANTIGRAVITY_API_KEY", fixtureKey)
	t.Setenv("GEMINI_API_KEY", fixtureKey)
	stub := filepath.Join(t.TempDir(), "probe-bin")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf 'al=%s native=%s\\n' \"$AL_ANTIGRAVITY_API_KEY\" \"$GEMINI_API_KEY\"\n"), 0o700); err != nil { // #nosec G306 -- test fixture script.
		t.Fatal(err)
	}
	out, err := commandOutputWithTimeout(context.Background(), 5*time.Second, stub, "--version")
	if err != nil || string(out) != "al= native=\n" {
		t.Fatalf("commandOutputWithTimeout = (%q, %v), want stripped env", out, err)
	}
}

func TestCheckMuseBinary(t *testing.T) {
	stubCLI(t, func(file string) (string, error) {
		if file != "muse" {
			t.Fatalf("lookup = %q", file)
		}
		return "/test/bin/muse", nil
	}, func(context.Context, string, ...string) ([]byte, error) { return []byte("muse 1.3.0-R3401.1\n"), nil })
	if result := requireSingleResult(t, CheckMuseBinary(context.Background()), StatusOK); !strings.Contains(result.Message, "Muse 1.3.0") {
		t.Fatalf("unexpected result: %#v", result)
	}
}

// TestCheckBinaries_OverflowingVersionSegment pins the exact results each
// binary check reports when a version segment overflows int, including the
// bare strconv error text in the Grok compare-failure message.
func TestCheckBinaries_OverflowingVersionSegment(t *testing.T) {
	const overflowVersion = "99999999999999999999.0.0"
	tests := []struct {
		name   string
		check  func(context.Context) []Result
		output string
		want   Result
	}{
		{
			name:   "Grok",
			check:  CheckGrokBinary,
			output: "grok " + overflowVersion + " (deadbeef) [stable]\n",
			want: Result{
				Status:         StatusWarn,
				CheckName:      messages.DoctorCheckNameAgents,
				Message:        `Could not compare Grok version "99999999999999999999.0.0": strconv.Atoi: parsing "99999999999999999999": value out of range`,
				Recommendation: grokInstallRecommend(),
			},
		},
		{
			name:   "Antigravity",
			check:  CheckAntigravityBinary,
			output: "agy " + overflowVersion + "\n",
			want: Result{
				Status:         StatusFail,
				CheckName:      messages.DoctorCheckNameAgents,
				Message:        messages.DoctorAntigravityVersionUnknown,
				Recommendation: messages.DoctorAntigravityInstallRecommend,
			},
		},
		{
			name:   "Muse",
			check:  CheckMuseBinary,
			output: "muse " + overflowVersion + "\n",
			want: Result{
				Status:         StatusWarn,
				CheckName:      messages.DoctorCheckNameAgents,
				Message:        "Muse 99999999999999999999.0.0 is older than tested version " + muse.SupportedVersion,
				Recommendation: "Upgrade Muse Code.",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubCLIVersion(t, tt.output, nil)
			results := tt.check(context.Background())
			if len(results) != 1 || results[0] != tt.want {
				t.Fatalf("results = %#v, want [%#v]", results, tt.want)
			}
		})
	}
}

func TestParseGrokVersionFormats(t *testing.T) {
	tests := map[string]string{
		"1.0.5":                       "1.0.5",
		"grok version v1.2.3\n":       "1.2.3",
		"header\ngrok 2.3.4 stable\n": "2.3.4",
		"grok development build 2026": "",
	}
	for input, expected := range tests {
		if got := parseCLIVersion(input, grokVersionRE); got != expected {
			t.Errorf("parseCLIVersion(%q, grokVersionRE) = %q, want %q", input, got, expected)
		}
	}
}

// TestCheckAgents_DisabledAntigravitySkipsBinaryCheck asserts F-A-17: when
// Antigravity is disabled (or unset), CheckAgents must NOT invoke the binary
// check, so the user is not failed for missing `agy` on a Claude-only repo.
func TestCheckAgents_DisabledAntigravitySkipsBinaryCheck(t *testing.T) {
	stubCLI(t, func(file string) (string, error) {
		t.Errorf("looked up %q while Antigravity is disabled", file)
		return "", os.ErrNotExist
	}, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		t.Errorf("ran %q while Antigravity is disabled", name)
		return nil, errors.New("should not be invoked")
	})
	cfg := &config.ProjectConfig{Config: config.Config{Agents: config.AgentsConfig{
		Antigravity: config.AntigravityConfig{Enabled: new(false)},
	}}}
	if len(CheckAgents(context.Background(), cfg)) == 0 {
		t.Fatal("expected at least the disabled-agent informational result")
	}
}

func TestCheckSkills_NoSkills(t *testing.T) {
	result := requireSingleResult(t, CheckSkills(&config.ProjectConfig{}), StatusOK)
	if result.CheckName != messages.DoctorCheckNameSkills || result.Message != messages.DoctorSkillsNoneConfigured {
		t.Fatalf("unexpected result: %#v", result)
	}
}

// writeTestSkill writes a directory-format project skill, appending any extra
// frontmatter lines, and returns its config entry.
func writeTestSkill(t *testing.T, root, name, description, extraFrontmatter string) config.Skill {
	t.Helper()
	path := filepath.Join(root, ".agent-layer", "skills", name, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir skill %s: %v", name, err)
	}
	content := fmt.Sprintf("---\nname: %s\ndescription: %s\n%s---\nBody.\n", name, description, extraFrontmatter)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write skill %s: %v", name, err)
	}
	return config.Skill{Name: name, Description: description, SourcePath: path}
}

func TestCheckSkills_Frontmatter(t *testing.T) {
	for _, tc := range []struct {
		name, description, extra string
		status                   Status
		contains                 []string
	}{
		{"compliant", "test", "", StatusOK, []string{"Skills validated successfully"}},
		{"accepts unknown frontmatter", "test", "foo: bar\n", StatusOK, nil},
		{"description too long warns", strings.Repeat("a", skillvalidator.MaxDescriptionLength+1), "", StatusWarn, []string{"description", "exceeds"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			skill := writeTestSkill(t, root, "alpha", tc.description, tc.extra)
			result := requireSingleResult(t, CheckSkills(&config.ProjectConfig{Root: root, Skills: []config.Skill{skill}}), tc.status)
			for _, text := range tc.contains {
				if !strings.Contains(result.Message, text) {
					t.Fatalf("message %q lacks %q", result.Message, text)
				}
			}
		})
	}
}

// writeCatalogSkillsTotalingChars writes directory-format skills whose names
// (a fixed 6 chars each, "cat000"..) plus descriptions sum to exactly totalChars
// of ASCII, with each description kept under the 1,024-char per-skill limit so no
// per-skill findings fire. EstimateTokens of the concatenated catalog depends only
// on the total ASCII length, so callers can pin the doctor token-budget boundary.
func writeCatalogSkillsTotalingChars(t *testing.T, root string, totalChars int) []config.Skill {
	t.Helper()
	const nameLen = 6    // "cat000"
	const maxDesc = 1000 // stays under the 1,024 per-skill description limit
	if totalChars < nameLen {
		t.Fatalf("totalChars %d too small for one skill", totalChars)
	}
	n := (totalChars + (nameLen + maxDesc) - 1) / (nameLen + maxDesc)
	descTotal := totalChars - nameLen*n
	if descTotal < 0 {
		t.Fatalf("totalChars %d too small for %d skill names", totalChars, n)
	}
	base, extra := descTotal/n, descTotal%n
	skills := make([]config.Skill, 0, n)
	for i := 0; i < n; i++ {
		descLen := base
		if i < extra {
			descLen++
		}
		name := fmt.Sprintf("cat%03d", i)
		description := strings.Repeat("a", descLen)
		skills = append(skills, writeTestSkill(t, root, name, description, ""))
	}
	return skills
}

func TestCheckSkills_CatalogMetadataBoundary(t *testing.T) {
	for _, tc := range []struct{ chars, wantWarnings int }{
		// EstimateTokens == 4,000 (ceil(ceil(10908/3)*1.1)), exactly the budget.
		{10908, 0},
		// EstimateTokens == 4,001, one token over the budget.
		{10909, 1},
	} {
		t.Run(strconv.Itoa(tc.chars), func(t *testing.T) {
			root := t.TempDir()
			results := CheckSkills(&config.ProjectConfig{Root: root, Skills: writeCatalogSkillsTotalingChars(t, root, tc.chars)})
			warnings := 0
			for _, result := range results {
				if !strings.Contains(result.Message, "Skill catalog metadata exceeds") {
					continue
				}
				warnings++
				if result.Status != StatusWarn {
					t.Fatalf("status = %s, want %s (%#v)", result.Status, StatusWarn, result)
				}
			}
			if warnings != tc.wantWarnings {
				t.Fatalf("catalog-size warnings = %d, want %d: %#v", warnings, tc.wantWarnings, results)
			}
		})
	}
}

func TestSkillCatalogMetadata_ConcatenatesTrimmedText(t *testing.T) {
	cfg := &config.ProjectConfig{
		Skills: []config.Skill{
			{Name: "  alpha ", Description: " first "},
			{Name: "界", Description: "二"},
		},
	}

	if text := SkillCatalogMetadata(cfg); text != "alphafirst界二" {
		t.Fatalf("unexpected concatenated text: %q", text)
	}
}

func TestCheckSkills_ParseFailure(t *testing.T) {
	root := t.TempDir()
	result := requireSingleResult(t, CheckSkills(&config.ProjectConfig{
		Root:   root,
		Skills: []config.Skill{{Name: "missing", SourcePath: filepath.Join(root, ".agent-layer", "skills", "missing", "SKILL.md")}},
	}), StatusFail)
	if result.Recommendation != messages.DoctorSkillValidationRecommend {
		t.Fatalf("recommendation = %q, want %q", result.Recommendation, messages.DoctorSkillValidationRecommend)
	}
}

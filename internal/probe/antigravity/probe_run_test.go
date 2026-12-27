package antigravity

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/probe"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

const headlessPermissionDenial = `no output produced — a tool required the "command" permission that headless mode cannot prompt for`

const healthyFakeAgyBody = `mkdir -p "$log_dir"
cat > "$log_dir/cli.log" <<'LOG'
I0101 00:00:00.000000 1 cli_setting_manager.go:42] CLI settings initialized: permissions=allow[command(echo PROBEALLOWMARKER)]
I0101 00:00:00.000000 1 migrate.go:17] Migrating file /cfg/antigravity-cli/mcp_config.json to /cfg/config/mcp_config.json
I0101 00:00:00.000000 1 discovery.go:88] MCP server probe-mcp registered
LOG
printf '%s' "PROBEMCPTOOL33" > "$AL_PROBE_MCP_MARKER"
echo "INSTRUCTIONMARKER88 WORKSPACEALLOWMARKER"
echo "skills: probe-marker-skill, shared-tier-dup, global-only-skill"
echo "mcp servers: probe-mcp"
`

// installFakeAgy puts an `agy` stand-in on PATH whose run body is supplied by
// the caller, so a probe can be driven over the same command line, workspace,
// and log directory the real client is given. The stand-in reproduces the
// original empty-stdout permission denial unless both probe-only flags are
// present, and records the print-mode argv for process-boundary assertions.
func installFakeAgy(t *testing.T, runBody string) string {
	t.Helper()
	return installFakeAgyWithVersion(t, "", runBody)
}

func installFakeAgyWithVersion(t *testing.T, versionBody, runBody string) string {
	t.Helper()
	if versionBody == "" {
		versionBody = "echo \"agy 1.2.3-fake\"\nexit 0\n"
	}
	binDir := t.TempDir()
	argsFile := filepath.Join(binDir, "last-print-args")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
` + versionBody + `fi
gemini_dir=""
has_skip=0
has_sandbox=0
: > "` + argsFile + `"
for arg in "$@"; do
  printf '%s\n' "$arg" >> "` + argsFile + `"
  case "$arg" in
    --gemini_dir=*) gemini_dir="${arg#--gemini_dir=}" ;;
    --dangerously-skip-permissions) has_skip=1 ;;
    --sandbox) has_sandbox=1 ;;
  esac
done
log_dir="$gemini_dir/antigravity-cli/log"
if [ "$has_skip" != 1 ] || [ "$has_sandbox" != 1 ]; then
  echo "no output produced — a tool required the \"command\" permission that headless mode cannot prompt for" >&2
  exit 0
fi
` + runBody
	path := filepath.Join(binDir, "agy")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { // #nosec G306 -- the fake client must be executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsFile
}

func readFakeAgyArgs(t *testing.T, argsFile string) []string {
	t.Helper()
	data, err := os.ReadFile(argsFile) // #nosec G304 -- test-owned fake argv file.
	if err != nil {
		t.Fatalf("read fake agy args: %v", err)
	}
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func assertHeadlessPermissionDenial(t *testing.T, agyPath string, args []string) {
	t.Helper()
	cmd := exec.Command(agyPath, args...) // #nosec G204 -- test-owned fake client and argv.
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("denial run failed: %v\nstderr: %s", err, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.Bytes())
	}
	if got := strings.TrimSpace(stderr.String()); got != headlessPermissionDenial {
		t.Fatalf("stderr = %q, want %q", got, headlessPermissionDenial)
	}
}

// TestProbeReportsObservedCapabilitiesFromRealArtifacts covers the probe's
// reason to exist: the capability matrix must be derived from artifacts the
// client actually produced in the seeded workspace — its log, its stdout, and
// the MCP fixture it invoked — never assumed. A run that produces those
// artifacts is the only thing that may report live MCP support.
func TestProbeReportsObservedCapabilitiesFromRealArtifacts(t *testing.T) {
	installFakeAgy(t, healthyFakeAgyBody)

	result, err := Probe(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("probe of a healthy client failed: %v", err)
	}
	if result.ExitCode != 0 || result.TimedOut || result.Error != "" {
		t.Fatalf("healthy run reported exit=%d timedOut=%t error=%q", result.ExitCode, result.TimedOut, result.Error)
	}
	if result.AgyVersion != "agy 1.2.3-fake" {
		t.Fatalf("agy version = %q, want the version the client reported", result.AgyVersion)
	}
	want := CapabilityMatrix{
		PermissionsLoaded:        true,
		MCPConfigMigrated:        true,
		MCPRuntimeDiscovery:      true,
		MCPToolInvoked:           true,
		WorkspacePermissionsRead: true,
		InstructionsLoaded:       true,
		SkillNamesVisible:        true,
		MCPConfigNamesVisible:    true,
		SharedSkillDedupObserved: true,
	}
	if result.Capabilities != want {
		t.Fatalf("capabilities = %#v, want %#v", result.Capabilities, want)
	}
	if len(result.Evidence) != 9 {
		t.Fatalf("evidence = %#v, want one entry per observed capability", result.Evidence)
	}

	// The probe must hand the client a workspace that can distinguish the
	// capabilities it reports; without these seeds the matrix means nothing.
	for _, seeded := range []string{
		filepath.Join(result.WorkspaceDir, "AGENTS.md"),
		filepath.Join(result.WorkspaceDir, ".agents", "mcp_config.json"),
		filepath.Join(result.WorkspaceDir, ".agents", "skills", "shared-tier-dup", "SKILL.md"),
		filepath.Join(result.AgyConfigDir, "skills", "shared-tier-dup", "SKILL.md"),
		filepath.Join(result.AgyConfigDir, "antigravity-cli", "mcp_config.json"),
		filepath.Join(result.AgyConfigDir, "antigravity-cli", "settings.json"),
	} {
		if _, err := os.Stat(seeded); err != nil {
			t.Fatalf("probe workspace is missing %s: %v", seeded, err)
		}
	}
	if result.LogPath != filepath.Join(result.AgyConfigDir, "antigravity-cli", "log", "cli.log") {
		t.Fatalf("log path = %q, want the client log the probe read", result.LogPath)
	}
	stdout, err := os.ReadFile(filepath.Join(result.ProbeDir, "stdout.txt"))
	if err != nil || !strings.Contains(string(stdout), "INSTRUCTIONMARKER88") {
		t.Fatalf("probe did not retain the client stdout it parsed: %v", err)
	}
	settings, err := os.ReadFile(filepath.Join(result.AgyConfigDir, "antigravity-cli", "settings.json")) // #nosec G304 -- probe-owned fixture path.
	if err != nil {
		t.Fatalf("read seeded settings: %v", err)
	}
	if !strings.Contains(string(settings), "PROBEALLOWMARKER") || !strings.Contains(string(settings), `"command(rm -rf)"`) {
		t.Fatalf("seeded allow/deny markers missing from settings.json:\n%s", settings)
	}
}

// TestProbeHeadlessRunRequiresAutoApprovalAndSandbox pins the process contract
// that makes the fixed prompt runnable without an interactive prompt: the
// mock reproduces agy 1.1.8's empty-stdout permission denial unless both
// probe-only flags are present, and Probe must pass those exact arguments.
func TestProbeHeadlessRunRequiresAutoApprovalAndSandbox(t *testing.T) {
	argsFile := installFakeAgy(t, healthyFakeAgyBody)
	agyPath, err := exec.LookPath("agy")
	if err != nil {
		t.Fatalf("look up fake agy: %v", err)
	}

	printArgs := []string{"--gemini_dir=" + t.TempDir(), "--print-timeout=30s", "--print", probePrompt}
	t.Run("missing both flags", func(t *testing.T) {
		assertHeadlessPermissionDenial(t, agyPath, printArgs)
	})
	t.Run("skip permissions without sandbox", func(t *testing.T) {
		assertHeadlessPermissionDenial(t, agyPath, append([]string{"--dangerously-skip-permissions"}, printArgs...))
	})
	t.Run("sandbox without skip permissions", func(t *testing.T) {
		assertHeadlessPermissionDenial(t, agyPath, append([]string{"--sandbox"}, printArgs...))
	})

	tmpRoot := t.TempDir()
	result, err := Probe(context.Background(), tmpRoot)
	if err != nil {
		t.Fatalf("probe of a healthy client failed: %v", err)
	}
	if result.ExitCode != 0 || result.TimedOut || result.Error != "" {
		t.Fatalf("healthy run reported exit=%d timedOut=%t error=%q", result.ExitCode, result.TimedOut, result.Error)
	}
	if !result.Capabilities.InstructionsLoaded {
		t.Fatalf("probe with both flags still produced no stdout-derived capabilities: %#v", result.Capabilities)
	}

	args := readFakeAgyArgs(t, argsFile)
	for _, want := range []string{
		"--dangerously-skip-permissions",
		"--sandbox",
		"--print-timeout=30s",
		"--print",
		probePrompt,
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("probe argv %q missing %q", args, want)
		}
	}
	if !slices.ContainsFunc(args, func(arg string) bool {
		dir, ok := strings.CutPrefix(arg, "--gemini_dir=")
		return ok && strings.HasSuffix(dir, string(filepath.Separator)+"agycfg") && !strings.HasPrefix(dir, tmpRoot)
	}) {
		t.Fatalf("probe argv %q must stage --gemini_dir outside tmpRoot %q", args, tmpRoot)
	}
}

// TestProbeReportsFailedRunsWithoutClaimingCapabilities covers the other half
// of the contract: a client that fails still yields a report, and that report
// must carry the failure rather than an empty success. Claiming capabilities
// from a failed run would be worse than reporting nothing.
func TestProbeReportsFailedRunsWithoutClaimingCapabilities(t *testing.T) {
	installFakeAgy(t, `echo "client exploded" >&2
exit 3
`)

	result, err := Probe(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("probe surfaced a client failure as a probe failure: %v", err)
	}
	if result.ExitCode != 3 {
		t.Fatalf("exit code = %d, want the client's own exit status", result.ExitCode)
	}
	if !strings.Contains(result.Error, "exit status 3") || !strings.Contains(result.Error, "no antigravity log") {
		t.Fatalf("error = %q, want both the run failure and the missing log recorded", result.Error)
	}
	if result.Capabilities != (CapabilityMatrix{}) {
		t.Fatalf("failed run claimed capabilities: %#v", result.Capabilities)
	}
	stderr, err := os.ReadFile(filepath.Join(result.ProbeDir, "stderr.txt"))
	if err != nil || !strings.Contains(string(stderr), "client exploded") {
		t.Fatalf("probe did not retain the failing client's stderr: %v", err)
	}
}

func TestProbeRequiresATemporaryRootAndAnInstalledClient(t *testing.T) {
	installFakeAgy(t, "exit 0\n")
	if _, err := Probe(context.Background(), ""); err == nil {
		t.Fatal("probe accepted an empty temporary root")
	}

	t.Setenv("PATH", t.TempDir())
	if _, err := Probe(context.Background(), t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "requires agy on PATH") {
		t.Fatalf("probe without an installed client = %v", err)
	}
}

func TestProbeAPIKeyAuthAndRedaction(t *testing.T) {
	const fixtureKey, fixtureEscaped, otherKey, nativeKey = "fixture+agy=123", "fixture%2Bagy%3D123", "fixture-other-claude-key-456", "fixture-native-gemini-key-789"
	t.Setenv("AL_CLAUDE_API_KEY", otherKey)
	argsFile := installFakeAgy(t, `mkdir -p "$log_dir"
printf 'key=%s escaped=fixture%%2Bagy%%3D123 other=%s\n' "$GEMINI_API_KEY" "$AL_CLAUDE_API_KEY" > "$log_dir/cli.log"
printf '⚠ agent executor error: API key not valid (%s)\n' "$GEMINI_API_KEY"
printf 'stderr=%s\n' "$GEMINI_API_KEY" >&2
`)
	repo := t.TempDir()
	root := filepath.Join(repo, ".agent-layer", "working")
	require.NoError(t, os.MkdirAll(root, 0o700))
	t.Setenv("TMPDIR", root)
	auth := probe.Auth{APIKey: fixtureKey}
	result, err := ProbeWithOptions(t.Context(), root, auth)
	require.NoError(t, err)
	args := strings.Join(readFakeAgyArgs(t, argsFile), " ")
	require.NotContains(t, args, fixtureKey)
	require.NotContains(t, args, repo)
	require.Contains(t, args, `"modelProvider":"gemini"`)
	require.Contains(t, result.Error, "[REDACTED]")
	require.NotContains(t, result.Error, fixtureKey)
	files := testutil.SnapshotEvidence(t, result.ProbeDir)
	require.Contains(t, files[filepath.Join(result.AgyConfigDir, "antigravity-cli", "settings.json")], `"modelProvider": "gemini"`)
	for _, path := range []string{filepath.Join(result.ProbeDir, "stdout.txt"), filepath.Join(result.ProbeDir, "stderr.txt"), result.LogPath} {
		require.Contains(t, files[path], "[REDACTED]")
		require.NotContains(t, files[path], fixtureKey)
		require.NotContains(t, files[path], fixtureEscaped)
		require.NotContains(t, files[path], otherKey)
	}
	t.Setenv("GEMINI_API_KEY", nativeKey)
	def, err := Probe(t.Context(), root)
	require.NoError(t, err)
	log := testutil.SnapshotEvidence(t, def.LogPath)[def.LogPath]
	require.Contains(t, log, "key=[REDACTED] escaped=fixture%2Bagy%3D123 other=\n")
	require.NotContains(t, log, nativeKey)
	require.NoError(t, os.Remove(argsFile))
	_, err = ProbeWithOptions(t.Context(), result.LogPath, auth)
	require.Error(t, err)
	require.NoFileExists(t, argsFile)
}

func TestProbeBoundedOutputAndLifecycle(t *testing.T) {
	const (
		outputLimit = 256
		fixtureKey  = "fixture+agy=secret-token-99"
		emit256KiB  = `s="0123456789abcdef"; i=0; while [ "$i" -lt 14 ]; do s="$s$s"; i=$((i + 1)); done; printf '%s' "$s"`
		emit65520   = `s="0123456789abcdef"; i=0; while [ "$i" -lt 12 ]; do s="$s$s"; i=$((i + 1)); done; printf '%s' "${s#0123456789abcdef}"`
		seedLog     = `mkdir -p "$log_dir"; printf 'I0101 00:00:00.000000 1 cli_setting_manager.go:42] CLI settings initialized: permissions=allow[command(echo PROBEALLOWMARKER)]\n' > "$log_dir/cli.log"` + "\n"
	)
	marker := probe.TruncationMarker("Antigravity")
	prefixLimit := outputLimit - len(marker)

	if _, err := probeWithOutputLimit(t.Context(), t.TempDir(), len(marker)-1, probe.Auth{}); err == nil {
		t.Fatal("expected error when output limit is smaller than truncation marker")
	}

	cases := []struct {
		name           string
		versionBody    string
		runBody        string
		waitForTimeout bool
		wantVersion    string
		wantExit       int
		wantTimedOut   bool
		wantErrSubs    []string
		wantOverflow   string
		markOut        bool
		markErr        bool
		wantOutRed     bool
		wantOutNo      string
	}{
		{
			name:        "normal output",
			runBody:     seedLog + "printf 'INSTRUCTIONMARKER88 key=%s\\n' \"$GEMINI_API_KEY\"\nprintf 'err=%s\\n' \"$GEMINI_API_KEY\" >&2\n",
			wantVersion: "agy 1.2.3-fake",
			wantOutRed:  true,
		},
		{
			name:         "stdout overflow drains and redacts cutoff secret",
			runBody:      seedLog + "printf '" + strings.Repeat("a", prefixLimit-12) + "%s' \"$GEMINI_API_KEY\"\n" + emit256KiB + "\nprintf 'ok\\n' >&2\n",
			wantVersion:  "agy 1.2.3-fake",
			wantOverflow: "antigravity probe output exceeded the 256-byte retention limit: stdout",
			markOut:      true,
			wantOutRed:   true,
		},
		{
			name:         "raw overflow before redaction rejects version and truncates run",
			versionBody:  emit65520 + "; printf '%s' '" + fixtureKey + "'\nexit 0\n",
			runBody:      seedLog + "printf '" + strings.Repeat("a", prefixLimit-12) + "%sPAST_CUTOFF%s' \"$GEMINI_API_KEY\" \"$GEMINI_API_KEY\"\n",
			wantOverflow: "antigravity probe output exceeded the 256-byte retention limit: stdout",
			markOut:      true,
			wantOutRed:   true,
			wantOutNo:    "PAST_CUTOFF",
		},
		{
			name:         "stderr overflow preserves exit and redacts cutoff secret",
			runBody:      seedLog + "echo 'INSTRUCTIONMARKER88'\nprintf '" + strings.Repeat("e", prefixLimit-5) + "%s' \"$GEMINI_API_KEY\" >&2\n" + emit256KiB + " >&2\nexit 4\n",
			wantVersion:  "agy 1.2.3-fake",
			wantExit:     4,
			wantErrSubs:  []string{"exit status 4"},
			wantOverflow: "antigravity probe output exceeded the 256-byte retention limit: stderr",
			markErr:      true,
		},
		{
			name:         "both streams overflow",
			runBody:      seedLog + emit256KiB + "\n" + emit256KiB + " >&2\n",
			wantVersion:  "agy 1.2.3-fake",
			wantOverflow: "antigravity probe output exceeded the 256-byte retention limit: stdout, stderr",
			markOut:      true,
			markErr:      true,
		},
		{
			name:        "truncated version rejected",
			versionBody: emit256KiB + "\nexit 0\n",
			runBody:     seedLog + "echo 'INSTRUCTIONMARKER88'\n",
		},
		{
			name:           "timeout after overflow preserves deadline and cleanup",
			runBody:        seedLog + "printf '" + strings.Repeat("a", prefixLimit-12) + "%s' \"$GEMINI_API_KEY\"\n" + emit256KiB + "\n: > \"$READY_FILE\"\nexec /bin/sleep 30\n",
			waitForTimeout: true,
			wantVersion:    "agy 1.2.3-fake",
			wantExit:       124,
			wantTimedOut:   true,
			wantErrSubs:    []string{"deadline exceeded"},
			wantOverflow:   "antigravity probe output exceeded the 256-byte retention limit: stdout",
			markOut:        true,
			wantOutRed:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argsFile := installFakeAgyWithVersion(t, tc.versionBody, tc.runBody)
			ctx := t.Context()
			if tc.waitForTimeout {
				readyFile := filepath.Join(t.TempDir(), "ready")
				t.Setenv("READY_FILE", readyFile)
				var stop func()
				ctx, stop = testutil.DeadlineOnFile(ctx, readyFile)
				defer stop()
			}
			result, err := probeWithOutputLimit(ctx, t.TempDir(), outputLimit, probe.Auth{APIKey: fixtureKey})
			require.NoError(t, err)
			require.Equal(t, tc.wantVersion, result.AgyVersion)
			require.Equal(t, tc.wantExit, result.ExitCode)
			require.Equal(t, tc.wantTimedOut, result.TimedOut)
			wantSubs := append(slices.Clone(tc.wantErrSubs), tc.wantOverflow)
			if tc.wantOverflow == "" && len(tc.wantErrSubs) == 0 {
				require.Empty(t, result.Error)
			} else {
				for _, sub := range wantSubs {
					if sub != "" {
						require.Contains(t, result.Error, sub)
					}
				}
			}
			if tc.wantOverflow != "" {
				require.Contains(t, result.Evidence, tc.wantOverflow)
			}
			require.NotContains(t, result.Error, fixtureKey)

			for _, f := range []struct {
				name            string
				wantMark, wantR bool
				wantNo          string
			}{{"stdout.txt", tc.markOut, tc.wantOutRed, tc.wantOutNo}, {"stderr.txt", tc.markErr, false, ""}} {
				data, readErr := os.ReadFile(filepath.Join(result.ProbeDir, f.name)) // #nosec G304 -- probe-owned artifact path.
				require.NoError(t, readErr)
				text := string(data)
				require.LessOrEqual(t, len(data), outputLimit)
				require.Equal(t, f.wantMark, strings.Contains(text, marker))
				if f.wantR {
					require.Contains(t, text, "[REDACTED]")
				}
				if f.wantNo != "" {
					require.NotContains(t, text, f.wantNo)
				}
				for _, leak := range []string{fixtureKey, fixtureKey[:12], fixtureKey[:5], fixtureKey[12:]} {
					require.NotContains(t, text, leak)
				}
			}

			var stageDir string
			for _, arg := range readFakeAgyArgs(t, argsFile) {
				if dir, ok := strings.CutPrefix(arg, "--gemini_dir="); ok {
					stageDir = filepath.Dir(dir)
					break
				}
			}
			require.NotEmpty(t, stageDir)
			require.NoDirExists(t, stageDir)
		})
	}
}

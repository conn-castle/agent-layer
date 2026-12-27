package grok

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	clientgrok "github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/probe"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

func TestProbeRequiresATemporaryRootAndAnInstalledClient(t *testing.T) {
	if _, err := Probe(context.Background(), "", ""); err == nil || !strings.Contains(err.Error(), "temporary root") {
		t.Fatalf("expected tmp root error, got %v", err)
	}

	t.Setenv("PATH", t.TempDir())
	if _, err := Probe(context.Background(), t.TempDir(), ""); err == nil || !strings.Contains(err.Error(), "grok on PATH") {
		t.Fatalf("expected missing grok error, got %v", err)
	}
}

func TestProbeReportsObservedCapabilitiesFromMockClient(t *testing.T) {
	authHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(authHome, "auth.json"), []byte(`{"token":"test-only"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "grok")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 'grok 1.0.5 (deadbeef) [stable]'; exit 0; fi\n" +
		"args=\" $* \"\n" +
		"for required in ' --no-auto-update ' ' --trust ' ' --sandbox workspace ' ' --always-approve ' ' --no-memory ' ' --no-subagents ' ' --output-format streaming-json ' ' --prompt-file '; do\n" +
		"  case \"$args\" in *\"$required\"*) ;; *) exit 3 ;; esac\n" +
		"done\n" +
		"case \"$args\" in *' --max-turns '*) exit 3 ;; esac\n" +
		"test -f \"$GROK_HOME/auth.json\" || exit 4\n" +
		"echo '{\"type\":\"text\",\"data\":\"ok\"}'\n" +
		"echo '{\"type\":\"end\",\"stopReason\":\"end_turn\",\"sessionId\":\"probe-session\",\"requestId\":\"probe-request\"}'\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil { // #nosec G306 -- test stub.
		t.Fatalf("write grok stub: %v", err)
	}
	t.Setenv("PATH", binDir)

	tmpRoot := t.TempDir()
	result, err := Probe(context.Background(), tmpRoot, authHome)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit = %d error=%q", result.ExitCode, result.Error)
	}
	if !strings.Contains(result.GrokVersion, "1.0.5") {
		t.Fatalf("version = %q", result.GrokVersion)
	}
	if result.GrokHomeDir == "" || !strings.HasPrefix(result.GrokHomeDir, result.ProbeDir) {
		t.Fatalf("grok home = %q probe dir = %q", result.GrokHomeDir, result.ProbeDir)
	}
	if !result.Capabilities.StreamingJSONUsed {
		t.Fatalf("capabilities = %+v", result.Capabilities)
	}
	if result.Capabilities.MCPToolInvoked {
		t.Fatal("mock grok must not claim MCP tool invocation")
	}
	if _, err := os.Stat(filepath.Join(result.GrokHomeDir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("disposable credentials remain after probe: %v", err)
	}
}

func TestPreferredAuthHomeUsesExplicitThenRepoThenUserHome(t *testing.T) {
	repo := t.TempDir()
	userHome := t.TempDir()
	explicit := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv(clientgrok.EnvHome, "")

	writeAuth := func(home string) {
		t.Helper()
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"token":"test-only"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	userGrokHome := filepath.Join(userHome, ".grok")
	writeAuth(userGrokHome)
	if got := PreferredAuthHome(repo); got != userGrokHome {
		t.Fatalf("user auth home = %q, want %q", got, userGrokHome)
	}
	repoHome := clientgrok.HomeDir(repo)
	writeAuth(repoHome)
	if got := PreferredAuthHome(repo); got != repoHome {
		t.Fatalf("repo auth home = %q, want %q", got, repoHome)
	}
	writeAuth(explicit)
	t.Setenv(clientgrok.EnvHome, explicit)
	if got := PreferredAuthHome(repo); got != explicit {
		t.Fatalf("explicit auth home = %q, want %q", got, explicit)
	}
}

func TestValidateStreamingJSONRejectsInvalidContracts(t *testing.T) {
	tests := []struct {
		name   string
		stream string
		want   string
	}{
		{name: "substring only", stream: `not json but has "type"`, want: "decode streaming-json"},
		{name: "malformed JSON", stream: `{"type":"text"`, want: "decode streaming-json"},
		{name: "missing terminal", stream: `{"type":"text","data":"partial"}`, want: "omitted a terminal end event"},
		{name: "incompatible terminal", stream: `{"type":"end","stopReason":"refusal","sessionId":"probe"}`, want: `incompatible stop reason "refusal"`},
		{name: "missing session", stream: `{"type":"end","stopReason":"end_turn"}`, want: "omitted sessionId"},
		{name: "empty", stream: "\n", want: "output was empty"},
		{name: "missing type", stream: `{}`, want: "has no string type"},
		{name: "error event", stream: `{"type":"error","message":"failed"}`, want: "reported an error event"},
		{name: "after terminal", stream: "{\"type\":\"end\",\"stopReason\":\"end_turn\",\"sessionId\":\"probe\"}\n{\"type\":\"text\"}", want: "event found after terminal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateStreamingJSON(strings.NewReader(tt.stream))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateStreamingJSON() error = %v, want substring %q", err, tt.want)
			}
		})
	}
}

func TestValidateStreamingJSONRejectsUndocumentedPascalCaseReason(t *testing.T) {
	stream := `{"type":"end","stopReason":"EndTurn","sessionId":"probe"}`
	if err := validateStreamingJSON(strings.NewReader(stream)); err == nil {
		t.Fatal("undocumented completed-turn spelling accepted")
	}
}

func TestValidateStreamingJSONAllowsNonExhaustiveProgressEvents(t *testing.T) {
	stream := "{\"type\":\"future_progress_event\",\"data\":{}}\n" +
		"{\"type\":\"end\",\"stopReason\":\"end_turn\",\"sessionId\":\"probe\"}\n"
	if err := validateStreamingJSON(strings.NewReader(stream)); err != nil {
		t.Fatalf("valid forward-compatible stream rejected: %v", err)
	}
}

func TestValidateStreamingJSONAcceptsLargeEvents(t *testing.T) {
	stream := `{"type":"text","data":"` + strings.Repeat("x", 128*1024) + `"}` + "\n" +
		`{"type":"end","stopReason":"end_turn","sessionId":"probe"}` + "\n"
	if err := validateStreamingJSON(strings.NewReader(stream)); err != nil {
		t.Fatalf("large valid event rejected: %v", err)
	}
}

func TestSeedGrokProbeWorkspaceWritesTrustAndMCP(t *testing.T) {
	probeDir := t.TempDir()
	workspace, home, promptPath, markerPath, err := seedGrokProbeWorkspace(probeDir)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".grok", "config.toml")); err != nil {
		t.Fatalf("missing project config: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "trusted_folders.toml")); err != nil {
		t.Fatalf("missing trust file: %v", err)
	}
	if _, err := os.Stat(promptPath); err != nil {
		t.Fatalf("missing prompt: %v", err)
	}
	if want := filepath.Join(workspace, "mcp-tool-invoked.txt"); markerPath != want {
		t.Fatalf("marker path = %s, want %s inside the sandboxed workspace", markerPath, want)
	}
}

func TestSeedGrokProbeWorkspaceTrustsCanonicalPath(t *testing.T) {
	parent := t.TempDir()
	realRoot := filepath.Join(parent, "real")
	if err := os.Mkdir(realRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	linkedRoot := filepath.Join(parent, "linked")
	if err := os.Symlink(realRoot, linkedRoot); err != nil {
		t.Fatal(err)
	}
	probeDir := filepath.Join(linkedRoot, "probe")
	if err := os.Mkdir(probeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, home, _, _, err := seedGrokProbeWorkspace(probeDir)
	if err != nil {
		t.Fatal(err)
	}
	canonicalWorkspace, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, "trusted_folders.toml")) // #nosec G304 -- test-controlled path.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), tomlpatch.FormatKey(canonicalWorkspace)) {
		t.Fatalf("trust file does not contain canonical workspace %q:\n%s", canonicalWorkspace, data)
	}
}

func TestProbeReportsInvalidSuccessfulStream(t *testing.T) {
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "grok")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then exit 1; fi\n" +
		"echo 'not streaming json'\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil { // #nosec G306 -- test stub.
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	result, err := Probe(context.Background(), t.TempDir(), "")
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if result.Error == "" || result.Capabilities.StreamingJSONUsed || result.GrokVersion != "" {
		t.Fatalf("invalid stream result = %+v", result)
	}
}

func TestProbeCancellation(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "grok"), []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then exit 1; fi\nexec /bin/sleep 30\n"), 0o700); err != nil { // #nosec G306 -- executable test stub.
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(300*time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()
	result, err := Probe(ctx, t.TempDir(), "")
	if err != nil || result == nil || result.TimedOut || result.ExitCode != 124 || result.GrokVersion != "" || !strings.Contains(result.Error, "context canceled") {
		t.Fatalf("cancellation result: %+v, %v", result, err)
	}
}

func TestSeedGrokProbeWorkspaceReportsOwnedPathConflicts(t *testing.T) {
	tests := []struct {
		name string
		path string
		file bool
	}{
		{name: "workspace directory", path: "workspace", file: true},
		{name: "project config", path: filepath.Join("workspace", ".grok", "config.toml")},
		{name: "instructions", path: filepath.Join("workspace", "AGENTS.md")},
		{name: "prompt", path: "prompt.txt"},
		{name: "trust file", path: filepath.Join("grok-home", "trusted_folders.toml")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probeDir := t.TempDir()
			target := filepath.Join(probeDir, tt.path)
			if tt.file {
				if err := os.WriteFile(target, []byte("conflict"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.MkdirAll(target, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, _, _, _, err := seedGrokProbeWorkspace(probeDir); err == nil {
				t.Fatalf("expected conflict at %s", target)
			}
		})
	}
}

func TestProbeReportsProviderExitWithValidStream(t *testing.T) {
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "grok")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 'grok 1.0.5'; exit 0; fi\n" +
		"echo '{\"type\":\"text\",\"data\":\"partial\"}'\n" +
		"echo '{\"type\":\"end\",\"stopReason\":\"end_turn\",\"sessionId\":\"probe\"}'\n" +
		"exit 5\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil { // #nosec G306 -- test stub.
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	result, err := Probe(context.Background(), t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 5 || result.Error == "" || !result.Capabilities.StreamingJSONUsed {
		t.Fatalf("provider failure result = %+v", result)
	}
}

func TestProbeBoundsProviderOutputWhileProcessRuns(t *testing.T) {
	const (
		outputLimit = 256
		fixtureKey  = "fixture+grok=secret-token-99"
		validStream = "echo '{\"type\":\"text\",\"data\":\"ok\"}'\necho '{\"type\":\"end\",\"stopReason\":\"end_turn\",\"sessionId\":\"probe\"}'\n"
		emit256KiB  = `s="0123456789abcdef"; i=0; while [ "$i" -lt 14 ]; do s="$s$s"; i=$((i + 1)); done; printf '%s' "$s"`
		emit65520   = `s="0123456789abcdef"; i=0; while [ "$i" -lt 12 ]; do s="$s$s"; i=$((i + 1)); done; printf '%s' "${s#0123456789abcdef}"`
	)
	marker := probe.TruncationMarker("Grok")
	prefixLimit := outputLimit - len(marker)

	if _, err := probeWithOutputLimit(t.Context(), t.TempDir(), "", len(marker)-1, probe.Auth{}); err == nil {
		t.Fatal("expected error when output limit is smaller than truncation marker")
	}

	cases := []struct {
		name           string
		versionBody    string
		runBody        string
		useAuthHome    bool
		waitForTimeout bool
		wantVersion    string
		wantExit       int
		wantTimedOut   bool
		wantStreamOK   bool
		wantErrSubs    []string
		wantOverflow   string
		markOut        bool
		markErr        bool
		wantOutRed     bool
		wantOutNo      string
	}{
		{
			name:         "normal output",
			runBody:      "printf '{\"type\":\"text\",\"data\":\"key=%s\"}\\n' \"$XAI_API_KEY\"\necho '{\"type\":\"end\",\"stopReason\":\"end_turn\",\"sessionId\":\"probe\"}'\nprintf 'err=%s\\n' \"$XAI_API_KEY\" >&2\n",
			wantVersion:  "grok 1.0.25",
			wantStreamOK: true,
			wantOutRed:   true,
		},
		{
			name:         "stdout overflow drains and redacts cutoff secret",
			runBody:      "printf '" + strings.Repeat("a", prefixLimit-12) + "%s' \"$XAI_API_KEY\"\n" + emit256KiB + "\nprintf 'ok\\n' >&2\n",
			wantVersion:  "grok 1.0.25",
			wantOverflow: "grok probe output exceeded the 256-byte retention limit: stdout",
			markOut:      true,
			wantOutRed:   true,
		},
		{
			name:         "raw overflow before redaction rejects version and truncates run",
			versionBody:  emit65520 + "; printf '%s' '" + fixtureKey + "'; exit 0",
			runBody:      "printf '" + strings.Repeat("a", prefixLimit-12) + "%sPAST_CUTOFF%s' \"$XAI_API_KEY\" \"$XAI_API_KEY\"\n",
			wantOverflow: "grok probe output exceeded the 256-byte retention limit: stdout",
			markOut:      true,
			wantOutRed:   true,
			wantOutNo:    "PAST_CUTOFF",
		},
		{
			name:         "stderr overflow preserves exit and redacts cutoff secret",
			runBody:      validStream + "printf '" + strings.Repeat("e", prefixLimit-5) + "%s' \"$XAI_API_KEY\" >&2\n" + emit256KiB + " >&2\nexit 5\n",
			wantVersion:  "grok 1.0.25",
			wantExit:     5,
			wantStreamOK: true,
			wantErrSubs:  []string{"exit status 5"},
			wantOverflow: "grok probe output exceeded the 256-byte retention limit: stderr",
			markErr:      true,
		},
		{
			name:         "both streams overflow",
			runBody:      emit256KiB + "\n" + emit256KiB + " >&2\n",
			wantVersion:  "grok 1.0.25",
			wantOverflow: "grok probe output exceeded the 256-byte retention limit: stdout, stderr",
			markOut:      true,
			markErr:      true,
		},
		{
			name:         "truncated version rejected",
			versionBody:  emit256KiB + "; exit 0",
			runBody:      validStream,
			wantStreamOK: true,
		},
		{
			name:           "timeout after overflow preserves deadline and cleans auth",
			runBody:        "printf '" + strings.Repeat("a", prefixLimit-12) + "%s' \"$XAI_API_KEY\"\n" + emit256KiB + "\n: > \"$READY_FILE\"\nexec /bin/sleep 30\n",
			useAuthHome:    true,
			waitForTimeout: true,
			wantVersion:    "grok 1.0.25",
			wantExit:       124,
			wantTimedOut:   true,
			wantErrSubs:    []string{"deadline exceeded"},
			wantOverflow:   "grok probe output exceeded the 256-byte retention limit: stdout",
			markOut:        true,
			wantOutRed:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			versionBody := tc.versionBody
			if versionBody == "" {
				versionBody = "echo 'grok 1.0.25'; exit 0"
			}
			binDir := t.TempDir()
			stageRecord := filepath.Join(binDir, "stage-home")
			script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then " + versionBody + "; fi\nprintf '%s' \"$GROK_HOME\" > \"" + stageRecord + "\"\n" + tc.runBody
			require.NoError(t, os.WriteFile(filepath.Join(binDir, "grok"), []byte(script), 0o700)) // #nosec G306 -- test stub.
			t.Setenv("PATH", binDir)

			authHome, auth := "", probe.Auth{APIKey: fixtureKey}
			if tc.useAuthHome {
				authHome = t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(authHome, "auth.json"), []byte(`{"token":"sub-only"}`), 0o600))
				t.Setenv(clientgrok.EnvAPIKey, fixtureKey)
				auth = probe.Auth{}
			}
			ctx := t.Context()
			if tc.waitForTimeout {
				readyFile := filepath.Join(t.TempDir(), "ready")
				t.Setenv("READY_FILE", readyFile)
				var stop func()
				ctx, stop = testutil.DeadlineOnFile(ctx, readyFile)
				defer stop()
			}
			result, err := probeWithOutputLimit(ctx, t.TempDir(), authHome, outputLimit, auth)
			require.NoError(t, err)
			require.Equal(t, tc.wantVersion, result.GrokVersion)
			require.Equal(t, tc.wantExit, result.ExitCode)
			require.Equal(t, tc.wantTimedOut, result.TimedOut)
			require.Equal(t, tc.wantStreamOK, result.Capabilities.StreamingJSONUsed)
			if tc.wantOverflow == "" && len(tc.wantErrSubs) == 0 {
				require.Empty(t, result.Error)
			} else {
				for _, sub := range append(tc.wantErrSubs, tc.wantOverflow) {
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
				data, readErr := os.ReadFile(filepath.Join(result.ProbeDir, f.name)) // #nosec G304 -- result path is probe-owned.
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

			stageHomeBytes, readErr := os.ReadFile(stageRecord) // #nosec G304 -- test-owned path.
			require.NoError(t, readErr)
			require.NotEmpty(t, stageHomeBytes)
			require.NoDirExists(t, filepath.Dir(string(stageHomeBytes)))
			require.NoFileExists(t, filepath.Join(result.GrokHomeDir, "auth.json"))
		})
	}
}

func TestProbeAPIKeyAuthSkipsStoredLoginAndRedactsOutputs(t *testing.T) {
	const fixtureKey, nativeKey, otherKey = "fixture-grok-probe-key-789", "fixture-native-xai-key-321", "fixture-other-claude-key-654"
	authHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(authHome, "auth.json"), []byte(`{"token":"sub-must-not-copy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "grok")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 'grok 1.0.25'; exit 0; fi\n" +
		"if [ -n \"$AL_CLAUDE_API_KEY\" ]; then exit 7; fi\n" +
		"printf 'home=%s key=%s\\n' \"$GROK_HOME\" \"$XAI_API_KEY\" > \"$GROK_HOME/probe.log\"\n" +
		"if [ \"$XAI_API_KEY\" = \"" + fixtureKey + "\" ] && { [ -e \"$GROK_HOME/auth.json\" ] || [ -n \"$GROK_AUTH\" ]; }; then exit 9; fi\n" +
		"printf '{\"type\":\"text\",\"data\":\"leaked %s\"}\\n' \"$XAI_API_KEY\"\n" +
		"printf 'stderr %s\\n' \"$XAI_API_KEY\" >&2\n" +
		"echo '{\"type\":\"end\",\"stopReason\":\"end_turn\",\"sessionId\":\"probe\"}'\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil { // #nosec G306 -- test stub.
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv(clientgrok.EnvAuth, "inline-sub-token")
	t.Setenv("AL_CLAUDE_API_KEY", otherKey)
	t.Setenv("AL_GROK_API_KEY", fixtureKey)

	tmpRoot := t.TempDir()
	t.Setenv(clientgrok.EnvAPIKey, nativeKey)
	for _, key := range []string{fixtureKey, ""} {
		result, err := ProbeWithOptions(t.Context(), tmpRoot, authHome, probe.Auth{APIKey: key})
		require.NoError(t, err)
		require.Zero(t, result.ExitCode)
		require.True(t, result.Capabilities.StreamingJSONUsed)
		files := testutil.SnapshotEvidence(t, result.ProbeDir)
		for _, p := range []string{filepath.Join(result.ProbeDir, "stdout.txt"), filepath.Join(result.ProbeDir, "stderr.txt"), filepath.Join(result.GrokHomeDir, "probe.log")} {
			require.Contains(t, files[p], "[REDACTED]")
			require.NotContains(t, files[p], fixtureKey)
			require.NotContains(t, files[p], nativeKey)
			require.NotContains(t, files[p], tmpRoot)
		}
	}
	marker := filepath.Join(binDir, "launched")
	require.NoError(t, os.WriteFile(stub, []byte("#!/bin/sh\necho ran > "+marker), 0o700)) // #nosec G306 -- executable test fixture.
	_, err := ProbeWithOptions(t.Context(), stub, authHome, probe.Auth{APIKey: fixtureKey})
	require.Error(t, err)
	require.NoFileExists(t, marker)
}

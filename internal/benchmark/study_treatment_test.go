package benchmark

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/conn-castle/agent-layer/internal/projectpaths"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/sync"
)

func TestMain(m *testing.M) {
	cleanup := installCachedGoBuildShim()
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// installCachedGoBuildShim caches the cross-compiled ./cmd/al Linux binary
// once per test run so repeated buildStudyTreatmentBundle tests do not
// re-compile the same binary. Tests that prepend their own fake "go" on PATH
// still take precedence over this shim.
func installCachedGoBuildShim() func() {
	realGo, err := exec.LookPath("go")
	if err != nil {
		return func() {}
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		return func() {}
	}
	sourceRoot := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	if resolved, err := filepath.EvalSymlinks(sourceRoot); err == nil {
		sourceRoot = resolved
	}
	shimRoot, err := os.MkdirTemp("", "al-benchmark-go-shim-*")
	if err != nil {
		return func() {}
	}
	shimBin := filepath.Join(shimRoot, "bin")
	if err := os.Mkdir(shimBin, 0o700); err != nil {
		_ = os.RemoveAll(shimRoot)
		return func() {}
	}
	script := fmt.Sprintf(`#!/bin/sh
set -eu
REAL_GO=%s
SOURCE_ROOT=%s
CACHE_DIR=%s
if [ "${CGO_ENABLED:-}" = "0" ] && [ "${GOOS:-}" = "linux" ] && [ "${GOARCH:-}" = "amd64" ] &&
   [ "$#" -eq 5 ] && [ "$1" = "build" ] && [ "$2" = "-trimpath" ] && [ "$3" = "-o" ] && [ "$5" = "./cmd/al" ] &&
   [ "$(pwd -P)" = "$SOURCE_ROOT" ]; then
  cached="$CACHE_DIR/al-linux-amd64"
  if [ ! -f "$cached" ]; then
    lock="$CACHE_DIR/build.lock"
    while ! mkdir "$lock" 2>/dev/null; do
      sleep 0.05
    done
    cleanup() { rmdir "$lock" 2>/dev/null || true; }
    trap cleanup EXIT INT TERM
    if [ ! -f "$cached" ]; then
      tmp="$CACHE_DIR/al-linux-amd64.tmp.$$"
      "$REAL_GO" build -trimpath -o "$tmp" ./cmd/al
      mv "$tmp" "$cached"
    fi
    cleanup
    trap - EXIT INT TERM
  fi
  cp "$cached" "$4"
  exit 0
fi
exec "$REAL_GO" "$@"
`, shellQuote(realGo), shellQuote(sourceRoot), shellQuote(shimRoot))
	if err := os.WriteFile(filepath.Join(shimBin, "go"), []byte(script), 0o700); err != nil { // #nosec G306 -- executable test helper in private temp dir.
		_ = os.RemoveAll(shimRoot)
		return func() {}
	}
	origPath := os.Getenv("PATH")
	_ = os.Setenv("PATH", shimBin+string(os.PathListSeparator)+origPath)
	return func() {
		_ = os.Setenv("PATH", origPath)
		_ = os.RemoveAll(shimRoot)
	}
}

func TestConfigureStudyCodexPreservesTreatmentSettings(t *testing.T) {
	const configText = `[agents.codex]
enabled = true

[agents.codex.agent_specific.features]
shell_tool = true

[[instructions.local]]
name = "rules"
order = 10
`
	for _, value := range []string{"", "local_config_dir = false\n", "local_config_dir = true\n"} {
		input := strings.Replace(configText, "enabled = true\n", "enabled = true\n"+value, 1)
		output, err := configureStudyCodex(input, true)
		require.NoError(t, err)
		if value == "local_config_dir = true\n" {
			require.Equal(t, input, output)
		}
		var decoded struct {
			Agents struct {
				Codex struct {
					LocalConfigDir bool `toml:"local_config_dir"`
					AgentSpecific  struct {
						Features map[string]bool
					} `toml:"agent_specific"`
				}
			}
			Instructions struct {
				Local []map[string]any
			}
		}
		require.NoError(t, toml.Unmarshal([]byte(output), &decoded))
		require.True(t, decoded.Agents.Codex.LocalConfigDir)
		require.True(t, decoded.Agents.Codex.AgentSpecific.Features["shell_tool"])
		require.Len(t, decoded.Instructions.Local, 1)
		require.Equal(t, "rules", decoded.Instructions.Local[0]["name"])
	}
	for _, input := range []string{"[agents]\n", "[agents.codex]\nenabled = false\n"} {
		_, err := configureStudyCodex(input, true)
		require.ErrorContains(t, err, "agents.codex.enabled = true")
	}
}

func TestStudyMCPContractRejectsLiteralCookieAndCredentialValues(t *testing.T) {
	for _, server := range []struct {
		name   string
		server map[string]string
	}{
		{"cookie header", map[string]string{"Cookie": "session=literal"}},
		{"credential header", map[string]string{"X-Credential": "literal"}},
		{"cookie environment", map[string]string{"MCP_COOKIE": "literal"}},
		{"credential environment", map[string]string{"SERVICE_CREDENTIAL": "literal"}},
	} {
		t.Run(server.name, func(t *testing.T) {
			for key, value := range server.server {
				candidate := config.MCPServer{Headers: map[string]string{}, Env: map[string]string{}}
				if strings.Contains(server.name, "header") {
					candidate.Headers[key] = value
				} else {
					candidate.Env[key] = value
				}
				if err := rejectLiteralMCPSecrets(candidate); err == nil {
					t.Fatalf("literal %s was accepted", server.name)
				}
			}
		})
	}
	if err := rejectLiteralMCPSecrets(config.MCPServer{
		Headers: map[string]string{"Cookie": "${AL_COOKIE}"},
		Env:     map[string]string{"SERVICE_CREDENTIAL": "${AL_CREDENTIAL}"}, // #nosec G101 -- placeholder reference in a contract test.
	}); err != nil {
		t.Fatalf("placeholder credentials rejected: %v", err)
	}
}

func TestStudyMCPContractEncodesNoServersAsArray(t *testing.T) {
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	data, err := os.ReadFile(configPath) // #nosec G304 -- configPath is a test-owned temporary file.
	if err != nil {
		t.Fatal(err)
	}
	contract, _, err := studyMCPContract(data, configPath)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(contract)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"servers":[]}` {
		t.Fatalf("empty MCP preflight contract = %s, want servers array", encoded)
	}
}

func TestStudyMCPContractRejectsLiteralProviderNativeCredentials(t *testing.T) {
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	base, err := os.ReadFile(configPath) // #nosec G304 -- configPath is a test-owned temporary file.
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []struct {
		name string
		body string
	}{
		{"api key", "\n[agents.codex.agent_specific.provider]\napi-key = \"literal\"\n"},
		{"authorization header", "\n[agents.codex.agent_specific.provider.headers]\nAuthorization = \"Bearer literal\"\n"},
		{"endpoint query", "\n[agents.codex.agent_specific.provider]\nendpoint = \"https://provider.example/mcp?access_token=literal\"\n"},
		{"disabled agent", "\n[agents.claude.agent_specific.provider]\napi_key = \"literal\"\n"},
	} {
		t.Run(candidate.name, func(t *testing.T) {
			if _, _, err := studyMCPContract(append(append([]byte(nil), base...), []byte(candidate.body)...), configPath); err == nil || !strings.Contains(err.Error(), "agents.") {
				t.Fatalf("literal provider-native credential was accepted: %v", err)
			}
		})
	}
}

func TestStudyMCPContractTracksNestedCredentialContextAndCredentialFlags(t *testing.T) {
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	base, err := os.ReadFile(configPath) // #nosec G304 -- configPath is a test-owned temporary file.
	if err != nil {
		t.Fatal(err)
	}
	privateKeyPEM := "\n[agents.codex.agent_specific.provider]\nprivate-key = '''" +
		"-----BEGIN " + "PRIVATE KEY-----\nmaterial\n-----END " + "PRIVATE KEY-----" + "'''\n"
	for _, candidate := range []struct {
		name string
		body string
	}{
		{"nested credential value", "\n[agents.codex.agent_specific.provider.credentials.nested]\nvalue = \"literal\"\n"},
		{"URL username", "\n[agents.codex.agent_specific.provider]\nendpoint = \"https://literal@provider.example/mcp\"\n"},
		{"credential flag value", "\n[agents.codex.agent_specific.provider]\nargs = [\"--api-key\", \"literal\"]\n"},
		{"inline credential flag", "\n[agents.codex.agent_specific.provider]\nargs = [\"--api-key=literal\"]\n"},
		{"private key", "\n[agents.codex.agent_specific.provider]\nprivate_key = \"literal-private-key\"\n"},
		{"private key PEM", privateKeyPEM},
		{"compact private key", "\n[agents.codex.agent_specific.provider]\nprivatekey = \"literal-private-key\"\n"},
		{"private key flag value", "\n[agents.codex.agent_specific.provider]\nargs = [\"--private-key\", \"literal-private-key\"]\n"},
		{"inline private key flag", "\n[agents.codex.agent_specific.provider]\nargs = [\"--private-key=literal-private-key\"]\n"},
		{"inline compact private key flag", "\n[agents.codex.agent_specific.provider]\nargs = [\"--privatekey=literal-private-key\"]\n"},
	} {
		t.Run(candidate.name, func(t *testing.T) {
			if _, _, err := studyMCPContract(append(append([]byte(nil), base...), []byte(candidate.body)...), configPath); err == nil {
				t.Fatal("literal credential was accepted")
			}
		})
	}
	for _, candidate := range []string{
		"\n[agents.codex.agent_specific.provider]\ntokenizer = \"cl100k_base\"\nargs = [\"--tokenizer\", \"cl100k_base\"]\n",
		"\n[agents.codex.agent_specific.provider.credentials]\nvalue = \"${AL_PROVIDER_CREDENTIAL}\"\n",
		"\n[agents.codex.agent_specific.provider]\nprivate-key = \"${AL_PROVIDER_PRIVATE_KEY}\"\nprivate_key_id = \"abc123\"\nargs = [\"--private-key\", \"${AL_PROVIDER_PRIVATE_KEY}\"]\n",
	} {
		if _, _, err := studyMCPContract(append(append([]byte(nil), base...), []byte(candidate)...), configPath); err != nil {
			t.Fatalf("non-literal or non-credential setting rejected: %v", err)
		}
	}
}

func TestStudyMCPContractAllowsAndCarriesProviderNativeCredentialReferences(t *testing.T) {
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	base, err := os.ReadFile(configPath) // #nosec G304 -- configPath is a test-owned temporary file.
	if err != nil {
		t.Fatal(err)
	}
	data := append([]byte(nil), base...)
	data = append(data, []byte(`
[agents.codex.agent_specific.provider]
api_key = "${AL_PROVIDER_API_KEY}"
endpoint = "https://provider.example/mcp?access_token=${AL_PROVIDER_QUERY_TOKEN}"
token_endpoint = "https://provider.example/oauth/token"
auth_mode = "oauth"

[agents.codex.agent_specific.provider.headers]
Authorization = "Bearer ${AL_PROVIDER_BEARER_TOKEN}"
`)...)
	_, names, err := studyMCPContract(data, configPath)
	if err != nil {
		t.Fatalf("provider-native credential references rejected: %v", err)
	}
	if got, want := strings.Join(names, ","), "AL_PROVIDER_API_KEY,AL_PROVIDER_BEARER_TOKEN,AL_PROVIDER_QUERY_TOKEN"; got != want {
		t.Fatalf("provider-native credential names = %q, want %q", got, want)
	}
}

func TestAdapterHTTPMCPPreflightRequiresCompleteMCPInitializeResult(t *testing.T) {
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	contents := string(adapter)
	start := strings.Index(contents, "def validate_mcp_initialize_response")
	if start < 0 {
		t.Fatal("adapter no longer exposes the HTTP MCP initialize response validator")
	}
	end := strings.Index(contents[start:], "\n\nclass _AgentLayerTreatment")
	if end < 0 {
		t.Fatal("adapter HTTP MCP initialize response validator is not bounded before the treatment class")
	}
	validator := contents[start : start+end]
	script := "import json\n" + validator + `
class Response:
    def __init__(self, *, payload=b"", lines=()):
        self.payload = payload
        self.lines = list(lines)
    def read(self, limit):
        return self.payload
    def readline(self, limit):
        return self.lines.pop(0) if self.lines else b""

valid = '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"test","version":"1"}}}'
requested_protocol_version = "2025-03-26"
validate_mcp_initialize_response(valid, "application/json", requested_protocol_version)
read_mcp_initialize_response(Response(payload=valid.encode()), "application/json", requested_protocol_version, monotonic=lambda: 0)
read_mcp_initialize_response(Response(lines=[b"event: message\n", b"data: " + valid.encode() + b"\n", b"\n"]), "text/event-stream; charset=utf-8", requested_protocol_version, monotonic=lambda: 0)
for payload, content_type in [
    ('{"jsonrpc":"2.0","id":2,"result":{}}', "application/json"),
    ('{"jsonrpc":"2.0","id":1,"error":{"code":-32000}}', "application/json"),
    ('{"jsonrpc":"2.0","id":1,"error":{"code":-32000},"result":{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"test","version":"1"}}}', "application/json"),
    ('{"jsonrpc":"2.0","id":1,"result":null}', "application/json"),
    ('{"jsonrpc":"2.0","id":1,"result":[]}', "application/json"),
    ('{"jsonrpc":"2.0","id":1,"result":{}}', "application/json"),
    ('{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"test","version":"1"}}}', "application/json"),
    ('ok', "text/plain"),
]:
    try:
        validate_mcp_initialize_response(payload, content_type, requested_protocol_version)
    except RuntimeError:
        continue
    raise SystemExit(f"accepted invalid response: {payload!r}")
for response, kwargs in [
    (Response(lines=[b": one\n", b"\n", b": two\n", b"\n", b": three\n", b"\n"]), {"event_cap": 2, "monotonic": lambda: 0}),
    (Response(lines=[b"data: too-large\n"]), {"byte_cap": 4, "monotonic": lambda: 0}),
    (Response(payload=valid.encode()), {"deadline_seconds": 1, "monotonic": iter([0, 0, 2]).__next__}),
]:
    try:
        read_mcp_initialize_response(response, "text/event-stream" if response.lines else "application/json", requested_protocol_version, **kwargs)
    except RuntimeError:
        continue
    raise SystemExit("accepted an unbounded HTTP/SSE response")
for payload in [
    '{"jsonrpc":"2.0","id":1,"error":{"code":-32000},"result":{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"test","version":"1"}}}',
    '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"test","version":"1"}}}',
]:
    try:
        read_mcp_initialize_response(Response(payload=payload.encode()), "application/json", requested_protocol_version, monotonic=lambda: 0)
    except RuntimeError:
        continue
    raise SystemExit("response reader accepted an invalid protocol result")
`
	command := exec.CommandContext(t.Context(), "python3", "-c", script) // #nosec G204 -- test-owned adapter source and fixed interpreter.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("offline HTTP MCP response validation failed: %v\n%s", err, output)
	}
}

func TestStreamAdapterContractsRequireBoundedSuccessfulTerminalEvidence(t *testing.T) {
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	contents := string(adapter)
	start := strings.Index(contents, "def _bounded_json_lines")
	end := strings.Index(contents[start:], "\n\nclass _AgentLayerStreamAgent")
	if start < 0 || end < 0 {
		t.Fatal("adapter stream parsers are not available for contract testing")
	}
	parsers := contents[start : start+end]
	script := "import json\nSTREAM_BYTE_CAP = 16 * 1024 * 1024\n" + parsers + `
antigravity = '{"event":"result","result":{"status":"SUCCESS","conversation_id":"coordinator","response":"answer","usage":{"input_tokens":1}}}\n'
terminal, usage = parse_antigravity_stream(antigravity)
assert terminal["conversation_id"] == "coordinator" and usage["input_tokens"] == 1
grok = '{"type":"usage","usage":{"input_tokens":1,"output_tokens":1}}\n{"type":"end","sessionId":"11111111-1111-4111-8111-111111111111","stopReason":"end_turn"}\n'
terminal, usage = parse_grok_stream(grok, "11111111-1111-4111-8111-111111111111")
assert len(usage) == 1 and terminal["stopReason"] == "end_turn"
for thunk in [
    lambda: parse_antigravity_stream('{"event":"result","result":{"status":"ERROR","usage":{}}}\n'),
    lambda: parse_antigravity_stream('{not json}\n'),
    lambda: parse_grok_stream('{"type":"end","sessionId":"other","stopReason":"end_turn"}\n', "11111111-1111-4111-8111-111111111111"),
    lambda: parse_grok_stream('{"type":"error","message":"denied"}\n', "11111111-1111-4111-8111-111111111111"),
    lambda: parse_grok_stream('{"type":"tool_call_update","status":"failed","message":"Denied by permission policy"}\n', "11111111-1111-4111-8111-111111111111"),
    lambda: parse_grok_stream('{"type":"usage","usage":{}}\n', "11111111-1111-4111-8111-111111111111"),
    lambda: parse_grok_stream('{"type":"usage","usage":{"input_tokens":1}}\n{"type":"end","sessionId":"11111111-1111-4111-8111-111111111111","stopReason":"end_turn"}\n{"type":"usage","usage":{"input_tokens":1}}\n', "11111111-1111-4111-8111-111111111111"),
]:
    try: thunk()
    except RuntimeError: continue
    raise SystemExit("stream parser accepted malformed/unsuccessful evidence")
try:
    parse_antigravity_stream("x" * (16 * 1024 * 1024 + 1))
except RuntimeError:
    pass
else:
    raise SystemExit("stream parser accepted oversized evidence")
`
	command := exec.CommandContext(t.Context(), "python3", "-c", script) // #nosec G204 -- test-owned embedded adapter source.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("adapter stream parser contract failed: %v\n%s", err, output)
	}
	for _, required := range []string{
		"ANTIGRAVITY_LINUX_AMD64_SHA512", "GROK_LINUX_AMD64_SHA256", "network_allowlist", "_bounded_provider_capture", "uuid.uuid4()",
		`grok_home = f"{REMOTE_WORKSPACE}/.grok-config"`, "--trust", "antigravity-mcp-preflight.json", "grok-mcp-preflight.json",
		`PINNED_VERSION = "` + AntigravityClientVersion + `"`,
		`PINNED_VERSION = "` + GrokClientVersion + `"`,
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("adapter omitted pinned/runtime contract %q", required)
		}
	}
	if strings.Contains(contents, "--sandbox workspace --print-timeout") {
		t.Fatal("Antigravity adapter passes Grok-style sandbox profile to boolean --sandbox flag")
	}
}

func TestBenchmarkDispatchGateWireContractParity(t *testing.T) {
	const script = `
import os, sys
from pathlib import Path
sys.path.insert(0, "assets")
import al_dispatch_gate as gate
gate.CONSTRAINTS = Path(sys.argv[1])
gate.os.execv = lambda *_: print(os.environ[sys.argv[2]])
gate.main()
`
	path := filepath.Join(t.TempDir(), "constraints.json")
	t.Setenv(config.EnvBenchmarkDispatchTargets, "")
	runGate := func(document string) ([]byte, error) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(document), 0o600))
		return exec.CommandContext(t.Context(), "python3", "-ISB", "-c", script, path, config.EnvBenchmarkDispatchTargets).CombinedOutput()
	}

	targets := []TreatmentDispatchTarget{
		{Agent: "codex", Model: "gpt-5", ReasoningEffort: "low"},
		{Agent: "claude", Model: "opus", ReasoningEffort: "high"},
	}
	for _, want := range [][]TreatmentDispatchTarget{targets[:1], targets} {
		raw, err := json.Marshal(want)
		require.NoError(t, err)
		exported, err := runGate(`{"targets":` + string(raw) + "}")
		require.NoError(t, err, "%s", exported)
		got, err := dispatchcontract.ParseTargets(string(exported))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	for _, raw := range []string{
		"", "{", "[]", "[null]", `[{"agent":"a","model":"m"}]`,
		`[{"agent":"a","model":" ","reasoning_effort":"low"}]`,
		`[{"agent":"a","model":1,"reasoning_effort":"low"}]`,
	} {
		document := `{"targets":` + raw + "}"
		if raw == "" {
			document = "{}"
		}
		out, err := runGate(document)
		require.Error(t, err, document)
		require.Contains(t, string(out), "cannot load constraints")
		_, err = dispatchcontract.ParseTargets(raw)
		require.Error(t, err, raw)
	}
	require.False(t, TreatmentDispatchTarget{Agent: " codex ", Model: "gpt-5", ReasoningEffort: "low"}.Complete())
}

func TestStudyTreatmentBundleConfigOnlyStagesRuntimeWithoutWorkflow(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := buildStudyTreatmentBundle(root, preparedStudyExperiment{
		studyExperiment: studyExperiment{Config: filepath.Base(configPath)}, model: model, effort: effort,
		inputs: studyExperimentInputs{Config: configPath},
	})
	if err != nil {
		t.Fatalf("build config-only study bundle: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bundle.Root) })
	if bundle.Manifest.Mode != TreatmentInstructionsOnly || bundle.LinuxBinary == "" || bundle.LinuxBinarySHA256 == "" || bundle.LinuxArchitecture != benchmarkTaskContainerArchitecture {
		t.Fatalf("config-only bundle = %#v", bundle)
	}
	for _, path := range []string{
		".agent-layer/config.toml", ".agent-layer/.env", "mcp-preflight.json", "adapter/pier_agent_layer.py",
	} {
		if _, statErr := os.Stat(filepath.Join(bundle.Root, path)); statErr != nil {
			t.Fatalf("config-only bundle omitted %s: %v", path, statErr)
		}
	}
	for _, path := range []string{"workflow-prompt.md", "dispatch-targets.json", "adapter/al_dispatch_gate.py"} {
		if _, statErr := os.Stat(filepath.Join(bundle.Root, path)); !os.IsNotExist(statErr) {
			t.Fatalf("config-only bundle unexpectedly staged %s: %v", path, statErr)
		}
	}
	env, err := os.ReadFile(filepath.Join(bundle.Root, ".agent-layer", ".env"))
	if err != nil || string(env) != "# Intentionally empty; provider authentication is injected separately.\n" {
		t.Fatalf("config-only bundle env = %q, %v", env, err)
	}
	claudePath := filepath.Join(bundle.Root, sync.ClaudeInstructionsPath)
	info, err := os.Lstat(claudePath)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "transport bundle must materialize the generated alias")
	claude, err := os.ReadFile(claudePath) // #nosec G304 -- test-owned bundle output.
	require.NoError(t, err)
	canonical, err := os.ReadFile(filepath.Join(bundle.Root, "AGENTS.md")) // #nosec G304 -- test-owned bundle output.
	require.NoError(t, err)
	require.Equal(t, canonical, claude)
	hashes := make(map[string]string)
	for _, file := range bundle.Manifest.Files {
		hashes[file.Path] = file.SHA256
	}
	require.NotEmpty(t, hashes["AGENTS.md"])
	require.Equal(t, hashes["AGENTS.md"], hashes[sync.ClaudeInstructionsPath])
}

func TestStudyCodexTreatmentBundlesSyncWithoutWarnings(t *testing.T) {
	model, effort, err := ParseModelSelection("luna:low")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, configFile, content, mode string
	}{
		{"scaffolded", "config.toml", scaffoldConfig(adapterCodex, dispatchModel(model), effort), TreatmentInstructionsOnly},
		{"custom runner", "dispatch-config.toml", strings.Replace(studyTreatmentConfig, `mode = "all"`, `mode = "yolo"`, 1) + `
[agents.codex.agent_specific]
web_search = "live"

[agents.codex.agent_specific.features]
shell_tool = true
`, TreatmentCustomRunner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			configPath := filepath.Join(root, tc.configFile)
			require.NoError(t, os.WriteFile(configPath, []byte(tc.content), 0o600)) // #nosec G703 -- test config is inside the private temporary root.
			experiment := preparedStudyExperiment{
				studyExperiment: studyExperiment{Config: tc.configFile}, model: model, effort: effort,
				inputs: studyExperimentInputs{Config: configPath},
			}
			if tc.mode == TreatmentCustomRunner {
				experiment.Runner = "runner"
				experiment.inputs.Runner = filepath.Join(root, experiment.Runner)
				require.NoError(t, os.Mkdir(experiment.inputs.Runner, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(experiment.inputs.Runner, "run"), []byte("#!/bin/sh\nexit 0\n"), 0o600))
			}

			bundle, err := buildStudyTreatmentBundle(root, experiment)
			require.NoError(t, err)
			require.Equal(t, tc.mode, bundle.Manifest.Mode)
			workspace := t.TempDir()
			// Pier copies the source inputs and recreates the Codex home before sync.
			require.NoError(t, copyRequiredTree(filepath.Join(bundle.Root, ".agent-layer"), filepath.Join(workspace, ".agent-layer")))
			t.Setenv(config.EnvBenchmarkWorkspace, workspace)
			result, err := sync.RunForWorkspaceContext(t.Context(), workspace, workspace)
			require.NoError(t, err)
			require.Empty(t, result.AllWarnings)
			cfg, err := config.LoadConfigFS(os.DirFS(workspace), workspace, config.DefaultPaths(workspace).ConfigPath)
			require.NoError(t, err)
			require.Equal(t, config.ApprovalModeYOLO, cfg.Approvals.Mode)
			require.NotContains(t, cfg.Agents.Codex.AgentSpecific, config.CodexWebSearchKey)

			data, err := os.ReadFile(filepath.Join(workspace, ".codex", "config.toml")) // #nosec G304 -- test-owned Codex projection.
			require.NoError(t, err)
			var native struct {
				WebSearch string `toml:"web_search"`
				Features  map[string]any
			}
			require.NoError(t, toml.Unmarshal(data, &native))
			require.Equal(t, "disabled", native.WebSearch)
			if tc.mode == TreatmentCustomRunner {
				require.Equal(t, true, native.Features["shell_tool"])
			} else {
				require.NotContains(t, tc.content, "web_search")
			}
		})
	}
}

func TestStudyTreatmentConfigErrorsReferToOriginalSource(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	content := studyTreatmentConfig + `
[agents.codex.agent_specific]
web_search = "disabled"

# A typo in the user's source configuration.
[notifications]
chmie = false
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	_, err := buildStudyTreatmentBundle(root, preparedStudyExperiment{
		studyExperiment: studyExperiment{Config: "config.toml"},
		inputs:          studyExperimentInputs{Config: path},
	})
	require.ErrorContains(t, err, path)
	var decodeErr *toml.DecodeError
	require.ErrorAs(t, err, &decodeErr)
	require.Equal(t, toml.Key{"notifications", "chmie"}, decodeErr.Key())
	line, _ := decodeErr.Position()
	require.Equal(t, strings.Count(content, "\n"), line, "the typo is on the final source line")
}

func TestStudyTreatmentBundleRejectsDevelopmentSourceChangesDuringBuild(t *testing.T) {
	_, initialState, binaryDirty, development, err := verifiedDevelopmentSourceCheckout()
	require.NoError(t, err)
	if !development {
		t.Skip("requires a development source checkout")
	}
	for _, test := range []struct {
		name                    string
		beforeDirty, afterDirty bool
		changeCommit            bool
		gitFailure              string
		wantError               string
	}{
		{name: "unchanged clean"},
		{name: "unchanged dirty", beforeDirty: true, afterDirty: true},
		{name: "commit changed", changeCommit: true, wantError: "development source checkout changed while building matching Linux Agent Layer binary"},
		{name: "became dirty", afterDirty: true, wantError: "development source checkout changed while building matching Linux Agent Layer binary"},
		{name: "became clean", beforeDirty: true, wantError: "development source checkout changed while building matching Linux Agent Layer binary"},
		{name: "revision unavailable after build", gitFailure: "rev-parse", wantError: "resolve development source revision:"},
		{name: "status unavailable after build", gitFailure: "status", wantError: "inspect development source state:"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, bin := t.TempDir(), t.TempDir()
			marker := filepath.Join(bin, "built")
			t.Setenv("AL_TEST_BUILD_MARKER", marker)
			t.Setenv("AL_TEST_COMMIT", initialState.commit)
			t.Setenv("AL_TEST_AFTER_COMMIT", initialState.commit)
			if test.changeCommit {
				t.Setenv("AL_TEST_AFTER_COMMIT", strings.Repeat("0", 40))
			}
			t.Setenv("AL_TEST_BEFORE_STATUS", "")
			t.Setenv("AL_TEST_AFTER_STATUS", "")
			if test.beforeDirty {
				t.Setenv("AL_TEST_BEFORE_STATUS", " M internal/source.go")
			}
			if test.afterDirty {
				t.Setenv("AL_TEST_AFTER_STATUS", " M internal/source.go")
			}
			t.Setenv("AL_TEST_GIT_FAILURE", test.gitFailure)
			gitScript := `#!/bin/sh
if [ -f "$AL_TEST_BUILD_MARKER" ]; then
  if [ "$3" = "$AL_TEST_GIT_FAILURE" ]; then exit 1; fi
  commit=$AL_TEST_AFTER_COMMIT
  status=$AL_TEST_AFTER_STATUS
else
  commit=$AL_TEST_COMMIT
  status=$AL_TEST_BEFORE_STATUS
fi
case "$3" in
  rev-parse) printf '%s\n' "$commit" ;;
  status) printf '%s\n' "$status" ;;
  *) exit 1 ;;
esac
`
			goScript := `#!/bin/sh
[ "$1" = build ] && [ "$3" = -o ] || exit 1
printf 'fixture runtime\n' > "$4"
printf 'built\n' > "$AL_TEST_BUILD_MARKER"
`
			for name, script := range map[string]string{"git": gitScript, "go": goScript} {
				require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700)) // #nosec G306 -- executable test stand-ins in a private temporary directory.
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			configPath := writeStudyTreatmentConfig(t, root)
			bundle, err := buildStudyTreatmentBundle(root, preparedStudyExperiment{
				studyExperiment: studyExperiment{Config: filepath.Base(configPath)},
				inputs:          studyExperimentInputs{Config: configPath},
			})
			require.FileExists(t, marker, "the runtime build must run before provenance is revalidated")
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.Nil(t, bundle, "refuse to publish mismatched or unverifiable provenance")
				stages, readErr := os.ReadDir(filepath.Join(root, projectpaths.Cache))
				require.NoError(t, readErr)
				require.Empty(t, stages, "remove rejected bundle staging")
				return
			}
			require.NoError(t, err)
			require.Equal(t, initialState.commit, bundle.TemplatesCommit)
			require.Equal(t, test.beforeDirty || binaryDirty, bundle.TemplatesDirty)
			require.Equal(t, digestBytes([]byte("fixture runtime\n")), bundle.LinuxBinarySHA256)
		})
	}
}

func TestMaterializedInstructionsKeepRootRewriteAndSymlinkRejection(t *testing.T) {
	t.Parallel()
	for _, target := range []string{sync.ClaudeInstructionsTarget, "../unexpected.md"} {
		t.Run(target, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, sync.ClaudeInstructionsPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("Guidance for "+root), 0o600))
			require.NoError(t, os.Symlink(target, path))
			require.NoError(t, materializeTreatmentInstructions(root))
			if target != sync.ClaudeInstructionsTarget {
				actual, err := os.Readlink(path)
				require.NoError(t, err)
				require.Equal(t, target, actual)
				require.ErrorContains(t, rewriteTreatmentProjectionRoot(root, root, treatmentContainerRoot), "non-regular file")
				return
			}
			require.NoError(t, rewriteTreatmentProjectionRoot(root, root, treatmentContainerRoot))
			for _, name := range []string{"AGENTS.md", sync.ClaudeInstructionsPath} {
				data, err := os.ReadFile(filepath.Join(root, name)) // #nosec G304 -- test-owned instruction outputs.
				require.NoError(t, err)
				require.Equal(t, "Guidance for "+treatmentContainerRoot, string(data))
			}
		})
	}
}

func TestStudyTreatmentBundleIdentityIsDeterministic(t *testing.T) {
	t.Setenv(config.EnvBenchmarkWorkspace, "")
	t.Setenv(config.EnvBenchmarkDispatchTargets, "")
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	configData, err := os.ReadFile(configPath) // #nosec G304 -- configPath is created inside this test's private temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	configData = []byte(strings.ReplaceAll(string(configData), "[agents.grok]\nenabled = false", "[agents.grok]\nenabled = true"))
	configData = []byte(strings.Replace(string(configData), `mode = "all"`, `mode = "yolo"`, 1))
	if err := os.WriteFile(configPath, configData, 0o600); err != nil { // #nosec G703 -- configPath is the test-owned fixture returned above.
		t.Fatal(err)
	}
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	experiment := preparedStudyExperiment{
		studyExperiment: studyExperiment{Config: filepath.Base(configPath)},
		model:           model,
		effort:          effort,
		inputs:          studyExperimentInputs{Config: configPath},
	}
	first, err := buildStudyTreatmentBundle(root, experiment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(first.Root) })
	t.Setenv(config.EnvBenchmarkWorkspace, "/host-workspace")
	t.Setenv(config.EnvBenchmarkDispatchTargets, `[{"agent":"codex","model":"gpt-6-luna","reasoning_effort":"low"}]`)
	second, err := buildStudyTreatmentBundle(root, experiment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(second.Root) })
	if first.ManifestHash != second.ManifestHash ||
		first.AdapterSHA256 != second.AdapterSHA256 ||
		first.LinuxBinarySHA256 != second.LinuxBinarySHA256 {
		t.Fatalf("identical study snapshots produced different bundle identities:\nfirst:  %#v\nsecond: %#v", first, second)
	}
	for _, bundle := range []*TreatmentBundle{first, second} {
		codex, err := os.ReadFile(filepath.Join(bundle.Root, ".codex", "config.toml")) // #nosec G304 -- read the generated test bundle.
		require.NoError(t, err)
		require.Contains(t, string(codex), `web_search = "disabled"`)
	}
	trust, err := os.ReadFile(filepath.Join(first.Root, ".grok-config", "trusted_folders.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(trust), "[folders.\"/app\"]\ntrusted = true\ndecided_at = 0\n") {
		t.Fatalf("benchmark Grok trust projection is not deterministic:\n%s", trust)
	}
}

// TestStudyTreatmentBundleIdentityIgnoresHostInstalledAl proves the staged
// launchers do not record the host's installed al, so the manifest hash does
// not depend on where the staging machine installed it. Every client that
// receives the built-in server is enabled. The whole staged bundle is scanned,
// so any generated file recording the host install directory fails the test.
// The local list pins the expected launcher files and count.
func TestStudyTreatmentBundleIdentityIgnoresHostInstalledAl(t *testing.T) {
	// Claude/Muse share a launcher; Antigravity uses either legacy or migrated paths.
	launcherFiles := []string{
		".mcp.json",
		filepath.Join(".vscode", "mcp.json"),
		filepath.Join(".codex", "config.toml"),
		filepath.Join(".copilot", "mcp-config.json"),
		filepath.Join(".grok", "config.toml"),
		filepath.Join(".agy", "antigravity-cli", "mcp_config.json"),
		filepath.Join(".agy", "config", "mcp_config.json"),
	}
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	configData, err := os.ReadFile(configPath) // #nosec G304 -- configPath is created inside this test's private temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	// Enable every client: JSON (Claude, VS Code, Copilot, Antigravity) and
	// TOML (Codex, Grok) launcher encodings are both covered.
	configData = []byte(strings.ReplaceAll(string(configData), "enabled = false", "enabled = true"))
	if err := os.WriteFile(configPath, configData, 0o600); err != nil { // #nosec G703 -- configPath is the test-owned fixture returned above.
		t.Fatal(err)
	}
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	experiment := preparedStudyExperiment{
		studyExperiment: studyExperiment{Config: filepath.Base(configPath)},
		model:           model,
		effort:          effort,
		inputs:          studyExperimentInputs{Config: configPath},
	}
	t.Setenv("AL_INSTALLED_EXECUTABLE", "")
	hostPath := os.Getenv("PATH")
	build := func(installDir string) *TreatmentBundle {
		t.Helper()
		entry := filepath.Join(installDir, "al")
		if err := os.MkdirAll(installDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(entry, []byte("#!/bin/sh\n"), 0o700); err != nil { // #nosec G306 -- test-owned executable fixture.
			t.Fatal(err)
		}
		t.Setenv("PATH", installDir+string(os.PathListSeparator)+hostPath)
		bundle, err := buildStudyTreatmentBundle(root, experiment)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(bundle.Root) })
		staged, err := os.OpenRoot(bundle.Root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = staged.Close() })
		if err := fs.WalkDir(staged.FS(), ".", func(path string, dirEntry fs.DirEntry, walkErr error) error {
			if walkErr != nil || !dirEntry.Type().IsRegular() {
				return walkErr
			}
			data, err := staged.ReadFile(path)
			if err == nil && strings.Contains(string(data), installDir) {
				t.Errorf("%s records the host al entry %s", path, entry)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		launchers := 0
		for _, generated := range launcherFiles {
			data, err := os.ReadFile(filepath.Join(bundle.Root, generated)) // #nosec G304 -- generated is a fixed path inside the test-owned bundle.
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "agent-layer-mcp") {
				t.Fatalf("%s has no generated Agent Dispatch launcher:\n%s", generated, data)
			}
			launchers++
		}
		// Claude/Muse, VS Code, Codex, Copilot, Grok and one Antigravity path.
		if launchers != 6 {
			t.Fatalf("staged %d launcher files, want 6", launchers)
		}
		return bundle
	}
	first := build(filepath.Join(t.TempDir(), "first", "bin"))
	second := build(filepath.Join(t.TempDir(), "second", "bin"))
	if first.ManifestHash != second.ManifestHash {
		t.Fatalf("host al location changed the bundle identity: %s != %s", first.ManifestHash, second.ManifestHash)
	}
}

func TestStudyTreatmentBundleIgnoresHostCredentialEnvironment(t *testing.T) {
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	configText := studyTreatmentConfig + `
[[mcp.servers]]
id = "stdio-service"
enabled = true
transport = "stdio"
command = "mcp-tool"
env = { TOKEN = "${AL_STDIO_TOKEN}", CUSTOM = "${CUSTOM_HOST_TOKEN}" }
`
	require.NoError(t, os.WriteFile(configPath, []byte(configText), 0o600)) // #nosec G703 -- configPath is the test-owned fixture path.
	model, effort, err := ParseModelSelection("luna:low")
	require.NoError(t, err)
	t.Setenv("AL_STDIO_TOKEN", "host-value-al")
	t.Setenv("CUSTOM_HOST_TOKEN", "host-value-custom")

	bundle, err := buildStudyTreatmentBundle(root, preparedStudyExperiment{
		studyExperiment: studyExperiment{Config: filepath.Base(configPath)},
		model:           model,
		effort:          effort,
		inputs:          studyExperimentInputs{Config: configPath},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(bundle.Root) })

	codexConfig, err := os.ReadFile(filepath.Join(bundle.Root, ".codex", "config.toml")) // #nosec G304 -- test-owned bundle projection.
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(codexConfig), `"benchmark-placeholder"`))
	for _, file := range bundle.Manifest.Files {
		data, err := os.ReadFile(filepath.Join(bundle.Root, file.Path)) // #nosec G304 -- paths come from the test-owned bundle manifest.
		require.NoError(t, err)
		require.NotContains(t, string(data), "host-value-", "host credential leaked into staged file %s", file.Path)
	}
}

func TestTreatmentStudyDryRunIdentityIsDeterministicAcrossInvocations(t *testing.T) {
	root := t.TempDir()
	writeParsedTreatmentStudy(t, root, "luna:low")
	stubStudyInfrastructure(t, root)

	originalAuthentication := validateBenchmarkAuthentication
	originalRuntimePreflight := preflightTreatmentRuntime
	runtimePreflights := 0
	validateBenchmarkAuthentication = func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
		return map[string]AuthenticationPreflight{}, nil
	}
	preflightTreatmentRuntime = func(context.Context, ExecutionRequest) error {
		runtimePreflights++
		return nil
	}
	t.Cleanup(func() {
		validateBenchmarkAuthentication = originalAuthentication
		preflightTreatmentRuntime = originalRuntimePreflight
	})

	first, err := RunStudy(context.Background(), StudyOptions{
		RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := RunStudy(context.Background(), StudyOptions{
		RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true, TaskConcurrency: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.StudyID != first.StudyID || second.Experiments[0].Identity != first.Experiments[0].Identity {
		t.Fatalf("identical dry-run preparations changed identity:\nfirst:  %#v\nsecond: %#v", first, second)
	}
	if runtimePreflights != 2 {
		t.Fatalf("second identical dry run should reuse the first run's preflight receipts: executed %d runtime preflights", runtimePreflights)
	}
	studies, err := os.ReadDir(filepath.Join(root, ".agent-layer", "state", "benchmarks", "deepswe", "studies"))
	if err != nil {
		t.Fatal(err)
	}
	if len(studies) != 1 || studies[0].Name() != first.StudyID {
		t.Fatalf("identical dry runs created distinct study directories: %#v", studies)
	}
}

func TestStudyIdentityIgnoresVolatileOverlayBuildMetadata(t *testing.T) {
	root, checkout := t.TempDir(), t.TempDir()
	writeParsedBareStudy(t, root, "luna:low")
	tasks := []string{"first-task", "second-task"}
	writeAuditCatalogFixture(t, checkout, tasks...)
	installAuditCheckout(t, checkout)
	overlayBuildSequence := 1
	installReadinessTestBoundaries(t, studyOverlayContractsFixture(tasks...), func(_ context.Context, arguments ...string) ([]byte, error) {
		switch arguments[0] {
		case "build":
			for index, argument := range arguments {
				if argument == "--iidfile" && index+1 < len(arguments) {
					buildID := fmt.Sprintf("sha256:%064x", overlayBuildSequence)
					overlayBuildSequence++
					return nil, os.WriteFile(arguments[index+1], []byte(buildID+"\n"), 0o600)
				}
			}
			return nil, errors.New("overlay build omitted image ID file")
		case commandRun, "image":
			return nil, nil
		default:
			return nil, fmt.Errorf("unexpected Docker command: %#v", arguments)
		}
	})

	originalPreflight, originalVerify := preflightBenchmark, verifyBenchmarkPier
	originalAuth, originalRuntime := validateBenchmarkAuthentication, preflightTreatmentRuntime
	originalArchitecture := dockerHostArchitecture
	preflightBenchmark = func([]parsedSelection) error { return nil }
	verifyBenchmarkPier = func(context.Context) error { return nil }
	dockerHostArchitecture = func(context.Context) (string, error) { return "amd64", nil }
	validateBenchmarkAuthentication = func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
		return map[string]AuthenticationPreflight{}, nil
	}
	preflightTreatmentRuntime = func(context.Context, ExecutionRequest) error { return nil }
	t.Cleanup(func() {
		preflightBenchmark, verifyBenchmarkPier = originalPreflight, originalVerify
		validateBenchmarkAuthentication, preflightTreatmentRuntime = originalAuth, originalRuntime
		dockerHostArchitecture = originalArchitecture
	})

	first, err := RunStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := RunStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if overlayBuildSequence != 5 {
		t.Fatalf("overlay builds = %d, want four byte-distinct rebuilds", overlayBuildSequence-1)
	}
	if second.StudyID != first.StudyID || second.Experiments[0].Identity != first.Experiments[0].Identity {
		t.Fatalf("Docker build metadata changed immutable identity:\nfirst:  %#v\nsecond: %#v", first, second)
	}
}

func studyOverlayContractsFixture(tasks ...string) fs.FS {
	contracts := fstest.MapFS{}
	for _, task := range tasks {
		root := "readiness/" + DeepSWECommit + "/" + task + "/"
		contract := fmt.Sprintf(
			`{"schema":%q,"task":%q,"image":%q,"image_digest":%q,"check":"check.sh","agent_image_overlay":"agent.Dockerfile"}`,
			readinessContractSchema, task, auditTaskImage(task), testReadinessDigest,
		)
		contracts[root+"contract.json"] = &fstest.MapFile{Data: []byte(contract)}
		contracts[root+"check.sh"] = &fstest.MapFile{Data: []byte("#!/bin/bash\ncheck-tools\n")}
		contracts[root+"agent.Dockerfile"] = &fstest.MapFile{Data: []byte("FROM " + auditTaskImage(task) + "@" + testReadinessDigest + "\nRUN install-tools\n")}
	}
	return contracts
}

func TestStudyTreatmentBundleUsesCertifiedAMD64Target(t *testing.T) {
	t.Parallel()
	if benchmarkTaskContainerPlatform != "linux/amd64" || benchmarkTaskContainerArchitecture != "amd64" {
		t.Fatalf("certified task platform = %q/%q", benchmarkTaskContainerPlatform, benchmarkTaskContainerArchitecture)
	}
	// buildStudyTreatmentBundle has no host-architecture parameter: this value
	// is deliberately derived only from the certified task container contract.
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := buildStudyTreatmentBundle(root, preparedStudyExperiment{studyExperiment: studyExperiment{Config: "config.toml"}, model: model, effort: effort, inputs: studyExperimentInputs{Config: configPath}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bundle.Root) })
	if bundle.LinuxArchitecture != "amd64" || !strings.HasSuffix(bundle.LinuxBinary, "al-linux-amd64") {
		t.Fatalf("runtime target follows something other than certified task architecture: %#v", bundle)
	}
}

func TestStudySkillsRequireTheDeclaredEntryPrompt(t *testing.T) {
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	skills := filepath.Join(root, "skills")
	if err := os.MkdirAll(skills, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skills, "SKILL.md"), []byte("---\nname: benchmark\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	_, err = buildStudyTreatmentBundle(root, preparedStudyExperiment{
		studyExperiment: studyExperiment{Config: filepath.Base(configPath), Skills: "skills"}, model: model, effort: effort,
		inputs: studyExperimentInputs{Config: configPath, Skills: skills},
	})
	if err == nil || !strings.Contains(err.Error(), "requires entry_prompt") {
		t.Fatalf("skills bundle silently fell back without an entry prompt: %v", err)
	}
}

func TestStudyTreatmentInstructionsRejectExcludedProjectDependencies(t *testing.T) {
	root := t.TempDir()
	instructions := filepath.Join(root, "instructions")
	if err := os.MkdirAll(instructions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instructions, "prime.md"), []byte(
		"Read `CONTEXT.md`, `guides/nick-persona.md`, and `MEMORY.md`.\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	err := validateTreatmentInstructionDependencies(instructions)
	if err == nil || !strings.Contains(err.Error(), "excluded project-local file") ||
		!strings.Contains(err.Error(), "self-contained benchmark instructions") {
		t.Fatalf("project-dependent treatment instructions = %v", err)
	}
	if err := os.WriteFile(filepath.Join(instructions, "prime.md"), []byte(
		"Inspect the task repository and complete the requested change.\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateTreatmentInstructionDependencies(instructions); err != nil {
		t.Fatalf("self-contained treatment instructions: %v", err)
	}
}

func TestStudyTreatmentInstructionsRejectDefaultMemoryAndUnquotedPersonaDependencies(t *testing.T) {
	root := t.TempDir()
	instructions := filepath.Join(root, "instructions")
	if err := os.MkdirAll(instructions, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"default memory":    "Use `docs/agent-layer/CONTEXT.md` and docs/agent-layer/DECISIONS.md as needed.\n",
		"persona guide":     "First read ./guides/team-persona.md.\n",
		"markdown link":     "Read [project context](CONTEXT.md) before editing.\n",
		"file fragment":     "See CONTEXT.md#overview for the working agreement.\n",
		"markdown fragment": "Follow [context](docs/agent-layer/CONTEXT.md#overview).\n",
		"guide fragment":    "Read ./guides/team-persona.md#role first.\n",
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(instructions, "rules.md"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := validateTreatmentInstructionDependencies(instructions); err == nil ||
				!strings.Contains(err.Error(), "excluded project-local file") {
				t.Fatalf("project-dependent treatment instructions = %v", err)
			}
		})
	}
}

func TestStudyTreatmentBundlePropagatesRequiredDispatchRoles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	skills := filepath.Join(root, "skills", "benchmark")
	if err := os.MkdirAll(skills, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skills, "SKILL.md"), []byte("---\nname: benchmark\ndescription: Benchmark skill.\n---\n\nDo the task.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt := filepath.Join(root, "prompt.md")
	if err := os.WriteFile(prompt, []byte("Use {{task}}."), 0o600); err != nil {
		t.Fatal(err)
	}
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	experiment := preparedStudyExperiment{
		studyExperiment: studyExperiment{
			Config: filepath.Base(configPath), Skills: "skills", EntryPrompt: "prompt.md",
			RequiredDispatchRoles: []string{requiredRolePlanReviewer, requiredRoleImplementer},
		},
		model: model, effort: effort,
		inputs: studyExperimentInputs{Config: configPath, Skills: filepath.Dir(skills), EntryPrompt: prompt},
	}
	bundle, err := buildStudyTreatmentBundle(root, experiment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bundle.Root) })
	if got := bundle.Manifest.RequiredRoles; len(got) != 2 || got[0] != requiredRoleImplementer || got[1] != requiredRolePlanReviewer {
		t.Fatalf("manifest required roles = %#v", got)
	}
	encoded, err := json.Marshal(bundle.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"required_dispatch_roles":["implementer","plan-reviewer"]`) {
		t.Fatalf("constrained manifest encoding = %s", encoded)
	}
	experiment.RequiredDispatchRoles = nil
	unconstrained, err := buildStudyTreatmentBundle(root, experiment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(unconstrained.Root) })
	if unconstrained.Manifest.RequiredRoles != nil {
		t.Fatalf("unconstrained manifest roles = %#v", unconstrained.Manifest.RequiredRoles)
	}
	encoded, err = json.Marshal(unconstrained.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"required_dispatch_roles":null`) {
		t.Fatalf("unconstrained manifest encoding = %s", encoded)
	}
	if unconstrained.ManifestHash == bundle.ManifestHash {
		t.Fatal("nonempty required roles did not change treatment manifest identity")
	}
	experiment.RequiredDispatchRoles = []string{}
	empty, err := buildStudyTreatmentBundle(root, experiment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(empty.Root) })
	if empty.Manifest.RequiredRoles != nil || empty.ManifestHash != unconstrained.ManifestHash {
		t.Fatalf("explicit empty roles changed unconstrained treatment identity: roles=%#v", empty.Manifest.RequiredRoles)
	}
}

func TestTreatmentManifestKeepsExplicitEmptyRolesByteCompatible(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	dispatch := defaultTreatmentDispatchConfig(model, effort)
	omitted, err := treatmentManifest(root, TreatmentInstructionsAndSkills, nil, dispatch)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := treatmentManifest(root, TreatmentInstructionsAndSkills, []string{}, dispatch)
	if err != nil {
		t.Fatal(err)
	}
	left, err := hashCanonical(omitted)
	if err != nil {
		t.Fatal(err)
	}
	right, err := hashCanonical(empty)
	if err != nil {
		t.Fatal(err)
	}
	if left != right || omitted.RequiredRoles != nil || empty.RequiredRoles != nil {
		t.Fatalf("explicit empty roles changed unconstrained manifest identity: omitted=%#v empty=%#v", omitted, empty)
	}
	encoded, err := json.Marshal(omitted)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"required_dispatch_roles":null`) {
		t.Fatalf("unconstrained manifest encoding = %s", encoded)
	}
	constrained, err := treatmentManifest(root, TreatmentInstructionsAndSkills, []string{requiredRoleImplementer}, dispatch)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := hashCanonical(constrained)
	if err != nil {
		t.Fatal(err)
	}
	if changed == left {
		t.Fatal("nonempty required roles did not change treatment manifest identity")
	}
}

func TestStudyTreatmentPinRejectsMutatedPinMetadata(t *testing.T) {
	repoRoot := t.TempDir()
	bundle := minimalStudyTreatmentBundle(t)
	pinned, err := pinStudyTreatmentBundle(repoRoot, BenchmarkSourceDeepSWE, bundle)
	if err != nil {
		t.Fatal(err)
	}
	pinPath := filepath.Join(repoRoot, ".agent-layer", "state", "benchmarks", "deepswe", "study-pins", pinned.ManifestHash, "pin.json")
	var pin studyTreatmentPin
	if err := readStudyJSON(pinPath, &pin); err != nil {
		t.Fatal(err)
	}
	if pin.SchemaVersion != studyTreatmentPinSchema || pin.PinID != pinned.ManifestHash || pin.Architecture != benchmarkTaskContainerArchitecture {
		t.Fatalf("study pin has unexpected schema/identity: %#v", pin)
	}
	pin.SchemaVersion = "deepswe-matrix-treatment-pin-v1"
	data, err := json.Marshal(pin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pinPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	candidate := copyStudyTreatmentBundle(t, pinned)
	if _, err := pinStudyTreatmentBundle(repoRoot, BenchmarkSourceDeepSWE, candidate); err == nil || !strings.Contains(err.Error(), "conflicts with immutable content") {
		t.Fatalf("mutated study pin was accepted: %v", err)
	}
}

func TestStudyTreatmentPinRejectsConcurrentPublisherMetadataConflict(t *testing.T) {
	repoRoot := t.TempDir()
	candidate := minimalStudyTreatmentBundle(t)
	originalRename := renameStudyTreatmentPin
	renameStudyTreatmentPin = func(stage, destination string) error {
		t.Helper()
		if err := copyRequiredTree(filepath.Join(stage, "bundle"), filepath.Join(destination, "bundle")); err != nil {
			t.Fatal(err)
		}
		var winner studyTreatmentPin
		if err := readStudyJSON(filepath.Join(stage, "pin.json"), &winner); err != nil {
			t.Fatal(err)
		}
		// The competing bundle has identical bytes, so validating it with the
		// caller's metadata would accept it. Its persisted architecture is not
		// the certified task architecture and must be rejected from the pin.
		winner.Architecture = "arm64"
		if err := writeJSON(filepath.Join(destination, "pin.json"), winner); err != nil {
			t.Fatal(err)
		}
		return os.ErrExist
	}
	t.Cleanup(func() { renameStudyTreatmentPin = originalRename })

	if _, err := pinStudyTreatmentBundle(repoRoot, BenchmarkSourceDeepSWE, candidate); err == nil || !strings.Contains(err.Error(), "corrupt immutable metadata") {
		t.Fatalf("concurrent conflicting study pin was accepted: %v", err)
	}
}

func TestBenchmarkCredentialBoundaryLoadsOnlyDeclaredNames(t *testing.T) {
	repoRoot := t.TempDir()
	envPath := filepath.Join(repoRoot, ".agent-layer", ".env")
	if err := os.MkdirAll(filepath.Dir(envPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte("AL_USED=from-file\nAL_UNUSED=must-not-cross\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AL_FALLBACK", "from-process")
	values, err := benchmarkCredentialValues(repoRoot, &TreatmentBundle{CredentialNames: []string{"AL_FALLBACK", "AL_USED"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 2 || values["AL_USED"] != "from-file" || values["AL_FALLBACK"] != "from-process" {
		t.Fatalf("selected credential values = %#v", values)
	}
	if _, found := values["AL_UNUSED"]; found {
		t.Fatalf("undeclared credential crossed boundary: %#v", values)
	}
	for _, item := range benchmarkProcessEnvironment(values) {
		if strings.Contains(item, "AL_UNUSED=") {
			t.Fatalf("undeclared credential reached Pier environment: %q", item)
		}
	}
}

func TestStudyCredentialInjectionUsesEnvironmentAndNormalEnvFileBoundary(t *testing.T) {
	repoRoot := t.TempDir()
	authentication := filepath.Join(repoRoot, ".codex", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authentication), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authentication, []byte(`{"token":"provider-auth"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	const sentinel = "credential-value-must-not-reach-argv" // #nosec G101 -- deliberately non-secret test sentinel.
	t.Setenv("AL_MCP_TOKEN", sentinel)
	arguments, err := treatmentPierArguments(ExecutionRequest{
		RepoRoot: repoRoot, Model: model, Effort: effort, Arm: ArmTreatment,
		Bundle: &TreatmentBundle{Root: "/immutable", CredentialNames: []string{"AL_MCP_TOKEN"}, Manifest: TreatmentManifest{
			Mode: TreatmentInstructionsOnly, AgentTimeoutMultiplier: skillsAgentTimeoutFactor,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(arguments, " ")
	if strings.Contains(joined, sentinel) || !strings.Contains(joined, "credential_names=AL_MCP_TOKEN") {
		t.Fatalf("Pier arguments leaked or omitted configured credential boundary: %s", joined)
	}
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	contents := string(adapter)
	materialize := strings.Index(contents, "REMOTE_WORKSPACE}/.agent-layer/.env")
	syncCommand := strings.Index(contents, "/usr/local/bin/al-real sync")
	if materialize < 0 || syncCommand < 0 || materialize > syncCommand || !strings.Contains(contents, "self._credential_env") {
		t.Fatal("adapter does not materialize declared credentials into .agent-layer/.env before sync")
	}
}

func TestReleaseChecksumParsingRejectsMalformedOrMissingEntries(t *testing.T) {
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if got, err := checksumForReleaseAsset([]byte(digest+"  al-linux-amd64\n"), "al-linux-amd64"); err != nil || got != digest {
		t.Fatalf("release checksum = %q, %v", got, err)
	}
	for _, sums := range [][]byte{
		[]byte("not-a-checksum  al-linux-amd64\n"),
		[]byte(digest + "  different-asset\n"),
	} {
		if _, err := checksumForReleaseAsset(sums, "al-linux-amd64"); err == nil {
			t.Fatalf("invalid release checksums were accepted: %q", sums)
		}
	}
}

const studyTreatmentConfig = `[approvals]
mode = "all"

[agents.antigravity]
enabled = false

[agents.claude]
enabled = false

[agents.claude_vscode]
enabled = false

[agents.codex]
enabled = true
local_config_dir = true

[agents.vscode]
enabled = false

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false
`

func writeStudyTreatmentConfig(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(root, "config.toml")
	if err := os.WriteFile(path, []byte(studyTreatmentConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func minimalStudyTreatmentBundle(t *testing.T) *TreatmentBundle {
	t.Helper()
	root := t.TempDir()
	adapter := filepath.Join(root, "adapter", "pier_agent_layer.py")
	if err := os.MkdirAll(filepath.Dir(adapter), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adapter, []byte("adapter\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := treatmentManifest(root, TreatmentInstructionsOnly, nil, TreatmentDispatchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	manifestHash, err := hashCanonical(manifest)
	if err != nil {
		t.Fatal(err)
	}
	adapterHash, err := studyTestFileSHA256(adapter)
	if err != nil {
		t.Fatal(err)
	}
	return &TreatmentBundle{Root: root, Manifest: manifest, ManifestHash: manifestHash, LinuxArchitecture: benchmarkTaskContainerArchitecture, AdapterPath: adapter, AdapterSHA256: adapterHash}
}

func studyTestFileSHA256(path string) (string, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path is a test-owned temporary file.
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func copyStudyTreatmentBundle(t *testing.T, source *TreatmentBundle) *TreatmentBundle {
	t.Helper()
	root := t.TempDir()
	if err := copyRequiredTree(source.Root, root); err != nil {
		t.Fatal(err)
	}
	copy := *source
	copy.Root = root
	copy.AdapterPath = filepath.Join(root, "adapter", "pier_agent_layer.py")
	return &copy
}

func TestBenchmarkIsolatesHostUserConfig(t *testing.T) {
	if !slices.Contains(benchmarkProcessEnvironment(nil), config.EnvNoUserConfig+"=1") {
		t.Fatalf("benchmarkProcessEnvironment did not set %s=1", config.EnvNoUserConfig)
	}
	if !benchmarkSyncPolicy.OmitInstalledExecutable || !benchmarkSyncPolicy.DisableCodexWebSearch || !benchmarkSyncPolicy.DisableUserConfig {
		t.Fatalf("benchmarkSyncPolicy must isolate host launchers, web search, and User Config: %+v", benchmarkSyncPolicy)
	}

	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	if err := config.InitUserConfig(userDir); err != nil {
		t.Fatalf("InitUserConfig: %v", err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[[instructions.local]]\nselectors = [\"personal.md\"]\norder = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "instructions", "personal.md"), []byte("HOST_PERSONAL_SECRET_RULE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")

	repoRoot := t.TempDir()
	for _, sub := range []string{"instructions", "skills"} {
		if err := os.MkdirAll(filepath.Join(repoRoot, ".agent-layer", sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeStudyTreatmentConfig(t, filepath.Join(repoRoot, ".agent-layer"))
	if err := os.WriteFile(filepath.Join(repoRoot, ".agent-layer", "gitignore.block"), []byte("/AGENTS.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, ".agent-layer", "commands.allow"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sync.WithLockedProjectWithPolicy(benchmarkSyncSystem{}, repoRoot, benchmarkSyncPolicy, func(project *config.ProjectConfig) error {
		if project.UserConfig.Active || !project.UserConfig.DisabledByEnv {
			t.Fatalf("benchmarkSyncPolicy did not disable User Config: %+v", project.UserConfig)
		}
		for _, inst := range project.Instructions {
			if strings.Contains(inst.Content, "HOST_PERSONAL_SECRET_RULE") {
				t.Fatal("host User Config leaked into benchmarkSyncPolicy project")
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("WithLockedProjectWithPolicy: %v", err)
	}
}

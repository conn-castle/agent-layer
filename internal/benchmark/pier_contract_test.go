//go:build benchmark_contract

package benchmark

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

func TestBareCustomProviderLoadsThroughPinnedPierFactory(t *testing.T) {
	stage := t.TempDir()
	path, err := stagePierAgentLayerAdapter(ExecutionRequest{
		Arm: ArmBaseline, Model: Model{Adapter: adapterGrok},
	}, stage)
	if err != nil {
		t.Fatal(err)
	}
	script := `
from pathlib import Path
from pier.agents.factory import AgentFactory

agent = AgentFactory.create_agent_from_import_path(
    "pier_agent_layer:AgentLayerGrok",
    logs_dir=Path("/tmp/agent-layer-pier-factory-test"),
    model_name="grok-4.5",
    version="` + GrokClientVersion + `",
    treatment_agent="grok",
    treatment_model="grok-4.5",
    treatment_reasoning_effort="low",
    treatment_mode="bare",
)
assert agent.name() == "grok"
`
	command := exec.CommandContext(t.Context(), "uvx", "--from", "datacurve-pier=="+PierVersion, "python", "-c", script) // #nosec G204 -- pinned Pier constructs the embedded benchmark adapter.
	command.Env = replaceEnvValue(os.Environ(), "PYTHONPATH", path)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("pinned Pier failed to construct staged bare adapter: %v\n%s", err, output)
	}
}

func TestGrokDryRunAndPaidExecutionUseDisposableContainerSandbox(t *testing.T) {
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pier_agent_layer.py")
	if err := os.WriteFile(path, adapter, 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import asyncio
import importlib.util
import json
import sys
import tempfile
from pathlib import Path

spec = importlib.util.spec_from_file_location("pier_agent_layer", sys.argv[1])
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)

class Environment:
    async def upload_file(self, source, destination):
        pass

async def rendered_commands(preflight):
    with tempfile.NamedTemporaryFile() as credential, tempfile.TemporaryDirectory() as logs:
        agent = module.AgentLayerGrok(
            logs_dir=Path(logs), model_name="grok-4.5",
            version=module.AgentLayerGrok.PINNED_VERSION,
            treatment_agent="grok", treatment_model="grok-4.5",
            treatment_reasoning_effort="low", treatment_mode="bare",
            grok_credentials_path=credential.name, preflight_only=preflight,
        )
        commands = []
        async def capture_exec(environment, command, **kwargs):
            commands.append(command)
        async def capture_run(environment, command, env):
            commands.append(command)
        async def prepare(instruction, environment):
            return instruction
        validations = []
        async def capture_validation(environment, remote_path, provider, session_id=""):
            validations.append((remote_path, provider, session_id))
        async def no_op(*args, **kwargs):
            pass
        agent.exec_as_agent = capture_exec
        agent._run_command = capture_run
        agent._prepare = prepare
        agent._validate_retained_stream = capture_validation
        agent._collect_evidence = no_op
        await agent.run("task", Environment(), None)
        checkpoint_path = Path(logs) / "provider-checkpoint.json"
        checkpoint = json.loads(checkpoint_path.read_text()) if checkpoint_path.exists() else None
        if checkpoint is not None:
            class Context:
                def model_dump(self, mode):
                    assert mode == "json"
                    return {"cost_usd": 0.25}
            agent._record_provider_checkpoint(Context())
            enriched = json.loads(checkpoint_path.read_text())
            assert enriched["completed_at"] == checkpoint["completed_at"]
            assert enriched["agent_result"] == {"cost_usd": 0.25}
        return commands, validations, checkpoint

dry_run, dry_validations, dry_checkpoint = asyncio.run(rendered_commands(True))
paid, paid_validations, paid_checkpoint = asyncio.run(rendered_commands(False))
assert any("grok --no-auto-update --sandbox devbox models" in command for command in dry_run), dry_run
assert any("--trust --sandbox devbox --permission-mode bypassPermissions" in command for command in paid), paid
assert not any("--sandbox workspace" in command for command in dry_run + paid), dry_run + paid
assert len(dry_validations) == 1 and dry_validations[0][1] == "grok", dry_validations
assert len(paid_validations) == 1 and paid_validations[0][1] == "grok", paid_validations
assert dry_checkpoint is None
assert paid_checkpoint["schema"] == "agent-layer-provider-checkpoint-v1"
assert paid_checkpoint["agent_result"] == {}
`
	command := exec.CommandContext(t.Context(), "uvx", "--from", "datacurve-pier=="+PierVersion, "python", "-c", script, path) // #nosec G204 -- embedded test loads the checked-in adapter against its pinned runtime.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("render Grok sandbox commands: %v\n%s", err, output)
	}
}

func TestPinnedStreamAdaptersImplementPierInstallAndEgressContracts(t *testing.T) {
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pier_agent_layer.py")
	if err := os.WriteFile(path, adapter, 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import asyncio
import importlib.util
import inspect
import json
import os
import subprocess
import sys
import tempfile
import types
from pathlib import Path
from pier.trial.trial import Trial

retrying_verify = Trial._verify_with_retry
single_verify = getattr(retrying_verify, "__wrapped__", None)
assert single_verify is not None
spec = importlib.util.spec_from_file_location("pier_agent_layer", sys.argv[1])
module = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = module
spec.loader.exec_module(module)
assert Trial._verify_with_retry is single_verify
with tempfile.TemporaryDirectory() as directory:
    bundle = Path(directory)
    (bundle / "workflow-prompt.md").write_text("Work from this exact task:\n\n{{task}}\n")
    fake = types.SimpleNamespace(
        _treatment_bundle=bundle,
        _required_dispatch_roles=["code-reviewer", "implementer", "plan-reviewer"],
        _dispatch_config={
            "plan_reviewers": [{"agent": "grok", "model": "grok-4.6", "reasoning_effort": "low"}],
            "implementer": {"agent": "grok", "model": "grok-4.6", "reasoning_effort": "low"},
            "code_reviewer": {"agent": "grok", "model": "grok-4.6", "reasoning_effort": "low"},
        },
    )
    rendered = module._AgentLayerTreatment._workflow_instruction(fake, "TASK BODY")
    assert rendered.count("TASK BODY") == 1
    assert "Agent Layer benchmark workflow contract (mandatory)" in rendered
    assert "plan_reviewers: [agent=grok, model=grok-4.6, reasoning_effort=low, role=plan-reviewer]" in rendered
    assert "implementer: agent=grok, model=grok-4.6, reasoning_effort=low, role=implementer" in rendered
    assert "code_reviewer: agent=grok, model=grok-4.6, reasoning_effort=low, role=code-reviewer" in rendered
    assert "Pass the exact role value above in every dispatch_start call" in rendered
    assert "A direct single-agent implementation is noncompliant" in rendered
from pier.verifier.verifier import Verifier
verifier_source = inspect.getsource(Verifier.verify)
assert "await self._environment.exec" in verifier_source
assert "stdout_path=test_stdout_path" in verifier_source
for key in ("OPENAI_BASE_URL", "OPENAI_API_BASE"):
    os.environ.pop(key, None)
codex = module.AgentLayerCodex(logs_dir=Path("/tmp/pier-adapter-contract"),
                               model_name="openai/gpt-6-luna", treatment_mode="bare",
                               treatment_agent="codex", treatment_model="gpt-6-luna",
                               treatment_reasoning_effort="high")
assert set(codex.network_allowlist().domains) == {"api.openai.com", "chatgpt.com"}
assert "-c web_search=disabled" in codex.build_cli_flags()
claude = module.AgentLayerClaudeCode(logs_dir=Path("/tmp/pier-adapter-contract"),
                                     model_name="claude-sonnet-5", treatment_mode="bare",
                                     treatment_agent="claude", treatment_model="claude-sonnet-5",
                                     treatment_reasoning_effort="high",
                                     disallowed_tools="Bash(git status:*)")
claude_flags = claude.build_cli_flags()
assert "--disallowedTools" in claude_flags and "Bash(git status:*),WebSearch,WebFetch" in claude_flags
for cls, expected_version, expected_digest_len, model, domains in [
    (module.AgentLayerAntigravity, sys.argv[2], 128, "gemini-3.5-flash-low", {"storage.googleapis.com", ".googleapis.com"}),
    (module.AgentLayerGrok, sys.argv[3], 64, "grok-4.5", {"storage.googleapis.com", "api.x.ai", "auth.x.ai"}),
]:
    assert cls.PINNED_VERSION == expected_version, (cls.name(), cls.PINNED_VERSION, expected_version)
    agent = cls(
        logs_dir=Path("/tmp/pier-adapter-contract"), model_name=model, version=cls.PINNED_VERSION,
        treatment_agent=agent_name if (agent_name := cls.name()) else "", treatment_model=model,
        treatment_reasoning_effort="low", treatment_mode="bare",
    )
    install = agent.install_spec()
    assert install.agent_name == cls.name() and install.version == cls.PINNED_VERSION
    assert cls.PINNED_VERSION in install.metadata["linux_amd64_artifact"], install.metadata
    checksum = install.metadata["checksum"]
    assert len(checksum) == expected_digest_len, install.metadata
    assert all(digit in "0123456789abcdef" for digit in checksum), install.metadata
    assert install.verification_command == f"{cls.BINARY} --version"
    assert install.metadata["network_allowlist"] == ["storage.googleapis.com"]
    assert set(agent.network_allowlist().domains) == domains
    command = install.steps[0].run
    assert "urllib.request.urlretrieve" in command and "sha" in command and "latest" not in command
    with tempfile.TemporaryDirectory() as directory:
        out, err = Path(directory) / "stdout", Path(directory) / "stderr"
        capture = agent._bounded_provider_capture("printf stream; printf diagnostic >&2", str(out), str(err))
        completed = subprocess.run(capture, shell=True, text=True, capture_output=True)
        assert completed.returncode == 0, completed.stderr
        assert out.read_text() == "stream" and err.read_text() == "diagnostic"

        async def execute_validator(environment, command, **kwargs):
            validated = subprocess.run(command, shell=True, text=True, capture_output=True)
            assert validated.returncode == 0, validated.stderr
        agent.exec_as_agent = execute_validator
        for provider in ("grok", "antigravity"):
            asyncio.run(agent._preflight_retained_stream_validator(object(), provider))
            assert not Path(f"/tmp/agent-layer-{provider}-stream-validator-preflight.jsonl").exists()

        failed_path = Path("/tmp/agent-layer-grok-stream-validator-preflight.jsonl")
        failed_commands = []
        async def fail_validator_write(environment, command, **kwargs):
            failed_commands.append(command)
            if command.startswith("printf"):
                failed_path.write_text("partial")
                raise RuntimeError("simulated validator write failure")
            completed = subprocess.run(command, shell=True, text=True, capture_output=True)
            assert completed.returncode == 0, completed.stderr
        agent.exec_as_agent = fail_validator_write
        try:
            asyncio.run(agent._preflight_retained_stream_validator(object(), "grok"))
            raise AssertionError("validator write failure was not propagated")
        except RuntimeError as error:
            assert str(error) == "simulated validator write failure"
        assert len(failed_commands) == 2 and failed_commands[-1] == f"rm -f {failed_path}"
        assert not failed_path.exists()

    async def fail_snapshot(environment):
        raise RuntimeError("simulated snapshot failure")

    async def unexpected_collection(environment):
        raise AssertionError("adapter collected evidence after the snapshot failed")

    agent._snapshot_workspace = fail_snapshot
    agent._collect_evidence = unexpected_collection
    try:
        asyncio.run(agent.run("task", object(), None))
        raise AssertionError("snapshot failure was not propagated")
    except RuntimeError as error:
        assert str(error) == "simulated snapshot failure"

async def fail_collection(environment):
    assert (Path(logs) / "provider-checkpoint.json").is_file()
    raise RuntimeError("simulated submission failure")

for adapter in (module.AgentLayerCodex, module.AgentLayerClaudeCode, module.AgentLayerGrok, module.AgentLayerAntigravity):
    assert "await self._finish_run(environment)" in inspect.getsource(adapter.run)

with tempfile.TemporaryDirectory() as logs:
    finished = types.SimpleNamespace(logs_dir=Path(logs), _preflight_only=False,
                                     _provider_completed=True, _collect_evidence=fail_collection)
    finished._record_provider_checkpoint = lambda: module._AgentLayerTreatment._record_provider_checkpoint(finished)
    try:
        asyncio.run(module._AgentLayerTreatment._finish_run(finished, object()))
        raise AssertionError("submission failure was not propagated")
    except RuntimeError as error:
        assert str(error) == "simulated submission failure"
    checkpoint = json.loads((Path(logs) / "provider-checkpoint.json").read_text())
    assert checkpoint["schema"] == "agent-layer-provider-checkpoint-v1" and checkpoint["completed_at"]

def fail_checkpoint():
    raise OSError("simulated checkpoint failure")

commands = []
async def collect_after_checkpoint_error(environment):
    commands.append("collected")

finished = types.SimpleNamespace(_record_provider_checkpoint=fail_checkpoint,
                                 _collect_evidence=collect_after_checkpoint_error)
try:
    asyncio.run(module._AgentLayerTreatment._finish_run(finished, object()))
    raise AssertionError("checkpoint failure was not propagated")
except OSError as error:
    assert str(error) == "simulated checkpoint failure"
assert commands == ["collected"]
`
	command := exec.CommandContext(t.Context(), "uvx", "--from", "datacurve-pier=="+PierVersion, "python", "-c", script, path, AntigravityClientVersion, GrokClientVersion) // #nosec G204 -- embedded test loads the checked-in adapter against its pinned runtime.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("pinned Pier adapter contract failed: %v\n%s", err, output)
	}
}

func TestGrokRetainedStreamValidatorIsDependencyCompleteAndExecutesOffline(t *testing.T) {
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pier_agent_layer.py")
	if err := os.WriteFile(path, adapter, 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import asyncio
import base64
import importlib.util
import shlex
import subprocess
import sys
import tempfile

spec = importlib.util.spec_from_file_location("pier_agent_layer", sys.argv[1])
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)

commands = []
class Harness:
    async def exec_as_agent(self, environment, command, **kwargs):
        commands.append(command)

session_id = "11111111-1111-4111-8111-111111111111"
with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8") as stream:
    stream.write('{"type":"usage","usage":{"input_tokens":1,"output_tokens":1}}\n')
    stream.write('{"type":"end","sessionId":"' + session_id + '","stopReason":"end_turn"}\n')
    stream.flush()
    asyncio.run(module._AgentLayerStreamAgent._validate_retained_stream(
        Harness(), object(), stream.name, "grok", session_id,
    ))

    assert len(commands) == 1
    parts = shlex.split(commands[0])
    assert parts[:2] == ["printf", "%s"] and parts[3:] == ["|", "base64", "-d", "|", "python3"], commands[0]
    validator = base64.b64decode(parts[2]).decode("utf-8")
    constant = f"STREAM_BYTE_CAP = {module.STREAM_BYTE_CAP}"
    assert constant in validator
    assert validator.index(constant) < validator.index("def _bounded_json_lines")
    completed = subprocess.run(["python3", "-c", validator], text=True, capture_output=True)
    assert completed.returncode == 0, completed.stderr
`
	command := exec.CommandContext(t.Context(), "uvx", "--from", "datacurve-pier=="+PierVersion, "python", "-c", script, path) // #nosec G204 -- embedded test loads the checked-in adapter against its pinned runtime.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("offline Grok retained-stream validation failed: %v\n%s", err, output)
	}
}

// TestMCPPreflightAcceptsGeneratedLaunchers runs the adapter's Python 3 MCP
// preflight validator against the launchers a staged treatment bundle actually
// contains, in each provider's preflight shape, and against launchers that
// break one required property (#514).
func TestMCPPreflightAcceptsGeneratedLaunchers(t *testing.T) {
	root := t.TempDir()
	configPath := writeStudyTreatmentConfig(t, root)
	configData, err := os.ReadFile(configPath) // #nosec G304 -- configPath is created inside this test's private temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	configData = []byte(strings.ReplaceAll(string(configData), "enabled = false", "enabled = true"))
	if err := os.WriteFile(configPath, configData, 0o600); err != nil { // #nosec G703 -- configPath is the test-owned fixture returned above.
		t.Fatal(err)
	}
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := buildStudyTreatmentBundle(root, preparedStudyExperiment{
		studyExperiment: studyExperiment{Config: filepath.Base(configPath)},
		model:           model,
		effort:          effort,
		inputs:          studyExperimentInputs{Config: configPath},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bundle.Root) })

	type server struct {
		Command string   `json:"command" toml:"command"`
		Args    []string `json:"args" toml:"args"`
		EnvVars []string `json:"env_vars,omitempty" toml:"env_vars"`
	}
	readJSON := func(path string) server {
		t.Helper()
		var document struct {
			MCPServers map[string]server `json:"mcpServers"`
		}
		data, err := os.ReadFile(filepath.Join(bundle.Root, path)) // #nosec G304 -- path is a fixed launcher file inside the test-owned bundle.
		if err == nil {
			err = json.Unmarshal(data, &document)
		}
		if err != nil {
			t.Fatal(err)
		}
		return document.MCPServers["agent-layer"]
	}
	readTOML := func(path string) server {
		t.Helper()
		var document struct {
			MCPServers map[string]server `toml:"mcp_servers"`
		}
		data, err := os.ReadFile(filepath.Join(bundle.Root, path)) // #nosec G304 -- path is a fixed launcher file inside the test-owned bundle.
		if err == nil {
			err = toml.Unmarshal(data, &document)
		}
		if err != nil {
			t.Fatal(err)
		}
		return document.MCPServers["agent-layer"]
	}
	claude := readJSON(".mcp.json")
	antigravity := readJSON(filepath.Join(".agy", "antigravity-cli", "mcp_config.json"))
	codex := readTOML(filepath.Join(".codex", "config.toml"))
	grok := readTOML(filepath.Join(".grok", "config.toml"))
	for _, launcher := range []server{claude, antigravity, codex, grok} {
		if launcher.Command != "/bin/sh" || len(launcher.Args) < 5 || launcher.Args[3] != treatmentContainerRoot {
			t.Fatalf("staged launcher is not rooted at %s: %+v", treatmentContainerRoot, launcher)
		}
	}
	// Each mutant breaks one property the predicate requires.
	mutant := func(index int, value string) server {
		changed := server{Command: codex.Command, Args: append([]string(nil), codex.Args...), EnvVars: codex.EnvVars}
		changed.Args[index] = value
		return changed
	}
	bare := server{Command: "al", Args: []string{"dispatch", "mcp-server"}, EnvVars: codex.EnvVars}
	withSimilarEnvName := codex
	withSimilarEnvName.EnvVars = append([]string(nil), codex.EnvVars...)
	for index, name := range withSimilarEnvName.EnvVars {
		if name == "CODEX_HOME" {
			withSimilarEnvName.EnvVars[index] = "BACKUP_CODEX_HOME"
		}
	}
	codexShape := func(s server) any {
		return map[string]any{"enabled": true, "transport": map[string]any{"type": "stdio", "command": s.Command, "args": s.Args, "env_vars": s.EnvVars}}
	}
	cases := []map[string]any{
		{"name": "claude", "kind": "file", "want": true, "document": map[string]any{"mcpServers": map[string]any{"agent-layer": claude}}},
		{"name": "antigravity", "kind": "file", "want": true, "document": map[string]any{"mcpServers": map[string]any{"agent-layer": antigravity}}},
		{"name": "codex", "kind": "codex", "want": true, "document": codexShape(codex)},
		{"name": "grok", "kind": "grok", "want": true, "document": []any{map[string]any{"name": "agent-layer", "command": grok.Command, "args": grok.Args}}},
		{"name": "grok transport", "kind": "grok", "want": true, "document": []any{map[string]any{"id": "agent-layer", "transport": map[string]any{"command": grok.Command, "args": grok.Args}}}},
		{"name": "bare", "kind": "codex", "want": true, "document": codexShape(bare)},
		{"name": "foreign root", "kind": "codex", "want": false, "document": codexShape(mutant(3, root))},
		{"name": "development executable", "kind": "codex", "want": false, "document": codexShape(mutant(4, "/host/al"))},
		{"name": "argv0", "kind": "codex", "want": false, "document": codexShape(mutant(2, "other"))},
		{"name": "script", "kind": "codex", "want": false, "document": codexShape(mutant(1, "exec /tmp/other dispatch mcp-server"))},
		{"name": "command", "kind": "codex", "want": false, "document": codexShape(server{Command: "/bin/bash", Args: codex.Args, EnvVars: codex.EnvVars})},
		{"name": "missing forwarded environment", "kind": "codex", "want": false, "document": codexShape(server{Command: codex.Command, Args: codex.Args})},
		{"name": "similar environment name", "kind": "codex", "want": false, "document": codexShape(withSimilarEnvName)},
		{"name": "missing", "kind": "file", "want": false, "document": map[string]any{"mcpServers": map[string]any{}}},
	}
	casesPath := filepath.Join(t.TempDir(), "cases.json")
	data, err := json.Marshal(cases)
	if err == nil {
		err = os.WriteFile(casesPath, data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pier_agent_layer.py")
	if err := os.WriteFile(path, adapter, 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import importlib.util
import json
import os
import subprocess
import sys
import tempfile

spec = importlib.util.spec_from_file_location("pier_agent_layer", sys.argv[1])
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
for case in json.load(open(sys.argv[2])):
    got = module._validate_mcp_preflight_document(case["kind"], case["document"], module.REMOTE_WORKSPACE)
    assert got == case["want"], (case["name"], got, case["want"])
    with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as handle:
        json.dump(case["document"], handle)
        doc_path = handle.name
    try:
        cmd = module._mcp_preflight_check_command(case["kind"], doc_path, module.REMOTE_WORKSPACE)
        result = subprocess.run(cmd, shell=True, text=True, capture_output=True)
        assert (result.returncode == 0) == case["want"], (case["name"], result.returncode, result.stderr)
    finally:
        os.unlink(doc_path)
`
	command := exec.CommandContext(t.Context(), "uvx", "--from", "datacurve-pier=="+PierVersion, "python", "-c", script, path, casesPath) // #nosec G204 -- embedded test loads the checked-in adapter against its pinned runtime.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("MCP preflight rejected a generated launcher: %v\n%s", err, output)
	}
}

func TestCustomRunnerAdapterAndSimplifiedDispatchGateContracts(t *testing.T) {
	tmp := t.TempDir()
	adapterData, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	gateData, err := treatmentAssets.ReadFile("assets/al_dispatch_gate.py")
	if err != nil {
		t.Fatal(err)
	}
	adapterPath := filepath.Join(tmp, "pier_agent_layer.py")
	gatePath := filepath.Join(tmp, "al_dispatch_gate.py")
	if err := os.WriteFile(adapterPath, adapterData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gatePath, gateData, 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import asyncio, base64, gzip, importlib.util, io, json, os, re, shlex, subprocess, sys, tarfile, tempfile, time
from pathlib import Path

# 1. Simplified al_dispatch_gate exports policy, bypasses version dispatch, and preserves all args.
adapter_path, gate_path = sys.argv[1], sys.argv[2]
gate_spec = importlib.util.spec_from_file_location("al_dispatch_gate", gate_path)
gate_mod = importlib.util.module_from_spec(gate_spec)
gate_spec.loader.exec_module(gate_mod)
with tempfile.TemporaryDirectory() as td:
    constraints = Path(td) / "constraints.json"
    constraints.write_text(json.dumps({"targets": [{"agent": "codex", "model": "gpt-5.6-luna", "reasoning_effort": "low"}]}))
    gate_mod.CONSTRAINTS = constraints
    os.environ["AL_DEV_SOURCE_ROOT"] = "/should/be/cleared"
    captured = {}
    def fake_execv(path, argv):
        captured["path"] = path
        captured["argv"] = argv
        captured["env"] = os.environ.get("AL_BENCHMARK_DISPATCH_TARGETS")
        captured["bypass"] = os.environ.get("AL_DEV_BYPASS_VERSION_DISPATCH")
        captured["src_root"] = os.environ.get("AL_DEV_SOURCE_ROOT")
    gate_mod.os.execv = fake_execv
    sys.argv = ["al", "-q", "dispatch", "start", "--model", "locked", "--model", "other"]
    gate_mod.main()
    assert captured["path"] == gate_mod.REAL_AL
    assert captured["argv"] == [gate_mod.REAL_AL, "-q", "dispatch", "start", "--model", "locked", "--model", "other"]
    assert json.loads(captured["env"]) == [{"agent": "codex", "model": "gpt-5.6-luna", "reasoning_effort": "low"}]
    assert captured["bypass"] == "1" and captured["src_root"] is None

# 2. pier_agent_layer custom-runner install_spec reads pre-packed runner.tar.gz directly (zero re-packing, no secrets).
spec = importlib.util.spec_from_file_location("pier_agent_layer", adapter_path)
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
with tempfile.TemporaryDirectory() as td:
    bundle = Path(td) / "bundle"
    bundle.mkdir(parents=True)
    archive_buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=archive_buf, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as archive:
            d = tarfile.TarInfo(name="empty-dir")
            d.type = tarfile.DIRTYPE
            d.mode = 0o755
            archive.addfile(d)
            for name, payload, mode in (
                ("run", b"#!/bin/sh\necho ok\n", 0o755),
                ("setup", b"#!/bin/sh\necho setup\n", 0o755),
                ("bin/drive.sh", b"#!/bin/sh\necho helper\n", 0o755),
                ("note.txt", b"plain\n", 0o644),
                ("blob.bin", os.urandom((2 << 20) - 2048), 0o644),
            ):
                info = tarfile.TarInfo(name=name)
                info.size = len(payload)
                info.mode = mode
                archive.addfile(info, io.BytesIO(payload))
    (bundle / "runner.tar.gz").write_bytes(archive_buf.getvalue())
    (bundle / "dispatch-targets.json").write_text(json.dumps({
        "schema": "agent-layer-benchmark-dispatch-v2",
        "plan_reviewers": [{"agent": "grok", "model": "grok-4.5", "reasoning_effort": "low"}],
        "implementer": {"agent": "grok", "model": "grok-4.5", "reasoning_effort": "low"},
        "code_reviewer": {"agent": "grok", "model": "grok-4.5", "reasoning_effort": "low"},
    }))
    cred = Path(td) / "auth.json"
    cred.write_text('{"token":"secret"}')
    os.environ["CUSTOM_SECRET"] = "must-not-enter-dockerfile"
    agent = mod.AgentLayerGrok(
        logs_dir=Path(td) / "logs", model_name="grok-4.5", version=mod.AgentLayerGrok.PINNED_VERSION,
        treatment_bundle=str(bundle), treatment_mode="custom-runner",
        treatment_agent="grok", treatment_model="grok-4.5", treatment_reasoning_effort="low",
        credential_names="CUSTOM_SECRET", grok_credentials_path=str(cred),
    )
    install = agent.install_spec()
    assert len(install.steps) <= mod.RUNNER_MAX_INSTALL_CHUNKS + 3, len(install.steps)
    assert install.steps[-1].user == "root" and "/opt/agent-layer-benchmark-runner/setup" in install.steps[-1].run
    for step in install.steps:
        assert "must-not-enter-dockerfile" not in step.run and step.env is None
        assert len(step.run) < 65536 and ">>" not in step.run
    encoded, has_setup = agent._read_custom_runner_archive_b64()
    assert has_setup and base64.b64decode(encoded) == (bundle / "runner.tar.gz").read_bytes()
    # Dotfile .setup must NOT be misidentified as setup.
    dot_buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=dot_buf, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as archive:
            for name, payload in (("run", b"#!/bin/sh\nexit 0\n"), (".setup", b"not setup\n")):
                info = tarfile.TarInfo(name=name)
                info.size = len(payload)
                archive.addfile(info, io.BytesIO(payload))
    dot_path = Path(td) / "dot-runner.tar.gz"
    dot_path.write_bytes(dot_buf.getvalue())
    orig_archive = agent._runner_archive
    agent._runner_archive = dot_path
    _, dot_has_setup = agent._read_custom_runner_archive_b64()
    agent._runner_archive = orig_archive
    assert not dot_has_setup

    # 3. Direct file-redirected _custom_runner_command + os.killpg _terminate_runner_process_group:
    # returns promptly when a background sleep inherits stdout/stderr, truncates oversized logs,
    # refuses symlink log targets via O_NOFOLLOW, and kills a live process group via /bin/sh teardown.
    exec_root = Path(td) / "exec"
    exec_root.mkdir()
    bg_pid_file = exec_root / "bg.pid"
    pgid_file = exec_root / "runner.pgid"
    (exec_root / "run").write_text(
        f"#!/bin/sh\n"
        f"sleep 30 &\necho $! > {bg_pid_file}\n"
        f"python3 -c 'print(\"x\" * 500)'\n"
        f"echo errline >&2\n"
        f"exit 0\n"
    )
    os.chmod(exec_root / "run", 0o755)
    mod.REMOTE_RUNNER_DIR = str(exec_root)
    mod.REMOTE_WORKSPACE = str(exec_root)
    mod.REMOTE_RUNNER_PGID_FILE = str(pgid_file)
    mod.STREAM_BYTE_CAP = 64

    symlink_target = exec_root / "untouched.txt"
    symlink_target.write_text("KEEP")
    bad_err = exec_root / "bad.stderr"
    os.symlink(symlink_target, bad_err)
    bad_res = subprocess.run(
        agent._custom_runner_command(str(exec_root / "bad.stdout"), str(bad_err)),
        shell=True, executable="/bin/sh", text=True, capture_output=True, timeout=5,
    )
    assert bad_res.returncode != 0 and symlink_target.read_text() == "KEEP"

    out_file, err_file = exec_root / "runner.stdout", exec_root / "runner.stderr"
    started = time.monotonic()
    res = subprocess.run(
        agent._custom_runner_command(str(out_file), str(err_file)),
        shell=True, executable="/bin/sh", text=True, capture_output=True, timeout=5,
    )
    elapsed = time.monotonic() - started
    assert res.returncode == 0 and elapsed < 3.0, (res.returncode, elapsed, res.stderr)
    assert "[truncated: output exceeded byte limit]" in out_file.read_text()
    assert "errline" in err_file.read_text() and pgid_file.is_file()

    def _is_alive(pid: int) -> bool:
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return False
        stat_path = Path(f"/proc/{pid}/stat")
        if stat_path.is_file():
            data = stat_path.read_text(encoding="utf-8", errors="replace")
            rparen = data.rfind(")")
            if rparen != -1 and data[rparen + 2 :].split()[0] == "Z":
                return False
        return True

    bg_pid = int(bg_pid_file.read_text().strip())
    assert not _is_alive(bg_pid), f"same-group helper {bg_pid} survived wrapper finally"

    # Real _terminate_runner_process_group via /bin/sh kills a live process group and unlinks runner.pgid.
    async def run_shell(environment, command, **kwargs):
        env = {**os.environ, **(kwargs.get("env") or {})}
        completed = subprocess.run(command, shell=True, executable="/bin/sh", env=env, text=True, capture_output=True)
        if completed.returncode != 0:
            raise RuntimeError(completed.stderr.strip() or completed.stdout.strip())
    agent.exec_as_agent = run_shell
    sleeper = subprocess.Popen(["sleep", "30"], start_new_session=True)
    pgid_file.write_text(f"{sleeper.pid}\n", encoding="utf-8")
    asyncio.run(agent._terminate_runner_process_group(object()))
    sleeper.wait(timeout=5)
    assert not _is_alive(sleeper.pid) and not pgid_file.exists()

    # 4. Real _collect_evidence cancels non-terminal dispatches (starting, pending, running) and skips completed.
    runs_dir = exec_root / "runs"
    mod.REMOTE_RUN_DIRS = str(runs_dir)
    fake_bin = exec_root / "fakebin"
    fake_bin.mkdir()
    cancelled_log = exec_root / "cancelled.txt"
    fake_al = fake_bin / "al"
    fake_al.write_text(f"#!/bin/sh\nif [ \"$1\" = dispatch ] && [ \"$2\" = cancel ]; then echo \"$3\" >> {cancelled_log}; fi\n")
    os.chmod(fake_al, 0o755)
    for rid, state in (("r-start", "starting"), ("r-pend", "pending"), ("r-run", "running"), ("r-done", "completed")):
        (runs_dir / rid).mkdir(parents=True, exist_ok=True)
        (runs_dir / rid / "dispatch.json").write_text(json.dumps({"id": rid, "state": state}))
    orig_path = os.environ.get("PATH", "")
    os.environ["PATH"] = f"{fake_bin}:{orig_path}"
    try:
        cancel_calls = []
        async def only_cancel_exec(environment, command, **kwargs):
            if not cancel_calls:
                cancel_calls.append(command)
                await run_shell(environment, command, **kwargs)
        agent.exec_as_agent = only_cancel_exec
        agent._workspace_submission = lambda env, op: asyncio.sleep(0)
        asyncio.run(agent._collect_evidence(object()))
    finally:
        os.environ["PATH"] = orig_path
    cancelled = set(cancelled_log.read_text().splitlines())
    assert cancelled == {"r-start", "r-pend", "r-run"}, cancelled

    # 5. _verify_custom_runner_dispatches postcondition.
    agent.exec_as_agent = run_shell
    verify_dir = exec_root / "verify-runs"
    mod.REMOTE_RUN_DIRS = str(verify_dir)
    for state, expect_ok in ((None, False), ("running", False), ("completed", True)):
        if state is not None:
            (verify_dir / "r1").mkdir(parents=True, exist_ok=True)
            (verify_dir / "r1" / "dispatch.json").write_text(json.dumps({"id": "r1", "state": state}))
        ok = True
        try:
            asyncio.run(agent._verify_custom_runner_dispatches(object()))
        except RuntimeError:
            ok = False
        assert ok == expect_ok, (state, ok)

    # 6. Lifecycle & preflight (works with default_user=None, passes env via exec_as_agent, never exec_as_root).
    events = []
    class FakeEnv:
        default_user = None
        async def upload_file(self, src, dst):
            events.append(("upload", dst))
    async def run_case(preflight, fail_postcond=False, fail_teardown=False):
        events.clear()
        agent._preflight_only = preflight
        agent._provider_completed = False
        kill_attempts = 0
        async def fake_prepare(instr, env):
            events.append(("prepare", instr))
            return instr
        async def fake_exec_agent(environment, command, **kwargs):
            nonlocal kill_attempts
            env = kwargs.get("env") or {}
            if "AL_BENCHMARK_TASK_FILE" in env:
                events.append(("run_runner", env["AL_BENCHMARK_AGENT"], env["AL_BENCHMARK_MODEL"], env["AL_BENCHMARK_REASONING_EFFORT"]))
            elif "python3 -I -c" in command:
                kill_attempts += 1
                events.append(("kill_pgid", kill_attempts))
                if fail_teardown and kill_attempts == 1:
                    raise RuntimeError("teardown failed")
            elif "models >" in command:
                events.append(("model_discovery",))
            elif "rm -f" in command and "auth.json" in command:
                events.append(("cleanup_cred",))
        async def fake_exec_root(environment, command, **kwargs):
            raise AssertionError(f"custom runner must not invoke exec_as_root: {command}")
        async def fake_stream_preflight(environment, provider):
            events.append(("stream_preflight", provider))
        async def fake_verify(env):
            events.append(("verify_dispatches",))
            if fail_postcond:
                raise RuntimeError("no completed dispatch")
        async def fake_finish(env):
            events.append(("finish_run", agent._provider_completed))
        agent._prepare = fake_prepare
        agent.exec_as_agent = fake_exec_agent
        agent.exec_as_root = fake_exec_root
        agent._preflight_retained_stream_validator = fake_stream_preflight
        agent._verify_custom_runner_dispatches = fake_verify
        agent._finish_run = fake_finish
        await agent.run("verbatim task", FakeEnv(), None)
    asyncio.run(run_case(True))
    assert ("model_discovery",) in events and ("stream_preflight", "grok") in events and not any(e[0] == "run_runner" for e in events), events
    postcond_err = None
    try:
        asyncio.run(run_case(False, fail_postcond=True))
    except RuntimeError as exc:
        postcond_err = exc
    assert postcond_err is not None and "no completed dispatch" in str(postcond_err) and ("verify_dispatches",) in events, (postcond_err, events)
    assert ("finish_run", False) in events and events.index(("kill_pgid", 1)) < events.index(("finish_run", False)), events
    teardown_err = None
    try:
        asyncio.run(run_case(False, fail_teardown=True))
    except RuntimeError as exc:
        teardown_err = exc
    assert teardown_err is not None and "teardown failed" in str(teardown_err), teardown_err
    assert ("kill_pgid", 1) in events and ("kill_pgid", 2) in events and ("finish_run", False) in events and ("verify_dispatches",) not in events, events
    asyncio.run(run_case(False, fail_postcond=False))
    assert ("run_runner", "grok", "grok-4.5", "low") in events and ("finish_run", True) in events, events
    assert events.index(("run_runner", "grok", "grok-4.5", "low")) < events.index(("kill_pgid", 1)) < events.index(("verify_dispatches",)) < events.index(("cleanup_cred",)) < events.index(("finish_run", True)), events
`
	command := exec.CommandContext(t.Context(), "uvx", "--from", "datacurve-pier=="+PierVersion, "python", "-c", script, adapterPath, gatePath) // #nosec G204 -- pinned Pier tests checked-in adapter & gate.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("custom-runner adapter/gate contract failed: %v\n%s", err, output)
	}
}

func TestSWERebenchCleanStartingBaseline(t *testing.T) {
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// Use test-owned storage for the adapter's container scratch files.
	source := strings.ReplaceAll(string(adapter), "/tmp/agent-layer-", filepath.Join(dir, "agent-layer-"))
	if err := os.WriteFile(filepath.Join(dir, "pier_agent_layer.py"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import asyncio
import json
import os
import shutil
import subprocess
import sys
from pathlib import Path

sys.path.insert(0, sys.argv[1])
import pier_agent_layer as adapter

root = Path(sys.argv[1])
paths = ("AGENTS.md", "AGENTS.override.md", "CLAUDE.md", "GEMINI.md", ".github/copilot-instructions.md")
task = "Issue: preserve the raw task text.\n\nUnicode and shell syntax: café & $foo\n"
expected = (
    "Implement the requested fix directly in this repository and verify it with appropriate tests. "
    "You are running in a non-interactive environment: work autonomously without asking for "
    "user confirmation, input, or acknowledgment of informational disclaimers.\n\n" + task
)
bundle = root / "bundle"
(bundle / ".agent-layer").mkdir(parents=True)
(bundle / "AGENTS.md").write_text("Agent Layer instructions")
(bundle / "workflow-prompt.md").write_text("Workflow:\n\n{{task}}\n")
(bundle / "runner.tar.gz").touch()
target = {"agent": "claude", "model": "fixture", "reasoning_effort": "low"}
(bundle / "dispatch-targets.json").write_text(json.dumps({
    "schema": "agent-layer-benchmark-dispatch-v2",
    "plan_reviewers": [target], "implementer": target, "code_reviewer": target,
}))

async def exercise(mode):
    trial = root / mode
    repo = trial / "workspace"
    (repo / ".github").mkdir(parents=True)
    adapter.REMOTE_ORIGINAL = str(trial / "original")
    adapter.EnvironmentPaths.agent_dir = trial / "agent"
    adapter.EnvironmentPaths.artifacts_dir = trial / "artifacts"

    def git(*args):
        return subprocess.check_output(["git", "-c", "commit.gpgSign=false", "-C", str(repo), *args])

    git("init", "-q", "-b", "base")
    for path in paths:
        if path == "GEMINI.md":
            (repo / path).symlink_to("missing-target")
        elif path != "CLAUDE.md" or mode != "instructions-only":
            (repo / path).write_bytes(f"upstream instructions in {path}\r\n".encode())
    (repo / "AGENTS.md").chmod(0o755)
    git("add", ".")
    git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")
    base = git("rev-parse", "HEAD").strip().decode()

    def read_original(path):
        file = repo / path
        if file.is_symlink():
            return file.readlink()
        if file.exists():
            return (file.read_bytes(), file.stat().st_mode)
        return None

    originals = [read_original(path) for path in paths]
    agent = adapter.AgentLayerClaudeCode(
        logs_dir=trial / "agent", model_name="fixture", treatment_agent="claude",
        treatment_model="fixture", treatment_reasoning_effort="low", treatment_mode=mode,
        treatment_bundle=str(bundle) if mode != "bare" else "", export_model_patch=True,
    )
    agent._resolved_workspace = str(repo)
    agent._resolved_python3 = agent._resolved_root_python3 = sys.executable
    adapter.REMOTE_BUNDLE = str(trial / "staged-bundle")

    class Environment:
        async def upload_dir(self, source, destination):
            assert all(not os.path.lexists(repo / path) for path in paths), mode
            shutil.copytree(source, destination)

        async def upload_file(self, source, destination):
            shutil.copyfile(source, destination)

    async def provider_run(self, prompt, environment, context):
        if mode == "instructions-and-skills":
            assert prompt == "Workflow:\n\n" + expected + "\n", prompt
            assert Path(adapter.REMOTE_SPEC_FILE).read_bytes() == expected.encode()
        else:
            assert prompt == expected, prompt
        if mode != "bare":
            assert (repo / "AGENTS.md").read_text() == "Agent Layer instructions"
        paths_without_projection = paths if mode == "bare" else paths[1:]
        assert all(not os.path.lexists(repo / path) for path in paths_without_projection), mode
        (repo / "AGENTS.override.md").write_text("agent attempted to change instructions")
        if mode == "instructions-only":
            (repo / "CLAUDE.md").write_text("agent created a missing instruction file")
        (repo / "solution.txt").write_text("fix\n")
        git("add", "-A")
        git("commit", "-qm", "solution")

    async def exec_agent(environment, command, env=None):
        if env and "AL_BENCHMARK_TASK_FILE" in env:
            assert env["AL_BENCHMARK_TASK_FILE"] == adapter.REMOTE_RUNNER_TASK_FILE
            prompt = Path(env["AL_BENCHMARK_TASK_FILE"]).read_text()
            await provider_run(agent, prompt, environment, None)
        elif "/usr/local/bin/al" not in command:
            subprocess.run(command, shell=True, cwd=repo, check=True, capture_output=True)

    async def exec_root(environment, command):
        if command.startswith("printf"):
            subprocess.run(command, shell=True, cwd=repo, check=True, capture_output=True)

    async def no_op(*args):
        pass

    async def credentials(environment):
        return {}

    submit = agent._workspace_submission
    async def workspace_submission(environment, operation):
        if operation.startswith("digest("):
            assert [read_original(path) for path in paths] == originals, mode
        await submit(environment, operation)

    adapter.ClaudeCode.run = provider_run
    agent.exec_as_agent = exec_agent
    agent.exec_as_root = exec_root
    agent._preflight_provider_mcp = agent._preflight_mcp_transports = no_op
    agent._stage_provider_credentials = credentials
    agent._verify_custom_runner_dispatches = no_op
    agent._workspace_submission = workspace_submission
    await agent.run(task, Environment(), None)

    patch = (adapter.EnvironmentPaths.artifacts_dir / "model.patch").read_bytes()
    assert patch == git("diff", "--binary", base, "HEAD", "--", "solution.txt"), patch
    assert b"+fix\n" in patch, patch

for mode in ("bare", "instructions-only", "instructions-and-skills", "custom-runner"):
    asyncio.run(exercise(mode))
`
	command := exec.CommandContext(t.Context(), "uvx", "--from", "datacurve-pier=="+PierVersion, "python", "-c", script, dir) // #nosec G204 -- tests the pinned adapter with a temporary Git workspace.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("SWE-rebench starting baseline contract failed: %v\n%s", err, output)
	}
}

func TestSWERebenchDynamicWorkspaceEgressLockdownAndPatchExportContract(t *testing.T) {
	dir := t.TempDir()
	data, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pier_agent_layer.py"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pier_task_environment.py"), pierTaskEnvironment, 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import asyncio, hashlib, json, os, subprocess, sys, tempfile
from pathlib import Path
from pier.models.task.config import EnvironmentConfig, NetworkMode
from pier.models.trial.paths import TrialPaths

sys.path.insert(0, sys.argv[1])
import pier_agent_layer as adapter
import pier_task_environment as env_mod

with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    # 1. Dynamic workspace resolution & consistent NVM_DIR Codex install_spec.
    repo = root / "gentle-ai"
    repo.mkdir()
    def git(*args, cwd=repo):
        return subprocess.run(["git", *args], cwd=cwd, check=True, text=True, capture_output=True)
    git("init", "-b", "main")
    git("config", "user.email", "test@example.com")
    git("config", "user.name", "Test")
    git("config", "commit.gpgSign", "false")
    (repo / "hello.txt").write_text("base\n")
    git("add", "hello.txt")
    git("commit", "-m", "init")

    async def exec_in_repo(command, cwd=None, env=None, timeout_sec=None, user=None):
        run = subprocess.run(command, shell=True, cwd=str(repo), text=True, capture_output=True)
        return type("R", (), {"return_code": run.returncode, "stdout": run.stdout, "stderr": run.stderr})()

    fake_env = type("E", (), {
        "default_user": None,
        "agent_process_env": staticmethod(lambda env=None: env or {}),
        "exec": staticmethod(exec_in_repo),
    })()
    swe_agent = adapter.AgentLayerCodex(
        logs_dir=root / "logs-auto", model_name="openai/gpt-5.6-sol",
        version="` + ExplicitCodexClientVersion + `",
        treatment_agent="codex", treatment_model="gpt-5.6-sol",
        treatment_reasoning_effort="medium", treatment_mode="bare",
        remote_workspace="auto", export_model_patch=True,
    )
    assert asyncio.run(swe_agent._resolve_workspace(fake_env)) == str(repo.resolve())
    assert adapter.REMOTE_WORKSPACE == str(repo.resolve())

    spec = swe_agent.install_spec()
    nvm_step = next(s for s in spec.steps if "nvm/v0.40.2/install.sh" in s.run)
    assert nvm_step.run.index('export NVM_DIR="$HOME/.nvm"') < nvm_step.run.index("nvm/v0.40.2/install.sh"), nvm_step.run
    symlink_step = next(s for s in spec.steps if "for bin in node codex" in s.run)
    assert "nvm.sh" in symlink_step.run, symlink_step.run

    # Default DeepSWE Codex adapter keeps upstream install_spec unpatched (does not overwrite container node).
    from pier.agents.installed.codex import Codex
    deepswe_agent = adapter.AgentLayerCodex(
        logs_dir=root / "logs-deepswe", model_name="openai/gpt-5.6-sol",
        version="` + ExplicitCodexClientVersion + `",
        treatment_agent="codex", treatment_model="gpt-5.6-sol",
        treatment_reasoning_effort="medium", treatment_mode="bare",
    )
    deep_spec = deepswe_agent.install_spec()
    assert deep_spec == Codex.install_spec(deepswe_agent), deep_spec
    deep_symlink_step = next(s for s in deep_spec.steps if "for bin in node codex" in s.run)
    assert "nvm_candidate" not in deep_symlink_step.run, deep_symlink_step.run

    # Workspace validation rejects unsafe characters and traversal segments.
    for bad_ws in ("/app/foo bar", "/app/$(id)", "/app/../etc", "relative/path", "///"):
        try:
            adapter._validate_resolved_workspace(bad_ws)
            raise AssertionError(f"expected invalid workspace to fail: {bad_ws!r}")
        except RuntimeError:
            pass

    # 2. digest() + _MODEL_PATCH_EXPORT_SCRIPT ignore hostile git diff config, clear agent-dropped artifacts, and write ONLY verified model.patch.
    sub = adapter.WorkspaceSubmission(str(repo), [".agent-layer"])
    sub.snapshot_path = root / "workspace.json"
    sub.snapshot()
    wt = repo / ".agent-layer" / "worktrees" / "fix-1"
    git("worktree", "add", "-b", "fix-1", str(wt), "HEAD")
    (wt / "hello.txt").write_text("fixed\n")
    git("add", "hello.txt", cwd=wt)
    git("commit", "-m", "fix", cwd=wt)
    git("config", "diff.noprefix", "true")
    git("config", "color.diff", "always")
    sub.collect()
    digest_file = root / "submission.sha256"
    staged_patch = root / "agent-layer-model.patch"
    sub.digest(str(digest_file), require_changes=True, patch_destination=str(staged_patch))
    artifacts_dir = root / "artifacts"
    artifacts_dir.mkdir()
    (artifacts_dir / "hostile.txt").write_text("agent-poison")
    subprocess.run(
        [sys.executable, "-c", adapter._MODEL_PATCH_EXPORT_SCRIPT, str(staged_patch), str(artifacts_dir), str(digest_file)],
        check=True, text=True, capture_output=True,
    )
    assert [p.name for p in artifacts_dir.iterdir()] == ["model.patch"]
    assert not staged_patch.exists()
    patch_bytes = (artifacts_dir / "model.patch").read_bytes()
    assert hashlib.sha256(patch_bytes).hexdigest() == digest_file.read_text().strip()
    assert b"\x1b[" not in patch_bytes and b"a/hello.txt" in patch_bytes and b"+fixed" in patch_bytes and b"-base" in patch_bytes

    # 3. AgentLayerPatchReplay(patch_only=True) clears artifacts, uploads model.patch, and verifies SHA-256.
    replay_uploaded = []
    replay_cmds = []
    async def replay_exec(command, **kwargs):
        replay_cmds.append((command, kwargs))
        return type("R", (), {"return_code": 0, "stdout": "", "stderr": ""})()
    async def replay_upload(src, dst):
        replay_uploaded.append((Path(src).name, dst, Path(src).read_bytes()))
    replay_env = type("RE", (), {"exec": staticmethod(replay_exec), "upload_file": staticmethod(replay_upload)})()
    replay_agent = adapter.AgentLayerPatchReplay(
        logs_dir=root / "logs-replay", model_name="openai/gpt-5.6-sol",
        replay_patch=str(artifacts_dir / "model.patch"), patch_only=True,
    )
    asyncio.run(replay_agent.run("", replay_env, None))
    assert replay_uploaded == [("model.patch", "/logs/artifacts/model.patch", patch_bytes)], replay_uploaded
    assert len(replay_cmds) == 2 and replay_cmds[0][1].get("user") == "root" and replay_cmds[1][1].get("user") == "root"

    # 4. Unconditional Python3 JSON preflight validators work without jq on PATH.
    codex_mcp = {
        "enabled": True,
        "transport": {
            "type": "stdio",
            "command": "/bin/sh",
            "args": ["-c", "exec al dispatch mcp-server", "agent-layer-mcp", str(repo)],
            "env_vars": ["CODEX_HOME", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"],
        },
    }
    assert adapter._validate_mcp_preflight_document("codex", codex_mcp, str(repo))
    assert not adapter._validate_mcp_preflight_document("codex", codex_mcp, "/app")
    disp_file = root / "dispatch-options.json"
    disp_file.write_text(json.dumps({"agents": [{"agent": "codex", "available": True}]}))
    no_jq_bin = root / "no-jq-bin"
    no_jq_bin.mkdir()
    for tool in ("base64", "python3"):
        resolved = subprocess.run(["which", tool], check=True, text=True, capture_output=True).stdout.strip()
        os.symlink(resolved, no_jq_bin / tool)
    no_jq_env = {**os.environ, "PATH": str(no_jq_bin)}
    assert subprocess.run(adapter._dispatch_options_check_command("codex", str(disp_file)), shell=True, env=no_jq_env).returncode == 0
    assert subprocess.run(adapter._dispatch_options_check_command("claude", str(disp_file)), shell=True, env=no_jq_env).returncode != 0

    # 5. CertifiedDockerEnvironment isolates /logs/verifier from agent container and runs separate prebuilt verifier.
    readiness = root / "readiness.sh"
    readiness.write_text("#!/bin/bash\nexit 0\n")
    task_root = root / "task"
    (task_root / "environment").mkdir(parents=True)
    (task_root / "tests").mkdir(parents=True)
    (task_root / "environment" / "Dockerfile").write_text("FROM scratch\n")
    pinned = "docker.io/swerebenchv2/example:latest@sha256:" + "a" * 64

    agent_env = env_mod.CertifiedDockerEnvironment(
        environment_dir=task_root / "environment",
        environment_name="swe-rebench-test",
        session_id="sess-agent",
        trial_paths=TrialPaths(trial_dir=root / "trial"),
        task_env_config=EnvironmentConfig(allow_internet=True, network_mode=NetworkMode.PUBLIC),
        readiness_script=str(readiness),
        pinned_image=pinned,
        verifier_source_root=str(task_root / "tests"),
        task_id="Org__Repo-10",
        enforce_egress_lockdown=True,
        isolate_agent_verifier_dir=True,
    )
    assert agent_env._is_agent_environment is True
    assert agent_env.task_env_config.allow_internet is False
    assert agent_env.task_env_config.network_mode == NetworkMode.NO_NETWORK
    assert all(m.get("target") != "/logs/verifier" for m in agent_env._mounts_json), agent_env._mounts_json

    false_kw_env = env_mod.CertifiedDockerEnvironment(
        environment_dir=task_root / "environment",
        environment_name="swe-rebench-false-kwargs",
        session_id="sess-false",
        trial_paths=TrialPaths(trial_dir=root / "trial"),
        task_env_config=EnvironmentConfig(allow_internet=True, network_mode=NetworkMode.PUBLIC),
        readiness_script=str(readiness),
        pinned_image=pinned,
        verifier_source_root=str(task_root / "tests"),
        task_id="Org__Repo-10",
        enforce_egress_lockdown="false",
        isolate_agent_verifier_dir="false",
    )
    assert false_kw_env._isolate_agent_verifier_dir is False
    assert false_kw_env.task_env_config.allow_internet is True
    assert false_kw_env.task_env_config.network_mode == NetworkMode.PUBLIC

    verifier_env = env_mod.CertifiedDockerEnvironment(
        environment_dir=task_root / "tests",
        environment_name="swe-rebench-test",
        session_id="sess-verifier",
        trial_paths=TrialPaths(trial_dir=root / "trial"),
        task_env_config=EnvironmentConfig(allow_internet=True, network_mode=NetworkMode.PUBLIC),
        readiness_script=str(readiness),
        pinned_image=pinned,
        verifier_source_root=str(task_root / "tests"),
        task_id="Org__Repo-10",
        enforce_egress_lockdown=True,
        isolate_agent_verifier_dir=True,
        mounts_json=[{"type": "bind", "source": str(root / "trial" / "verifier"), "target": "/logs/verifier"}],
    )
    assert verifier_env._is_agent_environment is False
    assert verifier_env.task_env_config.docker_image == pinned
    assert verifier_env.task_env_config.allow_internet is False
    assert verifier_env.task_env_config.network_mode == NetworkMode.NO_NETWORK

    # 5. Separate verifier upload_dir transfers ONLY verified non-symlink model.patch (never manifest.json or extra files).
    trial_artifacts = root / "trial" / "artifacts"
    trial_agent = root / "trial" / "agent"
    trial_artifacts.mkdir(parents=True, exist_ok=True)
    trial_agent.mkdir(parents=True, exist_ok=True)
    (trial_artifacts / "model.patch").write_bytes(patch_bytes)
    (trial_artifacts / "manifest.json").write_text('{"entries":[]}')
    (trial_artifacts / "extra.txt").write_text("must-not-cross")
    (trial_agent / "submission.sha256").write_text(hashlib.sha256(patch_bytes).hexdigest() + "\n")
    uploaded = []
    exec_calls = []
    async def fake_exec(command, **kwargs):
        exec_calls.append((command, kwargs))
        return type("R", (), {"return_code": 0, "stdout": "", "stderr": ""})()
    async def fake_upload_file(src, dst):
        uploaded.append((Path(src).name, dst))
    verifier_env.exec = fake_exec
    verifier_env.upload_file = fake_upload_file
    asyncio.run(verifier_env.upload_dir(trial_artifacts, "/logs/artifacts"))
    assert uploaded == [("model.patch", "/logs/artifacts/model.patch")], uploaded
    assert any("find /logs/artifacts" in cmd for cmd, _ in exec_calls), exec_calls

    # Digest mismatch and symlinked model.patch fail closed without calling upload_file.
    before_mismatch = len(uploaded)
    (trial_agent / "submission.sha256").write_text("0" * 64 + "\n")
    try:
        asyncio.run(verifier_env.upload_dir(trial_artifacts, "/logs/artifacts"))
        raise AssertionError("expected submission.sha256 mismatch to fail")
    except RuntimeError as exc:
        assert "does not match submission.sha256" in str(exc), exc
    assert len(uploaded) == before_mismatch, uploaded
    before_symlink = len(uploaded)
    (trial_agent / "submission.sha256").unlink()
    (trial_artifacts / "model.patch").unlink()
    (trial_artifacts / "model.patch").symlink_to(trial_artifacts / "extra.txt")
    try:
        asyncio.run(verifier_env.upload_dir(trial_artifacts, "/logs/artifacts"))
        raise AssertionError("expected symlinked model.patch to fail")
    except RuntimeError as exc:
        assert "non-symlink model.patch" in str(exc), exc
    assert len(uploaded) == before_symlink, uploaded

    # Failed directory clear raises immediately instead of proceeding to upload.
    (trial_artifacts / "model.patch").unlink()
    (trial_artifacts / "model.patch").write_bytes(patch_bytes)
    async def failing_exec(command, **kwargs):
        return type("R", (), {"return_code": 1, "stdout": "", "stderr": "read-only fs"})()
    verifier_env.exec = failing_exec
    before_clear_fail = len(uploaded)
    try:
        asyncio.run(verifier_env.upload_dir(trial_artifacts, "/logs/artifacts"))
        raise AssertionError("expected failed artifacts dir clear to raise")
    except RuntimeError as exc:
        assert "read-only fs" in str(exc), exc
    assert len(uploaded) == before_clear_fail, uploaded
`
	command := exec.CommandContext(t.Context(), "uvx", "--from", "datacurve-pier=="+PierVersion, "python", "-c", script, dir) // #nosec G204 -- pinned Pier tests SWE-rebench adapter contracts.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("SWE-rebench Pier contract failed: %v\n%s", err, output)
	}
}

func TestSWERebenchPrivateUVPythonAndGitignoredPreflightContract(t *testing.T) {
	dir := t.TempDir()
	adapterData, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		t.Fatal(err)
	}
	gateData, err := treatmentAssets.ReadFile("assets/al_dispatch_gate.py")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pier_agent_layer.py"), adapterData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "al_dispatch_gate.py"), gateData, 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
import asyncio, base64, hashlib, json, os, re, shlex, shutil, subprocess, sys, tempfile
from pathlib import Path
from pier.models.trial.paths import EnvironmentPaths

sys.path.insert(0, sys.argv[1])
import pier_agent_layer as adapter

real_python3 = shutil.which("python3")
assert real_python3, "host python3 is required"

with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    # Build two distinct restricted PATHs with NO python3 anywhere, only standard
    # POSIX/coreutils tools, git, and separate agent vs root uv stubs returning
    # distinct standalone Python 3 paths so tests verify privileged root export
    # never reuses the agent-discovered interpreter.
    py_log = root / "python-invocations.log"
    agent_py_dir = root / "agent-home" / ".local" / "share" / "uv" / "python" / "cpython-3.13.5+20250612-linux-x86_64-gnu" / "bin"
    agent_py_dir.mkdir(parents=True)
    agent_py = agent_py_dir / "python3.13"
    agent_py.write_text(
        f"#!/bin/sh\nprintf 'agent\\n' >> {shlex.quote(str(py_log))}\nexec {shlex.quote(real_python3)} \"$@\"\n",
        encoding="utf-8",
    )
    os.chmod(agent_py, 0o755)

    if os.geteuid() == 0:
        root_py = Path(os.path.realpath(real_python3))
    else:
        root_py_dir = root / "root-uv" / "cpython-3.13.5+20250612-linux-x86_64-gnu" / "bin"
        root_py_dir.mkdir(parents=True)
        root_py = root_py_dir / "python3.13"
        root_py.write_text(
            f"#!/bin/sh\nprintf 'root|%s\\n' \"$1\" >> {shlex.quote(str(py_log))}\nexec {shlex.quote(real_python3)} \"$@\"\n",
            encoding="utf-8",
        )
        os.chmod(root_py, 0o755)
    assert agent_py != root_py

    tools = ("sh", "bash", "base64", "git", "mkdir", "cp", "rm", "chmod", "find", "awk", "cat", "dirname", "basename", "mktemp", "mkfifo", "printf", "tr", "sleep", "readlink", "stat", "id")
    def build_no_py_bin(bin_dir, target_py):
        bin_dir.mkdir(parents=True, exist_ok=True)
        for tool in tools:
            resolved = shutil.which(tool)
            if resolved:
                os.symlink(resolved, bin_dir / tool)
        uv_stub = bin_dir / "uv"
        uv_stub.write_text(
            f"#!/bin/sh\n"
            f"if [ \"$PWD\" = \"/\" ] && [ \"$*\" = \"--no-cache python find --no-config --no-project --no-python-downloads 3\" ]; then\n"
            f"  printf '%s\\n' {shlex.quote(str(target_py))}\n"
            f"  exit 0\n"
            f"fi\n"
            f"exit 1\n",
            encoding="utf-8",
        )
        os.chmod(uv_stub, 0o755)
        return bin_dir

    agent_no_py_bin = build_no_py_bin(root / "agent-no-python3-bin", agent_py)
    if os.geteuid() == 0:
        import atexit
        trusted_parent = None
        for candidate in ("/root", "/var/root", "/run", "/opt", "/"):
            p = Path(candidate)
            if p.is_dir():
                st = p.stat()
                if st.st_uid == 0 and (st.st_mode & 0o022) == 0 and os.access(p, os.W_OK):
                    trusted_parent = p
                    break
        assert trusted_parent is not None, "no trusted root-owned directory available for root uv fixture"
        trusted_root_bin_parent = Path(tempfile.mkdtemp(prefix="al-root-bin-", dir=str(trusted_parent)))
        os.chmod(trusted_root_bin_parent, 0o755)
        atexit.register(lambda d=trusted_root_bin_parent: shutil.rmtree(d, ignore_errors=True))
        root_no_py_bin = build_no_py_bin(trusted_root_bin_parent / "root-no-python3-bin", root_py)
    else:
        root_no_py_bin = build_no_py_bin(root / "root-no-python3-bin", root_py)
    poison_dir = root / "poison"
    poison_dir.mkdir()
    (poison_dir / "json.py").write_text("raise RuntimeError('poisoned PYTHONPATH')\n")
    agent_no_py_env = {**os.environ, "PATH": str(agent_no_py_bin), "HOME": str(root / "agent-home")}
    root_no_py_env = {**os.environ, "PATH": str(root_no_py_bin), "HOME": str(root), "PYTHONPATH": str(poison_dir)}

    # 1. Validation accepts standalone '+' paths and rejects shell injection or traversal.
    assert adapter._validate_resolved_python3(str(agent_py)) == str(agent_py)
    for bad_py in ("", "python3", "/usr/bin/python3;id", "/usr/bin/py thon3", "/opt/../usr/bin/python3", "///"):
        try:
            adapter._validate_resolved_python3(bad_py)
            raise AssertionError(f"expected invalid python3 path to fail: {bad_py!r}")
        except RuntimeError:
            pass

    # 2. Full SWE-rebench preflight flow (_snapshot_workspace + _collect_evidence)
    # on a repo ignoring *.txt (like microsoft/typescript-go) with NO python3 on PATH,
    # verifying distinct agent vs root Python 3 paths and isolated root export.
    repo = root / "typescript-go"
    repo.mkdir()
    def git(*args, cwd=repo):
        return subprocess.run(["git", *args], cwd=cwd, check=True, text=True, capture_output=True)
    git("init", "-b", "main")
    git("config", "user.email", "test@example.invalid")
    git("config", "user.name", "Test")
    git("config", "commit.gpgSign", "false")
    (repo / ".gitignore").write_text("*.txt\n")
    (repo / ".python-version").write_text("3.9\n")
    (repo / "main.go").write_text("package main\n")
    git("add", ".gitignore", ".python-version", "main.go")
    git("commit", "-m", "init")

    agent_dir = root / "logs-agent"
    artifacts_dir = root / "logs-artifacts"
    agent_dir.mkdir()
    artifacts_dir.mkdir()
    preflight_wt = root / "preflight-worktree"
    staged_patch = root / "staged-model.patch"

    agent_executed = []
    root_executed = []
    tmp_rewrites = (
        ("/tmp/agent-layer-original", str(root / "original")),
        ("/tmp/agent-layer-preflight-worktree", str(preflight_wt)),
        ("/tmp/agent-layer-model.patch", str(staged_patch)),
        ("/tmp/agent-layer-workspace.json", str(root / "workspace.json")),
    )
    def rewrite_paths(text):
        for old, new in tmp_rewrites:
            text = text.replace(old, new)
        return text
    def rewrite_b64_match(match):
        decoded = base64.b64decode(match.group(1)).decode("utf-8")
        encoded = base64.b64encode(rewrite_paths(decoded).encode("utf-8")).decode("ascii")
        return f"printf '%s' '{encoded}'"
    async def exec_with_env(base_env, log_list, command, cwd=None, env=None, timeout_sec=None, user=None):
        rewritten = re.sub(r"printf '%s' '([A-Za-z0-9+/=]+)'", rewrite_b64_match, rewrite_paths(command))
        log_list.append(rewritten)
        run_env = {**base_env, **(env or {})}
        run = subprocess.run(rewritten, shell=True, executable="/bin/sh", cwd=str(repo), env=run_env, text=True, capture_output=True)
        return type("R", (), {"return_code": run.returncode, "stdout": run.stdout, "stderr": run.stderr})()

    fake_env = type("E", (), {
        "default_user": "agent",
        "agent_process_env": staticmethod(lambda env=None: env or {}),
        "exec": staticmethod(lambda command, **kwargs: exec_with_env(agent_no_py_env, agent_executed, command, **kwargs)),
    })()

    orig_agent_dir, orig_artifacts_dir = EnvironmentPaths.agent_dir, EnvironmentPaths.artifacts_dir
    EnvironmentPaths.agent_dir = agent_dir
    EnvironmentPaths.artifacts_dir = artifacts_dir
    try:
        swe_agent = adapter.AgentLayerCodex(
            logs_dir=root / "logs", model_name="openai/gpt-5.6-sol",
            version="` + ExplicitCodexClientVersion + `",
            treatment_agent="codex", treatment_model="gpt-5.6-sol",
            treatment_reasoning_effort="medium", treatment_mode="bare",
            preflight_only=True, remote_workspace="auto", export_model_patch=True,
        )
        async def exec_agent_checked(environment, command, **kwargs):
            res = await exec_with_env(agent_no_py_env, agent_executed, command, env=kwargs.get("env"))
            if res.return_code != 0:
                raise RuntimeError(f"agent command failed ({res.return_code}): {res.stderr or res.stdout}")
            return res
        async def exec_root_checked(environment, command, **kwargs):
            res = await exec_with_env(root_no_py_env, root_executed, command, env=kwargs.get("env"))
            if res.return_code != 0:
                raise RuntimeError(f"root command failed ({res.return_code}): {res.stderr or res.stdout}")
            return res
        swe_agent.exec_as_agent = exec_agent_checked
        swe_agent.exec_as_root = exec_root_checked

        asyncio.run(swe_agent._snapshot_workspace(fake_env))
        assert swe_agent._resolved_python3 == str(agent_py), swe_agent._resolved_python3
        assert swe_agent._resolved_root_python3 == str(root_py), swe_agent._resolved_root_python3
        assert swe_agent._resolved_python3 != swe_agent._resolved_root_python3
        # Cached: second calls must not re-run either probe.
        before_agent, before_root = len(agent_executed), len(root_executed)
        assert asyncio.run(swe_agent._resolve_python3(fake_env)) == str(agent_py)
        assert asyncio.run(swe_agent._resolve_python3(fake_env, root=True)) == str(root_py)
        assert len(agent_executed) == before_agent and len(root_executed) == before_root

        asyncio.run(swe_agent._collect_evidence(fake_env))
    finally:
        EnvironmentPaths.agent_dir = orig_agent_dir
        EnvironmentPaths.artifacts_dir = orig_artifacts_dir

    # Verified exported patch exists, matches submission.sha256, root export used
    # root_py with -IS (no site-packages/sitecustomize/.pth loading, never agent_py),
    # and neither PATH gained python3.
    exported = (artifacts_dir / "model.patch").read_bytes()
    assert b"agent-layer-preflight.probe" in exported, exported
    assert (agent_dir / "submission.sha256").read_text().strip() == hashlib.sha256(exported).hexdigest()
    assert not (agent_no_py_bin / "python3").exists() and not (root_no_py_bin / "python3").exists()
    export_cmds = [cmd for cmd in root_executed if str(artifacts_dir) in cmd]
    assert len(export_cmds) == 1, root_executed
    assert f"{shlex.quote(str(root_py))} -IS -" in export_cmds[0], export_cmds[0]
    assert str(agent_py) not in export_cmds[0], export_cmds[0]
    # Confirm -IS suppresses site and excludes site-packages/dist-packages from sys.path.
    is_check = subprocess.run(
        [str(root_py), "-IS", "-c", "import sys; assert 'site' not in sys.modules; assert not any('site-packages' in p or 'dist-packages' in p for p in sys.path)"],
        env=root_no_py_env, text=True, capture_output=True,
    )
    assert is_check.returncode == 0, is_check.stderr
    if os.geteuid() != 0:
        invocations = py_log.read_text(encoding="utf-8").splitlines()
        assert "agent" in invocations and "root|-IS" in invocations, invocations
    else:
        # When running as root, verify _ROOT_PYTHON3_PROBE_COMMAND rejects an
        # interpreter placed under world-writable /tmp.
        bad_root = subprocess.run(
            adapter._ROOT_PYTHON3_PROBE_COMMAND, shell=True, executable="/bin/sh",
            env=agent_no_py_env, text=True, capture_output=True,
        )
        assert bad_root.returncode != 0 and "Refusing untrusted Python 3" in bad_root.stderr, bad_root.stderr

    # 3. Treatment _snapshot_workspace installs /usr/local/bin/al launcher via resolved private
    # Python 3 with -I (immune to poisoned PYTHONPATH) when python3 is absent from PATH.
    bundle = root / "bundle"
    (bundle / ".agent-layer" / "bin").mkdir(parents=True)
    (bundle / "adapter").mkdir(parents=True)
    (bundle / "dispatch-targets.json").write_text(json.dumps({
        "schema": "agent-layer-benchmark-dispatch-v2",
        "plan_reviewers": [{"agent": "codex", "model": "gpt-5.6-sol", "reasoning_effort": "medium"}],
        "implementer": {"agent": "codex", "model": "gpt-5.6-sol", "reasoning_effort": "medium"},
        "code_reviewer": {"agent": "codex", "model": "gpt-5.6-sol", "reasoning_effort": "medium"},
    }))
    (bundle / "workflow-prompt.md").write_text("{{task}}\n")
    fake_al_bin = bundle / ".agent-layer" / "bin" / "al-linux-amd64"
    al_out = root / "al-real.out"
    fake_al_bin.write_text(
        f"#!/bin/sh\nprintf '%s|%s|%s|%s|%s|%s\\n' \"$AL_BENCHMARK_DISPATCH_TARGETS\" \"$AL_DEV_BYPASS_VERSION_DISPATCH\" \"${{AL_DEV_SOURCE_ROOT:-UNSET}}\" \"$AL_BENCHMARK_WORKSPACE\" \"$AL_INSTALLED_EXECUTABLE\" \"$*\" > {shlex.quote(str(al_out))}\n",
        encoding="utf-8",
    )
    os.chmod(fake_al_bin, 0o755)
    gate_text = Path(sys.argv[1], "al_dispatch_gate.py").read_text(encoding="utf-8")
    sys_prefix = root / "sysroot"
    (sys_prefix / "bin").mkdir(parents=True)
    (sys_prefix / "lib").mkdir(parents=True)
    (sys_prefix / "etc").mkdir(parents=True)
    (bundle / "adapter" / "al_dispatch_gate.py").write_text(
        gate_text.replace('"/usr/local/bin/al-real"', repr(str(sys_prefix / "bin" / "al-real")))
                 .replace('"/etc/agent-layer-benchmark-dispatch.json"', repr(str(sys_prefix / "etc" / "agent-layer-benchmark-dispatch.json"))),
        encoding="utf-8",
    )
    codex_cred = root / "codex-auth.json"
    codex_cred.write_text('{"token":"fixture"}')
    treat_agent = adapter.AgentLayerCodex(
        logs_dir=root / "logs-treat", model_name="openai/gpt-5.6-sol",
        version="` + ExplicitCodexClientVersion + `",
        treatment_bundle=str(bundle), treatment_mode="instructions-and-skills",
        treatment_agent="codex", treatment_model="gpt-5.6-sol",
        treatment_reasoning_effort="medium", remote_workspace="auto",
        export_model_patch=True, codex_credentials_path=str(codex_cred),
    )
    treat_agent._resolved_workspace = str(repo.resolve())
    treat_agent._resolved_python3 = str(agent_py)
    treat_agent._resolved_root_python3 = str(root_py)
    root_install_cmds = []
    sync_calls = []
    async def capture_treat_root(environment, command, **kwargs):
        root_install_cmds.append(command)
        return type("R", (), {"return_code": 0, "stdout": "", "stderr": ""})()
    async def capture_treat_agent(environment, command, **kwargs):
        if command.endswith("/usr/local/bin/al-real sync"):
            sync_calls.append((command, kwargs.get("env", {})))
        return type("R", (), {"return_code": 0, "stdout": "", "stderr": ""})()
    async def noop_async(*args, **kwargs):
        return type("R", (), {"return_code": 0, "stdout": "", "stderr": ""})()
    treat_agent.exec_as_root = capture_treat_root
    treat_agent.exec_as_agent = capture_treat_agent
    treat_agent._stage_treatment = noop_async
    treat_agent._workspace_submission = noop_async
    treat_agent._preflight_provider_mcp = noop_async
    treat_agent._preflight_mcp_transports = noop_async
    command_env = {**agent_no_py_env, "PYTHONPATH": str(poison_dir),
                   "AL_DEV_SOURCE_ROOT": "/host", "AL_DEV_BYPASS_VERSION_DISPATCH": "0",
                   "AL_INSTALLED_EXECUTABLE": "/host/bin/al"}
    command_env.pop("AL_BENCHMARK_DISPATCH_TARGETS", None)
    command_env.pop("AL_BENCHMARK_WORKSPACE", None)
    workspace = str(repo.resolve())
    for mode in ("instructions-only", "instructions-and-skills"):
        treat_agent._treatment_mode = mode
        asyncio.run(treat_agent._snapshot_workspace(fake_env))
        assert len(root_install_cmds) == 1 and len(sync_calls) == 1, (root_install_cmds, sync_calls)
        assert treat_agent.build_process_env()["AL_BENCHMARK_WORKSPACE"] == workspace
        # Run the captured commands against a private prefix, omitting root ownership changes.
        install_cmd = (
            root_install_cmds.pop().replace(adapter.REMOTE_BUNDLE, str(bundle))
            .replace("/usr/local/lib", str(sys_prefix / "lib"))
            .replace("/usr/local/bin", str(sys_prefix / "bin"))
            .replace("/etc/agent-layer-benchmark-dispatch.json", str(sys_prefix / "etc" / "agent-layer-benchmark-dispatch.json"))
        )
        install_cmd = re.sub(r"&&\s*chown\s+root:root\b[^&]+", "", install_cmd)
        inst_res = subprocess.run(install_cmd, shell=True, executable="/bin/sh", env=agent_no_py_env, text=True, capture_output=True)
        assert inst_res.returncode == 0, inst_res.stderr
        setup_cmd, setup_env = sync_calls.pop()
        setup_cmd = setup_cmd.replace("/usr/local/bin", str(sys_prefix / "bin"))
        setup_res = subprocess.run(setup_cmd, shell=True, executable="/bin/sh",
                                   env={**command_env, **setup_env}, text=True, capture_output=True)
        assert setup_res.returncode == 0, setup_res.stderr
        parts = al_out.read_text(encoding="utf-8").strip().split("|")
        assert parts == ["", "1", "UNSET", workspace, "/usr/local/bin/al", "sync"], parts

        launcher = sys_prefix / "bin" / "al"
        # Relocate what the launcher executes and preserve the path it exports.
        launcher_contents = launcher.read_text(encoding="utf-8").replace("/usr/local/lib", str(sys_prefix / "lib"))
        fixture_runtime = shlex.quote(str(sys_prefix / "bin" / "al-real"))
        launcher.write_text(launcher_contents.replace("exec /usr/local/bin/al-real ", f"exec {fixture_runtime} "), encoding="utf-8")
        launch_res = subprocess.run(
            [str(launcher), "dispatch", "options"], env=command_env,
            text=True, capture_output=True,
        )
        assert launch_res.returncode == 0, launch_res.stderr
        parts = al_out.read_text(encoding="utf-8").strip().split("|")
        targets = json.loads(parts[0]) if parts[0] else []
        expected = [] if mode == "instructions-only" else [{"agent": "codex", "model": "gpt-5.6-sol", "reasoning_effort": "medium"}]
        assert targets == expected and parts[1:] == ["1", "UNSET", workspace, "/usr/local/bin/al", "dispatch options"], parts

    # 4. SWE-rebench stream agent install_spec always runs as root and therefore
    # enforces trusted root offline uv Python resolution with -IS whenever
    # export_model_patch or remote_workspace is set, while DeepSWE keeps bare python3.
    swe_grok = adapter.AgentLayerGrok(
        logs_dir=root / "logs-grok", model_name="grok-4.5", version=adapter.AgentLayerGrok.PINNED_VERSION,
        treatment_agent="grok", treatment_model="grok-4.5", treatment_reasoning_effort="low",
        treatment_mode="bare", remote_workspace="auto", export_model_patch=True,
    )
    swe_grok_run = swe_grok.install_spec().steps[0].run
    assert "--no-cache" in swe_grok_run and "_al_check_root_path" in swe_grok_run and '"$py" -IS -c' in swe_grok_run and "python3 -c" not in swe_grok_run, swe_grok_run
    remote_only_grok = adapter.AgentLayerGrok(
        logs_dir=root / "logs-grok-remote", model_name="grok-4.5", version=adapter.AgentLayerGrok.PINNED_VERSION,
        treatment_agent="grok", treatment_model="grok-4.5", treatment_reasoning_effort="low",
        treatment_mode="bare", remote_workspace="auto", export_model_patch=False,
    )
    remote_only_run = remote_only_grok.install_spec().steps[0].run
    assert "--no-cache" in remote_only_run and "_al_check_root_path" in remote_only_run and '"$py" -IS -c' in remote_only_run and "python3 -c" not in remote_only_run, remote_only_run
    deep_grok = adapter.AgentLayerGrok(
        logs_dir=root / "logs-grok-deep", model_name="grok-4.5", version=adapter.AgentLayerGrok.PINNED_VERSION,
        treatment_agent="grok", treatment_model="grok-4.5", treatment_reasoning_effort="low",
        treatment_mode="bare",
    )
    deep_grok_run = deep_grok.install_spec().steps[0].run
    assert "python3 -c" in deep_grok_run and "uv_bin=" not in deep_grok_run, deep_grok_run

    # 5. AgentLayerPatchReplay(patch_only=True) checksum command executes cleanly via root_no_py_env
    # (no python3 on PATH, poisoned PYTHONPATH).
    replay_dest = root / "replay-artifacts" / "model.patch"
    replay_dest.parent.mkdir()
    async def replay_exec(command, **kwargs):
        rewritten = command.replace("/logs/artifacts", str(replay_dest.parent))
        run = subprocess.run(rewritten, shell=True, executable="/bin/sh", env=root_no_py_env, text=True, capture_output=True)
        return type("R", (), {"return_code": run.returncode, "stdout": run.stdout, "stderr": run.stderr})()
    async def replay_upload(src, dst):
        shutil.copyfile(src, dst.replace("/logs/artifacts", str(replay_dest.parent)))
    replay_env = type("RE", (), {"exec": staticmethod(replay_exec), "upload_file": staticmethod(replay_upload)})()
    replay_agent = adapter.AgentLayerPatchReplay(
        logs_dir=root / "logs-replay", model_name="openai/gpt-5.6-sol",
        replay_patch=str(artifacts_dir / "model.patch"), patch_only=True,
    )
    asyncio.run(replay_agent.run("", replay_env, None))
    assert replay_dest.read_bytes() == exported

    # 6. Helper commands (_bounded_provider_capture, _dispatch_options_check_command)
    # execute cleanly with private Python 3 when python3 is absent from PATH.
    out_stream, err_stream = root / "cap.out", root / "cap.err"
    cap_cmd = swe_grok._bounded_provider_capture("printf ok; printf warn >&2", str(out_stream), str(err_stream), python3=str(agent_py))
    cap_res = subprocess.run(cap_cmd, shell=True, executable="/bin/sh", env=agent_no_py_env, text=True, capture_output=True)
    assert cap_res.returncode == 0 and out_stream.read_text() == "ok" and err_stream.read_text() == "warn", cap_res.stderr
    disp_file = root / "disp.json"
    disp_file.write_text(json.dumps({"agents": [{"agent": "codex", "available": True}]}))
    disp_cmd = adapter._dispatch_options_check_command("codex", str(disp_file), python3=str(agent_py))
    assert subprocess.run(disp_cmd, shell=True, executable="/bin/sh", env=agent_no_py_env).returncode == 0

    # 7. _ROOT_PYTHON3_RESOLVE_SNIPPET rejects relative PATH entries without looping
    # and validates uv_bin BEFORE executing it as root.
    sim_root_bin = root / "sim-root-bin"
    sim_root_bin.mkdir()
    for tool in ("sh", "dirname", "basename", "readlink", "stat", "tr", "printf"):
        resolved = shutil.which(tool)
        if resolved:
            os.symlink(resolved, sim_root_bin / tool)
    fake_id = sim_root_bin / "id"
    fake_id.write_text("#!/bin/sh\nprintf '0\\n'\n", encoding="utf-8")
    os.chmod(fake_id, 0o755)

    rel_dir = root / "rel-path-dir"
    rel_dir.mkdir()
    rel_py = rel_dir / "python3"
    rel_py.write_text(f"#!/bin/sh\nexec {shlex.quote(real_python3)} \"$@\"\n", encoding="utf-8")
    os.chmod(rel_py, 0o755)
    rel_res = subprocess.run(
        adapter._ROOT_PYTHON3_PROBE_COMMAND,
        shell=True, executable="/bin/sh", cwd=str(rel_dir),
        env={**os.environ, "PATH": f".:{sim_root_bin}"},
        text=True, capture_output=True, timeout=5,
    )
    assert rel_res.returncode != 0 and "Refusing untrusted Python 3 path" in rel_res.stderr, (rel_res.returncode, rel_res.stderr)

    untrusted_uv_dir = root / "world-writable-uv"
    untrusted_uv_dir.mkdir()
    os.chmod(untrusted_uv_dir, 0o777)
    uv_marker = root / "uv-executed.marker"
    untrusted_uv = untrusted_uv_dir / "uv"
    untrusted_uv.write_text(
        f"#!/bin/sh\nprintf 'executed\\n' > {shlex.quote(str(uv_marker))}\nprintf '%s\\n' {shlex.quote(str(root_py))}\n",
        encoding="utf-8",
    )
    os.chmod(untrusted_uv, 0o755)
    uv_res = subprocess.run(
        adapter._ROOT_PYTHON3_PROBE_COMMAND,
        shell=True, executable="/bin/sh", cwd=str(root),
        env={**os.environ, "PATH": f"{untrusted_uv_dir}:{sim_root_bin}"},
        text=True, capture_output=True, timeout=5,
    )
    assert uv_res.returncode != 0 and "Refusing untrusted uv path" in uv_res.stderr, (uv_res.returncode, uv_res.stderr)
    assert not uv_marker.exists(), "untrusted uv_bin must be rejected BEFORE execution as root"

    # 8. _collect_evidence still copies shell-only dispatch evidence if _resolve_python3 fails mid-run.
    no_py_no_uv_bin = root / "no-py-no-uv-bin"
    no_py_no_uv_bin.mkdir()
    for tool in ("sh", "mkdir", "cp", "find", "dirname", "basename", "test"):
        resolved = shutil.which(tool)
        if resolved:
            os.symlink(resolved, no_py_no_uv_bin / tool)
    empty_home = root / "empty-home"
    empty_home.mkdir()
    no_py_no_uv_env = {
        **os.environ,
        "PATH": str(no_py_no_uv_bin),
        "HOME": str(empty_home),
        "XDG_DATA_HOME": str(empty_home / "xdg-data"),
        "UV_PYTHON_INSTALL_DIR": str(empty_home / "uv-python"),
    }
    run_dir = repo / ".agent-layer" / "state" / "runs" / "disp-mid-fail"
    run_dir.mkdir(parents=True)
    (run_dir / "dispatch.json").write_text('{"id":"disp-mid-fail","state":"running"}\n', encoding="utf-8")
    (run_dir / "provider.stdout").write_text("partial-output\n", encoding="utf-8")
    fail_agent_dir = root / "logs-agent-mid-fail"
    fail_agent_dir.mkdir()
    orig_agent_dir = EnvironmentPaths.agent_dir
    EnvironmentPaths.agent_dir = fail_agent_dir
    try:
        mid_fail_agent = adapter.AgentLayerCodex(
            logs_dir=root / "logs-mid-fail", model_name="openai/gpt-5.6-sol",
            version="` + ExplicitCodexClientVersion + `",
            treatment_agent="codex", treatment_model="gpt-5.6-sol",
            treatment_reasoning_effort="medium", treatment_mode="bare",
            remote_workspace="auto", export_model_patch=True,
        )
        mid_fail_agent._resolved_workspace = str(repo.resolve())
        async def exec_no_py_no_uv(environment, command, **kwargs):
            run = subprocess.run(command, shell=True, executable="/bin/sh", cwd=str(repo), env=no_py_no_uv_env, text=True, capture_output=True)
            return type("R", (), {"return_code": run.returncode, "stdout": run.stdout, "stderr": run.stderr})()
        mid_fail_agent.exec_as_agent = exec_no_py_no_uv
        try:
            asyncio.run(mid_fail_agent._collect_evidence(fake_env))
            raise AssertionError("expected _collect_evidence to raise when python3 resolution fails")
        except RuntimeError as exc:
            assert "Unable to resolve container Python 3" in str(exc), exc
    finally:
        EnvironmentPaths.agent_dir = orig_agent_dir
    copied_dir = fail_agent_dir / "agent-layer-dispatch"
    assert (copied_dir / "disp-mid-fail.json").read_text(encoding="utf-8") == '{"id":"disp-mid-fail","state":"running"}\n'
    assert (copied_dir / "disp-mid-fail.stdout").read_text(encoding="utf-8") == "partial-output\n"
`
	command := exec.CommandContext(t.Context(), "uvx", "--from", "datacurve-pier=="+PierVersion, "python", "-c", script, dir) // #nosec G204 -- pinned Pier tests SWE-rebench private Python and preflight contracts.
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("SWE-rebench private UV Python & preflight contract failed: %v\n%s", err, output)
	}
}

"""SWE-rebench V2 Pier adapter wrapping the frozen DeepSWE adapter module.

Keeping SWE-rebench adaptations in this separate module preserves the exact
bytes and SHA-256 digest of ``pier_agent_layer.py`` so existing DeepSWE study
caches, arm identities, and evidence reuse remain bit-for-bit intact.
"""

from __future__ import annotations

import base64
import hashlib
import importlib.metadata
import inspect
import json
import os
import shlex
import tempfile
from pathlib import Path

from pier.agents.base import BaseAgent
from pier.models.agent.install import AgentInstallSpec, InstallStep
from pier.models.trial.paths import EnvironmentPaths

import pier_agent_layer as base

_WORKSPACE_PROBE_COMMAND = (
    'ws=""; '
    'for candidate in "$PWD" /app /testbed /workspace /repo; do '
    '  if [ -n "$candidate" ] && git -C "$candidate" rev-parse --is-inside-work-tree >/dev/null 2>&1; then '
    '    ws=$(git -C "$candidate" rev-parse --show-toplevel); break; '
    "  fi; "
    "done; "
    'if [ -z "$ws" ]; then echo "Unable to locate git workspace from $PWD" >&2; exit 1; fi; '
    'printf "%s\\n" "$ws"'
)

_MODEL_PATCH_EXPORT_SCRIPT = """
import hashlib, json, os, shutil, subprocess, sys
from pathlib import Path

workspace = Path(sys.argv[1]).resolve()
artifacts_dir = Path(sys.argv[2])
snapshot_path = Path(sys.argv[3])
destination = artifacts_dir / "model.patch"

base_commit = json.loads(snapshot_path.read_text(encoding="utf-8"))["base"]
diff = subprocess.run(
    ["git", "-C", str(workspace), "diff", "--binary", base_commit, "HEAD"],
    capture_output=True,
    check=False,
)
if diff.returncode != 0:
    sys.stderr.write((diff.stderr or b"git diff failed").decode("utf-8", errors="replace"))
    sys.exit(1)

artifacts_dir.mkdir(parents=True, exist_ok=True)
for existing in list(artifacts_dir.iterdir()):
    if existing.is_dir() and not existing.is_symlink():
        shutil.rmtree(existing)
    else:
        existing.unlink()

tmp = artifacts_dir / ".model.patch.tmp"
tmp.write_bytes(diff.stdout)
os.chmod(tmp, 0o644)
tmp.replace(destination)
"""


def _validate_resolved_workspace(raw: str) -> str:
    workspace = raw.strip()
    if (
        not workspace
        or not workspace.startswith("/")
        or any(ch in workspace for ch in "\r\n\t\x00'\"`$;|&<>")
    ):
        raise RuntimeError(f"Invalid resolved container git workspace: {raw!r}")
    return workspace


def _agent_layer_mcp_launcher_jq(server: str, workspace: str) -> str:
    return (
        f'({server}.command == "al" and {server}.args == ["dispatch", "mcp-server"]) or '
        f'({server}.command == "/bin/sh" and '
        f'{server}.args[0] == "-c" and '
        f'({server}.args[1] | type == "string" and contains("exec al dispatch mcp-server")) and '
        f'{server}.args[2] == "agent-layer-mcp" and '
        f"{server}.args[3] == {json.dumps(workspace)} and "
        f'({server}.args[4] == null or {server}.args[4] == ""))'
    )


def _agent_layer_mcp_preflight_jq(kind: str, workspace: str) -> str:
    if kind == "codex":
        return (
            '.enabled == true and .transport.type == "stdio" and '
            '(["CODEX_HOME", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", '
            '"http_proxy", "https_proxy", "no_proxy"] - (.transport.env_vars // []) | length == 0) and '
            f'({_agent_layer_mcp_launcher_jq(".transport", workspace)})'
        )
    if kind == "file":
        return _agent_layer_mcp_launcher_jq('.mcpServers["agent-layer"]', workspace)
    if kind == "grok":
        return (
            'any(.[]; ((.name // .id) == "agent-layer") and '
            '({command: (.command // .transport.command // ""), '
            'args: (.args // .transport.args)} | '
            f'{_agent_layer_mcp_launcher_jq(".", workspace)}))'
        )
    raise ValueError(f"Unsupported MCP preflight kind {kind!r}")


def _validate_mcp_preflight_document(kind: str, document: object, workspace: str) -> bool:
    """Python 3 validator matching AGENT_LAYER_MCP_PREFLIGHT_JQ when jq is absent."""

    def _launcher_ok(server: object) -> bool:
        if not isinstance(server, dict):
            return False
        command = server.get("command")
        args = server.get("args")
        if command == "al" and args == ["dispatch", "mcp-server"]:
            return True
        return (
            command == "/bin/sh"
            and isinstance(args, list)
            and len(args) >= 4
            and args[0] == "-c"
            and isinstance(args[1], str)
            and "exec al dispatch mcp-server" in args[1]
            and args[2] == "agent-layer-mcp"
            and args[3] == workspace
            and (len(args) < 5 or args[4] in ("", None))
        )

    if kind == "codex":
        if not isinstance(document, dict) or document.get("enabled") is not True:
            return False
        transport = document.get("transport")
        if not isinstance(transport, dict) or transport.get("type") != "stdio":
            return False
        required_env = {
            "CODEX_HOME",
            "HTTP_PROXY",
            "HTTPS_PROXY",
            "NO_PROXY",
            "http_proxy",
            "https_proxy",
            "no_proxy",
        }
        env_vars = transport.get("env_vars") or []
        if not isinstance(env_vars, list) or not required_env.issubset(set(env_vars)):
            return False
        return _launcher_ok(transport)
    if kind == "file":
        if not isinstance(document, dict):
            return False
        servers = document.get("mcpServers")
        if not isinstance(servers, dict):
            return False
        return _launcher_ok(servers.get("agent-layer"))
    if kind == "grok":
        if not isinstance(document, list):
            return False
        for entry in document:
            if not isinstance(entry, dict):
                continue
            if (entry.get("name") or entry.get("id")) != "agent-layer":
                continue
            transport = (
                entry.get("transport") if isinstance(entry.get("transport"), dict) else {}
            )
            server = {
                "command": entry.get("command") or transport.get("command") or "",
                "args": entry.get("args")
                if entry.get("args") is not None
                else transport.get("args"),
            }
            if _launcher_ok(server):
                return True
        return False
    return False


def _mcp_preflight_check_command(kind: str, path: str, workspace: str) -> str:
    jq_program = _agent_layer_mcp_preflight_jq(kind, workspace)
    fallback_script = (
        "import json, sys\n"
        + inspect.getsource(_validate_mcp_preflight_document)
        + f"\ndoc = json.load(open({path!r}, encoding='utf-8'))\n"
        + f"sys.exit(0 if _validate_mcp_preflight_document({kind!r}, doc, {workspace!r}) else 1)\n"
    )
    encoded = base64.b64encode(fallback_script.encode("utf-8")).decode("ascii")
    return (
        "(if command -v jq >/dev/null 2>&1; then "
        f"jq -e {shlex.quote(jq_program)} {shlex.quote(path)} >/dev/null; "
        f"else printf '%s' '{encoded}' | base64 -d | python3; fi)"
    )


def _dispatch_options_check_command(agent: str, path: str) -> str:
    fallback_script = (
        "import json, sys\n"
        f"doc = json.load(open({path!r}, encoding='utf-8'))\n"
        f"ok = any(isinstance(a, dict) and a.get('agent') == {agent!r} and a.get('available') is True for a in (doc.get('agents') or []))\n"
        "sys.exit(0 if ok else 1)\n"
    )
    encoded = base64.b64encode(fallback_script.encode("utf-8")).decode("ascii")
    return (
        "(if command -v jq >/dev/null 2>&1; then "
        f"jq -e --arg agent {shlex.quote(agent)} "
        "'any(.agents[]; .agent == $agent and .available == true)' "
        f"{shlex.quote(path)} >/dev/null; "
        f"else printf '%s' '{encoded}' | base64 -d | python3; fi)"
    )


def _bind_base_workspace(workspace: str) -> None:
    """Update pier_agent_layer workspace globals for the resolved container repo."""
    base.REMOTE_WORKSPACE = workspace
    base.REMOTE_PROJECT_CODEX_HOME = f"{workspace}/.codex"
    base.REMOTE_WORKING = f"{workspace}/.agent-layer/working"
    base.REMOTE_RUN_DIRS = (
        f"{workspace}/.agent-layer/state/runs {workspace}/.agent-layer/tmp/runs"
    )
    base.REMOTE_SPEC_FILE = f"{workspace}/.agent-layer/working/spec.md"
    base.AGENT_LAYER_MCP_PREFLIGHT_JQ = {
        "codex": _agent_layer_mcp_preflight_jq("codex", workspace),
        "file": _agent_layer_mcp_preflight_jq("file", workspace),
        "grok": _agent_layer_mcp_preflight_jq("grok", workspace),
    }


def _patch_codex_nvm_install_spec(spec: AgentInstallSpec) -> AgentInstallSpec:
    """Ensure NVM installs into and loads from $HOME/.nvm even if XDG_CONFIG_HOME is set."""
    patched_steps: list[InstallStep] = []
    for step in spec.steps:
        run = step.run
        if "nvm/v0.40.2/install.sh" in run:
            run = run.replace(
                "curl -o- https://raw.githubusercontent.com/nvm-sh/nvm/v0.40.2/install.sh | bash &&",
                'export NVM_DIR="$HOME/.nvm" && mkdir -p "$NVM_DIR" && '
                "curl -o- https://raw.githubusercontent.com/nvm-sh/nvm/v0.40.2/install.sh | bash &&",
            )
        elif "for bin in node codex; do" in run:
            run = (
                'for nvm_candidate in "${HOME:-/root}/.nvm" /root/.nvm /home/*/.nvm; do '
                '  if [ -s "$nvm_candidate/nvm.sh" ]; then '
                '    export NVM_DIR="$nvm_candidate"; . "$NVM_DIR/nvm.sh"; break; '
                "  fi; "
                "done; "
                + run
            )
        patched_steps.append(
            InstallStep(user=step.user, env=step.env, run=run)
        )
    return AgentInstallSpec(
        agent_name=spec.agent_name,
        version=spec.version,
        steps=patched_steps,
        verification_command=spec.verification_command,
        metadata=spec.metadata,
    )


class _SWERebenchMixin:
    """Dynamic workspace, jq-free preflight, and patch-only artifact export."""

    def __init__(self, *args, remote_workspace: str = "auto", **kwargs):
        self._remote_workspace_spec = str(remote_workspace or "auto").strip()
        self._resolved_workspace: str | None = None
        super().__init__(*args, **kwargs)

    async def _resolve_workspace(self, environment) -> str:
        if self._resolved_workspace is not None:
            _bind_base_workspace(self._resolved_workspace)
            return self._resolved_workspace
        if self._remote_workspace_spec and self._remote_workspace_spec != "auto":
            workspace = _validate_resolved_workspace(self._remote_workspace_spec)
        else:
            result = await self.exec_as_agent(environment, command=_WORKSPACE_PROBE_COMMAND)
            if result.return_code != 0:
                detail = (result.stderr or result.stdout or "no output").strip()
                raise RuntimeError(f"Unable to resolve SWE-rebench container workspace: {detail}")
            workspace = _validate_resolved_workspace(result.stdout or "")
        self._resolved_workspace = workspace
        _bind_base_workspace(workspace)
        return workspace

    def build_process_env(self, extra=None):
        env = super().build_process_env(extra)
        if self._treatment_mode == "custom-runner" and self._resolved_workspace:
            env = {**env, "AL_BENCHMARK_WORKSPACE": self._resolved_workspace}
        return env

    async def _prepare(self, instruction: str, environment) -> str:
        await self._resolve_workspace(environment)
        return await super()._prepare(instruction, environment)

    async def _snapshot_workspace(self, environment):
        workspace = await self._resolve_workspace(environment)
        if self._treatment_mode not in {"instructions-and-skills", "custom-runner"}:
            await super()._snapshot_workspace(environment)
            return

        # Replicate base _snapshot_workspace up to al-real sync, then run jq-free
        # Python 3 JSON validation so minimal SWE-rebench images without jq work.
        await self._workspace_submission(environment, "snapshot()")
        if self._preflight_only:
            await self._workspace_submission(environment, "check_git_support()")
        preserve = (
            "set -e; mkdir -p /tmp/agent-layer-original && "
            f"cd {shlex.quote(workspace)} && "
            f"for path in {base.PROJECTED_PATHS}; do "
            'key=$(printf \'%s\' "$path" | tr / _); '
            'if test -e "$path" || test -L "$path"; then '
            'mkdir -p "/tmp/agent-layer-original/$key" && cp -a "$path" "/tmp/agent-layer-original/$key/value"; '
            'else : > "/tmp/agent-layer-original/$key.absent"; fi; done'
        )
        await self.exec_as_agent(environment, command=preserve)
        await self._stage_treatment(environment)
        if self._credential_env:
            temporary = None
            try:
                with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as stream:
                    temporary = stream.name
                    for name in self._credential_names:
                        stream.write(f"{name}={self._credential_env[name]}\n")
                os.chmod(temporary, 0o600)
                await environment.upload_file(Path(temporary), f"{workspace}/.agent-layer/.env")
            finally:
                if temporary:
                    Path(temporary).unlink(missing_ok=True)

        role_targets = [
            *self._dispatch_config["plan_reviewers"],
            self._dispatch_config["implementer"],
            self._dispatch_config["code_reviewer"],
        ]
        unique_targets = list(
            {
                (target["agent"], target["model"], target["reasoning_effort"]): target
                for target in role_targets
            }.values()
        )
        constraints = base64.b64encode(
            json.dumps({"targets": unique_targets}, sort_keys=True).encode("utf-8")
        ).decode("ascii")
        await self.exec_as_root(
            environment,
            command=(
                f"cp {base.REMOTE_BUNDLE}/.agent-layer/bin/al-linux-* /usr/local/bin/al-real "
                f"&& cp {base.REMOTE_BUNDLE}/adapter/al_dispatch_gate.py /usr/local/bin/al "
                f"&& printf '%s' '{constraints}' | base64 -d "
                "> /etc/agent-layer-benchmark-dispatch.json "
                "&& chown root:root /usr/local/bin/al-real /usr/local/bin/al "
                "/etc/agent-layer-benchmark-dispatch.json "
                "&& chmod 0755 /usr/local/bin/al-real /usr/local/bin/al "
                "&& chmod 0644 /etc/agent-layer-benchmark-dispatch.json"
            ),
        )
        if self._treatment_agent == "codex":
            await self.exec_as_agent(
                environment,
                command=(
                    f"rm -rf {shlex.quote(base.REMOTE_PROJECT_CODEX_HOME)} {base.REMOTE_CODEX_HOME} "
                    f"&& mkdir -p {shlex.quote(base.REMOTE_PROJECT_CODEX_HOME)} "
                    f"&& ln -s {shlex.quote(base.REMOTE_PROJECT_CODEX_HOME)} {base.REMOTE_CODEX_HOME}"
                ),
            )
        await self.exec_as_agent(
            environment,
            command=f"cd {shlex.quote(workspace)} && /usr/local/bin/al-real sync",
        )
        if self._treatment_mode == "instructions-and-skills":
            await self._preflight_provider_mcp(environment, workspace)
        provider_shell_setup = self._provider_shell_setup()
        dispatch_check = _dispatch_options_check_command(
            self._treatment_agent, base.REMOTE_DISPATCH_OPTIONS_PREFLIGHT
        )
        await self.exec_as_agent(
            environment,
            command=(
                f"{provider_shell_setup}cd {shlex.quote(workspace)} && /usr/local/bin/al dispatch options "
                f"> {base.REMOTE_DISPATCH_OPTIONS_PREFLIGHT} && {dispatch_check} || "
                "{ echo 'Agent Dispatch target preflight failed' >&2; "
                f"test ! -f {base.REMOTE_DISPATCH_OPTIONS_PREFLIGHT} || "
                f"cat {base.REMOTE_DISPATCH_OPTIONS_PREFLIGHT} >&2; exit 1; }}"
            ),
        )
        await self._preflight_mcp_transports(environment)

    async def _preflight_provider_mcp(self, environment, workspace: str) -> None:
        if self._treatment_agent == "codex":
            await self.exec_as_agent(
                environment,
                command=(
                    f"if ! test -r {base.PIER_CODEX_AUTH}; then "
                    "echo 'Codex benchmark dispatch credential is unavailable' >&2; exit 1; fi "
                    f"&& mkdir -p $(dirname {base.REMOTE_CODEX_AUTH}) "
                    f"&& ln -sfn {base.PIER_CODEX_AUTH} {base.REMOTE_CODEX_AUTH} "
                    f"&& test -r {base.REMOTE_CODEX_AUTH}"
                ),
            )
            check = _mcp_preflight_check_command("codex", base.REMOTE_CODEX_MCP_PREFLIGHT, workspace)
            await self.exec_as_agent(
                environment,
                command=(
                    f'cd {shlex.quote(workspace)} && mkdir -p "$CODEX_HOME" && '
                    "if [ -s ~/.nvm/nvm.sh ]; then . ~/.nvm/nvm.sh; fi; "
                    f"codex mcp get agent-layer --json > {base.REMOTE_CODEX_MCP_PREFLIGHT} && {check} || "
                    "{ echo 'Codex Agent Dispatch MCP preflight failed' >&2; "
                    f"test ! -f {base.REMOTE_CODEX_MCP_PREFLIGHT} || "
                    f"cat {base.REMOTE_CODEX_MCP_PREFLIGHT} >&2; exit 1; }}"
                ),
                env=self.build_process_env({"CODEX_HOME": base.REMOTE_CODEX_HOME}),
            )
        elif self._treatment_agent == "claude":
            check = _mcp_preflight_check_command("file", f"{workspace}/.mcp.json", workspace)
            await self.exec_as_agent(
                environment,
                command=(
                    f"cd {shlex.quote(workspace)} && "
                    f"claude mcp get agent-layer > {base.REMOTE_CLAUDE_MCP_PREFLIGHT} && "
                    f"grep -Eq '^[[:space:]]*Status: .* Connected$' {base.REMOTE_CLAUDE_MCP_PREFLIGHT} && "
                    f"{check} || "
                    "{ echo 'Claude Agent Dispatch MCP preflight failed' >&2; "
                    f"test ! -f {base.REMOTE_CLAUDE_MCP_PREFLIGHT} || "
                    f"cat {base.REMOTE_CLAUDE_MCP_PREFLIGHT} >&2; exit 1; }}"
                ),
            )
        elif self._treatment_agent == "antigravity":
            check = _mcp_preflight_check_command(
                "file", base.REMOTE_ANTIGRAVITY_MCP_PREFLIGHT, workspace
            )
            await self.exec_as_agent(
                environment,
                command=(
                    f"cd {shlex.quote(workspace)} && "
                    f"cp .agy/antigravity-cli/mcp_config.json {base.REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} && "
                    f"{check} || "
                    "{ echo 'Antigravity Agent Dispatch MCP preflight failed' >&2; "
                    f"test ! -f {base.REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} || "
                    f"cat {base.REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} >&2; exit 1; }}"
                ),
            )
        elif self._treatment_agent == "grok":
            check = _mcp_preflight_check_command("grok", base.REMOTE_GROK_MCP_PREFLIGHT, workspace)
            await self.exec_as_agent(
                environment,
                command=(
                    f"cd {shlex.quote(workspace)} && grok mcp list --json > {base.REMOTE_GROK_MCP_PREFLIGHT} && "
                    f"{check} || "
                    "{ echo 'Grok Agent Dispatch MCP preflight failed' >&2; "
                    f"test ! -f {base.REMOTE_GROK_MCP_PREFLIGHT} || "
                    f"cat {base.REMOTE_GROK_MCP_PREFLIGHT} >&2; exit 1; }}"
                ),
                env=self.build_process_env({"GROK_HOME": f"{workspace}/.grok-config"}),
            )
        else:
            raise RuntimeError(f"unsupported treatment MCP provider {self._treatment_agent!r}")

    async def _preflight_mcp_transports(self, environment) -> None:
        workspace = await self._resolve_workspace(environment)
        script = (
            "import json, os, re, select, subprocess, sys, urllib.error, urllib.request\n"
            + inspect.getsource(base.validate_mcp_initialize_response)
            + inspect.getsource(base._set_response_read_timeout)
            + inspect.getsource(base.read_mcp_initialize_response)
            + f"\nWORKSPACE_ROOT = {workspace!r}\n"
            + r'''
p = "/tmp/agent-layer-benchmark/mcp-preflight.json"
mcp_protocol_version = "2025-03-26"
def resolve(value):
    def replace(match):
        name = match.group(1)
        if name == "AL_REPO_ROOT": return WORKSPACE_ROOT
        if not os.environ.get(name): raise RuntimeError(f"missing configured MCP credential {name}")
        return os.environ[name]
    return re.sub(r"\$\{([A-Z0-9_]+)\}", replace, value)
for s in json.load(open(p, encoding="utf-8")).get("servers", []):
    transport = s["transport"]
    if transport == "stdio":
        env = os.environ.copy(); env.update({k: resolve(v) for k, v in s.get("env", {}).items()})
        proc = subprocess.Popen([resolve(s["command"]), *[resolve(v) for v in s.get("args", [])]], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env)
        try:
            proc.stdin.write(json.dumps({"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":mcp_protocol_version,"capabilities":{},"clientInfo":{"name":"agent-layer-benchmark","version":"1"}}}) + "\n"); proc.stdin.flush()
            if not select.select([proc.stdout], [], [], 15)[0]: raise RuntimeError("initialize timed out")
            line = proc.stdout.readline()
            validate_mcp_initialize_response(line, "application/json", mcp_protocol_version)
        finally:
            if proc.poll() is None: proc.terminate(); proc.wait(timeout=5)
    elif transport == "http":
        request = urllib.request.Request(resolve(s["url"]), data=json.dumps({"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":mcp_protocol_version,"capabilities":{},"clientInfo":{"name":"agent-layer-benchmark","version":"1"}}}).encode(), headers={"Content-Type":"application/json", "Accept":"application/json, text/event-stream", **{k: resolve(v) for k, v in s.get("headers", {}).items()}}, method="POST")
        try:
            with urllib.request.urlopen(request, timeout=15) as response:
                if response.status >= 400: raise RuntimeError(f"HTTP {response.status}")
                content_type = response.headers.get("Content-Type", "")
                read_mcp_initialize_response(response, content_type, mcp_protocol_version)
        except urllib.error.HTTPError as error:
            raise RuntimeError(f"HTTP MCP authentication/service preflight failed: {error.code}") from error
    else: raise RuntimeError(f"unsupported MCP transport {transport}")
'''
        )
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(
            environment,
            command=(
                f"printf '%s' '{encoded}' | base64 -d | python3 || "
                "{ echo 'configured MCP transport preflight failed' >&2; exit 1; }"
            ),
            env=self.build_process_env(self._credential_env),
        )

    async def _collect_evidence(self, environment):
        workspace = await self._resolve_workspace(environment)
        evidence_dir = EnvironmentPaths.agent_dir / "agent-layer-dispatch"
        dispatch_sessions_dir = EnvironmentPaths.agent_dir / "sessions" / "agent-layer-dispatch"
        run_dirs = base.REMOTE_RUN_DIRS.split()
        cancel_script = f"""import json, subprocess
from pathlib import Path

terminal = {{"completed", "failed", "cancelled", "interrupted"}}
for runs_dir in {run_dirs!r}:
    root = Path(runs_dir)
    if not root.is_dir():
        continue
    for record_path in sorted(root.glob("*/dispatch.json")):
        try:
            record = json.loads(record_path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            continue
        if record.get("state") in terminal:
            continue
        target = record.get("id") or record.get("name") or record_path.parent.name
        if target:
            subprocess.run(["al", "dispatch", "cancel", str(target)], check=False, stdout=subprocess.DEVNULL)
"""
        encoded_cancel = base64.b64encode(cancel_script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(
            environment,
            command=f"printf '%s' '{encoded_cancel}' | base64 -d | python3",
        )
        if self._treatment_agent == "codex" and self._treatment_mode != "bare":
            extract_ids_script = f"""import json
from pathlib import Path

ids = set()
for runs_dir in {run_dirs!r}:
    root = Path(runs_dir)
    if not root.is_dir():
        continue
    for record_path in sorted(root.glob("*/dispatch.json")):
        try:
            record = json.loads(record_path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            continue
        session_id = record.get("provider_session_id")
        if isinstance(session_id, str) and session_id:
            ids.add(session_id)
for session_id in sorted(ids):
    print(session_id)
"""
            encoded_ids = base64.b64encode(extract_ids_script.encode("utf-8")).decode("ascii")
            await self.exec_as_agent(
                environment,
                command=(
                    "set -eu; "
                    f"sessions={EnvironmentPaths.agent_dir / 'sessions'}; "
                    "ids=/tmp/agent-layer-codex-dispatch-session-ids; "
                    f"if test -d {shlex.quote(base.REMOTE_PROJECT_CODEX_HOME)}/sessions; then "
                    'mkdir -p "$sessions"; '
                    f'cp -a {shlex.quote(base.REMOTE_PROJECT_CODEX_HOME)}/sessions/. "$sessions"/; fi; '
                    'if test -d "$sessions"; then '
                    f"printf '%s' '{encoded_ids}' | base64 -d | python3 > \"$ids\"; "
                    'while IFS= read -r id; do '
                    'test -n "$id" || continue; '
                    f'matches=$(find "$sessions" -path {dispatch_sessions_dir} -prune '
                    '-o -type f -name "*$id*.jsonl" -print); '
                    'count=$(printf \'%s\\n\' "$matches" | '
                    "awk 'NF { count++ } END { print count + 0 }'); "
                    'if test "$count" -ne 1; then '
                    'echo "Expected one captured Codex session for dispatch $id, found $count" >&2; '
                    "exit 1; fi; "
                    'relative=${matches#"$sessions"/}; '
                    f"target={dispatch_sessions_dir}/$relative; "
                    'mkdir -p "$(dirname "$target")"; '
                    'mv "$matches" "$target"; '
                    'done < "$ids"; fi'
                ),
            )
        await self.exec_as_agent(
            environment,
            command=(
                f"mkdir -p {evidence_dir} && "
                f"test ! -f {base.REMOTE_CODEX_MCP_PREFLIGHT} || "
                f"cp {base.REMOTE_CODEX_MCP_PREFLIGHT} {evidence_dir}/codex-mcp-preflight.json; "
                f"test ! -f {base.REMOTE_CLAUDE_MCP_PREFLIGHT} || "
                f"cp {base.REMOTE_CLAUDE_MCP_PREFLIGHT} {evidence_dir}/claude-mcp-preflight.txt; "
                f"test ! -f {base.REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} || "
                f"cp {base.REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} {evidence_dir}/antigravity-mcp-preflight.json; "
                f"test ! -f {base.REMOTE_GROK_MCP_PREFLIGHT} || "
                f"cp {base.REMOTE_GROK_MCP_PREFLIGHT} {evidence_dir}/grok-mcp-preflight.json; "
                f"test ! -f {base.REMOTE_DISPATCH_OPTIONS_PREFLIGHT} || "
                f"cp {base.REMOTE_DISPATCH_OPTIONS_PREFLIGHT} {evidence_dir}/dispatch-options-preflight.json; "
                f"for runs in {base.REMOTE_RUN_DIRS}; do test -d \"$runs\" || continue; "
                'find "$runs" -mindepth 2 -maxdepth 2 '
                "-name dispatch.json -exec sh -c '"
                f'd=$(dirname "$1"); id=$(basename "$d"); cp "$1" {evidence_dir}/"$id".json; '
                f'test ! -f "$d/provider.stdout" || cp "$d/provider.stdout" {evidence_dir}/"$id".stdout'
                "' sh {} \\;; done"
            ),
        )
        if self._preflight_only:
            await self.exec_as_agent(
                environment,
                command=(
                    f"git -C {shlex.quote(workspace)} worktree add --detach /tmp/agent-layer-preflight-worktree HEAD && "
                    "printf 'linked worktree submission\\n' > /tmp/agent-layer-preflight-worktree/agent-layer-preflight.txt"
                ),
            )
        conflicts = str(EnvironmentPaths.agent_dir / "submission-conflicts")
        diagnostic = str(EnvironmentPaths.agent_dir / "submission-error.txt")
        await self._workspace_submission(
            environment, f"collect_with_diagnostic({conflicts!r}, {diagnostic!r})"
        )
        if self._treatment_mode != "bare":
            await self.exec_as_agent(
                environment,
                command=(
                    f"set -e; cd {shlex.quote(workspace)} && "
                    f"for path in {base.PROJECTED_PATHS}; do "
                    'key=$(printf \'%s\' "$path" | tr / _); rm -rf "$path"; '
                    'if test ! -f "/tmp/agent-layer-original/$key.absent"; then '
                    'mkdir -p "$(dirname "$path")" && '
                    'cp -a "/tmp/agent-layer-original/$key/value" "$path"; fi; done'
                ),
            )
        digest_path = str(EnvironmentPaths.agent_dir / "submission.sha256")
        await self._workspace_submission(
            environment, f"digest({digest_path!r}, {self._preflight_only!r})"
        )
        # Export ONLY the committed submission diff to /logs/artifacts/model.patch
        # as root for Pier's clean separate verifier container.
        encoded_export = base64.b64encode(
            _MODEL_PATCH_EXPORT_SCRIPT.encode("utf-8")
        ).decode("ascii")
        await self.exec_as_root(
            environment,
            command=(
                f"printf '%s' '{encoded_export}' | base64 -d | "
                f"python3 - {shlex.quote(workspace)} "
                f"{shlex.quote(str(EnvironmentPaths.artifacts_dir))} "
                "/tmp/agent-layer-workspace.json"
            ),
        )


class AgentLayerSWERebenchCodex(_SWERebenchMixin, base.AgentLayerCodex):
    """SWE-rebench V2 Codex adapter with consistent NVM_DIR and dynamic workspace."""

    def install_spec(self) -> AgentInstallSpec:
        return _patch_codex_nvm_install_spec(super().install_spec())


class AgentLayerSWERebenchClaudeCode(_SWERebenchMixin, base.AgentLayerClaudeCode):
    """SWE-rebench V2 Claude Code adapter with dynamic workspace."""


class AgentLayerSWERebenchGrok(_SWERebenchMixin, base.AgentLayerGrok):
    """SWE-rebench V2 Grok adapter with dynamic workspace."""


class AgentLayerSWERebenchAntigravity(_SWERebenchMixin, base.AgentLayerAntigravity):
    """SWE-rebench V2 Antigravity adapter with dynamic workspace."""


class AgentLayerSWERebenchPatchReplay(BaseAgent):
    """Stage one retained provider patch into /logs/artifacts/model.patch for clean verifier replay."""

    def __init__(self, *args, replay_patch: str, **kwargs):
        if importlib.metadata.version("datacurve-pier") != base.EXPECTED_PIER_VERSION:
            raise RuntimeError("Agent Layer verifier replay requires the pinned Pier version")
        self._replay_patch = Path(replay_patch)
        if not self._replay_patch.is_file():
            raise RuntimeError("Agent Layer verifier replay patch is missing")
        super().__init__(*args, **kwargs)

    @staticmethod
    def name() -> str:
        return "agent-layer-swerebench-patch-replay"

    def version(self) -> str:
        return "1"

    async def setup(self, environment) -> None:
        pass

    async def run(self, instruction, environment, context) -> None:
        artifacts_dir = str(EnvironmentPaths.artifacts_dir)
        patch_dest = f"{artifacts_dir}/model.patch"
        clear_result = await environment.exec(
            command=(
                f"mkdir -p {shlex.quote(artifacts_dir)} && "
                f"find {shlex.quote(artifacts_dir)} -mindepth 1 -maxdepth 1 -exec rm -rf -- {{}} +"
            ),
            user="root",
        )
        if clear_result.return_code != 0:
            detail = clear_result.stderr or clear_result.stdout or "no output"
            raise RuntimeError(f"prepare replay artifacts directory: {detail}")
        await environment.upload_file(self._replay_patch, patch_dest)
        expected_sha256 = hashlib.sha256(self._replay_patch.read_bytes()).hexdigest()
        verify_result = await environment.exec(
            command=(
                "python3 -c "
                + shlex.quote(
                    "import hashlib, sys; "
                    f"got = hashlib.sha256(open({patch_dest!r}, 'rb').read()).hexdigest(); "
                    f"sys.exit(0 if got == {expected_sha256!r} else 1)"
                )
            ),
            user="root",
        )
        if verify_result.return_code != 0:
            raise RuntimeError("uploaded replay patch checksum verification failed")

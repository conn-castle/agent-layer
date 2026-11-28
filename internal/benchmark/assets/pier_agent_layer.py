"""Pinned Pier 0.3.1 treatment adapters for the Agent Layer benchmark.

This module is materialized only into a mode-0700 benchmark staging directory.
It intentionally uploads a secret-free bundle through Pier's Docker API; native
Pier agents continue to own provider authentication and result accounting.
"""

from __future__ import annotations

import base64
import gzip
import importlib.metadata
import inspect
import io
import json
import os
import re
import shlex
import shutil
import subprocess
import tarfile
import tempfile
import urllib.error
import urllib.request
import uuid
from datetime import datetime, timezone
from pathlib import Path

from pier.agents.base import BaseAgent
from pier.agents.installed.claude_code import ClaudeCode
from pier.agents.installed.codex import Codex
from pier.agents.installed.base import BaseInstalledAgent
from pier.models.agent.install import AgentInstallSpec, InstallStep
from pier.models.agent.network import NetworkAllowlist
from pier.models.trial.paths import EnvironmentPaths
from pier.trial.trial import Trial

EXPECTED_PIER_VERSION = "0.3.1"
REMOTE_BUNDLE = "/tmp/agent-layer-benchmark"
REMOTE_WORKSPACE = "/app"
PIER_CODEX_AUTH = "/tmp/codex-secrets/auth.json"
REMOTE_CODEX_HOME = Codex._REMOTE_CODEX_HOME.as_posix()
REMOTE_PROJECT_CODEX_HOME = f"{REMOTE_WORKSPACE}/.codex"
REMOTE_CODEX_AUTH = f"{REMOTE_CODEX_HOME}/auth.json"
REMOTE_CODEX_MCP_PREFLIGHT = "/tmp/agent-layer-codex-mcp-preflight.json"
REMOTE_CLAUDE_MCP_PREFLIGHT = "/tmp/agent-layer-claude-mcp-preflight.txt"
REMOTE_ANTIGRAVITY_MCP_PREFLIGHT = "/tmp/agent-layer-antigravity-mcp-preflight.json"
REMOTE_GROK_MCP_PREFLIGHT = "/tmp/agent-layer-grok-mcp-preflight.json"
REMOTE_DISPATCH_OPTIONS_PREFLIGHT = "/tmp/agent-layer-dispatch-options-preflight.json"
REMOTE_RUNNER_DIR = "/opt/agent-layer-benchmark-runner"
REMOTE_RUNNER_STATE_DIR = "/tmp/agent-layer-benchmark-run"
REMOTE_RUNNER_CONTROL_PREFIX = "/tmp/agent-layer-benchmark-control"
REMOTE_RUNNER_TASK_FILE = f"{REMOTE_RUNNER_STATE_DIR}/task.md"
REMOTE_RUNNER_STDOUT = "custom-runner.stdout"
REMOTE_RUNNER_STDERR = "custom-runner.stderr"
RUNNER_TOKEN_ENV = "AL_BENCHMARK_RUNNER_TOKEN"
RUNNER_INLINE_CHUNK_CHARS = 61440
RUNNER_MAX_INSTALL_CHUNKS = 50
# BEGIN GENERATED PATHS
REMOTE_WORKING = f"{REMOTE_WORKSPACE}/.agent-layer/working"
REMOTE_RUN_DIRS = f"{REMOTE_WORKSPACE}/.agent-layer/state/runs {REMOTE_WORKSPACE}/.agent-layer/tmp/runs"
# END GENERATED PATHS
# "task" is already a derived plan artifact name in the workflow skills.
REMOTE_SPEC_FILE = f"{REMOTE_WORKING}/spec.md"
PROVIDER_WORKSPACE_PATHS = {
    "codex": (".codex",),
    "claude": (".claude", ".claude-config"),
    "grok": (".grok", ".grok-config"),
    "antigravity": (".agy", ".gemini"),
}
PROJECTED_PATHS = (
    ".gitignore AGENTS.md CLAUDE.md .github/copilot-instructions.md "
    ".agent .agents .agent-layer .codex .copilot .gemini .mcp.json "
    ".agy .claude .claude-config .grok .grok-config .vscode/mcp.json .vscode/settings.json "
    "docs/agent-layer"
)

# These URLs are immutable, versioned Linux/amd64 artifacts.  The Antigravity
# digest is published in the vendor manifest for 1.5.18.  xAI's installer
# publishes the immutable Grok artifact URL but no SHA-256 sidecar; the pinned
# digest below is the SHA-256 recorded from that vendor object on 2026-11-27.
# The Antigravity archive contains one top-level antigravity binary. The Grok
# artifact is a raw Linux/amd64 executable. Both report their pinned versions.
# Do not replace either with a channel/latest installer.
ANTIGRAVITY_LINUX_AMD64_URL = (
    "https://storage.googleapis.com/antigravity-public/antigravity-cli/"
    "1.5.18-6386224290725888/linux-x64/cli_linux_x64.tar.gz"
)
ANTIGRAVITY_LINUX_AMD64_SHA512 = (
    "ef379ec869719112f696e8c7cfddf776618712e58fc38e53df80801d6528abb4"
    "677782c7c8778f9c09c9123fa44c2c32675d228c06f2a8f7a8f4214e75f5bb26"
)
GROK_LINUX_AMD64_URL = "https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.25-linux-x86_64"
GROK_LINUX_AMD64_SHA256 = "a46d17bcd602c46135b5be2da69a081447f8c514c5ea733c5be1265bcfb62b80"
STREAM_BYTE_CAP = 16 * 1024 * 1024
ANTIGRAVITY_PROMPT_BYTE_CAP = 100 * 1024


class WorkspaceSubmission:
    """Collect one solution from the repository, including linked Git worktrees."""

    def __init__(self, workspace, excluded_paths, untracked_provider_paths=()):
        self.workspace = Path(workspace).resolve()
        self.excluded_paths = excluded_paths
        self.untracked_provider_paths = untracked_provider_paths
        self.snapshot_path = Path("/tmp/agent-layer-workspace.json")

    def git(self, *args, directory=None, env=None, input=None):
        return subprocess.check_output(
            ["git", "-C", directory or self.workspace, *args], env=env, input=input
        )

    def is_ancestor(self, base, head):
        try:
            self.git("merge-base", "--is-ancestor", base, head)
        except subprocess.CalledProcessError as error:
            if error.returncode != 1:
                raise
            return False
        return True

    def contains_tree(self, base, candidate, other):
        # A commit appearing in history does not prove its edits survived.
        # Compare the submitted trees against the same pinned task base.
        left = self.git("commit-tree", other, "-p", base, "-m", "Compare checkout").decode().strip()
        right = self.git("commit-tree", candidate, "-p", base, "-m", "Compare branch").decode().strip()
        try:
            merged = self.git("merge-tree", "--write-tree", "--no-messages", left, right).decode().strip()
        except subprocess.CalledProcessError as error:
            if error.returncode != 1:
                raise
            return False
        return merged == other

    def amended_pinned_commit(self, base, head, directory=None, ref="HEAD"):
        entries = [entry.split(b"\t", 1) for entry in self.git(
            "reflog", "show", "--format=%H%x09%gs", ref, directory=directory,
        ).splitlines()]
        rewritten = {base.encode()}
        for (older, _), (newer, action) in zip(reversed(entries[1:]), reversed(entries[:-1])):
            if older in rewritten and action.startswith(b"commit (amend):"):
                rewritten.add(newer)
        return any(self.is_ancestor(commit.decode(), head) for commit in rewritten - {base.encode()})

    def changed_paths(self, base, tree):
        return set(self.git("diff", "--no-renames", "--name-only", "-z", base, tree).split(b"\0")) - {b""}

    def changed_lines(self, base, tree, path):
        patch = self.git("--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv",
                         "--no-color", "--no-renames", "--unified=0", "--inter-hunk-context=0",
                         base, tree, "--", os.fsdecode(path))
        spans = []
        for start, length in re.findall(rb"^@@ -(\d+)(?:,(\d+))? \+\d+(?:,\d+)? @@", patch, re.MULTILINE):
            start, length = int(start), int(length or b"1")
            # Odd positions represent insertion points between base lines.
            spans.append((2 * start, 2 * (start + length - 1)) if length else (2 * start + 1,) * 2)
        return spans

    def retains_changes(self, base, candidate, final_tree):
        paths = self.changed_paths(base, candidate)
        if not paths <= self.changed_paths(base, final_tree):
            return False
        for path in sorted(paths):
            actual = self.changed_lines(base, final_tree, path)
            if any(not any(lo <= start and end <= hi for lo, hi in actual)
                   for start, end in self.changed_lines(base, candidate, path)):
                return False
        return True

    def integrated_history(self, base, candidate, tips, head):
        if any(self.is_ancestor(tip, head) for tip in tips):
            return True
        earlier = self.git("log", "--first-parent", "--format=%T", f"{base}..{head}").decode().splitlines()
        return any(candidate == tree or self.contains_tree(base, candidate, tree) for tree in earlier)

    def worktrees(self):
        for record in self.git("worktree", "list", "--porcelain", "-z").split(b"\0\0"):
            if record.startswith(b"worktree "):
                directory = Path(os.fsdecode(record.split(b"\0", 1)[0][9:]))
                if (directory / ".git").exists():
                    yield directory.resolve()

    def branch_refs(self):
        output = self.git("for-each-ref", "--format=%(objectname)%09%(refname)", "refs/heads")
        return [os.fsdecode(line).split("\t", 1) for line in output.splitlines()]

    def snapshot(self):
        self.git("config", "user.email", "benchmark@local.invalid")
        self.git("config", "user.name", "Agent Layer Benchmark")
        self.git("config", "core.logAllRefUpdates", "true")
        base = self.git("rev-parse", "HEAD").decode().strip()
        if "refs/heads/main" not in self.git("for-each-ref", "--format=%(refname)", "refs/heads").decode().splitlines():
            self.git("branch", "main", base)
        # The verifier already has the task image's untracked fixtures.
        untracked = self.git("ls-files", "--others", "-z")
        self.snapshot_path.write_text(json.dumps({
            "base": base,
            "branches": sorted({tip for tip, _ in self.branch_refs()}),
            "untracked": [os.fsdecode(path) for path in untracked.split(b"\0") if path],
        }))

    def check_git_support(self):
        base = self.git("rev-parse", "HEAD").decode().strip()
        self.git("merge-tree", "--write-tree", "--no-messages", base, base)
        self.git("reflog", "show", "--format=%H%x09%gs", "HEAD")
        for option in ("--no-assume-unchanged", "--no-skip-worktree"):
            self.git("update-index", option, "-z", "--stdin", input=b"")

    def refresh_index(self, directory, env, nested):
        entries = self.git("ls-files", "-v", "-z", directory=directory, env=env)
        assumed, skipped = [], []
        for entry in entries.split(b"\0"):
            tag, path = entry[:1], entry[2:]
            if tag.islower():
                assumed.append(path)
            # Keep omitted sparse paths out of the refresh.
            if tag.upper() == b"S" and os.path.lexists(directory / os.fsdecode(path)):
                skipped.append(path)
        for option, paths in (("--no-assume-unchanged", assumed), ("--no-skip-worktree", skipped)):
            if paths:
                self.git("update-index", option, "-z", "--stdin", directory=directory, env=env,
                         input=b"\0".join(paths) + b"\0")
        exclusions = [f":(exclude,literal){path}" for path in (*self.excluded_paths, *nested)]
        self.git("-c", "core.fsmonitor=false", "-c", "core.ignorestat=false",
                 "add", "-A", "--", ".", *exclusions, directory=directory, env=env)

    def candidate_tree(self, base, source, preexisting, provider_tracked, directory=None, nested=()):
        with tempfile.TemporaryDirectory() as temporary:
            index = Path(temporary) / "index"
            env = {**os.environ, "GIT_INDEX_FILE": str(index)}
            if directory is not None:
                original_index = Path(os.fsdecode(self.git(
                    "rev-parse", "--path-format=absolute", "--git-path", "index", directory=directory,
                ).rstrip(b"\n")))
                if original_index.is_file():
                    shutil.copyfile(original_index, index)
            if not index.exists():
                self.git("read-tree", source, directory=directory, env=env)
            if directory is not None:
                self.refresh_index(directory, env, nested)
            indexed = self.git("ls-files", "--cached", "-z", directory=directory, env=env)
            indexed = {os.fsdecode(path) for path in indexed.split(b"\0") if path}
            reset_paths = preexisting & indexed
            if self.untracked_provider_paths:
                provider_paths = self.git("ls-files", "--cached", "-z", "--",
                                          *self.untracked_provider_paths, directory=directory, env=env)
                reset_paths.update(os.fsdecode(path) for path in provider_paths.split(b"\0")
                                   if path and path not in provider_tracked)
            reset_paths = [*self.excluded_paths, *sorted(reset_paths)]
            if reset_paths:
                paths = Path(temporary) / "paths"
                paths.write_bytes(b"\0".join(os.fsencode(path) for path in reset_paths) + b"\0")
                self.git("--literal-pathspecs", "reset", "-q", base,
                         f"--pathspec-from-file={paths}", "--pathspec-file-nul",
                         directory=directory, env=env)
            return self.git("write-tree", directory=directory, env=env).decode().strip()

    def record_candidates(self, base, candidates, conflicts):
        if conflicts is None:
            return
        destination = Path(conflicts)
        destination.mkdir(parents=True, exist_ok=True)
        for tree in candidates:
            (destination / f"{tree}.patch").write_bytes(self.git("diff", "--binary", base, tree))
        (destination / "sources.json").write_text(json.dumps(candidates, indent=2) + "\n")

    def compare_descendants(self, base, candidates, committed_tips, checkouts, conflicts):
        replacements = {}
        for tree, tips in committed_tips.items():
            for head, final_tree, source in checkouts:
                if tree == final_tree or not self.integrated_history(base, tree, tips, head):
                    continue
                if self.retains_changes(base, tree, final_tree):
                    replacements.setdefault(tree, set()).add(final_tree)
                    continue
                competing = {**candidates}
                if final_tree not in competing:
                    competing[final_tree] = [source]
                self.record_candidates(base, competing, conflicts)
                raise RuntimeError(f"multiple different benchmark submissions after a revert in {source}")
        # Keep cycles as competing candidates unless a checkout actually
        # supersedes all of them.
        final_trees = set(candidates) - replacements.keys()
        while True:
            superseded = {tree for tree, successors in replacements.items() if successors & final_trees}
            if superseded <= final_trees:
                return final_trees & replacements.keys()
            final_trees.update(superseded)

    def collect(self, conflicts=None):
        snapshot = json.loads(self.snapshot_path.read_text())
        base = snapshot["base"]
        baseline_tree = self.git("rev-parse", f"{base}^{{tree}}").decode().strip()
        worktrees = set(self.worktrees()) | {self.workspace}
        preexisting = set(snapshot["untracked"])
        original_branches = set(snapshot["branches"])
        provider_tracked = set()
        if self.untracked_provider_paths:
            provider_tracked = set(self.git("ls-tree", "-r", "--name-only", "-z", base, "--",
                                            *self.untracked_provider_paths).split(b"\0"))
        candidates = {}
        working_changes = set()
        committed_tips = {}
        checkouts = []
        root_head = ""
        for directory in sorted(worktrees):
            try:
                head = self.git("rev-parse", "--verify", "--quiet", "HEAD", directory=directory).decode().strip()
            except subprocess.CalledProcessError as error:
                if error.returncode != 1:
                    raise
                if self.git("status", "--porcelain", "-z", directory=directory):
                    raise RuntimeError(f"benchmark checkout has changes without a Git commit: {directory}")
                continue
            if directory == self.workspace:
                root_head = head
            nested = [str(path.relative_to(directory)) for path in worktrees
                      if path != directory and directory in path.parents]
            tree = self.candidate_tree(base, head, preexisting, provider_tracked, directory, nested)
            committed = self.candidate_tree(base, head, preexisting, provider_tracked)
            if not self.is_ancestor(base, head):
                if self.is_ancestor(head, base) and tree == committed:
                    continue
                if head in original_branches or not self.amended_pinned_commit(base, head, directory):
                    self.record_candidates(base, {tree: [str(directory)]}, conflicts)
                    raise RuntimeError(f"benchmark checkout is outside the pinned task history: {directory}")
            checkouts.append((head, tree, str(directory)))
            if tree == baseline_tree:
                continue
            if tree != committed:
                working_changes.add(tree)
            else:
                committed_tips.setdefault(tree, set()).add(head)
            candidates.setdefault(tree, []).append(str(directory))
        checked_out = {head for head, _, _ in checkouts}
        for tip, ref in self.branch_refs():
            if tip in original_branches or tip in checked_out:
                continue
            if not self.is_ancestor(base, tip) and not self.amended_pinned_commit(base, tip, ref=ref):
                continue
            tree = self.candidate_tree(base, tip, preexisting, provider_tracked)
            if tree != baseline_tree:
                candidates.setdefault(tree, []).append(tip)
                committed_tips.setdefault(tree, set()).add(tip)
        clean_tips = {tree: tips for tree, tips in committed_tips.items() if tree not in working_changes}
        superseded = self.compare_descendants(base, candidates, clean_tips, checkouts, conflicts)
        for tree in superseded:
            del candidates[tree]
        for candidate in sorted(set(candidates) - working_changes):
            if any(self.contains_tree(base, candidate, other) for other in candidates if other != candidate):
                del candidates[candidate]
        if len(candidates) > 1:
            self.record_candidates(base, candidates, conflicts)
            sources = [source for group in candidates.values() for source in group]
            raise RuntimeError(f"multiple different benchmark submissions: {', '.join(sources)}")
        tree = next(iter(candidates), baseline_tree)
        if root_head and tree == self.git("rev-parse", f"{root_head}^{{tree}}").decode().strip():
            return
        commit = self.git("commit-tree", tree, "-p", base, "-m", "Complete benchmark task").decode().strip()
        # DeepSWE exports from HEAD. Leave the worktree and branch refs intact.
        self.git("update-ref", "--no-deref", "HEAD", commit, root_head)

    def digest(self, destination, require_changes):
        import hashlib

        base = json.loads(self.snapshot_path.read_text())["base"]
        patch = self.git("diff", "--binary", base, "HEAD")
        if require_changes and not patch:
            raise RuntimeError("benchmark preflight did not collect the linked worktree patch")
        Path(destination).write_text(hashlib.sha256(patch).hexdigest() + "\n")


def _agent_layer_mcp_launcher_jq(server: str) -> str:
    """Return a jq predicate accepting the Agent Dispatch server at `server`.

    Sync writes either `al dispatch mcp-server` or the rooted /bin/sh launcher.
    The rooted launcher must enter the container workspace and must not select
    a host development executable; its trailing installed-entry arguments vary
    by host, so they are not checked.
    """
    return (
        f'(({server}.command == "al" and {server}.args == ["dispatch", "mcp-server"]) or '
        f'({server}.command == "/bin/sh" and {server}.args[0] == "-c" and '
        f'({server}.args[1] | contains("exec al dispatch mcp-server")) and '
        f'{server}.args[2] == "agent-layer-mcp" and '
        f'{server}.args[3] == {json.dumps(REMOTE_WORKSPACE)} and '
        f'({server}.args[4] // "") == ""))'
    )


# jq programs that accept the Agent Dispatch entry in each preflight document:
# Codex `mcp get --json`, a Claude or Antigravity MCP config file, and Grok
# `mcp list --json`. None contains a single quote, so each fits in one
# single-quoted shell word.
AGENT_LAYER_MCP_PREFLIGHT_JQ = {
    "codex": (
        '.enabled == true and .transport.type == "stdio" and '
        '((["CODEX_HOME", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", '
        '"http_proxy", "https_proxy", "no_proxy"] - (.transport.env_vars // [])) | length == 0) and '
        f'(.transport as $s | {_agent_layer_mcp_launcher_jq("$s")})'
    ),
    "file": f'.mcpServers["agent-layer"] as $s | {_agent_layer_mcp_launcher_jq("$s")}',
    "grok": (
        'any(.[]?; (.name // .id) == "agent-layer" and '
        '({command: (.command // .transport.command // ""), args: (.args // .transport.args)} as $s | '
        f'{_agent_layer_mcp_launcher_jq("$s")}))'
    ),
}


def _pin_single_verifier_attempt() -> None:
    """Remove Pier's unconditional retry for an exhausted verifier timeout."""
    version = importlib.metadata.version("datacurve-pier")
    if version != EXPECTED_PIER_VERSION:
        raise RuntimeError(
            f"Agent Layer benchmark adapter requires Pier {EXPECTED_PIER_VERSION}, got {version}"
        )
    retrying = Trial._verify_with_retry
    single_attempt = getattr(retrying, "__wrapped__", None)
    if single_attempt is None or getattr(single_attempt, "__name__", "") != "_verify_with_retry":
        raise RuntimeError("Pier verifier retry contract no longer matches the pinned adapter")
    Trial._verify_with_retry = single_attempt


_pin_single_verifier_attempt()


def validate_mcp_initialize_response(
    payload: str, content_type: str, requested_protocol_version: str
) -> None:
    """Require a complete MCP InitializeResult, not merely a JSON-RPC 2xx reply."""
    media_type = content_type.split(";", 1)[0].strip().lower()
    if media_type == "text/event-stream":
        data_lines = []
        for line in payload.splitlines():
            if not line:
                if data_lines:
                    break
                continue
            if line.startswith("data:"):
                data_lines.append(line[5:].lstrip())
        if not data_lines:
            raise RuntimeError("SSE MCP initialize response contained no data event")
        payload = "\n".join(data_lines)
    elif media_type != "application/json":
        raise RuntimeError(f"unsupported HTTP MCP initialize response content type {content_type!r}")
    try:
        response = json.loads(payload)
    except json.JSONDecodeError as error:
        raise RuntimeError("HTTP MCP initialize response is not JSON-RPC") from error
    if not isinstance(response, dict) or response.get("jsonrpc") != "2.0":
        raise RuntimeError("HTTP MCP initialize response is not a JSON-RPC object")
    if "error" in response:
        raise RuntimeError("HTTP MCP initialize response contained an error")
    if response.get("id") != 1 or "result" not in response:
        raise RuntimeError("HTTP MCP initialize response did not match request id 1 with a result")
    result = response["result"]
    if not isinstance(result, dict):
        raise RuntimeError("HTTP MCP initialize result is not an object")
    protocol_version = result.get("protocolVersion")
    if protocol_version != requested_protocol_version:
        raise RuntimeError(
            f"HTTP MCP initialize result protocolVersion {protocol_version!r} does not match "
            f"requested {requested_protocol_version!r}"
        )
    if not isinstance(result.get("capabilities"), dict):
        raise RuntimeError("HTTP MCP initialize result has no capabilities object")
    server_info = result.get("serverInfo")
    if not isinstance(server_info, dict):
        raise RuntimeError("HTTP MCP initialize result has no serverInfo object")
    for key in ("name", "version"):
        if not isinstance(server_info.get(key), str) or not server_info[key].strip():
            raise RuntimeError(f"HTTP MCP initialize serverInfo has no {key}")


def _set_response_read_timeout(response, remaining_seconds: float) -> None:
    """Tighten urllib's socket timeout so each read shares one total deadline."""
    # urllib's HTTPResponse exposes this socket chain on the CPython versions
    # used in Pier. Keep the best-effort traversal isolated for offline fakes.
    socket = getattr(getattr(getattr(response, "fp", None), "raw", None), "_sock", None)
    if socket is not None and hasattr(socket, "settimeout"):
        socket.settimeout(remaining_seconds)


def read_mcp_initialize_response(
    response,
    content_type: str,
    requested_protocol_version: str,
    *,
    deadline_seconds: float = 15,
    byte_cap: int = 1024 * 1024,
    event_cap: int = 128,
    monotonic=None,
) -> str:
    """Read one HTTP/SSE initialize reply under one deadline and finite bounds."""
    if monotonic is None:
        from time import monotonic
    if deadline_seconds <= 0 or byte_cap <= 0 or event_cap <= 0:
        raise RuntimeError("invalid MCP initialize response bounds")
    media_type = content_type.split(";", 1)[0].strip().lower()
    started = monotonic()

    def remaining() -> float:
        seconds = deadline_seconds - (monotonic() - started)
        if seconds <= 0:
            raise RuntimeError(f"HTTP MCP initialize response exceeded {deadline_seconds:g} second deadline")
        _set_response_read_timeout(response, seconds)
        return seconds

    if media_type == "application/json":
        remaining()
        payload = response.read(byte_cap + 1)
        remaining()
        if len(payload) > byte_cap:
            raise RuntimeError(f"HTTP MCP initialize response exceeds {byte_cap} byte limit")
        decoded = payload.decode("utf-8")
        validate_mcp_initialize_response(decoded, "application/json", requested_protocol_version)
        return decoded
    if media_type != "text/event-stream":
        raise RuntimeError(f"unsupported HTTP MCP initialize response content type {content_type!r}")

    total_bytes = 0
    completed_events = 0
    data_lines = []
    while True:
        remaining()
        line = response.readline(byte_cap - total_bytes + 1)
        remaining()
        if not line:
            if data_lines:
                payload = "\n".join(data_lines)
                validate_mcp_initialize_response(payload, "application/json", requested_protocol_version)
                return payload
            raise RuntimeError("SSE MCP initialize response contained no data event")
        total_bytes += len(line)
        if total_bytes > byte_cap:
            raise RuntimeError(f"HTTP MCP initialize response exceeds {byte_cap} byte limit")
        try:
            text = line.decode("utf-8")
        except UnicodeDecodeError as error:
            raise RuntimeError("SSE MCP initialize response is not UTF-8") from error
        if text in ("\n", "\r\n"):
            completed_events += 1
            if completed_events > event_cap:
                raise RuntimeError(f"SSE MCP initialize response exceeds {event_cap} events")
            if data_lines:
                payload = "\n".join(data_lines)
                validate_mcp_initialize_response(payload, "application/json", requested_protocol_version)
                return payload
            continue
        if text.startswith("data:"):
            data_lines.append(text[5:].lstrip().rstrip("\r\n"))


class _AgentLayerTreatment:
    """Install only the declared bundle before the native agent executes."""

    def __init__(
        self,
        *args,
        treatment_bundle: str = "",
        treatment_mode: str = "bare",
        treatment_agent: str,
        treatment_model: str,
        treatment_reasoning_effort: str,
        required_dispatch_roles: str = "",
        credential_names: str = "",
        preflight_only: bool = False,
        codex_credentials_path: str | None = None,
        claude_credentials_path: str | None = None,
        grok_credentials_path: str | None = None,
        antigravity_credentials_path: str | None = None,
        **kwargs,
    ):
        try:
            version = importlib.metadata.version("datacurve-pier")
        except importlib.metadata.PackageNotFoundError as error:
            raise RuntimeError("Pier package metadata is unavailable") from error
        if version != EXPECTED_PIER_VERSION:
            raise RuntimeError(f"Agent Layer benchmark adapter requires Pier {EXPECTED_PIER_VERSION}, got {version}")
        self._treatment_bundle = Path(treatment_bundle) if treatment_bundle else None
        self._treatment_mode = treatment_mode
        self._treatment_agent = treatment_agent
        self._treatment_model = treatment_model
        self._treatment_reasoning_effort = treatment_reasoning_effort
        self._preflight_only = preflight_only
        self._codex_credentials_path = Path(codex_credentials_path) if codex_credentials_path else None
        self._claude_credentials_path = Path(claude_credentials_path) if claude_credentials_path else None
        self._grok_credentials_path = Path(grok_credentials_path) if grok_credentials_path else None
        self._antigravity_credentials_path = (
            Path(antigravity_credentials_path) if antigravity_credentials_path else None
        )
        self._required_dispatch_roles = [role for role in required_dispatch_roles.split(",") if role]
        self._credential_names = [name for name in credential_names.split(",") if name]
        self._credential_env = {}
        for name in self._credential_names:
            value = os.environ.get(name)
            if not value:
                raise RuntimeError(f"Configured MCP credential {name} is unavailable")
            self._credential_env[name] = value
        self._dispatch_config = None
        self._runner_dir: Path | None = None
        if treatment_mode == "bare":
            if treatment_bundle or self._required_dispatch_roles or self._credential_names:
                raise RuntimeError("Bare benchmark adapter received treatment state")
            super().__init__(*args, **kwargs)
            return
        if self._treatment_bundle is None or not self._treatment_bundle.is_dir():
            raise RuntimeError("Agent Layer benchmark treatment bundle is missing")
        if treatment_mode not in {"instructions-only", "instructions-and-skills", "custom-runner"}:
            raise RuntimeError(f"Unsupported Agent Layer benchmark treatment mode: {treatment_mode}")
        if treatment_agent not in {"claude", "codex", "antigravity", "grok"} or not treatment_model or not treatment_reasoning_effort:
            raise RuntimeError("Agent Layer benchmark workflow target is incomplete")
        if treatment_mode in {"instructions-and-skills", "custom-runner"}:
            try:
                self._dispatch_config = json.loads(
                    (self._treatment_bundle / "dispatch-targets.json").read_text(encoding="utf-8")
                )
            except (OSError, json.JSONDecodeError) as error:
                raise RuntimeError("Agent Layer benchmark dispatch targets are unavailable") from error
            if self._dispatch_config.get("schema") != "agent-layer-benchmark-dispatch-v2":
                raise RuntimeError("Agent Layer benchmark dispatch target schema is invalid")
        if treatment_mode == "custom-runner":
            if self._required_dispatch_roles:
                raise RuntimeError("Agent Layer custom-runner mode does not accept required_dispatch_roles")
            runner_dir = self._treatment_bundle / "runner"
            if not runner_dir.is_dir() or not (runner_dir / "run").is_file():
                raise RuntimeError("Agent Layer custom-runner bundle is missing runner/run")
            self._runner_dir = runner_dir
        super().__init__(*args, **kwargs)

    def _build_custom_runner_archive_b64(self) -> tuple[str, bool]:
        """Pack runner/ deterministically for root-owned Dockerfile materialization."""
        if self._runner_dir is None or not self._runner_dir.is_dir():
            raise RuntimeError("Agent Layer custom-runner directory is missing")
        dirs: list[Path] = []
        files: list[Path] = []
        for path in self._runner_dir.rglob("*"):
            if path.is_symlink():
                raise RuntimeError(f"Custom runner contains non-regular file: {path.relative_to(self._runner_dir)}")
            if path.is_dir():
                dirs.append(path)
            elif path.is_file():
                files.append(path)
            else:
                raise RuntimeError(f"Custom runner contains non-regular file: {path.relative_to(self._runner_dir)}")
        dirs.sort(key=lambda item: item.relative_to(self._runner_dir).as_posix())
        files.sort(key=lambda item: item.relative_to(self._runner_dir).as_posix())
        buffer = io.BytesIO()
        with gzip.GzipFile(filename="", mode="wb", fileobj=buffer, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as archive:
                for path in dirs:
                    info = tarfile.TarInfo(name=path.relative_to(self._runner_dir).as_posix())
                    info.type = tarfile.DIRTYPE
                    info.mtime = 0
                    info.uid = 0
                    info.gid = 0
                    info.uname = "root"
                    info.gname = "root"
                    info.mode = 0o755
                    archive.addfile(info)
                for path in files:
                    rel = path.relative_to(self._runner_dir).as_posix()
                    data = path.read_bytes()
                    info = tarfile.TarInfo(name=rel)
                    info.size = len(data)
                    info.mtime = 0
                    info.uid = 0
                    info.gid = 0
                    info.uname = "root"
                    info.gname = "root"
                    is_exec = rel in {"run", "setup"} or bool(path.stat().st_mode & 0o111)
                    info.mode = 0o755 if is_exec else 0o644
                    archive.addfile(info, io.BytesIO(data))
        encoded = base64.b64encode(buffer.getvalue()).decode("ascii")
        has_setup = (self._runner_dir / "setup").is_file()
        return encoded, has_setup

    def _custom_runner_install_steps(self) -> list[InstallStep]:
        """Build root InstallSteps that materialize runner/ and execute optional setup."""
        encoded, has_setup = self._build_custom_runner_archive_b64()
        chunks = [
            encoded[offset : offset + RUNNER_INLINE_CHUNK_CHARS]
            for offset in range(0, len(encoded), RUNNER_INLINE_CHUNK_CHARS)
        ]
        if len(chunks) > RUNNER_MAX_INSTALL_CHUNKS:
            raise RuntimeError(
                f"Compressed custom-runner directory requires {len(chunks)} Dockerfile chunks "
                f"(maximum {RUNNER_MAX_INSTALL_CHUNKS}); install large binaries or dependencies "
                "inside runner/setup instead of bundling them"
            )
        exec_paths = f"{REMOTE_RUNNER_DIR}/run" + (f" {REMOTE_RUNNER_DIR}/setup" if has_setup else "")
        steps: list[InstallStep] = []
        if len(chunks) == 1:
            steps.append(
                InstallStep(
                    user="root",
                    run=(
                        f"set -eu; rm -rf {REMOTE_RUNNER_DIR} && mkdir -p {REMOTE_RUNNER_DIR} && "
                        f"printf '%s' '{chunks[0]}' | base64 -d | tar -xzf - -C {REMOTE_RUNNER_DIR} && "
                        f"chown -R root:root {REMOTE_RUNNER_DIR} && "
                        f"chmod -R a+rX,go-w {REMOTE_RUNNER_DIR} && "
                        f"chmod 0755 {exec_paths}"
                    ),
                )
            )
        else:
            parts_dir = "/tmp/agent-layer-runner-parts"
            for index, chunk in enumerate(chunks):
                prefix = f"rm -rf {parts_dir} && mkdir -p {parts_dir} && " if index == 0 else ""
                steps.append(
                    InstallStep(
                        user="root",
                        run=f"set -eu; {prefix}printf '%s' '{chunk}' > {parts_dir}/{index:04d}",
                    )
                )
            steps.append(
                InstallStep(
                    user="root",
                    run=(
                        f"set -eu; rm -rf {REMOTE_RUNNER_DIR} && mkdir -p {REMOTE_RUNNER_DIR} && "
                        f"cat {parts_dir}/* | base64 -d | tar -xzf - -C {REMOTE_RUNNER_DIR} && "
                        f"rm -rf {parts_dir} && "
                        f"chown -R root:root {REMOTE_RUNNER_DIR} && "
                        f"chmod -R a+rX,go-w {REMOTE_RUNNER_DIR} && "
                        f"chmod 0755 {exec_paths}"
                    ),
                )
            )
        if has_setup:
            # Build-time setup intentionally runs as root before runtime egress
            # proxy lockdown and without credential_names/secrets.
            steps.append(
                InstallStep(
                    user="root",
                    run=f"set -eu; cd {REMOTE_RUNNER_DIR} && {REMOTE_RUNNER_DIR}/setup",
                )
            )
        return steps

    def _with_custom_runner_install_steps(self, spec: AgentInstallSpec) -> AgentInstallSpec:
        if self._treatment_mode != "custom-runner":
            return spec
        return spec.model_copy(update={"steps": [*spec.steps, *self._custom_runner_install_steps()]})

    def install_spec(self) -> AgentInstallSpec:
        return self._with_custom_runner_install_steps(super().install_spec())

    def _record_provider_checkpoint(self, context=None) -> None:
        """Publish agent completion before Pier starts pre-artifacts/verification."""
        if not getattr(self, "_provider_completed", False) or self._preflight_only:
            return
        self.logs_dir.mkdir(parents=True, exist_ok=True)
        path = self.logs_dir / "provider-checkpoint.json"
        temporary = path.with_suffix(".tmp")

        completed_at = datetime.now(timezone.utc).isoformat()
        if path.is_file():
            try:
                existing = json.loads(path.read_text(encoding="utf-8"))
                if existing.get("schema") == "agent-layer-provider-checkpoint-v1" and existing.get("completed_at"):
                    completed_at = existing["completed_at"]
            except (OSError, json.JSONDecodeError):
                # Replace malformed advisory state atomically. The host still
                # validates the checkpoint before treating it as authoritative.
                pass
        agent_result = context.model_dump(mode="json") if context is not None else {}
        temporary.write_text(
            json.dumps(
                {
                    "schema": "agent-layer-provider-checkpoint-v1",
                    "completed_at": completed_at,
                    "agent_result": agent_result,
                },
                sort_keys=True,
            )
            + "\n",
            encoding="utf-8",
        )
        temporary.replace(path)

    async def _stage_treatment(self, environment):
        if self._treatment_mode == "bare":
            return
        await environment.upload_dir(self._treatment_bundle, REMOTE_BUNDLE)
        if self._treatment_mode != "custom-runner":
            if self._codex_credentials_path:
                if not self._codex_credentials_path.is_file():
                    raise RuntimeError("Codex benchmark credential file is missing")
                await self.exec_as_agent(
                    environment,
                    command=f"mkdir -p {Path(PIER_CODEX_AUTH).parent}",
                )
                await environment.upload_file(self._codex_credentials_path, PIER_CODEX_AUTH)
            if self._claude_credentials_path:
                if not self._claude_credentials_path.is_file():
                    raise RuntimeError("Claude benchmark credential file is missing")
                await environment.upload_file(
                    self._claude_credentials_path,
                    str(EnvironmentPaths.agent_dir / "sessions" / ".credentials.json"),
                )
        install = (
            f"mkdir -p {REMOTE_WORKSPACE}/docs {REMOTE_WORKING} "
            f"&& test ! -f {REMOTE_BUNDLE}/AGENTS.md || cp -a {REMOTE_BUNDLE}/AGENTS.md {REMOTE_WORKSPACE}/AGENTS.md "
            f"&& test ! -d {REMOTE_BUNDLE}/docs/agent-layer || cp -a {REMOTE_BUNDLE}/docs/agent-layer {REMOTE_WORKSPACE}/docs/agent-layer"
        )
        # Every study mode carries its normal secret-free projection.  Config
        # (including MCP and permissions), instructions, and skills must not
        # disappear merely because this experiment does not use dispatch.
        install += (
            f" && cp -a {REMOTE_BUNDLE}/.agent-layer/. {REMOTE_WORKSPACE}/.agent-layer/ "
            f"&& test ! -d {REMOTE_BUNDLE}/.agents || cp -a {REMOTE_BUNDLE}/.agents {REMOTE_WORKSPACE}/.agents "
            f"&& for path in .codex .claude .copilot .gemini .mcp.json .vscode; do "
            f"test ! -e {REMOTE_BUNDLE}/\"$path\" || cp -a {REMOTE_BUNDLE}/\"$path\" {REMOTE_WORKSPACE}/\"$path\"; done "
        )
        await self.exec_as_agent(
            environment,
            command=install,
        )

    async def _snapshot_workspace(self, environment):
        """Preserve adapter-owned paths and the task image's untracked baseline."""
        await self._workspace_submission(environment, "snapshot()")
        if self._preflight_only:
            await self._workspace_submission(environment, "check_git_support()")
        if self._treatment_mode == "bare":
            return
        preserve = (
            "set -e; mkdir -p /tmp/agent-layer-original && "
            f"cd {REMOTE_WORKSPACE} && "
            f"for path in {PROJECTED_PATHS}; do "
            "key=$(printf '%s' \"$path\" | tr / _); "
            "if test -e \"$path\" || test -L \"$path\"; then "
            "mkdir -p \"/tmp/agent-layer-original/$key\" && cp -a \"$path\" \"/tmp/agent-layer-original/$key/value\"; "
            "else : > \"/tmp/agent-layer-original/$key.absent\"; fi; done"
        )
        await self.exec_as_agent(environment, command=preserve)
        await self._stage_treatment(environment)
        # Agent Layer resolves configuration placeholders from its normal .env
        # boundary. Upload only the declared names from Pier's child environment
        # before sync; projected-path restoration and host-side sanitization keep
        # these values out of submitted patches and preserved evidence.
        if self._credential_env:
            temporary = None
            try:
                with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as stream:
                    temporary = stream.name
                    for name in self._credential_names:
                        stream.write(f"{name}={self._credential_env[name]}\n")
                os.chmod(temporary, 0o600)
                await environment.upload_file(
                    Path(temporary),
                    f"{REMOTE_WORKSPACE}/.agent-layer/.env",
                )
            finally:
                if temporary:
                    Path(temporary).unlink(missing_ok=True)
        has_dispatch_policy = self._treatment_mode in {"instructions-and-skills", "custom-runner"}
        if not has_dispatch_policy:
            # Runtime installation is not a skill feature. Config-only and
            # instructions-only projections can contain normal MCP servers.
            await self.exec_as_root(
                environment,
                command=(
                    f"cp {REMOTE_BUNDLE}/.agent-layer/bin/al-linux-* /usr/local/bin/al "
                    "&& chown root:root /usr/local/bin/al && chmod 0755 /usr/local/bin/al"
                ),
            )
            if self._treatment_agent == "codex":
                await self.exec_as_agent(
                    environment,
                    command=(
                        f"rm -rf {REMOTE_PROJECT_CODEX_HOME} {REMOTE_CODEX_HOME} "
                        f"&& mkdir -p {REMOTE_PROJECT_CODEX_HOME} "
                        f"&& ln -s {REMOTE_PROJECT_CODEX_HOME} {REMOTE_CODEX_HOME}"
                    ),
                )
            await self.exec_as_agent(
                environment,
                command=f"cd {REMOTE_WORKSPACE} && /usr/local/bin/al sync",
            )
        if has_dispatch_policy:
            role_targets = [
                *self._dispatch_config["plan_reviewers"],
                self._dispatch_config["implementer"],
                self._dispatch_config["code_reviewer"],
            ]
            unique_targets = list({
                (target["agent"], target["model"], target["reasoning_effort"]): target
                for target in role_targets
            }.values())
            constraints = base64.b64encode(
                json.dumps(
                    {"targets": unique_targets},
                    sort_keys=True,
                ).encode("utf-8")
            ).decode("ascii")
            await self.exec_as_root(
                environment,
                command=(
                    f"cp {REMOTE_BUNDLE}/.agent-layer/bin/al-linux-* /usr/local/bin/al-real "
                    f"&& cp {REMOTE_BUNDLE}/adapter/al_dispatch_gate.py /usr/local/bin/al "
                    f"&& printf '%s' '{constraints}' | base64 -d "
                    "> /etc/agent-layer-benchmark-dispatch.json "
                    "&& chown root:root /usr/local/bin/al-real /usr/local/bin/al "
                    "/etc/agent-layer-benchmark-dispatch.json "
                    "&& chmod 0755 /usr/local/bin/al-real /usr/local/bin/al "
                    "&& chmod 0644 /etc/agent-layer-benchmark-dispatch.json"
                ),
            )
            # Native client configuration is generated, not shipped in the
            # bundle. Without this sync the coordinator's client never receives
            # the built-in Agent Dispatch MCP server or its permission
            # allowlist, and the treatment arm silently loses dispatch.
            if self._treatment_agent == "codex":
                # Pier uses /tmp/codex-home while Agent Layer stages /app/.codex.
                # Point both paths to the same config, auth and session store.
                await self.exec_as_agent(
                    environment,
                    command=(
                        f"rm -rf {REMOTE_PROJECT_CODEX_HOME} {REMOTE_CODEX_HOME} "
                        f"&& mkdir -p {REMOTE_PROJECT_CODEX_HOME} "
                        f"&& ln -s {REMOTE_PROJECT_CODEX_HOME} {REMOTE_CODEX_HOME}"
                    ),
                )
            await self.exec_as_agent(
                environment,
                command=f"cd {REMOTE_WORKSPACE} && /usr/local/bin/al-real sync",
            )
            if self._treatment_mode == "instructions-and-skills":
                if self._treatment_agent == "codex":
                    # Link Pier's credential into the shared home and fail before
                    # the paid coordinator starts if it is unavailable.
                    await self.exec_as_agent(
                        environment,
                        command=(
                            f"if ! test -r {PIER_CODEX_AUTH}; then "
                            "echo 'Codex benchmark dispatch credential is unavailable' >&2; exit 1; fi "
                            f"&& mkdir -p $(dirname {REMOTE_CODEX_AUTH}) "
                            f"&& ln -sfn {PIER_CODEX_AUTH} {REMOTE_CODEX_AUTH} "
                            f"&& test -r {REMOTE_CODEX_AUTH}"
                        ),
                    )
                    await self.exec_as_agent(
                        environment,
                        command=(
                            f"cd {REMOTE_WORKSPACE} && mkdir -p \"$CODEX_HOME\" && "
                            "if [ -s ~/.nvm/nvm.sh ]; then . ~/.nvm/nvm.sh; fi; "
                            f"codex mcp get agent-layer --json > {REMOTE_CODEX_MCP_PREFLIGHT} && "
                            f"jq -e '{AGENT_LAYER_MCP_PREFLIGHT_JQ['codex']}' "
                            f"{REMOTE_CODEX_MCP_PREFLIGHT} >/dev/null || "
                            f"{{ echo 'Codex Agent Dispatch MCP preflight failed' >&2; "
                            f"test ! -f {REMOTE_CODEX_MCP_PREFLIGHT} || "
                            f"cat {REMOTE_CODEX_MCP_PREFLIGHT} >&2; exit 1; }}"
                        ),
                        env=self.build_process_env(
                            {"CODEX_HOME": REMOTE_CODEX_HOME}
                        ),
                    )
                elif self._treatment_agent == "claude":
                    # Unlike Codex's configuration-only inspection, Claude's MCP
                    # command also starts the approved project server and reports
                    # its health. Require the shared project entry it reports on;
                    # its text output joins the launcher arguments with spaces, so
                    # validate the generated .mcp.json entry itself.
                    await self.exec_as_agent(
                        environment,
                        command=(
                            f"cd {REMOTE_WORKSPACE} && "
                            f"claude mcp get agent-layer > {REMOTE_CLAUDE_MCP_PREFLIGHT} && "
                            f"grep -Eq '^[[:space:]]*Status: .* Connected$' "
                            f"{REMOTE_CLAUDE_MCP_PREFLIGHT} && "
                            f"jq -e '{AGENT_LAYER_MCP_PREFLIGHT_JQ['file']}' .mcp.json >/dev/null || "
                            f"{{ echo 'Claude Agent Dispatch MCP preflight failed' >&2; "
                            "jq '.mcpServers[\"agent-layer\"]' .mcp.json >&2; "
                            f"test ! -f {REMOTE_CLAUDE_MCP_PREFLIGHT} || "
                            f"cat {REMOTE_CLAUDE_MCP_PREFLIGHT} >&2; exit 1; }}"
                        ),
                    )
                elif self._treatment_agent == "antigravity":
                    # With --gemini_dir set to the contained home, agy 1.5.18's
                    # `mcp list` reports no servers even when this file exists.
                    # Check the config that agy migrates on first launch. The
                    # protocol preflight below starts the configured server.
                    await self.exec_as_agent(
                        environment,
                        command=(
                            f"cd {REMOTE_WORKSPACE} && "
                            f"cp .agy/antigravity-cli/mcp_config.json {REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} && "
                            f"jq -e '{AGENT_LAYER_MCP_PREFLIGHT_JQ['file']}' "
                            f"{REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} >/dev/null || "
                            f"{{ echo 'Antigravity Agent Dispatch MCP preflight failed' >&2; "
                            f"test ! -f {REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} || "
                            f"cat {REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} >&2; exit 1; }}"
                        ),
                    )
                elif self._treatment_agent == "grok":
                    await self.exec_as_agent(
                        environment,
                        command=(
                            f"cd {REMOTE_WORKSPACE} && grok mcp list --json "
                            f"> {REMOTE_GROK_MCP_PREFLIGHT} && "
                            f"jq -e '{AGENT_LAYER_MCP_PREFLIGHT_JQ['grok']}' "
                            f"{REMOTE_GROK_MCP_PREFLIGHT} >/dev/null || "
                            f"{{ echo 'Grok Agent Dispatch MCP preflight failed' >&2; "
                            f"test ! -f {REMOTE_GROK_MCP_PREFLIGHT} || "
                            f"cat {REMOTE_GROK_MCP_PREFLIGHT} >&2; exit 1; }}"
                        ),
                        env=self.build_process_env({"GROK_HOME": f"{REMOTE_WORKSPACE}/.grok-config"}),
                    )
                else:
                    raise RuntimeError(f"unsupported treatment MCP provider {self._treatment_agent!r}")
            # Exercise the other side of the coordinator/dispatch boundary
            # before a paid trial: the exact bundled Agent Layer binary must
            # expose the configured target. A setup failure is infrastructure,
            # not a task result.
            provider_shell_setup = self._provider_shell_setup()
            await self.exec_as_agent(
                environment,
                command=(
                    f"{provider_shell_setup}cd {REMOTE_WORKSPACE} && /usr/local/bin/al dispatch options "
                    f"> {REMOTE_DISPATCH_OPTIONS_PREFLIGHT} && "
                    f"jq -e --arg agent '{self._treatment_agent}' "
                    "'any(.agents[]; .agent == $agent and .available == true)' "
                    f"{REMOTE_DISPATCH_OPTIONS_PREFLIGHT} >/dev/null || "
                    f"{{ echo 'Agent Dispatch target preflight failed' >&2; "
                    f"test ! -f {REMOTE_DISPATCH_OPTIONS_PREFLIGHT} || "
                    f"cat {REMOTE_DISPATCH_OPTIONS_PREFLIGHT} >&2; exit 1; }}"
                ),
            )
        await self._preflight_mcp_transports(environment)

    async def _preflight_mcp_transports(self, environment) -> None:
        """Exercise every configured transport before a paid coordinator starts."""
        # Keep the remote task-side parser byte-for-byte coupled to the
        # offline-tested function above. The HTTP response is protocol evidence,
        # not a generic connectivity probe, so a 2xx page or unrelated JSON must
        # not admit a paid task.
        script = (
            "import json, os, re, select, subprocess, sys, urllib.error, urllib.request\n"
            + inspect.getsource(validate_mcp_initialize_response)
            + inspect.getsource(_set_response_read_timeout)
            + inspect.getsource(read_mcp_initialize_response)
            + r'''
p = "/tmp/agent-layer-benchmark/mcp-preflight.json"
mcp_protocol_version = "2025-03-26"
def resolve(value):
    def replace(match):
        name = match.group(1)
        if name == "AL_REPO_ROOT": return "/app"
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

    async def _workspace_submission(self, environment, operation):
        excluded = PROJECTED_PATHS.split()
        provider_paths = ()
        if self._treatment_mode == "bare":
            excluded = [".agent-layer"]
            provider_paths = PROVIDER_WORKSPACE_PATHS[self._treatment_agent]
        script = (
            "import json, os, re, shutil, subprocess, tempfile\nfrom pathlib import Path\n"
            + inspect.getsource(WorkspaceSubmission)
            + f"\nWorkspaceSubmission({REMOTE_WORKSPACE!r}, {excluded!r}, {provider_paths!r}).{operation}\n"
        )
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(environment, command=f"printf '%s' '{encoded}' | base64 -d | python3")

    async def _collect_evidence(self, environment):
        evidence_dir = EnvironmentPaths.agent_dir / "agent-layer-dispatch"
        dispatch_sessions_dir = EnvironmentPaths.agent_dir / "sessions" / "agent-layer-dispatch"
        cancel_script = f'''import json, subprocess
from pathlib import Path

terminal = {{"completed", "failed", "cancelled", "interrupted"}}
for runs_dir in {REMOTE_RUN_DIRS.split()!r}:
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
'''
        encoded_cancel = base64.b64encode(cancel_script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(
            environment,
            command=f"printf '%s' '{encoded_cancel}' | base64 -d | python3",
        )
        if self._treatment_agent == "codex" and self._treatment_mode != "bare":
            # Pier has copied the shared session tree and removed its /tmp home
            # symlink. The physical repository-local home remains, allowing us
            # to cancel any stragglers before refreshing the captured evidence.
            # Then move Agent Dispatch sessions under a distinct prefix so Pier
            # selects only the coordinator trajectory; the normalizer still
            # walks and prices every individual session.
            await self.exec_as_agent(
                environment,
                command=(
                    "set -eu; "
                    f"sessions={EnvironmentPaths.agent_dir / 'sessions'}; "
                    "ids=/tmp/agent-layer-codex-dispatch-session-ids; "
                    f"if test -d {REMOTE_PROJECT_CODEX_HOME}/sessions; then "
                    "mkdir -p \"$sessions\"; "
                    f"cp -a {REMOTE_PROJECT_CODEX_HOME}/sessions/. \"$sessions\"/; fi; "
                    "if test -d \"$sessions\"; then "
                    f"for runs in {REMOTE_RUN_DIRS}; do test -d \"$runs\" || continue; "
                    "find \"$runs\" -mindepth 2 -maxdepth 2 -name dispatch.json "
                    "-exec jq -r '.provider_session_id // empty' {} + "
                    "; done > \"$ids\"; "
                    "sort -u \"$ids\" -o \"$ids\"; "
                    "while IFS= read -r id; do "
                    "test -n \"$id\" || continue; "
                    f"matches=$(find \"$sessions\" -path {dispatch_sessions_dir} -prune "
                    "-o -type f -name \"*$id*.jsonl\" -print); "
                    "count=$(printf '%s\n' \"$matches\" | "
                    "awk 'NF { count++ } END { print count + 0 }'); "
                    "if test \"$count\" -ne 1; then "
                    "echo \"Expected one captured Codex session for dispatch $id, found $count\" >&2; "
                    "exit 1; fi; "
                    "relative=${matches#\"$sessions\"/}; "
                    f"target={dispatch_sessions_dir}/$relative; "
                    "mkdir -p \"$(dirname \"$target\")\"; "
                    "mv \"$matches\" \"$target\"; "
                    "done < \"$ids\"; fi"
                ),
            )
        await self.exec_as_agent(
            environment,
            command=(
                f"mkdir -p {evidence_dir} && "
                f"test ! -f {REMOTE_CODEX_MCP_PREFLIGHT} || "
                f"cp {REMOTE_CODEX_MCP_PREFLIGHT} {evidence_dir}/codex-mcp-preflight.json; "
                f"test ! -f {REMOTE_CLAUDE_MCP_PREFLIGHT} || "
                f"cp {REMOTE_CLAUDE_MCP_PREFLIGHT} {evidence_dir}/claude-mcp-preflight.txt; "
                f"test ! -f {REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} || "
                f"cp {REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} {evidence_dir}/antigravity-mcp-preflight.json; "
                f"test ! -f {REMOTE_GROK_MCP_PREFLIGHT} || "
                f"cp {REMOTE_GROK_MCP_PREFLIGHT} {evidence_dir}/grok-mcp-preflight.json; "
                f"test ! -f {REMOTE_DISPATCH_OPTIONS_PREFLIGHT} || "
                f"cp {REMOTE_DISPATCH_OPTIONS_PREFLIGHT} {evidence_dir}/dispatch-options-preflight.json; "
                f"for runs in {REMOTE_RUN_DIRS}; do test -d \"$runs\" || continue; "
                "find \"$runs\" -mindepth 2 -maxdepth 2 "
                "-name dispatch.json -exec sh -c '"
                f"d=$(dirname \"$1\"); id=$(basename \"$d\"); cp \"$1\" {evidence_dir}/\"$id\".json; "
                f"test ! -f \"$d/provider.stdout\" || cp \"$d/provider.stdout\" {evidence_dir}/\"$id\".stdout"
                "' sh {} \\;; done"
            ),
        )
        if self._preflight_only:
            await self.exec_as_agent(
                environment,
                command=(
                    f"git -C {REMOTE_WORKSPACE} worktree add --detach /tmp/agent-layer-preflight-worktree HEAD && "
                    "printf 'linked worktree submission\\n' > /tmp/agent-layer-preflight-worktree/agent-layer-preflight.txt"
                ),
            )
        conflicts = str(EnvironmentPaths.agent_dir / "submission-conflicts")
        await self._workspace_submission(environment, f"collect({conflicts!r})")
        if self._treatment_mode != "bare":
            await self.exec_as_agent(
                environment,
                command=(
                    f"set -e; cd {REMOTE_WORKSPACE} && "
                    f"for path in {PROJECTED_PATHS}; do "
                    "key=$(printf '%s' \"$path\" | tr / _); rm -rf \"$path\"; "
                    "if test ! -f \"/tmp/agent-layer-original/$key.absent\"; then "
                    "mkdir -p \"$(dirname \"$path\")\" && "
                    "cp -a \"/tmp/agent-layer-original/$key/value\" \"$path\"; fi; done"
                ),
            )
        digest_path = str(EnvironmentPaths.agent_dir / "submission.sha256")
        await self._workspace_submission(environment, f"digest({digest_path!r}, {self._preflight_only!r})")

    async def _finish_run(self, environment):
        try:
            self._record_provider_checkpoint()
        finally:
            await self._collect_evidence(environment)

    async def _write_spec_file(self, environment, instruction: str) -> None:
        """Persist the verbatim task text so workflow skills can cite it exactly."""
        encoded = base64.b64encode(instruction.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(
            environment,
            command=(
                f"mkdir -p {REMOTE_WORKING} && "
                f"printf '%s' '{encoded}' | base64 -d > {REMOTE_SPEC_FILE}"
            ),
        )

    def _workflow_instruction(self, instruction: str) -> str:
        template = (self._treatment_bundle / "workflow-prompt.md").read_text(encoding="utf-8")
        if template.count("{{task}}") != 1:
            raise RuntimeError("Agent Layer benchmark workflow prompt must contain exactly one {{task}} placeholder")
        rendered = template.replace("{{task}}", instruction)
        if not self._required_dispatch_roles:
            return rendered
        describe = lambda target, role: (
            f"agent={target['agent']}, model={target['model']}, "
            f"reasoning_effort={target['reasoning_effort']}, role={role}"
        )
        plan_reviewers = self._dispatch_config["plan_reviewers"]
        contract = "\n".join(
            [
                "Agent Layer benchmark workflow contract (mandatory):",
                "Use the implement skill with these exact named Agent Dispatch inputs:",
                f"- plan_reviewers: [{'; '.join(describe(target, 'plan-reviewer') for target in plan_reviewers)}]",
                f"- implementer: {describe(self._dispatch_config['implementer'], 'implementer')}",
                f"- code_reviewer: {describe(self._dispatch_config['code_reviewer'], 'code-reviewer')}",
                f"Required completed dispatch roles: {', '.join(self._required_dispatch_roles)}.",
                "Pass the exact role value above in every dispatch_start call; prompt text is not role evidence.",
                "A direct single-agent implementation is noncompliant. Complete every required role through the dispatch-agent skill before returning.",
            ]
        )
        return contract + "\n\n" + rendered

    async def _prepare(self, instruction: str, environment) -> str:
        """Install the treatment and return the instruction the agent receives."""
        await self._snapshot_workspace(environment)
        if self._treatment_mode != "instructions-and-skills":
            return instruction
        await self._write_spec_file(environment, instruction)
        return self._workflow_instruction(instruction)

    def _provider_shell_setup(self) -> str:
        if self._treatment_agent == "codex":
            return "if [ -s ~/.nvm/nvm.sh ]; then . ~/.nvm/nvm.sh; fi; "
        if self._treatment_agent == "claude":
            return 'export PATH="$HOME/.local/bin:$PATH"; '
        return ""

    async def _upload_agent_file(self, environment, local_path: Path, remote_path: str, mode: str = "0600") -> None:
        """Upload a host file and ensure the container agent user owns it with `mode`."""
        await environment.upload_file(local_path, remote_path)
        if getattr(environment, "default_user", None) is not None:
            await self.exec_as_root(
                environment,
                command=f"chown {shlex.quote(str(environment.default_user))} {shlex.quote(remote_path)}",
            )
        await self.exec_as_agent(
            environment,
            command=f"chmod {mode} {shlex.quote(remote_path)}",
        )

    async def _stage_provider_credentials(self, environment) -> dict[str, str]:
        """Stage provider credentials and return the runtime environment needed by the provider."""
        if self._treatment_agent == "codex":
            if not self._codex_credentials_path or not self._codex_credentials_path.is_file():
                raise RuntimeError("Codex benchmark credential file is missing")
            await self.exec_as_agent(
                environment,
                command=f"mkdir -p {Path(PIER_CODEX_AUTH).parent} {REMOTE_PROJECT_CODEX_HOME}",
            )
            await self._upload_agent_file(environment, self._codex_credentials_path, PIER_CODEX_AUTH)
            await self.exec_as_agent(
                environment,
                command=(
                    f"mkdir -p $(dirname {REMOTE_CODEX_AUTH}) && "
                    f"ln -sfn {PIER_CODEX_AUTH} {REMOTE_CODEX_AUTH} && "
                    f"test -r {REMOTE_CODEX_AUTH}"
                ),
            )
            return {"CODEX_HOME": REMOTE_CODEX_HOME}
        if self._treatment_agent == "claude":
            if not self._claude_credentials_path or not self._claude_credentials_path.is_file():
                raise RuntimeError("Claude benchmark credential file is missing")
            claude_config_dir = (EnvironmentPaths.agent_dir / "sessions").as_posix()
            remote_credentials = f"{claude_config_dir}/.credentials.json"
            await self.exec_as_agent(
                environment,
                command=(
                    f"mkdir -p {shlex.quote(claude_config_dir)}/debug "
                    f"{shlex.quote(claude_config_dir)}/projects/-app "
                    f"{shlex.quote(claude_config_dir)}/shell-snapshots "
                    f"{shlex.quote(claude_config_dir)}/statsig "
                    f"{shlex.quote(claude_config_dir)}/todos "
                    f"{shlex.quote(claude_config_dir)}/skills"
                ),
            )
            await self._upload_agent_file(environment, self._claude_credentials_path, remote_credentials)
            return {
                "CLAUDE_CONFIG_DIR": claude_config_dir,
                "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
                "IS_SANDBOX": "1",
            }
        if self._treatment_agent == "antigravity":
            if not self._antigravity_credentials_path or not self._antigravity_credentials_path.is_file():
                raise RuntimeError("Antigravity benchmark requires the Agent Layer OAuth profile")
            remote_credential = f"{REMOTE_WORKSPACE}/.agy/antigravity-cli/antigravity-oauth-token"
            settings_path = f"{REMOTE_WORKSPACE}/.agy/antigravity-cli/settings.json"
            settings_script = f'''import json, os
path = {settings_path!r}
os.makedirs(os.path.dirname(path), exist_ok=True)
try:
    with open(path, encoding="utf-8") as stream:
        value = json.load(stream)
except FileNotFoundError:
    value = {{}}
if not isinstance(value, dict):
    raise RuntimeError("Antigravity settings are not a JSON object")
value.pop("modelProvider", None)
with open(path, "w", encoding="utf-8") as stream:
    json.dump(value, stream, indent=2, sort_keys=True)
    stream.write("\\n")
'''
            encoded_settings = base64.b64encode(settings_script.encode("utf-8")).decode("ascii")
            await self.exec_as_agent(
                environment,
                command=f"printf '%s' '{encoded_settings}' | base64 -d | python3",
            )
            await self._upload_agent_file(environment, self._antigravity_credentials_path, remote_credential)
            return {"AGY_CLI_DISABLE_AUTO_UPDATE": "1"}
        if self._treatment_agent == "grok":
            if not self._grok_credentials_path or not self._grok_credentials_path.is_file():
                raise RuntimeError("Grok benchmark credential file is missing")
            grok_home = f"{REMOTE_WORKSPACE}/.grok-config"
            await self.exec_as_agent(
                environment,
                command=f"mkdir -p {grok_home} && chmod 0700 {grok_home}",
            )
            await self._upload_agent_file(environment, self._grok_credentials_path, f"{grok_home}/auth.json")
            return {"GROK_HOME": grok_home, "GROK_MEMORY": "0", "GROK_CLAUDE_AGENTS_ENABLED": "false"}
        raise RuntimeError(f"unsupported benchmark credential provider {self._treatment_agent!r}")

    async def _cleanup_provider_credentials(self, environment) -> None:
        """Best-effort removal of staged credentials before artifact export."""
        if self._treatment_agent == "codex":
            await self.exec_as_agent(
                environment,
                command=f"rm -rf {Path(PIER_CODEX_AUTH).parent} {REMOTE_CODEX_AUTH} {REMOTE_PROJECT_CODEX_HOME}/auth.json",
            )
        elif self._treatment_agent == "claude":
            remote_credentials = (EnvironmentPaths.agent_dir / "sessions" / ".credentials.json").as_posix()
            await self.exec_as_agent(environment, command=f"rm -f {shlex.quote(remote_credentials)}")
        elif self._treatment_agent == "antigravity":
            await self.exec_as_agent(
                environment,
                command=f"rm -f {REMOTE_WORKSPACE}/.agy/antigravity-cli/antigravity-oauth-token",
            )
        elif self._treatment_agent == "grok":
            await self.exec_as_agent(
                environment,
                command=f"rm -f {REMOTE_WORKSPACE}/.grok-config/auth.json",
            )

    async def _preflight_provider_models(self, environment, provider_env: dict[str, str]) -> None:
        """Capture native model discovery output for Antigravity/Grok preflight."""
        models_path = str(EnvironmentPaths.agent_dir / "model-discovery.txt")
        if self._treatment_agent == "antigravity":
            await self.exec_as_agent(
                environment,
                command=(
                    f"AGY_CLI_DISABLE_AUTO_UPDATE=1 agy --gemini_dir={REMOTE_WORKSPACE}/.agy models "
                    f"> {shlex.quote(models_path)}"
                ),
            )
        elif self._treatment_agent == "grok":
            await self.exec_as_agent(
                environment,
                command=(
                    f"grok --no-auto-update --sandbox {AgentLayerGrok.SANDBOX_PROFILE} models "
                    f"> {shlex.quote(models_path)}"
                ),
                env=self.build_process_env(provider_env),
            )

    @staticmethod
    def _root_python_command(script: str) -> str:
        """Run a Python script under a sanitized root environment without agent PATH."""
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        bootstrap = f"import base64; exec(base64.b64decode({encoded!r}).decode('utf-8'))"
        return f"/usr/bin/env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin python3 -I -c {shlex.quote(bootstrap)}"

    @staticmethod
    def _require_non_root_agent_user(environment) -> str:
        """Require an explicit non-root container user before launching a custom runner."""
        user = getattr(environment, "default_user", None)
        if user is None:
            raise RuntimeError("Custom runner requires a non-root container default_user")
        spec = str(user).strip()
        user_part = spec.partition(":")[0].strip()
        if not user_part or user_part == "root" or (user_part.isdigit() and int(user_part) == 0):
            raise RuntimeError(f"Refusing to run custom runner as privileged user {spec!r}")
        return spec

    def _custom_runner_command(
        self,
        stdout_path: str,
        stderr_path: str,
        agent_user: str,
        runner_env: dict[str, str],
        control_dir: str,
        runner_token: str,
    ) -> str:
        """Build the sanitized root supervisor command that launches runner/run as agent_user."""
        spec = str(agent_user or "").strip()
        user_part = spec.partition(":")[0].strip()
        if not user_part or user_part == "root" or (user_part.isdigit() and int(user_part) == 0):
            raise RuntimeError(f"Refusing to run custom runner as privileged user {spec!r}")
        entry_cmd = f"{self._provider_shell_setup()}exec {shlex.quote(REMOTE_RUNNER_DIR + '/run')}"
        wrapper = f'''import grp, json, os, pwd, selectors, subprocess, sys, time
from pathlib import Path

cap = {STREAM_BYTE_CAP}
control_dir = Path({control_dir!r})
pgid_path = control_dir / "runner.pgid"
staged_out = control_dir / "stdout"
staged_err = control_dir / "stderr"
stdout_path = {stdout_path!r}
stderr_path = {stderr_path!r}
drop_user = {spec!r}
runner_token = {runner_token!r}
agent_env = {runner_env!r}

os.mkdir(control_dir, 0o700)
popen_kwargs = {{}}
child_env = dict(agent_env)
target_uid = os.geteuid()
if os.geteuid() == 0:
    user_part, _, group_part = drop_user.partition(":")
    if user_part.isdigit():
        uid = int(user_part)
        try:
            pw = pwd.getpwuid(uid)
        except KeyError:
            pw = None
    else:
        pw = pwd.getpwnam(user_part)
        uid = pw.pw_uid
    if uid == 0:
        raise SystemExit("refusing to run custom runner as uid 0")
    if group_part:
        gid = int(group_part) if group_part.isdigit() else grp.getgrnam(group_part).gr_gid
    elif pw is not None:
        gid = pw.pw_gid
    else:
        gid = uid
    extra_groups = os.getgrouplist(pw.pw_name, gid) if pw is not None else [gid]
    popen_kwargs = {{"user": uid, "group": gid, "extra_groups": extra_groups}}
    target_uid = uid
    if pw is not None:
        child_env.setdefault("HOME", pw.pw_dir)
        child_env.setdefault("USER", pw.pw_name)
        child_env.setdefault("LOGNAME", pw.pw_name)
    else:
        for key, bad in (("HOME", "/root"), ("USER", "root"), ("LOGNAME", "root")):
            if child_env.get(key) == bad:
                child_env.pop(key, None)
else:
    child_env.setdefault("PATH", os.environ.get("PATH", "/usr/local/bin:/usr/bin:/bin"))
child_env.setdefault("PATH", "/usr/local/bin:/usr/bin:/bin")
child_env[{RUNNER_TOKEN_ENV!r}] = runner_token

proc = subprocess.Popen(
    ["bash", "-c", {entry_cmd!r}],
    cwd={REMOTE_WORKSPACE!r},
    stdin=subprocess.DEVNULL,
    stdout=subprocess.PIPE,
    stderr=subprocess.PIPE,
    env=child_env,
    start_new_session=True,
    **popen_kwargs,
)
meta = json.dumps({{"pgid": proc.pid, "uid": target_uid, "token": runner_token}}) + "\\n"
fd = os.open(pgid_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
with os.fdopen(fd, "w", encoding="utf-8") as handle:
    handle.write(meta)

def _open_staged(path):
    sfd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    return os.fdopen(sfd, "wb")

sel = selectors.DefaultSelector()
streams = {{
    proc.stdout: [_open_staged(staged_out), 0, False],
    proc.stderr: [_open_staged(staged_err), 0, False],
}}
for pipe in streams:
    sel.register(pipe, selectors.EVENT_READ)
marker = b"\\n[truncated: output exceeded byte limit]\\n"
exit_deadline = None
try:
    while sel.get_map():
        now = time.monotonic()
        if exit_deadline is None and proc.poll() is not None:
            exit_deadline = now + 0.2
        if exit_deadline is not None and now >= exit_deadline:
            break
        timeout = 0.1 if exit_deadline is None else max(0.0, exit_deadline - now)
        for key, _ in sel.select(timeout=timeout):
            pipe = key.fileobj
            chunk = os.read(pipe.fileno(), 65536)
            if not chunk:
                sel.unregister(pipe)
                pipe.close()
                continue
            state = streams[pipe]
            if state[1] < cap:
                take = chunk[: cap - state[1]]
                state[0].write(take)
                state[1] += len(take)
                if len(take) < len(chunk) and not state[2]:
                    state[0].write(marker)
                    state[2] = True
                state[0].flush()
            elif not state[2]:
                state[0].write(marker)
                state[2] = True
                state[0].flush()
finally:
    for pipe, state in streams.items():
        try:
            sel.unregister(pipe)
        except Exception:
            pass
        try:
            pipe.close()
        except Exception:
            pass
        state[0].close()
    sel.close()
    writer_code = (
        "import os, shutil, sys; "
        "fd = os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, 0o644); "
        "f = os.fdopen(fd, 'wb'); shutil.copyfileobj(sys.stdin.buffer, f); f.close()"
    )
    for src_path, dst_path in ((staged_out, stdout_path), (staged_err, stderr_path)):
        try:
            with open(src_path, "rb") as src_handle:
                subprocess.run(
                    [sys.executable, "-I", "-c", writer_code, dst_path],
                    stdin=src_handle,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    env={{"PATH": "/usr/bin:/bin"}},
                    check=False,
                    **popen_kwargs,
                )
        except OSError:
            pass
raise SystemExit(proc.wait())
'''
        return self._root_python_command(wrapper)

    async def _terminate_runner_process_group(self, environment, control_dir: str | None = None) -> None:
        """Terminate the runner process group and any detached helpers via root-owned control state."""
        target_control = control_dir if control_dir is not None else getattr(self, "_runner_control_dir", None)
        if not target_control:
            return
        script = f'''import json, os, shutil, signal, stat, time
from pathlib import Path

control_dir = Path({target_control!r})
pgid = 0
target_uid = None
token = ""
verified_control = False
try:
    st = os.lstat(control_dir)
    if stat.S_ISDIR(st.st_mode) and (os.geteuid() != 0 or st.st_uid == 0):
        verified_control = True
        pgid_path = control_dir / "runner.pgid"
        fd = os.open(pgid_path, os.O_RDONLY | os.O_NOFOLLOW)
        with os.fdopen(fd, "r", encoding="utf-8") as handle:
            meta = json.loads(handle.read())
        pgid = int(meta.get("pgid") or 0)
        uid_val = meta.get("uid")
        target_uid = int(uid_val) if uid_val is not None else None
        token = str(meta.get("token") or "")
except (OSError, ValueError, TypeError, json.JSONDecodeError):
    pass

def _is_zombie(pid: int) -> bool:
    try:
        data = Path(f"/proc/{{pid}}/stat").read_text(encoding="utf-8", errors="replace")
        rparen = data.rfind(")")
        if rparen != -1:
            fields = data[rparen + 2 :].split()
            return bool(fields) and fields[0] == "Z"
    except OSError:
        return True
    return False

def _find_token_pids() -> list[int]:
    if not token or not os.path.isdir("/proc"):
        return []
    needle = f"{RUNNER_TOKEN_ENV}={{token}}".encode("utf-8")
    self_pid = os.getpid()
    found = []
    for entry in os.listdir("/proc"):
        if not entry.isdigit():
            continue
        pid = int(entry)
        if pid == self_pid or _is_zombie(pid):
            continue
        try:
            if target_uid is not None and os.stat(f"/proc/{{pid}}").st_uid != target_uid:
                continue
            env_bytes = Path(f"/proc/{{pid}}/environ").read_bytes()
        except OSError:
            continue
        if needle in env_bytes.split(b"\\x00"):
            found.append(pid)
    return found

def _pgid_alive() -> bool:
    if pgid <= 1:
        return False
    try:
        os.killpg(pgid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    if os.path.isdir("/proc"):
        for entry in os.listdir("/proc"):
            if not entry.isdigit():
                continue
            pid = int(entry)
            try:
                if os.getpgid(pid) == pgid and not _is_zombie(pid):
                    return True
            except OSError:
                continue
        return False
    return True

def _signal_all(sig: int) -> None:
    if pgid > 1:
        try:
            os.killpg(pgid, sig)
        except ProcessLookupError:
            pass
    for pid in _find_token_pids():
        try:
            os.kill(pid, sig)
        except ProcessLookupError:
            pass

if pgid > 1 or token:
    _signal_all(signal.SIGTERM)
    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        if not _pgid_alive() and not _find_token_pids():
            break
        time.sleep(0.1)
    _signal_all(signal.SIGKILL)
if verified_control:
    shutil.rmtree(control_dir, ignore_errors=True)
'''
        try:
            await self.exec_as_root(environment, command=self._root_python_command(script))
        except Exception:
            pass
        finally:
            if control_dir is None:
                self._runner_control_dir = None

    async def _verify_custom_runner_dispatches(self, environment) -> None:
        """Require at least one completed dispatch record and zero non-completed records."""
        script = f'''import json
from pathlib import Path

completed = 0
non_completed = []
for runs_dir in {REMOTE_RUN_DIRS.split()!r}:
    root = Path(runs_dir)
    if not root.is_dir():
        continue
    for record_path in sorted(root.glob("*/dispatch.json")):
        try:
            record = json.loads(record_path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError) as error:
            raise SystemExit(f"unreadable dispatch record {{record_path}}: {{error}}")
        state = record.get("state")
        run_id = record.get("id") or record_path.parent.name
        if state == "completed":
            completed += 1
        else:
            non_completed.append(f"{{run_id}}={{state!r}}")
if non_completed:
    raise SystemExit("custom runner left non-completed dispatch record(s): " + ", ".join(non_completed))
if completed < 1:
    raise SystemExit("custom runner completed without any completed dispatch record")
'''
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(
            environment,
            command=f"printf '%s' '{encoded}' | base64 -d | python3",
        )

    async def _run_custom_runner(self, instruction: str, environment) -> None:
        """Run an external custom runner that drives providers via locked `al dispatch`."""
        await self._prepare(instruction, environment)
        try:
            provider_env = await self._stage_provider_credentials(environment)
            if self._preflight_only:
                await self._preflight_provider_models(environment, provider_env)
                if self._treatment_agent in {"antigravity", "grok"}:
                    await self._preflight_retained_stream_validator(environment, self._treatment_agent)
                return
            agent_user = self._require_non_root_agent_user(environment)
            await self.exec_as_agent(
                environment,
                command=(
                    f"mkdir -p {REMOTE_RUNNER_STATE_DIR} {shlex.quote(str(EnvironmentPaths.agent_dir))} && "
                    f"chmod 0700 {REMOTE_RUNNER_STATE_DIR}"
                ),
            )
            local_task = None
            try:
                with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as stream:
                    stream.write(instruction)
                    local_task = stream.name
                await self._upload_agent_file(environment, Path(local_task), REMOTE_RUNNER_TASK_FILE, mode="0600")
            finally:
                if local_task:
                    Path(local_task).unlink(missing_ok=True)
            runner_env = self.build_process_env(
                {
                    **provider_env,
                    "AL_BENCHMARK_TASK_FILE": REMOTE_RUNNER_TASK_FILE,
                    "AL_BENCHMARK_AGENT": self._treatment_agent,
                    "AL_BENCHMARK_MODEL": self._treatment_model,
                    "AL_BENCHMARK_REASONING_EFFORT": self._treatment_reasoning_effort,
                }
            )
            stdout_path = str(EnvironmentPaths.agent_dir / REMOTE_RUNNER_STDOUT)
            stderr_path = str(EnvironmentPaths.agent_dir / REMOTE_RUNNER_STDERR)
            control_dir = f"{REMOTE_RUNNER_CONTROL_PREFIX}-{uuid.uuid4().hex}"
            runner_token = uuid.uuid4().hex
            self._runner_control_dir = control_dir
            await self.exec_as_root(
                environment,
                command=self._custom_runner_command(
                    stdout_path, stderr_path, agent_user, runner_env, control_dir, runner_token
                ),
            )
            await self._terminate_runner_process_group(environment)
            await self._verify_custom_runner_dispatches(environment)
            self._provider_completed = True
        finally:
            await self._terminate_runner_process_group(environment)
            try:
                await self.exec_as_agent(environment, command=f"rm -rf {REMOTE_RUNNER_STATE_DIR}")
            except Exception:
                pass
            try:
                await self._cleanup_provider_credentials(environment)
            except Exception:
                pass
            await self._finish_run(environment)


def _bounded_json_lines(payload: str, *, label: str, byte_cap: int = STREAM_BYTE_CAP):
    """Decode one provider stream without accepting unbounded/malformed output."""
    if len(payload.encode("utf-8")) > byte_cap:
        raise RuntimeError(f"{label} stream exceeds {byte_cap} byte limit")
    for line in payload.splitlines():
        if not line.strip():
            continue
        try:
            value = json.loads(line)
        except json.JSONDecodeError as error:
            raise RuntimeError(f"{label} stream contains malformed JSON") from error
        if not isinstance(value, dict):
            raise RuntimeError(f"{label} stream event is not an object")
        yield value


def parse_antigravity_stream(payload: str):
    """Return terminal API-equivalent usage from exactly one successful result."""
    terminal = None
    for event in _bounded_json_lines(payload, label="Antigravity"):
        if event.get("event") == "result":
            if terminal is not None:
                raise RuntimeError("Antigravity stream has multiple terminal result events")
            terminal = event.get("result")
            if not isinstance(terminal, dict):
                raise RuntimeError("Antigravity terminal result is not an object")
    if terminal is None:
        raise RuntimeError("Antigravity stream has no terminal result event")
    if terminal.get("status") != "SUCCESS":
        detail = terminal.get("error")
        suffix = f": {detail}" if isinstance(detail, str) and detail else ""
        raise RuntimeError(f"Antigravity terminal result was unsuccessful{suffix}")
    usage = terminal.get("usage")
    if not isinstance(usage, dict):
        raise RuntimeError("Antigravity terminal result has no usage object")
    return terminal, usage


def parse_grok_stream(payload: str, session_id: str):
    """Require Grok's caller session, successful end, and request usage events."""
    terminal = None
    usage = []
    for event in _bounded_json_lines(payload, label="Grok"):
        if terminal is not None:
            raise RuntimeError("Grok stream has records after the terminal end event")
        kind = event.get("type")
        if kind == "error":
            raise RuntimeError("Grok reported a provider error")
        if kind == "tool_call_update" and event.get("status") == "failed":
            text = json.dumps(event, sort_keys=True)
            if "Denied by permission policy" in text:
                raise RuntimeError("Grok denied a tool call")
        if kind == "usage":
            usage.append(event)
        if kind == "end":
            terminal = event
    if terminal is None:
        raise RuntimeError("Grok stream has no terminal end event")
    if terminal.get("sessionId") != session_id:
        raise RuntimeError("Grok terminal event did not return the caller-assigned session ID")
    if terminal.get("stopReason") != "end_turn":
        raise RuntimeError("Grok terminal event was unsuccessful")
    if not usage:
        raise RuntimeError("Grok stream has no usage evidence")
    return terminal, usage


class _AgentLayerStreamAgent(_AgentLayerTreatment, BaseInstalledAgent):
    """Shared deterministic headless runner for the non-native Pier agents."""

    BINARY = ""
    PINNED_VERSION = ""
    OUTPUT_NAME = ""

    @staticmethod
    def name() -> str:
        raise NotImplementedError

    def get_version_command(self) -> str | None:
        return f"{self.BINARY} --version"

    def network_allowlist(self) -> NetworkAllowlist:
        """Declare both the immutable installer host and provider API boundary."""
        if self.BINARY == "agy":
            # The contained Gemini API path can contact regional Google API
            # endpoints. A suffix is necessary; a single endpoint is not a
            # stable contract for all supported Gemini requests.
            return NetworkAllowlist(domains=["storage.googleapis.com", ".googleapis.com"])
        if self.BINARY == "grok":
            return NetworkAllowlist(domains=["storage.googleapis.com", "api.x.ai", "auth.x.ai"])
        raise RuntimeError(f"unsupported pinned stream agent binary {self.BINARY!r}")

    def install_spec(self) -> AgentInstallSpec:
        if self.BINARY == "agy":
            url, digest, verify, install = (
                ANTIGRAVITY_LINUX_AMD64_URL,
                ANTIGRAVITY_LINUX_AMD64_SHA512,
                "sha512sum",
                "tar -xzf \"$payload\" -C \"$stage\" antigravity && install -m 0755 \"$stage/antigravity\" /usr/local/bin/agy",
            )
            checksum_algorithm = "sha512"
            checksum_provenance = "vendor linux_amd64 manifest"
        elif self.BINARY == "grok":
            url, digest, verify, install = (
                GROK_LINUX_AMD64_URL,
                GROK_LINUX_AMD64_SHA256,
                "sha256sum",
                "install -m 0755 \"$payload\" /usr/local/bin/grok",
            )
            checksum_algorithm = "sha256"
            checksum_provenance = "sha256 recorded from immutable xAI versioned artifact on 2026-11-27"
        else:
            raise RuntimeError(f"unsupported pinned stream agent binary {self.BINARY!r}")
        # The install step reaches only the one static storage.googleapis.com
        # object declared in metadata.  It never calls a channel, updater, or
        # vendor bootstrap script, and it verifies before replacing the binary.
        command = (
            "set -eu; stage=$(mktemp -d); trap 'rm -rf \"$stage\"' EXIT; "
            "payload=\"$stage/payload\"; "
            # Python is provided by Pier itself. It avoids a mutable package
            # manager/bootstrap dependency merely to fetch one pinned object.
            "python3 -c 'import sys, urllib.request; urllib.request.urlretrieve(sys.argv[1], sys.argv[2])' "
            f"{shlex.quote(url)} \"$payload\"; "
            f"printf '%s  %s\\n' {shlex.quote(digest)} \"$payload\" | {verify} -c -; "
            f"{install}; "
            f"/usr/local/bin/{self.BINARY} --version | grep -F {shlex.quote(self.PINNED_VERSION)} >/dev/null"
        )
        return self._with_custom_runner_install_steps(
            AgentInstallSpec(
                agent_name=self.name(), version=self.PINNED_VERSION,
                steps=[InstallStep(user="root", run=command)],
                verification_command=self.get_version_command(),
                metadata={
                    "pin": self.PINNED_VERSION,
                    "linux_amd64_artifact": url,
                    "checksum_algorithm": checksum_algorithm,
                    "checksum": digest,
                    "checksum_provenance": checksum_provenance,
                    "network_allowlist": ["storage.googleapis.com"],
                },
            )
        )

    def populate_context_post_run(self, context) -> None:
        # Custom agents do not have a LiteLLM model mapping.  The adapter has
        # already retained and validated its terminal usage/session evidence;
        # cost is reconstructed once by the host normalizer.
        for name, value in (("model_name", self.model_name), ("provider", self.name())):
            if hasattr(context, name):
                setattr(context, name, value)
        self._record_provider_checkpoint(context)

    async def _run_command(self, environment, command: str, env: dict[str, str]):
        await self.exec_as_agent(environment, command=command, env=env)

    def _bounded_provider_capture(self, provider_command: str, stream_path: str, diagnostics_path: str) -> str:
        """Capture each provider stream under the evidence byte ceiling.

        Stdout is the structured stream consumed by the normalizer; stderr is
        diagnostic evidence.  Keeping both bounded prevents a noisy provider
        failure from bypassing Pier's evidence-size contract.
        """
        limiter = (
            "import sys; cap=" + str(STREAM_BYTE_CAP) + "; total=0; out=sys.stdout.buffer; "
            "\nfor chunk in iter(lambda: sys.stdin.buffer.read(65536), b''):\n"
            " total += len(chunk)\n"
            " if total > cap: raise SystemExit('provider stream exceeds byte limit')\n"
            " out.write(chunk); out.flush()\n"
        )
        capture = (
            "set -eu; capture=$(mktemp -d); trap 'rm -rf \"$capture\"' EXIT; "
            "mkfifo \"$capture/stdout\" \"$capture/stderr\"; "
            f"python3 -c {shlex.quote(limiter)} < \"$capture/stdout\" > {shlex.quote(stream_path)} & stdout_pid=$!; "
            f"python3 -c {shlex.quote(limiter)} < \"$capture/stderr\" > {shlex.quote(diagnostics_path)} & stderr_pid=$!; "
            "set +e; "
            f"( {provider_command} ) > \"$capture/stdout\" 2> \"$capture/stderr\"; provider_status=$?; "
            "wait \"$stdout_pid\"; stdout_status=$?; wait \"$stderr_pid\"; stderr_status=$?; set -e; "
            "test \"$provider_status\" -eq 0 && test \"$stdout_status\" -eq 0 && test \"$stderr_status\" -eq 0"
        )
        return f"bash -c {shlex.quote(capture)}"

    async def _validate_retained_stream(self, environment, remote_path: str, provider: str, session_id: str = "") -> None:
        parser = parse_antigravity_stream if provider == "antigravity" else parse_grok_stream
        source = inspect.getsource(_bounded_json_lines) + inspect.getsource(parser)
        invocation = "parse_antigravity_stream(payload)" if provider == "antigravity" else f"parse_grok_stream(payload, {session_id!r})"
        script = (
            f"import json\nSTREAM_BYTE_CAP = {STREAM_BYTE_CAP}\n"
            + source
            + f"\npayload = open({remote_path!r}, encoding='utf-8').read()\n{invocation}\n"
        )
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(
            environment,
            command=f"printf '%s' '{encoded}' | base64 -d | python3",
        )

    async def _preflight_retained_stream_validator(self, environment, provider: str) -> None:
        """Execute the exact post-inference validator before a paid provider call."""
        session_id = "11111111-1111-4111-8111-111111111111"
        if provider == "antigravity":
            payload = (
                '{"event":"result","result":{"status":"SUCCESS",'
                '"conversation_id":"preflight","usage":{"input_tokens":1,"output_tokens":1}}}\n'
            )
        elif provider == "grok":
            payload = (
                '{"type":"usage","usage":{"input_tokens":1,"output_tokens":1}}\n'
                f'{{"type":"end","sessionId":"{session_id}","stopReason":"end_turn"}}\n'
            )
        else:
            raise RuntimeError(f"unsupported retained stream validator provider {provider!r}")
        remote_path = f"/tmp/agent-layer-{provider}-stream-validator-preflight.jsonl"
        encoded = base64.b64encode(payload.encode("utf-8")).decode("ascii")
        try:
            await self.exec_as_agent(
                environment,
                command=f"printf '%s' '{encoded}' | base64 -d > {remote_path}",
            )
            await self._validate_retained_stream(environment, remote_path, provider, session_id)
        finally:
            await self.exec_as_agent(environment, command=f"rm -f {remote_path}")


class AgentLayerAntigravity(_AgentLayerStreamAgent):
    BINARY = "agy"
    PINNED_VERSION = "1.5.18"
    OUTPUT_NAME = "antigravity.jsonl"

    @staticmethod
    def name() -> str:
        return "antigravity"

    async def run(self, instruction, environment, context):
        if self._treatment_mode == "custom-runner":
            await self._run_custom_runner(instruction, environment)
            return
        effective = await self._prepare(self.render_instruction(instruction), environment)
        try:
            if len(effective.encode("utf-8")) > ANTIGRAVITY_PROMPT_BYTE_CAP:
                raise RuntimeError(
                    f"Antigravity benchmark prompt exceeds {ANTIGRAVITY_PROMPT_BYTE_CAP} byte limit"
                )
            provider_env = await self._stage_provider_credentials(environment)
            if self._preflight_only:
                # Transport native output only. The host validates it with
                # Agent Layer's shared Go model parser before paid execution.
                await self._preflight_provider_models(environment, provider_env)
                await self._preflight_retained_stream_validator(environment, "antigravity")
                return
            env = self.build_process_env(provider_env)
            stream_path = str(EnvironmentPaths.agent_dir / self.OUTPUT_NAME)
            diagnostics_path = str(EnvironmentPaths.agent_dir / "antigravity.stderr")
            # Pier owns the hard execution deadline. The long client deadline
            # prevents agy's five-minute default from preempting that contract.
            provider_command = (
                f"agy --gemini_dir={REMOTE_WORKSPACE}/.agy --model {shlex.quote(self.model_name or '')} "
                "--output-format stream-json "
                "--dangerously-skip-permissions --print-timeout 24h "
                f"--print {shlex.quote(effective)}"
            )
            command = self._bounded_provider_capture(provider_command, stream_path, diagnostics_path)
            await self._run_command(environment, command, env)
            await self._validate_retained_stream(environment, stream_path, "antigravity")
            self._provider_completed = True
        finally:
            try:
                await self._cleanup_provider_credentials(environment)
            except Exception:
                pass
            await self._finish_run(environment)


class AgentLayerGrok(_AgentLayerStreamAgent):
    BINARY = "grok"
    PINNED_VERSION = "1.0.25"
    OUTPUT_NAME = "grok.jsonl"
    # Pier already runs the agent in a disposable task container. Grok's
    # built-in devbox profile is designed for that boundary and, unlike the
    # workspace profile's protected global-hook paths, does not require bwrap.
    SANDBOX_PROFILE = "devbox"

    @staticmethod
    def name() -> str:
        return "grok"

    async def run(self, instruction, environment, context):
        if self._treatment_mode == "custom-runner":
            await self._run_custom_runner(instruction, environment)
            return
        effective = await self._prepare(self.render_instruction(instruction), environment)
        try:
            provider_env = await self._stage_provider_credentials(environment)
            env = self.build_process_env(provider_env)
            if self._preflight_only:
                await self._preflight_provider_models(environment, provider_env)
                await self._preflight_retained_stream_validator(environment, "grok")
                return
            session = str(uuid.uuid4())
            prompt_path = "/tmp/agent-layer-grok-prompt.txt"
            with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as stream:
                stream.write(effective)
                local_prompt = stream.name
            try:
                await environment.upload_file(Path(local_prompt), prompt_path)
            finally:
                Path(local_prompt).unlink(missing_ok=True)
            stream_path = str(EnvironmentPaths.agent_dir / self.OUTPUT_NAME)
            diagnostics_path = str(EnvironmentPaths.agent_dir / "grok.stderr")
            provider_command = (
                f"grok --no-auto-update --prompt-file {prompt_path} --output-format streaming-json "
                f"--session-id {session} --model {shlex.quote(self.model_name or '')} "
                f"--reasoning-effort {shlex.quote(self._treatment_reasoning_effort)} --no-memory "
                f"--trust --sandbox {self.SANDBOX_PROFILE} --permission-mode bypassPermissions --always-approve "
                ""
            )
            command = self._bounded_provider_capture(provider_command, stream_path, diagnostics_path)
            await self._run_command(environment, command, env)
            await self._validate_retained_stream(environment, stream_path, "grok", session)
            self._provider_completed = True
        finally:
            # The credential is private process setup state, never run evidence.
            try:
                await self._cleanup_provider_credentials(environment)
            except Exception:
                pass
            await self._finish_run(environment)


class AgentLayerCodex(_AgentLayerTreatment, Codex):
    """Pier Codex adapter with one immutable Agent Layer treatment."""

    def network_allowlist(self) -> NetworkAllowlist:
        inherited = super().network_allowlist()
        return NetworkAllowlist(domains=[*inherited.domains, "chatgpt.com"])

    def _get_session_dir(self) -> Path | None:
        """Return Pier's coordinator session directory, excluding dispatch evidence."""
        sessions_dir = self.logs_dir / "sessions"
        if not sessions_dir.exists():
            return None

        # Codex stores coordinator sessions at YYYY/MM/DD. Dispatched sessions
        # are copied under agent-layer-dispatch/YYYY/MM/DD for cost accounting.
        # Restrict this to coordinator-shaped dates; dispatch sessions live
        # under their own prefix and must not be counted as coordinator runs.
        session_dirs = sorted(
            {path.parent for path in sessions_dir.glob("*/*/*/*.jsonl")}
        )
        if not session_dirs:
            return None
        if len(session_dirs) != 1:
            raise ValueError(
                f"Expected exactly 1 coordinator session, found {len(session_dirs)}"
            )
        return session_dirs[0]

    async def run(self, instruction, environment, context):
        if self._treatment_mode == "custom-runner":
            await self._run_custom_runner(instruction, environment)
            return
        effective = await self._prepare(instruction, environment)
        if self._preflight_only:
            await self._collect_evidence(environment)
            return
        try:
            result = await super().run(effective, environment, context)
            self._provider_completed = True
            return result
        finally:
            await self._finish_run(environment)

    def populate_context_post_run(self, context) -> None:
        if self._treatment_mode != "custom-runner":
            super().populate_context_post_run(context)
        self._record_provider_checkpoint(context)


class AgentLayerClaudeCode(_AgentLayerTreatment, ClaudeCode):
    """Pier Claude Code adapter with one immutable Agent Layer treatment."""

    async def run(self, instruction, environment, context):
        if self._treatment_mode == "custom-runner":
            await self._run_custom_runner(instruction, environment)
            return
        effective = await self._prepare(instruction, environment)
        if self._preflight_only:
            await self._collect_evidence(environment)
            return
        try:
            result = await super().run(effective, environment, context)
            self._provider_completed = True
            return result
        finally:
            await self._finish_run(environment)

    def populate_context_post_run(self, context) -> None:
        if self._treatment_mode != "custom-runner":
            super().populate_context_post_run(context)
        self._record_provider_checkpoint(context)


class AgentLayerPatchReplay(BaseAgent):
    """Apply one retained provider patch, then let Pier run its normal verifier."""

    def __init__(self, *args, replay_patch: str, **kwargs):
        if importlib.metadata.version("datacurve-pier") != EXPECTED_PIER_VERSION:
            raise RuntimeError("Agent Layer verifier replay requires the pinned Pier version")
        self._replay_patch = Path(replay_patch)
        if not self._replay_patch.is_file():
            raise RuntimeError("Agent Layer verifier replay patch is missing")
        super().__init__(*args, **kwargs)

    @staticmethod
    def name() -> str:
        return "agent-layer-patch-replay"

    def version(self) -> str:
        return "1"

    async def setup(self, environment) -> None:
        pass

    async def run(self, instruction, environment, context) -> None:
        if self._replay_patch.stat().st_size == 0:
            # The provider completed without committing changes. Pier's
            # pre-artifacts export yields the same empty patch, and git
            # rejects empty input, so the verifier runs on the base tree.
            return
        remote_patch = "/tmp/agent-layer-provider.patch"
        await environment.upload_file(self._replay_patch, remote_patch)
        result = await environment.exec(
            command=(
                f"git -C {REMOTE_WORKSPACE} config user.email benchmark@local.invalid && "
                f"git -C {REMOTE_WORKSPACE} config user.name 'Agent Layer Verifier Replay' && "
                f"git -C {REMOTE_WORKSPACE} apply --binary --index {remote_patch} && "
                f"git -C {REMOTE_WORKSPACE} commit -m 'Replay retained provider patch'"
            )
        )
        if result.return_code != 0:
            detail = result.stderr or result.stdout or "no output"
            raise RuntimeError(f"apply retained provider patch: {detail}")

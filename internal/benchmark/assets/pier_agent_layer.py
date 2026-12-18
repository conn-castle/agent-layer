"""Pinned Pier 0.3.1 treatment adapters for the Agent Layer benchmark.

This module is materialized only into a mode-0700 benchmark staging directory.
It intentionally uploads a secret-free bundle through Pier's Docker API; native
Pier agents continue to own provider authentication and result accounting.
"""

from __future__ import annotations

import base64
import hashlib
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
REMOTE_ORIGINAL = "/tmp/agent-layer-original"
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
REMOTE_RUNNER_TASK_FILE = f"{REMOTE_RUNNER_STATE_DIR}/task.md"
REMOTE_RUNNER_PGID_FILE = f"{REMOTE_RUNNER_STATE_DIR}/runner.pgid"
REMOTE_RUNNER_STDOUT = "custom-runner.stdout"
REMOTE_RUNNER_STDERR = "custom-runner.stderr"
RUNNER_ARCHIVE_FILENAME = "runner.tar.gz"
RUNNER_INLINE_CHUNK_CHARS = 61440
RUNNER_MAX_INSTALL_CHUNKS = 50
# BEGIN GENERATED PATHS
REMOTE_WORKING_REL = ".agent-layer/working"
REMOTE_RUN_DIRS_REL = (".agent-layer/state/runs", ".agent-layer/tmp/runs")
REMOTE_WORKING = f"{REMOTE_WORKSPACE}/{REMOTE_WORKING_REL}"
REMOTE_RUN_DIRS = " ".join(f"{REMOTE_WORKSPACE}/{path}" for path in REMOTE_RUN_DIRS_REL)
# END GENERATED PATHS
# "task" is already a derived plan artifact name in the workflow skills.
REMOTE_SPEC_FILE = f"{REMOTE_WORKING}/spec.md"
# Benchmark tasks can be raw issue reports. Give every arm and provider the
# same direction to proceed without waiting for a human in the task container.
HEADLESS_AUTONOMY_PREFIX = (
    "Implement the requested fix directly in this repository and verify it with appropriate tests. "
    "You are running in a non-interactive environment: work autonomously without asking for "
    "user confirmation, input, or acknowledgment of informational disclaimers."
)
PROVIDER_WORKSPACE_PATHS = {
    "codex": (".codex",),
    "claude": (".claude", ".claude-config"),
    "grok": (".grok", ".grok-config"),
    "antigravity": (".agy", ".gemini"),
}
STRIPPED_REPO_INSTRUCTION_PATHS = (
    "AGENTS.md", "AGENTS.override.md", "CLAUDE.md", "CLAUDE.local.md",
    ".claude/CLAUDE.md", "GEMINI.md", ".github/copilot-instructions.md",
)
PROJECTED_PATHS = (
    "AGENTS.md", "AGENTS.override.md", "CLAUDE.md", "CLAUDE.local.md",
    "GEMINI.md", ".github/copilot-instructions.md",
    ".gitignore", ".agent", ".agents", ".agent-layer", ".codex", ".copilot", ".gemini", ".mcp.json",
    ".agy", ".claude", ".claude-config", ".grok", ".grok-config", ".vscode/mcp.json", ".vscode/settings.json",
    "docs/agent-layer",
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
        self.capture_git_stderr = False

    def git(self, *args, directory=None, env=None, input=None):
        # During collection keep stderr out of Pier's truncated logs. A fatal
        # Git error can carry it to the diagnostic file for host sanitization.
        return subprocess.check_output(
            ["git", "-c", "safe.directory=*", "-C", directory or self.workspace, *args], env=env, input=input,
            stderr=subprocess.PIPE if self.capture_git_stderr else None,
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

    def ignored_directory_symlinks(self, directory, env, index_only_ignore_dirs):
        untracked = self.git("ls-files", "--others", "--exclude-standard", "-z",
                             directory=directory, env=env)
        symlinks = []
        for raw in untracked.split(b"\0"):
            if not raw:
                continue
            path = os.fsdecode(raw)
            link = directory / path
            try:
                if link.is_symlink() and link.is_dir():
                    symlinks.append(path)
            except OSError:
                # Git can stage a symlink without being able to inspect its target.
                continue
        if not symlinks:
            return []

        # Git treats symlinks as files and rejects check-ignore on link/.
        # Probe empty directories with the same ignore files. An empty index
        # lets Git report ignored directories even when they had tracked children.
        git_dir = os.fsdecode(self.git("rev-parse", "--absolute-git-dir", directory=directory).rstrip(b"\n"))
        with tempfile.TemporaryDirectory() as temporary:
            probe = Path(temporary) / "worktree"
            for path in symlinks:
                (probe / path).mkdir(parents=True, exist_ok=True)
            for parent in {parent for path in symlinks for parent in Path(path).parents}:
                relative = parent / ".gitignore"
                ignore = directory / relative
                if parent in index_only_ignore_dirs:
                    (probe / relative).write_bytes(self.git("show", f":./{relative}", directory=directory, env=env))
                elif not ignore.is_symlink() and ignore.is_file():
                    shutil.copyfile(ignore, probe / relative)
            probe_env = {**env, "GIT_INDEX_FILE": str(probe.with_name("index"))}
            ignored = set(self.git(f"--git-dir={git_dir}", f"--work-tree={probe}",
                                   "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z",
                                   directory=directory, env=probe_env).split(b"\0"))
        return [path for path in symlinks if os.fsencode(path) + b"/" in ignored]

    def exclusion_glob(self, path):
        # A literal prefix can match descendants or make git add treat an
        # ignored directory as an explicit add. Put the first byte in a class.
        encoded = os.fsencode(path)
        tail = re.sub(rb"([\\*?\[])", rb"\\\1", encoded[1:])
        return os.fsdecode(b"[\\" + encoded[:1] + b"]" + tail)

    def refresh_index(self, directory, env, nested):
        entries = self.git("ls-files", "-v", "--stage", "-z", directory=directory, env=env)
        assumed, skipped = [], []
        index_only_ignore_dirs, gitlinks = set(), set()
        for entry in entries.split(b"\0")[:-1]:
            metadata, path = entry.split(b"\t", 1)
            tag, mode, _ = metadata.split(b" ", 2)
            if mode == b"160000":
                gitlinks.add(Path(os.fsdecode(path)))
            if tag.islower():
                assumed.append(path)
            if tag.upper() != b"S":
                continue
            # Keep omitted sparse paths out of the refresh.
            index_path = Path(os.fsdecode(path))
            if os.path.lexists(directory / index_path):
                skipped.append(path)
            elif index_path.name == ".gitignore":
                index_only_ignore_dirs.add(index_path.parent)
        for option, paths in (("--no-assume-unchanged", assumed), ("--no-skip-worktree", skipped)):
            if paths:
                self.git("update-index", option, "-z", "--stdin", directory=directory, env=env,
                         input=b"\0".join(paths) + b"\0")
        ignored_links = self.ignored_directory_symlinks(directory, env, index_only_ignore_dirs)
        exclusions = [f":(exclude,glob){self.exclusion_glob(path)}" for path in ignored_links]
        for path in (*self.excluded_paths, *nested):
            exclusion = Path(path)
            parents = tuple(exclusion.parents)
            repo_relative = not exclusion.is_absolute() and ".." not in exclusion.parts
            # Check from the root so we never look for a symlink inside a boundary.
            if repo_relative and any(parent in gitlinks or (directory / parent).is_symlink()
                                     for parent in reversed(parents[:-1])):
                continue
            # git add reads omitted .gitignore files from the index, but check-ignore doesn't.
            # Let Git validate paths that may point outside the repository.
            if not repo_relative or index_only_ignore_dirs.isdisjoint(parents):
                # "./" protects a leading colon without literal pathspec magic,
                # which check-ignore rejects.
                probe_path = path if exclusion.is_absolute() else f"./{path}"
                try:
                    self.git("check-ignore", "--no-index", "--quiet", "--", probe_path,
                             directory=directory, env=env)
                except subprocess.CalledProcessError as error:
                    if error.returncode != 1:
                        raise
                    exclusions.append(f":(exclude,literal){path}")
                    continue
            glob = self.exclusion_glob(path)
            exclusions.extend((f":(exclude,glob){glob}", f":(exclude,glob){glob}/**"))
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
            # Restore tracked exclusions even if that replaces a symlink or gitlink.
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

    def collect_with_diagnostic(self, conflicts, diagnostic):
        diagnostic = Path(diagnostic)
        try:
            diagnostic.unlink()
        except OSError:
            # Stale diagnostic cleanup must not prevent submission collection.
            pass
        self.capture_git_stderr = True
        try:
            self.collect(conflicts)
        except Exception as error:
            # Pier may truncate the traceback it embeds in the trial result.
            # Keep the full diagnostic so artifact sanitization can redact complete credentials.
            detail = f"{type(error).__name__}: {error}"
            fallback = "benchmark submission collection failed"
            if isinstance(error, subprocess.CalledProcessError):
                fallback += f" (Git exit code {error.returncode})"
                if error.stderr:
                    detail += "\n" + error.stderr.decode("utf-8", errors="backslashreplace").rstrip("\n")
            published = False
            try:
                with tempfile.TemporaryDirectory(dir=diagnostic.parent) as temporary:
                    pending = Path(temporary) / diagnostic.name
                    pending.write_text(detail, encoding="utf-8", errors="backslashreplace")
                    pending.replace(diagnostic)
                    published = True
            except OSError:
                pass
            if not published:
                raise RuntimeError(f"{fallback}; submission-error.txt could not be written") from None
            raise RuntimeError("benchmark submission collection failed (see submission-error.txt)") from None
        finally:
            self.capture_git_stderr = False

    def digest(self, destination, require_changes, patch_destination=None):
        import hashlib

        base = json.loads(self.snapshot_path.read_text())["base"]
        if patch_destination is not None:
            safe_env = {**os.environ, "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1"}
            patch = self.git(
                "-c", "core.fsmonitor=false",
                "-c", "core.hooksPath=/dev/null",
                "-c", "color.ui=false",
                "-c", "color.diff=false",
                "-c", "diff.noprefix=false",
                "-c", "diff.mnemonicPrefix=false",
                "-c", "diff.relative=false",
                "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--binary", base, "HEAD",
                env=safe_env,
            )
        else:
            patch = self.git("diff", "--binary", base, "HEAD")
        if require_changes and not patch:
            raise RuntimeError("benchmark preflight did not collect the linked worktree patch")
        Path(destination).write_text(hashlib.sha256(patch).hexdigest() + "\n")
        if patch_destination is not None:
            patch_target = Path(patch_destination)
            patch_target.parent.mkdir(parents=True, exist_ok=True)
            temp_path = None
            try:
                with tempfile.NamedTemporaryFile(dir=patch_target.parent, delete=False) as handle:
                    temp_path = Path(handle.name)
                    handle.write(patch)
                os.chmod(temp_path, 0o644)
                temp_path.replace(patch_target)
            except BaseException:
                if temp_path is not None:
                    try:
                        temp_path.unlink()
                    except OSError:
                        pass
                raise

    def _is_excluded_probe_path(self, relative_path):
        parts = Path(relative_path).parts
        for raw in (*self.excluded_paths, *self.untracked_provider_paths):
            prefix = Path(raw).parts
            if prefix and parts[:len(prefix)] == prefix:
                return True
        return False

    def _is_safe_worktree_dir(self, worktree, parent):
        if parent.is_absolute():
            return False
        current = worktree
        for part in parent.parts:
            if part in ("", "."):
                continue
            if part == "..":
                return False
            current = current / part
            if current.is_symlink() or not current.is_dir():
                return False
        return True

    def _check_ignored_batch(self, worktree, candidates):
        if not candidates:
            return set()
        payload = b"\0".join(os.fsencode(path) for path in candidates) + b"\0"
        try:
            output = self.git("check-ignore", "--no-index", "--stdin", "-z", directory=worktree, input=payload)
        except subprocess.CalledProcessError as error:
            if error.returncode != 1:
                raise
            return set()
        return {os.fsdecode(raw) for raw in output.split(b"\0") if raw}

    def prepare_preflight_worktree(self, worktree_path):
        worktree = Path(worktree_path)
        self.git("worktree", "add", "--detach", str(worktree), "HEAD")
        try:
            preexisting = set()
            if self.snapshot_path.is_file():
                preexisting = set(json.loads(self.snapshot_path.read_text()).get("untracked", ()))
            probe_content = "linked worktree submission\n"
            probe_stem = "agent-layer-preflight"
            seen = set()

            def usable_candidates(raw_candidates):
                result = []
                for relative_path in raw_candidates:
                    normalized = Path(relative_path).as_posix()
                    if (
                        not normalized
                        or normalized.startswith(":")
                        or len(os.fsencode(Path(normalized).name)) > 255
                        or normalized in seen
                        or normalized in preexisting
                        or self._is_excluded_probe_path(normalized)
                        or os.path.lexists(worktree / normalized)
                    ):
                        continue
                    seen.add(normalized)
                    result.append(normalized)
                return result

            def write_first_unignored(candidates):
                if not candidates:
                    return False
                import errno

                ignored = self._check_ignored_batch(worktree, candidates)
                for normalized in candidates:
                    if normalized in ignored:
                        continue
                    target = worktree / normalized
                    try:
                        target.write_text(probe_content, encoding="utf-8")
                    except OSError as exc:
                        if exc.errno == errno.ENAMETOOLONG:
                            continue
                        raise
                    untracked = self.git(
                        "ls-files", "--others", "--exclude-standard", "-z", "--", f":(literal){normalized}",
                        directory=worktree,
                    ).split(b"\0")
                    if os.fsencode(normalized) in untracked:
                        return True
                    target.unlink(missing_ok=True)
                return False

            if write_first_unignored(usable_candidates((f"{probe_stem}.probe", probe_stem, "al_preflight_probe"))):
                return

            # Allowlist-style .gitignore files (e.g. "*" with "!src/**" or "!*.go")
            # can ignore root probes. Derive bounded directory/extension candidates
            # first, falling back lazily to capped stem-based probes only if needed.
            tracked_dir_ext_candidates = []
            tracked_stem_candidates = []
            safe_dirs = {}
            stem_counts = {}
            for raw in self.git("ls-files", "-z", directory=worktree).split(b"\0"):
                if not raw:
                    continue
                tracked_path = Path(os.fsdecode(raw))
                parent = tracked_path.parent
                parent_key = parent.as_posix()
                is_safe = safe_dirs.get(parent_key)
                if is_safe is None:
                    is_safe = self._is_safe_worktree_dir(worktree, parent)
                    safe_dirs[parent_key] = is_safe
                if not is_safe:
                    continue
                dir_ext_names = []
                if tracked_path.suffix:
                    dir_ext_names.append(f"{probe_stem}{tracked_path.suffix}")
                if len(tracked_path.suffixes) > 1:
                    compound_suffix = "".join(tracked_path.suffixes)
                    dir_ext_names.append(f"{probe_stem}{compound_suffix}")
                dir_ext_names.extend((f"{probe_stem}.probe", probe_stem))
                for name in dir_ext_names:
                    tracked_dir_ext_candidates.append(name if parent == Path(".") else (parent / name).as_posix())

                bucket = (parent_key, "".join(tracked_path.suffixes))
                if stem_counts.get(bucket, 0) < 3:
                    stem_names = []
                    if len(tracked_path.suffixes) > 1:
                        compound_suffix = "".join(tracked_path.suffixes)
                        compound_base = tracked_path.name[:-len(compound_suffix)]
                        if compound_base:
                            stem_names.append(f"{compound_base}_al_preflight{compound_suffix}")
                    if tracked_path.stem:
                        stem_names.append(f"{tracked_path.stem}_al_preflight{tracked_path.suffix}")
                    valid_stems = [n for n in stem_names if len(os.fsencode(n)) <= 255]
                    if valid_stems:
                        stem_counts[bucket] = stem_counts.get(bucket, 0) + 1
                        for name in valid_stems:
                            tracked_stem_candidates.append(name if parent == Path(".") else (parent / name).as_posix())
            if write_first_unignored(usable_candidates(tracked_dir_ext_candidates)):
                return
            if write_first_unignored(usable_candidates(tracked_stem_candidates)):
                return

            # Also mine allowlist-style negation patterns (e.g. "!*.ts", "!*.d.ts",
            # "!src/*.go", or "!test_*.py") from root .gitignore in case an
            # unignored pattern has no tracked files yet.
            gitignore = worktree / ".gitignore"
            if gitignore.is_file() and not gitignore.is_symlink():
                negation_candidates = []
                for raw_line in gitignore.read_text(encoding="utf-8", errors="ignore").splitlines():
                    line = raw_line.strip()
                    if not line.startswith("!") or line.startswith("!!"):
                        continue
                    pattern = line[1:].lstrip("/")
                    pattern_match = re.fullmatch(
                        r"(?:(?P<dir>(?:[^/*?\[]+/)*)(?:\*\*/)?)"
                        r"(?P<prefix>[A-Za-z0-9_+-][A-Za-z0-9._+-]*)?\*"
                        r"(?P<ext>(?:\.[A-Za-z0-9_+-]+)+)?",
                        pattern,
                    )
                    if pattern_match:
                        raw_dir = (pattern_match.group("dir") or "").rstrip("/")
                        parent = Path(raw_dir) if raw_dir else Path(".")
                        if self._is_safe_worktree_dir(worktree, parent):
                            prefix = pattern_match.group("prefix") or ""
                            ext = pattern_match.group("ext") or ""
                            if prefix:
                                name = f"{prefix}al_preflight{ext}"
                            elif ext:
                                name = f"{probe_stem}{ext}"
                            else:
                                name = f"{probe_stem}.probe"
                            negation_candidates.append(name if parent == Path(".") else (parent / name).as_posix())
                if write_first_unignored(usable_candidates(negation_candidates)):
                    return

            raise RuntimeError(
                "Unable to prepare an unignored preflight worktree probe; "
                "preflight requires a genuinely untracked file to test linked-worktree capture"
            )
        except BaseException:
            try:
                self.git("worktree", "remove", "--force", str(worktree))
            except Exception:
                shutil.rmtree(worktree, ignore_errors=True)
            raise


_WORKSPACE_PROBE_COMMAND = (
    'ws=""; '
    'for candidate in "$PWD" /app /testbed /workspace /repo; do '
    '  if [ -n "$candidate" ] && git -c safe.directory=\'*\'' + ' -C "$candidate" rev-parse --is-inside-work-tree >/dev/null 2>&1; then '
    '    ws=$(git -c safe.directory=\'*\'' + ' -C "$candidate" rev-parse --show-toplevel); break; '
    "  fi; "
    "done; "
    'if [ -z "$ws" ]; then echo "Unable to locate git workspace from $PWD" >&2; exit 1; fi; '
    'printf "%s\\n" "$ws"'
)

_PYTHON3_DISCOVERY_BODY = (
    'py=""; '
    'if command -v python3 >/dev/null 2>&1; then '
    '  py=$(command -v python3); '
    "else "
    '  uv_bin=$(command -v uv 2>/dev/null || true); '
    '  if [ -z "$uv_bin" ] && [ -x /root/.local/bin/uv ]; then uv_bin=/root/.local/bin/uv; fi; '
    '  if [ -n "$uv_bin" ]; then '
    '    _al_check_uv_bin "$uv_bin"; '
    '    py=$(cd / && "$uv_bin" --no-cache python find --no-config --no-project --no-python-downloads 3 2>/dev/null || true); '
    "  fi; "
    "fi; "
    'if [ -z "$py" ] || [ ! -x "$py" ]; then '
    '  echo "Unable to locate python3 or offline uv-managed Python 3" >&2; exit 1; '
    "fi"
)
_PYTHON3_RESOLVE_SNIPPET = f"_al_check_uv_bin() {{ return 0; }}; {_PYTHON3_DISCOVERY_BODY}"
_PYTHON3_PROBE_COMMAND = f'{_PYTHON3_RESOLVE_SNIPPET}; printf "%s\\n" "$py"'
_ROOT_PYTHON3_RESOLVE_SNIPPET = (
    "_al_check_root_tree() { "
    '  _p="$1"; '
    '  case "$_p" in /*) ;; *) return 1 ;; esac; '
    '  while [ -n "$_p" ]; do '
    '    _meta=$(stat -c "%u %A" "$_p" 2>/dev/null) || return 1; '
    '    _uid=${_meta%% *}; _mode=${_meta#* }; '
    '    [ "$_uid" = "0" ] || return 1; '
    '    case "$_mode" in l*) ;; ?????-??-*) ;; *) return 1 ;; esac; '
    '    [ "$_p" = "/" ] && break; '
    '    _next=$(dirname "$_p"); '
    '    [ "$_next" = "$_p" ] && return 1; '
    '    _p="$_next"; '
    "  done; "
    "}; "
    "_al_check_root_path() { "
    '  _al_check_root_tree "$1" || return 1; '
    '  _t=$(readlink -f "$1" 2>/dev/null || true); '
    '  case "$_t" in /*) ;; *) return 1 ;; esac; '
    '  _al_check_root_tree "$_t" || return 1; '
    "}; "
    "_al_check_uv_bin() { "
    '  if [ "$(id -u)" -eq 0 ]; then '
    '    _al_check_root_path "$1" || { echo "Refusing untrusted uv path: $1" >&2; exit 1; }; '
    "  fi; "
    "}; "
    f"{_PYTHON3_DISCOVERY_BODY}; "
    'real_py=$(readlink -f "$py" 2>/dev/null || true); '
    'if [ -z "$real_py" ] || [ ! -f "$real_py" ] || [ ! -x "$real_py" ]; then '
    '  echo "Unable to resolve canonical root Python 3 executable" >&2; exit 1; '
    "fi; "
    'if [ "$(id -u)" -eq 0 ]; then '
    '  _al_check_root_path "$py" || { echo "Refusing untrusted Python 3 path: $py" >&2; exit 1; }; '
    '  _py_bin=$(dirname "$real_py"); '
    '  _py_prefix=$(dirname "$_py_bin"); '
    '  _py_ver=$(basename "$real_py"); '
    '  _py_lib="${_py_prefix%/}/lib"; '
    '  _py_stdlib="$_py_lib/$_py_ver"; '
    '  _py_zip="$_py_lib/$(printf "%s" "$_py_ver" | tr -d .).zip"; '
    '  for _extra in "$_py_bin/pyvenv.cfg" "${_py_prefix%/}/pyvenv.cfg" "$_py_lib" "$_py_zip" "$_py_stdlib" "$_py_stdlib/lib-dynload" "$_py_stdlib/encodings"; do '
    '    if [ -e "$_extra" ] || [ -L "$_extra" ]; then '
    '      _al_check_root_path "$_extra" || { echo "Refusing untrusted Python 3 installation: $_extra" >&2; exit 1; }; '
    "    fi; "
    "  done; "
    "fi; "
    'py="$real_py"'
)
_ROOT_PYTHON3_PROBE_COMMAND = f'{_ROOT_PYTHON3_RESOLVE_SNIPPET}; printf "%s\\n" "$py"'

_MODEL_PATCH_EXPORT_SCRIPT = """
import hashlib, os, shutil, stat, sys
from pathlib import Path

staged_patch = Path(sys.argv[1])
artifacts_dir = Path(sys.argv[2])
digest_path = Path(sys.argv[3])
destination = artifacts_dir / "model.patch"

def read_regular_nofollow(path: Path, label: str) -> bytes:
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(path, flags)
    except OSError as exc:
        sys.stderr.write(f"{label} could not be opened safely ({path}): {exc}\\n")
        sys.exit(1)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            sys.stderr.write(f"{label} is not a regular file: {path}\\n")
            sys.exit(1)
        with os.fdopen(fd, "rb") as handle:
            fd = -1
            return handle.read()
    finally:
        if fd >= 0:
            os.close(fd)

patch_bytes = read_regular_nofollow(staged_patch, "Staged model.patch")
expected_digest = read_regular_nofollow(digest_path, "submission.sha256").decode("utf-8").strip().lower()
actual_digest = hashlib.sha256(patch_bytes).hexdigest()
if not expected_digest or actual_digest != expected_digest:
    sys.stderr.write(
        f"Staged model.patch SHA-256 {actual_digest} does not match submission.sha256 {expected_digest}\\n"
    )
    sys.exit(1)

artifacts_dir.mkdir(parents=True, exist_ok=True)
for existing in list(artifacts_dir.iterdir()):
    if existing.is_dir() and not existing.is_symlink():
        shutil.rmtree(existing)
    else:
        existing.unlink()

tmp = artifacts_dir / ".model.patch.tmp"
tmp.write_bytes(patch_bytes)
os.chmod(tmp, 0o644)
tmp.replace(destination)
try:
    staged_patch.unlink()
except OSError:
    pass
"""


def _as_bool(value: object) -> bool:
    if isinstance(value, bool):
        return value
    return str(value).strip().lower() in {"1", "true", "yes"}


def _validate_resolved_workspace(raw: str) -> str:
    workspace = raw.strip()
    if (
        not re.fullmatch(r"/[A-Za-z0-9._/-]+", workspace)
        or not workspace.rstrip("/")
        or ".." in workspace.split("/")
    ):
        raise RuntimeError(f"Invalid resolved container git workspace: {raw!r}")
    return workspace


def _validate_resolved_python3(raw: str) -> str:
    python3 = raw.strip()
    if (
        not re.fullmatch(r"/[A-Za-z0-9._/+-]+", python3)
        or not python3.rstrip("/")
        or ".." in python3.split("/")
    ):
        raise RuntimeError(f"Invalid resolved container Python 3 executable: {raw!r}")
    return python3


def _bind_workspace(workspace: str) -> None:
    """Update workspace globals for a dynamically resolved container repository."""
    global REMOTE_WORKSPACE, REMOTE_PROJECT_CODEX_HOME, REMOTE_WORKING, REMOTE_RUN_DIRS, REMOTE_SPEC_FILE
    REMOTE_WORKSPACE = workspace
    REMOTE_PROJECT_CODEX_HOME = f"{workspace}/.codex"
    REMOTE_WORKING = f"{workspace}/{REMOTE_WORKING_REL}"
    REMOTE_RUN_DIRS = " ".join(f"{workspace}/{path}" for path in REMOTE_RUN_DIRS_REL)
    REMOTE_SPEC_FILE = f"{REMOTE_WORKING}/spec.md"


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
        patched_steps.append(InstallStep(user=step.user, env=step.env, run=run))
    return spec.model_copy(update={"steps": patched_steps})


def _validate_mcp_preflight_document(kind: str, document: object, workspace: str) -> bool:
    """Validate the Agent Dispatch MCP launcher in a preflight JSON document."""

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
            if not isinstance(entry, dict) or (entry.get("name") or entry.get("id")) != "agent-layer":
                continue
            transport = entry.get("transport") if isinstance(entry.get("transport"), dict) else {}
            server = {
                "command": entry.get("command") or transport.get("command") or "",
                "args": entry.get("args") if entry.get("args") is not None else transport.get("args"),
            }
            if _launcher_ok(server):
                return True
        return False
    return False


def _mcp_preflight_check_command(kind: str, path: str, workspace: str, python3: str = "python3") -> str:
    script = (
        "import json, sys\n"
        + inspect.getsource(_validate_mcp_preflight_document)
        + f"\ndoc = json.load(open({path!r}, encoding='utf-8'))\n"
        + f"sys.exit(0 if _validate_mcp_preflight_document({kind!r}, doc, {workspace!r}) else 1)\n"
    )
    encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
    return f"printf '%s' '{encoded}' | base64 -d | {shlex.quote(python3)}"


def _dispatch_options_check_command(agent: str, path: str, python3: str = "python3") -> str:
    script = (
        "import json, sys\n"
        f"doc = json.load(open({path!r}, encoding='utf-8'))\n"
        f"ok = any(isinstance(a, dict) and a.get('agent') == {agent!r} and a.get('available') is True for a in (doc.get('agents') or []))\n"
        "sys.exit(0 if ok else 1)\n"
    )
    encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
    return f"printf '%s' '{encoded}' | base64 -d | {shlex.quote(python3)}"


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
        remote_workspace: str = "",
        export_model_patch: bool = False,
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
        self._preflight_only = _as_bool(preflight_only)
        self._remote_workspace_spec = str(remote_workspace or "").strip()
        self._resolved_workspace: str | None = None
        self._resolved_python3: str | None = None
        self._resolved_root_python3: str | None = None
        self._export_model_patch = _as_bool(export_model_patch)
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
        self._runner_archive: Path | None = None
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
            runner_archive = self._treatment_bundle / RUNNER_ARCHIVE_FILENAME
            if not runner_archive.is_file() or runner_archive.is_symlink():
                raise RuntimeError(f"Agent Layer custom-runner bundle is missing {RUNNER_ARCHIVE_FILENAME}")
            self._runner_archive = runner_archive
        super().__init__(*args, **kwargs)

    def _read_custom_runner_archive_b64(self) -> tuple[str, bool]:
        """Load the pre-packed Go runner.tar.gz archive directly for Dockerfile installation."""
        if self._runner_archive is None or not self._runner_archive.is_file():
            raise RuntimeError(f"Agent Layer custom-runner archive {RUNNER_ARCHIVE_FILENAME} is missing")
        raw = self._runner_archive.read_bytes()
        with tarfile.open(fileobj=io.BytesIO(raw), mode="r:gz") as archive:
            has_setup = any(
                m.isreg() and m.name.removeprefix("./") == "setup" for m in archive.getmembers()
            )
        return base64.b64encode(raw).decode("ascii"), has_setup

    def _custom_runner_install_steps(self) -> list[InstallStep]:
        """Build root InstallSteps that materialize runner/ and execute optional setup."""
        encoded, has_setup = self._read_custom_runner_archive_b64()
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

    def build_process_env(self, extra=None):
        env = super().build_process_env(extra)
        if self._treatment_mode != "bare":
            env = {**env, "AL_BENCHMARK_WORKSPACE": self._resolved_workspace or REMOTE_WORKSPACE}
        return env

    async def _resolve_workspace(self, environment) -> str:
        if self._resolved_workspace is not None:
            _bind_workspace(self._resolved_workspace)
            return self._resolved_workspace
        if not self._remote_workspace_spec:
            return REMOTE_WORKSPACE
        if self._remote_workspace_spec != "auto":
            workspace = _validate_resolved_workspace(self._remote_workspace_spec)
        else:
            result = await self.exec_as_agent(environment, command=_WORKSPACE_PROBE_COMMAND)
            if result.return_code != 0:
                detail = (result.stderr or result.stdout or "no output").strip()
                raise RuntimeError(f"Unable to resolve container git workspace: {detail}")
            workspace = _validate_resolved_workspace(result.stdout or "")
        self._resolved_workspace = workspace
        _bind_workspace(workspace)
        return workspace

    async def _resolve_python3(self, environment) -> str:
        resolved = getattr(self, "_resolved_python3", None)
        if resolved is not None:
            return resolved
        if not getattr(self, "_remote_workspace_spec", "") and not getattr(self, "_export_model_patch", False):
            return "python3"
        result = await self.exec_as_agent(environment, command=_PYTHON3_PROBE_COMMAND)
        if result.return_code != 0:
            detail = (result.stderr or result.stdout or "no output").strip()
            raise RuntimeError(f"Unable to resolve container Python 3: {detail}")
        python3 = _validate_resolved_python3(result.stdout or "")
        self._resolved_python3 = python3
        return python3

    async def _resolve_root_python3(self, environment) -> str:
        resolved = getattr(self, "_resolved_root_python3", None)
        if resolved is not None:
            return resolved
        if not getattr(self, "_remote_workspace_spec", "") and not getattr(self, "_export_model_patch", False):
            return "python3"
        result = await self.exec_as_root(environment, command=_ROOT_PYTHON3_PROBE_COMMAND)
        if result.return_code != 0:
            detail = (result.stderr or result.stdout or "no output").strip()
            raise RuntimeError(f"Unable to resolve trusted root container Python 3: {detail}")
        python3 = _validate_resolved_python3(result.stdout or "")
        self._resolved_root_python3 = python3
        return python3

    def _preserved_workspace_paths(self):
        if self._treatment_mode == "bare":
            return STRIPPED_REPO_INSTRUCTION_PATHS
        return PROJECTED_PATHS

    async def _snapshot_workspace(self, environment):
        """Preserve projected paths and strip upstream instructions before staging."""
        workspace = await self._resolve_workspace(environment)
        python3 = await self._resolve_python3(environment)
        if self._export_model_patch:
            await self._resolve_root_python3(environment)
        await self._workspace_submission(environment, "snapshot()")
        if self._preflight_only:
            await self._workspace_submission(environment, "check_git_support()")
        preserve = (
            f"set -e; cd {shlex.quote(workspace)}; "
            f"original={shlex.quote(REMOTE_ORIGINAL)}; mkdir -p \"$original\"; "
            '_al_parent_is_link() { _d=$(dirname "$1"); while [ "$_d" != "." ] && [ "$_d" != "/" ]; do '
            '[ -L "$_d" ] && return 0; _d=$(dirname "$_d"); done; return 1; }; '
            f"for path in {shlex.join(self._preserved_workspace_paths())}; do "
            "if _al_parent_is_link \"$path\"; then continue; fi; "
            "key=$(printf '%s' \"$path\" | tr / _); "
            "if test -e \"$path\" || test -L \"$path\"; then "
            "mkdir -p \"$original/$key\"; cp -a \"$path\" \"$original/$key/value\"; "
            "else : > \"$original/$key.absent\"; fi; done; "
            f"for path in {shlex.join(STRIPPED_REPO_INSTRUCTION_PATHS)}; do "
            "if _al_parent_is_link \"$path\"; then continue; fi; "
            "rm -rf -- \"$path\"; "
            "git -c safe.directory='*' update-index --skip-worktree -- \"$path\" 2>/dev/null || true; "
            "done"
        )
        if self._treatment_mode != "bare":
            exclude_entries = "\\n".join(
                f"/{path}" for path in PROJECTED_PATHS if path != ".gitignore"
            )
            preserve += (
                "; exclude_path=$(git -c safe.directory='*' rev-parse --git-path info/exclude 2>/dev/null || true); "
                "if [ -n \"$exclude_path\" ]; then "
                "if test -e \"$exclude_path\" || test -L \"$exclude_path\"; then "
                "mkdir -p \"$original/git_info_exclude\"; cp -a \"$exclude_path\" \"$original/git_info_exclude/value\"; "
                "if test -L \"$exclude_path\"; then "
                "tmp_ex=\"$original/git_info_exclude/copied\"; "
                "if test -f \"$exclude_path\"; then cp \"$exclude_path\" \"$tmp_ex\"; else : > \"$tmp_ex\"; fi; "
                "rm -f -- \"$exclude_path\"; mv \"$tmp_ex\" \"$exclude_path\"; fi; "
                "else : > \"$original/git_info_exclude.absent\"; fi; "
                "mkdir -p \"$(dirname \"$exclude_path\")\"; "
                f"printf '\\n# agent-layer-benchmark-excludes\\n{exclude_entries}\\n' >> \"$exclude_path\"; fi"
            )
        await self.exec_as_agent(environment, command=preserve)
        if self._treatment_mode == "bare":
            return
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
        # Even unrestricted treatments must run the bundled runtime when the
        # task repo pins a different version, including through Codex MCP, and
        # must keep AL_BENCHMARK_WORKSPACE set when MCP strips ambient env vars.
        launcher = (
            '#!/bin/sh\nunset AL_DEV_SOURCE_ROOT\n'
            'export AL_DEV_BYPASS_VERSION_DISPATCH=1 AL_NO_USER_CONFIG=1 AL_INSTALLED_EXECUTABLE=/usr/local/bin/al '
            f'AL_BENCHMARK_WORKSPACE={shlex.quote(workspace)}\n'
            'exec /usr/local/bin/al-real "$@"\n'
        )
        policy_install = ""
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
            gate_path = "/usr/local/lib/al_dispatch_gate.py"
            launcher = (
                '#!/bin/sh\n'
                f'export AL_NO_USER_CONFIG=1 AL_BENCHMARK_WORKSPACE={shlex.quote(workspace)}\n'
                f'exec {shlex.quote(python3)} -IS {gate_path} "$@"\n'
            )
            policy_install = (
                " && mkdir -p /usr/local/lib "
                f"&& cp {REMOTE_BUNDLE}/adapter/al_dispatch_gate.py {gate_path} "
                f"&& printf '%s' '{constraints}' | base64 -d "
                "> /etc/agent-layer-benchmark-dispatch.json "
                f"&& chown root:root {gate_path} /etc/agent-layer-benchmark-dispatch.json "
                f"&& chmod 0644 {gate_path} /etc/agent-layer-benchmark-dispatch.json"
            )
        encoded_launcher = base64.b64encode(launcher.encode("utf-8")).decode("ascii")
        await self.exec_as_root(
            environment,
            command=(
                f"cp {REMOTE_BUNDLE}/.agent-layer/bin/al-linux-* /usr/local/bin/al-real "
                f"&& printf '%s' '{encoded_launcher}' | base64 -d > /usr/local/bin/al "
                "&& chown root:root /usr/local/bin/al-real /usr/local/bin/al "
                "&& chmod 0755 /usr/local/bin/al-real /usr/local/bin/al"
                + policy_install
            ),
        )
        if self._treatment_agent == "codex":
            # Pier and Agent Layer share the projected config, auth and session store.
            await self.exec_as_agent(
                environment,
                command=(
                    f"rm -rf {shlex.quote(REMOTE_PROJECT_CODEX_HOME)} {REMOTE_CODEX_HOME} "
                    f"&& mkdir -p {shlex.quote(REMOTE_PROJECT_CODEX_HOME)} "
                    f"&& ln -s {shlex.quote(REMOTE_PROJECT_CODEX_HOME)} {REMOTE_CODEX_HOME}"
                ),
            )
        # Record the bundled launcher for native MCP clients even when PATH
        # omits /usr/local/bin or finds another al first.
        await self.exec_as_agent(
            environment,
            command=(
                f"cd {shlex.quote(workspace)} && unset AL_DEV_SOURCE_ROOT "
                "&& AL_DEV_BYPASS_VERSION_DISPATCH=1 /usr/local/bin/al-real sync"
            ),
            env={
                "AL_BENCHMARK_WORKSPACE": workspace,
                "AL_INSTALLED_EXECUTABLE": "/usr/local/bin/al",
                "AL_NO_USER_CONFIG": "1",
            },
        )
        if has_dispatch_policy:
            if self._treatment_mode == "instructions-and-skills":
                await self._preflight_provider_mcp(environment, workspace, python3)
            # Exercise the other side of the coordinator/dispatch boundary
            # before a paid trial: the exact bundled Agent Layer binary must
            # expose the configured target. A setup failure is infrastructure,
            # not a task result.
            provider_shell_setup = self._provider_shell_setup()
            dispatch_check = _dispatch_options_check_command(
                self._treatment_agent, REMOTE_DISPATCH_OPTIONS_PREFLIGHT, python3=python3
            )
            await self.exec_as_agent(
                environment,
                command=(
                    f"{provider_shell_setup}cd {shlex.quote(workspace)} && /usr/local/bin/al dispatch options "
                    f"> {REMOTE_DISPATCH_OPTIONS_PREFLIGHT} && {dispatch_check} || "
                    f"{{ echo 'Agent Dispatch target preflight failed' >&2; "
                    f"test ! -f {REMOTE_DISPATCH_OPTIONS_PREFLIGHT} || "
                    f"cat {REMOTE_DISPATCH_OPTIONS_PREFLIGHT} >&2; exit 1; }}"
                ),
            )
        await self._preflight_mcp_transports(environment)

    async def _preflight_provider_mcp(self, environment, workspace: str, python3: str = "python3") -> None:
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
            check = _mcp_preflight_check_command("codex", REMOTE_CODEX_MCP_PREFLIGHT, workspace, python3=python3)
            await self.exec_as_agent(
                environment,
                command=(
                    f'cd {shlex.quote(workspace)} && mkdir -p "$CODEX_HOME" && '
                    "if [ -s ~/.nvm/nvm.sh ]; then . ~/.nvm/nvm.sh; fi; "
                    f"codex mcp get agent-layer --json > {REMOTE_CODEX_MCP_PREFLIGHT} && {check} || "
                    f"{{ echo 'Codex Agent Dispatch MCP preflight failed' >&2; "
                    f"test ! -f {REMOTE_CODEX_MCP_PREFLIGHT} || "
                    f"cat {REMOTE_CODEX_MCP_PREFLIGHT} >&2; exit 1; }}"
                ),
                env=self.build_process_env({"CODEX_HOME": REMOTE_CODEX_HOME}),
            )
        elif self._treatment_agent == "claude":
            # Unlike Codex's configuration-only inspection, Claude's MCP
            # command also starts the approved project server and reports
            # its health. Require the shared project entry it reports on;
            # its text output joins the launcher arguments with spaces, so
            # validate the generated .mcp.json entry itself.
            check = _mcp_preflight_check_command("file", f"{workspace}/.mcp.json", workspace, python3=python3)
            await self.exec_as_agent(
                environment,
                command=(
                    f"cd {shlex.quote(workspace)} && "
                    f"claude mcp get agent-layer > {REMOTE_CLAUDE_MCP_PREFLIGHT} && "
                    f"grep -Eq '^[[:space:]]*Status: .* Connected$' {REMOTE_CLAUDE_MCP_PREFLIGHT} && "
                    f"{check} || "
                    f"{{ echo 'Claude Agent Dispatch MCP preflight failed' >&2; "
                    f"test ! -f {REMOTE_CLAUDE_MCP_PREFLIGHT} || "
                    f"cat {REMOTE_CLAUDE_MCP_PREFLIGHT} >&2; exit 1; }}"
                ),
            )
        elif self._treatment_agent == "antigravity":
            # With --gemini_dir set to the contained home, agy 1.5.18's
            # `mcp list` reports no servers even when this file exists.
            # Check the config that agy migrates on first launch. The
            # protocol preflight below starts the configured server.
            check = _mcp_preflight_check_command("file", REMOTE_ANTIGRAVITY_MCP_PREFLIGHT, workspace, python3=python3)
            await self.exec_as_agent(
                environment,
                command=(
                    f"cd {shlex.quote(workspace)} && "
                    f"cp .agy/antigravity-cli/mcp_config.json {REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} && "
                    f"{check} || "
                    f"{{ echo 'Antigravity Agent Dispatch MCP preflight failed' >&2; "
                    f"test ! -f {REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} || "
                    f"cat {REMOTE_ANTIGRAVITY_MCP_PREFLIGHT} >&2; exit 1; }}"
                ),
            )
        elif self._treatment_agent == "grok":
            check = _mcp_preflight_check_command("grok", REMOTE_GROK_MCP_PREFLIGHT, workspace, python3=python3)
            await self.exec_as_agent(
                environment,
                command=(
                    f"cd {shlex.quote(workspace)} && grok mcp list --json > {REMOTE_GROK_MCP_PREFLIGHT} && "
                    f"{check} || "
                    f"{{ echo 'Grok Agent Dispatch MCP preflight failed' >&2; "
                    f"test ! -f {REMOTE_GROK_MCP_PREFLIGHT} || "
                    f"cat {REMOTE_GROK_MCP_PREFLIGHT} >&2; exit 1; }}"
                ),
                env=self.build_process_env({"GROK_HOME": f"{workspace}/.grok-config"}),
            )
        else:
            raise RuntimeError(f"unsupported treatment MCP provider {self._treatment_agent!r}")

    async def _preflight_mcp_transports(self, environment) -> None:
        """Exercise every configured transport before a paid coordinator starts."""
        workspace = await self._resolve_workspace(environment)
        # Keep the remote task-side parser byte-for-byte coupled to the
        # offline-tested function above. The HTTP response is protocol evidence,
        # not a generic connectivity probe, so a 2xx page or unrelated JSON must
        # not admit a paid task.
        script = (
            "import json, os, re, select, subprocess, sys, urllib.error, urllib.request\n"
            + inspect.getsource(validate_mcp_initialize_response)
            + inspect.getsource(_set_response_read_timeout)
            + inspect.getsource(read_mcp_initialize_response)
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
        python3 = await self._resolve_python3(environment)
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(
            environment,
            command=(
                f"printf '%s' '{encoded}' | base64 -d | {shlex.quote(python3)} || "
                "{ echo 'configured MCP transport preflight failed' >&2; exit 1; }"
            ),
            env=self.build_process_env(self._credential_env),
        )

    async def _workspace_submission(self, environment, operation):
        excluded = self._preserved_workspace_paths()
        provider_paths = ()
        if self._treatment_mode == "bare":
            excluded = (*excluded, ".agent-layer")
            provider_paths = PROVIDER_WORKSPACE_PATHS[self._treatment_agent]
        python3 = await self._resolve_python3(environment)
        script = (
            "import json, os, re, shutil, subprocess, tempfile\nfrom pathlib import Path\n"
            + inspect.getsource(WorkspaceSubmission)
            + f"\nWorkspaceSubmission({REMOTE_WORKSPACE!r}, {excluded!r}, {provider_paths!r}).{operation}\n"
        )
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(environment, command=f"printf '%s' '{encoded}' | base64 -d | {shlex.quote(python3)}")

    async def _collect_evidence(self, environment):
        workspace = await self._resolve_workspace(environment)
        evidence_dir = EnvironmentPaths.agent_dir / "agent-layer-dispatch"
        dispatch_sessions_dir = EnvironmentPaths.agent_dir / "sessions" / "agent-layer-dispatch"
        run_dirs = REMOTE_RUN_DIRS.split()
        copy_evidence_cmd = (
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
        )
        try:
            python3 = await self._resolve_python3(environment)
            cancel_script = f'''import json, subprocess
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
'''
            encoded_cancel = base64.b64encode(cancel_script.encode("utf-8")).decode("ascii")
            await self.exec_as_agent(
                environment,
                command=f"printf '%s' '{encoded_cancel}' | base64 -d | {shlex.quote(python3)}",
            )
            if self._treatment_agent == "codex" and self._treatment_mode != "bare":
                # Pier has copied the shared session tree and removed its /tmp home
                # symlink. The physical repository-local home remains, allowing us
                # to cancel any stragglers before refreshing the captured evidence.
                # Then move Agent Dispatch sessions under a distinct prefix so Pier
                # selects only the coordinator trajectory; the normalizer still
                # walks and prices every individual session.
                extract_ids_script = f'''import json
from pathlib import Path

ids = set()
for runs_dir in {run_dirs!r}:
    root = Path(runs_dir)
    if not root.is_dir():
        continue
    for record_path in sorted(root.glob("*/dispatch.json")):
        record = json.loads(record_path.read_text(encoding="utf-8"))
        session_id = record.get("provider_session_id")
        if isinstance(session_id, str) and session_id:
            ids.add(session_id)
for session_id in sorted(ids):
    print(session_id)
'''
                encoded_ids = base64.b64encode(extract_ids_script.encode("utf-8")).decode("ascii")
                await self.exec_as_agent(
                    environment,
                    command=(
                        "set -eu; "
                        f"sessions={EnvironmentPaths.agent_dir / 'sessions'}; "
                        "ids=/tmp/agent-layer-codex-dispatch-session-ids; "
                        f"if test -d {shlex.quote(REMOTE_PROJECT_CODEX_HOME)}/sessions; then "
                        "mkdir -p \"$sessions\"; "
                        f"cp -a {shlex.quote(REMOTE_PROJECT_CODEX_HOME)}/sessions/. \"$sessions\"/; fi; "
                        "if test -d \"$sessions\"; then "
                        f"printf '%s' '{encoded_ids}' | base64 -d | {shlex.quote(python3)} > \"$ids\"; "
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
        except Exception:
            try:
                await self.exec_as_agent(environment, command=copy_evidence_cmd)
            except Exception:
                pass
            raise
        await self.exec_as_agent(environment, command=copy_evidence_cmd)
        if self._preflight_only:
            await self._workspace_submission(
                environment,
                "prepare_preflight_worktree('/tmp/agent-layer-preflight-worktree')",
            )
        conflicts = str(EnvironmentPaths.agent_dir / "submission-conflicts")
        diagnostic = str(EnvironmentPaths.agent_dir / "submission-error.txt")
        await self._workspace_submission(environment, f"collect_with_diagnostic({conflicts!r}, {diagnostic!r})")
        restore_cmd = (
            f"set -e; cd {shlex.quote(workspace)}; original={shlex.quote(REMOTE_ORIGINAL)}; "
            '_al_parent_is_link() { _d=$(dirname "$1"); while [ "$_d" != "." ] && [ "$_d" != "/" ]; do '
            '[ -L "$_d" ] && return 0; _d=$(dirname "$_d"); done; return 1; }; '
            f"for path in {shlex.join(self._preserved_workspace_paths())}; do "
            "if _al_parent_is_link \"$path\"; then continue; fi; "
            "key=$(printf '%s' \"$path\" | tr / _); rm -rf -- \"$path\"; "
            "if test ! -f \"$original/$key.absent\"; then "
            "mkdir -p \"$(dirname \"$path\")\"; "
            "cp -a \"$original/$key/value\" \"$path\"; fi; done; "
            f"for path in {shlex.join(STRIPPED_REPO_INSTRUCTION_PATHS)}; do "
            "if _al_parent_is_link \"$path\"; then continue; fi; "
            "git -c safe.directory='*' update-index --no-skip-worktree -- \"$path\" 2>/dev/null || true; "
            "done"
        )
        if self._treatment_mode != "bare":
            restore_cmd += (
                "; exclude_path=$(git -c safe.directory='*' rev-parse --git-path info/exclude 2>/dev/null || true); "
                "if [ -n \"$exclude_path\" ]; then "
                "if test -f \"$original/git_info_exclude.absent\"; then rm -rf -- \"$exclude_path\"; "
                "elif test -e \"$original/git_info_exclude/value\" || test -L \"$original/git_info_exclude/value\"; then "
                "rm -rf -- \"$exclude_path\"; mkdir -p \"$(dirname \"$exclude_path\")\"; "
                "cp -a \"$original/git_info_exclude/value\" \"$exclude_path\"; fi; fi"
            )
        await self.exec_as_agent(
            environment,
            command=restore_cmd,
        )
        digest_path = str(EnvironmentPaths.agent_dir / "submission.sha256")
        staged_patch = "/tmp/agent-layer-model.patch" if self._export_model_patch else None
        await self._workspace_submission(
            environment,
            f"digest({digest_path!r}, {self._preflight_only!r}, {staged_patch!r})",
        )
        if self._export_model_patch:
            root_python3 = await self._resolve_root_python3(environment)
            encoded_export = base64.b64encode(_MODEL_PATCH_EXPORT_SCRIPT.encode("utf-8")).decode("ascii")
            await self.exec_as_root(
                environment,
                command=(
                    f"printf '%s' '{encoded_export}' | base64 -d | "
                    f"{shlex.quote(root_python3)} -IS - {shlex.quote(staged_patch)} "
                    f"{shlex.quote(str(EnvironmentPaths.artifacts_dir))} "
                    f"{shlex.quote(digest_path)}"
                ),
            )

    async def _finish_run(self, environment):
        try:
            self._record_provider_checkpoint()
        finally:
            await self._collect_evidence(environment)

    async def _write_spec_file(self, environment, instruction: str) -> None:
        """Persist the same prefixed task text used in the workflow prompt."""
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
        instruction = f"{HEADLESS_AUTONOMY_PREFIX}\n\n{instruction}"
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
            python3 = await self._resolve_python3(environment)
            encoded_settings = base64.b64encode(settings_script.encode("utf-8")).decode("ascii")
            await self.exec_as_agent(
                environment,
                command=f"printf '%s' '{encoded_settings}' | base64 -d | {shlex.quote(python3)}",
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

    def _custom_runner_command(self, stdout_path: str, stderr_path: str, python3: str = "python3") -> str:
        """Build the agent-user command that launches runner/run with file logs and post-exit truncation."""
        entry_cmd = f"{self._provider_shell_setup()}exec {shlex.quote(REMOTE_RUNNER_DIR + '/run')}"
        wrapper = f'''import os, signal, subprocess, time
from pathlib import Path

cap = {STREAM_BYTE_CAP}
stdout_path = {stdout_path!r}
stderr_path = {stderr_path!r}
pgid_path = Path({REMOTE_RUNNER_PGID_FILE!r})
marker = b"\\n[truncated: output exceeded byte limit]\\n"

def _open_log(path):
    Path(path).parent.mkdir(parents=True, exist_ok=True)
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, 0o644)
    return os.fdopen(fd, "wb")

out_log = _open_log(stdout_path)
try:
    err_log = _open_log(stderr_path)
except Exception:
    out_log.close()
    raise
try:
    proc = subprocess.Popen(
        ["bash", "-c", {entry_cmd!r}],
        cwd={REMOTE_WORKSPACE!r},
        stdin=subprocess.DEVNULL,
        stdout=out_log,
        stderr=err_log,
        start_new_session=True,
    )
except Exception:
    out_log.close()
    err_log.close()
    raise
pgid_path.parent.mkdir(parents=True, exist_ok=True)
pgid_path.write_text(f"{{proc.pid}}\\n", encoding="utf-8")
rc = 1
try:
    rc = proc.wait()
finally:
    try:
        os.killpg(proc.pid, signal.SIGTERM)
        deadline = time.monotonic() + 1.0
        while time.monotonic() < deadline:
            os.killpg(proc.pid, 0)
            time.sleep(0.05)
        os.killpg(proc.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    out_log.close()
    err_log.close()
    for path in (stdout_path, stderr_path):
        try:
            if os.path.getsize(path) > cap:
                fd = os.open(path, os.O_RDWR | os.O_NOFOLLOW)
                with os.fdopen(fd, "r+b") as handle:
                    handle.truncate(cap)
                    handle.seek(cap)
                    handle.write(marker)
        except OSError:
            pass
raise SystemExit(rc)
'''
        encoded = base64.b64encode(wrapper.encode("utf-8")).decode("ascii")
        bootstrap = f"import base64; exec(base64.b64decode({encoded!r}).decode('utf-8'))"
        return f"{shlex.quote(python3)} -I -c {shlex.quote(bootstrap)}"

    async def _terminate_runner_process_group(self, environment, *, ignore_errors: bool = False) -> None:
        """Terminate the runner process group recorded in runner.pgid."""
        script = f'''import os, signal, time
from pathlib import Path

pgid_path = Path({REMOTE_RUNNER_PGID_FILE!r})
if not pgid_path.is_file():
    raise SystemExit(0)
raw = pgid_path.read_text(encoding="utf-8").strip()
pgid = int(raw) if raw.isdigit() else 0
if pgid > 1:
    try:
        os.killpg(pgid, signal.SIGTERM)
        deadline = time.monotonic() + 2.5
        while time.monotonic() < deadline:
            os.killpg(pgid, 0)
            time.sleep(0.1)
        os.killpg(pgid, signal.SIGKILL)
    except ProcessLookupError:
        pass
pgid_path.unlink(missing_ok=True)
'''
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        bootstrap = f"import base64; exec(base64.b64decode({encoded!r}).decode('utf-8'))"
        try:
            python3 = await self._resolve_python3(environment)
            await self.exec_as_agent(
                environment,
                command=f"{shlex.quote(python3)} -I -c {shlex.quote(bootstrap)}",
            )
        except Exception:
            if not ignore_errors:
                raise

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
        python3 = await self._resolve_python3(environment)
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(
            environment,
            command=f"printf '%s' '{encoded}' | base64 -d | {shlex.quote(python3)}",
        )

    async def _run_custom_runner(self, instruction: str, environment) -> None:
        """Run an external custom runner that drives providers via locked `al dispatch`."""
        effective = await self._prepare(instruction, environment)
        try:
            provider_env = await self._stage_provider_credentials(environment)
            if self._preflight_only:
                await self._preflight_provider_models(environment, provider_env)
                if self._treatment_agent in {"antigravity", "grok"}:
                    await self._preflight_retained_stream_validator(environment, self._treatment_agent)
                return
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
                    stream.write(effective)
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
            python3 = await self._resolve_python3(environment)
            await self.exec_as_agent(
                environment,
                command=self._custom_runner_command(stdout_path, stderr_path, python3=python3),
                env=runner_env,
            )
            await self._terminate_runner_process_group(environment)
            await self._verify_custom_runner_dispatches(environment)
            self._provider_completed = True
        finally:
            await self._terminate_runner_process_group(environment, ignore_errors=True)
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
        if self._export_model_patch or self._remote_workspace_spec:
            fetch_prefix = f"{_ROOT_PYTHON3_RESOLVE_SNIPPET}; "
            python_cmd = '"$py" -IS'
        else:
            fetch_prefix = ""
            python_cmd = "python3"
        command = (
            "set -eu; stage=$(mktemp -d); trap 'rm -rf \"$stage\"' EXIT; "
            "payload=\"$stage/payload\"; "
            # Python is provided by the task image (either system python3 or
            # offline uv-managed Python 3). It avoids a mutable package
            # manager/bootstrap dependency merely to fetch one pinned object.
            f"{fetch_prefix}"
            f"{python_cmd} -c 'import sys, urllib.request; urllib.request.urlretrieve(sys.argv[1], sys.argv[2])' "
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
        await self.exec_as_agent(
            environment,
            command=f"cd {shlex.quote(REMOTE_WORKSPACE)} && {{ {command}; }}",
            env=env,
        )

    def _bounded_provider_capture(
        self,
        provider_command: str,
        stream_path: str,
        diagnostics_path: str,
        python3: str = "python3",
    ) -> str:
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
            f"{shlex.quote(python3)} -c {shlex.quote(limiter)} < \"$capture/stdout\" > {shlex.quote(stream_path)} & stdout_pid=$!; "
            f"{shlex.quote(python3)} -c {shlex.quote(limiter)} < \"$capture/stderr\" > {shlex.quote(diagnostics_path)} & stderr_pid=$!; "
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
        resolver = getattr(self, "_resolve_python3", None)
        python3 = await resolver(environment) if resolver is not None else "python3"
        encoded = base64.b64encode(script.encode("utf-8")).decode("ascii")
        await self.exec_as_agent(
            environment,
            command=f"printf '%s' '{encoded}' | base64 -d | {shlex.quote(python3)}",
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
        effective = await self._prepare(instruction, environment)
        try:
            effective = self.render_instruction(effective)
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
            python3 = await self._resolve_python3(environment)
            command = self._bounded_provider_capture(provider_command, stream_path, diagnostics_path, python3=python3)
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
        effective = await self._prepare(instruction, environment)
        try:
            effective = self.render_instruction(effective)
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
                f"grok --no-auto-update --disable-web-search --prompt-file {prompt_path} --output-format streaming-json "
                f"--session-id {session} --model {shlex.quote(self.model_name or '')} "
                f"--reasoning-effort {shlex.quote(self._treatment_reasoning_effort)} --no-memory "
                f"--trust --sandbox {self.SANDBOX_PROFILE} --permission-mode bypassPermissions --always-approve "
                ""
            )
            python3 = await self._resolve_python3(environment)
            command = self._bounded_provider_capture(provider_command, stream_path, diagnostics_path, python3=python3)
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

    def build_cli_flags(self) -> str:
        flags = super().build_cli_flags()
        return f"{flags} -c web_search=disabled".strip()

    def install_spec(self) -> AgentInstallSpec:
        spec = super().install_spec()
        if self._export_model_patch or self._remote_workspace_spec:
            return _patch_codex_nvm_install_spec(spec)
        return spec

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

    def build_cli_flags(self) -> str:
        existing = self._resolved_flags.get("disallowed_tools")
        if isinstance(existing, (list, tuple)):
            raw_items = [str(item) for item in existing]
        elif existing:
            raw_items = str(existing).split(",")
        else:
            raw_items = []
        tools = [item.strip() for item in raw_items if item.strip()]
        for blocked in ("WebSearch", "WebFetch"):
            if blocked not in tools:
                tools.append(blocked)
        original = self._resolved_flags.get("disallowed_tools")
        self._resolved_flags["disallowed_tools"] = shlex.quote(",".join(tools))
        try:
            return super().build_cli_flags()
        finally:
            if original is None:
                self._resolved_flags.pop("disallowed_tools", None)
            else:
                self._resolved_flags["disallowed_tools"] = original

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
    """Apply one retained provider patch (or stage model.patch for patch-only verifiers)."""

    def __init__(self, *args, replay_patch: str, patch_only: bool = False, **kwargs):
        if importlib.metadata.version("datacurve-pier") != EXPECTED_PIER_VERSION:
            raise RuntimeError("Agent Layer verifier replay requires the pinned Pier version")
        self._replay_patch = Path(replay_patch)
        if not self._replay_patch.is_file():
            raise RuntimeError("Agent Layer verifier replay patch is missing")
        self._patch_only = _as_bool(patch_only)
        super().__init__(*args, **kwargs)

    @staticmethod
    def name() -> str:
        return "agent-layer-patch-replay"

    def version(self) -> str:
        return "1"

    async def setup(self, environment) -> None:
        pass

    async def run(self, instruction, environment, context) -> None:
        if self._patch_only:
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
                    f"{_ROOT_PYTHON3_RESOLVE_SNIPPET}; "
                    '"$py" -IS -c '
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
            return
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

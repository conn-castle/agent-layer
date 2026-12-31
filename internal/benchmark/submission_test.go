package benchmark

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func runWorkspaceSubmissionScript(t *testing.T, script string, args ...string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python 3 is required to exercise the container's Git collector")
	}
	source, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	require.NoError(t, err)
	adapter := filepath.Join(t.TempDir(), "adapter.py")
	require.NoError(t, os.WriteFile(adapter, source, 0o600))
	const loadCollector = `
import ast
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

source = ast.parse(Path(sys.argv[1]).read_text())
collector = next(node for node in source.body if isinstance(node, ast.ClassDef) and node.name == "WorkspaceSubmission")
exec(compile(ast.Module(body=[collector], type_ignores=[]), sys.argv[1], "exec"))
`
	pythonArgs := append([]string{"-c", loadCollector + script, adapter}, args...)
	command := exec.CommandContext(t.Context(), python, pythonArgs...) // #nosec G204 -- exercises the embedded submission collector in test fixtures.
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestProjectedPathsCoverBenchmarkProjections(t *testing.T) {
	t.Parallel()
	runWorkspaceSubmissionScript(t, `
roots = ast.literal_eval(next(node.value for node in source.body if isinstance(node, ast.Assign)
                              and any(getattr(t, "id", None) == "PROJECTED_PATHS" for t in node.targets)))
for file in ("../projection/artifacts.go", "../providerhome/select.go"):
    paths = re.findall(r'(?m)^\s*(\w+(?:Path|Dir|DirName))\s*=\s*"([^"]+)"', Path(file).read_text())
    assert paths, f"no path constants found in {file}"
    for name, path in paths:
        if not name.startswith("Muse"):  # No benchmark adapter.
            assert any(path == root or path.startswith(root + "/") for root in roots), f"PROJECTED_PATHS misses {name} ({path})"
`)
}

func TestGitSubmissionCollectsActualWorktreeChanges(t *testing.T) {
	t.Parallel()
	const script = `
import hashlib
from unittest.mock import patch

def exercise(mode):
    with tempfile.TemporaryDirectory() as path:
        root = Path(path) / "app"
        root.mkdir()
        provider_paths = (".claude",) if mode == "provider-paths" else ()
        ignored_exclusion = ":(glob)fixture[0].ignored"
        projection = ".agent-layer/config" if mode == "root" else ".agent-layer"
        submit = WorkspaceSubmission(root, [projection, ignored_exclusion], provider_paths)
        submit.snapshot_path = Path(path) / "baseline.json"
        git = submit.git
        git("init", "-q", "-b", "base")
        (root / ".gitignore").write_text("*.ignored\n.agent-layer/\n!nested-worktree/\n")
        (root / "file.txt").write_text("older\n")
        with_symlinks = mode == "root-with-baseline-symlinks"
        if with_symlinks:
            with (root / ".gitignore").open("a") as ignore:
                ignore.write("node_modules/\ntracked-link/\nforced-link/\nfile-link/\n"
                             "replaced-dir/\nkept-link/\n!kept-link/\n"
                             "dangling-file-link/\ninaccessible-link/\n")
            (root / "packages/core").mkdir(parents=True)
            (root / "packages/core/.gitignore").write_text("deps/\n")
            (root / ".git/info/exclude").write_text(".venv/\n")
            (root / "tracked-link").symlink_to("packages")
            (root / "replaced-dir").mkdir()
            (root / "replaced-dir/tracked.txt").touch()
            git("add", "-f", "tracked-link", "replaced-dir/tracked.txt")
        (root / ".agent-layer").mkdir()
        (root / ".agent-layer" / "config").write_text("original\n")
        if provider_paths:
            (root / ".claude").mkdir()
            (root / ".claude" / "tracked.json").write_text("{}\n")
        git("add", ".")
        git("add", "-f", ".agent-layer/config")
        git("-c", "user.email=fixture@example.invalid", "-c", "user.name=Fixture", "commit", "-qm", "Baseline")
        older = git("rev-parse", "HEAD").decode().strip()
        base_file = "one\ntwo\nthree\nfour\nfive\nsix\n" if mode in ("removed-context", "reverted-hunk") else "base\n"
        (root / "file.txt").write_text(base_file)
        git("add", "file.txt")
        git("-c", "user.email=fixture@example.invalid", "-c", "user.name=Fixture", "commit", "-qm", "Task base")
        base = git("rev-parse", "HEAD").decode().strip()
        if mode == "unrelated-root":
            git("switch", "-c", "unrelated", older)
            git("-c", "user.email=fixture@example.invalid", "-c", "user.name=Fixture",
                "commit", "--allow-empty", "-qm", "Unrelated image branch")
            git("switch", "base")
        (root / "fixture.txt").write_text("image fixture\n")
        (root / "image.ignored").write_text("ignored image fixture\n")
        submit.snapshot()
        assert git("log", "-1", "--format=%H", "main").decode().strip() == base
        (root / ".agent-layer" / "config").write_text("projection\n")
        (root / ".agent-layer" / "secret").write_text("excluded secret\n")
        (root / ignored_exclusion).write_text("ignored projection\n")
        if mode == "new-unrelated-root":
            git("switch", "-c", "unrelated", older)
            git("commit", "--allow-empty", "-qm", "Unrelated agent branch")
        if mode in ("unrelated-root", "new-unrelated-root"):
            git("switch", "unrelated")
            try:
                submit.collect(Path(path) / "conflicts")
            except RuntimeError as error:
                assert "outside the pinned task history" in str(error), error
                assert git("branch", "--show-current").strip() == b"unrelated"
                return
            raise AssertionError("unrelated image branch was submitted")
        if mode in ("older-only", "root-with-older"):
            git("worktree", "add", "--detach", Path(path) / "older", older)
        if with_symlinks:
            baseline = root / ".agent-layer/worktrees/autocomplete-baseline"
            git("worktree", "add", "--detach", baseline, base)
            git("update-index", "--skip-worktree", ".gitignore", directory=baseline)
            (baseline / ".gitignore").unlink()
            (root / "node_modules").mkdir()
            for name in ("node_modules", "packages/core/deps", ".venv"):
                (baseline / name).symlink_to(root / "node_modules")
            (root / "tracked-link").unlink()
            for name in ("tracked-link", "forced-link", "kept-link"):
                (root / name).symlink_to("node_modules")
            (root / "file-link").symlink_to("file.txt")
            (root / "dangling-file-link").symlink_to("not-yet-created.txt")
            (root / "inaccessible-link").symlink_to("node_modules")
            shutil.rmtree(root / "replaced-dir")
            (root / "replaced-dir").symlink_to("node_modules")
            git("add", "-f", "forced-link")
        if mode not in ("empty", "older-only"):
            if mode.startswith("root") or mode in ("force-staged", "assume-unchanged", "skip-worktree", "provider-paths"):
                solution = root
            elif mode == "detached":
                solution = Path(path) / "linked"
                git("worktree", "add", "--detach", solution)
            else:
                solution = root / "nested-worktree"
                git("worktree", "add", "-b", "solution", solution)
                if mode in ("committed", "ambiguous"):
                    # The omitted .gitignore re-includes the worktree and ignores the projections.
                    (root / ".git/info/exclude").write_text("nested-worktree/\n")
                    git("update-index", "--skip-worktree", ".gitignore")
                    (root / ".gitignore").unlink()
            if mode in ("assume-unchanged", "skip-worktree"):
                git("update-index", f"--{mode}", "file.txt", directory=solution)
            candidate_file = base_file.replace("five", "linked change") if mode == "removed-context" else "candidate\n"
            if mode == "reverted-hunk":
                candidate_file = base_file.replace("one", "candidate first hunk").replace("five", "candidate second hunk")
            (solution / "file.txt").write_text(candidate_file)
            (solution / "addition.txt").write_text("addition\n")
            if mode == "force-staged":
                (solution / "forced.ignored").write_text("explicitly staged fixture\n")
                git("add", "-f", "forced.ignored", "image.ignored", directory=solution)
            if provider_paths:
                (solution / ".claude" / "tracked.json").write_text('{"updated": true}\n')
                (solution / ".claude" / "generated.json").write_text("{}\n")
                (solution / ".gemini").mkdir()
                (solution / ".gemini" / "settings.json").write_text("{}\n")
            if mode.startswith("root-amended") or mode in ("linked-amended", "removed-amended"):
                git("add", "file.txt", "addition.txt", directory=solution)
                git("commit", "--amend", "--no-edit", directory=solution)
                if mode in ("root-amended-twice", "root-amended-follow-up"):
                    (root / "addition.txt").write_text("later improvement\n")
                    git("add", "addition.txt")
                    if mode == "root-amended-twice":
                        git("commit", "--amend", "--no-edit")
                    else:
                        git("commit", "-qm", "Follow-up to amended commit")
            if mode in ("committed", "reverted-hunk", "cherry-reverted") or (
                    mode.startswith(("removed", "integrated")) and mode != "removed-amended"):
                if mode in ("removed-squashed", "removed-cherry-picked", "integrated-squashed"):
                    git("add", "file.txt", directory=solution)
                    git("commit", "-qm", "Candidate implementation", directory=solution)
                git("add", ".", directory=solution)
                git("commit", "-qm", "Candidate", directory=solution)
            if mode == "integrated-duplicate":
                duplicate = Path(path) / "duplicate"
                git("worktree", "add", "-b", "duplicate", duplicate, base)
                git("cherry-pick", "-x", "solution", directory=duplicate)
                assert git("rev-parse", "solution") != git("rev-parse", "duplicate")
                assert git("rev-parse", "solution^{tree}") == git("rev-parse", "duplicate^{tree}")
                git("worktree", "remove", duplicate)
            if mode == "cherry-reverted":
                (root / "main-only.txt").write_text("unrelated change\n")
                git("add", "main-only.txt")
                git("commit", "-qm", "Independent main change")
                git("cherry-pick", "-x", "solution")
                git("revert", "--no-edit", "HEAD", "HEAD^")
            if mode == "removed-context":
                (root / "file.txt").write_text(base_file.replace("three", "main checkout change"))
                git("add", "file.txt")
                git("commit", "-qm", "Nearby independent change")
                git("cherry-pick", "-x", f"{base}..solution")
            if mode == "removed-merge-extra":
                source_commit = git("rev-parse", "solution").decode().strip()
                side = Path(path) / "side"
                git("worktree", "add", "--detach", side, base)
                git("commit", "--allow-empty", "-qm", "Side branch", directory=side)
                side_commit = git("rev-parse", "HEAD", directory=side).decode().strip()
                git("worktree", "remove", side)
                git("merge", "--no-ff", "--no-commit", side_commit, directory=solution)
                (solution / "merge-only.txt").write_text("change introduced in the merge\n")
                git("add", "merge-only.txt", directory=solution)
                git("commit", "-qm", "Merge with additional change", directory=solution)
                git("cherry-pick", "-x", source_commit)
            if mode.startswith("removed"):
                git("worktree", "remove", solution)
            if mode.startswith("integrated") or mode in ("removed-merged", "removed-reverted", "removed-squashed", "removed-cherry-picked"):
                if mode in ("removed-merged", "removed-reverted", "integrated-clean", "integrated-duplicate", "integrated-dirty",
                            "integrated-reverted", "integrated-partially-reverted"):
                    git("merge", "--ff-only", "solution")
                elif mode in ("removed-squashed", "integrated-squashed"):
                    git("merge", "--squash", "solution")
                    git("commit", "-qm", "Integrate solution")
                else:
                    git("cherry-pick", "-x", f"{base}..solution")
                if mode in ("removed-reverted", "integrated-reverted"):
                    git("revert", "--no-edit", "solution")
                else:
                    (root / "follow-up.txt").write_text("independent follow-up\n")
                    git("add", "follow-up.txt")
                    if mode in ("removed-merged", "integrated-clean", "integrated-duplicate"):
                        (root / "file.txt").write_text("refine the integrated implementation\n")
                        git("add", "file.txt")
                    git("commit", "-qm", "Follow-up")
            if mode == "integrated-partially-reverted":
                (root / "file.txt").write_text(base_file)
                git("add", "file.txt")
                git("commit", "-qm", "Revert just the implementation")
            if mode == "reverted-hunk":
                git("merge", "--ff-only", "solution")
                (root / "file.txt").write_text(base_file.replace("five", "candidate second hunk"))
                git("add", "file.txt")
                git("commit", "-qm", "Revert the first hunk")
            if mode == "integrated-dirty":
                (solution / "independent.txt").write_text("independent uncommitted change\n")
            if mode in ("ambiguous", "removed-ambiguous", "integrated-dirty", "removed-merge-extra",
                        "integrated-partially-reverted", "integrated-reverted", "removed-reverted",
                        "reverted-hunk", "cherry-reverted"):
                fully_reverted = mode in ("integrated-reverted", "removed-reverted", "cherry-reverted")
                if not fully_reverted and mode not in ("integrated-partially-reverted", "reverted-hunk"):
                    (root / "file.txt").write_text("conflicting root change\n")
                conflicts = Path(path) / "conflicts"
                diagnostic = Path(path) / "submission-error.txt"
                try:
                    submit.collect_with_diagnostic(conflicts, diagnostic)
                except RuntimeError as error:
                    assert "see submission-error.txt" in str(error)
                    assert diagnostic.read_text().startswith("RuntimeError: multiple different benchmark submissions")
                    candidates = json.loads((conflicts / "sources.json").read_text())
                    assert len(candidates) == 2
                    patches = [(conflicts / f"{tree}.patch").read_bytes() for tree in candidates]
                    assert all(b"new file mode 160000\n" not in patch for patch in patches)
                    if fully_reverted:
                        assert b"" in patches
                    elif mode == "reverted-hunk":
                        assert sum(b"+candidate first hunk" in patch for patch in patches) == 1
                        assert all(b"+candidate second hunk" in patch for patch in patches)
                    else:
                        root_change = b"+independent follow-up" if mode == "integrated-partially-reverted" else b"+conflicting root change"
                        assert any(root_change in patch for patch in patches)
                    assert any(b"+candidate" in patch for patch in patches)
                    if mode == "integrated-dirty":
                        assert any(b"+independent uncommitted change" in patch for patch in patches)
                    if mode == "removed-merge-extra":
                        assert any(b"+change introduced in the merge" in patch for patch in patches)
                    return
                raise AssertionError("ambiguous changes were accepted")
        if with_symlinks:
            original_is_dir = Path.is_dir
            def is_dir(path):
                if path == root / "inaccessible-link":
                    raise PermissionError("fixture: cannot inspect symlink target")
                return original_is_dir(path)

            with patch.object(Path, "is_dir", is_dir):
                submit.collect()
        else:
            submit.collect()
        exported = git("diff", "--binary", base, "HEAD")
        marker = Path(path) / "digest"
        empty = mode in ("empty", "older-only")
        submit.digest(marker, not empty)
        assert marker.read_text().strip() == hashlib.sha256(exported).hexdigest()
        expected = [] if empty else [b"addition.txt", b"file.txt"]
        if mode == "force-staged":
            expected.append(b"forced.ignored")
        if with_symlinks:
            expected.extend([b"tracked-link", b"forced-link", b"kept-link", b"file-link", b"replaced-dir/tracked.txt",
                             b"dangling-file-link", b"inaccessible-link"])
        if mode in ("removed-merged", "removed-squashed", "removed-cherry-picked",
                    "integrated-clean", "integrated-duplicate", "integrated-squashed"):
            expected.append(b"follow-up.txt")
        if provider_paths:
            expected.extend([b".claude/tracked.json", b".gemini/settings.json"])
        assert git("diff", "--name-only", base, "HEAD").splitlines() == sorted(expected), (mode, exported)
        if mode in ("removed-merged", "integrated-clean", "integrated-duplicate"):
            assert b"+refine the integrated implementation" in exported
        if mode in ("root-amended-twice", "root-amended-follow-up"):
            assert b"+later improvement" in exported

for mode in ("empty", "older-only", "root", "root-with-older", "root-with-baseline-symlinks", "root-amended", "root-amended-twice",
             "root-amended-follow-up", "linked-amended", "removed-amended", "unrelated-root", "new-unrelated-root", "force-staged",
             "assume-unchanged", "skip-worktree", "provider-paths", "committed", "detached", "removed",
             "ambiguous", "removed-ambiguous", "removed-merged", "removed-squashed", "removed-cherry-picked",
             "removed-reverted", "integrated-clean", "integrated-duplicate", "integrated-dirty", "integrated-squashed",
             "integrated-reverted", "integrated-partially-reverted", "reverted-hunk", "cherry-reverted",
             "removed-context", "removed-merge-extra"):
    exercise(mode)
`
	runWorkspaceSubmissionScript(t, script)
}

func TestGitSubmissionExclusionsBelowPathBoundaries(t *testing.T) {
	t.Parallel()
	const script = `
root, target, err_file = (Path(sys.argv[2]) / n for n in ("app", "target", "err.txt"))
tracked = sys.argv[3] == "tracked-child"
names = ("linked", "submod", "excl_link", "excl_sub")
exclusions = [*(f"{n}/cfg/s.json" for n in names), "excl_link", "excl_sub"]
submit = WorkspaceSubmission(root, exclusions)
submit.snapshot_path, git = root.with_name("baseline.json"), submit.git
for d in (*(root / n for n in names), target):
    (d / "cfg").mkdir(parents=True)
    baseline_file = "other.json" if not tracked and d.name in names[:2] else "s.json"
    (d / "cfg" / baseline_file).write_text(f"{d.name}\n")
for d in (root, target):
    git("init", "-q", "-b", "base", directory=d)
    git("add", ".", directory=d)
    git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Init", directory=d)
base, gitlink = git("rev-parse", "HEAD").strip(), git("rev-parse", "HEAD", directory=target).strip()
submit.snapshot()
for n in ("linked", "excl_link"):
    shutil.rmtree(root / n)
    (root / n).symlink_to(target)
git("rm", "-qr", "submod", "excl_sub")
git("-c", "protocol.file.allow=always", "submodule", "add", "-q", target, "submod")
git("update-index", "--add", "--cacheinfo", "160000", gitlink.decode(), "excl_sub")
(root / "submod/cfg/s.json").write_text("dirty\n")
(root / "submod/cfg/untracked").touch()
(root / "solution.txt").write_text("submitted\n")
submit.collect()
git("branch", "committed", "HEAD")
git("update-ref", "HEAD", base)
submit.collect()
expected = [b".gitmodules", b"solution.txt"]
if not tracked:
    assert git("ls-tree", "HEAD", "linked").startswith(b"120000 blob ")
    assert git("show", "HEAD:linked") == os.fsencode(target)
    assert git("ls-tree", "HEAD", "submod") == b"160000 commit " + gitlink + b"\tsubmod\n"
    expected.extend([b"linked", b"linked/cfg/other.json", b"submod", b"submod/cfg/other.json"])
assert git("status", "--porcelain", directory=root / "submod") == b" M cfg/s.json\n?? cfg/untracked\n"
preserved = names if tracked else names[2:]
assert git("ls-tree", "HEAD", *preserved) == git("ls-tree", base, *preserved)
assert git("diff", "--no-renames", "--name-only", base, "HEAD").splitlines() == sorted(expected)
outside = root.with_name("outside-link")
outside.symlink_to(target)
for invalid in ("../outside-link/cfg/s.json", str(outside / "cfg/s.json")):
    submit.excluded_paths = [*exclusions, invalid]
    try:
        submit.collect_with_diagnostic(None, err_file)
        raise AssertionError(f"out-of-repository exclusion was accepted: {invalid}")
    except RuntimeError:
        detail = err_file.read_text()
        assert "check-ignore" in detail and "outside repository" in detail, detail
`
	for _, fixture := range []string{"untracked-child", "tracked-child"} {
		t.Run(fixture, func(t *testing.T) {
			runWorkspaceSubmissionScript(t, script, t.TempDir(), fixture)
		})
	}
}

func TestGitSubmissionReplacesStaleDiagnosticAndCapturesGitFailure(t *testing.T) {
	runWorkspaceSubmissionScript(t, `
from contextlib import contextmanager
from unittest.mock import patch

root = Path(sys.argv[2])
diagnostic = root / "submission-error.txt"
git_args = ("rev-parse", "--verify", "refs/heads/missing")

class FixtureSubmission(WorkspaceSubmission):
    def collect(self, fail):
        assert not diagnostic.exists()
        if fail:
            self.git(*git_args)

submission = FixtureSubmission(root, ())
submission.git("init", "-q", "-b", "main")
diagnostic.write_text("stale")
unlink = Path.unlink
with patch.object(Path, "unlink", lambda path: unlink(path)):
    submission.collect_with_diagnostic(False, diagnostic)
assert not diagnostic.exists()

diagnostic.mkdir()
with patch.object(submission, "collect") as collect:
    submission.collect_with_diagnostic(False, diagnostic)
    collect.assert_called_once_with(False)
assert diagnostic.is_dir()
diagnostic.rmdir()

def expect_failure(message):
    try:
        submission.collect_with_diagnostic(True, diagnostic)
    except RuntimeError as error:
        assert message in f"{type(error).__name__}: {error}", str(error)
    else:
        raise AssertionError("Git collection failure did not propagate")

temporary_directory = tempfile.TemporaryDirectory
@contextmanager
def cleanup_fails(**kwargs):
    with temporary_directory(**kwargs) as directory:
        yield directory
    raise OSError("fixture cleanup error")

diagnostic.write_text("stale")
with patch.object(tempfile, "TemporaryDirectory", cleanup_fails):
    expect_failure(sys.argv[3])
assert diagnostic.read_text().splitlines()[-1].startswith("fatal: ")

with patch.object(Path, "open", side_effect=PermissionError):
    expect_failure("Git exit code 128); submission-error.txt could not be written")
assert not diagnostic.exists()

try:
    submission.git(*git_args)
except subprocess.CalledProcessError as error:
    assert error.stderr is None
else:
    raise AssertionError("Git command outside collection unexpectedly succeeded")
`, t.TempDir(), submissionFailurePublished)
}

func TestPierSubmissionRejectsMissingOrChangedPatch(t *testing.T) {
	stage := t.TempDir()
	patch := filepath.Join("jobs", "trial", benchmarkArtifactsDir, benchmarkModelPatchFile)
	digest := filepath.Join("jobs", "trial", benchmarkAgentDir, submissionDigestFile)
	writeVerifierStageFile(t, stage, digest, digestBytes([]byte("candidate"))+"\n")
	require.ErrorContains(t, validatePierSubmission(stage), "0 exported model patches")
	writeVerifierStageFile(t, stage, patch, "")
	require.ErrorContains(t, validatePierSubmission(stage), "differs from the collected Git submission")
	writeVerifierStageFile(t, stage, patch, "candidate")
	require.NoError(t, validatePierSubmission(stage))
	writeVerifierStageFile(t, stage, patch, "")
	writeVerifierStageFile(t, stage, digest, digestBytes(nil)+"\n")
	require.NoError(t, validatePierSubmission(stage))
}

func TestRetainedPierErrorSurfacesSubmissionCollectionFailure(t *testing.T) {
	request, stage := retainedVerifierFailureFixture(t, "NonZeroAgentExitCodeError")
	require.NoError(t, markPierProviderCompleted(request, time.Now().UTC()))
	request.artifactSecrets = [][]byte{[]byte("fixture-secret")}
	writeVerifierStageFile(t, stage, filepath.Join("jobs", "one", benchmarkAgentDir, submissionFailureFile),
		"RuntimeError: multiple different benchmark submissions: /app, /app/fixture-secret")
	writeSubmissionFailureResult(t, stage, request.TaskChecksum, submissionFailurePublished)
	submissionErr := validatePierSubmission(stage)
	require.ErrorContains(t, submissionErr, "read benchmark submission digest")
	_, durable, err := finalizePierExecution(request, stage, nil, nil, submissionErr)
	require.False(t, durable)
	err = retainedPierExecutionError(request, stage, err)
	require.ErrorIs(t, err, submissionErr)
	require.True(t, strings.HasPrefix(err.Error(), "collect benchmark submission: RuntimeError: multiple different benchmark submissions: /app, /app/[REDACTED]"))
	require.Equal(t, 1, strings.Count(err.Error(), "; retained staging directory: "+stage))
}

func TestFinalizePierReceiptFailurePreservesSubmissionError(t *testing.T) {
	request, stage := retainedVerifierFailureFixture(t, "NonZeroAgentExitCodeError")
	require.NoError(t, os.Mkdir(filepath.Join(stage, "execution-receipt.json"), 0o700))
	submissionErr := validatePierSubmission(stage)
	require.ErrorIs(t, submissionErr, errIncompletePierSubmissionEvidence)
	_, durable, err := finalizePierExecution(request, stage, context.DeadlineExceeded, nil, submissionErr)
	require.False(t, durable)
	require.ErrorContains(t, err, "record completed Pier execution")
	require.ErrorIs(t, err, submissionErr)
}

func TestRetainedPierErrorOmitsStaleSubmissionDiagnostic(t *testing.T) {
	stage := t.TempDir()
	request := ExecutionRequest{RepoRoot: t.TempDir()}
	agentDir := filepath.Join("jobs", "one", benchmarkAgentDir)
	writeVerifierStageFile(t, stage, filepath.Join(agentDir, submissionFailureFile), "stale diagnostic")
	writeSubmissionFailureResult(t, stage, "", submissionFailurePublished)
	err := retainedPierExecutionError(request, stage, context.Canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "stale diagnostic")

	writeVerifierStageFile(t, stage, filepath.Join(agentDir, submissionDigestFile), digestBytes([]byte("candidate")))
	submissionErr := validatePierSubmission(stage)
	require.ErrorContains(t, submissionErr, "0 exported model patches")
	err = retainedPierExecutionError(request, stage, submissionErr)
	require.ErrorIs(t, err, submissionErr)
	require.NotContains(t, err.Error(), "stale diagnostic")

	require.NoError(t, os.Remove(filepath.Join(stage, agentDir, submissionDigestFile)))
	writeSubmissionFailureResult(t, stage, "", "RuntimeError: benchmark submission collection failed; submission-error.txt could not be written")
	err = retainedPierExecutionError(request, stage, submissionErr)
	require.ErrorIs(t, err, submissionErr)
	require.NotContains(t, err.Error(), "stale diagnostic")
}

func TestPierPreflightKeepsDiagnosticsPrivate(t *testing.T) {
	root := t.TempDir()
	var cleanupErr error
	executor := PierExecutor{runDocker: func(context.Context, ...string) ([]byte, error) {
		if cleanupErr != nil {
			return []byte("raw-docker launch-secret"), cleanupErr
		}
		return nil, nil
	}}
	t.Setenv("AL_REMOVED_TOKEN", "")
	writeReadinessTaskFixture(t, root, testReadinessTask, embeddedReadinessImage, "#!/bin/bash\ntrue\n")
	t.Setenv("DOCKER_CONFIG", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	request := ExecutionRequest{
		RepoRoot: root, EvidenceDir: root, Task: testReadinessTask, TaskChecksum: "checksum",
		Attempt: 1, EventID: "trial", Model: Model{Adapter: adapterCodex}, Arm: ArmTreatment, AgentTimeoutMultiplier: 1,
		Bundle: &TreatmentBundle{AdapterPath: root, CredentialNames: []string{"AL_TEST_TOKEN", "AL_REMOVED_TOKEN"}},
	}
	request.datasets = &pinnedDatasets{preparedDeepSWE: root}
	for _, tc := range []struct{ adapter, kind, message, exit, want string }{
		{adapterCodex, "$AL_TEST_TOKEN", "raw-message", "7", "pier treatment runtime preflight failed: exit status 7"},
		{adapterCodex, "$AL_TEST_TOKEN", "raw-message", "0", "runtime preflight failed: Pier recorded a trial exception"},
		{adapterCodex, "RuntimeError", "raw-message", "0", "runtime preflight failed: RuntimeError"},
		{adapterCodex, "VerifierTimeoutError", "raw-message", "0", "runtime preflight failed: VerifierTimeoutError"},
		{adapterCodex, "AgentSetupTimeoutError", "raw-message", "0", "runtime preflight failed: AgentSetupTimeoutError"},
		{adapterCodex, "NonZeroAgentExitCodeError", submissionFailurePublished, "0", "collect benchmark submission: git failed: [REDACTED] [REDACTED] [REDACTED] [REDACTED]"},
		{adapterAntigravity, "NonZeroAgentExitCodeError", submissionFailurePublished, "0", "OAuth: [REDACTED] [REDACTED]"},
	} {
		cleanupErr = nil
		if tc.exit != "0" {
			cleanupErr = context.DeadlineExceeded
		}
		trialRequest := request
		trialRequest.Model.Adapter = tc.adapter
		if tc.adapter == adapterAntigravity {
			writeVerifierStageFile(t, root, antigravityOAuthRelativePath, `{"auth_method":"oauth","token":{"access_token":"original-secret","refresh_token":"refresh-secret"}}`)
		}
		writeVerifierStageFile(t, root, ".codex/auth.json", `{"token":"provider-secret"}`)
		writeVerifierStageFile(t, root, ".agent-layer/.env", "AL_TEST_TOKEN=launch-secret\nAL_REMOVED_TOKEN=removed-secret")
		// Pier exports a patch without its digest in a credential-bearing trial path.
		writeExecutable(t, filepath.Join(root, commandUVX), `#!/bin/sh
trial="$DOCKER_CONFIG/../jobs/raw-trial-$AL_REMOVED_TOKEN"
mkdir -p "$trial/agent" "$trial/artifacts"
touch "$trial/artifacts/model.patch"
auth=$(cat .codex/auth.json)
rm .codex/auth.json
echo "AL_TEST_TOKEN=$AL_TEST_TOKEN-raw-suffix" > .agent-layer/.env
echo "raw-output $auth $AL_TEST_TOKEN"
echo "git failed: $auth $AL_REMOVED_TOKEN $AL_TEST_TOKEN $AL_TEST_TOKEN-raw-suffix" > "$trial/agent/submission-error.txt"
for arg do
    case "$arg" in antigravity_credentials_path=*)
        rm `+antigravityOAuthRelativePath+`
        echo '{"auth_method":"oauth","token":{"access_token":"rotated-secret","refresh_token":"refresh-secret"}}' > "${arg#*=}"
        echo "OAuth: original-secret rotated-secret" >> "$trial/agent/submission-error.txt"
    esac
done
cat > "$trial/result.json" <<EOF
{"task_checksum":"checksum","trial_name":"`+testReadinessTask+`__Abc1234",
 "exception_info":{"exception_type":"`+tc.kind+`","auth":$auth,"exception_message":"$AL_TEST_TOKEN `+tc.message+`"}}
EOF
if [ `+tc.exit+` != 0 ]; then
    mkdir "$DOCKER_CONFIG/locked"
    touch "$DOCKER_CONFIG/locked/$AL_REMOVED_TOKEN"
    printf %s "$DOCKER_CONFIG/locked" > locked-dir
    chmod 500 "$DOCKER_CONFIG/locked"
fi
exit `+tc.exit)
		err := executor.Preflight(t.Context(), trialRequest)
		if cleanupErr != nil && os.Geteuid() != 0 { // root can delete files in read-only directories
			require.NoError(t, os.Chmod(readStubFile(t, root, "locked-dir"), 0o700)) // #nosec G302 -- restore test directory for cleanup.
			require.ErrorContains(t, err, "remove transient benchmark Docker configuration")
			require.ErrorIs(t, err, os.ErrPermission)
		}
		require.ErrorContains(t, err, tc.want)
		require.NotErrorAs(t, err, new(*os.PathError))
		if tc.message == submissionFailurePublished {
			require.ErrorIs(t, err, errIncompletePierSubmissionEvidence)
			require.ErrorIs(t, err, os.ErrNotExist)
			require.ErrorContains(t, err, "submission digest")
		}
		if cleanupErr != nil {
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, 7, exit.ExitCode())
			require.ErrorIs(t, err, cleanupErr)
		}
		require.NotContains(t, err.Error(), "secret")
		require.NotContains(t, err.Error(), "raw-")
	}

	// An unreadable credential for an unused provider must not block a valid trial.
	cleanupErr = nil
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".grok-config", "auth.json"), 0o700))
	writeVerifierStageFile(t, root, ".codex/auth.json", `{"token":"provider-secret"}`)
	request.Bundle.CredentialNames = nil
	writeExecutable(t, filepath.Join(root, commandUVX), `#!/bin/sh
trial="$DOCKER_CONFIG/../jobs/one"
mkdir -p "$trial/agent" "$trial/artifacts"
touch "$trial/artifacts/model.patch"
echo `+digestBytes(nil)+` > "$trial/agent/submission.sha256"
echo '{"task_checksum":"checksum","trial_name":"`+testReadinessTask+`__Abc1234"}' > "$trial/result.json"
`)
	require.NoError(t, executor.Preflight(t.Context(), request))
}

func TestPreflightPierSubmissionErrorShowsOnlySanitizedDiagnostic(t *testing.T) {
	stage := t.TempDir()
	request := ExecutionRequest{RepoRoot: t.TempDir(), artifactSecrets: [][]byte{[]byte("fixture-secret")}}
	writeVerifierStageFile(t, stage, filepath.Join("jobs", "one", benchmarkAgentDir, submissionFailureFile),
		"git failed: fixture-secret")
	writeSubmissionFailureResult(t, stage, "", submissionFailurePublished)
	for _, trial := range []string{"one", "two"} {
		writeVerifierStageFile(t, stage, filepath.Join("jobs", trial, benchmarkArtifactsDir, benchmarkModelPatchFile), "")
	}
	submissionErr := validatePierSubmission(stage)
	require.ErrorContains(t, submissionErr, "2 exported model patches")
	err := preflightPierSubmissionError(request, stage, submissionErr, context.Canceled, os.ErrPermission)
	require.ErrorIs(t, err, os.ErrPermission)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "git failed")

	err = preflightPierSubmissionError(request, stage, submissionErr, context.Canceled, nil)
	require.ErrorIs(t, err, submissionErr)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "collect benchmark submission: git failed: [REDACTED]")
	require.NotContains(t, err.Error(), "fixture-secret")
	require.NotContains(t, err.Error(), "retained staging directory")
}

func writeSubmissionFailureResult(t *testing.T, stage, checksum, message string) {
	t.Helper()
	require.NoError(t, writeJSON(filepath.Join(stage, "jobs", "one", "result.json"), map[string]any{
		"task_checksum": checksum,
		"exception_info": map[string]string{
			"exception_type":    "NonZeroAgentExitCodeError",
			"exception_message": "Command failed (exit 1): python3\nstdout: \nstderr: Traceback ...\n" + message + "\n",
		},
	}))
}

func TestPierSubmissionFailureBoundsReadAndEscapesControls(t *testing.T) {
	stage := t.TempDir()
	path := filepath.Join("jobs", "one", benchmarkAgentDir, submissionFailureFile)
	writeVerifierStageFile(t, stage, path, "fatal: escape \x1b[31m\r\nBidi \u202e and C1 \u009b")
	require.Equal(t, `fatal: escape \x1b[31m\r\nBidi \u202e and C1 \u009b`, pierSubmissionFailure(filepath.Join(stage, path)))
	writeVerifierStageFile(t, stage, path, strings.Repeat(" ", 64*1024)+"beyond the read limit")
	require.Empty(t, pierSubmissionFailure(filepath.Join(stage, path)))

	for _, marker := range []string{"[REDACTED]", "[PATH]"} {
		prefix := strings.Repeat("é", submissionFailureDisplayLimit-len(marker)+1)
		writeVerifierStageFile(t, stage, path, prefix+marker+" hidden tail")
		require.Equal(t, prefix+"…", pierSubmissionFailure(filepath.Join(stage, path)))
	}
}

func TestRetainedPierDiagnosticRedactsBeforeDisplayTruncation(t *testing.T) {
	const (
		errorPrefix      = "RuntimeError: "
		credentialPrefix = "fixture-secret"
		credential       = credentialPrefix + "-crossing-the-boundary"
		redaction        = "[REDACTED]"
		diagnosticTail   = " end of diagnostic"
	)
	stage := t.TempDir()
	path := filepath.Join(stage, "jobs", "one", benchmarkAgentDir, submissionFailureFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	// Put only the credential prefix inside the old 4096-character limit.
	padding := strings.Repeat("é", submissionFailureDisplayLimit-len(errorPrefix)-len(credentialPrefix))
	tail := strings.Repeat("x", 32) + diagnosticTail
	runWorkspaceSubmissionScript(t, `
import traceback

class FailingSubmission(WorkspaceSubmission):
    def collect(self, conflicts):
        raise RuntimeError(sys.argv[3])

diagnostic = Path(sys.argv[2])
try:
    FailingSubmission(diagnostic.parent, ()).collect_with_diagnostic(None, diagnostic)
except RuntimeError as error:
    assert "see submission-error.txt" in str(error)
    assert sys.argv[3] not in traceback.format_exc()
else:
    raise AssertionError("collection failure did not propagate")
`, path, padding+credential+tail)

	writeSubmissionFailureResult(t, stage, "", submissionFailurePublished)
	cause := validatePierSubmission(stage)
	require.ErrorContains(t, cause, "0 exported model patches")
	err := retainedPierExecutionError(ExecutionRequest{
		RepoRoot: t.TempDir(), artifactSecrets: [][]byte{[]byte(credential)},
	}, stage, cause)
	require.ErrorIs(t, err, cause)
	retained, readErr := os.ReadFile(path) // #nosec G304 -- diagnostic path within the test-owned stage.
	require.NoError(t, readErr)
	require.False(t, strings.Contains(string(retained), credentialPrefix), "retained diagnostic contains a credential prefix")
	require.Equal(t, errorPrefix+padding+redaction+tail, string(retained))
	require.False(t, strings.Contains(err.Error(), credentialPrefix), "surfaced error contains a credential prefix")
	display := errorPrefix + padding + redaction + tail[:len(credentialPrefix)-len(redaction)-1] + "…"
	require.ErrorContains(t, err, "collect benchmark submission: "+display+"\n"+cause.Error())
}

func TestSubmittedPatchRejectsStrippedRepositoryInstructions(t *testing.T) {
	for _, arm := range []string{ArmBaseline, ArmTreatment} {
		t.Run(arm, func(t *testing.T) {
			request := ExecutionRequest{Arm: arm}
			stage := t.TempDir()
			patch := filepath.Join("jobs", "trial", benchmarkArtifactsDir, benchmarkModelPatchFile)
			for _, path := range []string{
				"AGENTS.md", "AGENTS.override.md", "CLAUDE.md", "GEMINI.md", ".github/copilot-instructions.md",
			} {
				diff := "diff --git a/" + path + " b/" + path + "\ndeleted file mode 100644\n"
				writeVerifierStageFile(t, stage, patch, diff)
				_, err := submittedPatchBytes(stage, request)
				require.ErrorContains(t, err, "stripped repository instruction file "+path)
			}
			writeVerifierStageFile(t, stage, patch, "diff --git a/docs/notes.md b/AGENTS.md\nsimilarity index 100%\nrename from docs/notes.md\nrename to AGENTS.md\n")
			_, err := submittedPatchBytes(stage, request)
			require.ErrorContains(t, err, "stripped repository instruction file AGENTS.md")

			diff := "diff --git a/docs/AGENTS.md b/docs/AGENTS.md\n"
			writeVerifierStageFile(t, stage, patch, diff)
			size, err := submittedPatchBytes(stage, request)
			require.NoError(t, err)
			require.EqualValues(t, len(diff), size)
		})
	}
}

func TestSubmittedPatchAcceptsHistoricalBareRepositoryInstructionEditDuringRecovery(t *testing.T) {
	stage := t.TempDir()
	patch := filepath.Join("jobs", "trial", benchmarkArtifactsDir, benchmarkModelPatchFile)
	diff := "diff --git a/AGENTS.md b/AGENTS.md\n"
	writeVerifierStageFile(t, stage, patch, diff)
	request := ExecutionRequest{Arm: ArmBaseline, recoveryOnly: true, AdapterSHA256: strings.Repeat("a", 64)}
	size, err := submittedPatchBytes(stage, request)
	require.NoError(t, err)
	require.EqualValues(t, len(diff), size)

	request.AdapterSHA256, err = embeddedPierAdapterSHA256()
	require.NoError(t, err)
	_, err = submittedPatchBytes(stage, request)
	require.ErrorContains(t, err, "stripped repository instruction file AGENTS.md")
}

func TestPreservedSubmissionDigestSurvivesEvidenceSanitization(t *testing.T) {
	stage := t.TempDir()
	patch := filepath.Join("jobs", "trial", benchmarkArtifactsDir, benchmarkModelPatchFile)
	marker := filepath.Join("jobs", "trial", benchmarkAgentDir, submissionDigestFile)
	content := "exact submission"
	writeVerifierStageFile(t, stage, patch, content)
	writeVerifierStageFile(t, stage, marker, digestBytes([]byte(content))+"\n")
	require.NoError(t, preserveReplayPatch(stage))
	writeVerifierStageFile(t, stage, marker, "rewritten evidence\n")
	require.NoError(t, verifySubmissionDigest(
		filepath.Join(stage, replayInputDir, benchmarkModelPatchFile),
		filepath.Join(stage, replayInputDir, submissionDigestFile),
	))
}

func TestPreserveReplayPatchBackfillsOnlyMatchingDigest(t *testing.T) {
	stage := t.TempDir()
	patch := filepath.Join("jobs", "trial", benchmarkArtifactsDir, benchmarkModelPatchFile)
	marker := filepath.Join("jobs", "trial", benchmarkAgentDir, submissionDigestFile)
	exact := "exact submission"
	writeVerifierStageFile(t, stage, patch, exact)
	require.NoError(t, preserveReplayPatch(stage))

	writeVerifierStageFile(t, stage, patch, "sanitized patch")
	writeVerifierStageFile(t, stage, marker, "sanitized digest")
	require.NoError(t, preserveReplayPatch(stage))
	preserved := filepath.Join(stage, replayInputDir, submissionDigestFile)
	require.NoFileExists(t, preserved)

	writeVerifierStageFile(t, stage, marker, digestBytes([]byte(exact))+"\n")
	require.NoError(t, preserveReplayPatch(stage))
	require.NoError(t, verifySubmissionDigest(filepath.Join(stage, replayInputDir, benchmarkModelPatchFile), preserved))
}

func TestPreserveReplayPatchRejectsMismatchedPatchAfterPartialWrite(t *testing.T) {
	stage := t.TempDir()
	patch := filepath.Join("jobs", "trial", benchmarkArtifactsDir, benchmarkModelPatchFile)
	marker := filepath.Join(replayInputDir, submissionDigestFile)
	exact := "exact patch"
	writeVerifierStageFile(t, stage, marker, digestBytes([]byte(exact))+"\n")
	writeVerifierStageFile(t, stage, patch, "rewritten evidence")
	preserved := filepath.Join(stage, replayInputDir, benchmarkModelPatchFile)
	require.ErrorContains(t, preserveReplayPatch(stage), "recover exact replay patch")
	require.NoFileExists(t, preserved)

	writeVerifierStageFile(t, stage, patch, exact)
	require.NoError(t, preserveReplayPatch(stage))
	require.NoError(t, verifySubmissionDigest(preserved, filepath.Join(stage, marker)))
}

func TestPreflightWorktreeProbeHandlesGitignorePatterns(t *testing.T) {
	t.Parallel()
	const script = `
import hashlib

def exercise(case):
    with tempfile.TemporaryDirectory() as path:
        root = Path(path) / "app"
        root.mkdir()
        excluded = [".agent-layer", ".gitignore", "AGENTS.md"]
        submit = WorkspaceSubmission(root, excluded)
        submit.snapshot_path = Path(path) / "baseline.json"
        git = submit.git
        git("init", "-q", "-b", "base")
        (root / ".agent-layer").mkdir()
        (root / ".agent-layer" / "config").write_text("orig\n")
        if case == "ignore-txt":
            # Mirrors microsoft/typescript-go where *.txt is gitignored.
            (root / ".gitignore").write_text("*.txt\n")
            (root / "main.go").write_text("package main\n")
        elif case == "ignore-root-probes":
            (root / ".gitignore").write_text("*.probe\nagent-layer-preflight\nal_preflight_probe\n")
            (root / "src").mkdir()
            (root / "src" / "app.go").write_text("package src\n")
        elif case == "allowlist-gitignore":
            (root / ".gitignore").write_text("*\n!src/\n!src/**/*.ts\n")
            (root / "src").mkdir()
            (root / "src" / "index.ts").write_text("export const x = 1;\n")
        elif case == "allowlist-untracked-ext":
            # Allowlist unignores *.ts even though no .ts file is tracked yet.
            (root / ".gitignore").write_text("*\n!*.ts\n")
            (root / "README.md").write_text("readme\n")
        elif case == "allowlist-compound-ext-tracked":
            (root / ".gitignore").write_text("*\n!*.d.ts\n")
            (root / "types.d.ts").write_text("export type T = string;\n")
        elif case == "allowlist-compound-ext-untracked":
            (root / ".gitignore").write_text("*\n!*.d.ts\n")
            (root / "README.md").write_text("readme\n")
        elif case == "allowlist-prefix-tracked":
            (root / ".gitignore").write_text("*\n!test_*.py\n")
            (root / "test_example.py").write_text("def test_ok(): pass\n")
        elif case == "allowlist-prefix-untracked":
            (root / ".gitignore").write_text("*\n!test_*.py\n")
            (root / "README.md").write_text("readme\n")
        elif case == "overlong-tracked-name-skipped":
            (root / ".gitignore").write_text("*\n!test_*.py\n!src/\n!src/*.go\n")
            long_name = "test_" + ("a" * 247) + ".py"
            assert len(long_name.encode("utf-8")) == 255
            (root / long_name).write_text("def test_long(): pass\n")
            (root / "src").mkdir()
            (root / "src" / "ok.go").write_text("package src\n")
        elif case == "glob-metachar-tracked-name":
            (root / ".gitignore").write_text("*\n!file*.txt\n")
            (root / "file[1].txt").write_text("bracketed\n")
        elif case == "cleanup-on-exception":
            (root / ".gitignore").write_text("")
            (root / "main.go").write_text("package main\n")
        elif case == "ignore-everything":
            (root / ".gitignore").write_text("*\n!README.md\n")
            (root / "README.md").write_text("readme\n")
        elif case == "excluded-dir-skipped":
            (root / ".gitignore").write_text("*\n!.agent-layer/\n!.agent-layer/**\n!pkg/\n!pkg/**\n")
            (root / ".agent-layer" / "tracked.go").write_text("package al\n")
            (root / "pkg").mkdir()
            (root / "pkg" / "item.go").write_text("package pkg\n")
        else:
            raise AssertionError(f"unknown case {case}")
        git("add", "-f", ".")
        git("-c", "user.email=fixture@example.invalid", "-c", "user.name=Fixture", "commit", "-qm", "Base")
        base = git("rev-parse", "HEAD").decode().strip()
        submit.snapshot()

        worktree = Path(path) / "preflight-worktree"
        if case == "cleanup-on-exception":
            def fail_batch(*args, **kwargs):
                raise OSError("simulated probe failure")
            submit._check_ignored_batch = fail_batch
            try:
                submit.prepare_preflight_worktree(str(worktree))
                raise AssertionError("expected simulated probe failure to propagate")
            except OSError as exc:
                assert "simulated probe failure" in str(exc), exc
            assert not worktree.exists(), "exception during prepare_preflight_worktree must remove worktree"
            listed = git("worktree", "list", "--porcelain").decode()
            assert str(worktree) not in listed, listed
            return
        if case == "ignore-everything":
            try:
                submit.prepare_preflight_worktree(str(worktree))
                raise AssertionError("expected ignore-everything repo to fail explicitly instead of force-staging")
            except RuntimeError as exc:
                assert "unignored preflight worktree probe" in str(exc), exc
            assert not worktree.exists(), "failed preflight probe must clean up its worktree"
            return

        submit.prepare_preflight_worktree(str(worktree))
        status_lines = [line for line in git("status", "--porcelain", "--untracked-files=all", directory=worktree).decode().splitlines() if line]
        assert len(status_lines) == 1, (case, status_lines)
        # Must always be a genuine untracked file (never force-staged) so
        # preflight exercises normal git add -A untracked capture.
        assert status_lines[0].startswith("?? "), (case, status_lines)
        probe_rel = status_lines[0][3:]
        if case == "ignore-txt":
            assert not probe_rel.endswith(".txt"), (case, probe_rel)
        elif case == "allowlist-gitignore":
            assert probe_rel == "src/agent-layer-preflight.ts", (case, probe_rel)
        elif case == "allowlist-untracked-ext":
            assert probe_rel == "agent-layer-preflight.ts", (case, probe_rel)
        elif case in ("allowlist-compound-ext-tracked", "allowlist-compound-ext-untracked"):
            assert probe_rel == "agent-layer-preflight.d.ts", (case, probe_rel)
        elif case == "allowlist-prefix-tracked":
            assert probe_rel == "test_example_al_preflight.py", (case, probe_rel)
        elif case == "allowlist-prefix-untracked":
            assert probe_rel == "test_al_preflight.py", (case, probe_rel)
        elif case == "overlong-tracked-name-skipped":
            assert probe_rel == "src/agent-layer-preflight.go", (case, probe_rel)
        elif case == "glob-metachar-tracked-name":
            assert probe_rel == "file[1]_al_preflight.txt", (case, probe_rel)
        elif case == "excluded-dir-skipped":
            assert probe_rel == "pkg/agent-layer-preflight.go", (case, probe_rel)
        assert not probe_rel.startswith(".agent-layer/"), (case, probe_rel)

        conflicts = Path(path) / "conflicts"
        diagnostic = Path(path) / "submission-error.txt"
        submit.collect_with_diagnostic(str(conflicts), str(diagnostic))
        digest_file = Path(path) / "submission.sha256"
        staged_patch = Path(path) / "model.patch"
        submit.digest(str(digest_file), True, str(staged_patch))
        patch_bytes = staged_patch.read_bytes()
        assert patch_bytes and probe_rel.encode() in patch_bytes, (case, probe_rel, patch_bytes)
        assert digest_file.read_text().strip() == hashlib.sha256(patch_bytes).hexdigest()
        assert git("diff", "--name-only", base, "HEAD").decode().splitlines() == [probe_rel]

for case in (
    "ignore-txt",
    "ignore-root-probes",
    "allowlist-gitignore",
    "allowlist-untracked-ext",
    "allowlist-compound-ext-tracked",
    "allowlist-compound-ext-untracked",
    "allowlist-prefix-tracked",
    "allowlist-prefix-untracked",
    "overlong-tracked-name-skipped",
    "glob-metachar-tracked-name",
    "cleanup-on-exception",
    "ignore-everything",
    "excluded-dir-skipped",
):
    exercise(case)
`
	runWorkspaceSubmissionScript(t, script)
}

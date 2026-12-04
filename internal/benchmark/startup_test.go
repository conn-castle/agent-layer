package benchmark

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractVerifierStartupPreservesArbitraryCommands(t *testing.T) {
	verifier := `#!/bin/bash
log() { echo "$*"; }

# --- Service startup (shared by the agent and verifier) ---
# The commands and readiness checks are task-owned.
start-first --config /etc/first.conf &
start-second --depends-on first
until dependencies-ready; do sleep 1; done
log "dependencies are ready"

# --- Run suites ---
run-hidden-tests
`
	body, found, err := extractVerifierStartup(verifier)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("startup section was not found")
	}
	for _, required := range []string{
		"start-first --config /etc/first.conf &",
		"start-second --depends-on first",
		"until dependencies-ready; do sleep 1; done",
		`log "dependencies are ready"`,
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("startup body omitted %q:\n%s", required, body)
		}
	}
	if strings.Contains(body, "run-hidden-tests") {
		t.Fatalf("startup body leaked the verifier suite:\n%s", body)
	}
}

func TestExtractVerifierStartupRejectsAmbiguousDefinitions(t *testing.T) {
	tests := map[string]string{
		"multiple": `# --- Service startup ---
one
# --- Next ---
# --- Service startup ---
two
# --- Done ---`,
		"unterminated": `# --- Service startup ---
one`,
		"empty": `# --- Service startup ---

# --- Tests ---`,
	}
	for name, verifier := range tests {
		t.Run(name, func(t *testing.T) {
			if _, _, err := extractVerifierStartup(verifier); err == nil {
				t.Fatal("invalid startup definition was accepted")
			}
		})
	}
	if body, found, err := extractVerifierStartup("# no startup requirements\n"); err != nil || found || body != "" {
		t.Fatalf("task without startup section = %q, %t, %v", body, found, err)
	}
}

func TestPrepareTaskStartupUsesPinnedVerifierAsSingleSource(t *testing.T) {
	checkout := t.TempDir()
	task := "expr-try-catch-errors"
	verifier := `#!/bin/bash
# --- Service startup ---
custom-dependency --listen 127.0.0.1:4321 &
until custom-ready; do sleep 1; done
# --- Tests ---
hidden-test-command
`
	writeReadinessTaskFixture(t, checkout, task, "public.ecr.aws/d3j8x8q7/swe-bench-202605:kh71gkadwafw4ry4r6g37era0182qpms-v1.1", verifier)
	stage := t.TempDir()
	arguments, err := prepareTaskStartup(checkout, task, stage)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(arguments, " ")
	for _, required := range []string{
		pierEnvironmentImportPath,
		taskEnvironmentClass,
		pierEnvironmentKwarg,
		"task_id=" + task,
		"readiness_script=" + filepath.Join(stage, "task-readiness.sh"),
		"pinned_image=public.ecr.aws/d3j8x8q7/swe-bench-202605:kh71gkadwafw4ry4r6g37era0182qpms-v1.1@sha256:8fc7209012a27d12aeaa96f4bd30579442c2817c64bca45bf10e634950892486",
		"verifier_source_root=" + filepath.Join(checkout, "tasks", task, "tests"),
		"verifier_context=" + filepath.Join(stage, "verifier-context"),
		"startup_script=" + filepath.Join(stage, "task-startup.sh"),
	} {
		if !strings.Contains(joined, required) {
			t.Fatalf("Pier startup arguments omitted %q: %#v", required, arguments)
		}
	}
	script, err := os.ReadFile(filepath.Join(stage, "task-startup.sh")) // #nosec G304 -- test-owned temporary path.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "custom-dependency --listen 127.0.0.1:4321 &") ||
		strings.Contains(string(script), "hidden-test-command") {
		t.Fatalf("derived startup program =\n%s", script)
	}
	adapter, err := os.ReadFile(filepath.Join(stage, "pier_task_environment.py")) // #nosec G304 -- test-owned temporary path.
	if err != nil {
		t.Fatal(err)
	}
	if string(adapter) != string(pierTaskEnvironment) {
		t.Fatal("materialized Pier environment adapter differs from the embedded asset")
	}
	verifierDockerfile, err := os.ReadFile(filepath.Join(stage, "verifier-context", "Dockerfile")) // #nosec G304 -- test-owned temporary path.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(verifierDockerfile), "FROM public.ecr.aws/d3j8x8q7/swe-bench-202605:kh71gkadwafw4ry4r6g37era0182qpms-v1.1@sha256:8fc7209012a27d12aeaa96f4bd30579442c2817c64bca45bf10e634950892486") {
		t.Fatalf("verifier Dockerfile did not pin the certified base image:\n%s", verifierDockerfile)
	}
}

func TestPrepareVerifierBuildContextPreservesGoBuildEventsBeforeReporterFilter(t *testing.T) {
	source := t.TempDir()
	image := "example/verifier:v1"
	if err := os.WriteFile(filepath.Join(source, "Dockerfile"), []byte("FROM "+image+"\nCOPY test.sh /tests/test.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	verifier := `#!/bin/bash
export RUN_LOG=/logs/verifier/run.log
set +e
go test -json ./... 2>>"$RUN_LOG" \
  | grep -v '"Action":"build-' \
  | tee -a "$RUN_LOG" | go-ctrf-json-reporter
set -e
`
	if err := os.WriteFile(filepath.Join(source, "test.sh"), []byte(verifier), 0o600); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := prepareVerifierBuildContext(source, target, image, image+"@sha256:"+strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	prepared, err := os.ReadFile(filepath.Join(target, "test.sh")) // #nosec G304 -- target is the test-owned temporary verifier context.
	if err != nil {
		t.Fatal(err)
	}
	text := string(prepared)
	buildTee := "tee -a /logs/verifier/build-events.jsonl"
	if strings.Count(text, buildTee) != 1 || strings.Index(text, buildTee) > strings.Index(text, `grep -v '"Action":"build-'`) {
		t.Fatalf("build evidence was not preserved before filtering:\n%s", text)
	}
	if !strings.Contains(text, ": > /logs/verifier/build-events.jsonl") {
		t.Fatalf("build evidence was not reset per verifier attempt:\n%s", text)
	}
}

func TestInstrumentVerifierBuildEvidenceSupportsPinnedGoPipelineForms(t *testing.T) {
	forms := map[string]string{
		"multiline with multiple set toggles": `set +e
go build ./...
set -e
set +e
go test -json ./... \
  | grep -v '"Action":"build-' \
  | tee -a "$RUN_LOG"
`,
		"same line": `set +e
go test -json ./... | grep -v '"Action":"build-' | tee -a "$RUN_LOG" | go-ctrf-json-reporter
`,
		"brace group and two suites": `set +e
{ go test -json ./...; } | grep -v '"Action":"build-' \
  | tee -a "$RUN_LOG"
go test -json ./other/... | grep -v '"Action":"build-' | tee -a "$RUN_LOG"
`,
	}
	for name, pipeline := range forms {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.sh")
			original := "#!/bin/bash\nexport RUN_LOG=/logs/verifier/run.log\n" + pipeline
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := instrumentVerifierBuildEvidence(path); err != nil {
				t.Fatal(err)
			}
			prepared, err := os.ReadFile(path) // #nosec G304 -- test-owned temporary path.
			if err != nil {
				t.Fatal(err)
			}
			text := string(prepared)
			filters := strings.Count(original, `grep -v '"Action":"build-'`)
			if got := strings.Count(text, "tee -a /logs/verifier/build-events.jsonl"); got != filters {
				t.Fatalf("instrumented streams = %d, want %d:\n%s", got, filters, text)
			}
			if !strings.Contains(text, "export RUN_LOG=/logs/verifier/run.log\n: > /logs/verifier/build-events.jsonl") {
				t.Fatalf("build evidence reset is not anchored to run-log initialization:\n%s", text)
			}
		})
	}
}

func TestPrepareTaskStartupAlwaysCertifiesTaskWithoutExposingVerifier(t *testing.T) {
	checkout := t.TempDir()
	task := "expr-try-catch-errors"
	writeReadinessTaskFixture(t, checkout, task, "public.ecr.aws/d3j8x8q7/swe-bench-202605:kh71gkadwafw4ry4r6g37era0182qpms-v1.1", "#!/bin/bash\nhidden-verifier-command\n")
	stage := t.TempDir()
	arguments, err := prepareTaskStartup(checkout, task, stage)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(arguments, " ")
	if !strings.Contains(joined, "readiness_script=") || !strings.Contains(joined, "pinned_image=") {
		t.Fatalf("task certification arguments = %#v", arguments)
	}
	if _, err := os.Stat(filepath.Join(stage, "task-startup.sh")); !os.IsNotExist(err) {
		t.Fatalf("plain task materialized startup program: %v", err)
	}
	readiness, err := os.ReadFile(filepath.Join(stage, "task-readiness.sh")) // #nosec G304 -- test-owned temporary path.
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(readiness), "hidden-verifier-command") {
		t.Fatal("task readiness program exposed verifier code")
	}
}

func TestValidatePlanTaskStartupsChecksEveryTaskWithoutExecuting(t *testing.T) {
	checkout := t.TempDir()
	marker := filepath.Join(checkout, "startup-executed")
	writeVerifier := func(task, image, body string) {
		t.Helper()
		writeReadinessTaskFixture(t, checkout, task, image, body)
	}
	writeVerifier("expr-try-catch-errors", "public.ecr.aws/d3j8x8q7/swe-bench-202605:kh71gkadwafw4ry4r6g37era0182qpms-v1.1", `# --- Service startup ---
touch `+marker+`
# --- Tests ---
run-tests
`)
	writeVerifier("testem-bail-on-test-failure", "public.ecr.aws/d3j8x8q7/swe-bench-202605:kh77k18d31qx7jj0c7nyv0xd8s82cznp-v1.1", `# --- Service startup ---
unterminated
`)

	err := validatePlanTaskStartups(BenchmarkSourceDeepSWE, checkout, []benchmarkPlanTask{
		{ID: "expr-try-catch-errors"},
		{ID: "testem-bail-on-test-failure"},
	})
	if err == nil || !strings.Contains(err.Error(), "testem-bail-on-test-failure") {
		t.Fatalf("startup validation error = %v", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("startup validation executed task commands: %v", statErr)
	}
}

func TestCertifiedDockerEnvironmentCachingAndStopContract(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	stage := t.TempDir()
	adapterPath := filepath.Join(stage, "pier_task_environment.py")
	if err := os.WriteFile(adapterPath, pierTaskEnvironment, 0o600); err != nil {
		t.Fatal(err)
	}
	task := "expr-try-catch-errors"
	wantPrefix := cachedTaskImageTagPrefix(cachedMainImageRepository, task)
	script := `
import asyncio, importlib.util, json, os, sys, tempfile, types
from pathlib import Path

agent_setup = types.ModuleType("pier.environments.agent_setup")
agent_setup.EGRESS_PROXY_SERVICE = "pier-egress-proxy"
docker_mod = types.ModuleType("pier.environments.docker.docker")
class FakeDockerEnv:
    def __init__(self, *, environment_dir, environment_name, session_id, trial_paths, task_env_config, **kw):
        self.environment_dir, self.environment_name, self.session_id = Path(environment_dir), environment_name, session_id
        self.trial_paths, self.task_env_config = trial_paths, task_env_config
        self._uses_compose = self._is_windows_container = self._use_prebuilt = self._keep_containers = False
        self._agent_build_context_dir = self._egress_proxy_compose_path = self._mounts_json = None
        self.agent_install_spec = object()
        self._env_vars = types.SimpleNamespace(main_image_name="")
        self._env_paths = types.SimpleNamespace(agent_dir="/logs/agent", verifier_dir="/logs/verifier")
        self.logger = types.SimpleNamespace(info=lambda *a: None, warning=lambda *a: None)
        self.cmds = []
    @property
    def _docker_compose_paths(self): return []
    def _prepare_agent_build_context(self): pass
    def _prepare_egress_proxy_compose(self): pass
    def _write_resources_compose_file(self): return None
    def _validate_daemon_mode(self): pass
    def _build_command(self, *, force_build): return ["build", "--no-cache"] if force_build else ["build"]
    async def _validate_image_os(self, image): self.checked_image = image
    async def _run_docker_compose_command(self, cmd, **kw): self.cmds.append(list(cmd))
    async def prepare_logs_for_host(self): pass
    def _cleanup_resources_compose_file(self): pass
    async def upload_file(self, src, dst): pass
    async def exec(self, cmd, **kw): return types.SimpleNamespace(return_code=0, stdout="", stderr="")
docker_mod.DockerEnvironment = FakeDockerEnv
for name, mod in [("pier", types.ModuleType("pier")), ("pier.environments", types.ModuleType("pier.environments")),
                  ("pier.environments.docker", types.ModuleType("pier.environments.docker")),
                  ("pier.environments.agent_setup", agent_setup), ("pier.environments.docker.docker", docker_mod)]:
    sys.modules[name] = mod

spec = importlib.util.spec_from_file_location("pier_task_environment", sys.argv[1])
mod = importlib.util.module_from_spec(spec); spec.loader.exec_module(mod)

async def main():
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        xdg = root / "xdg"; xdg.mkdir(mode=0o700)
        os.environ["XDG_RUNTIME_DIR"] = str(xdg)
        readiness = root / "r.sh"; readiness.write_text("#!/bin/bash\ntrue\n")
        env_dir = root / "env"; env_dir.mkdir(); (env_dir / "Dockerfile").write_text("FROM scratch\n")
        vsrc = root / "vsrc"; vsrc.mkdir(); vctx = root / "vctx"; vctx.mkdir()
        tdir = root / "trial"; tdir.mkdir()
        env = mod.CertifiedDockerEnvironment(
            environment_dir=env_dir, environment_name="datacurve/" + sys.argv[2], session_id="s1",
            trial_paths=types.SimpleNamespace(trial_dir=tdir), task_env_config=types.SimpleNamespace(docker_image="base"),
            task_id=sys.argv[2], readiness_script=str(readiness), pinned_image="base@sha256:" + "a"*64,
            verifier_source_root=str(vsrc), verifier_context=str(vctx),
        )
        async def exists(tag): return True
        env._image_exists = exists
        await env.start(force_build=False)
        assert env._env_vars.main_image_name.startswith(sys.argv[3]), env._env_vars.main_image_name
        assert env.checked_image == env._env_vars.main_image_name
        assert env.cmds == [["down", "--remove-orphans"], ["up", "--no-build", "--detach", "--wait"]], env.cmds
        override = json.loads((tdir / "docker-compose-image-cache.json").read_text())
        assert override["services"]["main"]["pull_policy"] == "never", override
        env.cmds.clear()
        await env.stop(delete=True)
        assert env.cmds == [["down", "--volumes", "--remove-orphans"]], env.cmds
        # Directory permission change must invalidate build context hash.
        sub = env_dir / "sub"; sub.mkdir(mode=0o755); os.chmod(sub, 0o755)
        h1 = mod._hash_build_context(env_dir)
        os.chmod(sub, 0o700)
        assert mod._hash_build_context(env_dir) != h1
        # Recover if cached tag disappears between inspection and compose up.
        env.cmds.clear()
        state = {"present": True, "failed_once": False}
        async def flaky_exists(tag): return state["present"]
        orig_run = env._run_docker_compose_command
        async def flaky_run(cmd, **kw):
            await orig_run(cmd, **kw)
            if cmd[:2] == ["up", "--no-build"] and not state["failed_once"]:
                state["failed_once"] = True; state["present"] = False
                raise RuntimeError("image missing")
            if cmd[0] == "build":
                state["present"] = True
        env._image_exists = flaky_exists
        env._run_docker_compose_command = flaky_run
        await env.start(force_build=False)
        assert ["build", "main"] in env.cmds and env.cmds[-1] == ["up", "--no-build", "--detach", "--wait"], env.cmds
        if mod.fcntl is not None:
            lock_tag = "al-benchmark-egress-proxy:canceltest"
            lock_path = mod._cached_image_lock_path(lock_tag)
            assert (os.lstat(lock_path.parent).st_mode & 0o777) == 0o700
            holder = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
            mod.fcntl.flock(holder, mod.fcntl.LOCK_EX | mod.fcntl.LOCK_NB)
            async def acquire():
                async with env._acquire_image_build_lock(lock_tag):
                    return True
            try:
                await asyncio.wait_for(acquire(), timeout=0.05)
                raise AssertionError("lock wait should have timed out")
            except asyncio.TimeoutError:
                pass
            mod.fcntl.flock(holder, mod.fcntl.LOCK_UN); os.close(holder)
            assert await asyncio.wait_for(acquire(), timeout=1.0) is True
        if hasattr(os, "mkfifo"):
            os.mkfifo(env_dir / "pipe")
            try:
                mod._hash_build_context(env_dir)
                raise AssertionError("FIFO should have been rejected")
            except RuntimeError as exc:
                assert "Unsupported special file" in str(exc)

asyncio.run(main())
`
	cmd := exec.CommandContext(t.Context(), "python3", "-c", script, adapterPath, task, wantPrefix) // #nosec G204 -- fixed local Python contract test.
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("CertifiedDockerEnvironment contract failed: %v\n%s", err, output)
	}
}

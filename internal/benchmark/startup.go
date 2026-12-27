package benchmark

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const (
	verifierServiceStartupHeading = "# --- Service startup"
	verifierSectionHeading        = "# --- "
	pierEnvironmentImportPath     = "--environment-import-path"
	pierEnvironmentKwarg          = "--environment-kwarg"
	taskEnvironmentClass          = "pier_task_environment:CertifiedDockerEnvironment"
)

//go:embed assets/pier_task_environment.py
var pierTaskEnvironment []byte

var sweRebenchPatchVerifierWrapper = `#!/bin/bash
set -euo pipefail
REPO_DIR=""
for candidate in "$PWD" /app /testbed /workspace /repo; do
  if [ -n "$candidate" ] && git -c safe.directory='*' -C "$candidate" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    REPO_DIR=$(git -c safe.directory='*' -C "$candidate" rev-parse --show-toplevel)
    break
  fi
done
if [ -z "$REPO_DIR" ]; then
  echo "Unable to locate repository from $PWD" >&2
  exit 1
fi
ARTIFACTS_DIR="/logs/artifacts"
PATCH="$ARTIFACTS_DIR/model.patch"
if [ ! -d "$ARTIFACTS_DIR" ] || [ -L "$PATCH" ] || [ ! -f "$PATCH" ]; then
  echo "Missing regular exported submission patch at $PATCH" >&2
  exit 1
fi
EXTRA_ARTIFACTS=$(find "$ARTIFACTS_DIR" -mindepth 1 -maxdepth 1 ! -name 'model.patch' -print)
if [ -n "$EXTRA_ARTIFACTS" ]; then
  echo "Unexpected extra verifier artifacts in $ARTIFACTS_DIR: $EXTRA_ARTIFACTS" >&2
  exit 1
fi
if [ -s "$PATCH" ]; then
  git -c safe.directory='*' -C "$REPO_DIR" apply --binary "$PATCH"
fi
exec bash /tests/upstream_test.sh
`

const sweRebenchEnvironmentAdapterPolicy = "enforce_egress_lockdown=true\nisolate_agent_verifier_dir=true\n"

// stageSWERebenchTaskTOML rewrites a Harbor SWE-rebench task.toml into the
// effective separate-verifier, no-network grading contract.
func stageSWERebenchTaskTOML(rawTOML []byte) ([]byte, error) {
	doc := map[string]any{}
	if err := toml.Unmarshal(rawTOML, &doc); err != nil {
		return nil, fmt.Errorf("decode staged SWE-rebench task.toml: %w", err)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	ensureTable := func(key string) map[string]any {
		existing, ok := doc[key].(map[string]any)
		if !ok || existing == nil {
			existing = map[string]any{}
			doc[key] = existing
		}
		return existing
	}
	verifier := ensureTable("verifier")
	verifier["environment_mode"] = "separate"
	verifier["network_mode"] = "no-network"
	environment := ensureTable("environment")
	environment["network_mode"] = "no-network"
	updatedTOML, err := toml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encode staged SWE-rebench task.toml: %w", err)
	}
	return updatedTOML, nil
}

// prepareSWERebenchStagedTask materializes a deterministic per-attempt task
// wrapper that runs Pier's verifier in a fresh separate container from the
// digest-pinned image and grades strictly from /logs/artifacts/model.patch.
func prepareSWERebenchStagedTask(checkout, task, expectedTaskChecksum, stage string) (tasksRoot, stagedTaskDir, stagedChecksum string, err error) {
	sourceTaskDir := filepath.Join(checkout, "tasks", task)
	if expectedTaskChecksum != "" {
		actualChecksum, checksumErr := TaskTreeChecksum(sourceTaskDir)
		if checksumErr != nil {
			return "", "", "", fmt.Errorf("checksum SWE-rebench source task %s: %w", task, checksumErr)
		}
		if actualChecksum != expectedTaskChecksum {
			return "", "", "", fmt.Errorf("SWE-rebench task %s source checksum %q does not match certified checksum %q", task, actualChecksum, expectedTaskChecksum)
		}
	}
	tasksRoot = filepath.Join(stage, "tasks")
	stagedTaskDir = filepath.Join(tasksRoot, task)
	if err = copyRequiredTree(sourceTaskDir, stagedTaskDir); err != nil {
		return "", "", "", fmt.Errorf("stage SWE-rebench task %s: %w", task, err)
	}
	taskTOMLPath := filepath.Join(stagedTaskDir, taskTOMLFile)
	rawTOML, err := os.ReadFile(taskTOMLPath) // #nosec G304 -- staged inside private attempt directory.
	if err != nil {
		return "", "", "", fmt.Errorf("read staged SWE-rebench task.toml: %w", err)
	}
	updatedTOML, err := stageSWERebenchTaskTOML(rawTOML)
	if err != nil {
		return "", "", "", err
	}
	if err := os.WriteFile(taskTOMLPath, updatedTOML, 0o600); err != nil {
		return "", "", "", fmt.Errorf("write staged SWE-rebench task.toml: %w", err)
	}
	testsDir := filepath.Join(stagedTaskDir, "tests")
	testScript := filepath.Join(testsDir, "test.sh")
	upstreamScript := filepath.Join(testsDir, "upstream_test.sh")
	if err := os.Rename(testScript, upstreamScript); err != nil {
		return "", "", "", fmt.Errorf("preserve upstream SWE-rebench verifier script: %w", err)
	}
	if err := os.Chmod(upstreamScript, 0o700); err != nil { // #nosec G302 -- owner-only executable verifier script in private stage dir.
		return "", "", "", fmt.Errorf("set permissions on upstream SWE-rebench verifier script: %w", err)
	}
	if err := os.WriteFile(testScript, []byte(sweRebenchPatchVerifierWrapper), 0o600); err != nil {
		return "", "", "", fmt.Errorf("write SWE-rebench patch verifier wrapper: %w", err)
	}
	if err := os.Chmod(testScript, 0o700); err != nil { // #nosec G302 -- owner-only executable verifier wrapper in private stage dir.
		return "", "", "", fmt.Errorf("chmod SWE-rebench patch verifier wrapper: %w", err)
	}
	stagedChecksum, err = TaskTreeChecksum(stagedTaskDir)
	if err != nil {
		return "", "", "", fmt.Errorf("checksum staged SWE-rebench task %s: %w", task, err)
	}
	return tasksRoot, stagedTaskDir, stagedChecksum, nil
}

func prepareTaskExecution(source, checkout, task, expectedTaskChecksum, stage string) (tasksRoot, expectedPierChecksum string, arguments []string, err error) {
	return defaultReadiness().prepareTaskExecution(source, checkout, task, expectedTaskChecksum, stage)
}

func (r taskReadiness) prepareTaskExecution(source, checkout, task, expectedTaskChecksum, stage string) (tasksRoot, expectedPierChecksum string, arguments []string, err error) {
	if !isSWERebenchSource(source) {
		args, startupErr := r.prepareTaskStartup(checkout, task, stage)
		if startupErr != nil {
			return "", "", nil, startupErr
		}
		return filepath.Join(checkout, "tasks"), "", args, nil
	}
	readiness, err := loadSWERebenchTaskReadiness(checkout, task)
	if err != nil {
		return "", "", nil, err
	}
	tasksRoot, stagedTaskDir, stagedChecksum, err := prepareSWERebenchStagedTask(checkout, task, expectedTaskChecksum, stage)
	if err != nil {
		return "", "", nil, err
	}
	adapterPath := filepath.Join(stage, "pier_task_environment.py")
	if err := os.WriteFile(adapterPath, pierTaskEnvironment, 0o600); err != nil {
		return "", "", nil, fmt.Errorf("write Pier task environment adapter: %w", err)
	}
	readinessPath := filepath.Join(stage, "task-readiness.sh")
	if err := os.WriteFile(readinessPath, readiness.check, 0o600); err != nil {
		return "", "", nil, fmt.Errorf("write task readiness program: %w", err)
	}
	return tasksRoot, stagedChecksum, []string{
		pierEnvironmentImportPath, taskEnvironmentClass,
		pierEnvironmentKwarg, "readiness_script=" + readinessPath,
		pierEnvironmentKwarg, "pinned_image=" + readiness.pinnedImage,
		pierEnvironmentKwarg, "verifier_source_root=" + filepath.Join(stagedTaskDir, "tests"),
		pierEnvironmentKwarg, "task_id=" + task,
		pierEnvironmentKwarg, "enforce_egress_lockdown=true",
		pierEnvironmentKwarg, "isolate_agent_verifier_dir=true",
	}, nil
}

// prepareTaskStartup materializes the mandatory task-owned readiness program
// and any startup program shared with the selected task's verifier. It also
// pins Pier to the readiness contract's immutable image identity.
func (r taskReadiness) prepareTaskStartup(checkout, task, stage string) ([]string, error) {
	readiness, err := r.load(BenchmarkSourceDeepSWE, checkout, task)
	if err != nil {
		return nil, err
	}
	verifierSource := filepath.Join(checkout, "tasks", task, "tests")
	verifierContext := filepath.Join(stage, "verifier-context")
	if err := prepareVerifierBuildContext(verifierSource, verifierContext, readiness.contract.Image, readiness.pinnedImage); err != nil {
		return nil, err
	}
	body, found, err := readTaskStartup(checkout, task)
	if err != nil {
		return nil, err
	}

	adapterPath := filepath.Join(stage, "pier_task_environment.py")
	if err := os.WriteFile(adapterPath, pierTaskEnvironment, 0o600); err != nil {
		return nil, fmt.Errorf("write Pier task environment adapter: %w", err)
	}
	readinessPath := filepath.Join(stage, "task-readiness.sh")
	if err := os.WriteFile(readinessPath, readiness.check, 0o600); err != nil {
		return nil, fmt.Errorf("write task readiness program: %w", err)
	}
	agentReadinessPath := ""
	if len(readiness.agentCheck) > 0 {
		agentReadinessPath = filepath.Join(stage, "task-agent-readiness.sh")
		if err := os.WriteFile(agentReadinessPath, readiness.agentCheck, 0o600); err != nil {
			return nil, fmt.Errorf("write task agent readiness program: %w", err)
		}
	}
	arguments := []string{
		pierEnvironmentImportPath, taskEnvironmentClass,
		pierEnvironmentKwarg, "readiness_script=" + readinessPath,
		pierEnvironmentKwarg, "pinned_image=" + readiness.pinnedImage,
		pierEnvironmentKwarg, "verifier_source_root=" + verifierSource,
		pierEnvironmentKwarg, "verifier_context=" + verifierContext,
		pierEnvironmentKwarg, "task_id=" + task,
	}
	if agentReadinessPath != "" {
		arguments = append(arguments, pierEnvironmentKwarg, "agent_readiness_script="+agentReadinessPath)
	}
	if len(readiness.overlay) > 0 {
		agentContext := filepath.Join(stage, "agent-context")
		if err := os.MkdirAll(agentContext, 0o700); err != nil {
			return nil, fmt.Errorf("create task agent image context: %w", err)
		}
		if err := os.WriteFile(filepath.Join(agentContext, "Dockerfile"), readiness.overlay, 0o600); err != nil {
			return nil, fmt.Errorf("write task agent image overlay: %w", err)
		}
		arguments = append(arguments, pierEnvironmentKwarg, "agent_context="+agentContext)
	}
	if found {
		startupPath := filepath.Join(stage, "task-startup.sh")
		// Reproduce the shared verifier frame's shell mode and helper so the
		// extracted section has the same execution context in both environments.
		script := "#!/bin/bash\nset -uo pipefail\nlog() { echo \"[verifier] $*\"; }\n\n" + body
		if err := os.WriteFile(startupPath, []byte(script), 0o600); err != nil {
			return nil, fmt.Errorf("write derived task startup program: %w", err)
		}
		arguments = append(arguments, pierEnvironmentKwarg, "startup_script="+startupPath)
	}
	return arguments, nil
}

func prepareVerifierBuildContext(source, target, image, pinnedImage string) error {
	if err := os.CopyFS(target, os.DirFS(source)); err != nil {
		return fmt.Errorf("copy verifier build context: %w", err)
	}
	found := false
	err := filepath.WalkDir(target, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != "Dockerfile" {
			return nil
		}
		data, err := os.ReadFile(path) // #nosec G122,G304 -- path is inside the private copied verifier context.
		if err != nil {
			return err
		}
		lines := strings.Split(string(data), "\n")
		for index, line := range lines {
			trimmed := strings.TrimSpace(line)
			prefix := "FROM " + image
			if trimmed == prefix || strings.HasPrefix(trimmed, prefix+" AS ") {
				lines[index] = strings.Replace(line, image, pinnedImage, 1)
				found = true
			}
		}
		return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600) // #nosec G122,G703 -- path is inside the private copied verifier context.
	})
	if err != nil {
		return fmt.Errorf("pin verifier build context: %w", err)
	}
	if !found {
		return fmt.Errorf("verifier Dockerfile does not derive from certified task image %q", image)
	}
	return instrumentVerifierBuildEvidence(filepath.Join(target, "test.sh"))
}

// instrumentVerifierBuildEvidence preserves structured Go build events before
// task-owned reporter compatibility filters remove them. The reporter still
// receives exactly the same filtered stream; the additional artifact is only
// diagnostic evidence consumed by normalization.
func instrumentVerifierBuildEvidence(path string) error {
	data, err := os.ReadFile(path) // #nosec G304 -- path is inside the private copied verifier context.
	if err != nil {
		return err
	}
	const filter = `grep -v '"Action":"build-'`
	filterCount := bytes.Count(data, []byte(filter))
	if filterCount == 0 {
		return nil
	}
	const runLog = "export RUN_LOG=/logs/verifier/run.log\n"
	if bytes.Count(data, []byte(runLog)) != 1 {
		return fmt.Errorf("verifier Go build-event filter has no unique run-log initialization")
	}
	data = bytes.Replace(data, []byte(runLog), []byte(
		runLog+": > /logs/verifier/build-events.jsonl 2>/dev/null || true\n",
	), 1)
	data = bytes.ReplaceAll(data, []byte(filter), []byte(
		"tee -a /logs/verifier/build-events.jsonl | "+filter,
	))
	if bytes.Count(data, []byte("tee -a /logs/verifier/build-events.jsonl")) != filterCount {
		return fmt.Errorf("preserve all %d verifier Go build-event streams", filterCount)
	}
	return os.WriteFile(path, data, 0o600) // #nosec G304,G703 -- path is inside the private copied verifier context.
}

// validatePlanTaskStartups parses every selected task's mandatory readiness
// contract and optional startup definition without executing either program.
func (r taskReadiness) validatePlanTaskStartups(source, checkout string, tasks []benchmarkPlanTask) error {
	var failures []error
	for _, task := range tasks {
		if _, err := r.load(source, checkout, task.ID); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", task.ID, err))
			continue
		}
		if _, _, err := readTaskStartup(checkout, task.ID); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", task.ID, err))
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("selected benchmark task startup validation failed:\n%w", errors.Join(failures...))
	}
	return nil
}

func readTaskStartup(checkout, task string) (string, bool, error) {
	verifierPath := filepath.Join(checkout, "tasks", task, "tests", "test.sh")
	data, err := os.ReadFile(verifierPath) // #nosec G304 -- task is validated and checkout is pinned.
	if err != nil {
		return "", false, fmt.Errorf("read benchmark task %s startup source: %w", task, err)
	}
	body, found, err := extractVerifierStartup(string(data))
	if err != nil {
		return "", false, fmt.Errorf("derive benchmark task %s startup from %s: %w", task, verifierPath, err)
	}
	return body, found, nil
}

// extractVerifierStartup returns the exact body of the verifier's delimited
// service-startup section. Commands are not interpreted, so a task may start
// any number or kind of dependencies. Ambiguous or unterminated definitions
// fail instead of silently launching a partial environment.
func extractVerifierStartup(verifier string) (string, bool, error) {
	lines := strings.Split(verifier, "\n")
	start := -1
	end := -1
	for index, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, verifierServiceStartupHeading) {
			if start >= 0 {
				return "", false, fmt.Errorf("multiple %q sections", verifierServiceStartupHeading)
			}
			start = index + 1
			continue
		}
		if start >= 0 && end < 0 && strings.HasPrefix(trimmed, verifierSectionHeading) {
			end = index
		}
	}
	if start < 0 {
		return "", false, nil
	}
	if end < 0 {
		return "", false, fmt.Errorf("%q section has no following section heading", verifierServiceStartupHeading)
	}
	body := strings.TrimSpace(strings.Join(lines[start:end], "\n"))
	if body == "" {
		return "", false, fmt.Errorf("%q section is empty", verifierServiceStartupHeading)
	}
	return body + "\n", true, nil
}

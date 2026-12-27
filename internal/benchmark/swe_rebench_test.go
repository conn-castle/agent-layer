package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

func mustWriteFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func writeSWERebenchTaskFixture(t *testing.T, tasksDir, taskID, imageDigest string) {
	t.Helper()
	taskDir := filepath.Join(tasksDir, taskID)
	files := map[string]string{
		"task.toml":              "version = \"1.0\"\nschema_version = \"1.3\"\n\n[verifier]\ntimeout_sec = 900.0\n\n[agent]\ntimeout_sec = 1800.0\n\n[environment]\nbuild_timeout_sec = 600.0\nnetwork_mode = \"public\"\n",
		"instruction.md":         "Fix the failing behavior in " + taskID + ".\n",
		"environment/Dockerfile": "FROM docker.io/swerebenchv2/" + strings.ToLower(taskID) + ":latest@sha256:" + imageDigest + "\n",
		"tests/test.sh":          "#!/bin/bash\nset -euo pipefail\necho 1 > /logs/verifier/reward.txt\n",
		"tests/config.json":      `{"FAIL_TO_PASS":["test_a","test_b"],"PASS_TO_PASS":["test_c"]}`,
	}
	for rel, content := range files {
		mode := os.FileMode(0o600)
		if rel == "tests/test.sh" {
			mode = 0o700
		}
		mustWriteFile(t, filepath.Join(taskDir, rel), []byte(content), mode)
	}
}

func stubHarborTwoTaskRelease(t *testing.T, taskA, taskB string) *int {
	t.Helper()
	origDownload, origSpec := runHarborDownloadCommand, sweRebenchReleaseSpec
	t.Cleanup(func() { runHarborDownloadCommand, sweRebenchReleaseSpec = origDownload, origSpec })
	digestA, digestB := strings.Repeat("1", 64), strings.Repeat("2", 64)
	refDir := filepath.Join(t.TempDir(), "tasks")
	writeSWERebenchTaskFixture(t, refDir, taskA, digestA)
	writeSWERebenchTaskFixture(t, refDir, taskB, digestB)
	refChecksums, err := computeHarborTaskChecksums(refDir)
	if err != nil {
		t.Fatal(err)
	}
	sweRebenchReleaseSpec = harborReleaseSpec{taskCount: 2, releaseDigest: computeHarborReleaseDigest(refChecksums)}
	downloads := 0
	runHarborDownloadCommand = func(_ context.Context, _, outputDir string) ([]byte, error) {
		downloads++
		exportRoot := filepath.Join(outputDir, SWERebenchV2DatasetName)
		mustWriteFile(t, filepath.Join(exportRoot, "README.md"), []byte("# dataset\n"), 0o600)
		writeSWERebenchTaskFixture(t, exportRoot, taskA, digestA)
		writeSWERebenchTaskFixture(t, exportRoot, taskB, digestB)
		return []byte("ok"), nil
	}
	return &downloads
}

func makeSWERebenchSelection(model, reasoning, costSource, configID, pubModel, pubReasoning string, reps int) matrixSelection {
	var sel matrixSelection
	sel.Schema, sel.SchemaVersion, sel.Dataset = sweRebenchSelectionSchema, sweRebenchSelectionSchemaVersion, SWERebenchV2Dataset
	sel.Snapshot.URL, sel.Snapshot.SHA256 = SWERebenchV2TrajectoriesSourceURL, strings.Repeat("a", 64)
	sel.Selector.Model, sel.Selector.Reasoning, sel.Selector.BudgetUSD = model, reasoning, 50
	sel.Selector.IterationsPerTask, sel.Selector.CostSource = reps, costSource
	sel.EstimatedPublishedSpendUSD = float64(reps) * 3.0
	for index, taskID := range []string{"org__repo-1", "org__repo-2"} {
		task := matrixSelectionTask{
			ID: taskID, Repetitions: reps, Weight: 0.5, PublishedMeanCostUSD: 1.5,
			PublishedVariance: &matrixPublishedTaskVariance{
				ConfigurationID: configID, PublishedModel: pubModel, PublishedReasoning: pubReasoning,
				SampleSize: 5, SampleVariance: 0.1 + 0.05*float64(index),
				VarianceEstimator: publishedVarianceEstimator, VarianceDenominator: publishedVarianceDenominator,
			},
		}
		task.Calibration.Intercept, task.Calibration.Slope = 0.2, 0.6
		sel.Tasks = append(sel.Tasks, task)
	}
	return sel
}

func writeSWERebenchStudyFiles(t *testing.T, dir string, sel matrixSelection) string {
	t.Helper()
	raw, err := json.Marshal(sel)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(dir, "selection.json"), raw, 0o600)
	studyPath := filepath.Join(dir, "study.toml")
	studyTOML := fmt.Sprintf("selection = \"selection.json\"\n[[experiments]]\nname = \"bare\"\nmodel = %q\nreasoning = %q\n", sel.Selector.Model, sel.Selector.Reasoning)
	mustWriteFile(t, studyPath, []byte(studyTOML), 0o600)
	return studyPath
}

func makeSWERebenchAttemptResult(eventID, task, checksum, envID string, attempt int, model Model, effort string, resolvedVal, cost float64) AttemptResult {
	now, dur := time.Now().UTC(), 10.0
	return AttemptResult{
		SchemaVersion: StorageSchemaVersion, BenchmarkSource: BenchmarkSourceSWERebenchV2,
		EventID: eventID, Attempt: attempt, Task: task, Status: statusSuccess,
		Resolved: float64Pointer(resolvedVal), Reward: resolvedVal, F2PPassed: int(resolvedVal), F2PTotal: 1,
		F2PScore: resolvedVal, PartialScore: resolvedVal, CostUSD: &cost, CostKind: costKindProviderReported,
		DurationSeconds: &dur, TaskChecksum: checksum, EnvironmentIdentity: envID, StartedAt: now, FinishedAt: now,
		Provider: model.Adapter, PublishedModel: model.PublishedIdentifier, RuntimeModel: model.RuntimeIdentifier,
		ReasoningEffort: effort, ProviderClientVersion: model.ProviderClientVersion,
		DispatchConformant: true, InvocationCount: 1,
	}
}

func writeSWERebenchStudyAttempt(t *testing.T, arm matrixArm, task string, attempt int, checksum, envID string, resolvedVal, cost float64) {
	t.Helper()
	result := makeSWERebenchAttemptResult(strings.Repeat("e", 32), task, checksum, envID, attempt, arm.Loaded.Model, arm.Loaded.Effort, resolvedVal, cost)
	path := armResultPath(arm.StateDir, task, attempt)
	if err := writeJSON(path, result); err != nil {
		t.Fatal(err)
	}
	receipt := pierExecutionReceipt{
		SchemaVersion: pierExecutionReceiptSchema, EventID: result.EventID, Attempt: attempt, Task: task,
		TaskChecksum: checksum, EnvironmentIdentity: envID, Arm: arm.Mode,
		RuntimeModel: arm.Loaded.Model.RuntimeIdentifier, ReasoningEffort: arm.Loaded.Effort,
		CompletedAt: result.FinishedAt, Succeeded: true, CleanupSucceeded: true, TreatmentHash: bundleManifestHash(arm.Bundle),
	}
	if err := writeJSON(filepath.Join(filepath.Dir(path), "artifacts", result.EventID, "execution-receipt.json"), receipt); err != nil {
		t.Fatal(err)
	}
}

func TestDeepSWEStudyCacheReuseAndManifestContract(t *testing.T) {
	wantAdapter, err := embeddedPierAdapterSHA256()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeBareStudy(t, root, "luna", "low")
	writeJSONCredential(t, filepath.Join(root, ".codex", "auth.json"), []byte(`{"token":"fixture"}`))
	installAuthCommandStubs(t, successfulCodexStatusScript(), "")
	stubStudyInfrastructure(t, root)

	seeded, err := runStudyWithExecutor(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")}, &studyWorkflowExecutor{})
	if err != nil {
		t.Fatalf("seed DeepSWE study: %v", err)
	}
	var manifest immutableStudyManifest
	if err := readStudyJSON(filepath.Join(root, ".agent-layer", "state", "benchmarks", "deepswe", "studies", seeded.StudyID, "study-manifest.json"), &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Arms) != 1 || manifest.Arms[0].Adapter != wantAdapter || manifest.VerifierContract != "" {
		t.Fatalf("manifest recorded adapter=%+v verifier=%q, want %s and empty verifier contract", manifest.Arms, manifest.VerifierContract, wantAdapter)
	}

	preflightBenchmark = func([]parsedSelection) error { return fmt.Errorf("unexpected preflight") }
	verifyBenchmarkPier = func(context.Context) error { return fmt.Errorf("unexpected pier verification") }
	prepareBenchmarkTaskSet = func(context.Context, string, benchmarkTarget, []benchmarkPlanTask) (map[string]string, map[string]string, error) {
		return nil, nil, fmt.Errorf("unexpected task preparation")
	}
	if err := os.Remove(filepath.Join(root, ".codex", "auth.json")); err != nil {
		t.Fatal(err)
	}
	reuseExec := &studyWorkflowExecutor{}
	reused, err := runStudyWithExecutor(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")}, reuseExec)
	if err != nil || len(reuseExec.calls) != 0 || reused.StudyID != seeded.StudyID || reused.Completed != 2 || reused.Missing != 0 {
		t.Fatalf("cached DeepSWE study reuse failed: calls=%d outcome=%+v err=%v", len(reuseExec.calls), reused, err)
	}
}

func TestSWERebenchSelectionValidationAndDeepSWEIsolation(t *testing.T) {
	published := makeSWERebenchSelection("codex/gpt-5.6-sol", "medium", sweRebenchCostSourcePublished, "codex", "gpt-5.6-sol", "medium", 2)
	raw, _ := json.Marshal(published)
	loaded, id, err := loadMatrixSelection("", raw)
	if err != nil || loaded.benchmarkSource() != BenchmarkSourceSWERebenchV2 || loaded.benchmarkDataset() != SWERebenchV2Dataset || !loaded.supportsPublishedProxy() || len(id) != 64 {
		t.Fatalf("valid published SWE-rebench selection failed: source=%q dataset=%q id=%q err=%v", loaded.benchmarkSource(), loaded.benchmarkDataset(), id, err)
	}
	grokRaw, _ := json.Marshal(makeSWERebenchSelection("grok/grok-4.5", "none", sweRebenchCostSourceEstimatedFromTokens, "grok-4.5", "grok-4.5", "n/a", 5))
	if _, _, err := loadMatrixSelection("", grokRaw); err != nil {
		t.Fatalf("expected valid Grok SWE-rebench selection: %v", err)
	}
	studyPath := writeSWERebenchStudyFiles(t, t.TempDir(), published)
	if source, dataset, err := StudyBenchmarkSource(studyPath); err != nil || source != BenchmarkSourceSWERebenchV2 || dataset != SWERebenchV2Dataset {
		t.Fatalf("StudyBenchmarkSource = (%q, %q, %v)", source, dataset, err)
	}

	cases := []struct {
		name   string
		mutate func(*matrixSelection)
	}{
		{"wrong dataset", func(s *matrixSelection) { s.Dataset = "other/dataset@v1" }},
		{"wrong snapshot url", func(s *matrixSelection) { s.Snapshot.URL = DeepSWETrialsSourceURL }},
		{"invalid costSource", func(s *matrixSelection) { s.Selector.CostSource = "guessed" }},
		{"six repetitions", func(s *matrixSelection) {
			s.Selector.IterationsPerTask, s.EstimatedPublishedSpendUSD = 6, 18
			for i := range s.Tasks {
				s.Tasks[i].Repetitions = 6
			}
		}},
		{"mixed configurationId", func(s *matrixSelection) { s.Tasks[1].PublishedVariance.ConfigurationID = "other-config" }},
		{"model mismatch", func(s *matrixSelection) { s.Tasks[0].PublishedVariance.PublishedModel = "gemini-3.5-flash" }},
		{"offline ungradable task", func(s *matrixSelection) { s.Tasks[0].ID = "livekit__agents-5944" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := makeSWERebenchSelection("codex/gpt-5.6-sol", "medium", sweRebenchCostSourcePublished, "codex", "gpt-5.6-sol", "medium", 2)
			tc.mutate(&bad)
			data, _ := json.Marshal(bad)
			if _, _, err := loadMatrixSelection("", data); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}

	deep := makeSWERebenchSelection("gpt-5-6-luna", "low", "", "gpt-5-6-luna::low", "gpt-5-6-luna", "low", 1)
	deep.Schema, deep.SchemaVersion, deep.Snapshot.URL = matrixSelectionSchema, matrixSelectionSchemaVersion, DeepSWETrialsSourceURL
	deep.Tasks[0].ID, deep.Tasks[1].ID = "task-a", "task-b"
	deepRaw, _ := json.Marshal(deep)
	if _, _, err := loadMatrixSelection("", deepRaw); err == nil {
		t.Fatal("expected DeepSWE selection with non-empty dataset to fail validation")
	}
}

func TestSWERebenchJSSelectorOutputValidatesInGo(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	script := `
const fs = require("node:fs"), mod = require("./scripts/swe-rebench-deltaselect.js");
const pricing = mod.parsePricingYaml(fs.readFileSync(mod.DEFAULT_PRICING_PATH, "utf8"));
const cfgs = [
  { id: "codex", model: "gpt-5.6-sol", scaffold: "codex", company: "OpenAI", reasoning: "medium", bias: 0.8 },
  { id: "grok-4.5", model: "grok-4.5", scaffold: "swelike", company: "xAI", reasoning: null, bias: 0.55 },
  { id: "claude-code", model: "claude-fable-5", scaffold: "claude-code", company: "Anthropic", reasoning: "high", bias: 0.9 },
  { id: "unpriced", model: "glm-5.2", scaffold: "swelike", company: "Z.ai", reasoning: null, bias: 0.2 },
];
const makeRows = (pub) => ["Org__Repo-1", "Org__Repo-2", "Org__Repo-3"].flatMap((task, ti) =>
  cfgs.flatMap((c, ci) => [0, 1, 2, 3, 4].map((r) => ({
    trajectory_id: c.id + "__" + r + "__" + task, instance_id: task, repo: "Org/Repo", programming_language: "Go",
    agent_config_id: c.id, canonical_model: c.model, company: c.company, scaffold: c.scaffold, reasoning_effort: c.reasoning, run_index: r,
    resolved: (r + 0.5) / 5 <= Math.max(0.05, Math.min(0.95, c.bias - 0.1 * ti + (ci === 1 && ti === 1 ? 0.15 : 0))) ? 1 : 0,
    cost_usd: (c.id === "claude-code" || (pub && c.id !== "unpriced")) ? (1.2 + 0.1 * r + 0.2 * ti) : null,
    tokens: c.id === "unpriced" ? null : { input: 500000 + r * 5000, cached_input: 400000, cache_creation: null, output: 6000, total: 506000 + r * 5000 },
  })))
);
const prov = { sourceSha256: "a".repeat(64), pricingSha256: "b".repeat(64), retrievedAt: "2026-12-03T00:00:00.000Z" };
const est = mod.buildSWERebenchSnapshot(makeRows(false), pricing, prov, { validatePinnedPopulation: false });
const pub = mod.buildSWERebenchSnapshot(makeRows(true), pricing, prov, { validatePinnedPopulation: false });
process.stdout.write(JSON.stringify([
  mod.buildSWERebenchSelection(est, { configId: "codex", budgetUsd: 100, repetitions: 2 }).document,
  mod.buildSWERebenchSelection(est, { configId: "grok-4.5", budgetUsd: 100, repetitions: 3 }).document,
  mod.buildSWERebenchSelection(pub, { configId: "codex", budgetUsd: 100, repetitions: 2 }).document,
  mod.buildSWERebenchSelection(pub, { configId: "grok-4.5", budgetUsd: 100, repetitions: 2 }).document,
]));`
	cmd := exec.CommandContext(context.Background(), "node", "-e", script) // #nosec G204 -- invokes checked-in repo selector script.
	cmd.Dir = filepath.Join("..", "..")
	output, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("JS selector execution failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("JS selector execution failed: %v", err)
	}
	var selections []json.RawMessage
	if err := json.Unmarshal(output, &selections); err != nil || len(selections) != 4 {
		t.Fatalf("decode JS selections: len=%d err=%v", len(selections), err)
	}
	want := []string{sweRebenchCostSourceEstimatedFromTokens, sweRebenchCostSourceEstimatedFromTokens, sweRebenchCostSourcePublished, sweRebenchCostSourcePublished}
	for i, raw := range selections {
		loaded, id, err := loadMatrixSelection("", raw)
		if err != nil || loaded.Selector.CostSource != want[i] || len(id) != 64 {
			t.Fatalf("selection #%d failed Go validation: costSource=%q want=%q id=%q err=%v", i, loaded.Selector.CostSource, want[i], id, err)
		}
	}
}

func TestSWERebenchWebExportsValidateInGo(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	const script = `
const { loadPlanner } = require("./scripts/deltaselect-test-browser.js");
const { change, exportSelection, snapshot } = loadPlanner();
change("benchmark", "swe-rebench");
change("budget", 100, "input");
change("iterations", 5, "input");
change("minimumHeadroom", 20, "input");
(async () => {
  const selections = [];
  for (const config of snapshot.configurations.filter((config) => config.runnable)) {
    change("model", config.id);
    selections.push(await exportSelection());
  }
  process.stdout.write(JSON.stringify(selections));
})().catch((error) => { console.error(error); process.exitCode = 1; });`
	cmd := exec.CommandContext(context.Background(), "node", "-e", script) // #nosec G204 -- invokes the checked-in planner test harness.
	cmd.Dir = filepath.Join("..", "..")
	output, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("web export failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("web export failed: %v", err)
	}
	var selections []json.RawMessage
	if err := json.Unmarshal(output, &selections); err != nil || len(selections) == 0 {
		t.Fatalf("decode web selections: len=%d err=%v", len(selections), err)
	}
	for _, raw := range selections {
		loaded, _, err := loadMatrixSelection("", raw)
		if err != nil {
			t.Fatalf("web selection failed Go validation: %v\n%s", err, raw)
		}
		if loaded.benchmarkSource() != BenchmarkSourceSWERebenchV2 || loaded.benchmarkDataset() != SWERebenchV2Dataset {
			t.Fatalf("web selection source=%q dataset=%q", loaded.benchmarkSource(), loaded.benchmarkDataset())
		}
	}
}

func TestEnsurePinnedHarborDatasetEnforcesReleaseDigestAndDetectsTampering(t *testing.T) {
	downloads := stubHarborTwoTaskRelease(t, "Org__Repo-10", "alpha__beta-2")

	savedDownload := runHarborDownloadCommand
	runHarborDownloadCommand = func(_ context.Context, _, outputDir string) ([]byte, error) {
		writeSWERebenchTaskFixture(t, filepath.Join(outputDir, SWERebenchV2DatasetName), "Org__Repo-10", strings.Repeat("1", 64))
		return []byte("partial"), nil
	}
	incompleteRepo := t.TempDir()
	if _, err := ensurePinnedHarborDataset(context.Background(), incompleteRepo, SWERebenchV2Dataset); err == nil {
		t.Fatal("expected incomplete Harbor export to be rejected")
	}
	if _, statErr := os.Stat(harborDatasetCacheDir(incompleteRepo, SWERebenchV2Dataset)); !os.IsNotExist(statErr) {
		t.Fatalf("rejected Harbor export must not occupy cache dir: %v", statErr)
	}
	runHarborDownloadCommand = savedDownload

	repo := t.TempDir()
	root1, err := ensurePinnedHarborDataset(context.Background(), repo, SWERebenchV2Dataset)
	if err != nil {
		t.Fatalf("initial Harbor download failed: %v", err)
	}
	root2, err := ensurePinnedHarborDataset(context.Background(), repo, SWERebenchV2Dataset)
	if err != nil || root1 != root2 || *downloads != 1 {
		t.Fatalf("expected cache reuse: root1=%q root2=%q downloads=%d err=%v", root1, root2, *downloads, err)
	}
	tasks, err := listPinnedHarborTasks(root1, SWERebenchV2Dataset)
	if err != nil || len(tasks) != 2 || tasks[0].ID != "Org__Repo-10" || tasks[1].ID != "alpha__beta-2" {
		t.Fatalf("unexpected Harbor task list: %+v err=%v", tasks, err)
	}
	readiness, err := loadSWERebenchTaskReadiness(root1, "Org__Repo-10")
	wantImage := "docker.io/swerebenchv2/org__repo-10:latest@sha256:" + strings.Repeat("1", 64)
	if err != nil || readiness.pinnedImage != wantImage || readiness.agentImage != wantImage {
		t.Fatalf("unexpected readiness: %+v err=%v", readiness, err)
	}
	timeouts, err := loadBenchmarkTaskTimeouts(BenchmarkSourceSWERebenchV2, root1, "Org__Repo-10", 1.0)
	wantEnv := time.Duration(pierEnvironmentAttempts*600*float64(time.Second)) + pierRetryBackoff + pierAgentSetupTimeout
	if err != nil || timeouts.Provider != 1800*time.Second || timeouts.Verifier != 900*time.Second || timeouts.Environment != wantEnv {
		t.Fatalf("unexpected SWE-rebench timeouts: %+v err=%v", timeouts, err)
	}
	if project, err := validatePierComposeProject("microsoft__typescript_compiler__Ab12Cd3", "microsoft__typescript_compiler__-9999999"); err != nil || project != "microsoft__typescript_compiler__ab12cd3" {
		t.Fatalf("validatePierComposeProject = (%q, %v)", project, err)
	}

	mustWriteFile(t, filepath.Join(root1, "tasks", "Org__Repo-10", "tests", "test.sh"), []byte("#!/bin/bash\nexit 0\n"), 0o600)
	if _, err := ensurePinnedHarborDataset(context.Background(), repo, SWERebenchV2Dataset); err == nil {
		t.Fatal("expected tampered cached Harbor dataset to fail verification")
	}
	badDockerfile := filepath.Join(t.TempDir(), "Dockerfile")
	mustWriteFile(t, badDockerfile, []byte("FROM docker.io/swerebenchv2/foo:latest\n"), 0o600)
	if _, _, err := parseSWERebenchTaskImage(badDockerfile); err == nil {
		t.Fatal("expected unpinned Dockerfile image to fail")
	}
}

func TestSWERebenchTreatmentAndSeparateVerifierStaging(t *testing.T) {
	repo := t.TempDir()
	writeJSONCredential(t, filepath.Join(repo, ".codex", "auth.json"), []byte(`{"token":"test"}`))
	req := ExecutionRequest{
		RepoRoot: repo, BenchmarkSource: BenchmarkSourceSWERebenchV2, Dataset: SWERebenchV2Dataset,
		Arm: ArmBaseline, Effort: effortMedium, Task: "Org__Repo-10",
		Model: Model{Adapter: adapterCodex, RuntimeIdentifier: "openai/gpt-5.6-sol", ProviderClientVersion: ExplicitCodexClientVersion},
	}
	args, err := treatmentPierArguments(req)
	if err != nil || strings.Contains(strings.Join(args, " "), "--agent-env PATH=") ||
		!slices.Contains(args, "pier_agent_layer:AgentLayerCodex") ||
		!slices.Contains(args, "remote_workspace=auto") ||
		!slices.Contains(args, "export_model_patch=true") {
		t.Fatalf("unexpected SWE-rebench treatment args: %v err=%v", args, err)
	}

	deepReq := req
	deepReq.BenchmarkSource, deepReq.Dataset = BenchmarkSourceDeepSWE, ""
	deepArgs, err := treatmentPierArguments(deepReq)
	if err != nil || !slices.Contains(deepArgs, "pier_agent_layer:AgentLayerCodex") || !strings.Contains(strings.Join(deepArgs, " "), "--agent-env PATH=") || slices.Contains(deepArgs, "export_model_patch=true") {
		t.Fatalf("DeepSWE treatment arguments drifted: %v err=%v", deepArgs, err)
	}

	datasetRoot := t.TempDir()
	writeSWERebenchTaskFixture(t, filepath.Join(datasetRoot, "tasks"), "Org__Repo-10", strings.Repeat("3", 64))
	sourceChecksum, err := TaskTreeChecksum(filepath.Join(datasetRoot, "tasks", "Org__Repo-10"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stageSWERebenchTaskTOML([]byte("# comment-only task.toml\n")); err != nil {
		t.Fatalf("empty/comment-only task.toml must not panic or fail: %v", err)
	}
	if _, _, _, err := prepareTaskExecution(BenchmarkSourceSWERebenchV2, datasetRoot, "Org__Repo-10", strings.Repeat("0", 64), t.TempDir()); err == nil {
		t.Fatal("expected prepareTaskExecution to reject mismatched certified task checksum")
	}
	if _, _, _, err := prepareTaskExecution(BenchmarkSourceSWERebenchV2, datasetRoot, "ubugeeei-prod__vize-1508", "", t.TempDir()); err == nil {
		t.Fatal("expected prepareTaskExecution to reject offline-ungradable SWE-rebench task")
	}
	tasksRoot1, checksum1, envArgs1, err := prepareTaskExecution(BenchmarkSourceSWERebenchV2, datasetRoot, "Org__Repo-10", sourceChecksum, t.TempDir())
	if err != nil {
		t.Fatalf("prepareTaskExecution failed: %v", err)
	}
	_, checksum2, _, err := prepareTaskExecution(BenchmarkSourceSWERebenchV2, datasetRoot, "Org__Repo-10", sourceChecksum, t.TempDir())
	if err != nil || checksum1 == "" || checksum1 != checksum2 {
		t.Fatalf("staged SWE-rebench checksum must be deterministic: %q vs %q err=%v", checksum1, checksum2, err)
	}
	stagedTask := filepath.Join(tasksRoot1, "Org__Repo-10")
	for _, want := range []string{"enforce_egress_lockdown=true", "isolate_agent_verifier_dir=true", "verifier_source_root=" + filepath.Join(stagedTask, "tests")} {
		if !slices.Contains(envArgs1, want) {
			t.Fatalf("expected %q in env args: %v", want, envArgs1)
		}
	}
	if strings.Contains(strings.Join(envArgs1, " "), "verifier_context=") {
		t.Fatalf("SWE-rebench prebuilt verifier must not pass verifier_context: %v", envArgs1)
	}
	rawTOML, err := os.ReadFile(filepath.Join(stagedTask, taskTOMLFile)) // #nosec G304 -- test reads staged task.toml.
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(rawTOML, &parsed); err != nil {
		t.Fatal(err)
	}
	vCfg, _ := parsed["verifier"].(map[string]any)
	eCfg, _ := parsed["environment"].(map[string]any)
	if vCfg["environment_mode"] != "separate" || vCfg["network_mode"] != "no-network" || eCfg["network_mode"] != "no-network" {
		t.Fatalf("staged task.toml did not enforce separate no-network verifier: %+v", parsed)
	}
	wrapperBytes, err := os.ReadFile(filepath.Join(stagedTask, "tests", "test.sh")) // #nosec G304 -- test reads staged wrapper.
	if err != nil || !strings.Contains(string(wrapperBytes), `PATCH="$ARTIFACTS_DIR/model.patch"`) || !strings.Contains(string(wrapperBytes), "Unexpected extra verifier artifacts") || !strings.Contains(string(wrapperBytes), "/tests/upstream_test.sh") {
		t.Fatalf("unexpected verifier wrapper: %s err=%v", wrapperBytes, err)
	}
	if _, err := os.Stat(filepath.Join(stagedTask, "tests", "upstream_test.sh")); err != nil {
		t.Fatalf("upstream_test.sh missing: %v", err)
	}
}

func TestSWERebenchVerifierNormalizationAndBinaryStudyReport(t *testing.T) {
	stage := t.TempDir()
	mustWriteFile(t, filepath.Join(stage, "jobs", "run-1", "task-1", "verifier", "report.json"),
		[]byte(`{"log_parser":"pytest","resolved":true,"parsed_counts":{"PASSED":4,"FAILED":1},"fail_to_pass":{"t1":true,"t2":true},"pass_to_pass":{"p1":true,"p2":false,"p3":true}}`), 0o600)
	var raw pierTaskResult
	if err := json.Unmarshal([]byte(`{"verifier_result":{"rewards":{"reward":1}}}`), &raw); err != nil {
		t.Fatal(err)
	}
	model, effort, err := ParseModelSelection("codex/gpt-5.6-sol:medium")
	if err != nil {
		t.Fatal(err)
	}
	res := makeSWERebenchAttemptResult(strings.Repeat("a", 32), "Org__Repo-10", strings.Repeat("4", 64), "", 1, model, effort, 0, 1.25)
	res.Resolved, res.F2PPassed, res.F2PTotal, res.F2PScore, res.PartialScore = nil, 0, 0, 0, 0
	if err := populateSWERebenchVerifierScores(stage, raw, &res); err != nil || res.Validate() != nil || res.PrimaryScore() != 1.0 || res.F2PPassed != 2 || res.F2PTotal != 2 || res.P2PPassed != 2 || res.P2PTotal != 3 {
		t.Fatalf("unexpected normalized scores (bool report): %+v err=%v", res, err)
	}
	// Pinned 2026-07-r4 Harbor exports emit status strings ("PASSED", "NOT_FOUND", etc.).
	stringStage := t.TempDir()
	mustWriteFile(t, filepath.Join(stringStage, "jobs", "run-1", "task-1", "verifier", "report.json"),
		[]byte(`{"log_parser":"parse_java_mvn_v2","resolved":true,"fail_to_pass":{"t1":"PASSED","t2":"PASSED"},"pass_to_pass":{"p1":"PASSED","p2":"NOT_FOUND","p3":"PASSED"}}`), 0o600)
	resStr := makeSWERebenchAttemptResult(strings.Repeat("a", 32), "Org__Repo-10", strings.Repeat("4", 64), "", 1, model, effort, 0, 1.25)
	resStr.Resolved, resStr.F2PPassed, resStr.F2PTotal, resStr.F2PScore, resStr.PartialScore = nil, 0, 0, 0, 0
	if err := populateSWERebenchVerifierScores(stringStage, raw, &resStr); err != nil || resStr.Validate() != nil || resStr.PrimaryScore() != 1.0 || resStr.F2PPassed != 2 || resStr.F2PTotal != 2 || resStr.P2PPassed != 2 || resStr.P2PTotal != 3 {
		t.Fatalf("unexpected normalized scores (string report): %+v err=%v", resStr, err)
	}
	badVerdictStage := t.TempDir()
	mustWriteFile(t, filepath.Join(badVerdictStage, "jobs", "run-1", "task-1", "verifier", "report.json"),
		[]byte(`{"resolved":true,"fail_to_pass":{"t1":"UNKNOWN_STATUS"},"pass_to_pass":{}}`), 0o600)
	resBad := makeSWERebenchAttemptResult(strings.Repeat("a", 32), "Org__Repo-10", strings.Repeat("4", 64), "", 1, model, effort, 0, 1.25)
	if err := populateSWERebenchVerifierScores(badVerdictStage, raw, &resBad); err == nil || !strings.Contains(err.Error(), "unrecognized SWE-rebench test verdict") {
		t.Fatalf("expected unrecognized SWE-rebench test verdict error, got %v", err)
	}
	for _, tc := range []struct {
		raw     string
		want    bool
		wantErr string
	}{
		{raw: `true`, want: true},
		{raw: `false`, want: false},
		{raw: `"PASSED"`, want: true},
		{raw: `" passed "`, want: true},
		{raw: `"FAILED"`, want: false},
		{raw: `"NOT_FOUND"`, want: false},
		{raw: `"SKIPPED"`, want: false},
		{raw: `"ERROR"`, want: false},
		{raw: `null`, wantErr: "must be boolean or status string"},
		{raw: `1`, wantErr: "must be boolean or status string"},
		{raw: `{}`, wantErr: "must be boolean or status string"},
		{raw: `"UNKNOWN_STATUS"`, wantErr: "unrecognized SWE-rebench test verdict"},
	} {
		var verdict sweRebenchTestVerdict
		err := json.Unmarshal([]byte(tc.raw), &verdict)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Unmarshal(%s) err=%v, want substring %q", tc.raw, err, tc.wantErr)
			}
		} else if err != nil || bool(verdict) != tc.want {
			t.Fatalf("Unmarshal(%s) = (%t, %v), want (%t, nil)", tc.raw, verdict, err, tc.want)
		}
	}
	for _, badReward := range []float64{0, 0.5} {
		raw.VerifierResult.Rewards.Reward = float64Pointer(badReward)
		if err := populateSWERebenchVerifierScores(stage, raw, &res); err == nil {
			t.Fatalf("expected reward=%v mismatch/non-binary error", badReward)
		}
	}

	emptyStage := t.TempDir()
	if err := os.MkdirAll(filepath.Join(emptyStage, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, missingJSON := range []string{`{"verifier_result":{"rewards":{}}}`, `{"verifier_result":{"rewards":{"reward":null}}}`} {
		var missingRaw pierTaskResult
		if err := json.Unmarshal([]byte(missingJSON), &missingRaw); err != nil {
			t.Fatal(err)
		}
		if err := populateSWERebenchVerifierScores(emptyStage, missingRaw, &res); err == nil {
			t.Fatalf("expected missing/null reward %s to be rejected", missingJSON)
		}
	}
	raw.VerifierResult.Rewards.Reward = float64Pointer(0)
	resNoReport := res
	resNoReport.F2PPassed, resNoReport.F2PTotal, resNoReport.F2PScore, resNoReport.P2PPassed, resNoReport.P2PTotal = 0, 0, 0, 0, 0
	if err := populateSWERebenchVerifierScores(emptyStage, raw, &resNoReport); err != nil || resNoReport.Validate() != nil || resNoReport.PrimaryScore() != 0 {
		t.Fatalf("missing report.json fallback failed: score=%v err=%v", resNoReport.PrimaryScore(), err)
	}

	repo := t.TempDir()
	datasetRoot := cachedTaskRootPath(repo, BenchmarkSourceSWERebenchV2, SWERebenchV2Dataset)
	writeSWERebenchTaskFixture(t, filepath.Join(datasetRoot, "tasks"), "Org__Repo-10", strings.Repeat("5", 64))
	checksum, err := TaskTreeChecksum(filepath.Join(datasetRoot, "tasks", "Org__Repo-10"))
	if err != nil {
		t.Fatal(err)
	}
	if f2p, p2p, err := pinnedTaskTestTotals(ExecutionRequest{
		RepoRoot: repo, BenchmarkSource: BenchmarkSourceSWERebenchV2, Dataset: SWERebenchV2Dataset, Task: "Org__Repo-10", TaskChecksum: checksum,
	}); err != nil || f2p != 2 || p2p != 1 {
		t.Fatalf("pinnedTaskTestTotals = (%d, %d, %v), want (2, 1, nil)", f2p, p2p, err)
	}

	selection := makeSWERebenchSelection("codex/gpt-5.6-sol", "medium", sweRebenchCostSourceEstimatedFromTokens, "codex", "gpt-5.6-sol", "medium", 1)
	root := t.TempDir()
	planTasks := []benchmarkPlanTask{{ID: "org__repo-1", RepetitionsPerArm: 1}, {ID: "org__repo-2", RepetitionsPerArm: 1}}
	arms := []matrixArm{
		matrixArmFixture(root, "bare", ArmBaseline, model, effort, planTasks),
		matrixArmFixture(root, "agent-layer", ArmBaseline, model, effort, planTasks),
	}
	for i := range arms {
		arms[i].ID, arms[i].BenchmarkSource, arms[i].Dataset = strings.Repeat(string(rune('a'+i)), 64), BenchmarkSourceSWERebenchV2, SWERebenchV2Dataset
	}
	checksums := map[string]string{"org__repo-1": strings.Repeat("6", 64), "org__repo-2": strings.Repeat("7", 64)}
	envs := map[string]string{"org__repo-1": "img@sha256:1", "org__repo-2": "img@sha256:2"}
	writeSWERebenchStudyAttempt(t, arms[0], "org__repo-1", 1, checksums["org__repo-1"], envs["org__repo-1"], 0, 1.0)
	writeSWERebenchStudyAttempt(t, arms[0], "org__repo-2", 1, checksums["org__repo-2"], envs["org__repo-2"], 1, 1.0)
	writeSWERebenchStudyAttempt(t, arms[1], "org__repo-1", 1, checksums["org__repo-1"], envs["org__repo-1"], 1, 1.0)
	writeSWERebenchStudyAttempt(t, arms[1], "org__repo-2", 1, checksums["org__repo-2"], envs["org__repo-2"], 1, 1.0)

	study := preparedStudy{
		studyID: strings.Repeat("8", 64), selectionID: strings.Repeat("9", 64), selection: selection,
		experiments: []preparedStudyExperiment{
			{studyExperiment: studyExperiment{Name: "bare", Reasoning: effort}, identity: arms[0].ID, model: model, effort: effort, inputHashes: map[string]string{}},
			{studyExperiment: studyExperiment{Name: "agent-layer", Reasoning: effort}, identity: arms[1].ID, model: model, effort: effort, inputHashes: map[string]string{}},
		},
	}
	report, _, htmlPath, err := buildStudyReport(study, matrixPreparation{
		selection: selection, taskConcurrency: 1, selectionID: study.selectionID,
		stateDir: root, checksums: checksums, environments: envs, arms: arms,
	})
	if err != nil {
		t.Fatalf("buildStudyReport failed: %v", err)
	}
	if report.Selection.BenchmarkSource != BenchmarkSourceSWERebenchV2 || report.Selection.Dataset != SWERebenchV2Dataset ||
		report.Experiments[0].Reasoning != effort ||
		math.Abs(*report.Experiments[0].Score-0.50) > 1e-9 || math.Abs(*report.Experiments[1].Score-0.80) > 1e-9 ||
		report.Experiments[0].Tasks[1].ResolvedMean == nil || *report.Experiments[0].Tasks[1].ResolvedMean != 1.0 ||
		len(report.Comparisons) != 1 || !report.Comparisons[0].Available || report.Comparisons[0].InferenceSource != inferenceSourcePublishedProxy {
		t.Fatalf("unexpected binary SWE-rebench study report: %+v", report)
	}
	if htmlBytes, err := os.ReadFile(htmlPath); err != nil || !strings.Contains(string(htmlBytes), "SWE-rebench V2") { // #nosec G304 -- test reads generated report.
		t.Fatalf("rendered HTML report missing SWE-rebench V2 label: err=%v", err)
	}
}

func TestSWERebenchRecoveryOnlyTerminalVerifierTimeout(t *testing.T) {
	installDockerCleanupStub(t, func(context.Context, ...string) ([]byte, error) {
		return nil, nil
	})
	repoRoot := t.TempDir()
	datasetRoot := cachedTaskRootPath(repoRoot, BenchmarkSourceSWERebenchV2, SWERebenchV2Dataset)
	writeSWERebenchTaskFixture(t, filepath.Join(datasetRoot, "tasks"), "Org__Repo-10", strings.Repeat("b", 64))
	harborChecksum, err := TaskTreeChecksum(filepath.Join(datasetRoot, "tasks", "Org__Repo-10"))
	if err != nil {
		t.Fatal(err)
	}
	stagedChecksum, envHash := strings.Repeat("c", 64), strings.Repeat("e", 64)
	model, effort, err := ParseModelSelection(modelGrok45 + ":none")
	if err != nil {
		t.Fatal(err)
	}
	planTasks := []benchmarkPlanTask{{ID: "Org__Repo-10", RepetitionsPerArm: 1}}
	arm := matrixArmFixture(filepath.Join(repoRoot, "arm"), "bare", ArmBaseline, model, effort, planTasks)
	arm.BenchmarkSource, arm.Dataset = BenchmarkSourceSWERebenchV2, SWERebenchV2Dataset

	request := studyCellRequest(repoRoot, &arm, "Org__Repo-10", 1, harborChecksum, envHash)
	request.EventID, request.expectedPierTaskChecksum, request.executionCheckpointed = "swe-terminal-timeout-event", stagedChecksum, true

	stageRoot := filepath.Join(repoRoot, projectpaths.Working)
	if err := os.MkdirAll(stageRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	stage, err := os.MkdirTemp(stageRoot, "benchmark-"+request.EventID+"-")
	if err != nil {
		t.Fatal(err)
	}
	if err := copyRequiredTree(retainedGrokStageFixture(t, request), stage); err != nil {
		t.Fatal(err)
	}
	resultPath := filepath.Join(stage, "jobs", "one", "result.json")
	var raw map[string]any
	if err := readStudyJSON(resultPath, &raw); err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Add(-time.Minute)
	raw["task_name"], raw["trial_name"], raw["task_checksum"] = "Org__Repo-10", "Org__Repo-10__Abc1234", stagedChecksum
	raw["agent_info"].(map[string]any)["version"] = model.ProviderClientVersion
	raw["verifier_result"] = nil
	raw["exception_info"] = map[string]any{"exception_type": "VerifierTimeoutError", "exception_message": "timed out", "exception_traceback": verifierExecTimeoutTraceback}
	raw["verifier"] = map[string]any{"started_at": started, "finished_at": started.Add(30 * time.Second)}
	if err := writeJSON(resultPath, raw); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(stage, "jobs", "one", "verifier", "test-stdout.txt"), []byte("running tests\n"), 0o600)
	for _, err := range []error{
		writePierExecutionCheckpoint(request, stage),
		markPierProviderCompleted(request, started.Add(-time.Second)),
		sanitizePierArtifacts(request, stage),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	recovered, err := recoverTerminalVerifierTimeoutCells(context.Background(), repoRoot, matrixPreparation{
		tasks: planTasks, checksums: map[string]string{"Org__Repo-10": harborChecksum},
		environments: map[string]string{"Org__Repo-10": envHash}, arms: []matrixArm{arm},
	}, nil)
	if err != nil || recovered != 1 {
		t.Fatalf("SWE-rebench terminal timeout recovery = (%d, %v), want (1, nil)", recovered, err)
	}
	var saved AttemptResult
	if err := readStudyJSON(armResultPath(arm.StateDir, "Org__Repo-10", 1), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.TaskChecksum != harborChecksum || saved.VerifierOutcome != verifierOutcomeTestTimeout || saved.PrimaryScore() != 0 || saved.F2PTotal != 2 || saved.P2PTotal != 1 {
		t.Fatalf("unexpected recovered SWE-rebench terminal timeout result: %+v", saved)
	}
}

type sweRebenchStudyExecutor struct {
	calls []ExecutionRequest
}

func (executor *sweRebenchStudyExecutor) Execute(_ context.Context, request ExecutionRequest) (AttemptResult, error) {
	executor.calls = append(executor.calls, request)
	if err := writePierExecutionReceipt(request, nil, nil); err != nil {
		return AttemptResult{}, err
	}
	res := makeSWERebenchAttemptResult(request.EventID, request.Task, request.TaskChecksum, request.EnvironmentIdentity, request.Attempt, request.Model, request.Effort, 1.0, 0.25)
	res.F2PPassed, res.F2PTotal, res.P2PPassed, res.P2PTotal = 2, 2, 1, 1
	return res, nil
}

func TestSWERebenchCompletedStudyFastPathInvalidatesOnVerifierChange(t *testing.T) {
	stubHarborTwoTaskRelease(t, "org__repo-1", "org__repo-2")
	origPrepare, origWrapper, origEnvAdapter := prepareBenchmarkTaskSet, sweRebenchPatchVerifierWrapper, slices.Clone(pierTaskEnvironment)
	origPreflight, origVerify, origArch, origRuntime := preflightBenchmark, verifyBenchmarkPier, dockerHostArchitecture, preflightTreatmentRuntime
	t.Cleanup(func() {
		prepareBenchmarkTaskSet, sweRebenchPatchVerifierWrapper, pierTaskEnvironment = origPrepare, origWrapper, origEnvAdapter
		preflightBenchmark, verifyBenchmarkPier, dockerHostArchitecture, preflightTreatmentRuntime = origPreflight, origVerify, origArch, origRuntime
	})
	r := defaultReadiness()
	r.runDocker = func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			return []byte("linux/amd64\n"), nil
		}
		return []byte("ready\n"), nil
	}
	prepareBenchmarkTaskSet = r.prepareBenchmarkTasks
	preflightBenchmark = func([]parsedSelection) error { return nil }
	verifyBenchmarkPier = func(context.Context) error { return nil }
	dockerHostArchitecture = func(context.Context) (string, error) { return "amd64", nil }
	preflightTreatmentRuntime = func(context.Context, ExecutionRequest) error { return nil }

	root := t.TempDir()
	studyPath := writeSWERebenchStudyFiles(t, root, makeSWERebenchSelection("codex/gpt-5.6-sol", "medium", sweRebenchCostSourceEstimatedFromTokens, "codex", "gpt-5.6-sol", "medium", 1))
	writeJSONCredential(t, filepath.Join(root, ".codex", "auth.json"), []byte(`{"token":"fixture"}`))
	installAuthCommandStubs(t, successfulCodexStatusScript(), "")

	exec1 := &sweRebenchStudyExecutor{}
	seeded, err := runStudyWithExecutor(context.Background(), StudyOptions{RepoRoot: root, StudyPath: studyPath}, exec1)
	if err != nil || len(exec1.calls) != 2 || seeded.Completed != 2 || seeded.Missing != 0 {
		t.Fatalf("seed SWE-rebench study failed: calls=%d outcome=%+v err=%v", len(exec1.calls), seeded, err)
	}
	wantContract, err := sweRebenchVerifierContractSHA256()
	if err != nil {
		t.Fatal(err)
	}
	var seededManifest immutableStudyManifest
	if err := readStudyJSON(filepath.Join(benchmarkStateRoot(root, BenchmarkSourceSWERebenchV2), "studies", seeded.StudyID, "study-manifest.json"), &seededManifest); err != nil || seededManifest.VerifierContract != wantContract {
		t.Fatalf("seeded manifest VerifierContract = %q, want %q (err=%v)", seededManifest.VerifierContract, wantContract, err)
	}

	// Unchanged binary reuses completed SWE-rebench study via fast path.
	preflightBenchmark = func([]parsedSelection) error { return fmt.Errorf("unexpected preflight") }
	verifyBenchmarkPier = func(context.Context) error { return fmt.Errorf("unexpected pier verify") }
	reuseExec := &sweRebenchStudyExecutor{}
	reused, err := runStudyWithExecutor(context.Background(), StudyOptions{RepoRoot: root, StudyPath: studyPath}, reuseExec)
	preflightBenchmark = func([]parsedSelection) error { return nil }
	verifyBenchmarkPier = func(context.Context) error { return nil }
	if err != nil || len(reuseExec.calls) != 0 || reused.StudyID != seeded.StudyID {
		t.Fatalf("expected fast-path reuse of %s: study=%s calls=%d err=%v", seeded.StudyID, reused.StudyID, len(reuseExec.calls), err)
	}

	// Mutating sweRebenchPatchVerifierWrapper invalidates the fast path and changes study ID.
	sweRebenchPatchVerifierWrapper = origWrapper + "# wrapper v2\n"
	exec2 := &sweRebenchStudyExecutor{}
	rerunWrapper, err := runStudyWithExecutor(context.Background(), StudyOptions{RepoRoot: root, StudyPath: studyPath}, exec2)
	if err != nil || len(exec2.calls) != 2 || rerunWrapper.StudyID == seeded.StudyID {
		t.Fatalf("wrapper change must invalidate cached study %s: got study=%s calls=%d err=%v", seeded.StudyID, rerunWrapper.StudyID, len(exec2.calls), err)
	}

	// Mutating pierTaskEnvironment also invalidates the fast path and changes study ID.
	pierTaskEnvironment = append(slices.Clone(origEnvAdapter), []byte("\n# env adapter v2\n")...)
	exec3 := &sweRebenchStudyExecutor{}
	rerunEnv, err := runStudyWithExecutor(context.Background(), StudyOptions{RepoRoot: root, StudyPath: studyPath}, exec3)
	if err != nil || len(exec3.calls) != 2 || rerunEnv.StudyID == seeded.StudyID || rerunEnv.StudyID == rerunWrapper.StudyID {
		t.Fatalf("environment adapter change must invalidate cached studies: got study=%s calls=%d err=%v", rerunEnv.StudyID, len(exec3.calls), err)
	}
}

func TestSWERebenchReadinessCheckResolvesOfflineUVPythonWithoutPATHPython3(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	pythonPath, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.email", "test@example.invalid"},
		{"config", "user.name", "Test"},
		{"config", "commit.gpgSign", "false"},
	} {
		cmd := exec.CommandContext(context.Background(), gitPath, args...) // #nosec G204 -- fixed local git fixture setup.
		cmd.Dir = repo
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("git %v failed: %v\n%s", args, runErr, out)
		}
	}
	// Plant a conflicting .python-version to ensure readiness resolves uv Python
	// from / with --no-config --no-project --no-python-downloads.
	mustWriteFile(t, filepath.Join(repo, ".python-version"), []byte("3.9\n"), 0o600)
	for _, args := range [][]string{{"add", ".python-version"}, {"commit", "-qm", "init"}} {
		cmd := exec.CommandContext(context.Background(), gitPath, args...) // #nosec G204 -- fixed local git fixture setup.
		cmd.Dir = repo
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("git %v failed: %v\n%s", args, runErr, out)
		}
	}

	readinessScript := filepath.Join(tmp, "readiness.sh")
	mustWriteFile(t, readinessScript, []byte(sweRebenchReadinessCheck), 0o700)

	t.Run("uv offline fallback passes without python3 on PATH", func(t *testing.T) {
		binDir := filepath.Join(tmp, "bin-uv-only")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
			t.Fatal(err)
		}
		uvLog := filepath.Join(tmp, "uv-call.log")
		uvStub := fmt.Sprintf("#!%s\nprintf '%%s|%%s\\n' \"$PWD\" \"$*\" > %q\nif [ \"$PWD\" = \"/\" ] && [ \"$*\" = \"--no-cache python find --no-config --no-project --no-python-downloads 3\" ]; then\n  printf '%%s\\n' %q\n  exit 0\nfi\nexit 1\n", bashPath, uvLog, pythonPath)
		mustWriteFile(t, filepath.Join(binDir, "uv"), []byte(uvStub), 0o700)
		poisonDir := filepath.Join(tmp, "poison-py")
		if err := os.MkdirAll(poisonDir, 0o700); err != nil {
			t.Fatal(err)
		}
		mustWriteFile(t, filepath.Join(poisonDir, "json.py"), []byte("raise RuntimeError('poisoned PYTHONPATH')\n"), 0o600)

		cmd := exec.CommandContext(context.Background(), bashPath, readinessScript) // #nosec G204 -- executes embedded readiness script in test sandbox.
		cmd.Dir = repo
		cmd.Env = []string{"PATH=" + binDir, "HOME=" + tmp, "PYTHONPATH=" + poisonDir}
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("readiness script failed with offline uv fallback: %v\n%s", runErr, out)
		}
		logged, readErr := os.ReadFile(uvLog) // #nosec G304 -- test-owned log file.
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.TrimSpace(string(logged)) != "/|--no-cache python find --no-config --no-project --no-python-downloads 3" {
			t.Fatalf("unexpected uv invocation: %q", string(logged))
		}
		if _, statErr := os.Stat(filepath.Join(binDir, "python3")); !os.IsNotExist(statErr) {
			t.Fatalf("readiness check must not create python3 on PATH: %v", statErr)
		}
	})

	t.Run("missing both python3 and offline uv python fails loudly", func(t *testing.T) {
		binDir := filepath.Join(tmp, "bin-no-python")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
			t.Fatal(err)
		}
		mustWriteFile(t, filepath.Join(binDir, "uv"), []byte("#!"+bashPath+"\nexit 1\n"), 0o700)

		cmd := exec.CommandContext(context.Background(), bashPath, readinessScript) // #nosec G204 -- executes embedded readiness script in test sandbox.
		cmd.Dir = repo
		cmd.Env = []string{"PATH=" + binDir, "HOME=" + tmp}
		out, runErr := cmd.CombinedOutput()
		if runErr == nil || !strings.Contains(string(out), "python3 (or an offline uv-managed Python 3) is required in task container") {
			t.Fatalf("expected explicit python3/uv readiness failure, got err=%v output=%q", runErr, string(out))
		}
	})

	t.Run("system python3 on PATH passes without uv", func(t *testing.T) {
		binDir := filepath.Join(tmp, "bin-sys-python")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(pythonPath, filepath.Join(binDir, "python3")); err != nil {
			t.Fatal(err)
		}

		cmd := exec.CommandContext(context.Background(), bashPath, readinessScript) // #nosec G204 -- executes embedded readiness script in test sandbox.
		cmd.Dir = repo
		cmd.Env = []string{"PATH=" + binDir, "HOME=" + tmp}
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("readiness script failed with system python3: %v\n%s", runErr, out)
		}
	})
}

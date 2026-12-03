package benchmark

import (
	"context"
	"encoding/json"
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
)

// Exact SHA-256 of internal/benchmark/assets/pier_agent_layer.py at b56a3f22
// before SWE-rebench V2 support. Keeping this hash unchanged guarantees that
// existing DeepSWE study/arm/cell caches remain reusable after upgrade.
const preChangeDeepSWEAdapterSHA256 = "e26d4250796c4d37239cd08e335ed9ed112950861bbe59162c10d30099c6975b"

func writeSWERebenchTaskFixture(t *testing.T, tasksDir, taskID, imageDigest string) {
	t.Helper()
	taskDir := filepath.Join(tasksDir, taskID)
	for _, sub := range []string{"environment", "tests"} {
		if err := os.MkdirAll(filepath.Join(taskDir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"task.toml":              "version = \"1.0\"\nschema_version = \"1.3\"\n\n[verifier]\ntimeout_sec = 900.0\n\n[agent]\ntimeout_sec = 1800.0\n\n[environment]\nbuild_timeout_sec = 600.0\nnetwork_mode = \"public\"\n",
		"instruction.md":         "Fix the failing behavior in " + taskID + ".\n",
		"environment/Dockerfile": "FROM docker.io/swerebenchv2/" + strings.ToLower(taskID) + ":latest@sha256:" + imageDigest + "\n",
		"tests/test.sh":          "#!/bin/bash\nset -euo pipefail\necho 1 > /logs/verifier/reward.txt\n",
		"tests/config.json":      `{"FAIL_TO_PASS":["test_a","test_b"],"PASS_TO_PASS":["test_c"]}`,
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(taskDir, rel), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if rel == "tests/test.sh" {
			if err := os.Chmod(filepath.Join(taskDir, rel), 0o700); err != nil { // #nosec G302 -- test fixture executable verifier script.
				t.Fatal(err)
			}
		}
	}
}

func makeSWERebenchSelection(model, reasoning, costSource, configID, pubModel, pubReasoning string, reps int) matrixSelection {
	var sel matrixSelection
	sel.Schema = sweRebenchSelectionSchema
	sel.SchemaVersion = sweRebenchSelectionSchemaVersion
	sel.Dataset = SWERebenchV2Dataset
	sel.Snapshot.URL = SWERebenchV2TrajectoriesSourceURL
	sel.Snapshot.SHA256 = strings.Repeat("a", 64)
	sel.Selector.Model = model
	sel.Selector.Reasoning = reasoning
	sel.Selector.BudgetUSD = 50
	sel.Selector.IterationsPerTask = reps
	sel.Selector.CostSource = costSource
	sel.EstimatedPublishedSpendUSD = float64(reps) * 3.0
	for index, taskID := range []string{"org__repo-1", "org__repo-2"} {
		task := matrixSelectionTask{
			ID:                   taskID,
			Repetitions:          reps,
			Weight:               0.5,
			PublishedMeanCostUSD: 1.5,
			PublishedVariance: &matrixPublishedTaskVariance{
				ConfigurationID:     configID,
				PublishedModel:      pubModel,
				PublishedReasoning:  pubReasoning,
				SampleSize:          5,
				SampleVariance:      0.1 + 0.05*float64(index),
				VarianceEstimator:   publishedVarianceEstimator,
				VarianceDenominator: publishedVarianceDenominator,
			},
		}
		task.Calibration.Intercept = 0.2
		task.Calibration.Slope = 0.6
		sel.Tasks = append(sel.Tasks, task)
	}
	return sel
}

func writeSWERebenchStudyAttempt(t *testing.T, arm matrixArm, task string, attempt int, checksum, envID string, resolvedVal, cost float64) {
	t.Helper()
	now := time.Now().UTC()
	duration := 10.0
	result := AttemptResult{
		SchemaVersion:         StorageSchemaVersion,
		BenchmarkSource:       BenchmarkSourceSWERebenchV2,
		EventID:               strings.Repeat("e", 32),
		Attempt:               attempt,
		Task:                  task,
		Status:                statusSuccess,
		Resolved:              float64Pointer(resolvedVal),
		Reward:                resolvedVal,
		F2PPassed:             int(resolvedVal),
		F2PTotal:              1,
		F2PScore:              resolvedVal,
		PartialScore:          resolvedVal,
		CostUSD:               &cost,
		CostKind:              costKindProviderReported,
		DurationSeconds:       &duration,
		TaskChecksum:          checksum,
		EnvironmentIdentity:   envID,
		StartedAt:             now,
		FinishedAt:            now,
		Provider:              arm.Loaded.Model.Adapter,
		PublishedModel:        arm.Loaded.Model.PublishedIdentifier,
		RuntimeModel:          arm.Loaded.Model.RuntimeIdentifier,
		ReasoningEffort:       arm.Loaded.Effort,
		ProviderClientVersion: arm.Loaded.Model.ProviderClientVersion,
		DispatchConformant:    true,
		InvocationCount:       1,
	}
	path := armResultPath(arm.StateDir, task, attempt)
	if err := writeJSON(path, result); err != nil {
		t.Fatal(err)
	}
	receipt := pierExecutionReceipt{
		SchemaVersion:       pierExecutionReceiptSchema,
		EventID:             result.EventID,
		Attempt:             attempt,
		Task:                task,
		TaskChecksum:        checksum,
		EnvironmentIdentity: envID,
		Arm:                 arm.Mode,
		RuntimeModel:        arm.Loaded.Model.RuntimeIdentifier,
		ReasoningEffort:     arm.Loaded.Effort,
		CompletedAt:         now,
		Succeeded:           true,
		CleanupSucceeded:    true,
		TreatmentHash:       bundleManifestHash(arm.Bundle),
	}
	if err := writeJSON(filepath.Join(filepath.Dir(path), "artifacts", result.EventID, "execution-receipt.json"), receipt); err != nil {
		t.Fatal(err)
	}
}

func TestDeepSWEPreChangeAdapterIdentityAndStudyCacheReuse(t *testing.T) {
	deepAdapterHash, err := embeddedPierAdapterSHA256()
	if err != nil {
		t.Fatal(err)
	}
	if deepAdapterHash != preChangeDeepSWEAdapterSHA256 {
		t.Fatalf("DeepSWE adapter SHA-256 drifted: got %s, want pre-change %s", deepAdapterHash, preChangeDeepSWEAdapterSHA256)
	}
	sweAdapterHash, err := embeddedPierAdapterSHA256ForSource(BenchmarkSourceSWERebenchV2)
	if err != nil {
		t.Fatal(err)
	}
	if sweAdapterHash == preChangeDeepSWEAdapterSHA256 {
		t.Fatal("SWE-rebench adapter must have a distinct identity from DeepSWE adapter")
	}

	// Verify a pre-change DeepSWE study cache is reused through RunStudy with zero new execution.
	root := t.TempDir()
	writeBareStudy(t, root, "luna", "low")
	writeJSONCredential(t, filepath.Join(root, ".codex", "auth.json"), []byte(`{"token":"fixture"}`))
	installAuthCommandStubs(t, successfulCodexStatusScript(), "")
	stubStudyInfrastructure(t, root)

	seeded, err := RunStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")}, &studyWorkflowExecutor{})
	if err != nil {
		t.Fatalf("seed DeepSWE study: %v", err)
	}
	var manifest immutableStudyManifest
	if err := readStudyJSON(filepath.Join(root, ".agent-layer", "state", "benchmarks", "deepswe", "studies", seeded.StudyID, "study-manifest.json"), &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Arms) != 1 || manifest.Arms[0].Adapter != preChangeDeepSWEAdapterSHA256 {
		t.Fatalf("manifest recorded adapter %+v, want %s", manifest.Arms, preChangeDeepSWEAdapterSHA256)
	}

	// Re-open the cached study through RunStudy with all execution/preflight hooks forbidden.
	preflightBenchmark = func([]parsedSelection) error { return fmt.Errorf("unexpected preflight") }
	verifyBenchmarkPier = func(context.Context) error { return fmt.Errorf("unexpected pier verification") }
	prepareBenchmarkTaskSet = func(context.Context, string, []benchmarkPlanTask) (map[string]string, map[string]string, error) {
		return nil, nil, fmt.Errorf("unexpected task preparation")
	}
	if err := os.Remove(filepath.Join(root, ".codex", "auth.json")); err != nil {
		t.Fatal(err)
	}
	reuseExec := &studyWorkflowExecutor{}
	reused, err := RunStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")}, reuseExec)
	if err != nil {
		t.Fatalf("cached pre-change DeepSWE study was not reused: %v", err)
	}
	if len(reuseExec.calls) != 0 || reused.StudyID != seeded.StudyID || reused.Completed != 2 || reused.Missing != 0 {
		t.Fatalf("unexpected reused study outcome: calls=%d outcome=%+v", len(reuseExec.calls), reused)
	}
}

func TestSWERebenchSelectionValidationAndDeepSWEIsolation(t *testing.T) {
	published := makeSWERebenchSelection("codex/gpt-5.6-sol", "medium", sweRebenchCostSourcePublished, "codex", "gpt-5.6-sol", "medium", 2)
	raw, err := json.Marshal(published)
	if err != nil {
		t.Fatal(err)
	}
	loaded, id, err := loadMatrixSelection("", raw)
	if err != nil {
		t.Fatalf("expected valid published SWE-rebench selection: %v", err)
	}
	if loaded.benchmarkSource() != BenchmarkSourceSWERebenchV2 || loaded.benchmarkDataset() != SWERebenchV2Dataset || !loaded.supportsPublishedProxy() || len(id) != 64 {
		t.Fatalf("unexpected loaded metadata: source=%q dataset=%q id=%q", loaded.benchmarkSource(), loaded.benchmarkDataset(), id)
	}

	// Token-estimated Grok selection with n/a -> none reasoning and 5 repetitions.
	grok := makeSWERebenchSelection("grok/grok-4.5", "none", sweRebenchCostSourceEstimatedFromTokens, "grok-4.5", "grok-4.5", "n/a", 5)
	grokRaw, _ := json.Marshal(grok)
	if _, _, err := loadMatrixSelection("", grokRaw); err != nil {
		t.Fatalf("expected valid Grok SWE-rebench selection: %v", err)
	}

	// StudyBenchmarkSource detects swe-rebench-v2 from study.toml.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "selection.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	studyPath := filepath.Join(dir, "study.toml")
	if err := os.WriteFile(studyPath, []byte("selection = \"selection.json\"\n[[experiments]]\nname = \"bare\"\nmodel = \"codex/gpt-5.6-sol\"\nreasoning = \"medium\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	source, dataset, err := StudyBenchmarkSource(studyPath)
	if err != nil || source != BenchmarkSourceSWERebenchV2 || dataset != SWERebenchV2Dataset {
		t.Fatalf("StudyBenchmarkSource = (%q, %q, %v), want (%q, %q, nil)", source, dataset, err, BenchmarkSourceSWERebenchV2, SWERebenchV2Dataset)
	}

	// Reject invalid SWE-rebench variants.
	cases := []struct {
		name   string
		mutate func(*matrixSelection)
	}{
		{"wrong dataset", func(s *matrixSelection) { s.Dataset = "other/dataset@v1" }},
		{"wrong snapshot url", func(s *matrixSelection) { s.Snapshot.URL = DeepSWETrialsSourceURL }},
		{"invalid costSource", func(s *matrixSelection) { s.Selector.CostSource = "guessed" }},
		{"six repetitions", func(s *matrixSelection) {
			s.Selector.IterationsPerTask = 6
			s.EstimatedPublishedSpendUSD = 18
			for i := range s.Tasks {
				s.Tasks[i].Repetitions = 6
			}
		}},
		{"mixed configurationId", func(s *matrixSelection) { s.Tasks[1].PublishedVariance.ConfigurationID = "other-config" }},
		{"model mismatch", func(s *matrixSelection) { s.Tasks[0].PublishedVariance.PublishedModel = "gemini-3.5-flash" }},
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

	// DeepSWE selection must reject SWE-rebench-only fields.
	deep := makeSWERebenchSelection("gpt-5-6-luna", "low", "", "gpt-5-6-luna::low", "gpt-5-6-luna", "low", 1)
	deep.Schema = matrixSelectionSchema
	deep.SchemaVersion = matrixSelectionSchemaVersion
	deep.Snapshot.URL = DeepSWETrialsSourceURL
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
const fs = require("node:fs");
const mod = require("./scripts/swe-rebench-deltaselect.js");
const pricing = mod.parsePricingYaml(fs.readFileSync(mod.DEFAULT_PRICING_PATH, "utf8"));
function makeRows(pubNonClaude) {
  const cfgs = [
    { id: "codex", model: "gpt-5.6-sol", scaffold: "codex", company: "OpenAI", reasoning: "medium", bias: 0.8 },
    { id: "grok-4.5", model: "grok-4.5", scaffold: "swelike", company: "xAI", reasoning: null, bias: 0.55 },
    { id: "claude-code", model: "claude-fable-5", scaffold: "claude-code", company: "Anthropic", reasoning: "high", bias: 0.9 },
    { id: "unpriced", model: "glm-5.2", scaffold: "swelike", company: "Z.ai", reasoning: null, bias: 0.2 },
  ];
  const tasks = ["Org__Repo-1", "Org__Repo-2", "Org__Repo-3"];
  const rows = [];
  for (let ti = 0; ti < tasks.length; ti++) {
    for (let ci = 0; ci < cfgs.length; ci++) {
      const c = cfgs[ci];
      for (let r = 0; r < 5; r++) {
        const resolved = ((r + 0.5) / 5 <= Math.max(0.05, Math.min(0.95, c.bias - 0.1 * ti + (ci === 1 && ti === 1 ? 0.15 : 0)))) ? 1 : 0;
        const isPub = c.id === "claude-code" || (pubNonClaude && c.id !== "unpriced");
        rows.push({
          trajectory_id: c.id + "__" + r + "__" + tasks[ti],
          instance_id: tasks[ti], repo: "Org/Repo", programming_language: "Go",
          agent_config_id: c.id, canonical_model: c.model, company: c.company,
          scaffold: c.scaffold, reasoning_effort: c.reasoning, run_index: r, resolved,
          cost_usd: isPub ? (1.2 + 0.1 * r + 0.2 * ti) : null,
          tokens: c.id === "unpriced" ? null : { input: 500000 + r * 5000, cached_input: 400000, cache_creation: null, output: 6000, total: 506000 + r * 5000 },
        });
      }
    }
  }
  return rows;
}
const prov = { sourceSha256: "a".repeat(64), pricingSha256: "b".repeat(64), retrievedAt: "2026-12-03T00:00:00.000Z" };
const estSnap = mod.buildSWERebenchSnapshot(makeRows(false), pricing, prov, { validatePinnedPopulation: false });
const pubSnap = mod.buildSWERebenchSnapshot(makeRows(true), pricing, prov, { validatePinnedPopulation: false });
const out = [
  mod.buildSWERebenchSelection(estSnap, { configId: "codex", budgetUsd: 100, repetitions: 2 }).document,
  mod.buildSWERebenchSelection(estSnap, { configId: "grok-4.5", budgetUsd: 100, repetitions: 3 }).document,
  mod.buildSWERebenchSelection(pubSnap, { configId: "codex", budgetUsd: 100, repetitions: 2 }).document,
  mod.buildSWERebenchSelection(pubSnap, { configId: "grok-4.5", budgetUsd: 100, repetitions: 2 }).document,
];
process.stdout.write(JSON.stringify(out));
`
	cmd := exec.CommandContext(context.Background(), "node", "-e", script) // #nosec G204 -- invokes checked-in repo selector script.
	cmd.Dir = filepath.Join("..", "..")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("JS selector execution failed: %v\n%s", err, output)
	}
	var selections []json.RawMessage
	if err := json.Unmarshal(output, &selections); err != nil {
		t.Fatalf("decode JS selections: %v", err)
	}
	if len(selections) != 4 {
		t.Fatalf("got %d selections, want 4", len(selections))
	}
	wantCostSources := []string{
		sweRebenchCostSourceEstimatedFromTokens,
		sweRebenchCostSourceEstimatedFromTokens,
		sweRebenchCostSourcePublished,
		sweRebenchCostSourcePublished,
	}
	for index, raw := range selections {
		loaded, id, err := loadMatrixSelection("", raw)
		if err != nil {
			t.Fatalf("Go loadMatrixSelection rejected JS selection #%d: %v\n%s", index, err, raw)
		}
		if loaded.Selector.CostSource != wantCostSources[index] || len(id) != 64 {
			t.Fatalf("selection #%d: costSource=%q want %q, id=%q", index, loaded.Selector.CostSource, wantCostSources[index], id)
		}
	}
}

func TestEnsurePinnedHarborDatasetEnforcesReleaseDigestAndDetectsTampering(t *testing.T) {
	origDownload := runHarborDownloadCommand
	origSpec := sweRebenchReleaseSpec
	t.Cleanup(func() {
		runHarborDownloadCommand = origDownload
		sweRebenchReleaseSpec = origSpec
	})

	// Build a 2-task fixture once to compute its exact expected release digest.
	digestA := strings.Repeat("1", 64)
	digestB := strings.Repeat("2", 64)
	refDir := filepath.Join(t.TempDir(), "tasks")
	if err := os.MkdirAll(refDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSWERebenchTaskFixture(t, refDir, "Org__Repo-10", digestA)
	writeSWERebenchTaskFixture(t, refDir, "alpha__beta-2", digestB)
	refChecksums, err := computeHarborTaskChecksums(refDir)
	if err != nil {
		t.Fatal(err)
	}
	expectedDigest := computeHarborReleaseDigest(refChecksums)
	sweRebenchReleaseSpec = harborReleaseSpec{taskCount: 2, releaseDigest: expectedDigest}

	// Incomplete export (1 of 2 tasks) must be rejected BEFORE cache promotion.
	incompleteRepo := t.TempDir()
	runHarborDownloadCommand = func(_ context.Context, _, outputDir string) ([]byte, error) {
		exportRoot := filepath.Join(outputDir, SWERebenchV2DatasetName)
		if err := os.MkdirAll(exportRoot, 0o700); err != nil {
			return nil, err
		}
		writeSWERebenchTaskFixture(t, exportRoot, "Org__Repo-10", digestA)
		return []byte("partial"), nil
	}
	if _, err := ensurePinnedHarborDataset(context.Background(), incompleteRepo, SWERebenchV2Dataset); err == nil {
		t.Fatal("expected incomplete Harbor export to be rejected before promotion")
	}
	if _, statErr := os.Stat(harborDatasetCacheDir(incompleteRepo, SWERebenchV2Dataset)); !os.IsNotExist(statErr) {
		t.Fatalf("rejected Harbor export must not occupy cache dir: %v", statErr)
	}

	// Complete export matching pinned digest succeeds and reuses cache.
	downloads := 0
	runHarborDownloadCommand = func(_ context.Context, _, outputDir string) ([]byte, error) {
		downloads++
		exportRoot := filepath.Join(outputDir, SWERebenchV2DatasetName)
		if err := os.MkdirAll(exportRoot, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(exportRoot, "README.md"), []byte("# dataset\n"), 0o600); err != nil {
			return nil, err
		}
		writeSWERebenchTaskFixture(t, exportRoot, "Org__Repo-10", digestA)
		writeSWERebenchTaskFixture(t, exportRoot, "alpha__beta-2", digestB)
		return []byte("downloaded"), nil
	}
	repo := t.TempDir()
	root1, err := ensurePinnedHarborDataset(context.Background(), repo, SWERebenchV2Dataset)
	if err != nil {
		t.Fatalf("initial Harbor download failed: %v", err)
	}
	root2, err := ensurePinnedHarborDataset(context.Background(), repo, SWERebenchV2Dataset)
	if err != nil || root1 != root2 || downloads != 1 {
		t.Fatalf("expected cache reuse on second call: root1=%q root2=%q downloads=%d err=%v", root1, root2, downloads, err)
	}

	tasks, err := listPinnedHarborTasks(root1, SWERebenchV2Dataset)
	if err != nil || len(tasks) != 2 || tasks[0].ID != "Org__Repo-10" || tasks[1].ID != "alpha__beta-2" {
		t.Fatalf("unexpected Harbor task list: %+v err=%v", tasks, err)
	}

	readiness, err := loadSWERebenchTaskReadiness(root1, "Org__Repo-10")
	if err != nil {
		t.Fatalf("loadSWERebenchTaskReadiness failed: %v", err)
	}
	wantImage := "docker.io/swerebenchv2/org__repo-10:latest@sha256:" + digestA
	if readiness.pinnedImage != wantImage || readiness.agentImage != wantImage {
		t.Fatalf("unexpected readiness pinned image: %+v", readiness)
	}

	// SWE-rebench task.toml omits verifier.environment.build_timeout_sec cleanly.
	timeouts, err := loadBenchmarkTaskTimeoutsForSource(BenchmarkSourceSWERebenchV2, root1, "Org__Repo-10", 1.0)
	wantEnv := time.Duration(pierEnvironmentAttempts*600*float64(time.Second)) + pierRetryBackoff + pierAgentSetupTimeout
	if err != nil || timeouts.Provider != 1800*time.Second || timeouts.Verifier != 900*time.Second || timeouts.Environment != wantEnv {
		t.Fatalf("unexpected SWE-rebench timeouts: %+v err=%v", timeouts, err)
	}

	// Pier compose project normalization trims trailing _/- at the 32-char boundary like Pier 0.3.1.
	longTask := "microsoft__typescript_compiler__-9999999"
	project, err := validatePierComposeProject("microsoft__typescript_compiler__Ab12Cd3", longTask)
	if err != nil || project != "microsoft__typescript_compiler__ab12cd3" {
		t.Fatalf("validatePierComposeProject = (%q, %v)", project, err)
	}

	// Mutating cached task tree triggers release-digest tamper detection.
	if err := os.WriteFile(filepath.Join(root1, "tasks", "Org__Repo-10", "tests", "test.sh"), []byte("#!/bin/bash\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ensurePinnedHarborDataset(context.Background(), repo, SWERebenchV2Dataset); err == nil {
		t.Fatal("expected tampered cached Harbor dataset to fail checksum verification")
	}

	// parseSWERebenchTaskImage rejects unpinned FROM tags.
	badDockerfile := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(badDockerfile, []byte("FROM docker.io/swerebenchv2/foo:latest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := parseSWERebenchTaskImage(badDockerfile); err == nil {
		t.Fatal("expected unpinned Dockerfile image to fail")
	}
}

func TestSWERebenchTreatmentAndSeparateVerifierStaging(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".codex", "auth.json"), []byte(`{"token":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	req := ExecutionRequest{
		RepoRoot:        repo,
		BenchmarkSource: BenchmarkSourceSWERebenchV2,
		Dataset:         SWERebenchV2Dataset,
		Arm:             ArmBaseline,
		Model:           Model{Adapter: adapterCodex, RuntimeIdentifier: "openai/gpt-5.6-sol", ProviderClientVersion: ExplicitCodexClientVersion},
		Effort:          effortMedium,
		Task:            "Org__Repo-10",
	}
	args, err := treatmentPierArguments(req)
	if err != nil {
		t.Fatalf("treatmentPierArguments failed: %v", err)
	}
	if strings.Contains(strings.Join(args, " "), "--agent-env PATH=") {
		t.Fatalf("SWE-rebench must not clobber container PATH: %v", args)
	}
	if !slices.Contains(args, "pier_agent_layer_swerebench:AgentLayerSWERebenchCodex") || !slices.Contains(args, "remote_workspace=auto") {
		t.Fatalf("unexpected SWE-rebench treatment args: %v", args)
	}

	// DeepSWE preserves original adapter import path and PATH override.
	deepReq := req
	deepReq.BenchmarkSource = BenchmarkSourceDeepSWE
	deepReq.Dataset = ""
	deepArgs, err := treatmentPierArguments(deepReq)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(deepArgs, "pier_agent_layer:AgentLayerCodex") || !strings.Contains(strings.Join(deepArgs, " "), "--agent-env PATH=") {
		t.Fatalf("DeepSWE treatment arguments drifted: %v", deepArgs)
	}

	// SWE-rebench task staging enforces separate-container patch-only verifier and deterministic checksum.
	datasetRoot := t.TempDir()
	writeSWERebenchTaskFixture(t, filepath.Join(datasetRoot, "tasks"), "Org__Repo-10", strings.Repeat("3", 64))
	stage1, stage2 := t.TempDir(), t.TempDir()
	tasksRoot1, checksum1, envArgs1, err := prepareTaskExecutionForSource(BenchmarkSourceSWERebenchV2, datasetRoot, "Org__Repo-10", stage1)
	if err != nil {
		t.Fatalf("prepareTaskExecutionForSource failed: %v", err)
	}
	_, checksum2, _, err := prepareTaskExecutionForSource(BenchmarkSourceSWERebenchV2, datasetRoot, "Org__Repo-10", stage2)
	if err != nil || checksum1 == "" || checksum1 != checksum2 {
		t.Fatalf("staged SWE-rebench task checksum must be deterministic across grading and replay: %q vs %q err=%v", checksum1, checksum2, err)
	}
	stagedTask := filepath.Join(tasksRoot1, "Org__Repo-10")
	for _, want := range []string{
		"enforce_egress_lockdown=true",
		"isolate_agent_verifier_dir=true",
		"verifier_source_root=" + filepath.Join(stagedTask, "tests"),
	} {
		if !slices.Contains(envArgs1, want) {
			t.Fatalf("expected %q in SWE-rebench env args: %v", want, envArgs1)
		}
	}
	if strings.Contains(strings.Join(envArgs1, " "), "verifier_context=") {
		t.Fatalf("SWE-rebench prebuilt separate verifier must not pass verifier_context: %v", envArgs1)
	}
	rawTOML, err := os.ReadFile(filepath.Join(stagedTask, taskTOMLFile)) // #nosec G304 -- test reads staged task.toml.
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(rawTOML, &parsed); err != nil {
		t.Fatal(err)
	}
	verifierCfg, _ := parsed["verifier"].(map[string]any)
	envCfg, _ := parsed["environment"].(map[string]any)
	if verifierCfg["environment_mode"] != "separate" || verifierCfg["network_mode"] != "no-network" || envCfg["network_mode"] != "no-network" {
		t.Fatalf("staged task.toml did not enforce separate no-network verifier: %+v", parsed)
	}
	wrapperBytes, err := os.ReadFile(filepath.Join(stagedTask, "tests", "test.sh")) // #nosec G304 -- test reads staged wrapper.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wrapperBytes), "/logs/artifacts/model.patch") || !strings.Contains(string(wrapperBytes), "/tests/upstream_test.sh") {
		t.Fatalf("unexpected verifier wrapper: %s", wrapperBytes)
	}
	if _, err := os.Stat(filepath.Join(stagedTask, "tests", "upstream_test.sh")); err != nil {
		t.Fatalf("upstream_test.sh missing: %v", err)
	}
}

func TestSWERebenchVerifierNormalizationAndBinaryStudyReport(t *testing.T) {
	// 1. Verifier normalization with report.json + reward.txt.
	stage := t.TempDir()
	verifierDir := filepath.Join(stage, "jobs", "run-1", "task-1", "verifier")
	if err := os.MkdirAll(verifierDir, 0o700); err != nil {
		t.Fatal(err)
	}
	reportJSON := `{"resolved":true,"fail_to_pass":{"t1":"PASSED","t2":"PASSED"},"pass_to_pass":{"p1":"PASSED","p2":"NOT_FOUND","p3":"PASSED"}}`
	if err := os.WriteFile(filepath.Join(verifierDir, "report.json"), []byte(reportJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	var raw pierTaskResult
	if err := json.Unmarshal([]byte(`{"verifier_result":{"rewards":{"reward":1}}}`), &raw); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	cost, dur := 1.25, 42.0
	res := AttemptResult{
		SchemaVersion:         StorageSchemaVersion,
		BenchmarkSource:       BenchmarkSourceSWERebenchV2,
		EventID:               strings.Repeat("a", 32),
		Task:                  "Org__Repo-10",
		TaskChecksum:          strings.Repeat("4", 64),
		Attempt:               1,
		Provider:              adapterCodex,
		PublishedModel:        "codex/gpt-5.6-sol",
		RuntimeModel:          "openai/gpt-5.6-sol",
		ReasoningEffort:       effortMedium,
		ProviderClientVersion: ExplicitCodexClientVersion,
		Status:                statusSuccess,
		StartedAt:             now,
		FinishedAt:            now,
		DurationSeconds:       &dur,
		CostUSD:               &cost,
		CostKind:              costKindProviderReported,
	}
	if err := populateSWERebenchVerifierScores(stage, raw, &res); err != nil {
		t.Fatalf("populateSWERebenchVerifierScores failed: %v", err)
	}
	if err := res.Validate(); err != nil {
		t.Fatalf("normalized SWE-rebench result failed Validate(): %v", err)
	}
	if res.PrimaryScore() != 1.0 || res.F2PPassed != 2 || res.F2PTotal != 2 || res.P2PPassed != 2 || res.P2PTotal != 3 {
		t.Fatalf("unexpected normalized scores: %+v", res)
	}

	// Disagreeing reward.txt vs report.json and non-binary reward fail explicitly.
	raw.VerifierResult.Rewards.Reward = 0
	if err := populateSWERebenchVerifierScores(stage, raw, &res); err == nil {
		t.Fatal("expected reward/report disagreement to fail")
	}
	raw.VerifierResult.Rewards.Reward = 0.5
	if err := populateSWERebenchVerifierScores(stage, raw, &res); err == nil {
		t.Fatal("expected non-binary reward to fail")
	}

	// Missing report.json falls back cleanly to binary reward.txt.
	emptyStage := t.TempDir()
	if err := os.MkdirAll(filepath.Join(emptyStage, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	raw.VerifierResult.Rewards.Reward = 0
	resNoReport := res
	resNoReport.F2PPassed, resNoReport.F2PTotal, resNoReport.F2PScore = 0, 0, 0
	resNoReport.P2PPassed, resNoReport.P2PTotal = 0, 0
	if err := populateSWERebenchVerifierScores(emptyStage, raw, &resNoReport); err != nil {
		t.Fatalf("expected missing report.json fallback to succeed: %v", err)
	}
	if err := resNoReport.Validate(); err != nil || resNoReport.PrimaryScore() != 0 {
		t.Fatalf("fallback result invalid: score=%v err=%v", resNoReport.PrimaryScore(), err)
	}

	// pinnedSWERebenchTaskTestTotals reads tests/config.json after verifying checksum.
	repo := t.TempDir()
	datasetRoot := cachedTaskRootPath(repo, BenchmarkSourceSWERebenchV2, SWERebenchV2Dataset)
	writeSWERebenchTaskFixture(t, filepath.Join(datasetRoot, "tasks"), "Org__Repo-10", strings.Repeat("5", 64))
	checksum, err := TaskTreeChecksum(filepath.Join(datasetRoot, "tasks", "Org__Repo-10"))
	if err != nil {
		t.Fatal(err)
	}
	f2pTotal, p2pTotal, err := pinnedSWERebenchTaskTestTotals(ExecutionRequest{
		RepoRoot:        repo,
		BenchmarkSource: BenchmarkSourceSWERebenchV2,
		Dataset:         SWERebenchV2Dataset,
		Task:            "Org__Repo-10",
		TaskChecksum:    checksum,
	})
	if err != nil || f2pTotal != 2 || p2pTotal != 1 {
		t.Fatalf("pinnedSWERebenchTaskTestTotals = (%d, %d, %v), want (2, 1, nil)", f2pTotal, p2pTotal, err)
	}

	// 2. Binary calibrated StudyReport (1-rep published_proxy + HTML rendering).
	selection := makeSWERebenchSelection("codex/gpt-5.6-sol", "medium", sweRebenchCostSourceEstimatedFromTokens, "codex", "gpt-5.6-sol", "medium", 1)
	model, effort, err := ParseModelSelection("codex/gpt-5.6-sol:medium")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	planTasks := []benchmarkPlanTask{{ID: "org__repo-1", RepetitionsPerArm: 1}, {ID: "org__repo-2", RepetitionsPerArm: 1}}
	arms := []matrixArm{
		matrixArmFixture(root, "bare", ArmBaseline, model, effort, planTasks),
		matrixArmFixture(root, "agent-layer", ArmBaseline, model, effort, planTasks),
	}
	for i := range arms {
		arms[i].ID = strings.Repeat(string(rune('a'+i)), 64)
		arms[i].BenchmarkSource = BenchmarkSourceSWERebenchV2
		arms[i].Dataset = SWERebenchV2Dataset
	}
	checksums := map[string]string{"org__repo-1": strings.Repeat("6", 64), "org__repo-2": strings.Repeat("7", 64)}
	envs := map[string]string{"org__repo-1": "img@sha256:1", "org__repo-2": "img@sha256:2"}
	writeSWERebenchStudyAttempt(t, arms[0], "org__repo-1", 1, checksums["org__repo-1"], envs["org__repo-1"], 0, 1.0)
	writeSWERebenchStudyAttempt(t, arms[0], "org__repo-2", 1, checksums["org__repo-2"], envs["org__repo-2"], 1, 1.0)
	writeSWERebenchStudyAttempt(t, arms[1], "org__repo-1", 1, checksums["org__repo-1"], envs["org__repo-1"], 1, 1.0)
	writeSWERebenchStudyAttempt(t, arms[1], "org__repo-2", 1, checksums["org__repo-2"], envs["org__repo-2"], 1, 1.0)

	study := preparedStudy{
		studyID:     strings.Repeat("8", 64),
		selectionID: strings.Repeat("9", 64),
		selection:   selection,
		experiments: []preparedStudyExperiment{
			{Name: "bare", identity: arms[0].ID, model: model, Reasoning: effort, inputHashes: map[string]string{}},
			{Name: "agent-layer", identity: arms[1].ID, model: model, Reasoning: effort, inputHashes: map[string]string{}},
		},
	}
	prep := matrixPreparation{
		selection:       selection,
		taskConcurrency: 1,
		selectionID:     study.selectionID,
		stateDir:        root,
		checksums:       checksums,
		environments:    envs,
		arms:            arms,
	}
	report, _, htmlPath, err := buildStudyReport(study, prep)
	if err != nil {
		t.Fatalf("buildStudyReport failed: %v", err)
	}
	if report.Selection.BenchmarkSource != BenchmarkSourceSWERebenchV2 || report.Selection.Dataset != SWERebenchV2Dataset {
		t.Fatalf("unexpected report provenance: %+v", report.Selection)
	}
	if math.Abs(*report.Experiments[0].Score-0.50) > 1e-9 || math.Abs(*report.Experiments[1].Score-0.80) > 1e-9 {
		t.Fatalf("unexpected calibrated scores: bare=%v treated=%v", *report.Experiments[0].Score, *report.Experiments[1].Score)
	}
	if report.Experiments[0].Tasks[1].ResolvedMean == nil || *report.Experiments[0].Tasks[1].ResolvedMean != 1.0 {
		t.Fatalf("expected ResolvedMean=1.0 on task 2, got %+v", report.Experiments[0].Tasks[1])
	}
	if len(report.Comparisons) != 1 || !report.Comparisons[0].Available || report.Comparisons[0].InferenceSource != inferenceSourcePublishedProxy {
		t.Fatalf("expected available published_proxy comparison for 1-rep SWE-rebench study, got %+v", report.Comparisons)
	}
	htmlBytes, err := os.ReadFile(htmlPath) // #nosec G304 -- test reads generated report file from temp dir.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(htmlBytes), "SWE-rebench V2") {
		t.Fatal("expected rendered HTML report to label SWE-rebench V2")
	}
}

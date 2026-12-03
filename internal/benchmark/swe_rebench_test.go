package benchmark

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeSWERebenchTaskFixture(t *testing.T, tasksDir, taskID, imageDigest string) {
	t.Helper()
	taskDir := filepath.Join(tasksDir, taskID)
	for _, sub := range []string{"environment", "tests"} {
		if err := os.MkdirAll(filepath.Join(taskDir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"task.toml":              "version = \"1.0\"\nschema_version = \"1.3\"\n\n[verifier]\ntimeout_sec = 900.0\n\n[agent]\ntimeout_sec = 1800.0\n\n[environment]\nbuild_timeout_sec = 600.0\n",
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
		if err := os.WriteFile(filepath.Join(taskDir, rel), []byte(content), mode); err != nil {
			t.Fatal(err)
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

func TestSWERebenchSelectionValidationAndDeepSWEIsolation(t *testing.T) {
	published := makeSWERebenchSelection("claude/claude-fable-5", "high", sweRebenchCostSourcePublished, "claude-code", "claude-fable-5", "high", 2)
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
	if err := os.WriteFile(studyPath, []byte("selection = \"selection.json\"\n[[experiments]]\nname = \"bare\"\nmodel = \"claude/claude-fable-5\"\nreasoning = \"high\"\n"), 0o600); err != nil {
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
		{"model mismatch", func(s *matrixSelection) { s.Tasks[0].PublishedVariance.PublishedModel = "gpt-5.6-sol" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := makeSWERebenchSelection("claude/claude-fable-5", "high", sweRebenchCostSourcePublished, "claude-code", "claude-fable-5", "high", 2)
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

func TestEnsurePinnedHarborDatasetCachesDetectsTamperingAndReadiness(t *testing.T) {
	origDownload := runHarborDownloadCommand
	t.Cleanup(func() { runHarborDownloadCommand = origDownload })

	downloads := 0
	digestA := strings.Repeat("1", 64)
	digestB := strings.Repeat("2", 64)
	runHarborDownloadCommand = func(_ context.Context, dataset, outputDir string) ([]byte, error) {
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
	// First 32 chars = "microsoft__typescript_compiler__" -> trimmed = "microsoft__typescript_compiler".
	project, err := validatePierComposeProject("microsoft__typescript_compiler__Ab12Cd3", longTask)
	if err != nil || project != "microsoft__typescript_compiler__ab12cd3" {
		t.Fatalf("validatePierComposeProject = (%q, %v)", project, err)
	}

	// Mutating cached task tree triggers tamper detection.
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

func TestSWERebenchTreatmentAndStartupArguments(t *testing.T) {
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
	for _, kwarg := range []string{"remote_workspace=auto", "export_model_patch=true", "materialize_submission=true"} {
		if !slices.Contains(args, kwarg) {
			t.Fatalf("expected SWE-rebench kwarg %q in %v", kwarg, args)
		}
	}

	// DeepSWE preserves PATH override and default /app workspace.
	deepReq := req
	deepReq.BenchmarkSource = BenchmarkSourceDeepSWE
	deepReq.Dataset = ""
	deepArgs, err := treatmentPierArguments(deepReq)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(deepArgs, " "), "--agent-env PATH=") || slices.Contains(deepArgs, "remote_workspace=auto") {
		t.Fatalf("DeepSWE treatment arguments drifted: %v", deepArgs)
	}

	// Startup arguments enable egress lockdown and skip DeepSWE separate verifier context.
	datasetRoot := t.TempDir()
	writeSWERebenchTaskFixture(t, filepath.Join(datasetRoot, "tasks"), "Org__Repo-10", strings.Repeat("3", 64))
	envArgs, err := prepareTaskStartupForSource(BenchmarkSourceSWERebenchV2, datasetRoot, "Org__Repo-10", t.TempDir())
	if err != nil {
		t.Fatalf("prepareTaskStartupForSource failed: %v", err)
	}
	if !slices.Contains(envArgs, "enforce_egress_lockdown=true") {
		t.Fatalf("expected enforce_egress_lockdown=true in %v", envArgs)
	}
	if strings.Contains(strings.Join(envArgs, " "), "verifier_context=") {
		t.Fatalf("SWE-rebench must not inject separate DeepSWE verifier_context: %v", envArgs)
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
		Provider:              adapterClaudeCode,
		PublishedModel:        "claude/claude-fable-5",
		RuntimeModel:          "claude-fable-5",
		ReasoningEffort:       effortHigh,
		ProviderClientVersion: ClaudeClientVersion,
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
	selection := makeSWERebenchSelection("claude/claude-fable-5", "high", sweRebenchCostSourcePublished, "claude-code", "claude-fable-5", "high", 1)
	model, effort, err := ParseModelSelection("claude/claude-fable-5:high")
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
	// bare: 0, 1 => calibrated 0.5*(0.2) + 0.5*(0.8) = 0.50; treated: 1, 1 => calibrated 0.80.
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

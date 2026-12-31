package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

const verifierExecTimeoutTraceback = `Traceback:
  File "[PATH]/pier/trial/trial.py", line 373, in _verify_once
    return await self._verify_with_separate_environment(
  File "[PATH]/pier/verifier/verifier.py", line 192, in verify
    await self._environment.exec(
  File "[PATH]/pier/environments/docker/docker.py", line 511, in _run_docker_compose_command
    stdout_bytes, stderr_bytes = await process.communicate()
`

func terminalVerifierTimeoutFixture(t *testing.T) (ExecutionRequest, string) {
	t.Helper()
	request := recoveryRequestFixture(t)
	taskRoot := deepSWEStatePath(request.RepoRoot, "checkouts", DeepSWECommit, "tasks", request.Task)
	mustWriteFile(t, filepath.Join(taskRoot, "instruction.md"), []byte("Implement the task.\n"), 0o600)
	config := `{"f2p_node_ids":["one","two"," ","two","three"],"p2p_node_ids":[]}`
	mustWriteFile(t, filepath.Join(taskRoot, "tests", "config.json"), []byte(config), 0o600)
	checksum, err := TaskTreeChecksum(taskRoot)
	if err != nil {
		t.Fatal(err)
	}
	request.EvidenceDir = filepath.Join(request.EvidenceDir, "arm")
	request.EventID, request.TaskChecksum, request.executionCheckpointed = "terminal-timeout-event", checksum, true
	request.Model, request.Effort = mustParseModel(t, modelGrok45+":low")
	return request, stageTerminalVerifierTimeout(t, request)
}

func stageTerminalVerifierTimeout(t *testing.T, request ExecutionRequest) string {
	t.Helper()
	stage := stageRetainedGrokRun(t, request, filepath.Join(request.RepoRoot, projectpaths.Working))
	resultPath := filepath.Join(stage, "jobs", "one", "result.json")
	result, started := failedPierResult(t, resultPath, map[string]string{
		"exception_type": "VerifierTimeoutError", "exception_message": "timed out", "exception_traceback": verifierExecTimeoutTraceback,
	})
	result["agent_info"].(map[string]any)["version"] = request.Model.ProviderClientVersion
	if request.expectedPierTaskChecksum != "" {
		result["task_name"], result["trial_name"], result["task_checksum"] = request.Task, request.Task+"__Abc1234", request.expectedPierTaskChecksum
	}
	mustWriteJSON(t, resultPath, result)
	mustWriteFile(t, filepath.Join(stage, "jobs", "one", "verifier", "test-stdout.txt"), []byte("running candidate tests\n"), 0o600)
	if err := markPierProviderCompleted(request, started.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := sanitizePierArtifacts(request, stage); err != nil {
		t.Fatal(err)
	}
	return stage
}

func TestTerminalVerifierTestTimeoutRequiresExecutionBoundaryAndRedirectionFile(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	raw, err := readPierTaskResult(stage, request)
	if err != nil {
		t.Fatal(err)
	}
	if terminal, err := terminalVerifierTestTimeout(stage, raw); err != nil || !terminal {
		t.Fatalf("terminal timeout = %t, %v", terminal, err)
	}
	stdout := filepath.Join(stage, "jobs", "one", "verifier", "test-stdout.txt")
	mustWriteFile(t, stdout, nil, 0o600)
	if terminal, err := terminalVerifierTestTimeout(stage, raw); err != nil || !terminal {
		t.Fatalf("empty redirection file terminal timeout = %t, %v", terminal, err)
	}
	mustRemove(t, stdout)
	if terminal, err := terminalVerifierTestTimeout(stage, raw); err != nil || terminal {
		t.Fatalf("missing redirection file terminal timeout = %t, %v", terminal, err)
	}
	mustWriteFile(t, stdout, []byte("running\n"), 0o600)
	raw.ExceptionInfo = []byte(`{"exception_type":"VerifierTimeoutError","exception_traceback":"await env.start(force_build=False)"}`)
	if terminal, err := terminalVerifierTestTimeout(stage, raw); err != nil || terminal {
		t.Fatalf("environment-start timeout = %t, %v", terminal, err)
	}
	raw.ExceptionInfo = []byte(`{"exception_type":"VerifierTimeoutError","exception_traceback":"pier/verifier/verifier.py: await self._environment.download_dir(output_dir)"}`)
	if terminal, err := terminalVerifierTestTimeout(stage, raw); err != nil || terminal {
		t.Fatalf("post-execution download timeout = %t, %v", terminal, err)
	}
}

func TestTerminalVerifierTestTimeoutTreatsMissingExceptionAsNonTerminal(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	raw, err := readPierTaskResult(stage, request)
	if err != nil {
		t.Fatal(err)
	}
	for _, info := range []json.RawMessage{nil, {}, []byte(""), []byte("null"), []byte("  null\n")} {
		raw.ExceptionInfo = info
		if terminal, err := terminalVerifierTestTimeout(stage, raw); err != nil || terminal {
			t.Fatalf("missing exception_info %q = %t, %v", info, terminal, err)
		}
	}
	raw.ExceptionInfo = []byte(`{"exception_type"`)
	if _, err := terminalVerifierTestTimeout(stage, raw); err == nil || !strings.Contains(err.Error(), "decode Pier verifier exception") {
		t.Fatalf("malformed exception_info error = %v", err)
	}
}

func TestNormalizeTerminalVerifierTestTimeoutSurfacesCorruptEvidence(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	if err := os.RemoveAll(filepath.Join(stage, "jobs")); err != nil {
		t.Fatal(err)
	}
	if _, terminal, err := normalizeTerminalVerifierTestTimeout(stage, request); err != nil || terminal {
		t.Fatalf("missing jobs evidence = terminal=%t err=%v", terminal, err)
	}

	request, stage = terminalVerifierTimeoutFixture(t)
	mustRemove(t, filepath.Join(stage, "jobs", "one", "result.json"))
	if _, terminal, err := normalizeTerminalVerifierTestTimeout(stage, request); err != nil || terminal {
		t.Fatalf("missing result evidence = terminal=%t err=%v", terminal, err)
	}

	request, stage = terminalVerifierTimeoutFixture(t)
	mustWriteFile(t, filepath.Join(stage, "jobs", "one", "result.json"), []byte("not-json"), 0o600)
	if _, _, err := normalizeTerminalVerifierTestTimeout(stage, request); err == nil || !strings.Contains(err.Error(), "decode Pier result identity") {
		t.Fatalf("decode error = %v", err)
	}

	request, stage = terminalVerifierTimeoutFixture(t)
	mismatched := request
	mismatched.TaskChecksum = strings.Repeat("0", 64)
	if _, _, err := normalizeTerminalVerifierTestTimeout(stage, mismatched); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("checksum error = %v", err)
	}
}

func TestNormalizeTerminalVerifierTestTimeoutAsExplicitZeroScore(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	result, err := normalizePier(stage, request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != statusSuccess || result.VerifierOutcome != verifierOutcomeTestTimeout ||
		result.F2PTotal != 3 || result.F2PPassed != 0 || result.F2PScore != 0 || result.Reward != 0 ||
		result.CostUSD == nil || *result.CostUSD != .25 {
		t.Fatalf("terminal timeout result = %#v", result)
	}
}

func TestNormalizeInternalGoTestTimeoutAsExplicitZeroScore(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	resultPath := filepath.Join(stage, "jobs", "one", "result.json")
	result := mustReadStudyJSON[map[string]any](t, resultPath)
	result["exception_info"] = nil
	result["verifier_result"] = map[string]any{"rewards": map[string]any{
		"reward": 0, "f2p_total": 3, "f2p_passed": 1, "f2p": 1.0 / 3.0, "partial": 0.25,
	}}
	mustWriteJSON(t, resultPath, result)
	runLog := filepath.Join(stage, "jobs", "one", "verifier", "run.log")
	line := `{"Time":"2026-08-30T04:10:40Z","Action":"output","Package":"example","Test":"TestHangs","Output":"panic: test timed out after 5m0s\n"}` + "\n"
	mustWriteFile(t, runLog, []byte(line), 0o600)

	normalized, err := normalizePier(stage, request)
	if err != nil {
		t.Fatal(err)
	}
	if normalized.Status != statusSuccess || normalized.VerifierOutcome != verifierOutcomeTestTimeout ||
		normalized.F2PTotal != 3 || normalized.F2PPassed != 0 || normalized.F2PScore != 0 ||
		normalized.PartialScore != 0 || normalized.Reward != 0 {
		t.Fatalf("internal timeout result = %#v", normalized)
	}
}

func TestInternalVerifierTimeoutRejectsUnstructuredTimeoutText(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	runLog := filepath.Join(stage, "jobs", "one", "verifier", "run.log")
	mustWriteFile(t, runLog, []byte("panic: test timed out after 5m0s\n"), 0o600)
	if timedOut, err := internalVerifierTestTimeout(stage); err != nil || timedOut {
		t.Fatalf("unstructured timeout = %t, %v", timedOut, err)
	}
	_ = request
}

func TestInternalVerifierTimeoutAcceptsStructuredLineLargerThanScannerLimit(t *testing.T) {
	_, stage := terminalVerifierTimeoutFixture(t)
	runLog := filepath.Join(stage, "jobs", "one", "verifier", "run.log")
	line := `{"Action":"output","Output":"` + strings.Repeat("x", 70*1024) + `"}` + "\n" +
		`{"Action":"output","Output":"panic: test timed out after 5m0s\n"}` + "\n"
	mustWriteFile(t, runLog, []byte(line), 0o600)
	if timedOut, err := internalVerifierTestTimeout(stage); err != nil || !timedOut {
		t.Fatalf("large structured timeout log = %t, %v", timedOut, err)
	}
}

func TestFinalizeTerminalVerifierTestTimeoutIgnoresExpectedPierExitFailure(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	result, durable, err := finalizePierExecution(request, stage, errors.New("pier exited with failed trial"), nil, nil)
	if err != nil || !durable || result.VerifierOutcome != verifierOutcomeTestTimeout {
		t.Fatalf("finalize terminal timeout = %#v durable=%t err=%v", result, durable, err)
	}
	destination := mustArtifactDestination(t, request)
	receipt := mustReadStudyJSON[pierExecutionReceipt](t, filepath.Join(destination, "execution-receipt.json"))
	if !receipt.Succeeded || !receipt.CleanupSucceeded {
		t.Fatalf("terminal timeout receipt = %#v", receipt)
	}
	if _, found, err := matchingPierExecutionCheckpoint(request); err != nil || found {
		t.Fatalf("terminal timeout checkpoint remained: found=%t err=%v", found, err)
	}
}

func TestFinalizeRetainsUnverifiedSubmission(t *testing.T) {
	for _, commandErr := range []error{nil, errors.New("pier exited with failed trial")} {
		request, stage := terminalVerifierTimeoutFixture(t)
		submissionErr := errors.New("exported patch digest mismatch")
		_, durable, err := finalizePierExecution(request, stage, commandErr, nil, submissionErr)
		if durable || !errors.Is(err, submissionErr) {
			t.Fatalf("finalize mismatched patch = durable=%t err=%v", durable, err)
		}
		if _, found, err := matchingPierExecutionCheckpoint(request); err != nil || !found {
			t.Fatalf("submission checkpoint = found=%t err=%v", found, err)
		}
	}
}

func TestRetainedTerminalVerifierTestTimeoutCanonicalizesWithoutReplay(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	checkpoint, found, err := matchingPierExecutionCheckpoint(request)
	if err != nil || !found {
		t.Fatalf("checkpoint = %#v found=%t err=%v", checkpoint, found, err)
	}
	result, err := PierExecutor{runDocker: noDockerResources}.replayVerifier(context.Background(), request, checkpoint)
	if err != nil || result.VerifierOutcome != verifierOutcomeTestTimeout {
		t.Fatalf("canonicalized timeout = %#v err=%v", result, err)
	}
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retained diagnostic stage remained after terminal timeout finalization: %v", err)
	}
	requireNoStagedRun(t, request.RepoRoot, stage, "benchmark-verifier-replay-")
}

func TestVerifierReplayTerminalTestTimeoutFinalizesInsteadOfCheckpointingAgain(t *testing.T) {
	request, providerStage := terminalVerifierTimeoutFixture(t)
	patch, agentDir, original, err := retainedProviderEvidence(providerStage, request)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, found, err := matchingPierExecutionCheckpoint(request)
	if err != nil || !found {
		t.Fatalf("checkpoint = %#v found=%t err=%v", checkpoint, found, err)
	}
	replayStage := writePierStage(t, request.TaskChecksum, .5, 0)
	path := filepath.Join(replayStage, "jobs", "one", "result.json")
	replay, _ := failedPierResult(t, path, map[string]string{
		"exception_type": "VerifierTimeoutError", "exception_traceback": verifierExecTimeoutTraceback,
	})
	mustWriteJSON(t, path, replay)
	mustWriteFile(t, filepath.Join(replayStage, "jobs", "one", "verifier", "test-stdout.txt"), []byte("candidate tests running\n"), 0o600)
	result, err := finalizeVerifierReplayEvidence(replayStage, providerStage, agentDir, patch, original, checkpoint, request)
	if err != nil || result.VerifierOutcome != verifierOutcomeTestTimeout {
		t.Fatalf("terminal replay result = %#v err=%v", result, err)
	}
	destination := mustArtifactDestination(t, request)
	receipt := mustReadStudyJSON[pierExecutionReceipt](t, filepath.Join(destination, "execution-receipt.json"))
	if !receipt.VerifierReplayed || !receipt.Succeeded {
		t.Fatalf("terminal replay receipt = %#v", receipt)
	}
}

func TestCanonicalizedTerminalTimeoutIsSkippedAndNextCellRuns(t *testing.T) {
	request, _ := terminalVerifierTimeoutFixture(t)
	checkpoint, found, err := matchingPierExecutionCheckpoint(request)
	if err != nil || !found {
		t.Fatalf("checkpoint = %#v found=%t err=%v", checkpoint, found, err)
	}
	result, err := PierExecutor{runDocker: noDockerResources}.replayVerifier(context.Background(), request, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	result.InvocationWorkers = 1
	mustWriteJSON(t, armResultPath(request.EvidenceDir, request.Task, request.Attempt), result)
	tasks := []benchmarkPlanTask{{ID: request.Task, RepetitionsPerArm: 1}, {ID: "second-task", RepetitionsPerArm: 1}}
	arm := matrixArmFixture(filepath.Dir(request.EvidenceDir), "resume", request.Arm, request.Model, request.Effort, tasks)
	arm.StateDir = request.EvidenceDir
	executor := &schedulerExecutor{}
	checksums := map[string]string{request.Task: request.TaskChecksum, "second-task": "second-checksum"}
	environments := map[string]string{request.Task: request.EnvironmentIdentity, "second-task": "second-environment"}
	if err := executeMatrix(context.Background(), request.RepoRoot, checksums, environments, []matrixArm{arm}, nil, 1, executor, nil); err != nil {
		t.Fatal(err)
	}
	calls := executor.requests()
	if len(calls) != 1 || calls[0].Task != "second-task" {
		t.Fatalf("resume scheduled %#v", calls)
	}
}

func timeoutRecoveryPreparation(request ExecutionRequest) matrixPreparation {
	tasks := []benchmarkPlanTask{{ID: request.Task, RepetitionsPerArm: 1}}
	arm := matrixArmFixture(filepath.Dir(request.EvidenceDir), "recovery", request.Arm, request.Model, request.Effort, tasks)
	arm.StateDir = request.EvidenceDir
	return matrixPreparation{
		arms: []matrixArm{arm}, tasks: tasks,
		checksums:    map[string]string{request.Task: request.TaskChecksum},
		environments: map[string]string{request.Task: request.EnvironmentIdentity},
	}
}

func TestRecoveryOnlyCanonicalizesTerminalTimeoutWithoutSchedulingExecution(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	datasets := defaultPinnedDatasets()
	checkout := filepath.Join(t.TempDir(), "checkout")
	if err := os.Rename(datasets.cachedTaskRootPath(request.RepoRoot, BenchmarkSourceDeepSWE, ""), checkout); err != nil {
		t.Fatal(err)
	}
	datasets.preparedDeepSWE = checkout
	checks := studyChecks{datasets: datasets, replayVerifier: PierExecutor{runDocker: noDockerResources}.replayVerifier}
	recovered, err := checks.recoverTerminalVerifierTimeoutCells(context.Background(), request.RepoRoot, timeoutRecoveryPreparation(request), nil)
	if err != nil || recovered != 1 {
		t.Fatalf("recovery-only result = %d, %v", recovered, err)
	}
	result := mustReadStudyJSON[AttemptResult](t, armResultPath(request.EvidenceDir, request.Task, 1))
	if result.VerifierOutcome != verifierOutcomeTestTimeout || result.F2PTotal != 3 {
		t.Fatalf("recovered result = %#v", result)
	}
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovery-only left retained staging directory: %v", err)
	}
	requireNoStagedRun(t, request.RepoRoot, stage, "benchmark-verifier-replay-")
}

func TestRecoveryOnlySkipsUnclassifiedVerifierTimeout(t *testing.T) {
	request, stage := retainedVerifierFailureFixture(t, "VerifierTimeoutError")
	recovered, err := studyChecks{}.recoverTerminalVerifierTimeoutCells(t.Context(), request.RepoRoot, timeoutRecoveryPreparation(request), nil)
	if err != nil || recovered != 0 {
		t.Fatalf("unclassified recovery = %d, %v", recovered, err)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("unclassified timeout stage was removed: %v", err)
	}
	checkpoint, found, err := matchingPierExecutionCheckpoint(request)
	if err != nil || !found {
		t.Fatalf("unclassified timeout checkpoint = found=%t err=%v", found, err)
	}
	recoveryRequest := request
	recoveryRequest.EventID = checkpoint.EventID
	recoveryRequest.recoveryOnly = true
	if _, err := (PierExecutor{runDocker: noDockerResources}).replayVerifier(context.Background(), recoveryRequest, checkpoint); err == nil || !strings.Contains(err.Error(), "recovery-only mode refuses verifier replay") {
		t.Fatalf("recovery-only replay guard = %v", err)
	}
	requireNoStagedRun(t, request.RepoRoot, stage, "benchmark-verifier-replay-")
}

func TestRecoveryOnlyBindsRetainedStudyBeforeCurrentAdapterIdentity(t *testing.T) {
	t.Run("adapterless baseline", func(t *testing.T) {
		testRecoveryOnlyBindsRetainedStudyAdapter(t, "")
	})
	t.Run("older adapter", func(t *testing.T) {
		testRecoveryOnlyBindsRetainedStudyAdapter(t, strings.Repeat("f", 64))
	})
}

// historicalRecoveryFixture is a retained one-arm study recorded before the
// current adapter, plus the prepared declaration that should recover it.
type historicalRecoveryFixture struct {
	prepared preparedStudy
	manifest immutableStudyManifest
	stateDir string
	tasks    []benchmarkPlanTask
}

// newHistoricalRecoveryFixture files request's evidence under a study whose
// only arm runs experiment with contract's adapter, bundle, and runtime.
func newHistoricalRecoveryFixture(t *testing.T, request ExecutionRequest, experiment studyExperiment, contract studyArmContract) historicalRecoveryFixture {
	t.Helper()
	selection := matrixSelectionFixture()
	selection.Tasks = []matrixSelectionTask{{ID: request.Task, Repetitions: 1, Weight: 1}}
	selectionID, studyID, experimentIdentity := strings.Repeat("s", 64), strings.Repeat("h", 64), strings.Repeat("i", 64)
	checksums := map[string]string{request.Task: request.TaskChecksum}
	environments := map[string]string{request.Task: request.EnvironmentIdentity}
	armID, err := studyArmIdentity(selectionID, experimentIdentity, checksums, environments, historicalTreatmentBundle(contract), contract.Adapter, "")
	if err != nil {
		t.Fatal(err)
	}
	contract.Name, contract.ID, contract.Target = experiment.Name, armID, request.Model.RuntimeIdentifier+":"+request.Effort
	fixture := historicalRecoveryFixture{
		prepared: preparedStudy{
			selection: selection, selectionID: selectionID,
			experiments: []preparedStudyExperiment{{
				studyExperiment: experiment, model: request.Model, effort: request.Effort, identity: experimentIdentity,
			}},
		},
		manifest: immutableStudyManifest{
			SchemaVersion: immutableStudyManifestSchema, StudyID: studyID, SelectionID: selectionID,
			Membership: []string{experiment.Name}, Checksums: checksums, Environments: environments, Resources: studyResourceContract(),
			Arms: []studyArmContract{contract},
		},
		stateDir: deepSWEStatePath(request.RepoRoot, "studies", studyID),
		tasks:    []benchmarkPlanTask{{ID: request.Task, RepetitionsPerArm: 1}},
	}
	if err := copyRequiredTree(request.EvidenceDir, filepath.Join(fixture.stateDir, "arms", armID)); err != nil {
		t.Fatal(err)
	}
	mustWriteJSON(t, filepath.Join(fixture.stateDir, "study-manifest.json"), fixture.manifest)
	historical := recoveryPreparationFromManifest(&fixture.prepared, fixture.manifest, fixture.stateDir, fixture.tasks, 1)
	if err := ensureStudyArmManifest(selectionID, fixture.tasks, checksums, &historical.arms[0]); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func (fixture *historicalRecoveryFixture) load(request ExecutionRequest) (matrixPreparation, bool, error) {
	return loadRecoverableCachedStudy(request.RepoRoot, &fixture.prepared, []cachedStudyCandidate{{stateDir: fixture.stateDir}}, fixture.tasks, 1)
}

func testRecoveryOnlyBindsRetainedStudyAdapter(t *testing.T, oldAdapter string) {
	t.Helper()
	request, _ := terminalVerifierTimeoutFixture(t)
	fixture := newHistoricalRecoveryFixture(t, request, studyExperiment{Name: ArmBaseline}, studyArmContract{Adapter: oldAdapter})
	if studyManifestBundleMatches(fixture.manifest, &fixture.prepared, []*TreatmentBundle{nil}) {
		t.Fatal("paid run accepted a historical submission adapter")
	}
	currentAdapter, err := embeddedPierAdapterSHA256()
	if err != nil {
		t.Fatal(err)
	}
	if currentAdapter == oldAdapter {
		t.Fatal("test requires a historical adapter identity")
	}
	loaded, found, err := fixture.load(request)
	if err != nil || !found {
		t.Fatalf("historical recovery binding = found=%t err=%v", found, err)
	}
	if fixture.prepared.studyID != fixture.manifest.StudyID || loaded.stateDir != fixture.stateDir || loaded.arms[0].AdapterSHA256 != oldAdapter {
		t.Fatalf("historical recovery selected %#v", loaded)
	}

	fixture.prepared.experiments[0].identity = strings.Repeat("x", 64)
	if _, found, err := fixture.load(request); err != nil || found {
		t.Fatalf("mismatched experiment identity bound recovery: found=%t err=%v", found, err)
	}
}

func TestRecoveryOnlyReconstructsTreatmentWorkflowForDispatchConformance(t *testing.T) {
	request, stage := terminalVerifierTimeoutFixture(t)
	roles := []string{requiredRoleImplementer}
	config := defaultTreatmentDispatchConfig(request.Model, request.Effort)
	writeDispatchRecords(t, filepath.Join(stage, "jobs", "one", dispatchEvidenceDir), dispatchcontract.RunEvidence{
		ID: "run-0", Agent: config.Implementer.Agent, Model: config.Implementer.Model,
		ReasoningEffort: config.Implementer.ReasoningEffort, Role: requiredRoleImplementer,
		Mode: dispatchcontract.ModeFresh, State: dispatchcontract.StateCompleted,
	})
	pinnedManifest := TreatmentManifest{
		SchemaVersion:          TreatmentSchemaVersion,
		Mode:                   TreatmentInstructionsAndSkills,
		AgentTimeoutMultiplier: skillsAgentTimeoutFactor,
		Files:                  []TreatmentFile{{Path: "skills/implement/SKILL.md", SHA256: strings.Repeat("a", 64)}},
		RequiredRoles:          roles,
		DispatchConfig:         config,
	}
	bundleHash, err := hashCanonical(pinnedManifest)
	if err != nil {
		t.Fatal(err)
	}
	oldAdapter := strings.Repeat("f", 64)
	runtimeHash := strings.Repeat("r", 64)
	request.Arm = ArmTreatment
	request.Bundle = &TreatmentBundle{ManifestHash: bundleHash, AdapterSHA256: oldAdapter, LinuxBinarySHA256: runtimeHash}
	if err := os.Remove(filepath.Join(filepath.Dir(armResultPath(request.EvidenceDir, request.Task, request.Attempt)), benchmarkArtifactsDir, request.EventID, "execution-checkpoint.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := writePierExecutionCheckpoint(request, stage); err != nil {
		t.Fatal(err)
	}
	if err := markPierProviderCompleted(request, time.Now().UTC().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}

	pin := studyTreatmentPin{
		SchemaVersion: studyTreatmentPinSchema, PinID: bundleHash, Architecture: benchmarkTaskContainerArchitecture,
		ManifestHash: bundleHash, Manifest: pinnedManifest, LinuxBinarySHA256: runtimeHash, AdapterSHA256: oldAdapter,
	}
	mustWriteJSON(t, filepath.Join(studyTreatmentPinRoot(request.RepoRoot, BenchmarkSourceDeepSWE, bundleHash), "pin.json"), pin)
	fixture := newHistoricalRecoveryFixture(t, request,
		studyExperiment{Name: "Skills", Skills: "skills", RequiredDispatchRoles: roles},
		studyArmContract{Bundle: bundleHash, Adapter: oldAdapter, Runtime: runtimeHash})
	loaded, found, err := fixture.load(request)
	if err != nil || !found {
		t.Fatalf("load treatment recovery = found=%t err=%v", found, err)
	}
	if loaded.arms[0].Bundle == nil || loaded.arms[0].Bundle.Manifest.SchemaVersion != TreatmentSchemaVersion ||
		len(loaded.arms[0].Bundle.Manifest.Files) != 1 {
		t.Fatalf("loaded recovery lost pinned treatment provenance: %#v", loaded.arms[0].Bundle)
	}
	checks := studyChecks{datasets: defaultPinnedDatasets(), replayVerifier: PierExecutor{runDocker: noDockerResources}.replayVerifier}
	recovered, err := checks.recoverTerminalVerifierTimeoutCells(context.Background(), request.RepoRoot, loaded, nil)
	if err != nil || recovered != 1 {
		t.Fatalf("treatment recovery = %d, %v", recovered, err)
	}
	result := mustReadStudyJSON[AttemptResult](t, armResultPath(loaded.arms[0].StateDir, request.Task, 1))
	if result.VerifierOutcome != verifierOutcomeTestTimeout || !result.DispatchConformant {
		t.Fatalf("recovered treatment timeout = %#v", result)
	}
}

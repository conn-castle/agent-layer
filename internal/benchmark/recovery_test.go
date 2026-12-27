package benchmark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

func TestArtifactPromotionReplacesPriorPartialEventTree(t *testing.T) {
	request := recoveryRequestFixture(t)
	destination, err := artifactDestination(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "stale-result.json"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkpoint := pierExecutionCheckpoint{
		SchemaVersion: pierExecutionCheckpointSchema, EventID: request.EventID, Attempt: request.Attempt,
		Task: request.Task, TaskChecksum: request.TaskChecksum, EnvironmentIdentity: request.EnvironmentIdentity,
		Arm: request.Arm, RuntimeModel: request.Model.RuntimeIdentifier, ReasoningEffort: request.Effort,
		StagePath: filepath.Join(request.RepoRoot, ".agent-layer", "tmp", "benchmark-"+request.EventID+"-one"),
		StartedAt: time.Now().UTC(),
	}
	if err := writeJSON(filepath.Join(destination, "execution-checkpoint.json"), checkpoint); err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage, "new-evidence.json"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replacePierArtifactDestination(stage, destination); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(destination, "stale-result.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale partial artifact survived replacement: %v", err)
	}
	for _, name := range []string{"new-evidence.json", "execution-checkpoint.json"} {
		if _, err := os.Stat(filepath.Join(destination, name)); err != nil {
			t.Fatalf("promoted artifact %s is missing: %v", name, err)
		}
	}
}

func TestInterruptedArtifactPromotionScratchSelfHeals(t *testing.T) {
	for _, scratchName := range []string{"event.previous", ".artifact-promotion-interrupted"} {
		t.Run(scratchName, func(t *testing.T) {
			request := recoveryRequestFixture(t)
			request.EventID = "event"
			stageRoot := filepath.Join(request.RepoRoot, ".agent-layer", "tmp")
			if err := os.MkdirAll(stageRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			stage, err := os.MkdirTemp(stageRoot, "benchmark-event-")
			if err != nil {
				t.Fatal(err)
			}
			if err := writePierExecutionCheckpoint(request, stage); err != nil {
				t.Fatal(err)
			}
			destination, _ := artifactDestination(request)
			scratch := filepath.Join(filepath.Dir(destination), scratchName)
			if err := os.Rename(destination, scratch); err != nil {
				t.Fatal(err)
			}
			checkpoint, found, err := matchingPierExecutionCheckpoint(request)
			if err != nil || !found || checkpoint.EventID != request.EventID {
				t.Fatalf("recovered checkpoint = %#v, found=%t, err=%v", checkpoint, found, err)
			}
			if _, err := os.Stat(destination); err != nil {
				t.Fatalf("canonical event directory was not restored: %v", err)
			}
			if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("promotion scratch survived recovery: %v", err)
			}
		})
	}
}

func TestSanitizationMarkerIsScopedToRetainedOriginalStage(t *testing.T) {
	request := recoveryRequestFixture(t)
	stageRoot := filepath.Join(request.RepoRoot, ".agent-layer", "tmp")
	if err := os.MkdirAll(stageRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	original, err := os.MkdirTemp(stageRoot, "benchmark-"+request.EventID+"-")
	if err != nil {
		t.Fatal(err)
	}
	if err := writePierExecutionCheckpoint(request, original); err != nil {
		t.Fatal(err)
	}
	replay := t.TempDir()
	if err := markPierArtifactsSanitized(request, replay, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	destination, _ := artifactDestination(request)
	var checkpoint pierExecutionCheckpoint
	if err := readStudyJSON(filepath.Join(destination, "execution-checkpoint.json"), &checkpoint); err != nil {
		t.Fatal(err)
	}
	if !checkpoint.ArtifactsSanitizedAt.IsZero() {
		t.Fatal("sanitizing a replay copy marked the original stage sanitized")
	}
	if err := markPierArtifactsSanitized(request, original, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := readStudyJSON(filepath.Join(destination, "execution-checkpoint.json"), &checkpoint); err != nil || checkpoint.ArtifactsSanitizedAt.IsZero() {
		t.Fatalf("original-stage sanitization was not recorded: %#v, %v", checkpoint, err)
	}
}

// promotePierAttempt stages one finished Pier execution into the evidence tree
// and records the receipt that marks the cell as already paid for.
func promotePierAttempt(t *testing.T, request ExecutionRequest, commandErr error) {
	t.Helper()
	stage := writePierStage(t, request.TaskChecksum, .5, 1.25)
	if err := promoteSanitizedPierArtifacts(request, stage); err != nil {
		t.Fatal(err)
	}
	if err := writePierExecutionReceipt(request, commandErr, nil); err != nil {
		t.Fatal(err)
	}
}

func recoveryRequestFixture(t *testing.T) ExecutionRequest {
	t.Helper()
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	return ExecutionRequest{
		RepoRoot: t.TempDir(), EvidenceDir: t.TempDir(), EventID: "recorded-event",
		Attempt: 1, Task: "example-task", Model: model, Effort: effort,
		Arm: ArmBaseline, TaskChecksum: strings.Repeat("c", 64),
		EnvironmentIdentity: strings.Repeat("e", 64),
	}
}

func TestFailedPierExecutionIsNotSilentlyRetriedAtProviderExpense(t *testing.T) {
	request := recoveryRequestFixture(t)
	promotePierAttempt(t, request, errors.New("pier exited 1"))

	retry := request
	retry.EventID = "would-have-called-provider"
	// The provider was already paid for this cell and it failed. Re-running
	// automatically would spend again and could quietly turn a reproducible
	// failure into a passing arm, so the operator has to decide.
	_, found, err := (PierExecutor{}).recoverCompletedPierExecution(retry)
	if err == nil || !strings.Contains(err.Error(), "refusing an automatic paid retry") {
		t.Fatalf("failed-cell recovery error = %v, found = %t", err, found)
	}
	if _, err := (PierExecutor{}).Execute(context.Background(), retry); err == nil ||
		!strings.Contains(err.Error(), "refusing an automatic paid retry") {
		t.Fatalf("executor retried a failed paid cell: %v", err)
	}
}

func TestFailedPierExecutionResumesOnlyThroughANewStudyInvocation(t *testing.T) {
	request := recoveryRequestFixture(t)
	promotePierAttempt(t, request, errors.New("task environment unavailable"))

	resume := request
	resume.EventID = "fresh-event"
	resume.ResumeFailedInfrastructure = true
	if _, found, err := (PierExecutor{}).recoverCompletedPierExecution(resume); err != nil || found {
		t.Fatalf("explicit resume recovery = found=%t err=%v", found, err)
	}
	failed, err := failedPierExecutionIDs(resume)
	if err != nil || len(failed) != 1 || failed[0] != request.EventID {
		t.Fatalf("failed execution history = %#v, %v", failed, err)
	}
	resume.resumedFailedEventIDs = failed
	if err := writePierExecutionReceipt(resume, errors.New("second infrastructure failure"), nil); err != nil {
		t.Fatal(err)
	}
	destination, err := artifactDestination(resume)
	if err != nil {
		t.Fatal(err)
	}
	var receipt pierExecutionReceipt
	if err := readStudyJSON(filepath.Join(destination, "execution-receipt.json"), &receipt); err != nil {
		t.Fatal(err)
	}
	if len(receipt.ResumedFailedEventIDs) != 1 || receipt.ResumedFailedEventIDs[0] != request.EventID {
		t.Fatalf("resume transition = %#v", receipt)
	}
	// The predecessor receipt remains immutable and attributable; a resumption
	// always receives a distinct event directory.
	previous, err := artifactDestination(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(previous, "execution-receipt.json")); err != nil {
		t.Fatalf("original failed receipt was overwritten: %v", err)
	}
}

func TestCompletedPierExecutionIsNotSharedAcrossArmsOrConfigurations(t *testing.T) {
	request := recoveryRequestFixture(t)
	promotePierAttempt(t, request, nil)

	for _, test := range []struct {
		name   string
		mutate func(*ExecutionRequest)
	}{
		{"other arm", func(r *ExecutionRequest) { r.Arm = ArmTreatment }},
		{"other reasoning effort", func(r *ExecutionRequest) { r.Effort = effortHigh }},
		{"other model", func(r *ExecutionRequest) {
			model, _, err := ParseModelSelection("sol:low")
			if err != nil {
				t.Fatal(err)
			}
			r.Model = model
		}},
		{"other task tree", func(r *ExecutionRequest) { r.TaskChecksum = strings.Repeat("d", 64) }},
		{"other certified environment", func(r *ExecutionRequest) { r.EnvironmentIdentity = strings.Repeat("f", 64) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			retry := request
			retry.EventID = "fresh-event"
			test.mutate(&retry)
			// Recovery is keyed on the full execution identity. Reusing a result
			// recorded under a different arm or configuration would fabricate
			// evidence for a cell that was never executed.
			_, found, err := (PierExecutor{}).recoverCompletedPierExecution(retry)
			if err != nil || found {
				t.Fatalf("%s recovered foreign evidence: found=%t err=%v", test.name, found, err)
			}
		})
	}
}

func TestPierExecutionReceiptMustDescribeTheCellItSitsIn(t *testing.T) {
	request := recoveryRequestFixture(t)
	promotePierAttempt(t, request, nil)
	destination, err := artifactDestination(request)
	if err != nil {
		t.Fatal(err)
	}
	receiptPath := filepath.Join(destination, "execution-receipt.json")

	var receipt pierExecutionReceipt
	if err := readStudyJSON(receiptPath, &receipt); err != nil {
		t.Fatal(err)
	}
	receipt.EventID = "some-other-event"
	if err := writeJSON(receiptPath, receipt); err != nil {
		t.Fatal(err)
	}

	// A receipt that does not describe its own directory means the evidence tree
	// was edited or copied between campaigns. Skipping it would re-run a paid
	// cell; trusting it would attribute someone else's result to this one.
	if _, _, err := (PierExecutor{}).recoverCompletedPierExecution(request); err == nil ||
		!strings.Contains(err.Error(), "does not match its benchmark cell") {
		t.Fatalf("mismatched receipt error = %v", err)
	}
}

func TestPierArtifactsWithoutAReceiptAreNotTreatedAsCompleted(t *testing.T) {
	request := recoveryRequestFixture(t)
	stage := writePierStage(t, request.TaskChecksum, .5, 1.25)
	if err := promoteSanitizedPierArtifacts(request, stage); err != nil {
		t.Fatal(err)
	}

	// Artifacts are promoted before the receipt is written, so a run interrupted
	// in that window has partial evidence. Only the receipt proves the provider
	// call actually completed.
	_, found, err := (PierExecutor{}).recoverCompletedPierExecution(request)
	if err != nil || found {
		t.Fatalf("receiptless artifacts recovered: found=%t err=%v", found, err)
	}
}

func TestIncompletePierCheckpointBlocksAnotherPaidAttemptAndReportsStage(t *testing.T) {
	request := recoveryRequestFixture(t)
	stage := filepath.Join(request.RepoRoot, ".agent-layer", "tmp", "benchmark-"+request.EventID+"-retained")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writePierExecutionCheckpoint(request, stage); err != nil {
		t.Fatal(err)
	}

	retry := request
	retry.EventID = "would-have-called-provider"
	_, found, err := (PierExecutor{}).recoverCompletedPierExecution(retry)
	if err == nil || found || !strings.Contains(err.Error(), "refusing a paid retry") ||
		!strings.Contains(err.Error(), stage) {
		t.Fatalf("incomplete execution recovery = found=%t err=%v", found, err)
	}
	if _, err := (PierExecutor{}).Execute(context.Background(), retry); err == nil ||
		!strings.Contains(err.Error(), stage) {
		t.Fatalf("executor ignored retained incomplete execution: %v", err)
	}
}

func TestPostProviderFailureRetainsCheckpointAndStageForVerifierReplay(t *testing.T) {
	request := recoveryRequestFixture(t)
	stage := filepath.Join(request.RepoRoot, ".agent-layer", "tmp", "benchmark-"+request.EventID+"-retained")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writePierExecutionCheckpoint(request, stage); err != nil {
		t.Fatal(err)
	}
	if err := markPierProviderCompleted(request, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	retained, err := retainPersistedProviderFailure(request, errors.New("signal: interrupt"), nil, nil)
	if !retained || err == nil || !strings.Contains(err.Error(), "is persisted and its verifier did not succeed") {
		t.Fatalf("post-provider failure classification = retained=%t err=%v", retained, err)
	}
	destination, destinationErr := artifactDestination(request)
	if destinationErr != nil {
		t.Fatal(destinationErr)
	}
	for _, path := range []string{stage, filepath.Join(destination, "execution-checkpoint.json")} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("replay boundary %s was not retained: %v", path, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(destination, "execution-receipt.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("post-provider cancellation was finalized as an ordinary receipt: %v", statErr)
	}
}

// retainedVerifierFailureFixture stages one finished Grok Pier run whose
// result carries the given Pier exception and writes its execution checkpoint,
// mirroring the state Execute reaches after Pier exits.
func retainedVerifierFailureFixture(t *testing.T, exceptionType string) (ExecutionRequest, string) {
	t.Helper()
	model, effort, err := ParseModelSelection(modelGrok45 + ":low")
	if err != nil {
		t.Fatal(err)
	}
	request := ExecutionRequest{
		RepoRoot: t.TempDir(), EvidenceDir: t.TempDir(), EventID: "paid-event",
		Attempt: 1, Task: "example-task", Model: model, Effort: effort, Arm: ArmBaseline,
		TaskChecksum: strings.Repeat("c", 64), EnvironmentIdentity: strings.Repeat("e", 64),
		executionCheckpointed: true,
	}
	stageRoot := filepath.Join(request.RepoRoot, ".agent-layer", "tmp")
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
	var result map[string]any
	if err := readStudyJSON(resultPath, &result); err != nil {
		t.Fatal(err)
	}
	result["verifier_result"] = nil
	result["exception_info"] = map[string]any{"exception_type": exceptionType}
	if verifierFailureType(exceptionType) {
		started := time.Now().UTC().Add(-time.Minute)
		result["verifier"] = map[string]any{"started_at": started, "finished_at": started.Add(30 * time.Second)}
	}
	if err := writeJSON(resultPath, result); err != nil {
		t.Fatal(err)
	}
	if err := writePierExecutionCheckpoint(request, stage); err != nil {
		t.Fatal(err)
	}
	return request, stage
}

func TestVerifierFailureAfterProviderCompletionIsRetainedAndNeverRetriedAtProviderExpense(t *testing.T) {
	request, stage := retainedVerifierFailureFixture(t, "VerifierTimeoutError")
	exact, err := os.ReadFile(filepath.Join(stage, "jobs", "one", "artifacts", "model.patch")) // #nosec G304 -- test-owned stage.
	if err != nil {
		t.Fatal(err)
	}
	if err := provePersistedProviderCompletion(stage, request, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	// Pier exited cleanly but its verifier timed out. The paid event must stay
	// replayable rather than becoming a failed receipt.
	_, durable, err := finalizePierExecution(request, stage, nil, nil, nil)
	if durable || err == nil || !strings.Contains(err.Error(), "never makes another provider call") {
		t.Fatalf("verifier failure finalization = durable=%t err=%v", durable, err)
	}
	const stageSuffix = "; retained staging directory: "
	if strings.Contains(err.Error(), stageSuffix) {
		t.Fatalf("finalization added the staging suffix before the Execute defer: %v", err)
	}
	if err := retainedPierExecutionError(request, stage, err); strings.Count(err.Error(), stageSuffix+stage) != 1 {
		t.Fatalf("verifier failure must name the retained stage once: %v", err)
	}
	destination, err := artifactDestination(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(destination, "execution-receipt.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verifier failure was finalized as a receipt: %v", err)
	}
	checkpoint, found, err := matchingPierExecutionCheckpoint(request)
	if err != nil || !found || checkpoint.ProviderCompletedAt.IsZero() || checkpoint.ArtifactsSanitizedAt.IsZero() {
		t.Fatalf("retained checkpoint = %#v found=%t err=%v", checkpoint, found, err)
	}
	if preserved, err := os.ReadFile(filepath.Join(stage, replayInputDir, benchmarkModelPatchFile)); err != nil || !bytes.Equal(preserved, exact) { // #nosec G304 -- test-owned stage.
		t.Fatalf("exact replay patch was not preserved: %v", err)
	}

	// A later invocation of the same cell, which the scheduler always marks as
	// allowed to resume failed infrastructure, must route to verifier-only
	// replay and never start a new paid Pier run.
	retry := request
	retry.datasets = &pinnedDatasets{preparedDeepSWE: t.TempDir()}
	retry.EventID = "would-have-called-provider"
	retry.ResumeFailedInfrastructure = true
	retry.executionCheckpointed = false
	_, err = PierExecutor{runDocker: noDockerResources}.Execute(context.Background(), retry)
	if err == nil || !strings.Contains(err.Error(), "retained verifier replay staging directory") {
		t.Fatalf("subsequent invocation did not take the verifier-only replay path: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(request.RepoRoot, ".agent-layer", "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "benchmark-"+retry.EventID+"-") {
			t.Fatalf("subsequent invocation staged a new paid Pier run: %s", entry.Name())
		}
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("retained provider stage was removed: %v", err)
	}
	if checkpoint, found, err := matchingPierExecutionCheckpoint(retry); err != nil || !found || checkpoint.EventID != request.EventID {
		t.Fatalf("checkpoint after failed replay = %#v found=%t err=%v", checkpoint, found, err)
	}
	if failed, err := failedPierExecutionIDs(retry); err != nil || len(failed) != 0 {
		t.Fatalf("verifier failure became a resumable failed event: %#v, %v", failed, err)
	}
}

func TestProviderCheckpointAloneRetainsAnEventInterruptedBeforePatchExport(t *testing.T) {
	// Cancellation landed after the adapter recorded provider completion but
	// before Pier exported model.patch: the paid call finished, yet no other
	// evidence validates.
	request, stage := retainedVerifierFailureFixture(t, "CancelledError")
	completedAt := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	agentDir := filepath.Join(stage, "jobs", "one", "agent")
	provider, _ := json.Marshal(map[string]any{
		"schema": providerCheckpointSchema, "completed_at": completedAt,
		"agent_result": map[string]any{"cost_usd": nil},
	})
	if err := os.WriteFile(filepath.Join(agentDir, providerCheckpointFile), provider, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(stage, "jobs", "one", benchmarkArtifactsDir)); err != nil {
		t.Fatal(err)
	}

	// The in-run watcher is advisory: incomplete evidence proves nothing yet.
	if err := markPersistedProviderCompletion(stage, request, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if checkpoint, found, err := matchingPierExecutionCheckpoint(request); err != nil || !found || !checkpoint.ProviderCompletedAt.IsZero() {
		t.Fatalf("advisory watcher marked completion from incomplete evidence: %#v found=%t err=%v", checkpoint, found, err)
	}
	// The post-Wait proof honors the adapter checkpoint on its own.
	if err := provePersistedProviderCompletion(stage, request, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if checkpoint, found, err := matchingPierExecutionCheckpoint(request); err != nil || !found || !checkpoint.ProviderCompletedAt.Equal(completedAt) {
		t.Fatalf("authoritative proof ignored the provider checkpoint: %#v found=%t err=%v", checkpoint, found, err)
	}

	_, durable, err := finalizePierExecution(request, stage, errors.New("signal: interrupt"), nil, nil)
	if durable || err == nil || !strings.Contains(err.Error(), "is persisted and its verifier did not succeed") {
		t.Fatalf("interrupted post-provider event was not retained: durable=%t err=%v", durable, err)
	}
	destination, err := artifactDestination(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(destination, "execution-receipt.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed provider call was recorded as a resumable failed receipt: %v", err)
	}

	// Without a patch the cell cannot be replayed, and it must still never be
	// retried at provider expense: a later invocation fails closed.
	retry := request
	retry.EventID = "would-have-called-provider"
	retry.ResumeFailedInfrastructure = true
	retry.executionCheckpointed = false
	if _, err := (PierExecutor{}).Execute(context.Background(), retry); err == nil ||
		!strings.Contains(err.Error(), "validate retained provider evidence") || !strings.Contains(err.Error(), stage) {
		t.Fatalf("subsequent invocation did not fail closed: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(request.RepoRoot, ".agent-layer", "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "benchmark-"+retry.EventID+"-") {
			t.Fatalf("subsequent invocation staged a new paid Pier run: %s", entry.Name())
		}
	}
	if failed, err := failedPierExecutionIDs(retry); err != nil || len(failed) != 0 {
		t.Fatalf("completed provider call became a resumable failed event: %#v, %v", failed, err)
	}
}

func TestAgentPhaseFailureStillRecordsAResumableFailedReceipt(t *testing.T) {
	request, stage := retainedVerifierFailureFixture(t, "AgentTimeoutError")
	if err := provePersistedProviderCompletion(stage, request, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	_, durable, err := finalizePierExecution(request, stage, nil, nil, nil)
	if !durable || err == nil || !strings.Contains(err.Error(), "pier verifier did not complete successfully") {
		t.Fatalf("agent-phase failure finalization = durable=%t err=%v", durable, err)
	}
	destination, err := artifactDestination(request)
	if err != nil {
		t.Fatal(err)
	}
	var receipt pierExecutionReceipt
	if err := readStudyJSON(filepath.Join(destination, "execution-receipt.json"), &receipt); err != nil || receipt.Succeeded {
		t.Fatalf("agent-phase failure receipt = %#v, %v", receipt, err)
	}
	if _, found, err := matchingPierExecutionCheckpoint(request); err != nil || found {
		t.Fatalf("agent-phase failure left a replay checkpoint: found=%t err=%v", found, err)
	}
}

func TestAgentSetupFailureWithoutSubmissionIsResumable(t *testing.T) {
	request, stage := retainedVerifierFailureFixture(t, "AgentSetupTimeoutError")
	if err := os.Remove(filepath.Join(stage, "jobs", "one", "artifacts", benchmarkModelPatchFile)); err != nil {
		t.Fatal(err)
	}
	submissionErr := validatePierSubmission(stage)
	_, durable, err := finalizePierExecution(request, stage, nil, nil, submissionErr)
	if !durable || !errors.Is(err, submissionErr) || !strings.Contains(err.Error(), "AgentSetupTimeoutError") {
		t.Fatalf("agent setup failure = durable=%t err=%v", durable, err)
	}
	if _, found, err := matchingPierExecutionCheckpoint(request); err != nil || found {
		t.Fatalf("agent setup failure left a replay checkpoint: found=%t err=%v", found, err)
	}
}

func TestVerifierFailureWithCleanupFailureStaysReplayable(t *testing.T) {
	request, stage := retainedVerifierFailureFixture(t, "VerifierTimeoutError")
	exact, err := os.ReadFile(filepath.Join(stage, "jobs", "one", "artifacts", "model.patch")) // #nosec G304 -- test-owned stage.
	if err != nil {
		t.Fatal(err)
	}
	if err := provePersistedProviderCompletion(stage, request, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	// A cleanup failure must not turn a failed verifier into a succeeded
	// receipt, which would discard the replay patch and block the cell.
	_, durable, err := finalizePierExecution(request, stage, nil, errors.New("docker daemon unavailable"), nil)
	if durable || err == nil || !strings.Contains(err.Error(), "never makes another provider call") || !strings.Contains(err.Error(), "docker daemon unavailable") {
		t.Fatalf("verifier and cleanup failure finalization = durable=%t err=%v", durable, err)
	}
	destination, err := artifactDestination(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(destination, "execution-receipt.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verifier failure was finalized as a receipt: %v", err)
	}
	if checkpoint, found, err := matchingPierExecutionCheckpoint(request); err != nil || !found || checkpoint.ProviderCompletedAt.IsZero() {
		t.Fatalf("retained checkpoint = %#v found=%t err=%v", checkpoint, found, err)
	}
	if preserved, err := os.ReadFile(filepath.Join(stage, replayInputDir, benchmarkModelPatchFile)); err != nil || !bytes.Equal(preserved, exact) { // #nosec G304 -- test-owned stage.
		t.Fatalf("exact replay patch was not preserved: %v", err)
	}
}

func TestAgentPhaseFailureWithCleanupFailureRecordsAResumableFailedReceipt(t *testing.T) {
	request, stage := retainedVerifierFailureFixture(t, "AgentTimeoutError")
	if err := provePersistedProviderCompletion(stage, request, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	_, durable, err := finalizePierExecution(request, stage, nil, errors.New("docker daemon unavailable"), nil)
	if !durable || err == nil || !strings.Contains(err.Error(), "pier verifier did not complete successfully") || !strings.Contains(err.Error(), "docker daemon unavailable") {
		t.Fatalf("agent-phase and cleanup failure finalization = durable=%t err=%v", durable, err)
	}
	destination, err := artifactDestination(request)
	if err != nil {
		t.Fatal(err)
	}
	var receipt pierExecutionReceipt
	if err := readStudyJSON(filepath.Join(destination, "execution-receipt.json"), &receipt); err != nil || receipt.Succeeded || receipt.CleanupSucceeded {
		t.Fatalf("agent-phase and cleanup failure receipt = %#v, %v", receipt, err)
	}
	if failed, err := failedPierExecutionIDs(request); err != nil || len(failed) != 1 || failed[0] != request.EventID {
		t.Fatalf("failed events = %#v, %v", failed, err)
	}
}

func TestSuccessfulVerifierWithCleanupFailureRecordsASucceededReceipt(t *testing.T) {
	model, effort, err := ParseModelSelection("fable:high")
	if err != nil {
		t.Fatal(err)
	}
	request := recoveryRequestFixture(t)
	request.Model, request.Effort = model, effort
	stage := filepath.Join(request.RepoRoot, ".agent-layer", "tmp", "benchmark-"+request.EventID+"-success")
	if err := copyRequiredTree(writePierStage(t, request.TaskChecksum, .5, 1.25), stage); err != nil {
		t.Fatal(err)
	}
	if err := writePierExecutionCheckpoint(request, stage); err != nil {
		t.Fatal(err)
	}

	// The result is already paid and verified, so the receipt keeps it and a
	// later invocation retries only the cleanup.
	_, durable, err := finalizePierExecution(request, stage, nil, errors.New("docker daemon unavailable"), nil)
	if !durable || err == nil || !strings.Contains(err.Error(), "clean Pier task environment") {
		t.Fatalf("cleanup failure finalization = durable=%t err=%v", durable, err)
	}
	destination, err := artifactDestination(request)
	if err != nil {
		t.Fatal(err)
	}
	var receipt pierExecutionReceipt
	if err := readStudyJSON(filepath.Join(destination, "execution-receipt.json"), &receipt); err != nil || !receipt.Succeeded || receipt.CleanupSucceeded {
		t.Fatalf("cleanup failure receipt = %#v, %v", receipt, err)
	}
	if _, found, err := matchingPierExecutionCheckpoint(request); err != nil || found {
		t.Fatalf("cleanup failure left a replay checkpoint: found=%t err=%v", found, err)
	}
}

func TestProviderPhaseFailureKeepsOrdinaryReceiptPath(t *testing.T) {
	request := recoveryRequestFixture(t)
	stage := filepath.Join(request.RepoRoot, ".agent-layer", "tmp", "benchmark-"+request.EventID+"-provider")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writePierExecutionCheckpoint(request, stage); err != nil {
		t.Fatal(err)
	}

	retained, err := retainPersistedProviderFailure(request, errors.New("provider failed"), nil, nil)
	if retained || err != nil {
		t.Fatalf("provider-phase failure classification = retained=%t err=%v", retained, err)
	}
}

func TestCompletedPierReceiptTakesPrecedenceOverStaleCheckpoint(t *testing.T) {
	request := recoveryRequestFixture(t)
	stage := filepath.Join(request.RepoRoot, ".agent-layer", "tmp", "benchmark-"+request.EventID+"-stale")
	if err := os.MkdirAll(filepath.Dir(stage), 0o700); err != nil {
		t.Fatal(err)
	}
	fixture := writePierStage(t, request.TaskChecksum, .5, 1.25)
	if err := copyRequiredTree(fixture, stage); err != nil {
		t.Fatal(err)
	}
	if err := writePierExecutionCheckpoint(request, stage); err != nil {
		t.Fatal(err)
	}
	if err := promoteSanitizedPierArtifacts(request, stage); err != nil {
		t.Fatal(err)
	}
	if err := writePierExecutionReceipt(request, nil, nil); err != nil {
		t.Fatal(err)
	}

	retry := request
	retry.EventID = "fresh-event"
	if checkpoint, found, err := matchingPierExecutionCheckpoint(retry); err != nil || found {
		t.Fatalf("completed receipt left a blocking checkpoint = %#v found=%t err=%v", checkpoint, found, err)
	}
}

func TestPierCleanupRefusesResourcesItCannotAttribute(t *testing.T) {
	for _, test := range []struct {
		name     string
		response string
		wanted   string
	}{
		{
			"missing ownership column",
			"0123456789ab\n",
			"Docker returned malformed record",
		},
		{
			"unusable resource identity",
			"not a container id\texample-task__abc1234\n",
			"Docker returned invalid ID",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			stage := writePierStage(t, "task-checksum", .5, 1)
			var removals int
			executor := PierExecutor{runDocker: func(_ context.Context, arguments ...string) ([]byte, error) {
				if arguments[0] == "ps" {
					return []byte(test.response), nil
				}
				removals++
				return nil, nil
			}}

			// Cleanup issues forced removals, so an ownership record it cannot
			// parse must stop the sweep rather than guess which resources belong
			// to this trial.
			err := executor.cleanupPierDockerResources(stage, ExecutionRequest{
				Task: "example-task", TaskChecksum: "task-checksum",
			})
			if err == nil || !strings.Contains(err.Error(), test.wanted) {
				t.Fatalf("%s error = %v", test.name, err)
			}
			if removals != 0 {
				t.Fatalf("%s removed %d resources anyway", test.name, removals)
			}
		})
	}
}

func TestOverlappingInvocationsCleanUpWithTheirOwnExecutor(t *testing.T) {
	bin := t.TempDir()
	writeExecutable(t, filepath.Join(bin, commandDocker), "#!/bin/sh\nexit 99\n")
	writeExecutable(t, filepath.Join(bin, commandUVX), "#!/bin/sh\necho launch >> launches\ncp -R trial/jobs \"$DOCKER_CONFIG/..\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	canceled, cancel := context.WithCancel(t.Context())
	cancel() // Recovery cleanup must outlive the caller.
	meet := make(chan struct{})
	var running sync.WaitGroup
	const removed = "rm network volume image image image image "
	const linuxLog = "ps inspect exec " + removed
	for _, tc := range []struct {
		host, retainedLog, wantLog string
		failure                    error
	}{
		{platformLinux, linuxLog, linuxLog, nil},
		{platformDarwin, "ps " + removed, "ps rm ", errors.New("container removal failed")},
	} {
		trial := launchablePierRequest(t, false)
		replay := launchablePierRequest(t, true)
		receipt := completedPierFixture(t, errors.New("cleanup failed"))
		retained, _ := terminalVerifierTimeoutFixture(t)
		timeout, _ := terminalVerifierTimeoutFixture(t)
		running.Go(func() {
			var log string
			executor := PierExecutor{hostOS: tc.host, runDocker: func(ctx context.Context, args ...string) ([]byte, error) {
				_, bounded := ctx.Deadline()
				assert.True(t, bounded)
				assert.NoError(t, ctx.Err())
				log += args[0] + " "
				switch args[0] {
				case "ps":
					select { // Neither invocation can complete cleanup before the other starts.
					case meet <- struct{}{}:
					case <-meet:
					case <-time.After(10 * time.Second):
						return nil, errors.New("the other cleanup did not start")
					}
					return []byte("0123456789ab\t" + testReadinessTask + "__abc1234\n" +
						"abcdef012345\texample-task__abc1234\n" +
						"111111111111\t" + testReadinessTask + "__old1234\n"), nil
				case "inspect":
					return []byte("true\tsha256:" + strings.Repeat("a", 64)), nil
				case "rm":
					// Both hosts must remove the old container to reach replay cleanup.
					if strings.Join(args, " ") != "rm --force 111111111111" {
						return nil, tc.failure
					}
				}
				return nil, nil
			}}
			check := func(name string, request ExecutionRequest, err error, launches int, wantReceipt bool, wantLog string) {
				assert.ErrorIs(t, err, tc.failure, name)
				if tc.failure != nil {
					assert.ErrorContains(t, err, "remove Pier containers", name)
				}
				assert.Equal(t, wantLog, log, name)
				log = ""
				data, readErr := os.ReadFile(filepath.Join(request.RepoRoot, "launches"))
				assert.True(t, readErr == nil || errors.Is(readErr, os.ErrNotExist))
				assert.Equal(t, strings.Repeat("launch\n", launches), string(data), name)
				records, readErr := matchingPierExecutions(request)
				assert.NoError(t, readErr)
				if !wantReceipt {
					assert.Empty(t, records, name)
				} else if assert.Len(t, records, 1, name) {
					assert.Equal(t, tc.failure == nil, records[0].receipt.CleanupSucceeded, name)
				}
			}

			check("preflight", trial, executor.Preflight(t.Context(), trial), 1, false, tc.wantLog)
			_, err := executor.Execute(t.Context(), trial)
			check("execution", trial, err, 2, true, tc.wantLog)
			_, err = executor.Execute(canceled, receipt)
			check("completed receipt", receipt, err, 0, true, tc.wantLog)
			_, err = executor.Execute(canceled, retained)
			check("retained stage", retained, err, 0, tc.failure == nil, tc.wantLog)
			checks := studyChecks{datasets: defaultPinnedDatasets(), replayVerifier: executor.replayVerifier}
			_, err = checks.recoverTerminalVerifierTimeoutCells(canceled, timeout.RepoRoot, timeoutRecoveryPreparation(timeout), nil)
			check("recovery only", timeout, err, 0, tc.failure == nil, tc.wantLog)

			_, err = executor.Execute(t.Context(), replay)
			check("verifier replay", replay, err, 1, tc.failure == nil, tc.retainedLog+tc.wantLog)
		})
	}
	running.Wait()
}

func launchablePierRequest(t *testing.T, replay bool) ExecutionRequest {
	t.Helper()
	request := recoveryRequestFixture(t)
	var err error
	request.Model, request.Effort, err = ParseModelSelection("fable:high")
	require.NoError(t, err)
	request.Task = testReadinessTask
	request.datasets = &pinnedDatasets{preparedDeepSWE: request.RepoRoot}
	writeReadinessTaskFixture(t, request.RepoRoot, request.Task, embeddedReadinessImage, "#!/bin/bash\ntrue\n")
	writeVerifierStageFile(t, request.RepoRoot, ".claude-config/.credentials.json", "{}")
	trial := filepath.Join(request.RepoRoot, "trial")
	require.NoError(t, copyRequiredTree(writePierStage(t, request.TaskChecksum, .5, 1.25), trial))
	const resultPath = "jobs/one/result.json"
	var result map[string]any
	require.NoError(t, readStudyJSON(filepath.Join(trial, resultPath), &result))
	result["trial_name"] = request.Task + "__Abc1234"
	require.NoError(t, writeJSON(filepath.Join(trial, resultPath), result))
	writeVerifierStageFile(t, trial, filepath.Join("jobs", "one", benchmarkAgentDir, submissionDigestFile), digestBytes([]byte("diff --git a/a b/a\n")))
	if replay {
		stage := filepath.Join(request.RepoRoot, projectpaths.Working, "benchmark-"+request.EventID+"-retained")
		require.NoError(t, copyRequiredTree(trial, stage))
		result["trial_name"] = request.Task + "__Old1234"
		result["verifier_result"] = nil
		result["exception_info"] = map[string]any{"exception_type": "RewardFileNotFoundError"}
		require.NoError(t, writeJSON(filepath.Join(stage, resultPath), result))
		require.NoError(t, writePierExecutionCheckpoint(request, stage))
		require.NoError(t, markPierProviderCompleted(request, time.Now().UTC()))
	}
	return request
}

func TestPierCleanupCannotIdentifyAnAmbiguousTrial(t *testing.T) {
	stage := t.TempDir()
	for _, trial := range []string{"example-task__Abc1234", "example-task__Zyx9876"} {
		if err := os.MkdirAll(filepath.Join(stage, "jobs", "event", trial), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Two candidate trials means cleanup cannot prove which Compose project it
	// owns, and removing the wrong one would destroy a concurrent task's
	// containers.
	_, err := identifyPierComposeProject(stage, ExecutionRequest{
		Task: "example-task", TaskChecksum: "task-checksum",
	})
	if err == nil || !strings.Contains(err.Error(), "found 2 matching trial directories") {
		t.Fatalf("ambiguous trial error = %v", err)
	}
}

func TestTreatmentPierArgumentsRequireAnImmutableBundleAndCredentials(t *testing.T) {
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	repository := t.TempDir()
	request := ExecutionRequest{
		RepoRoot: repository, Task: "example-task", Model: model,
		Effort: effort, Arm: ArmTreatment,
	}

	// The bundle is the treatment's entire identity; running without one would
	// produce a "treatment" arm indistinguishable from the baseline.
	if _, err := treatmentPierArguments(request); err == nil ||
		!strings.Contains(err.Error(), "requires an immutable treatment bundle") {
		t.Fatalf("bundle-less treatment error = %v", err)
	}

	request.Bundle = &TreatmentBundle{
		Root: filepath.Join(repository, "bundle"),
		Manifest: TreatmentManifest{
			Mode: TreatmentInstructionsAndSkills, AgentTimeoutMultiplier: skillsAgentTimeoutFactor,
			RequiredRoles: []string{requiredRoleImplementer},
		},
	}
	if _, err := treatmentPierArguments(request); err == nil ||
		!strings.Contains(err.Error(), "codex authentication is required") {
		t.Fatalf("unauthenticated treatment error = %v", err)
	}

	authentication := filepath.Join(repository, ".codex", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authentication), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authentication, []byte(`{"token":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	arguments, err := treatmentPierArguments(request)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(arguments, " ")
	// Pier has to receive the timeout multiplier, the bundle, and the required
	// dispatch roles, because those are the treatment conditions the report
	// later claims were in force.
	for _, wanted := range []string{
		"--agent-timeout-multiplier 4",
		"treatment_bundle=" + request.Bundle.Root,
		"treatment_mode=" + TreatmentInstructionsAndSkills,
		"required_dispatch_roles=" + requiredRoleImplementer,
		"codex_credentials_path=" + authentication,
	} {
		if !strings.Contains(joined, wanted) {
			t.Fatalf("treatment arguments missing %q: %s", wanted, joined)
		}
	}
	if strings.Contains(joined, "preflight_only") {
		t.Fatalf("paid treatment run requested preflight mode: %s", joined)
	}

	request.PreflightOnly = true
	preflightArguments, err := treatmentPierArguments(request)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(preflightArguments, " "), "preflight_only=true") {
		t.Fatalf("preflight arguments = %v", preflightArguments)
	}
}

func TestBenchmarkAuthenticationRejectsUnusableCredentials(t *testing.T) {
	repository := t.TempDir()
	codex := []parsedSelection{{model: historicalModels[0], effort: effortLow}}
	path := filepath.Join(repository, ".codex", "auth.json")

	if _, err := validateAuthentication(context.Background(), repository, codex); err == nil ||
		!strings.Contains(err.Error(), "must be a non-empty JSON file") {
		t.Fatalf("missing credential error = %v", err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A malformed credential file fails deep inside the container minutes later,
	// after Docker work has already been spent.
	if _, err := validateAuthentication(context.Background(), repository, codex); err == nil ||
		!strings.Contains(err.Error(), "must be non-empty JSON") {
		t.Fatalf("malformed credential error = %v", err)
	}

	if err := os.WriteFile(path, []byte(`{"token":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	installAuthCommandStubs(t, successfulCodexStatusScript(), "")
	if _, err := validateAuthentication(context.Background(), repository, codex); err != nil {
		t.Fatalf("valid credential rejected: %v", err)
	}

	if _, err := validateAuthentication(context.Background(), repository, []parsedSelection{{model: Model{Adapter: "gemini"}}}); err == nil ||
		!strings.Contains(err.Error(), "unsupported benchmark provider adapter") {
		t.Fatalf("unsupported adapter error = %v", err)
	}
}

// noDockerResources is a Docker runner that reports nothing to clean up.
func noDockerResources(context.Context, ...string) ([]byte, error) { return nil, nil }

func TestBenchmarkDockerConfigWithholdsRegistryCredentials(t *testing.T) {
	host := t.TempDir()
	if err := os.MkdirAll(filepath.Join(host, "cli-plugins"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(host, "config.json"),
		[]byte(`{"auths":{"registry.example":{"auth":"c2VjcmV0"}}}`), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "cli-plugins", dockerComposePlugin), []byte("#!/bin/sh\n"), 0o700); err != nil { // #nosec G306 -- an executable stand-in for the host Compose plugin.
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", host)

	stage := t.TempDir()
	config, err := prepareBenchmarkDockerConfig(stage)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(config, "config.json")) // #nosec G304 -- path is inside this test's staging directory.
	if err != nil {
		t.Fatal(err)
	}
	// Benchmark containers run untrusted task code. Inheriting the operator's
	// registry credentials would expose them to every task image build.
	if strings.Contains(string(data), "c2VjcmV0") || !strings.Contains(string(data), `"auths":{}`) {
		t.Fatalf("benchmark Docker configuration = %s", data)
	}
	// Compose still has to work, so a plugin the host provides is linked through.
	if _, err := os.Stat(filepath.Join(config, "cli-plugins", dockerComposePlugin)); err != nil {
		t.Fatalf("Compose plugin was not linked: %v", err)
	}
	// A plugin the host does not have is simply absent rather than fatal.
	if _, err := os.Lstat(filepath.Join(config, "cli-plugins", dockerBuildxPlugin)); !os.IsNotExist(err) {
		t.Fatalf("absent buildx plugin = %v", err)
	}
}

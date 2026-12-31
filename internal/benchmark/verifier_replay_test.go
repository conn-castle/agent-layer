package benchmark

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/fsutil"
)

func TestReplayableVerifierFailureRequiresProviderAndVerifierBoundaries(t *testing.T) {
	completed := pierExecutionCheckpoint{ProviderCompletedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)}
	failed := pierTaskResult{ExceptionInfo: json.RawMessage(`{"type":"AgentTimeout"}`)}
	if replayableVerifierFailure("", &failed, completed) {
		t.Fatal("agent-phase failure was accepted for verifier replay")
	}
	failed.ExceptionInfo = json.RawMessage(`{"exception_type":"VerifierTimeoutError"}`)
	if !replayableVerifierFailure("", &failed, completed) {
		t.Fatal("proven verifier-phase failure was rejected")
	}
	if replayableVerifierFailure("", nil, pierExecutionCheckpoint{}) {
		t.Fatal("missing provider completion was accepted")
	}
}

func TestPierVerifierTimingAndExceptionRoundTripGateReplay(t *testing.T) {
	var result pierTaskResult
	data := []byte(`{"verifier":{"started_at":"2026-08-29T12:00:00Z","finished_at":"2026-08-29T12:30:00Z"},"exception_info":{"exception_type":"VerifierTimeoutError"}}`)
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	checkpoint := pierExecutionCheckpoint{ProviderCompletedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)}
	if result.VerifierExecution == nil || result.VerifierExecution.StartedAt.IsZero() || !replayableVerifierFailure("", &result, checkpoint) {
		t.Fatalf("Pier verifier timing did not gate replay: %#v", result)
	}
	result.ExceptionInfo = json.RawMessage(`{"exception_type":"AgentTimeoutError"}`)
	if replayableVerifierFailure("", &result, checkpoint) {
		t.Fatal("agent timeout with verifier timing was accepted for replay")
	}
}

func TestIncompleteResultRequiresAdapterProviderCheckpoint(t *testing.T) {
	agentDir := t.TempDir()
	checkpoint := pierExecutionCheckpoint{ProviderCompletedAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)}
	if replayableVerifierFailure(agentDir, nil, checkpoint) {
		t.Fatal("incomplete native provider result was accepted without a clean-completion checkpoint")
	}
	provider := map[string]any{
		"schema": "agent-layer-provider-checkpoint-v1", "completed_at": checkpoint.ProviderCompletedAt,
		"agent_result": map[string]any{"cost_usd": .25},
	}
	data, _ := json.Marshal(provider)
	mustWriteFile(t, filepath.Join(agentDir, providerCheckpointFile), data, 0o600)
	if !replayableVerifierFailure(agentDir, nil, checkpoint) {
		t.Fatal("adapter clean-completion checkpoint was rejected")
	}
}

func TestInterruptedVerifierWithNullResultReplaysFromProviderCheckpoint(t *testing.T) {
	agentDir := t.TempDir()
	completedAt := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	data, _ := json.Marshal(map[string]any{
		"schema": "agent-layer-provider-checkpoint-v1", "completed_at": completedAt,
		"agent_result": map[string]any{"cost_usd": .25},
	})
	mustWriteFile(t, filepath.Join(agentDir, providerCheckpointFile), data, 0o600)
	result := pierTaskResult{VerifierExecution: &struct {
		StartedAt  time.Time `json:"started_at"`
		FinishedAt time.Time `json:"finished_at"`
	}{StartedAt: completedAt.Add(time.Second)}}
	checkpoint := pierExecutionCheckpoint{ProviderCompletedAt: completedAt}
	if pierResultSucceeded(result) {
		t.Fatal("null verifier_result was treated as a completed Pier result")
	}
	if !replayableVerifierFailure(agentDir, &result, checkpoint) || !cleanProviderCompletion(agentDir, &result) {
		t.Fatal("interrupted verifier with durable provider output was rejected for replay")
	}
}

func retainedGrokStageFixture(t *testing.T, request ExecutionRequest) string {
	t.Helper()
	stage := writePierStage(t, request.TaskChecksum, .5, 0)
	rewriteReplayProvider(t, stage, adapterGrok)
	path := filepath.Join(stage, "jobs", "one", "agent", "grok.jsonl")
	stream := `{"type":"usage","usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"reasoning_tokens":1}}` + "\n" +
		`{"type":"end","sessionId":"retained-session","stopReason":"end_turn","total_cost_usd":0.25}` + "\n"
	mustWriteFile(t, path, []byte(stream), 0o600)
	return stage
}

func TestRetainedProviderEvidenceRequiresCompleteCostAndAcceptsEmptyPatch(t *testing.T) {
	model, effort := mustParseModel(t, modelGrok45+":low")
	request := ExecutionRequest{Task: "example-task", TaskChecksum: "task-checksum", Model: model, Effort: effort, Arm: ArmBaseline}
	stage := retainedGrokStageFixture(t, request)
	patch, agent, raw, err := retainedProviderEvidence(stage, request)
	if err != nil || raw == nil || filepath.Base(patch) != "model.patch" || filepath.Base(agent) != "agent" {
		t.Fatalf("retained provider evidence = patch=%q agent=%q raw=%#v err=%v", patch, agent, raw, err)
	}
	mustRemove(t, filepath.Join(agent, "grok.jsonl"))
	if _, _, _, err := retainedProviderEvidence(stage, request); err == nil || !strings.Contains(err.Error(), "no grok provider usage evidence") {
		t.Fatalf("incomplete retained provider evidence = %v", err)
	}
	stage = retainedGrokStageFixture(t, request)
	patch, _, _, err = retainedProviderEvidence(stage, request)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, patch, nil, 0o600)
	// An agent that completed without committing produces an empty patch. That
	// is valid provider output, not missing evidence.
	if patch, _, _, err := retainedProviderEvidence(stage, request); err != nil || filepath.Base(patch) != "model.patch" {
		t.Fatalf("empty retained patch was rejected: %q, %v", patch, err)
	}
}

func TestSanitizationPreservesExactReplayPatchAndExcludesItFromEvidence(t *testing.T) {
	model, effort := mustParseModel(t, modelGrok45+":low")
	request := ExecutionRequest{
		RepoRoot: t.TempDir(), EvidenceDir: t.TempDir(), EventID: "event", Attempt: 1,
		Task: "example-task", TaskChecksum: "task-checksum", Model: model, Effort: effort, Arm: ArmBaseline,
	}
	stage := retainedGrokStageFixture(t, request)
	evidencePatch := filepath.Join(stage, "jobs", "one", "artifacts", "model.patch")
	exact := []byte("diff --git a/notes.txt b/notes.txt\n+checkout lives at " + request.RepoRoot + "\n")
	mustWriteFile(t, evidencePatch, exact, 0o600)
	for pass := 0; pass < 2; pass++ {
		if err := sanitizePierArtifacts(request, stage); err != nil {
			t.Fatal(err)
		}
	}
	sanitized, err := os.ReadFile(evidencePatch) // #nosec G304 -- test-owned stage.
	if err != nil || bytes.Contains(sanitized, []byte(request.RepoRoot)) {
		t.Fatalf("evidence patch copy was not sanitized: %v", err)
	}
	preserved := filepath.Join(stage, replayInputDir, "model.patch")
	if data, err := os.ReadFile(preserved); err != nil || !bytes.Equal(data, exact) { // #nosec G304 -- test-owned stage.
		t.Fatalf("exact replay patch was altered or missing after repeated sanitization: %v", err)
	}
	request.requireSubmissionDigest = true
	if _, _, _, err := retainedProviderEvidence(stage, request); err == nil || !strings.Contains(err.Error(), "read benchmark submission digest") {
		t.Fatalf("without the required submission digest, replay returned %v", err)
	}
	digest := filepath.Join(stage, "jobs", "one", "agent", submissionDigestFile)
	mustWriteFile(t, digest, []byte(digestBytes(exact)+"\n"), 0o600)
	if patch, _, _, err := retainedProviderEvidence(stage, request); err != nil || patch != preserved {
		t.Fatalf("replay input = %q, want exact copy %q: %v", patch, preserved, err)
	}
	if err := promoteSanitizedPierArtifacts(request, stage); err != nil {
		t.Fatal(err)
	}
	destination := mustArtifactDestination(t, request)
	if _, err := os.Stat(filepath.Join(destination, replayInputDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsanitized replay input was promoted into study evidence: %v", err)
	}
}

func TestMergeRetainedProviderEvidenceKeepsOriginalAgentAndReplayVerifier(t *testing.T) {
	model, effort := mustParseModel(t, modelGrok45+":low")
	request := ExecutionRequest{Task: "example-task", TaskChecksum: "task-checksum", Model: model, Effort: effort, Arm: ArmBaseline}
	originalStage := retainedGrokStageFixture(t, request)
	originalResultPath, err := findPierResultPath(originalStage, request)
	if err != nil {
		t.Fatal(err)
	}
	var originalDocument map[string]json.RawMessage
	data, err := os.ReadFile(originalResultPath) // #nosec G304 -- path is beneath a test-owned temporary directory.
	if err != nil || json.Unmarshal(data, &originalDocument) != nil {
		t.Fatalf("read original result: %v", err)
	}
	originalDocument["future_pier_field"] = json.RawMessage(`{"preserved":true}`)
	data, _ = json.Marshal(originalDocument)
	mustWriteFile(t, originalResultPath, data, 0o600)
	patch, agent, original, err := retainedProviderEvidence(originalStage, request)
	if err != nil {
		t.Fatal(err)
	}
	replayStage := writePierStage(t, request.TaskChecksum, .8, 0)
	checkpoint := pierExecutionCheckpoint{StartedAt: original.StartedAt, ProviderCompletedAt: original.FinishedAt}
	if err := mergeRetainedProviderEvidence(replayStage, originalStage, agent, patch, original, checkpoint, request); err != nil {
		t.Fatal(err)
	}
	merged, err := readPierTaskResult(replayStage, request)
	if err != nil {
		t.Fatal(err)
	}
	if merged.AgentInfo.ModelInfo.Provider != adapterGrok || merged.VerifierResult.Rewards.F2P != .8 ||
		!merged.StartedAt.Equal(original.StartedAt) || !merged.FinishedAt.Equal(original.FinishedAt) {
		t.Fatalf("merged replay result = %#v", merged)
	}
	mergedResultPath, err := findPierResultPath(replayStage, request)
	if err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(mergedResultPath) // #nosec G304 -- path is beneath a test-owned temporary directory.
	var mergedDocument map[string]json.RawMessage
	if err != nil || json.Unmarshal(data, &mergedDocument) != nil || string(mergedDocument["future_pier_field"]) != `{"preserved":true}` {
		t.Fatalf("future Pier result field was not preserved: %v, %s", err, mergedDocument["future_pier_field"])
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(patch)), "agent", "grok.jsonl")); err != nil {
		t.Fatalf("source provider evidence changed: %v", err)
	}
}

func TestMergeRetainedProviderEvidenceFillsMissingFinishTimeFromReplay(t *testing.T) {
	model, effort := mustParseModel(t, modelGrok45+":low")
	request := ExecutionRequest{Task: "example-task", TaskChecksum: "task-checksum", Model: model, Effort: effort, Arm: ArmBaseline}
	originalStage := retainedGrokStageFixture(t, request)
	originalResultPath, err := findPierResultPath(originalStage, request)
	if err != nil {
		t.Fatal(err)
	}
	var originalDocument map[string]json.RawMessage
	data, err := os.ReadFile(originalResultPath) // #nosec G304 -- path is beneath a test-owned temporary directory.
	if err != nil || json.Unmarshal(data, &originalDocument) != nil {
		t.Fatalf("read original result: %v", err)
	}
	delete(originalDocument, "finished_at")
	data, _ = json.Marshal(originalDocument)
	mustWriteFile(t, originalResultPath, data, 0o600)
	patch, agent, original, err := retainedProviderEvidence(originalStage, request)
	if err != nil || original == nil || !original.FinishedAt.IsZero() {
		t.Fatalf("retained evidence = %#v, %v", original, err)
	}
	replayStage := writePierStage(t, request.TaskChecksum, .8, 0)
	replay, err := readPierTaskResult(replayStage, request)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := pierExecutionCheckpoint{StartedAt: original.StartedAt, ProviderCompletedAt: original.StartedAt.Add(time.Second)}
	if err := mergeRetainedProviderEvidence(replayStage, originalStage, agent, patch, original, checkpoint, request); err != nil {
		t.Fatal(err)
	}
	merged, err := readPierTaskResult(replayStage, request)
	if err != nil {
		t.Fatal(err)
	}
	if !merged.StartedAt.Equal(original.StartedAt) || !merged.FinishedAt.Equal(replay.FinishedAt) {
		t.Fatalf("merged timing = started %s finished %s; want original start %s and replay finish %s", merged.StartedAt, merged.FinishedAt, original.StartedAt, replay.FinishedAt)
	}
}

func TestFindPierResultPathIgnoresAggregateJobResult(t *testing.T) {
	request := ExecutionRequest{Task: "example-task", TaskChecksum: "task-checksum"}
	stage := writePierStage(t, request.TaskChecksum, .5, 0)
	jobRoot := filepath.Join(stage, "jobs", "one")
	trialRoot := filepath.Join(jobRoot, "example-task__Abc1234")
	mustMkdirAll(t, trialRoot)
	trialResult := filepath.Join(trialRoot, "result.json")
	if err := os.Rename(filepath.Join(jobRoot, "result.json"), trialResult); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(jobRoot, "result.json"), []byte(`{"stats":{"n_errored_trials":1}}`), 0o600)

	found, err := findPierResultPath(stage, request)
	if err != nil || found != trialResult {
		t.Fatalf("task result path = %q, want %q: %v", found, trialResult, err)
	}
}

func TestVerifierReplayProvenanceIsRecordedOnCanonicalReceipt(t *testing.T) {
	request := recoveryRequestFixture(t)
	request.verifierReplay = true
	if err := writePierExecutionReceipt(request, nil, nil); err != nil {
		t.Fatal(err)
	}
	destination := mustArtifactDestination(t, request)
	receipt := mustReadStudyJSON[pierExecutionReceipt](t, filepath.Join(destination, "execution-receipt.json"))
	if !receipt.VerifierReplayed {
		t.Fatalf("verifier replay provenance omitted: %#v", receipt)
	}
}

func TestSanitizationRedactsCredentialsFromOtherProviderArtifacts(t *testing.T) {
	repo := t.TempDir()
	stage := t.TempDir()
	tokens := []string{"fixture-muse-secret", "fixture-legacy-secret", "fixture-unified-secret", "fixture@example.invalid"}
	mustWriteFile(t, filepath.Join(repo, ".muse-config", "muse", "auth.json"), []byte(`{"providers":{"meta":{"access_token":"`+tokens[0]+`"}}}`), 0o600)
	agy := filepath.Join(repo, ".agy", "antigravity-cli", "antigravity-oauth-token")
	mustWriteFile(t, agy, []byte(`{"token":{"access_token":"`+tokens[1]+`"}}`), 0o600)
	mustWriteFile(t, agy+"-unified", []byte(`{"unified":true,"id_token_email":"`+tokens[3]+`","token":{"access_token":"`+tokens[2]+`"}}`), 0o600)
	artifact := filepath.Join(stage, "provider.log")
	mustWriteFile(t, artifact, []byte("provider output includes "+strings.Join(tokens, " ")), 0o600)
	if err := sanitizePierArtifacts(ExecutionRequest{RepoRoot: repo}, stage); err != nil {
		t.Fatal(err)
	}
	data := mustReadFile(t, artifact)
	for _, token := range tokens {
		if bytes.Contains(data, []byte(token)) {
			t.Fatal("credential leaked into retained benchmark evidence")
		}
	}
	if !bytes.Contains(data, []byte("provider output includes")) {
		t.Fatal("unrelated evidence was lost")
	}
}

func TestSanitizationFailsOnUnreadableCredentialFile(t *testing.T) {
	repo := t.TempDir()
	stage := t.TempDir()
	// A directory at a credential path makes os.ReadFile fail with a
	// non-NotExist error. Sanitization must fail loud rather than continue
	// without those secrets and retain unredacted credentials in artifacts.
	mustMkdirAll(t, filepath.Join(repo, ".codex", "auth.json"))
	if err := sanitizePierArtifacts(ExecutionRequest{RepoRoot: repo}, stage); !errors.Is(err, fsutil.ErrNotRegularFile) || !strings.Contains(err.Error(), "read credential file for artifact sanitization") {
		t.Fatalf("sanitization error = %v, want credential read failure", err)
	}
}

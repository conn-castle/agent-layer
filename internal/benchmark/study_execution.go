package benchmark

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	matrixSelectionSchema          = "deepswe-benchmark-selection"
	matrixSelectionSchemaVersionV1 = 1
	matrixSelectionSchemaVersionV2 = 2
	matrixSelectionSchemaVersion   = 3
	publishedVarianceEstimator     = "unbiased-sample-variance"
	publishedVarianceDenominator   = "n-1"
	// matrixManifestSchema is retained only to read immutable selection-arm
	// evidence produced by the predecessor runner.
	matrixManifestSchema   = "deepswe-matrix-arm-v2"
	studyArmManifestSchema = "deepswe-study-arm-v1"
)

type matrixSelection struct {
	Schema        string `json:"schema"`
	SchemaVersion int    `json:"schemaVersion"`
	Dataset       string `json:"dataset,omitempty"`
	Snapshot      struct {
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
	} `json:"snapshot"`
	Selector struct {
		Model             string  `json:"model"`
		Reasoning         string  `json:"reasoning"`
		BudgetUSD         float64 `json:"budgetUsd"`
		IterationsPerTask int     `json:"iterationsPerTask"`
		CostSource        string  `json:"costSource,omitempty"`
	} `json:"selector"`
	EstimatedPublishedSpendUSD float64               `json:"estimatedPublishedSpendUsd"`
	ManualExclusions           []string              `json:"manualExclusions,omitempty"`
	Tasks                      []matrixSelectionTask `json:"tasks"`
}

func (selection matrixSelection) isSWERebench() bool {
	return selection.Schema == sweRebenchSelectionSchema
}

func (selection matrixSelection) benchmarkSource() string {
	if selection.isSWERebench() {
		return BenchmarkSourceSWERebenchV2
	}
	return BenchmarkSourceDeepSWE
}

func (selection matrixSelection) benchmarkDataset() string {
	if selection.isSWERebench() {
		return selection.Dataset
	}
	return ""
}

func (selection matrixSelection) supportsPublishedProxy() bool {
	return (selection.Schema == matrixSelectionSchema && selection.SchemaVersion == matrixSelectionSchemaVersion) ||
		selection.Schema == sweRebenchSelectionSchema
}

type matrixSelectionTask struct {
	ID          string  `json:"id"`
	Repetitions int     `json:"repetitions"`
	Weight      float64 `json:"weight"`
	Calibration struct {
		Intercept float64 `json:"intercept"`
		Slope     float64 `json:"slope"`
	} `json:"calibration"`
	PublishedMeanCostUSD float64                      `json:"publishedMeanCostUsd"`
	PublishedVariance    *matrixPublishedTaskVariance `json:"publishedVariance,omitempty"`
}

// matrixPublishedTaskVariance is the pinned published-run evidence used by
// schema-v3 selections for published_proxy inference.
type matrixPublishedTaskVariance struct {
	ConfigurationID     string  `json:"configurationId"`
	PublishedModel      string  `json:"publishedModel"`
	PublishedReasoning  string  `json:"publishedReasoning"`
	SampleSize          int     `json:"sampleSize"`
	SampleVariance      float64 `json:"sampleVariance"`
	VarianceEstimator   string  `json:"varianceEstimator"`
	VarianceDenominator string  `json:"varianceDenominator"`
}

type matrixPreparation struct {
	selection                  matrixSelection
	taskConcurrency            int
	selectionID                string
	stateDir                   string
	tasks                      []benchmarkPlanTask
	checksums                  map[string]string
	environments               map[string]string
	authentication             map[string]AuthenticationPreflight
	arms                       []matrixArm
	retainedPreflightTask      string
	retainedPreflightReadiness *loadedTaskReadiness
}

type matrixArm struct {
	ID                             string
	Label                          string
	Mode                           string
	BenchmarkSource                string
	Dataset                        string
	StateDir                       string
	Loaded                         loadedBenchmarkPlan
	Bundle                         *TreatmentBundle
	AdapterSHA256                  string
	AgentTimeoutMultiplier         float64
	IgnoreProviderClientInManifest bool
}

type matrixArmManifest struct {
	SchemaVersion          string            `json:"schema_version"`
	SelectionID            string            `json:"selection_id"`
	CreatedAt              time.Time         `json:"created_at"`
	Label                  string            `json:"label"`
	Mode                   string            `json:"mode"`
	Model                  string            `json:"model"`
	Reasoning              string            `json:"reasoning"`
	ProviderClient         string            `json:"provider_client_version"`
	TaskChecksums          map[string]string `json:"task_checksums"`
	Repetitions            map[string]int    `json:"repetitions"`
	AgentTimeoutMultiplier float64           `json:"agent_timeout_multiplier,omitempty"`
	TreatmentHash          string            `json:"treatment_manifest_hash,omitempty"`
}

// studyArmManifest is the immutable manifest written by the public study
// runner. matrixArmManifest above is intentionally legacy-reader-only.
type studyArmManifest struct {
	SchemaVersion          string            `json:"schema_version"`
	SelectionID            string            `json:"selection_id"`
	CreatedAt              time.Time         `json:"created_at"`
	Label                  string            `json:"label"`
	Mode                   string            `json:"mode"`
	Model                  string            `json:"model"`
	Reasoning              string            `json:"reasoning"`
	ProviderClient         string            `json:"provider_client_version"`
	TaskChecksums          map[string]string `json:"task_checksums"`
	Repetitions            map[string]int    `json:"repetitions"`
	AgentTimeoutMultiplier float64           `json:"agent_timeout_multiplier"`
	TreatmentHash          string            `json:"treatment_manifest_hash,omitempty"`
	AdapterSHA256          string            `json:"adapter_sha256,omitempty"`
}

type matrixJob struct {
	arm  *matrixArm
	cell planCell
}

const studyExecutionLockFile = ".execution.lock"

type studyExecutionLock struct {
	file *os.File
}

func acquireStudyExecutionLock(arms []matrixArm) (*studyExecutionLock, error) {
	root := filepath.Dir(arms[0].StateDir)
	for _, arm := range arms[1:] {
		if filepath.Dir(arm.StateDir) != root {
			return nil, fmt.Errorf("study experiments do not share one execution root")
		}
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create study execution root: %w", err)
	}
	path := filepath.Join(root, studyExecutionLockFile)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- path is under the content-addressed private study state root.
	if err != nil {
		return nil, fmt.Errorf("open study execution lock: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil { //nolint:gosec // supported Unix file descriptors are small non-negative ints.
		closeErr := file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			if closeErr != nil {
				return nil, fmt.Errorf("study execution is already in progress; close lock: %w", closeErr)
			}
			return nil, fmt.Errorf("study execution is already in progress")
		}
		return nil, fmt.Errorf("lock study execution: %w", errors.Join(err, closeErr))
	}
	return &studyExecutionLock{file: file}, nil
}

func (lock *studyExecutionLock) release() error {
	unlockErr := unix.Flock(int(lock.file.Fd()), unix.LOCK_UN) //nolint:gosec // supported Unix file descriptors are small non-negative ints.
	closeErr := lock.file.Close()
	if err := errors.Join(unlockErr, closeErr); err != nil {
		return fmt.Errorf("release study execution lock: %w", err)
	}
	return nil
}

type planCell struct {
	task    string
	attempt int
}

func loadMatrixSelection(path string, data []byte) (matrixSelection, string, error) {
	if len(data) == 0 {
		info, err := os.Lstat(path)
		if err != nil {
			return matrixSelection{}, "", fmt.Errorf("inspect benchmark selection: %w", err)
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxStudySelectionBytes {
			return matrixSelection{}, "", fmt.Errorf("benchmark selection must be a non-empty JSON file no larger than %d bytes", maxStudySelectionBytes)
		}
		data, err = os.ReadFile(path) // #nosec G304 -- explicit study input.
		if err != nil {
			return matrixSelection{}, "", fmt.Errorf("read benchmark selection: %w", err)
		}
	}
	if len(data) == 0 || len(data) > maxStudySelectionBytes {
		return matrixSelection{}, "", fmt.Errorf("benchmark selection must be non-empty and no larger than %d bytes", maxStudySelectionBytes)
	}
	var selection matrixSelection
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&selection); err != nil {
		return matrixSelection{}, "", fmt.Errorf("decode benchmark selection: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return matrixSelection{}, "", fmt.Errorf("benchmark selection contains trailing JSON")
	}
	if err := validateMatrixSelection(selection); err != nil {
		return matrixSelection{}, "", err
	}
	selectionID, err := hashCanonical(selection)
	if err != nil {
		return matrixSelection{}, "", fmt.Errorf("identify benchmark selection: %w", err)
	}
	return selection, selectionID, nil
}

func validMatrixSelectionSchemaVersion(version int) bool {
	return version == matrixSelectionSchemaVersionV1 || version == matrixSelectionSchemaVersionV2 || version == matrixSelectionSchemaVersion
}

func validateMatrixSelection(selection matrixSelection) error {
	if selection.Schema == sweRebenchSelectionSchema {
		return validateSWERebenchMatrixSelection(selection)
	}
	if selection.Schema != matrixSelectionSchema ||
		!validMatrixSelectionSchemaVersion(selection.SchemaVersion) ||
		selection.Dataset != "" || selection.Selector.CostSource != "" ||
		selection.Snapshot.URL != DeepSWETrialsSourceURL || len(selection.Snapshot.SHA256) != 64 ||
		selection.Selector.BudgetUSD <= 0 || selection.Selector.IterationsPerTask < 1 ||
		selection.Selector.IterationsPerTask > 4 || selection.EstimatedPublishedSpendUSD <= 0 ||
		selection.EstimatedPublishedSpendUSD-selection.Selector.BudgetUSD > 1e-9 || len(selection.Tasks) == 0 {
		return fmt.Errorf("unsupported or invalid DeepSWE benchmark selection")
	}
	// Schema v1 is accepted solely for immutable historical selections. The
	// manual-exclusion extension was introduced with v2, so treating it as v1
	// would create a new, non-historical selection under the old contract.
	if selection.SchemaVersion == matrixSelectionSchemaVersionV1 && len(selection.ManualExclusions) > 0 {
		return fmt.Errorf("benchmark selection schema v1 does not support manual exclusions")
	}
	model, effort, err := ParseModelSelection(modelNameForPublished(selection.Selector.Model) + ":" + selection.Selector.Reasoning)
	if err != nil {
		return fmt.Errorf(
			"benchmark selection selector model %q with reasoning %q is invalid (historical identifiers: %s; new identities use provider/model): %w",
			selection.Selector.Model,
			selection.Selector.Reasoning,
			strings.Join(historicalPublishedModelIdentifiers(), ", "),
			err,
		)
	}
	if model.PublishedIdentifier != selection.Selector.Model || effort != selection.Selector.Reasoning {
		return fmt.Errorf(
			"benchmark selection selector model %q with reasoning %q must use exact canonical spelling (historical identifiers: %s)",
			selection.Selector.Model,
			selection.Selector.Reasoning,
			strings.Join(historicalPublishedModelIdentifiers(), ", "),
		)
	}
	seen, excluded := map[string]bool{}, map[string]bool{}
	for _, task := range selection.ManualExclusions {
		if !validTaskName(BenchmarkSourceDeepSWE, task) || excluded[task] {
			return fmt.Errorf("benchmark selection contains invalid manual exclusions")
		}
		excluded[task] = true
	}
	var weight, cost float64
	var publishedConfigurationID string
	for _, task := range selection.Tasks {
		if !validTaskName(BenchmarkSourceDeepSWE, task.ID) || seen[task.ID] || excluded[task.ID] || task.Repetitions != selection.Selector.IterationsPerTask || task.Weight <= 0 || !finite(task.Weight) || !finite(task.Calibration.Intercept) || !finite(task.Calibration.Slope) || task.PublishedMeanCostUSD <= 0 || !finite(task.PublishedMeanCostUSD) {
			return fmt.Errorf("benchmark selection contains an invalid task allocation")
		}
		if selection.SchemaVersion == matrixSelectionSchemaVersion {
			if err := validatePublishedTaskVariance(task.PublishedVariance, selection.Selector.Model, selection.Selector.Reasoning); err != nil {
				return fmt.Errorf("benchmark selection task %q: %w", task.ID, err)
			}
			if publishedConfigurationID == "" {
				publishedConfigurationID = task.PublishedVariance.ConfigurationID
			} else if task.PublishedVariance.ConfigurationID != publishedConfigurationID {
				return fmt.Errorf("benchmark selection published evidence mixes configuration identities %q and %q", publishedConfigurationID, task.PublishedVariance.ConfigurationID)
			}
		} else if task.PublishedVariance != nil {
			return fmt.Errorf("benchmark selection schema v%d does not support published variance evidence", selection.SchemaVersion)
		}
		seen[task.ID] = true
		weight += task.Weight
		cost += task.PublishedMeanCostUSD * float64(task.Repetitions)
	}
	if math.Abs(weight-1) > 1e-9 || math.Abs(cost-selection.EstimatedPublishedSpendUSD) > 1e-9 {
		return fmt.Errorf("benchmark selection weights or costs do not reconcile")
	}
	return nil
}

func validateSWERebenchMatrixSelection(selection matrixSelection) error {
	if selection.Schema != sweRebenchSelectionSchema ||
		selection.SchemaVersion != sweRebenchSelectionSchemaVersion ||
		selection.Dataset != SWERebenchV2Dataset ||
		selection.Snapshot.URL != SWERebenchV2TrajectoriesSourceURL ||
		!validLowerHex64(selection.Snapshot.SHA256) ||
		selection.Selector.BudgetUSD <= 0 || !finite(selection.Selector.BudgetUSD) ||
		selection.Selector.IterationsPerTask < 1 || selection.Selector.IterationsPerTask > 5 ||
		(selection.Selector.CostSource != sweRebenchCostSourcePublished && selection.Selector.CostSource != sweRebenchCostSourceEstimatedFromTokens) ||
		selection.EstimatedPublishedSpendUSD <= 0 || !finite(selection.EstimatedPublishedSpendUSD) ||
		selection.EstimatedPublishedSpendUSD-selection.Selector.BudgetUSD > 1e-9 ||
		len(selection.Tasks) == 0 {
		return fmt.Errorf("unsupported or invalid SWE-rebench benchmark selection")
	}
	model, effort, err := ParseModelSelection(modelNameForPublished(selection.Selector.Model) + ":" + selection.Selector.Reasoning)
	if err != nil {
		return fmt.Errorf(
			"benchmark selection selector model %q with reasoning %q is invalid: %w",
			selection.Selector.Model,
			selection.Selector.Reasoning,
			err,
		)
	}
	if model.PublishedIdentifier != selection.Selector.Model || effort != selection.Selector.Reasoning {
		return fmt.Errorf(
			"benchmark selection selector model %q with reasoning %q must use exact canonical spelling",
			selection.Selector.Model,
			selection.Selector.Reasoning,
		)
	}
	seen, excluded := map[string]bool{}, map[string]bool{}
	for _, task := range selection.ManualExclusions {
		if !validTaskName(BenchmarkSourceSWERebenchV2, task) || excluded[task] {
			return fmt.Errorf("benchmark selection contains invalid manual exclusions")
		}
		excluded[task] = true
	}
	var weight, cost float64
	var publishedConfigurationID string
	for _, task := range selection.Tasks {
		if isSWERebenchOfflineUngradableTask(task.ID) {
			return fmt.Errorf("benchmark selection task %q requires verifier network access in %s and cannot be graded offline", task.ID, SWERebenchV2Dataset)
		}
		if !validTaskName(BenchmarkSourceSWERebenchV2, task.ID) || seen[task.ID] || excluded[task.ID] ||
			task.Repetitions != selection.Selector.IterationsPerTask || task.Weight <= 0 || !finite(task.Weight) ||
			!finite(task.Calibration.Intercept) || !finite(task.Calibration.Slope) ||
			task.PublishedMeanCostUSD <= 0 || !finite(task.PublishedMeanCostUSD) {
			return fmt.Errorf("benchmark selection contains an invalid task allocation")
		}
		if err := validateSWERebenchPublishedTaskVariance(task.PublishedVariance, model, selection.Selector.Model, selection.Selector.Reasoning); err != nil {
			return fmt.Errorf("benchmark selection task %q: %w", task.ID, err)
		}
		if publishedConfigurationID == "" {
			publishedConfigurationID = task.PublishedVariance.ConfigurationID
		} else if task.PublishedVariance.ConfigurationID != publishedConfigurationID {
			return fmt.Errorf("benchmark selection published evidence mixes configuration identities %q and %q", publishedConfigurationID, task.PublishedVariance.ConfigurationID)
		}
		seen[task.ID] = true
		weight += task.Weight
		cost += task.PublishedMeanCostUSD * float64(task.Repetitions)
	}
	if math.Abs(weight-1) > 1e-9 || math.Abs(cost-selection.EstimatedPublishedSpendUSD) > 1e-9 {
		return fmt.Errorf("benchmark selection weights or costs do not reconcile")
	}
	return nil
}

func validateSWERebenchPublishedTaskVariance(evidence *matrixPublishedTaskVariance, model Model, selectorModel, selectorReasoning string) error {
	if evidence == nil {
		return fmt.Errorf("SWE-rebench selection requires pinned published variance evidence")
	}
	if evidence.SampleSize < 2 {
		return fmt.Errorf("published sample size must be at least 2, got %d", evidence.SampleSize)
	}
	if !finite(evidence.SampleVariance) || evidence.SampleVariance < 0 {
		return fmt.Errorf("published sample variance must be finite and non-negative")
	}
	if strings.TrimSpace(evidence.PublishedModel) == "" || strings.TrimSpace(evidence.PublishedReasoning) == "" || strings.TrimSpace(evidence.ConfigurationID) == "" {
		return fmt.Errorf("published configuration identity is invalid")
	}
	if evidence.VarianceEstimator != publishedVarianceEstimator || evidence.VarianceDenominator != publishedVarianceDenominator {
		return fmt.Errorf("published variance estimator must be %s with denominator %s", publishedVarianceEstimator, publishedVarianceDenominator)
	}
	reasoningMatches := evidence.PublishedReasoning == selectorReasoning || (evidence.PublishedReasoning == "n/a" && selectorReasoning == effortNone)
	if !reasoningMatches || dispatchModel(model) != evidence.PublishedModel {
		return fmt.Errorf("published evidence for %s (%s/%s) does not correspond to selector %s/%s", evidence.ConfigurationID, evidence.PublishedModel, evidence.PublishedReasoning, selectorModel, selectorReasoning)
	}
	return nil
}

func validLowerHex64(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func validatePublishedTaskVariance(evidence *matrixPublishedTaskVariance, selectorModel, selectorReasoning string) error {
	if evidence == nil {
		return fmt.Errorf("schema v3 requires pinned published variance evidence")
	}
	if evidence.SampleSize < 2 {
		return fmt.Errorf("published sample size must be at least 2, got %d", evidence.SampleSize)
	}
	if !finite(evidence.SampleVariance) || evidence.SampleVariance < 0 {
		return fmt.Errorf("published sample variance must be finite and non-negative")
	}
	if strings.TrimSpace(evidence.PublishedModel) == "" || strings.TrimSpace(evidence.PublishedReasoning) == "" || strings.TrimSpace(evidence.ConfigurationID) == "" {
		return fmt.Errorf("published configuration identity is invalid")
	}
	expectedID := evidence.PublishedModel + "::" + evidence.PublishedReasoning
	if evidence.ConfigurationID != expectedID {
		return fmt.Errorf("published configuration identity %q is incoherent with published model %q and reasoning %q", evidence.ConfigurationID, evidence.PublishedModel, evidence.PublishedReasoning)
	}
	if evidence.VarianceEstimator != publishedVarianceEstimator || evidence.VarianceDenominator != publishedVarianceDenominator {
		return fmt.Errorf("published variance estimator must be %s with denominator %s", publishedVarianceEstimator, publishedVarianceDenominator)
	}
	if evidence.PublishedReasoning != selectorReasoning || selectorModelForPublishedConfiguration(evidence.PublishedModel, evidence.PublishedReasoning) != selectorModel {
		return fmt.Errorf("published evidence for %s does not correspond to selector %s/%s", evidence.ConfigurationID, selectorModel, selectorReasoning)
	}
	return nil
}

// selectorModelForPublishedConfiguration maps a DeepSWE published configuration
// identity onto the exact selector model the benchmark CLI accepts.
const (
	deepSWEPublishedGrok45      = "grok-4-5"
	deepSWEPublishedGrok46      = "grok-4-6"
	deepSWEPublishedGeminiFlash = "gemini-3-5-flash"
)

func selectorModelForPublishedConfiguration(publishedModel, reasoning string) string {
	switch publishedModel {
	case deepSWEPublishedGrok45:
		return modelGrok45
	case deepSWEPublishedGrok46:
		return modelGrok46
	case deepSWEPublishedGeminiFlash:
		if reasoning == effortLow || reasoning == effortMedium || reasoning == effortHigh {
			return "gemini-3.5-flash-" + reasoning
		}
	}
	return publishedModel
}

func validateMatrixTaskFilter(selection matrixSelection, tasks []string) error {
	selected, seen := map[string]bool{}, map[string]bool{}
	for _, task := range selection.Tasks {
		selected[task.ID] = true
	}
	for _, task := range tasks {
		if !selected[task] {
			return fmt.Errorf("benchmark study task %q is not in the selection", task)
		}
		if seen[task] {
			return fmt.Errorf("duplicate benchmark study task filter %q", task)
		}
		seen[task] = true
	}
	return nil
}

func expectedStudyArmManifest(selectionID string, tasks []benchmarkPlanTask, checksums map[string]string, arm *matrixArm) studyArmManifest {
	treatmentHash := ""
	if arm.Bundle != nil {
		treatmentHash = arm.Bundle.ManifestHash
	}
	manifest := studyArmManifest{SchemaVersion: studyArmManifestSchema, SelectionID: selectionID, Label: arm.Label, Mode: arm.Mode, Model: arm.Loaded.Model.PublishedIdentifier, Reasoning: arm.Loaded.Effort, ProviderClient: arm.Loaded.Model.ProviderClientVersion, TaskChecksums: copyStringMap(checksums), Repetitions: repetitionsForTasks(tasks), TreatmentHash: treatmentHash, AdapterSHA256: arm.AdapterSHA256, AgentTimeoutMultiplier: arm.AgentTimeoutMultiplier}
	if arm.IgnoreProviderClientInManifest {
		manifest.ProviderClient = ""
	}
	return manifest
}

func repetitionsForTasks(tasks []benchmarkPlanTask) map[string]int {
	repetitions := make(map[string]int, len(tasks))
	for _, task := range tasks {
		repetitions[task.ID] = task.RepetitionsPerArm
	}
	return repetitions
}

func validateStudyArmManifest(selectionID string, tasks []benchmarkPlanTask, checksums map[string]string, arm *matrixArm) error {
	err := compareStudyArmManifest(selectionID, tasks, checksums, arm)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func ensureStudyArmManifest(selectionID string, tasks []benchmarkPlanTask, checksums map[string]string, arm *matrixArm) error {
	path := filepath.Join(arm.StateDir, "manifest.json")
	if _, err := os.Stat(path); err == nil {
		return validateStudyArmManifest(selectionID, tasks, checksums, arm)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect study arm manifest: %w", err)
	}
	manifest := expectedStudyArmManifest(selectionID, tasks, checksums, arm)
	manifest.CreatedAt = time.Now().UTC()
	return writeJSON(path, manifest)
}

func requireStudyArmManifest(selectionID string, tasks []benchmarkPlanTask, checksums map[string]string, arm *matrixArm) error {
	err := compareStudyArmManifest(selectionID, tasks, checksums, arm)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("study arm %q is missing its immutable manifest", arm.Label)
	}
	return err
}

func compareStudyArmManifest(selectionID string, tasks []benchmarkPlanTask, checksums map[string]string, arm *matrixArm) error {
	path := filepath.Join(arm.StateDir, "manifest.json")
	var existing studyArmManifest
	if err := readStudyJSON(path, &existing); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return err
		}
		return fmt.Errorf("read study arm manifest: %w", err)
	}
	expected := expectedStudyArmManifest(selectionID, tasks, checksums, arm)
	expected.CreatedAt = existing.CreatedAt
	expectedJSON, _ := json.Marshal(expected)
	existingJSON, _ := json.Marshal(existing)
	if string(expectedJSON) != string(existingJSON) {
		return fmt.Errorf("study arm %q conflicts with its immutable manifest", arm.Label)
	}
	return nil
}

// studyCellRequest identifies one study cell for execution or checkpoint matching.
func studyCellRequest(repoRoot string, arm *matrixArm, task string, attempt int, checksum, environment string) ExecutionRequest {
	return ExecutionRequest{
		RepoRoot: repoRoot, EvidenceDir: arm.StateDir, Attempt: attempt, Task: task,
		BenchmarkSource: arm.BenchmarkSource, Dataset: arm.Dataset,
		Experiment: arm.Label, Model: arm.Loaded.Model, Effort: arm.Loaded.Effort, Arm: arm.Mode,
		Bundle: arm.Bundle, AgentTimeoutMultiplier: arm.AgentTimeoutMultiplier,
		TaskChecksum: checksum, EnvironmentIdentity: environment,
	}
}

func missingStudyJobs(checksums, environments map[string]string, arms []matrixArm, tasks []string, concurrency int) ([]matrixJob, error) {
	selected := map[string]bool{}
	for _, task := range tasks {
		selected[task] = true
	}
	var jobs []matrixJob
	for taskIndex := range arms[0].Loaded.Plan.Tasks {
		for index := range arms {
			arm := &arms[index]
			task := arm.Loaded.Plan.Tasks[taskIndex]
			if len(selected) > 0 && !selected[task.ID] {
				continue
			}
			for attempt := 1; attempt <= task.RepetitionsPerArm; attempt++ {
				state, _, err := inspectStudyCell(*arm, task.ID, attempt, checksums[task.ID], environments[task.ID])
				if err != nil {
					return nil, err
				}
				if state == studyCellMissing {
					jobs = append(jobs, matrixJob{arm: arm, cell: planCell{task: task.ID, attempt: attempt}})
				}
			}
		}
	}
	// Serial runs keep each task's image until all its cells finish. Parallel
	// runs prioritize each repetition across the full task and arm matrix.
	if concurrency > 1 {
		slices.SortStableFunc(jobs, func(a, b matrixJob) int {
			return cmp.Compare(a.cell.attempt, b.cell.attempt)
		})
	}
	return jobs, nil
}

func executeMatrix(ctx context.Context, repoRoot string, checksums, environments map[string]string, arms []matrixArm, tasks []string, concurrency int, executor TaskExecutor, onCellStart func(matrixJob), onCellComplete ...func(matrixJob, AttemptResult)) (returnErr error) {
	if concurrency < 1 {
		return fmt.Errorf("study execution requires at least one task worker, got %d", concurrency)
	}
	if len(arms) == 0 {
		return fmt.Errorf("study execution requires an experiment")
	}
	executionLock, err := acquireStudyExecutionLock(arms)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, executionLock.release())
	}()
	var notify func(matrixJob, AttemptResult)
	if len(onCellComplete) > 0 {
		notify = onCellComplete[0]
	}
	jobs, err := missingStudyJobs(checksums, environments, arms, tasks, concurrency)
	if err != nil {
		return err
	}
	if len(jobs) == 0 {
		return nil
	}
	// Stop assigning new paid cells after the first failure, but let already
	// running cells finish and persist their provider/verifier evidence. A
	// sibling infrastructure failure must never turn healthy paid calls into
	// artificial caller cancellations.
	scheduleCtx, stopScheduling := context.WithCancel(ctx)
	defer stopScheduling()
	queue := make(chan matrixJob)
	var failures []error
	var lock sync.Mutex
	var notifyLock sync.Mutex
	var workers sync.WaitGroup
	for worker := 0; worker < concurrency; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range queue {
				if scheduleCtx.Err() != nil {
					return
				}
				if onCellStart != nil {
					notifyLock.Lock()
					onCellStart(job)
					notifyLock.Unlock()
				}
				eventID, eventErr := NewEventID()
				err := eventErr
				if err == nil {
					var result AttemptResult
					// A failed paid provider event is immutable evidence.  A fresh
					// `benchmark run` may explicitly resume it, but this invocation
					// must return the infrastructure failure rather than retrying it.
					request := studyCellRequest(repoRoot, job.arm, job.cell.task, job.cell.attempt, checksums[job.cell.task], environments[job.cell.task])
					request.EventID = eventID
					request.ResumeFailedInfrastructure = true
					result, err = executor.Execute(ctx, request)
					if err == nil && result.Validate() != nil {
						err = fmt.Errorf("returned invalid evidence")
					}
					if err == nil && result.Status != statusSuccess {
						err = fmt.Errorf("execution failed: %s", result.Error)
					}
					if err == nil {
						result.InvocationWorkers = concurrency
						err = writeJSON(armResultPath(job.arm.StateDir, job.cell.task, job.cell.attempt), result)
						if err == nil && notify != nil {
							// Callers commonly stream to a CLI writer or update an
							// invocation total. Serialize those completion events so
							// worker parallelism cannot race accounting or output.
							notifyLock.Lock()
							notify(job, result)
							notifyLock.Unlock()
						}
					}
				}
				if err != nil {
					lock.Lock()
					failures = append(failures, fmt.Errorf("%s: %s repetition %d: %w", job.arm.Label, job.cell.task, job.cell.attempt, err))
					lock.Unlock()
					stopScheduling()
					return
				}
			}
		}()
	}
send:
	for _, job := range jobs {
		select {
		case queue <- job:
		case <-scheduleCtx.Done():
			break send
		}
	}
	close(queue)
	workers.Wait()
	if err := errors.Join(failures...); err != nil {
		return err
	}
	return context.Cause(ctx)
}

package benchmark

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// mustWriteFile writes data to path, creating missing parent directories.
func mustWriteFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	mustMkdirAll(t, filepath.Dir(path))
	require.NoError(t, os.WriteFile(path, data, mode))
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(path, 0o700))
}

func mustRemove(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.Remove(path))
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned path.
	require.NoError(t, err)
	return data
}

func mustMarshalJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return data
}

func mustWriteJSON(t *testing.T, path string, value any) {
	t.Helper()
	require.NoError(t, writeJSON(path, value))
}

func mustReadStudyJSON[T any](t *testing.T, path string) T {
	t.Helper()
	var value T
	require.NoError(t, readStudyJSON(path, &value))
	return value
}

func mustParseModel(t *testing.T, selection string) (Model, string) {
	t.Helper()
	model, effort, err := ParseModelSelection(selection)
	require.NoError(t, err)
	return model, effort
}

func mustRunTestStudy(t *testing.T, checks studyChecks, root string) StudyOutcome {
	t.Helper()
	outcome, err := runTestStudy(t, checks, root)
	require.NoError(t, err)
	return outcome
}

func mustArtifactDestination(t *testing.T, request ExecutionRequest) string {
	t.Helper()
	destination, err := artifactDestination(request)
	require.NoError(t, err)
	return destination
}

// deepSWEStatePath joins parts below root's DeepSWE benchmark state directory.
func deepSWEStatePath(root string, parts ...string) string {
	return filepath.Join(benchmarkStateRoot(root, BenchmarkSourceDeepSWE), filepath.Join(parts...))
}

func matrixSelectionFixture() matrixSelection {
	var selection matrixSelection
	selection.Schema, selection.SchemaVersion = matrixSelectionSchema, matrixSelectionSchemaVersionV2
	selection.Snapshot.URL, selection.Snapshot.SHA256 = DeepSWETrialsSourceURL, strings.Repeat("a", 64)
	selection.Selector.Model, selection.Selector.Reasoning, selection.Selector.BudgetUSD, selection.Selector.IterationsPerTask = publishedLuna, effortLow, .2, 1
	selection.EstimatedPublishedSpendUSD = .2
	selection.Tasks = []matrixSelectionTask{{ID: "first-task", Repetitions: 1, Weight: .25, Calibration: struct {
		Intercept float64 `json:"intercept"`
		Slope     float64 `json:"slope"`
	}{.1, .8}, PublishedMeanCostUSD: .1}, {ID: "second-task", Repetitions: 1, Weight: .75, Calibration: struct {
		Intercept float64 `json:"intercept"`
		Slope     float64 `json:"slope"`
	}{.2, .5}, PublishedMeanCostUSD: .1}}
	return selection
}

func matrixSelectionFixtureV3(sampleVariance float64) matrixSelection {
	selection := matrixSelectionFixture()
	selection.SchemaVersion = matrixSelectionSchemaVersion
	for index := range selection.Tasks {
		selection.Tasks[index].PublishedVariance = lunaPublishedVariance(sampleVariance)
	}
	return selection
}

func lunaPublishedVariance(sampleVariance float64) *matrixPublishedTaskVariance {
	return &matrixPublishedTaskVariance{
		ConfigurationID:     publishedLuna + "::" + effortLow,
		PublishedModel:      publishedLuna,
		PublishedReasoning:  effortLow,
		SampleSize:          4,
		SampleVariance:      sampleVariance,
		VarianceEstimator:   publishedVarianceEstimator,
		VarianceDenominator: publishedVarianceDenominator,
	}
}

func matrixArmFixture(root, label, mode string, model Model, effort string, tasks []benchmarkPlanTask) matrixArm {
	loaded := loadedBenchmarkPlan{Model: model, Effort: effort}
	loaded.Plan.Tasks = append([]benchmarkPlanTask(nil), tasks...)
	return matrixArm{ID: strings.Repeat("c", 64), Label: label, Mode: mode, StateDir: filepath.Join(root, strings.ReplaceAll(label, " ", "-")), Loaded: loaded, IgnoreProviderClientInManifest: true}
}

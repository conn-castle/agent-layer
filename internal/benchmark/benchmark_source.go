package benchmark

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const (
	sweRebenchSelectionSchema               = "swe-rebench-benchmark-selection"
	sweRebenchSelectionSchemaVersion        = 1
	sweRebenchCostSourcePublished           = "published"
	sweRebenchCostSourceEstimatedFromTokens = "estimated_from_tokens"
	harborDatasetManifestSchema             = "swe-rebench-harbor-dataset-v1"
	sweRebenchReadinessContractSchema       = "swe-rebench-task-readiness-v1"
	sweRebenchReadinessReceiptSchema        = "swe-rebench-task-readiness-certification-v1"
	sweRebenchReadinessAuditSchema          = "swe-rebench-readiness-audit-v1"
	sweRebenchRuntimePreflightReceiptSchema = "swe-rebench-runtime-preflight-v1"
)

const sweRebenchReadinessCheck = `#!/bin/bash
set -euo pipefail
command -v git >/dev/null 2>&1 || { echo "git is required in task container" >&2; exit 1; }
py=""
if command -v python3 >/dev/null 2>&1; then
  py=$(command -v python3)
else
  uv_bin=$(command -v uv 2>/dev/null || true)
  if [ -z "$uv_bin" ] && [ -x /root/.local/bin/uv ]; then
    uv_bin=/root/.local/bin/uv
  fi
  if [ -n "$uv_bin" ]; then
    py=$(cd / && "$uv_bin" --no-cache python find --no-config --no-project --no-python-downloads 3 2>/dev/null || true)
  fi
fi
if [ -z "$py" ] || [ ! -x "$py" ]; then
  echo "python3 (or an offline uv-managed Python 3) is required in task container" >&2
  exit 1
fi
ws=""
for candidate in "$PWD" /app /testbed /workspace /repo; do
  if [ -n "$candidate" ] && git -c safe.directory='*' -C "$candidate" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    ws=$(git -c safe.directory='*' -C "$candidate" rev-parse --show-toplevel)
    break
  fi
done
if [ -z "$ws" ]; then
  echo "Unable to locate git workspace from $PWD" >&2
  exit 1
fi
base=$(git -c safe.directory='*' -C "$ws" rev-parse HEAD)
git -c safe.directory='*' -C "$ws" merge-tree --write-tree --no-messages "$base" "$base" >/dev/null
"$py" -IS -c 'import json, sys; assert sys.version_info[0] == 3'
`

type benchmarkTarget struct {
	source  string
	dataset string
}

type harborDatasetManifest struct {
	Schema        string            `json:"schema"`
	HarborVersion string            `json:"harbor_version"`
	Dataset       string            `json:"dataset"`
	ReleaseDigest string            `json:"release_digest"`
	TaskCount     int               `json:"task_count"`
	TaskChecksums map[string]string `json:"task_checksums"`
}

type harborReleaseSpec struct {
	taskCount     int
	releaseDigest string
}

// pinnedDatasets keeps acquisition and cache validation on the same release
// for the lifetime of a study or readiness audit.
type pinnedDatasets struct {
	preparedDeepSWE string // An already prepared checkout needs no Git acquisition.
	download        func(context.Context, string, string) ([]byte, error)
	release         harborReleaseSpec
}

func defaultPinnedDatasets() pinnedDatasets {
	return pinnedDatasets{
		download: runHarborDownloadCommand,
		release: harborReleaseSpec{
			taskCount:     SWERebenchV2TaskCount,
			releaseDigest: SWERebenchV2ReleaseDigest,
		},
	}
}

func runHarborDownloadCommand(ctx context.Context, dataset, outputDir string) ([]byte, error) {
	command := exec.CommandContext(
		ctx,
		commandUVX,
		"--from", "harbor=="+HarborVersion,
		"harbor", "download", dataset,
		"--export", "--output-dir", outputDir,
	) // #nosec G204 -- Harbor version and dataset reference are pinned benchmark inputs.
	return command.CombinedOutput()
}

// NormalizeBenchmarkSource trims and validates a benchmark source identifier,
// defaulting an empty value to DeepSWE.
func NormalizeBenchmarkSource(source string) (string, error) {
	return normalizeBenchmarkSource(source)
}

func normalizeBenchmarkSource(source string) (string, error) {
	switch strings.TrimSpace(source) {
	case "", BenchmarkSourceDeepSWE:
		return BenchmarkSourceDeepSWE, nil
	case BenchmarkSourceSWERebenchV2:
		return BenchmarkSourceSWERebenchV2, nil
	default:
		return "", fmt.Errorf("unsupported benchmark source %q (supported: %s, %s)", source, BenchmarkSourceDeepSWE, BenchmarkSourceSWERebenchV2)
	}
}

func isSWERebenchSource(source string) bool {
	return source == BenchmarkSourceSWERebenchV2
}

func benchmarkDisplayName(source string) string {
	if isSWERebenchSource(source) {
		return "SWE-rebench V2"
	}
	return "DeepSWE"
}

func benchmarkStateRoot(repoRoot, source string) string {
	dir := "deepswe"
	if isSWERebenchSource(source) {
		dir = "swe-rebench"
	}
	return filepath.Join(repoRoot, ".agent-layer", "state", "benchmarks", dir)
}

func harborDatasetShortName(dataset string) (string, error) {
	if dataset != SWERebenchV2Dataset {
		return "", fmt.Errorf("unsupported SWE-rebench dataset %q (expected %q)", dataset, SWERebenchV2Dataset)
	}
	return SWERebenchV2DatasetName, nil
}

func computeHarborReleaseDigest(checksums map[string]string) string {
	names := make([]string, 0, len(checksums))
	for name := range checksums {
		names = append(names, name)
	}
	sort.Strings(names)
	hash := sha256.New()
	for _, name := range names {
		_, _ = hash.Write([]byte(name))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(checksums[name]))
		_, _ = hash.Write([]byte{'\n'})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (release harborReleaseSpec) validateChecksums(dataset string, checksums map[string]string) (string, error) {
	if len(checksums) != release.taskCount {
		return "", fmt.Errorf("pinned Harbor dataset %s requires %d tasks, found %d", dataset, release.taskCount, len(checksums))
	}
	releaseDigest := computeHarborReleaseDigest(checksums)
	if releaseDigest != release.releaseDigest {
		return "", fmt.Errorf("pinned Harbor dataset %s release digest %s does not match pinned release %s", dataset, releaseDigest, release.releaseDigest)
	}
	return releaseDigest, nil
}

func (release harborReleaseSpec) cacheDir(repoRoot, dataset string) string {
	sum := sha256.Sum256([]byte(HarborVersion + "\x00" + dataset + "\x00" + release.releaseDigest))
	slug := sanitizeCachedImageTaskSlug(dataset)
	return filepath.Join(benchmarkStateRoot(repoRoot, BenchmarkSourceSWERebenchV2), "datasets", slug+"-"+hex.EncodeToString(sum[:8]))
}

func (d pinnedDatasets) cachedTaskRootPath(repoRoot, source, dataset string) string {
	if isSWERebenchSource(source) {
		if dataset == "" {
			dataset = SWERebenchV2Dataset
		}
		return d.release.cacheDir(repoRoot, dataset)
	}
	if d.preparedDeepSWE != "" {
		return d.preparedDeepSWE
	}
	return filepath.Join(benchmarkStateRoot(repoRoot, BenchmarkSourceDeepSWE), "checkouts", DeepSWECommit)
}

func (d pinnedDatasets) ensurePinnedTaskRoot(ctx context.Context, repoRoot, source, dataset string) (string, error) {
	if isSWERebenchSource(source) {
		if dataset == "" {
			dataset = SWERebenchV2Dataset
		}
		return d.ensurePinnedHarborDataset(ctx, repoRoot, dataset)
	}
	checkout := d.cachedTaskRootPath(repoRoot, source, dataset)
	if d.preparedDeepSWE != "" {
		return checkout, nil
	}
	return ensurePinnedCheckout(ctx, checkout)
}

func (d pinnedDatasets) ensurePinnedHarborDataset(ctx context.Context, repoRoot, dataset string) (string, error) {
	shortName, err := harborDatasetShortName(dataset)
	if err != nil {
		return "", err
	}
	datasetRoot := d.release.cacheDir(repoRoot, dataset)
	if valid, err := d.release.validateExistingDataset(datasetRoot, dataset); err != nil {
		return "", err
	} else if valid {
		return datasetRoot, nil
	}
	parent := filepath.Dir(datasetRoot)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", fmt.Errorf("create SWE-rebench dataset cache root: %w", err)
	}
	temporary, err := os.MkdirTemp(parent, ".harbor-download-")
	if err != nil {
		return "", fmt.Errorf("create SWE-rebench download staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(temporary) }()

	rawOutput := filepath.Join(temporary, "raw")
	if err := os.MkdirAll(rawOutput, 0o700); err != nil {
		return "", fmt.Errorf("create SWE-rebench raw download directory: %w", err)
	}
	output, err := d.download(ctx, dataset, rawOutput)
	if err != nil {
		return "", fmt.Errorf("download pinned Harbor dataset %s via harbor==%s: %w: %s", dataset, HarborVersion, err, strings.TrimSpace(string(output)))
	}
	exportedDir := filepath.Join(rawOutput, shortName)
	info, err := os.Stat(exportedDir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("pinned Harbor dataset %s did not export expected directory %s", dataset, shortName)
	}
	staged := filepath.Join(temporary, "staged")
	if err := os.MkdirAll(staged, 0o700); err != nil {
		return "", fmt.Errorf("create SWE-rebench staged dataset root: %w", err)
	}
	tasksDir := filepath.Join(staged, "tasks")
	if err := os.Rename(exportedDir, tasksDir); err != nil {
		return "", fmt.Errorf("stage SWE-rebench tasks directory: %w", err)
	}
	checksums, err := computeHarborTaskChecksums(tasksDir)
	if err != nil {
		return "", fmt.Errorf("validate downloaded Harbor dataset %s: %w", dataset, err)
	}
	releaseDigest, err := d.release.validateChecksums(dataset, checksums)
	if err != nil {
		return "", err
	}
	manifest := harborDatasetManifest{
		Schema:        harborDatasetManifestSchema,
		HarborVersion: HarborVersion,
		Dataset:       dataset,
		ReleaseDigest: releaseDigest,
		TaskCount:     len(checksums),
		TaskChecksums: checksums,
	}
	if err := writeJSON(filepath.Join(staged, "dataset-manifest.json"), manifest); err != nil {
		return "", fmt.Errorf("write SWE-rebench dataset manifest: %w", err)
	}
	if err := os.Rename(staged, datasetRoot); err != nil {
		if valid, validationErr := d.release.validateExistingDataset(datasetRoot, dataset); validationErr != nil {
			return "", validationErr
		} else if valid {
			return datasetRoot, nil
		}
		return "", fmt.Errorf("promote pinned Harbor dataset %s: %w", dataset, err)
	}
	return datasetRoot, nil
}

func (release harborReleaseSpec) validateExistingDataset(datasetRoot, dataset string) (bool, error) {
	info, err := os.Stat(datasetRoot)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect cached Harbor dataset %s: %w", dataset, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("cached Harbor dataset path %s is not a directory", datasetRoot)
	}
	var manifest harborDatasetManifest
	if err := readStudyJSON(filepath.Join(datasetRoot, "dataset-manifest.json"), &manifest); err != nil {
		return false, fmt.Errorf("read cached Harbor dataset manifest: %w", err)
	}
	if manifest.Schema != harborDatasetManifestSchema ||
		manifest.HarborVersion != HarborVersion ||
		manifest.Dataset != dataset ||
		manifest.ReleaseDigest != release.releaseDigest ||
		manifest.TaskCount != release.taskCount ||
		manifest.TaskCount != len(manifest.TaskChecksums) {
		return false, fmt.Errorf("cached Harbor dataset manifest for %s is invalid or mismatched", dataset)
	}
	tasksDir := filepath.Join(datasetRoot, "tasks")
	actualChecksums, err := computeHarborTaskChecksums(tasksDir)
	if err != nil {
		return false, fmt.Errorf("verify cached Harbor dataset %s: %w", dataset, err)
	}
	if _, err := release.validateChecksums(dataset, actualChecksums); err != nil {
		return false, fmt.Errorf("verify cached Harbor dataset %s: %w", dataset, err)
	}
	for task, expected := range manifest.TaskChecksums {
		if actualChecksums[task] != expected {
			return false, fmt.Errorf("cached Harbor dataset %s task %q checksum differs from immutable manifest", dataset, task)
		}
	}
	return true, nil
}

func computeHarborTaskChecksums(tasksDir string) (map[string]string, error) {
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return nil, fmt.Errorf("read Harbor tasks directory: %w", err)
	}
	checksums := make(map[string]string, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			switch entry.Name() {
			case "README.md", "dataset.toml", taskCatalogManifestFile, "manifest.schema.json":
				continue
			}
			return nil, fmt.Errorf("harbor dataset tasks directory contains unexpected non-directory %s", entry.Name())
		}
		if !validTaskName(BenchmarkSourceSWERebenchV2, entry.Name()) {
			return nil, fmt.Errorf("harbor dataset contains invalid task name %q", entry.Name())
		}
		checksum, err := validateBenchmarkTaskTree(BenchmarkSourceSWERebenchV2, filepath.Dir(tasksDir), entry.Name())
		if err != nil {
			return nil, fmt.Errorf("task %s: %w", entry.Name(), err)
		}
		checksums[entry.Name()] = checksum
	}
	if len(checksums) == 0 {
		return nil, errors.New("harbor dataset contains no tasks")
	}
	return checksums, nil
}

func (release harborReleaseSpec) listTasks(datasetRoot, dataset string) ([]benchmarkPlanTask, error) {
	valid, err := release.validateExistingDataset(datasetRoot, dataset)
	if err != nil {
		return nil, err
	}
	if !valid {
		return nil, fmt.Errorf("pinned Harbor dataset %s is absent at %s", dataset, datasetRoot)
	}
	var manifest harborDatasetManifest
	if err := readStudyJSON(filepath.Join(datasetRoot, "dataset-manifest.json"), &manifest); err != nil {
		return nil, fmt.Errorf("read Harbor dataset manifest: %w", err)
	}
	tasks := make([]benchmarkPlanTask, 0, len(manifest.TaskChecksums))
	for taskID := range manifest.TaskChecksums {
		if isSWERebenchOfflineUngradableTask(taskID) {
			continue
		}
		tasks = append(tasks, benchmarkPlanTask{ID: taskID})
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	return tasks, nil
}

func parseSWERebenchTaskImage(dockerfilePath string) (string, string, error) {
	data, err := os.ReadFile(dockerfilePath) // #nosec G304 -- path belongs to the validated Harbor dataset cache.
	if err != nil {
		return "", "", fmt.Errorf("read SWE-rebench task Dockerfile: %w", err)
	}
	var instructions []string
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		instructions = append(instructions, trimmed)
	}
	if len(instructions) != 1 {
		return "", "", fmt.Errorf("SWE-rebench task Dockerfile must contain exactly one FROM instruction, found %d instructions", len(instructions))
	}
	fields := strings.Fields(instructions[0])
	if len(fields) != 2 || !strings.EqualFold(fields[0], "FROM") {
		return "", "", fmt.Errorf("SWE-rebench task Dockerfile must contain a single digest-pinned FROM line, got %q", instructions[0])
	}
	image, digest, ok := strings.Cut(fields[1], "@")
	digestHex, hasPrefix := strings.CutPrefix(digest, "sha256:")
	if !ok || image == "" || !hasPrefix || !validLowerHex64(digestHex) {
		return "", "", fmt.Errorf("SWE-rebench task Dockerfile image %q must be pinned with @sha256:<64-lowercase-hex>", fields[1])
	}
	return image, digest, nil
}

// sweRebenchVerifierContractSHA256 returns the current binary's canonical
// digest over the SWE-rebench readiness check, staged task.toml policy,
// patch-only verifier wrapper, and embedded Pier task environment adapter.
func sweRebenchVerifierContractSHA256() (string, error) {
	canonicalTOML, err := stageSWERebenchTaskTOML([]byte("[environment]\nnetwork_mode = \"public\"\n"))
	if err != nil {
		return "", fmt.Errorf("compute SWE-rebench verifier contract: %w", err)
	}
	hash := sha256.New()
	hash.Write([]byte(sweRebenchReadinessContractSchema))
	hash.Write([]byte{0})
	hash.Write([]byte(sweRebenchReadinessCheck))
	hash.Write([]byte{0})
	hash.Write(canonicalTOML)
	hash.Write([]byte{0})
	hash.Write([]byte(sweRebenchPatchVerifierWrapper))
	hash.Write([]byte{0})
	hash.Write(pierTaskEnvironment)
	hash.Write([]byte{0})
	hash.Write([]byte(sweRebenchEnvironmentAdapterPolicy))
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func loadSWERebenchTaskReadiness(datasetRoot, task string) (loadedTaskReadiness, error) {
	if !validTaskName(BenchmarkSourceSWERebenchV2, task) {
		return loadedTaskReadiness{}, fmt.Errorf("invalid SWE-rebench task %q", task)
	}
	if isSWERebenchOfflineUngradableTask(task) {
		return loadedTaskReadiness{}, fmt.Errorf("SWE-rebench task %q requires verifier network access in %s and cannot be graded offline", task, SWERebenchV2Dataset)
	}
	taskDir := filepath.Join(datasetRoot, "tasks", task)
	image, digest, err := parseSWERebenchTaskImage(filepath.Join(taskDir, "environment", "Dockerfile"))
	if err != nil {
		return loadedTaskReadiness{}, fmt.Errorf("benchmark task %s: %w", task, err)
	}
	rawTOML, err := os.ReadFile(filepath.Join(taskDir, taskTOMLFile)) // #nosec G304 -- path belongs to the validated Harbor dataset cache.
	if err != nil {
		return loadedTaskReadiness{}, fmt.Errorf("read SWE-rebench task %s %s: %w", task, taskTOMLFile, err)
	}
	stagedTOML, err := stageSWERebenchTaskTOML(rawTOML)
	if err != nil {
		return loadedTaskReadiness{}, fmt.Errorf("stage SWE-rebench task %s %s: %w", task, taskTOMLFile, err)
	}
	verifierContract, err := sweRebenchVerifierContractSHA256()
	if err != nil {
		return loadedTaskReadiness{}, err
	}
	contract := taskReadinessContract{
		Schema:      sweRebenchReadinessContractSchema,
		Task:        task,
		Image:       image,
		ImageDigest: digest,
		Check:       "readiness.sh",
	}
	contractData, err := json.Marshal(contract)
	if err != nil {
		return loadedTaskReadiness{}, fmt.Errorf("encode SWE-rebench task %s readiness contract: %w", task, err)
	}
	check := []byte(sweRebenchReadinessCheck)
	hash := sha256.New()
	hash.Write(contractData)
	hash.Write([]byte{0})
	hash.Write(stagedTOML)
	hash.Write([]byte{0})
	hash.Write([]byte(verifierContract))
	contractHash := hex.EncodeToString(hash.Sum(nil))
	pinnedImage := image + "@" + digest
	return loadedTaskReadiness{
		contract:      contract,
		contractHash:  contractHash,
		check:         check,
		pinnedImage:   pinnedImage,
		agentImage:    pinnedImage,
		imageIdentity: pinnedImage,
	}, nil
}

// StudyBenchmarkSource returns the benchmark source and dataset pinned by a
// study's selection file without staging treatments or authenticating.
func StudyBenchmarkSource(studyPath string) (string, string, error) {
	selection, err := loadStudySelectionMetadata(studyPath)
	if err != nil {
		return "", "", err
	}
	return selection.benchmarkSource(), selection.benchmarkDataset(), nil
}

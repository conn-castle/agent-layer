package benchmark

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

const (
	readinessContractSchema = "deepswe-task-readiness-v1"
	readinessReceiptSchema  = "deepswe-task-readiness-certification-v1"
	// benchmarkTaskContainerPlatform is the certified execution contract for
	// DeepSWE tasks. Every treatment runtime must match this platform; it must
	// never follow the host that happens to prepare a study.
	benchmarkTaskContainerPlatform     = "linux/amd64"
	benchmarkTaskContainerArchitecture = "amd64"
)

//go:embed readiness/*/*/*
var embeddedReadinessContracts embed.FS

var readinessContracts fs.FS = embeddedReadinessContracts

type taskReadinessContract struct {
	Schema            string `json:"schema"`
	Task              string `json:"task"`
	Image             string `json:"image"`
	ImageDigest       string `json:"image_digest"`
	Check             string `json:"check"`
	AgentImageOverlay string `json:"agent_image_overlay,omitempty"`
	AgentCheck        string `json:"agent_check,omitempty"`
}

type taskReadinessCertification struct {
	Schema        string `json:"schema"`
	DeepSWECommit string `json:"deep_swe_commit,omitempty"`
	Dataset       string `json:"dataset,omitempty"`
	Task          string `json:"task"`
	TaskChecksum  string `json:"task_checksum"`
	ContractHash  string `json:"contract_hash"`
	PinnedImage   string `json:"pinned_image"`
}

type loadedTaskReadiness struct {
	contract      taskReadinessContract
	contractHash  string
	check         []byte
	pinnedImage   string
	agentImage    string
	imageIdentity string
	overlay       []byte
	agentCheck    []byte
}

var runTaskReadinessCommand = func(ctx context.Context, arguments ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, commandDocker, arguments...) // #nosec G204 -- inputs come from validated embedded contracts.
	return command.CombinedOutput()
}

func loadTaskReadinessForSource(source, checkout, task string) (loadedTaskReadiness, error) {
	if isSWERebenchSource(source) {
		return loadSWERebenchTaskReadiness(checkout, task)
	}
	return loadTaskReadiness(checkout, task)
}

func loadTaskReadiness(checkout, task string) (loadedTaskReadiness, error) {
	if !validTaskName(task) {
		return loadedTaskReadiness{}, fmt.Errorf("invalid benchmark task %q", task)
	}
	root := filepath.ToSlash(filepath.Join("readiness", DeepSWECommit, task))
	contractData, err := fs.ReadFile(readinessContracts, root+"/contract.json")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return loadedTaskReadiness{}, fmt.Errorf("benchmark task %s has no mandatory environment readiness contract for DeepSWE %s", task, DeepSWECommit)
		}
		return loadedTaskReadiness{}, fmt.Errorf("read benchmark task %s readiness contract: %w", task, err)
	}
	var contract taskReadinessContract
	decoder := json.NewDecoder(bytes.NewReader(contractData))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&contract); err != nil {
		return loadedTaskReadiness{}, fmt.Errorf("decode benchmark task %s readiness contract: %w", task, err)
	}
	if contract.Schema != readinessContractSchema || contract.Task != task || contract.Image == "" ||
		len(contract.ImageDigest) != 71 || !strings.HasPrefix(contract.ImageDigest, "sha256:") ||
		filepath.Base(contract.Check) != contract.Check || contract.Check == "." || contract.Check == "" ||
		(contract.AgentImageOverlay != "" &&
			(filepath.Base(contract.AgentImageOverlay) != contract.AgentImageOverlay || contract.AgentImageOverlay == ".")) ||
		(contract.AgentCheck != "" &&
			(filepath.Base(contract.AgentCheck) != contract.AgentCheck || contract.AgentCheck == ".")) {
		return loadedTaskReadiness{}, fmt.Errorf("benchmark task %s has an invalid environment readiness contract", task)
	}
	if _, err := hex.DecodeString(strings.TrimPrefix(contract.ImageDigest, "sha256:")); err != nil {
		return loadedTaskReadiness{}, fmt.Errorf("benchmark task %s has an invalid image digest: %w", task, err)
	}
	check, err := fs.ReadFile(readinessContracts, root+"/"+contract.Check)
	if err != nil || len(bytes.TrimSpace(check)) == 0 {
		return loadedTaskReadiness{}, fmt.Errorf("read benchmark task %s readiness program: %w", task, err)
	}
	taskImage, err := readTaskDockerImage(filepath.Join(checkout, "tasks", task, taskTOMLFile))
	if err != nil {
		return loadedTaskReadiness{}, err
	}
	if taskImage != contract.Image {
		return loadedTaskReadiness{}, fmt.Errorf("benchmark task %s readiness image %q does not match task.toml image %q", task, contract.Image, taskImage)
	}
	var overlay []byte
	if contract.AgentImageOverlay != "" {
		overlay, err = fs.ReadFile(readinessContracts, root+"/"+contract.AgentImageOverlay)
		if err != nil || len(bytes.TrimSpace(overlay)) == 0 {
			return loadedTaskReadiness{}, fmt.Errorf("read benchmark task %s agent image overlay: %w", task, err)
		}
	}
	var agentCheck []byte
	if contract.AgentCheck != "" {
		agentCheck, err = fs.ReadFile(readinessContracts, root+"/"+contract.AgentCheck)
		if err != nil || len(bytes.TrimSpace(agentCheck)) == 0 {
			return loadedTaskReadiness{}, fmt.Errorf("read benchmark task %s agent readiness program: %w", task, err)
		}
	}
	hash := sha256.New()
	hash.Write(contractData)
	hash.Write([]byte{0})
	hash.Write(check)
	hash.Write([]byte{0})
	hash.Write(overlay)
	hash.Write([]byte{0})
	hash.Write(agentCheck)
	contractHash := hex.EncodeToString(hash.Sum(nil))
	pinnedImage := contract.Image + "@" + contract.ImageDigest
	agentImage := pinnedImage
	imageIdentity := pinnedImage
	if len(overlay) > 0 {
		overlayHash := sha256.New()
		overlayHash.Write([]byte(pinnedImage))
		overlayHash.Write([]byte{0})
		overlayHash.Write(overlay)
		overlayDigest := hex.EncodeToString(overlayHash.Sum(nil))
		agentImage = "agent-layer-benchmark/" + task + ":" + overlayDigest[:24]
		// Docker image IDs include build metadata that can change between
		// byte-equivalent rebuilds. Benchmark identity instead follows the
		// canonical pinned base image and exact embedded overlay source.
		imageIdentity = "agent-layer-overlay-sha256:" + overlayDigest
	}
	return loadedTaskReadiness{
		contract: contract, contractHash: contractHash, check: check,
		pinnedImage: pinnedImage, agentImage: agentImage, imageIdentity: imageIdentity,
		overlay: overlay, agentCheck: agentCheck,
	}, nil
}

func readTaskDockerImage(path string) (string, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path belongs to the validated pinned checkout.
	if err != nil {
		return "", fmt.Errorf("read benchmark task environment identity: %w", err)
	}
	var taskDefinition struct {
		Environment struct {
			DockerImage string `toml:"docker_image"`
		} `toml:"environment"`
	}
	decoder := toml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&taskDefinition); err != nil {
		return "", fmt.Errorf("decode benchmark task environment identity: %w", err)
	}
	if taskDefinition.Environment.DockerImage == "" {
		return "", fmt.Errorf("benchmark task environment must declare one Docker image")
	}
	return taskDefinition.Environment.DockerImage, nil
}

type taskCertificationRetentionContextKey struct{}

type taskCertificationRetentionPolicy struct {
	reclaimAll    bool
	selectedTasks map[string]bool
}

func withTaskCertificationRetention(ctx context.Context, reclaimAll bool, selectedTasks []string) context.Context {
	policy := taskCertificationRetentionPolicy{reclaimAll: reclaimAll}
	if len(selectedTasks) > 0 {
		policy.selectedTasks = make(map[string]bool, len(selectedTasks))
		for _, task := range selectedTasks {
			if task != "" {
				policy.selectedTasks[task] = true
			}
		}
	}
	return context.WithValue(ctx, taskCertificationRetentionContextKey{}, policy)
}

func taskCertificationRetention(ctx context.Context) taskCertificationRetentionPolicy {
	policy, ok := ctx.Value(taskCertificationRetentionContextKey{}).(taskCertificationRetentionPolicy)
	if !ok {
		return taskCertificationRetentionPolicy{reclaimAll: true}
	}
	return policy
}

// certifyPlanTaskEnvironmentsWithCleanup retains durable receipts and removes
// task images after each certification when reclamation is enabled for that task.
func certifyPlanTaskEnvironmentsWithCleanup(ctx context.Context, repoRoot, checkout string, tasks []benchmarkPlanTask, checksums map[string]string) (map[string]string, error) {
	return certifyPlanTaskEnvironmentsWithCleanupForSource(ctx, repoRoot, BenchmarkSourceDeepSWE, "", checkout, tasks, checksums)
}

func certifyPlanTaskEnvironmentsWithCleanupForSource(ctx context.Context, repoRoot, source, dataset, checkout string, tasks []benchmarkPlanTask, checksums map[string]string) (map[string]string, error) {
	identities := make(map[string]string, len(tasks))
	policy := taskCertificationRetention(ctx)
	retainedBases := map[string]bool{}
	if !policy.reclaimAll && len(policy.selectedTasks) > 0 {
		for _, task := range tasks {
			if !policy.selectedTasks[task.ID] {
				continue
			}
			if readiness, err := loadTaskReadinessForSource(source, checkout, task.ID); err == nil && readiness.pinnedImage != "" {
				retainedBases[canonicalPinnedImageRef(readiness.pinnedImage)] = true
			}
		}
	}
	var failures []error
	for _, task := range tasks {
		readiness, loadErr := loadTaskReadinessForSource(source, checkout, task.ID)
		if loadErr != nil {
			failures = append(failures, fmt.Errorf("%s: %w", task.ID, loadErr))
			continue
		}
		identity, fromCache, certifyErr := certifyTaskEnvironmentStatusForSource(ctx, repoRoot, source, dataset, checkout, task.ID, checksums[task.ID])
		var cleanupErr error
		unselected := len(policy.selectedTasks) > 0 && !policy.selectedTasks[task.ID]
		if policy.reclaimAll {
			// When a --task filter is active, do not reach outside scope to wipe
			// previously cached images for an unselected task that hit its receipt.
			if !unselected || certifyErr != nil || !fromCache {
				cleanupErr = removeTaskReadinessImages(ctx, readiness)
			}
		} else if unselected && (certifyErr != nil || !fromCache) {
			reclaimReadiness := readiness
			if retainedBases[canonicalPinnedImageRef(reclaimReadiness.pinnedImage)] {
				reclaimReadiness.pinnedImage = ""
			}
			cleanupErr = removeTaskReadinessImages(ctx, reclaimReadiness)
		}
		if err := errors.Join(certifyErr, cleanupErr); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", task.ID, err))
			continue
		}
		identities[task.ID] = identity
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("selected benchmark tasks failed readiness certification:\n%w", errors.Join(failures...))
	}
	return identities, nil
}

func certifyTaskEnvironment(ctx context.Context, repoRoot, checkout, task, taskChecksum string) (string, error) {
	return certifyTaskEnvironmentForSource(ctx, repoRoot, BenchmarkSourceDeepSWE, "", checkout, task, taskChecksum)
}

func certifyTaskEnvironmentForSource(ctx context.Context, repoRoot, source, dataset, checkout, task, taskChecksum string) (string, error) {
	identity, _, err := certifyTaskEnvironmentStatusForSource(ctx, repoRoot, source, dataset, checkout, task, taskChecksum)
	return identity, err
}

func certifyTaskEnvironmentStatusForSource(ctx context.Context, repoRoot, source, dataset, checkout, task, taskChecksum string) (string, bool, error) {
	if len(taskChecksum) != 64 {
		return "", false, fmt.Errorf("benchmark task %s has no valid task checksum for environment certification", task)
	}
	readiness, err := loadTaskReadinessForSource(source, checkout, task)
	if err != nil {
		return "", false, err
	}
	agentImage, err := ensureTaskAgentImage(ctx, repoRoot, task, readiness)
	if err != nil {
		return "", false, err
	}
	receipt, identity, err := taskEnvironmentCertificationIdentityForSource(source, dataset, readiness, task, taskChecksum)
	if err != nil {
		return "", false, err
	}
	receiptPath := filepath.Join(benchmarkStateRoot(repoRoot, source), "environment-certifications", identity+".json")
	if data, readErr := os.ReadFile(receiptPath); readErr == nil { // #nosec G304 -- content-addressed private benchmark state.
		var existing taskReadinessCertification
		// Overlay images are rebuilt before this lookup and must be validated
		// independently of their source-stable certification identity. A
		// receipt can only bypass the runtime check for the immutable pinned
		// image used directly by contracts without an overlay.
		if len(readiness.overlay) == 0 && json.Unmarshal(data, &existing) == nil && existing == receipt {
			return identity, true, nil
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return "", false, fmt.Errorf("read benchmark task %s environment certification: %w", task, readErr)
	}
	stageRoot := filepath.Join(repoRoot, projectpaths.Cache)
	if err := os.MkdirAll(stageRoot, 0o700); err != nil {
		return "", false, fmt.Errorf("create task readiness staging root: %w", err)
	}
	stage, err := os.MkdirTemp(stageRoot, "task-readiness-")
	if err != nil {
		return "", false, fmt.Errorf("create task readiness staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	checkPath := filepath.Join(stage, "check.sh")
	certificationCheck := append(append([]byte(nil), readiness.check...), '\n')
	certificationCheck = append(certificationCheck, readiness.agentCheck...)
	if err := os.WriteFile(checkPath, certificationCheck, 0o600); err != nil {
		return "", false, fmt.Errorf("materialize benchmark task %s readiness program: %w", task, err)
	}
	output, runErr := runTaskReadinessCommand(ctx,
		commandRun, "--rm", "--network", "none",
		"--mount", "type=bind,source="+checkPath+",target=/opt/agent-layer/readiness.sh,readonly",
		"--entrypoint", "/bin/bash", agentImage, "/opt/agent-layer/readiness.sh",
	)
	if runErr != nil {
		return "", false, fmt.Errorf("benchmark task %s environment readiness failed before provider execution: %w: %s", task, runErr, strings.TrimSpace(string(output)))
	}
	if err := writeJSON(receiptPath, receipt); err != nil {
		return "", false, fmt.Errorf("record benchmark task %s environment certification: %w", task, err)
	}
	return identity, false, nil
}

func ensureTaskAgentImage(ctx context.Context, repoRoot, task string, readiness loadedTaskReadiness) (string, error) {
	if len(readiness.overlay) == 0 {
		return readiness.agentImage, nil
	}
	stageRoot := filepath.Join(repoRoot, projectpaths.Cache)
	if err := os.MkdirAll(stageRoot, 0o700); err != nil {
		return "", fmt.Errorf("create benchmark task %s agent image staging root: %w", task, err)
	}
	stage, err := os.MkdirTemp(stageRoot, "task-agent-image-")
	if err != nil {
		return "", fmt.Errorf("create benchmark task %s agent image context: %w", task, err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	dockerfile := filepath.Join(stage, "Dockerfile")
	if err := os.WriteFile(dockerfile, readiness.overlay, 0o600); err != nil {
		return "", fmt.Errorf("write benchmark task %s agent image overlay: %w", task, err)
	}
	imageIDPath := filepath.Join(stage, "image-id")
	output, err := runTaskReadinessCommand(
		ctx, "build", "--platform", benchmarkTaskContainerPlatform, "--iidfile", imageIDPath, "--tag", readiness.agentImage,
		"--file", dockerfile, stage,
	)
	if err != nil {
		return "", fmt.Errorf("build benchmark task %s agent image: %w: %s", task, err, strings.TrimSpace(string(output)))
	}
	imageIDData, err := os.ReadFile(imageIDPath) // #nosec G304 -- Docker writes this file inside the private build staging directory.
	if err != nil {
		return "", fmt.Errorf("read benchmark task %s agent image identity: %w", task, err)
	}
	imageID := strings.TrimSpace(string(imageIDData))
	if len(imageID) != 71 || !strings.HasPrefix(imageID, "sha256:") {
		return "", fmt.Errorf("benchmark task %s agent image has invalid immutable identity %q", task, imageID)
	}
	if _, err := hex.DecodeString(strings.TrimPrefix(imageID, "sha256:")); err != nil {
		return "", fmt.Errorf("benchmark task %s agent image has invalid immutable identity: %w", task, err)
	}
	return imageID, nil
}

func taskEnvironmentCertificationIdentityForSource(source, dataset string, readiness loadedTaskReadiness, task, taskChecksum string) (taskReadinessCertification, string, error) {
	receipt := taskReadinessCertification{
		Schema: readinessReceiptSchema, DeepSWECommit: DeepSWECommit, Task: task,
		TaskChecksum: taskChecksum, ContractHash: readiness.contractHash, PinnedImage: readiness.imageIdentity,
	}
	if isSWERebenchSource(source) {
		if dataset == "" {
			dataset = SWERebenchV2Dataset
		}
		receipt.Schema = sweRebenchReadinessReceiptSchema
		receipt.DeepSWECommit = ""
		receipt.Dataset = dataset
	}
	identity, err := hashCanonical(receipt)
	if err != nil {
		return taskReadinessCertification{}, "", fmt.Errorf("identify benchmark task %s environment certification: %w", task, err)
	}
	return receipt, identity, nil
}

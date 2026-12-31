package benchmark

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

const (
	readinessAuditSchema    = "deepswe-readiness-audit-v1"
	taskCatalogManifestFile = "manifest.json"

	readinessStatusFailed    = "failed"
	readinessStatusChecking  = "checking"
	readinessStatusValidated = "validated"
	readinessStatusCertified = "certified"
	readinessStatusBlocked   = "blocked"

	cachedMainImageRepository     = "al-benchmark-main"
	cachedVerifierImageRepository = "al-benchmark-verifier"
)

var cachedTaskImageDigestSuffixPattern = regexp.MustCompile(`^[a-f0-9]{24}$`)

// ReadinessAuditOptions configures the non-paid audit of every task in a
// pinned benchmark catalog.
type ReadinessAuditOptions struct {
	RepoRoot          string
	BenchmarkSource   string
	Dataset           string
	TaskConcurrency   int
	RemoveTaskImages  bool
	Tasks             []string
	TaskShardIndex    int
	TaskShardCount    int
	TaskTimeout       time.Duration
	ResourcePreflight bool
	OnTaskProgress    func(ReadinessAuditProgress)
}

// ReadinessAuditProgress reports observable task-level progress during an
// audit. Status identifies work that is checking or the task's terminal status.
type ReadinessAuditProgress struct {
	Phase     string
	Message   string
	Task      string
	Status    string
	Completed int
	Required  int
}

// ReadinessAuditTask records the preflight result for one DeepSWE task.
type ReadinessAuditTask struct {
	Task   string `json:"task"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// ReadinessAuditOutcome summarizes the complete task-catalog preflight.
type ReadinessAuditOutcome struct {
	Schema          string               `json:"schema"`
	BenchmarkSource string               `json:"benchmark_source,omitempty"`
	Dataset         string               `json:"dataset,omitempty"`
	DeepSWECommit   string               `json:"deep_swe_commit,omitempty"`
	Required        int                  `json:"required"`
	Validated       int                  `json:"validated"`
	Certified       int                  `json:"certified"`
	Failed          int                  `json:"failed"`
	Blocked         int                  `json:"blocked"`
	Tasks           []ReadinessAuditTask `json:"tasks"`
}

// DiskExhaustedTask returns the first task whose error shows that Docker ran
// out of disk space.
func (outcome ReadinessAuditOutcome) DiskExhaustedTask() (ReadinessAuditTask, bool) {
	for _, task := range outcome.Tasks {
		if isDockerDiskExhaustion(task.Error) {
			return task, true
		}
	}
	return ReadinessAuditTask{}, false
}

func isDockerDiskExhaustion(message string) bool {
	return strings.Contains(strings.ToLower(message), "no space left on device")
}

// CheckAllTaskReadiness validates and certifies every task in the pinned
// benchmark catalog without invoking a provider model or Pier.
func CheckAllTaskReadiness(ctx context.Context, options ReadinessAuditOptions) (ReadinessAuditOutcome, error) {
	return defaultReadiness().checkAllTaskReadiness(ctx, options)
}

func (r taskReadiness) checkAllTaskReadiness(ctx context.Context, options ReadinessAuditOptions) (ReadinessAuditOutcome, error) {
	source, err := normalizeBenchmarkSource(options.BenchmarkSource)
	if err != nil {
		return ReadinessAuditOutcome{}, err
	}
	dataset := options.Dataset
	if isSWERebenchSource(source) {
		if dataset == "" {
			dataset = SWERebenchV2Dataset
		}
		if _, err := harborDatasetShortName(dataset); err != nil {
			return ReadinessAuditOutcome{}, err
		}
	} else if dataset != "" {
		return ReadinessAuditOutcome{}, fmt.Errorf("DeepSWE readiness audit does not accept dataset %q", dataset)
	}
	options.BenchmarkSource = source
	options.Dataset = dataset
	label := benchmarkDisplayName(source)
	if options.RepoRoot == "" {
		return ReadinessAuditOutcome{}, fmt.Errorf("%s readiness audit requires a repository root", label)
	}
	if options.TaskConcurrency < 1 || options.TaskConcurrency > 8 {
		return ReadinessAuditOutcome{}, fmt.Errorf("%s readiness audit task concurrency must be from 1 to 8", label)
	}
	if options.RemoveTaskImages && options.TaskConcurrency != 1 {
		return ReadinessAuditOutcome{}, fmt.Errorf("%s readiness audit image removal requires task concurrency 1", label)
	}
	if options.TaskTimeout < 0 {
		return ReadinessAuditOutcome{}, fmt.Errorf("%s readiness audit task timeout cannot be negative", label)
	}
	emit := func(phase, message string) {
		if options.OnTaskProgress != nil {
			options.OnTaskProgress(ReadinessAuditProgress{Phase: phase, Message: message})
		}
	}
	emit("checkout", fmt.Sprintf("Preparing the pinned %s catalog", label))
	shardIndex, shardCount, err := normalizeReadinessShard(options.TaskShardIndex, options.TaskShardCount)
	if err != nil {
		return ReadinessAuditOutcome{}, err
	}
	checkout, err := r.datasets.ensurePinnedTaskRoot(ctx, options.RepoRoot, source, dataset)
	if err != nil {
		return ReadinessAuditOutcome{}, err
	}
	var tasks []benchmarkPlanTask
	if isSWERebenchSource(source) {
		tasks, err = r.datasets.release.listTasks(checkout, dataset)
	} else {
		tasks, err = listPinnedBenchmarkTasks(checkout)
	}
	if err != nil {
		return ReadinessAuditOutcome{}, err
	}
	target := benchmarkTarget{source: source, dataset: dataset}
	tasks, err = selectReadinessTasks(source, tasks, options.Tasks, shardIndex, shardCount)
	if err != nil {
		return ReadinessAuditOutcome{}, err
	}
	emit("validate", fmt.Sprintf("Validating %d selected task(s)", len(tasks)))

	results := make([]ReadinessAuditTask, len(tasks))
	checksums := make([]string, len(tasks))
	for index, task := range tasks {
		results[index] = ReadinessAuditTask{Task: task.ID, Status: readinessStatusFailed}
		checksum, err := r.prepareTaskReadiness(options.RepoRoot, source, checkout, task.ID)
		if err != nil {
			results[index].Error = err.Error()
			continue
		}
		checksums[index] = checksum
		results[index].Status = readinessStatusValidated
	}
	if outcome := summarizeReadinessAudit(target, results); outcome.Failed > 0 {
		return outcome, nil
	}
	if options.ResourcePreflight {
		emit("resources", "Checking Docker disk capacity before image pulls")
		pending := make([]benchmarkPlanTask, 0, len(tasks))
		for index, task := range tasks {
			certified, err := r.alreadyCertified(options.RepoRoot, target, checkout, task.ID, checksums[index])
			if err != nil {
				return ReadinessAuditOutcome{}, err
			}
			if !certified {
				pending = append(pending, task)
			}
		}
		if err := preflightReadinessDisk(ctx, r.diskCapacity, pending, !options.RemoveTaskImages); err != nil {
			return ReadinessAuditOutcome{}, err
		}
	}
	if options.RemoveTaskImages {
		return r.checkWithBoundedDisk(ctx, options, checkout, tasks, checksums, results)
	}

	jobs := make(chan int)
	var workers sync.WaitGroup
	var infrastructureAbort atomic.Bool
	var completed atomic.Int64
	var progressMu sync.Mutex
	emitProgress := func(progress ReadinessAuditProgress) {
		if options.OnTaskProgress == nil {
			return
		}
		progressMu.Lock()
		defer progressMu.Unlock()
		options.OnTaskProgress(progress)
	}
	auditContext, cancel := context.WithCancel(ctx)
	defer cancel()
	workerCount := options.TaskConcurrency
	if workerCount > len(tasks) {
		workerCount = len(tasks)
	}
	for worker := 0; worker < workerCount; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				task := tasks[index].ID
				results[index] = ReadinessAuditTask{Task: task, Status: readinessStatusFailed}
				emitProgress(ReadinessAuditProgress{Task: task, Status: readinessStatusChecking, Completed: int(completed.Load()), Required: len(tasks)})
				if err := r.auditTaskReadinessWithTimeout(auditContext, options, checkout, task, checksums[index]); err != nil {
					results[index].Error = err.Error()
					if isReadinessInfrastructureFailure(err) {
						results[index].Status = readinessStatusBlocked
						infrastructureAbort.Store(true)
						cancel()
					} else if errors.Is(err, context.Canceled) && infrastructureAbort.Load() {
						results[index].Status = readinessStatusBlocked
						results[index].Error = "audit canceled after a shared infrastructure failure"
					}
				} else {
					results[index].Status = readinessStatusCertified
				}
				finished := int(completed.Add(1))
				emitProgress(ReadinessAuditProgress{Task: task, Status: results[index].Status, Completed: finished, Required: len(tasks)})
			}
		}()
	}
	for index := range tasks {
		jobs <- index
	}
	close(jobs)
	workers.Wait()

	return summarizeReadinessAudit(target, results), nil
}

func (r taskReadiness) checkWithBoundedDisk(ctx context.Context, options ReadinessAuditOptions, checkout string, tasks []benchmarkPlanTask, checksums []string, results []ReadinessAuditTask) (ReadinessAuditOutcome, error) {
	target := benchmarkTarget{source: options.BenchmarkSource, dataset: options.Dataset}
	for index, task := range tasks {
		readiness, err := r.load(options.BenchmarkSource, checkout, task.ID)
		if err != nil {
			return summarizeReadinessAudit(target, results), err
		}
		results[index] = ReadinessAuditTask{Task: task.ID, Status: readinessStatusFailed}
		if options.OnTaskProgress != nil {
			options.OnTaskProgress(ReadinessAuditProgress{Task: task.ID, Status: readinessStatusChecking, Completed: index, Required: len(tasks)})
		}
		auditErr := r.auditTaskReadinessWithTimeout(ctx, options, checkout, task.ID, checksums[index])
		if auditErr == nil {
			results[index].Status = readinessStatusCertified
		} else {
			results[index].Error = auditErr.Error()
			if isReadinessInfrastructureFailure(auditErr) {
				results[index].Status = readinessStatusBlocked
				for blocked := index + 1; blocked < len(tasks); blocked++ {
					results[blocked] = ReadinessAuditTask{
						Task:   tasks[blocked].ID,
						Status: readinessStatusBlocked,
						Error:  "audit canceled after a shared infrastructure failure",
					}
				}
			}
		}
		if options.OnTaskProgress != nil {
			options.OnTaskProgress(ReadinessAuditProgress{Task: task.ID, Status: results[index].Status, Completed: index + 1, Required: len(tasks)})
		}
		if cleanupErr := r.removeImages(ctx, readiness); cleanupErr != nil {
			return summarizeReadinessAudit(target, results), errors.Join(auditErr, fmt.Errorf("reclaim benchmark readiness Docker images: %w", cleanupErr))
		}
		if results[index].Status == readinessStatusBlocked {
			break
		}
	}
	return summarizeReadinessAudit(target, results), nil
}

// sanitizeCachedImageTaskSlug mirrors _sanitize_tag_slug in
// assets/pier_task_environment.py. Paired with the 12-hex SHA-256 of the raw
// task ID, every valid task ID maps to a unique prefix within Docker's 128-char
// tag limit (90 + 1 + 12 + 1 + 24 = 128).
func sanitizeCachedImageTaskSlug(task string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(task) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 90 {
		slug = strings.TrimRight(slug[:90], "-")
	}
	if slug == "" {
		return "task"
	}
	return slug
}

func cachedTaskImageTagPrefix(repo, task string) string {
	sum := sha256.Sum256([]byte(task))
	return repo + ":" + sanitizeCachedImageTaskSlug(task) + "-" + hex.EncodeToString(sum[:6]) + "-"
}

// listCachedTaskImages finds task-scoped al-benchmark-main and
// al-benchmark-verifier tags for one task. The shared al-benchmark-egress-proxy
// image is intentionally excluded so concurrent runs can reuse it safely.
func (r taskReadiness) listCachedTaskImages(ctx context.Context, task string) ([]string, error) {
	if task == "" {
		return nil, nil
	}
	var refs []string
	for _, repo := range []string{cachedMainImageRepository, cachedVerifierImageRepository} {
		prefix := cachedTaskImageTagPrefix(repo, task)
		output, err := r.runDocker(
			ctx, dockerImageResource, "ls",
			"--filter", "reference="+prefix+"*",
			dockerFormatFlag, "{{.Repository}}:{{.Tag}}",
		)
		if err != nil {
			return nil, fmt.Errorf("list cached benchmark images for %s: %w: %s", task, err, strings.TrimSpace(string(output)))
		}
		for _, line := range strings.Split(string(output), "\n") {
			ref := strings.TrimSpace(line)
			if ref == "" {
				continue
			}
			normalized := strings.TrimPrefix(ref, "docker.io/library/")
			suffix, ok := strings.CutPrefix(normalized, prefix)
			if !ok || !cachedTaskImageDigestSuffixPattern.MatchString(suffix) {
				continue
			}
			if !slices.Contains(refs, ref) {
				refs = append(refs, ref)
			}
		}
	}
	return refs, nil
}

func (r taskReadiness) removeImages(ctx context.Context, readiness loadedTaskReadiness) error {
	cached, err := r.listCachedTaskImages(ctx, readiness.contract.Task)
	if err != nil {
		return err
	}
	images := make([]string, 0, len(cached)+2)
	images = append(images, cached...)
	if len(readiness.overlay) > 0 && readiness.agentImage != "" {
		images = append(images, readiness.agentImage)
	}
	if readiness.pinnedImage != "" {
		images = append(images, readiness.pinnedImage)
	}
	if len(images) == 0 {
		return nil
	}
	var errs []error
	for _, image := range images {
		output, err := r.runDocker(ctx, dockerImageResource, "rm", dockerForceFlag, image)
		if err != nil && !strings.Contains(strings.ToLower(string(output)), "no such image") {
			errs = append(errs, fmt.Errorf("remove exact task images (%s): %w: %s", image, err, strings.TrimSpace(string(output))))
		}
	}
	return errors.Join(errs...)
}

func summarizeReadinessAudit(target benchmarkTarget, results []ReadinessAuditTask) ReadinessAuditOutcome {
	outcome := ReadinessAuditOutcome{
		Schema:        readinessAuditSchema,
		DeepSWECommit: DeepSWECommit,
		Required:      len(results),
		Tasks:         results,
	}
	if isSWERebenchSource(target.source) {
		outcome.Schema = sweRebenchReadinessAuditSchema
		outcome.BenchmarkSource = target.source
		outcome.Dataset = target.dataset
		outcome.DeepSWECommit = ""
	}
	for _, result := range results {
		switch result.Status {
		case readinessStatusCertified:
			outcome.Certified++
		case readinessStatusValidated:
			outcome.Validated++
		case readinessStatusBlocked:
			outcome.Blocked++
		default:
			outcome.Failed++
		}
	}
	return outcome
}

func isReadinessInfrastructureFailure(err error) bool {
	if isDockerDiskExhaustion(err.Error()) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"toomanyrequests",
		"rate exceeded",
		"readiness timed out after",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func normalizeReadinessShard(index, count int) (int, int, error) {
	if index == 0 && count == 0 {
		return 1, 1, nil
	}
	if count < 1 || count > 32 {
		return 0, 0, errors.New("DeepSWE readiness audit task shard count must be from 1 to 32")
	}
	if index < 1 || index > count {
		return 0, 0, errors.New("DeepSWE readiness audit task shard index must be from 1 to task shard count")
	}
	return index, count, nil
}

func selectReadinessTasks(source string, catalog []benchmarkPlanTask, requested []string, shardIndex, shardCount int) ([]benchmarkPlanTask, error) {
	selected := catalog
	if len(requested) > 0 {
		wanted := make(map[string]struct{}, len(requested))
		for _, task := range requested {
			if !validTaskName(source, task) {
				return nil, fmt.Errorf("invalid benchmark readiness task %q", task)
			}
			if _, duplicate := wanted[task]; duplicate {
				return nil, fmt.Errorf("duplicate benchmark readiness task %q", task)
			}
			wanted[task] = struct{}{}
		}
		selected = make([]benchmarkPlanTask, 0, len(wanted))
		for _, task := range catalog {
			if _, ok := wanted[task.ID]; ok {
				selected = append(selected, task)
				delete(wanted, task.ID)
			}
		}
		if len(wanted) > 0 {
			unknown := slices.Sorted(maps.Keys(wanted))
			return nil, fmt.Errorf("benchmark readiness tasks are not in the pinned catalog: %s", strings.Join(unknown, ", "))
		}
	}
	if shardCount > len(selected) {
		return nil, fmt.Errorf("DeepSWE readiness audit task shard count %d exceeds selected task count %d", shardCount, len(selected))
	}
	shard := make([]benchmarkPlanTask, 0, (len(selected)+shardCount-1)/shardCount)
	for position, task := range selected {
		if position%shardCount == shardIndex-1 {
			shard = append(shard, task)
		}
	}
	return shard, nil
}

func listPinnedBenchmarkTasks(checkout string) ([]benchmarkPlanTask, error) {
	root := filepath.Join(checkout, "tasks")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read pinned DeepSWE task catalog: %w", err)
	}
	tasks := make([]benchmarkPlanTask, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			switch entry.Name() {
			case "README.md", "dataset.toml", taskCatalogManifestFile, "manifest.schema.json":
				continue
			}
			return nil, fmt.Errorf("pinned DeepSWE task catalog contains non-directory %s", entry.Name())
		}
		if !validTaskName(BenchmarkSourceDeepSWE, entry.Name()) {
			return nil, fmt.Errorf("pinned DeepSWE task catalog contains invalid task name %q", entry.Name())
		}
		tasks = append(tasks, benchmarkPlanTask{ID: entry.Name()})
	}
	if len(tasks) == 0 {
		return nil, errors.New("pinned DeepSWE task catalog is empty")
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	manifestData, err := os.ReadFile(filepath.Join(root, taskCatalogManifestFile)) // #nosec G304 -- fixed file name below the pinned DeepSWE task catalog.
	if err != nil {
		return nil, fmt.Errorf("read pinned DeepSWE task manifest: %w", err)
	}
	var manifest struct {
		TaskCount int `json:"task_count"`
		Tasks     []struct {
			ID string `json:"task_id"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return nil, fmt.Errorf("parse pinned DeepSWE task manifest: %w", err)
	}
	if manifest.TaskCount != len(tasks) || len(manifest.Tasks) != len(tasks) {
		return nil, fmt.Errorf("pinned DeepSWE task manifest declares %d tasks and %d task records, found %d task directories", manifest.TaskCount, len(manifest.Tasks), len(tasks))
	}
	manifestTasks := make(map[string]struct{}, len(manifest.Tasks))
	for _, manifestTask := range manifest.Tasks {
		if !validTaskName(BenchmarkSourceDeepSWE, manifestTask.ID) {
			return nil, fmt.Errorf("pinned DeepSWE task manifest contains invalid task name %q", manifestTask.ID)
		}
		manifestTasks[manifestTask.ID] = struct{}{}
	}
	for _, task := range tasks {
		if _, ok := manifestTasks[task.ID]; !ok {
			return nil, fmt.Errorf("pinned DeepSWE task directory %q is absent from %s", task.ID, taskCatalogManifestFile)
		}
	}
	if len(manifestTasks) != len(tasks) {
		return nil, errors.New("pinned DeepSWE task manifest contains duplicate or unrecognized task IDs")
	}
	return tasks, nil
}

func (r taskReadiness) prepareTaskReadiness(repoRoot, source, checkout, task string) (string, error) {
	checksum, err := validateBenchmarkTaskTree(source, checkout, task)
	if err != nil {
		return "", fmt.Errorf("validate task tree: %w", err)
	}
	stageRoot := filepath.Join(repoRoot, projectpaths.Cache)
	if err := os.MkdirAll(stageRoot, 0o700); err != nil {
		return "", fmt.Errorf("create readiness audit staging root: %w", err)
	}
	stage, err := os.MkdirTemp(stageRoot, "readiness-audit-")
	if err != nil {
		return "", fmt.Errorf("create readiness audit staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if _, _, _, err := r.prepareTaskExecution(source, checkout, task, checksum, stage); err != nil {
		return "", fmt.Errorf("prepare task startup: %w", err)
	}
	return checksum, nil
}

func (r taskReadiness) auditTaskReadinessWithTimeout(ctx context.Context, options ReadinessAuditOptions, checkout, task, checksum string) error {
	target := benchmarkTarget{source: options.BenchmarkSource, dataset: options.Dataset}
	if options.TaskTimeout == 0 {
		_, err := r.certify(ctx, options.RepoRoot, target, checkout, task, checksum)
		return err
	}
	taskContext, cancel := context.WithTimeout(ctx, options.TaskTimeout)
	defer cancel()
	_, err := r.certify(taskContext, options.RepoRoot, target, checkout, task, checksum)
	if errors.Is(taskContext.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("benchmark task %s readiness timed out after %s: %w", task, options.TaskTimeout, context.DeadlineExceeded)
	}
	return err
}

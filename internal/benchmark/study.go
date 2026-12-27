package benchmark

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

// StudyOptions configures the single public DeepSWE benchmark workflow.
// TaskConcurrency and Tasks scope one invocation only; neither affects identity.
type StudyOptions struct {
	RepoRoot                 string
	StudyPath                string
	TaskConcurrency          int
	AutomaticTaskConcurrency bool
	Tasks                    []string
	DryRun                   bool
	RecoveryOnly             bool
	ResourcePreflight        bool
	ReclaimTaskImages        bool
	// OnProgress receives stage and cell updates. Cell phase updates arrive
	// from per-cell watcher goroutines, so with TaskConcurrency above one the
	// hook may be invoked concurrently and consumers must synchronize.
	OnProgress func(StudyProgress)
	// OnPrepared receives validated cached/missing progress after the full
	// runtime preflight and before any inference call.
	OnPrepared func(StudyOutcome) error
	// OnCellComplete is a serial CLI-facing progress hook. Library code never
	// writes stdout, and completed cells remain observable even if a later cell
	// fails.
	OnCellComplete func(ObservedCostRange)
}

// StudyProgressKind classifies the lifecycle event carried by StudyProgress.
type StudyProgressKind uint8

// Study progress kinds distinguish stage updates from individual cell events.
const (
	StudyProgressStage StudyProgressKind = iota
	StudyProgressCellStarted
	StudyProgressCellPhase
	StudyProgressCellCompleted
)

// StudyProgress is an operator-facing stage or cell update.
type StudyProgress struct {
	Kind                             StudyProgressKind
	Phase, Message, Task, Experiment string
	Attempt                          int
	Completed, Required              int
	StartedAt                        time.Time
	EffectiveTimeout                 time.Duration
	MaximumAttempts                  int
}

// StudyOutcome is the user-facing progress summary for a study invocation.
type StudyOutcome struct {
	StudyID                  string
	SelectionID              string
	Required                 int
	Completed                int
	Missing                  int
	ExecutionTimeoutSum      time.Duration
	RecoveredCells           int
	HasBareExperiment        bool
	BarePublishedEstimateUSD *float64
	ObservedInvocationCost   ObservedCostRange
	JSONPath                 string
	HTMLPath                 string
	Experiments              []StudyExperimentProgress
}

// StudyExperimentProgress reports cached and missing cells for one experiment.
type StudyExperimentProgress struct {
	Name                  string
	Identity              string
	AgentLayer            bool
	Skills                bool
	CustomRunner          bool
	RequiredDispatchRoles []string
	DispatchTargets       []StudyDispatchTargetProgress
	Completed             int
	Required              int
	Missing               int
}

// StudyDispatchTargetProgress exposes one effective required workflow target.
type StudyDispatchTargetProgress struct {
	Role, Agent, Model, ReasoningEffort string
}

type studyDocument struct {
	Selection   string            `toml:"selection"`
	Experiments []studyExperiment `toml:"experiments"`
}

type studyExperiment struct {
	Name                  string   `toml:"name"`
	Model                 string   `toml:"model"`
	Reasoning             string   `toml:"reasoning"`
	Config                string   `toml:"config"`
	Instructions          string   `toml:"instructions"`
	Skills                string   `toml:"skills"`
	SkillsSource          string   `toml:"skills_source"`
	EntryPrompt           string   `toml:"entry_prompt"`
	Runner                string   `toml:"runner"`
	RequiredDispatchRoles []string `toml:"required_dispatch_roles"`
}

func experimentUsesAgentLayer(experiment studyExperiment) bool {
	return experiment.Config != "" || experiment.Instructions != "" || experiment.Skills != "" || experiment.Runner != ""
}

type preparedStudyExperiment struct {
	studyExperiment
	model       Model
	effort      string
	identity    string
	inputHashes map[string]string
	inputs      studyExperimentInputs
}

type preparedStudy struct {
	document    studyDocument
	selection   matrixSelection
	selectionID string
	studyID     string
	experiments []preparedStudyExperiment
	inputRoot   string
}

// studyExperimentInputs names bytes copied into a private immutable staging
// directory during preparation. No execution path reads the mutable files
// declared by study.toml after this point.
type studyExperimentInputs struct {
	Config       string
	Instructions string
	Skills       string
	SkillsSource string
	EntryPrompt  string
	Runner       string
}

func (study preparedStudy) cleanupInputs() {
	if study.inputRoot != "" {
		_ = os.RemoveAll(study.inputRoot)
	}
}

type immutableStudyManifest struct {
	SchemaVersion    string             `json:"schema_version"`
	StudyID          string             `json:"study_id"`
	SelectionID      string             `json:"selection_id"`
	Membership       []string           `json:"ordered_display_membership"`
	Checksums        map[string]string  `json:"task_checksums"`
	Environments     map[string]string  `json:"task_environment_identities"`
	VerifierContract string             `json:"verifier_contract_sha256,omitempty"`
	Resources        map[string]any     `json:"resource_contract"`
	Arms             []studyArmContract `json:"arms"`
}

type studyArmContract struct {
	Name                  string `json:"name"`
	ID                    string `json:"id"`
	Target                string `json:"target"`
	ProviderClientVersion string `json:"provider_client_version,omitempty"`
	Bundle                string `json:"bundle_manifest_hash,omitempty"`
	Adapter               string `json:"adapter_sha256,omitempty"`
	Runtime               string `json:"runtime_sha256,omitempty"`
	RuntimeSource         string `json:"runtime_source_kind,omitempty"`
	RuntimeVersion        string `json:"runtime_version,omitempty"`
	TemplatesCommit       string `json:"templates_commit,omitempty"`
	TemplatesDirty        bool   `json:"templates_dirty,omitempty"`
}

func writeStudyManifest(study *preparedStudy, preparation matrixPreparation) error {
	manifest := immutableStudyManifest{SchemaVersion: immutableStudyManifestSchema, StudyID: study.studyID, SelectionID: study.selectionID, Checksums: copyStringMap(preparation.checksums), Environments: copyStringMap(preparation.environments), Resources: studyResourceContract()}
	if isSWERebenchSource(study.selection.benchmarkSource()) {
		verifierContract, err := sweRebenchVerifierContractSHA256()
		if err != nil {
			return err
		}
		manifest.VerifierContract = verifierContract
	}
	for _, arm := range preparation.arms {
		manifest.Membership = append(manifest.Membership, arm.Label)
		contract := studyArmContract{
			Name: arm.Label, ID: arm.ID, Target: arm.Loaded.Model.RuntimeIdentifier + ":" + arm.Loaded.Effort,
			Adapter: arm.AdapterSHA256, ProviderClientVersion: arm.Loaded.Model.ProviderClientVersion,
		}
		if arm.Bundle != nil {
			contract.Bundle, contract.Runtime, contract.RuntimeSource, contract.RuntimeVersion = arm.Bundle.ManifestHash, arm.Bundle.LinuxBinarySHA256, arm.Bundle.RuntimeSourceKind, arm.Bundle.RuntimeVersion
			contract.TemplatesCommit, contract.TemplatesDirty = arm.Bundle.TemplatesCommit, arm.Bundle.TemplatesDirty
		}
		manifest.Arms = append(manifest.Arms, contract)
	}
	path := filepath.Join(preparation.stateDir, "study-manifest.json")
	if _, err := os.Stat(path); err == nil {
		var existing immutableStudyManifest
		if err := readStudyJSON(path, &existing); err != nil {
			return fmt.Errorf("read immutable study manifest: %w", err)
		}
		same, err := sameImmutableStudyManifest(existing, manifest)
		if err != nil {
			return fmt.Errorf("hash immutable study manifest: %w", err)
		}
		if !same {
			return fmt.Errorf("study %s conflicts with its immutable manifest", study.studyID)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect immutable study manifest: %w", err)
	}
	return writeJSON(path, manifest)
}

func sameImmutableStudyManifest(existing, next immutableStudyManifest) (bool, error) {
	left, err := hashCanonical(existing)
	if err != nil {
		return false, err
	}
	right, err := hashCanonical(next)
	if err != nil {
		return false, err
	}
	if left == right {
		return true, nil
	}
	if studyManifestHasTemplateProvenance(existing) {
		return false, nil
	}
	stripped := next
	stripped.Arms = append([]studyArmContract(nil), next.Arms...)
	for i := range stripped.Arms {
		stripped.Arms[i].TemplatesCommit = ""
		stripped.Arms[i].TemplatesDirty = false
	}
	right, err = hashCanonical(stripped)
	if err != nil {
		return false, err
	}
	return left == right, nil
}

func studyManifestHasTemplateProvenance(manifest immutableStudyManifest) bool {
	for _, arm := range manifest.Arms {
		if arm.TemplatesCommit != "" || arm.TemplatesDirty {
			return true
		}
	}
	return false
}

type studyChecks struct {
	datasets               pinnedDatasets
	diskCapacity           dockerDiskProbe
	hostArchitecture       func(context.Context) (string, error)
	preflight              func([]parsedSelection) error
	verifyPier             func(context.Context) error
	validateAuthentication func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error)
	stageBundles           func(string, *preparedStudy) ([]*TreatmentBundle, error)
	prepareTasks           func(context.Context, string, benchmarkTarget, []benchmarkPlanTask) (map[string]string, map[string]string, error)
	preflightRuntime       func(context.Context, ExecutionRequest) error
	replayVerifier         func(context.Context, ExecutionRequest, pierExecutionCheckpoint) (AttemptResult, error)
	loadTaskReadiness      func(source, checkout, task string) (loadedTaskReadiness, error)
	reclaimImages          func(context.Context, loadedTaskReadiness) error
}

// RunStudy is intentionally the only paid public entry point. The command itself
// is authorization unless DryRun or RecoveryOnly selects a no-inference path.
func RunStudy(ctx context.Context, options StudyOptions) (StudyOutcome, error) {
	readiness := defaultReadiness()
	executor := defaultPierExecutor()
	checks := studyChecks{
		datasets:     readiness.datasets,
		diskCapacity: readiness.diskCapacity,
		hostArchitecture: func(ctx context.Context) (string, error) {
			return detectDockerHostArchitecture(ctx, runDockerCommand)
		},
		preflight:              preflight,
		verifyPier:             verifyPinnedPier,
		validateAuthentication: validateAuthentication,
		stageBundles:           stageStudyExperimentBundles,
		prepareTasks:           readiness.prepareBenchmarkTasks,
		preflightRuntime:       executor.Preflight,
		replayVerifier:         executor.replayVerifier,
		loadTaskReadiness:      readiness.load,
		reclaimImages:          readiness.removeImages,
	}
	return checks.runStudy(ctx, options, executor)
}

func (checks studyChecks) runStudy(ctx context.Context, options StudyOptions, executor taskExecutor) (outcome StudyOutcome, returnErr error) {
	if options.DryRun && options.RecoveryOnly {
		return StudyOutcome{}, fmt.Errorf("benchmark study cannot combine dry-run and recovery-only modes")
	}
	emitStudyProgress(options, StudyProgress{Phase: "study", Message: "Validating and snapshotting study inputs"})
	prepared, err := prepareStudy(options)
	if err != nil {
		return StudyOutcome{}, err
	}
	defer prepared.cleanupInputs()
	emitStudyProgress(options, StudyProgress{Phase: "preflight", Message: "Checking tools, authentication, treatment, and task readiness"})
	preparation, err := checks.prepareStudyExecution(ctx, options, &prepared)
	if err != nil {
		return StudyOutcome{}, err
	}
	retainedHandedOff := false
	if preparation.retainedPreflightReadiness != nil {
		defer func() {
			if retainedHandedOff {
				return
			}
			cleanupCtx, cancelCleanup := detachedBenchmarkCleanupContext(ctx)
			reclaimErr := checks.reclaimImages(cleanupCtx, *preparation.retainedPreflightReadiness)
			cancelCleanup()
			if reclaimErr != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("reclaim retained preflight task image for %s: %w", preparation.retainedPreflightTask, reclaimErr))
			}
		}()
	}
	outcome = studyProgress(prepared, options)
	if err := refreshStudyProgress(&outcome, preparation); err != nil {
		return StudyOutcome{}, err
	}
	cachedRoot := checks.datasets.cachedTaskRootPath(options.RepoRoot, preparation.selection.benchmarkSource(), preparation.selection.benchmarkDataset())
	outcome.ExecutionTimeoutSum, err = missingStudyCellsTimeoutSum(cachedRoot, preparation)
	if err != nil {
		return StudyOutcome{}, err
	}
	if options.OnPrepared != nil {
		if err := options.OnPrepared(outcome); err != nil {
			return StudyOutcome{}, err
		}
	}
	if options.RecoveryOnly {
		recovered, err := checks.recoverTerminalVerifierTimeoutCells(ctx, options.RepoRoot, preparation, options.Tasks)
		if err != nil {
			return StudyOutcome{}, err
		}
		outcome.RecoveredCells = recovered
		if err := refreshStudyProgress(&outcome, preparation); err != nil {
			return StudyOutcome{}, err
		}
		outcome.ExecutionTimeoutSum, err = missingStudyCellsTimeoutSum(cachedRoot, preparation)
		if err != nil {
			return StudyOutcome{}, err
		}
		if outcome.Missing == 0 {
			_, outcome.JSONPath, outcome.HTMLPath, err = buildStudyReport(prepared, preparation)
			if err != nil {
				return StudyOutcome{}, err
			}
		}
		return outcome, nil
	}
	if options.DryRun {
		return outcome, nil
	}
	executor = &studyProgressExecutor{delegate: executor, options: options, datasets: checks.datasets}
	priorCost, err := studyStoredCostChecked(preparation)
	if err != nil {
		return StudyOutcome{}, err
	}
	invocationCost := ObservedCostRange{}
	completedCells := outcome.Completed
	readinessByTask := map[string]loadedTaskReadiness{}
	if options.ReclaimTaskImages && preparation.taskConcurrency == 1 {
		source := prepared.selection.benchmarkSource()
		checkout, checkoutErr := checks.datasets.ensurePinnedTaskRoot(ctx, options.RepoRoot, source, prepared.selection.benchmarkDataset())
		if checkoutErr != nil {
			return StudyOutcome{}, checkoutErr
		}
		for _, task := range preparation.tasks {
			readiness, loadErr := checks.loadTaskReadiness(source, checkout, task.ID)
			if loadErr != nil {
				return StudyOutcome{}, loadErr
			}
			readinessByTask[task.ID] = readiness
		}
	}
	var reclaimingExecutor *serialTaskReclaimingExecutor
	if len(readinessByTask) > 0 {
		if preparation.retainedPreflightTask != "" && preparation.retainedPreflightReadiness != nil {
			if _, ok := readinessByTask[preparation.retainedPreflightTask]; !ok {
				readinessByTask[preparation.retainedPreflightTask] = *preparation.retainedPreflightReadiness
			}
		}
		reclaimingExecutor = &serialTaskReclaimingExecutor{
			delegate:   executor,
			cleanup:    checks.reclaimImages,
			readiness:  readinessByTask,
			activeTask: preparation.retainedPreflightTask,
		}
		retainedHandedOff = true
		executor = reclaimingExecutor
	}
	executionErr := executeMatrix(ctx, options.RepoRoot, preparation.checksums, preparation.environments, preparation.arms, options.Tasks, preparation.taskConcurrency, executor, func(job matrixJob) {
		emitStudyProgress(options, StudyProgress{
			Kind: StudyProgressCellStarted, Phase: "run", Message: "Running benchmark cell",
			Task: job.cell.task, Experiment: job.arm.Label, Attempt: job.cell.attempt, Completed: completedCells, Required: outcome.Required,
		})
	}, func(job matrixJob, result AttemptResult) {
		if invocationCost.add(result) != nil {
			return
		}
		if options.OnCellComplete != nil {
			options.OnCellComplete(addObservedCost(priorCost, invocationCost))
		}
		completedCells++
		emitStudyProgress(options, StudyProgress{
			Kind: StudyProgressCellCompleted, Phase: "run", Message: "Completed benchmark cell",
			Task: result.Task, Experiment: job.arm.Label, Attempt: job.cell.attempt, Completed: completedCells, Required: outcome.Required,
		})
	})
	if reclaimingExecutor != nil {
		cleanupCtx, cancelCleanup := detachedBenchmarkCleanupContext(ctx)
		executionErr = errors.Join(executionErr, reclaimingExecutor.close(cleanupCtx))
		cancelCleanup()
	}
	if executionErr != nil {
		return StudyOutcome{}, executionErr
	}
	report, jsonPath, htmlPath, err := buildStudyReport(prepared, preparation)
	if err != nil {
		return StudyOutcome{}, err
	}
	outcome = studyProgress(prepared, options)
	if err := refreshStudyProgress(&outcome, preparation); err != nil {
		return StudyOutcome{}, err
	}
	outcome.JSONPath, outcome.HTMLPath = jsonPath, htmlPath
	outcome.ObservedInvocationCost = subtractObservedCost(studyReportCost(report), priorCost)
	return outcome, nil
}

// refreshStudyProgress copies the current per-cell completion state into outcome.
func refreshStudyProgress(outcome *StudyOutcome, preparation matrixPreparation) error {
	progress, err := studyProgressChecked(preparation)
	if err != nil {
		return err
	}
	outcome.Completed, outcome.Missing = progress.Completed, progress.Missing
	for i := range outcome.Experiments {
		outcome.Experiments[i].Completed = progress.Arms[i].Completed
		outcome.Experiments[i].Missing = progress.Arms[i].Missing
	}
	return nil
}

func (checks studyChecks) recoverTerminalVerifierTimeoutCells(ctx context.Context, repoRoot string, preparation matrixPreparation, tasks []string) (recovered int, returnErr error) {
	lock, err := acquireStudyExecutionLock(preparation.arms)
	if err != nil {
		return 0, err
	}
	defer func() { returnErr = errors.Join(returnErr, lock.release()) }()
	selected := map[string]bool{}
	for _, task := range tasks {
		selected[task] = true
	}
	err = forEachTerminalVerifierTimeoutCell(repoRoot, preparation, selected, func(request ExecutionRequest, checkpoint pierExecutionCheckpoint) error {
		request.EventID = checkpoint.EventID
		request.ResumeFailedInfrastructure = true
		request.executionCheckpointed = true
		request.recoveryOnly = true
		request.datasets = &checks.datasets
		result, err := checks.replayVerifier(ctx, request, checkpoint)
		if err != nil {
			return fmt.Errorf("recover terminal verifier timeout for %s repetition %d: %w", request.Task, request.Attempt, err)
		}
		if result.VerifierOutcome != verifierOutcomeTestTimeout || result.Validate() != nil {
			return fmt.Errorf("recovery for %s repetition %d returned invalid terminal timeout evidence", request.Task, request.Attempt)
		}
		if err := writeJSON(armResultPath(request.EvidenceDir, request.Task, request.Attempt), result); err != nil {
			return err
		}
		recovered++
		return nil
	})
	return recovered, err
}

// forEachTerminalVerifierTimeoutCell visits, in arm-major plan order, each
// missing cell whose retained Pier checkpoint ended in a terminal verifier test
// timeout. An empty selection visits every task.
func forEachTerminalVerifierTimeoutCell(repoRoot string, preparation matrixPreparation, selected map[string]bool, visit func(ExecutionRequest, pierExecutionCheckpoint) error) error {
	for armIndex := range preparation.arms {
		arm := &preparation.arms[armIndex]
		for _, task := range arm.Loaded.Plan.Tasks {
			if len(selected) > 0 && !selected[task.ID] {
				continue
			}
			checksum, environment := preparation.checksums[task.ID], preparation.environments[task.ID]
			for attempt := 1; attempt <= task.RepetitionsPerArm; attempt++ {
				state, _, err := inspectStudyCell(*arm, task.ID, attempt, checksum, environment)
				if err != nil {
					return err
				}
				if state != studyCellMissing {
					continue
				}
				request := studyCellRequest(repoRoot, arm, task.ID, attempt, checksum, environment)
				checkpoint, found, err := matchingPierExecutionCheckpoint(request)
				if err != nil {
					return err
				}
				if !found {
					continue
				}
				if checkpoint.PierTaskChecksum != "" {
					request.expectedPierTaskChecksum = checkpoint.PierTaskChecksum
				}
				raw, err := readPierTaskResult(checkpoint.StagePath, request)
				if err != nil {
					return fmt.Errorf("inspect retained checkpoint %s at %s: %w", checkpoint.EventID, checkpoint.StagePath, err)
				}
				terminal, err := terminalVerifierTestTimeout(checkpoint.StagePath, raw)
				if err != nil {
					return err
				}
				if !terminal {
					continue
				}
				if err := visit(request, checkpoint); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func emitStudyProgress(options StudyOptions, progress StudyProgress) {
	if options.OnProgress != nil {
		options.OnProgress(progress)
	}
}

const (
	runtimePreflightProgressPhase   = "runtime-preflight"
	runtimePreflightProgressMessage = "Preflighting benchmark runtime"
)

const runtimePreflightReceiptSchema = "deepswe-runtime-preflight-v1"

type runtimePreflightReceipt struct {
	Schema                 string  `json:"schema"`
	DeepSWECommit          string  `json:"deep_swe_commit,omitempty"`
	BenchmarkSource        string  `json:"benchmark_source,omitempty"`
	Dataset                string  `json:"dataset,omitempty"`
	PierVersion            string  `json:"pier_version"`
	TaskContainerPlatform  string  `json:"task_container_platform"`
	HostOS                 string  `json:"host_os"`
	HostArchitecture       string  `json:"host_architecture"`
	Task                   string  `json:"task"`
	TaskChecksum           string  `json:"task_checksum"`
	EnvironmentIdentity    string  `json:"environment_identity"`
	Arm                    string  `json:"arm"`
	ProviderAdapter        string  `json:"provider_adapter"`
	RuntimeModel           string  `json:"runtime_model"`
	ReasoningEffort        string  `json:"reasoning_effort"`
	ProviderClientVersion  string  `json:"provider_client_version"`
	AdapterSHA256          string  `json:"adapter_sha256,omitempty"`
	TreatmentHash          string  `json:"treatment_manifest_hash,omitempty"`
	AgentTimeoutMultiplier float64 `json:"agent_timeout_multiplier"`
}

// serialTaskReclaimingExecutor retains a task image across all of that task's
// adjacent cells, then reclaims it before the serial scheduler starts the next
// task. executeMatrix deliberately orders serial jobs by task.
type serialTaskReclaimingExecutor struct {
	delegate   taskExecutor
	cleanup    func(context.Context, loadedTaskReadiness) error
	readiness  map[string]loadedTaskReadiness
	activeTask string
}

type studyProgressExecutor struct {
	datasets pinnedDatasets
	delegate taskExecutor
	options  StudyOptions
}

func (executor *studyProgressExecutor) Execute(ctx context.Context, request ExecutionRequest) (AttemptResult, error) {
	request.datasets = &executor.datasets
	request.OnProgress = func(progress ExecutionProgress) {
		message := map[string]string{
			executionPhaseEnvironment: "Preparing benchmark cell environment",
			executionPhaseProvider:    "Running provider inference",
			executionPhaseVerifier:    "Running verifier",
		}[progress.Phase]
		if message == "" {
			message = "Running benchmark cell"
		}
		emitStudyProgress(executor.options, StudyProgress{
			Kind: StudyProgressCellPhase, Phase: progress.Phase, Message: message, Task: request.Task, Experiment: request.Experiment,
			Attempt:   request.Attempt,
			StartedAt: progress.StartedAt, EffectiveTimeout: progress.EffectiveTimeout, MaximumAttempts: progress.MaximumAttempts,
		})
	}
	return executor.delegate.Execute(ctx, request)
}

func (executor *serialTaskReclaimingExecutor) Execute(ctx context.Context, request ExecutionRequest) (AttemptResult, error) {
	if executor.activeTask != "" && executor.activeTask != request.Task {
		if err := executor.reclaim(ctx); err != nil {
			return AttemptResult{}, err
		}
	}
	executor.activeTask = request.Task
	return executor.delegate.Execute(ctx, request)
}

func (executor *serialTaskReclaimingExecutor) close(ctx context.Context) error {
	return executor.reclaim(ctx)
}

func (executor *serialTaskReclaimingExecutor) reclaim(ctx context.Context) error {
	task := executor.activeTask
	if task == "" {
		return nil
	}
	readiness, ok := executor.readiness[task]
	if !ok {
		return fmt.Errorf("reclaim task image after %s: readiness is unavailable", task)
	}
	if err := executor.cleanup(ctx, readiness); err != nil {
		return fmt.Errorf("reclaim task image after %s: %w", task, err)
	}
	executor.activeTask = ""
	return nil
}

func detachedBenchmarkCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), benchmarkDockerCleanupTimeout)
}

type studyRuntimePreflight struct {
	experiment string
	request    ExecutionRequest
}

func (checks studyChecks) prepareStudyExecution(ctx context.Context, options StudyOptions, prepared *preparedStudy) (matrixPreparation, error) {
	if options.TaskConcurrency == 0 {
		options.TaskConcurrency = 1
	}
	if err := validateMatrixTaskFilter(prepared.selection, options.Tasks); err != nil {
		return matrixPreparation{}, err
	}
	tasks := make([]benchmarkPlanTask, len(prepared.selection.Tasks))
	for i, task := range prepared.selection.Tasks {
		tasks[i] = benchmarkPlanTask{ID: task.ID, RepetitionsPerArm: task.Repetitions}
	}
	preflightTasks := filterBenchmarkPlanTasks(tasks, options.Tasks)
	selections := make([]parsedSelection, len(prepared.experiments))
	for i, experiment := range prepared.experiments {
		selections[i] = parsedSelection{model: experiment.model, effort: experiment.effort}
	}
	candidates, err := listPlausibleCompletedCachedStudies(options.RepoRoot, prepared)
	if err != nil {
		return matrixPreparation{}, err
	}
	if options.RecoveryOnly {
		recoverable, found, err := loadRecoverableCachedStudy(options.RepoRoot, prepared, candidates, tasks, options.TaskConcurrency)
		if err != nil {
			return matrixPreparation{}, err
		}
		if found {
			return recoverable, nil
		}
		complete, found, err := loadCompleteCachedStudyForRecovery(options.RepoRoot, prepared, candidates, tasks, options.TaskConcurrency)
		if err != nil {
			return matrixPreparation{}, err
		}
		if found {
			return complete, nil
		}
		return matrixPreparation{}, fmt.Errorf("recovery-only mode found no retained terminal verifier timeout or complete study to recover")
	}
	cached, bundles, found, err := checks.loadCompleteCachedStudy(options.RepoRoot, prepared, candidates, tasks, options.TaskConcurrency)
	if err != nil {
		return matrixPreparation{}, err
	}
	if found {
		return cached, nil
	}
	if err := validateStudyPricing(*prepared); err != nil {
		return matrixPreparation{}, err
	}
	if err := checks.preflight(selections); err != nil {
		return matrixPreparation{}, err
	}
	if err := checks.verifyPier(ctx); err != nil {
		return matrixPreparation{}, err
	}
	authentication, err := checks.validateAuthentication(ctx, options.RepoRoot, selections)
	if err != nil {
		return matrixPreparation{}, err
	}
	if bundles == nil {
		bundles, err = checks.stageStudyBundlesIfNeeded(options.RepoRoot, prepared)
		if err != nil {
			return matrixPreparation{}, err
		}
	}
	reclaimPreflightImages := options.ReclaimTaskImages && (options.DryRun || options.TaskConcurrency == 1)
	if options.ResourcePreflight {
		emitStudyProgress(options, StudyProgress{Phase: "resources", Message: "Checking Docker disk capacity before image pulls"})
		// Serial readiness certification reclaims each image immediately, so when
		// runtime preflight also reclaims images we only require 1-image capacity
		// upfront; parallel runtime preflight checks uncached-group capacity later.
		initialMaxConcurrent := options.TaskConcurrency
		if reclaimPreflightImages {
			initialMaxConcurrent = 1
		}
		if err := preflightStudyDisk(ctx, checks.diskCapacity, preflightTasks, reclaimPreflightImages, initialMaxConcurrent); err != nil {
			return matrixPreparation{}, err
		}
	}
	emitStudyProgress(options, StudyProgress{Phase: "tasks", Message: "Preparing and certifying task environments"})
	source := prepared.selection.benchmarkSource()
	dataset := prepared.selection.benchmarkDataset()
	checksums, environments, err := checks.prepareTasks(withTaskCertificationRetention(ctx, options.ReclaimTaskImages, options.Tasks), options.RepoRoot, benchmarkTarget{source: source, dataset: dataset}, tasks)
	if err != nil {
		return matrixPreparation{}, err
	}
	preparation, err := bindStudyPreparation(options.RepoRoot, prepared, tasks, checksums, environments, bundles, authentication, options.TaskConcurrency)
	if err != nil {
		return matrixPreparation{}, err
	}
	checkout := ""
	if reclaimPreflightImages {
		checkout, err = checks.datasets.ensurePinnedTaskRoot(ctx, options.RepoRoot, source, dataset)
		if err != nil {
			return matrixPreparation{}, err
		}
	}
	for index := range preparation.arms {
		arm := &preparation.arms[index]
		if err := ensureStudyArmManifest(prepared.selectionID, tasks, checksums, arm); err != nil {
			return matrixPreparation{}, err
		}
		if err := reuseMatchingEvidence(options.RepoRoot, source, prepared.selectionID, tasks, checksums, environments, arm); err != nil {
			return matrixPreparation{}, fmt.Errorf("reuse immutable historical evidence for experiment %q: %w", arm.Label, err)
		}
	}
	nextPaidTask := ""
	if reclaimPreflightImages && !options.DryRun && !options.RecoveryOnly && preparation.taskConcurrency == 1 {
		nextPaidTask, err = firstMissingStudyTask(preparation, options.Tasks)
		if err != nil {
			return matrixPreparation{}, err
		}
	}
	work := scheduleStudyRuntimePreflights(options.RepoRoot, preflightTasks, checksums, environments, preparation.arms)
	retainedTask, retainedReadiness, err := checks.preflightStudyRuntimes(ctx, options, preflightTasks, work, preparation.taskConcurrency, reclaimPreflightImages, checkout, nextPaidTask)
	if err != nil {
		return matrixPreparation{}, err
	}
	if err := writeStudyManifest(prepared, preparation); err != nil {
		if retainedReadiness != nil {
			cleanupCtx, cancelCleanup := detachedBenchmarkCleanupContext(ctx)
			cleanupErr := checks.reclaimImages(cleanupCtx, *retainedReadiness)
			cancelCleanup()
			if cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("reclaim retained preflight task image for %s: %w", retainedTask, cleanupErr))
			}
		}
		return matrixPreparation{}, err
	}
	preparation.retainedPreflightTask = retainedTask
	preparation.retainedPreflightReadiness = retainedReadiness
	return preparation, nil
}

func firstMissingStudyTask(preparation matrixPreparation, filter []string) (string, error) {
	if len(preparation.arms) == 0 {
		return "", nil
	}
	selected := map[string]bool{}
	for _, task := range filter {
		selected[task] = true
	}
	for taskIndex := range preparation.arms[0].Loaded.Plan.Tasks {
		for armIndex := range preparation.arms {
			arm := &preparation.arms[armIndex]
			task := arm.Loaded.Plan.Tasks[taskIndex]
			if len(selected) > 0 && !selected[task.ID] {
				continue
			}
			for attempt := 1; attempt <= task.RepetitionsPerArm; attempt++ {
				state, _, err := inspectStudyCell(*arm, task.ID, attempt, preparation.checksums[task.ID], preparation.environments[task.ID])
				if err != nil {
					return "", err
				}
				if state == studyCellMissing {
					return task.ID, nil
				}
			}
		}
	}
	return "", nil
}

func filterBenchmarkPlanTasks(tasks []benchmarkPlanTask, filter []string) []benchmarkPlanTask {
	if len(filter) == 0 {
		return tasks
	}
	selected := make(map[string]bool, len(filter))
	for _, id := range filter {
		selected[id] = true
	}
	filtered := make([]benchmarkPlanTask, 0, len(filter))
	for _, task := range tasks {
		if selected[task.ID] {
			filtered = append(filtered, task)
		}
	}
	return filtered
}

func preflightStudyDisk(ctx context.Context, diskCapacity dockerDiskProbe, tasks []benchmarkPlanTask, reclaimTaskImages bool, maxConcurrent int) error {
	imageCount := len(tasks)
	if reclaimTaskImages {
		imageCount = min(imageCount, max(1, maxConcurrent))
	}
	return preflightDiskForImages(ctx, diskCapacity, len(tasks), imageCount)
}

// scheduleStudyRuntimePreflights preserves per-arm environment deduplication,
// then arranges the resulting work by selected task so serial reclamation can
// retain each task image for every applicable arm.
func scheduleStudyRuntimePreflights(repoRoot string, tasks []benchmarkPlanTask, checksums, environments map[string]string, arms []matrixArm) [][]studyRuntimePreflight {
	work := make([][]studyRuntimePreflight, len(tasks))
	for armIndex := range arms {
		arm := &arms[armIndex]
		request := ExecutionRequest{
			RepoRoot: repoRoot, EvidenceDir: arm.StateDir, Attempt: 1,
			BenchmarkSource: arm.BenchmarkSource, Dataset: arm.Dataset,
			Model: arm.Loaded.Model, Effort: arm.Loaded.Effort, Arm: arm.Mode, Bundle: arm.Bundle,
			AgentTimeoutMultiplier: arm.AgentTimeoutMultiplier, AdapterSHA256: arm.AdapterSHA256,
		}
		seen := map[string]bool{}
		for taskIndex, task := range tasks {
			environment := environments[task.ID]
			if seen[environment] {
				continue
			}
			seen[environment] = true
			request.Task = task.ID
			request.TaskChecksum, request.EnvironmentIdentity = checksums[task.ID], environment
			work[taskIndex] = append(work[taskIndex], studyRuntimePreflight{experiment: arm.Label, request: request})
		}
	}
	return work
}

func (checks studyChecks) preflightStudyRuntimes(ctx context.Context, options StudyOptions, tasks []benchmarkPlanTask, work [][]studyRuntimePreflight, taskConcurrency int, reclaimTaskImages bool, checkout, nextPaidTask string) (string, *loadedTaskReadiness, error) {
	required := 0
	source := BenchmarkSourceDeepSWE
	for _, taskWork := range work {
		required += len(taskWork)
		for _, item := range taskWork {
			if item.request.BenchmarkSource != "" {
				source = item.request.BenchmarkSource
			}
		}
	}
	if required == 0 {
		return "", nil, nil
	}
	hostArchitecture, err := checks.hostArchitecture(ctx)
	if err != nil {
		return "", nil, err
	}
	if options.AutomaticTaskConcurrency && hostArchitecture != benchmarkTaskContainerArchitecture && taskConcurrency > 1 {
		taskConcurrency = 1
		emitStudyProgress(options, StudyProgress{
			Phase:   runtimePreflightProgressPhase,
			Message: fmt.Sprintf("Capped automatic dry-run task concurrency to 1 for non-%s Docker daemon (%s)", benchmarkTaskContainerArchitecture, hostArchitecture),
		})
	}
	runner := &runtimePreflightRunner{
		checks: checks, options: options, source: source, reclaimTaskImages: reclaimTaskImages, checkout: checkout,
		required: required, hostArchitecture: hostArchitecture,
	}
	if taskConcurrency <= 1 {
		if reclaimTaskImages && nextPaidTask != "" {
			lastUncachedTask := ""
			for taskIndex, task := range tasks {
				if taskIndex >= len(work) {
					break
				}
				for _, item := range work[taskIndex] {
					cached, _, _, receiptErr := completedRuntimePreflight(item.request, hostArchitecture)
					if receiptErr != nil {
						return "", nil, receiptErr
					}
					if !cached {
						lastUncachedTask = task.ID
						break
					}
				}
			}
			if lastUncachedTask == nextPaidTask {
				runner.deferReclaimTask = nextPaidTask
			}
		}
		for taskIndex, taskWork := range work {
			if len(taskWork) == 0 {
				continue
			}
			if err := runner.runTask(ctx, tasks[taskIndex].ID, taskWork, nil, nil); err != nil {
				if runner.retainedReadiness != nil {
					cleanupCtx, cancelCleanup := detachedBenchmarkCleanupContext(ctx)
					cleanupErr := checks.reclaimImages(cleanupCtx, *runner.retainedReadiness)
					cancelCleanup()
					if cleanupErr != nil {
						err = errors.Join(err, fmt.Errorf("reclaim retained preflight task image for %s: %w", runner.retainedTask, cleanupErr))
					}
					runner.retainedTask = ""
					runner.retainedReadiness = nil
				}
				return "", nil, err
			}
		}
		emitStudyProgress(options, runner.last)
		return runner.retainedTask, runner.retainedReadiness, nil
	}
	return "", nil, runner.runParallel(ctx, tasks, work, taskConcurrency)
}

type preflightTaskEntry struct {
	task      string
	work      []studyRuntimePreflight
	readiness *loadedTaskReadiness
}

type runtimePreflightRunner struct {
	checks            studyChecks
	options           StudyOptions
	source            string
	reclaimTaskImages bool
	checkout          string
	required          int
	hostArchitecture  string
	deferReclaimTask  string
	retainedTask      string
	retainedReadiness *loadedTaskReadiness

	mu          sync.Mutex
	completed   int
	last        StudyProgress
	firstErr    error
	cleanupErrs []error
}

func (r *runtimePreflightRunner) emitStart(task, experiment string) {
	r.mu.Lock()
	emitStudyProgress(r.options, StudyProgress{
		Phase: runtimePreflightProgressPhase, Message: runtimePreflightProgressMessage,
		Task: task, Experiment: experiment, Completed: r.completed, Required: r.required,
	})
	r.mu.Unlock()
}

func (r *runtimePreflightRunner) recordComplete(task, experiment string) {
	r.mu.Lock()
	r.completed++
	r.last = StudyProgress{
		Phase: runtimePreflightProgressPhase, Message: runtimePreflightProgressMessage,
		Task: task, Experiment: experiment, Completed: r.completed, Required: r.required,
	}
	r.mu.Unlock()
}

func (r *runtimePreflightRunner) recordError(err error) {
	if err == nil {
		return
	}
	r.mu.Lock()
	if r.firstErr == nil {
		r.firstErr = err
	}
	r.mu.Unlock()
}

func (r *runtimePreflightRunner) recordCleanupError(err error) {
	if err == nil {
		return
	}
	r.mu.Lock()
	r.cleanupErrs = append(r.cleanupErrs, err)
	r.mu.Unlock()
}

func (r *runtimePreflightRunner) runParallel(ctx context.Context, tasks []benchmarkPlanTask, work [][]studyRuntimePreflight, taskConcurrency int) error {
	groups, err := r.prepareParallelGroups(tasks, work)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		emitStudyProgress(r.options, r.last)
		return nil
	}
	if r.options.ResourcePreflight && r.reclaimTaskImages {
		nextConcurrency, err := r.checks.resolveParallelPreflightConcurrency(ctx, len(groups), taskConcurrency, r.options.AutomaticTaskConcurrency)
		if err != nil {
			return err
		}
		if nextConcurrency < taskConcurrency {
			emitStudyProgress(r.options, StudyProgress{
				Phase:   runtimePreflightProgressPhase,
				Message: fmt.Sprintf("Reduced automatic dry-run task concurrency from %d to %d for available Docker disk", taskConcurrency, nextConcurrency),
			})
			taskConcurrency = nextConcurrency
		}
	}
	workers := min(taskConcurrency, len(groups))
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	onWorkError := func(err error) {
		r.recordError(err)
		cancel()
	}
	queue := make(chan []preflightTaskEntry)
	completedGroups := 0
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for group := range queue {
				if runCtx.Err() != nil {
					return
				}
				var groupErr error
				if len(group) == 1 || !r.reclaimTaskImages {
					groupErr = r.runTask(runCtx, group[0].task, group[0].work, group[0].readiness, onWorkError)
				} else {
					groupErr = r.runSharedGroup(runCtx, group, onWorkError)
				}
				if groupErr != nil {
					onWorkError(groupErr)
					return
				}
				r.mu.Lock()
				completedGroups++
				r.mu.Unlock()
			}
		}()
	}
send:
	for _, group := range groups {
		select {
		case queue <- group:
		case <-runCtx.Done():
			break send
		}
	}
	close(queue)
	wg.Wait()
	var errs []error
	if ctx.Err() != nil && (r.firstErr != nil || len(r.cleanupErrs) > 0 || completedGroups < len(groups)) {
		cause := context.Cause(ctx)
		if !errors.Is(r.firstErr, cause) {
			errs = append(errs, cause)
		}
	}
	if r.firstErr != nil {
		errs = append(errs, r.firstErr)
	}
	for _, cleanupErr := range r.cleanupErrs {
		if !errors.Is(r.firstErr, cleanupErr) {
			errs = append(errs, cleanupErr)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	emitStudyProgress(r.options, r.last)
	return nil
}

func (checks studyChecks) resolveParallelPreflightConcurrency(ctx context.Context, groupCount, taskConcurrency int, automatic bool) (int, error) {
	maxLive := min(groupCount, taskConcurrency)
	if maxLive <= 1 {
		return taskConcurrency, nil
	}
	available, err := checks.diskCapacity(ctx)
	if err != nil {
		return 0, fmt.Errorf("determine Docker disk capacity before pulling benchmark images: %w", err)
	}
	required := int64(maxLive) * estimatedTaskImageBytes
	if available >= required {
		return taskConcurrency, nil
	}
	if automatic {
		fit := int(available / estimatedTaskImageBytes)
		if fit < 1 {
			return 0, fmt.Errorf("insufficient Docker disk for 1 benchmark task image: need about %s, %s available; reduce the study/task scope or free Docker disk space", formatBytes(estimatedTaskImageBytes), formatBytes(available))
		}
		return min(taskConcurrency, fit), nil
	}
	return 0, fmt.Errorf("insufficient Docker disk for %d concurrent benchmark task group(s) at concurrency %d: need about %s, %s available; lower --task-concurrency (e.g. --task-concurrency 1) or omit it for automatic scale-down", maxLive, taskConcurrency, formatBytes(required), formatBytes(available))
}

func (r *runtimePreflightRunner) prepareParallelGroups(tasks []benchmarkPlanTask, work [][]studyRuntimePreflight) ([][]preflightTaskEntry, error) {
	uncached := make([]preflightTaskEntry, 0, len(work))
	for taskIndex, taskWork := range work {
		if len(taskWork) == 0 {
			continue
		}
		needsPreflight := false
		for _, item := range taskWork {
			cached, _, _, err := completedRuntimePreflight(item.request, r.hostArchitecture)
			if err != nil {
				return nil, err
			}
			if !cached {
				needsPreflight = true
				break
			}
		}
		task := tasks[taskIndex].ID
		if !needsPreflight {
			for _, item := range taskWork {
				r.recordComplete(task, item.experiment)
			}
			continue
		}
		entry := preflightTaskEntry{task: task, work: taskWork}
		if r.reclaimTaskImages {
			readiness, err := r.checks.loadTaskReadiness(r.source, r.checkout, task)
			if err != nil {
				return nil, err
			}
			entry.readiness = &readiness
		}
		uncached = append(uncached, entry)
	}
	if len(uncached) == 0 {
		return nil, nil
	}
	if !r.reclaimTaskImages {
		groups := make([][]preflightTaskEntry, len(uncached))
		for i, entry := range uncached {
			groups[i] = []preflightTaskEntry{entry}
		}
		return groups, nil
	}
	return groupPreflightTasksByCanonicalImage(uncached), nil
}

func canonicalPinnedImageRef(ref string) string {
	name, digest, hasDigest := strings.Cut(ref, "@")
	if !hasDigest {
		return ref
	}
	if lastColon := strings.LastIndex(name, ":"); lastColon > strings.LastIndex(name, "/") {
		name = name[:lastColon]
	}
	name = strings.TrimPrefix(name, "docker.io/")
	if !strings.Contains(name, "/") {
		name = "library/" + name
	}
	return name + "@" + digest
}

// Overlay images are task-scoped (agent-layer-benchmark/<task>:<digest>), so
// tasks can only share their canonical pinned base image.
func groupPreflightTasksByCanonicalImage(entries []preflightTaskEntry) [][]preflightTaskEntry {
	byKey := make(map[string]int, len(entries))
	groups := make([][]preflightTaskEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.readiness == nil || entry.readiness.pinnedImage == "" {
			groups = append(groups, []preflightTaskEntry{entry})
			continue
		}
		key := canonicalPinnedImageRef(entry.readiness.pinnedImage)
		groupIdx, ok := byKey[key]
		if !ok {
			groupIdx = len(groups)
			byKey[key] = groupIdx
			groups = append(groups, nil)
		}
		groups[groupIdx] = append(groups[groupIdx], entry)
	}
	return groups
}

type pendingRuntimePreflightReceipt struct {
	experiment string
	path       string
	receipt    runtimePreflightReceipt
}

func commitRuntimePreflightReceipts(task string, pending []pendingRuntimePreflightReceipt) error {
	for _, item := range pending {
		if err := writeJSON(item.path, item.receipt); err != nil {
			return fmt.Errorf("record successful runtime preflight for experiment %q task %q: %w", item.experiment, task, err)
		}
	}
	return nil
}

func (r *runtimePreflightRunner) runSharedGroup(ctx context.Context, group []preflightTaskEntry, onWorkError func(error)) error {
	type heldTask struct {
		task      string
		readiness loadedTaskReadiness
		pending   []pendingRuntimePreflightReceipt
		overlayOK bool
	}
	held := make([]heldTask, 0, len(group))
	var runErr error
	var cleanupErrs []error
	for _, entry := range group {
		if ctx.Err() != nil {
			runErr = context.Cause(ctx)
			break
		}
		pending, used, err := r.runTaskItems(ctx, entry.task, entry.work, nil)
		if err != nil {
			runErr = err
			if onWorkError != nil {
				onWorkError(err)
			}
		}
		if used && entry.readiness != nil {
			overlayOK := true
			var taskReclaim *loadedTaskReadiness
			if len(entry.readiness.overlay) > 0 && entry.readiness.agentImage != "" {
				taskReclaim = &loadedTaskReadiness{contract: entry.readiness.contract, pinnedImage: entry.readiness.agentImage}
			} else if entry.readiness.contract.Task != "" {
				taskReclaim = &loadedTaskReadiness{contract: entry.readiness.contract}
			}
			if taskReclaim != nil {
				cleanupCtx, cancelCleanup := detachedBenchmarkCleanupContext(ctx)
				cleanupErr := r.checks.reclaimImages(cleanupCtx, *taskReclaim)
				cancelCleanup()
				if cleanupErr != nil {
					overlayOK = false
					wrapped := fmt.Errorf("reclaim task images after runtime preflights for %q: %w", entry.task, cleanupErr)
					r.recordCleanupError(wrapped)
					cleanupErrs = append(cleanupErrs, wrapped)
					if runErr == nil {
						runErr = wrapped
						if onWorkError != nil {
							onWorkError(wrapped)
						}
					}
				}
			}
			held = append(held, heldTask{task: entry.task, readiness: *entry.readiness, pending: pending, overlayOK: overlayOK})
			if !overlayOK {
				break
			}
		}
		if err != nil {
			break
		}
	}
	cleaned := make(map[string]error, len(held))
	for _, h := range held {
		allOK := h.overlayOK
		if h.readiness.pinnedImage != "" {
			key := canonicalPinnedImageRef(h.readiness.pinnedImage)
			reclaimErr, seen := cleaned[key]
			if !seen {
				cleanupCtx, cancelCleanup := detachedBenchmarkCleanupContext(ctx)
				reclaimErr = r.checks.reclaimImages(cleanupCtx, loadedTaskReadiness{pinnedImage: h.readiness.pinnedImage})
				cancelCleanup()
				cleaned[key] = reclaimErr
				if reclaimErr != nil {
					wrapped := fmt.Errorf("reclaim task images after runtime preflights for %q: %w", h.task, reclaimErr)
					r.recordCleanupError(wrapped)
					cleanupErrs = append(cleanupErrs, wrapped)
				}
			}
			if reclaimErr != nil {
				allOK = false
			}
		}
		if allOK {
			if commitErr := commitRuntimePreflightReceipts(h.task, h.pending); commitErr != nil {
				r.recordCleanupError(commitErr)
				cleanupErrs = append(cleanupErrs, commitErr)
			}
		}
	}
	return errors.Join(runErr, errors.Join(cleanupErrs...))
}

func (r *runtimePreflightRunner) runTask(ctx context.Context, task string, work []studyRuntimePreflight, preloaded *loadedTaskReadiness, onWorkError func(error)) error {
	var cleanupReadiness *loadedTaskReadiness
	onFirst := func() error {
		if !r.reclaimTaskImages {
			return nil
		}
		if preloaded != nil {
			readiness := *preloaded
			cleanupReadiness = &readiness
			return nil
		}
		readiness, err := r.checks.loadTaskReadiness(r.source, r.checkout, task)
		if err != nil {
			return err
		}
		cleanupReadiness = &readiness
		return nil
	}
	pending, _, runErr := r.runTaskItems(ctx, task, work, onFirst)
	if runErr != nil && onWorkError != nil {
		onWorkError(runErr)
	}
	deferReclaim := runErr == nil && r.deferReclaimTask != "" && task == r.deferReclaimTask
	if cleanupReadiness != nil && !deferReclaim {
		cleanupCtx, cancelCleanup := detachedBenchmarkCleanupContext(ctx)
		cleanupErr := r.checks.reclaimImages(cleanupCtx, *cleanupReadiness)
		cancelCleanup()
		if cleanupErr != nil {
			wrapped := fmt.Errorf("reclaim task images after runtime preflights for %q: %w", task, cleanupErr)
			r.recordCleanupError(wrapped)
			return errors.Join(runErr, wrapped)
		}
	}
	if commitErr := commitRuntimePreflightReceipts(task, pending); commitErr != nil {
		r.recordCleanupError(commitErr)
		if deferReclaim && cleanupReadiness != nil {
			cleanupCtx, cancelCleanup := detachedBenchmarkCleanupContext(ctx)
			if cleanupErr := r.checks.reclaimImages(cleanupCtx, *cleanupReadiness); cleanupErr != nil {
				wrapped := fmt.Errorf("reclaim task images after runtime preflights for %q: %w", task, cleanupErr)
				r.recordCleanupError(wrapped)
				cancelCleanup()
				return errors.Join(runErr, commitErr, wrapped)
			}
			cancelCleanup()
		}
		return errors.Join(runErr, commitErr)
	}
	if deferReclaim && cleanupReadiness != nil {
		r.retainedTask = task
		r.retainedReadiness = cleanupReadiness
	}
	return runErr
}

func (r *runtimePreflightRunner) runTaskItems(ctx context.Context, task string, work []studyRuntimePreflight, onBeforeFirst func() error) ([]pendingRuntimePreflightReceipt, bool, error) {
	var pending []pendingRuntimePreflightReceipt
	used := false
	for _, item := range work {
		cached, receipt, receiptPath, receiptErr := completedRuntimePreflight(item.request, r.hostArchitecture)
		if receiptErr != nil {
			return pending, used, receiptErr
		}
		if cached {
			r.recordComplete(task, item.experiment)
			continue
		}
		if ctx.Err() != nil {
			return pending, used, context.Cause(ctx)
		}
		if !used {
			if onBeforeFirst != nil {
				if err := onBeforeFirst(); err != nil {
					return pending, used, err
				}
			}
			used = true
		}
		eventID, eventErr := NewEventID()
		if eventErr != nil {
			return pending, used, fmt.Errorf("create runtime preflight event for experiment %q task %q: %w", item.experiment, task, eventErr)
		}
		item.request.EventID = eventID
		r.emitStart(task, item.experiment)
		item.request.datasets = &r.checks.datasets
		if preflightErr := r.checks.preflightRuntime(ctx, item.request); preflightErr != nil {
			return pending, used, fmt.Errorf("preflight experiment %q task %q runtime: %w", item.experiment, task, preflightErr)
		}
		pending = append(pending, pendingRuntimePreflightReceipt{experiment: item.experiment, path: receiptPath, receipt: receipt})
		r.recordComplete(task, item.experiment)
	}
	return pending, used, nil
}

func completedRuntimePreflight(request ExecutionRequest, hostArchitecture string) (bool, runtimePreflightReceipt, string, error) {
	if request.EvidenceDir == "" {
		return false, runtimePreflightReceipt{}, "", errors.New("benchmark runtime preflight requires an evidence directory")
	}
	if hostArchitecture == "" {
		return false, runtimePreflightReceipt{}, "", errors.New("benchmark runtime preflight requires a Docker host architecture")
	}
	receipt := runtimePreflightReceipt{
		Schema: runtimePreflightReceiptSchema, DeepSWECommit: DeepSWECommit, PierVersion: PierVersion,
		TaskContainerPlatform: benchmarkTaskContainerPlatform, HostOS: runtime.GOOS, HostArchitecture: hostArchitecture,
		Task:         request.Task,
		TaskChecksum: request.TaskChecksum, EnvironmentIdentity: request.EnvironmentIdentity,
		Arm: request.Arm, ProviderAdapter: request.Model.Adapter,
		RuntimeModel: request.Model.RuntimeIdentifier, ReasoningEffort: request.Effort,
		ProviderClientVersion: request.Model.ProviderClientVersion, AdapterSHA256: request.AdapterSHA256,
		TreatmentHash: executionTreatmentHash(request), AgentTimeoutMultiplier: request.AgentTimeoutMultiplier,
	}
	if isSWERebenchSource(request.BenchmarkSource) {
		dataset := request.Dataset
		if dataset == "" {
			dataset = SWERebenchV2Dataset
		}
		receipt.Schema = sweRebenchRuntimePreflightReceiptSchema
		receipt.DeepSWECommit = ""
		receipt.BenchmarkSource = request.BenchmarkSource
		receipt.Dataset = dataset
	}
	identity, err := hashCanonical(receipt)
	if err != nil {
		return false, runtimePreflightReceipt{}, "", fmt.Errorf("identify benchmark runtime preflight: %w", err)
	}
	path := filepath.Join(request.EvidenceDir, "runtime-preflights", identity+".json")
	var existing runtimePreflightReceipt
	if err := readStudyJSON(path, &existing); errors.Is(err, os.ErrNotExist) {
		return false, receipt, path, nil
	} else if err != nil {
		return false, runtimePreflightReceipt{}, "", fmt.Errorf("read benchmark runtime preflight receipt: %w", err)
	}
	if existing != receipt {
		return false, runtimePreflightReceipt{}, "", fmt.Errorf("benchmark runtime preflight receipt %s does not match its content-addressed identity", path)
	}
	return true, receipt, path, nil
}

func stageStudyExperimentBundles(repoRoot string, prepared *preparedStudy) ([]*TreatmentBundle, error) {
	bundles := make([]*TreatmentBundle, len(prepared.experiments))
	source := prepared.selection.benchmarkSource()
	for index, experiment := range prepared.experiments {
		if !experimentUsesAgentLayer(experiment.studyExperiment) {
			continue
		}
		bundle, err := buildStudyTreatmentBundle(repoRoot, experiment)
		if err != nil {
			return nil, fmt.Errorf("stage experiment %q: %w", experiment.Name, err)
		}
		bundle, err = pinStudyTreatmentBundle(repoRoot, source, bundle)
		if err != nil {
			return nil, fmt.Errorf("pin experiment %q effective bundle: %w", experiment.Name, err)
		}
		bundles[index] = bundle
	}
	return bundles, nil
}

func studyDeclaresTreatment(prepared *preparedStudy) bool {
	for _, experiment := range prepared.experiments {
		if experimentUsesAgentLayer(experiment.studyExperiment) {
			return true
		}
	}
	return false
}

func (checks studyChecks) stageStudyBundlesIfNeeded(repoRoot string, prepared *preparedStudy) ([]*TreatmentBundle, error) {
	if !studyDeclaresTreatment(prepared) {
		return make([]*TreatmentBundle, len(prepared.experiments)), nil
	}
	return checks.stageBundles(repoRoot, prepared)
}

const (
	maxHistoricalStudyDirectories = 1024
	immutableStudyManifestSchema  = "deepswe-study-manifest-v1"
)

type cachedStudyCandidate struct {
	stateDir              string
	reportClaimedComplete bool
}

type cachedStudyReportDeclaration struct {
	SchemaVersion string                             `json:"schema_version"`
	StudyID       string                             `json:"study_id"`
	SelectionID   string                             `json:"selection_id"`
	Experiments   []cachedStudyExperimentDeclaration `json:"experiments"`
}

type cachedStudyExperimentDeclaration struct {
	Name                    string                   `json:"name"`
	Identity                string                   `json:"identity"`
	Model                   string                   `json:"model"`
	Reasoning               string                   `json:"reasoning"`
	AuthenticationPreflight *AuthenticationPreflight `json:"authentication_preflight,omitempty"`
	CompletedCells          int                      `json:"completed_cells"`
	RequiredCells           int                      `json:"required_cells"`
}

func listPlausibleCompletedCachedStudies(repoRoot string, prepared *preparedStudy) ([]cachedStudyCandidate, error) {
	root := filepath.Join(benchmarkStateRoot(repoRoot, prepared.selection.benchmarkSource()), "studies")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect completed study state: %w", err)
	}
	var directories int
	var candidates []cachedStudyCandidate
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		directories++
		if directories > maxHistoricalStudyDirectories {
			return nil, fmt.Errorf("benchmark study cache inspection exceeded %d historical study directories under %s; remove unused study state before retrying", maxHistoricalStudyDirectories, root)
		}
		stateDir := filepath.Join(root, entry.Name())
		var report cachedStudyReportDeclaration
		if err := readStudyJSON(filepath.Join(stateDir, "report", "report.json"), &report); err == nil && cachedStudyReportMatchesDeclaration(report, prepared, entry.Name()) {
			candidates = append(candidates, cachedStudyCandidate{stateDir: stateDir, reportClaimedComplete: true})
			continue
		}
		var manifest immutableStudyManifest
		if err := readStudyJSON(filepath.Join(stateDir, "study-manifest.json"), &manifest); err != nil {
			continue
		}
		if !studyManifestDeclarationCompatible(manifest, prepared) {
			continue
		}
		candidates = append(candidates, cachedStudyCandidate{stateDir: stateDir})
	}
	return candidates, nil
}

func cachedStudyReportMatchesDeclaration(report cachedStudyReportDeclaration, prepared *preparedStudy, studyID string) bool {
	if !cachedStudyReportMatchesIdentity(report, prepared, studyID) {
		return false
	}
	for _, item := range report.Experiments {
		if item.CompletedCells != item.RequiredCells {
			return false
		}
	}
	return true
}

func cachedStudyReportMatchesIdentity(report cachedStudyReportDeclaration, prepared *preparedStudy, studyID string) bool {
	if report.SchemaVersion != studyReportSchema || report.StudyID != studyID || report.SelectionID != prepared.selectionID ||
		len(report.Experiments) != len(prepared.experiments) {
		return false
	}
	required := 0
	for _, task := range prepared.selection.Tasks {
		required += task.Repetitions
	}
	if required < 1 {
		return false
	}
	for index, experiment := range prepared.experiments {
		item := report.Experiments[index]
		if item.Name != experiment.Name || item.Identity != experiment.identity ||
			item.Model != experiment.model.PublishedIdentifier || item.Reasoning != experiment.effort {
			return false
		}
		if item.RequiredCells != required {
			return false
		}
	}
	return true
}

func (checks studyChecks) loadCompleteCachedStudy(repoRoot string, prepared *preparedStudy, candidates []cachedStudyCandidate, tasks []benchmarkPlanTask, concurrency int) (matrixPreparation, []*TreatmentBundle, bool, error) {
	var reportClaimed, manifestOnly []cachedStudyCandidate
	for _, candidate := range candidates {
		if candidate.reportClaimedComplete {
			reportClaimed = append(reportClaimed, candidate)
			continue
		}
		manifestOnly = append(manifestOnly, candidate)
	}
	var bundles []*TreatmentBundle
	var matches []matrixPreparation
	if len(reportClaimed) > 0 {
		var err error
		bundles, err = checks.stageStudyBundlesIfNeeded(repoRoot, prepared)
		if err != nil {
			return matrixPreparation{}, nil, false, err
		}
		for _, candidate := range reportClaimed {
			preparation, skip, err := loadReportClaimedCachedStudy(repoRoot, prepared, candidate.stateDir, bundles, tasks, concurrency)
			if err != nil {
				return matrixPreparation{}, nil, false, err
			}
			if skip {
				continue
			}
			matches = append(matches, preparation)
		}
	}
	var completeManifestOnly []cachedStudyCandidate
	for _, candidate := range manifestOnly {
		complete, err := manifestOnlyCachedStudyComplete(repoRoot, prepared, candidate.stateDir, tasks, concurrency)
		if err != nil {
			return matrixPreparation{}, nil, false, err
		}
		if complete {
			completeManifestOnly = append(completeManifestOnly, candidate)
		}
	}
	if len(completeManifestOnly) > 0 {
		if bundles == nil {
			var err error
			bundles, err = checks.stageStudyBundlesIfNeeded(repoRoot, prepared)
			if err != nil {
				return matrixPreparation{}, nil, false, err
			}
		}
		for _, candidate := range completeManifestOnly {
			var manifest immutableStudyManifest
			if err := readStudyJSON(filepath.Join(candidate.stateDir, "study-manifest.json"), &manifest); err != nil {
				return matrixPreparation{}, nil, false, fmt.Errorf("read immutable study manifest %s: %w", filepath.Base(candidate.stateDir), err)
			}
			if !studyManifestBundleMatches(manifest, prepared, bundles) {
				continue
			}
			preparation, err := preparationFromCachedStudy(repoRoot, prepared, manifest, candidate.stateDir, bundles, tasks, concurrency)
			if err != nil {
				return matrixPreparation{}, nil, false, err
			}
			matches = append(matches, preparation)
		}
	}
	selected, found, err := selectCachedStudy(prepared, matches, "completed benchmark study matches more than one historical state directory")
	if err != nil {
		return matrixPreparation{}, nil, false, err
	}
	return selected, bundles, found, nil
}

// loadRecoverableCachedStudy binds recovery to immutable historical runtime
// identity. A candidate binary may carry a newer embedded adapter, which must
// not redirect recovery into a newly identified study and strand the retained
// checkpoint it was invoked to canonicalize. Historical arm IDs are recomputed
// from the current experiment identity plus the retained bundle, adapter, and
// runtime hashes so a same-named experiment with different treatment inputs
// cannot bind to an unrelated study.
func loadRecoverableCachedStudy(repoRoot string, prepared *preparedStudy, candidates []cachedStudyCandidate, tasks []benchmarkPlanTask, concurrency int) (matrixPreparation, bool, error) {
	var matches []matrixPreparation
	for _, candidate := range candidates {
		preparation, manifest, compatible, err := recoveryPreparationFromCandidate(prepared, candidate.stateDir, tasks, concurrency)
		if err != nil {
			return matrixPreparation{}, false, err
		}
		if !compatible {
			continue
		}
		recoverable, err := hasTerminalVerifierTimeoutCell(repoRoot, preparation)
		if err != nil {
			return matrixPreparation{}, false, err
		}
		if recoverable {
			if err := restoreHistoricalStudyTreatmentProvenance(repoRoot, candidate.stateDir, manifest, &preparation); err != nil {
				return matrixPreparation{}, false, err
			}
			matches = append(matches, preparation)
		}
	}
	return selectCachedStudy(prepared, matches, "terminal verifier timeout recovery matches more than one historical study; narrow or repair retained study state before retrying")
}

func loadCompleteCachedStudyForRecovery(repoRoot string, prepared *preparedStudy, candidates []cachedStudyCandidate, tasks []benchmarkPlanTask, concurrency int) (matrixPreparation, bool, error) {
	var matches []matrixPreparation
	for _, candidate := range candidates {
		preparation, manifest, compatible, err := recoveryPreparationFromCandidate(prepared, candidate.stateDir, tasks, concurrency)
		if err != nil {
			return matrixPreparation{}, false, err
		}
		if !compatible {
			continue
		}
		progress, err := studyProgressChecked(preparation)
		if err != nil {
			return matrixPreparation{}, false, err
		}
		if progress.Missing > 0 {
			continue
		}
		if err := restoreHistoricalStudyTreatmentProvenance(repoRoot, candidate.stateDir, manifest, &preparation); err != nil {
			return matrixPreparation{}, false, err
		}
		authentication, err := cachedAuthenticationPreflight(candidate.stateDir, prepared)
		if err != nil {
			return matrixPreparation{}, false, err
		}
		preparation.authentication = authentication
		matches = append(matches, preparation)
	}
	return selectCachedStudy(prepared, matches, "complete benchmark study matches more than one historical state directory")
}

// selectCachedStudy binds prepared to the single matching historical study and
// rejects ambiguous matches with conflict.
func selectCachedStudy(prepared *preparedStudy, matches []matrixPreparation, conflict string) (matrixPreparation, bool, error) {
	switch len(matches) {
	case 0:
		return matrixPreparation{}, false, nil
	case 1:
		prepared.studyID = filepath.Base(matches[0].stateDir)
		return matches[0], true, nil
	default:
		return matrixPreparation{}, false, errors.New(conflict)
	}
}

func restoreHistoricalStudyTreatmentProvenance(repoRoot, stateDir string, manifest immutableStudyManifest, preparation *matrixPreparation) error {
	for index, contract := range manifest.Arms {
		historical := historicalTreatmentBundle(contract)
		if historical == nil {
			preparation.arms[index].Bundle = nil
			continue
		}
		if contract.Bundle == "" {
			return fmt.Errorf("historical study %s arm %q has runtime provenance without a treatment manifest hash", filepath.Base(stateDir), contract.Name)
		}
		pinRoot := studyTreatmentPinRoot(repoRoot, preparation.selection.benchmarkSource(), contract.Bundle)
		var pin studyTreatmentPin
		if err := readStudyJSON(filepath.Join(pinRoot, "pin.json"), &pin); err != nil {
			return fmt.Errorf("read historical study %s treatment pin %s: %w", filepath.Base(stateDir), contract.Bundle, err)
		}
		bundle, err := studyTreatmentBundleFromPin(pinRoot, pin)
		if err != nil {
			return fmt.Errorf("validate historical study %s treatment pin %s: %w", filepath.Base(stateDir), contract.Bundle, err)
		}
		if bundle.ManifestHash != contract.Bundle || bundle.AdapterSHA256 != contract.Adapter ||
			bundle.LinuxBinarySHA256 != contract.Runtime || bundle.RuntimeSourceKind != contract.RuntimeSource ||
			bundle.RuntimeVersion != contract.RuntimeVersion {
			return fmt.Errorf("historical study %s treatment pin %s conflicts with its immutable arm contract", filepath.Base(stateDir), contract.Bundle)
		}
		if bundle.TemplatesCommit != contract.TemplatesCommit || bundle.TemplatesDirty != contract.TemplatesDirty {
			if contract.TemplatesCommit != "" || contract.TemplatesDirty {
				return fmt.Errorf("historical study %s treatment pin %s conflicts with its immutable arm contract", filepath.Base(stateDir), contract.Bundle)
			}
			bundle.TemplatesCommit = ""
			bundle.TemplatesDirty = false
		}
		preparation.arms[index].Bundle = bundle
	}
	return nil
}

func recoveryPreparationFromCandidate(prepared *preparedStudy, stateDir string, tasks []benchmarkPlanTask, concurrency int) (matrixPreparation, immutableStudyManifest, bool, error) {
	var manifest immutableStudyManifest
	if err := readStudyJSON(filepath.Join(stateDir, "study-manifest.json"), &manifest); err != nil {
		return matrixPreparation{}, immutableStudyManifest{}, false, fmt.Errorf("read recovery immutable study manifest %s: %w", filepath.Base(stateDir), err)
	}
	if !studyManifestDeclarationCompatible(manifest, prepared) || filepath.Base(stateDir) != manifest.StudyID {
		return matrixPreparation{}, immutableStudyManifest{}, false, nil
	}
	preparation := recoveryPreparationFromManifest(prepared, manifest, stateDir, tasks, concurrency)
	for index := range preparation.arms {
		arm := &preparation.arms[index]
		historicalID, err := studyArmIdentity(
			prepared.selectionID, prepared.experiments[index].identity,
			manifest.Checksums, manifest.Environments,
			historicalTreatmentBundle(manifest.Arms[index]), manifest.Arms[index].Adapter, manifest.Arms[index].ProviderClientVersion,
		)
		if err != nil {
			return matrixPreparation{}, immutableStudyManifest{}, false, err
		}
		if historicalID != manifest.Arms[index].ID || arm.Label != manifest.Arms[index].Name {
			return matrixPreparation{}, immutableStudyManifest{}, false, nil
		}
		if err := requireStudyArmManifest(prepared.selectionID, tasks, preparation.checksums, arm); err != nil {
			return matrixPreparation{}, immutableStudyManifest{}, false, fmt.Errorf("validate recovery study %s: %w", filepath.Base(stateDir), err)
		}
	}
	return preparation, manifest, true, nil
}

func recoveryPreparationFromManifest(prepared *preparedStudy, manifest immutableStudyManifest, stateDir string, tasks []benchmarkPlanTask, concurrency int) matrixPreparation {
	preparation := matrixPreparation{
		selection: prepared.selection, selectionID: prepared.selectionID, tasks: tasks,
		checksums: copyStringMap(manifest.Checksums), environments: copyStringMap(manifest.Environments),
		taskConcurrency: concurrency, stateDir: stateDir,
	}
	bundles := historicalBundlesFromManifest(manifest)
	for index, experiment := range prepared.experiments {
		bundle := bundles[index]
		mode := ArmBaseline
		if bundle != nil {
			mode = ArmTreatment
		}
		loaded := loadedBenchmarkPlan{Model: experiment.model, Effort: experiment.effort}
		loaded.Plan.Tasks = tasks
		contract := manifest.Arms[index]
		loaded.Model.ProviderClientVersion = contract.ProviderClientVersion
		preparation.arms = append(preparation.arms, matrixArm{
			ID: contract.ID, Label: contract.Name, Mode: mode,
			BenchmarkSource: prepared.selection.benchmarkSource(), Dataset: prepared.selection.benchmarkDataset(),
			Loaded: loaded, Bundle: bundle,
			AdapterSHA256: contract.Adapter, AgentTimeoutMultiplier: skillsAgentTimeoutFactor,
			IgnoreProviderClientInManifest: true, StateDir: filepath.Join(stateDir, "arms", contract.ID),
		})
	}
	return preparation
}

// hasTerminalVerifierTimeoutCell deliberately scans every cell rather than
// stopping at the first match, so later cells' errors and checkpoint scratch
// recovery still apply before a study is bound for recovery.
func hasTerminalVerifierTimeoutCell(repoRoot string, preparation matrixPreparation) (bool, error) {
	found := false
	err := forEachTerminalVerifierTimeoutCell(repoRoot, preparation, nil, func(ExecutionRequest, pierExecutionCheckpoint) error {
		found = true
		return nil
	})
	return found, err
}

func loadReportClaimedCachedStudy(repoRoot string, prepared *preparedStudy, stateDir string, bundles []*TreatmentBundle, tasks []benchmarkPlanTask, concurrency int) (matrixPreparation, bool, error) {
	var manifest immutableStudyManifest
	if err := readStudyJSON(filepath.Join(stateDir, "study-manifest.json"), &manifest); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return matrixPreparation{}, false, fmt.Errorf("completed cached study %s is missing its immutable manifest", filepath.Base(stateDir))
		}
		return matrixPreparation{}, false, fmt.Errorf("read immutable study manifest %s: %w", filepath.Base(stateDir), err)
	}
	if !studyManifestDeclarationCompatible(manifest, prepared) {
		return matrixPreparation{}, false, fmt.Errorf("completed cached study %s conflicts with its immutable manifest declaration", filepath.Base(stateDir))
	}
	if !studyManifestBundleMatches(manifest, prepared, bundles) {
		return matrixPreparation{}, true, nil
	}
	preparation, err := preparationFromCachedStudy(repoRoot, prepared, manifest, stateDir, bundles, tasks, concurrency)
	if err != nil {
		return matrixPreparation{}, false, err
	}
	return preparation, false, nil
}

func manifestOnlyCachedStudyComplete(repoRoot string, prepared *preparedStudy, stateDir string, tasks []benchmarkPlanTask, concurrency int) (bool, error) {
	var manifest immutableStudyManifest
	if err := readStudyJSON(filepath.Join(stateDir, "study-manifest.json"), &manifest); err != nil {
		return false, fmt.Errorf("reread immutable study manifest %s: %w", filepath.Base(stateDir), err)
	}
	if !studyManifestDeclarationCompatible(manifest, prepared) || !studyManifestVerifierContractMatches(manifest, prepared.selection.benchmarkSource()) {
		return false, nil
	}
	probe := *prepared
	preparation, err := bindStudyPreparation(repoRoot, &probe, tasks, copyStringMap(manifest.Checksums), copyStringMap(manifest.Environments), historicalBundlesFromManifest(manifest), nil, concurrency)
	if err != nil {
		return false, err
	}
	if filepath.Base(stateDir) != manifest.StudyID || preparation.stateDir != stateDir {
		return false, nil
	}
	for index := range preparation.arms {
		arm := &preparation.arms[index]
		if arm.ID != manifest.Arms[index].ID || arm.Label != manifest.Arms[index].Name {
			return false, nil
		}
	}
	for index := range preparation.arms {
		if err := requireStudyArmManifest(prepared.selectionID, tasks, preparation.checksums, &preparation.arms[index]); err != nil {
			return false, err
		}
	}
	progress, err := studyProgressChecked(preparation)
	if err != nil {
		return false, err
	}
	return progress.Missing == 0, nil
}

func historicalBundlesFromManifest(manifest immutableStudyManifest) []*TreatmentBundle {
	bundles := make([]*TreatmentBundle, len(manifest.Arms))
	for index, arm := range manifest.Arms {
		bundles[index] = historicalTreatmentBundle(arm)
	}
	return bundles
}

// historicalTreatmentBundle reconstructs the metadata needed to prove
// study/arm identity and normalize retained receipts. Report generation and
// verifier recovery replace it with the content-addressed historical pin.
func historicalTreatmentBundle(contract studyArmContract) *TreatmentBundle {
	if contract.Bundle == "" && contract.Runtime == "" && contract.RuntimeSource == "" && contract.RuntimeVersion == "" {
		return nil
	}
	return &TreatmentBundle{
		ManifestHash:      contract.Bundle,
		AdapterSHA256:     contract.Adapter,
		LinuxBinarySHA256: contract.Runtime,
		RuntimeSourceKind: contract.RuntimeSource,
		RuntimeVersion:    contract.RuntimeVersion,
	}
}

func studyManifestDeclarationCompatible(manifest immutableStudyManifest, prepared *preparedStudy) bool {
	if manifest.SchemaVersion != immutableStudyManifestSchema || manifest.SelectionID != prepared.selectionID {
		return false
	}
	if len(manifest.Arms) != len(prepared.experiments) || len(manifest.Membership) != len(prepared.experiments) {
		return false
	}
	left, leftErr := hashCanonical(manifest.Resources)
	right, rightErr := hashCanonical(studyResourceContract())
	if leftErr != nil || rightErr != nil || left != right {
		return false
	}
	for index, experiment := range prepared.experiments {
		arm := manifest.Arms[index]
		if manifest.Membership[index] != experiment.Name || arm.Name != experiment.Name {
			return false
		}
		if arm.Target != experiment.model.RuntimeIdentifier+":"+experiment.effort {
			return false
		}
	}
	return true
}

func studyManifestVerifierContractMatches(manifest immutableStudyManifest, source string) bool {
	if !isSWERebenchSource(source) {
		return true
	}
	want, err := sweRebenchVerifierContractSHA256()
	return err == nil && manifest.VerifierContract != "" && manifest.VerifierContract == want
}

func studyManifestBundleMatches(manifest immutableStudyManifest, prepared *preparedStudy, bundles []*TreatmentBundle) bool {
	if len(manifest.Arms) != len(bundles) || len(prepared.experiments) != len(bundles) {
		return false
	}
	source := prepared.selection.benchmarkSource()
	if !studyManifestVerifierContractMatches(manifest, source) {
		return false
	}
	for index, arm := range manifest.Arms {
		bundle := bundles[index] // #nosec G602 -- all three parallel slices have equal lengths by the guard above.
		adapterSHA256, err := executionAdapterSHA256(bundle)
		if err != nil || arm.Adapter != adapterSHA256 || arm.ProviderClientVersion != prepared.experiments[index].model.ProviderClientVersion {
			return false
		}
		if bundle == nil {
			if arm.Bundle != "" || arm.Runtime != "" || arm.RuntimeSource != "" || arm.RuntimeVersion != "" {
				return false
			}
			continue
		}
		if arm.Bundle != bundle.ManifestHash || arm.Runtime != bundle.LinuxBinarySHA256 ||
			arm.RuntimeSource != bundle.RuntimeSourceKind || arm.RuntimeVersion != bundle.RuntimeVersion {
			return false
		}
	}
	return true
}

func preparationFromCachedStudy(repoRoot string, prepared *preparedStudy, manifest immutableStudyManifest, stateDir string, bundles []*TreatmentBundle, tasks []benchmarkPlanTask, concurrency int) (matrixPreparation, error) {
	if !studyManifestVerifierContractMatches(manifest, prepared.selection.benchmarkSource()) {
		return matrixPreparation{}, fmt.Errorf("completed cached study %s verifier contract does not match current SWE-rebench verifier", filepath.Base(stateDir))
	}
	preparation, err := bindStudyPreparation(repoRoot, prepared, tasks, copyStringMap(manifest.Checksums), copyStringMap(manifest.Environments), bundles, nil, concurrency)
	if err != nil {
		return matrixPreparation{}, err
	}
	if filepath.Base(stateDir) != manifest.StudyID {
		return matrixPreparation{}, fmt.Errorf("completed cached study %s conflicts with its immutable manifest identity", filepath.Base(stateDir))
	}
	if preparation.stateDir != stateDir {
		return matrixPreparation{}, fmt.Errorf("completed cached study %s identity does not match its state directory", filepath.Base(stateDir))
	}
	for index := range preparation.arms {
		arm := &preparation.arms[index]
		if arm.ID != manifest.Arms[index].ID || arm.Label != manifest.Arms[index].Name {
			return matrixPreparation{}, fmt.Errorf("completed cached study %s experiment %q identity does not match its immutable manifest", filepath.Base(stateDir), arm.Label)
		}
		if err := requireStudyArmManifest(prepared.selectionID, tasks, preparation.checksums, arm); err != nil {
			return matrixPreparation{}, err
		}
	}
	progress, err := studyProgressChecked(preparation)
	if err != nil {
		return matrixPreparation{}, err
	}
	if progress.Missing > 0 {
		return matrixPreparation{}, fmt.Errorf("completed cached study %s is missing required cell evidence", filepath.Base(stateDir))
	}
	authentication, err := cachedAuthenticationPreflight(stateDir, prepared)
	if err != nil {
		return matrixPreparation{}, err
	}
	preparation.authentication = authentication
	return preparation, nil
}

func cachedAuthenticationPreflight(stateDir string, prepared *preparedStudy) (map[string]AuthenticationPreflight, error) {
	var report cachedStudyReportDeclaration
	if err := readStudyJSON(filepath.Join(stateDir, "report", "report.json"), &report); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]AuthenticationPreflight{}, nil
		}
		return nil, fmt.Errorf("read completed cached study authentication provenance: %w", err)
	}
	if !cachedStudyReportMatchesIdentity(report, prepared, filepath.Base(stateDir)) {
		return nil, fmt.Errorf("completed cached study %s report declaration does not match its immutable study", filepath.Base(stateDir))
	}
	authentication := make(map[string]AuthenticationPreflight)
	for index, item := range report.Experiments {
		if item.AuthenticationPreflight == nil {
			continue
		}
		adapter := prepared.experiments[index].model.Adapter
		evidence := *item.AuthenticationPreflight
		if !validCachedAuthenticationPreflight(adapter, evidence) {
			return nil, fmt.Errorf("completed cached study %s has invalid authentication provenance for experiment %q", filepath.Base(stateDir), item.Name)
		}
		if existing, ok := authentication[adapter]; ok && !sameAuthenticationPreflight(existing, evidence) {
			return nil, fmt.Errorf("completed cached study %s has conflicting authentication provenance for provider %q", filepath.Base(stateDir), evidence.Provider)
		}
		authentication[adapter] = evidence
	}
	return authentication, nil
}

func validCachedAuthenticationPreflight(adapter string, evidence AuthenticationPreflight) bool {
	if evidence.VerifiedAt.IsZero() {
		return false
	}
	switch adapter {
	case adapterCodex:
		return evidence.Provider == adapterCodex && evidence.Check == codexLoginStatusCheck &&
			slices.ContainsFunc(codexLoginStatusAllowlist, func(method codexLoginStatusMethod) bool {
				return evidence.AuthenticationMethod == method.normalized
			})
	case adapterAntigravity:
		return evidence.Provider == adapterAntigravity && evidence.Check == authCheckOAuthProfilePresence && evidence.AuthenticationMethod == authMethodGoogleOAuth
	case adapterGrok:
		return evidence.Provider == adapterGrok && evidence.Check == authCheckJSONFilePresence && evidence.AuthenticationMethod == authMethodJSONFile
	}
	return false
}

func sameAuthenticationPreflight(left, right AuthenticationPreflight) bool {
	return left.Provider == right.Provider && left.Check == right.Check &&
		left.AuthenticationMethod == right.AuthenticationMethod && left.VerifiedAt.Equal(right.VerifiedAt)
}

func bindStudyPreparation(repoRoot string, prepared *preparedStudy, tasks []benchmarkPlanTask, checksums, environments map[string]string, bundles []*TreatmentBundle, authentication map[string]AuthenticationPreflight, concurrency int) (matrixPreparation, error) {
	preparation := matrixPreparation{selection: prepared.selection, selectionID: prepared.selectionID, tasks: tasks, checksums: checksums, environments: environments, authentication: authentication, taskConcurrency: concurrency}
	source := prepared.selection.benchmarkSource()
	for index, experiment := range prepared.experiments {
		adapterSHA256, err := executionAdapterSHA256(bundles[index])
		if err != nil {
			return matrixPreparation{}, err
		}
		identity, err := studyArmIdentity(prepared.selectionID, experiment.identity, checksums, environments,
			bundles[index], adapterSHA256, experiment.model.ProviderClientVersion)
		if err != nil {
			return matrixPreparation{}, err
		}
		mode := ArmBaseline
		if bundles[index] != nil {
			mode = ArmTreatment
		}
		loaded := loadedBenchmarkPlan{Model: experiment.model, Effort: experiment.effort}
		loaded.Plan.Tasks = tasks
		preparation.arms = append(preparation.arms, matrixArm{
			ID: identity, Label: experiment.Name, Mode: mode,
			BenchmarkSource: source, Dataset: prepared.selection.benchmarkDataset(),
			Loaded: loaded, Bundle: bundles[index], AdapterSHA256: adapterSHA256,
			AgentTimeoutMultiplier: skillsAgentTimeoutFactor, IgnoreProviderClientInManifest: true,
		})
	}
	membership := make([]struct{ Name, Arm string }, len(preparation.arms))
	for i, arm := range preparation.arms {
		membership[i] = struct{ Name, Arm string }{arm.Label, arm.ID}
	}
	studyID, err := identifyStudy(prepared.selectionID, membership, checksums, environments)
	if err != nil {
		return matrixPreparation{}, err
	}
	prepared.studyID = studyID
	preparation.stateDir = filepath.Join(benchmarkStateRoot(repoRoot, prepared.selection.benchmarkSource()), "studies", studyID)
	for index := range preparation.arms {
		preparation.arms[index].StateDir = filepath.Join(preparation.stateDir, "arms", preparation.arms[index].ID)
	}
	return preparation, nil
}

func executionAdapterSHA256(bundle *TreatmentBundle) (string, error) {
	if bundle != nil {
		if bundle.AdapterSHA256 == "" {
			return "", fmt.Errorf("benchmark treatment bundle is missing its Pier adapter hash")
		}
		return bundle.AdapterSHA256, nil
	}
	return embeddedPierAdapterSHA256()
}

func studyArmIdentity(selectionID, experimentIdentity string, checksums, environments map[string]string, bundle *TreatmentBundle, adapterSHA256, clientVersion string) (string, error) {
	identityInput := struct {
		Schema, Selection, Experiment          string
		TaskChecksums, Environments            map[string]string
		Resource                               map[string]any
		ManifestHash, AdapterHash, RuntimeHash string
		ProviderClientVersion                  string `json:"provider_client_version,omitempty"`
	}{Schema: "deepswe-study-arm-v2", Selection: selectionID, Experiment: experimentIdentity, AdapterHash: adapterSHA256,
		TaskChecksums: checksums, Environments: environments, Resource: studyResourceContract(), ProviderClientVersion: clientVersion}
	if bundle != nil {
		identityInput.ManifestHash, identityInput.RuntimeHash = bundle.ManifestHash, bundle.LinuxBinarySHA256
	}
	return hashCanonical(identityInput)
}

func studyResourceContract() map[string]any {
	return map[string]any{studyResourceSchemaKey: studyResourceSchema, studyResourceTimeoutKey: skillsAgentTimeoutFactor}
}

// reuseMatchingEvidence reuses only arms requested by this study. It checks
// sibling study compositions first, then compatible public matrix history;
// private campaign state is never traversed.
func reuseMatchingEvidence(repoRoot, source, selectionID string, tasks []benchmarkPlanTask, checksums, environments map[string]string, destination *matrixArm) error {
	if err := reuseMatchingStudyEvidence(repoRoot, source, selectionID, tasks, checksums, environments, destination); err != nil {
		return err
	}
	if isSWERebenchSource(source) {
		return nil
	}
	return reuseMatchingMatrixEvidence(repoRoot, selectionID, tasks, checksums, environments, destination)
}

func reuseMatchingStudyEvidence(repoRoot, source, selectionID string, tasks []benchmarkPlanTask, checksums, environments map[string]string, destination *matrixArm) error {
	root := filepath.Join(benchmarkStateRoot(repoRoot, source), "studies")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect compatible study evidence: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sourceDir := filepath.Join(root, entry.Name(), "arms", destination.ID)
		if sourceDir == destination.StateDir {
			continue
		}
		manifest, found, err := reusableStudyArmManifest(sourceDir)
		if err != nil {
			return err
		}
		if !found || !compatibleStudyArmManifest(manifest, selectionID, tasks, checksums, destination) {
			continue
		}
		source := *destination
		source.StateDir = sourceDir
		if err := reuseArmCells(source, destination, tasks, checksums, environments); err != nil {
			return err
		}
	}
	return nil
}

func reuseMatchingMatrixEvidence(repoRoot, selectionID string, tasks []benchmarkPlanTask, checksums, environments map[string]string, destination *matrixArm) error {
	root := filepath.Join(repoRoot, ".agent-layer", "state", "benchmarks", "deepswe", "matrices", selectionID, "arms")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect historical matrix evidence: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sourceDir := filepath.Join(root, entry.Name())
		manifest, found, err := reusableLegacyMatrixArmManifest(sourceDir)
		if err != nil {
			return err
		}
		if !found || !compatibleLegacyMatrixArmManifest(manifest, selectionID, tasks, checksums, destination, sourceDir) {
			continue
		}
		source := *destination
		source.StateDir = sourceDir
		if err := reuseArmCells(source, destination, tasks, checksums, environments); err != nil {
			return err
		}
	}
	return nil
}

func reusableStudyArmManifest(root string) (studyArmManifest, bool, error) {
	var manifest studyArmManifest
	if err := readStudyJSON(filepath.Join(root, "manifest.json"), &manifest); errors.Is(err, os.ErrNotExist) {
		return manifest, false, nil
	} else if err != nil {
		return manifest, false, fmt.Errorf("read reusable arm manifest %s: %w", root, err)
	}
	return manifest, true, nil
}

func compatibleStudyArmManifest(manifest studyArmManifest, selectionID string, tasks []benchmarkPlanTask, checksums map[string]string, destination *matrixArm) bool {
	return manifest.SchemaVersion == studyArmManifestSchema && manifest.SelectionID == selectionID &&
		manifest.Mode == destination.Mode && manifest.Model == destination.Loaded.Model.PublishedIdentifier &&
		manifest.Reasoning == destination.Loaded.Effort && maps.Equal(manifest.TaskChecksums, checksums) &&
		maps.Equal(manifest.Repetitions, repetitionsForTasks(tasks)) && manifest.AgentTimeoutMultiplier == destination.AgentTimeoutMultiplier &&
		manifest.TreatmentHash == bundleManifestHash(destination.Bundle) && manifest.AdapterSHA256 == destination.AdapterSHA256
}

func reusableLegacyMatrixArmManifest(root string) (matrixArmManifest, bool, error) {
	var manifest matrixArmManifest
	if err := readStudyJSON(filepath.Join(root, "manifest.json"), &manifest); errors.Is(err, os.ErrNotExist) {
		return manifest, false, nil
	} else if err != nil {
		return manifest, false, fmt.Errorf("read reusable legacy matrix arm manifest %s: %w", root, err)
	}
	return manifest, true, nil
}

func compatibleLegacyMatrixArmManifest(manifest matrixArmManifest, selectionID string, tasks []benchmarkPlanTask, checksums map[string]string, destination *matrixArm, sourceDir string) bool {
	multiplier := manifest.AgentTimeoutMultiplier
	if multiplier == 0 && manifest.Mode == ArmTreatment {
		multiplier = historicalTreatmentMultiplier(sourceDir, manifest.TreatmentHash)
	}
	return manifest.SchemaVersion == matrixManifestSchema && manifest.SelectionID == selectionID &&
		manifest.Mode == destination.Mode && manifest.Model == destination.Loaded.Model.PublishedIdentifier &&
		manifest.Reasoning == destination.Loaded.Effort && maps.Equal(manifest.TaskChecksums, checksums) &&
		maps.Equal(manifest.Repetitions, repetitionsForTasks(tasks)) && multiplier == destination.AgentTimeoutMultiplier &&
		manifest.TreatmentHash == bundleManifestHash(destination.Bundle) && (destination.Bundle != nil || destination.AdapterSHA256 == "")
}

func historicalTreatmentMultiplier(sourceDir, treatmentHash string) float64 {
	if treatmentHash == "" {
		return 0
	}
	matrixRoot := filepath.Dir(filepath.Dir(sourceDir))
	entries, err := os.ReadDir(filepath.Join(matrixRoot, "treatment-pins"))
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		var pin historicalMatrixTreatmentPin
		if entry.IsDir() && readStudyJSON(filepath.Join(matrixRoot, "treatment-pins", entry.Name(), "pin.json"), &pin) == nil && pin.ManifestHash == treatmentHash {
			return pin.Manifest.AgentTimeoutMultiplier
		}
	}
	return 0
}

// historicalMatrixTreatmentPin is intentionally a narrow reader for the
// predecessor runner's immutable pin evidence. New studies write
// studyTreatmentPin instead and never extend this retired schema.
type historicalMatrixTreatmentPin struct {
	ManifestHash string            `json:"manifest_hash"`
	Manifest     TreatmentManifest `json:"manifest"`
}

func reuseArmCells(source matrixArm, destination *matrixArm, tasks []benchmarkPlanTask, checksums, environments map[string]string) error {
	for _, task := range tasks {
		for attempt := 1; attempt <= task.RepetitionsPerArm; attempt++ {
			state, _, err := inspectStudyCell(*destination, task.ID, attempt, checksums[task.ID], environments[task.ID])
			if err != nil {
				return err
			}
			if state == studyCellValid {
				continue
			}
			sourcePath := armResultPath(source.StateDir, task.ID, attempt)
			result, err := readStudyResult(sourcePath, task.ID, attempt, checksums[task.ID], environments[task.ID], source)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("validate reusable %s repetition %d: %w", task.ID, attempt, err)
			}
			if err := promoteReusableCell(sourcePath, result, destination, task.ID, attempt, checksums[task.ID], environments[task.ID]); err != nil {
				return err
			}
		}
	}
	return nil
}

func promoteReusableCell(sourcePath string, result AttemptResult, destination *matrixArm, task string, attempt int, checksum, environment string) error {
	// readStudyResult has already validated this value, including any narrowly
	// authorized correction to predecessor matrix evidence. A study deliberately
	// does not consume legacy canonical-result sidecars, so promote the returned
	// canonical result itself rather than copying the obsolete source bytes.
	if err := result.Validate(); err != nil {
		return fmt.Errorf("validate canonical reusable result: %w", err)
	}
	destinationPath := armResultPath(destination.StateDir, task, attempt)
	stage, err := os.MkdirTemp(filepath.Dir(destination.StateDir), ".reuse-cell-")
	if err != nil {
		return fmt.Errorf("stage reusable cell: %w", err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	stagedResult := armResultPath(stage, task, attempt)
	if err := copyRequiredTree(filepath.Join(filepath.Dir(sourcePath), benchmarkArtifactsDir, result.EventID), filepath.Join(filepath.Dir(stagedResult), benchmarkArtifactsDir, result.EventID)); err != nil {
		return fmt.Errorf("copy reusable artifacts: %w", err)
	}
	if err := writeJSON(stagedResult, result); err != nil {
		return fmt.Errorf("stage canonical reusable result: %w", err)
	}
	stagedArm := *destination
	stagedArm.StateDir = stage
	if _, _, err := inspectStudyCell(stagedArm, task, attempt, checksum, environment); err != nil {
		return fmt.Errorf("validate staged reusable cell: %w", err)
	}
	if err := copyRequiredTree(filepath.Join(filepath.Dir(stagedResult), benchmarkArtifactsDir), filepath.Join(filepath.Dir(destinationPath), benchmarkArtifactsDir)); err != nil {
		return err
	}
	// Publish the result last and atomically. Until this succeeds the copied
	// artifacts are not a valid study cell, so a failed promotion is retriable
	// without allowing a raw legacy score or a sidecar to enter study analysis.
	if err := writeJSON(destinationPath, result); err != nil {
		return fmt.Errorf("publish canonical reusable result: %w", err)
	}
	return nil
}

func studyProgress(prepared preparedStudy, _ StudyOptions) StudyOutcome {
	required := 0
	for _, task := range prepared.selection.Tasks {
		required += task.Repetitions
	}
	outcome := StudyOutcome{StudyID: prepared.studyID, SelectionID: prepared.selectionID}
	for _, experiment := range prepared.experiments {
		agentLayer := experimentUsesAgentLayer(experiment.studyExperiment)
		if !agentLayer {
			outcome.HasBareExperiment = true
			if experiment.model.PublishedIdentifier == prepared.selection.Selector.Model && experiment.effort == prepared.selection.Selector.Reasoning {
				estimate := prepared.selection.EstimatedPublishedSpendUSD
				outcome.BarePublishedEstimateUSD = &estimate
			}
		}
		workflow := StudyExperimentProgress{
			Name: experiment.Name, Identity: experiment.identity, AgentLayer: agentLayer, Skills: experiment.Skills != "",
			CustomRunner:          experiment.Runner != "",
			RequiredDispatchRoles: append([]string(nil), experiment.RequiredDispatchRoles...), Required: required, Missing: required,
		}
		if workflow.CustomRunner {
			workflow.DispatchTargets = []StudyDispatchTargetProgress{{
				Agent: dispatchAgent(experiment.model), Model: dispatchModel(experiment.model), ReasoningEffort: experiment.effort,
			}}
		} else if workflow.Skills && len(workflow.RequiredDispatchRoles) > 0 {
			config := defaultTreatmentDispatchConfig(experiment.model, experiment.effort)
			for _, role := range workflow.RequiredDispatchRoles {
				switch role {
				case requiredRolePlanReviewer:
					for _, target := range config.PlanReviewers {
						workflow.DispatchTargets = append(workflow.DispatchTargets, StudyDispatchTargetProgress{Role: role, Agent: target.Agent, Model: target.Model, ReasoningEffort: target.ReasoningEffort})
					}
				case requiredRoleImplementer:
					target := config.Implementer
					workflow.DispatchTargets = append(workflow.DispatchTargets, StudyDispatchTargetProgress{Role: role, Agent: target.Agent, Model: target.Model, ReasoningEffort: target.ReasoningEffort})
				case requiredRoleCodeReviewer:
					target := config.CodeReviewer
					workflow.DispatchTargets = append(workflow.DispatchTargets, StudyDispatchTargetProgress{Role: role, Agent: target.Agent, Model: target.Model, ReasoningEffort: target.ReasoningEffort})
				}
			}
		}
		outcome.Experiments = append(outcome.Experiments, workflow)
		outcome.Required += required
		outcome.Missing += required
	}
	return outcome
}

func prepareStudy(options StudyOptions) (preparedStudy, error) {
	if options.RepoRoot == "" || options.StudyPath == "" {
		return preparedStudy{}, fmt.Errorf("benchmark run requires one study.toml path")
	}
	if options.TaskConcurrency == 0 {
		options.TaskConcurrency = 1
	}
	if options.TaskConcurrency < 1 || options.TaskConcurrency > 8 {
		return preparedStudy{}, fmt.Errorf("benchmark run task concurrency must be from 1 to 8")
	}
	studyPath, err := filepath.Abs(options.StudyPath)
	if err != nil {
		return preparedStudy{}, fmt.Errorf("resolve benchmark study: %w", err)
	}
	data, err := readRegularNonempty(studyPath)
	if err != nil {
		return preparedStudy{}, fmt.Errorf("read benchmark study: %w", err)
	}
	var document studyDocument
	decoder := toml.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		return preparedStudy{}, fmt.Errorf("decode benchmark study: %w", err)
	}
	if strings.TrimSpace(document.Selection) == "" || len(document.Experiments) == 0 {
		return preparedStudy{}, fmt.Errorf("benchmark study requires selection and one or more experiments")
	}
	stageParent := filepath.Join(options.RepoRoot, projectpaths.Cache)
	if err := os.MkdirAll(stageParent, 0o700); err != nil {
		return preparedStudy{}, fmt.Errorf("create study input snapshot root: %w", err)
	}
	inputRoot, err := os.MkdirTemp(stageParent, "benchmark-study-input-")
	if err != nil {
		return preparedStudy{}, fmt.Errorf("create study input snapshot: %w", err)
	}
	prepared := preparedStudy{document: document, inputRoot: inputRoot}
	keepInputs := false
	defer func() {
		if !keepInputs {
			prepared.cleanupInputs()
		}
	}()
	if err := writeSnapshotFile(filepath.Join(inputRoot, "study.toml"), data); err != nil {
		return preparedStudy{}, fmt.Errorf("snapshot benchmark study: %w", err)
	}
	base := filepath.Dir(studyPath)
	selectionPath, err := resolveStudyPath(base, document.Selection)
	if err != nil {
		return preparedStudy{}, fmt.Errorf("benchmark study selection: %w", err)
	}
	selectionSnapshot := filepath.Join(inputRoot, "selection.json")
	selectionData, err := snapshotStudySelection(selectionPath, selectionSnapshot)
	if err != nil {
		return preparedStudy{}, fmt.Errorf("benchmark study selection: %w", err)
	}
	selection, selectionID, err := loadMatrixSelection(selectionSnapshot, selectionData)
	if err != nil {
		return preparedStudy{}, err
	}
	if err := validateMatrixTaskFilter(selection, options.Tasks); err != nil {
		return preparedStudy{}, err
	}
	prepared.selection, prepared.selectionID = selection, selectionID
	seenNames := map[string]bool{}
	seenIdentities := map[string]bool{}
	for index, experiment := range document.Experiments {
		if strings.TrimSpace(experiment.Name) == "" || seenNames[experiment.Name] {
			return preparedStudy{}, fmt.Errorf("benchmark study experiment names must be unique and non-empty")
		}
		seenNames[experiment.Name] = true
		model, effort, err := ParseModelSelection(experiment.Model + ":" + experiment.Reasoning)
		if err != nil {
			return preparedStudy{}, fmt.Errorf("benchmark experiment %q: %w", experiment.Name, err)
		}
		if experiment.Model != modelNameForPublished(model.PublishedIdentifier) || experiment.Reasoning != effort {
			return preparedStudy{}, fmt.Errorf("benchmark experiment %q has an invalid explicit model or reasoning", experiment.Name)
		}
		if experiment.Runner != "" {
			if err := validateCustomRunnerExperimentDeclaration(experiment); err != nil {
				return preparedStudy{}, fmt.Errorf("benchmark experiment %q: %w", experiment.Name, err)
			}
		}
		roles, err := canonicalizeRequiredDispatchRoles(experiment.RequiredDispatchRoles, experiment.Skills != "")
		if err != nil {
			return preparedStudy{}, fmt.Errorf("benchmark experiment %q: %w", experiment.Name, err)
		}
		experiment.RequiredDispatchRoles = roles
		inputs, err := snapshotStudyExperimentInputs(inputRoot, index, base, experiment)
		if err != nil {
			return preparedStudy{}, fmt.Errorf("benchmark experiment %q: %w", experiment.Name, err)
		}
		hashes, err := validateExperimentInputs(inputs)
		if err != nil {
			return preparedStudy{}, fmt.Errorf("benchmark experiment %q: %w", experiment.Name, err)
		}
		identity, err := hashCanonical(struct {
			Schema    string            `json:"schema"`
			Model     string            `json:"model"`
			Reasoning string            `json:"reasoning"`
			Resources map[string]any    `json:"resources"`
			Inputs    map[string]string `json:"inputs"`
			Roles     []string          `json:"required_dispatch_roles,omitempty"`
		}{
			Schema: "deepswe-benchmark-experiment-v1", Model: model.PublishedIdentifier, Reasoning: effort,
			Resources: map[string]any{studyResourceSchemaKey: studyResourceSchema, studyResourceTimeoutKey: skillsAgentTimeoutFactor}, Inputs: hashes,
			Roles: roles,
		})
		if err != nil {
			return preparedStudy{}, fmt.Errorf("identify benchmark experiment %q: %w", experiment.Name, err)
		}
		if seenIdentities[identity] {
			return preparedStudy{}, fmt.Errorf("benchmark study has duplicate content-addressed experiment identities")
		}
		seenIdentities[identity] = true
		prepared.experiments = append(prepared.experiments, preparedStudyExperiment{
			studyExperiment: experiment, model: model, effort: effort, identity: identity, inputHashes: hashes, inputs: inputs,
		})
	}
	keepInputs = true
	return prepared, nil
}

// identifyStudy defines the production v3 state-directory identity after the
// task environment and immutable arm identities are known.
func identifyStudy(selectionID string, membership []struct{ Name, Arm string }, checksums, environments map[string]string) (string, error) {
	return hashCanonical(struct {
		Schema, Selection       string
		Membership              []struct{ Name, Arm string }
		Checksums, Environments map[string]string
		Resources               map[string]any
	}{Schema: "deepswe-study-v3", Selection: selectionID, Membership: membership, Checksums: checksums, Environments: environments, Resources: studyResourceContract()})
}

func canonicalizeRequiredDispatchRoles(roles []string, hasSkills bool) ([]string, error) {
	// pelletier/go-toml/v2 decodes an explicit required_dispatch_roles = [] as a
	// non-nil empty slice, so nil means the key was omitted.
	if roles == nil {
		if hasSkills {
			return nil, fmt.Errorf("skills require required_dispatch_roles")
		}
		return nil, nil
	}
	if !hasSkills {
		return nil, fmt.Errorf("required_dispatch_roles is only valid with skills")
	}
	seen := make(map[string]bool, len(roles))
	normalized := make([]string, 0, len(roles))
	for _, role := range roles {
		role = strings.TrimSpace(role)
		if role == "" {
			return nil, fmt.Errorf("required_dispatch_roles must not contain blank values")
		}
		if !validRequiredDispatchRole(role) {
			return nil, fmt.Errorf("unsupported required_dispatch_roles value %q", role)
		}
		if seen[role] {
			return nil, fmt.Errorf("required_dispatch_roles must not contain duplicate values")
		}
		seen[role] = true
		normalized = append(normalized, role)
	}
	sort.Strings(normalized)
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, nil
}

func validateCustomRunnerExperimentDeclaration(experiment studyExperiment) error {
	if experiment.Config == "" {
		return fmt.Errorf("runner requires config")
	}
	if experiment.Skills != "" {
		return fmt.Errorf("runner cannot be combined with skills")
	}
	if experiment.SkillsSource != "" {
		return fmt.Errorf("runner cannot be combined with skills_source")
	}
	if experiment.EntryPrompt != "" {
		return fmt.Errorf("runner cannot be combined with entry_prompt")
	}
	if experiment.RequiredDispatchRoles != nil {
		return fmt.Errorf("runner cannot be combined with required_dispatch_roles")
	}
	return nil
}

func snapshotStudyExperimentInputs(snapshotRoot string, index int, base string, experiment studyExperiment) (studyExperimentInputs, error) {
	usesLayer := experimentUsesAgentLayer(experiment)
	if usesLayer && experiment.Config == "" {
		return studyExperimentInputs{}, fmt.Errorf("agent layer inputs require config")
	}
	if experiment.Skills != "" && experiment.EntryPrompt == "" {
		return studyExperimentInputs{}, fmt.Errorf("skills require entry_prompt")
	}
	if experiment.Skills == "" && experiment.EntryPrompt != "" {
		return studyExperimentInputs{}, fmt.Errorf("entry_prompt is only valid with skills")
	}
	root := filepath.Join(snapshotRoot, "experiments", fmt.Sprintf("%03d", index))
	inputs := studyExperimentInputs{}
	for _, input := range []struct {
		name, value string
		directory   bool
		set         func(string)
	}{
		{"config", experiment.Config, false, func(path string) { inputs.Config = path }},
		{studyInputInstructions, experiment.Instructions, true, func(path string) { inputs.Instructions = path }},
		{studyInputSkills, experiment.Skills, true, func(path string) { inputs.Skills = path }},
		{"skills-source", experiment.SkillsSource, false, func(path string) { inputs.SkillsSource = path }},
		{studyInputEntryPrompt, experiment.EntryPrompt, false, func(path string) { inputs.EntryPrompt = path }},
		{studyInputRunner, experiment.Runner, true, func(path string) { inputs.Runner = path }},
	} {
		if input.value == "" {
			continue
		}
		source, err := resolveStudyPath(base, input.value)
		if err != nil {
			return studyExperimentInputs{}, fmt.Errorf("%s: %w", input.name, err)
		}
		destination := filepath.Join(root, input.name)
		if input.directory {
			info, statErr := os.Lstat(source)
			if statErr != nil {
				return studyExperimentInputs{}, fmt.Errorf("%s: %w", input.name, statErr)
			}
			if !info.IsDir() {
				return studyExperimentInputs{}, fmt.Errorf("%s: must be a directory", input.name)
			}
			var copyErr error
			switch {
			case input.name == studyInputSkills && experiment.SkillsSource != "":
				provenance, err := resolveStudyPath(base, experiment.SkillsSource)
				if err != nil {
					return studyExperimentInputs{}, fmt.Errorf("skills-source: %w", err)
				}
				copyErr = copyFrozenSkillsSource(provenance, source, destination, inputs.Instructions)
			case input.name == studyInputRunner:
				copyErr = copyRunnerSnapshotTree(source, destination, maxStudyRunnerBytes)
			default:
				copyErr = copyRequiredTree(source, destination)
			}
			if copyErr != nil {
				return studyExperimentInputs{}, fmt.Errorf("%s: %w", input.name, copyErr)
			}
		} else if err := snapshotStudyFile(source, destination); err != nil {
			return studyExperimentInputs{}, fmt.Errorf("%s: %w", input.name, err)
		}
		input.set(destination)
	}
	return inputs, nil
}

func snapshotStudyFile(source, destination string) error {
	data, err := readRegularNonempty(source)
	if err != nil {
		return err
	}
	return writeSnapshotFile(destination, data)
}

func snapshotStudySelection(source, destination string) ([]byte, error) {
	info, err := os.Lstat(source)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxStudySelectionBytes {
		return nil, fmt.Errorf("must be a non-empty JSON file no larger than %d bytes", maxStudySelectionBytes)
	}
	data, err := os.ReadFile(source) // #nosec G304 -- source is a validated declared study input.
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxStudySelectionBytes {
		return nil, fmt.Errorf("must be non-empty and no larger than %d bytes", maxStudySelectionBytes)
	}
	if err := writeSnapshotFile(destination, data); err != nil {
		return nil, err
	}
	return data, nil
}

func writeSnapshotFile(destination string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	return os.WriteFile(destination, data, 0o600) // #nosec G703 -- destination is beneath the private snapshot root.
}

func validateExperimentInputs(inputs studyExperimentInputs) (map[string]string, error) {
	if inputs.SkillsSource != "" {
		if _, err := readFrozenSkillsSource(inputs.SkillsSource, inputs.Skills, inputs.Instructions); err != nil {
			return nil, err
		}
	}
	var runnerArchive []byte
	if inputs.Runner != "" {
		var err error
		runnerArchive, err = packRunnerArchive(inputs.Runner, maxStudyRunnerBytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", studyInputRunner, err)
		}
	}
	hashes := map[string]string{}
	for _, input := range []struct {
		name, path string
		directory  bool
	}{
		{"config", inputs.Config, false}, {studyInputInstructions, inputs.Instructions, true},
		{studyInputSkills, inputs.Skills, true}, {studyInputEntryPrompt, inputs.EntryPrompt, false},
		{"skills-source", inputs.SkillsSource, false}, {studyInputRunner, inputs.Runner, true},
	} {
		if input.path == "" {
			continue
		}
		var digest string
		var contents []byte
		var err error
		switch {
		case input.name == studyInputRunner:
			digest = digestBytes(runnerArchive)
		case input.directory:
			digest, err = treeDigest(input.path)
		default:
			contents, err = readRegularNonempty(input.path)
			if err == nil {
				digest = digestBytes(contents)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", input.name, err)
		}
		hashes[input.name] = digest
		if input.name == studyInputEntryPrompt {
			if count := bytes.Count(contents, []byte("{{task}}")); count != 1 {
				return nil, fmt.Errorf("entry_prompt must contain exactly one literal {{task}} placeholder")
			}
		}
	}
	return hashes, nil
}

func resolveStudyPath(base, value string) (string, error) {
	if filepath.IsAbs(value) {
		return "", fmt.Errorf("paths must be relative to study.toml")
	}
	path := filepath.Clean(filepath.Join(base, value))
	relative, err := filepath.Rel(base, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes study directory")
	}
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", fmt.Errorf("resolve study directory: %w", err)
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	resolvedRelative, err := filepath.Rel(resolvedBase, resolvedPath)
	if err != nil || resolvedRelative == ".." || strings.HasPrefix(resolvedRelative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes study directory through a symlink")
	}
	return path, nil
}

func readRegularNonempty(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, fmt.Errorf("must be a non-empty regular file")
	}
	return os.ReadFile(path) // #nosec G304 -- validated explicit study input.
}

func treeDigest(root string) (string, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("must be a directory")
	}
	hash := sha256.New()
	var paths []string
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("contains non-regular file %s", path)
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		paths = append(paths, relative)
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(paths) == 0 {
		return "", fmt.Errorf("must not be empty")
	}
	sort.Strings(paths)
	for _, relative := range paths {
		data, err := os.ReadFile(filepath.Join(root, relative)) // #nosec G304 -- relative was collected from WalkDir below the validated root.
		if err != nil {
			return "", err
		}
		hash.Write([]byte(filepath.ToSlash(relative)))
		hash.Write([]byte{0})
		hash.Write(data)
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

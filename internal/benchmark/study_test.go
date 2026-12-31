package benchmark

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSameImmutableStudyManifestAllowsLegacyTemplateProvenance(t *testing.T) {
	existing := immutableStudyManifest{
		SchemaVersion: immutableStudyManifestSchema, StudyID: "study", SelectionID: "selection",
		Membership: []string{"Treatment"},
		Arms:       []studyArmContract{{Name: "Treatment", ID: "arm", Target: "luna:low", Bundle: "bundle", Adapter: "adapter", Runtime: strings.Repeat("r", 64)}},
	}
	next := existing
	next.Arms = append([]studyArmContract(nil), existing.Arms...)
	next.Arms[0].TemplatesCommit = strings.Repeat("c", 40)
	same, err := sameImmutableStudyManifest(existing, next)
	if err != nil || !same {
		t.Fatalf("legacy template provenance should remain compatible: same=%t err=%v", same, err)
	}
	existing.Arms[0].TemplatesCommit = strings.Repeat("c", 40)
	next.Arms[0].TemplatesCommit = strings.Repeat("d", 40)
	same, err = sameImmutableStudyManifest(existing, next)
	if err != nil || same {
		t.Fatalf("authenticated template provenance conflict accepted: same=%t err=%v", same, err)
	}
}

func TestStudyPublishedBareEstimateRequiresMatchingSelectorTarget(t *testing.T) {
	selection := matrixSelectionFixture()
	luna, low := mustParseModel(t, "luna:low")
	sol, medium := mustParseModel(t, "sol:medium")
	prepared := preparedStudy{selection: selection, experiments: []preparedStudyExperiment{{studyExperiment: studyExperiment{Name: "other bare"}, model: sol, effort: medium}}}
	outcome := studyProgress(prepared, StudyOptions{})
	if !outcome.HasBareExperiment || outcome.BarePublishedEstimateUSD != nil {
		t.Fatalf("unmatched bare estimate = %#v", outcome)
	}
	prepared.experiments = []preparedStudyExperiment{{studyExperiment: studyExperiment{Name: "selector bare"}, model: luna, effort: low}}
	outcome = studyProgress(prepared, StudyOptions{})
	if outcome.BarePublishedEstimateUSD == nil || *outcome.BarePublishedEstimateUSD != selection.EstimatedPublishedSpendUSD {
		t.Fatalf("matching bare estimate = %#v", outcome.BarePublishedEstimateUSD)
	}
}

func TestRunStudyDryRunAndPaidWorkflow(t *testing.T) {
	root := t.TempDir()
	writeBareStudy(t, root, "luna", "low")

	checks, _ := stubStudyInfrastructure(t, root)
	checks.preflight = func(selections []parsedSelection) error {
		if len(selections) != 1 || selections[0].model.PublishedIdentifier != publishedLuna || selections[0].effort != effortLow {
			return fmt.Errorf("unexpected study selections: %#v", selections)
		}
		return nil
	}
	checks.preflightRuntime = func(_ context.Context, request ExecutionRequest) error {
		if request.Arm != ArmBaseline || request.Bundle != nil || request.AdapterSHA256 == "" {
			return fmt.Errorf("unexpected bare runtime preflight: %#v", request)
		}
		return nil
	}
	checks.prepareTasks = func(_ context.Context, gotRoot string, _ benchmarkTarget, tasks []benchmarkPlanTask) (map[string]string, map[string]string, error) {
		if gotRoot != root || len(tasks) != 2 || tasks[0].ID != "first-task" || tasks[1].ID != "second-task" {
			return nil, nil, fmt.Errorf("unexpected task preparation: root=%q tasks=%#v", gotRoot, tasks)
		}
		return map[string]string{"first-task": "first-checksum", "second-task": "second-checksum"}, map[string]string{"first-task": "env-1", "second-task": "env-2"}, nil
	}

	dryExecutor := &studyWorkflowExecutor{}
	preparedCalls := 0
	dryOutcome, err := checks.runStudy(context.Background(), StudyOptions{
		RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true,
		OnPrepared: func(outcome StudyOutcome) error {
			preparedCalls++
			if outcome.Completed != 0 || outcome.Missing != 2 {
				return fmt.Errorf("unexpected dry-run progress: %#v", outcome)
			}
			return nil
		},
	}, dryExecutor)
	if err != nil {
		t.Fatal(err)
	}
	if preparedCalls != 1 || dryOutcome.Required != 2 || dryOutcome.Missing != 2 || len(dryExecutor.requests()) != 0 {
		t.Fatalf("dry-run outcome=%#v prepared calls=%d executor calls=%#v", dryOutcome, preparedCalls, dryExecutor.requests())
	}
	preparedErr := errors.New("progress output unavailable")
	blockedExecutor := &studyWorkflowExecutor{}
	if _, err := checks.runStudy(context.Background(), StudyOptions{
		RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"),
		OnPrepared: func(StudyOutcome) error { return preparedErr },
	}, blockedExecutor); !errors.Is(err, preparedErr) {
		t.Fatalf("prepared callback error=%v", err)
	}
	if calls := blockedExecutor.requests(); len(calls) != 0 {
		t.Fatalf("failed prepared callback reached provider: %#v", calls)
	}

	executor := &studyWorkflowExecutor{}
	var observed []ObservedCostRange
	events := make(map[StudyProgressKind]int)
	outcome, err := checks.runStudy(context.Background(), StudyOptions{
		RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), TaskConcurrency: 1,
		OnProgress:     func(event StudyProgress) { events[event.Kind]++ },
		OnCellComplete: func(cost ObservedCostRange) { observed = append(observed, cost) },
	}, executor)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Completed != 2 || outcome.Missing != 0 || outcome.ObservedInvocationCost.Midpoint != .2 || len(observed) != 2 {
		t.Fatalf("paid outcome=%#v observed=%#v", outcome, observed)
	}
	if events[StudyProgressCellStarted] != 2 || events[StudyProgressCellCompleted] != 2 {
		t.Fatalf("unexpected cell events: %v", events)
	}
	calls := executor.requests()
	if len(calls) != 2 || calls[0].Task != "first-task" || calls[1].Task != "second-task" {
		t.Fatalf("paid executor calls=%#v", calls)
	}
	for _, path := range []string{outcome.JSONPath, outcome.HTMLPath} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("study report %q: info=%v err=%v", path, info, err)
		}
	}
	report := mustReadStudyJSON[StudyReport](t, outcome.JSONPath)
	if report.StudyID != outcome.StudyID || len(report.Experiments) != 1 || report.Experiments[0].CompletedCells != 2 {
		t.Fatalf("study report=%#v", report)
	}

	resumeExecutor := &studyWorkflowExecutor{}
	resumed, err := checks.runStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true}, resumeExecutor)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Completed != 2 || resumed.Missing != 0 || len(resumeExecutor.requests()) != 0 {
		t.Fatalf("resumed dry run=%#v executor calls=%#v", resumed, resumeExecutor.requests())
	}
}

func TestConcurrentStudyPreparationsUseOnlyTheirOwnChecks(t *testing.T) {
	stages := []string{"preflight", "pier", "authentication", "disk", "tasks", "architecture", "runtime"}
	for i, failAt := range stages {
		t.Run(failAt, func(t *testing.T) {
			root := t.TempDir()
			writeBareStudy(t, root, "luna", "low")
			failure := errors.New(failAt)
			var calls []string
			check := func(stage string) error {
				calls = append(calls, stage)
				if stage == failAt {
					return failure
				}
				return nil
			}
			stub, _ := stubStudyInfrastructure(t, root)
			checks := studyChecks{
				preflight: func([]parsedSelection) error {
					t.Parallel() // Resume only after every study has entered preparation.
					return check("preflight")
				},
				verifyPier: func(context.Context) error { return check("pier") },
				validateAuthentication: func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
					return nil, check("authentication")
				},
				diskCapacity: func(context.Context) (int64, error) { return 8 << 30, check("disk") },
				prepareTasks: func(ctx context.Context, root string, target benchmarkTarget, tasks []benchmarkPlanTask) (map[string]string, map[string]string, error) {
					if err := check("tasks"); err != nil {
						return nil, nil, err
					}
					return stub.prepareTasks(ctx, root, target, tasks)
				},
				hostArchitecture: func(context.Context) (string, error) { return "amd64", check("architecture") },
				preflightRuntime: func(context.Context, ExecutionRequest) error { return check("runtime") },
			}
			executor := &studyWorkflowExecutor{}
			_, err := checks.runStudy(t.Context(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), ResourcePreflight: true}, executor)
			if !errors.Is(err, failure) || !slices.Equal(calls, stages[:i+1]) || len(executor.requests()) != 0 {
				t.Fatalf("checks=%v error=%v provider calls=%v", calls, err, executor.requests())
			}
		})
	}
}

func TestConcurrentStudiesPreflightAndReclaimOnlyTheirOwnImages(t *testing.T) {
	failure := errors.New("study failed")
	first := []string{"first-task"}
	for _, study := range []struct {
		name                  string
		options               StudyOptions
		preflightErr, wantErr error
		want                  string
	}{
		{"parallel dry run", StudyOptions{DryRun: true, TaskConcurrency: 2}, nil, nil, "check:first-task check:second-task reclaim:first-task reclaim:second-task"},
		{"serial paid", StudyOptions{}, nil, nil, "check:first-task reclaim:first-task check:second-task reclaim:second-task run:first-task reclaim:first-task run:second-task reclaim:second-task"},
		{"retained", StudyOptions{Tasks: first}, nil, nil, "check:first-task run:first-task reclaim:first-task"},
		{"abandoned", StudyOptions{Tasks: first, OnPrepared: func(StudyOutcome) error { return failure }}, nil, failure, "check:first-task reclaim:first-task"},
		{"failed", StudyOptions{}, failure, failure, "check:first-task reclaim:first-task"},
	} {
		root := t.TempDir()
		writeBareStudy(t, root, "luna", "low")
		checks, _ := stubStudyInfrastructure(t, root)
		t.Run(study.name, func(t *testing.T) {
			checks.datasets.preparedDeepSWE = root
			checks.preflight = func([]parsedSelection) error {
				t.Parallel() // All studies enter preparation before runtime checks begin.
				return nil
			}
			var mu sync.Mutex
			var events []string
			record := func(event string) {
				mu.Lock()
				events = append(events, event)
				mu.Unlock()
			}
			checks.preflightRuntime = func(_ context.Context, req ExecutionRequest) error {
				if req.RepoRoot != root {
					return fmt.Errorf("unexpected study root %q", req.RepoRoot)
				}
				record("check:" + req.Task)
				return study.preflightErr
			}
			checks.loadTaskReadiness = func(_, checkout, task string) (loadedTaskReadiness, error) {
				if checkout != root {
					return loadedTaskReadiness{}, fmt.Errorf("unexpected checkout %q for %q", checkout, root)
				}
				return loadedTaskReadiness{pinnedImage: root + "/" + task}, nil
			}
			checks.reclaimImages = func(_ context.Context, image loadedTaskReadiness) error {
				record("reclaim:" + strings.TrimPrefix(image.pinnedImage, root+"/"))
				return nil
			}
			options := study.options
			options.RepoRoot, options.StudyPath, options.ReclaimTaskImages = root, filepath.Join(root, "study.toml"), true
			var executor studyWorkflowExecutor
			_, err := checks.runStudy(t.Context(), options, taskExecutorFunc(func(ctx context.Context, req ExecutionRequest) (AttemptResult, error) {
				record("run:" + req.Task)
				return executor.Execute(ctx, req)
			}))
			if options.TaskConcurrency > 1 {
				slices.Sort(events) // Different tasks can interleave.
			}
			if !errors.Is(err, study.wantErr) || strings.Join(events, " ") != study.want {
				t.Fatalf("events=%v error=%v, want %q error=%v", events, err, study.want, study.wantErr)
			}
		})
	}
}

func TestRunStudyTaskFilterPreflightsOnlyRequestedTaskAndPreservesIdentity(t *testing.T) {
	root := t.TempDir()
	writeParsedBareStudy(t, root, "luna:low")
	checks, _ := stubStudyInfrastructure(t, root)
	checks.diskCapacity = func(context.Context) (int64, error) { return 5 << 30, nil }
	var preflighted []string
	checks.preflightRuntime = func(_ context.Context, req ExecutionRequest) error {
		preflighted = append(preflighted, req.Task)
		return nil
	}
	studyPath := filepath.Join(root, "study.toml")
	if _, err := checks.runStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: studyPath, DryRun: true, Tasks: []string{"unknown"}}, PierExecutor{}); err == nil || len(preflighted) != 0 {
		t.Fatalf("unknown task filter: err=%v preflighted=%v", err, preflighted)
	}
	filtered, err := checks.runStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: studyPath, DryRun: true, Tasks: []string{"second-task"}, TaskConcurrency: 2, ResourcePreflight: true}, PierExecutor{})
	if err != nil || strings.Join(preflighted, ",") != "second-task" {
		t.Fatalf("filtered dry run: err=%v preflighted=%v", err, preflighted)
	}
	full, err := checks.runStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: studyPath, DryRun: true, TaskConcurrency: 1}, PierExecutor{})
	if err != nil || full.StudyID != filtered.StudyID || strings.Join(preflighted, ",") != "second-task,first-task" {
		t.Fatalf("full dry run: err=%v filtered=%s full=%s preflighted=%v", err, filtered.StudyID, full.StudyID, preflighted)
	}
}

func TestRecoveryOnlyFailsWithoutPreparingTasksWhenNoRecoverableStudyExists(t *testing.T) {
	root := t.TempDir()
	writeBareStudy(t, root, "luna", "low")

	checks := blockStudyPreparation(t)
	_, err := checks.runStudy(context.Background(), StudyOptions{
		RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), RecoveryOnly: true, ResourcePreflight: true,
	}, PierExecutor{})
	if err == nil || !strings.Contains(err.Error(), "no retained terminal verifier timeout or complete study to recover") {
		t.Fatalf("recovery-only without retained study = %v", err)
	}
}

func TestRunStudyRejectsMissingManifestBeforeProviderWork(t *testing.T) {
	executor := &studyWorkflowExecutor{}
	if _, err := blockStudyPreparation(t).runStudy(context.Background(), StudyOptions{}, executor); err == nil || !strings.Contains(err.Error(), "requires one study.toml path") {
		t.Fatalf("missing study error=%v", err)
	}
	if calls := executor.requests(); len(calls) != 0 {
		t.Fatalf("invalid study reached provider: %#v", calls)
	}
}

func TestPrepareBenchmarkTasksValidatesBeforeCertification(t *testing.T) {
	t.Parallel()
	repoRoot, checkout := t.TempDir(), t.TempDir()
	writeAuditCatalogFixture(t, checkout, "first-task", "second-task")
	certifications := 0
	r := readinessForCheckout(checkout, auditContractsFixture("first-task", "second-task"), func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == commandRun {
			certifications++
		}
		return nil, nil
	})

	tasks := []benchmarkPlanTask{{ID: "first-task", RepetitionsPerArm: 1}, {ID: "second-task", RepetitionsPerArm: 1}}
	checksums, environments, err := r.prepareBenchmarkTasks(context.Background(), repoRoot, benchmarkTarget{}, tasks)
	if err != nil {
		t.Fatal(err)
	}
	if certifications != 2 || len(checksums["first-task"]) != 64 || len(checksums["second-task"]) != 64 ||
		environments["first-task"] == "" || environments["second-task"] == "" {
		t.Fatalf("checksums=%#v environments=%#v certifications=%d", checksums, environments, certifications)
	}

	certifications = 0
	mustRemove(t, filepath.Join(checkout, "tasks", "second-task", taskInstructionFile))
	if _, _, err := r.prepareBenchmarkTasks(context.Background(), t.TempDir(), benchmarkTarget{}, tasks); err == nil || !strings.Contains(err.Error(), "selected benchmark tasks failed static validation") || !strings.Contains(err.Error(), taskInstructionFile) {
		t.Fatalf("invalid task-tree error=%v", err)
	}
	if certifications != 0 {
		t.Fatalf("invalid task tree reached certification %d times", certifications)
	}
}

func runTestStudy(t *testing.T, checks studyChecks, root string) (StudyOutcome, error) {
	options := StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")}
	return checks.runStudy(t.Context(), options, &studyWorkflowExecutor{})
}

type studyWorkflowExecutor struct {
	mu    sync.Mutex
	calls []ExecutionRequest
}

func (executor *studyWorkflowExecutor) Execute(_ context.Context, request ExecutionRequest) (AttemptResult, error) {
	executor.mu.Lock()
	executor.calls = append(executor.calls, request)
	executor.mu.Unlock()
	if err := writePierExecutionReceipt(request, nil, nil); err != nil {
		return AttemptResult{}, err
	}
	cost, duration := .1, 1.0
	now := time.Now().UTC()
	return AttemptResult{
		SchemaVersion: StorageSchemaVersion, EventID: request.EventID,
		Attempt: request.Attempt, Task: request.Task, Status: statusSuccess,
		F2PPassed: 8, F2PTotal: 10, F2PScore: .8,
		CostUSD: &cost, CostKind: costKindProviderReported, DurationSeconds: &duration,
		TaskChecksum: request.TaskChecksum, EnvironmentIdentity: request.EnvironmentIdentity,
		StartedAt: now, FinishedAt: now, Provider: request.Model.Adapter,
		PublishedModel: request.Model.PublishedIdentifier, RuntimeModel: request.Model.RuntimeIdentifier,
		ReasoningEffort: request.Effort, ProviderClientVersion: request.Model.ProviderClientVersion,
		DispatchConformant: true, InvocationCount: 1,
	}, nil
}

func (executor *studyWorkflowExecutor) requests() []ExecutionRequest {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	return append([]ExecutionRequest(nil), executor.calls...)
}

// studyReportFixture is a luna:low study over the two fixture tasks with one
// baseline arm per name; tests score its arms and then build the report.
type studyReportFixture struct {
	study       preparedStudy
	preparation matrixPreparation
}

func newStudyReportFixture(t *testing.T, repetitions int, names ...string) *studyReportFixture {
	t.Helper()
	root := t.TempDir()
	selection := matrixSelectionFixture()
	var tasks []benchmarkPlanTask
	for index := range selection.Tasks {
		selection.Tasks[index].Repetitions = repetitions
		tasks = append(tasks, benchmarkPlanTask{ID: selection.Tasks[index].ID, RepetitionsPerArm: repetitions})
	}
	selectionID, err := hashCanonical(selection)
	if err != nil {
		t.Fatal(err)
	}
	model, effort := mustParseModel(t, "luna:low")
	fixture := &studyReportFixture{
		study: preparedStudy{selection: selection, selectionID: selectionID, studyID: strings.Repeat("s", 64)},
		preparation: matrixPreparation{
			selection: selection, selectionID: selectionID, stateDir: filepath.Join(root, "study"), tasks: tasks,
			checksums:       map[string]string{"first-task": "first-checksum", "second-task": "second-checksum"},
			environments:    map[string]string{"first-task": "env-1", "second-task": "env-2"},
			taskConcurrency: 1,
		},
	}
	for index, name := range names {
		identity := string(rune('a' + index))
		arm := matrixArmFixture(root, name, ArmBaseline, model, effort, tasks)
		arm.ID = strings.Repeat(identity, 64)
		fixture.preparation.arms = append(fixture.preparation.arms, arm)
		fixture.study.experiments = append(fixture.study.experiments, preparedStudyExperiment{
			studyExperiment: studyExperiment{Name: name}, model: model, effort: effort, identity: identity,
		})
	}
	return fixture
}

// score records one completed attempt per score for an arm's task.
func (fixture *studyReportFixture) score(t *testing.T, arm int, task string, conformant bool, scores ...float64) {
	t.Helper()
	for index, score := range scores {
		rewriteStudyAttemptConformance(t, fixture.preparation.arms[arm], task, index+1, fixture.preparation.checksums[task], score, 1, conformant)
	}
}

func (fixture *studyReportFixture) build(t *testing.T) (StudyReport, string, string) {
	t.Helper()
	report, jsonPath, htmlPath, err := buildStudyReport(fixture.study, fixture.preparation)
	if err != nil {
		t.Fatal(err)
	}
	return report, jsonPath, htmlPath
}

func TestStudyReportUsesWithinCellWelchVarianceAndHolmFamily(t *testing.T) {
	fixture := newStudyReportFixture(t, 2, "A", "B", "C")
	fixture.score(t, 0, "first-task", true, .2, .4)
	fixture.score(t, 0, "second-task", true, .6, .8)
	fixture.score(t, 1, "first-task", true, .4, .8)
	fixture.score(t, 1, "second-task", true, .1, .3)
	fixture.score(t, 2, "first-task", true, .3, .5)
	fixture.score(t, 2, "second-task", true, .2, .6)
	report, _, _ := fixture.build(t)
	if len(report.Experiments) != 3 || len(report.Comparisons) != 3 || report.HolmFamily.Size != 3 {
		t.Fatalf("report membership = %#v", report)
	}
	comparison := report.Comparisons[0]
	if !comparison.Available || comparison.InferenceSource != inferenceSourceObserved || comparison.Variance == nil || math.Abs(*comparison.Variance-.0048125) > 1e-12 {
		t.Fatalf("comparison = %#v, want observed variance .0048125", comparison)
	}
	if comparison.DegreesOfFreedom == nil || math.Abs(*comparison.DegreesOfFreedom-3.469645720438665) > 1e-12 || comparison.RawTwoSidedPValue == nil || comparison.HolmAdjustedPValue == nil {
		t.Fatalf("Welch/Holm df=%v raw=%v holm=%v", dereference(comparison.DegreesOfFreedom), dereference(comparison.RawTwoSidedPValue), dereference(comparison.HolmAdjustedPValue))
	}
}

func TestStudyReportDisclosesTerminalVerifierTestTimeouts(t *testing.T) {
	fixture := newStudyReportFixture(t, 1, "Bare")
	fixture.score(t, 0, "first-task", true, 0)
	fixture.score(t, 0, "second-task", true, .5)
	path := armResultPath(fixture.preparation.arms[0].StateDir, "first-task", 1)
	timedOut := mustReadStudyJSON[AttemptResult](t, path)
	timedOut.VerifierOutcome = verifierOutcomeTestTimeout
	mustWriteJSON(t, path, timedOut)
	report, _, _ := fixture.build(t)
	if report.Experiments[0].VerifierTestTimeoutRuns != 1 || report.Experiments[0].Tasks[0].VerifierTestTimeouts != 1 {
		t.Fatalf("timeout disclosure counts = %#v", report.Experiments[0])
	}
	if !slices.Contains(report.Limitations, "1 completed run(s) exhausted the candidate test-execution timeout and were recorded explicitly as zero-score verifier outcomes.") {
		t.Fatalf("timeout limitation missing: %#v", report.Limitations)
	}
}

func TestStudyReportGatesNoncompliantComparisonsAndKeepsEligibleHolmFamily(t *testing.T) {
	fixture := newStudyReportFixture(t, 2, "Noncompliant", "Conformant", "Unconstrained")
	arms := fixture.preparation.arms
	arms[0].Mode, arms[1].Mode = ArmTreatment, ArmTreatment
	arms[0].Bundle = &TreatmentBundle{Manifest: TreatmentManifest{
		Mode: TreatmentInstructionsAndSkills, RequiredRoles: []string{requiredRoleImplementer},
	}}
	arms[1].Bundle = &TreatmentBundle{Manifest: TreatmentManifest{Mode: TreatmentInstructionsAndSkills}}
	for arm := range arms {
		fixture.score(t, arm, "first-task", arm != 0, .2, .4)
		fixture.score(t, arm, "second-task", arm != 0, .6, .8)
	}
	report, _, _ := fixture.build(t)
	if len(report.Experiments) != 3 || report.Experiments[0].Score == nil || report.Experiments[1].Score == nil || report.Experiments[2].Score == nil {
		t.Fatalf("expected retained experiment scores: %#v", report.Experiments)
	}
	if report.Experiments[0].WorkflowNoncomplianceRuns != 4 || report.Experiments[0].DispatchConformantRuns != 0 {
		t.Fatalf("noncompliant counts = %#v", report.Experiments[0])
	}
	if !slices.Contains(report.Experiments[0].ComparabilityWarnings, "Workflow-noncompliant completed runs are retained as scored evidence; statistical comparisons involving this experiment are unavailable.") {
		t.Fatalf("missing noncompliance warning: %#v", report.Experiments[0].ComparabilityWarnings)
	}
	if report.Experiments[1].WorkflowNoncomplianceRuns != 0 || report.Experiments[2].WorkflowNoncomplianceRuns != 0 {
		t.Fatalf("eligible experiments were marked noncompliant: %#v", report.Experiments)
	}
	if len(report.Comparisons) != 3 || report.HolmFamily.Size != 1 || len(report.HolmFamily.Members) != 1 || report.HolmFamily.Members[0] != "Conformant vs Unconstrained" {
		t.Fatalf("holm family = %#v comparisons = %#v", report.HolmFamily, report.Comparisons)
	}
	for _, comparison := range report.Comparisons {
		switch {
		case comparison.Left == "Conformant" && comparison.Right == "Unconstrained":
			if !comparison.Available || comparison.RawTwoSidedPValue == nil || comparison.HolmAdjustedPValue == nil || *comparison.HolmAdjustedPValue != *comparison.RawTwoSidedPValue {
				t.Fatalf("eligible comparison = %#v", comparison)
			}
		case comparison.Left == "Noncompliant" || comparison.Right == "Noncompliant":
			if comparison.Available || comparison.Difference != nil || comparison.HolmAdjustedPValue != nil || !strings.Contains(comparison.UnavailableReason, "workflow-noncompliant") {
				t.Fatalf("noncompliant comparison = %#v", comparison)
			}
		default:
			t.Fatalf("unexpected comparison = %#v", comparison)
		}
	}
}

func dereference(value *float64) float64 {
	if value == nil {
		return math.NaN()
	}
	return *value
}

func TestStudyReportPreservesPartialAndOneExperimentWithoutInference(t *testing.T) {
	fixture := newStudyReportFixture(t, 1, "Only")
	fixture.score(t, 0, "first-task", true, .2)
	report, jsonPath, htmlPath := fixture.build(t)
	if report.Experiments[0].Score != nil || report.Experiments[0].Tasks[1].RepetitionsCompleted != 0 || len(report.Comparisons) != 0 || !slices.Contains(report.Limitations, "This study declares one experiment, so there are no pairwise comparisons.") {
		t.Fatalf("partial report = %#v", report)
	}
	if _, err := os.Stat(jsonPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(htmlPath); err != nil {
		t.Fatal(err)
	}
}

func TestStudyProviderWarningsRequireEvidenceOnBothExperiments(t *testing.T) {
	fixture := newStudyReportFixture(t, 1, "Observed", "Missing")
	fixture.score(t, 0, "first-task", true, .2)
	fixture.score(t, 0, "second-task", true, .2)
	report, _, _ := fixture.build(t)
	if len(report.Experiments[0].ProviderClients) == 0 || len(report.Experiments[1].ProviderClients) != 0 || len(report.Experiments[0].ComparabilityWarnings) != 0 || len(report.Experiments[1].ComparabilityWarnings) != 0 {
		t.Fatalf("warnings without two-sided evidence = %#v", report.Experiments)
	}
}

func TestHolmAdjustmentUsesRemainingFamilyMultiplierAndCumulativeMaximum(t *testing.T) {
	p := func(value float64) *float64 { return &value }
	comparisons := []StudyComparisonReport{
		{Available: true, RawTwoSidedPValue: p(.01)},
		{Available: true, RawTwoSidedPValue: p(.04)},
		{Available: true, RawTwoSidedPValue: p(.03)},
		{Available: false},
	}
	applyHolm(comparisons)
	for index, want := range []float64{.03, .06, .06} {
		if comparisons[index].HolmAdjustedPValue == nil || math.Abs(*comparisons[index].HolmAdjustedPValue-want) > 1e-12 {
			t.Fatalf("comparison %d Holm = %v, want %v", index, dereference(comparisons[index].HolmAdjustedPValue), want)
		}
	}
}

func TestStudyEvidenceRejectsWrongEnvironmentAndCorruption(t *testing.T) {
	root := t.TempDir()
	model, effort := mustParseModel(t, "luna:low")
	arm := matrixArmFixture(root, "evidence", ArmBaseline, model, effort, []benchmarkPlanTask{{ID: "first-task", RepetitionsPerArm: 1}})
	rewriteStudyAttempt(t, arm, "first-task", 1, "checksum", .2, 1)
	path := armResultPath(arm.StateDir, "first-task", 1)
	if _, err := readStudyResult(path, "first-task", 1, "checksum", "wrong-environment", arm); err == nil || !strings.Contains(err.Error(), "environment") {
		t.Fatalf("wrong environment error = %v", err)
	}
	mustWriteFile(t, path, []byte("not json"), 0o600)
	if _, err := readStudyResult(path, "first-task", 1, "checksum", "env-1", arm); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("corrupt evidence error = %v", err)
	}
}

func TestStudyProgressTreatsExistingBrokenReceiptAsActionableNotMissing(t *testing.T) {
	root := t.TempDir()
	model, effort := mustParseModel(t, "luna:low")
	arm := matrixArmFixture(root, "strict", ArmBaseline, model, effort, []benchmarkPlanTask{{ID: "first-task", RepetitionsPerArm: 1}})
	arm.IgnoreProviderClientInManifest = true
	rewriteStudyAttempt(t, arm, "first-task", 1, "checksum", .2, 1)
	mustRemove(t, filepath.Join(filepath.Dir(armResultPath(arm.StateDir, "first-task", 1)), "artifacts", strings.Repeat("e", 32), "execution-receipt.json"))
	if _, _, err := inspectStudyCell(arm, "first-task", 1, "checksum", "env-1"); err == nil {
		t.Fatal("inspector accepted a result without its receipt")
	}
	_, err := studyProgressChecked(matrixPreparation{selectionID: "selection", tasks: []benchmarkPlanTask{{ID: "first-task", RepetitionsPerArm: 1}}, checksums: map[string]string{"first-task": "checksum"}, environments: map[string]string{"first-task": "env-1"}, arms: []matrixArm{arm}})
	if err == nil || !strings.Contains(err.Error(), "receipt") {
		t.Fatalf("broken receipt was treated as missing: %v", err)
	}
}

func TestStudyReuseSurvivesCompositionAndDisplayNameChanges(t *testing.T) {
	repository := t.TempDir()
	model, effort := mustParseModel(t, "luna:low")
	selectionID := strings.Repeat("s", 64)
	armID := strings.Repeat("a", 64)
	tasks := []benchmarkPlanTask{{ID: "first-task", RepetitionsPerArm: 1}}
	checksums := map[string]string{"first-task": "checksum"}
	environments := map[string]string{"first-task": "env-1"}
	loaded := loadedBenchmarkPlan{Model: model, Effort: effort}
	loaded.Plan.Tasks = tasks
	source := matrixArm{ID: armID, Label: "Old display", Mode: ArmBaseline, StateDir: deepSWEStatePath(repository, "studies", "old-study", "arms", armID), Loaded: loaded, AgentTimeoutMultiplier: skillsAgentTimeoutFactor, IgnoreProviderClientInManifest: true}
	if err := ensureStudyArmManifest(selectionID, tasks, checksums, &source); err != nil {
		t.Fatal(err)
	}
	manifest := mustReadStudyJSON[studyArmManifest](t, filepath.Join(source.StateDir, "manifest.json"))
	if manifest.SchemaVersion != studyArmManifestSchema || manifest.SchemaVersion == matrixManifestSchema {
		t.Fatalf("study arm manifest schema = %q", manifest.SchemaVersion)
	}
	rewriteStudyAttempt(t, source, "first-task", 1, checksums["first-task"], .5, 1)
	destination := source
	destination.Label = "Renamed display"
	destination.StateDir = deepSWEStatePath(repository, "studies", "new-composition", "arms", armID)
	if err := ensureStudyArmManifest(selectionID, tasks, checksums, &destination); err != nil {
		t.Fatal(err)
	}
	if err := reuseMatchingEvidence(repository, BenchmarkSourceDeepSWE, selectionID, tasks, checksums, environments, &destination); err != nil {
		t.Fatal(err)
	}
	state, _, err := inspectStudyCell(destination, "first-task", 1, checksums["first-task"], environments["first-task"])
	if err != nil || state != studyCellValid {
		t.Fatalf("reused cell = %v, %v", state, err)
	}
}

func TestHistoricalTreatmentMultiplierUsesPinnedExecutedContract(t *testing.T) {
	root := t.TempDir()
	selectionID := strings.Repeat("s", 64)
	sourceDir := deepSWEStatePath(root, "matrices", selectionID, "arms", "old")
	pinDir := deepSWEStatePath(root, "matrices", selectionID, "treatment-pins", "pin")
	const treatmentHash = "treatment-hash"
	mustWriteJSON(t, filepath.Join(pinDir, "pin.json"), historicalMatrixTreatmentPin{ManifestHash: treatmentHash, Manifest: TreatmentManifest{AgentTimeoutMultiplier: skillsAgentTimeoutFactor}})
	if got := historicalTreatmentMultiplier(sourceDir, treatmentHash); got != skillsAgentTimeoutFactor {
		t.Fatalf("historical multiplier = %v", got)
	}
}

func TestLegacyMatrixArmManifestIsReadOnlyRecoveryInput(t *testing.T) {
	root := t.TempDir()
	legacy := studyArmManifest{
		SchemaVersion: matrixManifestSchema, SelectionID: "selection", Mode: ArmBaseline,
		Model: "luna", Reasoning: "low", AgentTimeoutMultiplier: skillsAgentTimeoutFactor,
		TaskChecksums: map[string]string{"first-task": "checksum"}, Repetitions: map[string]int{"first-task": 1},
	}
	mustWriteJSON(t, filepath.Join(root, "manifest.json"), legacy)
	if match, err := reusableArmManifest(root, legacy, false); err != nil || !match {
		t.Fatalf("legacy manifest recovery = %t, %v", match, err)
	}
	study := legacy
	study.SchemaVersion = studyArmManifestSchema
	if match, err := reusableArmManifest(root, study, false); err != nil || match {
		t.Fatalf("legacy matrix as study manifest = %t, %v", match, err)
	}
}

func TestBareCustomAdapterIdentityAndHistoricalManifestBoundary(t *testing.T) {
	grok, effort := mustParseModel(t, modelGrok45+":minimal")
	wantAdapter, err := embeddedPierAdapterSHA256()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := executionAdapterSHA256(nil); err != nil || got != wantAdapter {
		t.Fatalf("bare Grok adapter hash = %q, %v", got, err)
	}

	prepared := preparedStudy{experiments: []preparedStudyExperiment{{model: grok, effort: effort}}}
	matching := immutableStudyManifest{Arms: []studyArmContract{{
		Adapter: wantAdapter, ProviderClientVersion: grok.ProviderClientVersion,
	}}}
	if !studyManifestBundleMatches(matching, &prepared, []*TreatmentBundle{nil}) {
		t.Fatal("matching bare custom adapter was rejected")
	}
	matching.Arms[0].ProviderClientVersion = "old-client"
	if studyManifestBundleMatches(matching, &prepared, []*TreatmentBundle{nil}) {
		t.Fatal("study accepted a different pinned provider client version")
	}
	matching.Arms[0].ProviderClientVersion = grok.ProviderClientVersion
	matching.Arms[0].Adapter = ""
	if studyManifestBundleMatches(matching, &prepared, []*TreatmentBundle{nil}) {
		t.Fatal("adapter-less historical manifest matched a bare custom arm")
	}
	if bundle := historicalTreatmentBundle(studyArmContract{Adapter: wantAdapter}); bundle != nil {
		t.Fatalf("bare custom adapter was reconstructed as treatment: %#v", bundle)
	}
}

func rewriteStudyAttempt(t *testing.T, arm matrixArm, task string, attempt int, checksum string, score, cost float64) {
	t.Helper()
	rewriteStudyAttemptConformance(t, arm, task, attempt, checksum, score, cost, true)
}

func rewriteStudyAttemptConformance(t *testing.T, arm matrixArm, task string, attempt int, checksum string, score, cost float64, dispatchConformant bool) {
	t.Helper()
	duration := 1.0
	now := time.Now().UTC()
	environment := "env-1"
	if task == "second-task" {
		environment = "env-2"
	}
	result := AttemptResult{SchemaVersion: StorageSchemaVersion, EventID: strings.Repeat("e", 32), Attempt: attempt, Task: task, Status: statusSuccess, F2PPassed: int(math.Round(score * 10)), F2PTotal: 10, F2PScore: score, CostUSD: &cost, CostKind: costKindProviderReported, DurationSeconds: &duration, TaskChecksum: checksum, EnvironmentIdentity: environment, StartedAt: now, FinishedAt: now, Provider: arm.Loaded.Model.Adapter, PublishedModel: arm.Loaded.Model.PublishedIdentifier, RuntimeModel: arm.Loaded.Model.RuntimeIdentifier, ReasoningEffort: arm.Loaded.Effort, ProviderClientVersion: arm.Loaded.Model.ProviderClientVersion, DispatchConformant: dispatchConformant, InvocationCount: 1}
	mustWriteJSON(t, armResultPath(arm.StateDir, task, attempt), result)
	receipt := pierExecutionReceipt{SchemaVersion: pierExecutionReceiptSchema, EventID: result.EventID, Attempt: attempt, Task: task, TaskChecksum: checksum, EnvironmentIdentity: environment, Arm: arm.Mode, RuntimeModel: arm.Loaded.Model.RuntimeIdentifier, ReasoningEffort: arm.Loaded.Effort, CompletedAt: now, Succeeded: true, CleanupSucceeded: true, TreatmentHash: bundleManifestHash(arm.Bundle)}
	mustWriteJSON(t, filepath.Join(filepath.Dir(armResultPath(arm.StateDir, task, attempt)), "artifacts", result.EventID, "execution-receipt.json"), receipt)
}

func TestStudyValidatesExplicitInputsAndIdentity(t *testing.T) {
	root := t.TempDir()
	selection := matrixSelectionFixture()
	selectionPath := filepath.Join(root, "selection.json")
	data := mustMarshalJSON(t, selection)
	mustWriteFile(t, selectionPath, data, 0o600)
	mustWriteFile(t, filepath.Join(root, "config.toml"), []byte("[agents.codex]\nenabled = true\n"), 0o600)
	for _, directory := range []string{"instructions", "skills"} {
		mustWriteFile(t, filepath.Join(root, directory, "input.md"), []byte("input\n"), 0o600)
	}
	mustWriteFile(t, filepath.Join(root, "entry.md"), []byte("Use skill for {{task}} exactly."), 0o600)
	study := "selection = \"selection.json\"\n\n[[experiments]]\nname = \"Bare\"\nmodel = \"luna\"\nreasoning = \"low\"\n\n[[experiments]]\nname = \"Skills\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\ninstructions = \"instructions\"\nskills = \"skills\"\nentry_prompt = \"entry.md\"\nrequired_dispatch_roles = []\n"
	studyPath := filepath.Join(root, "study.toml")
	mustWriteFile(t, studyPath, []byte(study), 0o600)
	firstPrepared, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: studyPath})
	if err != nil {
		t.Fatal(err)
	}
	secondPrepared, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: studyPath, TaskConcurrency: 4})
	if err != nil {
		t.Fatal(err)
	}
	if firstPrepared.studyID != "" || secondPrepared.studyID != "" || len(firstPrepared.experiments) != 2 {
		t.Fatalf("prepared study = %#v", firstPrepared)
	}
	membership := []struct{ Name, Arm string }{{Name: "Bare", Arm: strings.Repeat("a", 64)}, {Name: "Skills", Arm: strings.Repeat("b", 64)}}
	checksums := map[string]string{"first-task": "first", "second-task": "second"}
	environments := map[string]string{"first-task": "environment-one", "second-task": "environment-two"}
	first, err := identifyStudy(firstPrepared.selectionID, membership, checksums, environments)
	if err != nil {
		t.Fatal(err)
	}
	second, err := identifyStudy(secondPrepared.selectionID, membership, checksums, environments)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("production v3 study identity changed without an input change: %q != %q", first, second)
	}
	tasks := []benchmarkPlanTask{{ID: "first-task", RepetitionsPerArm: 1}, {ID: "second-task", RepetitionsPerArm: 1}}
	bundles := []*TreatmentBundle{nil, {
		ManifestHash:      strings.Repeat("c", 64),
		AdapterSHA256:     strings.Repeat("d", 64),
		LinuxBinarySHA256: strings.Repeat("e", 64),
	}}
	firstBinding, err := bindStudyPreparation(root, &firstPrepared, tasks, checksums, environments, bundles, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	secondBinding, err := bindStudyPreparation(root, &secondPrepared, tasks, checksums, environments, bundles, nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	if firstPrepared.studyID != secondPrepared.studyID || firstBinding.stateDir != secondBinding.stateDir {
		t.Fatalf("task concurrency changed bound study identity: %q != %q", firstPrepared.studyID, secondPrepared.studyID)
	}
	for index := range firstBinding.arms {
		if firstBinding.arms[index].ID != secondBinding.arms[index].ID {
			t.Fatalf("task concurrency changed arm %d identity: %q != %q", index, firstBinding.arms[index].ID, secondBinding.arms[index].ID)
		}
	}
	environments["first-task"] = "environment-two"
	changed, err := identifyStudy(firstPrepared.selectionID, membership, checksums, environments)
	if err != nil {
		t.Fatal(err)
	}
	if changed == first {
		t.Fatal("production v3 study identity ignored its certified environments")
	}
	unconstrained := firstPrepared.experiments[1]
	legacyIdentity, err := hashCanonical(struct {
		Schema    string            `json:"schema"`
		Model     string            `json:"model"`
		Reasoning string            `json:"reasoning"`
		Resources map[string]any    `json:"resources"`
		Inputs    map[string]string `json:"inputs"`
	}{
		Schema: "deepswe-benchmark-experiment-v1", Model: unconstrained.model.PublishedIdentifier, Reasoning: unconstrained.effort,
		Resources: map[string]any{studyResourceSchemaKey: studyResourceSchema, studyResourceTimeoutKey: skillsAgentTimeoutFactor},
		Inputs:    unconstrained.inputHashes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if unconstrained.identity != legacyIdentity {
		t.Fatal("explicit empty required_dispatch_roles changed unconstrained experiment identity")
	}
}

func TestStudyRequiredDispatchRolesParticipateInIdentity(t *testing.T) {
	writeSkillsStudy := func(t *testing.T, root, roles string) string {
		t.Helper()
		selection := mustMarshalJSON(t, matrixSelectionFixture())
		writeStudyInputFixture(t, root, "selection.json", string(selection))
		writeStudySkillsInputs(t, root)
		body := "selection = \"selection.json\"\n[[experiments]]\nname = \"Skills\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nskills = \"skills\"\nentry_prompt = \"prompt.md\"\nrequired_dispatch_roles = " + roles + "\n"
		path := filepath.Join(root, "study.toml")
		mustWriteFile(t, path, []byte(body), 0o600)
		return path
	}
	emptyRoot := t.TempDir()
	emptyPrepared, err := prepareStudy(StudyOptions{RepoRoot: emptyRoot, StudyPath: writeSkillsStudy(t, emptyRoot, "[]")})
	if err != nil {
		t.Fatal(err)
	}
	defer emptyPrepared.cleanupInputs()
	reorderedRoot := t.TempDir()
	reorderedPrepared, err := prepareStudy(StudyOptions{RepoRoot: reorderedRoot, StudyPath: writeSkillsStudy(t, reorderedRoot, "[\"implementer\", \"plan-reviewer\"]")})
	if err != nil {
		t.Fatal(err)
	}
	defer reorderedPrepared.cleanupInputs()
	canonicalRoot := t.TempDir()
	canonicalPrepared, err := prepareStudy(StudyOptions{RepoRoot: canonicalRoot, StudyPath: writeSkillsStudy(t, canonicalRoot, "[\"plan-reviewer\", \"implementer\"]")})
	if err != nil {
		t.Fatal(err)
	}
	defer canonicalPrepared.cleanupInputs()
	if reorderedPrepared.experiments[0].identity != canonicalPrepared.experiments[0].identity {
		t.Fatal("required_dispatch_roles order changed experiment identity")
	}
	if emptyPrepared.experiments[0].identity == canonicalPrepared.experiments[0].identity {
		t.Fatal("nonempty required_dispatch_roles did not change experiment identity")
	}
	if got := canonicalPrepared.experiments[0].RequiredDispatchRoles; len(got) != 2 || got[0] != requiredRoleImplementer || got[1] != requiredRolePlanReviewer {
		t.Fatalf("canonical roles = %#v", got)
	}
}

func TestStudySnapshotsDeclaredInputsBeforeStagingTreatment(t *testing.T) {
	root := t.TempDir()
	selection := mustMarshalJSON(t, matrixSelectionFixture())
	writeStudyInputFixture(t, root, "selection.json", string(selection))
	configPath := writeStudyTreatmentConfig(t, root)
	originalConfig := mustReadFile(t, configPath)
	studyPath := filepath.Join(root, "study.toml")
	writeStudyInputFixture(t, root, "study.toml", "selection = \"selection.json\"\n[[experiments]]\nname = \"Treatment\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\n")
	prepared, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: studyPath})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.cleanupInputs()
	mustWriteFile(t, configPath, []byte("[agents.codex]\nenabled = false\n"), 0o600)
	experiment := prepared.experiments[0]
	if hashes, err := validateExperimentInputs(experiment.inputs); err != nil || hashes["config"] != experiment.inputHashes["config"] {
		t.Fatalf("immutable report inputs changed after source mutation: %#v, %v", hashes, err)
	}
	bundle, err := buildStudyTreatmentBundle(root, experiment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bundle.Root) })
	stagedConfig := mustReadFile(t, filepath.Join(bundle.Root, ".agent-layer", "config.toml"))
	if string(stagedConfig) != string(originalConfig) {
		t.Fatalf("treatment staging used mutated declared input\nwant: %s\ngot:  %s", originalConfig, stagedConfig)
	}
}

func TestStudyRejectsInvalidSkillPromptBeforeCalls(t *testing.T) {
	root := t.TempDir()
	selection := matrixSelectionFixture()
	selection.SchemaVersion = 1
	data := mustMarshalJSON(t, selection)
	mustWriteFile(t, filepath.Join(root, "selection.json"), data, 0o600)
	mustWriteFile(t, filepath.Join(root, "config.toml"), []byte("config\n"), 0o600)
	mustWriteFile(t, filepath.Join(root, "skills", "skill.md"), []byte("skill\n"), 0o600)
	mustWriteFile(t, filepath.Join(root, "prompt.md"), []byte("no placeholder"), 0o600)
	study := "selection = \"selection.json\"\n[[experiments]]\nname = \"Skills\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nskills = \"skills\"\nentry_prompt = \"prompt.md\"\nrequired_dispatch_roles = []\n"
	path := filepath.Join(root, "study.toml")
	mustWriteFile(t, path, []byte(study), 0o600)
	_, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: path, DryRun: true})
	if err == nil || !strings.Contains(err.Error(), "exactly one literal") {
		t.Fatalf("error = %v", err)
	}
}

func TestStudyRejectsInvalidDeclaredSchemaAndInputs(t *testing.T) {
	validSelection := func(t *testing.T, root string) {
		t.Helper()
		data := mustMarshalJSON(t, matrixSelectionFixture())
		mustWriteFile(t, filepath.Join(root, "selection.json"), data, 0o600)
	}
	write := func(t *testing.T, root, body string) string {
		t.Helper()
		path := filepath.Join(root, "study.toml")
		mustWriteFile(t, path, []byte(body), 0o600)
		return path
	}
	bare := "selection = \"selection.json\"\n[[experiments]]\nname = \"Bare\"\nmodel = \"luna\"\nreasoning = \"low\"\n"
	for _, test := range []struct {
		name  string
		body  string
		setup func(*testing.T, string)
		want  string
	}{
		{"missing selection", "[[experiments]]\nname = \"Bare\"\nmodel = \"luna\"\nreasoning = \"low\"\n", nil, "requires selection"},
		{"zero experiments", "selection = \"selection.json\"\n", nil, "requires selection"},
		{"duplicate names", bare + "[[experiments]]\nname = \"Bare\"\nmodel = \"luna\"\nreasoning = \"low\"\n", nil, "names must be unique"},
		{"duplicate identity", bare + "[[experiments]]\nname = \"Same inputs\"\nmodel = \"luna\"\nreasoning = \"low\"\n", nil, "duplicate content-addressed"},
		{"layer requires config", bare + "[[experiments]]\nname = \"Layer\"\nmodel = \"luna\"\nreasoning = \"low\"\ninstructions = \"instructions\"\n", func(t *testing.T, root string) {
			mustMkdirAll(t, filepath.Join(root, "instructions"))
		}, "require config"},
		{"skills require prompt", bare + "[[experiments]]\nname = \"Skills\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nskills = \"skills\"\nrequired_dispatch_roles = []\n", func(t *testing.T, root string) {
			writeStudyInputFixture(t, root, "config.toml", "config")
			mustMkdirAll(t, filepath.Join(root, "skills"))
		}, "skills require entry_prompt"},
		{"prompt requires skills", bare + "[[experiments]]\nname = \"Prompt\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nentry_prompt = \"prompt.md\"\n", func(t *testing.T, root string) {
			writeStudyInputFixture(t, root, "config.toml", "config")
			writeStudyInputFixture(t, root, "prompt.md", "{{task}}")
		}, "only valid with skills"},
		{"multiple placeholders", bare + "[[experiments]]\nname = \"Skills\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nskills = \"skills\"\nentry_prompt = \"prompt.md\"\nrequired_dispatch_roles = []\n", func(t *testing.T, root string) {
			writeStudyInputFixture(t, root, "config.toml", "config")
			writeStudyInputFixture(t, filepath.Join(root, "skills"), "skill.md", "skill")
			writeStudyInputFixture(t, root, "prompt.md", "{{task}} {{task}}")
		}, "exactly one literal"},
		{"absolute path", "selection = \"/tmp/selection.json\"\n[[experiments]]\nname = \"Bare\"\nmodel = \"luna\"\nreasoning = \"low\"\n", nil, "paths must be relative"},
		{"escaping path", "selection = \"../selection.json\"\n[[experiments]]\nname = \"Bare\"\nmodel = \"luna\"\nreasoning = \"low\"\n", nil, "path escapes"},
		{"missing regular input", bare + "[[experiments]]\nname = \"Config\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"missing.toml\"\n", nil, "config:"},
		{"empty input", bare + "[[experiments]]\nname = \"Config\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\n", func(t *testing.T, root string) { writeStudyInputFixture(t, root, "config.toml", "") }, "non-empty regular"},
		{"directory input", bare + "[[experiments]]\nname = \"Config\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\n", func(t *testing.T, root string) {
			mustMkdirAll(t, filepath.Join(root, "config.toml"))
		}, "non-empty regular"},
		{"noncanonical model", "selection = \"selection.json\"\n[[experiments]]\nname = \"Bare\"\nmodel = \"Luna\"\nreasoning = \"low\"\n", nil, "invalid explicit model"},
		{"skills require dispatch roles", bare + "[[experiments]]\nname = \"Skills\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nskills = \"skills\"\nentry_prompt = \"prompt.md\"\n", writeStudySkillsInputs, "skills require required_dispatch_roles"},
		{"dispatch roles require skills", bare + "[[experiments]]\nname = \"Bare roles\"\nmodel = \"luna\"\nreasoning = \"low\"\nrequired_dispatch_roles = []\n", nil, "required_dispatch_roles is only valid with skills"},
		{"dispatch roles on config-only", bare + "[[experiments]]\nname = \"Config\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nrequired_dispatch_roles = [\"implementer\"]\n", func(t *testing.T, root string) {
			writeStudyInputFixture(t, root, "config.toml", "config")
		}, "required_dispatch_roles is only valid with skills"},
		{"unknown dispatch role", bare + "[[experiments]]\nname = \"Skills\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nskills = \"skills\"\nentry_prompt = \"prompt.md\"\nrequired_dispatch_roles = [\"reviewer\"]\n", writeStudySkillsInputs, "unsupported required_dispatch_roles"},
		{"blank dispatch role", bare + "[[experiments]]\nname = \"Skills\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nskills = \"skills\"\nentry_prompt = \"prompt.md\"\nrequired_dispatch_roles = [\" \"]\n", writeStudySkillsInputs, "blank values"},
		{"duplicate dispatch role", bare + "[[experiments]]\nname = \"Skills\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\nskills = \"skills\"\nentry_prompt = \"prompt.md\"\nrequired_dispatch_roles = [\"implementer\", \"implementer\"]\n", writeStudySkillsInputs, "duplicate values"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			validSelection(t, root)
			if test.setup != nil {
				test.setup(t, root)
			}
			_, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: write(t, root, test.body)})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestStudyRejectsSymlinkDeclaredInputs(t *testing.T) {
	root := t.TempDir()
	selection := mustMarshalJSON(t, matrixSelectionFixture())
	writeStudyInputFixture(t, root, "selection.json", string(selection))
	writeStudyInputFixture(t, root, "config-target.toml", "config")
	if err := os.Symlink("config-target.toml", filepath.Join(root, "config.toml")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	path := filepath.Join(root, "study.toml")
	body := "selection = \"selection.json\"\n[[experiments]]\nname = \"Config\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\n"
	mustWriteFile(t, path, []byte(body), 0o600)
	_, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: path})
	if err == nil || !strings.Contains(err.Error(), "non-empty regular") {
		t.Fatalf("symlink input error = %v", err)
	}
}

func writeStudyInputFixture(t *testing.T, root, name, contents string) {
	t.Helper()
	mustWriteFile(t, filepath.Join(root, name), []byte(contents), 0o600)
}

func writeStudySkillsInputs(t *testing.T, root string) {
	t.Helper()
	writeStudyInputFixture(t, root, "config.toml", "config")
	writeStudyInputFixture(t, filepath.Join(root, "skills"), "skill.md", "skill")
	writeStudyInputFixture(t, root, "prompt.md", "{{task}}")
}

package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/skillimport"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestReadinessDiskPreflightRefusesImpossiblePlanBeforePulls(t *testing.T) {
	original := readinessDiskCapacity
	readinessDiskCapacity = func(context.Context) (int64, error) { return 2 << 30, nil }
	t.Cleanup(func() { readinessDiskCapacity = original })
	tasks := make([]benchmarkPlanTask, 113)
	if err := preflightReadinessDisk(context.Background(), tasks, true); err == nil ||
		!strings.Contains(err.Error(), "113 benchmark task image") ||
		!strings.Contains(err.Error(), "452.0 GiB") || !strings.Contains(err.Error(), "2.0 GiB available") {
		t.Fatalf("capacity error = %v", err)
	}
	if err := preflightReadinessDisk(context.Background(), tasks, false); err == nil || !strings.Contains(err.Error(), "need about 4.0 GiB") {
		t.Fatalf("bounded capacity error = %v", err)
	}
	readinessDiskCapacity = func(context.Context) (int64, error) { return 5 << 30, nil }
	if err := preflightReadinessDisk(context.Background(), tasks, false); err != nil {
		t.Fatalf("bounded plan rejected: %v", err)
	}
}

func TestTaskContainerEmulationWarningOnlyForNonAMD64Hosts(t *testing.T) {
	if got := taskContainerEmulationWarning("amd64"); got != "" {
		t.Fatalf("native amd64 warning = %q", got)
	}
	got := taskContainerEmulationWarning("arm64")
	if !strings.Contains(got, "linux/amd64") || !strings.Contains(got, "Host architecture arm64 requires emulation") || !strings.Contains(got, "30+ minutes") {
		t.Fatalf("arm64 emulation warning = %q", got)
	}
}

func TestStudyDiskPreflightAccountsForDisabledReclamation(t *testing.T) {
	original := readinessDiskCapacity
	readinessDiskCapacity = func(context.Context) (int64, error) { return 5 << 30, nil }
	t.Cleanup(func() { readinessDiskCapacity = original })
	tasks := make([]benchmarkPlanTask, 3)
	if err := preflightStudyDisk(context.Background(), tasks, true, 1); err != nil {
		t.Fatalf("bounded serial plan rejected: %v", err)
	}
	if err := preflightStudyDisk(context.Background(), tasks, true, 2); err == nil || !strings.Contains(err.Error(), "need about 8.0 GiB") {
		t.Fatalf("bounded parallel dry-run capacity error = %v", err)
	}
	if err := preflightStudyDisk(context.Background(), tasks[:2], false, 2); err == nil || !strings.Contains(err.Error(), "need about 8.0 GiB") {
		t.Fatalf("retained parallel plan capacity error = %v", err)
	}
}

func TestSerialTaskReclaimingExecutorRetainsImageAcrossTaskCells(t *testing.T) {
	originalCleanup := reclaimStudyTaskImages
	t.Cleanup(func() { reclaimStudyTaskImages = originalCleanup })
	var events []string
	reclaimStudyTaskImages = func(_ context.Context, readiness loadedTaskReadiness) error {
		events = append(events, "reclaim:"+readiness.pinnedImage)
		return nil
	}
	delegate := taskExecutorFunc(func(_ context.Context, request ExecutionRequest) (AttemptResult, error) {
		events = append(events, "execute:"+request.Task)
		return AttemptResult{}, nil
	})
	executor := &serialTaskReclaimingExecutor{
		delegate: delegate,
		readiness: map[string]loadedTaskReadiness{
			"first":  {pinnedImage: "first-image"},
			"second": {pinnedImage: "second-image"},
		},
	}
	for _, task := range []string{"first", "first", "second", "second"} {
		if _, err := executor.Execute(context.Background(), ExecutionRequest{Task: task}); err != nil {
			t.Fatal(err)
		}
	}
	if err := executor.close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(events, ","), "execute:first,execute:first,reclaim:first-image,execute:second,execute:second,reclaim:second-image"; got != want {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

func TestSerialTaskReclaimingExecutorStopsBeforeNextTaskOnCleanupFailure(t *testing.T) {
	originalCleanup := reclaimStudyTaskImages
	t.Cleanup(func() { reclaimStudyTaskImages = originalCleanup })
	cleanupFailure := errors.New("cleanup failed")
	var executed []string
	cleanupCalls := 0
	reclaimStudyTaskImages = func(context.Context, loadedTaskReadiness) error {
		cleanupCalls++
		if cleanupCalls == 1 {
			return cleanupFailure
		}
		return nil
	}
	executor := &serialTaskReclaimingExecutor{
		delegate: taskExecutorFunc(func(_ context.Context, request ExecutionRequest) (AttemptResult, error) {
			executed = append(executed, request.Task)
			return AttemptResult{}, nil
		}),
		readiness: map[string]loadedTaskReadiness{"first": {pinnedImage: "first-image"}},
	}
	if _, err := executor.Execute(context.Background(), ExecutionRequest{Task: "first"}); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.Execute(context.Background(), ExecutionRequest{Task: "second"}); !errors.Is(err, cleanupFailure) {
		t.Fatalf("transition error = %v", err)
	}
	if got := strings.Join(executed, ","); got != "first" {
		t.Fatalf("executed tasks = %q", got)
	}
	if err := executor.close(context.Background()); err != nil {
		t.Fatalf("retry failed cleanup at close: %v", err)
	}
	if cleanupCalls != 2 {
		t.Fatalf("cleanup calls = %d, want transition attempt plus close retry", cleanupCalls)
	}
}

type taskExecutorFunc func(context.Context, ExecutionRequest) (AttemptResult, error)

func (execute taskExecutorFunc) Execute(ctx context.Context, request ExecutionRequest) (AttemptResult, error) {
	return execute(ctx, request)
}

func TestReadinessDiskPreflightPropagatesCancellationContext(t *testing.T) {
	original := readinessDiskCapacity
	type contextKeyType string
	const contextKey contextKeyType = "readiness caller"
	ctx := context.WithValue(context.Background(), contextKey, "caller")
	readinessDiskCapacity = func(got context.Context) (int64, error) {
		if got.Value(contextKey) != "caller" {
			t.Fatal("disk capacity check lost its caller context")
		}
		return estimatedTaskImageBytes, nil
	}
	t.Cleanup(func() { readinessDiskCapacity = original })
	if err := preflightReadinessDisk(ctx, []benchmarkPlanTask{{ID: "first-task"}}, false); err != nil {
		t.Fatal(err)
	}
}

func TestStudyTreatmentPreflightReclaimsImagesEvenOnFailure(t *testing.T) {
	originalPreflight := preflightTreatmentRuntime
	originalLoad := loadStudyTaskReadiness
	originalCleanup := reclaimStudyTaskImages
	t.Cleanup(func() {
		preflightTreatmentRuntime = originalPreflight
		loadStudyTaskReadiness = originalLoad
		reclaimStudyTaskImages = originalCleanup
	})
	preflightFailure := errors.New("runtime unavailable")
	var preflightCalls, cleanupCalls int
	preflightTreatmentRuntime = func(_ context.Context, request ExecutionRequest) error {
		preflightCalls++
		if request.Arm == "second" {
			return preflightFailure
		}
		return nil
	}
	readiness := loadedTaskReadiness{pinnedImage: "registry.example/task@sha256:" + strings.Repeat("1", 64)}
	loadStudyTaskReadiness = func(string, string, string) (loadedTaskReadiness, error) { return readiness, nil }
	reclaimStudyTaskImages = func(_ context.Context, got loadedTaskReadiness) error {
		cleanupCalls++
		if got.pinnedImage != readiness.pinnedImage {
			t.Fatalf("cleanup readiness = %#v, want %#v", got, readiness)
		}
		return nil
	}
	evidenceDir := t.TempDir()
	runner := &runtimePreflightRunner{reclaimTaskImages: true, checkout: "checkout", required: 2, hostArchitecture: "amd64"}
	err := runner.runTask(context.Background(), "task", []studyRuntimePreflight{
		{experiment: "first", request: ExecutionRequest{EvidenceDir: evidenceDir, Arm: "first"}},
		{experiment: "second", request: ExecutionRequest{EvidenceDir: evidenceDir, Arm: "second"}},
	}, nil, nil)
	if !errors.Is(err, preflightFailure) {
		t.Fatalf("preflight failure = %v", err)
	}
	if preflightCalls != 2 || runner.completed != 1 || cleanupCalls != 1 {
		t.Fatalf("preflights=%d completed=%d cleanup=%d", preflightCalls, runner.completed, cleanupCalls)
	}
	runner.completed = 0
	err = runner.runTask(context.Background(), "task", []studyRuntimePreflight{
		{experiment: "first", request: ExecutionRequest{EvidenceDir: evidenceDir, Arm: "first"}},
		{experiment: "second", request: ExecutionRequest{EvidenceDir: evidenceDir, Arm: "second"}},
	}, nil, nil)
	if !errors.Is(err, preflightFailure) {
		t.Fatalf("retry preflight failure = %v", err)
	}
	if preflightCalls != 3 || runner.completed != 1 || cleanupCalls != 2 {
		t.Fatalf("retry preflights=%d completed=%d cleanup=%d", preflightCalls, runner.completed, cleanupCalls)
	}
}

func TestStudyTreatmentPreflightDoesNotPersistReceiptWhenCleanupFails(t *testing.T) {
	originalPreflight := preflightTreatmentRuntime
	originalLoad := loadStudyTaskReadiness
	originalCleanup := reclaimStudyTaskImages
	t.Cleanup(func() {
		preflightTreatmentRuntime = originalPreflight
		loadStudyTaskReadiness = originalLoad
		reclaimStudyTaskImages = originalCleanup
	})
	cleanupFailure := errors.New("cleanup failed")
	var preflightCalls, cleanupCalls int
	preflightTreatmentRuntime = func(context.Context, ExecutionRequest) error {
		preflightCalls++
		return nil
	}
	loadStudyTaskReadiness = func(string, string, string) (loadedTaskReadiness, error) {
		return loadedTaskReadiness{pinnedImage: "task-image"}, nil
	}
	reclaimStudyTaskImages = func(context.Context, loadedTaskReadiness) error {
		cleanupCalls++
		if cleanupCalls == 1 {
			return cleanupFailure
		}
		return nil
	}
	evidenceDir := t.TempDir()
	request := ExecutionRequest{EvidenceDir: evidenceDir, Arm: "arm", Task: "task"}
	work := []studyRuntimePreflight{{experiment: "arm", request: request}}
	runner := &runtimePreflightRunner{reclaimTaskImages: true, checkout: "checkout", required: 1, hostArchitecture: "amd64"}
	err := runner.runTask(context.Background(), "task", work, nil, nil)
	if !errors.Is(err, cleanupFailure) {
		t.Fatalf("cleanup failure = %v", err)
	}
	if preflightCalls != 1 || cleanupCalls != 1 {
		t.Fatalf("preflights=%d cleanup=%d", preflightCalls, cleanupCalls)
	}
	entries, readErr := os.ReadDir(filepath.Join(evidenceDir, "runtime-preflights"))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("cleanup failure persisted receipts: %#v", entries)
	}
	runner.completed = 0
	if err := runner.runTask(context.Background(), "task", work, nil, nil); err != nil {
		t.Fatal(err)
	}
	if preflightCalls != 2 || cleanupCalls != 2 {
		t.Fatalf("retry preflights=%d cleanup=%d", preflightCalls, cleanupCalls)
	}
	cached, _, _, err := completedRuntimePreflight(request, "amd64")
	if err != nil || !cached {
		t.Fatalf("successful retry receipt = cached %t err %v", cached, err)
	}
}

func TestCompletedRuntimePreflightRejectsMismatchedReceipt(t *testing.T) {
	request := ExecutionRequest{EvidenceDir: t.TempDir(), Arm: "arm"}
	cached, receipt, path, err := completedRuntimePreflight(request, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if cached {
		t.Fatal("missing receipt was treated as complete")
	}
	if receipt.HostOS != runtime.GOOS || receipt.HostArchitecture != "amd64" {
		t.Fatalf("host platform = %s/%s, want %s/amd64", receipt.HostOS, receipt.HostArchitecture, runtime.GOOS)
	}
	if err := writeJSON(path, receipt); err != nil {
		t.Fatal(err)
	}
	cached, _, _, err = completedRuntimePreflight(request, "amd64")
	if err != nil || !cached {
		t.Fatalf("matching receipt reuse = cached %t err %v", cached, err)
	}
	cached, _, _, err = completedRuntimePreflight(request, "arm64")
	if err != nil || cached {
		t.Fatalf("different Docker host architecture reused receipt: cached %t err %v", cached, err)
	}
	mismatch := receipt
	mismatch.HostArchitecture = "other"
	if err := writeJSON(path, mismatch); err != nil {
		t.Fatal(err)
	}
	cached, _, _, err = completedRuntimePreflight(request, "amd64")
	if cached || err == nil || !strings.Contains(err.Error(), "does not match its content-addressed identity") {
		t.Fatalf("mismatched receipt = cached %t err %v", cached, err)
	}
}

func TestStudyTreatmentPreflightReclaimsImageAfterCancellation(t *testing.T) {
	originalPreflight := preflightTreatmentRuntime
	originalLoad := loadStudyTaskReadiness
	originalCleanup := reclaimStudyTaskImages
	t.Cleanup(func() {
		preflightTreatmentRuntime = originalPreflight
		loadStudyTaskReadiness = originalLoad
		reclaimStudyTaskImages = originalCleanup
	})
	ctx, cancel := context.WithCancel(context.Background())
	preflightTreatmentRuntime = func(ctx context.Context, _ ExecutionRequest) error {
		cancel()
		return ctx.Err()
	}
	loadStudyTaskReadiness = func(string, string, string) (loadedTaskReadiness, error) {
		return loadedTaskReadiness{pinnedImage: "task-image"}, nil
	}
	cleaned := false
	reclaimStudyTaskImages = func(ctx context.Context, _ loadedTaskReadiness) error {
		if err := ctx.Err(); err != nil {
			t.Fatalf("cleanup inherited canceled context: %v", err)
		}
		cleaned = true
		return nil
	}
	runner := &runtimePreflightRunner{reclaimTaskImages: true, checkout: "checkout", required: 1, hostArchitecture: "amd64"}
	err := runner.runTask(ctx, "task", []studyRuntimePreflight{{experiment: "arm", request: ExecutionRequest{EvidenceDir: t.TempDir(), Arm: "arm"}}}, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("preflight cancellation = %v", err)
	}
	if !cleaned {
		t.Fatal("task image was not reclaimed after cancellation")
	}
	cleaned = false
	if err := runner.runTask(ctx, "task", []studyRuntimePreflight{{experiment: "arm", request: ExecutionRequest{EvidenceDir: t.TempDir(), Arm: "arm"}}}, nil, nil); !errors.Is(err, context.Canceled) || cleaned {
		t.Fatalf("pre-canceled task ran cleanup: err=%v cleaned=%t", err, cleaned)
	}
}

func TestStudyRuntimePreflightsGroupArmsByTaskAndReclaimOnce(t *testing.T) {
	originalPreflight := preflightTreatmentRuntime
	originalLoad := loadStudyTaskReadiness
	originalCleanup := reclaimStudyTaskImages
	originalArchitecture := dockerHostArchitecture
	t.Cleanup(func() {
		preflightTreatmentRuntime = originalPreflight
		loadStudyTaskReadiness = originalLoad
		reclaimStudyTaskImages = originalCleanup
		dockerHostArchitecture = originalArchitecture
	})
	dockerHostArchitecture = func(context.Context) (string, error) { return "amd64", nil }
	tasks := []benchmarkPlanTask{{ID: "first"}, {ID: "duplicate"}, {ID: "second"}}
	checksums := map[string]string{"first": "first-checksum", "duplicate": "duplicate-checksum", "second": "second-checksum"}
	environments := map[string]string{"first": "shared", "duplicate": "shared", "second": "second"}
	controlBundle, treatmentBundle := fakeStudyTreatmentBundle(), fakeStudyTreatmentBundle()
	controlBundle.ManifestHash, treatmentBundle.ManifestHash = "control", "treatment"
	arms := []matrixArm{
		{Label: "control", Mode: ArmTreatment, StateDir: t.TempDir(), Bundle: controlBundle},
		{Label: "treatment", Mode: ArmTreatment, StateDir: t.TempDir(), Bundle: treatmentBundle},
	}
	work := scheduleStudyRuntimePreflights("repo", tasks, checksums, environments, arms)
	var calls []string
	preflightTreatmentRuntime = func(_ context.Context, request ExecutionRequest) error {
		calls = append(calls, request.Bundle.ManifestHash+":"+request.Task)
		return nil
	}
	var loaded, reclaimed []string
	loadStudyTaskReadiness = func(_, _ string, task string) (loadedTaskReadiness, error) {
		loaded = append(loaded, task)
		return loadedTaskReadiness{pinnedImage: task}, nil
	}
	reclaimStudyTaskImages = func(_ context.Context, readiness loadedTaskReadiness) error {
		reclaimed = append(reclaimed, readiness.pinnedImage)
		return nil
	}
	var progress []StudyProgress
	err := preflightStudyRuntimes(context.Background(), StudyOptions{OnProgress: func(event StudyProgress) {
		progress = append(progress, event)
	}}, tasks, work, 1, true, "checkout")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(calls, ","), "control:first,treatment:first,control:second,treatment:second"; got != want {
		t.Fatalf("runtime preflights = %q, want %q", got, want)
	}
	if got := strings.Join(loaded, ","); got != "first,second" {
		t.Fatalf("readiness loads = %q", got)
	}
	if got := strings.Join(reclaimed, ","); got != "first,second" {
		t.Fatalf("image reclamation = %q", got)
	}
	if len(progress) != 5 {
		t.Fatalf("progress events = %#v", progress)
	}
	for index, want := range []struct {
		task, experiment string
		completed        int
	}{
		{"first", "control", 0}, {"first", "treatment", 1}, {"second", "control", 2}, {"second", "treatment", 3}, {"second", "treatment", 4},
	} {
		got := progress[index]
		if got.Message != "Preflighting benchmark runtime" || got.Task != want.task || got.Experiment != want.experiment || got.Completed != want.completed || got.Required != 4 {
			t.Fatalf("progress[%d] = %#v", index, got)
		}
	}
}

func TestStudyTaskPreparationEmitsItsOwnStage(t *testing.T) {
	root := t.TempDir()
	writeParsedBareStudy(t, root, "luna:low")
	stubStudyInfrastructure(t, root)
	originalAuthentication := validateBenchmarkAuthentication
	originalPrepare := prepareBenchmarkTaskSet
	originalDiskCapacity := readinessDiskCapacity
	t.Cleanup(func() {
		validateBenchmarkAuthentication = originalAuthentication
		prepareBenchmarkTaskSet = originalPrepare
		readinessDiskCapacity = originalDiskCapacity
	})
	validateBenchmarkAuthentication = func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
		return map[string]AuthenticationPreflight{}, nil
	}
	readinessDiskCapacity = func(context.Context) (int64, error) { return 9 << 30, nil }
	var progress []StudyProgress
	prepareBenchmarkTaskSet = func(ctx context.Context, gotRoot string, target benchmarkTarget, tasks []benchmarkPlanTask) (map[string]string, map[string]string, error) {
		if len(progress) < 2 || progress[len(progress)-2].Message != "Checking Docker disk capacity before image pulls" || progress[len(progress)-1].Message != "Preparing and certifying task environments" {
			t.Fatalf("task preparation inherited stale status: %#v", progress)
		}
		return originalPrepare(ctx, gotRoot, target, tasks)
	}
	if _, err := RunStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true, ResourcePreflight: true, OnProgress: func(event StudyProgress) {
		progress = append(progress, event)
	}}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRunStudyPreflightsApplicableArmsTaskFirstAndReclaimsOnce(t *testing.T) {
	root := t.TempDir()
	model, effort, err := ParseModelSelection("luna:low")
	if err != nil {
		t.Fatal(err)
	}
	selection, err := json.Marshal(matrixSelectionFixture())
	if err != nil {
		t.Fatal(err)
	}
	writeStudyInputFixture(t, root, "selection.json", string(selection))
	writeStudyTreatmentConfig(t, root)
	for directory, contents := range map[string]string{"control-instructions": "control instructions\n", "treatment-instructions": "treatment instructions\n"} {
		if err := os.Mkdir(filepath.Join(root, directory), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, directory, "INSTRUCTIONS.md"), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeStudyInputFixture(t, root, "study.toml", "selection = \"selection.json\"\n[[experiments]]\nname = \"control\"\nmodel = \""+model.Name+"\"\nreasoning = \""+effort+"\"\nconfig = \"config.toml\"\ninstructions = \"control-instructions\"\n[[experiments]]\nname = \"treatment\"\nmodel = \""+model.Name+"\"\nreasoning = \""+effort+"\"\nconfig = \"config.toml\"\ninstructions = \"treatment-instructions\"\n")
	stubStudyInfrastructure(t, root)
	originalAuthentication := validateBenchmarkAuthentication
	originalBundles := stageBenchmarkExperimentBundles
	originalCheckout := ensurePinnedBenchmarkCheckout
	originalPreflight := preflightTreatmentRuntime
	originalLoad := loadStudyTaskReadiness
	originalCleanup := reclaimStudyTaskImages
	t.Cleanup(func() {
		validateBenchmarkAuthentication = originalAuthentication
		stageBenchmarkExperimentBundles = originalBundles
		ensurePinnedBenchmarkCheckout = originalCheckout
		preflightTreatmentRuntime = originalPreflight
		loadStudyTaskReadiness = originalLoad
		reclaimStudyTaskImages = originalCleanup
	})
	validateBenchmarkAuthentication = func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
		return map[string]AuthenticationPreflight{}, nil
	}
	controlBundle, treatmentBundle := fakeStudyTreatmentBundle(), fakeStudyTreatmentBundle()
	controlBundle.ManifestHash, treatmentBundle.ManifestHash = "control", "treatment"
	stageBenchmarkExperimentBundles = func(string, *preparedStudy) ([]*TreatmentBundle, error) {
		return []*TreatmentBundle{controlBundle, treatmentBundle}, nil
	}
	ensurePinnedBenchmarkCheckout = func(context.Context, string) (string, error) { return "checkout", nil }
	var preflights, reclaimed []string
	preflightTreatmentRuntime = func(_ context.Context, request ExecutionRequest) error {
		preflights = append(preflights, request.Bundle.ManifestHash+":"+request.Task)
		return nil
	}
	loadStudyTaskReadiness = func(_, _ string, task string) (loadedTaskReadiness, error) {
		return loadedTaskReadiness{pinnedImage: task}, nil
	}
	reclaimStudyTaskImages = func(_ context.Context, readiness loadedTaskReadiness) error {
		reclaimed = append(reclaimed, readiness.pinnedImage)
		return nil
	}
	if _, err := RunStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true, ReclaimTaskImages: true}, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(preflights, ","), "control:first-task,treatment:first-task,control:second-task,treatment:second-task"; got != want {
		t.Fatalf("runtime preflights = %q, want %q", got, want)
	}
	if got, want := strings.Join(reclaimed, ","), "first-task,second-task"; got != want {
		t.Fatalf("task image reclamation = %q, want %q", got, want)
	}
}

func TestAutomaticTaskConcurrencyIsAlwaysSafe(t *testing.T) {
	for _, providerCalls := range []bool{false, true} {
		workers := AutomaticTaskConcurrency(providerCalls)
		if workers < 1 || workers > 4 || (providerCalls && workers > 2) {
			t.Fatalf("automatic workers(provider=%t) = %d", providerCalls, workers)
		}
	}
	origMem := hostTotalMemoryBytes
	t.Cleanup(func() { hostTotalMemoryBytes = origMem })
	hostTotalMemoryBytes = func() (int64, error) { return 0, errors.New("unavailable") }
	if got := AutomaticTaskConcurrency(false); got != 1 {
		t.Fatalf("fallback workers on RAM detection error = %d, want 1", got)
	}
	for _, tc := range []struct {
		cpus int
		ram  int64
		want int
	}{
		{12, 24<<30 + 700<<20, 1},
		{12, 31<<30 + 200<<20, 2},
		{12, 46<<30 + 800<<20, 3},
		{16, 62<<30 + 500<<20, 4},
		{32, 128 << 30, 4},
	} {
		if got := automaticDryRunConcurrency(tc.cpus, tc.ram, nil); got != tc.want {
			t.Fatalf("automaticDryRunConcurrency(%d, %d) = %d, want %d", tc.cpus, tc.ram, got, tc.want)
		}
	}
	memBytes, err := parseProcMemInfoTotalBytes([]byte("MemTotal:       25935104 kB\nMemFree: 100 kB\n"))
	if err != nil || memBytes != 25935104<<10 {
		t.Fatalf("parseProcMemInfoTotalBytes = %d, %v", memBytes, err)
	}
	if _, err := parseProcMemInfoTotalBytes([]byte("MemFree: 100 kB\n")); err == nil {
		t.Fatal("missing MemTotal should fail")
	}
}

func TestResolveStudyTaskImageRetentionPolicy(t *testing.T) {
	origDisk := readinessDiskCapacity
	t.Cleanup(func() { readinessDiskCapacity = origDisk })
	root := t.TempDir()
	data, err := json.Marshal(matrixSelectionFixture())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "selection.json"), data, 0o600))
	studyPath := filepath.Join(root, "study.toml")
	require.NoError(t, os.WriteFile(studyPath, []byte("selection = \"selection.json\"\n"), 0o600))

	readinessDiskCapacity = func(context.Context) (int64, error) { return 90 << 30, nil }
	policy := ResolveStudyTaskImageRetention(context.Background(), studyPath, nil, false)
	if policy.Reclaim || !strings.Contains(FormatTaskImageRetentionSetup(policy), "retained across runs") {
		t.Fatalf("ample disk policy = %#v (%q)", policy, FormatTaskImageRetentionSetup(policy))
	}
	forced := ResolveStudyTaskImageRetention(context.Background(), studyPath, nil, true)
	if !forced.Reclaim || !forced.Forced || !strings.Contains(FormatTaskImageRetentionSetup(forced), "--reclaim-task-images") {
		t.Fatalf("forced policy = %#v", forced)
	}
	readinessDiskCapacity = func(context.Context) (int64, error) { return 80 << 30, nil }
	tight := ResolveStudyTaskImageRetention(context.Background(), studyPath, nil, false)
	if !tight.Reclaim || !tight.HasDiskInfo || !strings.Contains(FormatTaskImageRetentionSetup(tight), "88.0 GiB") {
		t.Fatalf("tight disk policy = %#v (%q)", tight, FormatTaskImageRetentionSetup(tight))
	}
	readinessDiskCapacity = func(context.Context) (int64, error) { return 0, errors.New("no docker") }
	unknown := ResolveStudyTaskImageRetention(context.Background(), studyPath, nil, false)
	if !unknown.Reclaim || unknown.HasDiskInfo {
		t.Fatalf("unknown disk policy = %#v", unknown)
	}
}

func TestPreflightDefersReclaimToPaidExecutionWithoutLeaking(t *testing.T) {
	origArch, origPreflight, origLoad, origCleanup := dockerHostArchitecture, preflightTreatmentRuntime, loadStudyTaskReadiness, reclaimStudyTaskImages
	t.Cleanup(func() {
		dockerHostArchitecture, preflightTreatmentRuntime, loadStudyTaskReadiness, reclaimStudyTaskImages = origArch, origPreflight, origLoad, origCleanup
	})
	dockerHostArchitecture = func(context.Context) (string, error) { return "amd64", nil }
	preflightTreatmentRuntime = func(context.Context, ExecutionRequest) error { return nil }
	loadStudyTaskReadiness = func(_, _ string, task string) (loadedTaskReadiness, error) {
		return loadedTaskReadiness{contract: taskReadinessContract{Task: task}, pinnedImage: "img-" + task}, nil
	}
	var reclaimed []string
	reclaimStudyTaskImages = func(_ context.Context, r loadedTaskReadiness) error {
		reclaimed = append(reclaimed, r.pinnedImage)
		return nil
	}
	tasks := []benchmarkPlanTask{{ID: "first-task"}}
	work := [][]studyRuntimePreflight{{{experiment: "arm", request: ExecutionRequest{EvidenceDir: t.TempDir(), Arm: "arm", Task: "first-task"}}}}
	retainedTask, retainedReadiness, err := preflightStudyRuntimesWithRetention(context.Background(), StudyOptions{}, tasks, work, 1, true, "checkout", "first-task")
	require.NoError(t, err)
	if retainedTask != "first-task" || retainedReadiness == nil || len(reclaimed) != 0 {
		t.Fatalf("retained=(%q,%#v) reclaimed=%v", retainedTask, retainedReadiness, reclaimed)
	}
	// Handing off to serialTaskReclaimingExecutor reuses the image for first-task and reclaims once on close.
	exec := &serialTaskReclaimingExecutor{
		delegate:   taskExecutorFunc(func(context.Context, ExecutionRequest) (AttemptResult, error) { return AttemptResult{}, nil }),
		readiness:  map[string]loadedTaskReadiness{"first-task": *retainedReadiness},
		activeTask: retainedTask,
	}
	_, err = exec.Execute(context.Background(), ExecutionRequest{Task: "first-task"})
	require.NoError(t, err)
	require.Empty(t, reclaimed)
	require.NoError(t, exec.close(context.Background()))
	require.Equal(t, []string{"img-first-task"}, reclaimed)

	// If a later already-cached task errors (corrupt receipt), the deferred image is reclaimed immediately.
	reclaimed = nil
	evDir := t.TempDir()
	secondReq := ExecutionRequest{EvidenceDir: evDir, Arm: "arm", Task: "second-task"}
	_, secondReceipt, secondPath, err := completedRuntimePreflight(secondReq, "amd64")
	require.NoError(t, err)
	require.NoError(t, writeJSON(secondPath, secondReceipt))
	preflightTreatmentRuntime = func(_ context.Context, req ExecutionRequest) error {
		if req.Task == "first-task" {
			// Corrupt second-task's receipt after first-task succeeds so the pre-scan saw it cached.
			return os.WriteFile(secondPath, []byte("{corrupt"), 0o600)
		}
		return nil
	}
	twoTasks := []benchmarkPlanTask{{ID: "first-task"}, {ID: "second-task"}}
	twoWork := [][]studyRuntimePreflight{
		{{experiment: "arm", request: ExecutionRequest{EvidenceDir: evDir, Arm: "arm", Task: "first-task"}}},
		{{experiment: "arm", request: secondReq}},
	}
	_, _, err = preflightStudyRuntimesWithRetention(context.Background(), StudyOptions{}, twoTasks, twoWork, 1, true, "checkout", "first-task")
	require.Error(t, err)
	require.Equal(t, []string{"img-first-task"}, reclaimed)
}

func TestStudyTaskIDsReadsSelectionWithoutTreatmentSetup(t *testing.T) {
	root := t.TempDir()
	selection := matrixSelectionFixture()
	data, err := json.Marshal(selection)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "selection.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "study.toml"), []byte("selection = \"selection.json\"\n[[experiments]]\nname = \"intentionally incomplete\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tasks, err := StudyTaskIDs(filepath.Join(root, "study.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tasks, ","); got != "first-task,second-task" {
		t.Fatalf("study tasks = %q", got)
	}
}

func TestDetectDockerHostArchitecture(t *testing.T) {
	original := runBenchmarkDockerCommand
	t.Cleanup(func() { runBenchmarkDockerCommand = original })
	runBenchmarkDockerCommand = func(context.Context, ...string) ([]byte, error) {
		return []byte("  arm64\n"), nil
	}
	got, err := detectDockerHostArchitecture(context.Background())
	if err != nil || got != "arm64" {
		t.Fatalf("architecture = %q err %v", got, err)
	}
	runBenchmarkDockerCommand = func(context.Context, ...string) ([]byte, error) {
		return []byte("denied"), errors.New("daemon unavailable")
	}
	if _, err := detectDockerHostArchitecture(context.Background()); err == nil || !strings.Contains(err.Error(), "daemon unavailable") {
		t.Fatalf("command failure = %v", err)
	}
	for _, output := range []string{"\n", "<no value>\n"} {
		runBenchmarkDockerCommand = func(context.Context, ...string) ([]byte, error) {
			return []byte(output), nil
		}
		if _, err := detectDockerHostArchitecture(context.Background()); err == nil || !strings.Contains(err.Error(), "did not report a server architecture") {
			t.Fatalf("missing architecture %q = %v", output, err)
		}
	}
}

func TestStudyRuntimePreflightsFailWhenDockerArchitectureIsUnknown(t *testing.T) {
	originalArchitecture := dockerHostArchitecture
	originalPreflight := preflightTreatmentRuntime
	t.Cleanup(func() {
		dockerHostArchitecture = originalArchitecture
		preflightTreatmentRuntime = originalPreflight
	})
	lookupErr := errors.New("daemon architecture unavailable")
	dockerHostArchitecture = func(context.Context) (string, error) { return "", lookupErr }
	called := false
	preflightTreatmentRuntime = func(context.Context, ExecutionRequest) error {
		called = true
		return nil
	}
	err := preflightStudyRuntimes(context.Background(), StudyOptions{}, []benchmarkPlanTask{{ID: "task"}}, [][]studyRuntimePreflight{{{
		experiment: "arm",
		request:    ExecutionRequest{EvidenceDir: t.TempDir(), Arm: "arm"},
	}}}, 1, false, "")
	if !errors.Is(err, lookupErr) {
		t.Fatalf("architecture failure = %v", err)
	}
	if called {
		t.Fatal("ran runtime preflight without a Docker host architecture")
	}
}

func TestStudyRuntimePreflightsKeyReceiptsByDockerHostArchitecture(t *testing.T) {
	originalArchitecture := dockerHostArchitecture
	originalPreflight := preflightTreatmentRuntime
	t.Cleanup(func() {
		dockerHostArchitecture = originalArchitecture
		preflightTreatmentRuntime = originalPreflight
	})
	dockerHostArchitecture = func(context.Context) (string, error) { return "s390x", nil }
	preflightTreatmentRuntime = func(context.Context, ExecutionRequest) error { return nil }
	request := ExecutionRequest{EvidenceDir: t.TempDir(), Arm: "arm", Task: "task"}
	if err := preflightStudyRuntimes(context.Background(), StudyOptions{}, []benchmarkPlanTask{{ID: "task"}}, [][]studyRuntimePreflight{{{
		experiment: "arm", request: request,
	}}}, 1, false, ""); err != nil {
		t.Fatal(err)
	}
	cached, receipt, _, err := completedRuntimePreflight(request, "s390x")
	if err != nil || !cached || receipt.HostArchitecture != "s390x" {
		t.Fatalf("docker-host receipt = cached %t arch %q err %v", cached, receipt.HostArchitecture, err)
	}
	cached, _, _, err = completedRuntimePreflight(request, "amd64")
	if err != nil || cached {
		t.Fatalf("different Docker host architecture reused receipt: cached %t err %v", cached, err)
	}
}

func TestStudyRuntimePreflightsParallelAndCancelsOnError(t *testing.T) {
	origArch, origPreflight, origLoad, origCleanup, origDisk := dockerHostArchitecture, preflightTreatmentRuntime, loadStudyTaskReadiness, reclaimStudyTaskImages, readinessDiskCapacity
	t.Cleanup(func() {
		dockerHostArchitecture, preflightTreatmentRuntime, loadStudyTaskReadiness, reclaimStudyTaskImages, readinessDiskCapacity = origArch, origPreflight, origLoad, origCleanup, origDisk
	})
	dockerHostArchitecture = func(context.Context) (string, error) { return "amd64", nil }
	readinessDiskCapacity = func(context.Context) (int64, error) { return 16 << 30, nil }

	tasks := []benchmarkPlanTask{{ID: "t1"}, {ID: "t2"}, {ID: "t3"}}
	mkWork := func(dir string) [][]studyRuntimePreflight {
		return [][]studyRuntimePreflight{
			{{experiment: "arm", request: ExecutionRequest{EvidenceDir: dir, Arm: "arm", Task: "t1"}}},
			{{experiment: "arm", request: ExecutionRequest{EvidenceDir: dir, Arm: "arm", Task: "t2"}}},
			{{experiment: "arm", request: ExecutionRequest{EvidenceDir: dir, Arm: "arm", Task: "t3"}}},
		}
	}
	// t1 and t2 share canonical library/repo@sha256:aaa (under docker.io/library
	// and unqualified tags) and run serially in one group while t3 runs in parallel.
	if canonicalPinnedImageRef("foo@sha256:x") != canonicalPinnedImageRef("library/foo@sha256:x") ||
		canonicalPinnedImageRef("foo@sha256:x") != canonicalPinnedImageRef("docker.io/library/foo:v1@sha256:x") {
		t.Fatal("canonicalPinnedImageRef did not normalize docker.io/library prefix")
	}
	loadStudyTaskReadiness = func(_, _ string, task string) (loadedTaskReadiness, error) {
		switch task {
		case "t1":
			return loadedTaskReadiness{pinnedImage: "docker.io/library/repo:v1@sha256:aaa", agentImage: "ov1", overlay: []byte("FROM x")}, nil
		case "t2":
			return loadedTaskReadiness{pinnedImage: "repo:v2@sha256:aaa", agentImage: "repo:v2@sha256:aaa"}, nil
		default:
			return loadedTaskReadiness{pinnedImage: "unique-t3"}, nil
		}
	}
	var events []string
	var eventsMu sync.Mutex
	recordEvent := func(event string) {
		eventsMu.Lock()
		events = append(events, event)
		eventsMu.Unlock()
	}
	reclaimStudyTaskImages = func(_ context.Context, readiness loadedTaskReadiness) error {
		recordEvent("reclaim:" + readiness.pinnedImage)
		return nil
	}
	work, started, release := mkWork(t.TempDir()), make(chan struct{}, 2), make(chan struct{})
	preflightTreatmentRuntime = func(_ context.Context, req ExecutionRequest) error {
		if req.Task == "t1" || req.Task == "t3" {
			started <- struct{}{}
			<-release
		}
		recordEvent("run:" + req.Task)
		return nil
	}
	go func() { <-started; <-started; close(release) }()
	var last StudyProgress
	if err := preflightStudyRuntimes(context.Background(), StudyOptions{ResourcePreflight: true, OnProgress: func(p StudyProgress) { last = p }}, tasks, work, 2, true, "checkout"); err != nil || last.Completed != 3 || last.Required != 3 {
		t.Fatalf("parallel success: err=%v last=%#v", err, last)
	}
	ov1Idx, t2Idx, baseIdx, baseCount := -1, -1, -1, 0
	for i, e := range events {
		switch e {
		case "reclaim:ov1":
			ov1Idx = i
		case "run:t2":
			t2Idx = i
		case "reclaim:docker.io/library/repo:v1@sha256:aaa":
			baseIdx = i
			baseCount++
		}
	}
	if ov1Idx < 0 || t2Idx < 0 || baseIdx < 0 || ov1Idx >= t2Idx || t2Idx >= baseIdx || baseCount != 1 {
		t.Fatalf("shared-group ordering = %v", events)
	}
	for _, item := range work {
		if cached, _, _, err := completedRuntimePreflight(item[0].request, "amd64"); err != nil || !cached {
			t.Fatalf("missing receipt %s: cached=%t err=%v", item[0].request.Task, cached, err)
		}
	}

	// Automatic concurrency fails when <1 image fits, scales down on tight disk
	// and non-amd64 daemon; explicit parallel concurrency fails loudly.
	readinessDiskCapacity = func(context.Context) (int64, error) { return 2 << 30, nil }
	preflightTreatmentRuntime = func(context.Context, ExecutionRequest) error { return nil }
	if err := preflightStudyRuntimes(context.Background(), StudyOptions{ResourcePreflight: true, AutomaticTaskConcurrency: true}, tasks, mkWork(t.TempDir()), 2, true, "checkout"); err == nil || !strings.Contains(err.Error(), "1 benchmark task image") {
		t.Fatalf("auto fit==0 err = %v", err)
	}
	readinessDiskCapacity = func(context.Context) (int64, error) { return 5 << 30, nil }
	if err := preflightStudyRuntimes(context.Background(), StudyOptions{ResourcePreflight: true}, tasks, mkWork(t.TempDir()), 2, true, "checkout"); err == nil || !strings.Contains(err.Error(), "--task-concurrency 1") {
		t.Fatalf("explicit tight-disk err = %v", err)
	}
	if err := preflightStudyRuntimes(context.Background(), StudyOptions{ResourcePreflight: true, AutomaticTaskConcurrency: true}, tasks, mkWork(t.TempDir()), 2, true, "checkout"); err != nil {
		t.Fatalf("auto tight-disk fallback err = %v", err)
	}
	dockerHostArchitecture = func(context.Context) (string, error) { return "arm64", nil }
	var armOrder []string
	preflightTreatmentRuntime = func(_ context.Context, req ExecutionRequest) error {
		armOrder = append(armOrder, req.Task)
		return nil
	}
	if err := preflightStudyRuntimes(context.Background(), StudyOptions{AutomaticTaskConcurrency: true}, tasks, mkWork(t.TempDir()), 2, false, ""); err != nil || strings.Join(armOrder, ",") != "t1,t2,t3" {
		t.Fatalf("arm64 daemon serial cap: err=%v order=%v", err, armOrder)
	}
	dockerHostArchitecture = func(context.Context) (string, error) { return "amd64", nil }

	// Worker failure cancels sibling and preserves completed receipt; parent
	// cancellation preserves both cause and cleanup error.
	work, boom, t2Blocked := mkWork(t.TempDir()), errors.New("boom"), make(chan struct{})
	preflightTreatmentRuntime = func(ctx context.Context, req ExecutionRequest) error {
		switch req.Task {
		case "t1":
			return nil
		case "t2":
			close(t2Blocked)
			<-ctx.Done()
			return ctx.Err()
		default:
			<-t2Blocked
			return boom
		}
	}
	if err := preflightStudyRuntimes(context.Background(), StudyOptions{}, tasks, work, 2, false, ""); !errors.Is(err, boom) {
		t.Fatalf("parallel failure = %v, want %v", err, boom)
	}
	c1, _, _, e1 := completedRuntimePreflight(work[0][0].request, "amd64")
	c2, _, _, e2 := completedRuntimePreflight(work[1][0].request, "amd64")
	if e1 != nil || !c1 || e2 != nil || c2 {
		t.Fatalf("receipts after cancel: t1=(%t,%v) t2=(%t,%v)", c1, e1, c2, e2)
	}

	cause, cleanupBoom := errors.New("parent canceled"), errors.New("cleanup boom")
	parentCtx, cancelParent := context.WithCancelCause(context.Background())
	reclaimStudyTaskImages = func(context.Context, loadedTaskReadiness) error { return cleanupBoom }
	calls := 0
	preflightTreatmentRuntime = func(_ context.Context, _ ExecutionRequest) error {
		calls++
		cancelParent(cause)
		return nil
	}
	twoArms := [][]studyRuntimePreflight{{
		{experiment: "a", request: ExecutionRequest{EvidenceDir: t.TempDir(), Arm: "a", Task: "t1"}},
		{experiment: "b", request: ExecutionRequest{EvidenceDir: t.TempDir(), Arm: "b", Task: "t1"}},
	}}
	if err := preflightStudyRuntimes(parentCtx, StudyOptions{}, tasks[:1], twoArms, 2, true, "checkout"); !errors.Is(err, cause) || !errors.Is(err, cleanupBoom) || calls != 1 {
		t.Fatalf("parent cancel+cleanup: err=%v calls=%d", err, calls)
	}
}

func TestInitStudyCreatesSelfContainedSafeSnapshot(t *testing.T) {
	testutil.CatalogGitFixture(t)
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent-layer", "instructions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agent-layer", "skills", "implement"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent-layer", "instructions", "rules.md"), []byte("rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent-layer", "skills", "implement", "SKILL.md"), []byte("---\nname: implement\ndescription: Project implement skill.\n---\nskill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".agent-layer", "commands.allow"), []byte(""), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".agent-layer", "gitignore.block"), []byte("/.agents/\n/.claude/\n"), 0o600))
	require.NoError(t, os.WriteFile(config.DefaultPaths(repo).ConfigPath, []byte(scaffoldConfig("codex", "gpt-5.6-luna", "")+"\n[[instructions.local]]\nselectors = [\"rules.md\"]\norder = 40\n"), 0o600))
	order := 10
	_, err := skillimport.NewInstructionsSourceOnly(repo).Add(context.Background(), skillimport.AddOptions{Repository: templates.GeneralSkillsRepository, Selectors: []string{"instructions/memory.md"}, Order: &order})
	require.NoError(t, err)

	// Run an ordinary composed sync with an active User Config skill and instruction
	// so .agents/skills/ and AGENTS.md contain personal files on disk before InitStudy.
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[[instructions.local]]\nselectors = [\"personal-rule.md\"]\norder = 0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "instructions", "personal-rule.md"), []byte("PERSONAL_RULE\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(userDir, "skills", "personal-skill"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "skills", "personal-skill", "SKILL.md"), []byte("---\nname: personal-skill\ndescription: Personal user skill.\n---\npersonal\n"), 0o600))
	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")
	_, err = alsync.Run(repo)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(repo, ".agents", "skills", "personal-skill", "SKILL.md"))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".agent-layer", "skills", "empty-wip"), 0o700))
	t.Setenv(config.EnvNoUserConfig, "1")
	selectionData, err := json.Marshal(matrixSelectionFixture())
	if err != nil {
		t.Fatal(err)
	}
	selectionPath := filepath.Join(repo, "website-selection.json")
	if err := os.WriteFile(selectionPath, selectionData, 0o600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(repo, "benchmarks", "study-one")
	require.NoError(t, os.MkdirAll(destination, 0o700))
	studyPath, err := InitStudy(InitStudyOptions{RepoRoot: repo, SelectionPath: selectionPath, Directory: filepath.Join("benchmarks", "study-one")})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		studyPath, filepath.Join(destination, "selection.json"), filepath.Join(destination, "treatment", "config.toml"),
		filepath.Join(destination, "treatment", "project-instructions", "rules.md"),
		filepath.Join(destination, "treatment", "project-instructions", "memory.md"),
		filepath.Join(destination, "treatment", "official-instructions", "00_rules.md"),
		filepath.Join(destination, "treatment", "project-skills", "implement", "SKILL.md"),
		filepath.Join(destination, "treatment", "official-skills", "implement", "SKILL.md"),
		filepath.Join(destination, "treatment", "prompt.md"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("missing scaffold %s: %v", path, err)
		}
	}
	// Personal User Config skills and instructions from prior composed syncs must
	// never leak into benchmark study snapshots.
	require.NoFileExists(t, filepath.Join(destination, "treatment", "project-skills", "personal-skill", "SKILL.md"))
	require.NoFileExists(t, filepath.Join(destination, "treatment", "project-instructions", "personal-rule.md"))
	config, err := os.ReadFile(filepath.Join(destination, "treatment", "config.toml")) // #nosec G304 -- test-owned destination.
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), "statusline") {
		t.Fatalf("scaffold copied host-only statusline config: %s", config)
	}
	if !strings.Contains(string(config), `model = "gpt-5.6-luna"`) {
		t.Fatalf("scaffold did not configure the exact provider model: %s", config)
	}
	if _, _, err := studyMCPContract(config, filepath.Join(destination, "treatment", "config.toml")); err != nil {
		t.Fatalf("generated Agent Layer config is invalid: %v", err)
	}
	studyData, err := os.ReadFile(studyPath) // #nosec G304 -- test-owned scaffold path.
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{`required_dispatch_roles = ["plan-reviewer", "implementer", "code-reviewer"]`, `entry_prompt = "treatment/prompt.md"`, `skills = "treatment/official-skills"`, `instructions = "treatment/official-instructions"`} {
		if !strings.Contains(string(studyData), required) {
			t.Fatalf("generated study omitted mandatory workflow %q:\n%s", required, studyData)
		}
	}
	prompt, err := os.ReadFile(filepath.Join(destination, "treatment", "prompt.md")) // #nosec G304 -- test-owned scaffold path.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompt), "requires completed Agent Dispatch plan-reviewer, implementer, and code-reviewer roles") ||
		!strings.Contains(string(prompt), "dispatch role fields") || strings.Count(string(prompt), "{{task}}") != 1 {
		t.Fatalf("generated workflow prompt = %q", prompt)
	}
	prepared, err := prepareStudy(StudyOptions{RepoRoot: repo, StudyPath: studyPath})
	if err != nil {
		t.Fatalf("generated study does not validate: %v", err)
	}
	defer prepared.cleanupInputs()
	// Provenance and later offline snapshots belong to this existing scaffold integration.
	skills := filepath.Join(destination, "treatment", "official-skills")
	provenance := filepath.Join(destination, "treatment", "skills-source.json")
	data, err := os.ReadFile(provenance) // #nosec G304 -- test-owned frozen provenance.
	require.NoError(t, err)
	var source SkillSnapshotSource
	require.NoError(t, json.Unmarshal(data, &source))
	require.Len(t, source.Trees, 7)
	require.Equal(t, "instructions/rules.md", source.InstructionPath)
	require.NotEmpty(t, source.InstructionHash)
	require.FileExists(t, filepath.Join(destination, "treatment", "project-instructions-order.json"))
	orderBytes, err := os.ReadFile(filepath.Join(destination, "treatment", "project-instructions-order.json")) // #nosec G304 -- test-owned scaffold output.
	require.NoError(t, err)
	require.Contains(t, string(orderBytes), `"imported": true`)
	require.Less(t, strings.Index(string(orderBytes), "memory.md"), strings.Index(string(orderBytes), "rules.md"))
	require.NoError(t, os.Mkdir(filepath.Join(skills, ".git"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(skills, ".git", "HEAD"), []byte("private history"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(repo, "absent"), filepath.Join(skills, ".DS_Store")))
	t.Setenv("GIT_CONFIG_COUNT", "0")
	offline, err := prepareStudy(StudyOptions{RepoRoot: repo, StudyPath: studyPath})
	require.NoError(t, err)
	defer offline.cleanupInputs()
	for i := range prepared.experiments {
		require.Equal(t, prepared.experiments[i].identity, offline.experiments[i].identity)
		require.Equal(t, prepared.experiments[i].inputHashes, offline.experiments[i].inputHashes)
	}
	require.NoDirExists(t, filepath.Join(offline.experiments[1].inputs.Skills, ".git"))
	require.NoFileExists(t, filepath.Join(offline.experiments[1].inputs.Skills, ".DS_Store"))
	rules := filepath.Join(destination, "treatment", "official-instructions", "00_rules.md")
	rulesBytes, err := os.ReadFile(rules) // #nosec G304 -- test-owned frozen instruction.
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(rules, []byte("changed frozen rules\n"), 0o600))
	_, err = prepareStudy(StudyOptions{RepoRoot: repo, StudyPath: studyPath})
	require.ErrorContains(t, err, "frozen instruction differs from source provenance")
	require.NoError(t, os.WriteFile(rules, rulesBytes, 0o600)) // #nosec G703 -- rules is the test-owned scaffold file whose bytes are restored after tampering.
	require.NoError(t, os.Mkdir(filepath.Join(skills, "implement", ".git"), 0o750))
	_, err = prepareStudy(StudyOptions{RepoRoot: repo, StudyPath: studyPath})
	require.ErrorContains(t, err, "ignored entry")

	if got := strings.Join(prepared.experiments[1].RequiredDispatchRoles, ","); got != "code-reviewer,implementer,plan-reviewer" {
		t.Fatalf("generated required dispatch roles = %q", got)
	}
	outcome := studyProgress(prepared, StudyOptions{})
	if len(outcome.Experiments) != 2 || !outcome.Experiments[1].AgentLayer || !outcome.Experiments[1].Skills || len(outcome.Experiments[1].DispatchTargets) != 3 {
		t.Fatalf("generated workflow disclosure = %#v", outcome.Experiments)
	}
	for _, target := range outcome.Experiments[1].DispatchTargets {
		if target.Agent != adapterCodex || target.Model != "gpt-5.6-luna" || target.ReasoningEffort != "low" {
			t.Fatalf("generated workflow target = %#v", target)
		}
	}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	// Failed fetching must leave the requested scaffold unpublished.
	t.Setenv("GIT_CONFIG_KEY_0", "url."+filepath.Join(repo, "absent-source")+".insteadOf")
	failedDestination := filepath.Join(repo, "new-study")
	_, err = InitStudy(InitStudyOptions{RepoRoot: repo, SelectionPath: selectionPath, Directory: failedDestination})
	require.Error(t, err)
	_, err = os.Lstat(failedDestination)
	require.ErrorIs(t, err, os.ErrNotExist)

}

func TestSnapshotProjectSkillsReportsNonDirectorySourceClearly(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".agent-layer"), 0o700))
	if err := os.WriteFile(filepath.Join(repo, ".agent-layer", "skills"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := snapshotProjectSkills(repo, filepath.Join(t.TempDir(), "snapshot"))
	if err == nil || !strings.Contains(err.Error(), "not a directory") || strings.Contains(err.Error(), "%!w") {
		t.Fatalf("non-directory source error = %v", err)
	}
}

func TestHistoricalSnapshotWithoutProvenancePreservesOfflineView(t *testing.T) {
	root := t.TempDir()
	skills := filepath.Join(root, "skills", "older")
	require.NoError(t, os.MkdirAll(filepath.Join(skills, ".git"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(skills, ".git", "HEAD"), []byte("historical raw view"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("historical config"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "prompt.md"), []byte("historical prompt"), 0o600))
	inputs, err := snapshotStudyExperimentInputs(t.TempDir(), 0, root, studyExperiment{Config: "config.toml", Skills: "skills", EntryPrompt: "prompt.md"})
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(inputs.Skills, "older", ".git", "HEAD"))
}

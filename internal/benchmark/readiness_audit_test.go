package benchmark

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadinessAuditRemovesEachImageBeforeStartingTheNextTask(t *testing.T) {
	t.Parallel()
	repository, checkout := t.TempDir(), t.TempDir()
	writeAuditCatalogFixture(t, checkout, "first-task", "second-task", "third-task")
	var events []string
	r := readinessForCheckout(checkout, auditContractsFixture("first-task", "second-task", "third-task"),
		func(_ context.Context, arguments ...string) ([]byte, error) {
			switch {
			case len(arguments) > 2 && arguments[0] == commandRun:
				events = append(events, "run:"+arguments[len(arguments)-2])
			case len(arguments) > 1 && arguments[0] == "image" && arguments[1] == "ls":
				return nil, nil
			case len(arguments) > 3 && arguments[0] == "image" && arguments[1] == "rm":
				events = append(events, "remove:"+arguments[3])
			default:
				t.Fatalf("unexpected Docker readiness command: %#v", arguments)
			}
			return nil, nil
		})

	r.diskCapacity = func(context.Context) (int64, error) { return 4 << 30, nil }
	options := ReadinessAuditOptions{RepoRoot: repository, TaskConcurrency: 1, ResourcePreflight: true}
	_, err := r.checkAllTaskReadiness(t.Context(), options)
	if err == nil || !strings.Contains(err.Error(), "need about 12.0 GiB, 4.0 GiB available") || len(events) != 0 {
		t.Fatalf("retaining three images with room for one: error=%v events=%v", err, events)
	}
	options.RemoveTaskImages = true
	outcome, err := r.checkAllTaskReadiness(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Certified != 3 || outcome.Failed != 0 || outcome.Blocked != 0 {
		t.Fatalf("audit outcome = %#v", outcome)
	}
	want := strings.Join([]string{
		"run:" + auditTaskImage("first-task") + "@" + testReadinessDigest,
		"remove:" + auditTaskImage("first-task") + "@" + testReadinessDigest,
		"run:" + auditTaskImage("second-task") + "@" + testReadinessDigest,
		"remove:" + auditTaskImage("second-task") + "@" + testReadinessDigest,
		"run:" + auditTaskImage("third-task") + "@" + testReadinessDigest,
		"remove:" + auditTaskImage("third-task") + "@" + testReadinessDigest,
	}, "|")
	if got := strings.Join(events, "|"); got != want {
		t.Fatalf("bounded-disk Docker events = %q, want %q", got, want)
	}
}

func TestReadinessAuditReportsCleanupFailureImmediately(t *testing.T) {
	t.Parallel()
	checkout := t.TempDir()
	writeAuditCatalogFixture(t, checkout, "first-task", "second-task")
	r := readinessForCheckout(checkout, auditContractsFixture("first-task", "second-task"),
		func(_ context.Context, arguments ...string) ([]byte, error) {
			if len(arguments) > 3 && arguments[0] == "image" && arguments[1] == "rm" {
				return []byte("permission denied"), errors.New("exit status 1")
			}
			return nil, nil
		})

	outcome, err := r.checkAllTaskReadiness(t.Context(), ReadinessAuditOptions{
		RepoRoot: t.TempDir(), TaskConcurrency: 1, RemoveTaskImages: true,
	})
	if err == nil ||
		!strings.Contains(err.Error(), "reclaim benchmark readiness Docker images") ||
		!strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("combined load and cleanup error = %v", err)
	}
	if outcome.Certified != 1 || outcome.Validated != 1 || outcome.Failed != 0 {
		t.Fatalf("audit outcome = %#v", outcome)
	}
}

func TestReadinessAuditImageRemovalFailsLoudly(t *testing.T) {
	t.Parallel()
	r := taskReadiness{runDocker: func(context.Context, ...string) ([]byte, error) {
		return []byte("permission denied"), errors.New("exit status 1")
	}}
	err := r.removeImages(context.Background(), loadedTaskReadiness{pinnedImage: "registry.example/task@sha256:" + strings.Repeat("1", 64)})
	if err == nil || !strings.Contains(err.Error(), "remove exact task images") || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("image removal error = %v", err)
	}
}

func TestRemoveTaskReadinessImagesReclaimsExactCachedTags(t *testing.T) {
	t.Parallel()
	digest := strings.Repeat("a", 24)
	mainPrefix := cachedTaskImageTagPrefix(cachedMainImageRepository, "foo")
	verifierPrefix := cachedTaskImageTagPrefix(cachedVerifierImageRepository, "foo")
	siblingPrefix := cachedTaskImageTagPrefix(cachedMainImageRepository, "foo-bar")
	var removed []string
	r := taskReadiness{runDocker: func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 3 && args[0] == "image" && args[1] == "ls" {
			if strings.Contains(args[3], cachedMainImageRepository) {
				return []byte(mainPrefix + digest + "\n" + siblingPrefix + digest + "\n"), nil
			}
			return []byte(verifierPrefix + digest + "\n"), nil
		}
		if len(args) > 3 && args[0] == "image" && args[1] == "rm" {
			removed = append(removed, args[3:]...)
			return nil, nil
		}
		return nil, nil
	}}
	pinned := "registry.example/task@sha256:" + strings.Repeat("1", 64)
	if err := r.removeImages(context.Background(), loadedTaskReadiness{
		contract: taskReadinessContract{Task: "foo"}, pinnedImage: pinned,
	}); err != nil {
		t.Fatal(err)
	}
	want := mainPrefix + digest + "," + verifierPrefix + digest + "," + pinned
	if got := strings.Join(removed, ","); got != want {
		t.Fatalf("removed = %q, want %q", got, want)
	}
	if cachedTaskImageTagPrefix(cachedMainImageRepository, "foo--bar") == cachedTaskImageTagPrefix(cachedMainImageRepository, "foo-bar") {
		t.Fatal("distinct task IDs foo--bar and foo-bar collided")
	}
	if slug := sanitizeCachedImageTaskSlug(strings.Repeat("A", 120)); len(slug) != 90 || slug != strings.Repeat("a", 90) {
		t.Fatalf("long slug = %q (len %d)", slug, len(slug))
	}
}

func TestListPinnedBenchmarkTasksAllowsCatalogMetadata(t *testing.T) {
	root := t.TempDir()
	tasksRoot := filepath.Join(root, "tasks")
	if err := os.MkdirAll(filepath.Join(tasksRoot, "first-task"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"README.md", "dataset.toml", "manifest.json", "manifest.schema.json"} {
		contents := []byte("metadata")
		if name == "manifest.json" {
			contents = []byte(`{"task_count":1,"tasks":[{"task_id":"first-task"}]}`)
		}
		if err := os.WriteFile(filepath.Join(tasksRoot, name), contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := listPinnedBenchmarkTasks(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != "first-task" {
		t.Fatalf("tasks = %#v", tasks)
	}
}

func TestListPinnedBenchmarkTasksRejectsUnexpectedCatalogEntries(t *testing.T) {
	root := t.TempDir()
	tasksRoot := filepath.Join(root, "tasks")
	if err := os.MkdirAll(tasksRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tasksRoot, "unexpected.txt"), []byte("unexpected"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listPinnedBenchmarkTasks(root); err == nil || !strings.Contains(err.Error(), "unexpected.txt") {
		t.Fatalf("unexpected catalog error = %v", err)
	}
}

func TestIsReadinessInfrastructureFailure(t *testing.T) {
	for _, message := range []string{
		"docker: no space left on device",
		"registry response: toomanyrequests",
		"registry response: rate exceeded",
		"readiness timed out after 10m0s",
	} {
		if !isReadinessInfrastructureFailure(assertionError(message)) {
			t.Fatalf("message %q was not classified as infrastructure failure", message)
		}
	}
	if isReadinessInfrastructureFailure(assertionError("missing required command: node")) {
		t.Fatal("task prerequisite failure was classified as infrastructure failure")
	}
}

func TestSelectReadinessTasksFiltersAndShardsDeterministically(t *testing.T) {
	catalog := []benchmarkPlanTask{{ID: "alpha"}, {ID: "bravo"}, {ID: "charlie"}, {ID: "delta"}, {ID: "echo"}}
	var shards [][]benchmarkPlanTask
	for index := 1; index <= 3; index++ {
		shard, err := selectReadinessTasks(BenchmarkSourceDeepSWE, catalog, nil, index, 3)
		if err != nil {
			t.Fatal(err)
		}
		shards = append(shards, shard)
	}
	if got := taskIDs(shards[0]); strings.Join(got, ",") != "alpha,delta" {
		t.Fatalf("first shard = %v", got)
	}
	if got := taskIDs(shards[1]); strings.Join(got, ",") != "bravo,echo" {
		t.Fatalf("second shard = %v", got)
	}
	if got := taskIDs(shards[2]); strings.Join(got, ",") != "charlie" {
		t.Fatalf("third shard = %v", got)
	}
	filtered, err := selectReadinessTasks(BenchmarkSourceDeepSWE, catalog, []string{"echo", "bravo"}, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := taskIDs(filtered); strings.Join(got, ",") != "bravo,echo" {
		t.Fatalf("filtered tasks = %v", got)
	}
	for _, test := range []struct {
		tasks []string
		want  string
	}{
		{[]string{"bravo", "bravo"}, "duplicate"},
		{[]string{"missing"}, "not in the pinned catalog"},
	} {
		if _, err := selectReadinessTasks(BenchmarkSourceDeepSWE, catalog, test.tasks, 1, 1); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("selection error = %v, want %q", err, test.want)
		}
	}
}

func taskIDs(tasks []benchmarkPlanTask) []string {
	ids := make([]string, len(tasks))
	for index, task := range tasks {
		ids[index] = task.ID
	}
	return ids
}

func TestReadinessAuditReportsProgressAndBoundsTaskRuntime(t *testing.T) {
	t.Parallel()
	repository, checkout := t.TempDir(), t.TempDir()
	writeAuditCatalogFixture(t, checkout, "first-task", "second-task")
	r := readinessForCheckout(checkout, auditContractsFixture("first-task", "second-task"),
		func(ctx context.Context, arguments ...string) ([]byte, error) {
			if len(arguments) > 1 && arguments[0] == "image" && (arguments[1] == "rm" || arguments[1] == "ls") {
				return nil, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
	var progress []ReadinessAuditProgress
	outcome, err := r.checkAllTaskReadiness(context.Background(), ReadinessAuditOptions{
		RepoRoot: repository, TaskConcurrency: 1, RemoveTaskImages: true,
		TaskTimeout: 10 * time.Millisecond,
		OnTaskProgress: func(event ReadinessAuditProgress) {
			progress = append(progress, event)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Blocked != 2 || outcome.Failed != 0 {
		t.Fatalf("timeout outcome = %#v", outcome)
	}
	var taskProgress []ReadinessAuditProgress
	for _, event := range progress {
		if event.Task != "" {
			taskProgress = append(taskProgress, event)
		}
	}
	if len(taskProgress) != 2 || taskProgress[0].Status != readinessStatusChecking || taskProgress[1].Status != readinessStatusBlocked ||
		taskProgress[1].Completed != 1 || taskProgress[1].Required != 2 {
		t.Fatalf("progress = %#v", progress)
	}
}

type assertionError string

func (e assertionError) Error() string { return string(e) }

package benchmark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pelletier/go-toml/v2"
)

const (
	estimatedTaskImageBytes         int64 = 4 << 30
	dryRunMemoryBytesPerWorker      int64 = 16 << 30
	dryRunMemorySlackBytes          int64 = 2 << 30
	taskImageRetentionHeadroomBytes int64 = 80 << 30
)

// TaskContainerEmulationWarning describes the expensive cross-architecture
// execution path only when the host cannot run the certified task containers
// natively.
func TaskContainerEmulationWarning() string {
	return taskContainerEmulationWarning(runtime.GOARCH)
}

func taskContainerEmulationWarning(hostArchitecture string) string {
	if hostArchitecture == benchmarkTaskContainerArchitecture {
		return ""
	}
	return fmt.Sprintf("DeepSWE uses linux/%s task containers. Host architecture %s requires emulation; the first image pulls, builds, and runtime preflights can take 30+ minutes.", benchmarkTaskContainerArchitecture, hostArchitecture)
}

// AutomaticTaskConcurrency chooses a conservative worker count. DeepSWE's
// certified amd64 containers are emulated on ARM hosts, where parallel task
// execution is usually slower and substantially more failure-prone. On native
// amd64 hosts, dry-run concurrency is bounded by both CPU count and host RAM
// to avoid swap and NVMe starvation when building multi-GiB task images.
func AutomaticTaskConcurrency(providerCalls bool) int {
	if providerCalls {
		// Provider cells are long-running, expensive, and each owns a large task
		// image. Serial execution lets the CLI reclaim that image after all cells
		// for one task and avoids multiplying provider rate-limit pressure.
		return 1
	}
	if runtime.GOARCH != benchmarkTaskContainerArchitecture {
		return 1
	}
	totalBytes, err := hostTotalMemoryBytes()
	return automaticDryRunConcurrency(runtime.NumCPU(), totalBytes, err)
}

func automaticDryRunConcurrency(numCPU int, totalMemoryBytes int64, memErr error) int {
	if memErr != nil || totalMemoryBytes <= 0 {
		return 1
	}
	cpuWorkers := max(1, numCPU/4)
	// Add 2 GiB slack so Linux hosts whose /proc/meminfo MemTotal excludes
	// kernel/firmware reservations (e.g. ~31.2 GiB on 32 GiB RAM, ~62.5 GiB on
	// 64 GiB RAM) land in the intended 16 GiB-per-worker bucket.
	effectiveBytes := totalMemoryBytes
	if effectiveBytes <= math.MaxInt64-dryRunMemorySlackBytes {
		effectiveBytes += dryRunMemorySlackBytes
	}
	ramWorkers := max(1, int(effectiveBytes/dryRunMemoryBytesPerWorker))
	return min(cpuWorkers, ramWorkers, 4)
}

func detectHostTotalMemoryBytes() (int64, error) {
	switch runtime.GOOS {
	case platformLinux:
		data, err := os.ReadFile("/proc/meminfo") // #nosec G304 -- fixed Linux kernel memory info path.
		if err != nil {
			return 0, err
		}
		return parseProcMemInfoTotalBytes(data)
	case platformDarwin:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		output, err := exec.CommandContext(ctx, "sysctl", "-n", "hw.memsize").Output() // #nosec G204 -- fixed read-only host memory lookup.
		if err != nil {
			return 0, err
		}
		total, err := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64)
		if err != nil || total <= 0 {
			return 0, errors.New("sysctl hw.memsize reported an invalid total memory size")
		}
		return total, nil
	default:
		return 0, fmt.Errorf("host memory detection is unsupported on %s", runtime.GOOS)
	}
}

func parseProcMemInfoTotalBytes(data []byte) (int64, error) {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "MemTotal:" {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || value <= 0 {
			return 0, errors.New("/proc/meminfo reported an invalid MemTotal value")
		}
		var multiplier int64 = 1
		if len(fields) >= 3 {
			switch fields[2] {
			case "B":
				multiplier = 1
			case "kB":
				multiplier = 1 << 10
			case "mB":
				multiplier = 1 << 20
			case "gB":
				multiplier = 1 << 30
			default:
				return 0, fmt.Errorf("/proc/meminfo reported unsupported MemTotal unit %q", fields[2])
			}
		}
		if value > math.MaxInt64/multiplier {
			return 0, errors.New("/proc/meminfo MemTotal overflows int64")
		}
		return value * multiplier, nil
	}
	return 0, errors.New("/proc/meminfo did not contain MemTotal")
}

func loadStudySelectionMetadata(studyPath string) (matrixSelection, error) {
	abs, err := filepath.Abs(studyPath)
	if err != nil {
		return matrixSelection{}, fmt.Errorf("resolve benchmark study: %w", err)
	}
	data, err := readRegularNonempty(abs)
	if err != nil {
		return matrixSelection{}, fmt.Errorf("read benchmark study: %w", err)
	}
	var document struct {
		Selection string `toml:"selection"`
	}
	decoder := toml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&document); err != nil {
		return matrixSelection{}, fmt.Errorf("decode benchmark study: %w", err)
	}
	selectionPath, err := resolveStudyPath(filepath.Dir(abs), document.Selection)
	if err != nil {
		return matrixSelection{}, fmt.Errorf("benchmark study selection: %w", err)
	}
	selection, _, err := loadMatrixSelection(selectionPath, nil)
	if err != nil {
		return matrixSelection{}, err
	}
	return selection, nil
}

// StudyTaskIDs returns the exact task membership declared by a study's
// selection. It intentionally does not stage treatment inputs or authenticate.
func StudyTaskIDs(studyPath string) ([]string, error) {
	selection, err := loadStudySelectionMetadata(studyPath)
	if err != nil {
		return nil, err
	}
	tasks := make([]string, len(selection.Tasks))
	for index, task := range selection.Tasks {
		tasks[index] = task.ID
	}
	return tasks, nil
}

type dockerDesktopSettings struct {
	DiskSizeMiB int64 `json:"DiskSizeMiB"`
}

var hostTotalMemoryBytes = detectHostTotalMemoryBytes

type dockerDiskProbe func(context.Context) (int64, error)

func detectDockerHostArchitecture(ctx context.Context, runDocker func(context.Context, ...string) ([]byte, error)) (string, error) {
	output, err := runDocker(ctx, "version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return "", fmt.Errorf("determine Docker host architecture: %w: %s", err, string(bytes.TrimSpace(output)))
	}
	architecture := string(bytes.TrimSpace(output))
	if architecture == "" || architecture == "<no value>" {
		return "", errors.New("docker daemon did not report a server architecture")
	}
	return architecture, nil
}

func preflightReadinessDisk(ctx context.Context, diskCapacity dockerDiskProbe, tasks []benchmarkPlanTask, keepImages bool) error {
	imageCount := len(tasks)
	if !keepImages && imageCount > 1 {
		imageCount = 1
	}
	return preflightDiskForImages(ctx, diskCapacity, len(tasks), imageCount)
}

func preflightDiskForImages(ctx context.Context, diskCapacity dockerDiskProbe, taskCount, imageCount int) error {
	if taskCount == 0 || imageCount == 0 {
		return nil
	}
	available, err := diskCapacity(ctx)
	if err != nil {
		return fmt.Errorf("determine Docker disk capacity before pulling benchmark images: %w", err)
	}
	required := int64(imageCount) * estimatedTaskImageBytes
	if available < required {
		return fmt.Errorf("insufficient Docker disk for %d benchmark task image(s): need about %s, %s available; reduce the study/task scope, allow automatic image reclamation, or pass --task-concurrency 1", taskCount, formatBytes(required), formatBytes(available))
	}
	return nil
}

func (r taskReadiness) alreadyCertified(repoRoot string, target benchmarkTarget, checkout, task, checksum string) (bool, error) {
	readiness, err := r.load(target.source, checkout, task)
	if err != nil {
		return false, err
	}
	// A durable overlay receipt does not imply its locally built image remains;
	// automatic reclamation commonly removes it. Keep its build capacity in the
	// resource preflight even though its logical identity is reproducible.
	if len(readiness.overlay) > 0 {
		return false, nil
	}
	receipt, identity, err := taskEnvironmentCertificationIdentity(target, readiness, task, checksum)
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(filepath.Join(benchmarkStateRoot(repoRoot, target.source), "environment-certifications", identity+".json")) // #nosec G304 -- content-addressed private state.
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var existing taskReadinessCertification
	return json.Unmarshal(data, &existing) == nil && existing == receipt, nil
}

func detectDockerDiskAvailable(ctx context.Context) (int64, error) {
	if runtime.GOOS == "linux" {
		output, err := exec.CommandContext(ctx, commandDocker, "info", "--format", "{{.DockerRootDir}}").Output()
		if err != nil {
			return 0, err
		}
		var stat syscall.Statfs_t
		if err := syscall.Statfs(string(bytes.TrimSpace(output)), &stat); err != nil {
			return 0, err
		}
		if stat.Bsize <= 0 || stat.Bavail > uint64(math.MaxInt64)/uint64(stat.Bsize) {
			return 0, errors.New("docker filesystem capacity is invalid")
		}
		return int64(stat.Bavail * uint64(stat.Bsize)), nil // #nosec G115 -- the preceding bound proves the product fits int64.
	}
	if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		if err != nil {
			return 0, err
		}
		settingsPath := filepath.Join(home, "Library", "Group Containers", "group.com.docker", "settings-store.json")
		data, err := os.ReadFile(settingsPath) // #nosec G304 -- fixed Docker Desktop settings path.
		if err != nil {
			return 0, err
		}
		var settings dockerDesktopSettings
		if err := json.Unmarshal(data, &settings); err != nil || settings.DiskSizeMiB <= 0 {
			return 0, errors.New("docker Desktop does not report its virtual disk limit")
		}
		rawPath := filepath.Join(home, "Library", "Containers", "com.docker.docker", "Data", "vms", "0", "data", "Docker.raw")
		info, err := os.Stat(rawPath)
		if err != nil {
			return 0, err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, errors.New("docker Desktop virtual disk usage is unavailable")
		}
		available := settings.DiskSizeMiB*(1<<20) - stat.Blocks*512
		if available < 0 {
			available = 0
		}
		return available, nil
	}
	return 0, fmt.Errorf("docker disk capacity detection is unsupported on %s", runtime.GOOS)
}

// TaskImageRetentionPolicy describes whether task images should be retained
// across runs or reclaimed after each task.
type TaskImageRetentionPolicy struct {
	Reclaim        bool
	Forced         bool
	AvailableBytes int64
	RequiredBytes  int64
	HasDiskInfo    bool
}

// ResolveStudyTaskImageRetention automatically keeps task images when Docker
// has at least 80 GiB of free headroom remaining after the study's task images,
// unless forceReclaim is set or disk capacity cannot be checked.
func ResolveStudyTaskImageRetention(ctx context.Context, studyPath string, selectedTasks []string, forceReclaim bool) TaskImageRetentionPolicy {
	return resolveStudyTaskImageRetention(ctx, studyPath, selectedTasks, forceReclaim, detectDockerDiskAvailable)
}

func resolveStudyTaskImageRetention(ctx context.Context, studyPath string, selectedTasks []string, forceReclaim bool, diskCapacity dockerDiskProbe) TaskImageRetentionPolicy {
	if forceReclaim {
		return TaskImageRetentionPolicy{Reclaim: true, Forced: true}
	}
	taskCount := countUniqueNonEmpty(selectedTasks)
	if taskCount == 0 {
		studyTasks, err := StudyTaskIDs(studyPath)
		if err != nil {
			return TaskImageRetentionPolicy{Reclaim: true}
		}
		taskCount = len(studyTasks)
	}
	available, err := diskCapacity(ctx)
	if err != nil {
		return TaskImageRetentionPolicy{Reclaim: true}
	}
	required := taskImageRetentionHeadroomBytes + int64(taskCount)*estimatedTaskImageBytes
	return TaskImageRetentionPolicy{
		Reclaim:        available < required,
		AvailableBytes: available,
		RequiredBytes:  required,
		HasDiskInfo:    true,
	}
}

// FormatTaskImageRetentionSetup formats a concise operator-facing setup line
// describing the resolved task image retention policy.
func FormatTaskImageRetentionSetup(policy TaskImageRetentionPolicy) string {
	switch {
	case policy.Forced:
		return "[setup] Task images: reclaimed after each task (--reclaim-task-images)."
	case !policy.Reclaim:
		return fmt.Sprintf("[setup] Task images: retained across runs for faster re-runs (%s Docker disk available; use --reclaim-task-images to reclaim after each task).", formatBytes(policy.AvailableBytes))
	case policy.HasDiskInfo:
		return fmt.Sprintf("[setup] Task images: reclaimed after each task (%s Docker disk available; need at least %s to retain).", formatBytes(policy.AvailableBytes), formatBytes(policy.RequiredBytes))
	default:
		return "[setup] Task images: reclaimed after each task (Docker disk headroom unavailable)."
	}
}

func countUniqueNonEmpty(items []string) int {
	if len(items) == 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item != "" {
			seen[item] = struct{}{}
		}
	}
	return len(seen)
}

func formatBytes(value int64) string {
	const gib = int64(1 << 30)
	return fmt.Sprintf("%.1f GiB", float64(value)/float64(gib))
}

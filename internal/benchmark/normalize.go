package benchmark

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

var errPierTaskResultAbsent = errors.New("pier task result is absent")

const (
	codexMCPPreflightEvidence       = "codex-mcp-preflight.json"
	antigravityMCPPreflightEvidence = "antigravity-mcp-preflight.json"
	grokMCPPreflightEvidence        = "grok-mcp-preflight.json"
	dispatchOptionsPreflightFile    = "dispatch-options-preflight.json"
	stdoutArtifactExtension         = ".stdout"
	jsonlArtifactExtension          = ".jsonl"
)

type pierTaskResult struct {
	TrialName      string    `json:"trial_name"`
	TaskChecksum   string    `json:"task_checksum"`
	StartedAt      time.Time `json:"started_at"`
	FinishedAt     time.Time `json:"finished_at"`
	AgentExecution *struct {
		StartedAt  time.Time `json:"started_at"`
		FinishedAt time.Time `json:"finished_at"`
	} `json:"agent_execution"`
	VerifierExecution *struct {
		StartedAt  time.Time `json:"started_at"`
		FinishedAt time.Time `json:"finished_at"`
	} `json:"verifier"`
	AgentInfo struct {
		Version   string `json:"version"`
		ModelInfo struct {
			Provider string `json:"provider"`
		} `json:"model_info"`
	} `json:"agent_info"`
	AgentResult struct {
		CostUSD *float64 `json:"cost_usd"`
	} `json:"agent_result"`
	VerifierResult *struct {
		Rewards struct {
			Reward    *float64 `json:"reward"`
			F2PTotal  int      `json:"f2p_total"`
			F2PPassed int      `json:"f2p_passed"`
			F2P       float64  `json:"f2p"`
			Partial   float64  `json:"partial"`
		} `json:"rewards"`
	} `json:"verifier_result"`
	ExceptionInfo json.RawMessage `json:"exception_info"`
}

func normalizePier(stage string, request ExecutionRequest) (AttemptResult, error) {
	raw, err := readPierTaskResult(stage, request)
	if err != nil {
		return AttemptResult{}, err
	}
	provider := raw.AgentInfo.ModelInfo.Provider
	if provider == "" {
		provider = request.Model.Adapter
	}
	clientVersion := request.Model.ProviderClientVersion
	if clientVersion == "" {
		clientVersion = strings.TrimSpace(raw.AgentInfo.Version)
		if clientVersion == "" {
			return AttemptResult{}, fmt.Errorf("historical provider client version is absent from retained Pier evidence")
		}
	}
	result := AttemptResult{
		SchemaVersion: StorageSchemaVersion, EventID: request.EventID,
		Attempt: request.Attempt, Task: request.Task, TaskChecksum: request.TaskChecksum,
		EnvironmentIdentity: request.EnvironmentIdentity,
		StartedAt:           raw.StartedAt, FinishedAt: raw.FinishedAt, Provider: provider,
		PublishedModel: request.Model.PublishedIdentifier,
		RuntimeModel:   request.Model.RuntimeIdentifier, ReasoningEffort: request.Effort,
		ProviderClientVersion: clientVersion,
	}
	if isSWERebenchSource(request.BenchmarkSource) {
		result.BenchmarkSource = BenchmarkSourceSWERebenchV2
	}
	duration := raw.FinishedAt.Sub(raw.StartedAt).Seconds()
	hasException := len(bytes.TrimSpace(raw.ExceptionInfo)) > 0 && !bytes.Equal(bytes.TrimSpace(raw.ExceptionInfo), []byte("null"))
	terminalTimeout := false
	if hasException {
		terminalTimeout, err = terminalVerifierTestTimeout(stage, raw)
		if err != nil {
			return AttemptResult{}, err
		}
		if !terminalTimeout {
			result.Status = statusFailed
			result.Error = string(raw.ExceptionInfo)
			return result, nil
		}
	}
	if !terminalTimeout {
		terminalTimeout, err = internalVerifierTestTimeout(stage)
		if err != nil {
			return AttemptResult{}, err
		}
	}
	result.Status = statusSuccess
	if terminalTimeout {
		result.VerifierOutcome = verifierOutcomeTestTimeout
		f2pTotal, p2pTotal, totalErr := pinnedTaskTestTotals(request)
		if totalErr != nil {
			return AttemptResult{}, totalErr
		}
		result.F2PTotal = f2pTotal
		if isSWERebenchSource(request.BenchmarkSource) {
			result.Resolved = float64Pointer(0)
			result.Reward = 0
			result.P2PTotal = p2pTotal
		}
	} else {
		if raw.VerifierResult == nil {
			return AttemptResult{}, fmt.Errorf("pier result for %s is missing verifier_result", request.Task)
		}
		if isSWERebenchSource(request.BenchmarkSource) {
			if err := populateSWERebenchVerifierScores(stage, raw, &result); err != nil {
				return AttemptResult{}, err
			}
		} else {
			result.F2PPassed = raw.VerifierResult.Rewards.F2PPassed
			result.F2PTotal = raw.VerifierResult.Rewards.F2PTotal
			result.F2PScore = raw.VerifierResult.Rewards.F2P
			result.PartialScore = raw.VerifierResult.Rewards.Partial
			if raw.VerifierResult.Rewards.Reward != nil {
				result.Reward = *raw.VerifierResult.Rewards.Reward
			}
		}
	}
	result.CostUSD = raw.AgentResult.CostUSD
	result.CostKind = costKindProviderReported
	result.DurationSeconds = &duration
	result.InvocationCount = 1

	result.PatchBytes, err = submittedPatchBytes(stage, request)
	if err != nil {
		return AttemptResult{}, err
	}
	result.VerifierBuildFailed, result.BuildErrorExcerpt, err = verifierBuildFailed(stage)
	if err != nil {
		return AttemptResult{}, err
	}
	usedWebSearch := false
	if request.Model.Adapter == adapterCodex || request.Model.Adapter == adapterAntigravity || request.Model.Adapter == adapterGrok || request.Arm == ArmTreatment {
		customRunner := isCustomRunnerRequest(request)
		var costs treatmentCost
		var costErr error
		switch request.Model.Adapter {
		case adapterCodex:
			costs, costErr = codexAttemptCostForMode(stage, customRunner)
			result.CostKind = costKindProviderUsage
			if costs.total.Minimum != costs.total.Maximum {
				result.CostKind += "-range"
			}
		case adapterClaudeCode:
			costs, costErr = treatmentClaudeCostForMode(stage, raw.AgentResult.CostUSD, customRunner)
			result.CostKind = costKindProviderTotal
		case adapterAntigravity, adapterGrok:
			costs, costErr = streamProviderAttemptCostForMode(stage, request.Model.Adapter, request.Model.RuntimeIdentifier, customRunner)
			if costs.providerReported {
				result.CostKind = costKindProviderTotal
			} else {
				result.CostKind = costKindProviderUsage
			}
			if !costs.providerReported && costs.total.Minimum != costs.total.Maximum {
				result.CostKind += "-range"
			}
		default:
			costErr = fmt.Errorf("unsupported treatment cost provider %q", request.Model.Adapter)
		}
		if costErr != nil {
			return AttemptResult{}, costErr
		}
		usedWebSearch = costs.usedWebSearch
		result.CostUSD = float64Pointer(costs.total.Midpoint())
		result.CostMinUSD = float64Pointer(costs.total.Minimum)
		result.CostMaxUSD = float64Pointer(costs.total.Maximum)
		result.CoordinatorCostUSD = float64Pointer(costs.coordinator.Midpoint())
		result.CoordinatorCostMinUSD = float64Pointer(costs.coordinator.Minimum)
		result.CoordinatorCostMaxUSD = float64Pointer(costs.coordinator.Maximum)
		result.ChildCostUSD = float64Pointer(costs.child.Midpoint())
		result.ChildCostMinUSD = float64Pointer(costs.child.Minimum)
		result.ChildCostMaxUSD = float64Pointer(costs.child.Maximum)
		result.InvocationCount = costs.invocations
	}
	result.DispatchConformant, err = dispatchConformance(stage, request)
	if err != nil {
		return AttemptResult{}, err
	}
	if usedWebSearch {
		result.WebSearchUsed = true
		result.DispatchConformant = false
	}
	if err := result.Validate(); err != nil {
		return AttemptResult{}, err
	}
	return result, nil
}

type sweRebenchTestVerdict bool

func (v *sweRebenchTestVerdict) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("SWE-rebench test verdict must be boolean or status string, got null")
	}
	var passed bool
	if err := json.Unmarshal(trimmed, &passed); err == nil {
		*v = sweRebenchTestVerdict(passed)
		return nil
	}
	var status string
	if err := json.Unmarshal(trimmed, &status); err != nil {
		return fmt.Errorf("SWE-rebench test verdict must be boolean or status string, got %s", string(trimmed))
	}
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "PASSED":
		*v = true
		return nil
	case "FAILED", "NOT_FOUND", "SKIPPED", "ERROR":
		*v = false
		return nil
	default:
		return fmt.Errorf("unrecognized SWE-rebench test verdict %q", status)
	}
}

type sweRebenchVerifierReport struct {
	Resolved   *bool                            `json:"resolved"`
	FailToPass map[string]sweRebenchTestVerdict `json:"fail_to_pass"`
	PassToPass map[string]sweRebenchTestVerdict `json:"pass_to_pass"`
}

func populateSWERebenchVerifierScores(stage string, raw pierTaskResult, result *AttemptResult) error {
	if raw.VerifierResult.Rewards.Reward == nil {
		return fmt.Errorf("SWE-rebench verifier result for %s is missing rewards.reward", result.Task)
	}
	reward := *raw.VerifierResult.Rewards.Reward
	if reward != 0 && reward != 1 {
		return fmt.Errorf("SWE-rebench verifier reward for %s must be binary 0 or 1, got %v", result.Task, reward)
	}
	reports, err := stageJobFiles(stage, true, func(path string, entry fs.DirEntry) bool {
		return entry.Name() == "report.json" && parentDirIs(path, executionPhaseVerifier)
	})
	if err != nil {
		return fmt.Errorf("inspect SWE-rebench verifier report for %s: %w", result.Task, err)
	}
	if len(reports) > 1 {
		return fmt.Errorf("SWE-rebench verifier produced %d report.json files for %s; expected at most one", len(reports), result.Task)
	}
	result.Resolved = float64Pointer(reward)
	result.Reward = reward
	if len(reports) == 0 {
		result.PartialScore = reward
		return nil
	}
	data, err := os.ReadFile(reports[0]) // #nosec G304 -- path was discovered below the restricted attempt stage.
	if err != nil {
		return fmt.Errorf("read SWE-rebench verifier report for %s: %w", result.Task, err)
	}
	var report sweRebenchVerifierReport
	if err := json.Unmarshal(data, &report); err != nil {
		return fmt.Errorf("decode SWE-rebench verifier report for %s: %w", result.Task, err)
	}
	if report.Resolved == nil {
		return fmt.Errorf("SWE-rebench verifier report for %s is missing resolved boolean", result.Task)
	}
	if (*report.Resolved && reward != 1) || (!*report.Resolved && reward != 0) {
		return fmt.Errorf("SWE-rebench verifier report resolved=%t disagrees with reward.txt=%v for %s", *report.Resolved, reward, result.Task)
	}
	f2pPassed, f2pTotal := countSWERebenchTestStatuses(report.FailToPass)
	p2pPassed, p2pTotal := countSWERebenchTestStatuses(report.PassToPass)
	result.F2PPassed = f2pPassed
	result.F2PTotal = f2pTotal
	if f2pTotal > 0 {
		result.F2PScore = float64(f2pPassed) / float64(f2pTotal)
	}
	result.P2PPassed = p2pPassed
	result.P2PTotal = p2pTotal
	if total := f2pTotal + p2pTotal; total > 0 {
		result.PartialScore = float64(f2pPassed+p2pPassed) / float64(total)
	} else {
		result.PartialScore = reward
	}
	return nil
}

func countSWERebenchTestStatuses(statuses map[string]sweRebenchTestVerdict) (passed, total int) {
	total = len(statuses)
	for _, ok := range statuses {
		if ok {
			passed++
		}
	}
	return passed, total
}

func readPierTaskResult(stage string, request ExecutionRequest) (pierTaskResult, error) {
	paths, err := stageJobFiles(stage, false, func(path string, entry fs.DirEntry) bool {
		return entry.Name() == "result.json" && !parentDirIs(path, "jobs")
	})
	if err != nil {
		return pierTaskResult{}, fmt.Errorf("find Pier task result: %w", err)
	}
	var matches []pierTaskResult
	for _, path := range paths {
		data, err := os.ReadFile(path) // #nosec G122,G304 -- path was discovered below the restricted attempt stage.
		if err != nil {
			return pierTaskResult{}, err
		}
		var identity struct {
			TaskChecksum string `json:"task_checksum"`
		}
		if err := json.Unmarshal(data, &identity); err != nil {
			return pierTaskResult{}, fmt.Errorf("decode Pier result identity: %w", err)
		}
		if identity.TaskChecksum == "" {
			continue
		}
		expectedChecksum := request.pierTaskChecksum()
		if expectedChecksum == "" || identity.TaskChecksum != expectedChecksum {
			return pierTaskResult{}, fmt.Errorf(
				"pier task checksum %q does not match the pinned %s checksum %q",
				identity.TaskChecksum, request.Task, expectedChecksum,
			)
		}
		var candidate pierTaskResult
		if err := json.Unmarshal(data, &candidate); err != nil {
			return pierTaskResult{}, fmt.Errorf("decode Pier task result: %w", err)
		}
		matches = append(matches, candidate)
	}
	if len(matches) == 0 {
		return pierTaskResult{}, fmt.Errorf("%w: pier produced 0 matching task results for %s; expected one", errPierTaskResultAbsent, request.Task)
	}
	if len(matches) != 1 {
		return pierTaskResult{}, fmt.Errorf("pier produced %d matching task results for %s; expected one", len(matches), request.Task)
	}
	return matches[0], nil
}

func pierTaskResultMissing(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, errPierTaskResultAbsent)
}

func isCustomRunnerRequest(request ExecutionRequest) bool {
	return request.Bundle != nil && request.Bundle.Manifest.Mode == TreatmentCustomRunner
}

func requirePreflightEvidenceFiles(stage string, required ...string) error {
	want := make(map[string]bool, len(required))
	for _, name := range required {
		want[name] = true
	}
	evidence, err := stageJobFiles(stage, false, func(_ string, entry fs.DirEntry) bool {
		return want[entry.Name()]
	})
	if err != nil {
		return fmt.Errorf("inspect runtime preflight evidence: %w", err)
	}
	evidenceCounts := make(map[string]int, len(required))
	for _, path := range evidence {
		evidenceCounts[filepath.Base(path)]++
	}
	for _, name := range required {
		if evidenceCounts[name] != 1 {
			return fmt.Errorf("treatment runtime preflight did not preserve %s", name)
		}
	}
	return nil
}

func validatePierTreatmentPreflight(stage string, request ExecutionRequest) error {
	raw, err := readPierTaskResult(stage, request)
	if err != nil {
		return err
	}
	if string(raw.ExceptionInfo) != "" && string(raw.ExceptionInfo) != "null" {
		return fmt.Errorf("treatment runtime preflight failed: %s", raw.ExceptionInfo)
	}
	if request.Model.Adapter == adapterAntigravity || request.Model.Adapter == adapterGrok {
		if err := validateRemoteModelDiscovery(stage, request.Model); err != nil {
			return err
		}
	}
	if request.Bundle != nil {
		switch request.Bundle.Manifest.Mode {
		case TreatmentInstructionsAndSkills:
			provider, err := benchmarkProvider(request.Model.Adapter)
			if err != nil {
				return err
			}
			if err := requirePreflightEvidenceFiles(stage, provider.PreflightEvidence, dispatchOptionsPreflightFile); err != nil {
				return err
			}
		case TreatmentCustomRunner:
			if err := requirePreflightEvidenceFiles(stage, dispatchOptionsPreflightFile); err != nil {
				return err
			}
		}
	}
	providerSessions, err := stageJobFiles(stage, false, func(path string, _ fs.DirEntry) bool {
		return filepath.Ext(path) == jsonlArtifactExtension &&
			strings.Contains(path, string(filepath.Separator)+"agent"+string(filepath.Separator)+"sessions"+string(filepath.Separator))
	})
	if err != nil {
		return fmt.Errorf("inspect runtime preflight provider sessions: %w", err)
	}
	if len(providerSessions) != 0 {
		return fmt.Errorf("treatment runtime preflight unexpectedly invoked the provider")
	}
	return nil
}

const buildErrorExcerptLines = 20

func validateRemoteModelDiscovery(stage string, model Model) error {
	root, err := os.OpenRoot(filepath.Join(stage, "jobs"))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var matches int
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != "model-discovery.txt" {
			return nil
		}
		matches++
		file, err := root.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		output, err := io.ReadAll(io.LimitReader(file, 2*1024*1024+1))
		if err != nil {
			return err
		}
		models, err := agentoptions.ParseModelCommandOutput(dispatchAgent(model), output)
		if err != nil {
			return err
		}
		if !slices.Contains(models, dispatchModel(model)) {
			return fmt.Errorf("benchmark model %q is not listed by the executing %s harness", dispatchModel(model), dispatchAgent(model))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("benchmark model preflight: %w", err)
	}
	if matches != 1 {
		return fmt.Errorf("benchmark model preflight requires exactly one native model list, found %d", matches)
	}
	return nil
}

func verifierBuildFailed(stage string) (bool, string, error) {
	jobsRoot, err := os.OpenRoot(filepath.Join(stage, "jobs"))
	if err != nil {
		return false, "", fmt.Errorf("open verifier diagnostics root: %w", err)
	}
	defer func() { _ = jobsRoot.Close() }()
	failed, excerpt := false, ""
	err = fs.WalkDir(jobsRoot.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Name() == "build-events.jsonl" {
			data, err := jobsRoot.ReadFile(path)
			if err != nil {
				return err
			}
			if excerpt == "" {
				excerpt = buildErrorExcerpt(data)
			}
			return nil
		}
		if (entry.Name() != verifierTestStdoutFile && entry.Name() != verifierRunLogFile) ||
			filepath.Base(filepath.Dir(path)) != executionPhaseVerifier {
			return nil
		}
		data, err := jobsRoot.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte("[build failed]")) ||
			bytes.Contains(data, []byte(`"FailedBuild"`)) {
			failed = true
		}
		for _, log := range []string{"base-build.log", "new-build.log"} {
			marker := []byte("build failed (see /logs/verifier/" + log + ")")
			if start := bytes.Index(data, marker); start >= 0 {
				failed = true
				if excerpt == "" {
					excerpt = string(bytes.SplitN(data[start:], []byte("\n"), 2)[0])
				}
			}
		}
		return nil
	})
	if err != nil {
		return false, "", fmt.Errorf("inspect verifier build diagnostics: %w", err)
	}
	if !failed {
		return false, "", nil
	}
	return true, excerpt, nil
}

func buildErrorExcerpt(data []byte) string {
	var lines []string
	for _, line := range bytes.Split(data, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"Action":"build-output"`)) {
			continue
		}
		var event struct {
			Output string `json:"Output"`
		}
		if json.Unmarshal(line, &event) != nil {
			continue
		}
		for _, text := range strings.Split(strings.TrimRight(event.Output, "\n"), "\n") {
			if strings.TrimSpace(text) == "" {
				continue
			}
			lines = append(lines, text)
			if len(lines) == buildErrorExcerptLines {
				return strings.Join(lines, "\n")
			}
		}
	}
	return strings.Join(lines, "\n")
}

type dispatchConformanceRecord struct {
	ID              string `json:"id"`
	Agent           string `json:"agent"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort"`
	Role            string `json:"role,omitempty"`
	Mode            string `json:"mode"`
	State           string `json:"state"`
	ParentRunID     string `json:"parent_run_id"`
}

func dispatchConformance(stage string, request ExecutionRequest) (bool, error) {
	if request.Arm != ArmTreatment {
		return true, nil
	}
	if request.Bundle == nil {
		return false, fmt.Errorf("treatment result has no immutable bundle")
	}
	required := append([]string(nil), request.Bundle.Manifest.RequiredRoles...)
	sort.Strings(required)
	if request.Bundle.Manifest.Mode == TreatmentInstructionsAndSkills && len(required) == 0 {
		return true, nil
	}
	paths, err := stageJobFiles(stage, false, isDispatchRecord)
	if err != nil {
		return false, fmt.Errorf("find treatment dispatch-conformance evidence: %w", err)
	}
	if request.Bundle.Manifest.Mode == TreatmentInstructionsOnly {
		return len(paths) == 0 && len(required) == 0, nil
	}
	if request.Bundle.Manifest.Mode == TreatmentCustomRunner {
		return customRunnerDispatchConformance(paths, required, request.Bundle.Manifest.DispatchConfig)
	}
	if request.Bundle.Manifest.Mode != TreatmentInstructionsAndSkills {
		return false, nil
	}
	slots, err := expectedDispatchSlots(required, request.Bundle.Manifest.DispatchConfig)
	if err != nil {
		return false, err
	}
	if len(paths) == 0 {
		return false, nil
	}
	var eligible []dispatchConformanceRecord
	seenIDs := make(map[string]bool, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path) // #nosec G122,G304 -- path was discovered below the restricted attempt stage.
		if err != nil {
			return false, fmt.Errorf("read treatment dispatch evidence: %w", err)
		}
		var record dispatchConformanceRecord
		if err := json.Unmarshal(data, &record); err != nil {
			return false, fmt.Errorf("decode treatment dispatch evidence: %w", err)
		}
		if record.ID == "" || record.State != dispatchRunStateCompleted {
			return false, nil
		}
		if seenIDs[record.ID] {
			return false, fmt.Errorf("treatment dispatch lifecycle %q is duplicated", record.ID)
		}
		seenIDs[record.ID] = true
		if record.Mode != dispatchRunModeFresh || record.ParentRunID != "" {
			continue
		}
		eligible = append(eligible, record)
	}
	used := make([]bool, len(eligible))
	for _, slot := range slots {
		matched := false
		for index, record := range eligible {
			if used[index] || !dispatchRecordMatchesSlot(record, slot) {
				continue
			}
			used[index] = true
			matched = true
			break
		}
		if !matched {
			return false, nil
		}
	}
	return true, nil
}

func dispatchRecordMatchesSlot(record dispatchConformanceRecord, slot dispatchSlot) bool {
	return record.Role == slot.role && record.Agent == slot.target.Agent &&
		record.Model == slot.target.Model && record.ReasoningEffort == slot.target.ReasoningEffort
}

func customRunnerDispatchConformance(paths, required []string, config TreatmentDispatchConfig) (bool, error) {
	if len(required) != 0 || len(paths) == 0 {
		return false, nil
	}
	targets, err := configuredDispatchTargets(config)
	if err != nil {
		return false, err
	}
	seenIDs := make(map[string]bool, len(paths))
	hasFreshTopLevel := false
	for _, path := range paths {
		data, err := os.ReadFile(path) // #nosec G122,G304 -- path was discovered below the restricted attempt stage.
		if err != nil {
			return false, fmt.Errorf("read treatment dispatch evidence: %w", err)
		}
		var record dispatchConformanceRecord
		if err := json.Unmarshal(data, &record); err != nil {
			return false, fmt.Errorf("decode treatment dispatch evidence: %w", err)
		}
		if record.ID == "" || record.State != dispatchRunStateCompleted {
			return false, nil
		}
		if seenIDs[record.ID] {
			return false, fmt.Errorf("treatment dispatch lifecycle %q is duplicated", record.ID)
		}
		seenIDs[record.ID] = true
		if !dispatchRecordMatchesAgent(record, targets) {
			return false, nil
		}
		if (record.Model != "" || record.Mode == dispatchRunModeFresh) && !dispatchRecordMatchesTarget(record, targets) {
			return false, nil
		}
		if record.Model == "" && record.ReasoningEffort != "" && !dispatchRecordMatchesAgentEffort(record, targets) {
			return false, nil
		}
		if record.Mode == dispatchRunModeFresh && record.ParentRunID == "" && dispatchRecordMatchesTarget(record, targets) {
			hasFreshTopLevel = true
		}
	}
	return hasFreshTopLevel, nil
}

func dispatchRecordMatchesAgent(record dispatchConformanceRecord, targets []TreatmentDispatchTarget) bool {
	for _, target := range targets {
		if record.Agent == target.Agent {
			return true
		}
	}
	return false
}

func dispatchRecordMatchesAgentEffort(record dispatchConformanceRecord, targets []TreatmentDispatchTarget) bool {
	for _, target := range targets {
		if record.Agent == target.Agent && record.ReasoningEffort == target.ReasoningEffort {
			return true
		}
	}
	return false
}

func dispatchRecordMatchesTarget(record dispatchConformanceRecord, targets []TreatmentDispatchTarget) bool {
	for _, target := range targets {
		if record.Agent == target.Agent && record.Model == target.Model && record.ReasoningEffort == target.ReasoningEffort {
			return true
		}
	}
	return false
}

func submittedPatchBytes(stage string, request ExecutionRequest) (int64, error) {
	patches, err := stageJobFiles(stage, false, isSubmittedModelPatch)
	if err != nil {
		return 0, fmt.Errorf("find submitted model patch: %w", err)
	}
	if len(patches) != 1 {
		return 0, fmt.Errorf("pier produced %d submitted model patches; expected one", len(patches))
	}
	data, err := os.ReadFile(patches[0]) // #nosec G304 -- path was discovered below the restricted attempt stage.
	if err != nil {
		return 0, fmt.Errorf("read submitted model patch: %w", err)
	}
	// The Pier adapter excludes these repository instructions from every arm.
	strippedInstructions := []string{
		"AGENTS.md", "AGENTS.override.md", "CLAUDE.md", "CLAUDE.local.md",
		".claude/CLAUDE.md", "GEMINI.md", ".github/copilot-instructions.md",
	}
	treatment := request.Arm == ArmTreatment
	if request.recoveryOnly {
		// Recover retained submissions under the contract they ran with.
		adapter, err := embeddedPierAdapterSHA256()
		if err != nil {
			return 0, err
		}
		if request.AdapterSHA256 != adapter {
			strippedInstructions = nil
			if treatment {
				strippedInstructions = []string{"AGENTS.md"}
			}
		}
	}
	for rawLine := range bytes.Lines(data) {
		line := strings.TrimSuffix(string(rawLine), "\n")
		for _, path := range strippedInstructions {
			switch line {
			case "diff --git a/" + path + " b/" + path, "rename from " + path, "rename to " + path, "copy to " + path:
				return 0, fmt.Errorf("submitted model.patch changes stripped repository instruction file %s", path)
			}
		}
		if treatment && (strings.HasPrefix(line, "diff --git a/.agents/") ||
			strings.HasPrefix(line, "diff --git a/.agent-layer/") ||
			strings.HasPrefix(line, "diff --git a/docs/agent-layer/")) {
			return 0, fmt.Errorf("submitted model.patch contains injected treatment file")
		}
	}
	return int64(len(data)), nil
}

type codexSessionUsage struct {
	id               string
	isChild          bool
	isNativeSubagent bool
	parentThreadID   string
	hasCompleteUsage bool
	usedWebSearch    bool
	cost             pricing.CostRange
}

type treatmentCost struct {
	total            pricing.CostRange
	coordinator      pricing.CostRange
	child            pricing.CostRange
	invocations      int
	providerReported bool
	usedWebSearch    bool
}

func codexAttemptCost(stage string) (treatmentCost, error) {
	return codexAttemptCostForMode(stage, false)
}

func codexAttemptCostForMode(stage string, customRunner bool) (treatmentCost, error) {
	table, err := pricing.Load()
	if err != nil {
		return treatmentCost{}, err
	}
	sessions, err := stageJobFiles(stage, false, func(path string, _ fs.DirEntry) bool {
		return filepath.Ext(path) == jsonlArtifactExtension && strings.Contains(filepath.ToSlash(path), "/agent/sessions/")
	})
	if err != nil {
		return treatmentCost{}, fmt.Errorf("find Codex provider sessions: %w", err)
	}
	if len(sessions) == 0 {
		return treatmentCost{}, fmt.Errorf("benchmark attempt has no Codex provider session evidence")
	}
	dispatchSessions, err := dispatchProviderSessions(stage)
	if err != nil {
		return treatmentCost{}, err
	}
	if customRunner && len(dispatchSessions) == 0 {
		return treatmentCost{}, fmt.Errorf("custom-runner benchmark attempt has no Codex dispatch session evidence")
	}
	var result treatmentCost
	sessionIDs := make(map[string]bool, len(sessions))
	parsed := make([]codexSessionUsage, 0, len(sessions))
	for _, path := range sessions {
		usage, err := parseCodexSessionCost(path, table)
		if err != nil {
			return treatmentCost{}, err
		}
		if sessionIDs[usage.id] {
			return treatmentCost{}, fmt.Errorf("codex provider session %q is duplicated", usage.id)
		}
		sessionIDs[usage.id] = true
		parsed = append(parsed, usage)
	}
	verifiedCustomChildren := make(map[string]bool, len(dispatchSessions))
	if customRunner {
		for id := range dispatchSessions {
			verifiedCustomChildren[id] = true
		}
		for changed := true; changed; {
			changed = false
			for _, usage := range parsed {
				if verifiedCustomChildren[usage.id] || !usage.isNativeSubagent || usage.parentThreadID == "" {
					continue
				}
				if verifiedCustomChildren[usage.parentThreadID] {
					verifiedCustomChildren[usage.id] = true
					changed = true
				}
			}
		}
	}
	for _, usage := range parsed {
		if usage.usedWebSearch {
			result.usedWebSearch = true
		}
		if !usage.hasCompleteUsage {
			if !dispatchRecordsProveCallerCancellation(dispatchSessions[usage.id]) {
				return treatmentCost{}, fmt.Errorf(
					"codex session %q has no complete request-level usage and is not proven caller-cancelled before usage",
					usage.id,
				)
			}
			continue
		}
		if len(dispatchSessions[usage.id]) > 0 {
			usage.isChild = true
		}
		if customRunner && !verifiedCustomChildren[usage.id] {
			return treatmentCost{}, fmt.Errorf(
				"custom-runner benchmark attempt has unexpected Codex session %q without a matching dispatch record",
				usage.id,
			)
		}
		result.total.Add(usage.cost)
		if usage.isChild {
			result.child.Add(usage.cost)
		} else {
			result.coordinator.Add(usage.cost)
		}
		result.invocations++
	}
	for id := range dispatchSessions {
		if !sessionIDs[id] {
			return treatmentCost{}, fmt.Errorf(
				"codex dispatch session %q has no captured request-level session evidence",
				id,
			)
		}
	}
	if customRunner && result.invocations == 0 {
		return treatmentCost{}, fmt.Errorf("custom-runner benchmark attempt has no completed Codex child sessions")
	}
	return result, nil
}

func treatmentClaudeCost(stage string, coordinator *float64) (treatmentCost, error) {
	return treatmentClaudeCostForMode(stage, coordinator, false)
}

func treatmentClaudeCostForMode(stage string, coordinator *float64, customRunner bool) (treatmentCost, error) {
	var result treatmentCost
	if !customRunner {
		if coordinator == nil || *coordinator < 0 {
			return treatmentCost{}, fmt.Errorf("claude treatment coordinator cost is unavailable")
		}
		result.coordinator = pricing.CostRange{Minimum: *coordinator, Maximum: *coordinator}
		result.invocations = 1
	}
	dispatchSessions, err := dispatchProviderSessions(stage)
	if err != nil {
		return treatmentCost{}, err
	}
	runToSession, err := dispatchRunToSessionMap(stage)
	if err != nil {
		return treatmentCost{}, err
	}
	if customRunner && len(dispatchSessions) == 0 {
		return treatmentCost{}, fmt.Errorf("claude custom-runner treatment has no completed dispatch sessions")
	}
	paths, err := stageJobFiles(stage, false, func(path string, _ fs.DirEntry) bool {
		return parentDirIs(path, dispatchEvidenceDir) && filepath.Ext(path) == stdoutArtifactExtension
	})
	if err != nil {
		return treatmentCost{}, fmt.Errorf("find Claude dispatch billing evidence: %w", err)
	}
	seenRuns := make(map[string]bool, len(paths))
	seenSessions := make(map[string]bool, len(dispatchSessions))
	for _, path := range paths {
		runID := strings.TrimSuffix(filepath.Base(path), stdoutArtifactExtension)
		sessionID, cost, parseErr := parseClaudeSessionCost(path)
		if parseErr != nil {
			return treatmentCost{}, parseErr
		}
		expectedSessionID, knownRun := runToSession[runID]
		if !knownRun || len(dispatchSessions[sessionID]) == 0 {
			return treatmentCost{}, fmt.Errorf("claude dispatch billing session %q has no matching dispatch record", sessionID)
		}
		if expectedSessionID != sessionID {
			return treatmentCost{}, fmt.Errorf("claude dispatch billing run %q belongs to session %q, but dispatch record expects %q", runID, sessionID, expectedSessionID)
		}
		if seenRuns[runID] {
			return treatmentCost{}, fmt.Errorf("claude dispatch billing run %q is duplicated", runID)
		}
		seenRuns[runID] = true
		seenSessions[sessionID] = true
		result.child.Add(pricing.CostRange{Minimum: cost, Maximum: cost})
		result.invocations++
	}
	requiredSessions := 0
	billedRequiredSessions := 0
	var missingSessions []string
	for sessionID, records := range dispatchSessions {
		if dispatchRecordsProveCallerCancellation(records) {
			continue
		}
		requiredSessions++
		if seenSessions[sessionID] {
			billedRequiredSessions++
		} else {
			missingSessions = append(missingSessions, sessionID)
		}
	}
	if len(missingSessions) > 0 {
		sort.Strings(missingSessions)
		return treatmentCost{}, fmt.Errorf(
			"claude treatment has billing evidence for %d of %d dispatch sessions (missing %q)",
			billedRequiredSessions,
			requiredSessions,
			missingSessions[0],
		)
	}
	if customRunner && len(seenRuns) != len(runToSession) {
		return treatmentCost{}, fmt.Errorf("claude custom-runner treatment has billing evidence for %d of %d dispatch runs", len(seenRuns), len(runToSession))
	}
	if customRunner && result.invocations == 0 {
		return treatmentCost{}, fmt.Errorf("claude custom-runner treatment has no billed child invocations")
	}
	if customRunner {
		candidates, err := stageJobFiles(stage, false, func(path string, entry fs.DirEntry) bool {
			if !entry.Type().IsRegular() {
				return false
			}
			if entry.Name() == "claude-code.txt" && parentDirIs(path, benchmarkAgentDir) {
				return true
			}
			if filepath.Ext(entry.Name()) == jsonlArtifactExtension && filepath.Base(filepath.Dir(filepath.Dir(path))) == "projects" {
				sessionID := strings.TrimSuffix(entry.Name(), jsonlArtifactExtension)
				return len(dispatchSessions[sessionID]) == 0
			}
			return false
		})
		if err != nil {
			return treatmentCost{}, fmt.Errorf("inspect Claude custom-runner session evidence: %w", err)
		}
		for _, path := range candidates {
			if filepath.Ext(path) == jsonlArtifactExtension {
				sidechain, checkErr := isClaudeDispatchedSidechainFile(path, dispatchSessions)
				if checkErr != nil {
					return treatmentCost{}, fmt.Errorf("inspect Claude custom-runner session %s: %w", filepath.Base(path), checkErr)
				}
				if sidechain {
					continue
				}
			}
			return treatmentCost{}, fmt.Errorf("claude custom-runner treatment has unexpected non-dispatch session evidence %s", filepath.Base(path))
		}
	}
	result.total = result.coordinator
	result.total.Add(result.child)
	return result, nil
}

// streamProviderAttemptCost prices the raw, bounded provider streams emitted
// by the custom Pier adapters.  It intentionally does not use a CLI account or
// subscription total: Antigravity reports usage rather than subscription cost,
// and Grok is reconstructed from the provider's request usage records.
func streamProviderAttemptCost(stage, provider, model string) (treatmentCost, error) {
	return streamProviderAttemptCostForMode(stage, provider, model, false)
}

func streamProviderAttemptCostForMode(stage, provider, model string, customRunner bool) (treatmentCost, error) {
	table, err := pricing.Load()
	if err != nil {
		return treatmentCost{}, err
	}
	if !table.Has(provider, model) {
		return treatmentCost{}, fmt.Errorf("%s usage has no pricing for model %q", provider, model)
	}
	dispatch, err := dispatchProviderSessions(stage)
	if err != nil {
		return treatmentCost{}, err
	}
	runToSession, err := dispatchRunToSessionMap(stage)
	if err != nil {
		return treatmentCost{}, err
	}
	var agentLog string
	switch provider {
	case adapterGrok:
		agentLog = "grok.jsonl"
	case adapterAntigravity:
		agentLog = "antigravity.jsonl"
	}
	paths, err := stageJobFiles(stage, false, func(path string, entry fs.DirEntry) bool {
		if agentLog == "" || !entry.Type().IsRegular() {
			return false
		}
		name := entry.Name()
		return (name == agentLog && strings.Contains(filepath.ToSlash(path), "/agent/")) ||
			(filepath.Ext(name) == stdoutArtifactExtension && parentDirIs(path, dispatchEvidenceDir))
	})
	if err != nil {
		return treatmentCost{}, fmt.Errorf("find %s usage evidence: %w", provider, err)
	}
	if len(paths) == 0 {
		return treatmentCost{}, fmt.Errorf("benchmark attempt has no %s provider usage evidence", provider)
	}
	result := treatmentCost{providerReported: provider == adapterGrok}
	type usageEvidence struct {
		usage        []pricing.StreamUsage
		reportedCost *float64
	}
	seen := map[string]usageEvidence{}
	seenDispatchRuns := map[string]usageEvidence{}
	seenDispatchRunIDs := map[string]map[string]bool{}
	coordinatorSessions := 0
	for _, path := range paths {
		isDispatchStdout := parentDirIs(path, dispatchEvidenceDir) && filepath.Ext(path) == stdoutArtifactExtension
		runID := ""
		fallbackID := ""
		if isDispatchStdout {
			runID = strings.TrimSuffix(filepath.Base(path), stdoutArtifactExtension)
			fallbackID = runToSession[runID]
		}
		id, usage, reportedCost, isACP, parseErr := parseStreamProviderUsageWithFallback(path, provider, fallbackID)
		if parseErr != nil {
			return treatmentCost{}, parseErr
		}
		evidence := usageEvidence{usage, reportedCost}
		child := false
		if records, dispatched := dispatch[id]; dispatched {
			if isACP && isDispatchStdout {
				if runID == "" {
					return treatmentCost{}, fmt.Errorf("%s ACP dispatch stream %s is missing a run ID", provider, filepath.Base(path))
				}
				expectedSessionID, knownRun := runToSession[runID]
				if !knownRun {
					return treatmentCost{}, fmt.Errorf("%s ACP dispatch stream %s has no matching dispatch run record", provider, filepath.Base(path))
				}
				if expectedSessionID != id {
					return treatmentCost{}, fmt.Errorf("%s ACP dispatch stream %s belongs to session %q, but run record expects %q", provider, filepath.Base(path), id, expectedSessionID)
				}
				if previous, found := seenDispatchRuns[runID]; found {
					if reflect.DeepEqual(previous, evidence) {
						continue
					}
					return treatmentCost{}, fmt.Errorf("%s ACP dispatch run %q is duplicated with different usage", provider, runID)
				}
				for _, rec := range records {
					if rec.state != dispatchRunStateCompleted {
						return treatmentCost{}, fmt.Errorf("%s dispatch session %q has record in state %q, not completed", provider, id, rec.state)
					}
				}
				seenDispatchRuns[runID] = evidence
				if seenDispatchRunIDs[id] == nil {
					seenDispatchRunIDs[id] = map[string]bool{}
				}
				seenDispatchRunIDs[id][runID] = true
				child = true
			} else {
				if previous, found := seen[id]; found {
					if reflect.DeepEqual(previous, evidence) {
						continue
					}
					return treatmentCost{}, fmt.Errorf("%s provider usage session %q is duplicated with different usage", provider, id)
				}
				seen[id] = evidence
				if len(records) != 1 {
					return treatmentCost{}, fmt.Errorf("%s dispatch session %q has %d records; expected exactly one", provider, id, len(records))
				}
				if records[0].state != dispatchRunStateCompleted {
					return treatmentCost{}, fmt.Errorf("%s dispatch session %q is %q, not completed", provider, id, records[0].state)
				}
				child = true
			}
		} else {
			if isACP && isDispatchStdout {
				if expectedSessionID, knownRun := runToSession[runID]; knownRun && expectedSessionID != id {
					return treatmentCost{}, fmt.Errorf("%s ACP dispatch stream %s belongs to session %q, but run record expects %q", provider, filepath.Base(path), id, expectedSessionID)
				}
			}
			if previous, found := seen[id]; found {
				// Pier can preserve a coordinator stream in its native location and
				// copy the same artifact as <run-id>.stdout. Identical evidence is one
				// session, while divergent evidence is an attribution failure.
				if reflect.DeepEqual(previous, evidence) {
					continue
				}
				return treatmentCost{}, fmt.Errorf("%s provider usage session %q is duplicated with different usage", provider, id)
			}
			seen[id] = evidence
			coordinatorSessions++
		}
		if reportedCost != nil {
			if *reportedCost < 0 || math.IsNaN(*reportedCost) || math.IsInf(*reportedCost, 0) {
				return treatmentCost{}, fmt.Errorf("%s provider usage %q has invalid reported cost", provider, id)
			}
			cost := pricing.CostRange{Minimum: *reportedCost, Maximum: *reportedCost}
			result.total.Add(cost)
			if child {
				result.child.Add(cost)
			} else {
				result.coordinator.Add(cost)
			}
			result.invocations += len(usage)
			continue
		}
		result.providerReported = false
		for _, item := range usage {
			cost, priceErr := table.PriceStream(filepath.Base(path), provider, model, item)
			if priceErr != nil {
				return treatmentCost{}, priceErr
			}
			result.total.Add(cost)
			if child {
				result.child.Add(cost)
			} else {
				result.coordinator.Add(cost)
			}
			result.invocations++
		}
	}
	for id, records := range dispatch {
		if seenRuns := seenDispatchRunIDs[id]; len(seenRuns) > 0 {
			for runID, sessionID := range runToSession {
				if sessionID == id && !seenRuns[runID] {
					return treatmentCost{}, fmt.Errorf("%s dispatch session %q is missing captured ACP stream for run %q", provider, id, runID)
				}
			}
			if len(seenRuns) != len(records) {
				return treatmentCost{}, fmt.Errorf("%s dispatch session %q has %d completed records for %d captured ACP streams", provider, id, len(records), len(seenRuns))
			}
			continue
		}
		if _, found := seen[id]; !found {
			return treatmentCost{}, fmt.Errorf("%s dispatch session %q has no captured provider usage evidence", provider, id)
		}
	}
	if customRunner {
		if coordinatorSessions != 0 {
			return treatmentCost{}, fmt.Errorf("custom-runner benchmark attempt has %d %s coordinator usage sessions; expected zero", coordinatorSessions, provider)
		}
		if len(dispatch) == 0 {
			return treatmentCost{}, fmt.Errorf("custom-runner benchmark attempt has no completed %s dispatch sessions", provider)
		}
	} else if coordinatorSessions != 1 {
		return treatmentCost{}, fmt.Errorf("benchmark attempt has %d %s coordinator usage sessions; expected exactly one", coordinatorSessions, provider)
	}
	if result.invocations == 0 {
		return treatmentCost{}, fmt.Errorf("benchmark attempt has no priced %s requests", provider)
	}
	return result, nil
}

func parseStreamProviderUsage(path, provider string) (string, []pricing.StreamUsage, *float64, error) {
	id, usage, cost, _, err := parseStreamProviderUsageWithFallback(path, provider, "")
	return id, usage, cost, err
}

func parseStreamProviderUsageWithFallback(path, provider, fallbackSessionID string) (string, []pricing.StreamUsage, *float64, bool, error) {
	file, err := os.Open(path) // #nosec G304 -- path is discovered inside the restricted stage.
	if err != nil {
		return "", nil, nil, false, err
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var id string
	var usage []pricing.StreamUsage
	var reportedCost *float64
	isACP := false
	terminals := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var event struct {
			JSONRPC        string              `json:"jsonrpc"`
			Event          string              `json:"event"`
			Type           string              `json:"type"`
			SessionID      string              `json:"sessionId"`
			SessionIDSnake string              `json:"session_id"`
			StopReason     string              `json:"stopReason"`
			TotalCostUSD   *float64            `json:"total_cost_usd"`
			Usage          pricing.StreamUsage `json:"usage"`
			Result         struct {
				SessionID      string          `json:"sessionId"`
				ConversationID string          `json:"conversation_id"`
				Status         string          `json:"status"`
				StopReason     string          `json:"stopReason"`
				Usage          json.RawMessage `json:"usage"`
				Meta           struct {
					SessionID string           `json:"sessionId"`
					Usage     pricing.ACPUsage `json:"usage"`
				} `json:"_meta"`
			} `json:"result"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			return "", nil, nil, false, fmt.Errorf("decode %s usage %s: %w", provider, filepath.Base(path), err)
		}
		if event.JSONRPC == "2.0" {
			isACP = true
			if event.Result.SessionID != "" && id == "" {
				id = event.Result.SessionID
			}
			if event.Result.Meta.SessionID != "" && id == "" {
				id = event.Result.Meta.SessionID
			}
			if event.Result.StopReason != "" {
				if event.Result.StopReason != "end_turn" {
					return "", nil, nil, true, fmt.Errorf("%s usage %s ended with %q", provider, filepath.Base(path), event.Result.StopReason)
				}
				terminals++
				meta := event.Result.Meta.Usage
				var direct pricing.ACPUsage
				if len(event.Result.Usage) > 0 {
					if err := json.Unmarshal(event.Result.Usage, &direct); err != nil {
						return "", nil, nil, true, fmt.Errorf("decode %s usage %s: %w", provider, filepath.Base(path), err)
					}
				}
				reportedCost = meta.ReportedCost()
				if reportedCost == nil {
					reportedCost = direct.ReportedCost()
				}
				// Historical non-meta ACP responses prefer the protocol's
				// cachedWriteTokens and thoughtTokens names.
				direct.CacheCreationTokens, direct.CachedWriteTokens = direct.CachedWriteTokens, direct.CacheCreationTokens
				direct.ReasoningTokens, direct.ThoughtTokens = direct.ThoughtTokens, direct.ReasoningTokens
				tokens := meta.StreamUsage(provider).WithFallback(direct.StreamUsage(provider))
				if tokens.InputTokens != nil || reportedCost != nil {
					usage = append(usage, tokens)
				}
			}
			continue
		}
		switch provider {
		case adapterGrok:
			if terminals > 0 {
				return "", nil, nil, false, fmt.Errorf("grok usage %s has records after the terminal end event", filepath.Base(path))
			}
			if event.Type == "usage" {
				usage = append(usage, event.Usage)
			}
			if event.Type == "end" {
				terminals++
				reportedCost = event.TotalCostUSD
				id = event.SessionID
				if id == "" {
					id = event.SessionIDSnake
				}
				if event.StopReason != "end_turn" {
					return "", nil, nil, false, fmt.Errorf("grok usage %s ended with %q", filepath.Base(path), event.StopReason)
				}
			}
		case adapterAntigravity:
			if event.Event == "result" {
				terminals++
				id = event.Result.ConversationID
				if event.Result.Status != "SUCCESS" {
					return "", nil, nil, false, fmt.Errorf("antigravity usage %s ended with %q", filepath.Base(path), event.Result.Status)
				}
				var legacy struct {
					InputTokens     *int `json:"input_tokens"`
					OutputTokens    *int `json:"output_tokens"`
					ThinkingTokens  *int `json:"thinking_tokens"`
					CacheReadTokens *int `json:"cache_read_tokens"`
				}
				if len(event.Result.Usage) > 0 {
					if err := json.Unmarshal(event.Result.Usage, &legacy); err != nil {
						return "", nil, nil, false, fmt.Errorf("decode %s usage %s: %w", provider, filepath.Base(path), err)
					}
				}
				usage = append(usage, pricing.StreamUsage{
					InputTokens:            legacy.InputTokens,
					OutputTokens:           legacy.OutputTokens,
					CacheReadInputTokens:   legacy.CacheReadTokens,
					CacheCreationTokens:    new(0),
					InputIncludesCacheRead: true,
					ReasoningTokens:        legacy.ThinkingTokens,
				})
			}
		default:
			return "", nil, nil, false, fmt.Errorf("unsupported stream cost provider %q", provider)
		}
	}
	if err := scanner.Err(); err != nil {
		return "", nil, nil, isACP, err
	}
	if id == "" {
		id = fallbackSessionID
	}
	if terminals != 1 || id == "" || len(usage) == 0 {
		return "", nil, nil, isACP, fmt.Errorf("%s usage %s has no single successful terminal event with usage", provider, filepath.Base(path))
	}
	return id, usage, reportedCost, isACP, nil
}

func parseClaudeSessionCost(path string) (string, float64, error) {
	file, err := os.Open(path) // #nosec G304 -- path was discovered below the restricted attempt stage.
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = file.Close() }()
	var sessionID string
	var totalCost *float64
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var event struct {
			Type         string   `json:"type"`
			SessionID    string   `json:"session_id"`
			TotalCostUSD *float64 `json:"total_cost_usd"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return "", 0, fmt.Errorf("decode Claude billing evidence %s: %w", filepath.Base(path), err)
		}
		if event.Type != "result" {
			continue
		}
		if sessionID != "" {
			return "", 0, fmt.Errorf("claude billing evidence %s has multiple terminal results", filepath.Base(path))
		}
		sessionID, totalCost = event.SessionID, event.TotalCostUSD
	}
	if err := scanner.Err(); err != nil {
		return "", 0, err
	}
	if sessionID == "" || totalCost == nil || *totalCost < 0 {
		return "", 0, fmt.Errorf("claude billing evidence %s has no complete terminal cost", filepath.Base(path))
	}
	return sessionID, *totalCost, nil
}

func pricingRequired(provider string) bool {
	switch provider {
	case adapterCodex, adapterGrok, adapterAntigravity:
		return true
	default:
		return false
	}
}

func validatePricingModel(table pricing.Table, provider, model string) error {
	if !pricingRequired(provider) {
		return nil
	}
	if !table.Has(provider, model) {
		return fmt.Errorf("missing pricing for %s model %q in internal/pricing/pricing.yaml", provider, model)
	}
	return nil
}

func validateStudyPricing(prepared preparedStudy) error {
	table, err := pricing.Load()
	if err != nil {
		return err
	}
	for _, experiment := range prepared.experiments {
		if err := validatePricingModel(table, experiment.model.Adapter, experiment.model.RuntimeIdentifier); err != nil {
			return fmt.Errorf("benchmark experiment %q: %w", experiment.Name, err)
		}
	}
	return nil
}

type dispatchProviderSession struct {
	state          string
	terminalReason string
}

func dispatchProviderSessions(stage string) (map[string][]dispatchProviderSession, error) {
	sessions := make(map[string][]dispatchProviderSession)
	err := walkStageJobFiles(stage, false, func(path string, entry fs.DirEntry) error {
		if !isDispatchRecord(path, entry) {
			return nil
		}
		data, err := os.ReadFile(path) // #nosec G122,G304 -- path was discovered below the restricted attempt stage.
		if err != nil {
			return err
		}
		var record struct {
			ProviderSessionID string `json:"provider_session_id"`
			State             string `json:"state"`
			TerminalReason    string `json:"terminal_reason"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			return err
		}
		if record.ProviderSessionID == "" {
			return nil
		}
		sessions[record.ProviderSessionID] = append(sessions[record.ProviderSessionID], dispatchProviderSession{
			state:          record.State,
			terminalReason: record.TerminalReason,
		})
		return nil
	})
	return sessions, err
}

func dispatchRunToSessionMap(stage string) (map[string]string, error) {
	mapping := make(map[string]string)
	err := walkStageJobFiles(stage, false, func(path string, entry fs.DirEntry) error {
		if !isDispatchRecord(path, entry) {
			return nil
		}
		data, err := os.ReadFile(path) // #nosec G122,G304 -- path was discovered below the restricted attempt stage.
		if err != nil {
			return err
		}
		var record struct {
			ID                string `json:"id"`
			ProviderSessionID string `json:"provider_session_id"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			return err
		}
		if record.ProviderSessionID == "" {
			return nil
		}
		runID := record.ID
		if runID == "" {
			runID = strings.TrimSuffix(entry.Name(), ".json")
		}
		mapping[runID] = record.ProviderSessionID
		return nil
	})
	return mapping, err
}

// isClaudeDispatchedSidechainFile reports whether a top-level Claude project
// transcript whose filename stem is not a dispatched session ID is a genuine
// sidechain subagent log whose events belong exclusively to a dispatched parent
// session.
func isClaudeDispatchedSidechainFile(path string, dispatchSessions map[string][]dispatchProviderSession) (bool, error) {
	file, err := os.Open(path) // #nosec G304 -- path was discovered below the restricted attempt stage.
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	matchedParent := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var event struct {
			Type        string          `json:"type"`
			SessionID   string          `json:"sessionId"`
			IsSidechain *bool           `json:"isSidechain"`
			Message     json.RawMessage `json:"message"`
			Usage       json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			return false, nil
		}
		// Allow pure Claude metadata snapshot/summary records only when they
		// carry neither session identity nor message/usage payloads.
		if (event.Type == "summary" || event.Type == "file-history-snapshot") &&
			event.SessionID == "" && event.IsSidechain == nil && len(event.Message) == 0 && len(event.Usage) == 0 {
			continue
		}
		if event.IsSidechain == nil || !*event.IsSidechain || event.SessionID == "" || len(dispatchSessions[event.SessionID]) == 0 {
			return false, nil
		}
		matchedParent = true
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	return matchedParent, nil
}

func isDispatchPreflightEvidence(name string) bool {
	switch name {
	case codexMCPPreflightEvidence, antigravityMCPPreflightEvidence, grokMCPPreflightEvidence, dispatchOptionsPreflightFile:
		return true
	default:
		return false
	}
}

func dispatchRecordsProveCallerCancellation(records []dispatchProviderSession) bool {
	if len(records) == 0 {
		return false
	}
	for _, record := range records {
		if record.state != "cancelled" || record.terminalReason != "cancelled by caller" {
			return false
		}
	}
	return true
}

func parseCodexSessionCost(path string, table pricing.Table) (codexSessionUsage, error) {
	file, err := os.Open(path) // #nosec G304 -- path was discovered below the restricted attempt stage.
	if err != nil {
		return codexSessionUsage{}, err
	}
	defer func() { _ = file.Close() }()
	var result codexSessionUsage
	model := ""
	seen := make(map[[2]int]bool)
	var cost pricing.CodexCost
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var event struct {
			Type    string `json:"type"`
			Payload struct {
				ID     string                   `json:"id"`
				Source any                      `json:"source"`
				Model  string                   `json:"model"`
				Type   string                   `json:"type"`
				Name   string                   `json:"name"`
				Item   json.RawMessage          `json:"item"`
				Info   *pricing.CodexTokenCount `json:"info"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			// Codex can leave an interrupted response-item append before writing
			// the complete replacement event. Response items never carry billing
			// identity or token usage, so their malformed copies are irrelevant to
			// cost reconstruction. Billing-bearing event types remain strict.
			if bytes.Contains(scanner.Bytes(), []byte(`"type":"response_item"`)) {
				continue
			}
			return codexSessionUsage{}, fmt.Errorf("decode codex session %s: %w", filepath.Base(path), err)
		}
		if codexEventUsedWebSearch(event.Type, event.Payload.Type, event.Payload.Name, event.Payload.Item) {
			result.usedWebSearch = true
		}
		switch event.Type {
		case "session_meta":
			if result.id == "" {
				result.id = event.Payload.ID
				source, _ := event.Payload.Source.(map[string]any)
				if subagent, ok := source["subagent"].(map[string]any); ok {
					if spawn, ok := subagent["thread_spawn"].(map[string]any); ok {
						result.isChild = true
						result.isNativeSubagent = true
						if parentID, ok := spawn["parent_thread_id"].(string); ok {
							result.parentThreadID = parentID
						}
					} else if _, ok := subagent["thread_spawn"]; ok {
						result.isChild = true
						result.isNativeSubagent = true
					}
				}
			}
		case "turn_context":
			model = event.Payload.Model
		case "event_msg":
			if event.Payload.Type != "token_count" {
				continue
			}
			if event.Payload.Info == nil {
				continue
			}
			if event.Payload.Info.Last == nil || event.Payload.Info.Total == nil {
				return codexSessionUsage{}, fmt.Errorf("codex session %s has incomplete request-level token usage", filepath.Base(path))
			}
			last, cumulative := *event.Payload.Info.Last, *event.Payload.Info.Total
			signature := cumulative.RequestKey()
			if seen[signature] {
				continue
			}
			seen[signature] = true
			if err := cost.AddRequest(table, filepath.Base(path), model, last); err != nil {
				return codexSessionUsage{}, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return codexSessionUsage{}, err
	}
	if result.id == "" {
		return codexSessionUsage{}, fmt.Errorf("codex session %s has incomplete identity or billing evidence", filepath.Base(path))
	}
	result.hasCompleteUsage = len(seen) > 0
	result.cost = cost.Range()
	return result, nil
}

const codexWebSearchToolName = "web_search"

// codexEventUsedWebSearch detects recorded server-side Codex web search tool
// executions across direct Responses API items, function/custom tool calls, and
// completed web.search extension items (emitted for code-mode tools.web__run).
func codexEventUsedWebSearch(eventType, payloadType, toolName string, rawItem json.RawMessage) bool {
	switch eventType {
	case "response_item":
		switch payloadType {
		case "web_search_call", codexWebSearchToolName:
			return true
		case "function_call", "custom_tool_call":
			return toolName == codexWebSearchToolName || strings.HasPrefix(toolName, "web__")
		}
	case "event_msg":
		switch payloadType {
		case "web_search_begin", "web_search_end":
			return true
		case "item_completed":
			if len(rawItem) > 0 {
				var item struct {
					Type string `json:"type"`
					Kind string `json:"kind"`
				}
				if json.Unmarshal(rawItem, &item) == nil {
					return item.Type == codexWebSearchToolName || (item.Type == "Extension" && item.Kind == "web.search")
				}
			}
		}
	}
	return false
}

func float64Pointer(value float64) *float64 { return &value }

package benchmark

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

var errProviderCapacity = errors.New("provider model is at capacity")

const providerCapacityMessage = "Selected model is at capacity. Please try a different model."

const (
	benchmarkDockerCleanupTimeout = 3 * time.Minute
	codexLoginStatusCheck         = "codex login status"
	codexAuthMethodChatGPT        = "chatgpt"
	codexAuthMethodAPIKey         = "api_key"
	platformDarwin                = "darwin"
	platformLinux                 = "linux"
	dockerFormatFlag              = "--format"
	dockerForceFlag               = "--force"
	dockerImageResource           = "image"
	dockerNetworkResource         = "network"
	dockerVolumeResource          = "volume"
	commandRun                    = "run"
	booleanTrue                   = "true"
	// These formats print one resource identity and its Compose project label
	// per line. Docker expands the literal \t escape itself. Containers and
	// networks are addressed by ID; volumes are addressed by name.
	dockerComposeOwnershipIDFormat   = `{{.ID}}\t{{.Label "com.docker.compose.project"}}`
	dockerComposeOwnershipNameFormat = `{{.Name}}\t{{.Label "com.docker.compose.project"}}`
)

var (
	dockerResourceIDPattern  = regexp.MustCompile(`^[a-f0-9]{12,64}$`)
	dockerVolumeNamePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]+$`)
	dockerImageIDPattern     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	dockerImageSuffixPattern = regexp.MustCompile(`^[a-z0-9_.-]*$`)
)

type parsedSelection struct {
	model  Model
	effort string
}

// taskExecutor is the package-internal testable boundary around one paid task execution.
type taskExecutor interface {
	Execute(context.Context, ExecutionRequest) (AttemptResult, error)
}

// ExecutionRequest identifies one plan-selected repetition and its evidence
// destination.
type ExecutionRequest struct {
	RepoRoot               string
	EvidenceDir            string
	EventID                string
	Attempt                int
	Task                   string
	BenchmarkSource        string
	Dataset                string
	Experiment             string
	Model                  Model
	Effort                 string
	Arm                    string
	Bundle                 *TreatmentBundle
	TaskChecksum           string
	EnvironmentIdentity    string
	AgentTimeoutMultiplier float64
	AdapterSHA256          string
	PreflightOnly          bool
	// ResumeFailedInfrastructure is set only by the study scheduler for a new
	// user-authorized benchmark invocation. It permits a fresh event after an
	// earlier immutable infrastructure-failure receipt; it never retries a cell
	// within the failed invocation.
	ResumeFailedInfrastructure bool
	datasets                   *pinnedDatasets
	resumedFailedEventIDs      []string
	antigravityCredentialsPath string
	artifactSecrets            [][]byte
	executionCheckpointed      bool
	requireSubmissionDigest    bool
	recoveryOnly               bool
	verifierReplay             bool
	expectedPierTaskChecksum   string
	OnProgress                 func(ExecutionProgress)
}

func preflight(selections []parsedSelection) error {
	for _, command := range []string{commandGit, commandDocker, commandUVX} {
		if _, err := exec.LookPath(command); err != nil {
			return fmt.Errorf("benchmark prerequisite %s is unavailable: %w", command, err)
		}
	}
	for _, selection := range selections {
		provider, err := benchmarkProvider(selection.model.Adapter)
		if err != nil {
			return err
		}
		if _, err := exec.LookPath(provider.Binary); err != nil {
			return fmt.Errorf("benchmark provider client %s is unavailable: %w", provider.Binary, err)
		}
	}
	command := exec.CommandContext(context.Background(), commandDocker, "info", "--format", "{{.ServerVersion}}") // #nosec G204 -- fixed read-only prerequisite check.
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("benchmark Docker daemon is unavailable: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if strings.TrimSpace(string(output)) == "" {
		return errors.New("benchmark Docker daemon did not report a server version")
	}
	return nil
}

func verifyPinnedPier(ctx context.Context) error {
	command := exec.CommandContext(ctx, commandUVX, "--from", "datacurve-pier=="+PierVersion, "pier", "--version") // #nosec G204 -- package and arguments are pinned.
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("verify pinned Pier %s: %w: %s", PierVersion, err, strings.TrimSpace(string(output)))
	}
	return nil
}

// benchmarkAuthentication holds the host settings for one credential lookup or
// authentication preflight, so changing them cannot affect another run.
type benchmarkAuthentication struct {
	hostOS         string
	keyringCommand func(context.Context, string, ...string) *exec.Cmd
	timeout        time.Duration // Bounds each keyring lookup and Codex login check.
}

func defaultBenchmarkAuthentication() benchmarkAuthentication {
	return benchmarkAuthentication{
		hostOS:         runtime.GOOS,
		keyringCommand: exec.CommandContext,
		timeout:        15 * time.Second,
	}
}

func validateAuthentication(ctx context.Context, repoRoot string, selections []parsedSelection) (map[string]AuthenticationPreflight, error) {
	return defaultBenchmarkAuthentication().validate(ctx, repoRoot, selections)
}

func (authentication benchmarkAuthentication) validate(ctx context.Context, repoRoot string, selections []parsedSelection) (map[string]AuthenticationPreflight, error) {
	evidence := make(map[string]AuthenticationPreflight)
	for _, selection := range selections {
		adapter := selection.model.Adapter
		if _, ok := evidence[adapter]; ok {
			continue
		}
		item, err := authentication.validateProvider(ctx, repoRoot, adapter)
		if err != nil {
			return nil, err
		}
		evidence[adapter] = item
	}
	return evidence, nil
}

func (authentication benchmarkAuthentication) validateProvider(ctx context.Context, repoRoot, adapter string) (AuthenticationPreflight, error) {
	provider, err := benchmarkProvider(adapter)
	if err != nil {
		return AuthenticationPreflight{}, err
	}
	if adapter == adapterAntigravity {
		if _, err := authentication.antigravityOAuthCredential(ctx, repoRoot); err != nil {
			return AuthenticationPreflight{}, err
		}
		return AuthenticationPreflight{Provider: adapterAntigravity, Check: authCheckOAuthProfilePresence, AuthenticationMethod: authMethodGoogleOAuth, VerifiedAt: time.Now().UTC()}, nil
	}
	if err := requireJSONCredentialFile(filepath.Join(repoRoot, provider.CredentialPath), provider.DispatchAgent); err != nil {
		return AuthenticationPreflight{}, err
	}
	if adapter == adapterClaudeCode {
		return AuthenticationPreflight{}, fmt.Errorf("%s authentication cannot be validated before task setup because no available non-billing command verifies the copied OAuth token", provider.DispatchAgent)
	}
	if adapter == adapterGrok {
		// Grok has no trustworthy non-billing validity command. Presence proves
		// only that the minimal boundary exists; a rejected token is immutable
		// runtime infrastructure evidence rather than a reason to guess.
		return AuthenticationPreflight{Provider: adapterGrok, Check: authCheckJSONFilePresence, AuthenticationMethod: authMethodJSONFile, VerifiedAt: time.Now().UTC()}, nil
	}
	return authentication.validateCodexLoginStatus(ctx, repoRoot)
}

func requireJSONCredentialFile(path, provider string) error {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%s authentication must be a non-empty JSON file at %s", provider, path)
	}
	data, err := os.ReadFile(path) // #nosec G304 -- provider determines a fixed repo-local path.
	if err != nil {
		return fmt.Errorf("read %s authentication: %w", provider, err)
	}
	if len(bytes.TrimSpace(data)) == 0 || !json.Valid(data) {
		return fmt.Errorf("%s authentication at %s must be non-empty JSON", provider, path)
	}
	return nil
}

func (authentication benchmarkAuthentication) validateCodexLoginStatus(ctx context.Context, repoRoot string) (AuthenticationPreflight, error) {
	ctx, cancel := context.WithTimeout(ctx, authentication.timeout)
	defer cancel()
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	command := exec.Command(adapterCodex, "login", "status") // #nosec G204 -- provider binary name and arguments are fixed.
	command.Env = replaceEnvValue(os.Environ(), "CODEX_HOME", filepath.Join(repoRoot, ".codex"))
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err := ownedprocess.Run(ctx, command); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return AuthenticationPreflight{}, errors.New("codex authentication status timed out")
		}
		if ctx.Err() != nil {
			return AuthenticationPreflight{}, errors.New("codex authentication status canceled")
		}
		// A host cleanup failure says nothing about the login. Its error holds
		// only process state, never Codex output.
		var cleanupErr *ownedprocess.CleanupError
		if errors.As(err, &cleanupErr) {
			return AuthenticationPreflight{}, fmt.Errorf("codex authentication status: %w", cleanupErr)
		}
		return AuthenticationPreflight{}, errors.New("codex authentication status command failed")
	}
	method, ok := parseCodexLoginStatus(output.Bytes())
	if !ok {
		return AuthenticationPreflight{}, errors.New("codex authentication status was unrecognized")
	}
	return AuthenticationPreflight{
		Provider:             adapterCodex,
		Check:                codexLoginStatusCheck,
		AuthenticationMethod: method,
		VerifiedAt:           time.Now().UTC(),
	}, nil
}

type codexLoginStatusMethod struct {
	match      string
	prefix     bool
	normalized string
}

var codexLoginStatusAllowlist = []codexLoginStatusMethod{
	{match: "Logged in using ChatGPT", normalized: codexAuthMethodChatGPT},
	{match: "Logged in using an API key", prefix: true, normalized: codexAuthMethodAPIKey},
	{match: "Logged in using workload identity", normalized: "workload_identity"},
	{match: "Logged in using access token", normalized: "access_token"},
	{match: "Logged in using personal access token", normalized: "personal_access_token"},
	{match: "Logged in using Amazon Bedrock API key", normalized: "amazon_bedrock_api_key"},
}

func parseCodexLoginStatus(output []byte) (string, bool) {
	method := ""
	found := false
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		normalized, ok := matchCodexLoginStatusLine(line)
		if !ok {
			return "", false
		}
		if found {
			return "", false
		}
		found, method = true, normalized
	}
	return method, found
}

func matchCodexLoginStatusLine(line string) (string, bool) {
	for _, item := range codexLoginStatusAllowlist {
		if item.prefix {
			if line == item.match || strings.HasPrefix(line, item.match+" - ") {
				return item.normalized, true
			}
			continue
		}
		if line == item.match {
			return item.normalized, true
		}
	}
	return "", false
}

func replaceEnvValue(env []string, key, value string) []string {
	prefix := key + "="
	replaced := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			replaced = append(replaced, entry)
		}
	}
	return append(replaced, prefix+value)
}

// pierAgentFailureTypes are the Pier exceptions recorded for agent-phase failures.
var pierAgentFailureTypes = []string{
	"AgentSetupTimeoutError", "AgentTimeoutError", "EnvironmentStartTimeoutError", "NonZeroAgentExitCodeError",
}

func (request ExecutionRequest) pinnedDatasets() pinnedDatasets {
	if request.datasets != nil {
		return *request.datasets
	}
	return defaultPinnedDatasets()
}

// PierExecutor invokes the pinned official Pier adapter once.
// The zero value uses the host OS and Docker CLI for cleanup.
type PierExecutor struct {
	hostOS    string
	runDocker func(context.Context, ...string) ([]byte, error)
}

// Preflight executes the real Pier container and treatment setup without
// invoking the provider model.
func (executor PierExecutor) Preflight(ctx context.Context, request ExecutionRequest) error {
	request.PreflightOnly = true
	_, err := executor.Execute(ctx, request)
	return err
}

// Execute runs one task and promotes sanitized evidence before returning.
func (executor PierExecutor) Execute(ctx context.Context, request ExecutionRequest) (result AttemptResult, returnErr error) {
	if request.RepoRoot == "" || request.EvidenceDir == "" || request.EventID == "" ||
		request.Attempt < 1 || !validTaskName(request.BenchmarkSource, request.Task) ||
		(request.Arm != ArmBaseline && request.Arm != ArmTreatment) {
		return AttemptResult{}, fmt.Errorf("invalid Pier execution request")
	}
	if !request.PreflightOnly {
		if checkpoint, found, err := matchingPierExecutionCheckpoint(request); err != nil {
			return AttemptResult{}, err
		} else if found {
			replayRequest := request
			replayRequest.EventID = checkpoint.EventID
			return executor.replayVerifier(ctx, replayRequest, checkpoint)
		}
		if recovered, found, err := executor.recoverCompletedPierExecution(request); err != nil {
			return AttemptResult{}, err
		} else if found {
			return recovered, nil
		}
		if request.ResumeFailedInfrastructure {
			resumed, err := failedPierExecutionIDs(request)
			if err != nil {
				return AttemptResult{}, err
			}
			request.resumedFailedEventIDs = resumed
		}
	}
	if request.Model.Adapter == adapterGrok && !request.PreflightOnly {
		if err := validateGrokPaidCredentialLifetime(request.RepoRoot, time.Now().UTC()); err != nil {
			return AttemptResult{}, err
		}
	}
	checkout, err := request.pinnedDatasets().ensurePinnedTaskRoot(ctx, request.RepoRoot, request.BenchmarkSource, request.Dataset)
	if err != nil {
		return AttemptResult{}, err
	}
	stageRoot := filepath.Join(request.RepoRoot, projectpaths.Working)
	if err := os.MkdirAll(stageRoot, 0o700); err != nil {
		return AttemptResult{}, fmt.Errorf("create benchmark staging root: %w", err)
	}
	stage, err := os.MkdirTemp(stageRoot, "benchmark-"+request.EventID+"-")
	if err != nil {
		return AttemptResult{}, fmt.Errorf("create restricted benchmark staging directory: %w", err)
	}
	paidExecutionStarted := false
	durableExecution := false
	defer func() {
		if request.PreflightOnly || !paidExecutionStarted || durableExecution {
			_ = os.RemoveAll(stage)
			return
		}
		if returnErr != nil {
			if request.antigravityCredentialsPath != "" {
				_ = os.Remove(request.antigravityCredentialsPath)
			}
			returnErr = retainedPierExecutionError(request, stage, returnErr)
		}
	}()
	if request.Model.Adapter == adapterAntigravity {
		credential, credentialErr := defaultBenchmarkAuthentication().antigravityOAuthCredential(ctx, request.RepoRoot)
		if credentialErr != nil {
			return AttemptResult{}, credentialErr
		}
		request.antigravityCredentialsPath = filepath.Join(stage, antigravityOAuthStageFile)
		request.artifactSecrets = append(request.artifactSecrets, credentialSecretValues(credential)...)
		if err := os.WriteFile(request.antigravityCredentialsPath, credential, 0o600); err != nil {
			return AttemptResult{}, fmt.Errorf("stage Antigravity OAuth profile: %w", err)
		}
	}
	tasksRoot, pierChecksum, startupArguments, err := prepareTaskExecution(request.BenchmarkSource, checkout, request.Task, request.TaskChecksum, stage)
	if err != nil {
		return AttemptResult{}, err
	}
	if pierChecksum != "" {
		request.expectedPierTaskChecksum = pierChecksum
	}
	timeouts, err := loadBenchmarkTaskTimeouts(request.BenchmarkSource, checkout, request.Task, request.AgentTimeoutMultiplier)
	if err != nil {
		return AttemptResult{}, err
	}

	arguments := []string{
		"--from", "datacurve-pier==" + PierVersion, "pier", commandRun,
		"--path", tasksRoot,
		"--model", request.Model.RuntimeIdentifier,
		"--n-attempts", "1", "--n-concurrent", "1", "--max-retries", "0",
		"--jobs-dir", filepath.Join(stage, "jobs"),
		"--job-name", request.EventID, "--yes",
		"--include-task-name", request.Task,
	}
	arguments = append(arguments, startupArguments...)
	treatmentArguments, err := treatmentPierArguments(request)
	if err != nil {
		return AttemptResult{}, err
	}
	arguments = append(arguments, treatmentArguments...)
	arguments = append(
		arguments,
		pierAgentKwarg, "version="+request.Model.ProviderClientVersion,
		pierAgentKwarg, "reasoning_effort="+request.Effort,
	)
	if request.Model.Adapter == adapterCodex {
		authPath := filepath.Join(request.RepoRoot, ".codex", "auth.json")
		if _, err := os.Stat(authPath); err != nil {
			return AttemptResult{}, fmt.Errorf("codex authentication is required at %s", authPath)
		}
		arguments = append(arguments, "--agent-env", "CODEX_AUTH_JSON_PATH="+authPath)
	}

	command := exec.CommandContext(ctx, commandUVX, arguments...) // #nosec G204 -- every identity is validated or pinned above.
	finishCancellation := configureBenchmarkCommandCancellation(command)
	defer finishCancellation()
	command.Dir = request.RepoRoot
	dockerConfig, err := prepareBenchmarkDockerConfig(stage)
	if err != nil {
		return AttemptResult{}, err
	}
	credentialValues, err := benchmarkCredentialValues(request.RepoRoot, request.Bundle)
	if err != nil {
		return AttemptResult{}, err
	}
	var snapshotErr error
	if request.PreflightOnly {
		// The snapshot includes other providers. A read failure prevents us
		// from showing a submission diagnostic, but need not block the trial.
		request.artifactSecrets, snapshotErr = pierArtifactSecrets(request, stage, credentialValues)
	}
	adapterPath, err := stagePierAgentLayerAdapter(request, stage)
	if err != nil {
		return AttemptResult{}, err
	}
	command.Env = append(
		benchmarkProcessEnvironment(credentialValues),
		"DOCKER_CONFIG="+dockerConfig,
		"PYTHONDONTWRITEBYTECODE=1",
	)
	pythonPaths := make([]string, 0, 2)
	if adapterPath != "" {
		pythonPaths = append(pythonPaths, adapterPath)
	}
	if len(startupArguments) > 0 {
		pythonPaths = append([]string{stage}, pythonPaths...)
	}
	if len(pythonPaths) > 0 {
		command.Env = append(command.Env, "PYTHONPATH="+strings.Join(pythonPaths, string(os.PathListSeparator)))
	}
	var output bytes.Buffer
	if !request.PreflightOnly {
		command.Stdout, command.Stderr = &output, &output
		request.requireSubmissionDigest = true
		if err := writePierExecutionCheckpoint(request, stage); err != nil {
			return AttemptResult{}, err
		}
		request.executionCheckpointed = true
	}
	if err := command.Start(); err != nil {
		if !request.PreflightOnly {
			_ = removePierExecutionCheckpoint(request)
		}
		return AttemptResult{}, err
	}
	progressStop := make(chan struct{})
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		watchPierExecutionProgress(stage, timeouts, request.OnProgress, func(completedAt time.Time) {
			if request.PreflightOnly {
				return
			}
			// Advisory early mark. Pier may still be writing model.patch or
			// result.json, so incomplete evidence here is expected and proves
			// nothing; the authoritative validation runs after Pier exits.
			_ = markPersistedProviderCompletion(stage, request, completedAt)
		}, progressStop)
	}()
	paidExecutionStarted = !request.PreflightOnly
	commandErr := command.Wait()
	finishCancellation()
	close(progressStop)
	<-progressDone
	var durableProviderErr error
	if !request.PreflightOnly {
		durableProviderErr = provePersistedProviderCompletion(stage, request, time.Now().UTC())
	}
	var removeCredentialErr error
	if request.antigravityCredentialsPath != "" {
		if request.PreflightOnly && snapshotErr == nil {
			// The staged profile may have refreshed since launch. Capture it
			// before removal so the submission diagnostic redacts both versions.
			request.artifactSecrets, snapshotErr = appendStagedAntigravitySecrets(request.artifactSecrets, request.antigravityCredentialsPath)
		}
		if err := os.Remove(request.antigravityCredentialsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			removeCredentialErr = fmt.Errorf("remove staged Antigravity OAuth profile: %w", err)
		}
	}
	cleanupErr := executor.cleanupPierDockerResources(stage, request)
	if err := errors.Join(durableProviderErr, removeCredentialErr); err != nil && !request.PreflightOnly {
		return AttemptResult{}, fmt.Errorf("finalize persisted provider output: %w; cleanup: %v", err, cleanupErr)
	}
	if err := os.RemoveAll(dockerConfig); err != nil {
		const operation = "remove transient benchmark Docker configuration"
		if !request.PreflightOnly {
			return AttemptResult{}, fmt.Errorf("%s: %w", operation, err)
		}
		cleanupErr = errors.Join(cleanupErr, preflightTrialError(operation, err))
	}
	if request.PreflightOnly {
		if err := errors.Join(cleanupErr, removeCredentialErr); err != nil {
			cleanupErr = fmt.Errorf("clean Pier treatment runtime preflight: %w", err)
		}
		if commandErr != nil {
			commandErr = fmt.Errorf("pier treatment runtime preflight failed: %w", commandErr)
		}
		runErr := errors.Join(commandErr, cleanupErr)
		submissionErr := preflightTrialError("validate benchmark submission", validatePierSubmission(stage))
		if err := preflightPierSubmissionError(request, stage, submissionErr, runErr, snapshotErr); err != nil {
			return AttemptResult{}, err
		}
		if runErr != nil {
			return AttemptResult{}, runErr
		}
		if err := validatePierTreatmentPreflight(stage, request); err != nil {
			return AttemptResult{}, preflightTrialError("inspect runtime preflight evidence", err)
		}
		return AttemptResult{}, submissionErr
	}
	if err := os.WriteFile(filepath.Join(stage, "pier-command.log"), output.Bytes(), 0o600); err != nil {
		return AttemptResult{}, err
	}
	result, durableExecution, returnErr = finalizePierExecution(request, stage, commandErr, cleanupErr, validatePierSubmission(stage))
	return result, returnErr
}

// validateGrokPaidCredentialLifetime stops before provider inference when a
// long study has approached the expiry of Grok's copied OAuth credential.
// Grok exposes no trustworthy non-billing refresh command, so failing before a
// paid call is safer than discovering expiry inside an isolated task container.
func validateGrokPaidCredentialLifetime(repoRoot string, now time.Time) error {
	authPath := filepath.Join(repoRoot, ".grok-config", "auth.json")
	if err := requireJSONCredentialFile(authPath, "Grok"); err != nil {
		return err
	}
	data, err := os.ReadFile(authPath) // #nosec G304 -- fixed repo-local provider credential path.
	if err != nil {
		return fmt.Errorf("read Grok benchmark authentication lifetime: %w", err)
	}
	var profiles map[string]struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(data, &profiles); err != nil {
		return fmt.Errorf("decode Grok benchmark authentication lifetime: %w", err)
	}
	if len(profiles) != 1 {
		return fmt.Errorf("grok benchmark authentication must contain exactly one profile, found %d", len(profiles))
	}
	var expiresAt time.Time
	for _, profile := range profiles {
		expiresAt = profile.ExpiresAt
	}
	const minimumLifetime = 30 * time.Minute
	if expiresAt.IsZero() || !expiresAt.After(now.Add(minimumLifetime)) {
		return fmt.Errorf("grok benchmark authentication expires too soon for another paid cell; run grok login --device-code with GROK_HOME=%s, then resume the study", filepath.Join(repoRoot, ".grok-config"))
	}
	return nil
}

// provePersistedProviderCompletion is the authoritative post-run mark. The
// adapter's completion checkpoint alone proves the paid call finished, so it is
// honored even when the rest of the evidence is incomplete (an interrupted
// patch export, an unreadable cost stream): such an event must be retained
// for operator review rather than recorded as a failed receipt that a later
// invocation would resume at provider expense. Locating or reading that
// checkpoint is itself authoritative, so its errors are surfaced.
func provePersistedProviderCompletion(stage string, request ExecutionRequest, completedAt time.Time) error {
	provider, found, err := locateProviderCheckpoint(stage)
	if err != nil {
		return err
	}
	if found {
		return markPierProviderCompleted(request, provider.CompletedAt)
	}
	return markPersistedProviderCompletion(stage, request, completedAt)
}

// markPersistedProviderCompletion is the advisory mark used while Pier is still
// running: it records ProviderCompletedAt only once the full retained evidence
// proves a clean provider completion. Incomplete or unreadable evidence is not
// an error here because Pier may still be writing it.
func markPersistedProviderCompletion(stage string, request ExecutionRequest, completedAt time.Time) error {
	if _, agentDir, original, evidenceErr := retainedProviderEvidence(stage, request); evidenceErr == nil && cleanProviderCompletion(agentDir, original) {
		if provider, providerErr := readProviderCheckpoint(agentDir); providerErr == nil && !provider.CompletedAt.IsZero() {
			completedAt = provider.CompletedAt
		}
		return markPierProviderCompleted(request, completedAt)
	}
	return nil
}

// finalizePierExecution promotes sanitized evidence for a finished paid Pier
// run and records its immutable receipt. The returned flag reports whether the
// event reached a receipt; when it is false the caller must retain the staging
// directory because the checkpoint still references it for verifier replay.
// The Execute defer uses retainedPierExecutionError to add the retained path once.
func finalizePierExecution(request ExecutionRequest, stage string, commandErr, cleanupErr, submissionErr error) (AttemptResult, bool, error) {
	if commandErr == nil && submissionErr != nil {
		if retained, err := retainPersistedProviderFailure(request, nil, cleanupErr, submissionErr); retained {
			return AttemptResult{}, false, err
		}
		raw, err := readPierTaskResult(stage, request)
		if err != nil {
			return AttemptResult{}, false, errors.Join(submissionErr, cleanupErr, err)
		}
		exception := pierExceptionType(raw)
		agentFailure := slices.Contains(pierAgentFailureTypes, exception)
		if exception == "" || verifierFailureType(exception) || (verifierStarted(raw) && !agentFailure) {
			return AttemptResult{}, false, errors.Join(submissionErr, cleanupErr)
		}
		// Pier can exit successfully after recording an agent-phase failure.
		// Preserve the failed receipt so an explicitly resumed cell can run.
		commandErr = fmt.Errorf("pier agent phase failed: %s", exception)
	}
	if err := promoteSanitizedPierArtifacts(request, stage); err != nil {
		return AttemptResult{}, false, errors.Join(err, submissionErr)
	}
	artifactRoot, err := artifactDestination(request)
	if err != nil {
		return AttemptResult{}, false, errors.Join(err, submissionErr)
	}
	durable := false
	recordDurableExecution := func(executionErr error) error {
		if err := writePierExecutionReceipt(request, executionErr, cleanupErr); err != nil {
			return errors.Join(err, submissionErr)
		}
		if err := removePierExecutionCheckpoint(request); err != nil {
			return errors.Join(err, submissionErr)
		}
		durable = true
		return nil
	}
	if commandErr != nil {
		terminalResult, terminal, terminalErr := normalizeTerminalVerifierTestTimeout(artifactRoot, request)
		if terminalErr != nil {
			return AttemptResult{}, false, errors.Join(terminalErr, submissionErr)
		}
		if terminal && cleanupErr == nil {
			if submissionErr != nil {
				return AttemptResult{}, false, submissionErr
			}
			// Pier exits unsuccessfully for a verifier timeout, but a timeout
			// proven to have occurred during the candidate test process is a
			// completed benchmark outcome rather than infrastructure failure.
			if err := recordDurableExecution(nil); err != nil {
				return AttemptResult{}, durable, err
			}
			return terminalResult, true, nil
		}
	}
	if commandErr != nil {
		if retained, retainedErr := retainPersistedProviderFailure(request, commandErr, cleanupErr, submissionErr); retained {
			return AttemptResult{}, false, retainedErr
		}
		capacity, err := hasProviderCapacityEvidence(artifactRoot)
		if err != nil {
			return AttemptResult{}, false, errors.Join(fmt.Errorf("inspect provider failure evidence: %w", err), submissionErr)
		}
		if capacity {
			// The provider was invoked, so its failed event must remain in the
			// immutable receipt chain. A later benchmark invocation can resume
			// it explicitly; this invocation must not silently retry it.
			if err := recordDurableExecution(commandErr); err != nil {
				return AttemptResult{}, durable, err
			}
			if cleanupErr != nil {
				return AttemptResult{}, true, fmt.Errorf("%w: %s; cleanup: %v", errProviderCapacity, providerCapacityMessage, cleanupErr)
			}
			return AttemptResult{}, true, fmt.Errorf("%w: %s", errProviderCapacity, providerCapacityMessage)
		}
		if err := recordDurableExecution(commandErr); err != nil {
			return AttemptResult{}, durable, err
		}
		return AttemptResult{}, true, fmt.Errorf("pier task execution failed: %w", errors.Join(commandErr, cleanupErr, submissionErr))
	}
	// The verifier outcome decides the event's fate before a cleanup failure
	// does: a succeeded receipt would discard the staged replay patch of a
	// failed verifier and permanently report the cell as an execution failure.
	result, err := normalizePier(artifactRoot, request)
	if err != nil {
		return AttemptResult{}, false, errors.Join(err, cleanupErr)
	}
	if result.Status != statusSuccess {
		verifierErr := fmt.Errorf("pier verifier did not complete successfully: %s", result.Error)
		// After a proven provider completion the event stays replayable. A
		// failed receipt would instead be resumed by the next invocation at
		// provider expense, which the durable checkpoint exists to prevent.
		if retained, retainedErr := retainPersistedProviderFailure(request, verifierErr, cleanupErr, nil); retained {
			return AttemptResult{}, false, retainedErr
		}
		if err := recordDurableExecution(verifierErr); err != nil {
			return AttemptResult{}, durable, err
		}
		return AttemptResult{}, true, errors.Join(verifierErr, cleanupErr)
	}
	if cleanupErr != nil {
		if err := recordDurableExecution(nil); err != nil {
			return AttemptResult{}, durable, err
		}
		return AttemptResult{}, true, fmt.Errorf("clean Pier task environment: %w", cleanupErr)
	}
	if err := recordDurableExecution(nil); err != nil {
		return AttemptResult{}, durable, err
	}
	return result, true, nil
}

// retainPersistedProviderFailure keeps the paid event and its staging evidence
// once provider completion has been recorded. Replay requires a valid patch.
func retainPersistedProviderFailure(request ExecutionRequest, failure, cleanupErr, submissionErr error) (bool, error) {
	checkpoint, found, err := matchingPierExecutionCheckpoint(request)
	if err != nil {
		return true, errors.Join(err, submissionErr)
	}
	if !found || checkpoint.ProviderCompletedAt.IsZero() {
		return false, nil
	}
	if submissionErr != nil {
		return true, fmt.Errorf("verify submission for completed Pier event %s: %w",
			checkpoint.EventID, errors.Join(submissionErr, failure, cleanupErr))
	}
	return true, fmt.Errorf(
		"provider output for Pier event %s is persisted and its verifier did not succeed; the next identical run may replay only the verifier and never makes another provider call: %w",
		checkpoint.EventID, errors.Join(failure, cleanupErr),
	)
}

// Names inside the staging directory are untrusted. Keep the filesystem cause without
// returning the path, even through an unwrapped or joined error.
func preflightTrialError(operation string, err error) error {
	pathErr, ok := errors.AsType[*os.PathError](err)
	if !ok {
		return err
	}
	// A missing digest is the only incomplete submission with a path error.
	if errors.Is(err, errIncompletePierSubmissionEvidence) {
		return fmt.Errorf("%w: read benchmark submission digest (%s): %w", errIncompletePierSubmissionEvidence, submissionDigestFile, pathErr.Err)
	}
	return fmt.Errorf("%s: %w", operation, pathErr.Err)
}

func preflightPierSubmissionError(request ExecutionRequest, stage string, submissionErr, runErr, snapshotErr error) error {
	if !errors.Is(submissionErr, errIncompletePierSubmissionEvidence) {
		return nil
	}
	path := publishedPierSubmissionFailure(stage)
	if path == "" {
		return nil
	}
	cause := errors.Join(runErr, submissionErr)
	if snapshotErr != nil {
		return errors.Join(cause, fmt.Errorf("capture credentials for Pier preflight diagnostic: %w", snapshotErr))
	}
	if err := sanitizePierArtifacts(request, stage); err != nil {
		// Sanitization failures can also include a trial path in plain text.
		return errors.Join(cause, errors.New("could not sanitize Pier preflight diagnostic"))
	}
	return addPierSubmissionFailure(cause, path)
}

func retainedPierExecutionError(request ExecutionRequest, stage string, cause error) error {
	if err := sanitizePierArtifacts(request, stage); err != nil {
		cause = errors.Join(cause, fmt.Errorf("sanitize retained Pier staging directory: %w", err))
	} else if errors.Is(cause, errIncompletePierSubmissionEvidence) {
		if path := publishedPierSubmissionFailure(stage); path != "" {
			cause = addPierSubmissionFailure(cause, path)
		}
	}
	return fmt.Errorf("%w; retained staging directory: %s", cause, stage)
}

func addPierSubmissionFailure(cause error, path string) error {
	if detail := pierSubmissionFailure(path); detail != "" {
		return fmt.Errorf("collect benchmark submission: %s\n%w", detail, cause)
	}
	return cause
}

// benchmarkProcessEnvironment preserves non-secret host infrastructure while
// adding only MCP credential names referenced by the effective config. Secret
// values travel in the child environment, never Pier's command line.
func benchmarkProcessEnvironment(credentials map[string]string) []string {
	keys := []string{
		"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "TERM",
		"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "XDG_DATA_HOME", "XDG_STATE_HOME",
	}
	values := make([]string, 0, len(keys)+len(credentials)+1)
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok && value != "" {
			values = append(values, key+"="+value)
		}
	}
	values = append(values, config.EnvNoUserConfig+"=1")
	names := slices.Sorted(maps.Keys(credentials))
	for _, name := range names {
		values = append(values, name+"="+credentials[name])
	}
	return values
}

func benchmarkCredentialValues(repoRoot string, bundle *TreatmentBundle) (map[string]string, error) {
	return readBenchmarkCredentialValues(repoRoot, bundle, true)
}

func readBenchmarkCredentialValues(repoRoot string, bundle *TreatmentBundle, requireAll bool) (map[string]string, error) {
	values := map[string]string{}
	if bundle == nil || len(bundle.CredentialNames) == 0 {
		return values, nil
	}
	fromFile := map[string]string{}
	envPath := filepath.Join(repoRoot, ".agent-layer", ".env")
	if loaded, err := config.LoadEnv(envPath); err == nil {
		fromFile = loaded
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read benchmark credential boundary: %w", err)
	}
	for _, name := range bundle.CredentialNames {
		value := fromFile[name]
		if value == "" {
			value = os.Getenv(name)
		}
		if value == "" && requireAll {
			return nil, fmt.Errorf("configured MCP credential %s is unavailable; set it in .agent-layer/.env or the process environment", name)
		}
		values[name] = value
	}
	return values, nil
}

func runDockerCommand(ctx context.Context, arguments ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, commandDocker, arguments...) // #nosec G204 -- callers validate Docker-owned resource IDs.
	return command.CombinedOutput()
}

// cleanupPierDockerResources removes only the Compose resources owned by the
// exact Pier trial that just exited. Pier 0.3.1 can abandon its shielded
// teardown when cancellation closes the Python event loop.
func (executor PierExecutor) cleanupPierDockerResources(stage string, request ExecutionRequest) error {
	hostOS := cmp.Or(executor.hostOS, runtime.GOOS)
	if executor.runDocker == nil {
		executor.runDocker = runDockerCommand
	}
	project, err := identifyPierComposeProject(stage, request)
	if err != nil {
		if request.PreflightOnly {
			// Identification errors can quote trial names and result fields.
			return errors.New("could not identify the Pier Compose project from the trial result or directories")
		}
		return err
	}
	// Preflight errors reach the caller directly. Keep the operation and
	// command cause, but omit names, IDs and output supplied by the trial or Docker.
	commandFailure := func(operation, detail string, cause error, output []byte) error {
		if request.PreflightOnly {
			return fmt.Errorf("%s: %w", operation, cause)
		}
		return fmt.Errorf("%s %s: %w: %s", operation, detail, cause, strings.TrimSpace(string(output)))
	}
	invalidOutput := func(problem string, detail error) error {
		if request.PreflightOnly {
			return errors.New(problem)
		}
		return detail
	}
	ctx, cancel := context.WithTimeout(context.Background(), benchmarkDockerCleanupTimeout)
	defer cancel()
	for _, resource := range []struct {
		name       string
		list       []string
		removeBase []string
		validName  *regexp.Regexp
	}{
		{name: "container", list: []string{"ps", "--all", dockerFormatFlag, dockerComposeOwnershipIDFormat}, removeBase: []string{"rm", dockerForceFlag}, validName: dockerResourceIDPattern},
		{name: dockerNetworkResource, list: []string{dockerNetworkResource, "ls", dockerFormatFlag, dockerComposeOwnershipIDFormat}, removeBase: []string{dockerNetworkResource, "rm"}, validName: dockerResourceIDPattern},
		{name: dockerVolumeResource, list: []string{dockerVolumeResource, "ls", dockerFormatFlag, dockerComposeOwnershipNameFormat}, removeBase: []string{dockerVolumeResource, "rm", dockerForceFlag}, validName: dockerVolumeNamePattern},
	} {
		output, listErr := executor.runDocker(ctx, resource.list...)
		if listErr != nil {
			return commandFailure("list Pier "+resource.name+"s", "for project "+project, listErr, output)
		}
		var ids []string
		for _, line := range strings.Split(string(output), "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line == "" {
				continue
			}
			fields := strings.SplitN(line, "\t", 2)
			if len(fields) != 2 {
				return invalidOutput("Docker returned a malformed Pier "+resource.name+" ownership record",
					fmt.Errorf("inspect Pier %s ownership: Docker returned malformed record %q", resource.name, line))
			}
			owner := strings.ToLower(fields[1])
			if owner != project && !strings.HasPrefix(owner, project+"__verifier__") {
				continue
			}
			if !resource.validName.MatchString(fields[0]) {
				return invalidOutput("Docker returned an invalid Pier "+resource.name+" ID",
					fmt.Errorf("inspect Pier %s ownership: Docker returned invalid ID %q for project %s", resource.name, fields[0], owner))
			}
			ids = append(ids, fields[0])
		}
		if resource.name == "container" && hostOS == platformLinux {
			owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
			for _, id := range ids {
				inspectOutput, inspectErr := executor.runDocker(ctx, "inspect", dockerFormatFlag, `{{.State.Running}}{{"\t"}}{{.Image}}`, id)
				if inspectErr != nil {
					return commandFailure("inspect Pier container", id+" before ownership repair", inspectErr, inspectOutput)
				}
				fields := strings.Split(strings.TrimSpace(string(inspectOutput)), "\t")
				if len(fields) != 2 || (fields[0] != booleanTrue && fields[0] != "false") || !dockerImageIDPattern.MatchString(fields[1]) {
					return invalidOutput("Docker returned malformed Pier container state before ownership repair",
						fmt.Errorf("inspect Pier container %s before ownership repair: Docker returned malformed state %q", id, strings.TrimSpace(string(inspectOutput))))
				}
				var repairOutput []byte
				var repairErr error
				if fields[0] == booleanTrue {
					repairOutput, repairErr = executor.runDocker(ctx, "exec", "--user", "0", id, "chown", "-R", owner, "/logs")
				} else {
					repairOutput, repairErr = executor.runDocker(
						ctx, "run", "--rm", "--network", "none", "--user", "0", "--volumes-from", id,
						"--entrypoint", "chown", fields[1], "-R", owner, "/logs",
					)
				}
				if repairErr != nil {
					return commandFailure("repair Pier log ownership", fmt.Sprintf("in container %s for project %s before removal", id, project), repairErr, repairOutput)
				}
			}
		}
		if len(ids) == 0 {
			continue
		}
		arguments := append(append([]string{}, resource.removeBase...), ids...)
		removeOutput, removeErr := executor.runDocker(ctx, arguments...)
		if removeErr != nil {
			return commandFailure("remove Pier "+resource.name+"s", "for project "+project, removeErr, removeOutput)
		}
	}
	// CertifiedDockerEnvironment tags reusable builds under al-benchmark-*
	// (managed by task-image retention/reclamation), while Pier's default
	// Compose build path creates uniquely named per-trial <project>-* images.
	// Remove only per-trial images by repository:tag so shared al-benchmark-*
	// and pinned base images remain intact.
	var imageRefs []string
	for _, imageReference := range []string{
		project + "-main:latest",
		project + "__verifier__*-main:latest",
		project + "-pier-egress-proxy:latest",
		project + "__verifier__*-pier-egress-proxy:latest",
	} {
		output, listErr := executor.runDocker(
			ctx,
			dockerImageResource, "ls", "--filter", "reference="+imageReference,
			dockerFormatFlag, "{{.Repository}}:{{.Tag}}",
		)
		if listErr != nil {
			return commandFailure("list Pier images", "for project "+project, listErr, output)
		}
		for _, line := range strings.Split(string(output), "\n") {
			ref := strings.TrimSpace(line)
			if ref == "" {
				continue
			}
			if !validPierImageReference(ref, project) {
				return invalidOutput("Docker returned an invalid Pier image reference",
					fmt.Errorf("inspect Pier image ownership: Docker returned invalid image reference %q for project %s", ref, project))
			}
			if !slices.Contains(imageRefs, ref) {
				imageRefs = append(imageRefs, ref)
			}
		}
	}
	if len(imageRefs) > 0 {
		arguments := append([]string{dockerImageResource, "rm"}, imageRefs...)
		removeOutput, removeErr := executor.runDocker(ctx, arguments...)
		if removeErr != nil {
			return commandFailure("remove Pier images", "for project "+project, removeErr, removeOutput)
		}
	}
	return nil
}

func validPierImageReference(ref, project string) bool {
	normalized := strings.TrimPrefix(ref, "docker.io/library/")
	for _, suffix := range []string{"-main:latest", "-pier-egress-proxy:latest"} {
		if normalized == project+suffix {
			return true
		}
		if rest, ok := strings.CutPrefix(normalized, project+"__verifier__"); ok {
			if mid, ok := strings.CutSuffix(rest, suffix); ok && dockerImageSuffixPattern.MatchString(mid) {
				return true
			}
		}
	}
	return false
}

func identifyPierComposeProject(stage string, request ExecutionRequest) (string, error) {
	raw, resultErr := readPierTaskResult(stage, request)
	if resultErr == nil {
		project, err := validatePierComposeProject(raw.TrialName, request.Task)
		if err != nil {
			return "", err
		}
		return project, nil
	}
	projects := make(map[string]struct{})
	walkErr := filepath.WalkDir(filepath.Join(stage, "jobs"), func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			return nil
		}
		if project, err := validatePierComposeProject(entry.Name(), request.Task); err == nil {
			projects[project] = struct{}{}
		}
		return nil
	})
	if walkErr != nil {
		return "", fmt.Errorf("identify Pier Compose project after incomplete result: %w", errors.Join(resultErr, walkErr))
	}
	if len(projects) != 1 {
		return "", fmt.Errorf(
			"identify Pier Compose project after incomplete result: %w; found %d matching trial directories",
			resultErr, len(projects),
		)
	}
	for project := range projects {
		return project, nil
	}
	return "", fmt.Errorf("identify Pier Compose project after incomplete result: no project remained after validation")
}

func validatePierComposeProject(trialName, task string) (string, error) {
	prefix := task
	if len(prefix) > 32 {
		prefix = prefix[:32]
	}
	prefix = strings.TrimRight(prefix, "_-")
	expected := prefix + "__"
	if !strings.HasPrefix(trialName, expected) || len(trialName) != len(expected)+7 {
		return "", fmt.Errorf("pier trial name %q does not match benchmark task %s", trialName, task)
	}
	for _, character := range trialName[len(expected):] {
		if (character < 'a' || character > 'z') &&
			(character < 'A' || character > 'Z') &&
			(character < '0' || character > '9') {
			return "", fmt.Errorf("pier trial name %q has an invalid random suffix", trialName)
		}
	}
	return strings.ToLower(trialName), nil
}

func hasProviderCapacityEvidence(root string) (bool, error) {
	capacity := false
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if capacity || entry.IsDir() || !entry.Type().IsRegular() {
			return nil
		}
		switch filepath.Base(path) {
		case "codex.txt", "claude.txt", "claude-code.txt":
		default:
			return nil
		}
		data, err := os.ReadFile(path) // #nosec G122,G304 -- regular provider transcript beneath private staging.
		if err != nil {
			return err
		}
		capacity = bytes.Contains(data, []byte(providerCapacityMessage))
		return nil
	})
	return capacity, err
}

// treatmentPierArguments returns the Pier flags that make the immutable
// treatment bundle and its execution policy part of the paid run.
func treatmentPierArguments(request ExecutionRequest) ([]string, error) {
	if request.Bundle == nil && request.Arm == ArmTreatment {
		return nil, fmt.Errorf("treatment execution requires an immutable treatment bundle")
	}
	provider, err := benchmarkProvider(request.Model.Adapter)
	if err != nil {
		return nil, err
	}
	className := provider.PierAgent
	timeout := request.AgentTimeoutMultiplier
	if timeout == 0 && request.Bundle != nil {
		timeout = request.Bundle.Manifest.AgentTimeoutMultiplier
	}
	if timeout == 0 && request.Arm == ArmBaseline &&
		(request.Model.Adapter == adapterCodex || request.Model.Adapter == adapterClaudeCode) {
		timeout = 1
	}
	if timeout <= 0 {
		return nil, fmt.Errorf("benchmark execution requires a positive agent timeout multiplier")
	}
	treatmentMode, bundleRoot, roles, credentials := "bare", "", "", ""
	if request.Bundle != nil {
		treatmentMode, bundleRoot = request.Bundle.Manifest.Mode, request.Bundle.Root
		roles = strings.Join(request.Bundle.Manifest.RequiredRoles, ",")
		credentials = strings.Join(request.Bundle.CredentialNames, ",")
	}
	arguments := []string{
		"--agent-timeout-multiplier", strconv.FormatFloat(timeout, 'f', -1, 64),
		"--agent-import-path", "pier_agent_layer:" + className,
		pierAgentKwarg, "treatment_bundle=" + bundleRoot,
		pierAgentKwarg, "treatment_mode=" + treatmentMode,
		pierAgentKwarg, "required_dispatch_roles=" + roles,
		pierAgentKwarg, "treatment_agent=" + dispatchAgent(request.Model),
		pierAgentKwarg, "treatment_model=" + dispatchModel(request.Model),
		pierAgentKwarg, "treatment_reasoning_effort=" + request.Effort,
		pierAgentKwarg, "credential_names=" + credentials,
	}
	if isSWERebenchSource(request.BenchmarkSource) {
		arguments = append(arguments,
			pierAgentKwarg, "remote_workspace=auto",
			pierAgentKwarg, "export_model_patch=true",
		)
	} else {
		arguments = append(arguments, "--agent-env", "PATH=/home/dev/.local/bin:/usr/local/bin:/usr/bin:/bin")
	}
	switch request.Model.Adapter {
	case adapterClaudeCode:
		credentials := filepath.Join(request.RepoRoot, ".claude-config", ".credentials.json")
		if _, err := os.Stat(credentials); err != nil {
			return nil, fmt.Errorf("claude authentication is required at %s", credentials)
		}
		arguments = append(arguments, pierAgentKwarg, "claude_credentials_path="+credentials)
	case adapterCodex:
		credentials := filepath.Join(request.RepoRoot, ".codex", "auth.json")
		if _, err := os.Stat(credentials); err != nil {
			return nil, fmt.Errorf("codex authentication is required at %s", credentials)
		}
		arguments = append(arguments, pierAgentKwarg, "codex_credentials_path="+credentials)
	case adapterGrok:
		credentials := filepath.Join(request.RepoRoot, ".grok-config", "auth.json")
		if _, err := os.Stat(credentials); err != nil {
			return nil, fmt.Errorf("grok authentication is required at %s", credentials)
		}
		arguments = append(arguments, pierAgentKwarg, "grok_credentials_path="+credentials)
	case adapterAntigravity:
		credentials := request.antigravityCredentialsPath
		if credentials == "" {
			credentials = antigravityOAuthPath(request.RepoRoot)
		}
		if _, err := os.Stat(credentials); err != nil {
			return nil, fmt.Errorf("antigravity OAuth authentication is required from the Agent Layer credential boundary: %w", err)
		}
		arguments = append(arguments, pierAgentKwarg, "antigravity_credentials_path="+credentials)
	default:
		return nil, fmt.Errorf("unsupported benchmark provider adapter %q", request.Model.Adapter)
	}
	if request.PreflightOnly {
		arguments = append(arguments, pierAgentKwarg, "preflight_only=true")
	}
	return arguments, nil
}

// stagePierAgentLayerAdapter exposes the module named by --agent-import-path.
// Treatment runs use the content-addressed copy in their immutable bundle.
// Bare runs use the embedded adapter for the same task submission protocol.
func stagePierAgentLayerAdapter(request ExecutionRequest, stage string) (string, error) {
	if request.Bundle != nil {
		if request.Bundle.AdapterPath == "" {
			return "", fmt.Errorf("benchmark treatment bundle is missing its Pier adapter")
		}
		return filepath.Dir(request.Bundle.AdapterPath), nil
	}
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		return "", fmt.Errorf("read embedded Pier adapter: %w", err)
	}
	path := filepath.Join(stage, "pier_agent_layer.py")
	if err := os.WriteFile(path, adapter, 0o600); err != nil {
		return "", fmt.Errorf("stage bare Pier adapter: %w", err)
	}
	return stage, nil
}

func (request ExecutionRequest) pierTaskChecksum() string {
	if request.expectedPierTaskChecksum != "" {
		return request.expectedPierTaskChecksum
	}
	return request.TaskChecksum
}

func antigravityOAuthPath(repoRoot string) string {
	unified := filepath.Join(repoRoot, antigravityUnifiedOAuthPath)
	if _, err := os.Stat(unified); errors.Is(err, os.ErrNotExist) {
		return filepath.Join(repoRoot, antigravityOAuthRelativePath)
	}
	return unified
}

func (authentication benchmarkAuthentication) antigravityOAuthCredential(ctx context.Context, repoRoot string) ([]byte, error) {
	if repoRoot != "" {
		path := antigravityOAuthPath(repoRoot)
		data, err := fsutil.ReadRegularFile(path)
		if err == nil {
			return normalizeAntigravityOAuthCredential(data)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read Antigravity OAuth profile at %s: %w", path, err)
		}
	}
	raw, err := authentication.readSystemAntigravityOAuthCredential(ctx)
	if err != nil {
		return nil, err
	}
	return normalizeAntigravityOAuthCredential(raw)
}

func (authentication benchmarkAuthentication) readSystemAntigravityOAuthCredential(ctx context.Context) ([]byte, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, authentication.timeout)
	defer cancel()
	// Absolute OS utility paths keep a PATH entry from supplying the credential.
	lookup := func(path string, args ...string) ([]byte, error) {
		command := authentication.keyringCommand(lookupCtx, path, args...)
		// A prompt helper that inherits stdout must not outlast the deadline.
		command.WaitDelay = 100 * time.Millisecond
		return command.Output()
	}
	var output []byte
	var err error
	var status *exec.ExitError
	switch authentication.hostOS {
	case platformDarwin:
		output, err = lookup("/usr/bin/security", "find-generic-password", "-s", "gemini", "-a", "antigravity-unified", "-w")
		// Only errSecItemNotFound permits trying the legacy account.
		if errors.As(err, &status) && status.ExitCode() == 44 {
			output, err = lookup("/usr/bin/security", "find-generic-password", "-s", "gemini", "-a", "antigravity", "-w")
		}
	case platformLinux:
		output, err = lookup("/usr/bin/secret-tool", "lookup", "service", "gemini", "username", "antigravity")
	default:
		return nil, fmt.Errorf("antigravity OAuth benchmark authentication is not supported on %s; provide %s or %s", authentication.hostOS, antigravityUnifiedOAuthPath, antigravityOAuthRelativePath)
	}
	switch {
	case err == nil:
		return bytes.TrimSpace(output), nil
	case ctx.Err() != nil:
		return nil, fmt.Errorf("antigravity OAuth credential store lookup interrupted: %w", ctx.Err())
	case lookupCtx.Err() != nil:
		return nil, fmt.Errorf("antigravity OAuth credential store lookup timed out; unlock the system keyring or answer its access prompt, then retry: %w", lookupCtx.Err())
	case !errors.As(err, &status):
		return nil, fmt.Errorf("antigravity OAuth system keyring utility could not run; install it or provide %s or %s: %w", antigravityUnifiedOAuthPath, antigravityOAuthRelativePath, err)
	default:
		return nil, fmt.Errorf("antigravity OAuth authentication is unavailable from the Agent Layer system keyring; sign in with `al antigravity` or provide %s or %s", antigravityUnifiedOAuthPath, antigravityOAuthRelativePath)
	}
}

func normalizeAntigravityOAuthCredential(raw []byte) ([]byte, error) {
	const keyringPrefix = "go-keyring-base64:"
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte(keyringPrefix)) {
		decoded, err := base64.StdEncoding.DecodeString(string(bytes.TrimPrefix(trimmed, []byte(keyringPrefix))))
		if err != nil {
			return nil, errors.New("antigravity OAuth profile in the Agent Layer keyring is malformed")
		}
		trimmed = decoded
	}
	var profile struct {
		AuthMethod string `json:"auth_method"`
		Token      struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		} `json:"token"`
	}
	if err := json.Unmarshal(trimmed, &profile); err != nil || profile.AuthMethod == "" ||
		profile.Token.AccessToken == "" || profile.Token.RefreshToken == "" {
		return nil, errors.New("antigravity OAuth profile in the Agent Layer credential boundary is invalid")
	}
	return append(trimmed, '\n'), nil
}

func prepareBenchmarkDockerConfig(stage string) (string, error) {
	target := filepath.Join(stage, "docker-config")
	if err := os.MkdirAll(filepath.Join(target, "cli-plugins"), 0o700); err != nil {
		return "", fmt.Errorf("create benchmark Docker configuration: %w", err)
	}
	if err := os.WriteFile(filepath.Join(target, "config.json"), []byte("{\"auths\":{}}\n"), 0o600); err != nil {
		return "", fmt.Errorf("write benchmark Docker configuration: %w", err)
	}
	source := os.Getenv("DOCKER_CONFIG")
	if source == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate Docker CLI plugins: %w", err)
		}
		source = filepath.Join(home, ".docker")
	}
	for _, plugin := range []string{dockerBuildxPlugin, dockerComposePlugin} {
		from := filepath.Join(source, "cli-plugins", plugin)
		if _, err := os.Stat(from); err != nil { // #nosec G703 -- only fixed plugin names are accepted.
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", fmt.Errorf("inspect Docker CLI plugin %s: %w", plugin, err)
		}
		if err := os.Symlink(from, filepath.Join(target, "cli-plugins", plugin)); err != nil {
			return "", fmt.Errorf("link Docker CLI plugin %s: %w", plugin, err)
		}
	}
	return target, nil
}

func ensurePinnedCheckout(ctx context.Context, checkout string) (string, error) {
	if valid, err := validateExistingPinnedCheckout(ctx, checkout); err != nil {
		return "", err
	} else if valid {
		return checkout, nil
	}
	parent := filepath.Dir(checkout)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	temporary, err := os.MkdirTemp(parent, DeepSWECommit+".")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(temporary) }()
	for _, args := range [][]string{
		{"init", "--quiet", temporary},
		{"-C", temporary, "fetch", "--depth", "1", "https://github.com/datacurve-ai/deep-swe.git", DeepSWECommit},
		{"-C", temporary, "checkout", "--quiet", "--detach", "FETCH_HEAD"},
	} {
		command := exec.CommandContext(ctx, commandGit, args...) // #nosec G204 -- source and commit are pinned.
		command.Env = gitenv.WithoutDiscovery()
		if output, err := command.CombinedOutput(); err != nil {
			return "", fmt.Errorf("prepare pinned DeepSWE checkout: %w: %s", err, strings.TrimSpace(string(output)))
		}
	}
	if err := os.Rename(temporary, checkout); err != nil {
		if valid, validationErr := validateExistingPinnedCheckout(ctx, checkout); validationErr != nil {
			return "", validationErr
		} else if valid {
			return checkout, nil
		}
		return "", fmt.Errorf("promote pinned DeepSWE checkout: %w", err)
	}
	return checkout, nil
}

func validateExistingPinnedCheckout(ctx context.Context, checkout string) (bool, error) {
	info, err := os.Stat(checkout)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect pinned DeepSWE checkout: %w", err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("pinned DeepSWE checkout path is not a directory")
	}
	revisionCommand := exec.CommandContext(ctx, commandGit, "-C", checkout, "rev-parse", "HEAD") // #nosec G204 -- private fixed checkout path.
	revisionCommand.Env = gitenv.WithoutDiscovery()
	data, err := revisionCommand.Output()
	if err != nil {
		return false, fmt.Errorf("read pinned DeepSWE checkout revision: %w", err)
	}
	if strings.TrimSpace(string(data)) != DeepSWECommit {
		return false, fmt.Errorf("pinned DeepSWE checkout revision does not match %s", DeepSWECommit)
	}
	if err := validatePinnedCheckoutClean(ctx, checkout); err != nil {
		return false, err
	}
	return true, nil
}

// validatePinnedCheckoutClean prevents a labeled benchmark from running a
// locally modified task tree under the pinned commit identity.
func validatePinnedCheckoutClean(ctx context.Context, checkout string) error {
	statusCommand := exec.CommandContext(ctx, commandGit, "-C", checkout, "status", "--porcelain=v1", "--untracked-files=all") // #nosec G204 -- private fixed checkout path.
	statusCommand.Env = gitenv.WithoutDiscovery()
	status, err := statusCommand.Output()
	if err != nil {
		return fmt.Errorf("inspect pinned DeepSWE checkout cleanliness: %w", err)
	}
	if strings.TrimSpace(string(status)) != "" {
		return errors.New("pinned DeepSWE checkout must be clean")
	}
	return nil
}

func dispatchAgent(model Model) string {
	if model.Adapter == adapterClaudeCode {
		return providerClaude
	}
	return model.Adapter
}

func dispatchModel(model Model) string {
	return strings.TrimPrefix(model.RuntimeIdentifier, "openai/")
}

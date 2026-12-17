// Package benchmark executes and reports content-addressed DeepSWE studies.
package benchmark

import (
	"fmt"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/providerhome"
)

// Pinned benchmark inputs and artifact schema versions.
const (
	BenchmarkSourceDeepSWE      = "deepswe"
	BenchmarkSourceSWERebenchV2 = "swe-rebench-v2"
	DeepSWECommit               = "e016041a6ccf8da29906afc9a3f5a8df940a1f78"
	SWERebenchV2Dataset         = "ibragim-badertdinov/swe-rebench-07-2026@2026-07-r4"
	SWERebenchV2DatasetName     = "swe-rebench-07-2026"
	SWERebenchV2TaskCount       = 111
	SWERebenchV2ReleaseDigest   = "cba87306e7cb0018fddd8879f0499d394a0c51b23c47bf33d59802cbda3f67da"
	HarborVersion               = "0.27.0"
	PierVersion                 = "0.3.1"
	CodexClientVersion          = "0.146.0"
	ExplicitCodexClientVersion  = "0.171.0"
	ClaudeClientVersion         = "2.1.207"
	// Pinned Linux/amd64 releases for the Antigravity and Grok benchmark
	// adapters. These versions contribute to benchmark arm identity.
	AntigravityClientVersion          = "1.5.18"
	GrokClientVersion                 = "1.0.25"
	ReportSchemaVersion               = "benchmark-report-v5"
	StorageSchemaVersion              = "benchmark-store-v1"
	TreatmentSchemaVersion            = "benchmark-treatment-v2"
	DeepSWETrialsSourceURL            = "https://deepswe.datacurve.ai/artifacts/v1.1/trials.json"
	SWERebenchV2TrajectoriesSourceURL = "https://huggingface.co/datasets/nebius/SWE-rebench-leaderboard-trajectories/tree/main/data/multilingual_2026_07"
)

// sweRebenchOfflineUngradableTasks lists pinned 2026-07-r4 tasks documented by
// the upstream Harbor release as requiring verifier network access even for the
// Oracle patch, so they cannot be graded under enforced no-network lockdown.
var sweRebenchOfflineUngradableTasks = map[string]bool{
	"livekit__agents-5944":              true,
	"mvanhorn__cli-printing-press-2002": true,
	"ubugeeei-prod__vize-1508":          true,
}

func isSWERebenchOfflineUngradableTask(task string) bool {
	return sweRebenchOfflineUngradableTasks[task]
}

func validTreatmentMode(mode string) bool {
	return mode == TreatmentInstructionsOnly || mode == TreatmentInstructionsAndSkills || mode == TreatmentCustomRunner
}

const (
	adapterCodex                  = "codex"
	adapterClaudeCode             = "claude-code"
	adapterAntigravity            = "antigravity"
	adapterGrok                   = "grok"
	providerClaude                = "claude"
	commandGit                    = "git"
	commandUVX                    = "uvx"
	commandDocker                 = "docker"
	dispatchEvidenceDir           = "agent-layer-dispatch"
	effortNone                    = "none"
	effortLow                     = "low"
	effortMedium                  = "medium"
	effortHigh                    = "high"
	effortXHigh                   = "xhigh"
	effortMax                     = "max"
	statusSuccess                 = "success"
	statusFailed                  = "failed"
	costKindProviderReported      = "provider-reported"
	costKindProviderTotal         = "provider-reported-components"
	costKindProviderUsage         = "provider-usage"
	authCheckEnvironmentPresence  = "environment-presence"
	authCheckJSONFilePresence     = "json-file-presence"
	authCheckOAuthProfilePresence = "oauth-profile-presence"
	authMethodGoogleOAuth         = "google_oauth"
	authMethodJSONFile            = "auth_json"
	dispatchRunStateCompleted     = "completed"
	dispatchRunModeFresh          = "fresh"
	dockerBuildxPlugin            = "docker-buildx"
	dockerComposePlugin           = "docker-compose"
	requiredRoleCodeReviewer      = "code-reviewer"
	requiredRoleImplementer       = "implementer"
	requiredRolePlanReviewer      = "plan-reviewer"
	verdictInconclusive           = "inconclusive"
	verdictBetter                 = "better"
	verdictWorse                  = "worse"
	costAxisLogarithmic           = "logarithmic"
	publishedFable                = "claude-fable-5"
	publishedLuna                 = "gpt-5-6-luna"
	modelGeminiFlashLow           = "gemini-3.5-flash-low"
	modelGeminiFlashMedium        = "gemini-3.5-flash-medium"
	modelGeminiFlashHigh          = "gemini-3.5-flash-high"
	modelGrok45                   = "grok-4.5"
	modelGrok46                   = "grok-4.6"
	pierAgentKwarg                = "--agent-kwarg"
	taskInstructionFile           = "instruction.md"
	taskPreArtifactsFile          = "pre_artifacts.sh"
	taskTOMLFile                  = "task.toml"
	studyResourceTimeoutKey       = "agent_timeout_multiplier"
	studyResourceSchemaKey        = "schema"
	studyResourceSchema           = "deepswe-benchmark-resources-v1"
	agentLayerEnvPath             = ".agent-layer/.env"
	studyInputInstructions        = "instructions"
	studyInputSkills              = "skills"
	studyInputEntryPrompt         = "entry_prompt"
	studyInputRunner              = "runner"
	skillsAgentTimeoutFactor      = 4.0

	antigravityProfileDir               = ".agy/antigravity-cli/"
	antigravityOAuthRelativePath        = antigravityProfileDir + providerhome.AntigravityLegacyToken
	antigravityUnifiedOAuthRelativePath = antigravityProfileDir + providerhome.AntigravityUnifiedToken
	// The pinned 1.5.18 container and verifier replay use the legacy staging name.
	antigravityOAuthStageFile = providerhome.AntigravityLegacyToken
)

// providerDescriptor keeps the benchmark-specific parts of a coordinator in
// one place.  Model remains the serialized study/evidence shape so historical
// Codex and Claude manifests retain their exact bytes.
type providerDescriptor struct {
	Adapter           string
	DispatchAgent     string
	Binary            string
	PierAgent         string
	ClientVersion     string
	CredentialPath    string
	PreflightEvidence string
}

// #nosec G101 -- these are repository-relative credential file locations, not credential values.
var benchmarkProviders = map[string]providerDescriptor{
	adapterCodex:       {Adapter: adapterCodex, DispatchAgent: adapterCodex, Binary: adapterCodex, PierAgent: "AgentLayerCodex", ClientVersion: CodexClientVersion, CredentialPath: ".codex/auth.json", PreflightEvidence: "codex-mcp-preflight.json"},
	adapterClaudeCode:  {Adapter: adapterClaudeCode, DispatchAgent: providerClaude, Binary: providerClaude, PierAgent: "AgentLayerClaudeCode", ClientVersion: ClaudeClientVersion, CredentialPath: ".claude-config/.credentials.json", PreflightEvidence: "claude-mcp-preflight.txt"},
	adapterAntigravity: {Adapter: adapterAntigravity, DispatchAgent: adapterAntigravity, Binary: "agy", PierAgent: "AgentLayerAntigravity", ClientVersion: AntigravityClientVersion, CredentialPath: antigravityUnifiedOAuthRelativePath, PreflightEvidence: "antigravity-mcp-preflight.json"},
	adapterGrok:        {Adapter: adapterGrok, DispatchAgent: adapterGrok, Binary: adapterGrok, PierAgent: "AgentLayerGrok", ClientVersion: GrokClientVersion, CredentialPath: ".grok-config/auth.json", PreflightEvidence: "grok-mcp-preflight.json"},
}

func benchmarkProvider(adapter string) (providerDescriptor, error) {
	provider, ok := benchmarkProviders[adapter]
	if !ok {
		return providerDescriptor{}, fmt.Errorf("unsupported benchmark provider adapter %q", adapter)
	}
	return provider, nil
}

// Treatment modes define the files injected into the provider workspace.
const (
	TreatmentInstructionsOnly      = "instructions-only"
	TreatmentInstructionsAndSkills = "instructions-and-skills"
	TreatmentCustomRunner          = "custom-runner"
)

// Model defines a published model family and its native Pier adapter.
type Model struct {
	Name                  string `json:"name"`
	PublishedIdentifier   string `json:"published_identifier"`
	RuntimeIdentifier     string `json:"runtime_identifier"`
	Adapter               string `json:"adapter"`
	ProviderClientVersion string `json:"provider_client_version"`
}

// historicalModels preserves serialized study identities from earlier releases.
// This is not an availability catalog: new selections use provider/model:effort
// and the executing harness remains the authority on model support.
var historicalModels = []Model{
	{Name: "luna", PublishedIdentifier: publishedLuna, RuntimeIdentifier: "openai/gpt-5.6-luna", Adapter: adapterCodex, ProviderClientVersion: CodexClientVersion},
	{Name: "terra", PublishedIdentifier: "gpt-5-6-terra", RuntimeIdentifier: "openai/gpt-5.6-terra", Adapter: adapterCodex, ProviderClientVersion: CodexClientVersion},
	{Name: "sol", PublishedIdentifier: "gpt-5-6-sol", RuntimeIdentifier: "openai/gpt-5.6-sol", Adapter: adapterCodex, ProviderClientVersion: CodexClientVersion},
	{Name: "sonnet", PublishedIdentifier: "claude-sonnet-5", RuntimeIdentifier: "claude-sonnet-5", Adapter: adapterClaudeCode, ProviderClientVersion: ClaudeClientVersion},
	{Name: "opus", PublishedIdentifier: "claude-opus-4-8", RuntimeIdentifier: "claude-opus-4-8", Adapter: adapterClaudeCode, ProviderClientVersion: ClaudeClientVersion},
	{Name: "fable", PublishedIdentifier: publishedFable, RuntimeIdentifier: publishedFable, Adapter: adapterClaudeCode, ProviderClientVersion: ClaudeClientVersion},
	// Antigravity models are exact `agy models` slugs. The benchmark exports
	// only the CLI's OAuth profile from the same repo-local/keyring boundary
	// used by Agent Layer; conversation and account caches never cross into Pier.
	{Name: modelGeminiFlashLow, PublishedIdentifier: modelGeminiFlashLow, RuntimeIdentifier: modelGeminiFlashLow, Adapter: adapterAntigravity, ProviderClientVersion: AntigravityClientVersion},
	{Name: modelGeminiFlashMedium, PublishedIdentifier: modelGeminiFlashMedium, RuntimeIdentifier: modelGeminiFlashMedium, Adapter: adapterAntigravity, ProviderClientVersion: AntigravityClientVersion},
	{Name: modelGeminiFlashHigh, PublishedIdentifier: modelGeminiFlashHigh, RuntimeIdentifier: modelGeminiFlashHigh, Adapter: adapterAntigravity, ProviderClientVersion: AntigravityClientVersion},
	{Name: modelGrok45, PublishedIdentifier: modelGrok45, RuntimeIdentifier: modelGrok45, Adapter: adapterGrok, ProviderClientVersion: GrokClientVersion},
	{Name: modelGrok46, PublishedIdentifier: modelGrok46, RuntimeIdentifier: modelGrok46, Adapter: adapterGrok, ProviderClientVersion: GrokClientVersion},
}

// supportedEfforts is the evidence-level vocabulary.  Legacy coordinator
// parsing intentionally remains narrower in legacyEfforts below.
var supportedEfforts = []string{effortNone, "minimal", effortLow, effortMedium, effortHigh, effortXHigh, effortMax}
var legacyEfforts = []string{effortLow, effortMedium, effortHigh, effortXHigh, effortMax}

// ParseModelSelection parses an explicit provider/model:effort identity or an
// immutable historical family:effort identity. Parsing is offline; it does not
// claim that the executing harness supports the selected model.
func ParseModelSelection(value string) (Model, string, error) {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Model{}, "", fmt.Errorf("model %q must be in the form <model>:<effort>", value)
	}
	if provider, identifier, qualified := strings.Cut(parts[0], "/"); qualified {
		adapter := provider
		if adapter == providerClaude {
			adapter = adapterClaudeCode
		}
		descriptor, err := benchmarkProvider(adapter)
		if err != nil {
			return Model{}, "", err
		}
		if strings.TrimSpace(identifier) != identifier || identifier == "" || strings.ContainsAny(identifier, "\r\n\t") || strings.TrimSpace(parts[1]) != parts[1] {
			return Model{}, "", fmt.Errorf("invalid explicit model selection %q", value)
		}
		runtimeIdentifier := identifier
		clientVersion := descriptor.ClientVersion
		if adapter == adapterCodex {
			runtimeIdentifier = "openai/" + identifier
			clientVersion = ExplicitCodexClientVersion
		}
		return Model{Name: parts[0], PublishedIdentifier: parts[0], RuntimeIdentifier: runtimeIdentifier,
			Adapter: adapter, ProviderClientVersion: clientVersion}, parts[1], nil
	}
	for _, model := range historicalModels {
		if model.Name != strings.ToLower(parts[0]) {
			continue
		}
		effort := strings.ToLower(parts[1])
		if model.Adapter == adapterAntigravity {
			if slugEffort, ok := antigravitySlugEffort(model.RuntimeIdentifier); !ok {
				return Model{}, "", fmt.Errorf("antigravity model %q must be an exact Gemini slug ending in -low, -medium, or -high", model.RuntimeIdentifier)
			} else if effort != slugEffort {
				return Model{}, "", fmt.Errorf("antigravity model %q requires reasoning effort %q, got %q", model.RuntimeIdentifier, slugEffort, parts[1])
			}
			return model, effort, nil
		}
		if model.Adapter == adapterGrok {
			if slices.Contains(grokEfforts, effort) {
				return model, effort, nil
			}
			return Model{}, "", fmt.Errorf("unsupported Grok reasoning effort %q (supported: %s)", parts[1], strings.Join(grokEfforts, ", "))
		}
		if slices.Contains(legacyEfforts, effort) {
			return model, effort, nil
		}
		return Model{}, "", fmt.Errorf("unsupported reasoning effort %q (supported: %s)", parts[1], strings.Join(legacyEfforts, ", "))
	}
	return Model{}, "", fmt.Errorf("unsupported model shorthand %q; use <provider>/<model>:<effort> for a model selected from the harness", parts[0])
}

var grokEfforts = []string{effortNone, "minimal", effortLow, effortMedium, effortHigh, effortXHigh, effortMax}

func antigravitySlugEffort(slug string) (string, bool) {
	for _, effort := range []string{effortLow, effortMedium, effortHigh} {
		if strings.HasSuffix(slug, "-"+effort) {
			return effort, true
		}
	}
	return "", false
}

func modelNameForPublished(identifier string) string {
	for _, model := range historicalModels {
		if model.PublishedIdentifier == identifier {
			return model.Name
		}
	}
	return identifier
}

func historicalPublishedModelIdentifiers() []string {
	identifiers := make([]string, 0, len(historicalModels))
	for _, model := range historicalModels {
		identifiers = append(identifiers, model.PublishedIdentifier)
	}
	return identifiers
}

func validTaskName(source, task string) bool {
	if task == "" || len(task) > 160 {
		return false
	}
	if !isSWERebenchSource(source) {
		for _, character := range task {
			if (character >= 'a' && character <= 'z') ||
				(character >= '0' && character <= '9') ||
				character == '-' {
				continue
			}
			return false
		}
		return true
	}
	for index, character := range task {
		isAlnum := (character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9')
		if isAlnum || (index > 0 && (character == '-' || character == '_')) {
			continue
		}
		return false
	}
	return true
}

func validRequiredDispatchRole(role string) bool {
	switch role {
	case requiredRoleCodeReviewer, requiredRoleImplementer, requiredRolePlanReviewer:
		return true
	default:
		return false
	}
}

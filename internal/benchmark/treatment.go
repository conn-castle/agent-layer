package benchmark

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	alconfig "github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/version"
)

const treatmentContainerRoot = "/app"

const studyTreatmentPinSchema = "deepswe-study-treatment-pin-v1"
const treatmentRuntimeSourceRelease = "release"

var benchmarkReleaseHTTPClient = &http.Client{Timeout: 30 * time.Second}
var benchmarkReleasesBaseURL = update.ReleasesBaseURL
var renameStudyTreatmentPin = os.Rename

// benchmarkSyncSystem keeps generated treatment projections content-addressed.
// Ordinary syncs retain their real trust-decision timestamp; the synthetic
// benchmark root /app has no user decision time and must be byte-stable.
type benchmarkSyncSystem struct {
	sync.RealSystem
}

// OmitInstalledExecutable keeps staging independent of the host al installation.
func (benchmarkSyncSystem) OmitInstalledExecutable() bool {
	return true
}

func (benchmarkSyncSystem) Now() time.Time {
	return time.Unix(0, 0).UTC()
}

//go:embed assets/pier_agent_layer.py assets/pier_agent_layer_swerebench.py assets/al_dispatch_gate.py assets/pricing.yaml
var treatmentAssets embed.FS

func pierAdapterIdentityBytes(baseAdapter, sweAdapter []byte) string {
	if len(sweAdapter) == 0 {
		return digestBytes(baseAdapter)
	}
	return digestBytes([]byte(
		"pier_agent_layer.py\x00" + digestBytes(baseAdapter) + "\n" +
			"pier_agent_layer_swerebench.py\x00" + digestBytes(sweAdapter) + "\n",
	))
}

func embeddedPierAdapterSHA256() (string, error) {
	return embeddedPierAdapterSHA256ForSource(BenchmarkSourceDeepSWE)
}

func embeddedPierAdapterSHA256ForSource(source string) (string, error) {
	baseAdapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		return "", fmt.Errorf("read embedded Pier adapter: %w", err)
	}
	if !isSWERebenchSource(source) {
		return pierAdapterIdentityBytes(baseAdapter, nil), nil
	}
	sweAdapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer_swerebench.py")
	if err != nil {
		return "", fmt.Errorf("read embedded SWE-rebench Pier adapter: %w", err)
	}
	return pierAdapterIdentityBytes(baseAdapter, sweAdapter), nil
}

// TreatmentBundle is the secret-free, immutable effective Agent Layer input.
type TreatmentBundle struct {
	Root              string            `json:"root"`
	Manifest          TreatmentManifest `json:"manifest"`
	ManifestHash      string            `json:"manifest_hash"`
	LinuxArchitecture string            `json:"linux_architecture"`
	LinuxBinary       string            `json:"linux_binary"`
	LinuxBinarySHA256 string            `json:"linux_binary_sha256"`
	AdapterPath       string            `json:"adapter_path"`
	AdapterSHA256     string            `json:"adapter_sha256"`
	TemplatesCommit   string            `json:"templates_commit,omitempty"`
	TemplatesDirty    bool              `json:"templates_dirty"`
	// CredentialNames names the *only* host values that may cross the task
	// boundary. Values are never part of a bundle, manifest, or pin.
	CredentialNames   []string `json:"credential_names,omitempty"`
	RuntimeSourceKind string   `json:"runtime_source_kind"`
	RuntimeVersion    string   `json:"runtime_version,omitempty"`
}

// TreatmentManifest names only files that were actually injected. It cannot
// contain .env, project memory, runtime state, temporary data, or credentials.
type TreatmentManifest struct {
	SchemaVersion          string                  `json:"schema_version"`
	Mode                   string                  `json:"mode"`
	AgentTimeoutMultiplier float64                 `json:"agent_timeout_multiplier"`
	Files                  []TreatmentFile         `json:"files"`
	RequiredRoles          []string                `json:"required_dispatch_roles"`
	DispatchConfig         TreatmentDispatchConfig `json:"dispatch_config,omitempty"`
}

// TreatmentFile is the content-addressed declaration for one injected file.
type TreatmentFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// studyTreatmentPin is the immutable pin written by the study runner. It is
// deliberately separate from the predecessor matrix pin format, which is read
// only as historical evidence during recovery.
type studyTreatmentPin struct {
	SchemaVersion     string            `json:"schema_version"`
	PinID             string            `json:"pin_id"`
	Architecture      string            `json:"architecture"`
	ManifestHash      string            `json:"manifest_hash"`
	Manifest          TreatmentManifest `json:"manifest"`
	LinuxBinarySHA256 string            `json:"linux_binary_sha256,omitempty"`
	AdapterSHA256     string            `json:"adapter_sha256"`
	TemplatesCommit   string            `json:"templates_commit,omitempty"`
	TemplatesDirty    bool              `json:"templates_dirty"`
	CredentialNames   []string          `json:"credential_names,omitempty"`
	RuntimeSourceKind string            `json:"runtime_source_kind"`
	RuntimeVersion    string            `json:"runtime_version,omitempty"`
}

// pinStudyTreatmentBundle promotes the complete secret-free effective bundle
// before identity/evidence state is created. The pin is addressed solely by
// its verified manifest content, so it can be reused without trusting a
// mutable staging directory.
func pinStudyTreatmentBundle(repoRoot string, bundle *TreatmentBundle) (*TreatmentBundle, error) {
	return pinStudyTreatmentBundleForSource(repoRoot, BenchmarkSourceDeepSWE, bundle)
}

func pinStudyTreatmentBundleForSource(repoRoot, source string, bundle *TreatmentBundle) (*TreatmentBundle, error) {
	if bundle == nil || bundle.ManifestHash == "" {
		return nil, fmt.Errorf("study treatment bundle is missing its manifest")
	}
	if bundle.LinuxArchitecture != benchmarkTaskContainerArchitecture {
		return nil, fmt.Errorf("study treatment bundle has unsupported task architecture %q", bundle.LinuxArchitecture)
	}
	stagedRoot := bundle.Root
	actual, err := treatmentManifest(bundle.Root, bundle.Manifest.Mode, bundle.Manifest.RequiredRoles, bundle.Manifest.DispatchConfig)
	if err != nil {
		return nil, fmt.Errorf("validate complete study bundle: %w", err)
	}
	hash, err := hashCanonical(actual)
	if err != nil || hash != bundle.ManifestHash {
		return nil, fmt.Errorf("study treatment bundle content does not match its manifest")
	}
	root := studyTreatmentPinRootForSource(repoRoot, source, bundle.ManifestHash)
	pinPath := filepath.Join(root, "pin.json")
	if _, err := os.Stat(pinPath); err == nil {
		pinned, err := loadPinnedStudyTreatmentBundle(root, bundle)
		if err != nil {
			return nil, err
		}
		_ = os.RemoveAll(stagedRoot)
		return pinned, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect study bundle pin: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(filepath.Dir(root), ".study-pin-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := copyRequiredTree(bundle.Root, filepath.Join(stage, "bundle")); err != nil {
		return nil, err
	}
	pin := studyTreatmentPin{SchemaVersion: studyTreatmentPinSchema, PinID: bundle.ManifestHash, ManifestHash: bundle.ManifestHash, Manifest: bundle.Manifest, Architecture: bundle.LinuxArchitecture, AdapterSHA256: bundle.AdapterSHA256, LinuxBinarySHA256: bundle.LinuxBinarySHA256, TemplatesCommit: bundle.TemplatesCommit, TemplatesDirty: bundle.TemplatesDirty, CredentialNames: bundle.CredentialNames, RuntimeSourceKind: bundle.RuntimeSourceKind, RuntimeVersion: bundle.RuntimeVersion}
	if err := writeJSON(filepath.Join(stage, "pin.json"), pin); err != nil {
		return nil, err
	}
	if err := renameStudyTreatmentPin(stage, root); err != nil {
		if _, statErr := os.Stat(pinPath); statErr != nil {
			return nil, fmt.Errorf("publish study bundle pin: %w", err)
		}
	}
	// A failed rename can mean another process won publication. Always reopen
	// and validate the pin it published, rather than validating that directory
	// with this caller's metadata.
	pinned, err := loadPinnedStudyTreatmentBundle(root, bundle)
	if err != nil {
		return nil, err
	}
	_ = os.RemoveAll(stagedRoot)
	return pinned, nil
}

func studyTreatmentPinRoot(repoRoot, manifestHash string) string {
	return studyTreatmentPinRootForSource(repoRoot, BenchmarkSourceDeepSWE, manifestHash)
}

func studyTreatmentPinRootForSource(repoRoot, source, manifestHash string) string {
	return filepath.Join(benchmarkStateRoot(repoRoot, source), "study-pins", manifestHash)
}

// loadPinnedStudyTreatmentBundle treats the persisted pin as the authority for
// both metadata and content. expected is used only to reject a different
// immutable identity; validation itself is performed from the pin read from
// disk so a concurrent publisher cannot be accepted under caller metadata.
func loadPinnedStudyTreatmentBundle(root string, expected *TreatmentBundle) (*TreatmentBundle, error) {
	var pin studyTreatmentPin
	pinPath := filepath.Join(root, "pin.json")
	if err := readStudyJSON(pinPath, &pin); err != nil {
		return nil, fmt.Errorf("read study bundle pin: %w", err)
	}
	pinned, err := studyTreatmentBundleFromPin(root, pin)
	if err != nil {
		return nil, err
	}
	if !sameStudyTreatmentPinIdentity(pin, expected) {
		return nil, fmt.Errorf("study bundle pin %s conflicts with immutable content", expected.ManifestHash)
	}
	if err := validatePinnedStudyBundle(pinned); err != nil {
		return nil, err
	}
	return pinned, nil
}

func studyTreatmentBundleFromPin(root string, pin studyTreatmentPin) (*TreatmentBundle, error) {
	if pin.SchemaVersion != studyTreatmentPinSchema || pin.PinID == "" || pin.PinID != pin.ManifestHash ||
		pin.Architecture != benchmarkTaskContainerArchitecture || pin.ManifestHash == "" || pin.AdapterSHA256 == "" {
		return nil, fmt.Errorf("study bundle pin %s conflicts with immutable content: corrupt immutable metadata", pin.ManifestHash)
	}
	manifestHash, err := hashCanonical(pin.Manifest)
	if err != nil || manifestHash != pin.ManifestHash {
		return nil, fmt.Errorf("study bundle pin %s has a corrupt immutable manifest", pin.ManifestHash)
	}
	bundleRoot := filepath.Join(root, "bundle")
	adapterFile := "pier_agent_layer.py"
	if slices.ContainsFunc(pin.Manifest.Files, func(file TreatmentFile) bool {
		return file.Path == "adapter/pier_agent_layer_swerebench.py"
	}) {
		adapterFile = "pier_agent_layer_swerebench.py"
	}
	bundle := &TreatmentBundle{
		Root:              bundleRoot,
		Manifest:          pin.Manifest,
		ManifestHash:      pin.ManifestHash,
		LinuxArchitecture: pin.Architecture,
		AdapterPath:       filepath.Join(bundleRoot, "adapter", adapterFile),
		AdapterSHA256:     pin.AdapterSHA256,
		TemplatesCommit:   pin.TemplatesCommit,
		TemplatesDirty:    pin.TemplatesDirty,
		CredentialNames:   append([]string(nil), pin.CredentialNames...),
		RuntimeSourceKind: pin.RuntimeSourceKind,
		RuntimeVersion:    pin.RuntimeVersion,
		LinuxBinarySHA256: pin.LinuxBinarySHA256,
	}
	if bundle.LinuxBinarySHA256 != "" {
		bundle.LinuxBinary = filepath.Join(bundleRoot, ".agent-layer", "bin", "al-linux-"+bundle.LinuxArchitecture)
	}
	return bundle, nil
}

func sameStudyTreatmentPinIdentity(pin studyTreatmentPin, expected *TreatmentBundle) bool {
	if expected == nil {
		return false
	}
	expectedManifestHash, err := hashCanonical(expected.Manifest)
	return err == nil && expectedManifestHash == expected.ManifestHash &&
		pin.PinID == expected.ManifestHash && pin.Architecture == expected.LinuxArchitecture &&
		pin.ManifestHash == expected.ManifestHash && pin.AdapterSHA256 == expected.AdapterSHA256 &&
		pin.LinuxBinarySHA256 == expected.LinuxBinarySHA256 && pin.TemplatesCommit == expected.TemplatesCommit &&
		pin.TemplatesDirty == expected.TemplatesDirty && pin.RuntimeSourceKind == expected.RuntimeSourceKind &&
		pin.RuntimeVersion == expected.RuntimeVersion &&
		strings.Join(pin.CredentialNames, "\x00") == strings.Join(expected.CredentialNames, "\x00")
}

// validatePinnedStudyBundle rehashes every declared byte on every reuse. The
// manifest enumerates the complete bundle, so added files are rejected too.
func validatePinnedStudyBundle(bundle *TreatmentBundle) error {
	manifest, err := treatmentManifest(bundle.Root, bundle.Manifest.Mode, bundle.Manifest.RequiredRoles, bundle.Manifest.DispatchConfig)
	if err != nil {
		return fmt.Errorf("rehash pinned study bundle: %w", err)
	}
	hash, err := hashCanonical(manifest)
	if err != nil || hash != bundle.ManifestHash || !slices.Equal(manifest.Files, bundle.Manifest.Files) {
		return fmt.Errorf("pinned study bundle content differs from immutable manifest")
	}
	if bundle.AdapterSHA256 != "" {
		adapterData, readErr := os.ReadFile(bundle.AdapterPath)
		if readErr != nil {
			return fmt.Errorf("read pinned adapter: %w", readErr)
		}
		var actualAdapterHash string
		if filepath.Base(bundle.AdapterPath) == "pier_agent_layer_swerebench.py" {
			baseData, baseErr := os.ReadFile(filepath.Join(filepath.Dir(bundle.AdapterPath), "pier_agent_layer.py")) // #nosec G304 -- sibling adapter inside validated pinned bundle.
			if baseErr != nil {
				return fmt.Errorf("read pinned base adapter: %w", baseErr)
			}
			actualAdapterHash = pierAdapterIdentityBytes(baseData, adapterData)
		} else {
			actualAdapterHash = pierAdapterIdentityBytes(adapterData, nil)
		}
		if !strings.EqualFold(bundle.AdapterSHA256, actualAdapterHash) {
			return fmt.Errorf("pinned adapter bytes differ from immutable manifest")
		}
	}
	if bundle.LinuxBinarySHA256 != "" {
		data, readErr := os.ReadFile(bundle.LinuxBinary)
		if readErr != nil {
			return fmt.Errorf("read pinned runtime: %w", readErr)
		}
		if !strings.EqualFold(bundle.LinuxBinarySHA256, digestBytes(data)) {
			return fmt.Errorf("pinned runtime bytes differ from immutable manifest")
		}
	}
	return nil
}

// BuildStudyTreatmentBundle stages the immutable input snapshot prepared for
// an experiment. A distributed study is reproducible from those declared bytes
// and the runner assets embedded in this executable alone. Its runtime target
// is the certified task container, not the machine preparing the study.
func BuildStudyTreatmentBundle(repoRoot string, experiment preparedStudyExperiment) (*TreatmentBundle, error) {
	return buildStudyTreatmentBundleForSource(BenchmarkSourceDeepSWE, repoRoot, experiment)
}

func buildStudyTreatmentBundleForSource(source, repoRoot string, experiment preparedStudyExperiment) (*TreatmentBundle, error) {
	targetArch := benchmarkTaskContainerArchitecture
	mode := TreatmentInstructionsOnly
	switch {
	case experiment.Runner != "":
		mode = TreatmentCustomRunner
	case experiment.Skills != "":
		mode = TreatmentInstructionsAndSkills
	}
	stageParent := filepath.Join(repoRoot, projectpaths.Cache)
	if err := os.MkdirAll(stageParent, 0o700); err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(stageParent, "benchmark-study-treatment-")
	if err != nil {
		return nil, fmt.Errorf("create study treatment staging: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(root)
		}
	}()
	layer := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(layer, 0o700); err != nil {
		return nil, err
	}
	if experiment.Config == "" {
		return nil, fmt.Errorf("study Agent Layer experiment requires config")
	}
	config := experiment.inputs.Config
	if config == "" {
		return nil, fmt.Errorf("study input snapshot is missing config")
	}
	configBytes, err := os.ReadFile(config) // #nosec G304 -- explicit study input validated before staging.
	if err != nil {
		return nil, fmt.Errorf("read study config: %w", err)
	}
	mcpContract, credentialNames, err := studyMCPContract(configBytes, config)
	if err != nil {
		return nil, fmt.Errorf("validate secret-free effective config: %w", err)
	}
	if err := validateTreatmentInstructionDependencies(experiment.inputs.Instructions); err != nil {
		return nil, err
	}
	for _, input := range []struct{ name, path string }{{studyInputInstructions, experiment.inputs.Instructions}, {studyInputSkills, experiment.inputs.Skills}} {
		if input.path == "" {
			if err := os.MkdirAll(filepath.Join(layer, input.name), 0o700); err != nil {
				return nil, err
			}
			continue
		}
		if err := copyRequiredTree(input.path, filepath.Join(layer, input.name)); err != nil {
			return nil, err
		}
	}
	if mode == TreatmentInstructionsAndSkills {
		if experiment.EntryPrompt == "" {
			return nil, fmt.Errorf("study skills experiment requires entry_prompt")
		}
		if experiment.inputs.EntryPrompt == "" {
			return nil, fmt.Errorf("study input snapshot is missing entry_prompt")
		}
		prompt, err := readRegularNonempty(experiment.inputs.EntryPrompt)
		if err != nil {
			return nil, fmt.Errorf("read study entry_prompt: %w", err)
		}
		if bytes.Count(prompt, []byte("{{task}}")) != 1 {
			return nil, fmt.Errorf("study entry_prompt must contain exactly one literal {{task}} placeholder")
		}
		if err := os.WriteFile(filepath.Join(root, "workflow-prompt.md"), prompt, 0o600); err != nil {
			return nil, err
		}
	}
	// Sync needs syntactically resolved values to render normal client
	// projections. Use disposable sentinel values, then restore the canonical
	// empty marker before the bundle is hashed or uploaded.
	placeholderEnv := ""
	for _, name := range credentialNames {
		placeholderEnv += name + "=benchmark-placeholder\n"
	}
	if err := os.WriteFile(filepath.Join(layer, ".env"), []byte(placeholderEnv), 0o600); err != nil { // #nosec G703 -- layer is the controlled private staging root.
		return nil, err
	}
	// These are normal Agent Layer source inputs, deliberately generated empty
	// for a study rather than copied from the runner's source checkout.
	for _, name := range []string{"commands.allow", "gitignore.block"} {
		if err := os.WriteFile(filepath.Join(layer, name), nil, 0o600); err != nil {
			return nil, err
		}
	}
	// Preserve historical study layouts by establishing ordering in this disposable stage.
	stagedConfig := filepath.Join(layer, "config.toml")
	orderedConfig, err := alconfig.MigrateInstructionOrderFS(os.DirFS(root), root, string(configBytes))
	if err != nil {
		return nil, err
	}
	if (mode == TreatmentInstructionsAndSkills || mode == TreatmentCustomRunner) && experiment.model.Adapter == adapterCodex {
		orderedConfig, err = configureStudyCodexHome(orderedConfig)
		if err != nil {
			return nil, err
		}
	}
	if err := os.WriteFile(stagedConfig, []byte(orderedConfig), 0o600); err != nil { // #nosec G703 -- stagedConfig is inside the controlled private staging root.
		return nil, err
	}
	if _, err := sync.RunWithSystemFS(benchmarkSyncSystem{}, os.DirFS(root), root); err != nil {
		return nil, fmt.Errorf("synchronize staged study inputs: %w", err)
	}
	if err := materializeTreatmentInstructions(root); err != nil {
		return nil, fmt.Errorf("materialize bundled instructions: %w", err)
	}
	if err := os.WriteFile(filepath.Join(layer, ".env"), []byte("# Intentionally empty; provider authentication is injected separately.\n"), 0o600); err != nil {
		return nil, err
	}
	if err := writeStudyMCPPreflight(filepath.Join(root, "mcp-preflight.json"), mcpContract); err != nil {
		return nil, fmt.Errorf("write MCP preflight contract: %w", err)
	}
	if err := rewriteTreatmentProjectionRoot(root, root, treatmentContainerRoot); err != nil {
		return nil, err
	}
	if experiment.inputs.SkillsSource != "" {
		if err := copyRequiredFile(experiment.inputs.SkillsSource, filepath.Join(root, "skills-source.json")); err != nil {
			return nil, err
		}
	}
	if mode == TreatmentCustomRunner {
		if experiment.inputs.Runner == "" {
			return nil, fmt.Errorf("study input snapshot is missing runner")
		}
		archive, err := packRunnerArchive(experiment.inputs.Runner, maxStudyRunnerBytes)
		if err != nil {
			return nil, fmt.Errorf("stage study runner: %w", err)
		}
		if err := os.WriteFile(filepath.Join(root, runnerArchiveFile), archive, 0o600); err != nil {
			return nil, fmt.Errorf("write staged runner archive: %w", err)
		}
	}
	hasDispatchPolicy := mode == TreatmentInstructionsAndSkills || mode == TreatmentCustomRunner
	dispatch := defaultTreatmentDispatchConfig(experiment.model, experiment.effort)
	roles := append([]string(nil), experiment.RequiredDispatchRoles...)
	if !hasDispatchPolicy {
		dispatch = TreatmentDispatchConfig{}
		roles = nil
	} else {
		data, marshalErr := json.Marshal(dispatch)
		if marshalErr != nil {
			return nil, fmt.Errorf("encode study dispatch targets: %w", marshalErr)
		}
		if err := os.WriteFile(filepath.Join(root, "dispatch-targets.json"), append(data, '\n'), 0o600); err != nil {
			return nil, err
		}
		if mode == TreatmentInstructionsAndSkills {
			if _, err := expectedDispatchSlots(roles, dispatch); err != nil {
				return nil, err
			}
		} else {
			roles = nil
		}
	}
	adapter, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
	if err != nil {
		return nil, err
	}
	adapterDir := filepath.Join(root, "adapter")
	if err := os.MkdirAll(adapterDir, 0o700); err != nil {
		return nil, err
	}
	adapterPath := filepath.Join(adapterDir, "pier_agent_layer.py")
	if err := os.WriteFile(adapterPath, adapter, 0o600); err != nil {
		return nil, err
	}
	if isSWERebenchSource(source) {
		sweAdapter, readErr := treatmentAssets.ReadFile("assets/pier_agent_layer_swerebench.py")
		if readErr != nil {
			return nil, readErr
		}
		adapterPath = filepath.Join(adapterDir, "pier_agent_layer_swerebench.py")
		if err := os.WriteFile(adapterPath, sweAdapter, 0o600); err != nil {
			return nil, err
		}
	}
	if hasDispatchPolicy {
		gate, err := treatmentAssets.ReadFile("assets/al_dispatch_gate.py")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(root, "adapter", "al_dispatch_gate.py"), gate, 0o600); err != nil {
			return nil, err
		}
	}
	// Every Agent Layer experiment needs the exact matching runtime: config-only
	// and instructions-only projections can contain normal MCP entries even when
	// they do not activate dispatch skills.
	sourceRoot, sourceState, binaryDirty, development, err := verifiedDevelopmentSourceCheckout()
	if err != nil {
		return nil, err
	}
	sourceKind, runtimeVersion := "development", ""
	var binary, binaryHash string
	if development {
		binary, binaryHash, err = buildDevelopmentLinuxBinary(sourceRoot, root, targetArch)
	} else {
		sourceKind = treatmentRuntimeSourceRelease
		binary, binaryHash, runtimeVersion, err = downloadReleasedLinuxBinary(root, targetArch)
	}
	if err != nil {
		return nil, err
	}
	if development {
		builtState, err := readDevelopmentSourceState(sourceRoot)
		if err != nil {
			return nil, err
		}
		if builtState != sourceState {
			return nil, fmt.Errorf("development source checkout changed while building matching Linux Agent Layer binary")
		}
	}
	// Hash only after every effective adapter/runtime byte has been staged.
	// This is the content that is later atomically pinned and identified.
	manifest, err := treatmentManifest(root, mode, roles, dispatch)
	if err != nil {
		return nil, err
	}
	manifestHash, err := hashCanonical(manifest)
	if err != nil {
		return nil, err
	}
	adapterSHA256, err := embeddedPierAdapterSHA256ForSource(source)
	if err != nil {
		return nil, err
	}
	cleanup = false
	return &TreatmentBundle{Root: root, Manifest: manifest, ManifestHash: manifestHash, LinuxArchitecture: targetArch, LinuxBinary: binary, LinuxBinarySHA256: binaryHash, AdapterPath: adapterPath, AdapterSHA256: adapterSHA256, TemplatesCommit: sourceState.commit, TemplatesDirty: sourceState.dirty || binaryDirty, CredentialNames: credentialNames, RuntimeSourceKind: sourceKind, RuntimeVersion: runtimeVersion}, nil
}

func configureStudyCodexHome(content string) (string, error) {
	var config map[string]any
	if err := toml.Unmarshal([]byte(content), &config); err != nil {
		return "", fmt.Errorf("read benchmark Codex configuration: %w", err)
	}
	agents, _ := config["agents"].(map[string]any)
	codex, _ := agents["codex"].(map[string]any)
	if codex == nil || codex["enabled"] != true {
		return "", fmt.Errorf("benchmark Codex dispatch treatment requires agents.codex.enabled = true")
	}
	if codex["local_config_dir"] == true {
		return content, nil
	}
	// Coordinator and dispatched clients must share the staged home so every
	// session is authenticated and collected for cost accounting.
	codex["local_config_dir"] = true
	data, err := toml.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("write benchmark Codex configuration: %w", err)
	}
	return string(data), nil
}

func validateTreatmentInstructionDependencies(root string) error {
	if root == "" {
		return nil
	}
	// Treatment manifests deliberately exclude project memory and personal
	// context. Fail before provider execution when instructions mandate known
	// project-state documents or persona guides instead of silently giving only
	// the treatment arm failed reads.
	projectStateNames := map[string]bool{
		"backlog.md": true, "commands.md": true, "context.md": true,
		"decisions.md": true, "issues.md": true, "memory.md": true, "roadmap.md": true,
	}
	restricted, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("open study instructions: %w", err)
	}
	defer func() { _ = restricted.Close() }()
	return fs.WalkDir(restricted.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		data, err := restricted.ReadFile(path)
		if err != nil {
			return err
		}
		for _, field := range instructionReferenceFields(string(data)) {
			reference, normalized := normalizeInstructionReference(field)
			if projectStateNames[filepath.Base(normalized)] || strings.HasPrefix(normalized, "guides/") {
				return fmt.Errorf(
					"study instructions %s reference excluded project-local file %s; provide self-contained benchmark instructions",
					filepath.ToSlash(path), reference,
				)
			}
		}
		return nil
	})
}

var markdownLinkDestinationPattern = regexp.MustCompile(`\[[^\]]*\]\(\s*<?([^)\s>]+)>?`)

func instructionReferenceFields(data string) []string {
	fields := strings.Fields(data)
	matches := markdownLinkDestinationPattern.FindAllStringSubmatch(data, -1)
	if len(matches) == 0 {
		return fields
	}
	refs := append([]string(nil), fields...)
	for _, match := range matches {
		refs = append(refs, match[1])
	}
	return refs
}

func normalizeInstructionReference(field string) (string, string) {
	reference := strings.Trim(field, "`'\",;:()[]{}<>")
	reference = strings.TrimRight(reference, ".")
	if cut := strings.IndexAny(reference, "#?"); cut >= 0 {
		reference = reference[:cut]
	}
	normalized := strings.ToLower(strings.TrimPrefix(filepath.ToSlash(reference), "./"))
	return reference, normalized
}

// materializeTreatmentInstructions keeps the transport bundle regular-file-only.
// The adapter runs the bundled al sync before the agent, restoring the native
// instruction link. Unexpected links remain subject to the strict bundle checks.
func materializeTreatmentInstructions(root string) error {
	path := filepath.Join(root, sync.ClaudeInstructionsPath)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	target, err := os.Readlink(path)
	if err != nil {
		return err
	}
	if target != sync.ClaudeInstructionsTarget {
		return nil
	}
	canonical := filepath.Join(filepath.Dir(path), target)
	info, err = os.Lstat(canonical)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("canonical treatment instructions must be a regular file: %s", canonical)
	}
	data, err := os.ReadFile(canonical) // #nosec G304 -- exact generated target in the private synced staging root.
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, data, 0o600)
}

// rewriteTreatmentProjectionRoot replaces every occurrence of from, and of its
// symlink-resolved spelling, with to in all files under root. Contract: a
// symlink or other non-regular file anywhere under root is an error.
func rewriteTreatmentProjectionRoot(root, from, to string) error {
	if strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" || from == to {
		return fmt.Errorf("treatment projection root rewrite requires distinct non-empty paths")
	}
	canonicalFrom, err := filepath.EvalSymlinks(from)
	if err != nil {
		return fmt.Errorf("resolve treatment projection root: %w", err)
	}
	restricted, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = restricted.Close() }()
	fromPaths := [][]byte{[]byte(filepath.ToSlash(from))}
	if canonical := []byte(filepath.ToSlash(canonicalFrom)); !bytes.Equal(canonical, fromPaths[0]) {
		fromPaths = append(fromPaths, canonical)
	}
	sort.Slice(fromPaths, func(i, j int) bool { return len(fromPaths[i]) > len(fromPaths[j]) })
	toBytes := []byte(filepath.ToSlash(to))
	replaceRoot := func(data []byte) []byte {
		for _, fromBytes := range fromPaths {
			data = bytes.ReplaceAll(data, fromBytes, toBytes)
		}
		return data
	}
	return fs.WalkDir(restricted.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		return rewriteTreatmentFile(restricted, path, entry, replaceRoot)
	})
}

// rewriteTreatmentFile replaces the staged file at path, described by entry,
// with rewrite's result when that differs, keeping its permissions. Contract:
// a symlink or other non-regular entry is an error, and rewrite must return a
// new slice rather than modify its input.
func rewriteTreatmentFile(restricted *os.Root, path string, entry fs.DirEntry, rewrite func([]byte) []byte) error {
	if !entry.Type().IsRegular() {
		return fmt.Errorf("treatment contains non-regular file %s", filepath.ToSlash(path))
	}
	data, err := restricted.ReadFile(path)
	if err != nil {
		return err
	}
	rewritten := rewrite(data)
	if bytes.Equal(data, rewritten) {
		return nil
	}
	info, err := entry.Info()
	if err != nil {
		return err
	}
	return restricted.WriteFile(path, rewritten, info.Mode().Perm())
}

func copyRequiredFile(source, destination string) error {
	return copyFileWithMode(source, destination, 0o600)
}

func copyFileWithMode(source, destination string, mode fs.FileMode) error {
	data, err := os.ReadFile(source) // #nosec G304 -- source is an explicit study input or verified evidence path.
	if err != nil {
		return fmt.Errorf("read %s: %w", source, err)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(destination, data, mode); err != nil { // #nosec G703 -- destination is constructed from the controlled temporary bundle root.
		return err
	}
	return os.Chmod(destination, mode) // #nosec G302 -- explicit 0600 or 0700 owner-only mode for staged inputs and evidence.
}

func copyRequiredTree(source, destination string) error {
	return copyBoundedRequiredTree(source, destination, 0, false)
}

func copyRunnerSnapshotTree(source, destination string, maxBytes int64) error {
	return copyBoundedRequiredTree(source, destination, maxBytes, true)
}

func copyBoundedRequiredTree(source, destination string, maxBytes int64, preserveExec bool) error {
	info, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("read %s: %w", source, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("required projection %s is not a directory", source)
	}
	var totalBytes int64
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("effective projection contains non-regular file %s", path)
		}
		mode := fs.FileMode(0o600)
		if maxBytes > 0 || preserveExec {
			fileInfo, infoErr := entry.Info()
			if infoErr != nil {
				return infoErr
			}
			if maxBytes > 0 {
				totalBytes += fileInfo.Size()
				if totalBytes > maxBytes {
					return fmt.Errorf("directory exceeds maximum total size of %d bytes", maxBytes)
				}
			}
			if preserveExec && fileInfo.Mode()&0o111 != 0 {
				mode = 0o700
			}
		}
		return copyFileWithMode(path, target, mode)
	})
}

// packRunnerArchive validates a custom-runner directory and packs it into one
// deterministic gzipped tar archive shared by study identity hashing, size
// enforcement, bundle staging, and Dockerfile materialization.
func packRunnerArchive(root string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("must be a directory")
	}
	var totalBytes int64
	var dirs []string
	var files []string
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if entry.IsDir() {
			if relative != "." {
				dirs = append(dirs, filepath.ToSlash(relative))
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("contains non-regular file %s", path)
		}
		clean := filepath.ToSlash(filepath.Join(studyInputRunner, relative))
		if isForbiddenTreatmentPath(clean) {
			return fmt.Errorf("contains forbidden content %s", filepath.ToSlash(relative))
		}
		fileInfo, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		totalBytes += fileInfo.Size()
		if maxBytes > 0 && totalBytes > maxBytes {
			return fmt.Errorf("exceeds maximum total size of %d bytes", maxBytes)
		}
		files = append(files, filepath.ToSlash(relative))
		return nil
	})
	if err != nil {
		return nil, err
	}
	runInfo, err := os.Lstat(filepath.Join(root, commandRun))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("must contain an entry file named run")
		}
		return nil, fmt.Errorf("inspect run entry file: %w", err)
	}
	if !runInfo.Mode().IsRegular() || runInfo.Size() == 0 {
		return nil, fmt.Errorf("entry file run must be a non-empty regular file")
	}
	if setupInfo, err := os.Lstat(filepath.Join(root, "setup")); err == nil {
		if !setupInfo.Mode().IsRegular() || setupInfo.Size() == 0 {
			return nil, fmt.Errorf("optional setup entry file must be a non-empty regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect setup entry file: %w", err)
	}
	sort.Strings(dirs)
	sort.Strings(files)
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	gz.ModTime = time.Time{}
	tw := tar.NewWriter(gz)
	const runnerArchiveOwner = "root"
	for _, dir := range dirs {
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeDir,
			Name:     dir,
			Mode:     0o755,
			Uname:    runnerArchiveOwner,
			Gname:    runnerArchiveOwner,
			Format:   tar.FormatPAX,
		}); err != nil {
			return nil, err
		}
	}
	for _, rel := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		fileInfo, statErr := os.Lstat(full)
		if statErr != nil {
			return nil, statErr
		}
		data, readErr := os.ReadFile(full) // #nosec G304 -- validated regular file below runner root.
		if readErr != nil {
			return nil, readErr
		}
		mode := int64(0o644)
		if rel == commandRun || rel == "setup" || fileInfo.Mode()&0o111 != 0 {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     rel,
			Size:     int64(len(data)),
			Mode:     mode,
			Uname:    runnerArchiveOwner,
			Gname:    runnerArchiveOwner,
			Format:   tar.FormatPAX,
		}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	archiveBytes := buf.Bytes()
	archiveB64Len := base64.StdEncoding.EncodedLen(len(archiveBytes))
	if archiveB64Len > maxStudyRunnerArchiveB64Bytes {
		return nil, fmt.Errorf(
			"packed archive exceeds Dockerfile install limit (%d base64 bytes > %d); install large binaries or dependencies in runner/setup instead",
			archiveB64Len,
			maxStudyRunnerArchiveB64Bytes,
		)
	}
	return archiveBytes, nil
}

func buildDevelopmentLinuxBinary(sourceRoot, root, targetArch string) (string, string, error) {
	target := filepath.Join(root, ".agent-layer", "bin", "al-linux-"+targetArch)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", "", err
	}
	command := exec.CommandContext(context.Background(), "go", "build", "-trimpath", "-o", target, "./cmd/al") // #nosec G204 -- fixed trusted Go command and source path.
	command.Dir = sourceRoot
	command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+targetArch)
	if output, err := command.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("build matching Linux Agent Layer binary: %w: %s", err, strings.TrimSpace(string(output)))
	}
	data, err := os.ReadFile(target) // #nosec G304 -- target is the binary path constructed in the restricted temporary bundle.
	if err != nil {
		return "", "", err
	}
	return target, digestBytes(data), nil
}

// verifiedDevelopmentSourceCheckout refuses to treat a user project as Agent
// Layer merely because it happens to have .git. A development binary is tied
// to this package's absolute source path and, when available, its build VCS
// revision must match the checkout exactly. Trimpath/released binaries have no
// absolute source path and therefore always take the verified release path.
func verifiedDevelopmentSourceCheckout() (root string, state developmentSourceState, binaryDirty bool, development bool, err error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		return "", developmentSourceState{}, false, false, nil
	}
	root = filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	goMod, readErr := os.ReadFile(filepath.Join(root, "go.mod"))
	if readErr != nil {
		if !errors.Is(readErr, os.ErrNotExist) {
			return "", developmentSourceState{}, false, false, fmt.Errorf("read development source module: %w", readErr)
		}
		return "", developmentSourceState{}, false, false, nil
	}
	if !strings.Contains(string(goMod), "module github.com/conn-castle/agent-layer") {
		return "", developmentSourceState{}, false, false, nil
	}
	if _, statErr := os.Stat(filepath.Join(root, ".git")); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return "", developmentSourceState{}, false, false, nil
		}
		return "", developmentSourceState{}, false, false, fmt.Errorf("inspect development source checkout: %w", statErr)
	}
	state, err = readDevelopmentSourceState(root)
	if err != nil {
		return "", developmentSourceState{}, false, false, err
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" && !strings.HasPrefix(state.commit, setting.Value) {
				return "", developmentSourceState{}, false, false, fmt.Errorf("development binary revision %s does not match source checkout %s", setting.Value, state.commit)
			}
			if setting.Key == "vcs.modified" && setting.Value == booleanTrue {
				binaryDirty = true
			}
		}
	}
	return root, state, binaryDirty, true, nil
}

// Keep checkout state separate from the running binary's immutable dirty flag
// so that flag cannot hide a clean-to-dirty change during the runtime build.
type developmentSourceState struct {
	commit string
	dirty  bool
}

func readDevelopmentSourceState(root string) (developmentSourceState, error) {
	revision := exec.CommandContext(context.Background(), "git", "-C", root, "rev-parse", "HEAD") // #nosec G204 -- fixed command in verified source root.
	revision.Env = gitenv.WithoutDiscovery()
	data, commandErr := revision.Output()
	if commandErr != nil {
		return developmentSourceState{}, fmt.Errorf("resolve development source revision: %w", commandErr)
	}
	state := developmentSourceState{commit: strings.TrimSpace(string(data))}
	status := exec.CommandContext(context.Background(), "git", "-C", root, "status", "--porcelain", "--", "internal", "cmd", "go.mod", "go.sum") // #nosec G204 -- fixed command in verified source root.
	status.Env = gitenv.WithoutDiscovery()
	if data, statusErr := status.Output(); statusErr != nil {
		return developmentSourceState{}, fmt.Errorf("inspect development source state: %w", statusErr)
	} else if len(bytes.TrimSpace(data)) > 0 {
		state.dirty = true
	}
	return state, nil
}

// downloadReleasedLinuxBinary mirrors the installer security contract. A
// checkout is the only development path; without one, the running released
// executable must name an exact semver release and its Linux artifact must
// match the release checksums file. There is intentionally no fallback. It
// returns the staged binary path, its SHA-256, and the normalized release.
func downloadReleasedLinuxBinary(root, targetArch string) (string, string, string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", "", "", fmt.Errorf("locate released Agent Layer executable: %w", err)
	}
	output, err := exec.CommandContext(context.Background(), executable, "--version").Output() // #nosec G204 -- current executable only.
	if err != nil {
		return "", "", "", fmt.Errorf("read released Agent Layer version: %w", err)
	}
	fields := strings.Fields(string(output))
	if len(fields) == 0 {
		return "", "", "", fmt.Errorf("released Agent Layer executable did not report a version")
	}
	release, err := version.Normalize(strings.TrimPrefix(fields[0], "v"))
	if err != nil {
		return "", "", "", fmt.Errorf("released benchmark binary requires an exact release version: %w", err)
	}
	asset := "al-linux-" + targetArch
	base := strings.TrimRight(benchmarkReleasesBaseURL, "/") + "/download/v" + release
	sums, err := downloadReleaseAsset(base + "/checksums.txt")
	if err != nil {
		return "", "", "", fmt.Errorf("download released Agent Layer checksums: %w", err)
	}
	expected, err := checksumForReleaseAsset(sums, asset)
	if err != nil {
		return "", "", "", err
	}
	binary, err := downloadReleaseAsset(base + "/" + asset)
	if err != nil {
		return "", "", "", fmt.Errorf("download released Linux Agent Layer runtime: %w", err)
	}
	actualHex := digestBytes(binary)
	if !strings.EqualFold(expected, actualHex) {
		return "", "", "", fmt.Errorf("released Linux Agent Layer runtime checksum mismatch for %s", asset)
	}
	target := filepath.Join(root, ".agent-layer", "bin", asset)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", "", "", err
	}
	if err := os.WriteFile(target, binary, 0o700); err != nil { // #nosec G306 -- the downloaded runtime must be executable and is written into the private bundle.
		return "", "", "", fmt.Errorf("write released Linux Agent Layer runtime: %w", err)
	}
	return target, actualHex, release, nil
}

func downloadReleaseAsset(url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := benchmarkReleaseHTTPClient.Do(req) //nolint:gosec // base is the configured release endpoint.
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %s", response.Status)
	}
	return io.ReadAll(io.LimitReader(response.Body, 100<<20))
}

func checksumForReleaseAsset(sums []byte, asset string) (string, error) {
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(fields[len(fields)-1], "./"), "*")
		if name != asset {
			continue
		}
		if len(fields[0]) != 64 {
			return "", fmt.Errorf("released checksum for %s is invalid", asset)
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return "", fmt.Errorf("released checksum for %s is invalid", asset)
		}
		return fields[0], nil
	}
	return "", fmt.Errorf("released checksums do not contain %s", asset)
}

func isForbiddenTreatmentPath(clean string) bool {
	return (strings.Contains(clean, ".env") && clean != agentLayerEnvPath) ||
		strings.HasPrefix(clean, ".agent-layer/state/") ||
		projectpaths.Contains(projectpaths.LegacyTmp, clean) ||
		projectpaths.Contains(projectpaths.Cache, clean) ||
		projectpaths.Contains(projectpaths.Working, clean) ||
		projectpaths.Contains(projectpaths.Worktrees, clean) ||
		projectpaths.Contains(projectpaths.Runs, clean)
}

func treatmentManifest(root, mode string, requiredRoles []string, dispatchConfig ...TreatmentDispatchConfig) (TreatmentManifest, error) {
	if !validTreatmentMode(mode) {
		return TreatmentManifest{}, fmt.Errorf("unsupported benchmark treatment mode %q", mode)
	}
	files := make([]TreatmentFile, 0)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("treatment contains non-regular file %s", path)
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		clean := filepath.ToSlash(relative)
		if isForbiddenTreatmentPath(clean) {
			return fmt.Errorf("forbidden treatment content %s", clean)
		}
		data, err := os.ReadFile(path) // #nosec G122,G304 -- path is a regular file found below the controlled treatment bundle.
		if err != nil {
			return err
		}
		if clean == agentLayerEnvPath && string(data) != "# Intentionally empty; provider authentication is injected separately.\n" {
			return fmt.Errorf("forbidden treatment content %s", clean)
		}
		files = append(files, TreatmentFile{Path: clean, SHA256: digestBytes(data)})
		return nil
	})
	if err != nil {
		return TreatmentManifest{}, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	roles := append([]string(nil), requiredRoles...)
	sort.Strings(roles)
	manifest := TreatmentManifest{
		SchemaVersion: TreatmentSchemaVersion, Mode: mode,
		// This is a study-wide resource contract, not a treatment advantage.
		// Bare, instructions-only, skills-only, and full experiments all receive
		// the same sufficient multi-agent allowance.
		AgentTimeoutMultiplier: skillsAgentTimeoutFactor,
		Files:                  files, RequiredRoles: roles,
	}
	if len(dispatchConfig) > 0 {
		manifest.DispatchConfig = dispatchConfig[0]
	}
	return manifest, nil
}

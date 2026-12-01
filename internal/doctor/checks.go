package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/clients/muse"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/skillvalidator"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/version"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

var (
	lookPathFunc      = exec.LookPath
	commandOutputFunc = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return commandOutputWithTimeout(ctx, antigravityVersionTimeout, name, args...)
	}
)

const antigravityVersionTimeout = 5 * time.Second

// MaxSkillCatalogMetadataTokens is the recommended token budget for combined skill
// names and descriptions (the catalog metadata loaded into the agent on every run).
// Tokens are estimated with warnings.EstimateTokens for parity with the other doctor
// size metrics (instructions, MCP tool schemas).
const MaxSkillCatalogMetadataTokens = 4000

// SkillCatalogMetadata returns the concatenated trimmed skill names and descriptions.
// The returned text is the canonical input for estimating catalog-metadata tokens.
func SkillCatalogMetadata(cfg *config.ProjectConfig) string {
	if cfg == nil {
		return ""
	}
	var sb strings.Builder
	for _, skill := range cfg.Skills {
		sb.WriteString(strings.TrimSpace(skill.Name))
		sb.WriteString(strings.TrimSpace(skill.Description))
	}
	return sb.String()
}

// commandOutputWithTimeout runs a bounded version command inside an owned
// process group so descendants that retain its output stop before return.
func commandOutputWithTimeout(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// #nosec G204 -- command name is resolved by doctor checks from a fixed executable lookup.
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(name, args...)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := ownedprocess.Run(runCtx, cmd)
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return output.Bytes(), fmt.Errorf("command timed out after %s: %w", timeout, context.DeadlineExceeded)
	}
	return output.Bytes(), err
}

// agyVersionRE matches the version reported on an `agy <version>` line so
// unrelated dotted-numeric noise (build timestamps, go runtime version, etc.)
// in multi-line `agy --version` output cannot be silently accepted as the agy
// version. Accepts the prefixed upstream shapes: `agy 1.0.0`, `agy v1.0.0`,
// and `agy version 1.0.0`. The first capture group is the bare X.Y.Z triple.
var agyVersionRE = regexp.MustCompile(`(?m)^agy(?:\s+version)?\s+v?(\d+\.\d+\.\d+)\b`)

// bareSemverVersionRE matches output whose entire (trimmed) content is nothing
// but a version triple, e.g. the literal `1.0.2` that `agy --version` prints
// as of Antigravity 1.0.x. Anchoring to the whole trimmed output (rather than
// any line) keeps a stray dotted-numeric line inside noisier multi-line output
// from being mistaken for the version. The first capture group is the bare
// X.Y.Z triple.
var bareSemverVersionRE = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)$`)

// museVersionRE matches the first X.Y.Z triple anywhere in `muse --version`
// output.
var museVersionRE = regexp.MustCompile(`\b(\d+\.\d+\.\d+)\b`)

// parseCLIVersion extracts the bare X.Y.Z version from a CLI's `--version`
// output. It accepts both the bare form (`1.0.2`) and the binary-prefixed line
// shape matched by prefixedRE, returning "" when neither yields a confident
// match so the caller can surface an explicit "could not parse" failure.
func parseCLIVersion(output string, prefixedRE *regexp.Regexp) string {
	if match := bareSemverVersionRE.FindStringSubmatch(strings.TrimSpace(output)); len(match) >= 2 {
		return match[1]
	}
	if match := prefixedRE.FindStringSubmatch(output); len(match) >= 2 {
		return match[1]
	}
	return ""
}

// CheckStructure verifies that required and optional project directories are sane.
func CheckStructure(root string) []Result {
	return CheckStructureForWorkspace(root, root)
}

// CheckStructureForWorkspace verifies required .agent-layer/ in configRoot,
// optional docs/agent-layer/ in workspaceRoot, and linked-worktree shared
// storage / gitignore health warnings when workspaceRoot differs from configRoot.
func CheckStructureForWorkspace(configRoot, workspaceRoot string) []Result {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	var results []Result
	paths := []struct {
		baseRoot string
		path     string
		required bool
	}{
		{baseRoot: configRoot, path: ".agent-layer", required: true},
		{baseRoot: workspaceRoot, path: "docs/agent-layer", required: false},
	}

	for _, entry := range paths {
		fullPath := filepath.Join(entry.baseRoot, entry.path)
		info, err := os.Stat(fullPath)
		if err != nil {
			if !entry.required && errors.Is(err, os.ErrNotExist) {
				warnMissing, scanErr := instructionsReferencePath(configRoot, entry.path)
				if scanErr != nil {
					results = append(results, Result{
						Status:         StatusFail,
						CheckName:      messages.DoctorCheckNameStructure,
						Message:        fmt.Sprintf(messages.DoctorInstructionReferenceScanFailedFmt, scanErr),
						Recommendation: messages.DoctorInstructionReferenceScanFailedRecommend,
					})
				}
				if !warnMissing {
					continue
				}
			}
			status := StatusWarn
			message := fmt.Sprintf(messages.DoctorMissingOptionalDirFmt, entry.path)
			recommendation := fmt.Sprintf(messages.DoctorMissingOptionalDirRecommend, entry.path)
			if entry.required {
				status = StatusFail
				message = fmt.Sprintf(messages.DoctorMissingRequiredDirFmt, entry.path)
				recommendation = messages.DoctorMissingRequiredDirRecommend
			}
			results = append(results, Result{
				Status:         status,
				CheckName:      messages.DoctorCheckNameStructure,
				Message:        message,
				Recommendation: recommendation,
			})
			continue
		}
		if !info.IsDir() {
			results = append(results, Result{
				Status:         StatusFail,
				CheckName:      messages.DoctorCheckNameStructure,
				Message:        fmt.Sprintf(messages.DoctorPathNotDirFmt, entry.path),
				Recommendation: messages.DoctorPathNotDirRecommend,
			})
			continue
		}
		results = append(results, Result{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameStructure,
			Message:   fmt.Sprintf(messages.DoctorDirExistsFmt, entry.path),
		})
	}
	if filepath.Clean(configRoot) != filepath.Clean(workspaceRoot) {
		for _, w := range alsync.InspectLinkedWorktreeWarnings(configRoot, workspaceRoot) {
			status := StatusWarn
			if w.Code == warnings.CodeLinkedWorktreeSharedStorageConflict {
				status = StatusFail
			}
			results = append(results, Result{
				Status:         status,
				CheckName:      messages.DoctorCheckNameStructure,
				Message:        w.Message,
				Recommendation: w.Fix,
			})
		}
	}
	return results
}

func instructionsReferencePath(root string, relPath string) (bool, error) {
	paths := config.DefaultPaths(root)
	for _, instructionsDir := range []string{paths.InstructionsDir, paths.ImportedInstructionsDir} {
		entries, err := os.ReadDir(instructionsDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return false, err
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
				continue
			}
			path := filepath.Join(instructionsDir, entry.Name())
			content, err := os.ReadFile(path) // #nosec G304 -- path is from os.ReadDir of caller-resolved .agent-layer/instructions.
			if err != nil {
				return false, err
			}
			if strings.Contains(string(content), relPath) {
				return true, nil
			}
		}
	}
	return false, nil
}

// CheckConfig validates that the configuration file can be loaded and parsed.
// When strict loading fails but lenient loading succeeds (e.g., missing required
// fields from a newer version), CheckConfig returns a FAIL result with the
// validation error AND the leniently-loaded config so downstream checks still run.
//
// On the lenient-fallback path CheckConfig may also emit blocking results owned
// by later checks: a DoctorCheckNameSecrets FAIL when .env is malformed (so
// CheckSecrets is not run on top of an unreadable .env) and a
// DoctorCheckNameSkills FAIL when skills loading fails (so CheckSkills does not
// add a contradictory "No skills configured" line). On both paths it also
// combines the imported skill tier into the returned config the way sync does,
// emitting a DoctorCheckNameSkills FAIL when that tier cannot be combined.
// The doctor orchestrator uses HasFailResultForCheck to skip the corresponding
// standalone check when one of these results is present.
func CheckConfig(root string) ([]Result, *config.ProjectConfig) {
	return CheckConfigForWorkspace(root, root)
}

// CheckConfigForWorkspace validates configuration loaded from configRoot while
// binding workspace placeholders (such as AL_REPO_ROOT) to workspaceRoot.
func CheckConfigForWorkspace(configRoot, workspaceRoot string) ([]Result, *config.ProjectConfig) {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	var results []Result
	cfg, err := config.LoadProjectConfigForWorkspace(configRoot, workspaceRoot)
	if err != nil {
		if !errors.Is(err, config.ErrConfigValidation) {
			// Non-validation failure (env, instructions, skills, etc.) —
			// lenient config fallback would not help.
			results = append(results, Result{
				Status:         StatusFail,
				CheckName:      messages.DoctorCheckNameConfig,
				Message:        fmt.Sprintf(messages.DoctorConfigLoadFailedFmt, err),
				Recommendation: messages.DoctorConfigLoadRecommend,
			})
			return results, nil
		}

		// Config has validation errors. Try lenient loading so downstream
		// checks (secrets, agents) can still run.
		configPath := filepath.Join(configRoot, ".agent-layer", "config.toml")
		lenientCfg, lenientErr := config.LoadConfigLenient(configPath)
		if lenientErr != nil {
			// TOML syntax error or file unreadable — can't recover.
			results = append(results, Result{
				Status:         StatusFail,
				CheckName:      messages.DoctorCheckNameConfig,
				Message:        fmt.Sprintf(messages.DoctorConfigLoadFailedFmt, lenientErr),
				Recommendation: messages.DoctorConfigLoadRecommend,
			})
			return results, nil
		}

		// Lenient loading succeeded — report the validation error but return
		// a partial config so downstream checks can still run.
		configRelPath := relPathForDoctor(configRoot, configPath)
		message := fmt.Sprintf(messages.DoctorConfigLoadFailedFmt, err)
		recommendation := messages.DoctorConfigLoadLenientRecommend
		if errors.Is(err, config.ErrConfigNeedsUpgrade) {
			recommendation = messages.DoctorConfigNeedsUpgradeRecommend
		}
		if details, detailsErr := configUnknownKeys(configPath); detailsErr == nil && len(details) > 0 {
			message = fmt.Sprintf(messages.DoctorConfigLoadFailedFmt, summarizeUnknownKeys(details))
			if errors.Is(err, config.ErrConfigNeedsUpgrade) && allConfigUnknownKeysNeedUpgrade(details) {
				recommendation = formatNeedsUpgradeRecommendation(configRelPath, details)
			} else {
				recommendation = formatUnknownKeyRecommendation(configRelPath, details)
			}
		}
		results = append(results, Result{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameConfig,
			Message:        message,
			Recommendation: recommendation,
		})
		partial := &config.ProjectConfig{Config: *lenientCfg, Root: configRoot, WorkspaceRoot: workspaceRoot}

		// Best-effort: load .env so CheckSecrets can check against it.
		// Always inject built-in env vars (e.g., AL_REPO_ROOT) so downstream
		// checks like MCP server resolution don't produce false positives.
		// A genuinely missing .env is valid (secrets may live in the process
		// environment), but a malformed/unreadable .env must be surfaced loudly:
		// silently swallowing it produces a misleading "Missing secret" cascade
		// from CheckSecrets that points at the wrong root cause.
		envPath := filepath.Join(configRoot, ".agent-layer", ".env")
		var env map[string]string
		if loaded, envErr := config.LoadEnv(envPath); envErr == nil {
			env = loaded
		} else if !errors.Is(envErr, os.ErrNotExist) {
			results = append(results, Result{
				Status:         StatusFail,
				CheckName:      messages.DoctorCheckNameSecrets,
				Message:        fmt.Sprintf(messages.DoctorEnvFileUnreadableFmt, envErr),
				Recommendation: messages.DoctorEnvFileUnreadableRecommend,
			})
		}
		partial.Env = config.WithBuiltInEnv(env, workspaceRoot)

		// Best-effort: load skills so CheckSkills does not incorrectly report
		// "No skills configured" when lenient config fallback is active.
		paths := config.DefaultPaths(configRoot)
		skillsRelPath := relPathForDoctor(configRoot, paths.SkillsDir)
		skillsDirInfo, statErr := os.Stat(paths.SkillsDir)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			// Missing skills directory is valid for repos with no skills.
		case statErr != nil:
			results = append(results, Result{
				Status:         StatusFail,
				CheckName:      messages.DoctorCheckNameSkills,
				Message:        fmt.Sprintf(messages.DoctorSkillsLoadFailedFmt, skillsRelPath, statErr),
				Recommendation: messages.DoctorSkillValidationRecommend,
			})
		case !skillsDirInfo.IsDir():
			results = append(results, Result{
				Status:         StatusFail,
				CheckName:      messages.DoctorCheckNameSkills,
				Message:        fmt.Sprintf(messages.DoctorSkillsLoadFailedFmt, skillsRelPath, fmt.Sprintf(messages.DoctorPathNotDirFmt, skillsRelPath)),
				Recommendation: messages.DoctorSkillValidationRecommend,
			})
		default:
			skills, skillsErr := config.LoadSkills(paths.SkillsDir)
			if skillsErr != nil {
				results = append(results, Result{
					Status:         StatusFail,
					CheckName:      messages.DoctorCheckNameSkills,
					Message:        fmt.Sprintf(messages.DoctorSkillsLoadFailedFmt, skillsRelPath, skillsErr),
					Recommendation: messages.DoctorSkillValidationRecommend,
				})
			} else {
				partial.Skills = skills
			}
		}
		if !HasFailResultForCheck(results, messages.DoctorCheckNameSkills) {
			results = appendImportedSkills(results, partial)
		}
		for _, w := range alsync.AntigravityHTTPMCPWorktreeWarnings(partial) {
			results = append(results, Result{
				Status:         StatusWarn,
				CheckName:      messages.DoctorCheckNameConfig,
				Message:        w.Message,
				Recommendation: w.Fix,
			})
		}
		if partial.IsLinkedWorktree() && (config.IsAgentEnabled(partial.Config.Agents.Codex.Enabled) || config.IsAgentEnabled(partial.Config.Agents.VSCode.Enabled)) {
			if prereq := alsync.CheckLinkedWorktreeCodexTrust(configRoot, workspaceRoot, os.Environ(), partial.Config.Agents.Codex); prereq != nil {
				results = append(results, Result{
					Status:         StatusWarn,
					CheckName:      messages.DoctorCheckNameConfig,
					Message:        prereq.Message(),
					Recommendation: prereq.Fix(),
				})
			}
		}

		return results, partial
	}

	results = append(results, Result{
		Status:    StatusOK,
		CheckName: messages.DoctorCheckNameConfig,
		Message:   messages.DoctorConfigLoaded,
	})
	for _, w := range alsync.AntigravityHTTPMCPWorktreeWarnings(cfg) {
		results = append(results, Result{
			Status:         StatusWarn,
			CheckName:      messages.DoctorCheckNameConfig,
			Message:        w.Message,
			Recommendation: w.Fix,
		})
	}
	if cfg.IsLinkedWorktree() && (config.IsAgentEnabled(cfg.Config.Agents.Codex.Enabled) || config.IsAgentEnabled(cfg.Config.Agents.VSCode.Enabled)) {
		if prereq := alsync.CheckLinkedWorktreeCodexTrust(configRoot, workspaceRoot, os.Environ(), cfg.Config.Agents.Codex); prereq != nil {
			results = append(results, Result{
				Status:         StatusWarn,
				CheckName:      messages.DoctorCheckNameConfig,
				Message:        prereq.Message(),
				Recommendation: prereq.Fix(),
			})
		}
	}
	return appendImportedSkills(results, cfg), cfg
}

// appendImportedSkills adds the imported skill tier to cfg.Skills with the same
// ownership and name-collision rules sync applies, so skill validation and the
// catalog budget cover every projected skill. When the tier cannot be combined
// it leaves cfg.Skills unchanged and appends a Skills FAIL, which makes the
// doctor orchestrator skip CheckSkills and report skill size as unavailable.
func appendImportedSkills(results []Result, cfg *config.ProjectConfig) []Result {
	skills, err := config.CombineImportedSkillsFS(os.DirFS(cfg.Root), cfg.Root, cfg.Skills)
	if err != nil {
		importedRelPath := relPathForDoctor(cfg.Root, config.DefaultPaths(cfg.Root).ImportedSkillsDir)
		return append(results, Result{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameSkills,
			Message:        fmt.Sprintf(messages.DoctorSkillsLoadFailedFmt, importedRelPath, err),
			Recommendation: messages.DoctorImportedSkillsRecommend,
		})
	}
	cfg.Skills = skills
	return results
}

// CheckSecrets scans the configuration for missing environment variables.
// Only enabled MCP servers that an enabled client receives are considered.
func CheckSecrets(cfg *config.ProjectConfig) []Result {
	var results []Result
	required := config.RequiredEnvVarsForMCPServers(projection.ReceivedMCPServers(cfg.Config))

	// Scan .env for missing values
	for _, secret := range required {
		val, ok := cfg.Env[secret]
		if !ok || val == "" {
			// Check if it's in the actual environment
			if os.Getenv(secret) == "" {
				results = append(results, Result{
					Status:         StatusFail,
					CheckName:      messages.DoctorCheckNameSecrets,
					Message:        fmt.Sprintf(messages.DoctorMissingSecretFmt, secret),
					Recommendation: fmt.Sprintf(messages.DoctorMissingSecretRecommendFmt, secret),
				})
			} else {
				results = append(results, Result{
					Status:    StatusOK,
					CheckName: messages.DoctorCheckNameSecrets,
					Message:   fmt.Sprintf(messages.DoctorSecretFoundEnvFmt, secret),
				})
			}
		} else {
			results = append(results, Result{
				Status:    StatusOK,
				CheckName: messages.DoctorCheckNameSecrets,
				Message:   fmt.Sprintf(messages.DoctorSecretFoundEnvFileFmt, secret),
			})
		}
	}

	if len(required) == 0 {
		results = append(results, Result{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameSecrets,
			Message:   messages.DoctorNoRequiredSecrets,
		})
	}

	return results
}

// CheckAgents reports which agents are enabled or disabled. Cancelling ctx
// stops the running version check and skips later ones.
func CheckAgents(ctx context.Context, cfg *config.ProjectConfig) []Result {
	var results []Result
	agents := []struct {
		Name    string
		Enabled *bool
	}{
		{"Antigravity", cfg.Config.Agents.Antigravity.Enabled},
		{"Claude", cfg.Config.Agents.Claude.Enabled},
		{"ClaudeVSCode", cfg.Config.Agents.ClaudeVSCode.Enabled},
		{"Codex", cfg.Config.Agents.Codex.Enabled},
		{"VSCode", cfg.Config.Agents.VSCode.Enabled},
		{"CopilotCLI", cfg.Config.Agents.CopilotCLI.Enabled},
		{"Grok", cfg.Config.Agents.Grok.Enabled},
		{"Muse", cfg.Config.Agents.Muse.Enabled},
	}

	for _, a := range agents {
		if config.IsAgentEnabled(a.Enabled) {
			results = append(results, Result{
				Status:    StatusOK,
				CheckName: messages.DoctorCheckNameAgents,
				Message:   fmt.Sprintf(messages.DoctorAgentEnabledFmt, a.Name),
			})
		} else {
			results = append(results, Result{
				Status:    StatusOK,
				CheckName: messages.DoctorCheckNameAgents,
				Message:   fmt.Sprintf(messages.DoctorAgentDisabledFmt, a.Name),
			})
		}
	}
	binaryChecks := []struct {
		Enabled *bool
		Check   func(context.Context) []Result
	}{
		{cfg.Config.Agents.Antigravity.Enabled, CheckAntigravityBinary},
		{cfg.Config.Agents.Grok.Enabled, CheckGrokBinary},
		{cfg.Config.Agents.Muse.Enabled, CheckMuseBinary},
	}
	for _, b := range binaryChecks {
		if !config.IsAgentEnabled(b.Enabled) {
			continue
		}
		binaryResults := b.Check(ctx)
		// Drop the interrupted check's result; doctor reports the cancellation.
		if ctx.Err() != nil {
			break
		}
		results = append(results, binaryResults...)
	}
	if ctx.Err() == nil {
		results = append(results, CheckMusePolicy(ctx, cfg)...)
	}
	return results
}

// CheckMuseBinary verifies that Muse exists and meets the tested version floor.
func CheckMuseBinary(ctx context.Context) []Result {
	path, err := lookPathFunc(muse.ExecutableName)
	if err != nil {
		return []Result{{Status: StatusWarn, CheckName: messages.DoctorCheckNameAgents, Message: "Muse binary not found", Recommendation: "Install Muse Code 1.3.0 or newer, then run al doctor again."}}
	}
	output, err := commandOutputFunc(ctx, path, "--version")
	if err != nil {
		return []Result{{Status: StatusWarn, CheckName: messages.DoctorCheckNameAgents, Message: fmt.Sprintf("Muse version check failed: %v", err)}}
	}
	match := museVersionRE.FindStringSubmatch(string(output))
	if len(match) != 2 {
		return []Result{{Status: StatusWarn, CheckName: messages.DoctorCheckNameAgents, Message: "Muse version could not be parsed"}}
	}
	cmp, err := version.Compare(match[1], muse.SupportedVersion)
	if err != nil || cmp < 0 {
		return []Result{{Status: StatusWarn, CheckName: messages.DoctorCheckNameAgents, Message: fmt.Sprintf("Muse %s is older than tested version %s", match[1], muse.SupportedVersion), Recommendation: "Upgrade Muse Code."}}
	}
	return []Result{{Status: StatusOK, CheckName: messages.DoctorCheckNameAgents, Message: fmt.Sprintf("Muse %s is installed", match[1])}}
}

// CheckAntigravityBinary verifies that agy exists and is at least v1.0.0.
func CheckAntigravityBinary(ctx context.Context) []Result {
	path, err := lookPathFunc("agy")
	if err != nil {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        messages.DoctorAntigravityNotFound,
			Recommendation: messages.DoctorAntigravityInstallRecommend,
		}}
	}
	output, err := commandOutputFunc(ctx, path, "--version")
	if err != nil {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        fmt.Sprintf(messages.DoctorAntigravityVersionFailedFmt, err),
			Recommendation: messages.DoctorAntigravityInstallRecommend,
		}}
	}
	versionText := string(output)
	// parseCLIVersion strips any optional `v` prefix and accepts both the bare
	// (`1.0.2`) and `agy`-prefixed output shapes, yielding a bare X.Y.Z triple.
	versionValue := parseCLIVersion(versionText, agyVersionRE)
	if versionValue == "" {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        fmt.Sprintf(messages.DoctorAntigravityVersionUnknownFmt, strings.TrimSpace(versionText)),
			Recommendation: messages.DoctorAntigravityInstallRecommend,
		}}
	}
	cmp, err := version.Compare(versionValue, "1.0.0")
	if err != nil {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        fmt.Sprintf(messages.DoctorAntigravityVersionUnknownFmt, strings.TrimSpace(versionText)),
			Recommendation: messages.DoctorAntigravityInstallRecommend,
		}}
	}
	if cmp < 0 {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        fmt.Sprintf(messages.DoctorAntigravityVersionTooOldFmt, versionValue),
			Recommendation: messages.DoctorAntigravityInstallRecommend,
		}}
	}
	return []Result{{
		Status:    StatusOK,
		CheckName: messages.DoctorCheckNameAgents,
		Message:   fmt.Sprintf(messages.DoctorAntigravityVersionOKFmt, versionValue),
	}}
}

var grokVersionRE = regexp.MustCompile(`(?m)^grok(?:\s+version)?\s+v?(\d+\.\d+\.\d+)\b`)

// CheckGrokBinary verifies that grok exists and is at least the tested pin.
// Missing or old binaries are warnings: Grok remains usable to configure, and
// the user can still install or upgrade the CLI.
func CheckGrokBinary(ctx context.Context) []Result {
	path, err := lookPathFunc("grok")
	if err != nil {
		return []Result{{
			Status:         StatusWarn,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        messages.DoctorGrokNotFound,
			Recommendation: grokInstallRecommend(),
		}}
	}
	output, err := commandOutputFunc(ctx, path, "--version")
	if err != nil {
		return []Result{{
			Status:         StatusWarn,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        fmt.Sprintf(messages.DoctorGrokVersionFailedFmt, err),
			Recommendation: grokInstallRecommend(),
		}}
	}
	versionText := string(output)
	versionValue := parseCLIVersion(versionText, grokVersionRE)
	if versionValue == "" {
		return []Result{{
			Status:         StatusWarn,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        fmt.Sprintf(messages.DoctorGrokVersionUnknownFmt, strings.TrimSpace(versionText)),
			Recommendation: grokInstallRecommend(),
		}}
	}
	cmp, err := version.Compare(versionValue, grok.SupportedVersion)
	if err != nil {
		// parseCLIVersion only yields digit triples, so the only possible
		// failure is a segment overflowing int. Report the bare strconv error
		// without version.Compare's segment wrapper so the message is unchanged.
		var segmentErr *strconv.NumError
		if errors.As(err, &segmentErr) {
			err = segmentErr
		}
		return []Result{{
			Status:         StatusWarn,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        fmt.Sprintf(messages.DoctorGrokVersionCompareFailedFmt, versionValue, err),
			Recommendation: grokInstallRecommend(),
		}}
	}
	if cmp < 0 {
		return []Result{{
			Status:         StatusWarn,
			CheckName:      messages.DoctorCheckNameAgents,
			Message:        fmt.Sprintf(messages.DoctorGrokVersionTooOldFmt, versionValue, grok.SupportedVersion),
			Recommendation: grokInstallRecommend(),
		}}
	}
	return []Result{{
		Status:    StatusOK,
		CheckName: messages.DoctorCheckNameAgents,
		Message:   fmt.Sprintf(messages.DoctorGrokVersionOKFmt, versionValue),
	}}
}

func grokInstallRecommend() string {
	return fmt.Sprintf(messages.DoctorGrokInstallRecommendFmt, grok.SupportedVersion)
}

// CheckFlatFormatSkills scans .agent-layer/skills/ for stale flat-format .md files
// at the root level. Returns a FAIL result for each, recommending `al upgrade`.
func CheckFlatFormatSkills(root string) []Result {
	skillsDir := filepath.Join(root, ".agent-layer", "skills")
	info, err := os.Stat(skillsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // no skills directory — nothing to check
		}
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameFlatSkills,
			Message:        fmt.Sprintf(messages.DoctorSkillFlatFormatScanFailedFmt, skillsDir, err),
			Recommendation: messages.DoctorSkillFlatFormatScanRecommend,
		}}
	}
	if !info.IsDir() {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameFlatSkills,
			Message:        fmt.Sprintf(messages.DoctorPathNotDirFmt, ".agent-layer/skills"),
			Recommendation: messages.DoctorPathNotDirRecommend,
		}}
	}

	entries, readErr := os.ReadDir(skillsDir)
	if readErr != nil {
		return []Result{{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameFlatSkills,
			Message:        fmt.Sprintf(messages.DoctorSkillFlatFormatScanFailedFmt, skillsDir, readErr),
			Recommendation: messages.DoctorSkillFlatFormatScanRecommend,
		}}
	}

	var results []Result
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		results = append(results, Result{
			Status:         StatusFail,
			CheckName:      messages.DoctorCheckNameFlatSkills,
			Message:        fmt.Sprintf(messages.DoctorSkillFlatFormatDetectedFmt, entry.Name()),
			Recommendation: messages.DoctorSkillFlatFormatRecommend,
		})
	}
	return results
}

// CheckSkills validates configured skills against agentskills-aligned conventions.
func CheckSkills(cfg *config.ProjectConfig) []Result {
	if cfg == nil {
		return nil
	}
	if len(cfg.Skills) == 0 {
		return []Result{{
			Status:    StatusOK,
			CheckName: messages.DoctorCheckNameSkills,
			Message:   messages.DoctorSkillsNoneConfigured,
		}}
	}

	skills := append([]config.Skill(nil), cfg.Skills...)
	sort.Slice(skills, func(i, j int) bool {
		if skills[i].SourcePath == skills[j].SourcePath {
			return skills[i].Name < skills[j].Name
		}
		return skills[i].SourcePath < skills[j].SourcePath
	})

	results := make([]Result, 0)
	for _, skill := range skills {
		recommendation := messages.DoctorSkillValidationRecommend
		if skill.Imported {
			recommendation = messages.DoctorImportedSkillsRecommend
		}
		parsed, err := skillvalidator.ParseSkillSource(skill.SourcePath)
		if err != nil {
			results = append(results, Result{
				Status:         StatusFail,
				CheckName:      messages.DoctorCheckNameSkills,
				Message:        fmt.Sprintf(messages.DoctorSkillValidationFailedFmt, relPathForDoctor(cfg.Root, skill.SourcePath), err),
				Recommendation: recommendation,
			})
			continue
		}
		findings := skillvalidator.ValidateParsedSkill(parsed)
		if len(findings) == 0 {
			continue
		}
		for _, finding := range findings {
			results = append(results, Result{
				Status:         StatusWarn,
				CheckName:      messages.DoctorCheckNameSkills,
				Message:        fmt.Sprintf(messages.DoctorSkillValidationWarnFmt, relPathForDoctor(cfg.Root, finding.Path), finding.Message),
				Recommendation: recommendation,
			})
		}
	}

	catalogText := SkillCatalogMetadata(cfg)
	if catalogTokens := warnings.EstimateTokens(catalogText); catalogTokens > MaxSkillCatalogMetadataTokens {
		results = append(results, Result{
			Status:         StatusWarn,
			CheckName:      messages.DoctorCheckNameSkills,
			Message:        fmt.Sprintf(messages.DoctorSkillCatalogTooLargeFmt, MaxSkillCatalogMetadataTokens, catalogTokens, len(skills)),
			Recommendation: messages.DoctorSkillValidationRecommend,
		})
	}

	if len(results) > 0 {
		return results
	}
	return []Result{{
		Status:    StatusOK,
		CheckName: messages.DoctorCheckNameSkills,
		Message:   fmt.Sprintf(messages.DoctorSkillsValidatedFmt, len(skills)),
	}}
}

func relPathForDoctor(root string, path string) string {
	if strings.TrimSpace(root) == "" {
		return filepath.ToSlash(path)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

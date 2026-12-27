package install

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envfile"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
)

const (
	readinessCheckUnrecognizedConfigKeys        = "unrecognized_config_keys"
	readinessCheckUnresolvedPlaceholders        = "unresolved_config_placeholders"
	readinessCheckProcessEnvOverridesDotenv     = "process_env_overrides_dotenv"
	readinessCheckIgnoredEmptyDotenvAssignments = "ignored_empty_dotenv_assignments"
	readinessCheckPathExpansionAnomalies        = "path_expansion_anomalies"
	readinessCheckVSCodeNoSyncStaleOutput       = "vscode_no_sync_outputs_stale"
	readinessCheckFloatingDependencies          = "floating_external_dependency_specs"
	readinessCheckDisabledArtifacts             = "stale_disabled_agent_artifacts"
	readinessCheckMissingRequiredConfigFields   = "missing_required_config_fields"
)

var floatingDependencyPattern = regexp.MustCompile(`(?i)@(latest|next|canary)\b`)

// readinessCheckText maps each readiness check ID to its displayed summary and
// recommended action.
var readinessCheckText = map[string]struct{ summary, action string }{
	readinessCheckUnrecognizedConfigKeys:        {messages.UpgradeReadinessUnrecognizedKeys, messages.UpgradeReadinessActionUnrecognizedKeys},
	readinessCheckUnresolvedPlaceholders:        {messages.UpgradeReadinessUnresolvedPlaceholder, messages.UpgradeReadinessActionUnresolvedPlaceholder},
	readinessCheckProcessEnvOverridesDotenv:     {messages.UpgradeReadinessProcessEnvOverrides, messages.UpgradeReadinessActionProcessEnvOverrides},
	readinessCheckIgnoredEmptyDotenvAssignments: {messages.UpgradeReadinessEmptyDotenv, messages.UpgradeReadinessActionEmptyDotenv},
	readinessCheckPathExpansionAnomalies:        {messages.UpgradeReadinessPathExpansion, messages.UpgradeReadinessActionPathExpansion},
	readinessCheckVSCodeNoSyncStaleOutput:       {messages.UpgradeReadinessVSCodeStale, messages.UpgradeReadinessActionVSCodeStale},
	readinessCheckFloatingDependencies:          {messages.UpgradeReadinessFloatingDeps, messages.UpgradeReadinessActionFloatingDeps},
	readinessCheckDisabledArtifacts:             {messages.UpgradeReadinessStaleDisabledAgents, messages.UpgradeReadinessActionStaleDisabledAgents},
	readinessCheckMissingRequiredConfigFields:   {messages.UpgradeReadinessMissingRequiredFields, messages.UpgradeReadinessActionMissingRequiredFields},
}

// readinessSystem is the read-only access needed to evaluate upgrade readiness.
type readinessSystem interface {
	Lstat(name string) (os.FileInfo, error)
	Stat(name string) (os.FileInfo, error)
	ReadFile(name string) ([]byte, error)
	LookupEnv(key string) (string, bool)
	WalkDir(root string, fn fs.WalkDirFunc) error
}

// UpgradeReadinessCheck captures a non-fatal pre-upgrade readiness finding for text output.
type UpgradeReadinessCheck struct {
	ID      string   `json:"id"`
	Summary string   `json:"summary"`
	Action  string   `json:"action"`
	Details []string `json:"details"`
}

// newReadinessCheck returns nil when details is empty. Otherwise it sorts
// details in place and returns the check with its displayed summary and action.
func newReadinessCheck(id string, details []string) *UpgradeReadinessCheck {
	if len(details) == 0 {
		return nil
	}
	sort.Strings(details)
	text := readinessCheckText[id]
	return &UpgradeReadinessCheck{ID: id, Summary: text.summary, Action: text.action, Details: details}
}

func readinessErr(action string, path string, err error) error {
	return fmt.Errorf("readiness check failed to %s %s: %w", action, path, err)
}

func buildUpgradeReadinessChecks(root string, sys readinessSystem) ([]UpgradeReadinessCheck, error) {
	configPath := filepath.Join(root, ".agent-layer", configFileName)
	configInfo, err := sys.Stat(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []UpgradeReadinessCheck{
				*newReadinessCheck(readinessCheckUnrecognizedConfigKeys, []string{filepath.ToSlash(relativePath(root, configPath))}),
			}, nil
		}
		return nil, readinessErr("stat", configPath, err)
	}

	configBytes, err := sys.ReadFile(configPath)
	if err != nil {
		return nil, readinessErr("read", configPath, err)
	}

	checks := make([]UpgradeReadinessCheck, 0, 9)
	if strictErr := decodeConfigStrict(configBytes); strictErr != nil {
		checks = append(checks, *newReadinessCheck(readinessCheckUnrecognizedConfigKeys, []string{strictErr.Error()}))
	}

	cfg, parseErrDetail := decodeConfigLoose(configBytes)
	if parseErrDetail != "" {
		checks = append(checks, *newReadinessCheck(readinessCheckUnrecognizedConfigKeys, []string{parseErrDetail}))
		sortReadinessChecks(checks)
		return checks, nil
	}

	if validateErr := cfg.Validate(filepath.ToSlash(relativePath(root, configPath))); validateErr != nil {
		checks = append(checks, *newReadinessCheck(readinessCheckMissingRequiredConfigFields, []string{validateErr.Error()}))
	}

	envValues, err := readAgentLayerEnvForReadiness(root, sys)
	if err != nil {
		return nil, err
	}

	if check := detectUnresolvedConfigPlaceholders(&cfg, envValues, root, sys); check != nil {
		checks = append(checks, *check)
	}

	if check := detectProcessEnvOverridesDotenv(&cfg, envValues, sys); check != nil {
		checks = append(checks, *check)
	}

	if check := detectIgnoredEmptyDotenvAssignments(&cfg, envValues, sys); check != nil {
		checks = append(checks, *check)
	}

	if check, err := detectPathExpansionAnomalies(root, sys, &cfg, envValues); err != nil {
		return nil, err
	} else if check != nil {
		checks = append(checks, *check)
	}

	if check, err := detectVSCodeNoSyncStaleness(root, sys, &cfg, configPath, configInfo.ModTime()); err != nil {
		return nil, err
	} else if check != nil {
		checks = append(checks, *check)
	}

	if check := detectFloatingDependencies(&cfg); check != nil {
		checks = append(checks, *check)
	}

	if check, err := detectDisabledAgentArtifacts(root, sys, &cfg); err != nil {
		return nil, err
	} else if check != nil {
		checks = append(checks, *check)
	}

	sortReadinessChecks(checks)
	return checks, nil
}

func readAgentLayerEnvForReadiness(root string, sys readinessSystem) (map[string]string, error) {
	envPath := filepath.Join(root, ".agent-layer", ".env")
	data, err := sys.ReadFile(envPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, readinessErr("read", envPath, err)
	}
	parsed, parseErr := envfile.Parse(string(data))
	if parseErr != nil {
		return nil, readinessErr("parse", envPath, parseErr)
	}
	return filterAgentLayerEnvForReadiness(parsed), nil
}

func filterAgentLayerEnvForReadiness(env map[string]string) map[string]string {
	if len(env) == 0 {
		return map[string]string{}
	}
	filtered := make(map[string]string, len(env))
	for key, value := range env {
		if strings.HasPrefix(key, "AL_") {
			filtered[key] = value
		}
	}
	return filtered
}

func detectUnresolvedConfigPlaceholders(cfg *config.Config, env map[string]string, repoRoot string, sys readinessSystem) *UpgradeReadinessCheck {
	details := make([]string, 0)
	for i, server := range cfg.MCP.Servers {
		if server.Enabled == nil || !*server.Enabled {
			continue
		}
		for _, name := range config.RequiredEnvVarsForMCPServer(server) {
			if _, ok := readinessEnvValue(name, env, repoRoot, sys); ok {
				continue
			}
			details = append(details, fmt.Sprintf("mcp.servers[%d] id=%q missing ${%s}", i, server.ID, name))
		}
	}
	return newReadinessCheck(readinessCheckUnresolvedPlaceholders, details)
}

func detectProcessEnvOverridesDotenv(cfg *config.Config, env map[string]string, sys readinessSystem) *UpgradeReadinessCheck {
	required := requiredAgentLayerEnvVarsForEnabledServers(cfg)
	details := make([]string, 0)
	for _, key := range required {
		fileValue, exists := env[key]
		if !exists || fileValue == "" {
			continue
		}
		processValue, processSet := processEnvValue(sys, key)
		if !processSet || processValue == fileValue {
			continue
		}
		details = append(details, fmt.Sprintf("%s differs between process env and `.agent-layer/.env`", key))
	}
	return newReadinessCheck(readinessCheckProcessEnvOverridesDotenv, details)
}

func detectIgnoredEmptyDotenvAssignments(cfg *config.Config, env map[string]string, sys readinessSystem) *UpgradeReadinessCheck {
	required := requiredAgentLayerEnvVarsForEnabledServers(cfg)
	details := make([]string, 0)
	for _, key := range required {
		fileValue, exists := env[key]
		if !exists || fileValue != "" {
			continue
		}
		_, processSet := processEnvValue(sys, key)
		if !processSet {
			continue
		}
		details = append(details, fmt.Sprintf("%s is empty in `.agent-layer/.env` and falls back to process env", key))
	}
	return newReadinessCheck(readinessCheckIgnoredEmptyDotenvAssignments, details)
}

func detectPathExpansionAnomalies(root string, sys readinessSystem, cfg *config.Config, env map[string]string) (*UpgradeReadinessCheck, error) {
	details := make([]string, 0)
	for i, server := range cfg.MCP.Servers {
		if server.Enabled == nil || !*server.Enabled || server.Transport != config.TransportStdio {
			continue
		}
		commandDetail, err := checkPathExpansionValue(root, sys, env, i, server.ID, "command", server.Command, true)
		if err != nil {
			return nil, err
		}
		if commandDetail != "" {
			details = append(details, commandDetail)
		}
		for argIdx, arg := range server.Args {
			detail, err := checkPathExpansionValue(root, sys, env, i, server.ID, fmt.Sprintf("args[%d]", argIdx), arg, false)
			if err != nil {
				return nil, err
			}
			if detail != "" {
				details = append(details, detail)
			}
		}
	}
	return newReadinessCheck(readinessCheckPathExpansionAnomalies, details), nil
}

func checkPathExpansionValue(root string, sys readinessSystem, env map[string]string, serverIndex int, serverID string, field string, rawValue string, commandField bool) (string, error) {
	if !config.ShouldExpandPath(rawValue) {
		return "", nil
	}
	substEnv := readinessSubstitutionEnv(rawValue, env, root, sys)
	resolved, err := config.SubstituteEnvVars(rawValue, substEnv)
	if err != nil {
		return fmt.Sprintf("mcp.servers[%d] id=%q %s has unresolved path placeholder: %v", serverIndex, serverID, field, err), nil
	}
	expanded, err := config.ExpandPathIfNeeded(rawValue, resolved, root)
	if err != nil {
		return fmt.Sprintf("mcp.servers[%d] id=%q %s failed to expand path %q: %v", serverIndex, serverID, field, rawValue, err), nil
	}
	if !filepath.IsAbs(expanded) || strings.Contains(expanded, "${") || strings.HasPrefix(strings.TrimSpace(expanded), "~") {
		return fmt.Sprintf("mcp.servers[%d] id=%q %s did not expand cleanly: raw=%q expanded=%q", serverIndex, serverID, field, rawValue, expanded), nil
	}
	info, statErr := sys.Stat(expanded)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return fmt.Sprintf("mcp.servers[%d] id=%q %s expands to missing path %q", serverIndex, serverID, field, expanded), nil
		}
		return "", readinessErr("stat", expanded, statErr)
	}
	if commandField && info.IsDir() {
		return fmt.Sprintf("mcp.servers[%d] id=%q %s expands to a directory, not an executable path: %q", serverIndex, serverID, field, expanded), nil
	}
	return "", nil
}

func requiredAgentLayerEnvVarsForEnabledServers(cfg *config.Config) []string {
	seen := make(map[string]struct{})
	for _, server := range cfg.MCP.Servers {
		if server.Enabled == nil || !*server.Enabled {
			continue
		}
		for _, key := range config.RequiredEnvVarsForMCPServer(server) {
			if strings.HasPrefix(key, "AL_") {
				seen[key] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func readinessSubstitutionEnv(raw string, env map[string]string, repoRoot string, sys readinessSystem) map[string]string {
	names := config.ExtractEnvVarNames(raw)
	if len(names) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(names))
	for _, name := range names {
		if value, ok := readinessEnvValue(name, env, repoRoot, sys); ok {
			out[name] = value
		}
	}
	return out
}

func readinessEnvValue(name string, env map[string]string, repoRoot string, sys readinessSystem) (string, bool) {
	if config.IsBuiltInEnvVar(name) {
		if repoRoot == "" {
			return "", false
		}
		return repoRoot, true
	}
	if value, ok := processEnvValue(sys, name); ok && value != "" {
		return value, true
	}
	if value, ok := env[name]; ok && value != "" {
		return value, true
	}
	return "", false
}

func processEnvValue(sys readinessSystem, key string) (string, bool) {
	if sys == nil {
		return "", false
	}
	value, ok := sys.LookupEnv(key)
	if !ok || value == "" {
		return "", false
	}
	return value, true
}

func decodeConfigStrict(data []byte) error {
	var cfg config.Config
	decoder := toml.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(&cfg)
}

func decodeConfigLoose(data []byte) (config.Config, string) {
	var cfg config.Config
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return config.Config{}, err.Error()
	}
	return cfg, ""
}

func detectVSCodeNoSyncStaleness(root string, sys readinessSystem, cfg *config.Config, configPath string, configMTime time.Time) (*UpgradeReadinessCheck, error) {
	vscodeEnabled := config.IsAgentEnabled(cfg.Agents.VSCode.Enabled)
	if !projection.VSCodeSettingsEnabled(cfg.Agents) {
		return nil, nil
	}

	details := make([]string, 0)
	latestGenerated := time.Time{}

	// noteGeneratedOutput records a missing generated file as a detail, or
	// tracks the modification time of an existing one.
	noteGeneratedOutput := func(relPath string) error {
		path := filepath.Join(root, relPath)
		info, err := sys.Stat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				details = append(details, fmt.Sprintf("missing %s", filepath.ToSlash(relativePath(root, path))))
				return nil
			}
			return readinessErr("stat", path, err)
		}
		if !info.IsDir() {
			latestGenerated = maxModTime(latestGenerated, info.ModTime())
		}
		return nil
	}

	// .vscode/mcp.json is only generated when agents.vscode is enabled (Codex MCP config).
	if vscodeEnabled {
		if err := noteGeneratedOutput(projection.VSCodeMCPConfigPath); err != nil {
			return nil, err
		}
	}

	// .vscode/settings.json managed block is generated when either agent is enabled.
	settingsPath := filepath.Join(root, projection.VSCodeSettingsPath)
	settingsInfo, err := sys.Stat(settingsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			details = append(details, fmt.Sprintf("missing %s", filepath.ToSlash(relativePath(root, settingsPath))))
		} else {
			return nil, readinessErr("stat", settingsPath, err)
		}
	} else if !settingsInfo.IsDir() {
		settingsData, readErr := sys.ReadFile(settingsPath)
		if readErr != nil {
			return nil, readinessErr("read", settingsPath, readErr)
		}
		if projection.HasVSCodeManagedBlock(settingsData) {
			latestGenerated = maxModTime(latestGenerated, settingsInfo.ModTime())
		} else {
			details = append(details, fmt.Sprintf("missing Agent Layer managed block in %s", filepath.ToSlash(relativePath(root, settingsPath))))
		}
	}

	// .agents/skills/ is generated whenever any shared-skill consumer is enabled
	// (Codex, Antigravity, VS Code, or Copilot CLI). claude_vscode alone
	// does not trigger generation, so gate on the canonical shared predicate.
	if config.SharedAgentSkillsEnabled(cfg.Agents) {
		skillCount, err := countMarkdownFiles(sys, filepath.Join(root, ".agent-layer", "skills"))
		if err != nil {
			return nil, err
		}
		if skillCount > 0 {
			// Current skill projections preserve source bytes without a generated marker.
			sharedSkillsDir := filepath.Join(root, projection.SharedSkillsDir)
			newestSkill, skillsErr := newestSharedSkill(sys, sharedSkillsDir)
			if skillsErr != nil {
				return nil, skillsErr
			}
			if newestSkill.IsZero() {
				details = append(details, "missing generated shared skills under "+projection.SharedSkillsDir)
			} else {
				latestGenerated = maxModTime(latestGenerated, newestSkill)
			}
		}
	}

	// VS Code also imports the shared root MCP file when Muse generates it.
	// Claude settings remain specific to the Claude integrations.
	if projection.ProjectMCPEnabled(cfg.Agents) {
		if err := noteGeneratedOutput(projection.ProjectMCPPath); err != nil {
			return nil, err
		}
	}
	if projection.ClaudeEnabled(cfg.Agents) {
		if err := noteGeneratedOutput(projection.ClaudeSettingsPath); err != nil {
			return nil, err
		}
	}

	if !latestGenerated.IsZero() && configMTime.After(latestGenerated) {
		details = append(details, fmt.Sprintf(
			"%s is newer than generated VS Code outputs (config=%s, outputs=%s)",
			filepath.ToSlash(relativePath(root, configPath)),
			configMTime.UTC().Format(time.RFC3339),
			latestGenerated.UTC().Format(time.RFC3339),
		))
	}

	return newReadinessCheck(readinessCheckVSCodeNoSyncStaleOutput, details), nil
}

func detectFloatingDependencies(cfg *config.Config) *UpgradeReadinessCheck {
	details := make([]string, 0)
	for i, server := range cfg.MCP.Servers {
		// Floating versions only matter for enabled servers because disabled servers are not launched.
		if server.Enabled == nil || !*server.Enabled {
			continue
		}
		details = append(details, floatingDetails(i, server.ID, "command", server.Command)...)
		details = append(details, floatingDetails(i, server.ID, "url", server.URL)...)
		for argIdx, arg := range server.Args {
			details = append(details, floatingDetails(i, server.ID, fmt.Sprintf("args[%d]", argIdx), arg)...)
		}
		for _, envKey := range slices.Sorted(maps.Keys(server.Env)) {
			details = append(details, floatingDetails(i, server.ID, fmt.Sprintf("env.%s", envKey), server.Env[envKey])...)
		}
	}

	return newReadinessCheck(readinessCheckFloatingDependencies, details)
}

func floatingDetails(serverIndex int, serverID string, field string, value string) []string {
	if value == "" || !floatingDependencyPattern.MatchString(value) {
		return nil
	}
	return []string{fmt.Sprintf("mcp.servers[%d] id=%q %s=%q", serverIndex, serverID, field, value)}
}

func detectDisabledAgentArtifacts(root string, sys readinessSystem, cfg *config.Config) (*UpgradeReadinessCheck, error) {
	details := make([]string, 0)
	for _, artifact := range projection.DisabledClientArtifacts(cfg.Agents) {
		found, err := hasDisabledArtifact(root, sys, artifact)
		if err != nil {
			return nil, err
		}
		if found {
			details = append(details, fmt.Sprintf("%s: %s", artifact.Client, artifact.RelPath))
		}
	}
	workspace, err := os.Open(root) // #nosec G304 -- root is the project root selected by the caller.
	if err != nil {
		return nil, readinessErr("open", root, err)
	}
	defer func() { _ = workspace.Close() }()
	for _, legacy := range config.LegacySkillProjections {
		parent, err := fsutil.OpenDirAt(workspace, legacy.Parent)
		if errors.Is(err, os.ErrNotExist) || fsutil.IsNoFollowTypeError(err) {
			continue
		}
		if err != nil {
			return nil, readinessErr("open", legacy.Parent, err)
		}
		err = scanLegacySkills(root, parent, legacy.Name, legacy.Suffix, legacy.PreservedEntries, &details)
		_ = parent.Close()
		if err != nil {
			return nil, err
		}
	}
	return newReadinessCheck(readinessCheckDisabledArtifacts, details), nil
}

// Exclusive skill roots need only an Lstat. Read file contents only through
// real directories and only for regular files, never symlinks or FIFOs.
func hasDisabledArtifact(root string, sys readinessSystem, artifact projection.ClientArtifact) (bool, error) {
	if artifact.Evidence == nil {
		path := filepath.Join(root, artifact.RelPath)
		_, err := sys.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, readinessErr("lstat", path, err)
		}
		return true, nil
	}
	current := root
	parts := strings.Split(artifact.RelPath, "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := sys.Lstat(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, readinessErr("lstat", current, err)
		}
		if leaf := i == len(parts)-1; (leaf && !info.Mode().IsRegular()) || (!leaf && !info.IsDir()) {
			return false, nil
		}
	}
	data, err := sys.ReadFile(current)
	if err != nil {
		return false, readinessErr("read", current, err)
	}
	matched, err := artifact.Evidence(data)
	if err != nil {
		return false, readinessErr("evaluate", current, err)
	}
	return matched, nil
}

func sortReadinessChecks(checks []UpgradeReadinessCheck) {
	sort.Slice(checks, func(i, j int) bool {
		return checks[i].ID < checks[j].ID
	})
}

func countMarkdownFiles(sys readinessSystem, root string) (int, error) {
	if _, err := sys.Stat(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, readinessErr("stat", root, err)
	}

	count := 0
	err := sys.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".md") {
			count++
		}
		return nil
	})
	if err != nil {
		return 0, readinessErr("walk", root, err)
	}
	return count, nil
}

// scanLegacySkills follows only opened directories. Entry types are hints:
// both the directory and the marker file can change after ReadDir.
func scanLegacySkills(root string, parent *os.File, name, suffix string, preserved []string, details *[]string) error {
	dir, err := fsutil.OpenDirAt(parent, name)
	if errors.Is(err, os.ErrNotExist) || fsutil.IsNoFollowTypeError(err) {
		return nil
	}
	if err != nil {
		return readinessErr("open", filepath.Join(parent.Name(), name), err)
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return readinessErr("list", dir.Name(), err)
	}
	for _, entry := range entries {
		if slices.Contains(preserved, entry.Name()) {
			continue
		}
		if entry.IsDir() {
			if err := scanLegacySkills(root, dir, entry.Name(), suffix, nil, details); err != nil {
				return err
			}
			continue
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		path := filepath.Join(dir.Name(), entry.Name())
		data, err := fsutil.ReadRegularFileAt(dir, entry.Name())
		if errors.Is(err, unix.ELOOP) || errors.Is(err, fsutil.ErrNotRegularFile) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return readinessErr("read", path, err)
		}
		if projection.HasGeneratedFileMarker(data) {
			*details = append(*details, "legacy-skills: "+filepath.ToSlash(relativePath(root, path)))
		}
	}
	return nil
}

// Live shared skills may have a relocated .agents parent. Only their
// timestamps are needed, so no marker files are opened.
func newestSharedSkill(sys readinessSystem, root string) (time.Time, error) {
	if _, err := sys.Stat(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, nil
		}
		return time.Time{}, readinessErr("stat", root, err)
	}
	latest := time.Time{}
	err := sys.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), skillManifestFileName) {
			return nil
		}
		info, err := sys.Stat(path)
		if err != nil {
			return readinessErr("stat", path, err)
		}
		latest = maxModTime(latest, info.ModTime())
		return nil
	})
	if err != nil {
		return time.Time{}, readinessErr("walk", root, err)
	}
	return latest, nil
}

func maxModTime(current time.Time, candidate time.Time) time.Time {
	if current.IsZero() || candidate.After(current) {
		return candidate
	}
	return current
}

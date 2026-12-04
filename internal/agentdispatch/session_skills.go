package agentdispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
)

const (
	sessionSkillsClaudeFile          = "claude-settings.json"
	sessionSkillsCodexProfilePtrFile = "codex-skills-profile.path"
	sessionSkillsCodexProfilePrefix  = "al-dispatch-skills-"
	sessionSkillsCodexProfileSuffix  = ".config.toml"
	sessionSkillsAgyDir              = "agy-gemini-dir"
	sessionSkillsGrokDir             = "grok-home"
	injectedGrokAuthPathEnv          = "AL_DISPATCH_INJECTED_GROK_AUTH_PATH" // #nosec G101 -- internal env marker, not a credential.

	skillDirAgents = ".agents"
	skillDirClaude = ".claude"
	skillDirName   = "skills"
	skillEntryFile = "SKILL.md"

	agyConfigDirName   = "config"
	agyAppDataDirName  = "antigravity-cli"
	agySkillsFileName  = "skills.json"
	agyMigratedMarker  = ".migrated"
	agyMCPConfigFile   = "mcp_config.json"
	agyExcludeKey      = "exclude"
	grokConfigFileName = "config.toml"
	grokAuthFileName   = "auth.json"
	grokHooksDirName   = "hooks"
	grokHooksPathsFile = "hooks-paths"
	grokIgnoreKey      = "ignore"
)

// codexMaxInlineSkillsConfigBytes bounds a single Codex `-c skills.config=[...]`
// argv element to half of Linux's 128 KiB MAX_ARG_STRLEN before switching to a
// per-run `$CODEX_HOME/<profile>.config.toml` file passed via `-p`.
var codexMaxInlineSkillsConfigBytes = 64 * 1024

var grokCanonicalProtectedFiles = []string{
	grokHooksPathsFile,
	grokConfigFileName,
	"trusted_folders.toml",
	"managed_config.toml",
	"requirements.toml",
	"sandbox.toml",
}

var grokPersistedDirs = []string{
	"sessions",
	"logs",
	"installed-plugins",
	"long-running-background-tasks",
	"memory",
	"memtrace",
	"grove",
	"marketplace-cache",
}

var grokCopiedFiles = map[string]bool{
	"trusted_folders.toml": true,
	"managed_config.toml":  true,
	"requirements.toml":    true,
	"sandbox.toml":         true,
	"agent_id":             true,
}

func cloneSessionSkills(allowed *[]string) *[]string {
	if allowed == nil {
		return nil
	}
	out := make([]string, len(*allowed))
	copy(out, *allowed)
	sort.Strings(out)
	return &out
}

func validateSessionSkillsSyntax(allowed *[]string) (*[]string, error) {
	if allowed == nil {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(*allowed))
	for _, name := range *allowed {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return nil, exitError(ExitUsage, "allowed skill name must not be empty")
		}
		if trimmed != name {
			return nil, exitError(ExitUsage, fmt.Sprintf("invalid allowed skill name %q: must not have leading or trailing whitespace", name))
		}
		if _, dup := seen[name]; dup {
			return nil, exitError(ExitUsage, fmt.Sprintf("duplicate allowed skill %q", name))
		}
		seen[name] = struct{}{}
	}
	return cloneSessionSkills(allowed), nil
}

func validateSessionSkillsCapabilityAndSyntax(target targetMeta, allowed *[]string) (*[]string, error) {
	if allowed == nil {
		return nil, nil
	}
	if !target.SessionSkillsSupported {
		reason := target.SessionSkillsReason
		if reason == "" {
			reason = "provider does not support session-scoped skills"
		}
		return nil, exitError(ExitUsage, fmt.Sprintf("%s does not support session-scoped skills: %s", target.Name, reason))
	}
	return validateSessionSkillsSyntax(allowed)
}

func validateSessionSkillsScopeAndSkill(target targetMeta, allowed *[]string, requestedSkill string) (*[]string, error) {
	normalized, err := validateSessionSkillsCapabilityAndSyntax(target, allowed)
	if err != nil || normalized == nil {
		return normalized, err
	}
	if req := strings.TrimSpace(requestedSkill); req != "" && !slices.Contains(*normalized, req) {
		if len(*normalized) == 0 {
			return nil, exitError(ExitUsage, fmt.Sprintf("--skill %q cannot be used when repository skills are disabled for this session", req))
		}
		return nil, exitError(ExitUsage, fmt.Sprintf("--skill %q is excluded by the session skill allowlist", req))
	}
	return normalized, nil
}

func validateSessionSkillsForProject(project *config.ProjectConfig, target targetMeta, allowed *[]string, requestedSkill string, requireKnown bool) error {
	normalized, err := validateSessionSkillsScopeAndSkill(target, allowed, requestedSkill)
	if err != nil || normalized == nil {
		return err
	}
	if requireKnown {
		for _, name := range *normalized {
			if !projectHasSkill(project, name) {
				return exitError(ExitUsage, fmt.Sprintf("unknown allowed skill %q (not found in configured repository skills)", name))
			}
		}
	}
	return nil
}

type resolvedSessionSkillScope struct {
	allSkills    []string
	allowed      map[string]bool
	roots        []string
	agentsByRoot map[string][]string
	claudeByRoot map[string][]string
}

func resolveSessionSkillScope(project *config.ProjectConfig, workDir string, sessionSkills *[]string) (resolvedSessionSkillScope, bool) {
	if sessionSkills == nil || project == nil {
		return resolvedSessionSkillScope{}, false
	}
	roots := uniqueSkillRoots(project.EffectiveWorkspaceRoot(), workDir)
	nameSet := make(map[string]struct{}, len(project.Skills))
	for _, skill := range project.Skills {
		nameSet[skill.Name] = struct{}{}
	}
	agentsByRoot := make(map[string][]string)
	claudeByRoot := make(map[string][]string)
	for _, root := range roots {
		if names := discoverProjectedSkillNames(filepath.Join(root, skillDirAgents, skillDirName)); len(names) > 0 {
			agentsByRoot[root] = names
			for _, name := range names {
				nameSet[name] = struct{}{}
			}
		}
		if names := discoverProjectedSkillNames(filepath.Join(root, skillDirClaude, skillDirName)); len(names) > 0 {
			claudeByRoot[root] = names
			for _, name := range names {
				nameSet[name] = struct{}{}
			}
		}
	}
	if len(nameSet) == 0 {
		return resolvedSessionSkillScope{}, false
	}
	allSkills := make([]string, 0, len(nameSet))
	for name := range nameSet {
		allSkills = append(allSkills, name)
	}
	sort.Strings(allSkills)
	allowed := make(map[string]bool, len(*sessionSkills))
	for _, name := range *sessionSkills {
		allowed[name] = true
	}
	return resolvedSessionSkillScope{
		allSkills:    allSkills,
		allowed:      allowed,
		roots:        roots,
		agentsByRoot: agentsByRoot,
		claudeByRoot: claudeByRoot,
	}, true
}

func discoverProjectedSkillNames(skillsDir string) []string {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		info, statErr := os.Stat(filepath.Join(skillsDir, name, skillEntryFile))
		if statErr != nil || info.IsDir() {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func uniqueSkillRoots(workspaceRoot string, workDir string) []string {
	var candidates []string
	add := func(path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		cleaned := filepath.Clean(path)
		if !slices.Contains(candidates, cleaned) {
			candidates = append(candidates, cleaned)
		}
		resolved := clients.ResolvePath(cleaned)
		if resolved != "" && !slices.Contains(candidates, resolved) {
			candidates = append(candidates, resolved)
		}
	}
	walkToward := func(start, stop string) {
		if strings.TrimSpace(start) == "" {
			return
		}
		cur := filepath.Clean(start)
		add(cur)
		if strings.TrimSpace(stop) == "" {
			return
		}
		target := filepath.Clean(stop)
		rel, err := filepath.Rel(target, cur)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return
		}
		for cur != target {
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
			add(cur)
		}
	}
	add(workspaceRoot)
	walkToward(workDir, workspaceRoot)
	if strings.TrimSpace(workDir) != "" && strings.TrimSpace(workspaceRoot) != "" {
		walkToward(clients.ResolvePath(workDir), clients.ResolvePath(workspaceRoot))
	}
	return candidates
}

type codexSkillRule struct {
	absPath    string
	inlinePath string
	enabled    bool
}

func collectCodexSkillRules(workDir string, scope resolvedSessionSkillScope) []codexSkillRule {
	seenReal := make(map[string]struct{})
	var rules []codexSkillRule
	for _, root := range scope.roots {
		for _, name := range scope.agentsByRoot[root] {
			absPath := filepath.Join(root, skillDirAgents, skillDirName, name, skillEntryFile)
			key := clients.ResolvePath(absPath)
			if key == "" {
				key = absPath
			}
			if _, dup := seenReal[key]; dup {
				continue
			}
			seenReal[key] = struct{}{}
			inlinePath := shortestCodexInlinePath(workDir, absPath)
			rules = append(rules, codexSkillRule{
				absPath:    key,
				inlinePath: inlinePath,
				enabled:    scope.allowed[name],
			})
		}
	}
	return rules
}

func shortestCodexInlinePath(workDir, absPath string) string {
	best := absPath
	if strings.TrimSpace(workDir) == "" {
		return best
	}
	for _, pair := range [][2]string{
		{filepath.Clean(workDir), absPath},
		{clients.ResolvePath(workDir), clients.ResolvePath(absPath)},
	} {
		if pair[0] == "" || pair[1] == "" {
			continue
		}
		if rel, err := filepath.Rel(pair[0], pair[1]); err == nil && len(rel) < len(best) {
			best = filepath.ToSlash(rel)
		}
	}
	return best
}

func prepareCodexSessionSkills(runDir, runID string, env []string, workDir string, scope resolvedSessionSkillScope) (profileName string, inlineArg string, err error) {
	rules := collectCodexSkillRules(workDir, scope)
	if len(rules) == 0 {
		return "", "", nil
	}
	entries := make([]string, 0, len(rules))
	for _, rule := range rules {
		entries = append(entries, fmt.Sprintf("{path=%s,enabled=%t}", encodeTOMLBasicString(rule.inlinePath), rule.enabled))
	}
	inline := "skills.config=[" + strings.Join(entries, ",") + "]"
	if len(inline) <= codexMaxInlineSkillsConfigBytes {
		return "", inline, nil
	}

	codexHome, err := resolveCodexHomeDir(env)
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		return "", "", wrapExitError(ExitConfig, "prepare Codex home for session skills profile", err)
	}
	rtDir, err := ensureSessionMCPRuntimeDir(runDir)
	if err != nil {
		return "", "", err
	}
	suffix := sanitizeCodexProfileToken(runID)
	if suffix == "" {
		suffix = sanitizeCodexProfileToken(filepath.Base(runDir))
	}
	if suffix == "" {
		suffix = "session"
	}
	profileName = sessionSkillsCodexProfilePrefix + suffix
	profilePath := filepath.Join(codexHome, profileName+sessionSkillsCodexProfileSuffix)
	if err := fsutil.WriteFileAtomic(filepath.Join(rtDir, sessionSkillsCodexProfilePtrFile), []byte(profilePath+"\n"), 0o600); err != nil {
		return "", "", wrapExitError(ExitConfig, "record Codex session skills profile path", err)
	}
	var body strings.Builder
	for _, rule := range rules {
		fmt.Fprintf(&body, "[[skills.config]]\npath = %s\nenabled = %t\n\n", encodeTOMLBasicString(rule.absPath), rule.enabled)
	}
	if err := fsutil.WriteFileAtomic(profilePath, []byte(body.String()), 0o600); err != nil {
		return "", "", wrapExitError(ExitConfig, "write Codex session skills profile", err)
	}
	return profileName, "", nil
}

func resolveCodexHomeDir(env []string) (string, error) {
	if home, ok := clients.GetEnv(env, "CODEX_HOME"); ok && strings.TrimSpace(home) != "" {
		return filepath.Clean(strings.TrimSpace(home)), nil
	}
	if home, ok := clients.GetEnv(env, "HOME"); ok && strings.TrimSpace(home) != "" {
		return filepath.Join(filepath.Clean(strings.TrimSpace(home)), codex.HomeDirName), nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", wrapExitError(ExitConfig, "resolve default Codex home", err)
	}
	return filepath.Join(userHome, codex.HomeDirName), nil
}

func sanitizeCodexProfileToken(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func removeCodexSessionSkillsProfile(rtDir string) error {
	ptrPath := filepath.Join(rtDir, sessionSkillsCodexProfilePtrFile)
	data, err := fsutil.ReadRegularFile(ptrPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return wrapExitError(ExitConfig, "read Codex session skills profile pointer", err)
	}
	profilePath := strings.TrimSpace(string(data))
	var errs []error
	if profilePath != "" {
		base := filepath.Base(profilePath)
		if strings.HasPrefix(base, sessionSkillsCodexProfilePrefix) && strings.HasSuffix(base, sessionSkillsCodexProfileSuffix) {
			if rmErr := os.Remove(profilePath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				errs = append(errs, wrapExitError(ExitConfig, fmt.Sprintf("remove Codex session skills profile %s", profilePath), rmErr))
			}
		}
	}
	if rmErr := os.Remove(ptrPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		errs = append(errs, wrapExitError(ExitConfig, fmt.Sprintf("remove Codex session skills profile pointer %s", ptrPath), rmErr))
	}
	return errors.Join(errs...)
}

func skillToggleState(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

type claudeSessionSkillsSettingsDoc struct {
	SkillOverrides map[string]string `json:"skillOverrides"`
}

func stageClaudeSessionSkillsSettings(runDir string, allSkills []string, allowed map[string]bool) (string, error) {
	rtDir, err := ensureSessionMCPRuntimeDir(runDir)
	if err != nil {
		return "", err
	}
	doc := claudeSessionSkillsSettingsDoc{
		SkillOverrides: make(map[string]string, len(allSkills)),
	}
	for _, name := range allSkills {
		doc.SkillOverrides[name] = skillToggleState(allowed[name])
	}
	path := filepath.Join(rtDir, sessionSkillsClaudeFile)
	if err := writeJSONAtomic(path, doc); err != nil {
		return "", wrapExitError(ExitConfig, "write Claude session skills settings", err)
	}
	return path, nil
}

func museSessionSkillsConfigArg(workspaceRoot string, workDir string, allSkills []string, allowed map[string]bool) (string, error) {
	skillStates := make(map[string]string, len(allSkills))
	for _, name := range allSkills {
		rel := skillDirAgents + "/" + skillDirName + "/" + name + "/" + skillEntryFile
		skillStates[rel] = skillToggleState(allowed[name])
	}
	projects := make(map[string]map[string]string, 2)
	if canonWorkspace := clients.ResolvePath(workspaceRoot); canonWorkspace != "" {
		projects[canonWorkspace] = skillStates
	}
	if strings.TrimSpace(workDir) != "" {
		if canonWorkDir := clients.ResolvePath(workDir); canonWorkDir != "" {
			projects[canonWorkDir] = skillStates
		}
	}
	encoded, err := json.Marshal(projects)
	if err != nil {
		return "", wrapExitError(ExitConfig, "encode Muse session skills config", err)
	}
	return "skills.activation.projects=" + string(encoded), nil
}

// stageAntigravitySessionSkillsGeminiDir creates a per-run --gemini_dir overlay
// in the private runtime directory that keeps every canonical repo-local state
// store (.agy/antigravity-cli/*, .agy/config/projects, hooks, MCP config, etc.)
// symlinked directly to <configRoot>/.agy while supplying only a merged
// config/skills.json with repo-skill exclusions for this session.
func stageAntigravitySessionSkillsGeminiDir(configRoot string, runDir string, allSkills []string, allowed map[string]bool) (string, error) {
	rtDir, err := ensureSessionMCPRuntimeDir(runDir)
	if err != nil {
		return "", err
	}
	canonicalAgy := filepath.Join(configRoot, ".agy")
	canonicalAppData := filepath.Join(canonicalAgy, agyAppDataDirName)
	canonicalConfig := filepath.Join(canonicalAgy, agyConfigDirName)
	canonicalProjects := filepath.Join(canonicalConfig, "projects")
	if err := fsutil.EnsurePrivateDir(canonicalAgy); err != nil {
		return "", wrapExitError(ExitConfig, "prepare canonical Antigravity home", err)
	}
	for _, dir := range []string{canonicalAppData, canonicalConfig, canonicalProjects} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", wrapExitError(ExitConfig, "prepare canonical Antigravity directory", err)
		}
	}

	overlayDir := filepath.Join(rtDir, sessionSkillsAgyDir)
	if err := removeOverlayDir(overlayDir); err != nil {
		return "", wrapExitError(ExitConfig, "reset Antigravity session skills overlay", err)
	}
	overlayConfig := filepath.Join(overlayDir, agyConfigDirName)
	if err := os.MkdirAll(overlayConfig, 0o700); err != nil {
		return "", wrapExitError(ExitConfig, "create Antigravity session skills overlay", err)
	}

	topEntries, err := os.ReadDir(canonicalAgy)
	if err != nil {
		return "", wrapExitError(ExitConfig, "read canonical Antigravity home", err)
	}
	for _, entry := range topEntries {
		if entry.Name() == agyConfigDirName {
			continue
		}
		if err := os.Symlink(filepath.Join(canonicalAgy, entry.Name()), filepath.Join(overlayDir, entry.Name())); err != nil {
			return "", wrapExitError(ExitConfig, "link canonical Antigravity entry", err)
		}
	}

	cfgEntries, err := os.ReadDir(canonicalConfig)
	if err != nil {
		return "", wrapExitError(ExitConfig, "read canonical Antigravity config", err)
	}
	var hasMigrated, hasMCPConfig bool
	for _, entry := range cfgEntries {
		name := entry.Name()
		if name == agySkillsFileName {
			continue
		}
		if name == agyMigratedMarker {
			hasMigrated = true
		}
		if name == agyMCPConfigFile {
			hasMCPConfig = true
		}
		if err := os.Symlink(filepath.Join(canonicalConfig, name), filepath.Join(overlayConfig, name)); err != nil {
			return "", wrapExitError(ExitConfig, "link canonical Antigravity config entry", err)
		}
	}
	// Prevent agy's one-time migrator from moving canonical
	// .agy/antigravity-cli/mcp_config.json into this ephemeral overlay and
	// leaving a dangling symlink inside the repository checkout.
	if !hasMigrated {
		if err := fsutil.WriteFileAtomic(filepath.Join(overlayConfig, agyMigratedMarker), nil, 0o600); err != nil {
			return "", wrapExitError(ExitConfig, "write Antigravity overlay migration guard", err)
		}
	}
	if !hasMCPConfig {
		legacyMCP := filepath.Join(canonicalAppData, agyMCPConfigFile)
		if _, statErr := os.Lstat(legacyMCP); statErr == nil {
			if err := os.Symlink(legacyMCP, filepath.Join(overlayConfig, agyMCPConfigFile)); err != nil {
				return "", wrapExitError(ExitConfig, "link canonical Antigravity MCP config", err)
			}
		}
	}

	mergedDoc, err := buildAntigravityMergedSkillsDoc(filepath.Join(canonicalConfig, agySkillsFileName), allSkills, allowed)
	if err != nil {
		return "", err
	}
	if err := writeJSONAtomic(filepath.Join(overlayConfig, agySkillsFileName), mergedDoc); err != nil {
		return "", wrapExitError(ExitConfig, "write Antigravity session skills config", err)
	}
	return overlayDir, nil
}

func buildAntigravityMergedSkillsDoc(canonicalPath string, allSkills []string, allowed map[string]bool) (map[string]any, error) {
	doc := make(map[string]any)
	data, err := fsutil.ReadRegularFile(canonicalPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, wrapExitError(ExitConfig, "read canonical Antigravity skills.json", err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, wrapExitError(ExitConfig, "parse canonical Antigravity skills.json", err)
		}
		if doc == nil {
			return nil, exitError(ExitConfig, "parse canonical Antigravity skills.json: expected JSON object, got null")
		}
	}

	repoSkillSet := make(map[string]bool, len(allSkills))
	for _, name := range allSkills {
		repoSkillSet[name] = true
	}

	var mergedExclude []string
	for _, s := range stringSliceFromAny(doc[agyExcludeKey]) {
		if repoSkillSet[s] && allowed[s] {
			continue
		}
		if !slices.Contains(mergedExclude, s) {
			mergedExclude = append(mergedExclude, s)
		}
	}
	for _, name := range allSkills {
		if !allowed[name] && !slices.Contains(mergedExclude, name) {
			mergedExclude = append(mergedExclude, name)
		}
	}
	if len(mergedExclude) > 0 {
		doc[agyExcludeKey] = mergedExclude
	} else {
		delete(doc, agyExcludeKey)
	}
	return doc, nil
}

func replaceGeminiDirArg(args []string, overlayDir string) []string {
	const prefix = "--gemini_dir="
	replaced := make([]string, len(args))
	found := false
	for i, arg := range args {
		if strings.HasPrefix(arg, prefix) {
			replaced[i] = prefix + overlayDir
			found = true
			continue
		}
		replaced[i] = arg
	}
	if !found {
		replaced = append(replaced, prefix+overlayDir)
	}
	return replaced
}

// stageGrokSessionSkillsHome creates a per-run GROK_HOME overlay in the private
// runtime directory that keeps every canonical repo-local state store
// (sessions/, logs/, memory/, plugins/, auth via GROK_AUTH_PATH, etc.) in
// <configRoot>/.grok-config while supplying a merged config.toml with
// [skills].ignore for this session and regular-file copies of sandbox-verified
// trust/hook files so Grok's bwrap sandbox never rejects symlink components.
func stageGrokSessionSkillsHome(configRoot, runDir string, env []string, scope resolvedSessionSkillScope) ([]string, error) {
	rtDir, err := ensureSessionMCPRuntimeDir(runDir)
	if err != nil {
		return nil, err
	}
	canonicalHome := grok.HomeDir(configRoot)
	if err := grok.EnsureHome(configRoot); err != nil {
		return nil, wrapExitError(ExitConfig, "prepare canonical Grok home", err)
	}
	if err := ensureCanonicalGrokProtectedEntries(canonicalHome); err != nil {
		return nil, err
	}
	linkedDirs := make(map[string]bool, len(grokPersistedDirs))
	for _, name := range grokPersistedDirs {
		if err := os.MkdirAll(filepath.Join(canonicalHome, name), 0o700); err != nil {
			return nil, wrapExitError(ExitConfig, "prepare canonical Grok directory", err)
		}
		linkedDirs[name] = true
	}

	overlayHome := filepath.Join(rtDir, sessionSkillsGrokDir)
	if err := removeOverlayDir(overlayHome); err != nil {
		return nil, wrapExitError(ExitConfig, "reset Grok session skills overlay", err)
	}
	if err := os.MkdirAll(overlayHome, 0o700); err != nil {
		return nil, wrapExitError(ExitConfig, "create Grok session skills overlay", err)
	}

	for _, name := range grokPersistedDirs {
		if err := os.Symlink(filepath.Join(canonicalHome, name), filepath.Join(overlayHome, name)); err != nil {
			return nil, wrapExitError(ExitConfig, "link canonical Grok directory", err)
		}
	}

	entries, err := os.ReadDir(canonicalHome)
	if err != nil {
		return nil, wrapExitError(ExitConfig, "read canonical Grok home", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if linkedDirs[name] || name == grokConfigFileName || name == grokAuthFileName || name == grokHooksPathsFile ||
			name == "sandbox-bwrap-sentinel" ||
			strings.HasSuffix(name, ".lock") || strings.HasPrefix(name, "sandbox-blocked.") {
			continue
		}
		src := filepath.Join(canonicalHome, name)
		dst := filepath.Join(overlayHome, name)
		switch {
		case name == grokHooksDirName:
			if err := copyRegularDirTree(src, dst); err != nil {
				return nil, wrapExitError(ExitConfig, "copy canonical Grok hooks", err)
			}
		case grokCopiedFiles[name]:
			if err := copyRegularFile(src, dst, 0o600); err != nil {
				return nil, wrapExitError(ExitConfig, fmt.Sprintf("copy canonical Grok %s", name), err)
			}
		case entry.IsDir():
			if err := os.Symlink(src, dst); err != nil {
				return nil, wrapExitError(ExitConfig, fmt.Sprintf("link canonical Grok directory %s", name), err)
			}
		}
	}

	if err := writeGrokOverlayHooksPaths(canonicalHome, overlayHome); err != nil {
		return nil, err
	}

	mergedTOML, err := buildGrokMergedConfigTOML(filepath.Join(canonicalHome, grokConfigFileName), scope)
	if err != nil {
		return nil, err
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(overlayHome, grokConfigFileName), mergedTOML, 0o600); err != nil {
		return nil, wrapExitError(ExitConfig, "write Grok session skills config.toml", err)
	}

	updatedEnv := clients.SetUniqueEnv(env, grok.EnvHome, overlayHome)
	authInline, hasInline := clients.GetEnv(updatedEnv, grok.EnvAuth)
	authPath, hasAuthPath := clients.GetEnv(updatedEnv, grok.EnvAuthPath)
	if (!hasInline || strings.TrimSpace(authInline) == "") && (!hasAuthPath || strings.TrimSpace(authPath) == "") {
		updatedEnv = clients.SetUniqueEnv(updatedEnv, grok.EnvAuthPath, filepath.Join(canonicalHome, grokAuthFileName))
		updatedEnv = clients.SetUniqueEnv(updatedEnv, injectedGrokAuthPathEnv, "1")
	}
	return updatedEnv, nil
}

// ensureCanonicalGrokProtectedEntries mirrors Grok's workspace sandbox setup so
// canonical hook and policy files exist before they are registered read-only in
// the overlay's hooks-paths, preventing a sandboxed run from creating or
// modifying them inside the checkout. Existing files and symlinks are never
// overwritten or followed.
func ensureCanonicalGrokProtectedEntries(canonicalHome string) error {
	if err := os.Mkdir(filepath.Join(canonicalHome, grokHooksDirName), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return wrapExitError(ExitConfig, "prepare canonical Grok hooks directory", err)
	}
	for _, name := range grokCanonicalProtectedFiles {
		path := filepath.Join(canonicalHome, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- canonical Grok policy file under project .grok-config.
		if err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return wrapExitError(ExitConfig, fmt.Sprintf("prepare canonical Grok %s", name), err)
		}
		if closeErr := f.Close(); closeErr != nil {
			return wrapExitError(ExitConfig, fmt.Sprintf("close canonical Grok %s", name), closeErr)
		}
	}
	return nil
}

// writeGrokOverlayHooksPaths preserves every canonical hooks-paths entry (so
// Grok still validates and protects external hook targets) and appends the
// canonical .grok-config hook and policy paths so Grok's bwrap sandbox mounts
// them read-only alongside the overlay copies.
func writeGrokOverlayHooksPaths(canonicalHome, overlayHome string) error {
	canonicalFile, err := openNoFollowRegularFile(filepath.Join(canonicalHome, grokHooksPathsFile))
	if err != nil {
		return wrapExitError(ExitConfig, "read canonical Grok hooks-paths", err)
	}
	raw, readErr := io.ReadAll(canonicalFile)
	_ = canonicalFile.Close()
	if readErr != nil {
		return wrapExitError(ExitConfig, "read canonical Grok hooks-paths", readErr)
	}

	var lines []string
	seen := make(map[string]bool)
	addLine := func(line string) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || seen[trimmed] {
			return
		}
		seen[trimmed] = true
		lines = append(lines, trimmed)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		addLine(line)
	}

	resolvedHome := clients.ResolvePath(canonicalHome)
	if resolvedHome == "" {
		resolvedHome = filepath.Clean(canonicalHome)
	}
	addLine(filepath.Join(resolvedHome, grokHooksDirName))
	for _, name := range grokCanonicalProtectedFiles {
		addLine(filepath.Join(resolvedHome, name))
	}

	body := strings.Join(lines, "\n") + "\n"
	if err := fsutil.WriteFileAtomic(filepath.Join(overlayHome, grokHooksPathsFile), []byte(body), 0o600); err != nil {
		return wrapExitError(ExitConfig, "write Grok overlay hooks-paths", err)
	}
	return nil
}

func buildGrokMergedConfigTOML(canonicalPath string, scope resolvedSessionSkillScope) ([]byte, error) {
	doc := make(map[string]any)
	data, err := fsutil.ReadRegularFile(canonicalPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, wrapExitError(ExitConfig, "read canonical Grok config.toml", err)
	}
	if len(data) > 0 {
		if err := toml.Unmarshal(data, &doc); err != nil {
			return nil, wrapExitError(ExitConfig, "parse canonical Grok config.toml", err)
		}
		if doc == nil {
			doc = make(map[string]any)
		}
	}

	allowPathSet := make(map[string]bool)
	var excludePaths []string
	for _, root := range scope.roots {
		for _, pair := range []struct {
			dir   string
			names []string
		}{
			{skillDirAgents, scope.agentsByRoot[root]},
			{skillDirClaude, scope.claudeByRoot[root]},
		} {
			for _, name := range pair.names {
				p := filepath.Join(root, pair.dir, skillDirName, name)
				if scope.allowed[name] {
					allowPathSet[p] = true
				} else if !slices.Contains(excludePaths, p) {
					excludePaths = append(excludePaths, p)
				}
			}
		}
	}

	skillsTable := make(map[string]any)
	if rawSkills, ok := doc[skillDirName].(map[string]any); ok {
		for k, v := range rawSkills {
			skillsTable[k] = v
		}
	}

	var mergedIgnore []string
	for _, s := range stringSliceFromAny(skillsTable[grokIgnoreKey]) {
		if allowPathSet[s] || slices.Contains(mergedIgnore, s) {
			continue
		}
		mergedIgnore = append(mergedIgnore, s)
	}
	for _, p := range excludePaths {
		if !slices.Contains(mergedIgnore, p) {
			mergedIgnore = append(mergedIgnore, p)
		}
	}
	if len(mergedIgnore) > 0 {
		skillsTable[grokIgnoreKey] = mergedIgnore
	} else {
		delete(skillsTable, grokIgnoreKey)
	}
	if len(skillsTable) > 0 {
		doc[skillDirName] = skillsTable
	} else {
		delete(doc, skillDirName)
	}

	encoded, err := toml.Marshal(doc)
	if err != nil {
		return nil, wrapExitError(ExitConfig, "encode Grok session skills config.toml", err)
	}
	return encoded, nil
}

func stringSliceFromAny(raw any) []string {
	switch items := raw.(type) {
	case []string:
		return items
	case []any:
		out := make([]string, 0, len(items))
		for _, item := range items {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func ownerReadableMode(mode fs.FileMode) fs.FileMode {
	perm := mode.Perm() & 0o700
	if perm&0o600 == 0 {
		perm |= 0o600
	}
	return perm
}

func copyRegularFile(src, dst string, mode fs.FileMode) error {
	data, err := fsutil.ReadRegularFile(src)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(dst, data, mode)
}

func copyRegularDirTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil || !info.IsDir() {
		return err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		if entry.Type()&fs.ModeSymlink != 0 {
			// Copy target bytes for regular-file symlinks so bwrap sees only
			// regular files; skip symlinked directories to avoid cycles.
			targetInfo, statErr := os.Stat(srcPath)
			if statErr != nil || !targetInfo.Mode().IsRegular() {
				continue
			}
			if err := copyRegularFile(srcPath, dstPath, ownerReadableMode(targetInfo.Mode())); err != nil {
				return err
			}
			continue
		}
		if entry.IsDir() {
			if err := copyRegularDirTree(srcPath, dstPath); err != nil {
				return err
			}
			continue
		}
		fileInfo, statErr := entry.Info()
		if statErr != nil || !fileInfo.Mode().IsRegular() {
			continue
		}
		if err := copyRegularFile(srcPath, dstPath, ownerReadableMode(fileInfo.Mode())); err != nil {
			return err
		}
	}
	return nil
}

// removeOverlayDir removes an ephemeral overlay directory without ever
// following symlinks into canonical repo-local directories. If a child process
// tightened permissions on a real subdirectory inside the overlay, it restores
// owner rwx on non-symlink directories inside dir and retries removal.
func removeOverlayDir(dir string) error {
	err := os.RemoveAll(dir)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if !os.IsPermission(err) {
		return err
	}
	makeOwnRealDirsWritable(dir)
	if retryErr := os.RemoveAll(dir); retryErr != nil && !errors.Is(retryErr, os.ErrNotExist) {
		return retryErr
	}
	return nil
}

func makeOwnRealDirsWritable(dir string) {
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	_ = os.Chmod(dir, 0o700) // #nosec G302 -- owner-only directory permissions required to traverse and remove overlay entries.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		makeOwnRealDirsWritable(filepath.Join(dir, entry.Name()))
	}
}

func withoutInjectedGrokAuthPath(env []string) []string {
	val, ok := clients.GetEnv(env, injectedGrokAuthPathEnv)
	if !ok {
		return env
	}
	env = clients.UnsetEnv(env, injectedGrokAuthPathEnv)
	if val == "1" {
		env = clients.UnsetEnv(env, grok.EnvAuthPath)
	}
	return env
}

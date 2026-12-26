package agentdispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/antigravity"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
)

const (
	sessionSkillsClaudeFile = "claude-settings.json"
	sessionSkillsAgyDir     = "agy-gemini-dir"
	sessionSkillsGrokDir    = "grok-home"
	injectedGrokHomeEnv     = "AL_DISPATCH_INJECTED_GROK_HOME"
	injectedGrokAuthPathEnv = "AL_DISPATCH_INJECTED_GROK_AUTH_PATH" // #nosec G101 -- internal env marker, not a credential.

	skillDirAgents     = ".agents"
	skillDirClaude     = ".claude"
	skillDirName       = "skills"
	skillEntryFile     = "SKILL.md"
	agyConfigDirName   = "config"
	agySkillsFileName  = "skills.json"
	agyMCPConfigFile   = "mcp_config.json"
	grokConfigFileName = "config.toml"
	grokHooksDirName   = "hooks"
	grokHooksPathsFile = "hooks-paths"
)

// codexMaxInlineSkillsConfigBytes bounds a single Codex `-c skills.config=[...]`
// argv element to half of Linux's 128 KiB MAX_ARG_STRLEN so oversized catalogs
// fail loudly with ExitConfig before execve can fail with E2BIG.
var codexMaxInlineSkillsConfigBytes = 64 * 1024

var (
	grokCanonicalProtectedFiles = []string{grokHooksPathsFile, grokConfigFileName, "trusted_folders.toml", "managed_config.toml", "requirements.toml", "sandbox.toml"}
	grokPersistedDirs           = []string{"sessions", "logs", "installed-plugins", "long-running-background-tasks", "memory", "memtrace", "grove", "marketplace-cache"}
	grokCopiedFiles             = []string{"trusted_folders.toml", "managed_config.toml", "requirements.toml", "sandbox.toml", "agent_id"}
)

func cloneSessionSkills(allowed *[]string) *[]string {
	if allowed == nil {
		return nil
	}
	out := append([]string{}, *allowed...)
	slices.Sort(out)
	return &out
}

func validateSessionSkillsSyntax(allowed *[]string) (*[]string, error) {
	if allowed == nil {
		return nil, nil
	}
	seen := make(map[string]bool, len(*allowed))
	for _, name := range *allowed {
		trimmed := strings.TrimSpace(name)
		switch {
		case trimmed == "":
			return nil, exitError(ExitUsage, "allowed skill name must not be empty")
		case trimmed != name:
			return nil, exitError(ExitUsage, fmt.Sprintf("invalid allowed skill name %q: must not have leading or trailing whitespace", name))
		case seen[name]:
			return nil, exitError(ExitUsage, fmt.Sprintf("duplicate allowed skill %q", name))
		}
		seen[name] = true
	}
	return cloneSessionSkills(allowed), nil
}

func validateSessionSkills(project *config.ProjectConfig, target targetMeta, allowed *[]string, requestedSkill string, requireKnown bool) (*[]string, error) {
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
	normalized, err := validateSessionSkillsSyntax(allowed)
	if err != nil {
		return nil, err
	}
	if req := strings.TrimSpace(requestedSkill); req != "" && !slices.Contains(*normalized, req) {
		if len(*normalized) == 0 {
			return nil, exitError(ExitUsage, fmt.Sprintf("--skill %q cannot be used when repository skills are disabled for this session", req))
		}
		return nil, exitError(ExitUsage, fmt.Sprintf("--skill %q is excluded by the session skill allowlist", req))
	}
	if requireKnown {
		for _, name := range *normalized {
			if !projectHasSkill(project, name) {
				return nil, exitError(ExitUsage, fmt.Sprintf("unknown allowed skill %q (not found in configured repository skills)", name))
			}
		}
	}
	return normalized, nil
}

type resolvedSessionSkillScope struct {
	allSkills []string
	allowed   map[string]bool
	roots     []string
	projected map[string]map[string][]string // clientDir -> root -> skill names
}

func resolveSessionSkillScope(project *config.ProjectConfig, workDir string, sessionSkills *[]string) (resolvedSessionSkillScope, bool) {
	if sessionSkills == nil || project == nil {
		return resolvedSessionSkillScope{}, false
	}
	roots := uniqueSkillRoots(project.EffectiveWorkspaceRoot(), workDir)
	configured := make(map[string]bool, len(project.Skills))
	nameSet := make(map[string]bool, len(project.Skills))
	for _, skill := range project.Skills {
		configured[skill.Name] = true
		nameSet[skill.Name] = true
	}
	projected := map[string]map[string][]string{skillDirAgents: {}, skillDirClaude: {}}
	for _, root := range roots {
		for clientDir, byRoot := range projected {
			skillsDir := filepath.Join(root, clientDir, skillDirName)
			entries, err := os.ReadDir(skillsDir)
			if err != nil {
				continue
			}
			var names []string
			for _, entry := range entries {
				if info, statErr := os.Stat(filepath.Join(skillsDir, entry.Name(), skillEntryFile)); statErr == nil && !info.IsDir() {
					names = append(names, entry.Name())
					nameSet[entry.Name()] = true
				}
			}
			if len(names) > 0 {
				slices.Sort(names)
				byRoot[root] = names
			}
		}
	}
	if len(nameSet) == 0 {
		return resolvedSessionSkillScope{}, false
	}
	allowed := make(map[string]bool, len(*sessionSkills))
	for _, name := range *sessionSkills {
		if configured[name] {
			allowed[name] = true
		}
	}
	return resolvedSessionSkillScope{allSkills: slices.Sorted(maps.Keys(nameSet)), allowed: allowed, roots: roots, projected: projected}, true
}

func uniqueSkillRoots(workspaceRoot, workDir string) []string {
	var roots []string
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		cleaned := filepath.Clean(p)
		for _, c := range []string{cleaned, clients.ResolvePath(cleaned)} {
			if c != "" && !slices.Contains(roots, c) {
				roots = append(roots, c)
			}
		}
	}
	add(workspaceRoot)
	add(workDir)
	if strings.TrimSpace(workDir) == "" || strings.TrimSpace(workspaceRoot) == "" {
		return roots
	}
	for _, pair := range [][2]string{
		{filepath.Clean(workDir), filepath.Clean(workspaceRoot)},
		{clients.ResolvePath(workDir), clients.ResolvePath(workspaceRoot)},
	} {
		cur, stop := filepath.Clean(pair[0]), filepath.Clean(pair[1])
		rel, err := filepath.Rel(stop, cur)
		if pair[0] == "" || pair[1] == "" || err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		for cur != stop && filepath.Dir(cur) != cur {
			cur = filepath.Dir(cur)
			add(cur)
		}
	}
	return roots
}

func codexSessionSkillsConfigArg(workDir string, scope resolvedSessionSkillScope) (string, error) {
	allowedByReal := make(map[string]bool)
	for _, root := range scope.roots {
		for _, name := range scope.projected[skillDirAgents][root] {
			key := clients.ResolvePath(filepath.Join(root, skillDirAgents, skillDirName, name, skillEntryFile))
			allowedByReal[key] = allowedByReal[key] || scope.allowed[name]
		}
	}
	seenReal := make(map[string]bool, len(allowedByReal))
	cleanWD, resolvedWD := "", ""
	if strings.TrimSpace(workDir) != "" {
		cleanWD, resolvedWD = filepath.Clean(workDir), clients.ResolvePath(workDir)
	}
	var entries []string
	for _, root := range scope.roots {
		for _, name := range scope.projected[skillDirAgents][root] {
			absPath := filepath.Join(root, skillDirAgents, skillDirName, name, skillEntryFile)
			key := clients.ResolvePath(absPath)
			if seenReal[key] {
				continue
			}
			seenReal[key] = true
			best := absPath
			for _, pair := range [][2]string{{cleanWD, absPath}, {resolvedWD, key}} {
				if pair[0] != "" && pair[1] != "" {
					if rel, err := filepath.Rel(pair[0], pair[1]); err == nil && len(rel) < len(best) {
						best = filepath.ToSlash(rel)
					}
				}
			}
			entries = append(entries, fmt.Sprintf("{path=%s,enabled=%t}", encodeTOMLBasicString(best), allowedByReal[key]))
		}
	}
	if len(entries) == 0 {
		return "", nil
	}
	inline := "skills.config=[" + strings.Join(entries, ",") + "]"
	if len(inline) > codexMaxInlineSkillsConfigBytes {
		return "", exitError(ExitConfig, fmt.Sprintf("Codex session skill override is %d bytes across %d projected skills, exceeding the %d-byte inline argument safety limit; reduce projected skill copies or omit session skill scoping", len(inline), len(entries), codexMaxInlineSkillsConfigBytes))
	}
	return inline, nil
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
	doc := claudeSessionSkillsSettingsDoc{SkillOverrides: make(map[string]string, len(allSkills))}
	for _, name := range allSkills {
		doc.SkillOverrides[name] = skillToggleState(allowed[name])
	}
	path := filepath.Join(rtDir, sessionSkillsClaudeFile)
	if err := writeJSONAtomic(path, doc); err != nil {
		return "", wrapExitError(ExitConfig, "write Claude session skills settings", err)
	}
	return path, nil
}

func museSessionSkillsConfigArg(workspaceRoot string, configuredSkills []config.Skill, scope resolvedSessionSkillScope) (string, error) {
	projects := make(map[string]map[string]string, len(scope.roots))
	for _, dir := range scope.roots {
		names := scope.projected[skillDirAgents][dir]
		if len(names) == 0 {
			continue
		}
		if canon := clients.ResolvePath(dir); canon != "" {
			if projects[canon] == nil {
				projects[canon] = make(map[string]string, len(names))
			}
			for _, name := range names {
				projects[canon][skillDirAgents+"/"+skillDirName+"/"+name+"/"+skillEntryFile] = skillToggleState(scope.allowed[name])
			}
		}
	}
	if len(configuredSkills) > 0 && strings.TrimSpace(workspaceRoot) != "" {
		if canon := clients.ResolvePath(workspaceRoot); canon != "" && projects[canon] == nil {
			states := make(map[string]string, len(configuredSkills))
			for _, skill := range configuredSkills {
				states[skillDirAgents+"/"+skillDirName+"/"+skill.Name+"/"+skillEntryFile] = skillToggleState(scope.allowed[skill.Name])
			}
			projects[canon] = states
		}
	}
	encoded, err := json.Marshal(projects)
	if err != nil {
		return "", wrapExitError(ExitConfig, "encode Muse session skills config", err)
	}
	arg := "skills.activation.projects=" + string(encoded)
	if len(arg) > codexMaxInlineSkillsConfigBytes {
		return "", exitError(ExitConfig, fmt.Sprintf("Muse session skill override is %d bytes across %d skills, exceeding the %d-byte inline argument safety limit; reduce projected skill copies or omit session skill scoping", len(arg), len(scope.allSkills), codexMaxInlineSkillsConfigBytes))
	}
	return arg, nil
}

// stageAntigravityGeminiDirOverlay creates a per-run --gemini_dir overlay
// symlinking canonical <configRoot>/.agy state stores while isolating
// session-scoped config/skills.json and/or API-key auth state (private cache
// so acp-auth-state.json never leaks into canonical .agy, merged modelProvider
// settings, and excluded OAuth token files).
func stageAntigravityGeminiDirOverlay(configRoot, runDir string, skillsScope resolvedSessionSkillScope, apiKeyAuth bool) (string, error) {
	canonicalAgy := filepath.Join(configRoot, ".agy")
	canonicalAppData, canonicalConfig := filepath.Join(canonicalAgy, "antigravity-cli"), filepath.Join(canonicalAgy, agyConfigDirName)
	if err := fsutil.EnsurePrivateDir(canonicalAgy); err != nil {
		return "", wrapExitError(ExitConfig, "prepare canonical Antigravity home", err)
	}
	requiredDirs := []string{canonicalAppData, filepath.Join(canonicalConfig, "projects")}
	if apiKeyAuth {
		requiredDirs = append(requiredDirs,
			filepath.Join(canonicalAppData, "conversations"),
			filepath.Join(canonicalAppData, "brain"),
		)
	}
	for _, dir := range requiredDirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", wrapExitError(ExitConfig, "prepare canonical Antigravity directory", err)
		}
	}
	overlayDir, err := resetOverlayDir(runDir, sessionSkillsAgyDir, "", "Antigravity runtime overlay")
	if err != nil {
		return "", err
	}
	skipTop := func(name string) bool {
		return (skillsScope.allowed != nil && name == agyConfigDirName) || (apiKeyAuth && name == "antigravity-cli")
	}
	if _, err := symlinkDirEntries(canonicalAgy, overlayDir, skipTop, "canonical Antigravity home"); err != nil {
		return "", err
	}
	if apiKeyAuth {
		overlayAppData := filepath.Join(overlayDir, "antigravity-cli")
		if err := os.MkdirAll(filepath.Join(overlayAppData, "cache"), 0o700); err != nil {
			return "", wrapExitError(ExitConfig, "create Antigravity API-key cache overlay", err)
		}
		skipAppData := func(name string) bool {
			return name == "cache" || name == "settings.json" || strings.HasPrefix(name, "antigravity-oauth-token")
		}
		if _, err := symlinkDirEntries(canonicalAppData, overlayAppData, skipAppData, "canonical Antigravity app data"); err != nil {
			return "", err
		}
		settingsDoc, err := readCanonicalConfigDoc(filepath.Join(canonicalAppData, "settings.json"), "canonical Antigravity settings.json", json.Unmarshal)
		if err != nil {
			return "", err
		}
		if settingsDoc == nil {
			return "", exitError(ExitConfig, "parse canonical Antigravity settings.json: expected JSON object, got null")
		}
		maps.Copy(settingsDoc, antigravity.APIKeySettingsOverride())
		if err := writeJSONAtomic(filepath.Join(overlayAppData, "settings.json"), settingsDoc); err != nil {
			return "", wrapExitError(ExitConfig, "write Antigravity API-key settings overlay", err)
		}
	}
	if skillsScope.allowed == nil {
		return overlayDir, nil
	}
	overlayConfig := filepath.Join(overlayDir, agyConfigDirName)
	if err := os.MkdirAll(overlayConfig, 0o700); err != nil {
		return "", wrapExitError(ExitConfig, "create Antigravity session skills overlay config", err)
	}
	linkedCfg, err := symlinkDirEntries(canonicalConfig, overlayConfig, func(name string) bool { return name == agySkillsFileName }, "canonical Antigravity config")
	if err != nil {
		return "", err
	}
	// Prevent agy's one-time migrator from moving canonical mcp_config.json into this ephemeral overlay.
	if !slices.Contains(linkedCfg, ".migrated") {
		if err := fsutil.WriteFileAtomic(filepath.Join(overlayConfig, ".migrated"), nil, 0o600); err != nil {
			return "", wrapExitError(ExitConfig, "write Antigravity overlay migration guard", err)
		}
	}
	if !slices.Contains(linkedCfg, agyMCPConfigFile) {
		legacyMCP := filepath.Join(canonicalAppData, agyMCPConfigFile)
		if _, statErr := os.Lstat(legacyMCP); statErr == nil {
			if err := os.Symlink(legacyMCP, filepath.Join(overlayConfig, agyMCPConfigFile)); err != nil {
				return "", wrapExitError(ExitConfig, "link canonical Antigravity MCP config", err)
			}
		}
	}
	mergedDoc, err := buildAntigravityMergedSkillsDoc(filepath.Join(canonicalConfig, agySkillsFileName), skillsScope.allSkills, skillsScope.allowed)
	if err != nil {
		return "", err
	}
	if err := writeJSONAtomic(filepath.Join(overlayConfig, agySkillsFileName), mergedDoc); err != nil {
		return "", wrapExitError(ExitConfig, "write Antigravity session skills config", err)
	}
	return overlayDir, nil
}

func buildAntigravityMergedSkillsDoc(canonicalPath string, allSkills []string, allowed map[string]bool) (map[string]any, error) {
	doc, err := readCanonicalConfigDoc(canonicalPath, "canonical Antigravity skills.json", json.Unmarshal)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, exitError(ExitConfig, "parse canonical Antigravity skills.json: expected JSON object, got null")
	}
	remove := make(map[string]bool, len(allSkills))
	var add []string
	for _, name := range allSkills {
		if allowed[name] {
			remove[name] = true
		} else {
			add = append(add, name)
		}
	}
	applyExclusionMerge(doc, "exclude", remove, add)
	return doc, nil
}

func replaceGeminiDirArg(args []string, overlayDir string) []string {
	const prefix = "--gemini_dir="
	replaced, found := slices.Clone(args), false
	for i, arg := range replaced {
		if strings.HasPrefix(arg, prefix) {
			replaced[i], found = prefix+overlayDir, true
		}
	}
	if !found {
		replaced = append(replaced, prefix+overlayDir)
	}
	return replaced
}

// stageGrokSessionSkillsHome creates a per-run GROK_HOME overlay symlinking
// canonical state stores, copying sandbox-verified hook/policy files as regular
// files, and merging [skills].ignore into config.toml. Only a repo-managed
// .grok-config home is created or prepared; external/user homes (~/.grok) are
// read-only.
func stageGrokSessionSkillsHome(configRoot, runDir string, env []string, cfg config.GrokConfig, scope resolvedSessionSkillScope) ([]string, error) {
	canonicalHome, err := resolveCanonicalGrokHome(env)
	if err != nil {
		return nil, err
	}
	managedHome := config.GrokLocalConfigDirEnabled(cfg) && clients.SamePath(canonicalHome, grok.HomeDir(configRoot))
	if managedHome {
		if err := grok.EnsureHome(configRoot); err != nil {
			return nil, wrapExitError(ExitConfig, "prepare canonical Grok home", err)
		}
		if err := ensureCanonicalGrokProtectedEntries(canonicalHome); err != nil {
			return nil, err
		}
	}
	overlayHome, err := resetOverlayDir(runDir, sessionSkillsGrokDir, "", "Grok session skills overlay")
	if err != nil {
		return nil, err
	}
	for _, name := range grokPersistedDirs {
		src, dst := filepath.Join(canonicalHome, name), filepath.Join(overlayHome, name)
		if managedHome {
			if err := os.MkdirAll(src, 0o700); err != nil {
				return nil, wrapExitError(ExitConfig, "prepare canonical Grok directory", err)
			}
			if err := os.Symlink(src, dst); err != nil {
				return nil, wrapExitError(ExitConfig, "link canonical Grok directory", err)
			}
			continue
		}
		if _, statErr := os.Stat(src); statErr == nil {
			if err := os.Symlink(src, dst); err != nil {
				return nil, wrapExitError(ExitConfig, "link canonical Grok directory", err)
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, wrapExitError(ExitConfig, "stat canonical Grok directory", statErr)
		}
	}
	entries, err := os.ReadDir(canonicalHome)
	if err != nil && (!errors.Is(err, os.ErrNotExist) || managedHome) {
		return nil, wrapExitError(ExitConfig, "read canonical Grok home", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		src, dst := filepath.Join(canonicalHome, name), filepath.Join(overlayHome, name)
		switch {
		case slices.Contains(grokPersistedDirs, name) || name == grokConfigFileName || name == "auth.json" ||
			name == grokHooksPathsFile || name == "sandbox-bwrap-sentinel" ||
			strings.HasSuffix(name, ".lock") || strings.HasPrefix(name, "sandbox-blocked."):
		case name == grokHooksDirName:
			if err := copyRegularDirTree(src, dst); err != nil {
				return nil, wrapExitError(ExitConfig, "copy canonical Grok hooks", err)
			}
		case slices.Contains(grokCopiedFiles, name):
			if err := copyRegularFile(src, dst, 0o600); err != nil {
				return nil, wrapExitError(ExitConfig, "copy canonical Grok "+name, err)
			}
		case entry.IsDir():
			if err := os.Symlink(src, dst); err != nil {
				return nil, wrapExitError(ExitConfig, "link canonical Grok directory "+name, err)
			}
		}
	}
	if err := writeGrokOverlayHooksPaths(canonicalHome, overlayHome, managedHome); err != nil {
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
	updatedEnv = clients.SetUniqueEnv(updatedEnv, injectedGrokHomeEnv, "1")
	if authInline, _ := clients.GetEnv(updatedEnv, grok.EnvAuth); strings.TrimSpace(authInline) == "" {
		if authPath, _ := clients.GetEnv(updatedEnv, grok.EnvAuthPath); strings.TrimSpace(authPath) == "" {
			updatedEnv = clients.SetUniqueEnv(updatedEnv, grok.EnvAuthPath, filepath.Join(canonicalHome, "auth.json"))
			updatedEnv = clients.SetUniqueEnv(updatedEnv, injectedGrokAuthPathEnv, "1")
		}
	}
	return updatedEnv, nil
}

func resolveCanonicalGrokHome(env []string) (string, error) {
	if current, ok := clients.GetEnv(env, grok.EnvHome); ok && strings.TrimSpace(current) != "" {
		return clients.ResolveHome(current), nil
	}
	if homeDir, ok := clients.GetEnv(env, envHome); ok && strings.TrimSpace(homeDir) != "" {
		return filepath.Join(clients.ResolveHome(homeDir), ".grok"), nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(homeDir) == "" {
		return "", wrapExitError(ExitConfig, "resolve default Grok home", err)
	}
	return filepath.Join(homeDir, ".grok"), nil
}

// ensureCanonicalGrokProtectedEntries ensures canonical hook/policy files exist
// before read-only registration in hooks-paths without overwriting or following symlinks.
func ensureCanonicalGrokProtectedEntries(canonicalHome string) error {
	if err := os.Mkdir(filepath.Join(canonicalHome, grokHooksDirName), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return wrapExitError(ExitConfig, "prepare canonical Grok hooks directory", err)
	}
	for _, name := range grokCanonicalProtectedFiles {
		f, err := os.OpenFile(filepath.Join(canonicalHome, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- canonical Grok policy file under project .grok-config.
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return wrapExitError(ExitConfig, "prepare canonical Grok "+name, err)
		}
		if err := f.Close(); err != nil {
			return wrapExitError(ExitConfig, "close canonical Grok "+name, err)
		}
	}
	return nil
}

// writeGrokOverlayHooksPaths preserves canonical hooks-paths (failing closed on
// symlinks) and appends canonical hook and policy paths for bwrap RO mounts.
func writeGrokOverlayHooksPaths(canonicalHome, overlayHome string, managedHome bool) error {
	var lines []string
	f, err := openNoFollowRegularFile(filepath.Join(canonicalHome, grokHooksPathsFile))
	if err != nil {
		if managedHome || !errors.Is(err, os.ErrNotExist) {
			return wrapExitError(ExitConfig, "read canonical Grok hooks-paths", err)
		}
	} else {
		raw, readErr := io.ReadAll(f)
		_ = f.Close()
		if readErr != nil {
			return wrapExitError(ExitConfig, "read canonical Grok hooks-paths", readErr)
		}
		for _, rawLine := range strings.Split(string(raw), "\n") {
			if line := strings.TrimSpace(rawLine); line != "" && !slices.Contains(lines, line) {
				lines = append(lines, line)
			}
		}
	}
	resolvedHome := clients.ResolvePath(canonicalHome)
	for _, p := range []string{
		filepath.Join(resolvedHome, grokHooksDirName),
		clients.ResolvePath(filepath.Join(canonicalHome, grokHooksDirName)),
	} {
		if p != "" && !slices.Contains(lines, p) {
			lines = append(lines, p)
		}
	}
	for _, name := range grokCanonicalProtectedFiles {
		if p := filepath.Join(resolvedHome, name); !slices.Contains(lines, p) {
			lines = append(lines, p)
		}
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(overlayHome, grokHooksPathsFile), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return wrapExitError(ExitConfig, "write Grok overlay hooks-paths", err)
	}
	return nil
}

func buildGrokMergedConfigTOML(canonicalPath string, scope resolvedSessionSkillScope) ([]byte, error) {
	doc, err := readCanonicalConfigDoc(canonicalPath, "canonical Grok config.toml", toml.Unmarshal)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		doc = make(map[string]any)
	}
	allowPathSet := make(map[string]bool)
	var excludePaths []string
	for _, root := range scope.roots {
		for _, clientDir := range []string{skillDirAgents, skillDirClaude} {
			for _, name := range scope.projected[clientDir][root] {
				p := filepath.Join(root, clientDir, skillDirName, name)
				if scope.allowed[name] {
					allowPathSet[p] = true
				} else {
					excludePaths = append(excludePaths, p)
				}
			}
		}
	}
	skillsTable := make(map[string]any)
	if rawSkills, ok := doc[skillDirName].(map[string]any); ok {
		skillsTable = maps.Clone(rawSkills)
	}
	applyExclusionMerge(skillsTable, "ignore", allowPathSet, excludePaths)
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

func readCanonicalConfigDoc(path, label string, unmarshal func([]byte, any) error) (map[string]any, error) {
	doc := make(map[string]any)
	data, err := fsutil.ReadRegularFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, wrapExitError(ExitConfig, "read "+label, err)
	}
	if len(data) > 0 {
		if err := unmarshal(data, &doc); err != nil {
			return nil, wrapExitError(ExitConfig, "parse "+label, err)
		}
	}
	return doc, nil
}

func resetOverlayDir(runDir, subDir, extraSubDir, label string) (string, error) {
	rtDir, err := ensureSessionMCPRuntimeDir(runDir)
	if err != nil {
		return "", err
	}
	overlayDir := filepath.Join(rtDir, subDir)
	if err := removeOverlayDir(overlayDir); err != nil {
		return "", wrapExitError(ExitConfig, "reset "+label, err)
	}
	if err := os.MkdirAll(filepath.Join(overlayDir, extraSubDir), 0o700); err != nil {
		return "", wrapExitError(ExitConfig, "create "+label, err)
	}
	return overlayDir, nil
}

func symlinkDirEntries(srcDir, dstDir string, skip func(string) bool, label string) ([]string, error) {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return nil, wrapExitError(ExitConfig, "read "+label, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if skip(name) {
			continue
		}
		if err := os.Symlink(filepath.Join(srcDir, name), filepath.Join(dstDir, name)); err != nil {
			return nil, wrapExitError(ExitConfig, "link "+label+" entry", err)
		}
		names = append(names, name)
	}
	return names, nil
}

func applyExclusionMerge(doc map[string]any, key string, remove map[string]bool, add []string) {
	merged := make([]string, 0, len(add))
	for _, item := range stringSliceFromAny(doc[key]) {
		if !remove[item] && !slices.Contains(merged, item) {
			merged = append(merged, item)
		}
	}
	for _, item := range add {
		if !slices.Contains(merged, item) {
			merged = append(merged, item)
		}
	}
	if len(merged) > 0 {
		doc[key] = merged
	} else {
		delete(doc, key)
	}
}

func stringSliceFromAny(raw any) []string {
	if items, ok := raw.([]string); ok {
		return items
	}
	items, _ := raw.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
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
	resolvedSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	return filepath.WalkDir(resolvedSrc, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(resolvedSrc, path)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(dstPath, 0o700)
		}
		// os.Stat follows regular-file symlinks so bwrap sees regular copies,
		// while WalkDir never descends into symlinked directories.
		if fileInfo, statErr := os.Stat(path); statErr == nil && fileInfo.Mode().IsRegular() {
			return copyRegularFile(path, dstPath, (fileInfo.Mode().Perm()&0o700)|0o400)
		}
		return nil
	})
}

// removeOverlayDir removes an ephemeral overlay directory without ever
// following symlinks into canonical repo-local directories, restoring owner
// rwx on non-symlink subdirectories if removal hits permission errors.
func removeOverlayDir(dir string) error {
	err := os.RemoveAll(dir)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if !os.IsPermission(err) {
		return err
	}
	if info, lerr := os.Lstat(dir); lerr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		_ = os.Chmod(dir, 0o700) // #nosec G302 -- owner-only directory permissions required to open and traverse overlay root.
		if root, openErr := os.OpenRoot(dir); openErr == nil {
			_ = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
				if walkErr == nil && rel != "." && d.IsDir() && d.Type()&fs.ModeSymlink == 0 {
					_ = root.Chmod(rel, 0o700) // #nosec G302 -- owner-only directory permissions required to traverse and remove overlay entries.
				}
				return nil
			})
			_ = root.Close()
		}
	}
	if retryErr := os.RemoveAll(dir); retryErr != nil && !errors.Is(retryErr, os.ErrNotExist) {
		return retryErr
	}
	return nil
}

func withoutInjectedGrokSessionEnv(env []string) []string {
	for _, pair := range [][2]string{
		{injectedGrokHomeEnv, grok.EnvHome},
		{injectedGrokAuthPathEnv, grok.EnvAuthPath},
	} {
		if val, ok := clients.GetEnv(env, pair[0]); ok {
			if env = clients.UnsetEnv(env, pair[0]); val == "1" {
				env = clients.UnsetEnv(env, pair[1])
			}
		}
	}
	return env
}

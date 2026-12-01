package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

// CodexTrustPrerequisite describes a missing or untrusted project trust entry
// in the effective CODEX_HOME configuration (whether managed <main>/.codex,
// user-level ~/.codex, or an explicit foreign CODEX_HOME from shell or .env).
// Native Codex ignores a linked worktree's disposable .codex/config.toml and
// .codex/rules/default.rules layer until the workspace is trusted in the
// selected CODEX_HOME's config.toml.
type CodexTrustPrerequisite struct {
	CodexHome       string
	ConfigPath      string
	WorkspaceRoot   string
	Untrusted       bool
	ManagedMainHome bool
}

// Message returns a concise human-readable explanation of the trust prerequisite.
func (p *CodexTrustPrerequisite) Message() string {
	if p == nil {
		return ""
	}
	if p.Untrusted {
		return fmt.Sprintf(messages.WarningsLinkedWorktreeCodexTrustUntrustedFmt, p.ConfigPath, p.WorkspaceRoot, p.WorkspaceRoot)
	}
	return fmt.Sprintf(messages.WarningsLinkedWorktreeCodexTrustRequiredFmt, p.ConfigPath, p.WorkspaceRoot, p.WorkspaceRoot)
}

// Fix returns actionable remediation instructions naming the exact TOML stanza
// and config file path required by native Codex.
func (p *CodexTrustPrerequisite) Fix() string {
	if p == nil {
		return ""
	}
	if p.ManagedMainHome {
		return fmt.Sprintf(messages.WarningsLinkedWorktreeCodexTrustManagedMainFixFmt, p.WorkspaceRoot, p.ConfigPath)
	}
	return fmt.Sprintf(messages.WarningsLinkedWorktreeCodexTrustRequiredFixFmt, p.WorkspaceRoot, p.ConfigPath)
}

// Error formats the prerequisite as a single actionable error string for
// headless launch gates (such as `al dispatch --agent codex`).
func (p *CodexTrustPrerequisite) Error() string {
	if p == nil {
		return ""
	}
	return p.Message() + " " + p.Fix()
}

// Warning converts the prerequisite into a structured sync/doctor warning.
func (p *CodexTrustPrerequisite) Warning() warnings.Warning {
	return warnings.Warning{
		Code:     warnings.CodeLinkedWorktreeCodexTrustRequired,
		Subject:  p.ConfigPath,
		Message:  p.Message(),
		Fix:      p.Fix(),
		Source:   warnings.SourceInternal,
		Severity: warnings.SeverityWarning,
	}
}

// CheckLinkedWorktreeCodexTrust inspects the effective CODEX_HOME for Codex CLI
// / headless Codex dispatch (combining env and projectEnv from main's
// .agent-layer/.env with fill-missing semantics, and checking both managed
// <configRoot>/.codex and external/user homes) and returns a
// CodexTrustPrerequisite if native Codex will skip loading
// workspaceRoot/.codex/config.toml and .codex/rules/.
func CheckLinkedWorktreeCodexTrust(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.CodexConfig) *CodexTrustPrerequisite {
	if configRoot == "" || workspaceRoot == "" || filepath.Clean(configRoot) == filepath.Clean(workspaceRoot) {
		return nil
	}
	effectiveHome := effectiveCodexHome(configRoot, workspaceRoot, env, projectEnv, cfg)
	if effectiveHome == "" {
		return nil
	}
	return checkCodexTrustAtHome(configRoot, workspaceRoot, effectiveHome)
}

// CheckLinkedWorktreeCodexTrustForAgents checks the effective CODEX_HOME(s)
// selected by enabled Codex and VS Code launchers in a linked Git worktree,
// deduplicating shared homes.
func CheckLinkedWorktreeCodexTrustForAgents(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, agents config.AgentsConfig) []*CodexTrustPrerequisite {
	if configRoot == "" || workspaceRoot == "" || filepath.Clean(configRoot) == filepath.Clean(workspaceRoot) {
		return nil
	}
	codexEnabled := config.IsAgentEnabled(agents.Codex.Enabled)
	vscodeEnabled := config.IsAgentEnabled(agents.VSCode.Enabled)
	if !codexEnabled && !vscodeEnabled {
		return nil
	}
	var homes []string
	appendUnique := func(home string) {
		if home == "" {
			return
		}
		for _, existing := range homes {
			if existing == home {
				return
			}
		}
		homes = append(homes, home)
	}
	if codexEnabled {
		appendUnique(effectiveCodexHome(configRoot, workspaceRoot, env, projectEnv, agents.Codex))
	}
	if vscodeEnabled {
		// internal/clients/vscode/launch.go selects <configRoot>/.codex whenever
		// vscode is enabled and local_config_dir is true, even if a foreign
		// CODEX_HOME is inherited; otherwise it follows Codex's effective home.
		if config.CodexLocalConfigDirEnabled(agents.Codex) {
			appendUnique(canonicalTrustPath(filepath.Join(configRoot, ".codex")))
		} else {
			appendUnique(effectiveCodexHome(configRoot, workspaceRoot, env, projectEnv, agents.Codex))
		}
	}
	var out []*CodexTrustPrerequisite
	for _, home := range homes {
		if prereq := checkCodexTrustAtHome(configRoot, workspaceRoot, home); prereq != nil {
			out = append(out, prereq)
		}
	}
	return out
}

func checkCodexTrustAtHome(configRoot, workspaceRoot, effectiveHome string) *CodexTrustPrerequisite {
	canonicalWS := canonicalTrustPath(workspaceRoot)
	mainHome := canonicalTrustPath(filepath.Join(configRoot, ".codex"))
	isManagedMain := effectiveHome == mainHome
	configPath := filepath.Join(effectiveHome, "config.toml")
	trustChain := codexTrustLookupChain(configRoot, canonicalWS)

	data, err := os.ReadFile(configPath) // #nosec G304 -- inspects effective CODEX_HOME/config.toml read-only.
	if err != nil {
		return &CodexTrustPrerequisite{
			CodexHome:       effectiveHome,
			ConfigPath:      configPath,
			WorkspaceRoot:   canonicalWS,
			ManagedMainHome: isManagedMain,
		}
	}
	var doc map[string]any
	if err := toml.Unmarshal(data, &doc); err != nil {
		return &CodexTrustPrerequisite{
			CodexHome:       effectiveHome,
			ConfigPath:      configPath,
			WorkspaceRoot:   canonicalWS,
			ManagedMainHome: isManagedMain,
		}
	}
	projects, _ := doc["projects"].(map[string]any)
	if len(projects) == 0 {
		return &CodexTrustPrerequisite{
			CodexHome:       effectiveHome,
			ConfigPath:      configPath,
			WorkspaceRoot:   canonicalWS,
			ManagedMainHome: isManagedMain,
		}
	}

	byCanonical := make(map[string]string, len(projects))
	for rawKey, rawVal := range projects {
		entry, ok := rawVal.(map[string]any)
		if !ok {
			continue
		}
		level, _ := entry["trust_level"].(string)
		level = strings.TrimSpace(level)
		if level == "" {
			continue
		}
		byCanonical[canonicalTrustPath(rawKey)] = level
	}

	for _, candidate := range trustChain {
		level, exists := byCanonical[candidate]
		if !exists {
			continue
		}
		if level == "trusted" {
			return nil
		}
		return &CodexTrustPrerequisite{
			CodexHome:       effectiveHome,
			ConfigPath:      configPath,
			WorkspaceRoot:   canonicalWS,
			Untrusted:       level == "untrusted",
			ManagedMainHome: isManagedMain,
		}
	}

	return &CodexTrustPrerequisite{
		CodexHome:       effectiveHome,
		ConfigPath:      configPath,
		WorkspaceRoot:   canonicalWS,
		ManagedMainHome: isManagedMain,
	}
}

// codexTrustLookupChain mirrors native Codex's project trust hierarchy for a
// linked Git worktree: explicit workspace root, then the worktree's Git root,
// then the main checkout's Git root.
func codexTrustLookupChain(configRoot, canonicalWS string) []string {
	var chain []string
	appendUnique := func(path string) {
		if path == "" {
			return
		}
		clean := canonicalTrustPath(path)
		for _, existing := range chain {
			if existing == clean {
				return
			}
		}
		chain = append(chain, clean)
	}
	appendUnique(canonicalWS)
	if roots, _, err := projectroot.FindProjectRoots(canonicalWS); err == nil && roots.LinkedWorktree {
		appendUnique(roots.WorktreeRoot)
	}
	if mainGitRoot, found, err := projectroot.FindGitRoot(canonicalTrustPath(configRoot)); err == nil && found {
		appendUnique(mainGitRoot)
	} else {
		appendUnique(configRoot)
	}
	return chain
}

// codexHomeTargetsMain reports whether Codex CLI's effective CODEX_HOME
// (combining env and main's .agent-layer/.env) resolves to main's shared
// <configRoot>/.codex directory rather than a foreign override or ~/.codex.
func codexHomeTargetsMain(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.CodexConfig) bool {
	if !config.CodexLocalConfigDirEnabled(cfg) {
		return false
	}
	mainHome := canonicalTrustPath(filepath.Join(configRoot, ".codex"))
	return effectiveCodexHome(configRoot, workspaceRoot, env, projectEnv, cfg) == mainHome
}

// effectiveCodexHome resolves the canonical CODEX_HOME directory that Codex CLI
// / headless Codex dispatch will use, matching clients.BuildEnv fill-missing
// merging and codex.ConfigureEnvironmentForWorkspace home selection.
func effectiveCodexHome(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.CodexConfig) string {
	merged := effectiveEnvWithProject(env, projectEnv)
	mainHome := canonicalTrustPath(filepath.Join(configRoot, ".codex"))
	wtHome := canonicalTrustPath(filepath.Join(workspaceRoot, ".codex"))
	rawCodexHome, hasCodexHome := firstEnvValue(merged, "CODEX_HOME")

	if config.CodexLocalConfigDirEnabled(cfg) {
		if !hasCodexHome || rawCodexHome == "" {
			return mainHome
		}
		selected := resolveCodexHomePath(configRoot, workspaceRoot, rawCodexHome)
		if selected == mainHome || selected == wtHome {
			return mainHome
		}
		return selected
	}

	// local_config_dir = false: stale repo-local homes matching main or worktree
	// are cleared, falling back to native ~/.codex.
	if hasCodexHome && rawCodexHome != "" {
		selected := resolveCodexHomePath(configRoot, workspaceRoot, rawCodexHome)
		if selected != mainHome && selected != wtHome {
			return selected
		}
	}
	homeDir, ok := firstEnvValue(merged, "HOME")
	if !ok || strings.TrimSpace(homeDir) == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil || strings.TrimSpace(homeDir) == "" {
			return ""
		}
	}
	return canonicalTrustPath(filepath.Join(filepath.Clean(homeDir), ".codex"))
}

// effectiveEnvWithProject applies fill-missing merging from projectEnv
// (main's .agent-layer/.env) onto baseEnv, matching clients.BuildEnv so a
// non-empty base value wins while a missing or empty key is filled by .env.
func effectiveEnvWithProject(baseEnv []string, projectEnv map[string]string) []string {
	if len(projectEnv) == 0 {
		return baseEnv
	}
	out := append([]string(nil), baseEnv...)
	for key, val := range projectEnv {
		if val == "" {
			continue
		}
		prefix := key + "="
		matched := false
		for i, entry := range out {
			if strings.HasPrefix(entry, prefix) {
				matched = true
				if strings.TrimPrefix(entry, prefix) == "" {
					out[i] = prefix + val
				}
				break
			}
		}
		if !matched {
			out = append(out, prefix+val)
		}
	}
	return out
}

func resolveCodexHomePath(configRoot, workspaceRoot, current string) string {
	if current == "" {
		return ""
	}
	selected := canonicalTrustPath(current)
	if filepath.IsAbs(current) {
		return selected
	}
	mainHome := canonicalTrustPath(filepath.Join(configRoot, ".codex"))
	wtHome := canonicalTrustPath(filepath.Join(workspaceRoot, ".codex"))
	if isCodexHomeShorthand(current) {
		if workspaceRoot != "" && selected == wtHome {
			return mainHome
		}
		if _, err := os.Lstat(".codex"); os.IsNotExist(err) {
			return mainHome
		}
	}
	return selected
}

func isCodexHomeShorthand(current string) bool {
	found := false
	for _, part := range strings.FieldsFunc(current, func(r rune) bool { return r == '/' || r == rune(os.PathSeparator) }) {
		switch part {
		case ".":
		case ".codex":
			if found {
				return false
			}
			found = true
		default:
			return false
		}
	}
	return found
}

func firstEnvValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix), true
		}
	}
	return "", false
}

func canonicalTrustPath(path string) string {
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return filepath.Clean(path)
		}
		path = cwd + string(os.PathSeparator) + path
	}
	return filepath.Clean(resolvePhysicalTrustPath(path))
}

func resolvePhysicalTrustPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	trimmed := strings.TrimRight(path, string(os.PathSeparator))
	parent, leaf := filepath.Split(trimmed)
	if leaf == "" || parent == "" {
		return path
	}
	resolvedParent := resolvePhysicalTrustPath(parent)
	return strings.TrimRight(resolvedParent, string(os.PathSeparator)) + string(os.PathSeparator) + leaf
}

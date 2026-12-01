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
// in the effective CODEX_HOME config.toml for a linked Git worktree.
type CodexTrustPrerequisite struct {
	CodexHome, ConfigPath, WorkspaceRoot string
	Untrusted, ManagedMainHome           bool
}

// Message returns a concise explanation of the trust prerequisite.
func (p *CodexTrustPrerequisite) Message() string {
	if p == nil {
		return ""
	}
	if p.Untrusted {
		return fmt.Sprintf(messages.WarningsLinkedWorktreeCodexTrustUntrustedFmt, p.ConfigPath, p.WorkspaceRoot, p.WorkspaceRoot)
	}
	return fmt.Sprintf(messages.WarningsLinkedWorktreeCodexTrustRequiredFmt, p.ConfigPath, p.WorkspaceRoot, p.WorkspaceRoot)
}

// Fix returns remediation instructions naming the exact TOML entry and config path.
func (p *CodexTrustPrerequisite) Fix() string {
	if p == nil {
		return ""
	}
	if p.ManagedMainHome {
		return fmt.Sprintf(messages.WarningsLinkedWorktreeCodexTrustManagedMainFixFmt, p.WorkspaceRoot, p.ConfigPath)
	}
	return fmt.Sprintf(messages.WarningsLinkedWorktreeCodexTrustRequiredFixFmt, p.WorkspaceRoot, p.ConfigPath)
}

// Error formats the prerequisite as a single actionable error string.
func (p *CodexTrustPrerequisite) Error() string {
	if p == nil {
		return ""
	}
	return p.Message() + " " + p.Fix()
}

// Warning converts the prerequisite into a structured sync/doctor warning.
func (p *CodexTrustPrerequisite) Warning() warnings.Warning {
	return warnings.Warning{
		Code: warnings.CodeLinkedWorktreeCodexTrustRequired, Subject: p.ConfigPath,
		Message: p.Message(), Fix: p.Fix(), Source: warnings.SourceInternal, Severity: warnings.SeverityWarning,
	}
}

// CheckLinkedWorktreeCodexTrust checks whether the effective CODEX_HOME trusts
// workspaceRoot (or its worktree/main Git root) so native Codex loads the
// worktree's disposable .codex/ layer.
func CheckLinkedWorktreeCodexTrust(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.CodexConfig) *CodexTrustPrerequisite {
	if configRoot == "" || workspaceRoot == "" || filepath.Clean(configRoot) == filepath.Clean(workspaceRoot) {
		return nil
	}
	if home := effectiveCodexHome(configRoot, workspaceRoot, env, projectEnv, cfg); home != "" {
		return checkCodexTrustAtHome(configRoot, workspaceRoot, home)
	}
	return nil
}

// CheckLinkedWorktreeCodexTrustForAgents checks the effective CODEX_HOME(s)
// for enabled Codex and VS Code launchers in a linked Git worktree.
func CheckLinkedWorktreeCodexTrustForAgents(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, agents config.AgentsConfig) []*CodexTrustPrerequisite {
	if configRoot == "" || workspaceRoot == "" || filepath.Clean(configRoot) == filepath.Clean(workspaceRoot) {
		return nil
	}
	codexEnabled, vscodeEnabled := config.IsAgentEnabled(agents.Codex.Enabled), config.IsAgentEnabled(agents.VSCode.Enabled)
	if !codexEnabled && !vscodeEnabled {
		return nil
	}
	var homes []string
	if codexEnabled || !config.CodexLocalConfigDirEnabled(agents.Codex) {
		if h := effectiveCodexHome(configRoot, workspaceRoot, env, projectEnv, agents.Codex); h != "" {
			homes = append(homes, h)
		}
	}
	if vscodeEnabled && config.CodexLocalConfigDirEnabled(agents.Codex) {
		if mainHome := cleanTrustPath(filepath.Join(configRoot, ".codex")); len(homes) == 0 || homes[0] != mainHome {
			homes = append(homes, mainHome)
		}
	}
	var out []*CodexTrustPrerequisite
	for _, h := range homes {
		if prereq := checkCodexTrustAtHome(configRoot, workspaceRoot, h); prereq != nil {
			out = append(out, prereq)
		}
	}
	return out
}

func checkCodexTrustAtHome(configRoot, workspaceRoot, effectiveHome string) *CodexTrustPrerequisite {
	canonicalWS := cleanTrustPath(workspaceRoot)
	isManagedMain := effectiveHome == cleanTrustPath(filepath.Join(configRoot, ".codex"))
	configPath := filepath.Join(effectiveHome, "config.toml")
	prereq := func(untrusted bool) *CodexTrustPrerequisite {
		return &CodexTrustPrerequisite{CodexHome: effectiveHome, ConfigPath: configPath, WorkspaceRoot: canonicalWS, Untrusted: untrusted, ManagedMainHome: isManagedMain}
	}

	data, err := os.ReadFile(configPath) // #nosec G304 -- inspects effective CODEX_HOME/config.toml read-only.
	if err != nil {
		return prereq(false)
	}
	var doc map[string]any
	if err := toml.Unmarshal(data, &doc); err != nil {
		return prereq(false)
	}
	projects, _ := doc["projects"].(map[string]any)
	byPath := make(map[string]string, len(projects))
	for rawKey, rawVal := range projects {
		if entry, ok := rawVal.(map[string]any); ok {
			if level, _ := entry["trust_level"].(string); strings.TrimSpace(level) != "" {
				byPath[cleanTrustPath(rawKey)] = strings.TrimSpace(level)
			}
		}
	}

	chain := []string{canonicalWS}
	if roots, _, err := projectroot.FindProjectRoots(canonicalWS); err == nil && roots.LinkedWorktree && roots.WorktreeRoot != "" {
		chain = append(chain, cleanTrustPath(roots.WorktreeRoot))
	}
	if mainGitRoot, found, err := projectroot.FindGitRoot(cleanTrustPath(configRoot)); err == nil && found {
		chain = append(chain, cleanTrustPath(mainGitRoot))
	} else {
		chain = append(chain, cleanTrustPath(configRoot))
	}
	for _, candidate := range chain {
		if level, ok := byPath[candidate]; ok {
			if level == "trusted" {
				return nil
			}
			return prereq(level == "untrusted")
		}
	}
	return prereq(false)
}

func codexHomeTargetsMain(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.CodexConfig) bool {
	return config.CodexLocalConfigDirEnabled(cfg) &&
		effectiveCodexHome(configRoot, workspaceRoot, env, projectEnv, cfg) == cleanTrustPath(filepath.Join(configRoot, ".codex"))
}

func effectiveCodexHome(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.CodexConfig) string {
	mainHome, wtHome := cleanTrustPath(filepath.Join(configRoot, ".codex")), cleanTrustPath(filepath.Join(workspaceRoot, ".codex"))
	raw := lookupEnvWithProject(env, projectEnv, "CODEX_HOME")
	isLocal := func(raw, selected string) bool {
		return selected == mainHome || selected == wtHome || filepath.Clean(raw) == ".codex"
	}
	if config.CodexLocalConfigDirEnabled(cfg) {
		if raw == "" {
			return mainHome
		}
		if selected := cleanTrustPath(raw); isLocal(raw, selected) {
			return mainHome
		} else {
			return selected
		}
	}
	if raw != "" {
		if selected := cleanTrustPath(raw); !isLocal(raw, selected) {
			return selected
		}
	}
	homeDir := lookupEnvWithProject(env, projectEnv, "HOME")
	if strings.TrimSpace(homeDir) == "" {
		var err error
		if homeDir, err = os.UserHomeDir(); err != nil || strings.TrimSpace(homeDir) == "" {
			return ""
		}
	}
	return cleanTrustPath(filepath.Join(homeDir, ".codex"))
}

func lookupEnvWithProject(env []string, projectEnv map[string]string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if val := strings.TrimPrefix(entry, prefix); val != "" {
				return val
			}
		}
	}
	return projectEnv[key]
}

func cleanTrustPath(path string) string {
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
	}
	cleaned := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

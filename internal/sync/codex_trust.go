package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

const (
	codexTrustLevelKey       = "trust_level"
	codexTrustLevelTrusted   = "trusted"
	codexTrustLevelUntrusted = "untrusted"
)

// CodexTrustPrerequisite describes a missing or untrusted project trust entry
// for a linked worktree or the main Git root it inherits trust from.
type CodexTrustPrerequisite struct {
	CodexHome, ConfigPath, WorkspaceRoot     string
	Untrusted, ManagedMainHome, MainCheckout bool
}

// Message returns a concise explanation of the trust prerequisite.
func (p *CodexTrustPrerequisite) Message() string {
	if p == nil {
		return ""
	}
	if p.MainCheckout {
		if p.Untrusted {
			return fmt.Sprintf(messages.WarningsMainCheckoutCodexTrustUntrustedFmt, p.ConfigPath, p.WorkspaceRoot)
		}
		return fmt.Sprintf(messages.WarningsMainCheckoutCodexTrustRequiredFmt, p.ConfigPath, p.WorkspaceRoot)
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

// CheckLinkedWorktreeCodexTrust checks an existing linked worktree or predicts
// trust for new ones from the main checkout. Sync adds new worktrees to the
// managed Codex home. Other homes must already trust the main Git root.
func CheckLinkedWorktreeCodexTrust(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.CodexConfig) *CodexTrustPrerequisite {
	if configRoot == "" || workspaceRoot == "" {
		return nil
	}
	if filepath.Clean(configRoot) == filepath.Clean(workspaceRoot) && codexHomeTargetsMain(configRoot, workspaceRoot, env, projectEnv, cfg) {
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
		if mainHome := cleanTrustPath(filepath.Join(configRoot, providerhome.CodexDirName)); len(homes) == 0 || !providerhome.SamePath(homes[0], mainHome) {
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
	mainCheckout := filepath.Clean(configRoot) == filepath.Clean(workspaceRoot)
	var chain []string
	if !mainCheckout {
		canonicalWS := cleanTrustPath(workspaceRoot)
		chain = append(chain, canonicalWS)
		if roots, _, err := projectroot.FindProjectRoots(canonicalWS); err == nil && roots.LinkedWorktree && roots.WorktreeRoot != "" {
			chain = append(chain, cleanTrustPath(roots.WorktreeRoot))
		}
	}
	mainRoot := cleanTrustPath(configRoot)
	if gitRoot, found, err := projectroot.FindGitRoot(mainRoot); err == nil && found {
		mainRoot = gitRoot
	}
	chain = append(chain, mainRoot)

	isManagedMain := providerhome.SamePath(effectiveHome, filepath.Join(configRoot, providerhome.CodexDirName))
	configPath := filepath.Join(effectiveHome, "config.toml")
	prereq := func(untrusted bool) *CodexTrustPrerequisite {
		return &CodexTrustPrerequisite{
			CodexHome: effectiveHome, ConfigPath: configPath, WorkspaceRoot: chain[0],
			Untrusted: untrusted, ManagedMainHome: isManagedMain, MainCheckout: mainCheckout,
		}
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
			if level, _ := entry[codexTrustLevelKey].(string); strings.TrimSpace(level) != "" {
				byPath[cleanTrustPath(rawKey)] = strings.TrimSpace(level)
			}
		}
	}

	for _, candidate := range chain {
		if level, ok := byPath[candidate]; ok {
			if level == codexTrustLevelTrusted {
				return nil
			}
			return prereq(level == codexTrustLevelUntrusted)
		}
	}
	return prereq(false)
}

func codexHomeTargetsMain(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.CodexConfig) bool {
	return config.CodexLocalConfigDirEnabled(cfg) &&
		providerhome.SamePath(effectiveCodexHome(configRoot, workspaceRoot, env, projectEnv, cfg), filepath.Join(configRoot, providerhome.CodexDirName))
}

// effectiveCodexHome returns the home native Codex loads config.toml from. It
// applies providerhome.SelectCodex, the same selection the Codex launcher and
// headless dispatch apply to the child environment, so the trust check never
// inspects a different home than the one Codex starts with. Relative CODEX_HOME
// values resolve from the process working directory, exactly as at launch.
func effectiveCodexHome(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.CodexConfig) string {
	// BuildEnv lets a non-empty process value win and fills a missing or empty
	// one from the project env, so an empty result means CODEX_HOME is unset.
	current := lookupEnvWithProject(env, projectEnv, "CODEX_HOME")
	selection := providerhome.SelectCodex(configRoot, workspaceRoot, current, current != "", config.CodexLocalConfigDirEnabled(cfg))
	if selection.Export && selection.Home != "" {
		return cleanTrustPath(selection.Home)
	}
	homeDir := lookupEnvWithProject(env, projectEnv, "HOME")
	if strings.TrimSpace(homeDir) == "" {
		var err error
		if homeDir, err = os.UserHomeDir(); err != nil || strings.TrimSpace(homeDir) == "" {
			return ""
		}
	}
	return cleanTrustPath(filepath.Join(homeDir, providerhome.CodexDirName))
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

// cleanTrustPath canonicalizes a path for trust comparisons, resolving symlinks
// in every existing component, including the parents of a missing leaf.
func cleanTrustPath(path string) string {
	return providerhome.Canonical(path)
}

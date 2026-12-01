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
// in an external (user-level or explicit foreign) CODEX_HOME configuration.
// Native Codex ignores a linked worktree's disposable .codex/config.toml and
// .codex/rules/default.rules layer until the workspace is trusted in the
// selected CODEX_HOME's config.toml.
type CodexTrustPrerequisite struct {
	CodexHome     string
	ConfigPath    string
	WorkspaceRoot string
	Untrusted     bool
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

// CheckLinkedWorktreeCodexTrust inspects the effective external CODEX_HOME
// (when local_config_dir is false or CODEX_HOME points to a foreign directory
// outside main's .codex/) and returns a CodexTrustPrerequisite if native Codex
// will skip loading workspaceRoot/.codex/config.toml and .codex/rules/.
//
// It returns nil when not in a linked worktree, when main's managed
// <configRoot>/.codex is the effective CODEX_HOME, or when the effective
// external CODEX_HOME already trusts the workspace (matching native Codex's
// workspace -> worktree Git root -> main Git root trust lookup).
func CheckLinkedWorktreeCodexTrust(configRoot, workspaceRoot string, env []string, cfg config.CodexConfig) *CodexTrustPrerequisite {
	if configRoot == "" || workspaceRoot == "" || filepath.Clean(configRoot) == filepath.Clean(workspaceRoot) {
		return nil
	}
	effectiveHome, isExternal := effectiveExternalCodexHome(configRoot, workspaceRoot, env, cfg)
	if !isExternal || effectiveHome == "" {
		return nil
	}

	canonicalWS := canonicalTrustPath(workspaceRoot)
	configPath := filepath.Join(effectiveHome, "config.toml")
	trustChain := codexTrustLookupChain(configRoot, canonicalWS)

	data, err := os.ReadFile(configPath) // #nosec G304 -- inspects user/foreign CODEX_HOME/config.toml read-only.
	if err != nil {
		return &CodexTrustPrerequisite{
			CodexHome:     effectiveHome,
			ConfigPath:    configPath,
			WorkspaceRoot: canonicalWS,
		}
	}
	var doc map[string]any
	if err := toml.Unmarshal(data, &doc); err != nil {
		return &CodexTrustPrerequisite{
			CodexHome:     effectiveHome,
			ConfigPath:    configPath,
			WorkspaceRoot: canonicalWS,
		}
	}
	projects, _ := doc["projects"].(map[string]any)
	if len(projects) == 0 {
		return &CodexTrustPrerequisite{
			CodexHome:     effectiveHome,
			ConfigPath:    configPath,
			WorkspaceRoot: canonicalWS,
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
			CodexHome:     effectiveHome,
			ConfigPath:    configPath,
			WorkspaceRoot: canonicalWS,
			Untrusted:     level == "untrusted",
		}
	}

	return &CodexTrustPrerequisite{
		CodexHome:     effectiveHome,
		ConfigPath:    configPath,
		WorkspaceRoot: canonicalWS,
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

func effectiveExternalCodexHome(configRoot, workspaceRoot string, env []string, cfg config.CodexConfig) (string, bool) {
	mainHome := canonicalTrustPath(filepath.Join(configRoot, ".codex"))
	wtHome := canonicalTrustPath(filepath.Join(workspaceRoot, ".codex"))
	rawCodexHome, hasCodexHome := lastEnvValue(env, "CODEX_HOME")

	if config.CodexLocalConfigDirEnabled(cfg) {
		if !hasCodexHome || rawCodexHome == "" {
			return "", false
		}
		cleaned := filepath.Clean(rawCodexHome)
		if !filepath.IsAbs(rawCodexHome) && cleaned == ".codex" {
			if _, err := os.Lstat(".codex"); os.IsNotExist(err) {
				return "", false
			}
		}
		resolved := canonicalTrustPath(rawCodexHome)
		if resolved == mainHome || resolved == wtHome {
			return "", false
		}
		return resolved, true
	}

	// local_config_dir = false: stale repo-local homes matching main or worktree
	// are cleared, falling back to native ~/.codex.
	if hasCodexHome && rawCodexHome != "" {
		resolved := canonicalTrustPath(rawCodexHome)
		if resolved != mainHome && resolved != wtHome {
			return resolved, true
		}
	}
	homeDir, ok := lastEnvValue(env, "HOME")
	if !ok || strings.TrimSpace(homeDir) == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil || strings.TrimSpace(homeDir) == "" {
			return "", false
		}
	}
	return filepath.Join(filepath.Clean(homeDir), ".codex"), true
}

func lastEnvValue(env []string, key string) (string, bool) {
	prefix := key + "="
	val := ""
	found := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			val = strings.TrimPrefix(entry, prefix)
			found = true
		}
	}
	return val, found
}

func canonicalTrustPath(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(realPath)
	}
	return filepath.Clean(abs)
}

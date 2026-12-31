package providertrust

import (
	"fmt"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

// GrokTrustedFolders is the part of Grok's trusted_folders.toml that records
// folder trust.
type GrokTrustedFolders struct {
	Folders map[string]any `toml:"folders"`
}

// GrokTrustPrerequisite describes a missing or untrusted folder-trust entry in
// the effective Grok home's trusted_folders.toml.
type GrokTrustPrerequisite struct {
	GrokHome, TrustPath, WorkspaceRoot                string
	Untrusted, ManagedMainHome, LocalConfigDirEnabled bool
}

// Message returns a concise explanation of the Grok trust prerequisite.
func (p *GrokTrustPrerequisite) Message() string {
	if p == nil {
		return ""
	}
	if p.Untrusted {
		return fmt.Sprintf(messages.WarningsGrokTrustUntrustedFmt, p.TrustPath, p.WorkspaceRoot)
	}
	return fmt.Sprintf(messages.WarningsGrokTrustRequiredFmt, p.TrustPath, p.WorkspaceRoot)
}

// Fix returns remediation instructions naming the exact action or config path.
func (p *GrokTrustPrerequisite) Fix() string {
	if p == nil {
		return ""
	}
	if p.ManagedMainHome {
		if p.Untrusted {
			return fmt.Sprintf(messages.WarningsGrokTrustManagedMainFixFmt, p.WorkspaceRoot, p.TrustPath)
		}
		return fmt.Sprintf(messages.WarningsGrokTrustManagedMainSyncFixFmt, p.WorkspaceRoot, p.TrustPath)
	}
	if p.LocalConfigDirEnabled {
		return fmt.Sprintf(messages.WarningsGrokTrustForeignHomeFixFmt, p.WorkspaceRoot)
	}
	return fmt.Sprintf(messages.WarningsGrokTrustRequiredFixFmt, p.WorkspaceRoot)
}

// Error formats the prerequisite as a single actionable error string.
func (p *GrokTrustPrerequisite) Error() string {
	if p == nil {
		return ""
	}
	return p.Message() + " " + p.Fix()
}

// Warning converts the prerequisite into a structured sync/doctor warning.
func (p *GrokTrustPrerequisite) Warning() warnings.Warning {
	return warnings.Warning{
		Code: warnings.CodeGrokTrustRequired, Subject: p.TrustPath,
		Message: p.Message(), Fix: p.Fix(), Source: warnings.SourceInternal, Severity: warnings.SeverityWarning,
	}
}

// CheckGrokTrust verifies that the effective GROK_HOME trusts workspaceRoot or
// any ancestor directory (matching Grok 1.0.25 folder-trust inheritance).
func CheckGrokTrust(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.GrokConfig) *GrokTrustPrerequisite {
	if configRoot == "" || workspaceRoot == "" {
		return nil
	}
	localEnabled := config.GrokLocalConfigDirEnabled(cfg)
	env = clients.BuildEnv(env, projectEnv, nil)
	current, set := clients.GetEnv(env, providerhome.GrokEnv)
	selection := providerhome.SelectGrok(configRoot, workspaceRoot, current, set, localEnabled)
	home := effectiveHome(selection, ".grok", env)
	if home == "" {
		return nil
	}
	managedMain := localEnabled && providerhome.SamePath(home, filepath.Join(configRoot, providerhome.GrokDirName))
	canonicalWS := providerhome.Canonical(workspaceRoot)
	trustPath := filepath.Join(home, "trusted_folders.toml")
	prereq := func(untrusted bool) *GrokTrustPrerequisite {
		return &GrokTrustPrerequisite{
			GrokHome: home, TrustPath: trustPath, WorkspaceRoot: canonicalWS,
			Untrusted: untrusted, ManagedMainHome: managedMain, LocalConfigDirEnabled: localEnabled,
		}
	}
	data, err := fsutil.ReadRegularFile(trustPath)
	if err != nil {
		return prereq(false)
	}
	var parsed GrokTrustedFolders
	if err := toml.Unmarshal(data, &parsed); err != nil {
		return prereq(false)
	}
	byPath := make(map[string]bool, len(parsed.Folders))
	for rawKey, rawVal := range parsed.Folders {
		if entry, ok := rawVal.(map[string]any); ok {
			if trusted, ok := entry["trusted"].(bool); ok {
				byPath[providerhome.Canonical(rawKey)] = trusted
			}
		}
	}
	// Empirically verified on Grok 1.0.25 (`grok inspect --json`): any trusted
	// ancestor grants trust even when a child folder has trusted = false.
	for dir := canonicalWS; ; {
		if byPath[dir] {
			return nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if trusted, ok := byPath[canonicalWS]; ok && !trusted {
		return prereq(true)
	}
	return prereq(false)
}

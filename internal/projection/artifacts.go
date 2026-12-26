package projection

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/chime"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/launchers"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/vscodesettings"
)

// Canonical repo-relative paths (slash-separated) for client-generated artifacts.
const (
	AntigravityMCPConfigPath         = ".agy/antigravity-cli/mcp_config.json"
	AntigravityMigratedMCPConfigPath = ".agy/config/mcp_config.json"
	AntigravitySettingsPath          = ".agy/antigravity-cli/settings.json"
	ClaudeSettingsPath               = ".claude/settings.json"
	ClaudeSkillsDir                  = ".claude/skills"
	CodexConfigPath                  = ".codex/config.toml"
	CodexRulesPath                   = ".codex/rules/default.rules"
	CopilotMCPConfigPath             = ".copilot/mcp-config.json"
	GrokConfigPath                   = ".grok/config.toml"
	GrokChimeHookPath                = ".grok/hooks/agent-layer-chime.json"
	MuseHooksPath                    = ".muse/hooks.json"
	MusePolicyReceiptPath            = ".muse/agent-layer-policy.json"
	MuseSettingsPath                 = ".muse-config/muse/settings.json"
	ProjectMCPPath                   = ".mcp.json"
	SharedSkillsDir                  = ".agents/skills"
	VSCodeMCPConfigPath              = ".vscode/mcp.json"
	VSCodeSettingsPath               = ".vscode/settings.json"
)

// Canonical provenance markers embedded in client-generated artifacts.
const (
	// GeneratedFileMarker is the header token embedded in Agent Layer-generated files.
	GeneratedFileMarker = "GENERATED FILE"
	// ProjectMCPGeneratedBy is the "_generatedBy" marker value in .mcp.json and policy receipts.
	ProjectMCPGeneratedBy = "agent-layer"
	// MuseManagedMCPKey is the settings.json key tracking legacy Agent Layer-managed Muse MCP servers.
	MuseManagedMCPKey = "agentLayerManagedMcpServers"
	// MuseApprovalHookCommandPrefix is the command prefix for Agent Layer's Muse MCP approval hook.
	MuseApprovalHookCommandPrefix = "al hook muse-mcp "
	// MuseApprovalHookMarker is the command suffix marker for Agent Layer's Muse MCP approval hook.
	MuseApprovalHookMarker = " # agent-layer-mcp-approvals"
)

// ClientArtifactFile describes one client-generated file and how to verify
// Agent Layer provenance on its contents.
type ClientArtifactFile struct {
	RelPath  string
	Evidence func(data []byte) (bool, error)
}

// ClientArtifactDir describes a client-generated directory tree.
type ClientArtifactDir struct {
	RelPath          string
	Suffix           string
	Exclusive        bool // Entire root is managed; no marker or target reads needed.
	PreservedEntries []string
}

// ClientArtifactGroup groups client-generated artifacts that share a config enablement gate.
type ClientArtifactGroup struct {
	ID      string
	Enabled func(cfg config.Config) bool
	Files   []ClientArtifactFile
	Dirs    []ClientArtifactDir
}

// ClaudeEnabled reports whether either Claude integration (CLI or VS Code) is enabled.
func ClaudeEnabled(agents config.AgentsConfig) bool {
	return config.IsAgentEnabled(agents.Claude.Enabled) || config.IsAgentEnabled(agents.ClaudeVSCode.Enabled)
}

// VSCodeSettingsEnabled reports whether either VS Code integration that writes
// .vscode/settings.json is enabled.
func VSCodeSettingsEnabled(agents config.AgentsConfig) bool {
	return config.IsAgentEnabled(agents.VSCode.Enabled) || config.IsAgentEnabled(agents.ClaudeVSCode.Enabled)
}

// ProjectMCPEnabled reports whether any client that consumes the shared root
// .mcp.json projection is enabled.
func ProjectMCPEnabled(agents config.AgentsConfig) bool {
	return ClaudeEnabled(agents) || config.IsAgentEnabled(agents.Muse.Enabled)
}

// HasGeneratedFileMarker reports whether data contains the Agent Layer generated-file marker.
func HasGeneratedFileMarker(data []byte) bool {
	return strings.Contains(string(data), GeneratedFileMarker)
}

// HasVSCodeManagedBlock reports whether data contains both VS Code managed-block delimiters.
func HasVSCodeManagedBlock(data []byte) bool {
	content := string(data)
	return strings.Contains(content, vscodesettings.ManagedBlockStart) && strings.Contains(content, vscodesettings.ManagedBlockEnd)
}

// HasProjectMCPSignature reports whether data looks like an Agent Layer-generated
// project MCP file (.mcp.json). Current output includes "_generatedBy":"agent-layer";
// legacy output included an "agent-layer" server entry with "mcp-prompts" args.
func HasProjectMCPSignature(data []byte) bool {
	content := string(data)
	if strings.Contains(content, `"_generatedBy"`) && strings.Contains(content, `"`+ProjectMCPGeneratedBy+`"`) {
		return true
	}
	return strings.Contains(content, `"`+BuiltInDispatchServerID+`"`) && strings.Contains(content, `"mcp-prompts"`)
}

// HasMuseApprovalHook reports whether data contains Agent Layer's Muse MCP approval hook.
func HasMuseApprovalHook(data []byte) bool {
	content := string(data)
	return strings.Contains(content, MuseApprovalHookCommandPrefix) && strings.Contains(content, MuseApprovalHookMarker)
}

// HasMuseManagedMCP reports whether data is a JSON object with a non-empty
// Agent Layer-managed Muse MCP server tracking list.
func HasMuseManagedMCP(data []byte) bool {
	var document map[string]json.RawMessage
	if json.Unmarshal(data, &document) != nil {
		return false
	}
	var names []string
	marker, present := document[MuseManagedMCPKey]
	return present && json.Unmarshal(marker, &names) == nil && len(names) > 0
}

// IsJSONObject reports whether trimmed data starts with '{'.
func IsJSONObject(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// ClientArtifactGroups returns the canonical client-generated artifact groups
// inspected for stale disabled-agent outputs and legacy projections.
func ClientArtifactGroups() []ClientArtifactGroup {
	launcherTemplates := launchers.VSCodeTemplateFiles("")
	launcherFiles := make([]ClientArtifactFile, 0, len(launcherTemplates))
	for _, item := range launcherTemplates {
		launcherFiles = append(launcherFiles, ClientArtifactFile{
			RelPath:  filepath.ToSlash(item.Path),
			Evidence: exactTemplateEvidence(item.TemplatePath),
		})
	}

	legacyDirs := make([]ClientArtifactDir, 0, len(config.LegacySkillProjections))
	for _, legacy := range config.LegacySkillProjections {
		legacyDirs = append(legacyDirs, ClientArtifactDir{
			RelPath:          path.Join(legacy.Dir...),
			Suffix:           legacy.Suffix,
			PreservedEntries: legacy.PreservedEntries,
		})
	}

	return []ClientArtifactGroup{
		{
			ID:      ClientAntigravity,
			Enabled: func(cfg config.Config) bool { return config.IsAgentEnabled(cfg.Agents.Antigravity.Enabled) },
			Files: []ClientArtifactFile{
				{RelPath: AntigravityMCPConfigPath, Evidence: boolEvidence(IsJSONObject)},
			},
		},
		// .claude/settings.json and .claude/skills are generated when either
		// agents.claude or agents.claude_vscode is enabled.
		{
			ID:      ClientClaude,
			Enabled: func(cfg config.Config) bool { return ClaudeEnabled(cfg.Agents) },
			Files: []ClientArtifactFile{
				{RelPath: ClaudeSettingsPath, Evidence: boolEvidence(IsJSONObject)},
			},
			Dirs: []ClientArtifactDir{
				{RelPath: ClaudeSkillsDir, Exclusive: true},
			},
		},
		{
			ID:      ClientCodex,
			Enabled: func(cfg config.Config) bool { return config.IsAgentEnabled(cfg.Agents.Codex.Enabled) },
			Files: []ClientArtifactFile{
				{RelPath: CodexRulesPath, Evidence: boolEvidence(HasGeneratedFileMarker)},
			},
		},
		// .vscode/settings.json is generated when either agents.vscode or agents.claude_vscode is enabled.
		{
			ID:      ClientVSCode,
			Enabled: func(cfg config.Config) bool { return VSCodeSettingsEnabled(cfg.Agents) },
			Files: []ClientArtifactFile{
				{RelPath: VSCodeSettingsPath, Evidence: boolEvidence(HasVSCodeManagedBlock)},
			},
		},
		// Launchers are only generated when agents.vscode is enabled.
		{
			ID:      ClientVSCode,
			Enabled: func(cfg config.Config) bool { return config.IsAgentEnabled(cfg.Agents.VSCode.Enabled) },
			Files:   launcherFiles,
		},
		{
			ID:      ClientGrok,
			Enabled: func(cfg config.Config) bool { return config.IsAgentEnabled(cfg.Agents.Grok.Enabled) },
			Files: []ClientArtifactFile{
				{RelPath: GrokConfigPath, Evidence: boolEvidence(HasGeneratedFileMarker)},
				{RelPath: GrokChimeHookPath, Evidence: boolEvidence(chime.IsGrokHookDocument)},
			},
		},
		{
			ID:      "project-mcp",
			Enabled: func(cfg config.Config) bool { return ProjectMCPEnabled(cfg.Agents) },
			Files: []ClientArtifactFile{
				{RelPath: ProjectMCPPath, Evidence: boolEvidence(HasProjectMCPSignature)},
			},
		},
		// Historical Muse output is still recognized so upgrades can clean it.
		{
			ID:      ClientMuse,
			Enabled: func(cfg config.Config) bool { return config.IsAgentEnabled(cfg.Agents.Muse.Enabled) },
			Files: []ClientArtifactFile{
				{RelPath: MuseSettingsPath, Evidence: boolEvidence(HasMuseManagedMCP)},
				{RelPath: MuseHooksPath, Evidence: boolEvidence(HasMuseApprovalHook)},
			},
		},
		{
			ID:      "shared-skills",
			Enabled: func(cfg config.Config) bool { return config.SharedAgentSkillsEnabled(cfg.Agents) },
			Dirs: []ClientArtifactDir{
				{RelPath: SharedSkillsDir, Exclusive: true},
			},
		},
		{
			ID:      "legacy-skills",
			Enabled: func(config.Config) bool { return false },
			Dirs:    legacyDirs,
		},
	}
}

func boolEvidence(match func([]byte) bool) func([]byte) (bool, error) {
	return func(data []byte) (bool, error) {
		return match(data), nil
	}
}

func exactTemplateEvidence(templatePath string) func([]byte) (bool, error) {
	return func(content []byte) (bool, error) {
		templateData, err := templates.Read(templatePath)
		if err != nil {
			return false, fmt.Errorf("read embedded template %s: %w", templatePath, err)
		}
		return bytes.Equal(content, templateData), nil
	}
}

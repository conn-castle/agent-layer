package projection

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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

// hasProjectMCPSignature reports whether data looks like an Agent Layer-generated
// project MCP file (.mcp.json). Current output includes "_generatedBy":"agent-layer";
// legacy output included an "agent-layer" server entry with "mcp-prompts" args.
func hasProjectMCPSignature(data []byte) bool {
	content := string(data)
	if strings.Contains(content, `"_generatedBy"`) && strings.Contains(content, `"`+ProjectMCPGeneratedBy+`"`) {
		return true
	}
	return strings.Contains(content, `"`+BuiltInDispatchServerID+`"`) && strings.Contains(content, `"mcp-prompts"`)
}

// hasMuseApprovalHook reports whether data contains Agent Layer's Muse MCP approval hook.
func hasMuseApprovalHook(data []byte) bool {
	content := string(data)
	return strings.Contains(content, MuseApprovalHookCommandPrefix) && strings.Contains(content, MuseApprovalHookMarker)
}

// hasMuseManagedMCP reports whether data is a JSON object with a non-empty
// Agent Layer-managed Muse MCP server tracking list.
func hasMuseManagedMCP(data []byte) bool {
	var document map[string]json.RawMessage
	if json.Unmarshal(data, &document) != nil {
		return false
	}
	var names []string
	marker, present := document[MuseManagedMCPKey]
	return present && json.Unmarshal(marker, &names) == nil && len(names) > 0
}

// isJSONObject reports whether trimmed data starts with '{'.
func isJSONObject(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// ClientArtifact identifies a generated file or an exclusively managed skill root.
// Only files require content evidence. Skill roots are checked without following links.
type ClientArtifact struct {
	Client   string
	RelPath  string
	Evidence func([]byte) (bool, error)
}

// InspectArtifact uses Lstat on each component of a workspace-relative output.
// Missing artifacts have nil info. A symlink or file in place of a parent also
// returns nil info and identifies the parent that blocked inspection. The leaf
// itself may be a link, which cleanup can unlink without following it.
func InspectArtifact(root, relPath string, lstat func(string) (os.FileInfo, error)) (info os.FileInfo, blockedParent string, err error) {
	if !filepath.IsLocal(relPath) {
		return nil, "", fmt.Errorf("invalid workspace artifact path %q", relPath)
	}
	current := root
	parts := strings.Split(filepath.ToSlash(filepath.Clean(relPath)), "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err = lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", nil
		}
		if err != nil {
			return nil, "", fmt.Errorf("inspect artifact %s: %w", current, err)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return nil, current, nil
		}
	}
	return info, "", nil
}

// DisabledClientArtifacts lists outputs to check for stale projections.
func DisabledClientArtifacts(agents config.AgentsConfig) []ClientArtifact {
	var artifacts []ClientArtifact
	file := func(client, path string, matches func([]byte) bool) {
		artifacts = append(artifacts, ClientArtifact{client, path, func(data []byte) (bool, error) {
			return matches(data), nil
		}})
	}
	if !config.IsAgentEnabled(agents.Antigravity.Enabled) {
		file(ClientAntigravity, AntigravityMCPConfigPath, isJSONObject)
	}
	if !ClaudeEnabled(agents) {
		file(ClientClaude, ClaudeSettingsPath, isJSONObject)
		artifacts = append(artifacts, ClientArtifact{Client: ClientClaude, RelPath: ClaudeSkillsDir})
	}
	if !config.IsAgentEnabled(agents.Codex.Enabled) {
		file(ClientCodex, CodexRulesPath, HasGeneratedFileMarker)
	}
	if !VSCodeSettingsEnabled(agents) {
		file(ClientVSCode, VSCodeSettingsPath, HasVSCodeManagedBlock)
	}
	if !config.IsAgentEnabled(agents.VSCode.Enabled) {
		for _, launcher := range launchers.VSCodeTemplateFiles("") {
			artifacts = append(artifacts, ClientArtifact{ClientVSCode, filepath.ToSlash(launcher.Path), func(data []byte) (bool, error) {
				want, err := templates.Read(launcher.TemplatePath)
				if err != nil {
					return false, err
				}
				return bytes.Equal(data, want), nil
			}})
		}
	}
	if !config.IsAgentEnabled(agents.Grok.Enabled) {
		file(ClientGrok, GrokConfigPath, HasGeneratedFileMarker)
		file(ClientGrok, GrokChimeHookPath, chime.IsGrokHookDocument)
	}
	if !ProjectMCPEnabled(agents) {
		file("project-mcp", ProjectMCPPath, hasProjectMCPSignature)
	}
	if !config.IsAgentEnabled(agents.Muse.Enabled) {
		file(ClientMuse, MuseSettingsPath, hasMuseManagedMCP)
		file(ClientMuse, MuseHooksPath, hasMuseApprovalHook)
	}
	if !config.SharedAgentSkillsEnabled(agents) {
		artifacts = append(artifacts, ClientArtifact{Client: "shared-skills", RelPath: SharedSkillsDir})
	}
	return artifacts
}

package install

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"slices"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/launchers"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/vscodesettings"
)

// disabledArtifact identifies a generated file or an exclusively managed skill root.
// Only files require content evidence. Skill roots are checked without following links.
type disabledArtifact struct {
	client   string
	relPath  string
	evidence func([]byte) (bool, error)
}

// disabledClientArtifacts lists outputs to check for stale projections.
func disabledClientArtifacts(agents config.AgentsConfig) []disabledArtifact {
	var artifacts []disabledArtifact
	file := func(client, path string, matches func([]byte) bool) {
		artifacts = append(artifacts, disabledArtifact{client, path, func(data []byte) (bool, error) {
			return matches(data), nil
		}})
	}
	if !config.IsAgentEnabled(agents.Antigravity.Enabled) {
		file(projection.ClientAntigravity, projection.AntigravityMCPConfigPath, isJSONObject)
	}
	if !projection.ClaudeEnabled(agents) {
		file(projection.ClientClaude, projection.ClaudeSettingsPath, isJSONObject)
		artifacts = append(artifacts, disabledArtifact{client: projection.ClientClaude, relPath: projection.ClaudeSkillsDir})
	}
	if !config.IsAgentEnabled(agents.Codex.Enabled) {
		file(projection.ClientCodex, projection.CodexRulesPath, projection.IsGeneratedCodexRules)
	}
	if !projection.VSCodeSettingsEnabled(agents) {
		file(projection.ClientVSCode, projection.VSCodeSettingsPath, vscodesettings.HasManagedBlock)
	}
	if !config.IsAgentEnabled(agents.VSCode.Enabled) {
		for _, launcher := range launchers.VSCodeTemplateFiles("") {
			artifacts = append(artifacts, disabledArtifact{projection.ClientVSCode, filepath.ToSlash(launcher.Path), func(data []byte) (bool, error) {
				want, err := templates.Read(launcher.TemplatePath)
				if err != nil {
					return false, err
				}
				return bytes.Equal(data, want), nil
			}})
		}
	}
	if !config.IsAgentEnabled(agents.Grok.Enabled) {
		file(projection.ClientGrok, projection.GrokConfigPath, projection.IsGeneratedGrokConfig)
		file(projection.ClientGrok, projection.GrokChimeHookPath, projection.IsGrokChimeHook)
	}
	if !projection.ProjectMCPEnabled(agents) {
		file("project-mcp", projection.ProjectMCPPath, func(data []byte) bool {
			return projection.IsGeneratedProjectMCP(data) || hasLegacyPromptServer(data)
		})
	}
	if !config.IsAgentEnabled(agents.Muse.Enabled) {
		file(projection.ClientMuse, projection.MuseSettingsPath, hasMuseManagedMCP)
		file(projection.ClientMuse, projection.MuseHooksPath, projection.HasMuseApprovalHook)
	}
	if !config.SharedAgentSkillsEnabled(agents) {
		artifacts = append(artifacts, disabledArtifact{client: "shared-skills", relPath: projection.SharedSkillsDir})
	}
	return artifacts
}

// hasLegacyPromptServer recognizes .mcp.json output from before v0.10.0, which
// had no provenance marker but always registered the retired prompt server.
// Readiness reports it for manual removal; without the marker, sync never
// deletes it.
func hasLegacyPromptServer(data []byte) bool {
	var document struct {
		Servers map[string]struct {
			Args []string `json:"args"`
		} `json:"mcpServers"`
	}
	return json.Unmarshal(data, &document) == nil &&
		slices.Contains(document.Servers[projection.BuiltInDispatchServerID].Args, "mcp-prompts")
}

func hasMuseManagedMCP(data []byte) bool {
	var document map[string]json.RawMessage
	if json.Unmarshal(data, &document) != nil {
		return false
	}
	var marker any
	raw, present := document[projection.MuseManagedMCPKey]
	return present && json.Unmarshal(raw, &marker) == nil && len(projection.MuseManagedMCPNames(marker)) > 0
}

// isJSONObject reports whether trimmed data starts with '{'.
func isJSONObject(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// Package wizard implements the interactive setup wizard for Agent Layer.
//
// # TOML Parsing Strategy
//
// This package uses the line-based tomlpatch.Editor in internal/tomlpatch
// instead of the go-toml library's tree manipulation for config updates. This is
// intentional for several reasons:
//
//  1. Comment preservation: go-toml's ToTomlString() loses inline comments and
//     rearranges leading comments. Users expect their config formatting to be preserved.
//
//  2. Deterministic output: The wizard rewrites config.toml in preferred section order
//     (Decision wizard-order-policy). Custom parsing lets us control exact output ordering.
//
//  3. Key positioning: When clearing optional keys (like model=""), we convert them
//     to commented lines rather than deleting them, preserving the template structure.
//
// The go-toml/v2 library is still used for syntax validation before processing.
package wizard

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

var preferredWizardSectionOrder = []string{
	approvalsSection,
	statuslineSection,
	antigravitySection,
	claudeSection,
	claudeVSCodeSection,
	codexSection,
	"agents.vscode",
	"agents.copilot_cli",
	"agents.grok",
	museSection,
	mcpSection,
	warningsSection,
}

// PatchConfig applies wizard choices to TOML config content.
// content is the current config; choices holds selections; returns updated content or error.
func PatchConfig(content string, choices *Choices) (string, error) {
	var parseCheck map[string]any
	if err := toml.Unmarshal([]byte(content), &parseCheck); err != nil {
		return "", fmt.Errorf(messages.WizardParseConfigFailedFmt, err)
	}

	templateBytes, err := templates.Read("config.toml")
	if err != nil {
		return "", fmt.Errorf(messages.WizardReadConfigTemplateFailedFmt, err)
	}
	template := tomlpatch.NewEditor(string(templateBytes))

	catalog, err := loadCatalogEditor()
	if err != nil {
		return "", err
	}

	current := tomlpatch.NewEditor(content)
	if choices.UserConfigChanged {
		// Edit by path so an inline or dotted user_config keeps its form and exclusions.
		current.SetPathValue([]string{"user_config", enabledKey}, choices.UserConfigEnabled)
	}
	if choices.EnabledMCPServersTouched && len(choices.DefaultMCPServers) == 0 {
		return "", fmt.Errorf(messages.WizardDefaultMCPServersRequired)
	}

	output, err := assembleCanonicalConfig(current, template, catalog, choices)
	if err != nil {
		return "", err
	}

	rendered := strings.Join(output, "\n")
	var renderCheck map[string]any
	if err := toml.Unmarshal([]byte(rendered), &renderCheck); err != nil {
		return "", fmt.Errorf(messages.WizardRenderConfigFailedFmt, err)
	}

	return rendered, nil
}

// sections holds an independent editor for each standard table the wizard can reorder.
type sections map[string]*tomlpatch.Editor

func (s sections) ensure(name string) *tomlpatch.Editor {
	if s[name] == nil {
		s[name] = tomlpatch.NewEditor("[" + name + "]")
	}
	return s[name]
}

// assembleCanonicalConfig edits detached sections so the source and templates stay intact.
func assembleCanonicalConfig(current, template, catalog *tomlpatch.Editor, choices *Choices) ([]string, error) {
	output := choosePreamble(current.Preamble(), template.Preamble())
	doc := make(sections)
	extraArrays := make(map[string][][]string)
	for _, group := range current.TableGroups() {
		name := tomlpatch.FormatDottedKeyPath(group[0].Path)
		if !group[0].IsArray {
			doc[name] = &tomlpatch.Editor{Lines: current.TableLines(group...)}
		} else if name != mcpServersSection {
			extraArrays[name] = append(extraArrays[name], current.TableLines(group...))
		}
	}
	if err := applyCodexAppsUpdate(doc, choices); err != nil {
		return nil, err
	}
	if err := applyCodexPluginsUpdate(doc, choices); err != nil {
		return nil, err
	}
	if err := applyCodexBrowserUpdate(doc, choices); err != nil {
		return nil, err
	}
	applyClaudeAgentSpecificUpdate(doc, choices)

	defaults := make(sections)
	var order []string
	for _, group := range template.TableGroups() {
		if !group[0].IsArray {
			name := tomlpatch.FormatDottedKeyPath(group[0].Path)
			defaults[name] = &tomlpatch.Editor{Lines: template.TableLines(group...)}
			order = append(order, name)
		}
	}
	names := slices.Sorted(maps.Keys(doc))
	appendExtras := func(codex bool) {
		for _, name := range names {
			if defaults[name] == nil && isCodexAgentSpecificSection(name) == codex {
				tomlpatch.AppendBlock(&output, doc[name].Lines)
			}
		}
	}
	for _, name := range orderedWizardSections(order) {
		block := doc[name]
		if name == warningsSection && choices.WarningsEnabledTouched && !choices.WarningsEnabled {
			if block != nil {
				tomlpatch.AppendBlock(&output, disabledWarningsLines(block))
			}
			continue
		}
		if block == nil {
			block = &tomlpatch.Editor{Lines: slices.Clone(defaults[name].Lines)}
		}
		applySectionUpdates(name, block, defaults[name], choices)
		tomlpatch.AppendBlock(&output, block.Lines)

		if name == codexSection {
			appendExtras(true)
		}
		if name == mcpSection {
			servers, err := buildMCPServerBlocks(current, catalog, choices)
			if err != nil {
				return nil, err
			}
			for _, server := range servers {
				tomlpatch.AppendBlock(&output, server.Lines)
			}
		}
	}
	appendExtras(false)
	for _, name := range slices.Sorted(maps.Keys(extraArrays)) {
		for _, lines := range extraArrays[name] {
			tomlpatch.AppendBlock(&output, lines)
		}
	}
	return tomlpatch.TrimTrailingEmptyLines(output), nil
}

// warningThresholdKeys are the [warnings] keys controlled by the wizard's warnings prompt.
var warningThresholdKeys = []string{
	"instruction_token_threshold",
	"mcp_server_threshold",
	"mcp_tools_total_threshold",
	"mcp_server_tools_threshold",
	"mcp_schema_tokens_total_threshold",
	"mcp_schema_tokens_server_threshold",
}

// disabledWarningsLines returns the current [warnings] lines with the thresholds removed, or nil when
// no other keys remain. Declining warnings must not drop unrelated settings such as noise_mode and
// version_update_on_sync, nor seed them from the template.
func disabledWarningsLines(warnings *tomlpatch.Editor) []string {
	table := warnings.Tables()[0]
	warnings.RemoveTableKeys(&table, warningThresholdKeys...)
	if !tomlpatch.HasAnyActiveKey(warnings.Lines) {
		return nil
	}
	return warnings.Lines
}

// choosePreamble returns the preamble lines to keep before the first table.
// current is the existing preamble; template is the default preamble; returns the preferred set.
func choosePreamble(current []string, template []string) []string {
	for _, line := range current {
		if strings.TrimSpace(line) != "" {
			return current
		}
	}
	return template
}

func orderedWizardSections(templateOrder []string) []string {
	seen := make(map[string]struct{}, len(templateOrder))
	ordered := make([]string, 0, len(templateOrder))

	for _, name := range preferredWizardSectionOrder {
		if slices.Contains(templateOrder, name) {
			ordered = append(ordered, name)
			seen[name] = struct{}{}
		}
	}
	for _, name := range templateOrder {
		if _, exists := seen[name]; exists {
			continue
		}
		ordered = append(ordered, name)
		seen[name] = struct{}{}
	}
	return ordered
}

// applyAgentModelUpdates writes the touched model and reasoning_effort keys for
// one agent section. reasoning_effort is anchored after model, or after enabled
// when the block has no model line.
func applyAgentModelUpdates(block, templateBlock *tomlpatch.Editor, choice AgentModelChoice) {
	if choice.ModelTouched {
		writeOrCommentKey(block, templateBlock, modelKey, choice.Model, choice.Model != "", enabledKey)
	}
	if choice.ReasoningTouched {
		writeOrCommentKey(block, templateBlock, "reasoning_effort", choice.Reasoning, choice.Reasoning != "", firstExistingKey(block, modelKey, enabledKey))
	}
}

// firstExistingKey returns the first of keys whose line exists in block, or the
// last key when none of the earlier ones exist.
func firstExistingKey(block *tomlpatch.Editor, keys ...string) string {
	for _, key := range keys[:len(keys)-1] {
		if _, ok := tomlpatch.FindKeyLine(block.Lines, key); ok {
			return key
		}
	}
	return keys[len(keys)-1]
}

// applySectionUpdates mutates the block in place based on wizard choices.
// name identifies the section; templateBlock provides canonical formatting for inserted keys.
func applySectionUpdates(name string, block *tomlpatch.Editor, templateBlock *tomlpatch.Editor, choices *Choices) {
	// Every agent section shares the enabled toggle. It is written first so
	// agent-specific keys anchored after enabled land in place.
	if choices.EnabledAgentsTouched && slices.Contains(supportedAgentKeys(), name+"."+enabledKey) {
		agentID := strings.TrimPrefix(name, "agents.")
		block.SetFirstTableKey(templateBlock, enabledKey, choices.EnabledAgents[agentID], "")
	}
	switch name {
	case approvalsSection:
		if choices.ApprovalModeTouched {
			block.SetFirstTableKey(templateBlock, "mode", choices.ApprovalMode, "")
		}
	case statuslineSection:
		if choices.StatuslineTouched {
			block.SetFirstTableKey(templateBlock, enabledKey, choices.Statusline, "")
		}
	case antigravitySection:
		if !choices.EnabledAgentsTouched || choices.EnabledAgents[AgentAntigravity] {
			applyAgentModelUpdates(block, templateBlock, choices.AgentModels[AgentAntigravity])
		}
	case claudeSection:
		applyAgentModelUpdates(block, templateBlock, choices.AgentModels[AgentClaude])
		if choices.ClaudeLocalConfigDirTouched {
			writeOrCommentKey(block, templateBlock, "local_config_dir", true, choices.ClaudeLocalConfigDir, modelKey)
		}
		if choices.ClaudeDisableQuestionToolTouched {
			writeOrCommentKey(block, templateBlock, "disable_question_tool", true, choices.ClaudeDisableQuestionTool, "local_config_dir")
		}
		if choices.ClaudeDisableSyncedPluginsTouched {
			writeOrCommentKey(block, templateBlock, "disable_synced_plugins", true, choices.ClaudeDisableSyncedPlugins, "disable_question_tool")
		}
	case codexSection:
		applyAgentModelUpdates(block, templateBlock, choices.AgentModels[AgentCodex])
		if choices.CodexLocalConfigDirTouched {
			writeOrCommentKey(block, templateBlock, "local_config_dir", true, choices.CodexLocalConfigDir, "reasoning_effort")
		}
	case "agents.copilot_cli":
		applyAgentModelUpdates(block, templateBlock, choices.AgentModels[AgentCopilotCLI])
	case "agents.grok":
		applyAgentModelUpdates(block, templateBlock, choices.AgentModels[AgentGrok])
		if choices.GrokLocalConfigDirTouched {
			anchor := firstExistingKey(block, "reasoning_effort", modelKey, enabledKey)
			writeOrCommentKey(block, templateBlock, "local_config_dir", true, choices.GrokLocalConfigDir, anchor)
		}
		if choices.GrokDisableMemoryTouched {
			anchor := firstExistingKey(block, "local_config_dir", "reasoning_effort", modelKey, enabledKey)
			writeOrCommentKey(block, templateBlock, "disable_memory", true, choices.GrokDisableMemory, anchor)
		}
	case museSection:
		applyAgentModelUpdates(block, templateBlock, choices.AgentModels[AgentMuse])
		if choices.MuseLocalConfigDirTouched {
			writeOrCommentKey(block, templateBlock, "local_config_dir", true, choices.MuseLocalConfigDir, "reasoning_effort")
		}
	case warningsSection:
		if choices.WarningsEnabledTouched && choices.WarningsEnabled {
			block.SetFirstTableKey(templateBlock, "instruction_token_threshold", choices.InstructionTokenThreshold, "")
			block.SetFirstTableKey(templateBlock, "mcp_server_threshold", choices.MCPServerThreshold, "instruction_token_threshold")
			block.SetFirstTableKey(templateBlock, "mcp_tools_total_threshold", choices.MCPToolsTotalThreshold, "mcp_server_threshold")
			block.SetFirstTableKey(templateBlock, "mcp_server_tools_threshold", choices.MCPServerToolsThreshold, "mcp_tools_total_threshold")
			block.SetFirstTableKey(templateBlock, "mcp_schema_tokens_total_threshold", choices.MCPSchemaTokensTotalThreshold, "mcp_server_tools_threshold")
			block.SetFirstTableKey(templateBlock, "mcp_schema_tokens_server_threshold", choices.MCPSchemaTokensServerThreshold, "mcp_schema_tokens_total_threshold")
		}
	}
}

type mcpBlock struct {
	id                string
	*tomlpatch.Editor // the server's array element and its nested tables
}

// stdioIncompatibleKeys are TOML keys that are not valid for stdio transport MCP servers.
var stdioIncompatibleKeys = []string{"headers", "url", "http_transport"}

// httpIncompatibleKeys are TOML keys that are not valid for http transport MCP servers.
var httpIncompatibleKeys = []string{"command", "args", envKey}

// buildMCPServerBlocks returns ordered MCP server blocks using catalog order for defaults.
// current supplies existing blocks; catalog provides default-shaped catalog blocks;
// choices controls enabled toggles and which missing defaults to insert.
//
// Disable-in-place: when choices.EnabledMCPServersTouched is true and choices.EnabledMCPServers[id]
// is false for a default-catalog id that already exists in config, the block is kept with
// enabled = false rather than deleted. A default that is absent from config is inserted from the
// catalog only when the user selected (enabled) it; an unselected missing default stays absent.
// User-defined non-catalog blocks follow the same never-delete rule (see the trailing loop).
func buildMCPServerBlocks(current, catalog *tomlpatch.Editor, choices *Choices) ([]mcpBlock, error) {
	currentBlocks, err := parseMCPBlocks(current)
	if err != nil {
		return nil, fmt.Errorf("parse configured MCP servers: %w", err)
	}
	catalogBlocks, err := parseMCPBlocks(catalog)
	if err != nil {
		return nil, fmt.Errorf("parse catalog MCP servers: %w", err)
	}

	currentByID := make(map[string]mcpBlock, len(currentBlocks))
	for _, block := range currentBlocks {
		if block.id != "" {
			currentByID[block.id] = block
		}
	}

	catalogByID := make(map[string]mcpBlock, len(catalogBlocks))
	for _, block := range catalogBlocks {
		if block.id != "" {
			catalogByID[block.id] = block
		}
	}

	defaultIDs := defaultServerIDs(choices, catalogBlocks)
	defaultSet := make(map[string]struct{}, len(defaultIDs))
	for _, id := range defaultIDs {
		defaultSet[id] = struct{}{}
	}

	var ordered []mcpBlock
	for _, id := range defaultIDs {
		block, ok := currentByID[id]
		if !ok {
			// Missing default: insert from the catalog only when the MCP step was
			// touched and the user selected (enabled) it. An unselected missing
			// default stays absent — the wizard never adds an entry the user did
			// not ask for — and an untouched step preserves existing state.
			if !choices.EnabledMCPServersTouched || !choices.EnabledMCPServers[id] {
				continue
			}
			tpl, exists := catalogByID[id]
			if !exists {
				return nil, fmt.Errorf(messages.WizardMissingDefaultMCPServerTemplateFmt, id)
			}
			block = tpl
		}
		// Keep the block and set enabled to the user's choice. Disabling sets
		// enabled = false rather than deleting the entry.
		if choices.EnabledMCPServersTouched {
			block.SetFirstTableKey(catalogByID[id].Editor, enabledKey, choices.EnabledMCPServers[id], "id")
		}
		sanitizeMCPServerBlock(block.Editor)
		ordered = append(ordered, block)
	}

	for _, block := range currentBlocks {
		if block.id != "" {
			if _, isDefault := defaultSet[block.id]; isDefault {
				continue
			}
		}
		// Honor the custom-server keep/disable decision. Unlike catalog defaults,
		// a custom server has no template to restore from, so disabling sets
		// enabled = false rather than pruning the block. Untouched configs pass
		// through unchanged, preserving the original enabled state. A block with no
		// recorded decision (absent from the map) is also left as-is rather than
		// forced to false, so we never impose a decision the user did not make.
		if choices.CustomMCPServersTouched && block.id != "" {
			if enabled, ok := choices.CustomMCPServersEnabled[block.id]; ok {
				block.SetFirstTableKey(nil, enabledKey, enabled, "id")
			}
		}
		sanitizeMCPServerBlock(block.Editor)
		ordered = append(ordered, block)
	}

	return ordered, nil
}

// sanitizeMCPServerBlock removes transport-incompatible fields from a server block,
// including section-style sub-tables such as [mcp.servers.headers].
// This allows the wizard to repair configs where, for example, a stdio server
// has leftover headers from a previous configuration.
func sanitizeMCPServerBlock(server *tomlpatch.Editor) {
	table := server.Tables()[0]
	var incompatibleKeys []string
	switch tomlpatch.ExtractBlockKeyValue(server.TableLines(table), "transport") {
	case "stdio":
		incompatibleKeys = stdioIncompatibleKeys
	case "http":
		incompatibleKeys = httpIncompatibleKeys
	default:
		return
	}
	server.RemoveTableKeys(&table, incompatibleKeys...)
	var removed []tomlpatch.LineRange
	for _, nested := range server.Tables()[1:] {
		if len(nested.Path) > len(table.Path) && slices.Contains(incompatibleKeys, nested.Path[len(table.Path)]) {
			// Comments at the end of a nested table may document the next header.
			removed = append(removed, server.TableContent(nested))
		}
	}
	server.RemoveRanges(removed)
}

// defaultServerIDs returns default MCP server IDs in template order.
// choices provides explicit defaults; templateBlocks are used as a fallback.
func defaultServerIDs(choices *Choices, templateBlocks []mcpBlock) []string {
	if len(choices.DefaultMCPServers) > 0 {
		ids := make([]string, 0, len(choices.DefaultMCPServers))
		for _, server := range choices.DefaultMCPServers {
			if server.ID == "" {
				continue
			}
			ids = append(ids, server.ID)
		}
		return ids
	}
	ids := make([]string, 0, len(templateBlocks))
	for _, block := range templateBlocks {
		if block.id != "" {
			ids = append(ids, block.id)
		}
	}
	return ids
}

// parseMCPBlocks copies each [[mcp.servers]] element, with its nested tables,
// into its own editor and decodes its ID.
func parseMCPBlocks(editor *tomlpatch.Editor) ([]mcpBlock, error) {
	var result []mcpBlock
	for _, group := range editor.TableGroups() {
		if !group[0].IsArray || tomlpatch.FormatDottedKeyPath(group[0].Path) != mcpServersSection {
			continue
		}
		// Decode the body without its array header, retaining the source for edits.
		var server struct {
			ID string `toml:"id"`
		}
		// Restore the final newline so a CRLF block cannot end in a bare CR.
		body := strings.Join(editor.TableLines(group[0])[1:], "\n") + "\n"
		if err := toml.Unmarshal([]byte(body), &server); err != nil {
			return nil, fmt.Errorf("mcp.servers[%d]: %w", len(result), err)
		}
		result = append(result, mcpBlock{id: server.ID, Editor: &tomlpatch.Editor{Lines: editor.TableLines(group...)}})
	}
	return result, nil
}

// codexFeaturesSection is the dotted TOML path for the Codex
// agent_specific.features table where Codex feature toggles live.
const codexFeaturesSection = "agents.codex.agent_specific.features"

const codexAgentSpecificSectionPrefix = "agents.codex.agent_specific"

// applyCodexAppsUpdate writes choices.CodexApps into the
// [agents.codex.agent_specific.features] section of doc when CodexAppsTouched.
// Creates the section when missing so the extra-section preservation flow in
// assembleCanonicalConfig renders it. Mutates doc in place.
// Codex's native defaults when a features key is absent: apps is off (Agent
// Layer also always writes it explicitly), plugins is on. These drive whether a
// requested state is already satisfied by an inline features table that omits
// the key.
const (
	codexFeatureDefaultApps    = false
	codexFeatureDefaultPlugins = true
)

func applyCodexAppsUpdate(doc sections, choices *Choices) error {
	if !choices.CodexAppsTouched {
		return nil
	}
	return applyCodexBooleanFeatureUpdate(doc, choices, config.CodexFeatureAppsKey, choices.CodexApps, codexFeatureDefaultApps)
}

// applyCodexPluginsUpdate writes choices.CodexPlugins into the
// [agents.codex.agent_specific.features] section of doc when CodexPluginsTouched.
func applyCodexPluginsUpdate(doc sections, choices *Choices) error {
	if !choices.CodexPluginsTouched {
		return nil
	}
	return applyCodexBooleanFeatureUpdate(doc, choices, config.PluginsKey, choices.CodexPlugins, codexFeatureDefaultPlugins)
}

func applyCodexBooleanFeatureUpdate(doc sections, choices *Choices, key string, enabled, defaultEnabled bool) error {
	if !codexRuntimeToggleVisible(choices) {
		return nil
	}
	if block, exists := doc[codexFeaturesSection]; exists {
		block.SetFirstTableKey(nil, key, enabled, "")
		return nil
	}
	if parentBlock, exists := doc[codexAgentSpecificSectionPrefix]; exists {
		dottedKey := "features." + key
		if tomlpatch.HasActiveKey(parentBlock.Lines, dottedKey) {
			parentBlock.SetFirstTableKey(nil, dottedKey, enabled, "")
			return nil
		}
		if tomlpatch.HasActiveKey(parentBlock.Lines, "features") {
			if current, exists := readCodexFeatureValue(codexAgentSpecificFromBlock(parentBlock), key); exists {
				if current != enabled {
					return fmt.Errorf(messages.WizardCodexInlineFeaturesUnsupported)
				}
				return nil
			}
			// The key is absent from the inline table, so Codex applies its native
			// default. A no-op is correct only when the desired state already matches
			// that default; otherwise the inline table would need editing, which the
			// line patcher cannot do, so surface the limitation.
			if enabled == defaultEnabled {
				return nil
			}
			return fmt.Errorf(messages.WizardCodexInlineFeaturesUnsupported)
		}
		if tomlpatch.HasAnyActiveKey(parentBlock.Lines, "features") {
			parentBlock.SetFirstTableKey(nil, dottedKey, enabled, "")
			return nil
		}
	}
	doc.ensure(codexFeaturesSection).SetFirstTableKey(nil, key, enabled, "")
	return nil
}

// codexBrowserFeatureKeys are the [features] keys the browser/computer-use
// disable toggle controls. All three are set to false together when disabling.
var codexBrowserFeatureKeys = config.CodexBrowserFeatureKeys()

// applyCodexBrowserUpdate writes the browser/computer-use feature keys into the
// [agents.codex.agent_specific.features] table, parallel to applyCodexAppsUpdate
// (both target the same table). Disabling sets each key false; leaving the
// toggle off comments any existing keys and adds none. Inline `features = {...}`
// surfaces a clear error when a change is required. Mutates doc in place.
func applyCodexBrowserUpdate(doc sections, choices *Choices) error {
	if !choices.CodexDisableBrowserTouched {
		return nil
	}
	if !codexRuntimeToggleVisible(choices) {
		return nil
	}
	if block, exists := doc[codexFeaturesSection]; exists {
		applyCodexBrowserKeys(block, "", choices.CodexDisableBrowser)
		return nil
	}
	if parentBlock, exists := doc[codexAgentSpecificSectionPrefix]; exists {
		if tomlpatch.HasActiveKey(parentBlock.Lines, "features") {
			// An inline `features = {...}` table cannot be edited line-by-line.
			// Surface the limitation whenever a change is required: when disabling
			// (we would need to set the keys) or when the inline table already pins
			// a browser key the toggle would otherwise clear. Matches the apps path.
			if choices.CodexDisableBrowser || inlineFeaturesHasAnyCodexBrowserKey(parentBlock) {
				return fmt.Errorf(messages.WizardCodexInlineFeaturesUnsupported)
			}
			return nil
		}
		if choices.CodexDisableBrowser || tomlpatch.HasAnyActiveKey(parentBlock.Lines, "features") {
			applyCodexBrowserKeys(parentBlock, "features.", choices.CodexDisableBrowser)
		}
		return nil
	}
	if !choices.CodexDisableBrowser {
		return nil
	}
	applyCodexBrowserKeys(doc.ensure(codexFeaturesSection), "", true)
	return nil
}

// inlineFeaturesHasAnyCodexBrowserKey reports whether an inline
// `features = {...}` table in block defines any browser/computer-use key. Used
// to surface WizardCodexInlineFeaturesUnsupported when the line-based patcher
// cannot edit those pins inside an inline table. Parallels the generic Codex
// feature reader used for apps/plugins.
func inlineFeaturesHasAnyCodexBrowserKey(block *tomlpatch.Editor) bool {
	features, ok := codexAgentSpecificFromBlock(block)["features"].(map[string]any)
	if !ok {
		return false
	}
	for _, key := range codexBrowserFeatureKeys {
		if _, exists := features[key]; exists {
			return true
		}
	}
	return false
}

// applyCodexBrowserKeys sets (when disabling) or comments (when not) each
// browser feature key in block. prefix is "" for a dedicated [features] table
// or "features." for dotted keys under [agents.codex.agent_specific].
func applyCodexBrowserKeys(block *tomlpatch.Editor, prefix string, disable bool) {
	for _, key := range codexBrowserFeatureKeys {
		writeOrCommentKey(block, nil, prefix+key, false, disable, "")
	}
}

// Claude agent_specific sections and the dotted keys the wizard's Claude disable
// toggles write. Keys go into the [agents.claude] block as dotted
// `agent_specific.*` keys (the template's form) unless the user expanded
// agent_specific into explicit sub-tables, in which case the leaf is written
// into the matching section to avoid a TOML duplicate-table error.
const (
	claudeSection                 = "agents.claude"
	claudeAgentSpecificSection    = "agents.claude.agent_specific"
	claudeAgentSpecificEnvSection = "agents.claude.agent_specific.env"
)

// claudeAgentSpecificKey describes one agent_specific value the wizard writes
// into the Claude config and the three forms it can take depending on how the
// user has laid out agent_specific.
type claudeAgentSpecificKey struct {
	expandedSection string // section holding the leaf when agent_specific is expanded
	leafKey         string // key name inside expandedSection
	parentDotted    string // dotted path under [agents.claude.agent_specific]
	claudeDotted    string // dotted path under [agents.claude]
	value           any    // value written when disabling
}

func claudeEnvKey(envKey string) claudeAgentSpecificKey {
	return claudeAgentSpecificKey{
		expandedSection: claudeAgentSpecificEnvSection,
		leafKey:         envKey,
		parentDotted:    "env." + envKey,
		claudeDotted:    "agent_specific.env." + envKey,
		value:           falseValue,
	}
}

// applyClaudeAgentSpecificUpdate writes the touched Claude disable toggles into
// doc. It mirrors applyCodexAppsUpdate but operates across the Claude
// agent_specific sections so an expanded layout is handled without producing a
// duplicate-table error. Mutates doc in place.
func applyClaudeAgentSpecificUpdate(doc sections, choices *Choices) {
	if !claudeDisableTogglesTouched(choices) {
		return
	}
	if choices.EnabledAgentsTouched &&
		!choices.EnabledAgents[AgentClaude] && !choices.EnabledAgents[AgentClaudeVSCode] {
		return
	}
	if choices.ClaudeDisableIDEReadingTouched {
		writeClaudeAgentSpecificKey(doc, claudeEnvKey(claudeIDEReadingEnvKey), choices.ClaudeDisableIDEReading)
	}
	if choices.ClaudeDisableConnectorsTouched {
		writeClaudeAgentSpecificKey(doc, claudeEnvKey(claudeConnectorsEnvKey), choices.ClaudeDisableConnectors)
	}
	if choices.ClaudeDisableMemoryTouched {
		writeClaudeAgentSpecificKey(doc, claudeAgentSpecificKey{
			expandedSection: claudeAgentSpecificSection,
			leafKey:         autoMemoryEnabledKey,
			parentDotted:    autoMemoryEnabledKey,
			claudeDotted:    "agent_specific.autoMemoryEnabled",
			value:           false,
		}, choices.ClaudeDisableMemory)
	}
	// The AskUserQuestion toggle is written as a typed agents.claude
	// disable_question_tool scalar in applySectionUpdates, not here — sync injects
	// the deny + PreToolUse hook so user agent_specific entries are never clobbered.
	// disable_synced_plugins is also a typed scalar: its keys belong in
	// .claude/settings.local.json, which agent_specific does not reach.
}

// claudeDisableTogglesTouched gates the agent_specific writes in
// applyClaudeAgentSpecificUpdate. The AskUserQuestion and synced plugin toggles
// are intentionally excluded — they write typed agents.claude scalars, not
// agent_specific keys.
func claudeDisableTogglesTouched(choices *Choices) bool {
	return choices.ClaudeDisableIDEReadingTouched ||
		choices.ClaudeDisableMemoryTouched ||
		choices.ClaudeDisableConnectorsTouched
}

// writeClaudeAgentSpecificKey writes key into the most specific existing target
// so the rendered config stays valid TOML: the expanded sub-table section if
// present, else the [agents.claude.agent_specific] parent section, else the
// [agents.claude] block as a fully-dotted key. Disabling writes the value;
// leaving the toggle off comments any existing line and inserts nothing.
func writeClaudeAgentSpecificKey(doc sections, key claudeAgentSpecificKey, disable bool) {
	if block, exists := doc[key.expandedSection]; exists {
		writeOrCommentKey(block, nil, key.leafKey, key.value, disable, enabledKey)
		return
	}
	if block, exists := doc[claudeAgentSpecificSection]; exists && key.expandedSection != claudeAgentSpecificSection {
		writeOrCommentKey(block, nil, key.parentDotted, key.value, disable, enabledKey)
		return
	}
	// The [agents.claude] section is present in every config derived from the
	// template; creating it is a defensive fallback for hand-edited configs.
	writeOrCommentKey(doc.ensure(claudeSection), nil, key.claudeDotted, key.value, disable, enabledKey)
}

// writeOrCommentKey sets key = value when write is true, otherwise comments
// any existing uncommented line for key (inserting nothing when absent). Either
// line is placed after afterKey; when afterKey is not found (for example in a
// sub-table) the key lands just after the section header.
func writeOrCommentKey(block, templateBlock *tomlpatch.Editor, key string, value any, write bool, afterKey string) {
	if !write {
		value = nil
	}
	block.SetFirstTableKey(templateBlock, key, value, afterKey)
}

// codexAgentSpecificFromBlock decodes the agents.codex.agent_specific table
// from an [agents.codex.agent_specific] block. Returns nil when it does not parse.
func codexAgentSpecificFromBlock(block *tomlpatch.Editor) map[string]any {
	var cfg struct {
		Agents struct {
			Codex struct {
				AgentSpecific map[string]any `toml:"agent_specific"`
			} `toml:"codex"`
		} `toml:"agents"`
	}
	if err := toml.Unmarshal([]byte(strings.Join(block.Lines, "\n")), &cfg); err != nil {
		return nil
	}
	return cfg.Agents.Codex.AgentSpecific
}

func isCodexAgentSpecificSection(name string) bool {
	return name == codexAgentSpecificSectionPrefix || strings.HasPrefix(name, codexAgentSpecificSectionPrefix+".")
}

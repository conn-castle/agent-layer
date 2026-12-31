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
	if err := applyCodexAppsUpdate(current, choices); err != nil {
		return "", err
	}
	if err := applyCodexPluginsUpdate(current, choices); err != nil {
		return "", err
	}
	if err := applyCodexBrowserUpdate(current, choices); err != nil {
		return "", err
	}
	applyClaudeAgentSpecificUpdate(current, choices)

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

// assembleCanonicalConfig renders updated config content in template order.
// current holds the existing config; template provides the canonical ordering and section formatting;
// catalog provides default-shaped [[mcp.servers]] blocks; choices supplies wizard selections.
// The editors are not modified.
// Returns the ordered lines or an error when required template blocks are missing.
func assembleCanonicalConfig(current, template, catalog *tomlpatch.Editor, choices *Choices) ([]string, error) {
	output := choosePreamble(current.Preamble(), template.Preamble())
	templateSections := sectionNames(template)
	appendExtras := func(keep func(name string, isArray bool) bool) {
		for _, lines := range sortedBlocks(current, keep) {
			tomlpatch.AppendBlock(&output, lines)
		}
	}

	for _, name := range orderedWizardSections(templateSections) {
		templateTable, _ := openTable(template, name)
		section, exists := openTable(current, name)
		if name == warningsSection && choices.WarningsEnabledTouched && !choices.WarningsEnabled {
			if exists {
				tomlpatch.AppendBlock(&output, disabledWarningsLines(section.lines()))
			}
			continue
		}
		if !exists {
			section = templateTable
		}
		updated := newTableEditor(section.lines(), templateTable.lines())
		applySectionUpdates(name, updated, choices)
		tomlpatch.AppendBlock(&output, updated.lines())

		if name == codexSection {
			appendExtras(func(name string, isArray bool) bool {
				return !isArray && !slices.Contains(templateSections, name) && isCodexAgentSpecificSection(name)
			})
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

	appendExtras(func(name string, isArray bool) bool {
		return !isArray && !slices.Contains(templateSections, name) && !isCodexAgentSpecificSection(name)
	})
	// Preserve non-mcp.servers array-of-table blocks.
	appendExtras(func(name string, isArray bool) bool { return isArray && name != mcpServersSection })

	return tomlpatch.TrimTrailingEmptyLines(output), nil
}

// tableEditor edits the keys of one config table, formatting them like the
// matching template table when there is one.
type tableEditor struct {
	*tomlpatch.Editor
	table    tomlpatch.Table
	template []string
}

// newTableEditor edits a detached table whose first line is its header.
func newTableEditor(lines, template []string) *tableEditor {
	editor := &tomlpatch.Editor{Lines: lines}
	return &tableEditor{Editor: editor, table: editor.Tables()[0], template: template}
}

// openTable edits the standard table with a dotted name in place.
func openTable(editor *tomlpatch.Editor, name string) (*tableEditor, bool) {
	path, _ := tomlpatch.ParseKeyPath(name)
	table, ok := editor.FindTable(path)
	return &tableEditor{Editor: editor, table: table}, ok
}

// ensureTable opens the named table, appending an empty one when absent.
func ensureTable(editor *tomlpatch.Editor, name string) *tableEditor {
	if _, exists := openTable(editor, name); !exists {
		editor.AppendBlock([]string{"[" + name + "]"})
	}
	table, _ := openTable(editor, name)
	return table
}

func (t *tableEditor) lines() []string {
	return t.TableLines(t.table)
}

// set writes key = value, inserting a missing key after afterKey, or directly
// under the header when afterKey is empty or absent.
func (t *tableEditor) set(key string, value any, afterKey string) {
	t.SetTableKey(&t.table, key, value, tomlpatch.KeyStyle{Template: t.template, After: afterKey})
}

// setOrComment sets key = value when write is true. Otherwise it leaves key as
// a commented line, inserting nothing when neither table nor template has it.
func (t *tableEditor) setOrComment(key string, value any, write bool, afterKey string) {
	if write {
		t.set(key, value, afterKey)
		return
	}
	t.CommentTableKey(&t.table, key, tomlpatch.KeyStyle{Template: t.template, After: afterKey})
}

// setOptional sets key, or comments it out when value is empty.
func (t *tableEditor) setOptional(key, value, afterKey string) {
	t.setOrComment(key, value, value != "", afterKey)
}

// firstExistingKey returns the first of keys with an active or commented line,
// or the last key when none of the earlier ones exist.
func (t *tableEditor) firstExistingKey(keys ...string) string {
	for _, key := range keys[:len(keys)-1] {
		if _, ok := tomlpatch.FindKeyLine(t.lines(), key); ok {
			return key
		}
	}
	return keys[len(keys)-1]
}

// blockName returns the canonical dotted name of a table, so equivalent header
// spellings match without merging literal dots with path separators.
func blockName(table tomlpatch.Table) string {
	return tomlpatch.FormatDottedKeyPath(table.Path)
}

// sectionNames returns the names of editor's standard tables in source order,
// excluding those nested under an array-of-tables element.
func sectionNames(editor *tomlpatch.Editor) []string {
	var names []string
	for _, group := range editor.TableGroups() {
		if !group[0].IsArray {
			names = append(names, blockName(group[0]))
		}
	}
	return names
}

// sortedBlocks returns the lines of the blocks keep selects, sorted by name.
// Blocks with the same name stay in source order.
func sortedBlocks(editor *tomlpatch.Editor, keep func(name string, isArray bool) bool) [][]string {
	groups := slices.DeleteFunc(editor.TableGroups(), func(group []tomlpatch.Table) bool {
		return !keep(blockName(group[0]), group[0].IsArray)
	})
	slices.SortStableFunc(groups, func(a, b []tomlpatch.Table) int {
		return strings.Compare(blockName(a[0]), blockName(b[0]))
	})
	blocks := make([][]string, len(groups))
	for i, group := range groups {
		blocks[i] = editor.TableLines(group...)
	}
	return blocks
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
func disabledWarningsLines(current []string) []string {
	warnings := newTableEditor(current, nil)
	for _, key := range warningThresholdKeys {
		warnings.RemoveTableKey(&warnings.table, key)
	}
	if !tomlpatch.HasAnyActiveKey(warnings.lines()) {
		return nil
	}
	return warnings.lines()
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
// when the table has no model line.
func applyAgentModelUpdates(section *tableEditor, choice AgentModelChoice) {
	if choice.ModelTouched {
		section.setOptional(modelKey, choice.Model, enabledKey)
	}
	if choice.ReasoningTouched {
		section.setOptional("reasoning_effort", choice.Reasoning, section.firstExistingKey(modelKey, enabledKey))
	}
}

// applySectionUpdates edits the named section in place based on wizard choices.
func applySectionUpdates(name string, section *tableEditor, choices *Choices) {
	// Every agent section shares the enabled toggle. It is written first so
	// agent-specific keys anchored after enabled land in place.
	if choices.EnabledAgentsTouched && slices.Contains(supportedAgentKeys(), name+"."+enabledKey) {
		agentID := strings.TrimPrefix(name, "agents.")
		section.set(enabledKey, choices.EnabledAgents[agentID], "")
	}
	switch name {
	case approvalsSection:
		if choices.ApprovalModeTouched {
			section.set("mode", choices.ApprovalMode, "")
		}
	case statuslineSection:
		if choices.StatuslineTouched {
			section.set(enabledKey, choices.Statusline, "")
		}
	case antigravitySection:
		if !choices.EnabledAgentsTouched || choices.EnabledAgents[AgentAntigravity] {
			applyAgentModelUpdates(section, choices.AgentModels[AgentAntigravity])
		}
	case claudeSection:
		applyAgentModelUpdates(section, choices.AgentModels[AgentClaude])
		if choices.ClaudeLocalConfigDirTouched {
			section.setOrComment("local_config_dir", true, choices.ClaudeLocalConfigDir, modelKey)
		}
		if choices.ClaudeDisableQuestionToolTouched {
			section.setOrComment("disable_question_tool", true, choices.ClaudeDisableQuestionTool, "local_config_dir")
		}
	case codexSection:
		applyAgentModelUpdates(section, choices.AgentModels[AgentCodex])
		if choices.CodexLocalConfigDirTouched {
			section.setOrComment("local_config_dir", true, choices.CodexLocalConfigDir, "reasoning_effort")
		}
	case "agents.copilot_cli":
		applyAgentModelUpdates(section, choices.AgentModels[AgentCopilotCLI])
	case "agents.grok":
		applyAgentModelUpdates(section, choices.AgentModels[AgentGrok])
		if choices.GrokLocalConfigDirTouched {
			anchor := section.firstExistingKey("reasoning_effort", modelKey, enabledKey)
			section.setOrComment("local_config_dir", true, choices.GrokLocalConfigDir, anchor)
		}
		if choices.GrokDisableMemoryTouched {
			anchor := section.firstExistingKey("local_config_dir", "reasoning_effort", modelKey, enabledKey)
			section.setOrComment("disable_memory", true, choices.GrokDisableMemory, anchor)
		}
	case museSection:
		applyAgentModelUpdates(section, choices.AgentModels[AgentMuse])
		if choices.MuseLocalConfigDirTouched {
			section.setOrComment("local_config_dir", true, choices.MuseLocalConfigDir, "reasoning_effort")
		}
	case warningsSection:
		if choices.WarningsEnabledTouched && choices.WarningsEnabled {
			section.set("instruction_token_threshold", choices.InstructionTokenThreshold, "")
			section.set("mcp_server_threshold", choices.MCPServerThreshold, "instruction_token_threshold")
			section.set("mcp_tools_total_threshold", choices.MCPToolsTotalThreshold, "mcp_server_threshold")
			section.set("mcp_server_tools_threshold", choices.MCPServerToolsThreshold, "mcp_tools_total_threshold")
			section.set("mcp_schema_tokens_total_threshold", choices.MCPSchemaTokensTotalThreshold, "mcp_server_tools_threshold")
			section.set("mcp_schema_tokens_server_threshold", choices.MCPSchemaTokensServerThreshold, "mcp_schema_tokens_total_threshold")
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
			var template []string
			if tpl, exists := catalogByID[id]; exists {
				template = tpl.TableLines(tpl.Tables()[0])
			}
			block.setEnabled(choices.EnabledMCPServers[id], template)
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
				block.setEnabled(enabled, nil)
			}
		}
		sanitizeMCPServerBlock(block.Editor)
		ordered = append(ordered, block)
	}

	return ordered, nil
}

func (b mcpBlock) setEnabled(enabled bool, template []string) {
	b.SetTableKey(&b.Tables()[0], enabledKey, enabled, tomlpatch.KeyStyle{Template: template, After: "id"})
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
	}
	for _, key := range incompatibleKeys {
		server.RemoveTableKey(&table, key)
	}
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
		if !group[0].IsArray || blockName(group[0]) != mcpServersSection {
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
// [agents.codex.agent_specific.features] section of editor when CodexAppsTouched.
// Creates the section when missing so the extra-section preservation flow in
// assembleCanonicalConfig renders it. Mutates editor in place.
// Codex's native defaults when a features key is absent: apps is off (Agent
// Layer also always writes it explicitly), plugins is on. These drive whether a
// requested state is already satisfied by an inline features table that omits
// the key.
const (
	codexFeatureDefaultApps    = false
	codexFeatureDefaultPlugins = true
)

func applyCodexAppsUpdate(editor *tomlpatch.Editor, choices *Choices) error {
	if !choices.CodexAppsTouched {
		return nil
	}
	return applyCodexBooleanFeatureUpdate(editor, choices, config.CodexFeatureAppsKey, choices.CodexApps, codexFeatureDefaultApps)
}

// applyCodexPluginsUpdate writes choices.CodexPlugins into the
// [agents.codex.agent_specific.features] section of editor when CodexPluginsTouched.
func applyCodexPluginsUpdate(editor *tomlpatch.Editor, choices *Choices) error {
	if !choices.CodexPluginsTouched {
		return nil
	}
	return applyCodexBooleanFeatureUpdate(editor, choices, config.PluginsKey, choices.CodexPlugins, codexFeatureDefaultPlugins)
}

func applyCodexBooleanFeatureUpdate(editor *tomlpatch.Editor, choices *Choices, key string, enabled, defaultEnabled bool) error {
	if !codexRuntimeToggleVisible(choices) {
		return nil
	}
	if features, exists := openTable(editor, codexFeaturesSection); exists {
		features.set(key, enabled, "")
		return nil
	}
	if parent, exists := openTable(editor, codexAgentSpecificSectionPrefix); exists {
		dottedKey := "features." + key
		if tomlpatch.HasActiveKey(parent.lines(), dottedKey) {
			parent.set(dottedKey, enabled, "")
			return nil
		}
		if tomlpatch.HasActiveKey(parent.lines(), "features") {
			if current, exists := readCodexFeatureValue(codexAgentSpecificFromTable(parent), key); exists {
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
		if tomlpatch.HasAnyActiveKey(parent.lines(), "features") {
			parent.set(dottedKey, enabled, "")
			return nil
		}
	}
	ensureTable(editor, codexFeaturesSection).set(key, enabled, "")
	return nil
}

// codexBrowserFeatureKeys are the [features] keys the browser/computer-use
// disable toggle controls. All three are set to false together when disabling.
var codexBrowserFeatureKeys = config.CodexBrowserFeatureKeys()

// applyCodexBrowserUpdate writes the browser/computer-use feature keys into the
// [agents.codex.agent_specific.features] table, parallel to applyCodexAppsUpdate
// (both target the same table). Disabling sets each key false; leaving the
// toggle off comments any existing keys and adds none. Inline `features = {...}`
// surfaces a clear error when a change is required. Mutates editor in place.
func applyCodexBrowserUpdate(editor *tomlpatch.Editor, choices *Choices) error {
	if !choices.CodexDisableBrowserTouched {
		return nil
	}
	if !codexRuntimeToggleVisible(choices) {
		return nil
	}
	if features, exists := openTable(editor, codexFeaturesSection); exists {
		applyCodexBrowserKeys(features, "", choices.CodexDisableBrowser)
		return nil
	}
	if parent, exists := openTable(editor, codexAgentSpecificSectionPrefix); exists {
		if tomlpatch.HasActiveKey(parent.lines(), "features") {
			// An inline `features = {...}` table cannot be edited line-by-line.
			// Surface the limitation whenever a change is required: when disabling
			// (we would need to set the keys) or when the inline table already pins
			// a browser key the toggle would otherwise clear. Matches the apps path.
			if choices.CodexDisableBrowser || inlineFeaturesHasAnyCodexBrowserKey(parent) {
				return fmt.Errorf(messages.WizardCodexInlineFeaturesUnsupported)
			}
			return nil
		}
		if choices.CodexDisableBrowser || tomlpatch.HasAnyActiveKey(parent.lines(), "features") {
			applyCodexBrowserKeys(parent, "features.", choices.CodexDisableBrowser)
		}
		return nil
	}
	if !choices.CodexDisableBrowser {
		return nil
	}
	applyCodexBrowserKeys(ensureTable(editor, codexFeaturesSection), "", true)
	return nil
}

// inlineFeaturesHasAnyCodexBrowserKey reports whether an inline
// `features = {...}` table in table defines any browser/computer-use key. Used
// to surface WizardCodexInlineFeaturesUnsupported when the line-based patcher
// cannot edit those pins inside an inline table. Parallels the generic Codex
// feature reader used for apps/plugins.
func inlineFeaturesHasAnyCodexBrowserKey(table *tableEditor) bool {
	features, ok := codexAgentSpecificFromTable(table)["features"].(map[string]any)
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
// browser feature key in table. prefix is "" for a dedicated [features] table
// or "features." for dotted keys under [agents.codex.agent_specific].
func applyCodexBrowserKeys(table *tableEditor, prefix string, disable bool) {
	for _, key := range codexBrowserFeatureKeys {
		table.setOrComment(prefix+key, false, disable, "")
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
	value           any    // written when disabling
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
// editor. It mirrors applyCodexAppsUpdate but operates across the Claude
// agent_specific sections so an expanded layout is handled without producing a
// duplicate-table error. Mutates editor in place.
func applyClaudeAgentSpecificUpdate(editor *tomlpatch.Editor, choices *Choices) {
	if !claudeDisableTogglesTouched(choices) {
		return
	}
	if choices.EnabledAgentsTouched &&
		!choices.EnabledAgents[AgentClaude] && !choices.EnabledAgents[AgentClaudeVSCode] {
		return
	}
	if choices.ClaudeDisableIDEReadingTouched {
		writeClaudeAgentSpecificKey(editor, claudeEnvKey(claudeIDEReadingEnvKey), choices.ClaudeDisableIDEReading)
	}
	if choices.ClaudeDisableConnectorsTouched {
		writeClaudeAgentSpecificKey(editor, claudeEnvKey(claudeConnectorsEnvKey), choices.ClaudeDisableConnectors)
	}
	if choices.ClaudeDisableMemoryTouched {
		writeClaudeAgentSpecificKey(editor, claudeAgentSpecificKey{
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
}

// claudeDisableTogglesTouched gates the agent_specific writes in
// applyClaudeAgentSpecificUpdate. The AskUserQuestion toggle is intentionally
// excluded — it writes a typed agents.claude scalar, not an agent_specific key.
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
func writeClaudeAgentSpecificKey(editor *tomlpatch.Editor, key claudeAgentSpecificKey, disable bool) {
	if table, exists := openTable(editor, key.expandedSection); exists {
		table.setOrComment(key.leafKey, key.value, disable, enabledKey)
		return
	}
	if table, exists := openTable(editor, claudeAgentSpecificSection); exists && key.expandedSection != claudeAgentSpecificSection {
		table.setOrComment(key.parentDotted, key.value, disable, enabledKey)
		return
	}
	// The [agents.claude] section is present in every config derived from the
	// template; creating it is a defensive fallback for hand-edited configs.
	ensureTable(editor, claudeSection).setOrComment(key.claudeDotted, key.value, disable, enabledKey)
}

// codexAgentSpecificFromTable decodes the agents.codex.agent_specific table.
// Returns nil when it does not parse.
func codexAgentSpecificFromTable(table *tableEditor) map[string]any {
	var cfg struct {
		Agents struct {
			Codex struct {
				AgentSpecific map[string]any `toml:"agent_specific"`
			} `toml:"codex"`
		} `toml:"agents"`
	}
	if err := toml.Unmarshal([]byte(strings.Join(table.lines(), "\n")), &cfg); err != nil {
		return nil
	}
	return cfg.Agents.Codex.AgentSpecific
}

func isCodexAgentSpecificSection(name string) bool {
	return name == codexAgentSpecificSectionPrefix || strings.HasPrefix(name, codexAgentSpecificSectionPrefix+".")
}

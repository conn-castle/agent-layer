package config

import (
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
)

// FieldType classifies the kind of value a config field accepts.
type FieldType string

const (
	// FieldBool accepts true or false.
	FieldBool FieldType = "bool"
	// FieldEnum accepts one of a fixed set of options.
	FieldEnum FieldType = "enum"
	// FieldPositiveInt accepts a positive integer.
	FieldPositiveInt FieldType = "positive_int"
)

// FieldOption describes a single selectable value for a field.
type FieldOption struct {
	Value       string
	Description string // empty for options without descriptions
}

// FieldDef describes a single config field's type, constraints, and valid options.
type FieldDef struct {
	Key         string
	Type        FieldType
	Required    bool
	Options     []FieldOption
	AllowCustom bool // when true, enum fields also accept freetext values
}

const (
	// AntigravityModelFieldKey is the canonical config path for agy's model
	// selector (native slug or display name). Sync projects it into Antigravity's
	// generated settings.json.
	AntigravityModelFieldKey = "agents.antigravity.model"
	// ClaudeModelFieldKey is the canonical config path for Claude Code model aliases.
	ClaudeModelFieldKey = "agents.claude.model"
	// ClaudeReasoningEffortFieldKey is the canonical config path for Claude Code effort.
	ClaudeReasoningEffortFieldKey = "agents.claude.reasoning_effort"
	// CodexModelFieldKey is the canonical config path for Codex model selection.
	CodexModelFieldKey = "agents.codex.model"
	// CodexReasoningEffortFieldKey is the canonical config path for Codex reasoning effort.
	CodexReasoningEffortFieldKey = "agents.codex.reasoning_effort"
	// CopilotCLIModelFieldKey is the canonical config path for Copilot CLI model selection.
	CopilotCLIModelFieldKey = "agents.copilot_cli.model"
	// GrokModelFieldKey is the canonical config path for Grok model selection.
	GrokModelFieldKey = "agents.grok.model"
	// GrokReasoningEffortFieldKey is the canonical config path for Grok reasoning effort.
	GrokReasoningEffortFieldKey = "agents.grok.reasoning_effort"
	// MuseModelFieldKey is the canonical config path for Muse model selection.
	MuseModelFieldKey = "agents.muse.model"
	// MuseReasoningEffortFieldKey is the canonical config path for Muse effort.
	MuseReasoningEffortFieldKey = "agents.muse.reasoning_effort"
	// DispatchSessionRetentionDaysFieldKey is the canonical config path for
	// inactive mapping and confirmed-evidence retention.
	DispatchSessionRetentionDaysFieldKey = "dispatch.session_retention_days"
	// DispatchReservationExpiryDaysFieldKey is the canonical config path for
	// how long an unstarted dispatch reservation remains startable.
	DispatchReservationExpiryDaysFieldKey = "dispatch.reservation_expiry_days"
)

var (
	authMethodOptions            = fieldOptions(AuthMethodSubscription, AuthMethodAPIKey)
	claudeReasoningEffortOptions = fieldOptions("low", "medium", "high", "xhigh", "max")
	codexReasoningEffortOptions  = fieldOptions("low", "medium", "high", "xhigh", "max", "ultra")
	grokReasoningEffortOptions   = fieldOptions("none", "minimal", "low", "medium", "high", "xhigh", "max")
	museReasoningEffortOptions   = fieldOptions("none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra")
)

// fields is the canonical ordered registry of all config fields with constrained values.
// Order matches the wizard UI flow (approval → agents → models).
var fields = []FieldDef{
	{
		Key:      approvalsModeKey,
		Type:     FieldEnum,
		Required: true,
		Options: []FieldOption{
			{Value: ApprovalModeAll, Description: messages.WizardApprovalAllDescription},
			{Value: ApprovalModeMCP, Description: messages.WizardApprovalMCPDescription},
			{Value: ApprovalModeCommands, Description: messages.WizardApprovalCommandsDescription},
			{Value: ApprovalModeNone, Description: messages.WizardApprovalNoneDescription},
			{Value: ApprovalModeYOLO, Description: messages.WizardApprovalYOLODescription},
		},
	},
	{Key: "dispatch.max_depth", Type: FieldPositiveInt},
	{Key: DispatchSessionRetentionDaysFieldKey, Type: FieldPositiveInt},
	{Key: DispatchReservationExpiryDaysFieldKey, Type: FieldPositiveInt},
	{Key: "notifications.chime", Type: FieldBool},
	{Key: "statusline.enabled", Type: FieldBool},
	{Key: "agents.antigravity.statusline", Type: FieldBool},
	{Key: "agents.grok.statusline", Type: FieldBool},
	{Key: "agents.antigravity.enabled", Type: FieldBool, Required: true},
	{Key: "agents.antigravity.auth_method", Type: FieldEnum, Options: authMethodOptions},
	{
		Key:         AntigravityModelFieldKey,
		Type:        FieldEnum,
		AllowCustom: true,
	},
	{Key: "agents.claude.enabled", Type: FieldBool, Required: true},
	{Key: "agents.claude.auth_method", Type: FieldEnum, Options: authMethodOptions},
	{
		Key:         ClaudeModelFieldKey,
		Type:        FieldEnum,
		AllowCustom: true,
	},
	{
		Key:         ClaudeReasoningEffortFieldKey,
		Type:        FieldEnum,
		AllowCustom: true,
		Options:     claudeReasoningEffortOptions,
	},
	// statusline overrides the project default. It remains in
	// the field catalog so upgrade migrations render clean true/false prompts.
	{Key: "agents.claude.statusline", Type: FieldBool},
	{Key: "agents.claude_vscode.enabled", Type: FieldBool, Required: true},
	{Key: "agents.codex.enabled", Type: FieldBool, Required: true},
	{Key: "agents.codex.auth_method", Type: FieldEnum, Options: authMethodOptions},
	{
		Key:         CodexModelFieldKey,
		Type:        FieldEnum,
		AllowCustom: true,
	},
	{
		Key:         CodexReasoningEffortFieldKey,
		Type:        FieldEnum,
		AllowCustom: true,
		Options:     codexReasoningEffortOptions,
	},
	{Key: "agents.codex.local_config_dir", Type: FieldBool},
	// statusline overrides the project default. It remains in
	// the field catalog so upgrade migrations render clean true/false prompts.
	{Key: "agents.codex.statusline", Type: FieldBool},
	{Key: "agents.vscode.enabled", Type: FieldBool, Required: true},
	{Key: "agents.copilot_cli.enabled", Type: FieldBool, Required: true},
	{
		Key:         CopilotCLIModelFieldKey,
		Type:        FieldEnum,
		AllowCustom: true,
	},
	{Key: "agents.grok.enabled", Type: FieldBool, Required: true},
	{Key: "agents.grok.auth_method", Type: FieldEnum, Options: authMethodOptions},
	{
		Key:         GrokModelFieldKey,
		Type:        FieldEnum,
		AllowCustom: true,
	},
	{
		Key:         GrokReasoningEffortFieldKey,
		Type:        FieldEnum,
		AllowCustom: true,
		Options:     grokReasoningEffortOptions,
	},
	{Key: "agents.grok.local_config_dir", Type: FieldBool},
	{Key: "agents.muse.enabled", Type: FieldBool},
	{Key: "agents.muse.auth_method", Type: FieldEnum, Options: authMethodOptions},
	{Key: "agents.muse.local_config_dir", Type: FieldBool},
	{Key: "agents.muse.statusline", Type: FieldBool},
	{Key: MuseModelFieldKey, Type: FieldEnum, AllowCustom: true},
	{Key: MuseReasoningEffortFieldKey, Type: FieldEnum, AllowCustom: true, Options: museReasoningEffortOptions},
	{Key: "user_config.enabled", Type: FieldBool},
}

func fieldOptions(values ...string) []FieldOption {
	options := make([]FieldOption, len(values))
	for i, value := range values {
		options[i] = FieldOption{Value: value}
	}
	return options
}

// fieldIndex provides O(1) lookup by key.
var fieldIndex = buildFieldIndex()

func buildFieldIndex() map[string]int {
	idx := make(map[string]int, len(fields))
	for i, f := range fields {
		idx[f.Key] = i
	}
	return idx
}

// LookupField returns the field definition for the given config key.
// Returns false when the key is not in the catalog.
func LookupField(key string) (FieldDef, bool) {
	i, ok := fieldIndex[key]
	if !ok {
		return FieldDef{}, false
	}
	return copyFieldDef(fields[i]), true
}

// RequiredAgentNames lists agents whose enabled flag is required, in catalog order.
func RequiredAgentNames() []string {
	var names []string
	for _, field := range fields {
		key, agent := strings.CutPrefix(field.Key, "agents.")
		name, enabled := strings.CutSuffix(key, ".enabled")
		if field.Required && agent && enabled {
			names = append(names, name)
		}
	}
	return names
}

// FieldOptionValues returns the option values for a field as a plain string slice.
// Returns nil when the key is not in the catalog or has no options.
func FieldOptionValues(key string) []string {
	f, ok := LookupField(key)
	if !ok || len(f.Options) == 0 {
		return nil
	}
	values := make([]string, len(f.Options))
	for i, opt := range f.Options {
		values[i] = opt.Value
	}
	return values
}

// copyFieldDef returns a deep copy of a FieldDef so callers cannot mutate the registry.
func copyFieldDef(f FieldDef) FieldDef {
	if len(f.Options) > 0 {
		opts := make([]FieldOption, len(f.Options))
		copy(opts, f.Options)
		f.Options = opts
	}
	return f
}

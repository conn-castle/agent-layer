package wizard

import (
	"maps"

	"github.com/conn-castle/agent-layer/internal/templates"
)

// AgentModelChoice is the wizard's model and reasoning-effort selection for one agent.
// Touched records that the user answered the matching prompt.
type AgentModelChoice struct {
	Model            string
	ModelTouched     bool
	Reasoning        string
	ReasoningTouched bool
}

// Choices pairs the fixed inputs for a wizard run with the answers Esc restores.
type Choices struct {
	wizardInputs
	wizardAnswers
	modelLookups map[string]*modelLookup
}

// wizardInputs is loaded once before prompting and stays fixed across steps.
type wizardInputs struct {
	CLISkillsCatalog  []templates.CLISkillCatalogEntry
	DefaultMCPServers []DefaultMCPServer
	CustomMCPServers  []string // non-catalog IDs in config order
}

type wizardAnswers struct {
	// Approvals
	ApprovalMode        string
	ApprovalModeTouched bool

	// Agents
	EnabledAgents        map[string]bool
	EnabledAgentsTouched bool

	// Models
	AgentModels map[string]AgentModelChoice // keyed by agent ID

	ClaudeLocalConfigDir        bool
	ClaudeLocalConfigDirTouched bool

	// Claude "disable" toggles (disable-intent: true = disable the feature).
	// Unless noted, each lands in .claude/settings.json via agent_specific
	// passthrough. A key is written only when the toggle is on; leaving it off
	// keeps the client's native default. Gated on Claude || ClaudeVSCode (both
	// read the project's .claude settings).
	ClaudeDisableIDEReading        bool // CLAUDE_CODE_AUTO_CONNECT_IDE = "false"
	ClaudeDisableIDEReadingTouched bool

	ClaudeDisableMemory        bool // autoMemoryEnabled = false
	ClaudeDisableMemoryTouched bool

	ClaudeDisableConnectors        bool // ENABLE_CLAUDEAI_MCP_SERVERS = "false"
	ClaudeDisableConnectorsTouched bool

	ClaudeDisableQuestionTool        bool // disable_question_tool flag; sync injects deny + PreToolUse hook
	ClaudeDisableQuestionToolTouched bool

	ClaudeDisableSyncedPlugins        bool // disable_synced_plugins flag; sync writes .claude/settings.local.json
	ClaudeDisableSyncedPluginsTouched bool

	UserConfigEnabled bool
	UserConfigChanged bool

	Statusline        bool
	StatuslineTouched bool

	CodexLocalConfigDir        bool
	CodexLocalConfigDirTouched bool

	MuseLocalConfigDir        bool
	MuseLocalConfigDirTouched bool

	CodexApps        bool
	CodexAppsTouched bool

	CodexPlugins        bool
	CodexPluginsTouched bool

	// CodexDisableBrowser disables Codex browser/computer-use features
	// (browser_use/in_app_browser/computer_use = false). Disable-intent like the
	// Claude toggles above; gated on Codex CLI or Codex VS Code enabled.
	CodexDisableBrowser        bool
	CodexDisableBrowserTouched bool

	GrokLocalConfigDir        bool
	GrokLocalConfigDirTouched bool

	// GrokDisableMemory is disable-intent: true writes disable_memory = true.
	GrokDisableMemory        bool
	GrokDisableMemoryTouched bool

	EnabledCLISkills map[string]bool

	// MCP
	EnabledMCPServers        map[string]bool
	EnabledMCPServersTouched bool
	DisabledMCPServers       map[string]bool

	// A false selection disables a custom server without deleting its definition.
	CustomMCPServersEnabled map[string]bool
	CustomMCPServersTouched bool

	Secrets     map[string]string // Pending .env updates
	keptSecrets map[string]bool   // Keys the user declined to overwrite

	// Warnings
	WarningsEnabled                bool
	WarningsEnabledTouched         bool
	InstructionTokenThreshold      int
	MCPServerThreshold             int
	MCPToolsTotalThreshold         int
	MCPServerToolsThreshold        int
	MCPSchemaTokensTotalThreshold  int
	MCPSchemaTokensServerThreshold int
}

// NewChoices returns a Choices struct initialized with defaults.
func NewChoices() *Choices {
	return &Choices{wizardAnswers: wizardAnswers{
		AgentModels:             make(map[string]AgentModelChoice),
		EnabledAgents:           make(map[string]bool),
		EnabledCLISkills:        make(map[string]bool),
		EnabledMCPServers:       make(map[string]bool),
		DisabledMCPServers:      make(map[string]bool),
		CustomMCPServersEnabled: make(map[string]bool),
		Secrets:                 make(map[string]string),
		keptSecrets:             make(map[string]bool),
	}}
}

// snapshotAnswers copies answer maps so a partially completed step can be undone.
func (a wizardAnswers) snapshotAnswers() wizardAnswers {
	a.AgentModels = maps.Clone(a.AgentModels)
	a.EnabledAgents = maps.Clone(a.EnabledAgents)
	a.EnabledCLISkills = maps.Clone(a.EnabledCLISkills)
	a.EnabledMCPServers = maps.Clone(a.EnabledMCPServers)
	a.DisabledMCPServers = maps.Clone(a.DisabledMCPServers)
	a.Secrets = maps.Clone(a.Secrets)
	a.keptSecrets = maps.Clone(a.keptSecrets)
	a.CustomMCPServersEnabled = maps.Clone(a.CustomMCPServersEnabled)
	return a
}

func (a *wizardAnswers) needsSecret(key string) bool {
	return key != "" && a.Secrets[key] == "" && !a.keptSecrets[key]
}

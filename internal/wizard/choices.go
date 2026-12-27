package wizard

import (
	"slices"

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

// Choices tracks user selections in the wizard.
type Choices struct {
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
	// Each lands in .claude/settings.json via agent_specific passthrough. A key
	// is written only when the toggle is on; leaving it off keeps the client's
	// native default. Gated on Claude || ClaudeVSCode (both write settings.json).
	ClaudeDisableIDEReading        bool // CLAUDE_CODE_AUTO_CONNECT_IDE = "false"
	ClaudeDisableIDEReadingTouched bool

	ClaudeDisableMemory        bool // autoMemoryEnabled = false
	ClaudeDisableMemoryTouched bool

	ClaudeDisableConnectors        bool // ENABLE_CLAUDEAI_MCP_SERVERS = "false"
	ClaudeDisableConnectorsTouched bool

	ClaudeDisableQuestionTool        bool // disable_question_tool flag; sync injects deny + PreToolUse hook
	ClaudeDisableQuestionToolTouched bool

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
	CLISkillsCatalog []templates.CLISkillCatalogEntry
	CLISkillStatus   string
	// MCP
	EnabledMCPServers        map[string]bool
	EnabledMCPServersTouched bool
	DisabledMCPServers       map[string]bool
	DefaultMCPServers        []DefaultMCPServer

	// Custom (non-catalog) MCP servers found in config.toml.
	// CustomMCPServers holds their ids in config order; the wizard surfaces them
	// for keep/disable separately from catalog defaults. CustomMCPServersEnabled
	// records the per-id decision: true keeps the server enabled, false sets
	// enabled = false while preserving the entry (a custom server has no catalog
	// template to restore from, so it is never deleted). CustomMCPServersTouched
	// is true once the user has answered the custom-server step.
	CustomMCPServers        []string
	CustomMCPServersEnabled map[string]bool
	CustomMCPServersTouched bool

	// Secrets holds the .env values to write. KeptSecrets records the keys whose
	// existing .env value the user declined to overwrite; they are answered but
	// never written.
	Secrets     map[string]string
	KeptSecrets map[string]bool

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
	return &Choices{
		AgentModels:             make(map[string]AgentModelChoice),
		EnabledAgents:           make(map[string]bool),
		EnabledCLISkills:        make(map[string]bool),
		EnabledMCPServers:       make(map[string]bool),
		DisabledMCPServers:      make(map[string]bool),
		CustomMCPServersEnabled: make(map[string]bool),
		Secrets:                 make(map[string]string),
		KeptSecrets:             make(map[string]bool),
	}
}

// Clone returns a deep copy of the choices state for step-level rollback.
func (c *Choices) Clone() *Choices {
	if c == nil {
		return nil
	}
	clone := *c
	clone.AgentModels = cloneMap(c.AgentModels)
	clone.EnabledAgents = cloneMap(c.EnabledAgents)
	clone.EnabledCLISkills = cloneMap(c.EnabledCLISkills)
	clone.EnabledMCPServers = cloneMap(c.EnabledMCPServers)
	clone.DisabledMCPServers = cloneMap(c.DisabledMCPServers)
	clone.Secrets = cloneMap(c.Secrets)
	clone.KeptSecrets = cloneMap(c.KeptSecrets)
	clone.DefaultMCPServers = cloneDefaultMCPServers(c.DefaultMCPServers)
	clone.CustomMCPServers = cloneStringSlice(c.CustomMCPServers)
	clone.CustomMCPServersEnabled = cloneMap(c.CustomMCPServersEnabled)
	clone.CLISkillsCatalog = slices.Clone(c.CLISkillsCatalog)
	return &clone
}

// secretAnswered reports whether the user already supplied or kept key's value.
func (c *Choices) secretAnswered(key string) bool {
	return c.Secrets[key] != "" || c.KeptSecrets[key]
}

func cloneMap[K comparable, V any](in map[K]V) map[K]V {
	out := make(map[K]V, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneDefaultMCPServers(in []DefaultMCPServer) []DefaultMCPServer {
	if len(in) == 0 {
		return nil
	}
	out := make([]DefaultMCPServer, len(in))
	for i := range in {
		out[i] = DefaultMCPServer{
			ID:          in[i].ID,
			RequiredEnv: cloneStringSlice(in[i].RequiredEnv),
		}
	}
	return out
}

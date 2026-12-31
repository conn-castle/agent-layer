package config

import (
	"maps"
	"math"
	"path/filepath"
	"time"

	"github.com/conn-castle/agent-layer/internal/skilltree"
)

// Approval mode constants.
const (
	ApprovalModeAll      = "all"
	ApprovalModeCommands = "commands"
	ApprovalModeMCP      = "mcp"
	ApprovalModeNone     = "none"
	ApprovalModeYOLO     = "yolo"
)

// DefaultDispatchMaxDepth is the maximum dispatch recursion depth when unset.
const DefaultDispatchMaxDepth = 3

// DefaultDispatchSessionRetentionDays is how long inactive mappings and
// confirmed terminal evidence are kept when dispatch.session_retention_days is
// omitted.
const DefaultDispatchSessionRetentionDays = 30

// DefaultDispatchReservationExpiryDays is how long an unstarted dispatch
// reservation remains startable when dispatch.reservation_expiry_days is
// omitted.
const DefaultDispatchReservationExpiryDays = 7

const (
	// DefaultDispatchMCPWaitTimeoutMinutes is how long a healthy `dispatch_wait`
	// MCP call blocks before reporting the conversation as still running.
	DefaultDispatchMCPWaitTimeoutMinutes = 30
	// DefaultDispatchMCPToolTimeoutMinutes is the hard server-side bound applied
	// to every Agent Dispatch MCP handler. It exists purely as recovery headroom
	// above the bounded wait, so a wedged handler cannot linger indefinitely.
	DefaultDispatchMCPToolTimeoutMinutes = 40
)

// Scope identifies whether an instruction or skill came from Project Config
// or machine-level User Config.
type Scope string

const (
	// ScopeProject identifies items sourced from a repository's .agent-layer/.
	ScopeProject Scope = "project"
	// ScopeUser identifies items sourced from machine-level User Config.
	ScopeUser Scope = "user"
)

// Config is the root configuration loaded from .agent-layer/config.toml.
type Config struct {
	Approvals     ApprovalsConfig     `toml:"approvals"`
	Agents        AgentsConfig        `toml:"agents"`
	Dispatch      DispatchLimits      `toml:"dispatch"`
	MCP           MCPConfig           `toml:"mcp"`
	Statusline    StatuslineConfig    `toml:"statusline"`
	Notifications NotificationsConfig `toml:"notifications"`
	Instructions  InstructionsConfig  `toml:"instructions"`
	Skills        SkillsConfig        `toml:"skills"`
	UserConfig    UserConfigSettings  `toml:"user_config"`
	Warnings      WarningsConfig      `toml:"warnings"`
}

// UserConfigSettings configures per-project opt-out and item exclusions for
// machine-level User Config under [user_config].
type UserConfigSettings struct {
	Enabled             *bool    `toml:"enabled"`
	ExcludeInstructions []string `toml:"exclude_instructions"`
	ExcludeSkills       []string `toml:"exclude_skills"`
}

// UserConfigEnabled reports whether machine-level User Config is enabled for a
// project. Absence defaults to true.
func UserConfigEnabled(c Config) bool {
	return c.UserConfig.Enabled == nil || *c.UserConfig.Enabled
}

// StatuslineConfig sets the project default for supported providers.
type StatuslineConfig struct {
	Enabled *bool `toml:"enabled"`
}

// ApprovalsConfig controls auto-approval behavior per client.
type ApprovalsConfig struct {
	Mode string `toml:"mode"`
}

// AgentsConfig holds per-client enablement and model selection.
type AgentsConfig struct {
	Antigravity  AntigravityConfig `toml:"antigravity"`
	Claude       ClaudeConfig      `toml:"claude"`
	ClaudeVSCode EnableOnlyConfig  `toml:"claude_vscode"`
	Codex        CodexConfig       `toml:"codex"`
	VSCode       EnableOnlyConfig  `toml:"vscode"`
	CopilotCLI   AgentConfig       `toml:"copilot_cli"`
	Grok         GrokConfig        `toml:"grok"`
	Muse         MuseConfig        `toml:"muse"`
}

// DispatchLimits controls Agent Dispatch recursion, retention, and MCP timeout limits.
type DispatchLimits struct {
	MaxDepth *int `toml:"max_depth"`
	// SessionRetentionDays bounds inactive conversation mappings and confirmed
	// terminal run evidence. Nil selects DefaultDispatchSessionRetentionDays.
	// Unconfirmed execution evidence is never expired.
	SessionRetentionDays *int `toml:"session_retention_days"`
	// ReservationExpiryDays bounds how long an unstarted reservation remains
	// startable. Nil selects DefaultDispatchReservationExpiryDays.
	ReservationExpiryDays *int `toml:"reservation_expiry_days"`
	// MCPWaitTimeoutMinutes bounds one `dispatch_wait` MCP call. Nil selects
	// DefaultDispatchMCPWaitTimeoutMinutes.
	MCPWaitTimeoutMinutes *int `toml:"mcp_wait_timeout_minutes"`
	// MCPToolTimeoutMinutes bounds every Agent Dispatch MCP handler and is
	// projected into clients that support a per-server tool timeout. Nil selects
	// DefaultDispatchMCPToolTimeoutMinutes.
	MCPToolTimeoutMinutes *int `toml:"mcp_tool_timeout_minutes"`
}

// NotificationsConfig controls user-visible local notification behavior.
type NotificationsConfig struct {
	Chime *bool `toml:"chime"`
}

// AgentConfig is for agents that support enablement and model selection.
// ReasoningEffort is present so the TOML decoder accepts the key without
// raising an unknown-key error; the validator then provides a specific
// error message for agents that do not support reasoning effort.
type AgentConfig struct {
	Enabled         *bool  `toml:"enabled"`
	Model           string `toml:"model"`
	ReasoningEffort string `toml:"reasoning_effort"`
}

// ClaudeConfig extends AgentConfig with Claude-specific settings.
type ClaudeConfig struct {
	Enabled         *bool  `toml:"enabled"`
	Model           string `toml:"model"`
	ReasoningEffort string `toml:"reasoning_effort"`
	LocalConfigDir  *bool  `toml:"local_config_dir"`
	// DisableQuestionTool, when true, blocks Claude Code's AskUserQuestion tool.
	// Sync injects permissions.deny + a PreToolUse hook into .claude/settings.json
	// (merged with any user agent_specific entries). nil/false leave it allowed.
	DisableQuestionTool *bool `toml:"disable_question_tool"`
	// DisableSyncedPlugins, when true, stops Claude Code loading plugins and
	// skills synced from the user's claude.ai account. Sync writes the native keys
	// to .claude/settings.local.json because Claude Code ignores them in
	// .claude/settings.json. nil/false keep Claude Code's default.
	DisableSyncedPlugins *bool `toml:"disable_synced_plugins"`
	// Statusline controls whether Agent Layer projects the editable
	// .agent-layer/claude-statusline.sh source into .claude/claude-statusline.sh
	// and wires statusLine into .claude/settings.json on sync. Nil inherits
	// the project default.
	Statusline    *bool               `toml:"statusline"`
	AuthMethod    *string             `toml:"auth_method"`
	AgentSpecific ProviderPassthrough `toml:"agent_specific"`
}

// EnableOnlyConfig is for agents that support enablement but not model selection.
type EnableOnlyConfig struct {
	Enabled *bool `toml:"enabled"`
}

// AntigravityConfig is for the Antigravity (`agy`) client. Model selection is a
// first-class Agent Layer setting and sync projects it into
// .agy/antigravity-cli/settings.json.
type AntigravityConfig struct {
	Enabled       *bool               `toml:"enabled"`
	AuthMethod    *string             `toml:"auth_method"`
	Model         string              `toml:"model"`
	Statusline    *bool               `toml:"statusline"`
	AgentSpecific ProviderPassthrough `toml:"agent_specific"`
}

// CodexConfig extends AgentConfig with Codex-specific settings.
type CodexConfig struct {
	Enabled         *bool  `toml:"enabled"`
	Model           string `toml:"model"`
	ReasoningEffort string `toml:"reasoning_effort"`
	LocalConfigDir  *bool  `toml:"local_config_dir"`
	// Statusline controls whether Agent Layer reads the editable
	// .agent-layer/codex-statusline.toml source and injects its native
	// tui.status_line list into .codex/config.toml on sync. Nil inherits
	// the project default.
	Statusline    *bool               `toml:"statusline"`
	AuthMethod    *string             `toml:"auth_method"`
	AgentSpecific ProviderPassthrough `toml:"agent_specific"`
}

// GrokConfig extends AgentConfig with Grok-specific settings.
type GrokConfig struct {
	Enabled         *bool  `toml:"enabled"`
	Model           string `toml:"model"`
	ReasoningEffort string `toml:"reasoning_effort"`
	// LocalConfigDir, when true, sets GROK_HOME=<repo>/.grok-config for per-repo
	// auth, sessions, folder-trust seeding, and statusline config. When nil or
	// false, Agent Layer leaves GROK_HOME unset (using ~/.grok) and clears only
	// stale repo-local values.
	LocalConfigDir *bool `toml:"local_config_dir"`
	// DisableMemory, when true, force-disables Grok's experimental memory via
	// --no-memory and GROK_MEMORY=0. nil/false leave Grok's own default (off).
	DisableMemory *bool               `toml:"disable_memory"`
	Statusline    *bool               `toml:"statusline"`
	AuthMethod    *string             `toml:"auth_method"`
	AgentSpecific ProviderPassthrough `toml:"agent_specific"`
}

// MuseConfig holds interactive HUD, launch, and dispatch settings for Muse Code.
type MuseConfig struct {
	Enabled         *bool   `toml:"enabled"`
	AuthMethod      *string `toml:"auth_method"`
	Model           string  `toml:"model"`
	ReasoningEffort string  `toml:"reasoning_effort"`
	// LocalConfigDir, when true, stores Muse sessions under the project. Unlike
	// Claude and Codex, Muse login and settings stay in user storage.
	LocalConfigDir *bool `toml:"local_config_dir"`
	Statusline     *bool `toml:"statusline"`
}

// MCPConfig contains the external MCP servers configuration.
type MCPConfig struct {
	Servers []MCPServer `toml:"servers"`
}

// WarningsConfig configures optional warning thresholds. Nil fields disable their warnings.
type WarningsConfig struct {
	VersionUpdateOnSync            *bool  `toml:"version_update_on_sync"`
	NoiseMode                      string `toml:"noise_mode"`
	InstructionTokenThreshold      *int   `toml:"instruction_token_threshold"`
	MCPServerThreshold             *int   `toml:"mcp_server_threshold"`
	MCPToolsTotalThreshold         *int   `toml:"mcp_tools_total_threshold"`
	MCPServerToolsThreshold        *int   `toml:"mcp_server_tools_threshold"`
	MCPSchemaTokensTotalThreshold  *int   `toml:"mcp_schema_tokens_total_threshold"`
	MCPSchemaTokensServerThreshold *int   `toml:"mcp_schema_tokens_server_threshold"`
}

// MCPServer defines a single MCP server entry.
type MCPServer struct {
	ID            string            `toml:"id"`
	Enabled       *bool             `toml:"enabled"`
	Clients       []string          `toml:"clients"`
	OS            []string          `toml:"os"`
	Transport     string            `toml:"transport"`
	HTTPTransport string            `toml:"http_transport"`
	URL           string            `toml:"url"`
	Headers       map[string]string `toml:"headers"`
	Auth          string            `toml:"auth,omitempty"`
	Command       string            `toml:"command"`
	Args          []string          `toml:"args"`
	Env           map[string]string `toml:"env"`
}

// IsAgentEnabled returns true if the agent-enabled pointer is non-nil and true.
func IsAgentEnabled(p *bool) bool {
	return p != nil && *p
}

// StatuslineEnabled resolves a provider override against the project default.
func (c *Config) StatuslineEnabled(override *bool) bool {
	if override != nil {
		return *override
	}
	return IsAgentEnabled(c.Statusline.Enabled)
}

// CodexLocalConfigDirEnabled reports whether Agent Layer should set CODEX_HOME
// to the repo-local .codex directory. It is explicit opt-in: only true enables
// it.
func CodexLocalConfigDirEnabled(c CodexConfig) bool {
	return c.LocalConfigDir != nil && *c.LocalConfigDir
}

// GrokLocalConfigDirEnabled reports whether Agent Layer should set GROK_HOME
// to the repo-local .grok-config directory. It is explicit opt-in: only true
// enables it.
func GrokLocalConfigDirEnabled(c GrokConfig) bool {
	return c.LocalConfigDir != nil && *c.LocalConfigDir
}

// NotificationsChimeEnabled reports whether Agent Layer should project a local
// turn-stop chime into supported provider-native hook systems.
func NotificationsChimeEnabled(c Config) bool {
	return c.Notifications.Chime != nil && *c.Notifications.Chime
}

// DispatchMaxDepth returns the configured Agent Dispatch maximum depth.
func DispatchMaxDepth(c Config) int {
	if c.Dispatch.MaxDepth == nil {
		return DefaultDispatchMaxDepth
	}
	return *c.Dispatch.MaxDepth
}

// DispatchSessionRetention returns how long inactive mappings and confirmed
// terminal evidence are kept.
func DispatchSessionRetention(c Config) time.Duration {
	return time.Duration(dispatchSessionRetentionDays(c.Dispatch)) * 24 * time.Hour
}

func dispatchSessionRetentionDays(limits DispatchLimits) int {
	if limits.SessionRetentionDays == nil {
		return DefaultDispatchSessionRetentionDays
	}
	return *limits.SessionRetentionDays
}

// DispatchReservationExpiry returns how long an unstarted reservation remains
// startable.
func DispatchReservationExpiry(c Config) time.Duration {
	if c.Dispatch.ReservationExpiryDays == nil {
		return time.Duration(DefaultDispatchReservationExpiryDays) * 24 * time.Hour
	}
	return time.Duration(*c.Dispatch.ReservationExpiryDays) * 24 * time.Hour
}

func dispatchDaysOverflow(days int) bool {
	if days <= 0 {
		return false
	}
	const nanosPerDay = int64(24 * time.Hour)
	return int64(days) > math.MaxInt64/nanosPerDay
}

// DispatchMCPWaitTimeout returns how long one `dispatch_wait` MCP call blocks
// before reporting the conversation as still running.
func DispatchMCPWaitTimeout(c Config) time.Duration {
	return time.Duration(dispatchMCPWaitTimeoutMinutes(c.Dispatch)) * time.Minute
}

// DispatchMCPToolTimeout returns the hard bound applied to every Agent Dispatch
// MCP handler and projected into clients with per-server tool timeouts.
func DispatchMCPToolTimeout(c Config) time.Duration {
	return time.Duration(dispatchMCPToolTimeoutMinutes(c.Dispatch)) * time.Minute
}

func dispatchMCPWaitTimeoutMinutes(limits DispatchLimits) int {
	if limits.MCPWaitTimeoutMinutes == nil {
		return DefaultDispatchMCPWaitTimeoutMinutes
	}
	return *limits.MCPWaitTimeoutMinutes
}

func dispatchMCPToolTimeoutMinutes(limits DispatchLimits) int {
	if limits.MCPToolTimeoutMinutes == nil {
		return DefaultDispatchMCPToolTimeoutMinutes
	}
	return *limits.MCPToolTimeoutMinutes
}

// ClaudeSyncedPluginsDisabled reports whether Agent Layer should stop Claude
// Code loading plugins and skills synced from the user's claude.ai account.
func ClaudeSyncedPluginsDisabled(c ClaudeConfig) bool {
	return c.DisableSyncedPlugins != nil && *c.DisableSyncedPlugins
}

// GrokDisableMemory reports whether Agent Layer should force-disable Grok
// memory for this project.
func GrokDisableMemory(c GrokConfig) bool {
	return c.DisableMemory != nil && *c.DisableMemory
}

// SharedAgentSkillsEnabled reports whether any agent that consumes the shared
// `.agents/skills/` projection is enabled. Adding a new shared-skill consumer
// means updating this function in one place; sync writers and readiness checks
// both read from it.
func SharedAgentSkillsEnabled(agents AgentsConfig) bool {
	return IsAgentEnabled(agents.Codex.Enabled) ||
		IsAgentEnabled(agents.Antigravity.Enabled) ||
		IsAgentEnabled(agents.VSCode.Enabled) ||
		IsAgentEnabled(agents.CopilotCLI.Enabled) ||
		IsAgentEnabled(agents.Grok.Enabled) ||
		IsAgentEnabled(agents.Muse.Enabled)
}

// LegacySkillProjection names a retired client-side directory that Agent Layer
// claims exclusive ownership of and removes during every sync. The Suffix is
// the file extension used to locate generated artifacts during readiness
// detection. See docs/SKILL-CLIENT-SPEC.md "Ownership of legacy projection
// paths" for the rationale.
type LegacySkillProjection struct {
	// Parent and Name are individual directory names relative to the workspace.
	Parent, Name string
	Suffix       string
	// PreservedEntries belong to the native client, not the retired projection.
	PreservedEntries []string
}

// LegacySkillProjections is the canonical list of retired projection paths.
// It is the single source of truth consumed by both the sync cleanup helper
// and the upgrade-readiness check.
var LegacySkillProjections = []LegacySkillProjection{
	{Parent: ".codex", Name: skillsDirName, Suffix: skillManifestName, PreservedEntries: []string{".system"}},
	{Parent: ".agent", Name: skillsDirName, Suffix: skillManifestName},
	{Parent: ".gemini", Name: skillsDirName, Suffix: skillManifestName},
	{Parent: ".github", Name: skillsDirName, Suffix: skillManifestName},
	{Parent: ".vscode", Name: "prompts", Suffix: ".prompt.md"},
}

// InstructionFile holds a single instruction fragment.
type InstructionFile struct {
	Imported   bool
	Name       string
	Content    string
	SourcePath string
	Scope      Scope
}

// Skill carries validated identity, provenance, and the exact canonical tree.
type Skill struct {
	Name        string
	Description string
	SourcePath  string
	SourceDir   string // Absolute path to the skill directory (parent of SKILL.md)
	Tree        skilltree.Tree
	// Imported is true when the skill's editable source lives under
	// skills-imported/ instead of skills/. Both tiers project identically; the
	// flag exists so ownership rules and status commands never infer provenance
	// from a path prefix.
	Imported bool
	// Scope records whether the skill came from Project Config or User Config.
	Scope Scope
}

// ExcludedItem records a user source explicitly excluded by the project.
type ExcludedItem struct {
	Name     string
	Imported bool
}

// ShadowedItem records a user-scoped instruction or skill shadowed by a
// same-named item in Project Config.
type ShadowedItem struct {
	Imported      bool
	Name          string
	ProjectSource string
}

// UserConfigReport summarizes how machine-level User Config participated in
// loading and composing a ProjectConfig.
type UserConfigReport struct {
	Path                         string
	Active                       bool
	DisabledByEnv                bool
	DisabledByProject            bool
	ComposedInstructions         []string
	ComposedSkills               []string
	ShadowedInstructions         []ShadowedItem
	ShadowedSkills               []ShadowedItem
	ExcludedInstructions         []ExcludedItem
	ExcludedSkills               []ExcludedItem
	UnmatchedExcludeInstructions []string
	UnmatchedExcludeSkills       []string
}

// ProjectConfig is the fully loaded configuration state for sync and launch.
type ProjectConfig struct {
	Config        Config
	Env           map[string]string
	Instructions  []InstructionFile
	Skills        []Skill
	CommandsAllow []string
	// UserConfig summarizes how machine-level User Config was composed into
	// Instructions and Skills.
	UserConfig UserConfigReport
	// PlaceholderEnvOverride, when non-nil, is the only source of placeholder
	// values besides built-ins: Env and the process environment are ignored.
	PlaceholderEnvOverride map[string]string
	// Root is the configuration root (main checkout in linked Git worktrees).
	Root string
	// WorkspaceRoot is the active workspace root (linked worktree when linked;
	// empty or equal to Root in ordinary checkouts).
	WorkspaceRoot string
}

// EffectiveWorkspaceRoot returns WorkspaceRoot when set, otherwise Root.
func (p *ProjectConfig) EffectiveWorkspaceRoot() string {
	if p == nil {
		return ""
	}
	if p.WorkspaceRoot != "" {
		return p.WorkspaceRoot
	}
	return p.Root
}

// IsLinkedWorktree reports whether WorkspaceRoot differs from Root.
func (p *ProjectConfig) IsLinkedWorktree() bool {
	if p == nil || p.WorkspaceRoot == "" || p.Root == "" {
		return false
	}
	return filepath.Clean(p.WorkspaceRoot) != filepath.Clean(p.Root)
}

// ConfigPlaceholderEnv returns PlaceholderEnv with AL_REPO_ROOT anchored to
// the configuration root (main checkout) for shared main-home config files.
func (p *ProjectConfig) ConfigPlaceholderEnv() map[string]string {
	merged := maps.Clone(p.PlaceholderEnv())
	if merged == nil {
		merged = make(map[string]string, 1)
	}
	if p != nil && p.Root != "" {
		merged[BuiltinRepoRootEnvVar] = p.Root
	}
	return merged
}

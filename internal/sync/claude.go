package sync

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
)

const claudeDirectory = ".claude"

// writeClaudeSettingsForWorkspace generates .claude/settings.json.
func writeClaudeSettingsForWorkspace(sys system, configRoot, workspaceRoot string, project *config.ProjectConfig) error {
	settings, err := buildClaudeSettingsForWorkspace(sys, configRoot, workspaceRoot, project)
	if err != nil {
		return err
	}

	claudeDir := filepath.Join(workspaceRoot, claudeDirectory)
	if err := sys.MkdirAll(claudeDir, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, claudeDir, err)
	}

	data, err := marshalJSONFile(settings)
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalClaudeSettingsFailedFmt, err)
	}

	path := filepath.Join(workspaceRoot, projection.ClaudeSettingsPath)
	return writeGeneratedJSON(sys, path, data, 0o644)
}

const claudeManagedSettingsKey = "agentLayerManagedSettings"

var claudeSyncedPluginKeys = []string{"syncClaudeAiPlugins", "syncClaudeAiSkills"}

// Claude ignores these keys in shared settings.json. Record the value each
// change replaces in settings.local.json (null if absent) so cleanup restores it.
func disableClaudeSyncedPlugins(sys system, workspaceRoot string) error {
	path := filepath.Join(workspaceRoot, projection.ClaudeLocalSettingsPath)
	if err := requireRealParents(sys, workspaceRoot, path, messages.SyncClaudeLocalSettingsDirConflictFmt); err != nil {
		return err
	}
	settings, err := readJSONObjectFile(sys, path, "Claude local settings")
	if err != nil {
		return err
	}
	previous, _ := settings[claudeManagedSettingsKey].(map[string]any)
	if previous == nil {
		previous = make(map[string]any)
	}
	changed := false
	for _, key := range claudeSyncedPluginKeys {
		if settings[key] == false {
			continue
		}
		previous[key] = settings[key]
		settings[key] = false
		changed = true
	}
	if !changed {
		return nil
	}
	settings[claudeManagedSettingsKey] = previous
	if err := sys.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, filepath.Dir(path), err)
	}
	return writeJSONObjectFile(sys, path, settings, userSettingsFileMode(sys, path))
}

// Leave unmanaged files and subsequent user edits alone.
func cleanClaudeSyncedPlugins(sys system, workspaceRoot string) error {
	path := filepath.Join(workspaceRoot, projection.ClaudeLocalSettingsPath)
	data, err := readCleanupFile(sys, workspaceRoot, path)
	if err != nil || !bytes.Contains(data, []byte(`"`+claudeManagedSettingsKey+`"`)) {
		return err
	}
	settings, err := decodeJSONObject(data)
	if err != nil {
		return fmt.Errorf("decode Claude local settings %s: %w", path, err)
	}
	previous, ok := settings[claudeManagedSettingsKey].(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range claudeSyncedPluginKeys {
		value, managed := previous[key]
		if !managed || settings[key] != false {
			continue
		}
		if value == nil {
			delete(settings, key)
		} else {
			settings[key] = value
		}
	}
	delete(settings, claudeManagedSettingsKey)
	if len(settings) == 0 {
		if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf(messages.SyncRemoveFailedFmt, path, err)
		}
		return nil
	}
	return writeJSONObjectFile(sys, path, settings, userSettingsFileMode(sys, path))
}

func buildClaudeSettingsForWorkspace(sys system, configRoot, workspaceRoot string, project *config.ProjectConfig) (map[string]any, error) {
	settings := make(map[string]any)
	if allow := projection.ClaudeAllowRules(
		project.Config,
		project.CommandsAllow,
		projection.EffectiveServerIDs(project.Config, projection.ClientClaude),
	); len(allow) > 0 {
		settings["permissions"] = map[string]any{"allow": allow}
	}
	// Write effortLevel to settings.json for persistable values only.
	// "max" is session-only in Claude Code (passed via --effort CLI flag) and
	// not valid in settings.json, so it is excluded here. Trim to match the
	// warning-helper's canonical form so " max " is treated as "max".
	effort := strings.TrimSpace(project.Config.Agents.Claude.ReasoningEffort)
	if effort != "" && effort != maxEffort {
		settings["effortLevel"] = effort
	}

	// Wire the status line before merging agent_specific so an explicit
	// agent_specific.statusLine override wins. The referenced script is produced
	// by writeClaudeStatuslineForWorkspace before settings are written in the same sync.
	if project.Config.StatuslineEnabled(project.Config.Agents.Claude.Statusline) {
		settings["statusLine"] = map[string]any{
			nativehook.TypeKey:    nativehook.CommandType,
			nativehook.CommandKey: "bash " + shellSingleQuote(claudeStatuslinePath(workspaceRoot)),
		}
	}

	if err := ensureNoLegacyAgentSpecificChime(
		"agents.claude.agent_specific.hooks",
		project.Config.Agents.Claude.AgentSpecific[hooksKey],
		chime.ClaudeHookCommand,
	); err != nil {
		return nil, err
	}

	mergeAgentSpecificSettings(settings, project.Config.Agents.Claude.AgentSpecific)

	if config.NotificationsChimeEnabled(project.Config) {
		if err := injectClaudeChimeHook(settings); err != nil {
			return nil, err
		}
	}
	if config.IsAgentEnabled(project.Config.Agents.Claude.Enabled) {
		if err := injectClaudeHerdRHookAtRoot(sys, settings, configRoot, workspaceRoot); err != nil {
			return nil, err
		}
	}

	// Inject the AskUserQuestion block last so it unions with (rather than is
	// replaced by) any user-supplied agent_specific deny / PreToolUse entries.
	if isQuestionToolDisabled(project.Config.Agents.Claude) {
		if err := injectAskUserQuestionBlock(settings); err != nil {
			return nil, err
		}
	}
	if config.IsAgentEnabled(project.Config.Agents.Muse.Enabled) {
		if excluded := projection.RootMCPExclusions(project.Config, projection.ClientClaude); len(excluded) > 0 {
			// Preserve explicit user exclusions while enforcing client filters.
			existing, err := stringSliceSetting(settings, "disabledMcpjsonServers")
			if err != nil {
				return nil, err
			}
			for _, id := range excluded {
				if !slices.Contains(existing, id) {
					existing = append(existing, id)
				}
			}
			sort.Strings(existing)
			settings["disabledMcpjsonServers"] = existing
		}
	}
	return settings, nil
}

// shellSingleQuote returns a POSIX shell single-quoted word.
func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// stringSliceSetting validates an agent-specific list before adding managed values.
func stringSliceSetting(settings map[string]any, key string) ([]string, error) {
	raw, exists := settings[key]
	if !exists {
		return nil, nil
	}
	if list, ok := raw.([]string); ok {
		return slices.Clone(list), nil
	}
	if list, ok := raw.([]any); ok {
		result := make([]string, 0, len(list))
		for _, item := range list {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("agents.claude.agent_specific.%s must be an array of strings", key)
			}
			result = append(result, value)
		}
		return result, nil
	}
	return nil, fmt.Errorf("agents.claude.agent_specific.%s must be an array of strings", key)
}

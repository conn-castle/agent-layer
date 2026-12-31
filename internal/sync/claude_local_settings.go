package sync

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
)

// claudeSyncedPluginKeys are the Claude Code settings that control loading
// plugins and skills synced from the user's claude.ai account.
var claudeSyncedPluginKeys = []string{"syncClaudeAiPlugins", "syncClaudeAiSkills"}

// disableClaudeSyncedPlugins sets the synced plugin and skill keys to false in
// the user-owned .claude/settings.local.json, preserving every other key. It
// records the keys it changed so enableClaudeSyncedPlugins never removes a
// value the user set.
func disableClaudeSyncedPlugins(sys system, workspaceRoot string) error {
	path := filepath.Join(workspaceRoot, projection.ClaudeLocalSettingsPath)
	if err := requireRealParents(sys, workspaceRoot, path, messages.SyncClaudeLocalSettingsDirConflictFmt); err != nil {
		return err
	}
	settings, err := readJSONObjectFile(sys, path, "Claude local settings")
	if err != nil {
		return err
	}
	managed := projection.ManagedNames(settings[projection.ClaudeManagedLocalSettingsKey])
	changed := false
	for _, key := range claudeSyncedPluginKeys {
		if settings[key] == false {
			continue
		}
		settings[key] = false
		changed = true
		if !slices.Contains(managed, key) {
			managed = append(managed, key)
		}
	}
	if !changed {
		return nil
	}
	settings[projection.ClaudeManagedLocalSettingsKey] = managed
	if err := sys.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, filepath.Dir(path), err)
	}
	return writeClaudeLocalSettings(sys, path, settings)
}

// enableClaudeSyncedPlugins removes the keys disableClaudeSyncedPlugins added,
// and the file once nothing else remains. A file without Agent Layer's
// ownership marker, or reached through a link, is left untouched.
func enableClaudeSyncedPlugins(sys system, workspaceRoot string) error {
	path := filepath.Join(workspaceRoot, projection.ClaudeLocalSettingsPath)
	data, err := readCleanupFile(sys, workspaceRoot, path)
	if err != nil {
		return fmt.Errorf(messages.SyncReadFailedFmt, path, err)
	}
	if !bytes.Contains(data, []byte(`"`+projection.ClaudeManagedLocalSettingsKey+`"`)) {
		return nil
	}
	settings, err := decodeJSONObject(data)
	if err != nil {
		return fmt.Errorf("decode Claude local settings %s: %w", path, err)
	}
	managed := projection.ManagedNames(settings[projection.ClaudeManagedLocalSettingsKey])
	if len(managed) == 0 {
		return nil
	}
	for _, key := range claudeSyncedPluginKeys {
		// Any value other than false is a later user edit.
		if slices.Contains(managed, key) && settings[key] == false {
			delete(settings, key)
		}
	}
	delete(settings, projection.ClaudeManagedLocalSettingsKey)
	if len(settings) == 0 {
		if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf(messages.SyncRemoveFailedFmt, path, err)
		}
		return nil
	}
	return writeClaudeLocalSettings(sys, path, settings)
}

func writeClaudeLocalSettings(sys system, path string, settings map[string]any) error {
	data, err := marshalJSONFile(settings)
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalClaudeSettingsFailedFmt, err)
	}
	return writeGeneratedJSON(sys, path, data, userSettingsFileMode(sys, path))
}

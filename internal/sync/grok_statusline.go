package sync

import (
	"fmt"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

// writeGrokStatusline sets or clears ui.status_line in the repo-local GROK_HOME
// config that writeGrokHomeClaudeCompat has just ensured. Grok reads the status
// line from its user layer only. An entry that does not run the shared script
// is the user's and is left alone.
func writeGrokStatusline(sys system, root string, enabled bool) error {
	path := filepath.Join(root, ".grok-config", "config.toml")
	existing, err := sys.ReadFile(path)
	if err != nil {
		return fmt.Errorf(messages.SyncGrokHomeConfigReadFailedFmt, path, err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(existing, &parsed); err != nil {
		return fmt.Errorf(messages.SyncGrokHomeConfigParseFailedFmt, path, err)
	}
	key := []string{"ui", "status_line"}
	current, exists := tomlpatch.ValueAtPath(parsed, key)
	if exists && !isSharedStatusline(current) {
		return nil
	}

	editor := tomlpatch.NewEditor(string(existing))
	if exists {
		editor.RemovePath(key)
		editor.RemoveNamespace(key)
	}
	if enabled {
		statusline, err := sharedStatusline(sys, root)
		if err != nil {
			return err
		}
		editor.SetPathValue(key, statusline)
	}
	updated := editor.String()
	if updated == string(existing) {
		return nil
	}
	if err := toml.Unmarshal([]byte(updated), &parsed); err != nil {
		return fmt.Errorf(messages.SyncGrokHomeConfigParseFailedFmt, path, err)
	}
	if err := sys.WriteFileAtomic(path, []byte(updated), 0o600); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

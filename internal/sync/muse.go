package sync

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/projection"
)

func cleanMuseSettings(sys system, root string) error {
	path := museSettingsPath(root)
	data, err := readCleanupFile(sys, root, path)
	if err != nil || !bytes.Contains(data, []byte(`"`+projection.MuseManagedMCPKey+`"`)) {
		return err
	}
	settings, err := decodeJSONObject(data)
	if err != nil {
		return fmt.Errorf("decode Muse settings %s: %w", path, err)
	}
	names := projection.MuseManagedMCPNames(settings[projection.MuseManagedMCPKey])
	if len(names) == 0 {
		return nil
	}
	changed := false
	if servers, ok := settings["mcpServers"].(map[string]any); ok {
		for _, name := range names {
			if _, exists := servers[name]; exists {
				delete(servers, name)
				changed = true
			}
		}
		if changed && len(servers) == 0 {
			delete(settings, "mcpServers")
		}
	}
	delete(settings, projection.MuseManagedMCPKey)
	if len(settings) == 0 || (len(settings) == 1 && settings["schema_version"] != nil) {
		if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return writeJSONObjectFile(sys, path, settings, 0o600)
}

func museSettingsPath(root string) string {
	return filepath.Join(root, projection.MuseSettingsPath)
}

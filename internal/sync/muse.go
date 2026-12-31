package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/projection"
)

const museDirectoryName = "muse"

func cleanMuseSettings(sys system, root string) error {
	for _, dir := range []string{filepath.Join(root, ".muse-config"), filepath.Join(root, ".muse-config", museDirectoryName)} {
		info, err := sys.Lstat(dir)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat Muse configuration directory %s: %w", dir, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil // Legacy user-owned paths are never followed for cleanup.
		}
	}
	path := museSettingsPath(root)
	data, err := museLocalOwnershipEvidence(sys, path)
	if err != nil || !bytes.Contains(data, []byte(`"`+projection.MuseManagedMCPKey+`"`)) {
		return err
	}
	settings, err := readJSONObjectFile(sys, path, "Muse settings")
	if err != nil {
		return err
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
	data, err = json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return sys.WriteFileAtomic(path, append(data, '\n'), 0o600)
}

func museSettingsPath(root string) string {
	return filepath.Join(root, projection.MuseSettingsPath)
}

// museLocalOwnershipEvidence inspects only an ordinary local file. Evidence is
// deliberately checked before schema validation: disabled clients do not own
// arbitrary user configuration. A damaged file retaining our marker still goes
// through strict validation, so cleanup failures cannot silently strand grants.
func museLocalOwnershipEvidence(sys system, path string) ([]byte, error) {
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	return sys.ReadFile(path)
}

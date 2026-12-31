package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/projection"
)

const museDirectoryName = "muse"

func readMuseSettings(sys System, path string) (map[string]any, error) {
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat Muse settings %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("muse settings must be a regular file, not a symlink or special file: %s", path)
	}
	data, err := sys.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read Muse settings %s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var result map[string]any
	if err := decoder.Decode(&result); err != nil {
		return nil, fmt.Errorf("decode Muse settings %s: %w", path, err)
	}
	if result == nil {
		return nil, fmt.Errorf("decode Muse settings %s: top-level JSON value must be an object", path)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("decode Muse settings %s: trailing data", path)
	}
	return result, nil
}

func cleanMuseSettings(sys System, root string) error {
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
	owned, err := museLocalOwnershipEvidence(sys, path, containsMarker(`"`+projection.MuseManagedMCPKey+`"`))
	if err != nil || !owned {
		return err
	}
	settings, err := readMuseSettings(sys, path)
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
	data, err := sys.MarshalIndent(settings, "", "  ")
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
func museLocalOwnershipEvidence(sys System, path string, owns func([]byte) bool) (bool, error) {
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	data, err := sys.ReadFile(path)
	if err != nil {
		return false, err
	}
	return owns(data), nil
}

func containsMarker(marker string) func([]byte) bool {
	return func(data []byte) bool { return bytes.Contains(data, []byte(marker)) }
}

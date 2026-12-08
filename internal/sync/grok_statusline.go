package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/messages"
)

// Grok reads ui.status_line from its user layer. Agent Layer already sets
// GROK_HOME to the main checkout's .grok-config, including in linked worktrees.
func syncGrokStatusline(sys System, root string, enabled bool) error {
	dir := filepath.Join(root, ".grok-config")
	info, err := sys.Lstat(dir)
	if os.IsNotExist(err) || (err == nil && !info.IsDir()) {
		return nil
	}
	if err != nil {
		return fmt.Errorf(messages.InstallFailedStatFmt, dir, err)
	}
	path := filepath.Join(dir, "config.toml")
	info, err = sys.Lstat(path)
	if os.IsNotExist(err) || (err == nil && !info.Mode().IsRegular()) {
		return nil
	}
	if err != nil {
		return fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	existing, err := sys.ReadFile(path)
	if err != nil {
		return fmt.Errorf(messages.SyncGrokHomeConfigReadFailedFmt, path, err)
	}
	updated, err := patchGrokStatusline(sys, root, string(existing), enabled)
	if err != nil {
		return fmt.Errorf("update Grok statusline in %s: %w", path, err)
	}
	if updated == string(existing) {
		return nil
	}
	if err := sys.WriteFileAtomic(path, []byte(updated), info.Mode().Perm()); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

func patchGrokStatusline(sys System, root string, content string, enabled bool) (string, error) {
	if !enabled && !strings.Contains(content, sharedStatuslineMarker) {
		return content, nil
	}
	var settings map[string]any
	if err := toml.Unmarshal([]byte(content), &settings); err != nil {
		return "", err
	}
	path := []string{"ui", "status_line"}
	current, hasCurrent := valueAtPath(settings, path)
	if hasCurrent && !isManagedSharedStatusline(current) {
		return content, nil
	}

	editor := newCodexTomlEditor(content)
	switch {
	case enabled:
		if ui, exists := settings["ui"]; exists {
			if _, ok := ui.(map[string]any); !ok {
				return "", fmt.Errorf("ui must be a TOML table")
			}
		}
		statusline, err := sharedStatuslineSettings(sys, root)
		if err != nil {
			return "", err
		}
		if hasCurrent && current.(map[string]any)[chimeHandlerCommandKey] == statusline[chimeHandlerCommandKey] {
			return content, nil
		}
		commandPath := append(slices.Clone(path), chimeHandlerCommandKey)
		if ranges := editor.rangesForExactPath(commandPath); len(ranges) > 0 {
			editor.replaceAssignmentValue(ranges, formatInlineValue(statusline[chimeHandlerCommandKey]))
		} else {
			editor.setPathValue(path, formatInlineValue(statusline), statusline)
		}
	case hasCurrent:
		editor.removePath(path)
		editor.removeNamespace(path)
	default:
		return content, nil
	}

	updated := renderUpdatedTOML(editor.lines)
	var check map[string]any
	if err := toml.Unmarshal([]byte(updated), &check); err != nil {
		return "", err
	}
	if _, exists := valueAtPath(check, path); exists != enabled {
		return "", fmt.Errorf("could not update ui.status_line")
	}
	return updated, nil
}

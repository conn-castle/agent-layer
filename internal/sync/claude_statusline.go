package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// claudeStatuslineSourceName is the basename of the editable Claude status line
// source under .agent-layer and of the embedded template seeded from.
const claudeStatuslineSourceName = "claude-statusline.sh"

// legacyClaudeStatuslineSourceName is the pre-rename editable source basename.
// It is migrated write-if-missing into claudeStatuslineSourceName.
const legacyClaudeStatuslineSourceName = "statusline.sh"

// claudeStatuslinePath returns the path to the generated status line
// copy that Claude Code executes (referenced from .claude/settings.json).
func claudeStatuslinePath(root string) string {
	return filepath.Join(root, ".claude", claudeStatuslineSourceName)
}

// claudeStatuslineSourcePath returns the path to the editable
// source-of-truth status line under .agent-layer.
func claudeStatuslineSourcePath(root string) string {
	return filepath.Join(root, ".agent-layer", claudeStatuslineSourceName)
}

func legacyClaudeStatuslineSourcePath(root string) string {
	return filepath.Join(root, ".agent-layer", legacyClaudeStatuslineSourceName)
}

// writeClaudeStatusline projects the editable .agent-layer/claude-statusline.sh
// source into .claude/claude-statusline.sh for Claude's managed command. When
// disabled, it removes the generated copy. No release projected
// .claude/statusline.sh, so that path is user-owned and never removed.
func writeClaudeStatusline(sys System, root string, project *config.ProjectConfig) error {
	return writeClaudeStatuslineForWorkspace(sys, root, root, project)
}

func writeClaudeStatuslineForWorkspace(sys System, configRoot, workspaceRoot string, project *config.ProjectConfig) error {
	dest := claudeStatuslinePath(workspaceRoot)
	if !project.Config.StatuslineEnabled(project.Config.Agents.Claude.Statusline) {
		if err := sys.Remove(dest); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf(messages.SyncRemoveFailedFmt, dest, err)
		}
		return nil
	}
	if project.Config.Agents.Claude.OverridesStatuslineCommand() {
		// An explicit command owns its dependencies, which may include an
		// existing copy. Leave it in place without resolving the source.
		return nil
	}

	readOnlyLegacy := filepath.Clean(configRoot) != filepath.Clean(workspaceRoot)
	data, err := ensureStatuslineSourceWithMode(sys, configRoot, readOnlyLegacy)
	if err != nil {
		return err
	}
	if err := sys.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, filepath.Dir(dest), err)
	}
	if err := sys.WriteFileAtomic(dest, data, 0o755); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, dest, err)
	}
	return nil
}

// ensureStatuslineSourceWithMode returns the contents of
// .agent-layer/claude-statusline.sh. It migrates the legacy
// .agent-layer/statusline.sh source write-if-missing (unless readOnlyLegacy is
// true), and otherwise fails when explicit statusline enablement has no source
// file. Wizard and upgrade own template seeding so ordinary sync never creates
// user-owned sources silently.
func ensureStatuslineSourceWithMode(sys System, root string, readOnlyLegacy bool) ([]byte, error) {
	src := claudeStatuslineSourcePath(root)
	data, err := sys.ReadFile(src)
	if err == nil {
		return data, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf(messages.SyncReadFailedFmt, src, err)
	}

	legacySrc := legacyClaudeStatuslineSourcePath(root)
	legacyData, legacyErr := sys.ReadFile(legacySrc)
	if legacyErr == nil {
		if !readOnlyLegacy {
			if err := sys.MkdirAll(filepath.Dir(src), 0o755); err != nil {
				return nil, fmt.Errorf(messages.SyncCreateDirFailedFmt, filepath.Dir(src), err)
			}
			if err := sys.WriteFileAtomic(src, legacyData, 0o755); err != nil {
				return nil, fmt.Errorf(messages.SyncWriteFileFailedFmt, src, err)
			}
		}
		return legacyData, nil
	}
	if !os.IsNotExist(legacyErr) {
		return nil, fmt.Errorf(messages.SyncReadFailedFmt, legacySrc, legacyErr)
	}
	return nil, fmt.Errorf(messages.SyncScriptStatuslineSourceMissingFmt, src)
}

// The marker identifies defaults in provider-owned files, including commands
// still pointing to the former location of a moved checkout.
const sharedStatuslineMarker = " # Agent Layer statusline"

func sharedStatuslineSettings(sys System, root string) (map[string]any, error) {
	src := claudeStatuslineSourcePath(root)
	info, err := sys.Stat(src)
	if os.IsNotExist(err) {
		legacy := legacyClaudeStatuslineSourcePath(root)
		info, err = sys.Stat(legacy)
		if err == nil {
			src = legacy
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf(messages.InstallFailedStatFmt, legacy, err)
		}
	}
	if os.IsNotExist(err) {
		return nil, fmt.Errorf(messages.SyncScriptStatuslineSourceMissingFmt, src)
	}
	if err != nil {
		return nil, fmt.Errorf(messages.InstallFailedStatFmt, src, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("statusline source must be a regular file: %s", src)
	}
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return nil, fmt.Errorf("resolve statusline source %s: %w", src, err)
	}
	return map[string]any{
		chimeHandlerTypeKey:    chimeHandlerCommandType,
		chimeHandlerCommandKey: sharedStatuslineCommand(absSrc),
	}, nil
}

func sharedStatuslineCommand(path string) string {
	return "bash " + shellSingleQuote(path) + sharedStatuslineMarker
}

func isManagedSharedStatusline(value any) bool {
	settings, ok := value.(map[string]any)
	if !ok || len(settings) != 2 || settings[chimeHandlerTypeKey] != chimeHandlerCommandType {
		return false
	}
	command, ok := settings[chimeHandlerCommandKey].(string)
	if !ok {
		return false
	}
	quoted, ok := strings.CutPrefix(command, "bash '")
	if !ok {
		return false
	}
	quoted, ok = strings.CutSuffix(quoted, "'"+sharedStatuslineMarker)
	if !ok {
		return false
	}
	path := strings.ReplaceAll(quoted, `'\''`, "'")
	// Round-trip through exactly the quoting we generate to reject additional
	// shell words or operators that merely have a matching suffix.
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) ||
		filepath.Base(filepath.Dir(path)) != ".agent-layer" || command != sharedStatuslineCommand(path) {
		return false
	}
	name := filepath.Base(path)
	return name == claudeStatuslineSourceName || name == legacyClaudeStatuslineSourceName
}

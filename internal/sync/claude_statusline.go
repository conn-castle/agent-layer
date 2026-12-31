package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// claudeStatuslineSourceName is the basename of the editable Claude status line
// source under .agent-layer and of the embedded template seeded from.
const claudeStatuslineSourceName = "claude-statusline.sh"

// legacyClaudeStatuslineSourceName is the pre-rename editable source basename.
// It is migrated write-if-missing into claudeStatuslineSourceName.
const legacyClaudeStatuslineSourceName = "statusline.sh"

// claudeStatuslinePath returns the absolute path to the generated status line
// copy that Claude Code executes (referenced from .claude/settings.json).
func claudeStatuslinePath(root string) string {
	return filepath.Join(root, ".claude", claudeStatuslineSourceName)
}

// claudeStatuslineSourcePath returns the absolute path to the editable
// source-of-truth status line under .agent-layer.
func claudeStatuslineSourcePath(root string) string {
	return filepath.Join(root, ".agent-layer", claudeStatuslineSourceName)
}

func legacyClaudeStatuslineSourcePath(root string) string {
	return filepath.Join(root, ".agent-layer", legacyClaudeStatuslineSourceName)
}

// writeClaudeStatusline projects the editable .agent-layer/claude-statusline.sh
// source into .claude/claude-statusline.sh when the status line is explicitly
// enabled. When disabled or absent, it removes any previously generated copy so
// a stale script does not linger. No release projected .claude/statusline.sh, so
// that path is user-owned and never removed.
func writeClaudeStatusline(sys system, root string, project *config.ProjectConfig) error {
	return writeClaudeStatuslineForWorkspace(sys, root, root, project)
}

func writeClaudeStatuslineForWorkspace(sys system, configRoot, workspaceRoot string, project *config.ProjectConfig) error {
	dest := claudeStatuslinePath(workspaceRoot)
	if !project.Config.StatuslineEnabled(project.Config.Agents.Claude.Statusline) {
		if err := sys.Remove(dest); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf(messages.SyncRemoveFailedFmt, dest, err)
		}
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
func ensureStatuslineSourceWithMode(sys system, root string, readOnlyLegacy bool) ([]byte, error) {
	src := claudeStatuslineSourcePath(root)
	data, err := readRegularFile(sys, src)
	if err == nil {
		return data, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf(messages.SyncReadFailedFmt, src, err)
	}

	legacySrc := legacyClaudeStatuslineSourcePath(root)
	legacyData, legacyErr := readRegularFile(sys, legacySrc)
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
	return nil, fmt.Errorf(messages.SyncClaudeStatuslineSourceMissingFmt, src)
}

// sharedStatusline returns the native command entry that runs the editable
// Claude status line source in place. Antigravity and Grok accept this shape.
func sharedStatusline(sys system, root string) (map[string]any, error) {
	path := claudeStatuslineSourcePath(root)
	src, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf(messages.RootResolvePathFmt, path, err)
	}
	info, err := sys.Stat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf(messages.SyncClaudeStatuslineSourceMissingFmt, src)
		}
		return nil, fmt.Errorf(messages.InstallFailedStatFmt, src, err)
	}
	if err := fsutil.RequireRegularFile(info, src); err != nil {
		return nil, err
	}
	return map[string]any{
		chimeHandlerTypeKey:    chimeHandlerCommandType,
		chimeHandlerCommandKey: "bash " + shellSingleQuote(src),
	}, nil
}

// isSharedStatusline reports whether a native status line entry is the one
// sharedStatusline generates, for this checkout or an earlier location of it.
// Any other entry, including one with added settings, belongs to the user.
func isSharedStatusline(value any) bool {
	entry, _ := value.(map[string]any)
	command, _ := entry[chimeHandlerCommandKey].(string)
	if len(entry) != 2 || entry[chimeHandlerTypeKey] != chimeHandlerCommandType {
		return false
	}

	// Undo shellSingleQuote's apostrophe escaping, then require the entire
	// command to round-trip so extra shell words cannot masquerade as a path.
	quoted, ok := strings.CutPrefix(command, "bash '")
	if !ok {
		return false
	}
	src := strings.ReplaceAll(strings.TrimSuffix(quoted, "'"), `'\''`, "'")
	root := filepath.Dir(filepath.Dir(src))
	return filepath.IsAbs(src) && src == claudeStatuslineSourcePath(root) &&
		command == "bash "+shellSingleQuote(src)
}

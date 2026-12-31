package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
)

func ensureNoLegacyAgentSpecificChime(path string, hooks any, command string) error {
	if hooks == nil {
		return nil
	}
	if chime.ContainsCommand(hooks, chime.CommandVariants(command)) {
		return fmt.Errorf(messages.SyncLegacyAgentSpecificChimeFmt, path)
	}
	return nil
}

// containsChimeCommandText reports whether JSON content mentions a managed
// chime command, either raw or with any valid JSON string escaping.
// It remains a pre-check; structural matching decides which hooks to remove.
func containsChimeCommandText(content string, command string) bool {
	variants := chime.CommandVariants(command)
	for variant := range variants {
		if strings.Contains(content, variant) {
			return true
		}
		escaped, err := json.Marshal(variant)
		if err == nil && strings.Contains(content, strings.Trim(string(escaped), `"`)) {
			return true
		}
	}
	decoder := json.NewDecoder(strings.NewReader(content))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if value, ok := token.(string); ok {
			for variant := range variants {
				if strings.Contains(value, variant) {
					return true
				}
			}
		}
	}
}

func chimeHandler(command string) map[string]any {
	return map[string]any{
		nativehook.TypeKey:    nativehook.CommandType,
		nativehook.CommandKey: command,
		nativehook.TimeoutKey: chime.HookTimeoutSeconds,
	}
}

// chimeCleanupTarget is an existing provider config file that may hold an
// Agent Layer chime hook.
type chimeCleanupTarget struct {
	path string
	mode os.FileMode
	// linked is the symlinked directory or file through which path was
	// reached, or empty when both are real in-repo entries.
	linked string
}

// checkWritable refuses to rewrite a config reached through a symlink, which
// may live outside the repository.
func (t chimeCleanupTarget) checkWritable() error {
	if t.linked != "" {
		return fmt.Errorf(messages.SyncChimePathConflictFmt, t.linked)
	}
	return nil
}

// existingChimeCleanupTarget returns an existing provider config file whose
// parent is a directory and which is itself a regular file, following
// user-managed symlinks so cleanup can inspect content it must not rewrite.
// Missing paths and dangling symlinks are reported as not existing so cleanup
// remains idempotent for disabled providers.
func existingChimeCleanupTarget(sys system, root string, relPath string) (chimeCleanupTarget, bool, error) {
	target := chimeCleanupTarget{path: filepath.Join(root, relPath)}
	dir := filepath.Dir(target.path)
	dirInfo, dirLinked, err := statChimeCleanupEntry(sys, dir)
	if err != nil || dirInfo == nil {
		return target, false, err
	}
	if !dirInfo.IsDir() {
		return target, false, fmt.Errorf(messages.SyncChimePathConflictFmt, dir)
	}
	fileInfo, fileLinked, err := statChimeCleanupEntry(sys, target.path)
	if err != nil || fileInfo == nil {
		return target, false, err
	}
	if !fileInfo.Mode().IsRegular() {
		return target, false, fmt.Errorf(messages.SyncChimePathConflictFmt, target.path)
	}
	target.mode = fileInfo.Mode().Perm()
	switch {
	case dirLinked:
		target.linked = dir
	case fileLinked:
		target.linked = target.path
	}
	return target, true, nil
}

// statChimeCleanupEntry describes path, following a symlink and reporting
// that it did. A missing path or dangling symlink returns nil info.
func statChimeCleanupEntry(sys system, path string) (os.FileInfo, bool, error) {
	info, err := sys.Lstat(path)
	linked := err == nil && info.Mode()&os.ModeSymlink != 0
	if linked {
		info, err = sys.Stat(path)
	}
	if err != nil {
		if os.IsNotExist(err) {
			return nil, linked, nil
		}
		return nil, linked, fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	return info, linked, nil
}

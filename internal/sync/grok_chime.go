package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
)

func grokChimeHookPath(root string) string {
	return filepath.Join(root, projection.GrokChimeHookPath)
}

// grokChimeHookDocument returns the managed .grok/hooks/agent-layer-chime.json contents.
func grokChimeHookDocument() ([]byte, error) {
	var document bytes.Buffer
	if err := json.Indent(&document, projection.GrokChimeHook(), "", "  "); err != nil {
		return nil, fmt.Errorf("format grok chime hook: %w", err)
	}
	document.WriteByte('\n')
	return document.Bytes(), nil
}

func writeGrokChimeHook(sys System, root string, project *config.ProjectConfig) error {
	if !config.NotificationsChimeEnabled(project.Config) {
		return cleanGrokChimeHook(sys, root)
	}
	if err := ensureNoLegacyAgentSpecificChime(
		"agents.grok.agent_specific.hooks",
		project.Config.Agents.Grok.AgentSpecific[hooksKey],
		agentLayerGrokChimeCommand,
	); err != nil {
		return err
	}

	document, err := grokChimeHookDocument()
	if err != nil {
		return err
	}
	path := grokChimeHookPath(root)
	dir := filepath.Dir(path)
	if err := ensureGrokChimePathContained(sys, root, dir); err != nil {
		return err
	}
	if err := ensureGrokChimePathContained(sys, root, path); err != nil {
		return err
	}
	info, err := sys.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf(messages.SyncGrokChimeHookConflictFmt, path)
		}
		existing, readErr := sys.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf(messages.SyncReadFailedFmt, path, readErr)
		}
		if projection.IsGrokChimeHook(existing) {
			if bytes.Equal(existing, document) {
				return nil
			}
			if err := sys.WriteFileAtomic(path, document, 0o600); err != nil {
				return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
			}
			return nil
		}
		return fmt.Errorf(messages.SyncGrokChimeHookConflictFmt, path)
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	if err := sys.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, dir, err)
	}
	if err := sys.WriteFileAtomic(path, document, 0o600); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

func cleanGrokChimeHook(sys System, root string) error {
	target, exists, err := existingChimeCleanupTarget(sys, root, projection.GrokChimeHookPath)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	path := target.path
	data, err := sys.ReadFile(path)
	if err != nil {
		return fmt.Errorf(messages.SyncReadFailedFmt, path, err)
	}
	if !projection.IsGrokChimeHook(data) {
		return fmt.Errorf(messages.SyncGrokChimeHookConflictFmt, path)
	}
	if err := target.checkWritable(); err != nil {
		return err
	}
	if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(messages.SyncRemoveFailedFmt, path, err)
	}
	dir := filepath.Dir(path)
	entries, err := sys.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf(messages.SyncReadFailedFmt, dir, err)
	}
	if len(entries) > 0 {
		return nil
	}
	if err := sys.Remove(dir); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(messages.SyncRemoveFailedFmt, dir, err)
	}
	return nil
}

func ensureGrokChimePathContained(sys System, root string, target string) error {
	relDir := path.Dir(projection.GrokChimeHookPath)
	return ensureChimePathContained(sys, root, target, path.Dir(relDir), path.Base(relDir),
		"grok chime hook path points outside "+relDir+": %s", messages.SyncGrokChimeHookConflictFmt)
}

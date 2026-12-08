package wizard

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/install"
)

type statuslineSourceChangeSet struct {
	sourcesToCreate []install.StatuslineSourceTemplate
}

func computeStatuslineSourceChangeSet(root string, cfg *config.Config) (statuslineSourceChangeSet, error) {
	var out statuslineSourceChangeSet
	for _, file := range install.StatuslineSourceTemplates() {
		if !install.StatuslineSourceEnabled(cfg, root, file.RelPath) {
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(file.RelPath))
		exists, err := statuslineSourceExists(path)
		if err != nil {
			return statuslineSourceChangeSet{}, err
		}
		if exists {
			continue
		}
		out.sourcesToCreate = append(out.sourcesToCreate, file)
	}
	return out, nil
}

func statuslineSourceExists(path string) (bool, error) {
	entry, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect statusline source %s: %w", path, err)
	}
	if entry.Mode()&os.ModeSymlink != 0 {
		entry, err = os.Stat(path)
		if err != nil {
			return false, fmt.Errorf("inspect statusline source link %s: %w", path, err)
		}
	}
	if entry.IsDir() {
		return false, fmt.Errorf("%s is a directory", path)
	}
	if !entry.Mode().IsRegular() {
		return false, fmt.Errorf("statusline source must be a regular file: %s", path)
	}
	return true, nil
}

func applyStatuslineSourceChanges(root string, changes statuslineSourceChangeSet) error {
	for _, file := range changes.sourcesToCreate {
		path := filepath.Join(root, filepath.FromSlash(file.RelPath))
		exists, err := statuslineSourceExists(path)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		data, err := install.StatuslineSourceSeedBytes(root, file)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return err
		}
		if err := fsutil.WriteFileAtomic(path, data, file.Perm); err != nil {
			return err
		}
	}
	return nil
}

func buildStatuslineSourcePreview(changes statuslineSourceChangeSet) string {
	if len(changes.sourcesToCreate) == 0 {
		return ""
	}
	lines := make([]string, 0, len(changes.sourcesToCreate)+1)
	lines = append(lines, "Statusline source changes:")
	for _, file := range changes.sourcesToCreate {
		lines = append(lines, "  + "+file.RelPath+"  (seed-once source)")
	}
	return strings.Join(lines, "\n")
}

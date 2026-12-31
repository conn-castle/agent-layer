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

func (r *runner) computeStatuslineSourceChangeSet(root string, cfg *config.Config) (statuslineSourceChangeSet, error) {
	var out statuslineSourceChangeSet
	for _, file := range install.StatuslineSourceTemplates() {
		if !install.StatuslineSourceEnabled(cfg, file.RelPath) {
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(file.RelPath))
		info, err := r.sys.Stat(path)
		if err == nil {
			if info.IsDir() {
				return statuslineSourceChangeSet{}, fmt.Errorf("%s is a directory", file.RelPath)
			}
			if err := fsutil.RequireRegularFile(info, path); err != nil {
				return statuslineSourceChangeSet{}, err
			}
			continue
		}
		if !os.IsNotExist(err) {
			return statuslineSourceChangeSet{}, err
		}
		out.sourcesToCreate = append(out.sourcesToCreate, file)
	}
	return out, nil
}

func (r *runner) applyStatuslineSourceChanges(root string, changes statuslineSourceChangeSet) error {
	for _, file := range changes.sourcesToCreate {
		if err := install.SeedStatuslineSource(root, file, r.sys); err != nil {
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

package skillmigration

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
)

// RecoverBoth recovers interrupted skill and instruction imports before any
// source consumer. Callers must already hold the lock guarding paths.
func RecoverBoth(paths config.Paths) error {
	skills, instructions := paths.ImportTargets()
	return skilljournal.RecoverAll(paths.BaseDir, skills, instructions)
}

// WithRecoveredContext recovers under the project lock unless ctx is canceled.
func WithRecoveredContext(ctx context.Context, root string, fn func() error) error {
	return WithCheckedRecovery(ctx, root, nil, fn)
}

// WithCheckedRecovery checks before lock creation and again under the lock
// before recovery. The check must be read-only.
func WithCheckedRecovery(ctx context.Context, root string, check func() error, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(filepath.Join(root, projectpaths.AgentLayerDir)); errors.Is(err, os.ErrNotExist) {
		return fn()
	} else if err != nil {
		return err
	}
	return projectlock.WithContext(ctx, projectlock.RealSystem{}, root, func() error {
		if check != nil {
			if err := check(); err != nil {
				return err
			}
		}
		if err := RecoverBoth(config.DefaultPaths(root)); err != nil {
			return err
		}
		return fn()
	})
}

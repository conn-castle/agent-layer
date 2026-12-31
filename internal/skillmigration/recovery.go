package skillmigration

import (
	"context"
	"errors"
	"os"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
)

// RecoverBoth recovers interrupted skill and instruction imports before any
// source consumer. Callers must already hold the lock guarding paths.
func RecoverBoth(paths config.Paths) error {
	return skilljournal.RecoverAll(paths.BaseDir, paths.SkillTargets(), paths.InstructionTargets())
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
	paths := config.DefaultPaths(root)
	if _, err := os.Lstat(paths.BaseDir); errors.Is(err, os.ErrNotExist) {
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
		if err := RecoverBoth(paths); err != nil {
			return err
		}
		return fn()
	})
}

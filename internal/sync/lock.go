package sync

import (
	"context"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skillmigration"
)

// ErrPostWriteLockCleanup identifies a fatal lock cleanup failure after sync
// has already written all generated outputs successfully. It aliases the
// projectlock sentinel so existing `errors.Is` callers keep working after the
// lock moved into its own package.
var ErrPostWriteLockCleanup = projectlock.ErrPostWriteCleanup

// withProjectSyncLock acquires the project lock and recovers interrupted
// imports before fn can observe a partially applied transaction.
func withProjectSyncLock(ctx context.Context, root string, fn func() error) error {
	return projectlock.WithContext(ctx, projectlock.RealSystem{}, root, func() error {
		if recoverErr := skillmigration.RecoverBoth(config.DefaultPaths(root)); recoverErr != nil {
			return recoverErr
		}
		return fn()
	})
}

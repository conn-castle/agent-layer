package sync

import (
	"context"
	"fmt"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
)

// ErrPostWriteLockCleanup identifies a fatal lock cleanup failure after sync
// has already written all generated outputs successfully. It aliases the
// projectlock sentinel so existing `errors.Is` callers keep working after the
// lock moved into its own package.
var ErrPostWriteLockCleanup = projectlock.ErrPostWriteCleanup

// withProjectSyncLock acquires the project lock and recovers interrupted
// imports before fn can observe a partially applied transaction.
func withProjectSyncLock(ctx context.Context, sys System, root string, fn func() error) error {
	if sys == nil {
		return fmt.Errorf(messages.SyncSystemRequired)
	}
	return projectlock.WithContext(ctx, sys, root, func() error {
		if recoverErr := skilljournal.RecoverBoth(root); recoverErr != nil {
			return recoverErr
		}
		return fn()
	})
}

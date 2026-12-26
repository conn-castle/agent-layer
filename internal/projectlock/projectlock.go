// Package projectlock owns the per-project critical section that serializes
// every Agent Layer read and mutation of skill sources with ordinary
// projection.
//
// It was extracted from internal/sync so skill import operations and ordinary
// sync share one lock rather than each defining their own. The lock combines a
// per-process token (so goroutines in one binary serialize without relying on
// advisory-lock reentrancy) with an advisory flock on
// `.agent-layer/sync.lock` (so separate processes serialize too).
package projectlock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	stdsync "sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/messages"
)

// FileName is the shared project lock filename. The installer aliases it.
const FileName = "sync.lock"

// System abstracts the few operations lock acquisition needs so tests can
// inject clock and syscall faults. internal/sync's System satisfies it.
type System interface {
	Close(file *os.File) error
	Flock(fd int, how int) error
	Now() time.Time
	Sleep(d time.Duration)
}

var processLocks stdsync.Map

const (
	waitTimeout = 30 * time.Second
	pollEvery   = 100 * time.Millisecond
)

var (
	errDeadline = errors.New("sync lock acquisition deadline exceeded")

	// ErrPostWriteCleanup identifies a fatal lock cleanup failure after the
	// locked section already completed its writes successfully.
	ErrPostWriteCleanup = errors.New("sync generated writes succeeded but post-write lock cleanup failed")
)

type processLock struct {
	token chan struct{}
}

type heldLock struct {
	file    *os.File
	path    string
	sys     System
	process *processLock
}

// DirPath returns the lock file path for a configuration base directory
// (such as <repo>/.agent-layer or <userConfigDir>).
func DirPath(baseDir string) string {
	return filepath.Join(filepath.Clean(baseDir), FileName)
}

// Path returns the lock file path for a repository root.
func Path(root string) string {
	return DirPath(filepath.Join(root, ".agent-layer"))
}

// With runs fn while holding the project lock.
//
// Callers must perform all source loading inside fn: loading configuration or
// skill sources before acquisition would let a concurrent import mutate the
// sources between the read and the projection built from it.
func With(sys System, root string, fn func() error) error {
	return WithContext(context.Background(), sys, root, fn)
}

// WithContext runs fn under the project lock unless ctx is canceled.
func WithContext(ctx context.Context, sys System, root string, fn func() error) error {
	return withLockDirContext(
		ctx,
		sys,
		filepath.Join(root, ".agent-layer"),
		".agent-layer must be a real unlinked directory before acquiring the project lock",
		fn,
	)
}

// WithReadOnlyDir protects a snapshot without creating the writer's lock.
// Existing locks use the same wait limit as writers, in shared mode.
// Writers create the persistent lock before publishing any changes. If the
// first writer races an unlocked read, discard the result (including any
// validation error from partially published files).
func WithReadOnlyDir(ctx context.Context, sys System, baseDir string, fn func() error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := DirPath(baseDir)
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) // #nosec G304 -- fixed sync.lock under the resolved config directory.
	if errors.Is(err, os.ErrNotExist) {
		readErr := fn()
		_, statErr := os.Lstat(path)
		if errors.Is(statErr, os.ErrNotExist) {
			return readErr
		}
		if statErr != nil {
			return statErr
		}
		return fmt.Errorf("concurrent modification in %s: lock appeared during read; retry", baseDir)
	}
	if err != nil {
		return err
	}
	// Closing this descriptor also releases its shared flock.
	defer func() { err = errors.Join(err, sys.Close(file)) }()
	info, statErr := file.Stat()
	if statErr != nil {
		return statErr
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf(messages.FsutilRequireRegularFileFmt, path, errors.New(messages.FsutilNotRegularFile))
	}
	deadline := sys.Now().Add(waitTimeout)
	if lockErr := lockFile(ctx, sys, file, unix.LOCK_SH, deadline); lockErr != nil {
		if errors.Is(lockErr, errDeadline) {
			return fmt.Errorf("timed out waiting %s for read lock on %s; retry after writers finish", waitTimeout, path)
		}
		if errors.Is(lockErr, context.Canceled) || errors.Is(lockErr, context.DeadlineExceeded) {
			return lockErr
		}
		return fmt.Errorf("cannot acquire read lock on %s; retry after writers finish: %w", path, lockErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

// WithDirContext runs fn under the lock rooted at baseDir unless ctx is canceled.
// Callers holding both a project lock and a user-config lock must always acquire
// the project lock first so lock ordering stays acyclic.
func WithDirContext(ctx context.Context, sys System, baseDir string, fn func() error) error {
	return withLockDirContext(
		ctx,
		sys,
		baseDir,
		fmt.Sprintf("%s must be a real unlinked directory before acquiring the lock", baseDir),
		fn,
	)
}

func withLockDirContext(ctx context.Context, sys System, baseDir string, notDirMsg string, fn func() error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	lockPath := DirPath(baseDir)
	if info, err := os.Lstat(filepath.Dir(lockPath)); err == nil && !info.IsDir() {
		return errors.New(notDirMsg)
	}
	process := processLockForPath(lockPath)
	deadline := sys.Now().Add(waitTimeout)
	if acquireErr := process.acquire(ctx, sys, deadline); acquireErr != nil {
		if errors.Is(acquireErr, errDeadline) {
			return timeoutError(lockPath)
		}
		return acquireErr
	}

	lock, err := acquire(ctx, sys, lockPath, process, deadline)
	if err != nil {
		process.release()
		return err
	}
	defer func() {
		if releaseErr := lock.release(); releaseErr != nil {
			if err != nil {
				err = fmt.Errorf("%w; post-write lock cleanup also failed: %v", err, releaseErr)
				return
			}
			err = fmt.Errorf("%w: %v", ErrPostWriteCleanup, releaseErr)
		}
	}()

	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

func processLockForPath(path string) *processLock {
	lock := &processLock{token: make(chan struct{}, 1)}
	lock.token <- struct{}{}
	actual, _ := processLocks.LoadOrStore(path, lock)
	return actual.(*processLock)
}

func (l *processLock) acquire(ctx context.Context, sys System, deadline time.Time) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := sys.Now()
		if !now.Before(deadline) {
			return errDeadline
		}
		select {
		case <-l.token:
			return nil
		default:
		}

		wait := pollEvery
		if remaining := deadline.Sub(now); remaining < wait {
			wait = remaining
		}
		sys.Sleep(wait)
	}
}

func (l *processLock) release() {
	l.token <- struct{}{}
}

func acquire(ctx context.Context, sys System, path string, process *processLock, deadline time.Time) (*heldLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644) // #nosec G304,G302 -- lock path is rooted under the caller-resolved repo's .agent-layer directory; 0o644 lets a lock file (no sensitive data) be opened by other users/CI runners, matching internal/dispatch/lock.go.
	if err != nil {
		return nil, fmt.Errorf(messages.SyncOpenLockFmt, path, err)
	}
	if err := lockFile(ctx, sys, file, unix.LOCK_EX, deadline); err != nil {
		closeErr := sys.Close(file)
		if errors.Is(err, errDeadline) {
			timeoutErr := timeoutError(path)
			if closeErr != nil {
				return nil, fmt.Errorf("%w; acquisition cleanup failed: %v", timeoutErr, closeErr)
			}
			return nil, timeoutErr
		}
		if closeErr != nil {
			return nil, fmt.Errorf(messages.SyncLockFmt, path, fmt.Errorf("%w; acquisition cleanup failed: %v", err, closeErr))
		}
		return nil, fmt.Errorf(messages.SyncLockFmt, path, err)
	}
	return &heldLock{file: file, path: path, sys: sys, process: process}, nil
}

func lockFile(ctx context.Context, sys System, file *os.File, how int, deadline time.Time) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !sys.Now().Before(deadline) {
			return errDeadline
		}
		err := sys.Flock(int(file.Fd()), how|unix.LOCK_NB) //nolint:gosec // Unix file descriptors are small non-negative ints on supported platforms.
		if err == nil {
			return nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return err
		}

		now := sys.Now()
		if !now.Before(deadline) {
			return errDeadline
		}
		wait := pollEvery
		if remaining := deadline.Sub(now); remaining < wait {
			wait = remaining
		}
		sys.Sleep(wait)
	}
}

func (l *heldLock) release() error {
	defer l.process.release()

	unlockErr := l.sys.Flock(int(l.file.Fd()), unix.LOCK_UN) //nolint:gosec // Unix file descriptors are small non-negative ints on supported platforms.
	closeErr := l.sys.Close(l.file)
	if unlockErr != nil && closeErr != nil {
		return errors.Join(
			fmt.Errorf(messages.SyncUnlockFmt, l.path, unlockErr),
			fmt.Errorf(messages.SyncCloseLockFmt, l.path, closeErr),
		)
	}
	if unlockErr != nil {
		return fmt.Errorf(messages.SyncUnlockFmt, l.path, unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf(messages.SyncCloseLockFmt, l.path, closeErr)
	}
	return nil
}

func timeoutError(path string) error {
	return fmt.Errorf(messages.SyncLockTimeoutFmt, waitTimeout, path)
}

// RealSystem supplies the ordinary OS lock operations.
type RealSystem struct{}

// Close releases the lock file descriptor.
func (RealSystem) Close(file *os.File) error { return file.Close() }

// Flock applies the requested advisory lock operation.
func (RealSystem) Flock(fd int, how int) error { return unix.Flock(fd, how) }

// Now returns the current wall clock time.
func (RealSystem) Now() time.Time { return time.Now() }

// Sleep waits for the requested duration between lock attempts.
func (RealSystem) Sleep(duration time.Duration) { time.Sleep(duration) }

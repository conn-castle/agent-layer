package versiondispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/messages"
)

type fileLock struct {
	file *os.File
	sys  System
}

const lockPollEvery = 100 * time.Millisecond

// withFileLock acquires a lock for path, runs fn, and releases the lock.
func withFileLock(ctx context.Context, sys System, path string, waitTimeout time.Duration, fn func() error) error {
	lock, err := acquireFileLock(ctx, sys, path, waitTimeout)
	if err != nil {
		return err
	}
	defer func() {
		_ = lock.release()
	}()
	return fn()
}

// acquireFileLock opens or creates path and acquires an exclusive lock.
func acquireFileLock(ctx context.Context, sys System, path string, waitTimeout time.Duration) (*fileLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644) // #nosec G304,G302,G703 -- lock file path is built from the dispatch cache layout (binPath+".lock"), not user input; 0o644 matches the cached binary perms so the file is visible to debug tooling but only writable by the owner.
	if err != nil {
		return nil, fmt.Errorf(messages.DispatchOpenLockFmt, path, err)
	}
	if err := lockFile(ctx, sys, file, waitTimeout); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf(messages.DispatchLockFmt, path, err)
	}
	return &fileLock{file: file, sys: sys}, nil
}

// release unlocks and closes the file lock.
func (l *fileLock) release() error {
	if l == nil || l.file == nil {
		return nil
	}
	if err := unlockFile(l.sys, l.file); err != nil {
		_ = l.file.Close()
		return err
	}
	return l.file.Close()
}

// lockFile acquires an exclusive advisory lock on the file, giving up when ctx
// is canceled while another process holds it.
func lockFile(ctx context.Context, sys System, file *os.File, waitTimeout time.Duration) error {
	deadline := time.Now().Add(waitTimeout)
	for {
		err := sys.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB) //nolint:gosec // Unix file descriptors are small non-negative ints; cast is safe on all supported platforms
		if err == nil {
			return nil
		}
		interrupted := errors.Is(err, unix.EINTR)
		if !interrupted && !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf(messages.DispatchLockTimeoutFmt, waitTimeout)
		}
		if !interrupted {
			sys.Sleep(lockPollEvery)
		}
	}
}

// unlockFile releases the advisory lock on the file.
func unlockFile(sys System, file *os.File) error {
	return sys.Flock(int(file.Fd()), unix.LOCK_UN) //nolint:gosec // Unix file descriptors are small non-negative ints; cast is safe on all supported platforms
}

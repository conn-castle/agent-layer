package versiondispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWithFileLock(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "test.lock")

	err := withFileLock(context.Background(), RealSystem{}, path, time.Second, func() error {
		return nil
	})
	if err != nil {
		t.Fatalf("withFileLock failed: %v", err)
	}

	if _, err := os.Stat(path); err != nil {
		t.Errorf("lock file not created")
	}
}

func TestWithFileLock_OpenError(t *testing.T) {
	tmp := t.TempDir()
	// Create a directory where the file should be
	path := filepath.Join(tmp, "test.lock")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	err := withFileLock(context.Background(), RealSystem{}, path, time.Second, func() error {
		return nil
	})
	if err == nil {
		t.Fatal("expected error opening lock file on directory")
	}
}

func TestWithFileLock_FnError(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "test.lock")

	expectedErr := fmt.Errorf("callback error")
	err := withFileLock(context.Background(), RealSystem{}, path, time.Second, func() error {
		return expectedErr
	})
	if err != expectedErr {
		t.Fatalf("expected error %v, got %v", expectedErr, err)
	}
}

func TestAcquireFileLock_LockError(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "test.lock")

	expectedErr := fmt.Errorf("lock error")
	interrupted := false
	sys := &testSystem{
		FlockFunc: func(fd int, how int) error {
			if !interrupted {
				interrupted = true
				return unix.EINTR
			}
			return expectedErr
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireFileLock(ctx, sys, path, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted lock after cancellation: %v", err)
	}
	interrupted = false
	if _, err := acquireFileLock(context.Background(), sys, path, 0); err == nil || !strings.Contains(err.Error(), "timed out waiting for lock") {
		t.Fatalf("interrupted lock after timeout: %v", err)
	}
	interrupted = false
	lock, err := acquireFileLock(context.Background(), sys, path, time.Second)
	if lock != nil {
		t.Fatalf("expected nil lock on error, got %+v", lock)
	}
	if !errors.Is(err, expectedErr) {
		t.Fatalf("expected error %v, got %v", expectedErr, err)
	}
}

func TestLockFile_Timeout(t *testing.T) {
	sys := &testSystem{
		FlockFunc: func(fd int, how int) error {
			return unix.EWOULDBLOCK
		},
		SleepFunc: func(time.Duration) {},
	}

	tmp := t.TempDir()
	path := filepath.Join(tmp, "test.lock")
	lock, err := acquireFileLock(context.Background(), sys, path, time.Nanosecond)
	if lock != nil {
		t.Fatalf("expected no lock on timeout, got %+v", lock)
	}
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, unix.EWOULDBLOCK) && !strings.Contains(err.Error(), "timed out waiting for lock") {
		t.Fatalf("expected timeout-related error, got %v", err)
	}
}

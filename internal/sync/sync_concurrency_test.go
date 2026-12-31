package sync

import (
	"errors"
	"os"
	"path/filepath"
	stdsync "sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/templates"
)

var errConcurrentSyncOverlap = errors.New("concurrent sync writer overlap")

func TestSyncSerializesConcurrentRuns(t *testing.T) {
	root := newSourcesTestRoot(t)
	writeSkillDir(t, filepath.Join(root, ".agent-layer", "skills", "alpha"), "alpha", "Body")

	// Projection stages each skill off-path before publishing it, so the
	// contended generated write is the staged manifest.
	target := filepath.Join(root, ".claude", "skills"+projectionStageSuffix, "alpha", "SKILL.md")
	sys := newOverlapDetectingSystem(target)
	t.Cleanup(sys.releaseBlockedWrite)

	firstErr := make(chan error, 1)
	go func() {
		_, err := runForWorkspace(t.Context(), sys, root, root, false)
		firstErr <- err
	}()

	select {
	case <-sys.firstWriteBlocked:
	case <-time.After(2 * time.Second):
		t.Fatal("first sync did not reach the generated skill write")
	}

	secondErr := make(chan error, 1)
	go func() {
		_, err := runForWorkspace(t.Context(), sys, root, root, true)
		secondErr <- err
	}()

	// The first run is blocked mid-write while holding the lock. A correctly
	// serialized second run must block on lock acquisition: it can neither reach
	// the generated-file writer (overlap) nor run to completion until the first
	// releases. Broken serialization makes it do one of those. waitForOverlap
	// catches the writer overlap; the secondErr probe catches early completion so
	// the test does not silently pass just because the second run was slow to
	// reach the contended write within the window.
	overlapped := sys.waitForOverlap(2 * time.Second)
	if !overlapped {
		select {
		case err := <-secondErr:
			t.Fatalf("second sync finished while the first still held the lock; serialization is broken: %v", err)
		default:
		}
	}
	sys.releaseBlockedWrite()

	err1 := receiveSyncRunError(t, firstErr)
	err2 := receiveSyncRunError(t, secondErr)
	if overlapped {
		t.Fatalf("concurrent syncs overlapped generated-file writers: first=%v second=%v", err1, err2)
	}
	if err1 != nil || err2 != nil {
		t.Fatalf("concurrent syncs should both succeed after serialization: first=%v second=%v", err1, err2)
	}
}

type overlapDetectingSystem struct {
	system

	target            string
	firstWriteBlocked chan struct{}
	releaseWrite      chan struct{}
	overlapDetected   chan struct{}

	mu           stdsync.Mutex
	releaseOnce  stdsync.Once
	overlapOnce  stdsync.Once
	blockOnce    stdsync.Once
	writeBlocked bool
}

func newOverlapDetectingSystem(target string) *overlapDetectingSystem {
	return &overlapDetectingSystem{
		system:            realSystem{},
		target:            target,
		firstWriteBlocked: make(chan struct{}),
		releaseWrite:      make(chan struct{}),
		overlapDetected:   make(chan struct{}),
	}
}

func (s *overlapDetectingSystem) WriteFileAtomic(filename string, data []byte, perm os.FileMode) error {
	if filename != s.target {
		return s.system.WriteFileAtomic(filename, data, perm)
	}

	shouldBlock := false
	s.mu.Lock()
	if s.writeBlocked {
		s.overlapOnce.Do(func() { close(s.overlapDetected) })
		s.mu.Unlock()
		return errConcurrentSyncOverlap
	}
	s.blockOnce.Do(func() {
		s.writeBlocked = true
		shouldBlock = true
		close(s.firstWriteBlocked)
	})
	s.mu.Unlock()

	if shouldBlock {
		<-s.releaseWrite
		err := s.system.WriteFileAtomic(filename, data, perm)
		s.mu.Lock()
		s.writeBlocked = false
		s.mu.Unlock()
		return err
	}

	return s.system.WriteFileAtomic(filename, data, perm)
}

func (s *overlapDetectingSystem) waitForOverlap(timeout time.Duration) bool {
	select {
	case <-s.overlapDetected:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (s *overlapDetectingSystem) releaseBlockedWrite() {
	s.releaseOnce.Do(func() { close(s.releaseWrite) })
}

func receiveSyncRunError(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("sync run did not finish")
		return nil
	}
}

func TestSyncSerializesAgainstUserConfigLock(t *testing.T) {
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte("[[instructions.local]]\nselectors = [\"rule.md\"]\norder = 0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "instructions", "rule.md"), []byte("USER_V1\n"), 0o600))
	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")

	root := t.TempDir()
	tplCfg, err := templates.Read("config.toml")
	require.NoError(t, err)
	for _, sub := range []string{"instructions", "skills"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", sub), 0o700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), tplCfg, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "gitignore.block"), []byte("/AGENTS.md\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "commands.allow"), nil, 0o600))

	userLockHeld, releaseUserLock := make(chan struct{}), make(chan struct{})
	userUpdateDone := make(chan error, 1)
	go func() {
		userUpdateDone <- projectlock.WithDirContext(t.Context(), projectlock.RealSystem{}, userDir, func() error {
			close(userLockHeld)
			<-releaseUserLock
			return os.WriteFile(filepath.Join(userDir, "instructions", "rule.md"), []byte("USER_V2\n"), 0o600)
		})
	}()
	<-userLockHeld

	syncDone := make(chan error, 1)
	go func() { _, err := RunContext(t.Context(), root); syncDone <- err }()
	select {
	case err := <-syncDone:
		t.Fatalf("sync completed while User Config lock was held (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseUserLock)
	require.NoError(t, <-userUpdateDone)
	require.NoError(t, receiveSyncRunError(t, syncDone))
	agentsBytes, err := os.ReadFile(filepath.Join(root, "AGENTS.md")) // #nosec G304 -- test temp file.
	require.NoError(t, err)
	require.Contains(t, string(agentsBytes), "USER_V2")
}

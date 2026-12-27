// Package mcpprocs records session MCP process groups and fences registration
// during shutdown. Dispatch owns the runtime directory and process termination.
package mcpprocs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/fsutil"
)

// Other al versions share these files.
const (
	activeFile = "session-mcp.active"
	listFile   = "session-mcp-procs.json"
	lockFile   = ".session-mcp-procs.lock"
	closedFile = "session-mcp.closed"
)

// ErrClosed means the invocation is fenced or no longer active.
var ErrClosed = errors.New("session MCP process list is closed")

// Process identifies one session MCP server's process group.
type Process struct {
	Server               string `json:"server"`
	PID                  int    `json:"pid"`
	ProcessGroupID       int    `json:"process_group_id"`
	ProcessStartIdentity string `json:"process_start_identity"`
}

type document struct {
	Processes []Process `json:"processes"`
}

// Activate permits registration before dispatch launches any wrappers.
func Activate(dir string) error {
	return fsutil.WriteFileAtomic(filepath.Join(dir, activeFile), []byte("active\n"), 0o600)
}

// Deactivate must precede removal of dir, which also deletes the fence.
func Deactivate(dir string) error {
	err := os.Remove(filepath.Join(dir, activeFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Register calls claim under the lock so Close waits for the wrapper to record
// its process group once it detaches from the parent.
func Register(dir string, claim func() (Process, error)) error {
	file, err := lock(dir, unix.LOCK_EX)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()

	if _, err := os.Lstat(filepath.Join(dir, closedFile)); err == nil {
		return ErrClosed
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Check activity after the fence in case cleanup removed the directory
	// and a late wrapper recreated it while we waited for the lock.
	if _, err := os.Lstat(filepath.Join(dir, activeFile)); errors.Is(err, fs.ErrNotExist) {
		return ErrClosed
	} else if err != nil {
		return err
	}
	process, err := claim()
	if err != nil {
		return err
	}
	processes, err := Snapshot(dir)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomicFunc(filepath.Join(dir, listFile), 0o600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(document{Processes: append(processes, process)})
	})
}

// Snapshot reads the atomically replaced list without waiting for registrations.
func Snapshot(dir string) ([]Process, error) {
	path := filepath.Join(dir, listFile)
	// Only an absent entry is empty. A read can also fail on a dangling link.
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var doc document
	data, err := fsutil.ReadRegularFile(path)
	if err == nil {
		err = json.Unmarshal(data, &doc)
	}
	if err == nil && doc.Processes == nil {
		err = errors.New("missing processes array")
	}
	if err != nil {
		return nil, fmt.Errorf("read session MCP process list: %w", err)
	}
	return doc.Processes, nil
}

// Close waits for registration to finish, fences later starts and returns the final list.
func Close(dir string) ([]Process, error) {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return lockedSnapshot(dir, unix.LOCK_EX, true)
}

// TrySnapshot optionally fences new starts. A busy lock or unreadable list
// returns an error and cannot establish termination.
func TrySnapshot(dir string, fence bool) ([]Process, error) {
	_, activeErr := os.Lstat(filepath.Join(dir, activeFile))
	_, listErr := os.Lstat(filepath.Join(dir, listFile))
	if errors.Is(activeErr, fs.ErrNotExist) && errors.Is(listErr, fs.ErrNotExist) {
		return nil, nil
	}
	return lockedSnapshot(dir, unix.LOCK_EX|unix.LOCK_NB, fence)
}

func lockedSnapshot(dir string, how int, fence bool) ([]Process, error) {
	file, err := lock(dir, how)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	if fence {
		path := filepath.Join(dir, closedFile)
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			err = fsutil.WriteFileAtomic(path, []byte("closed\n"), 0o600)
		}
		if err != nil {
			return nil, err
		}
	}
	return Snapshot(dir)
}

// Closing the returned file releases the flock.
func lock(dir string, how int) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- dispatch's private runtime directory.
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(file.Fd()), how) //nolint:gosec // supported Unix file descriptor.
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, unix.EINTR) {
			_ = file.Close()
			return nil, fmt.Errorf("lock session MCP process list: %w", err)
		}
	}
}

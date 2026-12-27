// Package mcpprocs owns one dispatch invocation's on-disk list of session MCP
// server process groups, the lock that guards it and the fence that stops late
// registrations. Dispatch owns the private runtime directory, process identity
// checks, termination and exit codes.
package mcpprocs

import (
	"encoding/json"
	"errors"
	"fmt"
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

var (
	// ErrClosed reports a registration refused because dir is fenced or is not
	// active.
	ErrClosed = errors.New("session MCP process list is closed")
	// ErrBusy reports that another process holds the lock, so a nonblocking
	// snapshot has no evidence to return.
	ErrBusy = errors.New("session MCP process list is locked")
)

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

// Activate records that servers may register in dir. Call it before launching
// anything that can start one.
func Activate(dir string) error {
	return fsutil.WriteFileAtomic(filepath.Join(dir, activeFile), []byte("active\n"), 0o600)
}

// Deactivate refuses later registrations without relying on the fence. Call it
// before deleting dir, which deletes the fence too.
func Deactivate(dir string) error {
	if err := os.Remove(filepath.Join(dir, activeFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove session MCP active marker: %w", err)
	}
	return nil
}

// Register appends the process returned by claim, or returns ErrClosed. claim
// runs under the lock after the fence check, so it can detach the process from
// its parent's group knowing that Close will wait for the record. Errors from
// claim are returned unchanged.
func Register(dir string, claim func() (Process, error)) error {
	return withLock(dir, unix.LOCK_EX, func() error {
		closed, err := isClosed(dir)
		if err != nil {
			return err
		}
		if closed {
			return ErrClosed
		}
		// A missing fence proves nothing once dir has been deleted, even if dir
		// was recreated since. Deactivate precedes that deletion, so checking the
		// marker after the fence catches every such case.
		if _, err := os.Lstat(filepath.Join(dir, activeFile)); errors.Is(err, fs.ErrNotExist) {
			return ErrClosed
		} else if err != nil {
			return fmt.Errorf("check session MCP active marker: %w", err)
		}
		process, err := claim()
		if err != nil {
			return err
		}
		processes, err := Snapshot(dir)
		if err != nil {
			return err
		}
		data, err := json.Marshal(document{Processes: append(processes, process)})
		if err == nil {
			err = fsutil.WriteFileAtomic(filepath.Join(dir, listFile), append(data, '\n'), 0o600)
		}
		if err != nil {
			return fmt.Errorf("record session MCP process ownership: %w", err)
		}
		return nil
	})
}

// Snapshot returns the processes registered so far. It needs no lock because
// the list is replaced atomically, but a registration may be in progress. Only
// an absent list is empty; one that names no processes array is an error.
func Snapshot(dir string) ([]Process, error) {
	path := filepath.Join(dir, listFile)
	// Reading follows links, so its not-found error could mean a dangling one.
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

// Close waits for any registration in progress, fences later ones and returns
// the final list. A missing dir has nothing to close.
func Close(dir string) ([]Process, error) {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspect session MCP runtime directory: %w", err)
	}
	return lockedSnapshot(dir, unix.LOCK_EX, true)
}

// TrySnapshot returns the list without waiting, first fencing later
// registrations if fence is set. Any error, including ErrBusy, means the list is
// unknown and must not be treated as empty. A dir that was never activated and
// has no list is empty and is left untouched.
func TrySnapshot(dir string, fence bool) ([]Process, error) {
	_, activeErr := os.Lstat(filepath.Join(dir, activeFile))
	_, listErr := os.Lstat(filepath.Join(dir, listFile))
	if errors.Is(activeErr, fs.ErrNotExist) && errors.Is(listErr, fs.ErrNotExist) {
		return nil, nil
	}
	return lockedSnapshot(dir, unix.LOCK_EX|unix.LOCK_NB, fence)
}

func lockedSnapshot(dir string, how int, fence bool) (processes []Process, err error) {
	err = withLock(dir, how, func() error {
		if fence {
			if err := writeFence(dir); err != nil {
				return err
			}
		}
		processes, err = Snapshot(dir)
		return err
	})
	return processes, err
}

func isClosed(dir string) (bool, error) {
	_, err := os.Lstat(filepath.Join(dir, closedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check session MCP close fence: %w", err)
	}
	return true, nil
}

func writeFence(dir string) error {
	closed, err := isClosed(dir)
	if closed || err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(dir, closedFile), []byte("closed\n"), 0o600); err != nil {
		return fmt.Errorf("write session MCP close fence: %w", err)
	}
	return nil
}

func withLock(dir string, how int, fn func() error) error {
	file, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- dir is dispatch's private runtime directory.
	if err != nil {
		return fmt.Errorf("open session MCP process lock: %w", err)
	}
	defer func() { _ = file.Close() }()
	fd := int(file.Fd()) //nolint:gosec // supported Unix file descriptor.
	for {
		err = unix.Flock(fd, how)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if errors.Is(err, unix.EWOULDBLOCK) {
		return ErrBusy
	}
	if err != nil {
		return fmt.Errorf("lock session MCP process list: %w", err)
	}
	defer func() { _ = unix.Flock(fd, unix.LOCK_UN) }()
	return fn()
}

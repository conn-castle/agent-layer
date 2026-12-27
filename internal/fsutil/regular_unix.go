//go:build unix

package fsutil

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

const regularOpenFlags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOCTTY | unix.O_NONBLOCK

// ReadRegularFileAt reads one child without following links or waiting on a FIFO.
// Check the opened descriptor because the directory entry may have changed.
func ReadRegularFileAt(parent *os.File, name string) ([]byte, error) {
	file, err := checkedRegularFile(openChild(parent, name, regularOpenFlags|unix.O_NOFOLLOW))
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(file)
}

// OpenRegularFileNoFollow opens a regular file for streaming without following
// a final symlink or waiting for a FIFO writer.
func OpenRegularFileNoFollow(path string) (*os.File, error) {
	return checkedRegularFile(os.OpenFile(path, regularOpenFlags|unix.O_NOFOLLOW, 0)) // #nosec G304 -- caller selects the path. Refuse final symlinks and verify the descriptor before reading.
}

func openRegularFile(path string) (*os.File, error) {
	var fd int
	var err error
	// Unlike os.Open, unix.Open does not retry when a signal interrupts it.
	for {
		fd, err = unix.Open(path, regularOpenFlags, 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		// Some special files (such as sockets) cannot be opened at all.
		if info, statErr := os.Stat(path); statErr == nil {
			if kindErr := RequireRegularFile(info, path); kindErr != nil {
				return nil, kindErr
			}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

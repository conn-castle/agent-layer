//go:build unix

package fsutil

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

const regularOpenFlags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOCTTY | unix.O_NONBLOCK

// OpenRegularFileAt opens one regular child without following links or waiting on a FIFO.
func OpenRegularFileAt(parent *os.File, name string) (*os.File, error) {
	file, err := openChild(parent, name, regularOpenFlags|unix.O_NOFOLLOW)
	if err != nil {
		return nil, err
	}
	return checkRegularFile(file)
}

// ReadRegularFileAt reads one child without following links or waiting on a FIFO.
func ReadRegularFileAt(parent *os.File, name string) ([]byte, error) {
	file, err := OpenRegularFileAt(parent, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(file)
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

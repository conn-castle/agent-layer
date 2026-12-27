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
	file, err := openChild(parent, name, regularOpenFlags|unix.O_NOFOLLOW)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if err := RequireRegularFile(info, file.Name()); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

// OpenRegularFileNoFollow opens path for streaming without waiting on a FIFO.
// Unlike OpenRegularFile, it refuses a symlink as the final path component.
func OpenRegularFileNoFollow(path string) (*os.File, error) {
	fd, err := openRetryingInterrupts(path, regularOpenFlags|unix.O_NOFOLLOW)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return requireOpenRegularFile(os.NewFile(uintptr(fd), path), path)
}

// openRetryingInterrupts retries interrupted opens as os.Open does; unix.Open does not.
func openRetryingInterrupts(path string, flags int) (int, error) {
	for {
		fd, err := unix.Open(path, flags, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func openRegularFile(path string) (*os.File, error) {
	fd, err := openRetryingInterrupts(path, regularOpenFlags)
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

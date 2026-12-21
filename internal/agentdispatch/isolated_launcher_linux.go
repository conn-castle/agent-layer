//go:build linux

package agentdispatch

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// closeInheritedFDs closes every file descriptor >= 3 that crossed exec into
// the sandbox bridge without O_CLOEXEC, preventing stray host descriptors from
// reaching the sandboxed CLI while preserving the Go runtime's own CLOEXEC fds.
func closeInheritedFDs() error {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		if err != nil || fd < 3 {
			continue
		}
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		if err != nil {
			continue
		}
		if flags&unix.FD_CLOEXEC == 0 {
			_ = unix.Close(fd)
		}
	}
	return nil
}

// newIsolatedMemoryFile stores data in an anonymous kernel memfd rewound to
// offset 0 so Bubblewrap --ro-bind-data mounts it without touching host disk.
func newIsolatedMemoryFile(data []byte) (*os.File, error) {
	if len(data) == 0 {
		return nil, errors.New("isolated dispatch credential payload is empty")
	}
	if len(data) > isolatedCredentialMaxBytes {
		return nil, fmt.Errorf("isolated dispatch credential payload exceeds %d bytes", isolatedCredentialMaxBytes)
	}
	fd, err := unix.MemfdCreate("al-iso-auth", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("create isolated credential descriptor: %w", err)
	}
	if fd < 0 {
		return nil, errors.New("create isolated credential descriptor: invalid file descriptor")
	}
	file := os.NewFile(uintptr(fd), "al-iso-auth")
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("write isolated credential descriptor: %w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("rewind isolated credential descriptor: %w", err)
	}
	return file, nil
}

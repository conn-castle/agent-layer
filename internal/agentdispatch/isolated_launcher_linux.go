//go:build linux

package agentdispatch

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// closeInheritedFDs marks every descriptor beyond the standard streams
// close-on-exec, so no stray host descriptor reaches the sandboxed CLI.
func closeInheritedFDs() error {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if fd, err := strconv.Atoi(entry.Name()); err == nil && fd > 2 {
			unix.CloseOnExec(fd)
		}
	}
	return nil
}

// newIsolatedMemoryFile returns an anonymous in-memory file holding data at
// offset 0, which Bubblewrap --ro-bind-data reads without touching host disk.
func newIsolatedMemoryFile(data []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate("al-iso-auth", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("create isolated credential descriptor: %w", err)
	}
	file := os.NewFile(uintptr(fd), "al-iso-auth")
	if _, err := file.WriteAt(data, 0); err != nil {
		return nil, errors.Join(fmt.Errorf("write isolated credential descriptor: %w", err), file.Close())
	}
	return file, nil
}

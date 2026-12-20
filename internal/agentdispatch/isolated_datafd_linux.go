//go:build linux

package agentdispatch

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// newIsolatedDataFD creates an anonymous in-memory descriptor (memfd) populated
// with data and rewound to offset 0 for Bubblewrap --ro-bind-data. Unlike an OS
// pipe, a memfd does not block on kernel pipe buffer capacity when populated
// before Bubblewrap starts reading, and never writes credential bytes to disk.
func newIsolatedDataFD(data []byte) (*os.File, error) {
	if len(data) > isolatedAuthProjectedMaxBytes {
		return nil, exitError(ExitConfig, fmt.Sprintf("projected isolated credential exceeds %d bytes", isolatedAuthProjectedMaxBytes))
	}
	fd, err := unix.MemfdCreate("al-iso-auth", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, wrapExitError(ExitConfig, "create isolated credential memfd", err)
	}
	if fd < 0 {
		return nil, exitError(ExitConfig, "create isolated credential memfd: invalid file descriptor")
	}
	f := os.NewFile(uintptr(fd), "al-iso-auth")
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return nil, wrapExitError(ExitConfig, "write isolated credential memfd", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, wrapExitError(ExitConfig, "rewind isolated credential memfd", err)
	}
	return f, nil
}

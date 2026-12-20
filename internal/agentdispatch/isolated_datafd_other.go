//go:build !linux

package agentdispatch

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// newIsolatedDataFD creates a non-blocking in-memory pipe populated with data
// for non-Linux unit tests (production isolated mode is Linux-only). Writing
// with O_NONBLOCK ensures reduced-capacity pipes fail promptly rather than
// hanging before a reader starts.
func newIsolatedDataFD(data []byte) (*os.File, error) {
	if len(data) > isolatedAuthProjectedMaxBytes {
		return nil, exitError(ExitConfig, fmt.Sprintf("projected isolated credential exceeds %d bytes", isolatedAuthProjectedMaxBytes))
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, wrapExitError(ExitConfig, "create isolated credential pipe", err)
	}
	if err := unix.SetNonblock(int(w.Fd()), true); err != nil { //nolint:gosec // supported Unix file descriptor.
		_ = w.Close()
		_ = r.Close()
		return nil, wrapExitError(ExitConfig, "configure non-blocking isolated credential pipe", err)
	}
	n, writeErr := w.Write(data)
	closeErr := w.Close()
	if writeErr != nil || n != len(data) {
		_ = r.Close()
		if writeErr == nil {
			writeErr = fmt.Errorf("short non-blocking pipe write (%d/%d bytes)", n, len(data))
		}
		return nil, wrapExitError(ExitConfig, "write isolated credential pipe", writeErr)
	}
	if closeErr != nil {
		_ = r.Close()
		return nil, wrapExitError(ExitConfig, "close isolated credential pipe writer", closeErr)
	}
	return r, nil
}

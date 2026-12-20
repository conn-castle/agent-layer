//go:build !linux

package agentdispatch

import "os"

// newIsolatedDataFD is unavailable off Linux, where isolated mode is unsupported.
func newIsolatedDataFD([]byte) (*os.File, error) {
	return nil, exitError(ExitUnavailable, "isolated credential projection requires Linux memfd")
}

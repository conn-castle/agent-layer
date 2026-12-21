//go:build !linux

package agentdispatch

import (
	"fmt"
	"os"
	"runtime"
)

func newIsolatedMemoryFile([]byte) (*os.File, error) {
	return nil, fmt.Errorf("isolated dispatch requires Linux Bubblewrap; unsupported on %s", runtime.GOOS)
}

func closeInheritedFDs() error { return nil }

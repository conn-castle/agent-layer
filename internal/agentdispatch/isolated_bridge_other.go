//go:build !linux

package agentdispatch

import (
	"context"
	"fmt"
	"io"
	"os"
)

// RunIsolatedBridge refuses execution outside Linux containers.
func RunIsolatedBridge(_ context.Context, _ []string, stderr io.Writer) int {
	if stderr == nil {
		stderr = os.Stderr
	}
	_, _ = fmt.Fprintf(stderr, "%s may only run inside Linux containers from %s\n", IsolatedBridgeCommand, isolatedBridgeBinaryPath)
	return 1
}

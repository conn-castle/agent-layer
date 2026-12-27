//go:build !linux

package isolatedbridge

import (
	"context"
	"fmt"
	"io"
	"os"
)

// Run refuses execution outside Linux containers.
func Run(_ context.Context, _ []string, stderr io.Writer) int {
	if stderr == nil {
		stderr = os.Stderr
	}
	_, _ = fmt.Fprintf(stderr, "%s may only run inside Linux containers from %s\n", Command, BinaryPath)
	return 1
}

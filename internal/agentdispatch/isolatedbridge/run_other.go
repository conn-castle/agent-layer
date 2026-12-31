//go:build !linux

package isolatedbridge

import (
	"context"
	"fmt"
	"io"
	"os"
)

// CheckExecutable rejects container entrypoints outside Linux.
func CheckExecutable() error {
	return fmt.Errorf("isolated commands may only run inside Linux containers from %s", BinaryPath)
}

// Run refuses execution outside Linux containers.
func Run(_ context.Context, _ []string, stderr io.Writer) int {
	if stderr == nil {
		stderr = os.Stderr
	}
	_, _ = fmt.Fprintln(stderr, CheckExecutable())
	return 1
}
